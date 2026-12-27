package engine

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dop251/goja"
)

const (
	// DefaultMaxCallStackSize is the default maximum JS function call depth per runtime.
	// Aligned with Python (1024) to support moderate recursion while still turning true
	// infinite recursion into a fast, recoverable RangeError.
	DefaultMaxCallStackSize = 1024

	// defaultTerminateGrace is the maximum time Terminate waits for a running event loop
	// goroutine to exit cleanly before detaching (prevents hangs on non-preemptible calls).
	defaultTerminateGrace = 150 * time.Millisecond

	// maxTimerDelayMs matches the 32-bit signed integer millisecond bound used by
	// Node.js and browsers so time.Duration conversion cannot overflow.
	maxTimerDelayMs = math.MaxInt32
	minInterval     = time.Millisecond
)

var errLoopTerminated = errors.New("event loop terminated")

// PromiseRejectionEvent captures a Promise rejection lifecycle event reported
// by goja's HostPromiseRejectionTracker.
type PromiseRejectionEvent struct {
	Handled bool
	Reason  string
	Err     *EvalError
}

// EventLoopConfig configures hooks on an EventLoop.
type EventLoopConfig struct {
	// MaxCallStackSize bounds maximum JS function call depth.
	// Zero or negative values use DefaultMaxCallStackSize (1024).
	MaxCallStackSize int

	// OnTimerError is called on the event loop goroutine when a timer or immediate
	// callback throws an uncaught JS error (excluding loop termination interrupts).
	OnTimerError func(err *EvalError)

	// OnPromiseRejection is called on the event loop goroutine whenever goja
	// invokes its HostPromiseRejectionTracker (both reject and handle operations).
	OnPromiseRejection func(evt PromiseRejectionEvent)

	// OnJobComplete is called on the event loop goroutine after each queued job
	// finishes executing (when the loop is not closing).
	OnJobComplete func()

	// OnAsyncError is called on the event loop goroutine when an isolated
	// async continuation encounters an uncatchable runtime error (e.g. StackOverflowError).
	OnAsyncError func(scopeID int64, err error)

	// MapError converts a goja execution error to a structured EvalError.
	MapError func(err error) *EvalError

	// MapRejection converts a rejected goja.Value to a structured EvalError.
	MapRejection func(reason goja.Value) *EvalError
}

type timerEntry struct {
	id         int64
	ownerScope int64
	hosts      *hostLifetime
	interval   bool
	delay      time.Duration
	fn         goja.Callable
	goFn       func(*goja.Runtime)
	args       []goja.Value
	timer      *time.Timer
	canceled   bool
	fired      bool // one-shot callback in progress, no longer clearable
}

// Reactions and timers outlive foreground registration. Carry only the
// limits on future host calls, never the eval's foreground authority.
type asyncScope struct {
	id     int64
	hosts  *hostLifetime
	reload *evalScope // cancellation for a discarded module initialization
}

type deferredInterrupt struct {
	tok   uint64
	scope int64
	val   any
}

// EventLoop owns a single goja.Runtime and runs all JS execution and timer
// callbacks sequentially on one dedicated goroutine.
type EventLoop struct {
	vm *goja.Runtime

	mu                 sync.Mutex
	closing            bool
	closed             bool
	jobs               []func(*goja.Runtime)
	timers             map[int64]*timerEntry
	nextTimerID        int64
	liveScopes         map[int64]*hostLifetime
	background         scopeActivity
	unconfirmedCalls   int
	canceledScopes     map[int64]struct{}
	pendingReactions   uint64
	runningScope       int64
	markingScope       int64
	interruptSeq       uint64
	interruptBarriers  []func()            // run under mu between jobs, before isolated awaits
	activeInterrupts   map[uint64]int64    // tok -> target scope (0 = global/unscoped)
	deferredInterrupts []deferredInterrupt // interrupts targeting markingScope while placing internal markers

	// activeScope holds the ID of the currently active foreground turn (0 when idle).
	// goroutineID and jobActive detect reentrant blocking calls made from the loop goroutine itself.
	// inTimer, execScope, asyncStack, and selfInterruptedScope are accessed exclusively
	// on the single loop goroutine.
	activeScope           atomic.Int64
	goroutineID           atomic.Uint64
	jobActive             atomic.Bool
	inTimer               bool
	execScope             asyncScope
	asyncStack            []asyncScopeFrame
	lastSubscription      *promiseSubscription
	sharedBatch           bool // loop-only, sticky until this goja drain ends
	markingResolver       bool
	needDeferredEndMarker bool
	deferredEndStart      *promiseSubscription
	hasDrainRoot          bool
	drainRootScope        asyncScope
	hasUntrackedScope     bool
	untrackedScope        asyncScope
	liveMarkerSeq         uint64
	enterResolver         func(goja.FunctionCall) goja.Value
	awaitJobs             []func(*goja.Runtime)
	nextSubID             uint64
	pendingSubs           map[uint64]*pendingReaction
	selfInterruptedScope  int64

	wakeupCh  chan struct{}
	closingCh chan struct{}
	doneCh    chan struct{}

	onTimerError       func(err *EvalError)
	onPromiseRejection func(evt PromiseRejectionEvent)
	onJobComplete      func()
	onAsyncError       func(scopeID int64, err error)
	mapError           func(err error) *EvalError
	mapRejection       func(reason goja.Value) *EvalError
}

// NewEventLoop creates a new EventLoop with its own goja.Runtime, installs
// setTimeout/setInterval/setImmediate and clear* globals, registers the Promise
// rejection tracker, and starts the single loop goroutine.
func NewEventLoop(cfg EventLoopConfig) *EventLoop {
	vm := goja.New()
	maxStack := cfg.MaxCallStackSize
	if maxStack <= 0 {
		maxStack = DefaultMaxCallStackSize
	}
	vm.SetMaxCallStackSize(maxStack)

	l := &EventLoop{
		vm:                 vm,
		timers:             make(map[int64]*timerEntry),
		liveScopes:         make(map[int64]*hostLifetime),
		canceledScopes:     make(map[int64]struct{}),
		activeInterrupts:   make(map[uint64]int64),
		pendingSubs:        make(map[uint64]*pendingReaction),
		wakeupCh:           make(chan struct{}, 1),
		closingCh:          make(chan struct{}),
		doneCh:             make(chan struct{}),
		onTimerError:       cfg.OnTimerError,
		onPromiseRejection: cfg.OnPromiseRejection,
		onJobComplete:      cfg.OnJobComplete,
		onAsyncError:       cfg.OnAsyncError,
		mapError:           cfg.MapError,
		mapRejection:       cfg.MapRejection,
	}
	if l.mapError == nil {
		l.mapError = defaultMapLoopError
	}
	if l.mapRejection == nil {
		l.mapRejection = defaultMapLoopRejection
	}

	l.installGlobals()
	vm.SetAsyncContextTracker(&loopAsyncTracker{l: l})
	vm.SetPromiseRejectionTracker(func(p *goja.Promise, op goja.PromiseRejectionOperation) {
		if l.onPromiseRejection == nil || l.IsClosing() {
			return
		}
		var reason goja.Value
		if p != nil {
			reason = p.Result()
		}
		l.onPromiseRejection(PromiseRejectionEvent{
			Handled: op == goja.PromiseRejectionHandle,
			Reason:  safeValueString(reason),
			Err:     l.mapRejection(reason),
		})
	})

	go l.run()
	return l
}

// EnterScope marks a foreground turn scope as live (in-flight, including while suspended on await).
func (l *EventLoop) EnterScope(scope int64, hosts *hostLifetime) {
	if scope <= 0 {
		return
	}
	l.mu.Lock()
	l.liveScopes[scope] = hosts
	l.mu.Unlock()
}

// LeaveScope removes a foreground turn scope when the turn finishes or is interrupted.
func (l *EventLoop) LeaveScope(scope int64) {
	if scope <= 0 {
		return
	}
	l.mu.Lock()
	if live := l.liveScopes[scope]; live != nil {
		l.background.timers += live.activity.timers
		l.background.calls += live.activity.calls
		delete(l.liveScopes, scope)
	}
	l.mu.Unlock()
}

// CurrentExecScope returns the turn scope currently executing on the loop goroutine.
// Must be called on the loop goroutine.
func (l *EventLoop) CurrentExecScope() int64 {
	if l.execScope.id != 0 {
		return l.execScope.id
	}
	return l.activeScope.Load()
}

// CurrentConsoleContext returns the active turn scope and whether execution is background.
// Must be called on the loop goroutine.
func (l *EventLoop) CurrentConsoleContext() (int64, bool) {
	scope := l.CurrentExecScope()
	if scope == 0 {
		return 0, true
	}
	l.mu.Lock()
	_, live := l.liveScopes[scope]
	hasLiveSet := len(l.liveScopes) > 0
	l.mu.Unlock()
	if live {
		return scope, false
	}
	if !hasLiveSet {
		active := l.activeScope.Load()
		if active != 0 && (!l.inTimer || l.execScope.id == active) {
			return active, false
		}
	}
	return scope, true
}

// IsBackgroundExecution reports whether code currently executing on the loop
// goroutine belongs to a background context (either no foreground turn is active,
// or a timer callback from a finished turn is firing). Must be called on the loop goroutine.
func (l *EventLoop) IsBackgroundExecution() bool {
	_, bg := l.CurrentConsoleContext()
	return bg
}

func (l *EventLoop) currentOwnerScope() int64 {
	return l.CurrentExecScope()
}

// SelfInterrupt requests an immediate VM interrupt on the event loop goroutine
// scoped to the currently executing scope (e.g. builtin exit()). The interrupt
// flag is guaranteed to be cleared as soon as scope exits if not already consumed.
// Must be called on the event loop goroutine.
func (l *EventLoop) SelfInterrupt(scope int64, v any) {
	l.selfInterruptedScope = scope
	l.vm.Interrupt(v)
}

// releaseScopeInterruptsLocked removes any active interrupt tokens scoped specifically
// to scope once that scope exits execution on the loop goroutine, and clears the VM
// interrupt flag immediately if no other interrupt tokens remain. This prevents an
// unconsumed interrupt flag from leaking into unrelated queued jobs before EndInterrupt's
// barrier runs.
func (l *EventLoop) releaseScopeInterruptsLocked(scope int64) {
	if scope <= 0 || len(l.activeInterrupts) == 0 {
		return
	}
	changed := false
	for tok, target := range l.activeInterrupts {
		if target == scope {
			delete(l.activeInterrupts, tok)
			changed = true
		}
	}
	if changed && len(l.activeInterrupts) == 0 && !l.closing && !l.closed {
		l.vm.ClearInterrupt()
	}
}

func (l *EventLoop) resetDrainState() {
	l.sharedBatch = false
	l.markingResolver = false
	l.needDeferredEndMarker = false
	l.deferredEndStart = nil
	l.hasDrainRoot = false
	l.drainRootScope = asyncScope{}
	l.hasUntrackedScope = false
	l.untrackedScope = asyncScope{}
	l.liveMarkerSeq = 0
}

func (l *EventLoop) restoreScopeOnExit(stackBase int, prevExec asyncScope, prevRunning, scope int64) {
	var unwound []int64
	if len(l.asyncStack) > stackBase {
		unwound = make([]int64, 0, len(l.asyncStack)-stackBase)
		for i := len(l.asyncStack) - 1; i >= stackBase; i-- {
			unwound = append(unwound, l.asyncStack[i].scope)
		}
		clear(l.asyncStack[stackBase:])
		l.asyncStack = l.asyncStack[:stackBase]
	}
	if stackBase == 0 {
		l.resetDrainState()
	}
	l.execScope = prevExec
	l.mu.Lock()
	if l.runningScope != prevRunning {
		l.releaseScopeInterruptsLocked(l.runningScope)
	}
	l.runningScope = prevRunning
	if stackBase == 0 {
		l.markingScope = 0
		l.deferredInterrupts = nil
	}
	for _, s := range unwound {
		if l.runningScope != s {
			l.releaseScopeInterruptsLocked(s)
		}
	}
	if l.runningScope != scope {
		l.releaseScopeInterruptsLocked(scope)
	}
	if l.selfInterruptedScope != 0 && (prevRunning == 0 || l.selfInterruptedScope == scope) {
		l.selfInterruptedScope = 0
		if len(l.activeInterrupts) == 0 && !l.closing && !l.closed {
			l.vm.ClearInterrupt()
		}
	}
	l.mu.Unlock()
}

// WithScopeOnLoop executes fn synchronously on the loop goroutine while attributing
// both execScope and runningScope to scope (restoring previous values on return).
// Must be called on the loop goroutine.
func (l *EventLoop) WithScopeOnLoop(scope int64, fn func()) {
	l.mu.Lock()
	hosts := l.liveScopes[scope]
	l.mu.Unlock()
	l.withAsyncScope(asyncScope{id: scope, hosts: hosts}, fn)
}

// A callback can outlive liveScopes. Restore the original limits from its
// snapshot. Foreground access still requires an active registration.
func (l *EventLoop) withAsyncScope(scope asyncScope, fn func()) {
	stackBase := len(l.asyncStack)
	prevExec := l.execScope
	l.mu.Lock()
	prevRunning := l.runningScope
	l.runningScope = scope.id
	l.execScope = scope
	l.mu.Unlock()
	defer l.restoreScopeOnExit(stackBase, prevExec, prevRunning, scope.id)
	fn()
}

func (l *EventLoop) installGlobals() {
	_ = l.vm.Set("setTimeout", l.jsSetTimeout)
	_ = l.vm.Set("clearTimeout", l.jsClearTimer)
	_ = l.vm.Set("setInterval", l.jsSetInterval)
	_ = l.vm.Set("clearInterval", l.jsClearTimer)
	_ = l.vm.Set("setImmediate", l.jsSetImmediate)
	_ = l.vm.Set("clearImmediate", l.jsClearTimer)
}

// RunOnLoop queues fn to execute on the event loop goroutine.
// It returns false and discards fn if the loop is terminating or terminated.
func (l *EventLoop) RunOnLoop(fn func(*goja.Runtime)) bool {
	if fn == nil {
		return false
	}
	l.mu.Lock()
	if l.closing || l.closed {
		l.mu.Unlock()
		return false
	}
	l.jobs = append(l.jobs, fn)
	l.mu.Unlock()
	l.signal()
	return true
}

func (l *EventLoop) cancelTimerLocked(entry *timerEntry) {
	entry.canceled = true // also guards callbacks already queued for the loop
	if entry.timer != nil {
		entry.timer.Stop()
	}
	l.removeTimerLocked(entry.id)
}

// JS timers, immediates and sleep callbacks are registered synchronously on
// this loop. No other JS job can allocate IDs during module initialization.
func (l *EventLoop) timerCheckpoint() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.nextTimerID
}

func (l *EventLoop) cancelTimersAfter(checkpoint int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, entry := range l.timers {
		if id > checkpoint {
			l.cancelTimerLocked(entry)
		}
	}
}

// CancelScope discards pending timers, queued callbacks and host settlements
// for the interrupted turn. The runtime separately cancels the Go handlers.
func (l *EventLoop) CancelScope(scope int64) {
	if scope <= 0 {
		return
	}
	l.mu.Lock()
	l.canceledScopes[scope] = struct{}{}
	if hosts := l.liveScopes[scope]; hosts != nil {
		l.pendingReactions -= hosts.reactions
		hosts.reactions = 0
		l.abandonCallsLocked(&hosts.activity)
	}
	for _, entry := range l.timers {
		if entry.ownerScope == scope {
			l.cancelTimerLocked(entry)
		}
	}
	l.mu.Unlock()
}

// Called on the loop while the async tracker holds the reaction's scope.
func (l *EventLoop) currentScopeCanceled() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.isScopeCanceledLocked(l.CurrentExecScope())
}

func (l *EventLoop) isScopeCanceled(scope int64) bool {
	if scope <= 0 {
		return false
	}
	l.mu.Lock()
	canceled := l.isScopeCanceledLocked(scope)
	l.mu.Unlock()
	return canceled
}

func (l *EventLoop) isScopeStoppedLocked(scope asyncScope) bool {
	if l.isScopeCanceledLocked(scope.id) {
		return true
	}
	if scope.hosts != nil {
		if scope.hosts.stopped.Load() {
			return true
		}
		if scope.hosts.frameCtx != nil && contextLimitError(scope.hosts.frameCtx) != nil {
			return true
		}
		if scope.hosts.timed && !time.Now().Before(scope.hosts.deadline) {
			return true
		}
	}
	return false
}

func (l *EventLoop) isScopeCanceledLocked(scope int64) bool {
	if scope <= 0 {
		return false
	}
	_, ok := l.canceledScopes[scope]
	return ok
}

// RunWithScope queues fn on the event loop goroutine and binds both execScope and
// runningScope to scope while fn is actively executing on the VM, so console logs,
// timers, host functions, and BeginInterruptForScope attribute cleanly across nested turns.
func (l *EventLoop) RunWithScope(scope int64, fn func(*goja.Runtime)) bool {
	if fn == nil {
		return false
	}
	return l.RunOnLoop(func(vm *goja.Runtime) {
		l.WithScopeOnLoop(scope, func() {
			fn(vm)
		})
	})
}

// BeginInterruptForScope registers an interrupt token and calls vm.Interrupt(v) only when
// scope == 0 or the event loop is currently executing JS belonging to scope (including
// cross-scope Promise reactions attributed to scope via AsyncContextTracker).
// If another scope's background timer is currently running while scope is suspended on await,
// the VM is NOT interrupted (preventing collateral damage to prior turns' timers); the barrier
// in EndInterrupt still verifies loop responsiveness within InterruptGrace.
func (l *EventLoop) BeginInterruptForScope(scope int64, v any) uint64 {
	l.mu.Lock()
	l.interruptSeq++
	tok := l.interruptSeq
	if scope == 0 || l.runningScope == scope {
		l.activeInterrupts[tok] = scope
		l.vm.Interrupt(v)
	} else if scope > 0 && l.markingScope == scope {
		l.deferredInterrupts = append(l.deferredInterrupts, deferredInterrupt{
			tok:   tok,
			scope: scope,
			val:   v,
		})
	}
	l.mu.Unlock()
	return tok
}

func (l *EventLoop) removeDeferredInterruptLocked(tok uint64) {
	if len(l.deferredInterrupts) == 0 {
		return
	}
	n := 0
	for _, d := range l.deferredInterrupts {
		if d.tok != tok {
			l.deferredInterrupts[n] = d
			n++
		}
	}
	clear(l.deferredInterrupts[n:])
	l.deferredInterrupts = l.deferredInterrupts[:n]
}

// EndInterrupt schedules a barrier job on the event loop that releases tok and clears
// the VM interrupt flag once no other interrupt tokens remain active.
// Waiting up to grace proves whether the loop goroutine stopped and is responsive:
// returns true if the barrier ran within grace, false if the loop is stuck.
func (l *EventLoop) EndInterrupt(tok uint64, grace time.Duration) bool {
	if tok == 0 {
		return true
	}
	cleared := make(chan struct{})
	l.mu.Lock()
	if l.closing || l.closed {
		delete(l.activeInterrupts, tok)
		l.removeDeferredInterruptLocked(tok)
		l.mu.Unlock()
		return false
	}
	l.interruptBarriers = append(l.interruptBarriers, func() {
		delete(l.activeInterrupts, tok)
		l.removeDeferredInterruptLocked(tok)
		if len(l.activeInterrupts) == 0 {
			l.vm.ClearInterrupt()
		}
		close(cleared)
	})
	l.mu.Unlock()
	l.signal()
	if grace <= 0 {
		select {
		case <-cleared:
			return true
		default:
			return false
		}
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-cleared:
		return true
	case <-l.doneCh:
		return false
	case <-timer.C:
		return false
	}
}

// Interrupt requests interruption of currently running JS code.
// It is safe to call from any goroutine.
func (l *EventLoop) Interrupt(v any) {
	l.vm.Interrupt(v)
}

// ClearInterruptIfActive clears a pending runtime interrupt only when the loop
// is not closing and no BeginInterrupt tokens remain active.
func (l *EventLoop) ClearInterruptIfActive() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.closing && !l.closed && len(l.activeInterrupts) == 0 {
		l.vm.ClearInterrupt()
	}
}

// IsClosing reports whether Terminate has been initiated or completed.
func (l *EventLoop) IsClosing() bool {
	l.mu.Lock()
	closing := l.closing || l.closed
	l.mu.Unlock()
	return closing
}

// ActiveTimers returns the number of currently registered active timers/immediates.
func (l *EventLoop) ActiveTimers() int {
	l.mu.Lock()
	n := len(l.timers)
	l.mu.Unlock()
	return n
}

// Terminate stops all pending timers, discards unstarted jobs, interrupts any
// running JS, and waits up to a bounded grace window for the loop goroutine to
// exit before detaching so non-preemptible calls cannot hang shutdown forever.
// For idle or normal preemptible JS, the loop exits cleanly in milliseconds.
// It is safe to call multiple times concurrently or sequentially.
func (l *EventLoop) Terminate() {
	l.TerminateTimeout(defaultTerminateGrace)
}

// TerminateTimeout initiates loop termination (stopping new jobs, canceling all
// timers, and interrupting the VM immediately) and waits up to wait for the loop
// goroutine to exit cleanly. It returns true if the loop goroutine exited within
// wait, or false if it remained blocked in a non-preemptible call and was detached.
func (l *EventLoop) TerminateTimeout(wait time.Duration) bool {
	l.mu.Lock()
	if !l.closing {
		l.closing = true
		close(l.closingCh)
		l.abandonCallsLocked(&l.background)
		for _, live := range l.liveScopes {
			l.abandonCallsLocked(&live.activity)
		}
		for _, entry := range l.timers {
			l.cancelTimerLocked(entry)
		}
		l.jobs = nil
		l.markingScope = 0
		l.deferredInterrupts = nil
		// Interrupt while holding l.mu so ClearInterruptIfActive cannot race and clear it.
		l.vm.Interrupt(errLoopTerminated)
	}
	l.mu.Unlock()

	l.signal()
	if wait <= 0 {
		select {
		case <-l.doneCh:
			return true
		default:
			return false
		}
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-l.doneCh:
		return true
	case <-timer.C:
		return false
	}
}

func (l *EventLoop) signal() {
	select {
	case l.wakeupCh <- struct{}{}:
	default:
	}
}

func currentGoroutineID() uint64 {
	var buf [64]byte
	n := runtime.Stack(buf[:], false)
	line := buf[:n]
	const prefix = "goroutine "
	if !bytes.HasPrefix(line, []byte(prefix)) {
		return 0
	}
	rest := line[len(prefix):]
	sp := bytes.IndexByte(rest, ' ')
	if sp <= 0 {
		return 0
	}
	id, err := strconv.ParseUint(string(rest[:sp]), 10, 64)
	if err != nil {
		return 0
	}
	return id
}

// OnLoopGoroutine reports whether the caller is currently running on this
// EventLoop's dedicated goroutine (e.g. inside a synchronous HostFunc, timer
// callback, or console/rejection hook). Fast-paths with a single atomic load
// whenever the loop is idle.
func (l *EventLoop) OnLoopGoroutine() bool {
	if l == nil || !l.jobActive.Load() {
		return false
	}
	id := l.goroutineID.Load()
	return id != 0 && currentGoroutineID() == id
}

func (l *EventLoop) runJobSafe(job func(*goja.Runtime)) {
	l.resetDrainState()
	l.jobActive.Store(true)
	defer func() {
		if rec := recover(); rec != nil {
			// Never let an uncaught panic (such as *goja.InterruptedError triggered by
			// exit() inside a bare loop job) escape EventLoop.run and crash the host process.
			if _, isInt := rec.(*goja.InterruptedError); isInt {
				l.mu.Lock()
				if !l.closing && len(l.activeInterrupts) == 0 {
					l.vm.ClearInterrupt()
				}
				l.mu.Unlock()
			} else if l.onTimerError != nil && !l.IsClosing() {
				l.onTimerError(&EvalError{
					Kind:     ErrKindRuntime,
					Message:  fmt.Sprintf("internal event loop panic: %v", rec),
					Filename: "<eventloop>",
				})
			}
		}
		// Uncatchable failures can skip AsyncContextTracker.Exited even
		// when goja returns an error instead of panicking, and custom
		// Promise resolvers keep their scope until the end of the drain.
		// Bare jobs have no WithScopeOnLoop to reset scope state.
		if len(l.asyncStack) > 0 || l.execScope != (asyncScope{}) {
			l.restoreScopeOnExit(0, asyncScope{}, 0, 0)
		} else {
			l.resetDrainState()
		}
		// If goja aborted the job queue (leaveAbrupt), re-schedule any
		// surviving turns' reactions whose source Promises already settled.
		l.recoverDroppedReactions()
		if l.onJobComplete != nil && !l.IsClosing() {
			l.onJobComplete()
		}
		l.lastSubscription = nil
		l.jobActive.Store(false)
	}()

	job(l.vm)
}

func (l *EventLoop) run() {
	l.goroutineID.Store(currentGoroutineID())
	defer close(l.doneCh)
	for {
		l.mu.Lock()
		if l.closing {
			l.jobs = nil
			l.awaitJobs = nil
			l.pendingSubs = nil
			l.interruptBarriers = nil
			l.closed = true
			l.mu.Unlock()
			return
		}
		// Reaching the next job proves responsiveness. A backlog of other
		// turns' continuations must not consume the interrupt grace period.
		for _, acknowledge := range l.interruptBarriers {
			acknowledge()
		}
		l.interruptBarriers = nil
		// Finish isolated continuations before timers and other submissions.
		// Each gets its own goja drain, so an interrupt cannot drop a peer.
		if len(l.awaitJobs) != 0 {
			job := l.awaitJobs[0]
			l.awaitJobs[0] = nil
			l.awaitJobs = l.awaitJobs[1:]
			l.mu.Unlock()
			l.runJobSafe(job)
			continue
		}
		if len(l.jobs) == 0 {
			l.mu.Unlock()
			<-l.wakeupCh
			continue
		}
		job := l.jobs[0]
		l.jobs[0] = nil
		l.jobs = l.jobs[1:]
		if len(l.jobs) == 0 {
			l.jobs = nil
		}
		l.mu.Unlock()

		l.runJobSafe(job)
	}
}

func (l *EventLoop) jsSetTimeout(call goja.FunctionCall) goja.Value {
	return l.scheduleTimer(call, false)
}

func (l *EventLoop) jsSetInterval(call goja.FunctionCall) goja.Value {
	return l.scheduleTimer(call, true)
}

func (l *EventLoop) scheduleTimer(call goja.FunctionCall, interval bool) goja.Value {
	cb, ok := goja.AssertFunction(call.Argument(0))
	if !ok {
		panic(l.vm.NewTypeError("Callback must be a function"))
	}

	delay := parseDelay(call.Argument(1))
	if interval && delay < minInterval {
		delay = minInterval
	}

	var args []goja.Value
	if len(call.Arguments) > 2 {
		args = make([]goja.Value, len(call.Arguments)-2)
		copy(args, call.Arguments[2:])
	}
	ownerScope := l.currentOwnerScope()

	l.mu.Lock()
	l.nextTimerID++
	id := l.nextTimerID
	if l.closing || l.closed || l.isScopeCanceledLocked(ownerScope) || l.reloadAborted() {
		l.mu.Unlock()
		return l.vm.ToValue(id)
	}
	entry := &timerEntry{
		id:         id,
		ownerScope: ownerScope,
		hosts:      l.execScope.hosts,
		interval:   interval,
		delay:      delay,
		fn:         cb,
		args:       args,
	}
	l.registerTimerLocked(entry)
	entry.timer = time.AfterFunc(delay, func() {
		l.fireTimer(id, entry)
	})
	l.mu.Unlock()

	return l.vm.ToValue(id)
}

func (l *EventLoop) jsSetImmediate(call goja.FunctionCall) goja.Value {
	cb, ok := goja.AssertFunction(call.Argument(0))
	if !ok {
		panic(l.vm.NewTypeError("Callback must be a function"))
	}

	var args []goja.Value
	if len(call.Arguments) > 1 {
		args = make([]goja.Value, len(call.Arguments)-1)
		copy(args, call.Arguments[1:])
	}
	ownerScope := l.currentOwnerScope()

	l.mu.Lock()
	l.nextTimerID++
	id := l.nextTimerID
	if l.closing || l.closed || l.isScopeCanceledLocked(ownerScope) || l.reloadAborted() {
		l.mu.Unlock()
		return l.vm.ToValue(id)
	}
	entry := &timerEntry{
		id:         id,
		ownerScope: ownerScope,
		hosts:      l.execScope.hosts,
		fn:         cb,
		args:       args,
	}
	l.registerTimerLocked(entry)
	l.jobs = append(l.jobs, func(*goja.Runtime) {
		l.execTimer(id, entry)
	})
	l.mu.Unlock()
	l.signal()

	return l.vm.ToValue(id)
}

func (l *EventLoop) jsClearTimer(call goja.FunctionCall) goja.Value {
	id, ok := parseTimerID(call.Argument(0))
	if !ok {
		return goja.Undefined()
	}
	l.mu.Lock()
	if entry := l.timers[id]; entry != nil && !entry.fired {
		l.cancelTimerLocked(entry)
	}
	l.mu.Unlock()
	return goja.Undefined()
}

func (l *EventLoop) fireTimer(id int64, entry *timerEntry) {
	l.mu.Lock()
	if l.closing || l.closed || entry.canceled || l.isScopeCanceledLocked(entry.ownerScope) {
		l.removeTimerLocked(id)
		l.mu.Unlock()
		return
	}
	l.jobs = append(l.jobs, func(*goja.Runtime) {
		l.execTimer(id, entry)
	})
	l.mu.Unlock()
	l.signal()
}

// Keep the registering callback's host limits even after its foreground
// scope leaves. Promise resolution can run JS outside the reaction itself.
func (l *EventLoop) scheduleCallback(origin asyncScope, delay time.Duration, fn func(*goja.Runtime)) bool {
	if fn == nil {
		return false
	}
	if delay < 0 {
		delay = 0
	}
	l.mu.Lock()
	l.nextTimerID++
	id := l.nextTimerID
	if l.closing || l.closed || l.isScopeCanceledLocked(origin.id) {
		l.mu.Unlock()
		return false
	}
	entry := &timerEntry{
		id:         id,
		ownerScope: origin.id,
		hosts:      origin.hosts,
		delay:      delay,
		goFn:       fn,
	}
	l.registerTimerLocked(entry)
	entry.timer = time.AfterFunc(delay, func() {
		l.fireTimer(id, entry)
	})
	l.mu.Unlock()
	return true
}

func (l *EventLoop) execTimer(id int64, entry *timerEntry) {
	l.mu.Lock()
	if l.closing || l.closed || entry.canceled || l.isScopeCanceledLocked(entry.ownerScope) {
		l.removeTimerLocked(id)
		l.mu.Unlock()
		return
	}
	entry.fired = !entry.interval
	l.mu.Unlock()
	if !entry.interval {
		// Count a one-shot (including an immediate) until its callback exits.
		defer func() {
			l.mu.Lock()
			l.removeTimerLocked(id)
			l.mu.Unlock()
		}()
	}

	// Even a panic while reporting an exception must not strand a timer.
	if entry.interval {
		defer l.rescheduleInterval(id, entry)
	}

	// Mapping an exception can invoke getters, toString or more JS. Keep
	// the timer's lifetime through that work, including for setImmediate.
	origin := asyncScope{id: entry.ownerScope, hosts: entry.hosts}
	l.withAsyncScope(origin, func() {
		prev := l.inTimer
		l.inTimer = true
		defer func() { l.inTimer = prev }()
		if entry.goFn != nil {
			entry.goFn(l.vm)
			return
		}
		_, err := entry.fn(goja.Undefined(), entry.args...)
		_, interrupted := err.(*goja.InterruptedError)
		if err != nil && !l.IsClosing() && !interrupted && l.onTimerError != nil {
			// The drain may have finished in a custom resolver's scope.
			l.withAsyncScope(origin, func() { l.onTimerError(l.mapError(err)) })
		}
	})
}

func (l *EventLoop) rescheduleInterval(id int64, entry *timerEntry) {
	l.mu.Lock()
	if l.closing || l.closed || entry.canceled || l.isScopeCanceledLocked(entry.ownerScope) {
		l.removeTimerLocked(id)
		l.mu.Unlock()
		return
	}
	entry.timer = time.AfterFunc(entry.delay, func() {
		l.fireTimer(id, entry)
	})
	l.mu.Unlock()
}

func parseDelay(v goja.Value) time.Duration {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return 0
	}
	f := v.ToFloat()
	if math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
		return 0
	}
	if f > maxTimerDelayMs {
		f = maxTimerDelayMs
	}
	return time.Duration(int64(f)) * time.Millisecond
}

func parseTimerID(v goja.Value) (int64, bool) {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return 0, false
	}
	f := v.ToFloat()
	if math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
		return 0, false
	}
	id := int64(f)
	if float64(id) != math.Trunc(f) {
		return 0, false
	}
	return id, true
}

func defaultMapLoopError(err error) *EvalError {
	return &EvalError{
		Kind:    ErrKindRuntime,
		Message: err.Error(),
		Cause:   err,
	}
}

func defaultMapLoopRejection(reason goja.Value) *EvalError {
	return &EvalError{
		Kind:    ErrKindRuntime,
		Message: safeValueString(reason),
	}
}
