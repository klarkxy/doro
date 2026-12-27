// Baseline MoeJS EventLoop for Wave 1 (#348).
// TODO(#345/#346): complete full EventLoop, async attribution, and 42/42 soft-interrupt hardening in #345/#346.
package moengine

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

var errLoopTerminated = errors.New("event loop terminated")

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
}

type timerEntry struct {
	id         int64
	ownerScope int64
	hosts      *hostLifetime
	interval   bool
	delay      time.Duration
	fn         *moejs.Object
	goFn       func(*moejs.Runtime)
	args       []moejs.Value
	timer      *time.Timer
	canceled   bool
	fired      bool
}

// Reactions and timers outlive foreground registration. Carry only the
// limits on future host calls, never the eval's foreground authority.
type asyncScope struct {
	id     int64
	hosts  *hostLifetime
	reload *evalScope // cancellation for a discarded module initialization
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
	interruptSeq      uint64
	interruptBarriers []func()         // run under mu between jobs, before isolated awaits
	activeInterrupts  map[uint64]int64 // tok -> target scope (0 = global/unscoped)

	activeScope          atomic.Int64
	goroutineID          atomic.Uint64
	jobActive            atomic.Bool
	inTimer              bool
	depthBiasApplied     bool
	execScope            asyncScope
	asyncStack           []asyncScopeFrame
	sharedBatch          bool
	awaitJobs            []func(*moejs.Runtime)
	nextSubID            uint64
	pendingSubs          map[uint64]*pendingReaction
	selfInterruptedScope int64

	wakeupCh  chan struct{}
	closingCh chan struct{}
	doneCh    chan struct{}

	onTimerError       func(err *EvalError)
	onPromiseRejection func(evt PromiseRejectionEvent)
	onJobComplete      func()
	onAsyncError       func(scopeID int64, err error)
	mapError           func(err error) *EvalError
	mapRejection       func(reason moejs.Value) *EvalError
}

// NewEventLoop creates a new EventLoop with its own moejs.Runtime (mutable intrinsics,
// pure Go interpreter), installs timer globals, registers the Promise rejection tracker,
// and starts the single loop goroutine.
func NewEventLoop(cfg EventLoopConfig) *EventLoop {
	vm := moejs.NewRuntime(moejs.Options{
		MutableIntrinsics: true,
		MemoryLimit:       cfg.MemoryLimit,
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

	l := &EventLoop{
		vm:                 vm,
		realm:              realm,
		maxCallStackSize:   maxStack,
		memoryLimit:        cfg.MemoryLimit,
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

func (l *EventLoop) collectLiveRoots(add func(moejs.Value)) {
	l.mu.Lock()
	for _, entry := range l.timers {
		if entry.fn != nil {
			add(objVal(entry.fn))
		}
		for _, arg := range entry.args {
			add(arg)
		}
	}
	l.mu.Unlock()
	for _, sub := range l.pendingSubs {
		if sub.onFulfilled != nil {
			add(objVal(sub.onFulfilled))
		}
		if sub.onRejected != nil {
			add(objVal(sub.onRejected))
		}
	}
}

// callWithDepthLimit enforces l.maxCallStackSize inside user JS execution by
// biasing MoeJS's callDepth up to MaxCallDepth - maxCallStackSize on outermost entry.
// Must be called on the loop goroutine.
func (l *EventLoop) callWithDepthLimit(fn func() (moejs.Value, error)) (moejs.Value, error) {
	if l.depthBiasApplied || l.maxCallStackSize <= 0 || l.maxCallStackSize >= moejsengine.MaxCallDepth {
		return fn()
	}
	bias := moejsengine.MaxCallDepth - l.maxCallStackSize
	avail := moejsengine.MaxCallDepth - 1 - l.realm.CallDepth()
	if avail <= 0 {
		return fn()
	}
	if bias > avail {
		bias = avail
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

// clearExecScopeForDrain drops execScope and runningScope to unattributed before
// realm.ReleaseJobs drains native microtasks so untracked native continuations
// cannot borrow the synchronous caller's turn authorization.
func (l *EventLoop) clearExecScopeForDrain() {
	prev := l.execScope.id
	l.execScope = asyncScope{}
	l.mu.Lock()
	if l.runningScope != 0 {
		l.releaseScopeInterruptsLocked(l.runningScope)
	}
	if prev != 0 {
		l.releaseScopeInterruptsLocked(prev)
	}
	l.runningScope = 0
	l.mu.Unlock()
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
// goroutine belongs to a background context. Must be called on the loop goroutine.
func (l *EventLoop) IsBackgroundExecution() bool {
	_, bg := l.CurrentConsoleContext()
	return bg
}

func (l *EventLoop) currentOwnerScope() int64 {
	return l.CurrentExecScope()
}

// SelfInterrupt requests an immediate VM interrupt on the event loop goroutine
// scoped to the currently executing scope (e.g. builtin exit()).
func (l *EventLoop) SelfInterrupt(scope int64, v any) {
	l.selfInterruptedScope = scope
	l.vm.Interrupt(v)
}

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
func (l *EventLoop) WithScopeOnLoop(scope int64, fn func()) {
	l.mu.Lock()
	hosts := l.liveScopes[scope]
	l.mu.Unlock()
	l.withAsyncScope(asyncScope{id: scope, hosts: hosts}, fn)
}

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
	realm := l.realm
	_ = defineGlobalProp(realm, "setTimeout", objVal(makeHostFunc(realm, "setTimeout", 2, l.jsSetTimeout)))
	_ = defineGlobalProp(realm, "clearTimeout", objVal(makeHostFunc(realm, "clearTimeout", 1, l.jsClearTimer)))
	_ = defineGlobalProp(realm, "setInterval", objVal(makeHostFunc(realm, "setInterval", 2, l.jsSetInterval)))
	_ = defineGlobalProp(realm, "clearInterval", objVal(makeHostFunc(realm, "clearInterval", 1, l.jsClearTimer)))
	_ = defineGlobalProp(realm, "setImmediate", objVal(makeHostFunc(realm, "setImmediate", 1, l.jsSetImmediate)))
	_ = defineGlobalProp(realm, "clearImmediate", objVal(makeHostFunc(realm, "clearImmediate", 1, l.jsClearTimer)))
}

// wrapMicrotask captures the registering asyncScope for queueMicrotask callbacks.
func (l *EventLoop) wrapMicrotask(r *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
	cbVal := moejs.Arg(args, 0)
	if !isCallable(cbVal) {
		return cbVal, nil
	}
	cb := cbVal.AsObject()
	origin := asyncScope{id: l.CurrentExecScope(), hosts: l.execScope.hosts, reload: l.execScope.reload}
	wrapped := makeHostFunc(r, "microtask", 0, func(rlm *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
		if l.IsScopeCanceled(origin.id) {
			return moejs.Undefined(), nil
		}
		var err error
		l.withAsyncScope(origin, func() {
			if l.currentScopeCanceled() {
				return
			}
			_, err = l.callWithDepthLimit(func() (moejs.Value, error) {
				return rlm.CallObject(cb, moejs.Undefined(), nil)
			})
		})
		return moejs.Undefined(), err
	})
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
func (l *EventLoop) RunSync(fn func(*moejs.Runtime)) error {
	if fn == nil {
		return nil
	}
	if l.OnLoopGoroutine() {
		return ErrLoopReentrant
	}
	done := make(chan struct{})
	if !l.RunOnLoop(func(vm *moejs.Runtime) {
		defer close(done)
		fn(vm)
	}) {
		return ErrRuntimeClosed
	}
	select {
	case <-done:
		return nil
	case <-l.doneCh:
		return ErrRuntimeClosed
	}
}

func (l *EventLoop) cancelTimerLocked(entry *timerEntry) {
	entry.canceled = true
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
// for the interrupted turn.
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

// BeginInterrupt registers an interrupt token for scope with cause.
func (l *EventLoop) BeginInterrupt(scope int64, cause error) uint64 {
	return l.BeginInterruptForScope(scope, cause)
}

// BeginInterruptForScope registers an interrupt token and calls vm.Interrupt(v) only when
// scope == 0 or the event loop is currently executing JS belonging to scope.
func (l *EventLoop) BeginInterruptForScope(scope int64, v any) uint64 {
	l.mu.Lock()
	l.interruptSeq++
	tok := l.interruptSeq
	if scope == 0 || l.runningScope == scope {
		l.activeInterrupts[tok] = scope
		l.vm.Interrupt(v)
	}
	l.mu.Unlock()
	return tok
}

// EndInterrupt schedules a barrier job on the event loop that releases tok and clears
// the VM interrupt flag once no other interrupt tokens remain active.
func (l *EventLoop) EndInterrupt(tok uint64, grace time.Duration) bool {
	if tok == 0 {
		return true
	}
	cleared := make(chan struct{})
	l.mu.Lock()
	if l.closing || l.closed {
		delete(l.activeInterrupts, tok)
		l.mu.Unlock()
		return false
	}
	l.interruptBarriers = append(l.interruptBarriers, func() {
		delete(l.activeInterrupts, tok)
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

// TerminateTimeout initiates loop termination and waits up to wait for the loop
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
	l.jobActive.Store(true)
	defer func() {
		if rec := recover(); rec != nil {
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
		if len(l.asyncStack) > 0 || l.execScope != (asyncScope{}) {
			l.restoreScopeOnExit(0, asyncScope{}, 0, 0)
		}
		l.recoverDroppedReactions()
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
			l.interruptBarriers = nil
			l.closed = true
			l.mu.Unlock()
			return
		}
		for _, acknowledge := range l.interruptBarriers {
			acknowledge()
		}
		l.interruptBarriers = nil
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

	delay := parseDelay(moejs.Arg(args, 1))
	if interval && delay < minInterval {
		delay = minInterval
	}

	var cbArgs []moejs.Value
	if len(args) > 2 {
		cbArgs = make([]moejs.Value, len(args)-2)
		copy(cbArgs, args[2:])
	}
	ownerScope := l.currentOwnerScope()

	l.mu.Lock()
	l.nextTimerID++
	id := l.nextTimerID
	if l.closing || l.closed || l.isScopeCanceledLocked(ownerScope) || l.reloadAborted() {
		l.mu.Unlock()
		return moejs.Int(id), nil
	}
	entry := &timerEntry{
		id:         id,
		ownerScope: ownerScope,
		hosts:      l.execScope.hosts,
		interval:   interval,
		delay:      delay,
		fn:         cb,
		args:       cbArgs,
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
	ownerScope := l.currentOwnerScope()

	l.mu.Lock()
	l.nextTimerID++
	id := l.nextTimerID
	if l.closing || l.closed || l.isScopeCanceledLocked(ownerScope) || l.reloadAborted() {
		l.mu.Unlock()
		return moejs.Int(id), nil
	}
	entry := &timerEntry{
		id:         id,
		ownerScope: ownerScope,
		hosts:      l.execScope.hosts,
		fn:         cb,
		args:       cbArgs,
	}
	l.registerTimerLocked(entry)
	l.mu.Unlock()

	l.RunOnLoop(func(vm *moejs.Runtime) {
		l.executeTimerEntry(id, entry)
	})
	return moejs.Int(id), nil
}

func (l *EventLoop) scheduleCallback(origin asyncScope, delay time.Duration, fn func(*moejs.Runtime)) bool {
	if fn == nil {
		return false
	}
	l.mu.Lock()
	l.nextTimerID++
	id := l.nextTimerID
	if l.closing || l.closed || l.isScopeCanceledLocked(origin.id) || l.reloadAborted() {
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
	if delay <= 0 {
		l.mu.Unlock()
		return l.RunOnLoop(func(vm *moejs.Runtime) {
			l.executeTimerEntry(id, entry)
		})
	}
	entry.timer = time.AfterFunc(delay, func() {
		l.fireTimer(id, entry)
	})
	l.mu.Unlock()
	return true
}

func (l *EventLoop) jsClearTimer(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
	if len(args) == 0 {
		return moejs.Undefined(), nil
	}
	id, ok := valueToInt64(args[0])
	if !ok || id <= 0 {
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
	l.RunOnLoop(func(vm *moejs.Runtime) {
		l.executeTimerEntry(id, entry)
	})
}

func (l *EventLoop) executeTimerEntry(id int64, entry *timerEntry) {
	l.mu.Lock()
	if l.closing || l.closed || entry.canceled || l.isScopeCanceledLocked(entry.ownerScope) {
		l.mu.Unlock()
		return
	}
	if !entry.interval {
		entry.fired = true
		l.removeTimerLocked(id)
	}
	l.mu.Unlock()

	prevInTimer := l.inTimer
	l.inTimer = true
	defer func() { l.inTimer = prevInTimer }()

	scope := asyncScope{id: entry.ownerScope, hosts: entry.hosts}
	if entry.goFn != nil {
		l.withAsyncScope(scope, func() {
			entry.goFn(l.vm)
		})
	} else if entry.fn != nil {
		var callErr error
		l.realm.HoldJobs()
		l.withAsyncScope(scope, func() {
			_, callErr = l.callWithDepthLimit(func() (moejs.Value, error) {
				return l.realm.CallObject(entry.fn, moejs.Undefined(), entry.args)
			})
		})
		l.clearExecScopeForDrain()
		callErr = l.realm.ReleaseJobs(callErr)
		if callErr != nil && !l.IsClosing() {
			if _, isInt := callErr.(*moejs.InterruptedError); !isInt && l.onTimerError != nil {
				l.onTimerError(l.mapError(callErr))
			}
		}
	}

	if entry.interval {
		l.mu.Lock()
		if !l.closing && !l.closed && !entry.canceled && !l.isScopeCanceledLocked(entry.ownerScope) {
			entry.timer = time.AfterFunc(entry.delay, func() {
				l.fireTimer(id, entry)
			})
		} else {
			l.removeTimerLocked(id)
		}
		l.mu.Unlock()
	}
}

func parseDelay(v moejs.Value) time.Duration {
	if !v.IsNumber() {
		return 0
	}
	f := v.AsNumber()
	if math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
		return 0
	}
	if f > maxTimerDelayMs {
		f = maxTimerDelayMs
	}
	return time.Duration(int64(f)) * time.Millisecond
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
