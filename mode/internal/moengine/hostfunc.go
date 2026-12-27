// Baseline MoeJS HostFunc implementation for Wave 1 (#348).
// TODO(#349): complete full HostFunc lifecycle, frame bounds, diagnostics, and tests in #349.
package moengine

import (
	"context"
	"fmt"

	"github.com/MoeForge/moejs"
)

// HostFuncHandler is the Go business handler invoked by a HostFunc after all
// argument validation succeeds.
type HostFuncHandler func(ctx context.Context, args []any) (any, error)

// HostFuncOptions configures a host-injected callable capability.
type HostFuncOptions struct {
	Name           string
	Description    string
	Detail         string
	Sync           bool
	MinArgs        int
	MaxArgs        int
	NoArgs         bool
	ValidateArgs   func(args []any) error
	CaptureContext func(context.Context) context.Context
}

// HostFunc is an explicit host-constructed callable function that may be placed
// in turn inputs or host-registered native module exports.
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

// NewFunc constructs a default asynchronous HostFunc.
func NewFunc(name string, handler HostFuncHandler) *HostFunc {
	return NewHostFunc(HostFuncOptions{Name: name}, handler)
}

// NewSyncFunc constructs an explicitly synchronous HostFunc.
func NewSyncFunc(name string, handler HostFuncHandler) *HostFunc {
	return NewHostFunc(HostFuncOptions{Name: name, Sync: true}, handler)
}

func (h *HostFunc) Name() string {
	if h == nil {
		return ""
	}
	return h.name
}

func (h *HostFunc) Description() string {
	if h == nil {
		return ""
	}
	return h.description
}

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

// IsSyncHostCall reports whether ctx was passed to a synchronous HostFunc handler.
func IsSyncHostCall(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(syncHostCallKey{}).(bool)
	return v
}

// IsBackgroundHostCall reports whether ctx originated from a HostFunc invoked inside
// a background execution context.
func IsBackgroundHostCall(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(bgHostCallKey{}).(bool)
	return v
}

func decorateHostContext(parent context.Context, decorate func(context.Context) context.Context) (ctx context.Context, err error) {
	if decorate == nil {
		return parent, nil
	}
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("panicked: %v", rec)
		}
	}()
	next := decorate(parent)
	if next == nil {
		return nil, fmt.Errorf("returned nil context")
	}
	return next, nil
}

func (h *hostLifetime) newCallContext(parent context.Context) (context.Context, context.CancelFunc) {
	if h != nil && h.timed {
		return context.WithDeadline(parent, h.deadline)
	}
	return context.WithCancel(parent)
}

func (r *Runtime) materializeHostFunc(vm *moejs.Runtime, fn *HostFunc, fallback string, native bool, boundScope *evalScope) moejs.Value {
	rlm := vm.Realm()
	name := fn.displayName(fallback)
	jsFn := makeHostFunc(rlm, name, fn.minArgs, func(rm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		if r.closed.Load() || r.loop.IsClosing() {
			return moejs.Undefined(), &moejs.Exception{Value: objVal(r.newGoError(vm, ErrRuntimeClosed))}
		}
		if fn.handler == nil {
			return moejs.Undefined(), &moejs.Exception{Value: objVal(r.newGoError(vm, fmt.Errorf("%w: host function %q has nil handler", ErrInvalidInput, name)))}
		}
		// Per-turn inputs.* HostFuncs bind the creating turn's scope so canceled turns
		// are always rejected before entering the Go handler.
		if boundScope != nil && (boundScope.aborted.Load() || boundScope.hosts.stopped.Load()) {
			return moejs.Undefined(), &moejs.Exception{Value: objVal(r.newGoError(vm, context.Canceled))}
		}

		goArgs, err := extractHostArgs(rm, args, r.inputLimits)
		if err != nil {
			if fn.sync {
				return moejs.Undefined(), throwTypeError(rm, "host function %q invalid argument: %s", name, argumentMessage(err))
			}
			pVal, _, reject := vm.NewPromise()
			_ = reject(objVal(newTypeError(rm, "host function %q invalid argument: %s", name, argumentMessage(err))))
			return pVal, nil
		}
		if err := fn.validateArityAndCustom(goArgs); err != nil {
			if fn.sync {
				return moejs.Undefined(), throwTypeError(rm, "host function %q invalid argument: %s", name, argumentMessage(err))
			}
			pVal, _, reject := vm.NewPromise()
			_ = reject(objVal(newTypeError(rm, "host function %q invalid argument: %s", name, argumentMessage(err))))
			return pVal, nil
		}

		execScopeID := r.loop.CurrentExecScope()
		scope := boundScope
		if scope == nil {
			scope = r.getScope(execScopeID)
		}
		isBg := r.loop.IsBackgroundExecution()
		parent := r.baseCtx
		if scope != nil && scope.hostCtx != nil {
			parent = scope.hostCtx
		}
		var callCtx context.Context
		var cancel context.CancelFunc
		if scope != nil && scope.hosts != nil {
			callCtx, cancel = scope.hosts.newCallContext(parent)
		} else {
			callCtx, cancel = context.WithCancel(parent)
		}
		if isBg {
			callCtx = context.WithValue(callCtx, bgHostCallKey{}, true)
		}

		if fn.sync {
			defer cancel()
			syncCtx := context.WithValue(callCtx, syncHostCallKey{}, true)
			res, hErr := fn.handler(syncCtx, goArgs)
			if hErr != nil {
				return moejs.Undefined(), &moejs.Exception{Value: objVal(r.newGoError(vm, safeHostError(hErr)))}
			}
			pv, warning, pErr := prepareHostResult(res, r.inputLimits, name)
			if pErr != nil {
				return moejs.Undefined(), &moejs.Exception{Value: objVal(r.newGoError(vm, pErr))}
			}
			val, dErr := r.deliverHostResult(vm, scope, pv, warning)
			if dErr != nil {
				return moejs.Undefined(), &moejs.Exception{Value: objVal(r.newGoError(vm, dErr))}
			}
			return val, nil
		}

		// Async HostFunc
		if fn.captureContext != nil {
			callCtx = fn.captureContext(callCtx)
		}
		unreg := func() {}
		if scope != nil {
			if u := scope.registerHostCancel(cancel); u != nil {
				unreg = u
			} else {
				cancel()
				pVal, _, reject := vm.NewPromise()
				_ = reject(objVal(r.newGoError(vm, context.Canceled)))
				return pVal, nil
			}
		}

		origin := asyncScope{id: execScopeID, hosts: r.loop.execScope.hosts}
		if !r.loop.beginHostCall(origin.id) {
			unreg()
			cancel()
			pVal, _, reject := vm.NewPromise()
			_ = reject(objVal(r.newGoError(vm, context.Canceled)))
			return pVal, nil
		}

		hp := r.newHostPromise(vm)
		go func() {
			defer unreg()
			defer cancel()
			res, hErr := fn.handler(callCtx, goArgs)
			var pv preparedValue
			var warning *SourceWarning
			if hErr == nil {
				pv, warning, hErr = prepareHostResult(res, r.inputLimits, name)
			}
			scheduled := r.loop.RunOnLoop(func(vm *moejs.Runtime) {
				r.loop.withAsyncScope(origin, func() {
					if r.closed.Load() || r.loop.IsClosing() || r.loop.IsScopeCanceled(origin.id) {
						r.loop.finishHostCall(origin.id, false)
						return
					}
					if hErr != nil {
						r.settleHostPromise(vm, scope, hp, objVal(r.newGoError(vm, safeHostError(hErr))), true, nil)
						return
					}
					val, dErr := r.deliverHostResult(vm, scope, pv, nil)
					if dErr != nil {
						r.settleHostPromise(vm, scope, hp, objVal(r.newGoError(vm, dErr)), true, nil)
						return
					}
					r.settleHostPromise(vm, scope, hp, val, false, warning)
				})
			})
			if !scheduled {
				r.loop.finishHostCall(origin.id, false)
			}
		}()
		return objVal(hp.promise), nil
	})
	r.recordHostDoc(jsFn, hostDoc{
		Name:        name,
		Description: fn.description,
		Detail:      fn.detail,
		Sync:        fn.sync,
		Native:      native,
	})
	return objVal(jsFn)
}
