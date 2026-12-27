package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/term"

	"github.com/klarkxy/doro/mode"
)

// SubmitRequest describes a completed user submission handed to a WindowBackend.
type SubmitRequest struct {
	Actor          string
	Code           string
	FloorDepth     int
	Classification InputClassification
	// AlreadyEchoed is true when an interactive TTY editor already echoed the
	// human's typed input on screen so EventInput need not reprint it.
	AlreadyEchoed bool
}

// SubmitOutcome reports the backend outcome of a single submitted turn.
type SubmitOutcome struct {
	TurnIndex     int
	Exit          bool
	ExitCode      int
	SessionClosed bool
}

// WindowBackend is the narrow bridge between the IPython-style TUI loop and
// the underlying JS window + optional Agent runtime (#79/#80).
type WindowBackend interface {
	// Submit executes a turn (JS code or comment-only doro.ask sugar) and streams
	// WindowEvents to emit while running.
	Submit(ctx context.Context, req SubmitRequest, emit func(WindowEvent) error) (SubmitOutcome, error)
	// HardInterrupt escalates an in-flight soft interrupt to immediate window destruction.
	HardInterrupt() error
}

// WindowBackendFunc adapts a submit function (and optional hard-interrupt callback)
// into a WindowBackend.
type WindowBackendFunc struct {
	SubmitFunc        func(ctx context.Context, req SubmitRequest, emit func(WindowEvent) error) (SubmitOutcome, error)
	HardInterruptFunc func() error
}

// Submit invokes SubmitFunc.
func (f WindowBackendFunc) Submit(ctx context.Context, req SubmitRequest, emit func(WindowEvent) error) (SubmitOutcome, error) {
	if f.SubmitFunc == nil {
		return SubmitOutcome{}, nil
	}
	return f.SubmitFunc(ctx, req, emit)
}

// HardInterrupt invokes HardInterruptFunc if non-nil.
func (f WindowBackendFunc) HardInterrupt() error {
	if f.HardInterruptFunc == nil {
		return nil
	}
	return f.HardInterruptFunc()
}

// Config configures the IPython-style scrolling TUI loop.
type Config struct {
	// Backend handles submitted turns and hard-interrupt escalation (required for Run).
	Backend WindowBackend
	// HasModel enables AI input in the interactive editor. Pipes always read JS.
	HasModel bool
	// Actor is the prompt name for the human user (defaults to "user").
	Actor string
	// Stdin, Stdout, Stderr default to os.Stdin, os.Stdout, os.Stderr.
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	// Editor optionally injects a custom LineEditor (e.g., auto.Pilot or mock in tests).
	// When nil, New automatically selects ReadlineEditor for interactive TTYs and
	// ReaderEditor for non-TTY / PlainMode.
	Editor LineEditor
	// InterruptCh receives OS SIGINT notifications while a turn is executing.
	InterruptCh <-chan struct{}
	// InterruptGrace bounds how long a 1st Ctrl+C soft interrupt waits before
	// escalating to HardInterrupt. Defaults to mode.DefaultInterruptGrace.
	// Negative values disable timer escalation (only 2nd Ctrl+C escalates).
	InterruptGrace time.Duration
	// PlainMode forces plain line-mode fallback (uncolored, non-interactive ReaderEditor).
	PlainMode bool
	// ForceColor optionally overrides automatic TTY / NO_COLOR detection.
	ForceColor *bool
	// ShowPrompt optionally overrides whether ReaderEditor prints prompts in fallback mode.
	ShowPrompt *bool
	// LookupEnv optionally overrides os.LookupEnv (used for NO_COLOR detection in tests).
	LookupEnv func(string) (string, bool)
	// Renderer optionally injects a shared *Renderer (e.g. shared with *window.Window
	// so `session.set({ fold, color })` updates both terminal output and Agent context).
	Renderer *Renderer
	// RenderConfig optionally customizes folding thresholds and inspect limits
	// when Renderer is nil.
	RenderConfig RenderConfig
}

// TUI manages an IPython-style scrolling terminal session (no alt-screen, no
// fixed bottom input bar or status bar).
type TUI struct {
	cfg              Config
	actor            string
	stdin            io.Reader
	stdout           io.Writer
	stderr           io.Writer
	interactive      bool
	inputMode        inputMode
	inputMu          sync.Mutex
	promptGeneration atomic.Pointer[inputPrompt]
	plain            bool
	color            bool
	ownedEd          bool
	editor           LineEditor
	renderer         *Renderer
	consumer         EventConsumer
	interrupts       *InterruptController
	exited           bool
	lastExitCode     int
}

// New constructs a TUI controller, resolving TTY and NO_COLOR fallback automatically.
func New(cfg Config) *TUI {
	actor := cfg.Actor
	if actor == "" {
		actor = "user"
	}
	stdin := cfg.Stdin
	if stdin == nil {
		stdin = os.Stdin
	}
	stdout := cfg.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	stderr := cfg.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}

	interactive := IsInteractiveIO(stdin, stdout)
	noColor := NoColorEnabled(cfg.LookupEnv)

	plain := cfg.PlainMode || (!interactive && cfg.Editor == nil)
	color := !plain && !noColor
	if cfg.ForceColor != nil {
		color = *cfg.ForceColor && !noColor
	}

	renderer := cfg.Renderer
	if renderer == nil {
		renderCfg := cfg.RenderConfig
		renderCfg.Color = color
		if renderCfg.HumanActor == "" {
			renderCfg.HumanActor = actor
		}
		renderer = NewRenderer(stdout, renderCfg)
	} else {
		// Respect NO_COLOR, PlainMode, and explicit ForceColor even with an injected Renderer.
		if noColor || plain || cfg.ForceColor != nil {
			renderer.SetColor(color)
		} else {
			color = renderer.ColorEnabled()
		}
	}
	if noColor || plain {
		renderer.LockColorOff()
		color = false
	}
	var consumer EventConsumer
	if plain {
		consumer = NewPlainConsumerWithRenderer(stdout, stderr, renderer)
	} else {
		consumer = NewTUIConsumer(renderer)
	}

	ed := cfg.Editor
	ownedEd := false
	if ed == nil {
		ownedEd = true
		if !plain && interactive {
			ed = NewReadlineEditor(ReadlineConfig{
				Writer: stdout,
				Color:  color,
			})
		} else {
			showPrompt := interactive
			if cfg.ShowPrompt != nil {
				showPrompt = *cfg.ShowPrompt
			}
			ed = NewReaderEditor(stdin, stderr, showPrompt, cfg.InterruptCh)
		}
	}

	grace := cfg.InterruptGrace
	if grace == 0 {
		grace = mode.DefaultInterruptGrace
	} else if grace < 0 {
		grace = 0
	}

	var initialMode inputMode
	if !plain {
		initialMode = jsInput
	}

	return &TUI{
		cfg:         cfg,
		inputMode:   initialMode,
		actor:       actor,
		stdin:       stdin,
		stdout:      stdout,
		stderr:      stderr,
		interactive: interactive,
		plain:       plain,
		color:       color,
		ownedEd:     ownedEd,
		editor:      ed,
		renderer:    renderer,
		consumer:    consumer,
		interrupts:  NewInterruptController(grace),
	}
}

// PlainMode reports whether the TUI resolved to plain line-mode fallback.
func (t *TUI) PlainMode() bool {
	return t.plain
}

// ColorEnabled reports whether ANSI color styling is currently active.
func (t *TUI) ColorEnabled() bool {
	if t.renderer != nil {
		return t.renderer.ColorEnabled()
	}
	return t.color
}

// Renderer returns the underlying *Renderer (for session.show(n) and session.set({ fold })).
func (t *TUI) Renderer() *Renderer {
	return t.renderer
}

// InterruptController returns the two-stage Ctrl+C controller.
func (t *TUI) InterruptController() *InterruptController {
	return t.interrupts
}

// Exited reports whether the TUI loop ended because the backend requested Exit
// (e.g. via `exit(code)` or `session.close()`).
func (t *TUI) Exited() bool {
	return t.exited
}

// LastExitCode returns the exit code reported by the backend when Exited() is true.
func (t *TUI) LastExitCode() int {
	return t.lastExitCode
}

// Close releases resources owned by the TUI (such as a default LineEditor).
func (t *TUI) Close() error {
	if t.ownedEd && t.editor != nil {
		return t.editor.Close()
	}
	return nil
}

// Run executes the IPython-style scrolling prompt/execute loop until EOF (Ctrl+D),
// context cancellation, or a backend Exit outcome.
func Run(ctx context.Context, cfg Config) error {
	ui := New(cfg)
	defer func() { _ = ui.Close() }()
	return ui.Run(ctx)
}

// Run starts the main interactive loop on an already-constructed *TUI.
func (t *TUI) Run(ctx context.Context) error {
	if t.cfg.Backend == nil {
		return errors.New("tui: WindowBackend must not be nil")
	}

	for {
		if err := ctx.Err(); err != nil {
			return nil
		}

		code, classification, err := t.readSubmission(ctx, 0)
		if err != nil {
			if errors.Is(err, errPromptSuperseded) {
				continue
			}
			if errors.Is(err, ErrInterrupted) {
				// Idle Ctrl+C clears current input buffer and returns prompt inline.
				_ = t.interrupts.HandleCtrlC()
				notice := "^C (input cleared; use exit() or Ctrl+D to quit)"
				t.inputMu.Lock()
				ai := t.inputMode == aiInput
				t.inputMu.Unlock()
				if ai {
					notice = "^C (input cleared; use Ctrl+D to quit or .mode js to enter JS)"
				}
				_ = t.consumer.Consume(WindowEvent{
					Type:   EventSystemNotice,
					Notice: notice,
				})
				continue
			}
			if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		}

		if classification.Kind == InputEmpty {
			continue
		}

		// No prompt is printed while executing; events stream directly into scrollback.
		var outcome SubmitOutcome
		var submitErr error
		intOutcome, _ := t.interrupts.RunWithInterrupt(
			ctx,
			t.cfg.InterruptCh,
			func(turnCtx context.Context) error {
				outcome, submitErr = t.cfg.Backend.Submit(turnCtx, SubmitRequest{
					Actor:          t.actor,
					Code:           code,
					FloorDepth:     0,
					Classification: classification,
					AlreadyEchoed:  t.interactive && t.cfg.Editor == nil,
				}, t.consumer.Consume)
				return submitErr
			},
			func() {
				_ = t.cfg.Backend.HardInterrupt()
			},
		)

		if intOutcome.HardDestroyed {
			notice := ""
			switch intOutcome.HardReason {
			case "second_ctrl_c":
				notice = "interrupted twice (Ctrl+C): window destroyed and previous variables were lost"
			case "grace_timeout":
				notice = "interrupted (Ctrl+C): runtime did not stop within grace period; window destroyed"
			case "root_canceled":
				// Graceful process/context shutdown; avoid misleading Ctrl+C message.
			default:
				notice = "interrupted (hard destroy): window closed and previous variables were lost"
			}
			if notice != "" {
				_ = t.consumer.Consume(WindowEvent{
					Type:   EventSystemNotice,
					Notice: notice,
				})
			}
		} else if outcome.SessionClosed {
			notice := "window closed and previous variables were lost"
			if intOutcome.SoftInterrupted {
				notice = "interrupted (Ctrl+C): window closed and previous variables were lost"
			}
			_ = t.consumer.Consume(WindowEvent{
				Type:   EventSystemNotice,
				Notice: notice,
			})
		} else if intOutcome.SoftInterrupted {
			_ = t.consumer.Consume(WindowEvent{
				Type:   EventSystemNotice,
				Notice: "interrupted (Ctrl+C): window and variables preserved",
			})
		}

		if submitErr != nil && !errors.Is(submitErr, context.Canceled) {
			_ = t.consumer.Consume(WindowEvent{
				Type:   EventSystemNotice,
				Notice: fmt.Sprintf("error: %v", submitErr),
			})
		}

		if outcome.Exit {
			t.exited = true
			t.lastExitCode = outcome.ExitCode
			return nil
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}

// PromptAsk prompts the user at a nested FloorDepth for `user.ask(question, { secret })`.
// When secret is true on an interactive TTY, terminal echo is disabled so secrets
// never appear in terminal scrollback or editor history.
func (t *TUI) PromptAsk(ctx context.Context, floorDepth int, question string, secret bool) (string, error) {
	return t.PromptAskFrom(ctx, "", floorDepth, question, secret)
}

// PromptAskFrom prompts the user at a nested FloorDepth, annotating AskPromptEvent
// with fromActor (such as "doro").
func (t *TUI) PromptAskFrom(ctx context.Context, fromActor string, floorDepth int, question string, secret bool) (string, error) {
	if floorDepth < 1 {
		floorDepth = 1
	}
	raw, _, err := t.PromptAnswer(ctx, fromActor, floorDepth, question, secret)
	return raw, err
}

// PromptAnswer keeps the original human text alongside its replay-safe JS.
func (t *TUI) PromptAnswer(ctx context.Context, fromActor string, floorDepth int, question string, secret bool) (string, InputClassification, error) {
	// Register before displaying the question: the first keystroke after
	// the announcement can still arrive at a detached readline.
	p, err := t.beginPrompt(ctx, !secret)
	if err != nil {
		return "", InputClassification{}, err
	}
	floorDepth = max(1, floorDepth)
	if err := t.announceAsk(fromActor, floorDepth, question, secret); err != nil {
		return "", InputClassification{}, err
	}
	if secret {
		raw, err := t.readSecretLine(ctx, t.renderer.FormatPrompt(t.actor, floorDepth))
		t.inputMu.Lock()
		defer t.inputMu.Unlock()
		if err := t.promptErrorLocked(ctx, p, err); err != nil {
			return "", InputClassification{}, err
		}
		return raw, InputClassification{}, nil
	}
	p.replyReady.Store(true)
	return t.readPrompt(ctx, p, floorDepth)
}

// PromptConfirmation reads the CLI's y/n decision literally in either mode.
func (t *TUI) PromptConfirmation(ctx context.Context, question string) (string, error) {
	p, err := t.beginPrompt(ctx, false)
	if err != nil {
		return "", err
	}
	if err := t.announceAsk("doro", 1, question, false); err != nil {
		return "", err
	}
	input := lineInput{prompt: p}
	raw, _, err := input.collect(ctx, t.editor, t.renderer.FormatPrompt(t.actor, 1), t.renderer.FormatContPrompt(t.actor, 1))
	t.inputMu.Lock()
	defer t.inputMu.Unlock()
	if err := t.promptErrorLocked(ctx, p, err); err != nil {
		return "", err
	}
	// Authorization decisions are neither JS submissions nor AI questions.
	return raw, nil
}

func (t *TUI) announceAsk(fromActor string, floorDepth int, question string, secret bool) error {
	if strings.TrimSpace(question) == "" {
		return nil
	}
	return t.consumer.Consume(WindowEvent{
		Type:       EventAskPrompt,
		Actor:      fromActor,
		FloorDepth: floorDepth,
		AskPrompt: &AskPromptEvent{
			FromActor: fromActor,
			Question:  question,
			Secret:    secret,
		},
	})
}

// PromptAskInput reads the human's answer at a nested FloorDepth without emitting
// an EventAskPrompt (useful when another layer such as JSONEventUserAsker already
// announced the question). Any Ctrl+C during nested prompting escalates through
// InterruptController so the root turn is soft-interrupted rather than throwing a
// catchable error inside the asking Agent.
func (t *TUI) PromptAskInput(ctx context.Context, floorDepth int, secret bool) (string, error) {
	raw, _, err := t.PromptAnswer(ctx, "", floorDepth, "", secret)
	return raw, err
}

func (t *TUI) readSecretLine(ctx context.Context, prompt string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if t.ownedEd {
		if f, ok := t.stdin.(*os.File); ok && IsTTYFile(f) {
			pw := t.stdout
			if t.plain {
				pw = t.stderr
			}
			if _, err := io.WriteString(pw, prompt); err != nil {
				return "", err
			}
			raw, err := term.ReadPassword(int(f.Fd()))
			_, _ = io.WriteString(pw, "\n")
			if err != nil {
				return "", err
			}
			return string(raw), nil
		}
	}
	// Fallback for injected LineEditors (e.g. auto.Pilot / tests) or non-TTY:
	// read a single line without adding to history.
	return t.editor.ReadLine(ctx, prompt)
}
