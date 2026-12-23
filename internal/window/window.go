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
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/tui"
	"github.com/klarkxy/doro/mode"
)

const internalWindowModuleName = "doro/window"

const (
	askSentinelUndefined = "__doro_ask_undefined__"
	askSentinelSlotKey   = "__doro_ask_slot__"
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

	// Renderer optionally shares the active *tui.Renderer (pass the same instance
	// into tui.Config{Renderer: r}) so `session.set({ fold, color })` updates both
	// terminal screen rendering and Agent context identically.
	Renderer *tui.Renderer

	// Read-only metadata surfaced by `session.status()`.
	WorkDir           string
	Presets           []string
	Capabilities      []string
	RegisteredModules []string
	TrustMode         bool

	// HostBridge and HostSessionControl attach the Window directly to a host.Manager
	// logical session so Window and host.Manager execute on the exact same *mode.Session.
	// Setting HostSessionControl without HostBridge is rejected by New.
	HostBridge         *HostBridge
	HostSessionControl *host.SessionControl

	// SaveFileFunc authorizes and performs disk writes for `session.save(file)`
	// (e.g., via PathGuardedSaveFileFunc(guard)). When nil, `session.save` is NOT
	// mounted on `session` so zero-module / untrusted windows cannot write disk.
	SaveFileFunc func(ctx context.Context, path string, content []byte) (string, error)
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

	// submitMu serializes top-level Window.Submit calls (non-blocking TryLock -> ErrBusy)
	// so activeEmit, activeCancel, and per-turn state never interleave or race.
	submitMu sync.Mutex

	mu             sync.RWMutex
	sessionID      string
	vmGeneration   int
	sess           *mode.Session
	noModelNoticed bool
	pendingAction  string // "", "reset", or "close"
	pendingSess    *mode.Session
	pendingSubID   uint64
	closed         bool

	internalSubmitDepth atomic.Int32
	askSlotSeq          atomic.Int64
	submitSeq           atomic.Uint64

	activeMu           sync.RWMutex
	activeEmit         func(tui.WindowEvent) error
	activeCancel       context.CancelFunc
	activeToolCallID   string
	activeExecDone     <-chan struct{}
	activeTurnUsedDoro bool
	activeSubmitID     uint64
	inTopLevelSubmit   bool
	lastDoroReply      string
	hasLastDoroReply   bool
}

var _ tui.WindowBackend = (*Window)(nil)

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
		renderer = tui.NewRenderer(nil, tui.RenderConfig{
			Color:      false,
			HumanActor: humanActor,
		})
	}

	w := &Window{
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
		if err := cfg.HostBridge.attachWindow(w); err != nil {
			return nil, err
		}
		if cfg.HostSessionControl != nil {
			if view, err := cfg.HostSessionControl.Status(); err == nil {
				w.sessionID = view.SessionID
				w.vmGeneration = view.VMGeneration
			}
		} else if s := cfg.HostBridge.CurrentSession(); s != nil {
			w.sessionID = s.ID()
		}
		return w, nil
	}

	if err := w.initStandaloneSession(false); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *Window) windowModuleExports() map[string]any {
	exports := map[string]any{
		"session": w.buildSessionExports(),
		"user":    w.buildUserExports(),
	}
	if w.doro != nil {
		exports["doro"] = w.buildDoroExports()
	}
	return exports
}

func (w *Window) createBootstrappedSession(baseOpts mode.Options) (*mode.Session, error) {
	opts := baseOpts
	if !slices.Contains(opts.ReentrantActors, w.user.Name()) {
		opts.ReentrantActors = append(slices.Clone(opts.ReentrantActors), w.user.Name())
	}
	baseOnTurn := opts.OnTurnEvent
	opts.OnTurnEvent = func(ev mode.TurnEvent) {
		if w.isInternalSubmitActive() {
			return
		}
		w.onTurnEvent(ev)
		if baseOnTurn != nil {
			baseOnTurn(ev)
		}
	}
	opts.Modules = &windowOverlayRegistry{
		base:    opts.Modules,
		name:    internalWindowModuleName,
		exports: w.windowModuleExports(),
	}

	sess, err := mode.New(opts)
	if err != nil {
		return nil, fmt.Errorf("window: create session: %w", err)
	}
	if err := w.bootstrapSession(sess); err != nil {
		_ = sess.Close()
		return nil, err
	}
	return sess, nil
}

func (w *Window) bootstrapSession(sess *mode.Session) error {
	// Mount frozen `session`, `user`, optional `doro`, private capture helpers
	// (in a non-enumerable hidden binding), live `_` user-write tracking accessor,
	// `user.ask` live-slot wrapper, and `session.restore` top-level binding writer.
	bootstrap := `(() => {
  const w = require("doro/window");
  const baselineGlobals = new Set(Object.getOwnPropertyNames(globalThis));
  const slots = new Map();
  let underscoreVal = undefined;
  let underscoreUserSet = false;
  let underscoreInternal = false;

  const isValidIdent = (s) => typeof s === "string" && /^[A-Za-z_$][A-Za-z0-9_$]*$/.test(s);

  const underscoreGetter = function () { return underscoreVal; };
  const underscoreSetter = function (v) {
    underscoreVal = v;
    if (!underscoreInternal) {
      underscoreUserSet = true;
    }
  };

  const installUnderscore = () => {
    const desc = Object.getOwnPropertyDescriptor(globalThis, "_");
    if (desc && !desc.configurable) return;
    Object.defineProperty(globalThis, "_", {
      enumerable: true,
      configurable: true,
      get: underscoreGetter,
      set: underscoreSetter
    });
  };
  installUnderscore();

  const setUnderscoreIfAllowed = (val) => {
    if (underscoreUserSet) return;
    const desc = Object.getOwnPropertyDescriptor(globalThis, "_");
    // Only write if our exact accessor is still installed; const/let/var _ replaces it.
    if (!desc || desc.get !== underscoreGetter || desc.set !== underscoreSetter) {
      underscoreUserSet = true;
      return;
    }
    underscoreInternal = true;
    try {
      globalThis._ = val;
    } catch {
      underscoreUserSet = true;
    } finally {
      underscoreInternal = false;
    }
  };

  const bindTurnValue = (seq, val) => {
    if (val !== undefined) {
      try {
        globalThis["_" + seq] = val;
      } catch {
        // Ignore if user previously declared const _<seq> as read-only.
      }
      setUnderscoreIfAllowed(val);
    }
    return val;
  };

  const captureSlot = (slotID, val) => {
    slots.set(slotID, val);
    return val;
  };

  const consumeSlot = (slotID) => {
    const v = slots.get(slotID);
    slots.delete(slotID);
    return v;
  };

  const inspectSlots = () => {
    const out = [];
    for (const name of Object.getOwnPropertyNames(globalThis)) {
      if (baselineGlobals.has(name) || name === "session" || name === "user" || name === "doro" || name === "_" || name === "__doro_win_internal__" || /^_[0-9]+$/.test(name)) {
        continue;
      }
      let val;
      let isConst = false;
      try {
        const desc = Object.getOwnPropertyDescriptor(globalThis, name);
        if (desc && desc.writable === false && typeof desc.set !== "function") {
          isConst = true;
        }
        val = globalThis[name];
      } catch {
        continue;
      }
      const t = val === null ? "null" : typeof val;
      if (t === "function" || t === "symbol" || t === "undefined") {
        out.push({ name, is_const: isConst, type: t, serializable: false, dropped_reason: "non-serializable (" + t + ")" });
        continue;
      }
      try {
        const s = JSON.stringify(val);
        if (typeof s === "string") {
          out.push({ name, is_const: isConst, type: t, serializable: true, value_json: s, size_bytes: s.length });
        } else {
          out.push({ name, is_const: isConst, type: t, serializable: false, dropped_reason: "non-serializable" });
        }
      } catch (e) {
        out.push({ name, is_const: isConst, type: t, serializable: false, dropped_reason: String(e && e.message || "non-serializable") });
      }
    }
    return out;
  };

  Object.defineProperty(globalThis, "__doro_win_internal__", {
    value: Object.freeze({ bindTurnValue, captureSlot, consumeSlot, inspectSlots }),
    writable: false,
    enumerable: false,
    configurable: false
  });

  // Wrap session.restore so decoded archive values become live top-level bindings in this VM.
  const rawSession = w.session;
  const sessionObj = {};
  for (const k of Object.keys(rawSession)) {
    if (k === "__restoreRaw") continue;
    sessionObj[k] = rawSession[k];
  }
  sessionObj.restore = async function restore(names) {
    const rep = names === undefined ? await rawSession.__restoreRaw() : await rawSession.__restoreRaw(names);
    const values = (rep && rep.values && typeof rep.values === "object") ? rep.values : {};
    const restoredSet = new Set(Array.isArray(rep && rep.restored) ? rep.restored : []);
    const skippedIn = Array.isArray(rep && rep.skipped) ? rep.skipped : [];
    const skippedOut = [];
    for (const [k, v] of Object.entries(values)) {
      if (isValidIdent(k)) {
        globalThis[k] = v;
        restoredSet.add(k);
      } else {
        skippedOut.push({ name: k, reason: "invalid identifier for top-level binding" });
      }
    }
    for (const item of skippedIn) {
      if (item && restoredSet.has(item.name)) continue;
      skippedOut.push(item);
    }
    const out = { restored: Array.from(restoredSet).sort() };
    if (skippedOut.length > 0) out.skipped = skippedOut;
    if (Object.keys(values).length > 0) out.values = values;
    return out;
  };

  // Wrap user.ask so live VM slots and real JS undefined survive the Go HostFunc boundary.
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
        if (typeof res["` + askSentinelSlotKey + `"] === "string") {
          return consumeSlot(res["` + askSentinelSlotKey + `"]);
        }
      }
      return res;
    }
  };

  const defineRO = (name, val) => Object.defineProperty(globalThis, name, {
    value: Object.freeze(val), writable: false, enumerable: true, configurable: false
  });
  defineRO("session", sessionObj);
  defineRO("user", userObj);
  if (w.doro) defineRO("doro", w.doro);
})();`

	w.internalSubmitDepth.Add(1)
	defer w.internalSubmitDepth.Add(-1)

	if _, err := sess.Submit(context.Background(), mode.Request{
		Actor: w.user.Name(),
		Code:  bootstrap,
	}); err != nil {
		return fmt.Errorf("window: mount globals: %w", err)
	}
	return nil
}

func (w *Window) isInternalSubmitActive() bool {
	return w.internalSubmitDepth.Load() > 0
}

func (w *Window) initStandaloneSession(incrementGen bool) error {
	sess, err := w.createBootstrappedSession(w.cfg.ModeOptions)
	if err != nil {
		return err
	}

	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		_ = sess.Close()
		return mode.ErrClosed
	}
	old := w.sess
	w.sess = sess
	if w.sessionID == "" {
		w.sessionID = sess.ID()
	}
	if incrementGen {
		w.vmGeneration++
	}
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

// Renderer returns the shared *tui.Renderer.
func (w *Window) Renderer() *tui.Renderer {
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
		if s := w.cfg.HostBridge.CurrentSession(); s != nil {
			return s.Close()
		}
		return nil
	}
	if sess != nil {
		return sess.Close()
	}
	return nil
}

// HardInterrupt immediately terminates the active *mode.Session VM (tui.WindowBackend).
// Unless the Window itself was explicitly closed, the next Submit rebuilds a fresh VM
// (`vm_generation + 1`) so interactive TUI sessions can continue cleanly after Ctrl+C x2.
func (w *Window) HardInterrupt() error {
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
	act := w.pendingAction
	w.pendingAction = ""
	w.pendingSess = nil
	w.mu.Unlock()

	go func() {
		switch act {
		case "close":
			if w.cfg.HostSessionControl != nil {
				_, _ = w.cfg.HostSessionControl.Close(context.Background())
			}
			_ = w.Close()
		case "reset":
			if w.cfg.HostSessionControl != nil {
				_, _ = w.cfg.HostSessionControl.Reset(context.Background())
			} else {
				_ = w.initStandaloneSession(true)
			}
		}
	}()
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

func (w *Window) getActiveEmit() func(tui.WindowEvent) error {
	w.activeMu.RLock()
	defer w.activeMu.RUnlock()
	return w.activeEmit
}

func (w *Window) cancelActiveSubmit() {
	w.activeMu.RLock()
	cancel := w.activeCancel
	w.activeMu.RUnlock()
	if cancel != nil {
		cancel()
	}
}

func (w *Window) setActiveToolCallID(id string) string {
	w.activeMu.Lock()
	prev := w.activeToolCallID
	w.activeToolCallID = id
	w.activeMu.Unlock()
	return prev
}

func (w *Window) getActiveToolCallID() string {
	w.activeMu.RLock()
	defer w.activeMu.RUnlock()
	return w.activeToolCallID
}

func (w *Window) setActiveExecDone(ch <-chan struct{}) <-chan struct{} {
	w.activeMu.Lock()
	prev := w.activeExecDone
	w.activeExecDone = ch
	w.activeMu.Unlock()
	return prev
}

func (w *Window) getActiveExecDone() <-chan struct{} {
	w.activeMu.RLock()
	defer w.activeMu.RUnlock()
	return w.activeExecDone
}

func (w *Window) markActiveTurnUsedDoroAsk() {
	w.activeMu.Lock()
	w.activeTurnUsedDoro = true
	w.activeMu.Unlock()
}

func (w *Window) ensureLiveSession(ctx context.Context) (*mode.Session, error) {
	if w.Closed() {
		return nil, mode.ErrClosed
	}
	sess := w.currentSession()
	if sess != nil && !sess.Closed() {
		return sess, nil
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
		return sess, nil
	}
	if err := w.initStandaloneSession(true); err != nil {
		return nil, err
	}
	return w.currentSession(), nil
}

// Submit executes one user turn (JS code or comment-only `doro.ask` sugar) and
// streams WindowEvents to emit, implementing tui.WindowBackend.
// Concurrent top-level Submit calls return mode.ErrBusy immediately.
func (w *Window) Submit(ctx context.Context, req tui.SubmitRequest, emit func(tui.WindowEvent) error) (tui.SubmitOutcome, error) {
	if w.Closed() {
		return tui.SubmitOutcome{SessionClosed: true, Exit: true}, mode.ErrClosed
	}
	if !w.submitMu.TryLock() {
		return tui.SubmitOutcome{}, mode.ErrBusy
	}
	defer w.submitMu.Unlock()

	if w.Closed() {
		return tui.SubmitOutcome{SessionClosed: true, Exit: true}, mode.ErrClosed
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

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	subID := w.submitSeq.Add(1)
	w.activeMu.Lock()
	w.activeEmit = emit
	w.activeCancel = cancel
	w.activeToolCallID = ""
	w.activeTurnUsedDoro = false
	w.activeSubmitID = subID
	w.inTopLevelSubmit = true
	w.lastDoroReply = ""
	w.hasLastDoroReply = false
	w.activeMu.Unlock()
	defer func() {
		w.activeMu.Lock()
		w.activeEmit = nil
		w.activeCancel = nil
		w.activeToolCallID = ""
		w.activeTurnUsedDoro = false
		w.activeSubmitID = 0
		w.inTopLevelSubmit = false
		w.activeMu.Unlock()
	}()

	// Comment-only input: syntax sugar for `await doro.ask("...")`.
	if classification.Kind == tui.InputCommentOnly {
		// Empty-body comments like `//` or `/**/` are silent no-ops like blank input.
		if strings.TrimSpace(classification.CommentText) == "" {
			return tui.SubmitOutcome{}, nil
		}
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

		quoted, err := json.Marshal(classification.CommentText)
		if err != nil {
			return tui.SubmitOutcome{}, err
		}
		execCode := fmt.Sprintf("await doro.ask(%s)", string(quoted))
		return w.executeHumanTurn(runCtx, actor, req.FloorDepth, req.Code, execCode, classification.CommentText, true, req.AlreadyEchoed, emit)
	}

	return w.executeHumanTurn(runCtx, actor, req.FloorDepth, req.Code, req.Code, "", false, req.AlreadyEchoed, emit)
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
	emit func(tui.WindowEvent) error,
) (tui.SubmitOutcome, error) {
	sess, err := w.ensureLiveSession(ctx)
	if err != nil {
		return tui.SubmitOutcome{SessionClosed: true, Exit: w.Closed()}, err
	}

	// Emit EventInput before execution so PlainMode and structured consumers
	// record human input consistently with interactive TTY echo.
	if emit != nil {
		_ = emit(tui.WindowEvent{
			Type:          tui.EventInput,
			Actor:         actor,
			FloorDepth:    floorDepth,
			Code:          displayCode,
			IsHuman:       true,
			IsCommentOnly: isCommentOnly,
			AlreadyEchoed: alreadyEchoed,
		})
	}

	seq := w.record.NextSeq()
	res, boundInTurn, runErr := w.submitWithTurnCapture(ctx, sess, actor, seq, execCode, nil, 0)

	valueBound := boundInTurn && res.HasResult && !res.IsUndefined && !res.SessionClosed
	if !valueBound && res.HasResult && !res.IsUndefined && !res.Preview && !res.SessionClosed {
		if w.storeTurnResultBinding(ctx, sess, actor, seq, res.Value) {
			valueBound = true
		}
	}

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
		TurnSeq:        seq,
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
	}
	if toolErr != nil {
		turn.ErrorMessage = toolErr.Message
	}
	w.record.Append(turn)

	w.activeMu.RLock()
	usedDoro := w.activeTurnUsedDoro
	w.activeMu.RUnlock()
	if (isCommentOnly || usedDoro) && w.doro != nil && toolErr == nil {
		w.doro.markSeen(seq)
	}

	if emit != nil {
		tr := &agent.ToolCallResultEvent{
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
		}
		turnIdx := 0
		if valueBound {
			turnIdx = int(seq)
		}
		_ = emit(tui.WindowEvent{
			Type:       tui.EventToolCallResult,
			Actor:      actor,
			FloorDepth: floorDepth,
			TurnIndex:  turnIdx,
			SourceCode: displayCode,
			ToolResult: tr,
		})
	}

	// Execute any deferred post-turn `session.reset()` or `session.close()`.
	w.activeMu.RLock()
	subID := w.activeSubmitID
	w.activeMu.RUnlock()
	pending := w.consumePendingAction(sess, subID)
	outcome := tui.SubmitOutcome{
		TurnIndex:     int(seq),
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
	}

	return outcome, nil
}

// submitWithTurnCapture executes code on sess. When code is a guaranteed
// single non-assignment expression, it wraps the expression with our internal
// in-turn binder so `_n` and `_` capture the EXACT live JS reference (including
// Map/Set/functions/circular objects/>64 KiB strings that trigger Preview)
// within the same single mode.Session.Submit call.
func (w *Window) submitWithTurnCapture(
	ctx context.Context,
	sess *mode.Session,
	actor string,
	seq int64,
	code string,
	inputs map[string]any,
	timeout time.Duration,
) (mode.Result, bool, error) {
	if seq > 0 && isSafeSingleExpression(code) {
		wrapped := fmt.Sprintf("__doro_win_internal__.bindTurnValue(%d, (\n%s\n))", seq, code)
		res, err := sess.Submit(ctx, mode.Request{
			Actor:   actor,
			Code:    wrapped,
			Inputs:  inputs,
			Timeout: timeout,
		})
		adjustWrappedErrorLines(res.Error)
		return res, err == nil && res.Error == nil, err
	}
	res, err := sess.Submit(ctx, mode.Request{
		Actor:   actor,
		Code:    code,
		Inputs:  inputs,
		Timeout: timeout,
	})
	return res, false, err
}

// storeTurnResultBinding falls back to binding JSON-safe turn results for
// multi-statement turns whose values were not captured inline. Internal turns
// are suppressed from external OnTurnEvent observers.
func (w *Window) storeTurnResultBinding(ctx context.Context, sess *mode.Session, actor string, seq int64, val any) bool {
	if sess == nil || sess.Closed() || seq <= 0 {
		return false
	}
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	w.internalSubmitDepth.Add(1)
	defer w.internalSubmitDepth.Add(-1)

	code := "__doro_win_internal__.bindTurnValue(" + strconv.FormatInt(seq, 10) + ", inputs.v)"
	_, err := sess.Submit(ctx, mode.Request{
		Actor:  actor,
		Code:   code,
		Inputs: map[string]any{"v": val},
	})
	return err == nil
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
		return d.runOnBorrowedFloor(floorCtx, sess, depth, question, w.getActiveEmit())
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
	w.mu.RLock()
	sid := w.sessionID
	w.mu.RUnlock()

	return sess.BorrowFloor(ctx, mode.BorrowOptions{TargetActor: u.Name()}, func(floorCtx context.Context) (any, error) {
		depth := sess.FloorDepth() - 1
		if depth < 1 {
			depth = 1
		}
		reply, err := u.asker(floorCtx, UserAskRequest{
			SessionID:  sid,
			ToolCallID: w.getActiveToolCallID(),
			FromActor:  fromActor,
			FloorDepth: depth,
			Question:   question,
			Secret:     secret,
		})
		if err != nil {
			// Ctrl+C during nested prompting must interrupt the entire floor stack
			// and wait for the asking turn's evalScope to finish aborting before
			// returning, so the asking Agent's try/catch can NEVER race ahead and
			// swallow the Ctrl+C rejection.
			if errors.Is(err, tui.ErrInterrupted) {
				execDone := w.getActiveExecDone()
				sess.InterruptAll()
				w.cancelActiveSubmit()
				if execDone != nil {
					timer := time.NewTimer(2 * time.Second)
					select {
					case <-execDone:
					case <-timer.C:
					}
					timer.Stop()
				}
				return nil, context.Canceled
			}
			return nil, err
		}
		if reply.HasDirectValue || !reply.EvaluateAsJS {
			return reply.DirectValue, nil
		}

		emit := w.getActiveEmit()

		// TUI semantics: comment-only reply -> string; JS expression -> live evaluated value!
		cls := tui.ClassifyInput(reply.RawInput)
		if cls.Kind == tui.InputCommentOnly {
			seq := w.record.NextSeq()
			valBound := w.storeTurnResultBinding(floorCtx, sess, u.Name(), seq, cls.CommentText)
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
				ValueAvailable: valBound,
			})
			if emit != nil {
				_ = emit(tui.WindowEvent{
					Type:          tui.EventInput,
					Actor:         u.Name(),
					FloorDepth:    depth,
					Code:          reply.RawInput,
					IsHuman:       true,
					IsCommentOnly: true,
				})
			}
			return cls.CommentText, nil
		}
		if cls.Kind == tui.InputEmpty {
			return "", nil
		}

		if emit != nil {
			_ = emit(tui.WindowEvent{
				Type:       tui.EventInput,
				Actor:      u.Name(),
				FloorDepth: depth,
				Code:       reply.RawInput,
				IsHuman:    true,
			})
		}

		seq := w.record.NextSeq()
		slotID := ""
		var (
			res         mode.Result
			subErr      error
			boundInTurn bool
		)
		if isSafeSingleExpression(reply.RawInput) {
			slotID = "ask_" + strconv.FormatInt(w.askSlotSeq.Add(1), 10)
			wrapped := fmt.Sprintf("__doro_win_internal__.captureSlot(%q, __doro_win_internal__.bindTurnValue(%d, (\n%s\n)))", slotID, seq, reply.RawInput)
			res, subErr = sess.Submit(floorCtx, mode.Request{
				Actor: u.Name(),
				Code:  wrapped,
			})
			adjustWrappedErrorLines(res.Error)
			boundInTurn = subErr == nil && res.Error == nil
		} else {
			res, subErr = sess.Submit(floorCtx, mode.Request{
				Actor: u.Name(),
				Code:  reply.RawInput,
			})
		}

		valueBound := boundInTurn && res.HasResult && !res.IsUndefined && !res.SessionClosed
		if !valueBound && res.HasResult && !res.IsUndefined && !res.Preview && !res.SessionClosed {
			if w.storeTurnResultBinding(floorCtx, sess, u.Name(), seq, res.Value) {
				valueBound = true
			}
		}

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

		w.record.Append(PublicTurn{
			TurnSeq:        seq,
			Actor:          u.Name(),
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
				turnIdx = int(seq)
			}
			_ = emit(tui.WindowEvent{
				Type:       tui.EventToolCallResult,
				Actor:      u.Name(),
				FloorDepth: depth,
				TurnIndex:  turnIdx,
				SourceCode: reply.RawInput,
				ToolResult: &agent.ToolCallResultEvent{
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
				},
			})
		}

		if subErr != nil {
			return nil, subErr
		}
		if res.Error != nil {
			return nil, fmt.Errorf("user.ask reply %s: %s", res.Error.Status, res.Error.Message)
		}
		if res.SessionClosed {
			return nil, mode.ErrClosed
		}
		if slotID != "" {
			return map[string]any{askSentinelSlotKey: slotID}, nil
		}
		if !res.HasResult || res.IsUndefined {
			return map[string]any{askSentinelUndefined: true}, nil
		}
		return res.Value, nil
	})
}

// adjustWrappedErrorLines shifts Line and matching Stack frame line numbers
// back by 1 for expressions wrapped with a 1-line capture prefix.
func adjustWrappedErrorLines(err *mode.Error) {
	if err == nil {
		return
	}
	if err.Line > 1 {
		err.Line--
	}
	for i := range err.Stack {
		if err.Stack[i].Line > 1 && (err.Filename == "" || err.Stack[i].Filename == "" || err.Stack[i].Filename == err.Filename) {
			err.Stack[i].Line--
		}
	}
}

// isSafeSingleExpression conservatively checks whether code is a guaranteed
// single non-assignment JS expression safe to wrap as `fn((\n<code>\n))`
// without changing syntax semantics, ASI boundaries, regex literals, comments,
// or assignment-suppression rules (API.md:97-98). When uncertain, it returns
// false so execution falls back cleanly to unwrapped sess.Submit.
func isSafeSingleExpression(code string) bool {
	s := strings.TrimSpace(code)
	if s == "" {
		return false
	}
	// Reject ECMAScript Unicode line terminators conservatively.
	if strings.ContainsAny(s, "\u2028\u2029") {
		return false
	}
	// Block statements (`{ ... }`) must never be turned into object expressions.
	if s[0] == '{' {
		return false
	}
	// Reject leading statement/declaration keywords.
	for _, kw := range []string{
		"const", "let", "var", "function", "class", "if", "for", "while", "do",
		"switch", "try", "catch", "finally", "throw", "return", "break", "continue",
		"import", "export", "with", "debugger", "async function",
	} {
		if hasLeadingKeyword(s, kw) {
			return false
		}
	}

	var (
		parenDepth   int
		bracketDepth int
		braceDepth   int
		inSingle     bool
		inDouble     bool
		inTemplate   bool
		escaped      bool
	)

	for i := 0; i < len(s); i++ {
		ch := s[i]
		next := byte(0)
		if i+1 < len(s) {
			next = s[i+1]
		}

		if inSingle {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inTemplate {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '`' {
				inTemplate = false
			}
			if ch == '$' && next == '{' {
				return false
			}
			continue
		}

		// Conservatively reject unquoted `/` (comments or regex literals or division)
		// so leading comments or regexes containing `//` are never misparsed.
		if ch == '/' {
			return false
		}
		if ch == '\'' {
			inSingle = true
			continue
		}
		if ch == '"' {
			inDouble = true
			continue
		}
		if ch == '`' {
			inTemplate = true
			continue
		}

		switch ch {
		case '(':
			parenDepth++
		case ')':
			parenDepth--
			if parenDepth < 0 {
				return false
			}
		case '[':
			bracketDepth++
		case ']':
			bracketDepth--
			if bracketDepth < 0 {
				return false
			}
		case '{':
			braceDepth++
		case '}':
			braceDepth--
			if braceDepth < 0 {
				return false
			}
		}

		if parenDepth == 0 && bracketDepth == 0 && braceDepth == 0 {
			// Disallow top-level semicolons, newlines (ASI multi-statement risk),
			// and top-level assignment operators (`=`, `+=`, `-=`, etc.).
			if ch == ';' || ch == '\n' || ch == '\r' {
				return false
			}
			if ch == '=' {
				prev := byte(0)
				if i > 0 {
					prev = s[i-1]
				}
				// Allow `==`, `===`, `!=`, `!==`, `<=`, `>=`, and `=>`.
				if next == '=' || next == '>' || prev == '=' || prev == '!' || prev == '<' || prev == '>' {
					continue
				}
				return false
			}
		}
	}

	return parenDepth == 0 && bracketDepth == 0 && braceDepth == 0 &&
		!inSingle && !inDouble && !inTemplate
}

func hasLeadingKeyword(s, kw string) bool {
	if !strings.HasPrefix(s, kw) {
		return false
	}
	if len(s) == len(kw) {
		return true
	}
	next := s[len(kw)]
	isIdentChar := (next >= 'a' && next <= 'z') || (next >= 'A' && next <= 'Z') ||
		(next >= '0' && next <= '9') || next == '_' || next == '$'
	return !isIdentChar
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
