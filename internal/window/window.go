package window

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/catalog"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/projectctx"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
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

	// ViewHost optionally handles `show_view` and `ask_view` structured cards.
	// When nil, those globals are not mounted (preserving CLI/TUI/MCP/ACP).
	ViewHost ViewHost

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
	WorkDirs          []string
	ConfineWorkDir    bool
	HostCaps          []string
	RegisteredModules []string
	TrustMode         bool

	// Optional Wave 2B runtime hooks (all zero-value safe for existing callers).
	PathGuard         *pathguard.PathGuard
	WindowState       *hostcap.WindowState
	Approval          *approval.Engine
	ProjectContext    *projectctx.Context
	SecretAsker       func(ctx context.Context, req UserAskRequest) (string, error)
	SupportsSecretAsk bool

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
	// newly created or reset *mode.Session (such as HostCaps shortcut globals `$`, `cd`,
	// `pwd`, `glob`, `process`) immediately after `session`/`user`/`doro` are mounted.
	OnSessionReady func(ctx context.Context, sess *mode.Session) error

	// InstalledPackagesProvider optionally returns currently installed npm packages
	// for live capability-scoped discovery snapshots and editor completions.
	InstalledPackagesProvider func() []catalog.InstalledPackage

	// DefaultProvider optionally labels the model provider destination shown in
	// participant OnboardingDisclosures (e.g. "anthropic", "openai", "gemini").
	DefaultProvider string

	// InviteResolver optionally resolves a client, provider label, and profile
	// when inviting a new in-session participant via InviteParticipant / doro.new.
	InviteResolver func(opts InviteParticipantOptions) (ResolvedInviteTarget, error)

	// SubagentBridge optionally links a GUI/TUI SubagentBridge so Window shares
	// its WriteGuard, reports still-running subagents on takeover, and cancels
	// active subagents & pending cross-task approvals on Close (#457).
	SubagentBridge *SubagentBridge

	// WriteGuard optionally supplies a shared host-level file write conflict
	// coordinator (auto-inherited from SubagentBridge when nil).
	WriteGuard *approval.WriteGuard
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
	activeCatalog  windowCatalog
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
	eventSeq      atomic.Uint64
	viewSeq       atomic.Uint64

	projMu            sync.RWMutex
	projectCtx        *projectctx.Context
	projectDir        string
	visitedCWDs       []string
	guardMu           sync.Mutex
	lazyGuard         *pathguard.PathGuard
	vaultMu           sync.Mutex
	fallbackVault     *secrets.Vault
	unknownReceiptMu  sync.RWMutex
	hadUnknownReceipt bool

	participantsMu      sync.RWMutex
	participants        map[string]*DoroParticipant
	participantOrder    []string
	leftParticipants    map[string]bool
	pendingMountGlobals map[string]bool
	defaultRecipient    string
	disclosures         []OnboardingDisclosure

	subagentMu     sync.RWMutex
	subagentBridge *SubagentBridge
	writeGuard     *approval.WriteGuard

	activeMu                sync.RWMutex
	activeEmit              func(console.WindowEvent) error
	activeCancel            context.CancelFunc
	activeTurnUsedDoro      bool
	activeTurnParticipants  map[string]bool
	activeTakeover          bool
	activeSubmitDone        chan struct{}
	activeStartTurnSeq      int64
	activeStartWriteSeq     uint64
	activeStartDiffVersions map[string]string
	activeApprovalCancels   map[string]context.CancelFunc
	activeExitRequested     bool
	activeExitCode          int
	activeSubmitID          uint64
	inTopLevelSubmit        bool
	lastDoroReply           string
	lastReplyActor          string
	hasLastDoroReply        bool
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
		writeGuard:   cfg.WriteGuard,
	}
	if cfg.SubagentBridge != nil {
		cfg.SubagentBridge.BindWindow(w)
	}
	w.initProjectContext()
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
		doro.provider = inferProviderLabel("", cfg.Agent.Client, cfg.DefaultProvider)
		w.doro = doro
		w.participants = map[string]*DoroParticipant{doro.Name(): doro}
		w.participantOrder = []string{doro.Name()}
		w.defaultRecipient = doro.Name()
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
	if w.cfg.ViewHost != nil {
		exports["show_view"] = mode.NewSyncFunc("show_view", func(ctx context.Context, args []any) (any, error) {
			return w.showViewJS(ctx, args)
		})
		exports["ask_view"] = mode.NewFunc("ask_view", func(ctx context.Context, args []any) (any, error) {
			return w.askViewJS(ctx, args)
		})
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
	opts.Modules = &windowOverlayRegistry{
		windowCatalog: catalog,
		base:          opts.Modules,
		name:          internalWindowModuleName,
		exports:       w.windowModuleExports(owner),
	}

	bindSubmissionScope(&opts)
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
	w.participantsMu.Lock()
	w.pendingMountGlobals = nil
	w.participantsMu.Unlock()
	return sess, nil
}

func (w *Window) bootstrapSession(sess *mode.Session) error {
	// Mount frozen `session`, `user` (with native `_<turnSeq>` live-value wrapper
	// for `user.ask`), and optional `doro`. Native `_`, `_n`, `_error`, `help`,
	// `dir`, `sleep`, and `exit` are provided directly by mode.Session (#76).
	hasCollab := w.doro != nil || w.HasInvitedParticipants()
	var inputs map[string]any
	if hasCollab {
		inputs = w.participantHostFuncs()
	}
	invitedGlobals := make([]string, 0)
	for _, n := range w.activeInvitedNames() {
		if isJSIdentString(n) {
			invitedGlobals = append(invitedGlobals, n)
		}
	}
	invitedJSON, _ := json.Marshal(invitedGlobals)
	collabBlock := ""
	if hasCollab {
		collabBlock = `
  const _pInvite = inputs.__doro_p_invite;
  const _pLeave = inputs.__doro_p_leave;
  const _pList = inputs.__doro_p_list;
  const _pAsk = inputs.__doro_p_ask;
  const _pSet = inputs.__doro_p_set;
  const _pStatus = inputs.__doro_p_status;
  const _pCompact = inputs.__doro_p_compact;
  const _pForget = inputs.__doro_p_forget;
  const makeParticipantHandle = (n, mounted) => Object.freeze({
    name: n,
    js_global: mounted === true,
    ask: (msg) => _pAsk(n, msg),
    set: (opts) => _pSet(n, opts),
    status: () => _pStatus(n),
    compact: () => _pCompact(n),
    forget: () => _pForget(n),
  });
  const mountParticipantGlobal = (n, asGlobal) => {
    const canMount = asGlobal === true && !Object.prototype.hasOwnProperty.call(globalThis, n);
    const h = makeParticipantHandle(n, canMount);
    if (canMount) {
      Object.defineProperty(globalThis, n, {
        value: h,
        writable: false,
        enumerable: true,
        configurable: true,
      });
    } else if (asGlobal === true && typeof console !== "undefined" && typeof console.warn === "function") {
      console.warn("participant " + n + " invited without global binding (globalThis." + n + " already exists; use returned handle or @" + n + ")");
    }
    return h;
  };
  if (w.doro) {
    const doroObj = {
      name: w.doro.name,
      ask: w.doro.ask,
      set: w.doro.set,
      status: w.doro.status,
      compact: w.doro.compact,
      forget: w.doro.forget,
      new: (opts) => {
        const res = opts === undefined ? _pInvite() : _pInvite(opts);
        const h = mountParticipantGlobal(res.name, res.js_global === true);
        return h;
      },
      participants: () => _pList(),
      leave: (name) => {
        const res = _pLeave(name);
        const d = Object.getOwnPropertyDescriptor(globalThis, res.left);
        if (d && d.configurable && d.value && typeof d.value === "object" && d.value.name === res.left && typeof d.value.ask === "function") {
          delete globalThis[res.left];
        }
        return res;
      },
    };
    defineRO("doro", doroObj);
  }
  for (const name of ` + string(invitedJSON) + `) {
    mountParticipantGlobal(name, true);
  }
`
	} else {
		collabBlock = `  if (w.doro) defineRO("doro", w.doro);`
	}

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
        if (res["` + askSentinelSecretHandle + `"] === true && typeof res.id === "string") {
          const handle = {
            __doro_secret: true,
            id: res.id,
            label: typeof res.label === "string" ? res.label : ""
          };
          Object.defineProperty(handle, "toString", {
            value: function toString() { return "[REDACTED_SECRET]"; },
            enumerable: false, writable: false, configurable: false
          });
          Object.defineProperty(handle, "valueOf", {
            value: function valueOf() { return "[REDACTED_SECRET]"; },
            enumerable: false, writable: false, configurable: false
          });
          Object.defineProperty(handle, "toJSON", {
            value: function toJSON() { return "[REDACTED_SECRET]"; },
            enumerable: false, writable: false, configurable: false
          });
          return Object.freeze(handle);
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
` + collabBlock + `
  if (w.show_view) defineRO("show_view", w.show_view);
  if (w.ask_view) defineRO("ask_view", w.ask_view);
})();`

	w.bootstrapping.Store(sess, struct{}{})
	defer w.bootstrapping.Delete(sess)

	if inputs != nil {
		if _, err := sess.Submit(context.Background(), mode.Request{
			Internal: true,
			Code:     bootstrap,
			Inputs:   inputs,
		}); err != nil {
			return fmt.Errorf("window: mount globals: %w", err)
		}
	} else {
		if err := sess.Bootstrap(context.Background(), bootstrap); err != nil {
			return fmt.Errorf("window: mount globals: %w", err)
		}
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
	w.activeCatalog = catalog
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
		// A host decorator may use its own public VM ID. Match the host's
		// logical identity and generation against the factory spec instead.
		b := w.cfg.HostBridge
		b.mu.RLock()
		candidateID, candidateGen := b.sessionID, b.generation
		sess = b.sess
		b.mu.RUnlock()
		var available bool
		sessionID, vmGen, available = ctrl.PublishedIdentity()
		if sess == nil || !available || candidateID != sessionID || candidateGen != vmGen || b.CurrentSession() != sess {
			return sessionID, vmGen, nil
		}
	}
	return sessionID, vmGen, sess
}

// LiveVM resolves the currently published VM after an external host action.
// Always re-check identity before reusing an earlier result reference.
func (w *Window) LiveVM() (console.VMIdentity, bool) {
	sid, gen, s := w.publishedVM()
	return console.VMIdentity{SessionID: sid, Generation: gen}, s != nil && !s.Closed() && !w.Closed()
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

// AttachSubagentBridge links bridge to w so parent Window turns and child
// subagents share the same WriteGuard, takeover reporting, and Close cleanup.
func (w *Window) AttachSubagentBridge(bridge *SubagentBridge) {
	if w == nil || bridge == nil {
		return
	}
	bridge.BindWindow(w)
}

func (w *Window) attachSubagentBridgeLocked(bridge *SubagentBridge) {
	w.subagentMu.Lock()
	w.subagentBridge = bridge
	if bridge.writeGuard != nil {
		w.writeGuard = bridge.writeGuard
	}
	w.subagentMu.Unlock()
}

// SubagentBridge returns the linked SubagentBridge, if any.
func (w *Window) SubagentBridge() *SubagentBridge {
	if w == nil {
		return nil
	}
	w.subagentMu.RLock()
	defer w.subagentMu.RUnlock()
	return w.subagentBridge
}

// WriteGuard returns the shared host-level WriteGuard bound to this Window, if any.
func (w *Window) WriteGuard() *approval.WriteGuard {
	if w == nil {
		return nil
	}
	w.subagentMu.RLock()
	defer w.subagentMu.RUnlock()
	return w.writeGuard
}

// Close permanently closes the Window, cancels & drains any linked subagents
// and pending cross-task approvals, and closes its underlying *mode.Session.
func (w *Window) Close() error {
	w.mu.Lock()
	w.closed = true
	sess := w.sess
	w.sess = nil
	w.mu.Unlock()

	w.subagentMu.RLock()
	sb := w.subagentBridge
	w.subagentMu.RUnlock()
	if sb != nil {
		_ = sb.Close()
	}

	w.vaultMu.Lock()
	fv := w.fallbackVault
	w.fallbackVault = nil
	w.vaultMu.Unlock()
	if fv != nil {
		fv.Close()
	}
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

func (w *Window) setLastDirectReply(actor, text string) {
	w.activeMu.Lock()
	w.lastDoroReply = text
	w.lastReplyActor = actor
	w.hasLastDoroReply = true
	w.activeMu.Unlock()
}

func (w *Window) lastDirectReplyFor(actor string) (string, bool) {
	w.activeMu.RLock()
	defer w.activeMu.RUnlock()
	if !w.hasLastDoroReply || (actor != "" && w.lastReplyActor != "" && w.lastReplyActor != actor) {
		return "", false
	}
	return w.lastDoroReply, true
}

func (w *Window) isSubmissionTakenOver(subID uint64) bool {
	w.activeMu.RLock()
	defer w.activeMu.RUnlock()
	return w.activeTakeover && (subID == 0 || w.activeSubmitID == subID)
}

func (w *Window) registerSubmissionApprovalCancel(subID uint64, reqID string, cancel context.CancelFunc) bool {
	if reqID == "" {
		reqID = w.nextEventID(subID)
	}
	w.activeMu.Lock()
	defer w.activeMu.Unlock()
	if w.activeTakeover && (subID == 0 || w.activeSubmitID == subID) {
		return true
	}
	if subID != 0 && w.activeSubmitID != subID {
		return false
	}
	if w.activeApprovalCancels == nil {
		w.activeApprovalCancels = make(map[string]context.CancelFunc)
	}
	w.activeApprovalCancels[reqID] = cancel
	return false
}

func (w *Window) unregisterSubmissionApprovalCancel(subID uint64, reqID string) {
	w.activeMu.Lock()
	if (subID == 0 || w.activeSubmitID == subID) && w.activeApprovalCancels != nil {
		delete(w.activeApprovalCancels, reqID)
	}
	w.activeMu.Unlock()
}

func (w *Window) wrapSubmissionPermissionDecider(subID uint64, decider agent.PermissionDecider) agent.PermissionDecider {
	if decider == nil {
		return nil
	}
	return agent.PermissionDeciderFunc(func(ctx context.Context, req agent.PermissionRequest) (agent.PermissionReply, error) {
		if w.isSubmissionTakenOver(subID) {
			return agent.PermissionReply{
				Decision: agent.PermissionDeny,
				Reason:   "revoked by human takeover",
			}, context.Canceled
		}
		dCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		key := req.RequestID
		if key == "" {
			key = req.CallID
		}
		if key == "" {
			key = w.nextEventID(subID)
		}
		if w.registerSubmissionApprovalCancel(subID, key, cancel) {
			return agent.PermissionReply{
				Decision: agent.PermissionDeny,
				Reason:   "revoked by human takeover",
			}, context.Canceled
		}
		defer w.unregisterSubmissionApprovalCancel(subID, key)
		reply, err := decider.Decide(dCtx, req)
		if w.isSubmissionTakenOver(subID) || dCtx.Err() != nil {
			return agent.PermissionReply{
				Decision: agent.PermissionDeny,
				Reason:   "revoked by human takeover",
			}, context.Canceled
		}
		return reply, err
	})
}

func (w *Window) getActiveEmit(ctx context.Context) func(console.WindowEvent) error {
	w.activeMu.RLock()
	defer w.activeMu.RUnlock()
	if id := w.submission(ctx); w.activeExitRequested || id.Number == 0 || id.Number != w.activeSubmitID {
		return nil
	}
	return w.activeEmit
}

// Tool ownership follows execution, even for doro.ask invoked directly on
// the physical session with no enclosing Window.Submit.
type toolKey struct{}
type toolOrigin struct {
	window    uint64
	id        string
	eventID   string
	turnSeq   int64
	sessionID string
	vmGen     int
	done      <-chan struct{}
	root      uint64
}

type execOriginKey struct{}
type execOrigin struct {
	window    uint64
	eventID   string
	turnSeq   int64
	sessionID string
	vmGen     int
	actor     string
	actorKind console.ActorKind
}

func (w *Window) nextEventID(subID uint64) string {
	seq := w.eventSeq.Add(1)
	if subID > 0 {
		return fmt.Sprintf("w%d:s%d:e%d", w.id, subID, seq)
	}
	return fmt.Sprintf("w%d:e%d", w.id, seq)
}

func (w *Window) currentExecOrigin(ctx context.Context) execOrigin {
	if ctx == nil {
		return execOrigin{}
	}
	if orig, ok := ctx.Value(execOriginKey{}).(execOrigin); ok && orig.window == w.id {
		return orig
	}
	return execOrigin{}
}

func (w *Window) markActiveTurnParticipant(name string) {
	w.activeMu.Lock()
	if w.doro != nil && name == w.doro.Name() {
		w.activeTurnUsedDoro = true
	}
	if name != "" {
		if w.activeTurnParticipants == nil {
			w.activeTurnParticipants = make(map[string]bool)
		}
		w.activeTurnParticipants[name] = true
	}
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
		checked, err := w.checkPublished(sess)
		if err != nil {
			return nil, err
		}
		if checked != nil && checked.FloorDepth() == 0 && w.hasPendingParticipantGlobals() {
			w.syncPendingParticipantGlobals(checked)
		}
		return checked, nil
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
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ctx = context.WithValue(ctx, submissionKey{}, console.SubmissionID{Window: w.id, Number: subID})
	execDone := make(chan struct{})
	defer close(execDone)
	ctx = context.WithValue(ctx, toolKey{}, toolOrigin{window: w.id, id: req.CallID, done: execDone, root: subID})
	w.activeMu.Lock()
	w.activeSubmitID = subID
	w.activeCancel = cancel
	w.inTopLevelSubmit = true
	w.activeExitRequested = false
	w.activeExitCode = 0
	w.activeMu.Unlock()
	defer func() {
		w.activeMu.Lock()
		w.activeSubmitID = 0
		w.activeCancel = nil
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
	execSessID, execVMGen := w.currentIdentity()
	if execSessID == "" && sess != nil {
		execSessID = sess.ID()
	}
	execEvID := w.nextEventID(subID)
	ctx = context.WithValue(ctx, execOriginKey{}, execOrigin{
		window:    w.id,
		eventID:   execEvID,
		turnSeq:   turnSeq,
		sessionID: execSessID,
		vmGen:     execVMGen,
		actor:     actor,
		actorKind: console.ActorAgent,
	})
	runCtx := w.withTurnActionApproval(ctx, actor, 0, nil)
	if wg := w.WriteGuard(); wg != nil {
		runCtx = approval.WithWriteGuard(runCtx, wg, actor)
	}
	runCtx, rCol, ownedReceipts := w.startTurnReceipts(runCtx)
	res, runErr := w.submitRoot(runCtx, sess, mode.Request{
		MinTurnSeq: turnSeq,
		Actor:      actor,
		Code:       req.Code,
		Inputs:     req.Inputs,
		Timeout:    req.Timeout,
	})
	if res.ExitRequested {
		w.recordExitRequest(res.ExitCode)
	}
	var turnReceipts *receipts.TurnSummary
	if ownedReceipts && rCol != nil {
		canceledOrTimedOut := runCtx.Err() != nil || res.Status == mode.StatusCanceled || res.Status == mode.StatusTimeout || res.Status == mode.StatusInterrupted
		sum := rCol.Finalize(canceledOrTimedOut)
		if sum.Total > 0 {
			turnReceipts = &sum
			w.markUnknownReceipt(sum.HasUnknownWrite)
		}
	}

	out := agent.ExecResultFromMode(res, w.currentVMGeneration(), res.SessionClosed || sess.Closed())
	out.Receipts = cloneTurnSummary(turnReceipts)
	var errMsg string
	if out.Error != nil {
		errMsg = out.Error.Message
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

	valueAvail := res.HasResult && !res.IsUndefined && hasNumberedResult(res) && !out.SessionClosed
	if res.HasResult && !res.IsUndefined && !valueAvail {
		out.Index = 0
	}
	turnSeq = w.record.appendVM(sess.ID(), PublicTurn{
		BackgroundWarnings: out.BackgroundWarnings,

		SessionID:      execSessID,
		VMGeneration:   execVMGen,
		EventID:        execEvID,
		CallID:         req.CallID,
		TurnSeq:        turnSeq,
		VMSeq:          res.TurnSeq,
		Actor:          actor,
		ActorKind:      console.ActorAgent,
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
		Receipts:       turnReceipts,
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
