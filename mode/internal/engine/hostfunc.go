package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"github.com/MoeForge/moejs"
)

// HostFuncHandler is the Go business handler invoked by a HostFunc after all
// argument validation succeeds.
//
// For async host functions (the default), ctx is bound to the active turn and
// runtime lifecycle so timeouts and session closure cancel the handler context.
// For sync host functions (Sync: true), ctx is passed for convenience, but a
// blocking Go handler runs on the single-threaded JS event loop and CANNOT be
// preempted by execution timeouts; the host must bound duration itself.
type HostFuncHandler func(ctx context.Context, args []any) (any, error)

// HostFuncOptions configures a host-injected callable capability.
type HostFuncOptions struct {
	// Name identifies this capability in diagnostic and error messages.
	Name string

	// Description optionally provides a concise one-line usage summary read directly
	// by help(fn) and help(module).
	Description string

	// Detail is public, on-demand help for this function. It is excluded from
	// module summaries, search results and nested value inspection.
	Detail string

	// Sync opts into synchronous execution directly on the JS event loop goroutine.
	// By default (Sync == false), host functions are async: they return a JS Promise,
	// execute the Go handler in a goroutine, and settle the Promise back on the VM
	// event loop via RunOnLoop.
	//
	// WARNING: Synchronous host functions CANNOT be preempted by turn timeouts or
	// context cancellation because they block the single-threaded JS event loop.
	// The host is responsible for bounding the duration of any Sync function itself.
	Sync bool

	// MinArgs requires at least this many arguments before invoking the handler.
	MinArgs int

	// MaxArgs, when > 0, rejects calls with more than MaxArgs arguments before
	// invoking the handler. Use NoArgs to require zero arguments.
	MaxArgs int

	// NoArgs requires the function to be called with zero arguments.
	NoArgs bool

	// ValidateArgs runs after built-in argument validation (JSON types, safe integers,
	// nesting depth, payload size) and arity checks, and BEFORE the Go business handler
	// is invoked. Returning a non-nil error rejects the call without entering the handler.
	ValidateArgs func(args []any) error

	// CaptureContext optionally snapshots per-call state for an async handler
	// after validation, before starting its goroutine. It runs on the JS
	// event loop, so it must not block. Return a derived context preserving
	// the parent's cancellation. Synchronous handlers already run inline.
	CaptureContext func(context.Context) context.Context
}

// HostFunc is an explicit host-constructed callable function that may be placed
// in turn inputs or host-registered native module exports. Plain JSON values
// (maps, slices, primitives) can never construct or forge a HostFunc.
type HostFunc struct {
	name           string
	description    string
	detail         string
	sync           bool
	minArgs        int
	maxArgs        int
	noArgs         bool
	validateArgs   func(args []any) error
	captureContext func(context.Context) context.Context
	handler        HostFuncHandler
}

// NewHostFunc constructs a controlled HostFunc using the given options and handler.
// Unless opts.Sync is explicitly true, the function executes asynchronously and returns a Promise.
func NewHostFunc(opts HostFuncOptions, handler HostFuncHandler) *HostFunc {
	return &HostFunc{
		name:           opts.Name,
		description:    opts.Description,
		detail:         opts.Detail,
		sync:           opts.Sync,
		minArgs:        opts.MinArgs,
		maxArgs:        opts.MaxArgs,
		noArgs:         opts.NoArgs,
		validateArgs:   opts.ValidateArgs,
		captureContext: opts.CaptureContext,
		handler:        handler,
	}
}

// NewFunc constructs a default asynchronous HostFunc (returns a JS Promise and
// executes handler in a goroutine, settling back onto the VM event loop).
func NewFunc(name string, handler HostFuncHandler) *HostFunc {
	return NewHostFunc(HostFuncOptions{Name: name}, handler)
}

// NewSyncFunc constructs an explicitly synchronous HostFunc.
//
// WARNING: Synchronous host functions execute directly on the JS event loop and
// cannot be preempted by turn timeouts or cancellation; the host must bound duration itself.
func NewSyncFunc(name string, handler HostFuncHandler) *HostFunc {
	return NewHostFunc(HostFuncOptions{Name: name, Sync: true}, handler)
}

// Name returns the configured diagnostic name of the host function.
func (h *HostFunc) Name() string {
	if h == nil {
		return ""
	}
	return h.name
}

// Description returns the optional one-line usage description surfaced by help().
func (h *HostFunc) Description() string {
	if h == nil {
		return ""
	}
	return h.description
}

// IsSync reports whether this host function explicitly opted into synchronous execution.
func (h *HostFunc) IsSync() bool {
	if h == nil {
		return false
	}
	return h.sync
}

func (h *HostFunc) displayName(fallback string) string {
	if h != nil && h.name != "" {
		return h.name
	}
	if fallback != "" {
		return fallback
	}
	return "<host-func>"
}

func (h *HostFunc) validateArityAndCustom(args []any) (err error) {
	if h.noArgs && len(args) != 0 {
		return &InputError{
			Category: ErrInvalidArgument,
			Message:  fmt.Sprintf("expected 0 arguments, got %d", len(args)),
		}
	}
	if h.minArgs > 0 && len(args) < h.minArgs {
		return &InputError{
			Category: ErrInvalidArgument,
			Message:  fmt.Sprintf("expected at least %d argument(s), got %d", h.minArgs, len(args)),
		}
	}
	if h.maxArgs > 0 && len(args) > h.maxArgs {
		return &InputError{
			Category: ErrInvalidArgument,
			Message:  fmt.Sprintf("expected at most %d argument(s), got %d", h.maxArgs, len(args)),
		}
	}
	if h.validateArgs != nil {
		defer func() {
			if rec := recover(); rec != nil {
				err = &InputError{
					Category: ErrInvalidArgument,
					Message:  fmt.Sprintf("argument validator panicked: %v", rec),
				}
			}
		}()
		if vErr := safeHostError(h.validateArgs(args)); vErr != nil {
			return &InputError{
				Category: ErrInvalidArgument,
				Cause:    vErr,
				Message:  argumentMessage(vErr),
			}
		}
	}
	return nil
}

func (r *Runtime) registerScope(s *evalScope) {
	r.scopeMu.Lock()
	r.scopes[s.scopeID] = s
	r.scopeMu.Unlock()
}

func (r *Runtime) unregisterScope(seq int64) {
	r.scopeMu.Lock()
	delete(r.scopes, seq)
	r.scopeMu.Unlock()
}

func (r *Runtime) getScope(seq int64) *evalScope {
	if seq <= 0 {
		return nil
	}
	r.scopeMu.RLock()
	s := r.scopes[seq]
	r.scopeMu.RUnlock()
	return s
}

type syncHostCallKey struct{}
type bgHostCallKey struct{}

type syncHostCallToken struct {
	active atomic.Bool
}

func (t *syncHostCallToken) isActive() bool {
	return t != nil && t.active.Load()
}

func (t *syncHostCallToken) invalidate() {
	if t != nil {
		t.active.Store(false)
	}
}

func syncHostCallTokenFromContext(ctx context.Context) *syncHostCallToken {
	if ctx == nil {
		return nil
	}
	tok, _ := ctx.Value(syncHostCallKey{}).(*syncHostCallToken)
	if !tok.isActive() {
		return nil
	}
	return tok
}

// IsSyncHostCall reports whether ctx originated from a synchronous HostFunc
// handler on the JS event loop goroutine. Origin identity remains true even
// after the handler returns so a saved sync ctx cannot bypass re-entrancy
// guards in BorrowFloor/Submit; RequestExit separately requires an active token.
func IsSyncHostCall(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	tok, _ := ctx.Value(syncHostCallKey{}).(*syncHostCallToken)
	return tok != nil
}

// IsBackgroundHostCall reports whether ctx originated from a HostFunc invoked inside
// a background execution context (e.g. a finished turn's timer or background continuation).
func IsBackgroundHostCall(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(bgHostCallKey{}).(bool)
	return v
}

type exitRequestError struct {
	code  int
	token *syncHostCallToken
}

func (e *exitRequestError) Error() string {
	return fmt.Sprintf("exit(%d)", e.code)
}

// findExitRequestError iteratively walks standard Unwrap error trees without
// invoking custom As(any) bool methods (preventing nil-pointer dereference or
// control-flow spoofing) and without imposing an arbitrary wrap-depth cutoff.
// If any concrete non-nil *exitRequestError matches wantTok, it is preferred
// over stale *exitRequestError branches from earlier invocations.
// errorVisitKey returns a deduplication key for error values whose complete
// identity is captured without false collisions. Functions (closures share code
// pointers) and non-comparable structs/arrays are left untracked so distinct
// wrappers are never collapsed.
func errorVisitKey(err error) (any, bool) {
	v := reflect.ValueOf(err)
	if !v.IsValid() {
		return nil, false
	}
	if v.Comparable() && err == err {
		return err, true
	}
	switch v.Kind() {
	case reflect.Slice:
		type sliceKey struct {
			typ reflect.Type
			ptr uintptr
			len int
			cap int
		}
		return sliceKey{typ: v.Type(), ptr: v.Pointer(), len: v.Len(), cap: v.Cap()}, true
	case reflect.Map:
		type refKey struct {
			typ reflect.Type
			ptr uintptr
		}
		return refKey{typ: v.Type(), ptr: v.Pointer()}, true
	default:
		return nil, false
	}
}

func findExitRequestError(root error, wantTok *syncHostCallToken) *exitRequestError {
	if root == nil {
		return nil
	}
	stack := []error{root}
	var seen map[any]struct{}
	var stale *exitRequestError
	for len(stack) > 0 {
		err := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if err == nil {
			continue
		}
		if visitKey, tracked := errorVisitKey(err); tracked {
			if seen == nil {
				seen = make(map[any]struct{})
			}
			if _, dup := seen[visitKey]; dup {
				continue
			}
			seen[visitKey] = struct{}{}
		}
		switch e := err.(type) {
		case *exitRequestError:
			if e == nil {
				continue
			}
			if wantTok != nil && e.token == wantTok {
				return e
			}
			if stale == nil {
				stale = e
			}
		case interface{ Unwrap() []error }:
			children := e.Unwrap()
			for i := len(children) - 1; i >= 0; i-- {
				if children[i] != nil {
					stack = append(stack, children[i])
				}
			}
		case interface{ Unwrap() error }:
			if next := e.Unwrap(); next != nil {
				stack = append(stack, next)
			}
		}
	}
	return stale
}

// RequestExit signals a clean turn exit with status code from a synchronous
// HostFunc (Sync: true), reusing the exact same immediate-stop and OnExit
// lifecycle as the window builtin exit(code).
//
// Return the error directly from the synchronous HostFunc handler:
//
//	return nil, engine.RequestExit(ctx, code)
//
// Calling RequestExit outside an active synchronous HostFunc returns ErrInvalidInput;
// a code outside the 32-bit signed integer range returns ErrInvalidArgument.
func RequestExit(ctx context.Context, code int) error {
	tok := syncHostCallTokenFromContext(ctx)
	if tok == nil {
		return fmt.Errorf("%w: RequestExit can only be called from a synchronous HostFunc on the event loop", ErrInvalidInput)
	}
	if code < math.MinInt32 || code > math.MaxInt32 {
		return fmt.Errorf("%w: exit(code) expects a 32-bit integer exit code", ErrInvalidArgument)
	}
	return &exitRequestError{code: code, token: tok}
}

// syncCanceledScopes synchronously registers cancellation for any live
// foreground evalScope whose context has already been canceled or expired
// (for example when an OnConsole observer — including a background one — calls
// InterruptTop()/InterruptAll() under GOMAXPROCS=1 before the scope's watcher
// goroutine is scheduled). It never injects a foreground interrupt into an
// unrelated running background task.
func (r *Runtime) syncCanceledScopes() {
	r.scopeMu.RLock()
	var canceled []*evalScope
	for _, sc := range r.scopes {
		if sc != nil && !sc.outcomeSent.Load() && !sc.aborted.Load() {
			if contextLimitError(sc.ctx) != nil {
				canceled = append(canceled, sc)
			}
		}
	}
	r.scopeMu.RUnlock()
	for _, sc := range canceled {
		sc.canSettleHostCall()
	}
}

func (r *Runtime) syncScopeCanceled(scopeID int64) bool {
	if scopeID <= 0 {
		return false
	}
	if sc := r.getScope(scopeID); sc != nil {
		return !sc.canSettleHostCall()
	}
	return false
}

// checkConsoleAbort synchronously checks after an OnConsole observer returns
// whether the runtime is closing or any live foreground scope's context was
// canceled/expired (e.g. by OnConsole calling InterruptTop() under GOMAXPROCS=1
// before the watcher goroutine runs), registering scope cancellation and
// triggering an immediate uncatchable interrupt if the current foreground scope
// was canceled.
func (r *Runtime) checkConsoleAbort(rm *moejs.Realm) error {
	r.syncCanceledScopes()
	if err := rm.CheckInterrupt(); err != nil {
		return err
	}
	if r.loop.IsClosing() {
		return &moejs.InterruptedError{Value: ErrRuntimeClosed}
	}
	if !r.loop.IsBackgroundExecution() {
		seq := r.loop.CurrentExecScope()
		if scope := r.getScope(seq); scope != nil && !scope.canSettleHostCall() {
			if err := rm.CheckInterrupt(); err != nil {
				return err
			}
			cause := contextLimitError(scope.ctx)
			if cause == nil {
				cause = context.Canceled
			}
			r.loop.SelfInterrupt(seq, cause)
			return &moejs.InterruptedError{Value: cause}
		}
	}
	return nil
}

// Check on the loop, immediately before settlement. The host deadline timer
// may fire before the eval watcher gets scheduled. In that case an active
// turn must be interrupted, not resumed via a catchable rejection. After a
// normal response, a saved Promise still receives the call's result or error.
func (s *evalScope) canSettleHostCall() bool {
	if s == nil {
		return true
	}
	if !s.outcomeSent.Load() {
		if cause := contextLimitError(s.ctx); cause != nil {
			if s.beginInterrupt != nil {
				s.beginInterrupt(cause)
			} else {
				s.aborted.Store(true)
			}
		}
	}
	return !s.aborted.Load()
}

// A context's deadline can pass before its cancellation is delivered.
func contextLimitError(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, timed := ctx.Deadline(); timed && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

// A validator or context decorator can outlive the registering turn's
// limits. Check the saved limits directly as well as the call context:
// the frame's AfterFunc and deadline timer may still be waiting to run.
func (h *hostLifetime) dispatchError(ctx context.Context) error {
	if err := contextLimitError(ctx); err != nil {
		return err
	}
	if h != nil {
		if h.stopped.Load() {
			return context.Canceled
		}
		if h.frameCtx != nil {
			if err := contextLimitError(h.frameCtx); err != nil {
				return err
			}
		}
		if h.timed && !time.Now().Before(h.deadline) {
			return context.DeadlineExceeded
		}
	}
	return nil
}

// checkHostAuthorization enforces current execution-scope attribution before
// entering any Go handler:
//   - Unattributed execution (origin.id == 0 && origin.hosts == nil, e.g.
//     untracked native await inside dynamic eval) is always rejected.
//   - Canceled, stopped, expired, or frame-ended execution scopes are rejected.
//   - When execution already carries an explicit origin (e.g. a later turn
//     actively calling a saved closure from an earlier turn), that active
//     origin governs rather than boundScope.
func (r *Runtime) checkHostAuthorization(origin asyncScope, boundScope *evalScope, callCtx context.Context) error {
	if origin.id == 0 && origin.hosts == nil {
		return context.Canceled
	}
	if r.loop.IsScopeCanceled(origin.id) {
		return context.Canceled
	}
	if err := origin.hosts.dispatchError(callCtx); err != nil {
		return err
	}
	if boundScope != nil && boundScope.scopeID == origin.id {
		if boundScope.aborted.Load() || r.loop.IsScopeCanceled(boundScope.scopeID) {
			return context.Canceled
		}
		if boundScope.hosts != nil {
			if err := boundScope.hosts.dispatchError(r.baseCtx); err != nil {
				return err
			}
		}
	}
	return nil
}

// resolveHostOrigin returns the effective asyncScope for a HostFunc call and,
// when recovered from an active in-flight ESM module evaluation frame on the
// live JS call stack, that module's canonical name.
// Unattributed continuations (origin.id == 0 && origin.hosts == nil) stay
// unattributed for module/native HostFuncs and for completed/canceled turn
// inputs. Only an active in-flight ESM module top-level frame (verified on the
// live JS call stack) or a still-live, non-aborted creating turn's own inputs.*
// function may recover its scope when execScope is unattributed.
func (r *Runtime) resolveHostOrigin(vm *moejs.Runtime, origin asyncScope, boundScope *evalScope) (asyncScope, string) {
	if origin.id != 0 || origin.hosts != nil {
		return origin, ""
	}
	if r.esmLoader != nil && vm != nil {
		if modOrigin, modName, ok := r.esmLoader.activeModuleEvalOrigin(vm.Realm()); ok {
			return modOrigin, modName
		}
	}
	if boundScope != nil && !boundScope.outcomeSent.Load() &&
		!boundScope.aborted.Load() &&
		(boundScope.hosts == nil || !boundScope.hosts.stopped.Load()) &&
		!r.loop.IsScopeCanceled(boundScope.scopeID) &&
		r.getScope(boundScope.scopeID) == boundScope {
		return asyncScope{id: boundScope.scopeID, hosts: boundScope.hosts}, ""
	}
	return origin, ""
}

// syncHostContext is a lightweight context.Context for synchronous HostFunc
// calls that avoids per-call context.WithCancel, context.AfterFunc, and
// evalScope.registerHostCancel map/mutex overhead unless the handler actually
// observes Done(). All cancellation, deadline, sync-token, and background-flag
// semantics match deriveCallContext exactly.
type syncHostContext struct {
	parent     context.Context
	baseCtx    context.Context
	hosts      *hostLifetime
	ownerScope *evalScope
	boundScope *evalScope // non-nil only when boundScope.scopeID == origin.id
	deadline   time.Time
	timed      bool
	bg         bool
	tok        syncHostCallToken

	state     atomic.Int32 // 0=open, 1=closed(fast), 2=materialized
	closedErr error        // written once by finish() before 0->1 CAS
	mu        sync.Mutex
	derived   context.Context
	cancel    context.CancelFunc
	doneCh    <-chan struct{}
	stops     [3]func() bool
	unregs    [2]func()
}

func (c *syncHostContext) Deadline() (time.Time, bool) {
	pd, hasPD := c.parent.Deadline()
	if !c.timed {
		return pd, hasPD
	}
	if !hasPD || c.deadline.Before(pd) {
		return c.deadline, true
	}
	return pd, true
}

func (c *syncHostContext) Value(key any) any {
	switch key.(type) {
	case syncHostCallKey:
		return &c.tok
	case bgHostCallKey:
		if c.bg {
			return true
		}
	}
	return c.parent.Value(key)
}

func (c *syncHostContext) liveErr() error {
	if err := c.parent.Err(); err != nil {
		return err
	}
	if c.baseCtx != nil && c.baseCtx != c.parent {
		if err := c.baseCtx.Err(); err != nil {
			return err
		}
	}
	if c.ownerScope != nil && c.ownerScope.aborted.Load() {
		return context.Canceled
	}
	if c.hosts != nil {
		if c.hosts.stopped.Load() {
			return context.Canceled
		}
		if c.hosts.frameCtx != nil {
			if err := c.hosts.frameCtx.Err(); err != nil {
				return err
			}
		}
	}
	if c.boundScope != nil && c.boundScope.hosts != nil && c.boundScope.hosts != c.hosts {
		if c.boundScope.aborted.Load() || c.boundScope.hosts.stopped.Load() {
			return context.Canceled
		}
		if c.boundScope.hosts.frameCtx != nil {
			if err := c.boundScope.hosts.frameCtx.Err(); err != nil {
				return err
			}
		}
	}
	if c.timed && !time.Now().Before(c.deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

func (c *syncHostContext) Err() error {
	switch c.state.Load() {
	case 1:
		return c.closedErr
	case 2:
		c.mu.Lock()
		err := c.derived.Err()
		c.mu.Unlock()
		return err
	}
	return c.liveErr()
}

func (c *syncHostContext) Done() <-chan struct{} {
	if c.state.Load() == 1 {
		return closedChan
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch c.state.Load() {
	case 1:
		return closedChan
	case 2:
		return c.doneCh
	}
	if !c.state.CompareAndSwap(0, 2) {
		return closedChan
	}
	var derived context.Context
	var cancel context.CancelFunc
	if c.timed {
		derived, cancel = context.WithDeadline(c.parent, c.deadline)
	} else {
		derived, cancel = context.WithCancel(c.parent)
	}
	if c.baseCtx != nil && c.parent != c.baseCtx {
		c.stops[0] = context.AfterFunc(c.baseCtx, cancel)
	}
	c.unregs[0] = c.ownerScope.registerHostCancel(cancel)
	if c.boundScope != nil && c.boundScope != c.ownerScope && !c.boundScope.outcomeSent.Load() {
		c.unregs[1] = c.boundScope.registerHostCancel(cancel)
	}
	if c.hosts != nil {
		if c.hosts.frameCtx != nil {
			c.stops[1] = context.AfterFunc(c.hosts.frameCtx, cancel)
		}
		if c.hosts.stopped.Load() || (c.hosts.frameCtx != nil && c.hosts.frameCtx.Err() != nil) {
			cancel()
		}
	}
	if c.boundScope != nil && c.boundScope.hosts != nil && c.boundScope.hosts != c.hosts {
		if c.boundScope.hosts.frameCtx != nil {
			c.stops[2] = context.AfterFunc(c.boundScope.hosts.frameCtx, cancel)
		}
		if c.boundScope.aborted.Load() || c.boundScope.hosts.stopped.Load() ||
			(c.boundScope.hosts.frameCtx != nil && c.boundScope.hosts.frameCtx.Err() != nil) {
			cancel()
		}
	}
	c.derived = derived
	c.cancel = cancel
	c.doneCh = derived.Done()
	return c.doneCh
}

func (c *syncHostContext) finish() {
	c.tok.invalidate()
	if c.state.Load() == 0 {
		err := c.liveErr()
		if err == nil {
			err = context.Canceled
		}
		c.closedErr = err
		if c.state.CompareAndSwap(0, 1) {
			return
		}
	}
	c.mu.Lock()
	for i, u := range c.unregs {
		if u != nil {
			u()
			c.unregs[i] = nil
		}
	}
	for i, s := range c.stops {
		if s != nil {
			s()
			c.stops[i] = nil
		}
	}
	if c.cancel != nil {
		c.cancel()
	}
	c.mu.Unlock()
}

func (r *Runtime) deriveSyncCallContext(boundScope *evalScope, origin asyncScope, fromModuleEval bool) (*syncHostContext, *evalScope) {
	hosts := origin.hosts
	parent := r.baseCtx
	if parent == nil {
		parent = context.Background()
	}
	var ownerScope *evalScope
	if scope := r.getScope(origin.id); scope != nil && !scope.outcomeSent.Load() {
		if !r.loop.IsBackgroundExecution() || fromModuleEval || (r.loop.execScope.id == 0 && scope == boundScope) {
			ownerScope = scope
			if scope.hostCtx != nil {
				parent = scope.hostCtx
			}
		}
	}
	var deadline time.Time
	timed := false
	if hosts != nil && hosts.timed {
		deadline, timed = hosts.deadline, true
	}
	var matchingBound *evalScope
	if boundScope != nil && boundScope.scopeID == origin.id {
		matchingBound = boundScope
		if boundScope.hosts != nil && boundScope.hosts.timed {
			if !timed || boundScope.hosts.deadline.Before(deadline) {
				deadline, timed = boundScope.hosts.deadline, true
			}
		}
	}
	sc := &syncHostContext{
		parent:     parent,
		baseCtx:    r.baseCtx,
		hosts:      hosts,
		ownerScope: ownerScope,
		boundScope: matchingBound,
		deadline:   deadline,
		timed:      timed,
		bg:         ownerScope == nil,
	}
	sc.tok.active.Store(true)
	return sc, ownerScope
}

func (r *Runtime) deriveCallContext(candidate *evalScope, boundScope *evalScope, origin asyncScope, fromModuleEval bool) (context.Context, *evalScope, func()) {
	// The registering turn supplies the limits even after it unregisters.
	// Only a still-active foreground turn can supply a floor token.
	hosts := origin.hosts
	parent := r.baseCtx
	if parent == nil {
		parent = context.Background()
	}
	var ownerScope *evalScope
	if scope := r.getScope(origin.id); scope != nil && !scope.outcomeSent.Load() {
		if !r.loop.IsBackgroundExecution() || fromModuleEval || (r.loop.execScope.id == 0 && scope == boundScope) {
			ownerScope = scope
			if scope.hostCtx != nil {
				parent = scope.hostCtx
			}
		}
	}
	// Enforce the active execution scope's deadline; only merge boundScope's
	// deadline when boundScope is the same scope (never constrain a later turn
	// actively invoking a saved closure with an earlier turn's deadline).
	var deadline time.Time
	timed := false
	if hosts != nil && hosts.timed {
		deadline, timed = hosts.deadline, true
	}
	if boundScope != nil && boundScope.scopeID == origin.id && boundScope.hosts != nil && boundScope.hosts.timed {
		if !timed || boundScope.hosts.deadline.Before(deadline) {
			deadline, timed = boundScope.hosts.deadline, true
		}
	}
	var (
		callCtx context.Context
		cancel  context.CancelFunc
	)
	if timed {
		callCtx, cancel = context.WithDeadline(parent, deadline)
	} else {
		callCtx, cancel = context.WithCancel(parent)
	}
	if ownerScope == nil {
		callCtx = context.WithValue(callCtx, bgHostCallKey{}, true)
	}
	var stopAfter, stopFrame, stopBoundFrame func() bool
	if r.baseCtx != nil && parent != r.baseCtx {
		stopAfter = context.AfterFunc(r.baseCtx, cancel)
	}
	unregHost := ownerScope.registerHostCancel(cancel)
	var unregBound func()
	if boundScope != nil && boundScope.scopeID == origin.id && boundScope != ownerScope && !boundScope.outcomeSent.Load() {
		unregBound = boundScope.registerHostCancel(cancel)
	}
	unregCandidate := candidate.registerHostCancel(cancel)
	if hosts != nil {
		if hosts.frameCtx != nil {
			stopFrame = context.AfterFunc(hosts.frameCtx, cancel)
		}
		// AfterFunc runs asynchronously even if the frame already ended.
		// Reject before dispatching any work in that case.
		if hosts.stopped.Load() || (hosts.frameCtx != nil && hosts.frameCtx.Err() != nil) {
			cancel()
		}
	}
	if boundScope != nil && boundScope.scopeID == origin.id && boundScope.hosts != nil && boundScope.hosts != hosts {
		if boundScope.hosts.frameCtx != nil {
			stopBoundFrame = context.AfterFunc(boundScope.hosts.frameCtx, cancel)
		}
		if boundScope.aborted.Load() || boundScope.hosts.stopped.Load() ||
			(boundScope.hosts.frameCtx != nil && boundScope.hosts.frameCtx.Err() != nil) {
			cancel()
		}
	}
	cleanup := func() {
		if unregHost != nil {
			unregHost()
		}
		if unregBound != nil {
			unregBound()
		}
		if unregCandidate != nil {
			unregCandidate()
		}
		if stopAfter != nil {
			stopAfter()
		}
		if stopFrame != nil {
			stopFrame()
		}
		if stopBoundFrame != nil {
			stopBoundFrame()
		}
		cancel()
	}
	return callCtx, ownerScope, cleanup
}

// reloadCallTracker is optionally implemented by *reloadAttempt (see #350 reload.go)
// so HostFunc records pending async calls started during a module reload attempt
// while keeping hostfunc.go build-compatible with the Wave 1 baseline reloadAttempt.
type reloadCallTracker interface {
	trackPendingCall(scopeID int64)
}

// A native host can expose an object from a private module as a global
// even when attaching to an existing VM. Only trust the original export.
type globalExportProvider interface {
	HelpGlobalExport() (module, name string)
}

// BindNativeExports validates and materializes a host-registered native module's
// exports onto vm using the exact same validation, snapshot, and HostFunc binding
// pipeline as turn inputs. The CommonJS loader owns the exports map.
func (r *Runtime) BindNativeExports(vm *moejs.Runtime, moduleName string, exports map[string]any) (*moejs.Object, error) {
	prepared, err := prepareNativeExports(moduleName, exports, r.inputLimits)
	if err != nil {
		return nil, err
	}
	// The catalog and the JS closure must use the same function snapshot.
	for _, entry := range prepared.entries {
		if entry.val.kind == kindHostFunc {
			exports[entry.key] = entry.val.fnVal
		}
	}
	bound := r.materializeObject(vm, prepared.entries, rootValuePath(fmt.Sprintf("module %q", moduleName)), objectBinding{native: true, moduleRoot: true}, nil)
	if r.modLoader != nil && r.modLoader.reg != nil {
		if provider, ok := r.modLoader.reg.(globalExportProvider); ok {
			module, name := provider.HelpGlobalExport()
			// The freshly materialized exports are own data properties. Capture
			// identity before any JS can replace the object in the module cache.
			if module == moduleName && exports[name] != nil && (r.redact == nil || r.redact(name) == name) {
				if val, ok := bound.GetOwnDataValue(vm.Realm().KeyFromGoString(name)); ok && val.IsObject() {
					r.recordModuleDoc(val.AsObject(), moduleDoc{Name: name, Global: true})
				}
			}
		}
	}
	return bound, nil
}

func (r *Runtime) materializeInputs(vm *moejs.Runtime, prepared *preparedObject, scope *evalScope) *moejs.Object {
	if prepared == nil {
		return vm.Realm().NewObject()
	}
	return r.materializeObject(vm, prepared.entries, rootValuePath("inputs"), objectBinding{}, scope)
}

// A nested native function has help of its own, but only the exports
// object itself owns catalog members.
type objectBinding struct {
	native, moduleRoot bool
}

func (r *Runtime) materializeObject(vm *moejs.Runtime, entries []preparedEntry, path valuePath, binding objectBinding, boundScope *evalScope) *moejs.Object {
	realm := vm.Realm()
	obj := realm.NewObject()
	for _, entry := range entries {
		childPath := path.field(entry.key)
		jsVal := r.materializeValue(vm, entry.val, childPath, binding.native, boundScope)
		if binding.moduleRoot && entry.val.kind == kindHostFunc && jsVal.IsObject() {
			// Retain the original binding without re-reading JS or the registry.
			fn := weak.Make(jsVal.AsObject())
			doc := r.nativeHostDocs[fn]
			doc.exports, doc.member = obj, entry.key
			r.nativeHostDocs[fn] = doc
		}
		// DefineDataProperty installs an own data property even for keys like "__proto__",
		// preventing prototype-chain mutation.
		_ = defineDataProp(realm, obj, entry.key, jsVal, true, true, true)
	}
	return obj
}

func (r *Runtime) materializeValue(vm *moejs.Runtime, pv preparedValue, path valuePath, isNative bool, boundScope *evalScope) moejs.Value {
	realm := vm.Realm()
	switch pv.kind {
	case kindNull:
		return moejs.Null()
	case kindBool:
		return moejs.Bool(pv.bVal)
	case kindInt:
		return moejs.Int(pv.iVal)
	case kindFloat:
		return moejs.Number(pv.fVal)
	case kindString:
		return strVal(pv.sVal)
	case kindArray:
		elems := make([]moejs.Value, len(pv.arrVal))
		for i, item := range pv.arrVal {
			elems[i] = r.materializeValue(vm, item, path.index(i), isNative, boundScope)
		}
		return objVal(realm.NewArrayFromSlice(elems))
	case kindObject:
		return objVal(r.materializeObject(vm, pv.objVal, path, objectBinding{native: isNative}, boundScope))
	case kindHostFunc:
		return r.wrapHostFunc(vm, pv.fnVal, string(path), isNative, boundScope)
	default:
		return moejs.Undefined()
	}
}

func (r *Runtime) wrapHostFunc(vm *moejs.Runtime, hf *HostFunc, path string, isNative bool, boundScope *evalScope) moejs.Value {
	rlm := vm.Realm()
	name := hf.displayName(path)
	var fnObj *moejs.Object

	hostError := func(err error) *moejs.Object {
		err = safeHostError(err)
		if errors.Is(err, ErrInvalidArgument) {
			msg := r.argumentDiagnostic(hf, name, "failed", err, fnObj)
			return r.newHostFailure(vm, msg, err)
		}
		wrapped := fmt.Errorf("host function %q failed: %w", name, err)
		return r.newGoError(vm, wrapped)
	}

	fnObj = makeHostFunc(rlm, name, hf.minArgs, func(rm *moejs.Realm, _ moejs.Value, rawArgs []moejs.Value) (moejs.Value, error) {
		rejectImmediate := func(jsErr *moejs.Object) (moejs.Value, error) {
			if hf.sync {
				return moejs.Undefined(), rm.Throw(objVal(jsErr))
			}
			pVal, _, reject := vm.NewPromise()
			_ = reject(objVal(jsErr))
			return pVal, nil
		}

		if r.closed.Load() || r.loop.IsClosing() {
			return rejectImmediate(r.newGoError(vm, ErrRuntimeClosed))
		}
		if hf.handler == nil {
			return rejectImmediate(r.newGoError(vm, fmt.Errorf("%w: host function %q has nil handler", ErrInvalidInput, name)))
		}
		if !hf.sync && r.loop.reloadAborted() {
			// As with a canceled in-flight call, leave the Promise pending.
			// No handler, dispatch accounting or settlement is needed.
			return r.loop.pendingPromise(), nil
		}

		syncAbortErr := func(scope *evalScope) error {
			// MoeJS FuncNative does not re-check the realm interrupt flag when
			// a native Go function returns err == nil, so return the pending
			// *moejs.InterruptedError directly to prevent trailing JS / catch /
			// finally blocks from executing after an aborted sync HostFunc.
			if err := rm.CheckInterrupt(); err != nil {
				return err
			}
			if scope != nil && scope.aborted.Load() {
				cause := contextLimitError(scope.ctx)
				if cause == nil {
					cause = context.Canceled
				}
				return &moejs.InterruptedError{Value: cause}
			}
			return nil
		}

		// Reject clearly unauthorized or canceled calls before reading JS argument
		// getters so dead/unattributed continuations cannot enter argument probes
		// or the Go handler.
		origin, sharedMod := r.resolveHostOrigin(vm, r.loop.execScope, boundScope)
		fromModuleEval := sharedMod != ""
		if !hf.sync && origin.reload != nil && origin.reload.aborted.Load() {
			return r.loop.pendingPromise(), nil
		}
		if origin.id == 0 && origin.hosts == nil {
			return rejectImmediate(hostError(context.Canceled))
		}
		if r.loop.IsScopeCanceled(origin.id) || (origin.hosts != nil && origin.hosts.stopped.Load()) {
			if scope := r.getScope(origin.id); scope != nil && !scope.outcomeSent.Load() && (!r.loop.IsBackgroundExecution() || fromModuleEval) {
				if hf.sync {
					return moejs.Undefined(), syncAbortErr(scope)
				}
				return r.loop.pendingPromise(), nil
			}
			return rejectImmediate(hostError(context.Canceled))
		}
		if boundScope != nil && boundScope.scopeID == origin.id && (boundScope.aborted.Load() || r.loop.IsScopeCanceled(boundScope.scopeID) ||
			(boundScope.hosts != nil && boundScope.hosts.stopped.Load())) {
			return rejectImmediate(hostError(context.Canceled))
		}

		r.loop.markHostContinuation()
		hasObjArg := false
		for _, a := range rawArgs {
			if a.IsObject() {
				hasObjArg = true
				break
			}
		}
		args, valErr := extractJSArgs(vm, r.objectProto, rawArgs, r.inputLimits)
		if _, isInt := valErr.(*moejs.InterruptedError); isInt {
			return moejs.Undefined(), valErr
		}
		if hasObjArg {
			if !r.loop.IsBackgroundExecution() {
				if scope := r.getScope(r.loop.CurrentExecScope()); scope != nil && scope.exitRequested.Load() {
					intr := exitInterrupt{scopeID: scope.scopeID, code: int(scope.exitCode.Load())}
					r.loop.SelfInterrupt(scope.scopeID, intr)
					return moejs.Undefined(), &moejs.InterruptedError{Value: intr}
				}
			}
			origin, sharedMod = r.resolveHostOrigin(vm, r.loop.execScope, boundScope)
			fromModuleEval = sharedMod != ""
		}

		if hf.sync {
			syncCtx, ownerScope := r.deriveSyncCallContext(boundScope, origin, fromModuleEval)
			if !ownerScope.canSettleHostCall() {
				syncCtx.finish()
				return moejs.Undefined(), syncAbortErr(ownerScope)
			}
			if err := r.checkHostAuthorization(origin, boundScope, syncCtx); err != nil {
				syncCtx.finish()
				return moejs.Undefined(), rm.Throw(objVal(hostError(err)))
			}
			if valErr == nil {
				valErr = hf.validateArityAndCustom(args)
				if hf.validateArgs != nil {
					if !ownerScope.canSettleHostCall() {
						syncCtx.finish()
						return moejs.Undefined(), syncAbortErr(ownerScope)
					}
					if err := r.checkHostAuthorization(origin, boundScope, syncCtx); err != nil {
						syncCtx.finish()
						return moejs.Undefined(), rm.Throw(objVal(hostError(err)))
					}
				}
			}
			if valErr != nil {
				syncCtx.finish()
				return moejs.Undefined(), rm.Throw(objVal(newTypeError(rm, "%s", r.argumentDiagnostic(hf, name, "invalid argument", valErr, fnObj))))
			}

			res, err := invokeHostHandler(syncCtx, hf, args)
			syncCtx.finish()
			if !ownerScope.canSettleHostCall() {
				return moejs.Undefined(), syncAbortErr(ownerScope)
			}
			if err != nil {
				safeErr := safeHostError(err)
				if exitReq := findExitRequestError(safeErr, &syncCtx.tok); exitReq != nil {
					if !ownerScope.canSettleHostCall() {
						return moejs.Undefined(), syncAbortErr(ownerScope)
					}
					if exitReq.token == &syncCtx.tok {
						if ownerScope != nil && !ownerScope.outcomeSent.Load() {
							return r.triggerExitOnLoopForScope(ownerScope, exitReq.code)
						}
						return r.triggerExitOnLoop(exitReq.code)
					}
					safeErr = fmt.Errorf("%w: RequestExit error does not belong to the active synchronous HostFunc invocation", ErrInvalidInput)
				}
				return moejs.Undefined(), rm.Throw(objVal(hostError(safeErr)))
			}
			retNode, warning, retErr := prepareHostResult(res, r.inputLimits, name)
			if retErr != nil {
				return moejs.Undefined(), rm.Throw(objVal(hostError(retErr)))
			}
			v, err := r.deliverHostResult(vm, ownerScope, retNode, warning)
			if err != nil {
				return moejs.Undefined(), rm.Throw(objVal(hostError(err)))
			}
			return v, nil
		}

		var candidate *evalScope
		var activeReload *reloadAttempt
		if r.modLoader != nil && r.modLoader.reload != nil {
			activeReload = r.modLoader.reload
			candidate = activeReload.owner
		}
		if origin.reload != nil && origin.reload.aborted.Load() {
			return r.loop.pendingPromise(), nil
		}
		callCtx, ownerScope, cleanup := r.deriveCallContext(candidate, boundScope, origin, fromModuleEval)
		rejectCall := func(jsErr *moejs.Object) (moejs.Value, error) {
			cleanup()
			return rejectImmediate(jsErr)
		}

		stopDispatch := func() (moejs.Value, error, bool) {
			if !ownerScope.canSettleHostCall() {
				cleanup()
				return r.loop.pendingPromise(), nil, true
			}
			if err := r.checkHostAuthorization(origin, boundScope, callCtx); err != nil {
				v, throwErr := rejectCall(hostError(err))
				return v, throwErr, true
			}
			return moejs.Undefined(), nil, false
		}
		if v, err, stopped := stopDispatch(); stopped {
			return v, err
		}
		if valErr == nil {
			valErr = hf.validateArityAndCustom(args)
			if v, err, stopped := stopDispatch(); stopped {
				return v, err
			}
		}
		if valErr != nil {
			return rejectCall(newTypeError(rm, "%s", r.argumentDiagnostic(hf, name, "invalid argument", valErr, fnObj)))
		}

		// Default async path: create Promise on the event loop, run business handler
		// in a goroutine, validate return value off-loop, and settle in the captured scope
		// (skipping settlement if the owning turn was soft-interrupted or closed).
		if hf.captureContext != nil {
			captured, err := decorateHostContext(callCtx, hf.captureContext)
			if err == nil {
				callCtx = captured
			}
			if v, stopErr, stopped := stopDispatch(); stopped {
				return v, stopErr
			}
			if err != nil {
				return rejectCall(hostError(err))
			}
		}
		p := r.newHostPromise(vm)
		if !r.loop.beginHostCall(origin.id) {
			cleanup()
			return objVal(p.promise), nil
		}
		trackedReload := false
		if candidate != nil && activeReload != nil {
			if tracker, ok := any(activeReload).(reloadCallTracker); ok {
				tracker.trackPendingCall(origin.id)
				trackedReload = true
			}
		}

		// Atomic claim between async handler dispatch and scope/reload
		// cancellation so once cancellation claims a pending call, the
		// goroutine never enters invokeHostHandler.
		const (
			dispatchPending  int32 = 0
			dispatchEntered  int32 = 1
			dispatchCanceled int32 = 2
		)
		var dispatchState atomic.Int32
		claimCancel := func() { dispatchState.CompareAndSwap(dispatchPending, dispatchCanceled) }
		unregOwnerClaim := ownerScope.registerHostCancel(claimCancel)
		var unregBoundClaim func()
		if boundScope != nil && boundScope.scopeID == origin.id && boundScope != ownerScope && !boundScope.outcomeSent.Load() {
			unregBoundClaim = boundScope.registerHostCancel(claimCancel)
		}
		unregCandidateClaim := candidate.registerHostCancel(claimCancel)
		var finished atomic.Bool
		finishAbortedOnce := func() {
			if finished.CompareAndSwap(false, true) {
				r.loop.finishHostCall(origin.id, false)
			}
		}

		go func() {
			defer func() {
				if unregOwnerClaim != nil {
					unregOwnerClaim()
				}
				if unregBoundClaim != nil {
					unregBoundClaim()
				}
				if unregCandidateClaim != nil {
					unregCandidateClaim()
				}
				cleanup()
			}()
			if candidate != nil && candidate.aborted.Load() {
				if !trackedReload {
					finishAbortedOnce()
				}
				return
			}

			var res any
			err := r.checkHostAuthorization(origin, boundScope, callCtx)
			if err == nil {
				if !dispatchState.CompareAndSwap(dispatchPending, dispatchEntered) {
					err = context.Canceled
				} else if reErr := r.checkHostAuthorization(origin, boundScope, callCtx); reErr != nil {
					err = reErr
				} else if (ownerScope != nil && ownerScope.aborted.Load()) ||
					(candidate != nil && candidate.aborted.Load()) ||
					r.closed.Load() || r.loop.IsClosing() {
					err = context.Canceled
				} else {
					res, err = invokeHostHandler(callCtx, hf, args)
				}
			}
			// If the initiating subscriber of a shared TLA module was canceled
			// while another live subscriber is still awaiting the same module
			// graph, deliver this call's outcome (or cancellation error) under
			// the surviving peer so the shared module evaluation settles instead
			// of hanging forever (never replaying the host handler).
			adoptPeerOrigin := func() (asyncScope, bool) {
				if sharedMod == "" || r.esmLoader == nil || (candidate != nil && candidate.aborted.Load()) {
					return asyncScope{}, false
				}
				return r.esmLoader.adoptSharedModuleOrigin(sharedMod, origin.id, r.loop.IsScopeCanceled)
			}

			ownerAborted := ownerScope != nil && ownerScope.aborted.Load()
			var peerOrigin asyncScope
			hasPeer := false
			if ownerAborted {
				peerOrigin, hasPeer = adoptPeerOrigin()
				if !hasPeer {
					finishAbortedOnce()
					return
				}
			}
			var retNode preparedValue
			var warning *SourceWarning
			if err == nil {
				retNode, warning, err = prepareHostResult(res, r.inputLimits, name)
			}
			if (candidate != nil && candidate.aborted.Load()) || (!hasPeer && ownerScope != nil && ownerScope.aborted.Load()) {
				if candidate == nil || !candidate.aborted.Load() {
					peerOrigin, hasPeer = adoptPeerOrigin()
				}
				if !hasPeer {
					if candidate == nil || !candidate.aborted.Load() || !trackedReload {
						finishAbortedOnce()
					}
					return
				}
			}
			scheduled := r.loop.RunOnLoop(func(vm *moejs.Runtime) {
				if r.closed.Load() || r.loop.IsClosing() || (candidate != nil && candidate.aborted.Load()) {
					if !trackedReload || candidate == nil || !candidate.aborted.Load() {
						finishAbortedOnce()
					}
					return
				}
				settleInScope := func(settleOrigin asyncScope, settleOwner *evalScope, adoptedPeer bool) bool {
					settled := false
					// Publish runningScope before the cancellation check so interrupts
					// also reach JS getters run during Promise resolution.
					r.loop.withAsyncScope(settleOrigin, func() {
						if r.closed.Load() || r.loop.IsClosing() ||
							(candidate != nil && candidate.aborted.Load()) ||
							!settleOwner.canSettleHostCall() ||
							r.loop.currentScopeCanceled() {
							return
						}
						settled = true
						if !finished.CompareAndSwap(false, true) {
							return
						}
						var value moejs.Value
						if err == nil {
							value, err = r.deliverHostResult(vm, settleOwner, retNode, nil)
						}
						if err != nil {
							value = objVal(hostError(err))
						}
						if adoptedPeer {
							// Complete the original owner's pending host call count, then
							// settle p.promise under the surviving peer subscriber so the
							// shared TLA module finishes cleanly.
							r.loop.finishHostCall(origin.id, true)
							rlm := vm.Realm()
							rlm.HoldJobs()
							settleErr := rlm.SettlePromise(p.promise, value, err != nil)
							drainErr := r.loop.releaseJobsIsolated(settleOrigin.id, settleErr)
							if drainErr != nil && !isSoftInterrupt(drainErr) {
								r.reportAsyncError(settleOrigin.id, drainErr)
							}
							return
						}
						r.settleHostPromise(vm, settleOwner, p, value, err != nil, warning)
					})
					return settled
				}

				if hasPeer {
					if settleInScope(peerOrigin, r.getScope(peerOrigin.id), true) {
						return
					}
					finishAbortedOnce()
					return
				}
				if settleInScope(origin, ownerScope, false) {
					return
				}
				if peer, ok := adoptPeerOrigin(); ok {
					if settleInScope(peer, r.getScope(peer.id), true) {
						return
					}
				}
				if !trackedReload || candidate == nil || !candidate.aborted.Load() {
					finishAbortedOnce()
				}
			})
			if !scheduled {
				finishAbortedOnce()
			}
		}()

		return objVal(p.promise), nil
	})
	r.recordHostDoc(fnObj, hostDoc{
		Name:        name,
		Description: hf.description,
		Detail:      hf.detail,
		Sync:        hf.sync,
		Native:      isNative,
	})
	return objVal(fnObj)
}

func decorateHostContext(ctx context.Context, decorate func(context.Context) context.Context) (captured context.Context, err error) {
	if decorate == nil {
		return ctx, nil
	}
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("host context capture panicked: %v", rec)
		}
	}()
	captured = decorate(ctx)
	if captured == nil {
		return nil, fmt.Errorf("host context capture returned nil")
	}
	return captured, nil
}

func invokeHostHandler(ctx context.Context, hf *HostFunc, args []any) (res any, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			res = nil
			err = fmt.Errorf("host function panicked: %v", rec)
		}
	}()
	return hf.handler(ctx, args)
}
