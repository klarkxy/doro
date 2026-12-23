package window

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/tui"
	"github.com/klarkxy/doro/mode"
)

const internalWindowModuleName = "doro/window"

// Config configures a Window coordinating `session`, `user`, and optional `doro`
// participants over a persistent *mode.Session.
type Config struct {
	// HumanActor is the human participant's name (defaults to "user").
	HumanActor string
	// UserAsker handles `user.ask(question, opts?)` for the active frontend.
	// Defaults to UnattendedUserAsker("unattended") when nil.
	UserAsker UserAsker

	// Agent optionally attaches the `doro` Agent participant. When Agent == nil or
	// Agent.Client == nil, the window runs in pure REPL mode and comment-only input
	// is a no-op with a one-time notice ("未配置模型").
	Agent *DoroConfig

	// ModeOptions configures the underlying *mode.Session (ReentrantActors always
	// includes HumanActor so `user -> doro -> user.ask` nesting works).
	ModeOptions mode.Options

	// Renderer optionally shares the active *tui.Renderer so `session.set({ fold })`
	// and Agent context folding match the terminal screen identically.
	Renderer *tui.Renderer

	// Read-only metadata surfaced by `session.status()`.
	WorkDir           string
	Presets           []string
	RegisteredModules []string
	TrustMode         bool

	// HostSessionControl optionally bridges `session.archive()`, `session.restore()`,
	// `session.reset()`, and `session.close()` to an owning *host.Manager.
	HostSessionControl *host.SessionControl

	// SaveFileFunc optionally overrides disk writes for `session.save(file)`
	// (e.g., to apply pathguard policies or capture saved output in tests).
	SaveFileFunc func(path string, content []byte) (string, error)
}

// Window coordinates a persistent JS session, its shared PublicRecord, the
// `session`/`user`/`doro` global objects, comment-only `doro.ask` syntax sugar,
// and implements tui.WindowBackend.
type Window struct {
	cfg      Config
	renderer *tui.Renderer
	record   *PublicRecord
	user     *UserParticipant
	doro     *DoroParticipant

	mu             sync.RWMutex
	sess           *mode.Session
	noModelNoticed bool
	pendingReset   bool
	pendingClose   bool
	closed         bool

	emitMu     sync.RWMutex
	activeEmit func(tui.WindowEvent) error
}

var _ tui.WindowBackend = (*Window)(nil)

// New creates a Window, opens its underlying *mode.Session with reentrant `user`
// floor support, and mounts `session`, `user`, and (if configured) `doro` globals.
func New(cfg Config) (*Window, error) {
	humanActor := strings.TrimSpace(cfg.HumanActor)
	if humanActor == "" {
		humanActor = "user"
	}
	cfg.HumanActor = humanActor

	asker := cfg.UserAsker
	if asker == nil {
		asker = UnattendedUserAsker("unattended")
	}

	renderer := cfg.Renderer
	if renderer == nil {
		renderer = tui.NewRenderer(nil, tui.RenderConfig{
			Color:      false,
			HumanActor: humanActor,
		})
	}

	w := &Window{
		cfg:      cfg,
		renderer: renderer,
		record:   NewPublicRecord(renderer),
	}
	w.user = &UserParticipant{
		win:   w,
		name:  humanActor,
		asker: asker,
	}
	if cfg.Agent != nil && cfg.Agent.Client != nil {
		w.doro = newDoroParticipant(w, *cfg.Agent)
	}

	if err := w.initSession(); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *Window) initSession() error {
	opts := w.cfg.ModeOptions
	if !slices.Contains(opts.ReentrantActors, w.user.Name()) {
		opts.ReentrantActors = append(slices.Clone(opts.ReentrantActors), w.user.Name())
	}

	exports := map[string]any{
		"session": w.buildSessionExports(),
		"user":    w.buildUserExports(),
	}
	if w.doro != nil {
		exports["doro"] = w.buildDoroExports()
	}
	opts.Modules = &windowOverlayRegistry{
		base:    opts.Modules,
		name:    internalWindowModuleName,
		exports: exports,
	}

	sess, err := mode.New(opts)
	if err != nil {
		return fmt.Errorf("window: create session: %w", err)
	}

	// Mount `session`, `user`, and (if configured) `doro` as immutable frozen globals.
	bootstrap := `(() => {
  const w = require("doro/window");
  const defineRO = (name, val) => Object.defineProperty(globalThis, name, {
    value: Object.freeze(val), writable: false, enumerable: true, configurable: false
  });
  defineRO("session", w.session);
  defineRO("user", w.user);
  if (w.doro) defineRO("doro", w.doro);
})();`
	if _, err := sess.Submit(context.Background(), mode.Request{
		Actor: w.user.Name(),
		Code:  bootstrap,
	}); err != nil {
		_ = sess.Close()
		return fmt.Errorf("window: mount globals: %w", err)
	}

	w.mu.Lock()
	old := w.sess
	w.sess = sess
	w.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	return nil
}

// Session returns the current underlying *mode.Session.
func (w *Window) Session() *mode.Session {
	return w.currentSession()
}

func (w *Window) currentSession() *mode.Session {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.sess
}

// Record returns the shared append-only PublicRecord.
func (w *Window) Record() *PublicRecord {
	return w.record
}

// User returns the human Participant.
func (w *Window) User() *UserParticipant {
	return w.user
}

// Doro returns the Agent Participant (nil in pure REPL mode without a model).
func (w *Window) Doro() *DoroParticipant {
	return w.doro
}

// Renderer returns the shared *tui.Renderer.
func (w *Window) Renderer() *tui.Renderer {
	return w.renderer
}

// Closed reports whether the Window has been closed.
func (w *Window) Closed() bool {
	w.mu.RLock()
	closed := w.closed
	sess := w.sess
	w.mu.RUnlock()
	return closed || sess == nil || sess.Closed()
}

// Close closes the underlying *mode.Session.
func (w *Window) Close() error {
	w.mu.Lock()
	w.closed = true
	sess := w.sess
	w.sess = nil
	w.mu.Unlock()
	if sess != nil {
		return sess.Close()
	}
	return nil
}

// HardInterrupt closes the current *mode.Session immediately (tui.WindowBackend).
func (w *Window) HardInterrupt() error {
	sess := w.currentSession()
	if sess != nil {
		return sess.Close()
	}
	return nil
}

func (w *Window) schedulePostTurnReset() {
	w.mu.Lock()
	w.pendingReset = true
	w.mu.Unlock()
}

func (w *Window) schedulePostTurnClose() {
	w.mu.Lock()
	w.pendingClose = true
	w.mu.Unlock()
}

func (w *Window) setActiveEmit(emit func(tui.WindowEvent) error) func() {
	w.emitMu.Lock()
	prev := w.activeEmit
	w.activeEmit = emit
	w.emitMu.Unlock()
	return func() {
		w.emitMu.Lock()
		w.activeEmit = prev
		w.emitMu.Unlock()
	}
}

func (w *Window) getActiveEmit() func(tui.WindowEvent) error {
	w.emitMu.RLock()
	defer w.emitMu.RUnlock()
	return w.activeEmit
}

// Submit executes one user turn (JS code or comment-only `doro.ask` sugar) and
// streams WindowEvents to emit, implementing tui.WindowBackend.
func (w *Window) Submit(ctx context.Context, req tui.SubmitRequest, emit func(tui.WindowEvent) error) (tui.SubmitOutcome, error) {
	if w.Closed() {
		return tui.SubmitOutcome{SessionClosed: true}, mode.ErrClosed
	}

	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		actor = w.user.Name()
	}
	classification := req.Classification
	if classification.Kind == tui.InputEmpty && strings.TrimSpace(req.Code) != "" {
		classification = tui.ClassifyInput(req.Code)
	}
	if classification.Kind == tui.InputEmpty {
		return tui.SubmitOutcome{}, nil
	}

	restoreEmit := w.setActiveEmit(emit)
	defer restoreEmit()

	// Comment-only input: syntax sugar for `await doro.ask("...")`.
	if classification.Kind == tui.InputCommentOnly {
		if w.doro == nil {
			w.mu.Lock()
			firstNotice := !w.noModelNoticed
			w.noModelNoticed = true
			w.mu.Unlock()
			if firstNotice && emit != nil {
				_ = emit(tui.WindowEvent{
					Type:       tui.EventSystemNotice,
					FloorDepth: req.FloorDepth,
					Notice:     "未配置模型，注释不会发给 Agent",
				})
			}
			return tui.SubmitOutcome{}, nil
		}

		// Record the human's comment turn as a public turn? Note: the originating
		// turn's final result is doro's answer, stored in `_n` and PublicRecord!
		quoted, err := json.Marshal(classification.CommentText)
		if err != nil {
			return tui.SubmitOutcome{}, err
		}
		execCode := fmt.Sprintf("await doro.ask(%s)", string(quoted))
		return w.executeHumanTurn(ctx, actor, req.FloorDepth, req.Code, execCode, true, emit)
	}

	return w.executeHumanTurn(ctx, actor, req.FloorDepth, req.Code, req.Code, false, emit)
}

func (w *Window) executeHumanTurn(
	ctx context.Context,
	actor string,
	floorDepth int,
	displayCode string,
	execCode string,
	isCommentOnly bool,
	emit func(tui.WindowEvent) error,
) (tui.SubmitOutcome, error) {
	sess := w.currentSession()
	if sess == nil || sess.Closed() {
		return tui.SubmitOutcome{SessionClosed: true}, mode.ErrClosed
	}

	res, runErr := sess.Submit(ctx, mode.Request{
		Actor: actor,
		Code:  execCode,
	})

	turn := PublicTurn{
		Actor:         actor,
		FloorDepth:    floorDepth,
		Code:          displayCode,
		IsHuman:       true,
		IsCommentOnly: isCommentOnly,
		Status:        res.Status,
		HasResult:     res.HasResult,
		Result:        res.Value,
		IsNull:        res.IsNull,
		IsUndefined:   res.IsUndefined,
		Preview:       res.Preview,
		Truncated:     res.Truncated,
		Logs:          res.Logs,
	}
	if res.Error != nil {
		turn.ErrorMessage = res.Error.Message
	} else if runErr != nil {
		turn.ErrorMessage = runErr.Error()
	}
	seq := w.record.Append(turn)
	if isCommentOnly && w.doro != nil {
		w.doro.markSeen(seq)
	}

	if res.HasResult && !res.IsUndefined && !res.Preview && !res.SessionClosed {
		w.storeTurnResultBinding(ctx, actor, seq, res.Value)
	}

	if emit != nil {
		tr := &agent.ToolCallResultEvent{
			Status:        string(res.Status),
			IsError:       res.Error != nil || runErr != nil,
			HasResult:     res.HasResult,
			Result:        res.Value,
			Preview:       res.Preview,
			Truncated:     res.Truncated,
			IsNull:        res.IsNull,
			IsUndefined:   res.IsUndefined,
			Logs:          res.Logs,
			LogsTruncated: res.LogsTruncated,
			LogsDropped:   res.LogsDropped,
			StatePartial:  res.StatePartial,
			SessionClosed: res.SessionClosed || sess.Closed(),
		}
		if res.Error != nil {
			tr.Error = &agent.ToolError{
				Status:   string(res.Error.Status),
				Message:  res.Error.Message,
				Filename: res.Error.Filename,
				Line:     res.Error.Line,
				Column:   res.Error.Column,
				Stack:    res.Error.Stack,
			}
		} else if runErr != nil {
			tr.Error = &agent.ToolError{
				Status:  string(res.Status),
				Message: runErr.Error(),
			}
		}
		_ = emit(tui.WindowEvent{
			Type:       tui.EventToolCallResult,
			Actor:      actor,
			FloorDepth: floorDepth,
			TurnIndex:  int(seq),
			SourceCode: displayCode,
			ToolResult: tr,
		})
	}

	// Execute any deferred post-turn `session.reset()` or `session.close()`.
	w.mu.Lock()
	doReset := w.pendingReset
	doClose := w.pendingClose
	w.pendingReset = false
	w.pendingClose = false
	w.mu.Unlock()

	outcome := tui.SubmitOutcome{
		TurnIndex:     int(seq),
		SessionClosed: res.SessionClosed || sess.Closed(),
	}

	if doClose {
		_ = w.Close()
		outcome.SessionClosed = true
		outcome.Exit = true
	} else if doReset {
		w.record.Reset()
		if w.doro != nil {
			w.doro.resetForSessionReset()
		}
		if err := w.initSession(); err != nil {
			return outcome, err
		}
		outcome.SessionClosed = false
	}

	return outcome, nil
}

// storeTurnResultBinding exposes the turn's result as global `_n` (and `_` if
// not yet overwritten by user code) so both human and Agent can immediately
// process folded results or `doro.ask()` replies in subsequent JS turns.
func (w *Window) storeTurnResultBinding(ctx context.Context, actor string, seq int64, val any) {
	sess := w.currentSession()
	if sess == nil || sess.Closed() || seq <= 0 {
		return
	}
	if ctx != nil && ctx.Err() != nil {
		return
	}
	code := "globalThis._" + strconv.FormatInt(seq, 10) + " = inputs.v; if (!globalThis.__doro_user_set_underscore) { globalThis._ = inputs.v; }"
	_, _ = sess.Submit(ctx, mode.Request{
		Actor:  actor,
		Code:   code,
		Inputs: map[string]any{"v": val},
	})
}

func (w *Window) borrowForAgent(ctx context.Context, d *DoroParticipant, question string) (any, error) {
	sess := w.currentSession()
	if sess == nil || sess.Closed() {
		return nil, mode.ErrClosed
	}
	return sess.BorrowFloor(ctx, mode.BorrowOptions{TargetActor: d.Name()}, func(floorCtx context.Context) (any, error) {
		depth := sess.FloorDepth() - 1
		if depth < 1 {
			depth = 1
		}
		return d.runOnBorrowedFloor(floorCtx, depth, question, w.getActiveEmit())
	})
}

func (w *Window) askUser(ctx context.Context, u *UserParticipant, question string, secret bool) (any, error) {
	sess := w.currentSession()
	if sess == nil || sess.Closed() {
		return nil, mode.ErrClosed
	}
	fromActor := ""
	if top, ok := sess.FloorTop(); ok {
		fromActor = top.Actor
	}
	return sess.BorrowFloor(ctx, mode.BorrowOptions{TargetActor: u.Name()}, func(floorCtx context.Context) (any, error) {
		depth := sess.FloorDepth() - 1
		if depth < 1 {
			depth = 1
		}
		reply, err := u.asker(floorCtx, UserAskRequest{
			FromActor:  fromActor,
			FloorDepth: depth,
			Question:   question,
			Secret:     secret,
		})
		if err != nil {
			return nil, err
		}
		if reply.HasDirectValue || !reply.EvaluateAsJS {
			return reply.DirectValue, nil
		}

		// TUI semantics: comment-only reply -> string; JS expression -> evaluated value!
		cls := tui.ClassifyInput(reply.RawInput)
		if cls.Kind == tui.InputCommentOnly {
			if !secret {
				w.record.Append(PublicTurn{
					Actor:         u.Name(),
					FloorDepth:    depth,
					Code:          reply.RawInput,
					IsHuman:       true,
					IsCommentOnly: true,
					Status:        mode.StatusCompleted,
					HasResult:     true,
					Result:        cls.CommentText,
				})
			}
			return cls.CommentText, nil
		}
		if cls.Kind == tui.InputEmpty {
			return "", nil
		}

		res, subErr := sess.Submit(floorCtx, mode.Request{
			Actor: u.Name(),
			Code:  reply.RawInput,
		})
		if !secret {
			turn := PublicTurn{
				Actor:       u.Name(),
				FloorDepth:  depth,
				Code:        reply.RawInput,
				IsHuman:     true,
				Status:      res.Status,
				HasResult:   res.HasResult,
				Result:      res.Value,
				IsNull:      res.IsNull,
				IsUndefined: res.IsUndefined,
				Preview:     res.Preview,
				Truncated:   res.Truncated,
				Logs:        res.Logs,
			}
			if res.Error != nil {
				turn.ErrorMessage = res.Error.Message
			} else if subErr != nil {
				turn.ErrorMessage = subErr.Error()
			}
			seq := w.record.Append(turn)
			if res.HasResult && !res.IsUndefined && !res.Preview && !res.SessionClosed {
				w.storeTurnResultBinding(floorCtx, u.Name(), seq, res.Value)
			}
		}
		if subErr != nil {
			return nil, subErr
		}
		return res.Value, nil
	})
}

type windowOverlayRegistry struct {
	base    mode.ModuleRegistry
	name    string
	exports map[string]any
}

func (o *windowOverlayRegistry) LookupNative(name string) (*mode.NativeModule, bool) {
	if name == o.name {
		return &mode.NativeModule{
			Name:    o.name,
			Exports: o.exports,
		}, true
	}
	if o.base != nil {
		return o.base.LookupNative(name)
	}
	return nil, false
}

func (o *windowOverlayRegistry) LoadSource(virtualPath string) ([]byte, error) {
	if o.base != nil {
		return o.base.LoadSource(virtualPath)
	}
	return nil, mode.ErrModuleNotFound
}

func (o *windowOverlayRegistry) ListNative() []string {
	var names []string
	if o.base != nil {
		names = append(names, o.base.ListNative()...)
	}
	slices.Sort(names)
	return names
}
