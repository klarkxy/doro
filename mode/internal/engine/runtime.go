package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"github.com/MoeForge/moejs"
	moejsengine "github.com/MoeForge/moejs/engine"
	moejsnode "github.com/MoeForge/moejs/node"
	"github.com/klarkxy/doro/mode/internal/modules"
)

// DefaultInterruptGrace is the default grace period soft-interrupt waits for the
// event loop to stop and clear an interrupt before reporting EvalError.Stuck = true.
const DefaultInterruptGrace = 150 * time.Millisecond

var closedChan = func() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

// hostLifetime stays reachable through pending callbacks after unregisterScope.
// A failed turn still delivers rejections, but cannot start more host work.
type hostLifetime struct {
	activity scopeActivity // protected by EventLoop.mu until LeaveScope
	// Count of outstanding tracked subscriptions, protected by EventLoop.mu.
	reactions uint64
	deadline  time.Time
	timed     bool
	frameCtx  context.Context
	stopped   atomic.Bool
}

type evalScope struct {
	scopeID int64
	ctx     context.Context
	hostCtx context.Context
	hosts   *hostLifetime
	aborted atomic.Bool

	exitRequested      atomic.Bool
	exitCode           atomic.Int64
	onExitFunc         func(code int)
	beginInterrupt     func(error) uint64
	commitRuntimeError func(error) // loop only, including async host delivery

	hostMu      sync.Mutex
	nextHostID  uint64
	hostCancels map[uint64]context.CancelFunc

	outcomeSent atomic.Bool
	// Guarded by hostMu, including when an interrupt detaches the loop.
	sourceWarnings        []SourceWarning
	sourceWarningsDropped int
}

func (s *evalScope) triggerExit(loop *EventLoop, code int) {
	if s == nil {
		return
	}
	if !s.exitRequested.CompareAndSwap(false, true) {
		return
	}
	s.exitCode.Store(int64(code))
	s.aborted.Store(true)
	// The waiting caller may unregister this scope immediately on publication.
	loop.CancelScope(s.scopeID)
	s.cancelHostCalls()
	if s.onExitFunc != nil {
		s.onExitFunc(code)
	}
}

func (s *evalScope) registerHostCancel(cancel context.CancelFunc) func() {
	if s == nil || cancel == nil {
		return nil
	}
	s.hostMu.Lock()
	if s.aborted.Load() || s.hosts.stopped.Load() {
		s.hostMu.Unlock()
		cancel()
		return nil
	}
	if s.hostCancels == nil {
		s.hostCancels = make(map[uint64]context.CancelFunc)
	}
	s.nextHostID++
	id := s.nextHostID
	s.hostCancels[id] = cancel
	s.hostMu.Unlock()
	return func() {
		s.hostMu.Lock()
		delete(s.hostCancels, id)
		s.hostMu.Unlock()
	}
}

func (s *evalScope) cancelHostCalls() {
	if s == nil {
		return
	}
	s.hostMu.Lock()
	s.hosts.stopped.Store(true)
	cancels := make([]context.CancelFunc, 0, len(s.hostCancels))
	for id, fn := range s.hostCancels {
		cancels = append(cancels, fn)
		delete(s.hostCancels, id)
	}
	s.hostMu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}

// ErrRuntimeClosed indicates that the engine Runtime has been closed.
var ErrRuntimeClosed = errors.New("engine runtime is closed")

// ErrLoopReentrant indicates that a blocking engine operation was invoked from the
// Runtime's own single-threaded EventLoop goroutine, which would self-deadlock.
var ErrLoopReentrant = errors.New("blocking runtime operation cannot be called from the event loop goroutine")

// ExecResult represents the outcome of evaluating one turn of JS code.
type ExecResult struct {
	SourceWarnings        []SourceWarning
	SourceWarningsDropped int
	TurnSeq               int64
	ResultRef             string // successfully recorded live history binding, if any
	Coverage              PreviewCoverage
	HasResult             bool
	Value                 any
	Preview               bool
	Truncated             bool
	IsNull                bool
	IsUndef               bool
	ExitRequested         bool
	ExitCode              int
}

// EvalOptions configures optional per-turn hooks for Runtime.EvalWithOptions.
type EvalOptions struct {
	// MinTurnSeq is the logical host's lower bound for a public turn.
	MinTurnSeq int64

	// Internal executes setup/bootstrap code in the live VM without allocating
	// or incrementing TurnSeq and without mutating _ / _<n> or _error history.
	// Cancellation, timeouts, timers, and per-call console routing still operate
	// under an isolated internal EventLoop scope ID.
	Internal bool

	// OnScopeStart is invoked synchronously after syntax/compile succeeds and
	// before the turn job is queued onto the EventLoop, providing the globally
	// monotonic turn sequence number (0 when Internal is true).
	OnScopeStart func(seq int64)

	// OnLogScopeStart is invoked synchronously alongside OnScopeStart with the
	// positive EventLoop scope ID used to tag ConsoleEntry.Scope for this call.
	OnLogScopeStart func(scopeID int64)

	// HostBaseCtx optionally supplies a parent independent of request cleanup.
	// Host calls retain the eval deadline and are canceled on interrupt or close,
	// even when their parent outlives successful foreground completion.
	HostBaseCtx context.Context

	// HostFrameCtx bounds saved host calls to their optional borrowed frame.
	HostFrameCtx context.Context
}

// RuntimeOptions configures an engine Runtime.
type RuntimeOptions struct {
	// Modules provides an optional controlled module registry for require(name).
	// When nil, require(name) rejects all module requests without touching the OS filesystem.
	Modules modules.Registry

	// PackageContext optionally supplies a multi-version virtual dependency graph
	// for unified require()/import resolution (#430).
	PackageContext *modules.PackageContext

	// PackageContextProvider optionally returns the current immutable
	// PackageContext snapshot on every require()/import resolution so dynamic
	// package installs update the dependency graph safely without data races.
	// When nil (or when it returns nil), PackageContext is used.
	PackageContextProvider func() *modules.PackageContext

	// ESMResolver optionally overrides module resolution for native ESM static
	// imports and dynamic import(). When nil, a default resolver backed by
	// Modules + node:buffer is used.
	ESMResolver ESMResolver

	// PrepareDynamicImport optionally prepares an uninstalled bare/subpath package
	// off the JS event loop when async import() misses the current registry/graph
	// (never invoked for synchronous require()). Returning nil causes the engine
	// to re-resolve and evaluate that pending import() Promise in place.
	PrepareDynamicImport func(ctx context.Context, specifier, referrer string) error

	// WithHostContext decorates both foreground and background host calls.
	WithHostContext func(context.Context) context.Context

	// InputLimits bounds nesting depth and estimated byte size for turn inputs,
	// native module exports, host function arguments, and host function return values.
	// Zero values use DefaultMaxInputDepth (128) and DefaultMaxInputBytes (32 MiB);
	// negative values (UnlimitedInputLimit) disable the corresponding cap.
	InputLimits InputLimits

	// ModuleLimits bounds CommonJS module loading depth, distinct module count,
	// and total source bytes loaded per session. Zero values use package defaults.
	ModuleLimits modules.Limits

	// MaxResultBytes bounds serialized JSON results and preview strings returned
	// from Eval. Zero uses DefaultMaxResultBytes (64 KiB).
	MaxResultBytes int

	// SamplePreviews opts into head/tail samples and JS coverage metadata.
	SamplePreviews bool

	// RedactPreviewEdge also protects partial matches at a raw window cut.
	RedactPreviewEdge func(text string, tail bool) (safe string, redacted bool)

	// MaxCallStackSize bounds maximum JS function call depth per runtime.
	// Zero or negative values use DefaultMaxCallStackSize (1024).
	MaxCallStackSize int

	// MemoryLimit optionally sets MoeJS's approximate per-runtime heap/allocation
	// budget in bytes (paced live-object measurement + allocation accounting via
	// RebaseAllocation and AddLiveRoots). Zero disables the budget.
	// NOTE: This is an engine-accounted JS heap limit, NOT a hard OS process RSS cap.
	MemoryLimit int64

	// InterruptGrace bounds how long Eval waits for the event loop to stop and
	// clear an interrupt before reporting EvalError.Stuck = true.
	// Zero uses DefaultInterruptGrace (150ms).
	InterruptGrace time.Duration

	// OnConsole receives console.log/info/warn/error/debug entries.
	// When set, Runtime does not retain entries in its internal Logs() buffer.
	OnConsole func(entry ConsoleEntry)

	// OnTimerError receives uncaught errors thrown inside setTimeout/setInterval/setImmediate.
	OnTimerError func(err *EvalError)

	// OnUnhandledRejection receives unhandled Promise rejections remaining after a job completes.
	OnUnhandledRejection func(evt PromiseRejectionEvent)

	// UnavailableCapabilities optionally lists unmounted capabilities and their reasons
	// for display in help() and require() error messages.
	UnavailableCapabilities []UnavailableCapability

	// MisuseHints optionally registers additional common-misuse hints surfaced by
	// require() and runtime errors.
	MisuseHints []MisuseHint

	// Redact optionally scrubs sensitive strings from serialized egress results
	// and previews produced by buildResult without mutating live JS objects.
	Redact func(string) string
}

// Runtime hosts a single JS execution environment backed by a dedicated EventLoop.
type Runtime struct {
	loop                 *EventLoop
	defFn                moejs.Value
	varFn                moejs.Value
	noResSym             moejs.Value
	awaitGuard           moejs.Value
	publicAwaitGuard     moejs.Value
	wrapAsyncIterFn      *moejs.Object
	commitLiveImportsFn  *moejs.Object
	listSlotsFn          *moejs.Object
	restoreSlotFn        *moejs.Object
	recordResultFn       *moejs.Object
	lastResultRef        string // loop-only, survives deletion of the latest _n
	recentBindings       []resultBinding
	autoUnderscoreFn     *moejs.Object
	recordErrorFn        *moejs.Object
	listHistoryFn        *moejs.Object
	hasOwnProperty       *moejs.Object
	safeOwnMemberFn      *moejs.Object
	wrapRequire          *moejs.Object
	objectCtor           *moejs.Object
	objectProto          *moejs.Object
	mapProto             *moejs.Object
	setProto             *moejs.Object
	mapSize              *moejs.Object
	setSize              *moejs.Object
	mapForEach           *moejs.Object
	setForEach           *moejs.Object
	regexpParts          *moejs.Object
	dateToISO            *moejs.Object
	jsonParseFn          *moejs.Object
	goErrorCtor          *moejs.Object
	goErrorProto         *moejs.Object
	rangeErrorCtor       *moejs.Object
	promiseCtor          *moejs.Object
	promiseProto         *moejs.Object
	promiseResolve       *moejs.Object
	promiseThen          *moejs.Object
	thenKey              moejsengine.PropertyKey
	constructorKey       moejsengine.PropertyKey
	origEvalFn           *moejs.Object
	observeAwait         *moejs.Object
	forwardRecordFn      *moejs.Object
	modLoader            *moduleLoader
	esmLoader            *esmLoader
	pkgCtx               *modules.PackageContext
	pkgCtxProvider       func() *modules.PackageContext
	prepareDynamicImport func(ctx context.Context, specifier, referrer string) error
	nodeAPI              *moejsnode.API
	nodeBufferObj        *moejs.Object

	arrayProto         *moejs.Object
	arrayReserved      map[string]bool
	backgroundWarnings backgroundWarningBuffer

	// Loop-goroutine-only metadata maps for help() and snapshot classification.
	nativeHostDocs map[weak.Pointer[moejs.Object]]hostDoc
	requireDocs    map[weak.Pointer[moejs.Object]]hostDoc
	lazyHelp       map[string][]*lazyHelpMember
	inputHostDocs  map[*moejs.Object]hostDoc
	inputHostOrder []*moejs.Object
	modDocs        map[*moejs.Object]moduleDoc

	// Only initial, trusted bootstraps can publish shortcut identities.
	bootstrapGlobals  map[string]*moejs.Object
	inspectionGlobals map[string]inspectionGlobal

	unavailableCaps     map[string]UnavailableCapability
	unavailableCapsList []UnavailableCapability
	misuseHints         []MisuseHint

	turnSeq             atomic.Int64
	bootstrapSeq        atomic.Int64
	turnLines           sync.Map // filename -> userLineCount (int)
	pendingSyntheticErr atomic.Pointer[error]

	// Loop-goroutine-only state for tracking unhandled rejections within a job.
	afterJob         []func()
	rejectionTracker map[*moejs.Object]moejs.Value

	onConsole            func(ConsoleEntry)
	onTimerError         func(*EvalError)
	onUnhandledRejection func(PromiseRejectionEvent)
	redact               func(string) string
	redactPreviewEdge    func(string, bool) (string, bool)
	lastPreviewLength    importedPreviewLength

	inputLimits     InputLimits
	maxResultBytes  int
	samplePreviews  bool
	interruptGrace  time.Duration
	baseCtx         context.Context
	baseCancel      context.CancelFunc
	withHostContext func(context.Context) context.Context
	scopeMu         sync.RWMutex
	scopes          map[int64]*evalScope

	logMu        sync.Mutex
	logs         []ConsoleEntry
	closed       atomic.Bool
	esmResetOnce sync.Once
}

var (
	slotBootstrapOnce   sync.Once
	slotBootstrapScript *moejs.Script
	slotBootstrapErr    error
)

const bootstrapFilename = "<doro-bootstrap>"

func compiledSlotBootstrap() (*moejs.Script, error) {
	slotBootstrapOnce.Do(func() {
		slotBootstrapScript, slotBootstrapErr = moejs.CompileScript(bootstrapFilename, slotBootstrapJS)
	})
	return slotBootstrapScript, slotBootstrapErr
}

const slotBootstrapJS = `(function(takePendingErr, subscribeTracked, resolvePromiseVal, isPromise, wrapMicrotask, trackSettlement, subscribe) {
  const slots = Object.create(null);
  const windowGlobal = globalThis;
  const defineProp = Object.defineProperty;
  const tryDefineProp = Reflect.defineProperty;
  const tryDeleteProp = Reflect.deleteProperty;
  const isExtensible = Object.isExtensible;
  const getOwnDesc = Object.getOwnPropertyDescriptor;
  const getOwnNames = Object.getOwnPropertyNames;
  const uncurryThis = Function.prototype.bind.bind(Function.prototype.call);
  const hasOwn = uncurryThis(Object.prototype.hasOwnProperty);
  const lookupGetter = uncurryThis(Object.prototype.__lookupGetter__);
  const createObj = Object.create;
  const IntrinsicTypeError = TypeError;

` + promiseReactionJS + `
  let underscoreVal = undefined;
  let underscoreUserOwned = false;
  let errorVal = undefined;
  const historyRing = createObj(null);
  let historyStart = 0;
  let historyEnd = 0;

  function makeAccessorDesc(getter, setter) {
    const d = createObj(null);
    d.configurable = true;
    d.enumerable = true;
    d.get = getter;
    d.set = setter;
    return d;
  }
  function makeDataDesc(val, configurable, enumerable, writable) {
    const d = createObj(null);
    if (configurable !== undefined) d.configurable = configurable;
    if (enumerable !== undefined) d.enumerable = enumerable;
    if (writable !== undefined) d.writable = writable;
    d.value = val;
    return d;
  }

  {
` + reloadThenJS + `
  }

  // Wrap queueMicrotask so callbacks capture the registering asyncScope.
  const nativeQueueMicrotask = typeof globalThis.queueMicrotask === "function" ? globalThis.queueMicrotask : null;
  if (nativeQueueMicrotask) {
    const wrappedQM = {
      queueMicrotask(cb) {
        if (typeof cb !== "function") {
          return nativeQueueMicrotask(cb);
        }
        return nativeQueueMicrotask(wrapMicrotask(cb));
      }
    }.queueMicrotask;
    defineProp(globalThis, "queueMicrotask", makeDataDesc(wrappedQM, true, false, true));
  }

  function underscoreGet() {
    return underscoreVal;
  }
  function underscoreSet(v) {
    underscoreUserOwned = true;
    underscoreVal = v;
  }
  defineProp(globalThis, "_", makeAccessorDesc(underscoreGet, underscoreSet));

  function autoUnderscore() {
    return !underscoreUserOwned && hasOwn(windowGlobal, "_") &&
      lookupGetter(windowGlobal, "_") === underscoreGet;
  }

  function syncPendingError() {
    if (typeof takePendingErr === "function") {
      const p = takePendingErr();
      if (p !== null) {
        errorVal = p;
      }
    }
  }
  function errorGet() {
    syncPendingError();
    return errorVal;
  }
  function errorSet(v) {
    if (typeof takePendingErr === "function") {
      takePendingErr();
    }
    errorVal = v;
  }
  defineProp(globalThis, "_error", makeAccessorDesc(errorGet, errorSet));

  function install(name, slot) {
    const getter = function() { return slot.value; };
    const setter = function(v) {
      if (slot.isConst) {
        throw new IntrinsicTypeError("Assignment to constant variable '" + name + "'.");
      }
      slot.value = v;
    };
    defineProp(windowGlobal, name, makeAccessorDesc(getter, setter));
    slot.getter = getter;
  }
  function installLive(name, slot) {
    const getter = function() {
      return slot.liveNamespace ? slot.liveTarget : slot.liveTarget[slot.liveExport];
    };
    const setter = function() {
      throw new IntrinsicTypeError("Assignment to constant variable.");
    };
    defineProp(windowGlobal, name, makeAccessorDesc(getter, setter));
    slot.getter = getter;
  }
  function def(name, value, isConst) {
    const slot = slots[name];
    const desc = getOwnDesc(windowGlobal, name);
    if (slot && !slot.live && desc && hasOwn(desc, "get") && desc.get === slot.getter) {
      slot.value = value;
      slot.isConst = !!isConst;
    } else {
      const next = { value: value, isConst: !!isConst, live: false, liveTarget: undefined, liveExport: "", liveNamespace: false, getter: null };
      install(name, next);
      slots[name] = next;
    }
    if (name === "_") {
      underscoreUserOwned = true;
    }
  }
  function defLive(name, ns, exportName, isNamespace) {
    const next = {
      value: undefined,
      isConst: true,
      live: true,
      liveTarget: ns,
      liveExport: exportName,
      liveNamespace: !!isNamespace,
      getter: null
    };
    installLive(name, next);
    slots[name] = next;
    if (name === "_") {
      underscoreUserOwned = true;
    }
  }
  function commitLiveImports(entries) {
    const len = entries.length;
    const extensible = isExtensible(windowGlobal);
    const snapshots = createObj(null);
    for (let i = 0; i < len; i++) {
      const entry = entries[i];
      const name = entry[0];
      const desc = getOwnDesc(windowGlobal, name);
      if (desc) {
        if (!desc.configurable) {
          throw new IntrinsicTypeError("Cannot redefine property: " + name);
        }
      } else if (!extensible) {
        throw new IntrinsicTypeError("Cannot define property " + name + ", object is not extensible");
      }
      const prevSlot = slots[name];
      const snap = createObj(null);
      snap.name = name;
      snap.hadProp = !!desc;
      snap.desc = desc;
      snap.hadSlot = !!prevSlot;
      snap.slot = prevSlot || null;
      snapshots[i] = snap;
    }
    const prevUnderscoreOwned = underscoreUserOwned;
    let applied = 0;
    try {
      for (let i = 0; i < len; i++) {
        const entry = entries[i];
        defLive(entry[0], entry[1], entry[2], entry[3]);
        applied = i + 1;
      }
    } catch (err) {
      underscoreUserOwned = prevUnderscoreOwned;
      for (let i = applied - 1; i >= 0; i--) {
        const snap = snapshots[i];
        if (snap.hadSlot) {
          slots[snap.name] = snap.slot;
        } else {
          delete slots[snap.name];
        }
        try {
          if (snap.hadProp) {
            defineProp(windowGlobal, snap.name, snap.desc);
          } else {
            tryDeleteProp(windowGlobal, snap.name);
          }
        } catch (_) {}
      }
      throw err;
    }
  }
  function ensureVar(name) {
    if (name === "_") {
      return;
    }
    if (slots[name]) {
      const slot = slots[name];
      const desc = getOwnDesc(windowGlobal, name);
      if (slot.live) {
        const currentVal = slot.liveNamespace ? slot.liveTarget : slot.liveTarget[slot.liveExport];
        const next = { value: currentVal, isConst: false, live: false, liveTarget: undefined, liveExport: "", liveNamespace: false, getter: null };
        install(name, next);
        slots[name] = next;
        return;
      }
      if (!desc || !hasOwn(desc, "get") || desc.get !== slot.getter) {
        const next = { value: slot.value, isConst: false, live: false, liveTarget: undefined, liveExport: "", liveNamespace: false, getter: null };
        install(name, next);
        slots[name] = next;
        return;
      }
      slot.isConst = false;
      return;
    }
    if (hasOwn(windowGlobal, name)) {
      const existing = windowGlobal[name];
      const slot = { value: existing, isConst: false, live: false, liveTarget: undefined, liveExport: "", liveNamespace: false, getter: null };
      install(name, slot);
      slots[name] = slot;
      return;
    }
    const slot = { value: undefined, isConst: false, live: false, liveTarget: undefined, liveExport: "", liveNamespace: false, getter: null };
    install(name, slot);
    slots[name] = slot;
  }
  function listSlots(liveLimit) {
    const out = createObj(null);
    let n = 0;
    for (const k in slots) {
      const slot = slots[k];
      if (liveLimit) {
        if (n >= liveLimit) break;
        const desc = getOwnDesc(windowGlobal, k);
        if (!desc || !hasOwn(desc, "get") || desc.get !== slot.getter) continue;
      }
      const item = createObj(null);
      item.name = k;
      item.isConst = slot.isConst;
      item.isLive = !!slot.live;
      if (slot.live) {
        try {
          item.value = slot.liveNamespace ? slot.liveTarget : slot.liveTarget[slot.liveExport];
        } catch (_) {
          item.value = undefined;
        }
      } else {
        item.value = slot.value;
      }
      out[n] = item;
      n++;
    }
    out.len = n;
    return out;
  }
  function restoreSlot(name, value, isConst) {
    const existing = getOwnDesc(windowGlobal, name);
    const curSlot = slots[name];
    const isConfigurable = !existing || (hasOwn(existing, "configurable") && existing.configurable);
    const sameMutableSlot = !!(existing && curSlot && !curSlot.live && hasOwn(existing, "get") && existing.get === curSlot.getter);
    if (existing && !isConfigurable && !sameMutableSlot) {
      throw new IntrinsicTypeError("Cannot restore non-configurable global '" + name + "'.");
    }
    def(name, value, !!isConst);
  }
  function recordResult(seq, val) {
    let ref = "";
    if (seq > 0) {
      const key = "_" + seq;
      try {
        defineProp(windowGlobal, key, makeDataDesc(val, true, true, true));
        ref = key;
        historyRing[historyEnd] = key;
        historyEnd++;
        if (historyEnd - historyStart > 64) {
          delete historyRing[historyStart];
          historyStart++;
        }
      } catch (_) {}
    }
    if (autoUnderscore()) {
      underscoreVal = val;
      if (!ref) ref = "_";
    } else {
      underscoreUserOwned = true;
    }
    return ref;
  }
  function recordError(errVal) {
    try {
      if (typeof takePendingErr === "function") {
        takePendingErr();
      }
      if ((hasOwn(windowGlobal, "_error") && lookupGetter(windowGlobal, "_error") === errorGet) ||
          tryDefineProp(windowGlobal, "_error", makeAccessorDesc(errorGet, errorSet))) {
        errorVal = errVal;
      } else {
        tryDefineProp(windowGlobal, "_error", makeDataDesc(errVal));
      }
    } catch (_) {}
  }
  function listHistory() {
    const out = createObj(null);
    let n = 0;
    for (let i = historyStart; i < historyEnd; i++) {
      const key = historyRing[i];
      if (hasOwn(windowGlobal, key)) {
        out[n] = key;
        n++;
      }
    }
    out.len = n;
    return out;
  }
  function safeOwnMember(obj, key) {
    if (hasOwn(obj, key) && lookupGetter(obj, key) === undefined) {
      return obj[key];
    }
  }
  const reSource = uncurryThis(lookupGetter(RegExp.prototype, "source"));
  const reFlags = ["global", "ignoreCase", "multiline", "dotAll", "unicode", "sticky"];
  for (let i = 0; i < reFlags.length; i++) {
    reFlags[i] = uncurryThis(lookupGetter(RegExp.prototype, reFlags[i]));
  }
  function regexpParts(obj) {
    const parts = createObj(null);
    parts.source = reSource(obj);
    let flags = "";
    for (let i = 0; i < reFlags.length; i++) {
      if (reFlags[i](obj)) flags += "gimsuy"[i];
    }
    parts.flags = flags;
    return parts;
  }
` + asyncIteratorJS + `
  return {
    def: def,
    commitLiveImports: commitLiveImports,
    ensureVar: ensureVar,
    noResult: Symbol("doro.no_result"),
    wrapAsyncIter: wrapAsyncIter,
    forwardRecord: forwardRecord,
    promiseResolve: wrappedResolve,
    async observeAwait(input, deliver, iterator) {
      let result;
      try {
        result = await input;
        if (iterator) result = forwardRecord(result);
      } catch (reason) { deliver(reason, true); return }
      deliver(result, false);
    },
    listSlots: listSlots,
    restoreSlot: restoreSlot,
    recordResult: recordResult,
    autoUnderscore: autoUnderscore,
    recordError: recordError,
    listHistory: listHistory,
    regexpParts: regexpParts,
    mapSize: lookupGetter(Map.prototype, "size"),
    setSize: lookupGetter(Set.prototype, "size"),
    safeOwnMember: safeOwnMember,
    wrapRequire: (load, refresh) => ({
      require(name) { return load(name); },
      reload(name) { return refresh(name); }
    }),
  };
})`

// NewRuntime creates and initializes a new JS Runtime and its single-goroutine EventLoop.
func NewRuntime(opts RuntimeOptions) (*Runtime, error) {
	parent, err := decorateHostContext(context.Background(), opts.WithHostContext)
	if err != nil {
		return nil, fmt.Errorf("%w: WithHostContext: %v", ErrInvalidInput, err)
	}
	baseCtx, baseCancel := context.WithCancel(parent)
	grace := opts.InterruptGrace
	if grace <= 0 {
		grace = DefaultInterruptGrace
	}
	var unavailMap map[string]UnavailableCapability
	var unavailList []UnavailableCapability
	if len(opts.UnavailableCapabilities) > 0 {
		unavailMap = make(map[string]UnavailableCapability, len(opts.UnavailableCapabilities))
		unavailList = make([]UnavailableCapability, 0, len(opts.UnavailableCapabilities))
		for _, uc := range opts.UnavailableCapabilities {
			name := strings.TrimSpace(uc.Name)
			if name == "" {
				continue
			}
			reason := strings.TrimSpace(uc.Reason)
			if reason == "" {
				reason = "not mounted in this window"
			}
			norm := UnavailableCapability{
				Name:        name,
				Reason:      reason,
				OwnerModule: strings.TrimSpace(uc.OwnerModule),
			}
			if _, exists := unavailMap[name]; !exists {
				unavailList = append(unavailList, norm)
			} else {
				for i := range unavailList {
					if unavailList[i].Name == name {
						unavailList[i] = norm
						break
					}
				}
			}
			unavailMap[name] = norm
		}
	}
	var hints []MisuseHint
	if len(opts.MisuseHints) > 0 {
		hints = make([]MisuseHint, len(opts.MisuseHints))
		copy(hints, opts.MisuseHints)
	}

	// Snapshot available modules off-loop once during NewRuntime initialization so
	// help() and require.available() never block the single-threaded EventLoop on external I/O.
	precomputedAvailable := snapshotAvailableModules(opts.Modules)

	r := &Runtime{
		onConsole:            opts.OnConsole,
		onTimerError:         opts.OnTimerError,
		onUnhandledRejection: opts.OnUnhandledRejection,
		redact:               opts.Redact,
		rejectionTracker:     make(map[*moejs.Object]moejs.Value),
		inputLimits:          opts.InputLimits.normalize(),
		maxResultBytes:       normalizeMaxResultBytes(opts.MaxResultBytes),
		samplePreviews:       opts.SamplePreviews,
		redactPreviewEdge:    opts.RedactPreviewEdge,
		interruptGrace:       grace,
		baseCtx:              baseCtx,
		baseCancel:           baseCancel,
		withHostContext:      opts.WithHostContext,
		scopes:               make(map[int64]*evalScope),
		nativeHostDocs:       make(map[weak.Pointer[moejs.Object]]hostDoc),
		requireDocs:          make(map[weak.Pointer[moejs.Object]]hostDoc),
		inputHostDocs:        make(map[*moejs.Object]hostDoc),
		modDocs:              make(map[*moejs.Object]moduleDoc),
		unavailableCaps:      unavailMap,
		unavailableCapsList:  unavailList,
		misuseHints:          hints,
		pkgCtx:               opts.PackageContext,
		pkgCtxProvider:       opts.PackageContextProvider,
		prepareDynamicImport: opts.PrepareDynamicImport,
	}

	r.esmLoader = newESMLoader(r, opts.ESMResolver)

	r.loop = NewEventLoop(EventLoopConfig{
		MaxCallStackSize: opts.MaxCallStackSize,
		MemoryLimit:      opts.MemoryLimit,
		Importer:         r.esmLoader.importer,
		OnTimerError: func(err *EvalError) {
			if r.onTimerError != nil {
				r.onTimerError(err)
			}
		},
		OnJobComplete: r.finishJob,
		OnAsyncError:  r.reportAsyncError,
		MapError: func(err error) *EvalError {
			return r.mapRuntimeError("<timer>", err)
		},
		MapRejection: func(reason moejs.Value) *EvalError {
			return r.mapRejectedReason("<promise>", reason)
		},
		CheckScopeCanceled: r.syncScopeCanceled,
	})

	initErr := make(chan error, 1)
	ok := r.loop.RunOnLoop(func(vm *moejs.Runtime) {
		realm := vm.Realm()

		installConsole(vm, r.loop.CurrentConsoleContext, r.redact, func(entry ConsoleEntry) {
			if r.loop.IsClosing() {
				return
			}
			if r.onConsole != nil {
				r.onConsole(entry)
				return
			}
			r.logMu.Lock()
			r.logs = append(r.logs, entry)
			r.logMu.Unlock()
		}, r.checkConsoleAbort)

		r.goErrorCtor, r.goErrorProto = installGoError(realm)
		r.rangeErrorCtor = realm.ErrorConstructorFor(moejsengine.KindRangeError)

		// Track per-promise unhandled rejections on the loop goroutine without
		// invoking user toString() eagerly; format only unhandled rejections in
		// flushUnhandledRejections() if a listener is attached.
		vm.SetPromiseRejectionTracker(func(p moejs.Value, op moejs.PromiseRejectionOperation) {
			if r.loop.IsClosing() || !p.IsObject() {
				return
			}
			pObj := p.AsObject()
			if op == moejs.PromiseRejectionHandle {
				delete(r.rejectionTracker, pObj)
				return
			}
			_, reason, _ := moejs.PromiseResult(p)
			r.rejectionTracker[pObj] = reason
		})

		r.objectCtor = realm.ObjectCtor
		r.objectProto = realm.ObjectPrototype
		if hop, ok := safeGetProp(realm, realm.ObjectPrototype, "hasOwnProperty"); ok && isCallable(hop) {
			r.hasOwnProperty = hop.AsObject()
		}
		if mapCtor := getGlobal(realm, "Map"); mapCtor.IsObject() {
			if pVal, ok := safeGetProp(realm, mapCtor.AsObject(), "prototype"); ok && pVal.IsObject() {
				r.mapProto = pVal.AsObject()
				if fe, ok := safeGetProp(realm, r.mapProto, "forEach"); ok && isCallable(fe) {
					r.mapForEach = fe.AsObject()
				}
			}
		}
		if setCtor := getGlobal(realm, "Set"); setCtor.IsObject() {
			if pVal, ok := safeGetProp(realm, setCtor.AsObject(), "prototype"); ok && pVal.IsObject() {
				r.setProto = pVal.AsObject()
				if fe, ok := safeGetProp(realm, r.setProto, "forEach"); ok && isCallable(fe) {
					r.setForEach = fe.AsObject()
				}
			}
		}
		if dateCtor := getGlobal(realm, "Date"); dateCtor.IsObject() {
			if pVal, ok := safeGetProp(realm, dateCtor.AsObject(), "prototype"); ok && pVal.IsObject() {
				if iso, ok := safeGetProp(realm, pVal.AsObject(), "toISOString"); ok && isCallable(iso) {
					r.dateToISO = iso.AsObject()
				}
			}
		}
		if jsonObjVal := getGlobal(realm, "JSON"); jsonObjVal.IsObject() {
			if parseVal, ok := safeGetProp(realm, jsonObjVal.AsObject(), "parse"); ok && isCallable(parseVal) {
				r.jsonParseFn = parseVal.AsObject()
			}
		}
		// Touch late globals Promise, eval, and queueMicrotask before running bootstrap.
		_ = getGlobal(realm, "queueMicrotask")
		if evalVal := getGlobal(realm, "eval"); isCallable(evalVal) {
			r.origEvalFn = evalVal.AsObject()
		}
		r.thenKey = realm.KeyFromGoString("then")
		r.constructorKey = realm.KeyFromGoString("constructor")
		if promCtor := getGlobal(realm, "Promise"); promCtor.IsObject() {
			r.promiseCtor = promCtor.AsObject()
			if protoVal, ok := safeGetProp(realm, r.promiseCtor, "prototype"); ok && protoVal.IsObject() {
				r.promiseProto = protoVal.AsObject()
				if thenVal, ok := safeGetProp(realm, r.promiseProto, "then"); ok && isCallable(thenVal) {
					r.promiseThen = thenVal.AsObject()
				}
			}
			if resVal, ok := safeGetProp(realm, r.promiseCtor, "resolve"); ok && isCallable(resVal) {
				r.promiseResolve = resVal.AsObject()
			}
		}

		bootScript, err := compiledSlotBootstrap()
		if err != nil {
			initErr <- err
			return
		}
		bootFactoryVal, err := vm.RunScript(bootScript)
		if err != nil {
			initErr <- err
			return
		}
		if !isCallable(bootFactoryVal) {
			initErr <- errors.New("slot bootstrap did not evaluate to function")
			return
		}

		takePendingErr := makeHostFunc(realm, "takePendingErr", 0, func(rlm *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
			ptr := r.pendingSyntheticErr.Swap(nil)
			if ptr == nil || *ptr == nil {
				return moejs.Null(), nil
			}
			return objVal(r.newGoError(vm, *ptr)), nil
		})
		isPromiseFn := makeHostFunc(realm, "isPromise", 1, func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
			return moejs.Bool(nativePromise(moejs.Arg(args, 0)) != nil), nil
		})
		subscribeTrackedFn := makeHostFunc(realm, "subscribeTracked", 3, r.subscribeTracked)
		resolvePromiseValFn := makeHostFunc(realm, "resolvePromiseVal", 5, r.resolvePromiseValue)
		wrapMicrotaskFn := makeHostFunc(realm, "wrapMicrotask", 1, r.loop.wrapMicrotask)
		trackSettlementFn := makeHostFunc(realm, "trackSettlement", 1, r.trackSettlement)
		subscribeFn := makeHostFunc(realm, "subscribe", 4, r.subscribe)

		val, err := vm.CallFunction(bootFactoryVal, moejs.Undefined(),
			objVal(takePendingErr),
			objVal(subscribeTrackedFn),
			objVal(resolvePromiseValFn),
			objVal(isPromiseFn),
			objVal(wrapMicrotaskFn),
			objVal(trackSettlementFn),
			objVal(subscribeFn),
		)
		if err != nil {
			initErr <- err
			return
		}
		if !val.IsObject() {
			initErr <- errors.New("slot bootstrap factory returned non-object")
			return
		}
		obj := val.AsObject()
		getField := func(name string) moejs.Value {
			v, _ := safeGetProp(realm, obj, name)
			return v
		}
		getCallable := func(name string) *moejs.Object {
			v := getField(name)
			if isCallable(v) {
				return v.AsObject()
			}
			return nil
		}

		r.defFn = getField("def")
		r.varFn = getField("ensureVar")
		r.noResSym = getField("noResult")
		r.observeAwait = getCallable("observeAwait")
		r.forwardRecordFn = getCallable("forwardRecord")
		if pr := getCallable("promiseResolve"); pr != nil {
			r.promiseResolve = pr
		}
		if promCtor := getGlobal(realm, "Promise"); promCtor.IsObject() {
			if protoVal, ok := safeGetProp(realm, promCtor.AsObject(), "prototype"); ok && protoVal.IsObject() {
				if thenVal, ok := safeGetProp(realm, protoVal.AsObject(), "then"); ok && isCallable(thenVal) {
					r.loop.patchedPromiseThen = thenVal.AsObject()
				}
			}
		}
		if r.observeAwait == nil || r.promiseResolve == nil || r.promiseCtor == nil || r.promiseThen == nil {
			initErr <- errors.New("await bootstrap is incomplete")
			return
		}

		// Preserve original Array.prototype and reserved property names.
		r.arrayProto = realm.ArrayPrototype
		r.arrayReserved = map[string]bool{"then": true, "toJSON": true}
		for p := r.arrayProto; p != nil; p = p.Proto() {
			for _, k := range p.OwnPropertyKeys() {
				if name, ok := propKeyToString(k); ok {
					r.arrayReserved[name] = true
				}
			}
		}

		r.wrapAsyncIterFn = getCallable("wrapAsyncIter")
		r.commitLiveImportsFn = getCallable("commitLiveImports")
		r.awaitGuard = r.makeAwaitGuard(vm)
		r.publicAwaitGuard = r.makePublicAwaitGuard(vm)
		// One immutable, non-enumerable VM property exposing ONLY the isolated public await guard.
		if err := defineDataProp(realm, realm.Global, awaitGuardName, r.publicAwaitGuard, false, false, false); err != nil {
			initErr <- err
			return
		}
		r.listSlotsFn = getCallable("listSlots")
		r.restoreSlotFn = getCallable("restoreSlot")
		r.recordResultFn = getCallable("recordResult")
		r.autoUnderscoreFn = getCallable("autoUnderscore")
		r.recordErrorFn = getCallable("recordError")
		r.listHistoryFn = getCallable("listHistory")
		r.safeOwnMemberFn = getCallable("safeOwnMember")
		r.regexpParts = getCallable("regexpParts")
		r.mapSize = getCallable("mapSize")
		r.setSize = getCallable("setSize")
		r.wrapRequire = getCallable("wrapRequire")
		if r.wrapRequire == nil {
			initErr <- errors.New("missing require bootstrap helpers")
			return
		}

		r.modLoader = newModuleLoader(r, opts.Modules, opts.ModuleLimits, precomputedAvailable)
		_ = defineGlobalProp(realm, "require", r.modLoader.makeRequireFunc(vm, nil))

		// Expose Node.js global alias (global === globalThis, non-enumerable)
		// while leaving browser-only window and self strictly undefined.
		_ = defineDataProp(realm, realm.Global, "global", objVal(realm.Global), true, false, true)

		// Install moejs/node strictly for node:buffer + global Buffer (FS: nil!).
		// Wrap ImportHooks for dynamic import() scope attribution first so
		// moejs/node.Install preserves our Load/Link wrappers while chaining Meta.
		r.esmLoader.installScopeWrapper(vm)
		r.loop.activeModuleEvalOrigin = r.esmLoader.activeModuleEvalOrigin
		r.loop.adoptSharedModuleOrigin = r.esmLoader.adoptSharedModuleOrigin
		r.loop.onJobsEmpty = r.esmLoader.clearPendingOrigins
		nodeAPI, nodeErr := moejsnode.Install(newNodeLoopAdapter(r.loop), moejsnode.Options{
			FS:     nil,
			Buffer: true,
		})
		if nodeErr != nil {
			initErr <- fmt.Errorf("install node:buffer: %w", nodeErr)
			return
		}
		r.nodeAPI = nodeAPI
		if bufMod, bufErr := r.esmLoader.nodeBufferModule(); bufErr == nil && bufMod != nil {
			if loadErr := vm.Load(bufMod); loadErr != nil {
				initErr <- fmt.Errorf("load node:buffer: %w", loadErr)
				return
			}
			if defExp, ok := vm.Export("default"); ok && defExp.IsObject() {
				r.nodeBufferObj = defExp.AsObject()
			}
		}

		r.installBuiltins(vm)
		r.captureInspectionGlobals(vm)

		// Register Runtime's internal JS roots for MemoryLimit live measurements,
		// and reset bootstrap allocation so initial setup does not consume user budget.
		if opts.MemoryLimit > 0 {
			vm.AddLiveRoots(r.collectLiveRoots)
			vm.ResetAllocation()
		}

		initErr <- nil
	})
	if !ok {
		r.Close()
		return nil, errors.New("failed to initialize engine runtime")
	}
	if err := <-initErr; err != nil {
		r.Close()
		return nil, err
	}
	return r, nil
}

func (r *Runtime) collectLiveRoots(add func(moejs.Value)) {
	add(r.defFn)
	add(r.varFn)
	add(r.noResSym)
	add(r.awaitGuard)
	add(r.publicAwaitGuard)
	for _, o := range []*moejs.Object{
		r.wrapAsyncIterFn, r.commitLiveImportsFn, r.listSlotsFn, r.restoreSlotFn, r.recordResultFn,
		r.autoUnderscoreFn, r.recordErrorFn, r.listHistoryFn, r.safeOwnMemberFn,
		r.wrapRequire, r.goErrorCtor, r.goErrorProto, r.promiseCtor,
		r.promiseResolve, r.promiseThen, r.origEvalFn, r.observeAwait, r.forwardRecordFn,
		r.nodeBufferObj,
	} {
		if o != nil {
			add(objVal(o))
		}
	}
	if r.modLoader != nil {
		for _, mod := range r.modLoader.cache {
			if mod != nil && mod.moduleObj != nil {
				add(objVal(mod.moduleObj))
			}
		}
	}
	for p, reason := range r.rejectionTracker {
		if p != nil {
			add(objVal(p))
		}
		add(reason)
	}
}

func (r *Runtime) reportAsyncError(scopeID int64, err error) {
	if scope := r.getScope(scopeID); scope != nil && !scope.outcomeSent.Load() && scope.commitRuntimeError != nil {
		scope.commitRuntimeError(err)
		return
	}
	if r.onTimerError != nil && !r.loop.IsClosing() {
		r.onTimerError(r.mapRuntimeError("<async>", err))
	}
}

func (r *Runtime) finishJob() {
	r.flushUnhandledRejections()
	ready := r.afterJob
	r.afterJob = nil
	for _, commit := range ready {
		commit()
	}
}

func (r *Runtime) flushUnhandledRejections() {
	if len(r.rejectionTracker) == 0 || r.loop.hasContinuations() {
		return
	}
	if r.loop.IsClosing() {
		clear(r.rejectionTracker)
		return
	}
	if r.onUnhandledRejection == nil {
		clear(r.rejectionTracker)
		return
	}
	rawReasons := make([]moejs.Value, 0, len(r.rejectionTracker))
	for p, reason := range r.rejectionTracker {
		rawReasons = append(rawReasons, reason)
		delete(r.rejectionTracker, p)
	}
	// Format unhandled rejection reasons with execScope cleared so custom
	// toString() runs unattributed and cannot affect any live turn.
	r.loop.clearExecScopeForDrain()
	for _, reason := range rawReasons {
		if r.loop.IsClosing() {
			break
		}
		evt := PromiseRejectionEvent{
			Handled: false,
			Reason:  safeValueString(reason),
			Err:     r.mapRejectedReason("<promise>", reason),
		}
		r.onUnhandledRejection(evt)
	}
}

// Loop returns the underlying EventLoop.
func (r *Runtime) Loop() *EventLoop {
	return r.loop
}

// Activity returns the current background activity snapshot for this runtime.
func (r *Runtime) Activity() BackgroundActivity {
	if r == nil || r.loop == nil {
		return BackgroundActivity{State: "stopped"}
	}
	return r.loop.BackgroundActivity()
}

// RuntimeStats is an engine-owned snapshot of runtime counters so underlying
// engine types never leak across the engine boundary. Allocation counters populate only
// when RuntimeOptions.MemoryLimit > 0.
type RuntimeStats struct {
	AllocatedBytes        int64
	RequestAllocatedBytes int64
	LiveBytes             int64
	Objects               int64
	Strings               int64
	Shapes                int64
	MemoryLimitHits       int64
	Interrupts            int64
	ICEntries             int
	PendingJobs           int
	RegisterStackBytes    int64
}

func fromMoeStats(s moejs.Stats) RuntimeStats {
	return RuntimeStats{
		AllocatedBytes:        s.AllocatedBytes,
		RequestAllocatedBytes: s.RequestAllocatedBytes,
		LiveBytes:             s.LiveBytes,
		Objects:               s.Objects,
		Strings:               s.Strings,
		Shapes:                s.Shapes,
		MemoryLimitHits:       s.MemoryLimitHits,
		Interrupts:            s.Interrupts,
		ICEntries:             s.ICEntries,
		PendingJobs:           s.PendingJobs,
		RegisterStackBytes:    s.RegisterStackBytes,
	}
}

// Stats returns a point-in-time snapshot of runtime statistics (safe from
// off-loop goroutines; returns ErrRuntimeClosed if closed).
func (r *Runtime) Stats() (RuntimeStats, error) {
	if r == nil || r.closed.Load() || r.loop.IsClosing() {
		return RuntimeStats{}, ErrRuntimeClosed
	}
	if r.loop.OnLoopGoroutine() {
		return fromMoeStats(r.loop.vm.Stats()), nil
	}
	var st RuntimeStats
	err := r.loop.RunSync(func(vm *moejs.Runtime) {
		st = fromMoeStats(vm.Stats())
	})
	return st, err
}

// Logs returns a snapshot of all captured console entries (when OnConsole is nil).
func (r *Runtime) Logs() []ConsoleEntry {
	r.logMu.Lock()
	defer r.logMu.Unlock()
	out := make([]ConsoleEntry, len(r.logs))
	copy(out, r.logs)
	return out
}

// ClearLogs clears the captured console buffer.
func (r *Runtime) ClearLogs() {
	r.logMu.Lock()
	r.logs = nil
	r.logMu.Unlock()
}

// Eval compiles and evaluates one turn of JS code with per-turn inputs.
// Syntax errors are returned before any JS execution occurs.
func (r *Runtime) Eval(ctx context.Context, code string, inputs map[string]any) (ExecResult, error) {
	return r.EvalWithOptions(ctx, code, inputs, EvalOptions{})
}

// LastTurnSeq includes nested public evaluations completed within a turn.
func (r *Runtime) LastTurnSeq() int64 { return r.turnSeq.Load() }

// reserveTurn keeps JS _n bindings, filenames and receipts in sync with a
// logical host that already has history from a previous VM.
func (r *Runtime) reserveTurn(minSeq int64) (int64, error) {
	for {
		prev := r.turnSeq.Load()
		next := max(prev+1, minSeq)
		if minSeq < 0 || next > MaxSafeInteger {
			return 0, fmt.Errorf("%w: turn sequence out of range", ErrInvalidInput)
		}
		if r.turnSeq.CompareAndSwap(prev, next) {
			return next, nil
		}
	}
}

// EvalWithOptions compiles and evaluates one turn of JS code with optional per-turn hooks.
// Supports reentrant/nested evaluations on the same Runtime while an outer turn is suspended
// on an async await (with empty JS call stack).
func (r *Runtime) EvalWithOptions(ctx context.Context, code string, inputs map[string]any, opts EvalOptions) (result ExecResult, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if r.closed.Load() {
		return ExecResult{}, ErrRuntimeClosed
	}
	if r.loop.OnLoopGoroutine() {
		return ExecResult{}, ErrLoopReentrant
	}

	preparedInputs, err := prepareInputs(inputs, r.inputLimits)
	if err != nil {
		return ExecResult{}, err
	}

	hostCtx := opts.HostBaseCtx
	if hostCtx == nil {
		hostCtx = ctx
	}
	hostCtx, err = decorateHostContext(hostCtx, r.withHostContext)
	if err != nil {
		return ExecResult{}, fmt.Errorf("%w: WithHostContext: %v", ErrInvalidInput, err)
	}

	var (
		seq      int64
		scopeID  int64
		filename string
	)
	if opts.Internal {
		bootSeq := r.bootstrapSeq.Add(1)
		scopeID = MaxSafeInteger + bootSeq
		filename = fmt.Sprintf("<bootstrap-%d>", bootSeq)
	} else {
		seq, err = r.reserveTurn(opts.MinTurnSeq)
		if err != nil {
			return ExecResult{}, err
		}
		filename = fmt.Sprintf("turn-%d.js", seq)
		scopeID = seq
	}
	attachSeq := func(e error) error {
		if seq > 0 {
			var ev *EvalError
			if errors.As(e, &ev) && ev.TurnSeq == 0 {
				ev.TurnSeq = seq
			}
		}
		return e
	}
	recordSynErr := func(e error) {
		if !opts.Internal {
			r.recordSyntheticError(e)
		}
	}

	compiled, err := CompileTurn(filename, code)
	if err != nil {
		err = attachSeq(err)
		recordSynErr(err)
		return ExecResult{TurnSeq: seq}, err
	}
	r.turnLines.Store(filename, compiled.LineCount)

	if err := ctx.Err(); err != nil {
		ev := &EvalError{
			Kind:     ErrKindInterrupted,
			TurnSeq:  seq,
			Message:  err.Error(),
			Filename: filename,
			Started:  false,
			Cause:    err,
		}
		recordSynErr(ev)
		return ExecResult{TurnSeq: seq}, ev
	}

	deadline, timed := ctx.Deadline()
	scope := &evalScope{
		scopeID: scopeID,
		ctx:     ctx,
		hostCtx: hostCtx,
		hosts:   &hostLifetime{deadline: deadline, timed: timed, frameCtx: opts.HostFrameCtx},
	}

	type outcome struct {
		res ExecResult
		err error
	}
	doneCh := make(chan outcome, 1)
	sendOutcome := func(out outcome) {
		if !scope.outcomeSent.CompareAndSwap(false, true) {
			return
		}
		if out.err != nil {
			scope.cancelHostCalls()
		}
		r.loop.LeaveScope(scopeID)
		select {
		case doneCh <- out:
		default:
		}
	}

	var (
		intMu       sync.Mutex
		intTok      uint64
		completed   bool
		interrupted atomic.Bool
		started     atomic.Bool
	)
	scope.onExitFunc = func(code int) {
		intMu.Lock()
		completed = true
		sendOutcome(outcome{
			res: ExecResult{
				TurnSeq:       seq,
				ExitRequested: true,
				ExitCode:      code,
			},
		})
		intMu.Unlock()
	}
	interruptCh := make(chan error, 1)
	scope.beginInterrupt = func(cause error) uint64 {
		intMu.Lock()
		if completed {
			intMu.Unlock()
			return 0
		}
		var tok uint64
		var cancelHosts bool
		if intTok == 0 {
			interrupted.Store(true)
			scope.aborted.Store(true)
			r.loop.CancelScope(scopeID)
			intTok = r.loop.BeginInterruptForScope(scopeID, cause)
			cancelHosts = true
		}
		tok = intTok
		intMu.Unlock()
		if cancelHosts {
			scope.cancelHostCalls()
			interruptCh <- cause
		}
		return tok
	}
	getInterruptTok := func() uint64 {
		intMu.Lock()
		tok := intTok
		intMu.Unlock()
		return tok
	}

	// Enter the loop scope and publish into r.scopes only after onExitFunc and
	// beginInterrupt are fully initialized so concurrent observers (e.g.
	// background OnConsole invoking syncCanceledScopes) never race on them.
	r.loop.EnterScope(scopeID, scope.hosts)
	r.registerScope(scope)
	defer func() {
		if r.samplePreviews && (err != nil || result.ExitRequested) {
			r.loop.RunOnLoop(func(*moejs.Runtime) { r.lastPreviewLength = importedPreviewLength{} })
		}
		scope.takeSourceWarnings(&result)
		r.unregisterScope(scopeID)
		r.loop.LeaveScope(scopeID)
	}()

	if opts.OnLogScopeStart != nil {
		opts.OnLogScopeStart(scopeID)
	}
	if opts.OnScopeStart != nil {
		opts.OnScopeStart(seq)
		if err := ctx.Err(); err != nil {
			intMu.Lock()
			completed = true
			tok := intTok
			intMu.Unlock()
			scope.aborted.Store(true)
			if tok != 0 {
				r.loop.EndInterrupt(tok, 0)
			}
			ev := &EvalError{
				Kind:     ErrKindInterrupted,
				TurnSeq:  seq,
				Message:  err.Error(),
				Filename: filename,
				Started:  false,
				Cause:    err,
			}
			recordSynErr(ev)
			return ExecResult{TurnSeq: seq}, ev
		}
	}

	var waitWatch func()
	if ctx.Done() != nil {
		var watchMu sync.Mutex
		var watchDone chan struct{}
		stopWatch := context.AfterFunc(ctx, func() {
			watchMu.Lock()
			ch := watchDone
			watchMu.Unlock()
			defer func() {
				if ch != nil {
					close(ch)
					return
				}
				watchMu.Lock()
				if watchDone != nil {
					close(watchDone)
				} else {
					watchDone = closedChan
				}
				watchMu.Unlock()
			}()
			scope.beginInterrupt(ctx.Err())
		})
		waitWatch = func() {
			if stopWatch() {
				return
			}
			watchMu.Lock()
			if watchDone == nil {
				watchDone = make(chan struct{})
			}
			ch := watchDone
			watchMu.Unlock()
			<-ch
		}
	}

	scheduled := r.loop.RunWithScope(scopeID, func(vm *moejs.Runtime) {
		realm := vm.Realm()
		defer func() {
			if rec := recover(); rec != nil {
				if scope.exitRequested.Load() {
					sendOutcome(outcome{
						res: ExecResult{
							TurnSeq:       seq,
							ExitRequested: true,
							ExitCode:      int(scope.exitCode.Load()),
						},
					})
					return
				}
				if _, isInt := rec.(*moejs.InterruptedError); isInt {
					return
				}
				if scope.aborted.Load() {
					return
				}
				intMu.Lock()
				if completed || intTok != 0 || scope.aborted.Load() {
					intMu.Unlock()
					return
				}
				completed = true
				intMu.Unlock()
				ev := &EvalError{
					Kind:     ErrKindRuntime,
					TurnSeq:  seq,
					Message:  fmt.Sprintf("internal runtime panic: %v", rec),
					Filename: filename,
				}
				if !opts.Internal {
					r.recordTurnErrorOnLoop(vm, objVal(r.newGoError(vm, ev)))
				}
				sendOutcome(outcome{res: ExecResult{TurnSeq: seq}, err: ev})
			}
		}()

		commitRuntimeError := func(err error) {
			if scope.exitRequested.Load() || scope.aborted.Load() {
				return
			}
			// If a MemoryLimitError interrupted the VM, clear the interrupt and
			// reset request allocation after reporting so the caller can inspect
			// Stats or issue subsequent turns (if live bytes remain under limit).
			var memErr *moejs.MemoryLimitError
			if errors.As(err, &memErr) {
				r.loop.ClearInterruptIfActive()
				vm.ResetAllocation()
			}
			mapped := attachSeq(r.mapRuntimeError(filename, err))
			if ev, ok := mapped.(*EvalError); ok && ev.Kind == ErrKindInterrupted {
				ev.Started = started.Load()
			}
			if scope.exitRequested.Load() || scope.aborted.Load() {
				return
			}
			intMu.Lock()
			if completed || intTok != 0 || scope.aborted.Load() || scope.exitRequested.Load() {
				intMu.Unlock()
				return
			}
			completed = true
			intMu.Unlock()
			if !opts.Internal {
				r.recordMoeErrorOnLoop(vm, err)
			}
			sendOutcome(outcome{res: ExecResult{TurnSeq: seq}, err: mapped})
		}
		scope.commitRuntimeError = commitRuntimeError

		abortBeforeStart := func() bool {
			ctxErr := ctx.Err()
			if !scope.aborted.Load() && !interrupted.Load() && ctxErr == nil {
				return false
			}
			intMu.Lock()
			scope.aborted.Store(true)
			interrupted.Store(true)
			completed = true
			intMu.Unlock()
			r.loop.CancelScope(scopeID)
			scope.cancelHostCalls()
			sendOutcome(outcome{
				res: ExecResult{TurnSeq: seq},
				err: &EvalError{
					Kind:     ErrKindInterrupted,
					TurnSeq:  seq,
					Message:  fmt.Sprint(ctxErr),
					Filename: filename,
					Started:  false,
					Cause:    ctxErr,
				},
			})
			return true
		}
		if abortBeforeStart() {
			return
		}
		r.loop.ClearInterruptIfActive()

		// Hold jobs during synchronous turn invocation and completion handler attachment,
		// then clear execScope (unattributed) before ReleaseJobs drains microtasks.
		var retVal moejs.Value
		var callErr error
		turnScope := r.loop.execScope

		realm.HoldJobs()

		factoryVal, err := realm.RunScript(compiled.Code)
		if err != nil {
			_ = r.loop.releaseJobsIsolated(0, err)
			commitRuntimeError(err)
			return
		}
		if !isCallable(factoryVal) {
			_ = r.loop.releaseJobsIsolated(0, nil)
			sendOutcome(outcome{
				res: ExecResult{TurnSeq: seq},
				err: &EvalError{
					Kind:     ErrKindRuntime,
					TurnSeq:  seq,
					Message:  "rewritten program did not evaluate to factory",
					Filename: filename,
				},
			})
			return
		}
		awaitGuard := r.awaitGuard
		if awaitGuard.IsUndefined() {
			awaitGuard = r.makeAwaitGuard(vm)
		}
		fnVal, err := callObj(realm, factoryVal.AsObject(), moejs.Undefined(), awaitGuard)
		if err != nil {
			_ = r.loop.releaseJobsIsolated(0, err)
			commitRuntimeError(err)
			return
		}
		if !isCallable(fnVal) {
			_ = r.loop.releaseJobsIsolated(0, nil)
			sendOutcome(outcome{
				res: ExecResult{TurnSeq: seq},
				err: &EvalError{
					Kind:     ErrKindRuntime,
					TurnSeq:  seq,
					Message:  "rewritten program did not evaluate to function",
					Filename: filename,
				},
			})
			return
		}

		jsInputs := r.materializeInputs(vm, preparedInputs, scope)

		if abortBeforeStart() {
			_ = r.loop.releaseJobsIsolated(0, nil)
			return
		}
		started.Store(true)
		pubGuard := r.publicAwaitGuard
		if pubGuard.IsUndefined() {
			pubGuard = r.makePublicAwaitGuard(vm)
		}
		retVal, callErr = r.loop.callWithDepthLimit(func() (moejs.Value, error) {
			return realm.CallObject(fnVal.AsObject(), moejs.Undefined(), []moejs.Value{
				objVal(jsInputs), r.defFn, r.varFn, r.noResSym, pubGuard,
			})
		})
		// Drain microtasks queued by synchronous turn execution BEFORE attaching
		// retVal.then(onFulfilled, onRejected) so foreground nested thenables
		// created by this turn finish before scope.outcomeSent flips to true.
		fnDrainErr := r.loop.releaseJobsIsolated(0, callErr)
		if fnDrainErr != nil {
			if intErr, ok := fnDrainErr.(*moejs.InterruptedError); ok {
				if ei, isExit := intErr.Value.(exitInterrupt); isExit && ei.scopeID != scope.scopeID {
					r.loop.ClearInterruptIfActive()
					if callErr != nil {
						r.loop.withAsyncScope(turnScope, func() { commitRuntimeError(callErr) })
						return
					}
					fnDrainErr = nil
				}
			}
			if fnDrainErr != nil {
				r.loop.withAsyncScope(turnScope, func() { commitRuntimeError(fnDrainErr) })
				return
			}
		}
		if scope.exitRequested.Load() || scope.aborted.Load() {
			return
		}

		finish := func(v moejs.Value, out outcome) {
			commit := func() {
				intMu.Lock()
				if completed || intTok != 0 || scope.aborted.Load() {
					intMu.Unlock()
					return
				}
				if cause := ctx.Err(); cause != nil {
					intMu.Unlock()
					scope.beginInterrupt(cause)
					return
				}
				completed = true
				intMu.Unlock()
				if !opts.Internal {
					if out.err != nil {
						r.recordTurnErrorOnLoop(vm, v)
					} else if !v.IsHole() && (r.noResSym.IsUndefined() || !sameValue(v, r.noResSym)) {
						out.res.ResultRef = r.recordTurnResultOnLoop(vm, seq, v)
						r.lastResultRef = out.res.ResultRef
						r.trackResult(out.res.ResultRef, v)
					}
				}
				if out.err == nil && r.samplePreviews {
					r.rememberPreviewLength(v, out.res)
				}
				sendOutcome(out)
			}
			if len(r.rejectionTracker) != 0 && !r.loop.hasContinuations() {
				if out.err != nil {
					scope.cancelHostCalls()
				}
				r.afterJob = append(r.afterJob, commit)
				return
			}
			commit()
		}
		guardOutcomePanic := func(fn func()) {
			defer func() {
				if rec := recover(); rec != nil {
					if scope.exitRequested.Load() {
						sendOutcome(outcome{
							res: ExecResult{
								TurnSeq:       seq,
								ExitRequested: true,
								ExitCode:      int(scope.exitCode.Load()),
							},
						})
						return
					}
					if _, isInt := rec.(*moejs.InterruptedError); isInt || scope.aborted.Load() {
						return
					}
					commitRuntimeError(fmt.Errorf("internal runtime panic: %v", rec))
				}
			}()
			fn()
		}
		sendResult := func(v moejs.Value) {
			guardOutcomePanic(func() {
				if scope.aborted.Load() || scope.exitRequested.Load() {
					return
				}
				if cause := ctx.Err(); cause != nil {
					scope.beginInterrupt(cause)
					return
				}
				if opts.Internal && r.LastTurnSeq() == 0 {
					r.captureGlobalHelp(vm)
					r.captureInspectionGlobals(vm)
				}
				var res ExecResult
				_, _ = r.loop.runBracketed(func() error {
					res = r.buildResult(vm, v)
					return nil
				})
				if r.closed.Load() || ctx.Err() != nil {
					if cause := ctx.Err(); cause != nil {
						scope.beginInterrupt(cause)
					} else {
						scope.aborted.Store(true)
					}
					return
				}
				res.TurnSeq = seq
				finish(v, outcome{res: res})
			})
		}

		if !retVal.IsObject() {
			r.loop.withAsyncScope(turnScope, func() {
				sendResult(retVal)
			})
			return
		}
		pObj := retVal.AsObject()
		// Fast path: when the async turn wrapper returns an already-settled
		// ordinary native Promise with unmodified Promise.prototype.then,
		// constructor, and [Symbol.species] (and no active module reload),
		// deliver the settled outcome directly without allocating JS reaction
		// closures or running an extra microtask drain.
		if pObj.Class() == moejsengine.ClassPromise &&
			(r.modLoader == nil || r.modLoader.reload == nil) &&
			r.promiseProto != nil && r.loop.patchedPromiseThen != nil &&
			pObj.Proto() == r.promiseProto &&
			!pObj.HasOwnProperty(r.thenKey) && !pObj.HasOwnProperty(r.constructorKey) {
			if state, settledVal, ok := pObj.PromiseResult(); ok && state != moejs.PromisePending {
				thenProp, hasProtoThen := r.promiseProto.GetOwnDataValue(r.thenKey)
				ctorProp, hasProtoCtor := r.promiseProto.GetOwnDataValue(r.constructorKey)
				if hasProtoThen && thenProp.IsObject() && thenProp.AsObject() == r.loop.patchedPromiseThen &&
					hasProtoCtor && r.isBuiltinPromiseCtor(ctorProp) &&
					r.isStandardPromiseSpecies() {
					if state == moejs.PromiseFulfilled {
						// Hold jobs across sendResult -> finish so getter-queued
						// microtasks drain AFTER _ / _N are bound (matching the
						// microtask-callback path).
						realm.HoldJobs()
						r.loop.withAsyncScope(turnScope, func() {
							sendResult(settledVal)
						})
						if drainErr := r.loop.releaseJobsIsolated(0, nil); drainErr != nil {
							if intErr, ok := drainErr.(*moejs.InterruptedError); ok {
								if ei, isExit := intErr.Value.(exitInterrupt); isExit && ei.scopeID != scope.scopeID {
									r.loop.ClearInterruptIfActive()
									return
								}
							}
							r.loop.withAsyncScope(turnScope, func() { commitRuntimeError(drainErr) })
						}
						return
					}
					if state == moejs.PromiseRejected {
						delete(r.rejectionTracker, pObj)
						realm.HoldJobs()
						r.loop.withAsyncScope(turnScope, func() {
							guardOutcomePanic(func() {
								mapped := attachSeq(r.mapRejectedReason(filename, settledVal))
								if scope.exitRequested.Load() || scope.aborted.Load() {
									return
								}
								finish(settledVal, outcome{res: ExecResult{TurnSeq: seq}, err: mapped})
							})
						})
						if drainErr := r.loop.releaseJobsIsolated(0, nil); drainErr != nil {
							if intErr, ok := drainErr.(*moejs.InterruptedError); ok {
								if ei, isExit := intErr.Value.(exitInterrupt); isExit && ei.scopeID != scope.scopeID {
									r.loop.ClearInterruptIfActive()
									return
								}
							}
							r.loop.withAsyncScope(turnScope, func() { commitRuntimeError(drainErr) })
						}
						return
					}
				}
			}
		}
		var thenVal moejs.Value
		var hasThen bool
		_, thenPropDrainErr := r.loop.runBracketed(func() error {
			r.loop.withAsyncScope(turnScope, func() {
				_, _ = r.loop.callWithDepthLimit(func() (moejs.Value, error) {
					thenVal, hasThen = safeGetProp(realm, pObj, "then")
					return moejs.Undefined(), nil
				})
			})
			return nil
		})
		if scope.exitRequested.Load() || scope.aborted.Load() {
			return
		}
		if thenPropDrainErr != nil {
			if intErr, ok := thenPropDrainErr.(*moejs.InterruptedError); ok {
				if ei, isExit := intErr.Value.(exitInterrupt); isExit && ei.scopeID != scope.scopeID {
					r.loop.ClearInterruptIfActive()
				} else {
					r.loop.withAsyncScope(turnScope, func() { commitRuntimeError(thenPropDrainErr) })
					return
				}
			} else {
				r.loop.withAsyncScope(turnScope, func() { commitRuntimeError(thenPropDrainErr) })
				return
			}
		}
		if !hasThen || !isCallable(thenVal) {
			r.loop.withAsyncScope(turnScope, func() {
				sendResult(retVal)
			})
			return
		}

		onFulfilled := makeHostFunc(realm, "onFulfilled", 1, func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
			if scope.aborted.Load() {
				return moejs.Undefined(), nil
			}
			r.loop.withAsyncScope(turnScope, func() {
				sendResult(moejs.Arg(args, 0))
			})
			return moejs.Undefined(), nil
		})
		onRejected := makeHostFunc(realm, "onRejected", 1, func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
			if scope.aborted.Load() {
				return moejs.Undefined(), nil
			}
			reason := moejs.Arg(args, 0)
			r.loop.withAsyncScope(turnScope, func() {
				guardOutcomePanic(func() {
					mapped := attachSeq(r.mapRejectedReason(filename, reason))
					if scope.exitRequested.Load() || scope.aborted.Load() {
						return
					}
					finish(reason, outcome{res: ExecResult{TurnSeq: seq}, err: mapped})
				})
			})
			return moejs.Undefined(), nil
		})

		realm.HoldJobs()
		var thenErr error
		r.loop.withAsyncScope(turnScope, func() {
			thenObj := thenVal.AsObject()
			bonus := 0
			if thenObj == r.loop.patchedPromiseThen {
				// Account for internal JS wrapper frames inside patchedPromiseThen
				// (reloadThenJS -> prevThen -> promiseReactionJS -> ordinaryPromise /
				// nativeThen uncurryThis helpers) so tiny MaxCallStackSize (e.g. 2)
				// never starves ordinary turns while still bounding recursive user
				// [Symbol.species] constructors.
				bonus = 10
			}
			_, thenErr = r.loop.callWithDepthLimitBonus(bonus, func() (moejs.Value, error) {
				return realm.CallObject(thenObj, retVal, []moejs.Value{objVal(onFulfilled), objVal(onRejected)})
			})
		})
		// Clear execScope before draining native microtasks so untracked native
		// continuations (e.g. dynamic eval) never borrow turnScope's authorization.
		drainErr := r.loop.releaseJobsIsolated(0, thenErr)
		if drainErr != nil {
			// If another turn's reaction invoked exit() during this microtask drain,
			// do not fail the settling turn with that foreign exitInterrupt: clear
			// the consumed interrupt so runJobSafe's recoverDroppedReactions() replays
			// this turn's own completion reaction cleanly.
			if intErr, ok := drainErr.(*moejs.InterruptedError); ok {
				if ei, isExit := intErr.Value.(exitInterrupt); isExit && ei.scopeID != scope.scopeID {
					r.loop.ClearInterruptIfActive()
					return
				}
			}
			r.loop.withAsyncScope(turnScope, func() { commitRuntimeError(drainErr) })
		}
	})

	if !scheduled {
		if waitWatch != nil {
			waitWatch()
		}
		if tok := getInterruptTok(); tok != 0 {
			r.loop.EndInterrupt(tok, 0)
		}
		return ExecResult{TurnSeq: seq}, ErrRuntimeClosed
	}

	finalizeOutcome := func(out outcome) (ExecResult, error) {
		if out.res.TurnSeq == 0 {
			out.res.TurnSeq = seq
		}
		if r.closed.Load() {
			if tok := getInterruptTok(); tok != 0 {
				r.loop.EndInterrupt(tok, 0)
			}
			var ev *EvalError
			if errors.As(out.err, &ev) && ev.Kind == ErrKindInterrupted {
				return ExecResult{TurnSeq: seq}, ErrRuntimeClosed
			}
		}
		if out.err != nil {
			var ev *EvalError
			if errors.As(out.err, &ev) && ev.Kind == ErrKindInterrupted && !ev.Started && getInterruptTok() == 0 {
				attached := attachSeq(out.err)
				if !r.closed.Load() {
					recordSynErr(attached)
				}
				return ExecResult{TurnSeq: seq}, attached
			}
		}
		if out.err != nil && ctx.Err() != nil && errors.Is(out.err, ctx.Err()) {
			tok := scope.beginInterrupt(ctx.Err())
			stuck := false
			if !r.closed.Load() {
				if tok != 0 {
					stuck = !r.loop.EndInterrupt(tok, r.interruptGrace)
				} else {
					stuck = !r.clearInterruptSync(r.interruptGrace)
				}
			}
			ev := &EvalError{
				Kind:     ErrKindInterrupted,
				TurnSeq:  seq,
				Message:  ctx.Err().Error(),
				Filename: filename,
				Started:  started.Load(),
				Stuck:    stuck,
				Cause:    ctx.Err(),
			}
			if !stuck && !r.closed.Load() {
				recordSynErr(ev)
			}
			return ExecResult{TurnSeq: seq}, ev
		}
		if tok := getInterruptTok(); tok != 0 && !r.closed.Load() {
			r.loop.EndInterrupt(tok, r.interruptGrace)
		}
		return out.res, attachSeq(out.err)
	}

	select {
	case out := <-doneCh:
		if waitWatch != nil {
			waitWatch()
		}
		return finalizeOutcome(out)

	case cause := <-interruptCh:
		if waitWatch != nil {
			waitWatch()
		}
		tok := getInterruptTok()
		select {
		case out := <-doneCh:
			return finalizeOutcome(out)
		default:
		}
		if r.closed.Load() {
			r.loop.EndInterrupt(tok, 0)
			return ExecResult{TurnSeq: seq}, ErrRuntimeClosed
		}
		responsive := r.loop.EndInterrupt(tok, r.interruptGrace)
		ev := &EvalError{
			Kind:     ErrKindInterrupted,
			TurnSeq:  seq,
			Message:  cause.Error(),
			Filename: filename,
			Started:  started.Load(),
			Stuck:    !responsive,
			Cause:    cause,
		}
		if responsive && !r.closed.Load() {
			recordSynErr(ev)
		}
		return ExecResult{TurnSeq: seq}, ev

	case <-r.baseCtx.Done():
		if waitWatch != nil {
			waitWatch()
		}
		if tok := getInterruptTok(); tok != 0 {
			r.loop.EndInterrupt(tok, 0)
		}
		return ExecResult{TurnSeq: seq}, ErrRuntimeClosed

	case <-r.loop.doneCh:
		if waitWatch != nil {
			waitWatch()
		}
		if tok := getInterruptTok(); tok != 0 {
			r.loop.EndInterrupt(tok, 0)
		}
		return ExecResult{TurnSeq: seq}, ErrRuntimeClosed
	}
}

func (r *Runtime) clearInterruptSync(maxWait time.Duration) bool {
	if r.closed.Load() || r.loop.IsClosing() {
		return false
	}
	cleared := make(chan struct{})
	if r.loop.RunOnLoop(func(*moejs.Runtime) {
		r.loop.ClearInterruptIfActive()
		close(cleared)
	}) {
		timer := time.NewTimer(maxWait)
		defer timer.Stop()
		select {
		case <-cleared:
			return true
		case <-r.loop.doneCh:
			return false
		case <-r.baseCtx.Done():
			return false
		case <-timer.C:
			return false
		}
	}
	return false
}

func (r *Runtime) recordTurnResultOnLoop(vm *moejs.Runtime, seq int64, v moejs.Value) string {
	if r.recordResultFn != nil {
		ref, err := callObj(vm.Realm(), r.recordResultFn, moejs.Undefined(), moejs.Int(seq), v)
		if err == nil && ref.IsString() {
			return ref.AsString().GoString()
		}
	}
	return ""
}

func (r *Runtime) recordTurnErrorOnLoop(vm *moejs.Runtime, errVal moejs.Value) {
	if r.recordErrorFn == nil {
		return
	}
	_, _ = callObj(vm.Realm(), r.recordErrorFn, moejs.Undefined(), errVal)
}

func (r *Runtime) recordMoeErrorOnLoop(vm *moejs.Runtime, err error) {
	if err == nil {
		return
	}
	switch e := err.(type) {
	case *moejs.InterruptedError:
		var memErr *moejs.MemoryLimitError
		if errors.As(e, &memErr) {
			r.recordTurnErrorOnLoop(vm, objVal(r.newGoError(vm, memErr)))
		}
		return
	case *moejs.Exception:
		r.recordTurnErrorOnLoop(vm, e.Value)
	default:
		r.recordTurnErrorOnLoop(vm, objVal(r.newGoError(vm, err)))
	}
}

// OnLoopGoroutine reports whether the caller is currently executing on this
// Runtime's EventLoop goroutine.
func (r *Runtime) OnLoopGoroutine() bool {
	return r != nil && r.loop.OnLoopGoroutine()
}

// recordSyntheticError publishes a synthetic Go error immediately into an atomic
// pending slot (so _error reads on the loop observe it without waiting for FIFO
// drainage) and queues a non-blocking flush job onto the EventLoop.
func (r *Runtime) recordSyntheticError(err error) {
	if err == nil || r.closed.Load() || r.loop.IsClosing() {
		return
	}
	r.pendingSyntheticErr.Store(&err)
	r.loop.RunOnLoop(func(vm *moejs.Runtime) {
		if r.closed.Load() || r.loop.IsClosing() {
			return
		}
		ptr := r.pendingSyntheticErr.Swap(nil)
		if ptr == nil || *ptr == nil {
			return
		}
		r.recordTurnErrorOnLoop(vm, objVal(r.newGoError(vm, *ptr)))
	})
}

func (e *EvalError) setStack(frames []StackFrame) {
	e.Stack = frames
	for _, f := range e.Stack {
		if f.Line > 0 {
			e.Filename, e.Line, e.Column = f.Filename, f.Line, f.Column
			break
		}
	}
}

func (r *Runtime) mapRuntimeError(defaultFile string, err error) *EvalError {
	if ex, ok := err.(*moejs.Exception); ok {
		ev := r.exceptionToEvalError(defaultFile, ex)
		r.enrichRuntimeError(ev)
		return ev
	}

	if intErr, ok := err.(*moejs.InterruptedError); ok {
		if memErr, isMem := intErr.Value.(*moejs.MemoryLimitError); isMem {
			ev := &EvalError{
				Kind:     ErrKindRuntime,
				Message:  memErr.Error(),
				Filename: defaultFile,
				Cause:    memErr,
			}
			if memErr.Stack != "" {
				ev.setStack(r.parseJSStackString(memErr.Stack))
			}
			return ev
		}
		cause := err
		if c, ok := intErr.Value.(error); ok {
			cause = c
		}
		return &EvalError{
			Kind:     ErrKindInterrupted,
			Message:  fmt.Sprint(intErr.Value),
			Filename: defaultFile,
			Cause:    cause,
		}
	}

	ev := &EvalError{
		Kind:     ErrKindRuntime,
		Message:  err.Error(),
		Filename: defaultFile,
		Cause:    err,
	}
	r.enrichRuntimeError(ev)
	return ev
}

// formatErrorValue formats a thrown JS exception or rejected Promise reason.
// For Error objects it uses the safe internal Error formatter (never invoking
// custom value/name/message getters). For non-Error objects (e.g. plain objects
// with a custom toString()), it invokes ECMAScript ToString on the loop under
// callWithDepthLimit and HoldJobs->clearExecScopeForDrain->ReleaseJobs so
// microtasks woken inside toString() cannot borrow the caller's execScope and
// recursion honors MaxCallStackSize, falling back to safeValueString on error.
func (r *Runtime) formatErrorValue(v moejs.Value) string {
	if !v.IsObject() {
		return safeValueString(v)
	}
	obj := v.AsObject()
	if obj.Class() == moejsengine.ClassError || r.loop == nil || r.loop.realm == nil || !r.loop.OnLoopGoroutine() {
		return safeValueString(v)
	}
	rlm := r.loop.realm
	var s *moejsengine.String
	callErr, drainErr := r.loop.runBracketed(func() error {
		_, err := r.loop.callWithDepthLimit(func() (moejs.Value, error) {
			var toStrErr error
			s, toStrErr = rlm.ToString(v)
			return moejs.Undefined(), toStrErr
		})
		return err
	})
	if callErr == nil {
		if isMemoryLimitError(drainErr) {
			r.loop.ClearInterruptIfActive()
			r.loop.vm.ResetAllocation()
		} else if _, isInt := drainErr.(*moejs.InterruptedError); isInt {
			r.loop.ClearInterruptIfActive()
		}
		return s.GoString()
	}
	if isMemoryLimitError(callErr) || isMemoryLimitError(drainErr) {
		r.loop.ClearInterruptIfActive()
		r.loop.vm.ResetAllocation()
	} else if _, isInt := callErr.(*moejs.InterruptedError); isInt {
		r.loop.ClearInterruptIfActive()
	}
	return safeValueString(v)
}

func (r *Runtime) exceptionToEvalError(defaultFile string, ex *moejs.Exception) *EvalError {
	msg := r.formatErrorValue(ex.Value)
	ev := &EvalError{
		Kind:     ErrKindRuntime,
		Message:  msg,
		Filename: defaultFile,
	}
	cause := &exceptionCause{exception: ex, message: msg}
	if ex.Value.IsObject() {
		obj := ex.Value.AsObject()
		cause.cause = r.hostErrorCause(obj)
		if cause.cause == nil {
			if unwrapped := ex.Unwrap(); unwrapped != nil {
				cause.cause = safeHostError(unwrapped)
			}
		}
	}
	ev.Cause = cause
	if ex.Value.IsObject() && r.loop != nil && r.loop.realm != nil {
		if frames := r.extractErrorFrames(ex.Value.AsObject(), msg); len(frames) > 0 {
			ev.setStack(frames)
			return ev
		}
	}
	stackText := ex.Stack
	if stackText == "" && r.loop != nil && r.loop.vm != nil {
		stackText = r.loop.vm.StackTrace(ex)
	}
	if stackText != "" {
		ev.setStack(r.parseJSStackString(stripErrorHeader(stackText, msg)))
	}
	return ev
}

func (r *Runtime) mapRejectedReason(defaultFile string, reason moejs.Value) *EvalError {
	ev := &EvalError{
		Kind:     ErrKindRuntime,
		Message:  r.formatErrorValue(reason),
		Filename: defaultFile,
	}

	if reason.IsObject() {
		obj := reason.AsObject()
		if failure, ok := obj.Internal().(*hostFailure); ok {
			ev.Cause = safeHostError(failure.cause)
		} else {
			ev.Cause = r.hostErrorCause(obj)
		}
		if r.loop != nil && r.loop.realm != nil && !isJSProxy(obj) {
			if frames := r.extractErrorFrames(obj, ev.Message); len(frames) > 0 {
				ev.setStack(frames)
			} else if stackVal, ok := obj.GetOwnDataValue(r.loop.realm.KeyFromGoString("stack")); ok && stackVal.IsString() {
				// Only inspect own data property "stack"; never invoke user getters or Proxy traps.
				ev.setStack(r.parseJSStackString(stripErrorHeader(stackVal.AsString().GoString(), ev.Message)))
			}
		}
	}
	r.enrichRuntimeError(ev)
	return ev
}

func (r *Runtime) extractErrorFrames(obj *moejs.Object, header string) []StackFrame {
	if obj == nil || r.loop == nil || r.loop.realm == nil {
		return nil
	}
	if ed := obj.ErrorData(); ed != nil {
		if raw := ed.Frames(); len(raw) > 0 {
			return r.parseJSStackString(moejsengine.FormatStack(r.loop.realm, raw))
		}
		if stackText := r.loop.realm.StackTrace(objVal(obj)); stackText != "" {
			return r.parseJSStackString(stripErrorHeader(stackText, header))
		}
	}
	return nil
}

// stripErrorHeader removes the leading "Name: message\n" header from a V8/MoeJS
// Error.stack string so multiline error messages containing "    at ..." cannot
// spoof real stack frames.
func stripErrorHeader(stackStr, header string) string {
	if header != "" && strings.HasPrefix(stackStr, header+"\n") {
		return stackStr[len(header)+1:]
	}
	return stackStr
}

func (r *Runtime) sourceLine(filename string, line int) int {
	if count, ok := r.turnLines.Load(filename); ok {
		return mapWrapperLine(line, count.(int))
	}
	return line
}

// parseJSStackString parses V8/MoeJS Error.stack lines like:
//
//	at boom (turn-1.js:3:9)
//	at turn-1.js:4:5
func (r *Runtime) parseJSStackString(stackStr string) []StackFrame {
	var frames []StackFrame
	for _, rawLine := range strings.Split(stackStr, "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "at ") {
			continue
		}
		rest := strings.TrimPrefix(line, "at ")
		funcName := ""
		loc := rest
		if idx := strings.LastIndex(rest, "("); idx != -1 && strings.HasSuffix(rest, ")") {
			before := strings.TrimSpace(rest[:idx])
			inside := rest[idx+1 : len(rest)-1]
			if strings.Contains(inside, ":") {
				funcName = before
				loc = inside
			} else if pIdx := strings.Index(rest, " ("); pIdx != -1 {
				funcName = strings.TrimSpace(rest[:pIdx])
				loc = rest[pIdx+2 : len(rest)-1]
			}
		}
		parts := strings.Split(loc, ":")
		if len(parts) < 3 {
			continue
		}
		var ln, col int
		if _, err := fmt.Sscanf(parts[len(parts)-2], "%d", &ln); err != nil {
			continue
		}
		if _, err := fmt.Sscanf(parts[len(parts)-1], "%d", &col); err != nil {
			continue
		}
		fname := strings.Join(parts[:len(parts)-2], ":")
		if fname == bootstrapFilename {
			continue
		}
		ln = r.sourceLine(fname, ln)
		frames = append(frames, StackFrame{
			FuncName: funcName,
			Filename: fname,
			Line:     ln,
			Column:   col,
		})
	}
	return collapseStackFrames(frames)
}

// Close terminates the Runtime's EventLoop and releases all timers and goroutines.
// It waits up to a bounded grace window so non-preemptible calls cannot hang shutdown.
// It is safe to call repeatedly.
func (r *Runtime) Close() {
	r.CloseTimeout(defaultTerminateGrace)
}

// CloseTimeout closes the Runtime and waits up to wait for the EventLoop goroutine
// to exit cleanly. It returns true if the loop exited within wait, or false if detached.
func (r *Runtime) CloseTimeout(wait time.Duration) bool {
	r.closed.Store(true)
	if r.baseCancel != nil {
		r.baseCancel()
	}
	if r.nodeAPI != nil {
		_ = r.nodeAPI.Close()
	}
	var exited = true
	if r.loop != nil {
		exited = r.loop.TerminateTimeout(wait)
	}
	if exited && r.esmLoader != nil {
		r.esmResetOnce.Do(func() {
			r.esmLoader.reset()
		})
	}
	return exited
}
