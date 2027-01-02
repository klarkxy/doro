package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moejs"
	moejsengine "github.com/MoeForge/moejs/engine"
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

var (
	errLoopTerminated = errors.New("event loop terminated")
)

// PromiseRejectionEvent captures a Promise rejection lifecycle event reported
// by MoeJS's HostPromiseRejectionTracker.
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

	// MemoryLimit optionally sets MoeJS's approximate per-runtime heap/allocation
	// budget in bytes (0 = unlimited).
	MemoryLimit int64

	// Importer optionally wires a per-VM moejs.Importer for native ESM import() and import.meta.
	Importer *moejs.Importer

	// OnTimerError is called on the event loop goroutine when a timer or immediate
	// callback throws an uncaught JS error (excluding loop termination interrupts).
	OnTimerError func(err *EvalError)

	// OnPromiseRejection is called on the event loop goroutine whenever MoeJS
	// invokes its HostPromiseRejectionTracker (both reject and handle operations).
	OnPromiseRejection func(evt PromiseRejectionEvent)

	// OnJobComplete is called on the event loop goroutine after each queued job
	// finishes executing (when the loop is not closing).
	OnJobComplete func()

	// OnAsyncError is called on the event loop goroutine when an isolated
	// async continuation encounters an uncatchable runtime error.
	OnAsyncError func(scopeID int64, err error)

	// MapError converts a MoeJS execution error to a structured EvalError.
	MapError func(err error) *EvalError

	// MapRejection converts a rejected moejs.Value to a structured EvalError.
	MapRejection func(reason moejs.Value) *EvalError

	// CheckScopeCanceled synchronously checks whether a live foreground scope's
	// context has already been canceled/expired and registers scope cancellation
	// before a queued continuation executes.
	CheckScopeCanceled func(scopeID int64) bool
}

type timerEntry struct {
	id           int64
	ownerScope   int64
	hosts        *hostLifetime
	sharedModule string
	interval     bool
	delay        time.Duration
	fn           *moejs.Object
	goFn         func(*moejs.Runtime)
	args         []moejs.Value
	timer        *time.Timer
	canceled     bool
	fired        bool // one-shot callback in progress, no longer clearable
}

// Reactions and timers outlive foreground registration. Carry only the
// limits on future host calls, never the eval's foreground authority.
type asyncScope struct {
	id     int64
	hosts  *hostLifetime
	reload *evalScope // cancellation for a discarded module initialization
}

type pendingInterrupt struct {
	scope int64
	cause any
}

type awaitJob struct {
	fn    func(*moejs.Runtime)
	roots []moejs.Value
}

// EventLoop owns a single moejs.Runtime and runs all JS execution and timer
// callbacks sequentially on one dedicated goroutine.
type EventLoop struct {
	vm               *moejs.Runtime
	realm            *moejs.Realm
	maxCallStackSize int
	memoryLimit      int64

	mu                sync.Mutex
	closing           bool
	closed            bool
	jobs              []func(*moejs.Runtime)
	timers            map[int64]*timerEntry
	nextTimerID       int64
	liveScopes        map[int64]*hostLifetime
	background        scopeActivity
	unconfirmedCalls  int
	canceledScopes    map[int64]struct{}
	pendingReactions  uint64
	runningScope      int64
	inDrain           bool
	drainOwnerScope   int64
	interruptSeq      uint64
	interruptBarriers []func()                    // run under mu between jobs, before isolated awaits
	activeInterrupts  map[uint64]int64            // tok -> target scope (0 = global/unscoped)
	pendingInterrupts map[uint64]pendingInterrupt // deferred scoped interrupts for bounded escalation

	// activeScope holds the ID of the currently active foreground turn (0 when idle).
	// goroutineID and jobActive detect reentrant blocking calls made from the loop goroutine itself.
	// inTimer, depthBiasApplied, execScope, asyncStack, sharedBatch, lastBatchScope,
	// pendingSubs, settledPin, selfInterruptedScope, and Promise bootstrap handles are
	// accessed exclusively on the single loop goroutine.
	activeScope          atomic.Int64
	nodeHolds            atomic.Int64
	goroutineID          atomic.Uint64
	jobActive            atomic.Bool
	inTimer              bool
	depthBiasApplied     bool
	depth0State          moejsengine.CallState
	depth1State          moejsengine.CallState
	depthBiasCache       map[int]moejsengine.CallState
	execScope            asyncScope
	asyncStack           []asyncScopeFrame
	sharedBatch          bool
	lastBatchScope       int64
	awaitJobs            []awaitJob
	nextSubID            uint64
	pendingSubs          map[uint64]*pendingReaction
	settledPin           []*moejs.Object
	selfInterruptedScope int64

	nativeQueueMicrotask *moejs.Object
	wrappedMicrotasks    map[*moejs.Object]struct{}
	publicPromiseCtor    *moejs.Object
	publicSpeciesGetter  *moejs.Object
	resolvedZero         *moejs.Object
	assimilateThenable   *moejs.Object
	internalZeroCtor     *moejs.Object
	patchedPromiseThen   *moejs.Object
	internalThenDepth    int
	nativeThenDepth      int

	// Optional loop-goroutine-only test hook invoked when an await observer delivers.
	onAwaitObserver func(scope int64)

	wakeupCh  chan struct{}
	closingCh chan struct{}
	doneCh    chan struct{}

	onTimerError            func(err *EvalError)
	onPromiseRejection      func(evt PromiseRejectionEvent)
	onJobComplete           func()
	onAsyncError            func(scopeID int64, err error)
	mapError                func(err error) *EvalError
	mapRejection            func(reason moejs.Value) *EvalError
	checkScopeCanceled      func(scopeID int64) bool
	activeModuleEvalOrigin  func(r *moejsengine.Realm) (asyncScope, string, bool)
	adoptSharedModuleOrigin func(modName string, excludingScope int64, isCanceled func(int64) bool) (asyncScope, bool)
	onJobsEmpty             func()
}

// NewEventLoop creates a new EventLoop with its own moejs.Runtime (mutable intrinsics,
// pure Go interpreter), installs timer and microtask globals, registers the Promise
// rejection tracker, and starts the single loop goroutine.
func NewEventLoop(cfg EventLoopConfig) *EventLoop {
	vm := moejs.NewRuntime(moejs.Options{
		MutableIntrinsics: true,
		MemoryLimit:       cfg.MemoryLimit,
		Importer:          cfg.Importer,
	})
	realm := vm.Realm()
	maxStack := cfg.MaxCallStackSize
	if maxStack <= 0 {
		maxStack = DefaultMaxCallStackSize
	}
	if maxStack > moejsengine.MaxCallDepth {
		maxStack = moejsengine.MaxCallDepth
	}
	// Capture full stacks up to MaxCallDepth so collapseStackFrames can emit
	// head/tail frames and an accurate omission marker (matching Doro contract).
	if errCtor := realm.ErrorConstructorFor(moejsengine.KindError); errCtor != nil {
		_ = setProp(realm, errCtor, "stackTraceLimit", moejs.Int(moejsengine.MaxCallDepth))
	}

	// Capture clean CallState snapshots at depth 0 and depth 1 before starting
	// the loop goroutine so callWithDepthLimitBonus can bias callDepth in O(1).
	depth0State := realm.CallState()
	_ = realm.EnterCall()
	depth1State := realm.CallState()
	realm.ExitCall()

	l := &EventLoop{
		vm:                 vm,
		realm:              realm,
		maxCallStackSize:   maxStack,
		memoryLimit:        cfg.MemoryLimit,
		depth0State:        depth0State,
		depth1State:        depth1State,
		depthBiasCache:     make(map[int]moejsengine.CallState, 4),
		timers:             make(map[int64]*timerEntry),
		liveScopes:         make(map[int64]*hostLifetime),
		canceledScopes:     make(map[int64]struct{}),
		activeInterrupts:   make(map[uint64]int64),
		pendingInterrupts:  make(map[uint64]pendingInterrupt),
		pendingSubs:        make(map[uint64]*pendingReaction),
		wrappedMicrotasks:  make(map[*moejs.Object]struct{}),
		wakeupCh:           make(chan struct{}, 1),
		closingCh:          make(chan struct{}),
		doneCh:             make(chan struct{}),
		onTimerError:       cfg.OnTimerError,
		onPromiseRejection: cfg.OnPromiseRejection,
		onJobComplete:      cfg.OnJobComplete,
		onAsyncError:       cfg.OnAsyncError,
		mapError:           cfg.MapError,
		mapRejection:       cfg.MapRejection,
		checkScopeCanceled: cfg.CheckScopeCanceled,
	}
	if l.mapError == nil {
		l.mapError = defaultMapLoopError
	}
	if l.mapRejection == nil {
		l.mapRejection = defaultMapLoopRejection
	}

	l.installGlobals()
	vm.SetPromiseRejectionTracker(func(p moejs.Value, op moejs.PromiseRejectionOperation) {
		if l.onPromiseRejection == nil || l.IsClosing() {
			return
		}
		_, reason, _ := moejs.PromiseResult(p)
		l.onPromiseRejection(PromiseRejectionEvent{
			Handled: op == moejs.PromiseRejectionHandle,
			Reason:  safeValueString(reason),
			Err:     l.mapRejection(reason),
		})
	})
	if cfg.MemoryLimit > 0 {
		vm.AddLiveRoots(l.collectLiveRoots)
	}

	go l.run()
	return l
}

// NewPromise creates a pending Promise on the EventLoop's runtime along with
// resolve and reject functions. Must be called on the loop goroutine.
// Settling from outside an active JS call isolates the resulting microtask
// drain so untracked native continuations never inherit the settling scope,
// while restoring the caller's scope before returning.
func (l *EventLoop) NewPromise() (p moejs.Value, resolve, reject func(moejs.Value) error) {
	p, rawResolve, rawReject := l.vm.NewPromise()
	pObj := nativePromise(p)
	wrap := func(settle func(moejs.Value) error) func(moejs.Value) error {
		return func(v moejs.Value) error {
			l.pinSettled(pObj)
			if l.realm.CallDepth() > 0 {
				return settle(v)
			}
			prevExec := l.execScope
			l.mu.Lock()
			prevRunning := l.runningScope
			prevInDrain := l.inDrain
			prevDrainOwner := l.drainOwnerScope
			l.mu.Unlock()

			l.realm.HoldJobs()
			err := settle(v)
			l.clearExecScopeForDrain()
			err = l.realm.ReleaseJobs(err)

			l.execScope = prevExec
			l.mu.Lock()
			l.runningScope = prevRunning
			l.inDrain = prevInDrain
			l.drainOwnerScope = prevDrainOwner
			l.mu.Unlock()
			return err
		}
	}
	return p, wrap(rawResolve), wrap(rawReject)
}

// SetPromiseRejectionTracker sets the Promise rejection lifecycle callback on
// the underlying MoeJS runtime. Must be called on the loop goroutine.
func (l *EventLoop) SetPromiseRejectionTracker(fn func(p moejs.Value, op moejs.PromiseRejectionOperation)) {
	l.vm.SetPromiseRejectionTracker(fn)
}

func (l *EventLoop) collectLiveRoots(add func(moejs.Value)) {
	for _, o := range []*moejs.Object{
		l.nativeQueueMicrotask, l.publicPromiseCtor, l.publicSpeciesGetter,
		l.resolvedZero, l.assimilateThenable, l.internalZeroCtor, l.patchedPromiseThen,
	} {
		if o != nil {
			add(objVal(o))
		}
	}
	l.mu.Lock()
	for _, entry := range l.timers {
		if entry.fn != nil {
			add(objVal(entry.fn))
		}
		for _, arg := range entry.args {
			add(arg)
		}
	}
	for _, job := range l.awaitJobs {
		for _, root := range job.roots {
			add(root)
		}
	}
	l.mu.Unlock()
	for _, p := range l.settledPin {
		if p != nil {
			add(objVal(p))
		}
	}
	for _, sub := range l.pendingSubs {
		if sub.strongSource != nil {
			add(objVal(sub.strongSource))
		} else if !sub.microtask && sub.source.Value() == nil {
			continue
		}
		if sub.onFulfilled != nil {
			add(objVal(sub.onFulfilled))
		}
		if sub.onRejected != nil {
			add(objVal(sub.onRejected))
		}
	}
}

func isSoftInterrupt(err error) bool {
	if err == nil {
		return false
	}
	intErr, ok := err.(*moejs.InterruptedError)
	if !ok {
		return false
	}
	var memErr *moejs.MemoryLimitError
	return !errors.As(intErr, &memErr)
}

func isMemoryLimitError(err error) bool {
	if err == nil {
		return false
	}
	var memErr *moejs.MemoryLimitError
	return errors.As(err, &memErr)
}

// callWithDepthLimit enforces l.maxCallStackSize inside user JS execution by
// biasing MoeJS's callDepth so user frames have up to maxCallStackSize depth
// without internal HoldJobs frames starving small configured stack limits.
// Must be called on the loop goroutine.
func (l *EventLoop) callWithDepthLimit(fn func() (moejs.Value, error)) (moejs.Value, error) {
	return l.callWithDepthLimitBonus(0, fn)
}

func (l *EventLoop) callWithDepthLimitBonus(extra int, fn func() (moejs.Value, error)) (moejs.Value, error) {
	limit := l.maxCallStackSize + extra
	if l.depthBiasApplied || l.maxCallStackSize <= 0 || limit >= moejsengine.MaxCallDepth {
		return fn()
	}
	curDepth := l.realm.CallDepth()
	bias := moejsengine.MaxCallDepth - limit - curDepth
	if bias <= 0 {
		return fn()
	}
	avail := moejsengine.MaxCallDepth - 1 - curDepth
	if avail <= 0 {
		return fn()
	}
	if bias > avail {
		bias = avail
	}

	// Fast O(1) path using CallState snapshots when at a clean top-level frame
	// boundary (sp == 0, nframes == 0, depth in {0, 1}). Restoring to depth >= 1
	// touches only callDepth/sp/nframes with zero side effects on mem or jobs.
	curCS := l.realm.CallState()
	if curCS == l.depth1State || curCS == l.depth0State {
		targetDepth := curDepth + bias
		biasedCS, ok := l.depthBiasCache[targetDepth]
		if ok {
			l.realm.RestoreCallState(biasedCS)
		} else {
			added := 0
			for range bias {
				if err := l.realm.EnterCall(); err != nil {
					break
				}
				added++
			}
			biasedCS = l.realm.CallState()
			if added == bias {
				l.depthBiasCache[targetDepth] = biasedCS
			}
			bias = added
		}
		l.depthBiasApplied = true
		defer func() {
			l.depthBiasApplied = false
			if l.realm.CallState() == biasedCS {
				l.realm.RestoreCallState(l.depth1State)
				if curDepth == 0 {
					l.realm.ExitCall()
				}
			} else {
				for range bias {
					l.realm.ExitCall()
				}
			}
		}()
		return fn()
	}

	added := 0
	for range bias {
		if err := l.realm.EnterCall(); err != nil {
			break
		}
		added++
	}
	l.depthBiasApplied = true
	defer func() {
		l.depthBiasApplied = false
		for range added {
			l.realm.ExitCall()
		}
	}()
	return fn()
}

// pinSettled retains a strong reference to a settled Promise for the remainder
// of the current EventLoop job so Go GC cannot collect anonymous intermediate
// Promises in a chain before recoverDroppedReactions reads PromiseResult().
// Loop-goroutine only.
func (l *EventLoop) pinSettled(p *moejs.Object) {
	if p == nil || len(l.pendingSubs) == 0 {
		return
	}
	l.settledPin = append(l.settledPin, p)
}

func (l *EventLoop) clearSettledPins() {
	if len(l.settledPin) == 0 {
		return
	}
	clear(l.settledPin)
	if cap(l.settledPin) > 256 {
		l.settledPin = nil
	} else {
		l.settledPin = l.settledPin[:0]
	}
}

// clearExecScopeForDrain drops execScope and runningScope to unattributed before
// realm.ReleaseJobs drains native microtasks so untracked native continuations
// cannot borrow the synchronous caller's turn authorization.
func (l *EventLoop) clearExecScopeForDrain() {
	l.clearExecScopeForDrainOwner(0)
}

func (l *EventLoop) clearExecScopeForDrainOwner(ownerHint int64) {
	prev := l.execScope.id
	l.execScope = asyncScope{}
	l.mu.Lock()
	owner := l.runningScope
	if owner == 0 {
		owner = prev
	}
	if owner == 0 {
		owner = ownerHint
	}
	if l.runningScope != 0 {
		l.releaseScopeInterruptsLocked(l.runningScope)
	}
	if prev != 0 {
		l.releaseScopeInterruptsLocked(prev)
	}
	l.runningScope = 0
	l.inDrain = true
	l.drainOwnerScope = owner
	l.mu.Unlock()
}

// asyncSliceFrame tracks the active inline resumed slice of one private
// AST-rewritten async function activation. Only the private engine await guard
// (never globalThis["<doro:await>"]) can create, enter, or exit a frame, and
// every exit path (next await, for-await, return, throw) clears execScope
// synchronously before control returns to MoeJS's microtask drain.
type asyncSliceFrame struct {
	active      bool
	prevExec    asyncScope
	prevRunning int64
	scopeID     int64
	stackBase   int
}

func (l *EventLoop) enterSliceFrame(f *asyncSliceFrame, origin asyncScope) {
	if f == nil || f.active {
		return
	}
	f.stackBase = len(l.asyncStack)
	f.prevExec = l.execScope
	l.mu.Lock()
	f.prevRunning = l.runningScope
	l.runningScope = origin.id
	l.execScope = origin
	if f.prevRunning == 0 && origin.id > 0 {
		l.releaseForeignScopedInterruptsLocked(origin.id)
	}
	l.mu.Unlock()
	f.scopeID = origin.id
	f.active = true
	l.asyncStack = append(l.asyncStack, asyncScopeFrame{
		prevExec:    f.prevExec,
		prevRunning: f.prevRunning,
		scope:       origin.id,
	})
}

func (l *EventLoop) exitSliceFrame(f *asyncSliceFrame) {
	if f == nil || !f.active {
		return
	}
	f.active = false
	l.restoreScopeOnExit(f.stackBase, f.prevExec, f.prevRunning, f.scopeID)
}

// releaseJobsIsolated clears execScope before draining MoeJS's microtask queue
// and unwinds any asyncStack frames left behind if an uncatchable interrupt
// aborted an inline async slice mid-drain.
func (l *EventLoop) releaseJobsIsolated(ownerHint int64, callErr error) error {
	stackBase := len(l.asyncStack)
	l.clearExecScopeForDrainOwner(ownerHint)
	err := l.realm.ReleaseJobs(callErr)
	if len(l.asyncStack) > stackBase || l.execScope != (asyncScope{}) {
		l.restoreScopeOnExit(stackBase, asyncScope{}, 0, 0)
	}
	if l.onJobsEmpty != nil && l.realm.CallDepth() == 0 && !l.realm.JobsPending() {
		l.onJobsEmpty()
	}
	return err
}

// effectiveOriginWithModule returns the active execution asyncScope and, when
// recovered from an in-flight async ESM module frame on the live JS call stack,
// that module's canonical name. Must be called on the loop goroutine.
func (l *EventLoop) effectiveOriginWithModule(r *moejsengine.Realm) (asyncScope, string) {
	if l.execScope.id != 0 || l.execScope.hosts != nil {
		return l.execScope, ""
	}
	if l.activeModuleEvalOrigin != nil {
		if origin, modName, ok := l.activeModuleEvalOrigin(r); ok {
			return origin, modName
		}
	}
	return asyncScope{id: l.CurrentExecScope(), hosts: l.execScope.hosts, reload: l.execScope.reload}, ""
}

// effectiveOrigin returns the active execution asyncScope, falling back to an
// in-flight ESM TLA module frame on the live JS call stack when execScope is
// currently unattributed. Must be called on the loop goroutine.
func (l *EventLoop) effectiveOrigin(r *moejsengine.Realm) asyncScope {
	origin, _ := l.effectiveOriginWithModule(r)
	return origin
}

// runBracketed executes fn under HoldJobs() and, when outermost (CallDepth()==1),
// drains any microtasks queued by fn with execScope cleared to unattributed
// before restoring the caller's execution scope.
func (l *EventLoop) runBracketed(fn func() error) (callErr, drainErr error) {
	l.realm.HoldJobs()
	callErr = fn()
	if l.realm.CallDepth() == 1 {
		prevExec := l.execScope
		l.mu.Lock()
		prevRunning := l.runningScope
		prevInDrain := l.inDrain
		prevDrainOwner := l.drainOwnerScope
		l.mu.Unlock()

		drainErr = l.releaseJobsIsolated(0, callErr)

		l.execScope = prevExec
		l.mu.Lock()
		l.runningScope = prevRunning
		l.inDrain = prevInDrain
		l.drainOwnerScope = prevDrainOwner
		l.mu.Unlock()
		return callErr, drainErr
	}
	drainErr = l.realm.ReleaseJobs(callErr)
	return callErr, drainErr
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
// or a timer/reaction callback from a finished turn is firing). Must be called on
// the loop goroutine.
func (l *EventLoop) IsBackgroundExecution() bool {
	_, bg := l.CurrentConsoleContext()
	return bg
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
// interrupt flag immediately if no other interrupt tokens remain.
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

// releaseAllScopedInterruptsLocked clears any per-scope interrupt tokens once
// a job has completely exited on the loop goroutine so a canceled turn's
// interrupt flag can never leak into recoverDroppedReactions(), peer awaitJobs,
// or a subsequent turn before EndInterrupt's barrier runs.
func (l *EventLoop) releaseAllScopedInterruptsLocked() {
	if len(l.activeInterrupts) == 0 {
		return
	}
	changed := false
	for tok, target := range l.activeInterrupts {
		if target > 0 {
			delete(l.activeInterrupts, tok)
			changed = true
		}
	}
	if changed && len(l.activeInterrupts) == 0 && !l.closing && !l.closed {
		l.vm.ClearInterrupt()
	}
}

func (l *EventLoop) isScopeLiveLocked(scope int64) bool {
	if scope <= 0 {
		return false
	}
	_, ok := l.liveScopes[scope]
	return ok
}

// canInterruptUnattributedDrainLocked reports whether an interrupt for scope
// may safely force-interrupt an unattributed native microtask drain
// (runningScope == 0 && inDrain, e.g. dynamic eval / new Function CPU spin).
// Requiring scope to be live guarantees a late/stale interrupt from a finished
// turn can never poison a subsequent turn, and a drain owned by a different
// live foreground turn is never interrupted collaterally.
func (l *EventLoop) canInterruptUnattributedDrainLocked(scope int64) bool {
	if !l.inDrain || l.runningScope != 0 || !l.isScopeLiveLocked(scope) {
		return false
	}
	return l.drainOwnerScope == 0 || l.drainOwnerScope == scope || !l.isScopeLiveLocked(l.drainOwnerScope)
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
	l.execScope = prevExec
	l.mu.Lock()
	if l.runningScope != prevRunning {
		l.releaseScopeInterruptsLocked(l.runningScope)
	}
	l.runningScope = prevRunning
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

// releaseForeignScopedInterruptsLocked clears per-scope interrupt tokens targeting
// other scopes when entering a top-level scope execution (prevRunning == 0), so a
// canceled turn's interrupt set during an unattributed drain gap can never hit an
// unrelated surviving turn's reaction or timer.
func (l *EventLoop) releaseForeignScopedInterruptsLocked(scope int64) {
	if scope <= 0 || len(l.activeInterrupts) == 0 {
		return
	}
	changed := false
	for tok, target := range l.activeInterrupts {
		if target > 0 && target != scope {
			delete(l.activeInterrupts, tok)
			changed = true
		}
	}
	if changed && len(l.activeInterrupts) == 0 && !l.closing && !l.closed {
		l.vm.ClearInterrupt()
	}
}

// withAsyncScope executes fn on the loop goroutine with execScope and runningScope
// bound to scope, restoring the previous scope on normal return, throw, or panic.
func (l *EventLoop) withAsyncScope(scope asyncScope, fn func()) {
	stackBase := len(l.asyncStack)
	prevExec := l.execScope
	l.mu.Lock()
	prevRunning := l.runningScope
	l.runningScope = scope.id
	l.execScope = scope
	if prevRunning == 0 && scope.id > 0 {
		l.releaseForeignScopedInterruptsLocked(scope.id)
	}
	l.mu.Unlock()
	l.asyncStack = append(l.asyncStack, asyncScopeFrame{
		prevExec:    prevExec,
		prevRunning: prevRunning,
		scope:       scope.id,
	})
	defer l.restoreScopeOnExit(stackBase, prevExec, prevRunning, scope.id)
	fn()
}

func (l *EventLoop) noteBatchScope(scopeID int64) {
	if scopeID != 0 {
		if l.lastBatchScope != 0 && l.lastBatchScope != scopeID {
			l.sharedBatch = true
		}
		l.lastBatchScope = scopeID
	}
}

func (l *EventLoop) installGlobals() {
	realm := l.realm
	_ = defineGlobalProp(realm, "setTimeout", objVal(makeHostFunc(realm, "setTimeout", 2, l.jsSetTimeout)))
	_ = defineGlobalProp(realm, "clearTimeout", objVal(makeHostFunc(realm, "clearTimeout", 1, l.jsClearTimer)))
	_ = defineGlobalProp(realm, "setInterval", objVal(makeHostFunc(realm, "setInterval", 2, l.jsSetInterval)))
	_ = defineGlobalProp(realm, "clearInterval", objVal(makeHostFunc(realm, "clearInterval", 1, l.jsClearTimer)))
	_ = defineGlobalProp(realm, "setImmediate", objVal(makeHostFunc(realm, "setImmediate", 1, l.jsSetImmediate)))
	_ = defineGlobalProp(realm, "clearImmediate", objVal(makeHostFunc(realm, "clearImmediate", 1, l.jsClearTimer)))

	// Wrap queueMicrotask at EventLoop creation so even bare EventLoops capture
	// registering asyncScope. Deduplicated via wrappedMicrotaskTag when Runtime
	// bootstrap also wraps queueMicrotask.
	if qm := getGlobal(realm, "queueMicrotask"); isCallable(qm) {
		l.nativeQueueMicrotask = qm.AsObject()
		wrappedQM := makeHostFunc(realm, "queueMicrotask", 1, l.jsQueueMicrotask)
		_ = defineDataProp(realm, realm.Global, "queueMicrotask", objVal(wrappedQM), true, false, true)
	}
}

func (l *EventLoop) jsQueueMicrotask(r *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
	cbVal := moejs.Arg(args, 0)
	if !isCallable(cbVal) {
		return r.CallObject(l.nativeQueueMicrotask, moejs.Undefined(), args)
	}
	// If already wrapped by slotBootstrapJS -> wrapMicrotask, do not double-wrap.
	cbObj := cbVal.AsObject()
	if _, already := l.wrappedMicrotasks[cbObj]; already {
		delete(l.wrappedMicrotasks, cbObj)
		return r.CallObject(l.nativeQueueMicrotask, moejs.Undefined(), []moejs.Value{cbVal})
	}
	wrapped, err := l.wrapMicrotask(r, moejs.Undefined(), []moejs.Value{cbVal})
	if err != nil {
		return moejs.Undefined(), err
	}
	if wrapped.IsObject() {
		delete(l.wrappedMicrotasks, wrapped.AsObject())
	}
	return r.CallObject(l.nativeQueueMicrotask, moejs.Undefined(), []moejs.Value{wrapped})
}

// wrapMicrotask captures the registering asyncScope for queueMicrotask callbacks
// and registers them in pendingSubs so surviving turns' microtasks recover if
// another turn interrupts and triggers MoeJS dropJobs.
func (l *EventLoop) wrapMicrotask(r *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
	cbVal := moejs.Arg(args, 0)
	if !isCallable(cbVal) {
		return cbVal, nil
	}
	cb := cbVal.AsObject()
	origin := l.effectiveOrigin(r)

	l.mu.Lock()
	canceled := l.closing || l.closed || l.isScopeCanceledLocked(origin.id)
	tracked := false
	if !canceled && origin.hosts != nil {
		origin.hosts.reactions++
		l.pendingReactions++
		tracked = true
	}
	l.mu.Unlock()

	if canceled {
		noop := makeHostFunc(r, "microtask", 0, func(_ *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
			return moejs.Undefined(), nil
		})
		l.wrappedMicrotasks[noop] = struct{}{}
		return objVal(noop), nil
	}

	l.nextSubID++
	sub := &pendingReaction{
		id:        l.nextSubID,
		origin:    origin,
		tracked:   tracked,
		microtask: true,
	}

	wrapped := makeHostFunc(r, "microtask", 0, func(rlm *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
		if l.IsScopeCanceled(origin.id) {
			l.retireReaction(sub)
			return moejs.Undefined(), nil
		}
		var err error
		l.withAsyncScope(origin, func() {
			if l.currentScopeCanceled() {
				l.retireReaction(sub)
				return
			}
			if !l.claimReactionExecution(sub) {
				return
			}
			l.noteBatchScope(origin.id)
			_, err = l.callWithDepthLimit(func() (moejs.Value, error) {
				return rlm.CallObject(cb, moejs.Undefined(), nil)
			})
			if isSoftInterrupt(err) && l.consumeReactionInterrupt(origin.id) {
				err = nil
			}
		})
		return moejs.Undefined(), err
	})
	l.wrappedMicrotasks[wrapped] = struct{}{}
	sub.onFulfilled = wrapped
	if l.pendingSubs != nil {
		l.pendingSubs[sub.id] = sub
	}
	return objVal(wrapped), nil
}

// RunOnLoop queues fn to execute on the event loop goroutine.
// It returns false and discards fn if the loop is terminating or terminated.
func (l *EventLoop) RunOnLoop(fn func(*moejs.Runtime)) bool {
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

// RunSync executes fn synchronously on the EventLoop goroutine and waits for completion.
// Returns ErrLoopReentrant if called from the EventLoop goroutine itself, or ErrRuntimeClosed if closed.
// Synchronizes task claim against termination so RunSync never returns ErrRuntimeClosed
// while fn is executing or after fn has started.
func (l *EventLoop) RunSync(fn func(*moejs.Runtime)) error {
	return l.runSyncContext(context.Background(), fn)
}

// A canceled pending job loses its claim on the loop. Once claimed, the
// caller retains maintenance ownership until fn returns and observes ctx.
func (l *EventLoop) runSyncContext(ctx context.Context, fn func(*moejs.Runtime)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if fn == nil {
		return nil
	}
	if l.OnLoopGoroutine() {
		return ErrLoopReentrant
	}
	const (
		runSyncPending  int32 = 0
		runSyncRunning  int32 = 1
		runSyncCanceled int32 = 2
	)
	var state atomic.Int32
	done := make(chan struct{})
	if !l.RunOnLoop(func(vm *moejs.Runtime) {
		if !state.CompareAndSwap(runSyncPending, runSyncRunning) {
			return
		}
		defer close(done)
		fn(vm)
	}) {
		return ErrRuntimeClosed
	}
	select {
	case <-done:
		return nil
	case <-l.doneCh:
		select {
		case <-done:
			return nil
		default:
			return ErrRuntimeClosed
		}
	case <-ctx.Done():
		if state.CompareAndSwap(runSyncPending, runSyncCanceled) {
			// The queue may be behind a long-running timer. Release the
			// canceled read and its context now. It cannot win the claim.
			fn = nil
		} else {
			<-done
		}
		return ctx.Err()
	case <-l.closingCh:
		if state.CompareAndSwap(runSyncPending, runSyncCanceled) {
			return ErrRuntimeClosed
		}
		// The loop goroutine already claimed and started fn; wait for fn to
		// complete so caller memory is never accessed after RunSync returns.
		select {
		case <-done:
			return nil
		case <-l.doneCh:
			select {
			case <-done:
				return nil
			default:
				return ErrRuntimeClosed
			}
		}
	}
}

func (l *EventLoop) enqueueAwaitJob(fn func(*moejs.Runtime)) {
	l.enqueueAwaitJobWithRoots(fn)
}

func (l *EventLoop) enqueueAwaitJobWithRoots(fn func(*moejs.Runtime), roots ...moejs.Value) {
	if fn == nil {
		return
	}
	l.mu.Lock()
	if l.closing || l.closed {
		l.mu.Unlock()
		return
	}
	l.awaitJobs = append(l.awaitJobs, awaitJob{fn: fn, roots: roots})
	l.mu.Unlock()
	l.signal()
}

func (l *EventLoop) cancelTimerLocked(entry *timerEntry) {
	entry.canceled = true // also guards callbacks already queued for the loop
	if entry.timer != nil {
		entry.timer.Stop()
	}
	l.removeTimerLocked(entry.id)
}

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
			if entry.sharedModule != "" && l.adoptSharedModuleOrigin != nil {
				if nextOrigin, ok := l.adoptSharedModuleOrigin(entry.sharedModule, scope, l.isScopeCanceledLocked); ok {
					l.activityLocked(entry.ownerScope).timers--
					entry.ownerScope = nextOrigin.id
					entry.hosts = nextOrigin.hosts
					l.activityLocked(entry.ownerScope).timers++
					continue
				}
			}
			l.cancelTimerLocked(entry)
		}
	}
	l.mu.Unlock()
}

// IsScopeCanceled reports whether scope has been canceled.
func (l *EventLoop) IsScopeCanceled(scope int64) bool {
	if scope <= 0 {
		return false
	}
	l.mu.Lock()
	ok := l.isScopeCanceledLocked(scope)
	l.mu.Unlock()
	return ok
}

func (l *EventLoop) currentScopeCanceled() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.isScopeCanceledLocked(l.CurrentExecScope())
}

func (l *EventLoop) isScopeCanceledLocked(scope int64) bool {
	if scope <= 0 {
		return false
	}
	_, ok := l.canceledScopes[scope]
	return ok
}

// RunWithScope queues fn on the event loop goroutine and binds both execScope and
// runningScope to scope while fn is actively executing on the VM.
func (l *EventLoop) RunWithScope(scope int64, fn func(*moejs.Runtime)) bool {
	if fn == nil {
		return false
	}
	return l.RunOnLoop(func(vm *moejs.Runtime) {
		l.WithScopeOnLoop(scope, func() {
			fn(vm)
		})
	})
}

// BeginInterruptForScope registers an interrupt token and calls vm.Interrupt(v) only when
// scope == 0, the event loop is currently executing JS belonging to scope, or an
// unattributed native microtask drain (such as dynamic eval) is running while scope
// is live and no other live foreground turn owns the drain.
// Deferred scoped interrupts are retained in pendingInterrupts so EndInterrupt can
// escalate cleanly if the loop transitions from a peer reaction into an unattributed
// CPU busy-loop before reaching the interrupt barrier.
func (l *EventLoop) BeginInterruptForScope(scope int64, v any) uint64 {
	l.mu.Lock()
	l.interruptSeq++
	tok := l.interruptSeq
	if l.closing || l.closed {
		l.mu.Unlock()
		return tok
	}
	if scope == 0 || l.runningScope == scope || l.canInterruptUnattributedDrainLocked(scope) {
		l.activeInterrupts[tok] = scope
		l.vm.Interrupt(v)
	} else if scope > 0 {
		l.pendingInterrupts[tok] = pendingInterrupt{scope: scope, cause: v}
	}
	l.mu.Unlock()
	return tok
}

// EndInterrupt schedules a barrier job on the event loop that releases tok and clears
// the VM interrupt flag once no other interrupt tokens remain active.
// Waiting up to grace proves whether the loop goroutine stopped and is responsive.
func (l *EventLoop) EndInterrupt(tok uint64, grace time.Duration) bool {
	if tok == 0 {
		return true
	}
	cleared := make(chan struct{})
	l.mu.Lock()
	if l.closing || l.closed {
		delete(l.activeInterrupts, tok)
		delete(l.pendingInterrupts, tok)
		l.mu.Unlock()
		return false
	}
	_, hasDeferred := l.pendingInterrupts[tok]
	l.interruptBarriers = append(l.interruptBarriers, func() {
		delete(l.activeInterrupts, tok)
		delete(l.pendingInterrupts, tok)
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
			l.mu.Lock()
			delete(l.pendingInterrupts, tok)
			l.mu.Unlock()
			return false
		}
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()

	if hasDeferred {
		escalateStep := min(grace/3, 20*time.Millisecond)
		if escalateStep > 0 && escalateStep < grace {
			ticker := time.NewTicker(escalateStep)
			defer ticker.Stop()
			for {
				select {
				case <-cleared:
					return true
				case <-l.doneCh:
					return false
				case <-timer.C:
					l.mu.Lock()
					delete(l.pendingInterrupts, tok)
					l.mu.Unlock()
					return false
				case <-ticker.C:
					l.mu.Lock()
					pi, ok := l.pendingInterrupts[tok]
					if !ok || l.closing || l.closed {
						l.mu.Unlock()
						goto waitFinal
					}
					if l.runningScope == pi.scope || l.canInterruptUnattributedDrainLocked(pi.scope) {
						delete(l.pendingInterrupts, tok)
						l.activeInterrupts[tok] = pi.scope
						l.vm.Interrupt(pi.cause)
						l.mu.Unlock()
						goto waitFinal
					}
					l.mu.Unlock()
				}
			}
		}
	}

waitFinal:
	select {
	case <-cleared:
		return true
	case <-l.doneCh:
		return false
	case <-timer.C:
		l.mu.Lock()
		delete(l.pendingInterrupts, tok)
		l.mu.Unlock()
		return false
	}
}

// Interrupt requests interruption of currently running JS code. Safe from any goroutine.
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
// running JS, and waits up to defaultTerminateGrace for clean shutdown.
func (l *EventLoop) Terminate() {
	l.TerminateTimeout(defaultTerminateGrace)
}

// TerminateTimeout initiates loop termination (stopping new jobs, canceling all
// timers, and interrupting the VM immediately) and waits up to wait for the loop
// goroutine to exit cleanly.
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
		l.vm.Interrupt(errLoopTerminated)
	}
	l.mu.Unlock()

	l.signal()
	if wait <= 0 || l.OnLoopGoroutine() {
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
// EventLoop's dedicated goroutine.
func (l *EventLoop) OnLoopGoroutine() bool {
	if l == nil || !l.jobActive.Load() {
		return false
	}
	id := l.goroutineID.Load()
	return id != 0 && currentGoroutineID() == id
}

func (l *EventLoop) runJobSafe(job func(*moejs.Runtime)) {
	l.sharedBatch = false
	l.lastBatchScope = 0
	l.jobActive.Store(true)
	cs := l.realm.CallState()
	startDepth := l.realm.CallDepth()
	defer func() {
		panicked := false
		if rec := recover(); rec != nil {
			panicked = true
			if _, isInt := rec.(*moejs.InterruptedError); isInt {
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
		l.internalThenDepth = 0
		l.nativeThenDepth = 0
		// If a Go panic unwound out of a held call (even if caught inside job,
		// such as runtime.go's Eval panic guard), restore MoeJS's interpreter
		// call depth and drop stranded jobs so future turns never wedge.
		if panicked || (startDepth == 0 && l.realm.CallDepth() != 0) {
			l.realm.RestoreCallState(cs)
			l.realm.DropJobs(errors.New("event loop recovered panic"))
		}
		if l.onJobsEmpty != nil && l.realm.CallDepth() == 0 && !l.realm.JobsPending() {
			l.onJobsEmpty()
		}
		if len(l.asyncStack) > 0 || l.execScope != (asyncScope{}) {
			l.restoreScopeOnExit(0, asyncScope{}, 0, 0)
		}
		l.mu.Lock()
		l.inDrain = false
		l.drainOwnerScope = 0
		l.releaseAllScopedInterruptsLocked()
		if l.selfInterruptedScope != 0 {
			l.selfInterruptedScope = 0
			if len(l.activeInterrupts) == 0 && !l.closing && !l.closed {
				l.vm.ClearInterrupt()
			}
		}
		l.mu.Unlock()
		l.recoverDroppedReactions()
		l.clearSettledPins()
		if l.onJobComplete != nil && !l.IsClosing() {
			l.onJobComplete()
		}
		if l.memoryLimit > 0 && !l.IsClosing() && !l.realm.Interrupted() {
			// Paced live-heap measurement between event-loop tasks so long-lived
			// windows track retained JS objects accurately without measuring every job.
			_ = l.vm.RebaseAllocation(nil)
		}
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
			l.settledPin = nil
			l.interruptBarriers = nil
			l.pendingInterrupts = nil
			l.inDrain = false
			l.drainOwnerScope = 0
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
		// Each gets its own MoeJS drain, so an interrupt cannot drop a peer.
		if len(l.awaitJobs) != 0 {
			job := l.awaitJobs[0]
			l.awaitJobs[0] = awaitJob{}
			l.awaitJobs = l.awaitJobs[1:]
			if len(l.awaitJobs) == 0 {
				l.awaitJobs = nil
			}
			l.mu.Unlock()
			l.runJobSafe(job.fn)
			continue
		}
		if len(l.jobs) == 0 {
			l.mu.Unlock()
			// Release dead interpreter register/frame slots when the loop goes
			// idle so deleted JS strings/objects can be collected promptly.
			l.realm.ReleaseScratch()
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

func (l *EventLoop) jsSetTimeout(r *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
	return l.scheduleTimer(r, args, false)
}

func (l *EventLoop) jsSetInterval(r *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
	return l.scheduleTimer(r, args, true)
}

func (l *EventLoop) scheduleTimer(r *moejs.Realm, args []moejs.Value, interval bool) (moejs.Value, error) {
	cbVal := moejs.Arg(args, 0)
	if !isCallable(cbVal) {
		return moejs.Undefined(), throwTypeError(r, "Callback must be a function")
	}
	cb := cbVal.AsObject()

	delay, err := parseDelay(r, moejs.Arg(args, 1))
	if err != nil {
		return moejs.Undefined(), err
	}
	if interval && delay < minInterval {
		delay = minInterval
	}

	var cbArgs []moejs.Value
	if len(args) > 2 {
		cbArgs = make([]moejs.Value, len(args)-2)
		copy(cbArgs, args[2:])
	}
	origin, sharedMod := l.effectiveOriginWithModule(r)
	ownerScope := origin.id
	hosts := origin.hosts

	l.mu.Lock()
	l.nextTimerID++
	id := l.nextTimerID
	if l.closing || l.closed || l.isScopeCanceledLocked(ownerScope) || l.reloadAborted() || (origin.reload != nil && origin.reload.aborted.Load()) {
		l.mu.Unlock()
		return moejs.Int(id), nil
	}
	entry := &timerEntry{
		id:           id,
		ownerScope:   ownerScope,
		hosts:        hosts,
		sharedModule: sharedMod,
		interval:     interval,
		delay:        delay,
		fn:           cb,
		args:         cbArgs,
	}
	l.registerTimerLocked(entry)
	entry.timer = time.AfterFunc(delay, func() {
		l.fireTimer(id, entry)
	})
	l.mu.Unlock()

	return moejs.Int(id), nil
}

func (l *EventLoop) jsSetImmediate(r *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
	cbVal := moejs.Arg(args, 0)
	if !isCallable(cbVal) {
		return moejs.Undefined(), throwTypeError(r, "Callback must be a function")
	}
	cb := cbVal.AsObject()

	var cbArgs []moejs.Value
	if len(args) > 1 {
		cbArgs = make([]moejs.Value, len(args)-1)
		copy(cbArgs, args[1:])
	}
	origin, sharedMod := l.effectiveOriginWithModule(r)
	ownerScope := origin.id
	hosts := origin.hosts

	l.mu.Lock()
	l.nextTimerID++
	id := l.nextTimerID
	if l.closing || l.closed || l.isScopeCanceledLocked(ownerScope) || l.reloadAborted() || (origin.reload != nil && origin.reload.aborted.Load()) {
		l.mu.Unlock()
		return moejs.Int(id), nil
	}
	entry := &timerEntry{
		id:           id,
		ownerScope:   ownerScope,
		hosts:        hosts,
		sharedModule: sharedMod,
		fn:           cb,
		args:         cbArgs,
	}
	l.registerTimerLocked(entry)
	l.jobs = append(l.jobs, func(*moejs.Runtime) {
		l.executeTimerEntry(id, entry)
	})
	l.mu.Unlock()
	l.signal()

	return moejs.Int(id), nil
}

// Keep the registering callback's host limits even after its foreground
// scope leaves. Promise resolution can run JS outside the reaction itself.
func (l *EventLoop) scheduleCallback(origin asyncScope, delay time.Duration, fn func(*moejs.Runtime)) bool {
	if fn == nil {
		return false
	}
	if delay < 0 {
		delay = 0
	}
	l.mu.Lock()
	l.nextTimerID++
	id := l.nextTimerID
	if l.closing || l.closed || l.isScopeCanceledLocked(origin.id) || l.reloadAborted() || (origin.reload != nil && origin.reload.aborted.Load()) {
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

func (l *EventLoop) jsClearTimer(r *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
	if len(args) == 0 {
		return moejs.Undefined(), nil
	}
	id, ok := parseTimerID(r, args[0])
	if !ok {
		return moejs.Undefined(), nil
	}
	l.mu.Lock()
	if entry := l.timers[id]; entry != nil && !entry.fired {
		l.cancelTimerLocked(entry)
	}
	l.mu.Unlock()
	return moejs.Undefined(), nil
}

func (l *EventLoop) fireTimer(id int64, entry *timerEntry) {
	l.mu.Lock()
	if l.closing || l.closed || entry.canceled {
		l.removeTimerLocked(id)
		l.mu.Unlock()
		return
	}
	if l.isScopeCanceledLocked(entry.ownerScope) {
		if entry.sharedModule != "" && l.adoptSharedModuleOrigin != nil {
			if nextOrigin, ok := l.adoptSharedModuleOrigin(entry.sharedModule, entry.ownerScope, l.isScopeCanceledLocked); ok {
				l.activityLocked(entry.ownerScope).timers--
				entry.ownerScope = nextOrigin.id
				entry.hosts = nextOrigin.hosts
				l.activityLocked(entry.ownerScope).timers++
			} else {
				l.removeTimerLocked(id)
				l.mu.Unlock()
				return
			}
		} else {
			l.removeTimerLocked(id)
			l.mu.Unlock()
			return
		}
	}
	l.jobs = append(l.jobs, func(*moejs.Runtime) {
		l.executeTimerEntry(id, entry)
	})
	l.mu.Unlock()
	l.signal()
}

func (l *EventLoop) executeTimerEntry(id int64, entry *timerEntry) {
	l.mu.Lock()
	if l.closing || l.closed || entry.canceled {
		l.removeTimerLocked(id)
		l.mu.Unlock()
		return
	}
	if l.isScopeCanceledLocked(entry.ownerScope) {
		if entry.sharedModule != "" && l.adoptSharedModuleOrigin != nil {
			if nextOrigin, ok := l.adoptSharedModuleOrigin(entry.sharedModule, entry.ownerScope, l.isScopeCanceledLocked); ok {
				l.activityLocked(entry.ownerScope).timers--
				entry.ownerScope = nextOrigin.id
				entry.hosts = nextOrigin.hosts
				l.activityLocked(entry.ownerScope).timers++
			} else {
				l.removeTimerLocked(id)
				l.mu.Unlock()
				return
			}
		} else {
			l.removeTimerLocked(id)
			l.mu.Unlock()
			return
		}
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

	// Even a panic while reporting an exception must not strand an interval timer.
	if entry.interval {
		defer l.rescheduleInterval(id, entry)
	}

	origin := asyncScope{id: entry.ownerScope, hosts: entry.hosts}
	prevInTimer := l.inTimer
	l.inTimer = true
	defer func() { l.inTimer = prevInTimer }()

	reportTimerErr := func(err error) {
		if err == nil || l.IsClosing() {
			return
		}
		if isMemoryLimitError(err) {
			l.ClearInterruptIfActive()
			l.vm.ResetAllocation()
			if l.onAsyncError != nil {
				l.onAsyncError(origin.id, err)
				return
			}
		}
		if !isSoftInterrupt(err) && l.onTimerError != nil {
			// Mapping an exception can invoke getters, toString or more JS. Keep
			// the timer's lifetime through that work, including for setImmediate.
			l.withAsyncScope(origin, func() { l.onTimerError(l.mapError(err)) })
		}
	}

	if entry.goFn != nil {
		// Bracket goFn (e.g. sleep settlement) with HoldJobs -> clearExecScopeForDrain
		// -> ReleaseJobs so untracked native continuations woken by settlement cannot
		// borrow the timer's registering turn authorization.
		l.realm.HoldJobs()
		l.withAsyncScope(origin, func() {
			// Re-check cancellation AFTER publishing runningScope so a racing
			// CancelScope + BeginInterruptForScope cannot miss this callback.
			if l.currentScopeCanceled() {
				return
			}
			entry.goFn(l.vm)
		})
		l.clearExecScopeForDrainOwner(origin.id)
		drainErr := l.realm.ReleaseJobs(nil)
		reportTimerErr(drainErr)
		return
	}

	if entry.fn != nil {
		var callErr error
		l.realm.HoldJobs()
		l.withAsyncScope(origin, func() {
			// Re-check cancellation AFTER publishing runningScope so a racing
			// CancelScope + BeginInterruptForScope cannot miss this callback.
			if l.currentScopeCanceled() {
				return
			}
			_, callErr = l.callWithDepthLimit(func() (moejs.Value, error) {
				return l.realm.CallObject(entry.fn, moejs.Undefined(), entry.args)
			})
		})
		l.clearExecScopeForDrainOwner(origin.id)
		callErr = l.realm.ReleaseJobs(callErr)
		reportTimerErr(callErr)
	}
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

func parseDelay(r *moejs.Realm, v moejs.Value) (time.Duration, error) {
	if v.IsUndefined() || v.IsNull() || v.IsHole() {
		return 0, nil
	}
	var f float64
	if v.IsNumber() {
		f = v.AsNumber()
	} else {
		n, err := r.ToNumber(v)
		if err != nil {
			return 0, err
		}
		f = n
	}
	if math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
		return 0, nil
	}
	if f > maxTimerDelayMs {
		f = maxTimerDelayMs
	}
	return time.Duration(int64(f)) * time.Millisecond, nil
}

func parseTimerID(r *moejs.Realm, v moejs.Value) (int64, bool) {
	if v.IsUndefined() || v.IsNull() || v.IsHole() {
		return 0, false
	}
	var f float64
	if v.IsNumber() {
		f = v.AsNumber()
	} else {
		n, err := r.ToNumber(v)
		if err != nil {
			return 0, false
		}
		f = n
	}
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
		Kind:     ErrKindRuntime,
		Message:  err.Error(),
		Filename: "<timer>",
		Cause:    err,
	}
}

func defaultMapLoopRejection(reason moejs.Value) *EvalError {
	return &EvalError{
		Kind:     ErrKindRuntime,
		Message:  safeValueString(reason),
		Filename: "<promise>",
	}
}
