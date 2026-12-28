package window

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/mode"
)

const (
	internalWindowModuleName     = "doro/window"
	internalWindowDoroModuleName = "doro/window-doro"
)

const (
	askSentinelUndefined = "__doro_ask_undefined__"
	askSentinelTurnVar   = "__doro_ask_turn_var__"
)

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

	// Renderer optionally shares the active *console.Renderer (pass the same instance
	// into tui.Config{Renderer: r}) so `session.set({ fold, color })` updates both
	// terminal screen rendering and Agent context identically.
	Renderer *console.Renderer

	// Read-only metadata surfaced by `session.status()`.
	WorkDir           string
	Presets           []string
	Capabilities      []string
	RegisteredModules []string
	TrustMode         bool

	// HostBridge and HostSessionControl attach the Window directly to a host.Manager
	// logical session so Window and host.Manager execute on the exact same *mode.Session.
	// Both must be provided together (setting only one is rejected by New).
	HostBridge         *HostBridge
	HostSessionControl *host.SessionControl

	// SaveFileFunc authorizes and performs disk writes for `session.save(file)`
	// (e.g., via PathGuardedSaveFileFunc(guard)). When nil, `session.save` is NOT
	// mounted on `session` so zero-module / untrusted windows cannot write disk.
	SaveFileFunc func(ctx context.Context, path string, content []byte) (string, error)

	// OnSessionReady optionally runs additional host-level bootstrap code on every
	// newly created or reset *mode.Session (such as coding preset globals `$`, `cd`,
	// `pwd`, `glob`, `process`) immediately after `session`/`user`/`doro` are mounted.
	OnSessionReady func(ctx context.Context, sess *mode.Session) error
}

var nextWindowID atomic.Uint64

// Window coordinates a persistent JS session, its shared PublicRecord, the
// `session`/`user`/`doro` global objects, comment-only `doro.ask` syntax sugar,
// and implements console.WindowBackend.
type Window struct {
	id       uint64
	cfg      Config
	renderer *console.Renderer
	record   *PublicRecord
	user     *UserParticipant
	doro     *DoroParticipant

	// submitMu serializes top-level Window.Submit calls (non-blocking TryLock -> ErrBusy)
	// so activeEmit, activeCancel, and per-turn state never interleave or race.
	submitMu sync.Mutex

	mu             sync.RWMutex
	sessionID      string
	activeModules  []string
	vmGeneration   int
	sess           *mode.Session
	noModelNoticed bool
	pendingAction  string // "", "reset", or "close"
	pendingSess    *mode.Session
	pendingSubID   uint64
	pendingAsync   *asyncAction
	closed         bool

	// Concurrent candidates must suppress only their own ready-hook turns.
	bootstrapping sync.Map // *mode.Session -> struct{}
	submitSeq     atomic.Uint64

	activeMu            sync.RWMutex
	activeEmit          func(console.WindowEvent) error
	activeCancel        context.CancelFunc
	activeTurnUsedDoro  bool
	activeExitRequested bool
	activeExitCode      int
	activeSubmitID      uint64
	inTopLevelSubmit    bool
	lastDoroReply       string
	hasLastDoroReply    bool
}

var _ console.WindowBackend = (*Window)(nil)

// New creates a Window, opens (or attaches via HostBridge to) its underlying
// *mode.Session with reentrant `user` floor support, and mounts frozen
// `session`, `user`, and (if configured) `doro` globals.
func New(cfg Config) (*Window, error) {
	if (cfg.HostSessionControl != nil) != (cfg.HostBridge != nil) {
		return nil, fmt.Errorf("%w: HostBridge and HostSessionControl must be provided together so Window executes on the exact same host-managed VM", mode.ErrInvalidArgument)
	}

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
		renderer = console.NewRenderer(nil, console.RenderConfig{
			Color:      false,
			HumanActor: humanActor,
		})
	}

	w := &Window{
		id:           nextWindowID.Add(1),
		cfg:          cfg,
		renderer:     renderer,
		record:       NewPublicRecord(renderer),
		vmGeneration: 1,
	}
	w.user = &UserParticipant{
		win:   w,
		name:  humanActor,
		asker: asker,
	}
	if cfg.Agent != nil && cfg.Agent.Client != nil {
		doro, err := newDoroParticipant(w, *cfg.Agent)
		if err != nil {
			return nil, err
		}
		if doro.Name() == humanActor {
			return nil, fmt.Errorf("%w: Agent.Name (%q) must differ from HumanActor (%q)", mode.ErrInvalidArgument, doro.Name(), humanActor)
		}
		w.doro = doro
	}

	if cfg.HostBridge != nil {
		view, err := cfg.HostSessionControl.Status()
		if err != nil {
			return nil, fmt.Errorf("%w: HostSessionControl.Status failed: %v", mode.ErrInvalidArgument, err)
		}
		ctrlKey := host.SessionKey{Namespace: view.Namespace, Name: view.Name}.Normalize()
		if ctrlKey != cfg.HostBridge.Key() {
			return nil, fmt.Errorf("%w: HostBridge key %q does not match HostSessionControl key %q",
				mode.ErrInvalidArgument, cfg.HostBridge.Key().String(), ctrlKey.String())
		}
		// The ready hook may start background callbacks as soon as we attach.
		w.sessionID = view.SessionID
		w.vmGeneration = view.VMGeneration
		if err := cfg.HostBridge.attachWindow(w); err != nil {
			return nil, err
		}
		// Seed PublicRecord with any prior persisted host history so `session.history()`,
		// `session.show(n)`, and `session.status().turn_count` stay continuous with host.
		if priorHist, histErr := cfg.HostSessionControl.History(0); histErr == nil && len(priorHist) > 0 {
			for _, h := range priorHist {
				actor := h.Participant
				if actor == "" {
					actor = humanActor
				}
				w.record.Append(PublicTurn{
					TurnSeq:      int64(h.Turn),
					Actor:        actor,
					Timestamp:    h.Timestamp,
					Code:         h.Code,
					IsHuman:      actor == humanActor,
					Status:       h.Status,
					HasResult:    h.HasResult,
					Result:       h.ResultSummary,
					ErrorMessage: h.ErrorMessage,
				})
			}
			// Mark pre-existing persisted host history as already seen so the first
			// doro.ask() does not dump all old archived turns into its prompt; they
			// remain queryable via session.history() and session.show(n).
			if w.doro != nil {
				w.doro.markSeen(w.record.LatestAppendedSeq(), false)
			}
		}
		return w, nil
	}

	if err := w.initStandaloneSession(false); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *Window) windowModuleExports(owner *statusVM) map[string]any {
	exports := map[string]any{
		"session": w.buildSessionExports(owner),
		"user":    w.buildUserExports(),
	}
	if w.doro != nil {
		exports["doro"] = w.buildDoroExports()
	}
	return exports
}

func (w *Window) createBootstrappedSession(baseOpts mode.Options, catalog windowCatalog, owner *statusVM) (*mode.Session, error) {
	opts := baseOpts
	if !slices.Contains(opts.ReentrantActors, w.user.Name()) {
		opts.ReentrantActors = append(slices.Clone(opts.ReentrantActors), w.user.Name())
	}
	baseOnTurn := opts.OnTurnEvent
	opts.OnTurnEvent = func(ev mode.TurnEvent) {
		if w.isBootstrapping(owner.sess) {
			return
		}
		w.onTurnEvent(ev)
		if baseOnTurn != nil {
			baseOnTurn(ev)
		}
	}
	baseOnExit := opts.OnExit
	opts.OnExit = func(code int) {
		w.recordExitRequest(code)
		if baseOnExit != nil {
			baseOnExit(code)
		}
	}
	opts.Modules = &windowOverlayRegistry{
		windowCatalog: catalog,
		base:          opts.Modules,
		name:          internalWindowModuleName,
		exports:       w.windowModuleExports(owner),
	}

	sess, err := mode.New(opts)
	if err != nil {
		return nil, fmt.Errorf("window: create session: %w", err)
	}
	owner.sess = sess
	if owner.sessionID == "" {
		owner.sessionID = sess.ID()
	}
	if err := w.bootstrapSession(sess); err != nil {
		_ = sess.Close()
		return nil, err
	}
	return sess, nil
}

func (w *Window) bootstrapSession(sess *mode.Session) error {
	// Mount frozen `session`, `user` (with native `_<turnSeq>` live-value wrapper
	// for `user.ask`), and optional `doro`. Native `_`, `_n`, `_error`, `help`,
	// `dir`, `sleep`, and `exit` are provided directly by mode.Session (#76).
	bootstrap := `(() => {
  const w = require("doro/window");

  const rawUser = w.user;
  const userObj = {
    name: rawUser.name,
    status: rawUser.status,
    ask: async function ask(question, opts) {
      const res = opts === undefined ? await rawUser.__askRaw(question) : await rawUser.__askRaw(question, opts);
      if (res && typeof res === "object") {
        if (res["` + askSentinelUndefined + `"] === true) {
          return undefined;
        }
        if (typeof res["` + askSentinelTurnVar + `"] === "string") {
          return globalThis[res["` + askSentinelTurnVar + `"]];
        }
      }
      return res;
    }
  };

  const defineRO = (name, val) => Object.defineProperty(globalThis, name, {
    value: Object.freeze(val), writable: false, enumerable: true, configurable: false
  });
  defineRO("session", w.session);
  defineRO("user", userObj);
  if (w.doro) defineRO("doro", w.doro);
})();`

	w.bootstrapping.Store(sess, struct{}{})
	defer w.bootstrapping.Delete(sess)

	if err := sess.Bootstrap(context.Background(), bootstrap); err != nil {
		return fmt.Errorf("window: mount globals: %w", err)
	}
	if w.cfg.OnSessionReady != nil {
		if err := w.cfg.OnSessionReady(context.Background(), sess); err != nil {
			return fmt.Errorf("window: session ready hook: %w", err)
		}
	}
	return nil
}

func (w *Window) isBootstrapping(sess *mode.Session) bool {
	_, ok := w.bootstrapping.Load(sess)
	return ok
}

func (w *Window) initStandaloneSession(incrementGen bool) error {
	return w.initStandaloneSessionFrom(nil, incrementGen)
}

func (w *Window) initStandaloneSessionFrom(expected *mode.Session, incrementGen bool) error {
	catalog := newWindowCatalog(w.cfg.ModeOptions)
	// Keep display-only configuration for standalone hosts without a registry.
	// When a registry exists, its public listing is authoritative, even if empty.
	if w.cfg.ModeOptions.Modules == nil {
		for _, name := range w.cfg.RegisteredModules {
			info := mode.ModuleInfo{Name: name, Kind: "native"}
			if _, visible := mode.VisibleModuleID(info, w.cfg.ModeOptions.Redact); visible && name != internalWindowModuleName && name != internalWindowDoroModuleName {
				catalog.native = append(catalog.native, name)
			}
		}
		slices.Sort(catalog.native)
		catalog.native = slices.Compact(catalog.native)
	}
	w.mu.RLock()
	old := w.sess
	owner := &statusVM{sessionID: w.sessionID, generation: w.vmGeneration, bridgeModules: catalog.native}
	w.mu.RUnlock()
	// A direct turn's goroutine may not start until after another reset won.
	if expected != nil && old != expected {
		return mode.ErrBusy
	}
	if incrementGen {
		owner.generation++
	}
	sess, err := w.createBootstrappedSession(w.cfg.ModeOptions, catalog, owner)
	if err != nil {
		return err
	}

	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		_ = sess.Close()
		return mode.ErrClosed
	}
	// A concurrent reset may have published a VM while this hook ran.
	// Never reuse its generation or close the newly published session.
	if w.sess != old {
		w.mu.Unlock()
		_ = sess.Close()
		return mode.ErrBusy
	}
	w.sess = sess
	w.activeModules = catalog.native
	w.sessionID = owner.sessionID
	w.vmGeneration = owner.generation
	if a := w.pendingAsync; a != nil && old != nil && a.resetFrom == old {
		w.finishAsyncLocked(a, nil)
	}
	w.mu.Unlock()

	if old != nil {
		_ = old.Close()
	}
	return nil
}

func (w *Window) recordExitRequest(code int) {
	w.activeMu.Lock()
	if w.inTopLevelSubmit {
		w.activeExitRequested = true
		w.activeExitCode = code
	}
	w.activeMu.Unlock()
}

func (w *Window) activeTurnExit() (bool, int) {
	w.activeMu.RLock()
	defer w.activeMu.RUnlock()
	return w.activeExitRequested, w.activeExitCode
}

// Session returns the current underlying *mode.Session.
func (w *Window) Session() *mode.Session {
	return w.currentSession()
}

func (w *Window) currentVMGeneration() int {
	_, generation := w.currentIdentity()
	return generation
}

func (w *Window) currentIdentity() (string, int) {
	id, gen, _ := w.publishedVM()
	return id, gen
}

// The bridge installs a VM during construction. Host publication may still
// roll back (for example on an archive deletion failure). Never treat a
// candidate as usable until the manager names that same physical VM.
func (w *Window) publishedVM() (string, int, *mode.Session) {
	w.mu.RLock()
	sessionID, vmGen, sess := w.sessionID, w.vmGeneration, w.sess
	ctrl := w.cfg.HostSessionControl
	w.mu.RUnlock()
	if ctrl != nil {
		sess = w.cfg.HostBridge.CurrentSession()
		view, err := ctrl.Status()
		if err != nil {
			return sessionID, vmGen, nil
		}
		sessionID, vmGen = view.SessionID, view.VMGeneration
		if sess == nil || view.VMID != sess.ID() {
			return sessionID, vmGen, nil
		}
	}
	return sessionID, vmGen, sess
}

func (w *Window) currentSession() *mode.Session {
	if w.cfg.HostBridge != nil {
		return w.cfg.HostBridge.CurrentSession()
	}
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

// Renderer returns the shared *console.Renderer.
func (w *Window) Renderer() *console.Renderer {
	return w.renderer
}

// Closed reports whether the Window has been explicitly closed.
func (w *Window) Closed() bool {
	w.mu.RLock()
	closed := w.closed
	w.mu.RUnlock()
	return closed
}

// Close permanently closes the Window and its underlying *mode.Session.
func (w *Window) Close() error {
	w.mu.Lock()
	w.closed = true
	sess := w.sess
	w.sess = nil
	w.mu.Unlock()
	if w.cfg.HostBridge != nil {
		return w.cfg.HostBridge.CloseCurrentVMFor(w)
	}
	if sess != nil {
		return sess.Close()
	}
	return nil
}

// HardInterrupt immediately terminates the active *mode.Session VM (console.WindowBackend).
// Unless the Window itself was explicitly closed, the next Submit rebuilds a fresh VM
// (`vm_generation + 1`) so interactive TUI sessions can continue cleanly after Ctrl+C x2.
func (w *Window) HardInterrupt() error {
	if w.cfg.HostBridge != nil {
		return w.cfg.HostBridge.HardInterruptVMFor(w)
	}
	sess := w.currentSession()
	if sess != nil {
		return sess.Close()
	}
	return nil
}

func (w *Window) schedulePostTurnAction(sess *mode.Session, action string) {
	w.activeMu.RLock()
	subID := w.activeSubmitID
	inTop := w.inTopLevelSubmit
	w.activeMu.RUnlock()

	w.mu.Lock()
	w.pendingAction = action
	w.pendingSess = sess
	if inTop {
		w.pendingSubID = subID
	} else {
		w.pendingSubID = 0
	}
	w.mu.Unlock()
}

// Standalone resets of the same physical VM share a completion. The first
// publication releases all waiters, even if other ready hooks are still running.
type asyncAction struct {
	done      chan struct{}
	err       error // immutable after done closes
	resetFrom *mode.Session
	attempts  int
}

func (w *Window) finishAsyncLocked(a *asyncAction, err error) {
	if a.attempts == 0 {
		return
	}
	a.attempts--
	if err != nil && a.attempts > 0 {
		return // Another candidate can still succeed.
	}
	a.attempts = 0
	a.err = err
	if w.pendingAsync == a {
		w.pendingAsync = nil
	}
	close(a.done)
}

// onTurnEvent executes any post-turn reset/close scheduled by a direct
// `win.Session().Submit(...)` call outside `Window.Submit` immediately after
// that root turn ends so pending actions never leak into a later unrelated turn.
func (w *Window) onTurnEvent(ev mode.TurnEvent) {
	if ev.Kind != mode.TurnEventEnd || ev.FloorDepth != 0 {
		return
	}
	w.mu.Lock()
	if w.pendingAction == "" || w.pendingSubID != 0 {
		w.mu.Unlock()
		return
	}
	act, origin := w.pendingAction, w.pendingSess
	w.pendingAction = ""
	w.pendingSess = nil
	var resetFrom *mode.Session
	if act == "reset" && w.cfg.HostSessionControl == nil {
		if origin != w.sess {
			w.mu.Unlock()
			return
		}
		resetFrom = origin
	}
	a := w.pendingAsync
	if resetFrom == nil || a == nil || a.resetFrom != resetFrom {
		a = &asyncAction{done: make(chan struct{}), resetFrom: resetFrom}
		w.pendingAsync = a
	}
	a.attempts++
	w.mu.Unlock()

	go func() {
		var opErr error
		switch act {
		case "close":
			if w.cfg.HostSessionControl != nil {
				_, opErr = w.cfg.HostSessionControl.Close(context.Background())
			}
			if closeErr := w.Close(); closeErr != nil && opErr == nil {
				opErr = closeErr
			}
		case "reset":
			if w.cfg.HostSessionControl != nil {
				_, opErr = w.cfg.HostSessionControl.Reset(context.Background())
			} else {
				opErr = w.initStandaloneSessionFrom(resetFrom, true)
			}
		}
		w.mu.Lock()
		w.finishAsyncLocked(a, opErr)
		w.mu.Unlock()
	}()
}

func (w *Window) waitPendingAsyncAction(ctx context.Context) error {
	w.mu.RLock()
	a := w.pendingAsync
	w.mu.RUnlock()
	if a == nil {
		return nil
	}
	select {
	case <-a.done:
		return a.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *Window) pendingActionForSession(sess *mode.Session) string {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.pendingAction != "" && (w.pendingSess == nil || w.pendingSess == sess) {
		return w.pendingAction
	}
	return ""
}

func (w *Window) consumePendingAction(sess *mode.Session, subID uint64) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pendingAction != "" && w.pendingSubID == subID && (w.pendingSess == nil || w.pendingSess == sess) {
		act := w.pendingAction
		w.pendingAction = ""
		w.pendingSess = nil
		w.pendingSubID = 0
		return act
	}
	return ""
}

func (w *Window) setLastDirectDoroReply(text string) {
	w.activeMu.Lock()
	w.lastDoroReply = text
	w.hasLastDoroReply = true
	w.activeMu.Unlock()
}

func (w *Window) lastDirectDoroReply() (string, bool) {
	w.activeMu.RLock()
	defer w.activeMu.RUnlock()
	return w.lastDoroReply, w.hasLastDoroReply
}

// The context follows the borrowed floor. A direct Session.Submit may run
// while a Window.Submit is still announcing its input to a slow observer.
type submissionKey struct{}

func (w *Window) submission(ctx context.Context) console.SubmissionID {
	if id, ok := ctx.Value(submissionKey{}).(console.SubmissionID); ok && id.Window == w.id {
		return id
	}
	return console.SubmissionID{Window: w.id}
}

func (w *Window) getActiveEmit(ctx context.Context) func(console.WindowEvent) error {
	w.activeMu.RLock()
	defer w.activeMu.RUnlock()
	if id := w.submission(ctx); id.Number == 0 || id.Number != w.activeSubmitID {
		return nil
	}
	return w.activeEmit
}

// Tool ownership follows execution, even for doro.ask invoked directly on
// the physical session with no enclosing Window.Submit.
type toolKey struct{}
type toolOrigin struct {
	window uint64
	id     string
	done   <-chan struct{}
}

func (w *Window) markActiveTurnUsedDoroAsk() {
	w.activeMu.Lock()
	w.activeTurnUsedDoro = true
	w.activeMu.Unlock()
}

func (w *Window) checkPublished(sess *mode.Session) (*mode.Session, error) {
	if w.cfg.HostBridge != nil {
		if _, _, current := w.publishedVM(); current != sess {
			return nil, mode.ErrBusy
		}
	}
	return sess, nil
}

func (w *Window) ensureLiveSession(ctx context.Context) (*mode.Session, error) {
	if err := w.waitPendingAsyncAction(ctx); err != nil {
		return nil, err
	}
	if w.Closed() {
		return nil, mode.ErrClosed
	}
	sess := w.currentSession()
	if sess != nil && !sess.Closed() {
		return w.checkPublished(sess)
	}
	// If the underlying VM died (e.g. HardInterrupt or stuck self-destroy) while
	// the logical Window is still open, rebuild a fresh VM generation cleanly.
	if w.cfg.HostSessionControl != nil {
		if _, err := w.cfg.HostSessionControl.Reset(ctx); err != nil {
			return nil, err
		}
		sess = w.currentSession()
		if sess == nil || sess.Closed() {
			return nil, mode.ErrClosed
		}
		return w.checkPublished(sess)
	}
	if err := w.initStandaloneSession(true); err != nil {
		return nil, err
	}
	return w.currentSession(), nil
}

// ExecuteAgentTool executes one Agent `run_code` request through the Window's
// synchronized lifecycle, recording the turn in PublicRecord and synchronously
// applying any post-turn `session.reset()` or `session.close()` before returning.
// Intended for non-interactive frontends such as `doro -p` / `doro -p --json`.
func (w *Window) ExecuteAgentTool(ctx context.Context, req agent.ExecRequest) (agent.ExecResult, error) {
	if w.Closed() {
		return agent.ExecResult{
			Status:            agent.StatusCapabilityMissing,
			SessionClosed:     true,
			CapabilityMissing: true,
			Error: &agent.ToolError{
				Status:  agent.StatusCapabilityMissing,
				Code:    "no_session",
				Message: "no runtime window is attached",
			},
		}, agent.ErrCapabilityMissing
	}

	w.submitMu.Lock()
	defer w.submitMu.Unlock()

	if w.Closed() {
		return agent.ExecResult{
			Status:            agent.StatusCapabilityMissing,
			SessionClosed:     true,
			CapabilityMissing: true,
			Error: &agent.ToolError{
				Status:  agent.StatusCapabilityMissing,
				Code:    "no_session",
				Message: "no runtime window is attached",
			},
		}, agent.ErrCapabilityMissing
	}

	sess, err := w.ensureLiveSession(ctx)
	if err != nil {
		return agent.ExecResult{
			Status:        string(mode.StatusClosed),
			SessionClosed: true,
			Error: &agent.ToolError{
				Status:  string(mode.StatusClosed),
				Message: err.Error(),
			},
		}, err
	}

	subID := w.submitSeq.Add(1)
	ctx = context.WithValue(ctx, submissionKey{}, console.SubmissionID{Window: w.id, Number: subID})
	ctx = context.WithValue(ctx, toolKey{}, toolOrigin{window: w.id, id: req.CallID})
	w.activeMu.Lock()
	w.activeSubmitID = subID
	w.inTopLevelSubmit = true
	w.activeExitRequested = false
	w.activeExitCode = 0
	w.activeMu.Unlock()
	defer func() {
		w.activeMu.Lock()
		w.activeSubmitID = 0
		w.inTopLevelSubmit = false
		w.activeExitRequested = false
		w.activeExitCode = 0
		w.activeMu.Unlock()
	}()

	actor := "doro"
	if w.doro != nil && w.doro.Name() != "" {
		actor = w.doro.Name()
	}

	turnSeq := w.record.NextSeq()
	res, runErr := sess.Submit(ctx, mode.Request{
		MinTurnSeq: turnSeq,
		Actor:      actor,
		Code:       req.Code,
		Inputs:     req.Inputs,
		Timeout:    req.Timeout,
	})

	out := agent.ExecResult{
		SessionID:               res.SessionID,
		Index:                   res.TurnSeq,
		VMGeneration:            w.currentVMGeneration(),
		Status:                  string(res.Status),
		HasResult:               res.HasResult,
		Value:                   res.Value,
		Preview:                 res.Preview,
		Truncated:               res.Truncated,
		IsNull:                  res.IsNull,
		IsUndefined:             res.IsUndefined,
		Logs:                    res.Logs,
		LogsTruncated:           res.LogsTruncated,
		LogsDropped:             res.LogsDropped,
		BackgroundLogs:          res.BackgroundLogs,
		BackgroundLogsTruncated: res.BackgroundLogsTruncated,
		BackgroundLogsDropped:   res.BackgroundLogsDropped,
		BackgroundWarnings:      agent.BackgroundWarningsFrom(res),
		StatePartial:            res.StatePartial,
		SessionClosed:           res.SessionClosed || sess.Closed(),
	}
	var errMsg string
	if res.Error != nil {
		errMsg = res.Error.Message
		out.Error = &agent.ToolError{
			Status:   string(res.Error.Status),
			Message:  res.Error.Message,
			Filename: res.Error.Filename,
			Line:     res.Error.Line,
			Column:   res.Error.Column,
			Stack:    res.Error.Stack,
		}
	} else if runErr != nil {
		errMsg = runErr.Error()
		out.Error = &agent.ToolError{
			Status:  out.Status,
			Message: runErr.Error(),
		}
	}

	if len(res.BackgroundLogs) > 0 || res.BackgroundLogsTruncated {
		w.record.Append(PublicTurn{
			TurnSeq:        w.record.NextSeq(),
			Actor:          actor,
			Timestamp:      time.Now().UTC(),
			Status:         mode.StatusCompleted,
			Logs:           res.BackgroundLogs,
			LogsTruncated:  res.BackgroundLogsTruncated,
			LogsDropped:    res.BackgroundLogsDropped,
			BackgroundLogs: true,
		})
	}

	valueAvail := res.HasResult && !res.IsUndefined && res.TurnSeq > 0 && !out.SessionClosed
	turnSeq = w.record.Append(PublicTurn{
		BackgroundWarnings: out.BackgroundWarnings,

		TurnSeq:        turnSeq,
		VMSeq:          res.TurnSeq,
		Actor:          actor,
		Timestamp:      time.Now().UTC(),
		Code:           req.Code,
		IsHuman:        false,
		Status:         res.Status,
		HasResult:      res.HasResult,
		Result:         res.Value,
		IsUndefined:    res.IsUndefined,
		IsNull:         res.IsNull,
		Preview:        res.Preview,
		Truncated:      res.Truncated,
		ValueAvailable: valueAvail,
		Notice:         res.AppendSourceNotice(""),
		Logs:           res.Logs,
		LogsTruncated:  res.LogsTruncated,
		LogsDropped:    res.LogsDropped,
		Error:          out.Error,
		ErrorMessage:   errMsg,
	})
	out.BackgroundWarnings = w.record.toolWarnings(turnSeq)

	// If script called exit(code), close the window cleanly so subsequent tool steps
	// observe SessionClosed rather than continuing on an exited session.
	if exited, _ := w.activeTurnExit(); exited {
		if w.cfg.HostSessionControl != nil {
			_, _ = w.cfg.HostSessionControl.Close(context.Background())
		}
		_ = w.Close()
		out.SessionClosed = true
	}

	// Synchronously consume any post-turn session.reset() / session.close()
	// BEFORE returning so the next Agent tool step never races with VM teardown/rebuild.
	switch w.consumePendingAction(sess, subID) {
	case "close":
		if w.cfg.HostSessionControl != nil {
			_, _ = w.cfg.HostSessionControl.Close(context.Background())
		}
		_ = w.Close()
		out.SessionClosed = true
	case "reset":
		var resetErr error
		if w.cfg.HostSessionControl != nil {
			_, resetErr = w.cfg.HostSessionControl.Reset(context.Background())
		} else {
			resetErr = w.initStandaloneSession(true)
		}
		if resetErr != nil {
			out.Notice = fmt.Sprintf("window reset failed: %v", resetErr)
			out.SessionClosed = true
		} else {
			out.SessionRebuilt = true
			out.SessionClosed = false
			out.Index = 0
			out.VMGeneration = w.currentVMGeneration()
		}
	}

	out.ApplySourceWarnings(res)
	return out, runErr
}

// Submit executes one user turn (JS code or comment-only `doro.ask` sugar) and
// streams WindowEvents to emit, implementing console.WindowBackend.
// Concurrent top-level Submit calls return mode.ErrBusy immediately.
func (w *Window) Submit(ctx context.Context, req console.SubmitRequest, emit func(console.WindowEvent) error) (out console.SubmitOutcome, err error) {
	if w.Closed() {
		return console.SubmitOutcome{SessionClosed: true, Exit: true}, mode.ErrClosed
	}
	if !w.submitMu.TryLock() {
		return console.SubmitOutcome{}, mode.ErrBusy
	}
	defer w.submitMu.Unlock()

	if w.Closed() {
		return console.SubmitOutcome{SessionClosed: true, Exit: true}, mode.ErrClosed
	}

	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		actor = w.user.Name()
	}
	classification := req.Classification
	if classification.Kind == console.InputEmpty && strings.TrimSpace(req.Code) != "" {
		classification = console.ClassifyInput(req.Code)
	}
	if classification.Kind == console.InputEmpty {
		return console.SubmitOutcome{}, nil
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	subID := w.submitSeq.Add(1)
	id := console.SubmissionID{Window: w.id, Number: subID}
	defer func() {
		out.Submission = id
		var current *mode.Session
		out.SessionID, out.VMGeneration, current = w.publishedVM()
		// Comments can complete without rebuilding a dead VM. A host exit
		// only detaches the view and already reports its explicit outcome.
		if !out.Exit {
			out.SessionClosed = out.SessionClosed || current == nil || current.Closed()
		}
	}()
	runCtx = context.WithValue(runCtx, submissionKey{}, id)
	runCtx = context.WithValue(runCtx, toolKey{}, toolOrigin{})
	runCtx = context.WithValue(runCtx, agentInterruptKey{}, nil)
	var streamedText atomic.Bool
	wrappedEmit := emit
	if emit != nil {
		events := console.Subscribe(func(ev console.WindowEvent) error {
			ev.Submission = id
			if ev.Type == console.EventTextDelta && ev.Text != "" {
				streamedText.Store(true)
			}
			return emit(ev)
		})
		defer events.Detach()
		wrappedEmit = events.Emit
	}
	w.activeMu.Lock()
	w.activeEmit = wrappedEmit
	w.activeCancel = cancel
	w.activeTurnUsedDoro = false
	w.activeExitRequested = false
	w.activeExitCode = 0
	w.activeSubmitID = subID
	w.inTopLevelSubmit = true
	w.lastDoroReply = ""
	w.hasLastDoroReply = false
	w.activeMu.Unlock()
	defer func() {
		w.activeMu.Lock()
		w.activeEmit = nil
		w.activeCancel = nil
		w.activeTurnUsedDoro = false
		w.activeExitRequested = false
		w.activeExitCode = 0
		w.activeSubmitID = 0
		w.inTopLevelSubmit = false
		w.activeMu.Unlock()
	}()

	// Comment-only input: syntax sugar for `await doro.ask("...")`.
	if classification.Kind == console.InputCommentOnly {
		// Empty-body comments like `//` or `/**/` are silent no-ops like blank input.
		if strings.TrimSpace(classification.CommentText) == "" {
			return console.SubmitOutcome{}, nil
		}
		if w.doro == nil {
			w.mu.Lock()
			firstNotice := !w.noModelNoticed
			w.noModelNoticed = true
			w.mu.Unlock()
			if firstNotice && wrappedEmit != nil {
				_ = wrappedEmit(console.WindowEvent{
					Type:       console.EventSystemNotice,
					FloorDepth: req.FloorDepth,
					Notice:     "未配置模型，注释不会发给 Agent",
				})
			}
			return console.SubmitOutcome{}, nil
		}

		quoted, err := json.Marshal(classification.CommentText)
		if err != nil {
			return console.SubmitOutcome{}, err
		}
		execCode := fmt.Sprintf("await doro.ask(%s)", string(quoted))
		return w.executeHumanTurn(runCtx, actor, req.FloorDepth, req.Code, execCode, classification.CommentText, true, req.AlreadyEchoed, wrappedEmit, &streamedText)
	}

	return w.executeHumanTurn(runCtx, actor, req.FloorDepth, req.Code, req.Code, "", false, req.AlreadyEchoed, wrappedEmit, &streamedText)
}

func (w *Window) executeHumanTurn(
	ctx context.Context,
	actor string,
	floorDepth int,
	displayCode string,
	execCode string,
	commentText string,
	isCommentOnly bool,
	alreadyEchoed bool,
	emit func(console.WindowEvent) error,
	streamedText *atomic.Bool,
) (console.SubmitOutcome, error) {
	sess, err := w.ensureLiveSession(ctx)
	if err != nil {
		return console.SubmitOutcome{Exit: w.Closed()}, err
	}

	// Emit EventInput before execution so PlainMode and structured consumers
	// record human input consistently with interactive TTY echo.
	if emit != nil {
		_ = emit(console.WindowEvent{
			Type:          console.EventInput,
			Actor:         actor,
			FloorDepth:    floorDepth,
			Code:          displayCode,
			IsHuman:       true,
			IsCommentOnly: isCommentOnly,
			AlreadyEchoed: alreadyEchoed,
		})
	}

	// Reserve the single monotonic logical TurnSeq BEFORE executing so outer
	// human turns always precede any nested doro/user turns in PublicRecord.
	seq := w.record.NextSeq()
	res, runErr := sess.Submit(ctx, mode.Request{
		MinTurnSeq: seq,
		Actor:      actor,
		Code:       execCode,
	})
	if res.ExitRequested {
		w.recordExitRequest(res.ExitCode)
	}

	// mode natively binds `_` and `_<res.TurnSeq>` to the live untruncated JS value
	// for every completed turn with a result (single or multi-statement, including Preview).
	valueBound := res.HasResult && !res.IsUndefined && !res.SessionClosed && res.Error == nil && runErr == nil && res.TurnSeq > 0

	var toolErr *agent.ToolError
	if res.Error != nil {
		toolErr = &agent.ToolError{
			Status:   string(res.Error.Status),
			Message:  res.Error.Message,
			Filename: res.Error.Filename,
			Line:     res.Error.Line,
			Column:   res.Error.Column,
			Stack:    res.Error.Stack,
		}
	} else if runErr != nil {
		toolErr = &agent.ToolError{
			Status:  string(res.Status),
			Message: runErr.Error(),
		}
	}

	turn := PublicTurn{
		BackgroundWarnings: agent.BackgroundWarningsFrom(res),

		TurnSeq:        seq,
		VMSeq:          res.TurnSeq,
		Actor:          actor,
		FloorDepth:     floorDepth,
		Code:           displayCode,
		CommentText:    commentText,
		IsHuman:        true,
		IsCommentOnly:  isCommentOnly,
		Status:         res.Status,
		HasResult:      res.HasResult,
		Result:         res.Value,
		ValueAvailable: valueBound,
		IsNull:         res.IsNull,
		IsUndefined:    res.IsUndefined,
		Preview:        res.Preview,
		Truncated:      res.Truncated,
		Logs:           res.Logs,
		LogsTruncated:  res.LogsTruncated,
		LogsDropped:    res.LogsDropped,
		Error:          toolErr,
		Notice:         res.AppendSourceNotice(""),
	}
	if toolErr != nil {
		turn.ErrorMessage = toolErr.Message
	}
	seq = w.record.Append(turn)

	w.activeMu.RLock()
	usedDoro := w.activeTurnUsedDoro
	w.activeMu.RUnlock()
	if (isCommentOnly || usedDoro) && w.doro != nil && toolErr == nil {
		w.doro.markSeen(seq, turn.HasBackgroundWarnings())
	}

	if emit != nil {
		// Comment-only input (`// ...`) is rewritten to `await doro.ask("...")`,
		// where the Agent already streamed its final reply via EventTextDelta
		// (followed by EventTurnEnd). Suppress duplicate result rendering of
		// the returned answer string on success ONLY when non-empty text was
		// actually streamed, preserving visibility for non-streaming clients,
		// errors, logs, full history, and `_n`.
		didStream := streamedText != nil && streamedText.Load()
		suppressDuplicateResult := isCommentOnly && didStream && toolErr == nil && runErr == nil && res.Error == nil
		if !suppressDuplicateResult || len(res.Logs) > 0 || res.LogsTruncated || turn.Notice != "" || turn.HasBackgroundWarnings() {
			tr := &agent.ToolCallResultEvent{
				BackgroundWarnings: turn.BackgroundWarnings,

				Status:        string(res.Status),
				IsError:       toolErr != nil,
				HasResult:     res.HasResult && !suppressDuplicateResult,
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
				Error:         toolErr,
				Notice:        turn.Notice,
			}
			if suppressDuplicateResult {
				tr.Result = nil
				tr.Preview = false
				tr.Truncated = false
				tr.IsNull = false
				tr.IsUndefined = false
			}
			turnIdx := 0
			if valueBound {
				turnIdx = int(res.TurnSeq)
			}
			_ = emit(console.WindowEvent{
				Type:       console.EventToolCallResult,
				Actor:      actor,
				FloorDepth: floorDepth,
				TurnIndex:  turnIdx,
				ShowIndex:  int(seq),
				SourceCode: displayCode,
				ToolResult: tr,
			})
		}
	}

	// Surface and record any background timer logs / unhandled promise rejections.
	if len(res.BackgroundLogs) > 0 || res.BackgroundLogsTruncated || res.BackgroundLogsDropped > 0 {
		w.record.Append(PublicTurn{
			Actor:          actor,
			FloorDepth:     floorDepth,
			IsHuman:        true,
			Status:         mode.StatusCompleted,
			Logs:           res.BackgroundLogs,
			LogsTruncated:  res.BackgroundLogsTruncated,
			LogsDropped:    res.BackgroundLogsDropped,
			BackgroundLogs: true,
		})
		if emit != nil {
			_ = emit(console.WindowEvent{
				Type:       console.EventBackgroundLogs,
				Actor:      actor,
				FloorDepth: floorDepth,
				BackgroundLogs: &agent.BackgroundLogsEvent{
					Entries:   res.BackgroundLogs,
					Truncated: res.BackgroundLogsTruncated,
					Dropped:   res.BackgroundLogsDropped,
				},
			})
		}
	}

	// Execute any deferred post-turn `session.reset()` or `session.close()`,
	// or honor JS `exit(code?)` (which leaves the frontend without deleting host archive).
	w.activeMu.RLock()
	subID := w.activeSubmitID
	w.activeMu.RUnlock()
	pending := w.consumePendingAction(sess, subID)
	exited, exitCode := w.activeTurnExit()
	outcome := console.SubmitOutcome{
		TurnIndex:     int(seq),
		Exit:          exited,
		ExitCode:      exitCode,
		SessionClosed: res.SessionClosed || sess.Closed(),
	}

	switch pending {
	case "close":
		if w.cfg.HostSessionControl != nil {
			if _, err := w.cfg.HostSessionControl.Close(context.Background()); err != nil {
				return outcome, err
			}
		}
		_ = w.Close()
		outcome.SessionClosed = true
		outcome.Exit = true
	case "reset":
		// Per API.md:143 & CLI.md:71, session.reset() rebuilds the live VM
		// (`vm_generation + 1`) while preserving logical Session identity & PublicRecord.
		if w.cfg.HostSessionControl != nil {
			if _, err := w.cfg.HostSessionControl.Reset(context.Background()); err != nil {
				return outcome, err
			}
		} else {
			if err := w.initStandaloneSession(true); err != nil {
				return outcome, err
			}
		}
		outcome.SessionClosed = w.Closed()
	default:
		if exited {
			// `exit(code)` leaves the interactive frontend and detaches/closes the local
			// Window without deleting a Host-managed logical session's archive or live VM.
			if w.cfg.HostBridge != nil {
				w.mu.Lock()
				w.closed = true
				w.mu.Unlock()
				w.cfg.HostBridge.detachWindow(w)
				outcome.SessionClosed = false
			} else {
				_ = w.Close()
				outcome.SessionClosed = true
			}
			outcome.Exit = true
		}
	}

	return outcome, nil
}

// A nested user.ask can outlive its tool. Carry the owning Agent's cancel
// function through that tool's context so a late interrupt cannot target
// another invocation, even on the same session.
type agentInterruptKey struct{}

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
		agentCtx, cancelAgent := context.WithCancel(floorCtx)
		defer cancelAgent()
		agentCtx = context.WithValue(agentCtx, agentInterruptKey{}, cancelAgent)
		return d.runOnBorrowedFloor(agentCtx, sess, depth, question, w.getActiveEmit(floorCtx))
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
	sid, _ := w.currentIdentity()

	var interruptedExec <-chan struct{}
	value, err := sess.BorrowFloor(ctx, mode.BorrowOptions{TargetActor: u.Name()}, func(floorCtx context.Context) (any, error) {
		depth := sess.FloorDepth() - 1
		if depth < 1 {
			depth = 1
		}
		// BorrowFloor can detach this callback during the read. Capture the
		// owning submit and tool together while this borrow is still live.
		submission := w.submission(floorCtx)
		var cancel context.CancelFunc
		tool, _ := floorCtx.Value(toolKey{}).(toolOrigin)
		if tool.window != w.id {
			tool = toolOrigin{}
		}
		var emit func(console.WindowEvent) error
		if submission.Number != 0 {
			w.activeMu.RLock()
			if w.activeSubmitID != submission.Number {
				w.activeMu.RUnlock()
				return nil, context.Canceled
			}
			cancel, emit = w.activeCancel, w.activeEmit
			w.activeMu.RUnlock()
		}
		if err := floorCtx.Err(); err != nil {
			return nil, err
		}
		reply, err := u.asker(floorCtx, UserAskRequest{
			Submission: submission,
			SessionID:  sid,
			ToolCallID: tool.id,
			FromActor:  fromActor,
			FloorDepth: depth,
			Question:   question,
			Secret:     secret,
		})
		if err != nil {
			if errors.Is(err, console.ErrInterrupted) {
				interruptedExec = tool.done
				if cancel != nil {
					// Stop the outer evaluation first so JS cannot catch the
					// Agent's rejection. The session slot may then be reused.
					cancel()
				} else {
					// A direct Session.Submit has no window cancel function.
					// Its root TurnEventEnd takes w.mu before releasing the
					// slot, so it cannot be replaced between check and signal.
					w.mu.RLock()
					if w.sess == sess && floorCtx.Err() == nil {
						sess.InterruptAll()
					}
					w.mu.RUnlock()
				}
				// Cancellation of the outer evaluation can reach async host
				// calls later. Cancel this Agent before releasing the user
				// floor and letting a timed-out tool return to its loop.
				if cancelAgent, ok := floorCtx.Value(agentInterruptKey{}).(context.CancelFunc); ok {
					cancelAgent()
				}
				return nil, context.Canceled
			}
			return nil, err
		}
		// A responder may ignore cancellation and finish after the floor
		// has been detached. Never look up a newer submission's callbacks.
		valid := func() bool {
			if floorCtx.Err() != nil {
				return false
			}
			if submission.Number == 0 {
				return true
			}
			w.activeMu.RLock()
			defer w.activeMu.RUnlock()
			return w.activeSubmitID == submission.Number
		}
		if !valid() {
			return nil, context.Canceled
		}
		if reply.HasDirectValue || !reply.EvaluateAsJS {
			return reply.DirectValue, nil
		}

		// TUI semantics: comment-only reply -> string; JS expression/script -> live evaluated value!
		cls := console.ClassifyInput(reply.RawInput)
		if cls.Kind == console.InputCommentOnly {
			if reply.CommentText != nil {
				cls.CommentText = *reply.CommentText
			}
			seq := w.record.NextSeq()
			w.record.Append(PublicTurn{
				TurnSeq:        seq,
				Actor:          u.Name(),
				FloorDepth:     depth,
				Code:           reply.RawInput,
				CommentText:    cls.CommentText,
				IsHuman:        true,
				IsCommentOnly:  true,
				Status:         mode.StatusCompleted,
				HasResult:      true,
				Result:         cls.CommentText,
				ValueAvailable: false,
			})
			if emit != nil {
				_ = emit(console.WindowEvent{
					Type:          console.EventInput,
					Actor:         u.Name(),
					FloorDepth:    depth,
					Code:          reply.RawInput,
					IsHuman:       true,
					IsCommentOnly: true,
				})
			}
			return cls.CommentText, nil
		}
		if cls.Kind == console.InputEmpty {
			return "", nil
		}

		if emit != nil {
			_ = emit(console.WindowEvent{
				Type:       console.EventInput,
				Actor:      u.Name(),
				FloorDepth: depth,
				Code:       reply.RawInput,
				IsHuman:    true,
			})
		}

		if !valid() {
			return nil, context.Canceled
		}
		// Execute reply verbatim on the borrowed `user` floor. mode natively binds
		// `_<res.TurnSeq>` to the exact live JS value (even for multi-statement scripts,
		// Map/Set/functions/circular objects, or >64 KiB strings that trigger Preview).
		seq := w.record.NextSeq()
		res, subErr := sess.Submit(floorCtx, mode.Request{
			MinTurnSeq: seq,
			Actor:      u.Name(),
			Code:       reply.RawInput,
		})
		if res.ExitRequested {
			w.recordExitRequest(res.ExitCode)
		}

		valueBound := res.HasResult && !res.IsUndefined && !res.SessionClosed && res.Error == nil && subErr == nil && res.TurnSeq > 0

		var toolErr *agent.ToolError
		if res.Error != nil {
			toolErr = &agent.ToolError{
				Status:   string(res.Error.Status),
				Message:  res.Error.Message,
				Filename: res.Error.Filename,
				Line:     res.Error.Line,
				Column:   res.Error.Column,
				Stack:    res.Error.Stack,
			}
		} else if subErr != nil {
			toolErr = &agent.ToolError{
				Status:  string(res.Status),
				Message: subErr.Error(),
			}
		}

		notice := res.AppendSourceNotice("")
		warnings := agent.BackgroundWarningsFrom(res)
		w.record.Append(PublicTurn{
			BackgroundWarnings: warnings,

			TurnSeq:        seq,
			VMSeq:          res.TurnSeq,
			Actor:          u.Name(),
			Notice:         notice,
			FloorDepth:     depth,
			Code:           reply.RawInput,
			IsHuman:        true,
			Status:         res.Status,
			HasResult:      res.HasResult,
			Result:         res.Value,
			ValueAvailable: valueBound,
			IsNull:         res.IsNull,
			IsUndefined:    res.IsUndefined,
			Preview:        res.Preview,
			Truncated:      res.Truncated,
			Logs:           res.Logs,
			LogsTruncated:  res.LogsTruncated,
			LogsDropped:    res.LogsDropped,
			Error:          toolErr,
		})

		if emit != nil {
			turnIdx := 0
			if valueBound {
				turnIdx = int(res.TurnSeq)
			}
			_ = emit(console.WindowEvent{
				Type:       console.EventToolCallResult,
				Actor:      u.Name(),
				FloorDepth: depth,
				TurnIndex:  turnIdx,
				ShowIndex:  int(seq),
				SourceCode: reply.RawInput,
				ToolResult: &agent.ToolCallResultEvent{
					BackgroundWarnings: warnings,

					Status:        string(res.Status),
					IsError:       toolErr != nil,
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
					Error:         toolErr,
					Notice:        notice,
				},
			})
		}

		if len(res.BackgroundLogs) > 0 || res.BackgroundLogsTruncated || res.BackgroundLogsDropped > 0 {
			w.record.Append(PublicTurn{
				Actor:          u.Name(),
				FloorDepth:     depth,
				IsHuman:        true,
				Status:         mode.StatusCompleted,
				Logs:           res.BackgroundLogs,
				LogsTruncated:  res.BackgroundLogsTruncated,
				LogsDropped:    res.BackgroundLogsDropped,
				BackgroundLogs: true,
			})
			if emit != nil {
				_ = emit(console.WindowEvent{
					Type:       console.EventBackgroundLogs,
					Actor:      u.Name(),
					FloorDepth: depth,
					BackgroundLogs: &agent.BackgroundLogsEvent{
						Entries:   res.BackgroundLogs,
						Truncated: res.BackgroundLogsTruncated,
						Dropped:   res.BackgroundLogsDropped,
					},
				})
			}
		}

		if subErr != nil {
			return nil, subErr
		}
		if res.Error != nil {
			return nil, fmt.Errorf("user.ask reply %s: %s", res.Error.Status, res.Error.Message)
		}
		if res.ExitRequested {
			return nil, mode.ErrClosed
		}
		if res.SessionClosed {
			return nil, mode.ErrClosed
		}
		if !res.HasResult || res.IsUndefined {
			return map[string]any{askSentinelUndefined: true}, nil
		}
		if res.TurnSeq > 0 {
			return map[string]any{askSentinelTurnVar: "_" + strconv.FormatInt(res.TurnSeq, 10)}, nil
		}
		return res.Value, nil
	})
	// The asking JS must finish aborting before its try/catch can see a
	// rejection. Release the user floor first: the tool cannot finish while
	// that frame is borrowed, and waiting inside it can exhaust interrupt
	// grace and destroy a responsive window.
	if interruptedExec != nil {
		timer := time.NewTimer(2 * time.Second)
		select {
		case <-interruptedExec:
		case <-timer.C:
		}
		timer.Stop()
	}
	return value, err
}

type windowOverlayRegistry struct {
	windowCatalog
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

func (o *windowOverlayRegistry) LoadSourceWithOrigin(virtualPath string) ([]byte, string, error) {
	return mode.LoadSourceWithOrigin(o.base, virtualPath)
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
