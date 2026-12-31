package tui

import (
	"context"
	"sync"
	"time"
)

// InterruptAction classifies what a Ctrl+C keypress should do in the current state.
type InterruptAction int

const (
	// InterruptNone means no action was taken.
	InterruptNone InterruptAction = iota
	// InterruptClearBuffer means the TUI is idle and should clear the current input buffer.
	InterruptClearBuffer
	// InterruptSoft means execution is in flight and the 1st Ctrl+C requests a soft
	// interrupt (canceling turnCtx while preserving window state and variables).
	InterruptSoft
	// InterruptHard means execution did not unwind before a 2nd Ctrl+C (or grace expiry)
	// and should escalate to destroying the window.
	InterruptHard
)

// String returns a human-readable label for InterruptAction.
func (a InterruptAction) String() string {
	switch a {
	case InterruptClearBuffer:
		return "clear_buffer"
	case InterruptSoft:
		return "soft_interrupt"
	case InterruptHard:
		return "hard_destroy"
	default:
		return "none"
	}
}

// InterruptOutcome summarizes any interrupt escalation that occurred during an execution turn.
type InterruptOutcome struct {
	SoftInterrupted bool
	HardDestroyed   bool
	// HardReason is one of "", "second_ctrl_c", "grace_timeout", or "root_canceled".
	HardReason string
}

// InterruptController implements two-stage Ctrl+C semantics:
//   - While idle: Ctrl+C clears the current input buffer and never destroys the window.
//   - While executing: 1st Ctrl+C cancels the turn context (soft interrupt, preserving vars)
//     and starts an optional grace timer; 2nd Ctrl+C (or grace expiry) invokes hard destroy once.
type InterruptController struct {
	grace time.Duration

	mu          sync.Mutex
	executing   bool
	softSent    bool
	hardSent    bool
	hardReason  string
	turnCancel  context.CancelFunc
	onSoft      func()
	onHard      func()
	graceTimer  *time.Timer
	graceStopCh chan struct{}
}

// NewInterruptController constructs a controller with the given soft-interrupt
// grace period. If grace <= 0, hard destroy only triggers on a 2nd Ctrl+C.
func NewInterruptController(grace time.Duration) *InterruptController {
	return &InterruptController{grace: grace}
}

// BeginExecution enters the executing state and returns a cancelable turn
// context along with a finish callback that MUST be called when execution ends.
// onHard is invoked at most once if execution escalates to hard destroy.
func (c *InterruptController) BeginExecution(parent context.Context, onHard func()) (context.Context, func() InterruptOutcome) {
	return c.BeginExecutionWithHooks(parent, nil, onHard)
}

// BeginExecutionWithHooks enters the executing state with optional soft-interrupt
// (1st Ctrl+C) and hard-destroy (2nd Ctrl+C / grace expiry) hooks.
func (c *InterruptController) BeginExecutionWithHooks(parent context.Context, onSoft, onHard func()) (context.Context, func() InterruptOutcome) {
	turnCtx, cancel := context.WithCancel(parent)

	c.mu.Lock()
	c.executing = true
	c.softSent = false
	c.hardSent = false
	c.hardReason = ""
	c.turnCancel = cancel
	c.onSoft = onSoft
	c.onHard = onHard
	c.graceTimer = nil
	c.graceStopCh = make(chan struct{})
	c.mu.Unlock()

	var finishOnce sync.Once
	var outcome InterruptOutcome
	finish := func() InterruptOutcome {
		finishOnce.Do(func() {
			c.mu.Lock()
			if c.graceTimer != nil {
				c.graceTimer.Stop()
				c.graceTimer = nil
			}
			if c.graceStopCh != nil {
				close(c.graceStopCh)
				c.graceStopCh = nil
			}
			outcome = InterruptOutcome{
				SoftInterrupted: c.softSent,
				HardDestroyed:   c.hardSent,
				HardReason:      c.hardReason,
			}
			c.executing = false
			c.turnCancel = nil
			c.onSoft = nil
			c.onHard = nil
			c.mu.Unlock()
			cancel()
		})
		return outcome
	}

	return turnCtx, finish
}

// HandleCtrlC processes a Ctrl+C signal according to the current execution state.
func (c *InterruptController) HandleCtrlC() InterruptAction {
	c.mu.Lock()
	if !c.executing {
		c.mu.Unlock()
		return InterruptClearBuffer
	}

	if !c.softSent {
		c.softSent = true
		cancel := c.turnCancel
		onSoft := c.onSoft
		grace := c.grace
		stopCh := c.graceStopCh
		if grace > 0 && stopCh != nil {
			c.graceTimer = time.AfterFunc(grace, func() {
				c.escalateHard("grace_timeout", stopCh)
			})
		}
		c.mu.Unlock()
		if onSoft != nil {
			onSoft()
		}
		if cancel != nil {
			cancel()
		}
		return InterruptSoft
	}

	if !c.hardSent {
		c.hardSent = true
		c.hardReason = "second_ctrl_c"
		if c.graceTimer != nil {
			c.graceTimer.Stop()
			c.graceTimer = nil
		}
		onHard := c.onHard
		c.mu.Unlock()
		if onHard != nil {
			onHard()
		}
		return InterruptHard
	}

	c.mu.Unlock()
	return InterruptHard
}

// SoftInterruptNoTimer cancels the active turn context (marking SoftInterrupted)
// without arming the automatic hard-destroy grace timer. Used when a nested
// interactive prompt (such as `user.ask`) handles Ctrl+C and needs to unwind the
// floor stack cleanly without risking a spurious 150ms grace_timeout window destroy.
// A subsequent Ctrl+C via HandleCtrlC still escalates to InterruptHard.
func (c *InterruptController) SoftInterruptNoTimer() InterruptAction {
	return c.softInterruptTurn(nil)
}

// BeginExecution allocates a fresh stop channel even when timers are disabled.
// Use that same identity to reject late editor interrupts across turns.
func (c *InterruptController) currentTurn() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.graceStopCh
}

func (c *InterruptController) softInterruptTurn(expected <-chan struct{}) InterruptAction {
	c.mu.Lock()
	if expected != nil && c.graceStopCh != expected {
		c.mu.Unlock()
		return InterruptNone
	}
	if !c.executing {
		c.mu.Unlock()
		return InterruptClearBuffer
	}
	if !c.softSent {
		c.softSent = true
		cancel := c.turnCancel
		onSoft := c.onSoft
		c.mu.Unlock()
		if onSoft != nil {
			onSoft()
		}
		if cancel != nil {
			cancel()
		}
		return InterruptSoft
	}
	c.mu.Unlock()
	return InterruptSoft
}

func (c *InterruptController) escalateHard(reason string, expectedStopCh chan struct{}) {
	c.mu.Lock()
	if !c.executing || c.graceStopCh != expectedStopCh || c.hardSent {
		c.mu.Unlock()
		return
	}
	c.hardSent = true
	c.hardReason = reason
	if c.graceTimer != nil {
		c.graceTimer.Stop()
		c.graceTimer = nil
	}
	onHard := c.onHard
	c.mu.Unlock()

	if onHard != nil {
		onHard()
	}
}

// RunWithInterrupt executes fn under the two-stage Ctrl+C controller, forwarding
// signals from interruptCh while fn is running.
func (c *InterruptController) RunWithInterrupt(
	rootCtx context.Context,
	interruptCh <-chan struct{},
	fn func(ctx context.Context) error,
	onHard func(),
) (InterruptOutcome, error) {
	return c.RunWithInterruptHooks(rootCtx, interruptCh, fn, nil, onHard)
}

// RunWithInterruptHooks executes fn under the two-stage Ctrl+C controller with
// optional onSoft (1st Ctrl+C) and onHard (2nd Ctrl+C / grace expiry) hooks.
func (c *InterruptController) RunWithInterruptHooks(
	rootCtx context.Context,
	interruptCh <-chan struct{},
	fn func(ctx context.Context) error,
	onSoft func(),
	onHard func(),
) (InterruptOutcome, error) {
	drainSignal(interruptCh)
	turnCtx, finish := c.BeginExecutionWithHooks(rootCtx, onSoft, onHard)

	errCh := make(chan error, 1)
	go func() {
		errCh <- fn(turnCtx)
	}()

	var runErr error
loop:
	for {
		select {
		case runErr = <-errCh:
			break loop
		case _, ok := <-interruptCh:
			if !ok {
				interruptCh = nil
				continue
			}
			c.HandleCtrlC()
		case <-rootCtx.Done():
			// Graceful shutdown (e.g. SIGTERM): turnCtx is already derived from rootCtx,
			// so wait for fn to unwind without invoking HardInterrupt unless a soft
			// interrupt was already in flight and escalates or grace expires.
			c.mu.Lock()
			alreadySoft := c.softSent
			stopCh := c.graceStopCh
			grace := c.grace
			c.mu.Unlock()
			if alreadySoft {
				c.escalateHard("root_canceled", stopCh)
				runErr = <-errCh
				break loop
			}
			if grace > 0 {
				timer := time.NewTimer(grace)
				select {
				case runErr = <-errCh:
					timer.Stop()
				case <-timer.C:
					c.escalateHard("root_canceled", stopCh)
					runErr = <-errCh
				}
			} else {
				runErr = <-errCh
			}
			break loop
		}
	}

	outcome := finish()
	return outcome, runErr
}

func drainSignal(ch <-chan struct{}) {
	if ch == nil {
		return
	}
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
		default:
			return
		}
	}
}
