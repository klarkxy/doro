package engine

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"github.com/dop251/goja"
	"github.com/klarkxy/doro/mode/internal/modules"
)

// DefaultInterruptGrace is the default grace period soft-interrupt waits for the
// event loop to stop and clear an interrupt before reporting EvalError.Stuck = true.
const DefaultInterruptGrace = 150 * time.Millisecond

// hostLifetime stays reachable through pending callbacks after unregisterScope.
// A failed turn still delivers rejections, but cannot start more host work.
type hostLifetime struct {
	activity scopeActivity // protected by EventLoop.mu until LeaveScope
	// Count of outstanding goja subscriptions, protected by EventLoop.mu.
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
	loop             *EventLoop
	defFn            goja.Value
	varFn            goja.Value
	noResSym         goja.Value
	wrapAsyncIterFn  goja.Callable
	listSlotsFn      goja.Callable
	restoreSlotFn    goja.Callable
	recordResultFn   goja.Callable
	lastResultRef    string // loop-only, survives deletion of the latest _n
	autoUnderscoreFn goja.Callable
	recordErrorFn    goja.Callable
	listHistoryFn    goja.Callable
	hasOwnProperty   goja.Callable
	safeGetOwnDescFn goja.Callable
	safeOwnMemberFn  goja.Callable
	safeOwnNamesFn   goja.Callable
	wrapRequire      goja.Callable
	getRequireDoc    goja.Callable
	setRequireDoc    goja.Callable
	objectCtor       *goja.Object
	objectProto      *goja.Object
	hostStringType   reflect.Type
	mapProto         *goja.Object
	setProto         *goja.Object
	mapSize          goja.Callable
	setSize          goja.Callable
	mapForEach       goja.Callable
	setForEach       goja.Callable
	regexpParts      goja.Callable
	dateToISO        goja.Callable
	jsonParseFn      goja.Callable
	goErrorCtor      goja.Value
	rangeErrorCtor   goja.Value
	promiseCtor      *goja.Object
	promiseResolve   goja.Callable
	promiseThen      goja.Callable
	observeAwait     goja.Callable
	forwardRecordFn  goja.Callable
	modLoader        *moduleLoader

	arrayProto         *goja.Object
	arrayReserved      map[string]bool
	backgroundWarnings backgroundWarningBuffer

	// Loop-goroutine-only metadata maps for help() and snapshot classification.
	// Keep native help for the lifetime of each callable without rooting
	// removed functions or script data attached to them.
	// inputHostDocs is a ring-evicted map for per-turn Request.Inputs HostFuncs
	// so temporary input churn can never evict module docs or leak closures.
	nativeHostDocs map[weak.Pointer[goja.Object]]hostDoc
	lazyHelp       map[string][]*lazyHelpMember
	inputHostDocs  map[*goja.Object]hostDoc
	inputHostOrder []*goja.Object
	modDocs        map[*goja.Object]moduleDoc

	// Only initial, trusted bootstraps can publish shortcut identities.
	bootstrapGlobals map[string]*goja.Object

	unavailableCaps     map[string]string
	unavailableCapsList []UnavailableCapability
	misuseHints         []MisuseHint

	turnSeq             atomic.Int64
	bootstrapSeq        atomic.Int64
	turnLines           sync.Map // filename -> userLineCount (int)
	pendingSyntheticErr atomic.Pointer[error]

	// Loop-goroutine-only state for tracking unhandled rejections within a job.
	afterJob          []func()
	pendingRejections []PromiseRejectionEvent
	rejectionTracker  map[*goja.Promise]PromiseRejectionEvent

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

	logMu  sync.Mutex
	logs   []ConsoleEntry
	closed atomic.Bool
}

var (
	slotBootstrapOnce sync.Once
	slotBootstrapProg *goja.Program
	slotBootstrapErr  error
)

const bootstrapFilename = "<doro-bootstrap>"

func compiledSlotBootstrap() (*goja.Program, error) {
	slotBootstrapOnce.Do(func() {
		slotBootstrapProg, slotBootstrapErr = goja.Compile(bootstrapFilename, slotBootstrapJS, false)
	})
	return slotBootstrapProg, slotBootstrapErr
}

const slotBootstrapJS = `(function(takePendingErr, protectReaction, subscribeTracked, resolvePromiseVal, isPromise, isProxy, retainResolver, trackSettlement, subscribe) {
  const slots = Object.create(null);
  const windowGlobal = globalThis;
  const defineProp = Object.defineProperty;
  const tryDefineProp = Reflect.defineProperty;
  const getOwnDesc = Object.getOwnPropertyDescriptor;
  const objectProto = Object.prototype;
  const getPrototypeOf = Object.getPrototypeOf;
  const getOwnNames = Object.getOwnPropertyNames;
  const uncurryThis = Function.prototype.bind.bind(Function.prototype.call);
  const hasOwn = uncurryThis(Object.prototype.hasOwnProperty);
  const propIsEnum = uncurryThis(Object.prototype.propertyIsEnumerable);
  const lookupGetter = uncurryThis(Object.prototype.__lookupGetter__);
  const lookupSetter = uncurryThis(Object.prototype.__lookupSetter__);
  const createObj = Object.create;
  // Keep local require help as long as its function is reachable, even across reloads.
  const requireDocs = new WeakMap();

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
  function underscoreGet() {
    return underscoreVal;
  }
  function underscoreSet(v) {
    underscoreUserOwned = true;
    underscoreVal = v;
  }
  defineProp(globalThis, "_", makeAccessorDesc(underscoreGet, underscoreSet));

  // Check the original own getter without constructing a descriptor or
  // following a replacement prototype when the script has deleted _.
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
        throw new TypeError("Assignment to constant variable '" + name + "'.");
      }
      slot.value = v;
    };
    defineProp(globalThis, name, makeAccessorDesc(getter, setter));
    slot.getter = getter;
  }
  function def(name, value, isConst) {
    if (name === "_") {
      underscoreUserOwned = true;
    }
    let slot = slots[name];
    if (!slot) {
      const next = { value: value, isConst: !!isConst, getter: null };
      install(name, next);
      slots[name] = next;
    } else {
      const desc = getOwnDesc(globalThis, name);
      if (!desc || !hasOwn(desc, "get") || desc.get !== slot.getter) {
        install(name, slot);
      }
      slot.value = value;
      slot.isConst = !!isConst;
    }
  }
  function ensureVar(name) {
    // Do NOT take over _ in hoisted ensureVar("_"): if var _ = throwExpr() fails
    // before assignment, _ must remain auto-updating until an actual write occurs.
    if (name === "_") {
      return;
    }
    if (slots[name]) {
      slots[name].isConst = false;
      const desc = getOwnDesc(globalThis, name);
      if (!desc || !hasOwn(desc, "get") || desc.get !== slots[name].getter) {
        install(name, slots[name]);
      }
      return;
    }
    if (hasOwn(globalThis, name)) {
      const existing = globalThis[name];
      const slot = { value: existing, isConst: false, getter: null };
      install(name, slot);
      slots[name] = slot;
      return;
    }
    const slot = { value: undefined, isConst: false, getter: null };
    install(name, slot);
    slots[name] = slot;
  }
  function listSlots() {
    const out = createObj(null);
    let n = 0;
    for (const k in slots) {
      const item = createObj(null);
      item.name = k;
      item.isConst = slots[k].isConst;
      item.value = slots[k].value;
      out[n] = item;
      n++;
    }
    out.len = n;
    return out;
  }
  function restoreSlot(name, value, isConst) {
    const existing = getOwnDesc(globalThis, name);
    const curSlot = slots[name];
    const isConfigurable = !existing || (hasOwn(existing, "configurable") && existing.configurable);
    const sameSlot = !!(existing && curSlot && hasOwn(existing, "get") && existing.get === curSlot.getter);
    if (existing && !isConfigurable && !sameSlot) {
      throw new TypeError("Cannot restore non-configurable global '" + name + "'.");
    }
    def(name, value, !!isConst);
  }
  function recordResult(seq, val) {
    // Return only a binding we actually installed. The script may own _
    // or have protected a future _n from redefinition.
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
        // A non-configurable data property may still be writable.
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
  // Goja builds descriptor objects by assignment, which may invoke setters
  // on Object.prototype. For package help we only need callable values.
  // Check ownership first so lookupGetter never walks a proxy prototype.
  function safeOwnMember(obj, key) {
    if (hasOwn(obj, key) && lookupGetter(obj, key) === undefined) {
      return obj[key]; // A setter-only accessor also yields undefined.
    }
  }
  // RegExp.prototype.toString and .flags both consult configurable
  // properties. Capture the individual intrinsic readers once instead.
  const reSource = uncurryThis(lookupGetter(RegExp.prototype, "source"));
  const reFlags = ["global", "ignoreCase", "multiline", "dotAll", "unicode", "sticky"];
  // Avoid an extra callback frame during low-stack initialization.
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
  function safeGetOwnDesc(obj, key) {
    // Goja builds descriptors by assignment, which can call prototype
    // setters. Check ownership first so neither lookup walks a proxy prototype.
    if (!hasOwn(obj, key)) return null;
    const out = createObj(null);
    out.enumerable = propIsEnum(obj, key);
    out.getter = lookupGetter(obj, key);
    out.setter = lookupSetter(obj, key);
    out.isAccessor = out.getter !== undefined || out.setter !== undefined;
    if (!out.isAccessor) {
      const value = obj[key];
      // Comparing a Goja concatenation by value can flatten the entire
      // string before the preview has had a chance to inspect its length.
      if (typeof value === "undefined") {
        // Legacy lookups cannot distinguish an empty accessor from data
        // holding undefined. Goja assigns these six fields on a fresh
        // ordinary object. Never let a prototype hook intercept a write.
        if (getPrototypeOf(objectProto) !== null ||
            lookupSetter(objectProto, "get") || lookupSetter(objectProto, "set") ||
            lookupSetter(objectProto, "value") || lookupSetter(objectProto, "writable") ||
            lookupSetter(objectProto, "enumerable") || lookupSetter(objectProto, "configurable")) {
          out.unreadable = true;
          return out;
        }
        const desc = getOwnDesc(obj, key);
        out.isAccessor = hasOwn(desc, "get") || hasOwn(desc, "set");
        // Read-only inherited fields may suppress descriptor assignments.
        if (!out.isAccessor && !hasOwn(desc, "value") && !hasOwn(desc, "writable")) {
          out.unreadable = true;
          return out;
        }
      }
      if (!out.isAccessor) out.value = value;
    }
    return out;
  }
  function safeOwnNames(obj, limit) {
    const raw = getOwnNames(obj);
    const total = raw.length;
    const n = (limit > 0 && total > limit) ? limit : total;
    const out = createObj(null);
    out.total = total;
    out.len = n;
    for (let i = 0; i < n; i++) {
      out[i] = raw[i];
    }
    return out;
  }
` + asyncIteratorJS + `
  return {
    def: def,
    ensureVar: ensureVar,
    noResult: Symbol("doro.no_result"),
    wrapAsyncIter: wrapAsyncIter,
    forwardRecord: forwardRecord,
    promiseResolve: wrappedResolve,
    enterResolver: enterResolver,
    // Native await observes a Promise without invoking its species
    // constructor. Only the internal gate runs on this continuation.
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
    safeGetOwnDesc: safeGetOwnDesc,
    safeOwnMember: safeOwnMember,
    safeOwnNames: safeOwnNames,
    getRequireDoc: requireDocs.get.bind(requireDocs),
    setRequireDoc: requireDocs.set.bind(requireDocs),
    // A native callback passed directly to Promise.then has no JS caller.
    // Keep a JS frame until the loader commits or rolls back, so Goja cannot
    // drain microtasks when an inner CommonJS wrapper returns or throws.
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
	var unavailMap map[string]string
	var unavailList []UnavailableCapability
	if len(opts.UnavailableCapabilities) > 0 {
		unavailMap = make(map[string]string, len(opts.UnavailableCapabilities))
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
			if _, exists := unavailMap[name]; !exists {
				unavailList = append(unavailList, UnavailableCapability{Name: name, Reason: reason})
			}
			unavailMap[name] = reason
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
		rejectionTracker:     make(map[*goja.Promise]PromiseRejectionEvent),
		inputLimits:          opts.InputLimits.normalize(),
		maxResultBytes:       normalizeMaxResultBytes(opts.MaxResultBytes),
		samplePreviews:       opts.SamplePreviews,
		redactPreviewEdge:    opts.RedactPreviewEdge,
		interruptGrace:       grace,
		baseCtx:              baseCtx,
		baseCancel:           baseCancel,
		withHostContext:      opts.WithHostContext,
		scopes:               make(map[int64]*evalScope),
		nativeHostDocs:       make(map[weak.Pointer[goja.Object]]hostDoc),
		inputHostDocs:        make(map[*goja.Object]hostDoc),
		modDocs:              make(map[*goja.Object]moduleDoc),
		unavailableCaps:      unavailMap,
		unavailableCapsList:  unavailList,
		misuseHints:          hints,
	}

	r.loop = NewEventLoop(EventLoopConfig{
		MaxCallStackSize: opts.MaxCallStackSize,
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
		MapRejection: func(reason goja.Value) *EvalError {
			return r.mapRejectedReason("<promise>", reason)
		},
	})

	initErr := make(chan error, 1)
	ok := r.loop.RunOnLoop(func(vm *goja.Runtime) {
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
		})

		r.goErrorCtor = vm.Get("GoError")
		r.rangeErrorCtor = vm.Get("RangeError")

		// Track per-promise unhandled rejections on the loop goroutine and flush
		// any rejections still unhandled after the current job finishes.
		vm.SetPromiseRejectionTracker(func(p *goja.Promise, op goja.PromiseRejectionOperation) {
			if r.loop.IsClosing() || p == nil {
				return
			}
			if op == goja.PromiseRejectionHandle {
				delete(r.rejectionTracker, p)
				return
			}
			reason := p.Result()
			r.rejectionTracker[p] = PromiseRejectionEvent{
				Handled: false,
				Reason:  safeValueString(reason),
				Err:     r.mapRejectedReason("<promise>", reason),
			}
		})

		if objCtor := vm.Get("Object"); objCtor != nil && !goja.IsUndefined(objCtor) && !goja.IsNull(objCtor) {
			ctorObj := objCtor.ToObject(vm)
			r.objectCtor = ctorObj
			if pVal, ok := safeGetProp(ctorObj, "prototype"); ok && pVal != nil {
				if pObj, ok := pVal.(*goja.Object); ok {
					r.objectProto = pObj
					r.hasOwnProperty, _ = goja.AssertFunction(pObj.Get("hasOwnProperty"))
				}
			}
		}
		if mapCtor := vm.Get("Map"); mapCtor != nil && !goja.IsUndefined(mapCtor) && !goja.IsNull(mapCtor) {
			if pVal, ok := safeGetProp(mapCtor.ToObject(vm), "prototype"); ok && pVal != nil {
				if pObj, ok := pVal.(*goja.Object); ok {
					r.mapProto = pObj
					if fe, ok := safeGetProp(pObj, "forEach"); ok {
						if fn, ok := goja.AssertFunction(fe); ok {
							r.mapForEach = fn
						}
					}
				}
			}
		}
		if setCtor := vm.Get("Set"); setCtor != nil && !goja.IsUndefined(setCtor) && !goja.IsNull(setCtor) {
			if pVal, ok := safeGetProp(setCtor.ToObject(vm), "prototype"); ok && pVal != nil {
				if pObj, ok := pVal.(*goja.Object); ok {
					r.setProto = pObj
					if fe, ok := safeGetProp(pObj, "forEach"); ok {
						if fn, ok := goja.AssertFunction(fe); ok {
							r.setForEach = fn
						}
					}
				}
			}
		}
		if dateCtor := vm.Get("Date"); dateCtor != nil && !goja.IsUndefined(dateCtor) && !goja.IsNull(dateCtor) {
			if pVal, ok := safeGetProp(dateCtor.ToObject(vm), "prototype"); ok && pVal != nil {
				if pObj, ok := pVal.(*goja.Object); ok {
					if iso, ok := safeGetProp(pObj, "toISOString"); ok {
						if fn, ok := goja.AssertFunction(iso); ok {
							r.dateToISO = fn
						}
					}
				}
			}
		}
		if jsonObjVal := vm.Get("JSON"); jsonObjVal != nil && !goja.IsUndefined(jsonObjVal) && !goja.IsNull(jsonObjVal) {
			if parseVal, ok := safeGetProp(jsonObjVal.ToObject(vm), "parse"); ok {
				if parseFn, ok := goja.AssertFunction(parseVal); ok {
					r.jsonParseFn = parseFn
				}
			}
		}
		if promCtor := vm.Get("Promise"); promCtor != nil && !goja.IsUndefined(promCtor) && !goja.IsNull(promCtor) {
			pCtorObj := promCtor.ToObject(vm)
			r.promiseCtor = pCtorObj
			r.promiseThen, _ = goja.AssertFunction(pCtorObj.Get("prototype").ToObject(vm).Get("then"))
			if resVal, ok := safeGetProp(pCtorObj, "resolve"); ok {
				if fn, ok := goja.AssertFunction(resVal); ok {
					r.promiseResolve = fn
				}
			}
		}

		bootProg, err := compiledSlotBootstrap()
		if err != nil {
			initErr <- err
			return
		}
		bootFactoryVal, err := vm.RunProgram(bootProg)
		if err != nil {
			initErr <- err
			return
		}
		bootFactory, ok := goja.AssertFunction(bootFactoryVal)
		if !ok {
			initErr <- errors.New("slot bootstrap did not evaluate to function")
			return
		}
		takePendingErr := vm.ToValue(func(goja.FunctionCall) goja.Value {
			ptr := r.pendingSyntheticErr.Swap(nil)
			if ptr == nil || *ptr == nil {
				return goja.Null()
			}
			return r.newGoError(vm, *ptr)
		})
		isPromise := vm.ToValue(func(c goja.FunctionCall) goja.Value {
			return vm.ToValue(nativePromise(c.Argument(0)) != nil)
		})
		isProxy := vm.ToValue(func(c goja.FunctionCall) goja.Value {
			obj, ok := c.Argument(0).(*goja.Object)
			return vm.ToValue(ok && isJSProxy(obj))
		})
		retainResolver := vm.ToValue(func(goja.FunctionCall) goja.Value {
			r.loop.lastSubscription.resolver = true
			return goja.Undefined()
		})
		val, err := bootFactory(goja.Undefined(), takePendingErr, vm.ToValue(r.loop.guardReaction), vm.ToValue(r.subscribeTracked), vm.ToValue(r.resolvePromiseValue), isPromise, isProxy, retainResolver, vm.ToValue(r.trackSettlement), vm.ToValue(r.subscribe))
		if err != nil {
			initErr <- err
			return
		}
		obj := val.ToObject(vm)
		r.loop.enterResolver = obj.Get("enterResolver").Export().(func(goja.FunctionCall) goja.Value)
		r.defFn = obj.Get("def")
		r.varFn = obj.Get("ensureVar")
		r.noResSym = obj.Get("noResult")
		r.observeAwait, ok = goja.AssertFunction(obj.Get("observeAwait"))
		r.forwardRecordFn, _ = goja.AssertFunction(obj.Get("forwardRecord"))
		if fn, ok := goja.AssertFunction(obj.Get("promiseResolve")); ok {
			r.promiseResolve = fn
		}
		if !ok || r.promiseResolve == nil || r.promiseCtor == nil || r.promiseThen == nil {
			initErr <- errors.New("await bootstrap is incomplete")
			return
		}
		// Preserve the VM's original array and object API even if a script
		// later deletes a method or changes the global constructors.
		r.arrayProto = vm.NewArray().Prototype()
		r.arrayReserved = map[string]bool{"then": true, "toJSON": true}
		for p := r.arrayProto; p != nil; p = p.Prototype() {
			for _, key := range p.GetOwnPropertyNames() {
				r.arrayReserved[key] = true
			}
		}
		if wVal := obj.Get("wrapAsyncIter"); wVal != nil {
			if wFn, ok := goja.AssertFunction(wVal); ok {
				r.wrapAsyncIterFn = wFn
			}
		}
		// One immutable, non-enumerable VM property for sloppy with blocks.
		// The guard selects its scope on use and captures no turn inputs.
		if err := vm.GlobalObject().DefineDataProperty(awaitGuardName, r.makeAwaitGuard(vm),
			goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE); err != nil {
			initErr <- err
			return
		}
		if fnVal := obj.Get("listSlots"); fnVal != nil {
			if fn, ok := goja.AssertFunction(fnVal); ok {
				r.listSlotsFn = fn
			}
		}
		if fnVal := obj.Get("restoreSlot"); fnVal != nil {
			if fn, ok := goja.AssertFunction(fnVal); ok {
				r.restoreSlotFn = fn
			}
		}
		if fnVal := obj.Get("recordResult"); fnVal != nil {
			if fn, ok := goja.AssertFunction(fnVal); ok {
				r.recordResultFn = fn
			}
		}
		r.autoUnderscoreFn, _ = goja.AssertFunction(obj.Get("autoUnderscore"))
		if fnVal := obj.Get("recordError"); fnVal != nil {
			if fn, ok := goja.AssertFunction(fnVal); ok {
				r.recordErrorFn = fn
			}
		}
		if fnVal := obj.Get("listHistory"); fnVal != nil {
			if fn, ok := goja.AssertFunction(fnVal); ok {
				r.listHistoryFn = fn
			}
		}
		if fnVal := obj.Get("safeGetOwnDesc"); fnVal != nil {
			if fn, ok := goja.AssertFunction(fnVal); ok {
				r.safeGetOwnDescFn = fn
			}
		}
		r.safeOwnMemberFn, _ = goja.AssertFunction(obj.Get("safeOwnMember"))
		if fnVal := obj.Get("safeOwnNames"); fnVal != nil {
			if fn, ok := goja.AssertFunction(fnVal); ok {
				r.safeOwnNamesFn = fn
			}
		}
		r.regexpParts, _ = goja.AssertFunction(obj.Get("regexpParts"))
		r.mapSize, _ = goja.AssertFunction(obj.Get("mapSize"))
		r.setSize, _ = goja.AssertFunction(obj.Get("setSize"))
		r.wrapRequire, _ = goja.AssertFunction(obj.Get("wrapRequire"))
		r.getRequireDoc, _ = goja.AssertFunction(obj.Get("getRequireDoc"))
		r.setRequireDoc, _ = goja.AssertFunction(obj.Get("setRequireDoc"))
		if r.wrapRequire == nil || r.getRequireDoc == nil || r.setRequireDoc == nil {
			initErr <- errors.New("missing require bootstrap helpers")
			return
		}
		r.modLoader = newModuleLoader(r, opts.Modules, opts.ModuleLimits, precomputedAvailable)
		_ = vm.Set("require", r.modLoader.makeRequireFunc(vm, nil))
		r.installBuiltins(vm)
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
	// An isolated await still belongs to this microtask checkpoint. Its
	// continuation can attach a handler before the next timer or submission.
	if len(r.rejectionTracker) == 0 || r.loop.hasContinuations() {
		return
	}
	if r.loop.IsClosing() {
		clear(r.rejectionTracker)
		return
	}
	r.pendingRejections = r.pendingRejections[:0]
	for p, evt := range r.rejectionTracker {
		r.pendingRejections = append(r.pendingRejections, evt)
		delete(r.rejectionTracker, p)
	}
	if r.onUnhandledRejection != nil {
		for _, evt := range r.pendingRejections {
			r.onUnhandledRejection(evt)
		}
	}
	r.pendingRejections = r.pendingRejections[:0]
}

// Loop returns the underlying EventLoop.
func (r *Runtime) Loop() *EventLoop {
	return r.loop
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
// logical host that already has history from a previous VM. A nested turn
// may have advanced the local counter beyond the host's lower bound.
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
	// Callbacks already carry their scope ID across turns. Use the public
	// turn number directly so attribution needs no table of past scopes.
	// Internal evaluations occupy a disjoint, non-public range.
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
	r.registerScope(scope)
	r.loop.EnterScope(scopeID, scope.hosts)
	defer func() {
		// Failed, interrupted and exiting turns bypass sendResult but may
		// already have dropped the last import from all JS bindings.
		if r.samplePreviews && (err != nil || result.ExitRequested) {
			r.loop.RunOnLoop(func(*goja.Runtime) { r.lastPreviewLength = importedPreviewLength{} })
		}
		scope.takeSourceWarnings(&result)
		r.loop.LeaveScope(scopeID)
		r.unregisterScope(scopeID)
	}()

	if opts.OnLogScopeStart != nil {
		opts.OnLogScopeStart(scopeID)
	}
	if opts.OnScopeStart != nil {
		opts.OnScopeStart(seq)
		if err := ctx.Err(); err != nil {
			scope.aborted.Store(true)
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

	type outcome struct {
		res ExecResult
		err error
	}
	doneCh := make(chan outcome, 1)
	sendOutcome := func(out outcome) {
		if !scope.outcomeSent.CompareAndSwap(false, true) {
			return
		}
		// A failed foreground turn cannot leave host operations running.
		// Unlike a soft interrupt, it can still deliver their rejections.
		if out.err != nil {
			scope.cancelHostCalls()
		}
		// The next loop job can run before Eval receives doneCh. Move any
		// remaining work to the background now. The deferred LeaveScope
		// is idempotent and also covers interrupts and early returns.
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
	// Either the context watcher or the event loop can observe expiry first.
	// Wake Eval on the committed interrupt even if ctx.Done is still pending.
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

	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			scope.beginInterrupt(ctx.Err())
		case <-stopWatch:
		}
	}()

	scheduled := r.loop.RunWithScope(scopeID, func(vm *goja.Runtime) {
		// Guard bare loop-job execution against any *goja.InterruptedError re-panic
		// (e.g. exit() called inside a Promise.prototype.then getter or error toString()).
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
				if _, isInt := rec.(*goja.InterruptedError); isInt {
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
					r.recordTurnErrorOnLoop(vm, r.newGoError(vm, ev))
				}
				sendOutcome(outcome{res: ExecResult{TurnSeq: seq}, err: ev})
			}
		}()

		commitRuntimeError := func(err error) {
			if scope.exitRequested.Load() || scope.aborted.Load() {
				return
			}
			// Map the error BEFORE committing completed so any user toString()/getter
			// invoking exit() still delivers the exit outcome cleanly without hanging.
			mapped := attachSeq(r.mapRuntimeError(filename, err))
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
				r.recordGojaErrorOnLoop(vm, err)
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

		fnVal, err := vm.RunProgram(compiled.Program)
		if err != nil {
			commitRuntimeError(err)
			return
		}
		fn, ok := goja.AssertFunction(fnVal)
		if !ok {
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

		jsInputs := r.materializeInputs(vm, preparedInputs)
		awaitGuard := r.makeAwaitGuard(vm)

		if abortBeforeStart() {
			return
		}
		started.Store(true)
		var retVal goja.Value
		r.loop.withAsyncScope(r.loop.execScope, func() {
			retVal, err = fn(goja.Undefined(), jsInputs, r.defFn, r.varFn, r.noResSym, awaitGuard)
		})
		if err != nil {
			commitRuntimeError(err)
			return
		}
		if scope.exitRequested.Load() || scope.aborted.Load() {
			return
		}

		finish := func(v goja.Value, out outcome) {
			commit := func() {
				intMu.Lock()
				if completed || intTok != 0 || scope.aborted.Load() {
					intMu.Unlock()
					return
				}
				completed = true
				intMu.Unlock()
				if !opts.Internal {
					if out.err != nil {
						r.recordTurnErrorOnLoop(vm, v)
					} else if v != nil && (r.noResSym == nil || !v.SameAs(r.noResSym)) {
						out.res.ResultRef = r.recordTurnResultOnLoop(vm, seq, v)
						r.lastResultRef = out.res.ResultRef
					}
				}
				if out.err == nil && r.samplePreviews {
					r.rememberPreviewLength(v, out.res)
				}
				sendOutcome(out)
			}
			// A foreground subscriber can precede a catch in the same goja
			// drain. Report only after that drain, before waking the caller.
			if len(r.rejectionTracker) != 0 && !r.loop.hasContinuations() {
				if out.err != nil {
					scope.cancelHostCalls()
				}
				r.afterJob = append(r.afterJob, commit)
				return
			}
			commit()
		}
		sendResult := func(v goja.Value) {
			if !scope.aborted.Load() {
				if opts.Internal && r.LastTurnSeq() == 0 {
					r.captureGlobalHelp(vm)
				}
				res := r.buildResult(vm, v)
				if r.samplePreviews && (r.closed.Load() || ctx.Err() != nil) {
					scope.aborted.Store(true)
					return
				}
				res.TurnSeq = seq
				finish(v, outcome{res: res})
			}
		}

		if retVal == nil || goja.IsUndefined(retVal) || goja.IsNull(retVal) {
			sendResult(retVal)
			return
		}
		pObj := retVal.ToObject(vm)
		thenVal, ok := safeGetProp(pObj, "then")
		if scope.exitRequested.Load() || scope.aborted.Load() {
			return
		}
		if !ok {
			sendResult(retVal)
			return
		}
		thenFn, ok := goja.AssertFunction(thenVal)
		if !ok {
			sendResult(retVal)
			return
		}

		onFulfilled := vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if scope.aborted.Load() {
				return goja.Undefined()
			}
			sendResult(call.Argument(0))
			return goja.Undefined()
		})
		onRejected := vm.ToValue(func(call goja.FunctionCall) goja.Value {
			if scope.exitRequested.Load() || scope.aborted.Load() {
				return goja.Undefined()
			}
			reason := call.Argument(0)
			// Map rejection reason BEFORE committing completed so any user toString()/getter
			// invoking exit() still delivers the exit outcome cleanly without hanging.
			mapped := attachSeq(r.mapRejectedReason(filename, reason))
			if scope.exitRequested.Load() || scope.aborted.Load() {
				return goja.Undefined()
			}
			finish(reason, outcome{res: ExecResult{TurnSeq: seq}, err: mapped})
			return goja.Undefined()
		})

		if _, err := thenFn(pObj, onFulfilled, onRejected); err != nil {
			commitRuntimeError(err)
		}
	})

	if !scheduled {
		close(stopWatch)
		<-watchDone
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
		close(stopWatch)
		<-watchDone
		return finalizeOutcome(out)

	case cause := <-interruptCh:
		close(stopWatch)
		<-watchDone
		// The token is already committed. A pre-start abort or exit may also
		// have published an outcome while the watcher was stopping.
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
		close(stopWatch)
		<-watchDone
		if tok := getInterruptTok(); tok != 0 {
			r.loop.EndInterrupt(tok, 0)
		}
		return ExecResult{TurnSeq: seq}, ErrRuntimeClosed

	case <-r.loop.doneCh:
		close(stopWatch)
		<-watchDone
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
	if r.loop.RunOnLoop(func(*goja.Runtime) {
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

func (r *Runtime) recordTurnResultOnLoop(vm *goja.Runtime, seq int64, v goja.Value) string {
	if r.recordResultFn != nil {
		ref, err := safeCallCallable(r.recordResultFn, goja.Undefined(), vm.ToValue(seq), v)
		if err == nil && ref != nil && goja.IsString(ref) {
			return ref.String()
		}
	}
	return ""
}

func (r *Runtime) recordTurnErrorOnLoop(vm *goja.Runtime, errVal goja.Value) {
	if r.recordErrorFn == nil {
		return
	}
	_, _ = safeCallCallable(r.recordErrorFn, goja.Undefined(), errVal)
}

func (r *Runtime) recordGojaErrorOnLoop(vm *goja.Runtime, err error) {
	if err == nil {
		return
	}
	// These are direct results of Goja calls. Traversing a JS exception's
	// error chain here could execute a getter after the turn has committed.
	switch e := err.(type) {
	case *goja.InterruptedError:
		return
	case *goja.Exception:
		r.recordTurnErrorOnLoop(vm, e.Value())
	default:
		r.recordTurnErrorOnLoop(vm, r.newGoError(vm, err))
	}
}

// OnLoopGoroutine reports whether the caller is currently executing on this
// Runtime's EventLoop goroutine.
func (r *Runtime) OnLoopGoroutine() bool {
	return r != nil && r.loop.OnLoopGoroutine()
}

// recordSyntheticError publishes a synthetic Go error immediately into an atomic
// pending slot (so _error reads on the loop observe it without waiting for FIFO
// drainage) and queues a non-blocking flush job onto the EventLoop so syntax errors
// and soft interrupts never block behind a slow background timer.
func (r *Runtime) recordSyntheticError(err error) {
	if err == nil || r.closed.Load() || r.loop.IsClosing() {
		return
	}
	r.pendingSyntheticErr.Store(&err)
	r.loop.RunOnLoop(func(vm *goja.Runtime) {
		if r.closed.Load() || r.loop.IsClosing() {
			return
		}
		ptr := r.pendingSyntheticErr.Swap(nil)
		if ptr == nil || *ptr == nil {
			return
		}
		r.recordTurnErrorOnLoop(vm, r.newGoError(vm, *ptr))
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
	if ex, ok := err.(*goja.Exception); ok {
		ev := r.exceptionToEvalError(defaultFile, ex)
		r.enrichRuntimeError(ev)
		return ev
	}

	// goja returns these errors directly. Walking Exception.Unwrap can run
	// a thrown Proxy's getPrototypeOf trap just to classify the error.
	if intErr, ok := err.(*goja.InterruptedError); ok {
		cause := err
		if c, ok := intErr.Value().(error); ok {
			cause = c
		}
		return &EvalError{
			Kind:     ErrKindInterrupted,
			Message:  fmt.Sprint(intErr.Value()),
			Filename: defaultFile,
			Cause:    cause,
		}
	}

	if stackErr, ok := err.(*goja.StackOverflowError); ok {
		msg := safeValueString(stackErr.Value())
		if msg == "" || msg == "undefined" || msg == "[object Object]" {
			msg = "RangeError: Maximum call stack size exceeded"
		} else if !strings.Contains(msg, "RangeError") {
			msg = "RangeError: " + msg
		}
		ev := &EvalError{
			Kind:     ErrKindRuntime,
			Message:  msg,
			Filename: defaultFile,
			Cause:    stackErr,
		}
		ev.setStack(r.mapStackFrames(stackErr.Stack()))
		return ev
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

func (r *Runtime) exceptionToEvalError(defaultFile string, ex *goja.Exception) *EvalError {
	ev := &EvalError{
		Kind:     ErrKindRuntime,
		Message:  safeValueString(ex.Value()),
		Filename: defaultFile,
	}
	cause := &exceptionCause{exception: ex, message: ev.Message}
	if obj, ok := ex.Value().(*goja.Object); ok {
		cause.cause = r.hostErrorCause(obj)
		if resolution, ok := cause.cause.(*moduleResolutionError); ok {
			cause.cause = &moduleResolutionCause{resolution}
		}
	}
	ev.Cause = cause
	ev.setStack(r.mapStackFrames(ex.Stack()))
	return ev
}

func (r *Runtime) mapRejectedReason(defaultFile string, reason goja.Value) *EvalError {
	ev := &EvalError{
		Kind:     ErrKindRuntime,
		Message:  safeValueString(reason),
		Filename: defaultFile,
	}

	if obj, ok := reason.(*goja.Object); ok {
		ev.Cause = exportedError(obj)
		if failure, ok := ev.Cause.(*hostFailure); ok {
			ev.Cause = failure.cause // the bare GoError.value was itself rejected
		}
		if ex, ok := ev.Cause.(*goja.Exception); ok {
			exEv := r.exceptionToEvalError(defaultFile, ex)
			r.enrichRuntimeError(exEv)
			return exEv
		}
		if ev.Cause == nil {
			ev.Cause = r.hostErrorCause(obj)
		} else {
			// A script can reject with GoError.value directly. Its Go
			// wrapper can still contain a live nested JS exception.
			ev.Cause = safeHostError(ev.Cause)
		}
		if resolution, ok := ev.Cause.(*moduleResolutionError); ok {
			ev.Cause = &moduleResolutionCause{resolution}
		}
		if stackVal, ok := safeGetProp(obj, "stack"); ok && stackVal != nil && !goja.IsUndefined(stackVal) && !goja.IsNull(stackVal) {
			ev.setStack(r.parseJSStackString(safeValueString(stackVal)))
		}
	}
	r.enrichRuntimeError(ev)
	return ev
}

func (r *Runtime) sourceLine(filename string, line int) int {
	if count, ok := r.turnLines.Load(filename); ok {
		return mapWrapperLine(line, count.(int))
	}
	return line
}

func (r *Runtime) mapOneStackFrame(f goja.StackFrame) StackFrame {
	pos := f.Position()
	return StackFrame{
		FuncName: f.FuncName(),
		Filename: pos.Filename,
		Line:     r.sourceLine(pos.Filename, pos.Line),
		Column:   pos.Column,
	}
}

func (r *Runtime) mapStackFrames(raw []goja.StackFrame) []StackFrame {
	// Filter before counting visible frames. Goja owns the original stack,
	// which may also be formatted later as a promise rejection.
	internal := func(f goja.StackFrame) bool { return f.SrcName() == bootstrapFilename }
	if slices.ContainsFunc(raw, internal) {
		raw = slices.DeleteFunc(slices.Clone(raw), internal)
	}
	if len(raw) > maxStackFrames {
		omitted := len(raw) - stackHeadFrameCount - stackTailFrameCount
		out := make([]StackFrame, 0, stackHeadFrameCount+1+stackTailFrameCount)
		for _, f := range raw[:stackHeadFrameCount] {
			out = append(out, r.mapOneStackFrame(f))
		}
		out = append(out, omittedFramesMarker(omitted))
		for _, f := range raw[len(raw)-stackTailFrameCount:] {
			out = append(out, r.mapOneStackFrame(f))
		}
		return out
	}
	out := make([]StackFrame, 0, len(raw))
	for _, f := range raw {
		out = append(out, r.mapOneStackFrame(f))
	}
	return out
}

// parseJSStackString parses goja Error.stack lines like:
//
//	at boom (turn-1.js:3:9(4))
//	at turn-1.js:4:5(8)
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
		pcIdx := strings.Index(loc, "(")
		if pcIdx != -1 {
			loc = loc[:pcIdx]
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
		ln = r.sourceLine(fname, ln)
		if fname == bootstrapFilename {
			continue
		}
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
	if r.loop != nil {
		return r.loop.TerminateTimeout(wait)
	}
	return true
}
