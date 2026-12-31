package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klarkxy/doro/internal/catalog"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

// Config configures the IPython-style scrolling TUI loop.
type Config struct {
	// Backend handles submitted turns and hard-interrupt escalation (required for Run).
	Backend console.WindowBackend
	// HasModel enables AI input in the interactive editor. Pipes always read JS.
	HasModel bool
	// Recipient optionally sets the initial active AI recipient (defaults to "doro").
	Recipient string
	// AvailableRecipients optionally returns the currently valid AI recipient names.
	// When nil and HasModel is true, only DefaultAgentRecipient ("doro") is valid.
	AvailableRecipients func() []string
	// RecipientValidator optionally validates whether an AI recipient is currently
	// available. When nil, AvailableRecipients / HasModel determines availability.
	RecipientValidator func(recipient string) (ok bool, reason string)
	// InitialMode optionally sets the startup interactive mode ("js" or "ai").
	// Defaults to JS when empty or when AI is unavailable.
	InitialMode string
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
	// Renderer optionally injects a shared *console.Renderer (e.g. shared with *window.Window
	// so `session.set({ fold, color })` updates both terminal output and Agent context).
	Renderer *console.Renderer
	// RenderConfig optionally customizes folding thresholds and inspect limits
	// when Renderer is nil.
	RenderConfig console.RenderConfig
	// SecretReader optionally supplies a protected non-echoing secret reader for
	// `user.ask(q, { secret: true })` (used in tests/wrappers without a real TTY).
	// When nil, PromptSecret uses term.ReadPassword on real TTYs and fails closed
	// with secrets.ErrSecretInputUnavailable on non-TTY streams.
	SecretReader func(ctx context.Context, prompt string) (string, error)
	// DiffProvider optionally supplies live current-task FileDiffs (e.g. from
	// WindowState.Tracker().ListChanges()) for `.diff [path]` inspection.
	DiffProvider func() []filediff.FileDiff
	// UndoHandler optionally handles `.undo [path]` directly; when nil, `.undo`
	// executes `await session.undo(...)` through Backend.
	UndoHandler func(ctx context.Context, path string) (string, error)
	// StartupNotices optionally emits lifecycle notices (such as archive
	// reconciliation banners) immediately when Run starts.
	StartupNotices []string
	// Completer optionally supplies a static capability-scoped Completer for
	// interactive Tab completion in JS mode.
	Completer *Completer
	// CompleterProvider optionally returns a fresh Completer dynamically on Tab
	// (reflecting mount changes, resets, and cold wakes). When nil and Backend
	// implements DiscoverySnapshot() *catalog.DiscoverySnapshot, TUI derives a
	// dynamic provider automatically.
	CompleterProvider func() *Completer
	// Participants optionally overrides the in-session multi-participant
	// controller (automatically derived from Backend when it implements
	// ParticipantController, such as *window.Window).
	Participants ParticipantController
	// Takeover optionally overrides the safe human takeover controller
	// (automatically derived from Backend when it implements TakeoverController).
	Takeover TakeoverController
}

type tuiDraftState struct {
	text   string
	cursor int
}

// TUI manages an IPython-style scrolling terminal session (no alt-screen, no
// fixed bottom input bar or status bar).
type TUI struct {
	cfg               Config
	actor             string
	stdin             io.Reader
	stdout            io.Writer
	stderr            io.Writer
	interactive       bool
	inputMode         inputMode
	recipient         string
	modeDrafts        map[string]tuiDraftState
	inputMu           sync.Mutex
	approvalPromptMu  sync.Mutex
	approvalPromptSem chan struct{}
	ttyReadSemMu      sync.Mutex
	ttyReadSem        chan struct{}
	draftMu           sync.Mutex
	queuedDraft       string
	queuedDraftCursor int
	promptGeneration  atomic.Pointer[inputPrompt]
	plain             bool
	color             bool
	ownedEd           bool
	editor            LineEditor
	renderer          *console.Renderer
	consumer          EventConsumer
	interrupts        *InterruptController
	exited            bool
	lastExitCode      int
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
		renderer = console.NewRenderer(stdout, renderCfg)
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

	completerProvider := cfg.CompleterProvider
	if completerProvider == nil && cfg.Completer == nil && cfg.Backend != nil {
		if dp, ok := cfg.Backend.(interface {
			DiscoverySnapshot() *catalog.DiscoverySnapshot
		}); ok {
			completerProvider = func() *Completer {
				return CapabilityCompleter(dp.DiscoverySnapshot())
			}
		}
	}

	ed := cfg.Editor
	ownedEd := false
	if ed == nil {
		ownedEd = true
		if !plain && interactive {
			ed = NewReadlineEditor(ReadlineConfig{
				Writer:            stdout,
				Color:             color,
				Completer:         cfg.Completer,
				CompleterProvider: completerProvider,
			})
		} else {
			showPrompt := interactive
			if cfg.ShowPrompt != nil {
				showPrompt = *cfg.ShowPrompt
			}
			ed = NewReaderEditor(stdin, stderr, showPrompt, cfg.InterruptCh)
		}
	} else if re, ok := ed.(*ReadlineEditor); ok && !re.hasCompleter() {
		if completerProvider != nil {
			re.SetCompleterProvider(completerProvider)
		} else if cfg.Completer != nil {
			re.SetCompleter(cfg.Completer)
		}
	}

	grace := cfg.InterruptGrace
	if grace == 0 {
		grace = mode.DefaultInterruptGrace
	} else if grace < 0 {
		grace = 0
	}

	recipient := console.NormalizeRecipient(cfg.Recipient)
	var initialMode inputMode
	if !plain {
		initialMode = jsInput
		if strings.EqualFold(strings.TrimSpace(cfg.InitialMode), "ai") && cfg.HasModel {
			initialMode = aiInput
		}
	}
	if tc, ok := consumer.(*TUIConsumer); ok {
		tc.SetInteractiveHints(!plain)
		tc.SetDraftPreserver(ed)
	}

	ui := &TUI{
		cfg:               cfg,
		inputMode:         initialMode,
		recipient:         recipient,
		modeDrafts:        make(map[string]tuiDraftState),
		approvalPromptSem: make(chan struct{}, 1),
		ttyReadSem:        make(chan struct{}, 1),
		queuedDraftCursor: -1,
		actor:             actor,
		stdin:             stdin,
		stdout:            stdout,
		stderr:            stderr,
		interactive:       interactive,
		plain:             plain,
		color:             color,
		ownedEd:           ownedEd,
		editor:            ed,
		renderer:          renderer,
		consumer:          consumer,
		interrupts:        NewInterruptController(grace),
	}
	if ui.inputMode == aiInput {
		if ok, _ := ui.validateRecipientLocked(ui.recipient); !ok {
			ui.inputMode = jsInput
		}
	}
	return ui
}

// InputMode returns the active interactive input mode ("JS", "AI", or "" in plain mode).
func (t *TUI) InputMode() string {
	t.inputMu.Lock()
	defer t.inputMu.Unlock()
	return string(t.inputMode)
}

// ActiveRecipient returns the active AI recipient name (defaults to "doro").
func (t *TUI) ActiveRecipient() string {
	t.inputMu.Lock()
	defer t.inputMu.Unlock()
	return console.NormalizeRecipient(t.recipient)
}

// SetRecipient switches the active AI recipient after validating availability.
// Invalid/unavailable recipients return an error without rerouting or touching drafts.
func (t *TUI) SetRecipient(name string) error {
	target := strings.TrimSpace(name)
	t.inputMu.Lock()
	defer t.inputMu.Unlock()
	if ok, reason := t.validateRecipientLocked(target); !ok {
		return fmt.Errorf("recipient %q unavailable: %s", target, reason)
	}
	t.recipient = target
	if pc := t.participantController(); pc != nil {
		_ = pc.SetDefaultRecipient(target)
	}
	return nil
}

// ModeDraft returns the preserved draft text and cursor for the given mode ("JS"/"AI")
// and recipient (ignored for JS).
func (t *TUI) ModeDraft(mode, recipient string) (string, int) {
	t.inputMu.Lock()
	defer t.inputMu.Unlock()
	m := inputMode(strings.ToUpper(strings.TrimSpace(mode)))
	st, ok := t.modeDrafts[draftSlotKey(m, recipient)]
	if !ok {
		return "", -1
	}
	return st.text, st.cursor
}

func draftSlotKey(mode inputMode, recipient string) string {
	if mode == aiInput {
		return "AI:" + console.NormalizeRecipient(recipient)
	}
	return "JS"
}

func (t *TUI) saveDraftLocked(mode inputMode, recipient, text string, cursor int) {
	if mode == "" {
		return
	}
	if t.modeDrafts == nil {
		t.modeDrafts = make(map[string]tuiDraftState)
	}
	key := draftSlotKey(mode, recipient)
	if text == "" {
		delete(t.modeDrafts, key)
		return
	}
	t.modeDrafts[key] = tuiDraftState{text: text, cursor: cursor}
}

func (t *TUI) takeDraftLocked(mode inputMode, recipient string) (string, int) {
	if mode == "" || t.modeDrafts == nil {
		return "", -1
	}
	key := draftSlotKey(mode, recipient)
	st, ok := t.modeDrafts[key]
	if !ok {
		return "", -1
	}
	delete(t.modeDrafts, key)
	return st.text, st.cursor
}

func (t *TUI) validateRecipientLocked(recipient string) (bool, string) {
	name := strings.TrimSpace(recipient)
	if name == "" {
		return false, "未指定收件人"
	}
	if t.cfg.RecipientValidator != nil {
		if !t.cfg.HasModel {
			return false, "未配置模型"
		}
		ok, reason := t.cfg.RecipientValidator(name)
		if !ok && strings.TrimSpace(reason) == "" {
			reason = "收件人不可用"
		}
		return ok, reason
	}
	if t.cfg.AvailableRecipients != nil {
		if !t.cfg.HasModel {
			return false, "未配置模型"
		}
		avail := t.cfg.AvailableRecipients()
		if !slices.Contains(avail, name) {
			return false, "不在当前可用收件人列表中"
		}
		return true, ""
	}
	if pc := t.participantController(); pc != nil {
		return pc.ValidateRecipient(name)
	}
	if !t.cfg.HasModel {
		return false, "未配置模型"
	}
	if name != console.DefaultAgentRecipient {
		return false, "未找到该收件人"
	}
	return true, ""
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

// Renderer returns the underlying *console.Renderer (for session.show(n) and session.set({ fold })).
func (t *TUI) Renderer() *console.Renderer {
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

	for _, notice := range t.cfg.StartupNotices {
		if strings.TrimSpace(notice) == "" {
			continue
		}
		if err := t.consumer.Consume(console.WindowEvent{
			Type:   console.EventSystemNotice,
			Notice: notice,
		}); err != nil {
			return err
		}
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
				_ = t.consumer.Consume(console.WindowEvent{
					Type:   console.EventSystemNotice,
					Notice: notice,
				})
				continue
			}
			if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		}

		if classification.Kind == console.InputEmpty {
			continue
		}

		// No prompt is printed while executing; events stream directly into scrollback.
		var outcome console.SubmitOutcome
		var submitErr error
		var softRevoked atomic.Int64
		var softTakeoverCalled atomic.Bool
		intOutcome, _ := t.interrupts.RunWithInterruptHooks(
			ctx,
			t.cfg.InterruptCh,
			func(turnCtx context.Context) error {
				outcome, submitErr = t.cfg.Backend.Submit(turnCtx, console.SubmitRequest{
					Actor:          t.actor,
					Code:           code,
					FloorDepth:     0,
					Classification: classification,
					AlreadyEchoed:  t.interactive && t.cfg.Editor == nil,
				}, t.consumer.Consume)
				return submitErr
			},
			func() {
				// Trigger safe takeover immediately on 1st Ctrl+C so pending
				// parent and cross-task subagent approvals are revoked and
				// subsequent Agent dispatches stop without waiting (#463).
				if rt, ok := t.cfg.Backend.(interface{ RequestTakeover() (bool, int) }); ok {
					_, rev := rt.RequestTakeover()
					softRevoked.Add(int64(rev))
				}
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
				_ = t.consumer.Consume(console.WindowEvent{
					Type:   console.EventSystemNotice,
					Notice: notice,
				})
			}
		} else if outcome.SessionClosed {
			notice := "window closed and previous variables were lost"
			if intOutcome.SoftInterrupted {
				notice = "interrupted (Ctrl+C): window closed and previous variables were lost"
			}
			_ = t.consumer.Consume(console.WindowEvent{
				Type:   console.EventSystemNotice,
				Notice: notice,
			})
		} else if intOutcome.SoftInterrupted {
			var revokedTotal int
			var takeoverSideEffects []string
			if tc := t.takeoverController(); tc != nil && softTakeoverCalled.CompareAndSwap(false, true) {
				tCtx, tCancel := context.WithTimeout(ctx, 2*time.Second)
				_, _, _, _, postRevoked, _, effects := tc.TakeoverStatus(tCtx)
				tCancel()
				revokedTotal = int(softRevoked.Load()) + postRevoked
				takeoverSideEffects = effects
			} else {
				revokedTotal = int(softRevoked.Load())
			}
			notice := "interrupted (Ctrl+C): window and variables preserved"
			if revokedTotal > 0 {
				notice += fmt.Sprintf("；已撤销 %d 项待审批", revokedTotal)
			}
			if len(takeoverSideEffects) > 0 {
				notice += "；中断前已发生外部变更：" + strings.Join(takeoverSideEffects, ", ")
			} else if diffs := t.currentDiffs(); len(diffs) > 0 {
				var paths []string
				for _, d := range diffs {
					paths = append(paths, fmt.Sprintf("%s (%s)", d.Path, d.ChangeType))
				}
				notice += "；中断前已发生外部变更：" + strings.Join(paths, ", ")
			}
			if running := t.runningSubagentSummaries(); len(running) > 0 {
				notice += "；仍在运行的后台子任务：" + strings.Join(running, ", ")
			}
			_ = t.consumer.Consume(console.WindowEvent{
				Type:   console.EventSystemNotice,
				Notice: notice,
			})
		}

		if submitErr != nil && !errors.Is(submitErr, context.Canceled) {
			_ = t.consumer.Consume(console.WindowEvent{
				Type:   console.EventSystemNotice,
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

// PromptAskFrom prompts the user at a nested FloorDepth, annotating console.AskPromptEvent
// with fromActor (such as "doro").
func (t *TUI) PromptAskFrom(ctx context.Context, fromActor string, floorDepth int, question string, secret bool) (string, error) {
	if floorDepth < 1 {
		floorDepth = 1
	}
	raw, _, err := t.PromptAnswer(ctx, fromActor, floorDepth, question, secret)
	return raw, err
}

// PromptAnswer keeps the original human text alongside its replay-safe JS.
func (t *TUI) PromptAnswer(ctx context.Context, fromActor string, floorDepth int, question string, secret bool) (string, console.InputClassification, error) {
	// Register before displaying the question: the first keystroke after
	// the announcement can still arrive at a detached readline.
	p, err := t.beginPrompt(ctx, !secret)
	if err != nil {
		return "", console.InputClassification{}, err
	}
	floorDepth = max(1, floorDepth)
	if secret {
		announce := func() error {
			return t.announceAsk(fromActor, floorDepth, question, true)
		}
		raw, err := t.readSecretLineWithBanner(ctx, p, t.renderer.FormatPrompt(t.actor, floorDepth), announce)
		t.inputMu.Lock()
		defer t.inputMu.Unlock()
		if err := t.promptErrorLocked(ctx, p, err); err != nil {
			return "", console.InputClassification{}, err
		}
		return raw, console.InputClassification{}, nil
	}
	if err := t.announceAsk(fromActor, floorDepth, question, false); err != nil {
		return "", console.InputClassification{}, err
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

// PromptViewLine reads a single line for terminal Deep View ask_view form
// prompts without mutating JS/AI history or interpreting dot commands.
func (t *TUI) PromptViewLine(ctx context.Context, prompt string) (string, error) {
	p, err := t.beginPrompt(ctx, false)
	if err != nil {
		return "", err
	}
	input := lineInput{prompt: p, first: true, noHistory: true}
	readCtx := context.WithValue(ctx, lineInputKey{}, &input)
	raw, err := t.editor.ReadLine(readCtx, prompt)
	t.inputMu.Lock()
	defer t.inputMu.Unlock()
	if err := t.promptErrorLocked(ctx, p, err); err != nil {
		return "", err
	}
	return raw, nil
}

func (t *TUI) announceAsk(fromActor string, floorDepth int, question string, secret bool) error {
	if strings.TrimSpace(question) == "" {
		return nil
	}
	return t.consumer.Consume(console.WindowEvent{
		Type:       console.EventAskPrompt,
		Actor:      fromActor,
		FloorDepth: floorDepth,
		AskPrompt: &console.AskPromptEvent{
			FromActor: fromActor,
			Question:  question,
			Secret:    secret,
		},
	})
}

// PromptAskInput reads the human's answer at a nested FloorDepth without emitting
// an console.EventAskPrompt (useful when another layer such as JSONEventUserAsker already
// announced the question). Any Ctrl+C during nested prompting escalates through
// InterruptController so the root turn is soft-interrupted rather than throwing a
// catchable error inside the asking Agent.
func (t *TUI) PromptAskInput(ctx context.Context, floorDepth int, secret bool) (string, error) {
	raw, _, err := t.PromptAnswer(ctx, "", floorDepth, "", secret)
	return raw, err
}

// SetQueuedDraft stores a user draft to prefill into the next top-level prompt
// (never submitted automatically and never cleared by confirmation prompts).
func (t *TUI) SetQueuedDraft(text string) {
	t.SetQueuedDraftWithCursor(text, -1)
}

// SetQueuedDraftWithCursor stores a user draft and explicit cursor position
// (cell index; negative places the cursor at the end of the draft).
func (t *TUI) SetQueuedDraftWithCursor(text string, cursor int) {
	t.draftMu.Lock()
	t.queuedDraft = text
	t.queuedDraftCursor = cursor
	t.draftMu.Unlock()
}

// QueuedDraft returns the currently preserved top-level user draft.
func (t *TUI) QueuedDraft() string {
	t.draftMu.Lock()
	defer t.draftMu.Unlock()
	return t.queuedDraft
}

func (t *TUI) takeQueuedDraft() (string, int) {
	t.draftMu.Lock()
	defer t.draftMu.Unlock()
	text, cur := t.queuedDraft, t.queuedDraftCursor
	t.queuedDraft, t.queuedDraftCursor = "", -1
	return text, cur
}

func (t *TUI) restoreQueuedDraftIfEmpty(text string, cursor int) {
	if text == "" {
		return
	}
	t.draftMu.Lock()
	if t.queuedDraft == "" {
		t.queuedDraft = text
		t.queuedDraftCursor = cursor
	}
	t.draftMu.Unlock()
}

func (t *TUI) snapshotActiveDraft() {
	if ed, ok := t.editor.(interface{ ActiveDraft() (string, int, bool) }); ok {
		if text, cur, active := ed.ActiveDraft(); active && text != "" {
			t.draftMu.Lock()
			if t.queuedDraft == "" {
				t.queuedDraft = text
				t.queuedDraftCursor = cur
			}
			t.draftMu.Unlock()
		}
	}
}

// EmitReconcileReport renders a disk/archive reconciliation notice cleanly
// through the active EventConsumer (respecting NO_COLOR / PlainMode).
func (t *TUI) EmitReconcileReport(rep *host.ReconcileReport) error {
	msg := FormatReconcileReport(rep)
	if msg == "" {
		return nil
	}
	return t.consumer.Consume(console.WindowEvent{
		Type:   console.EventSystemNotice,
		Notice: msg,
	})
}

func (t *TUI) currentDiffs() []filediff.FileDiff {
	if t.cfg.DiffProvider != nil {
		return t.cfg.DiffProvider()
	}
	if prov, ok := t.consumer.(interface{ LatestDiffs() []filediff.FileDiff }); ok {
		return prov.LatestDiffs()
	}
	return nil
}

func (t *TUI) renderDiffCommand(floorDepth int, filterPath string) error {
	diffs := t.currentDiffs()
	theme := t.renderer.Theme()
	if t.plain {
		theme = console.DefaultTheme(false)
	}
	rendered := FormatUnifiedDiffView(diffs, filterPath, floorDepth, theme)
	return t.writeAppendOnlyBlock(rendered)
}

// ProjectedTranscript returns an immutable snapshot of the consumed event
// stream for read-only inspection or append-only recall.
func (t *TUI) ProjectedTranscript() console.ProjectedTranscript {
	if prov, ok := t.consumer.(interface {
		ProjectedTranscript() console.ProjectedTranscript
	}); ok {
		return prov.ProjectedTranscript()
	}
	return console.ProjectedTranscript{}
}

func (t *TUI) writeAppendOnlyBlock(rendered string) error {
	if rendered == "" {
		return nil
	}
	if t.plain {
		_, err := io.WriteString(t.stdout, rendered+"\n")
		return err
	}
	return t.renderer.WriteLine(rendered)
}

func (t *TUI) recallTheme() console.Theme {
	if t.plain {
		return console.DefaultTheme(false)
	}
	return t.renderer.Theme()
}

// RecallTrace appends either the full execution trace overview (target == "")
// or a specific step's read-only detail (target == "<1-based step>" / "_<n>" / "<call_id>")
// at the bottom of scrollback without rewriting prior output or re-running code.
func (t *TUI) RecallTrace(target string, floorDepth int) error {
	tr := t.ProjectedTranscript()
	target = strings.TrimSpace(target)
	if target == "" {
		return t.writeAppendOnlyBlock(FormatTraceSummary(tr, floorDepth, t.recallTheme()))
	}
	var execEntries []console.ProjectedEntry
	for _, e := range tr.Entries {
		if e.Kind == console.EntryExecution && e.Execution != nil {
			execEntries = append(execEntries, e)
		}
	}
	matchedIdx := -1
	if n, err := strconv.Atoi(target); err == nil && n >= 1 && n <= len(execEntries) {
		matchedIdx = n - 1
	} else {
		for i, e := range execEntries {
			if e.Attribution.CallID == target || e.ID == target ||
				(e.Execution.VMResultIndex > 0 && fmt.Sprintf("_%d", e.Execution.VMResultIndex) == target) {
				matchedIdx = i
				break
			}
		}
	}
	if matchedIdx < 0 {
		msg := console.FloorIndent(floorDepth) + wrapTheme(t.recallTheme(), t.recallTheme().SystemNotice,
			fmt.Sprintf("no trace step matching %q (recorded steps: %d)", target, len(execEntries)))
		return t.writeAppendOnlyBlock(msg)
	}
	return t.writeAppendOnlyBlock(FormatTraceStepDetail(execEntries[matchedIdx], matchedIdx+1, t.renderer, floorDepth))
}

// RecallFailures appends all recorded JS execution errors and command/test
// failure summaries cleanly at the bottom of scrollback.
func (t *TUI) RecallFailures(floorDepth int) error {
	tr := t.ProjectedTranscript()
	var cmdFailures []CommandFailureSummary
	if t.consumer != nil {
		cmdFailures = t.consumer.Summary().CommandFailures
	}
	return t.writeAppendOnlyBlock(FormatFailureRecall(tr.Failures, cmdFailures, tr.Entries, floorDepth, t.recallTheme()))
}

// RecallReceipts appends cumulative action receipts and file changes cleanly
// at the bottom of scrollback.
func (t *TUI) RecallReceipts(floorDepth int) error {
	var sums []receipts.TurnSummary
	if t.consumer != nil {
		sums = t.consumer.Summary().Receipts
	}
	diffs := t.currentDiffs()
	return t.writeAppendOnlyBlock(FormatReceiptsOverview(sums, diffs, floorDepth, t.recallTheme()))
}

func (t *TUI) acquireTTYReadLock(ctx context.Context) (func(), error) {
	if ed, ok := t.editor.(*ReadlineEditor); ok && ed != nil {
		if err := ed.acquireTerminal(ctx); err != nil {
			return nil, err
		}
		return ed.releaseTerminal, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	t.ttyReadSemMu.Lock()
	if t.ttyReadSem == nil {
		t.ttyReadSem = make(chan struct{}, 1)
	}
	sem := t.ttyReadSem
	t.ttyReadSemMu.Unlock()

	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	default:
	}
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (t *TUI) withTerminalReadLock(ctx context.Context, fn func() (string, error)) (string, error) {
	release, err := t.acquireTTYReadLock(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	return fn()
}

func (t *TUI) readSecretLineWithBanner(ctx context.Context, p *inputPrompt, prompt string, announce func() error) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if t.cfg.SecretReader != nil {
		if announce != nil {
			if err := announce(); err != nil {
				return "", err
			}
		}
		return t.cfg.SecretReader(ctx, prompt)
	}
	if f, ok := t.hasExclusiveTTYSecretAccess(); ok {
		pw := t.stdout
		if t.plain {
			pw = t.stderr
		}
		return t.withTerminalReadLock(ctx, func() (string, error) {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			if p != nil && t.promptGeneration.Load() != p {
				return "", errPromptSuperseded
			}
			return readTTYPasswordWithBanner(ctx, f, pw, prompt, announce)
		})
	}
	if t.ownedEd {
		// Fail closed when exclusive non-echoing TTY ownership is unavailable
		// (non-TTY pipe, redirected stdout / ReaderEditor, or PlainMode) (#412).
		return "", fmt.Errorf("%w (tui): non-interactive or shared stdin cannot read secret without echo", secrets.ErrSecretInputUnavailable)
	}
	// Fallback only when a caller/test explicitly injected a custom LineEditor
	// (e.g. auto.Pilot or ReaderEditor in unit tests): read without adding to history.
	if announce != nil {
		if err := announce(); err != nil {
			return "", err
		}
	}
	return t.editor.ReadLine(ctx, prompt)
}
