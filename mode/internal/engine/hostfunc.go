package engine

import (
	"context"
	"errors"
	"fmt"
	"weak"

	"github.com/dop251/goja"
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

// IsSyncHostCall reports whether ctx was passed to a synchronous HostFunc handler
// executing directly on the JS event loop goroutine.
func IsSyncHostCall(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(syncHostCallKey{}).(bool)
	return v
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

func (r *Runtime) deriveCallContext(candidate *evalScope) (context.Context, *evalScope, func()) {
	var (
		parent     context.Context
		ownerScope *evalScope
		isBg       bool
	)
	// When invoked from a prior completed turn's background timer callback while
	// another foreground turn is suspended on await, do NOT bind to any foreground
	// turn's ctx or abort scope, and tag the context as background so Session.BorrowFloor
	// rejects floor borrows from background continuations.
	if !r.loop.IsBackgroundExecution() {
		seq := r.loop.CurrentExecScope()
		ownerScope = r.getScope(seq)
		if ownerScope != nil {
			if ownerScope.hostCtx != nil {
				parent = ownerScope.hostCtx
			} else {
				parent = ownerScope.ctx
			}
		} else {
			isBg = true
		}
	} else {
		isBg = true
	}
	if parent == nil {
		parent = r.baseCtx
	}
	if parent == nil {
		parent = context.Background()
	}
	callCtx, cancel := context.WithCancel(parent)
	if isBg {
		callCtx = context.WithValue(callCtx, bgHostCallKey{}, true)
	}
	var stopAfter func() bool
	if r.baseCtx != nil && parent != r.baseCtx {
		stopAfter = context.AfterFunc(r.baseCtx, cancel)
	}
	unregHost := ownerScope.registerHostCancel(cancel)
	unregCandidate := candidate.registerHostCancel(cancel)
	cleanup := func() {
		if unregHost != nil {
			unregHost()
		}
		if unregCandidate != nil {
			unregCandidate()
		}
		if stopAfter != nil {
			stopAfter()
		}
		cancel()
	}
	return callCtx, ownerScope, cleanup
}

// A native host can expose an object from a private module as a global
// even when attaching to an existing VM. Only trust the original export.
type globalExportProvider interface {
	HelpGlobalExport() (module, name string)
}

// BindNativeExports validates and materializes a host-registered native module's
// exports onto vm using the exact same validation, snapshot, and HostFunc binding
// pipeline as turn inputs. The CommonJS loader owns the exports map.
func (r *Runtime) BindNativeExports(vm *goja.Runtime, moduleName string, exports map[string]any) (*goja.Object, error) {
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
	bound := r.materializeObject(vm, prepared.entries, rootValuePath(fmt.Sprintf("module %q", moduleName)), objectBinding{native: true, moduleRoot: true})
	if provider, ok := r.modLoader.reg.(globalExportProvider); ok {
		module, name := provider.HelpGlobalExport()
		// The freshly materialized exports are own data properties. Capture
		// identity before any JS can replace the object in the module cache.
		if module == moduleName && exports[name] != nil && (r.redact == nil || r.redact(name) == name) {
			if obj, ok := bound.Get(name).(*goja.Object); ok {
				r.recordModuleDoc(obj, moduleDoc{Name: name, Global: true})
			}
		}
	}
	return bound, nil
}

func (r *Runtime) materializeInputs(vm *goja.Runtime, prepared *preparedObject) *goja.Object {
	if prepared == nil {
		return vm.NewObject()
	}
	return r.materializeObject(vm, prepared.entries, rootValuePath("inputs"), objectBinding{})
}

// A nested native function has help of its own, but only the exports
// object itself owns catalog members.
type objectBinding struct {
	native, moduleRoot bool
}

func (r *Runtime) materializeObject(vm *goja.Runtime, entries []preparedEntry, path valuePath, binding objectBinding) *goja.Object {
	obj := vm.NewObject()
	for _, entry := range entries {
		childPath := path.field(entry.key)
		jsVal := r.materializeValue(vm, entry.val, childPath, binding.native)
		if binding.moduleRoot && entry.val.kind == kindHostFunc {
			// Retain the original binding without re-reading JS or the registry.
			fn := weak.Make(jsVal.(*goja.Object))
			doc := r.nativeHostDocs[fn]
			doc.exports, doc.member = obj, entry.key
			r.nativeHostDocs[fn] = doc
		}
		// DefineDataProperty installs an own data property even for keys like "__proto__",
		// preventing prototype-chain mutation.
		_ = obj.DefineDataProperty(entry.key, jsVal, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE)
	}
	return obj
}

func (r *Runtime) materializeValue(vm *goja.Runtime, pv preparedValue, path valuePath, isNative bool) goja.Value {
	switch pv.kind {
	case kindNull:
		return goja.Null()
	case kindBool:
		return vm.ToValue(pv.bVal)
	case kindInt:
		return vm.ToValue(pv.iVal)
	case kindFloat:
		return vm.ToValue(pv.fVal)
	case kindString:
		return vm.ToValue(pv.sVal)
	case kindArray:
		elems := make([]any, len(pv.arrVal))
		for i, item := range pv.arrVal {
			elems[i] = r.materializeValue(vm, item, path.index(i), isNative)
		}
		return vm.NewArray(elems...)
	case kindObject:
		return r.materializeObject(vm, pv.objVal, path, objectBinding{native: isNative})
	case kindHostFunc:
		return r.wrapHostFunc(vm, pv.fnVal, string(path), isNative)
	default:
		return goja.Undefined()
	}
}

func (r *Runtime) wrapHostFunc(vm *goja.Runtime, hf *HostFunc, path string, isNative bool) goja.Value {
	name := hf.displayName(path)
	var fnObj *goja.Object
	hostError := func(err error) *goja.Object {
		err = safeHostError(err)
		if errors.Is(err, ErrInvalidArgument) {
			msg := r.argumentDiagnostic(hf, name, "failed", err, fnObj)
			return r.newHostFailure(vm, msg, err)
		}
		wrapped := fmt.Errorf("host function %q failed: %w", name, err)
		var resolution *moduleResolutionCause
		if errors.As(err, &resolution) {
			return r.newGoError(vm, &moduleResolutionError{message: wrapped.Error(), cause: wrapped})
		}
		return r.newGoError(vm, wrapped)
	}
	fnVal := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		if !hf.sync && r.loop.reloadAborted() {
			// As with a canceled in-flight call, leave the Promise pending.
			// No handler, dispatch accounting or settlement is needed.
			promise, _, _ := vm.NewPromise()
			return vm.ToValue(promise)
		}
		args, valErr := extractJSArgs(vm, r.objectProto, call.Arguments, r.inputLimits)
		if !r.loop.IsBackgroundExecution() {
			if scope := r.getScope(r.loop.CurrentExecScope()); scope != nil && scope.exitRequested.Load() {
				r.loop.SelfInterrupt(scope.scopeID, exitInterrupt{code: int(scope.exitCode.Load())})
				return goja.Undefined()
			}
		}
		if valErr == nil {
			valErr = hf.validateArityAndCustom(args)
		}

		if valErr != nil {
			jsErr := vm.NewTypeError("%s", r.argumentDiagnostic(hf, name, "invalid argument", valErr, fnObj))
			if hf.sync {
				panic(jsErr)
			}
			promise, _, reject := vm.NewPromise()
			_ = reject(jsErr)
			return vm.ToValue(promise)
		}

		if hf.sync {
			callCtx, ownerScope, cleanup := r.deriveCallContext(nil)
			defer cleanup()
			callCtx = context.WithValue(callCtx, syncHostCallKey{}, true)

			res, err := invokeHostHandler(callCtx, hf, args)
			if err != nil {
				panic(hostError(err))
			}
			retNode, warning, retErr := prepareHostResult(res, r.inputLimits, name)
			if retErr != nil {
				panic(hostError(retErr))
			}
			v, err := r.deliverHostResult(vm, ownerScope, retNode, warning)
			if err != nil {
				panic(hostError(err))
			}
			return v
		}

		// Default async path: create Promise on the event loop, run business handler
		// in a goroutine, validate return value off-loop, and settle back via RunWithScope
		// (skipping settlement if the owning turn was soft-interrupted).
		promise, resolve, reject := vm.NewPromise()
		var candidate *evalScope
		if r.modLoader != nil && r.modLoader.reload != nil {
			candidate = r.modLoader.reload.calls
		}
		callCtx, ownerScope, cleanup := r.deriveCallContext(candidate)
		if hf.captureContext != nil {
			captured, err := decorateHostContext(callCtx, hf.captureContext)
			if err != nil {
				cleanup()
				_ = reject(hostError(err))
				return vm.ToValue(promise)
			}
			callCtx = captured
		}
		var ownerSeq int64
		if ownerScope != nil {
			ownerSeq = ownerScope.scopeID
		}
		aborted := func() bool {
			return (ownerScope != nil && ownerScope.aborted.Load()) || (candidate != nil && candidate.aborted.Load())
		}
		scheduleSettle := func(fn func(*goja.Runtime)) {
			if aborted() {
				return
			}
			// The handler may finish and enqueue its result before initialization throws.
			wrapped := func(vm *goja.Runtime) {
				// The context can be canceled before the watcher marks the
				// foreground scope aborted. Do not resume its JS in that gap.
				// A completed submission may still have a saved Promise.
				if aborted() || (ownerScope != nil &&
					!ownerScope.outcomeSent.Load() && ownerScope.ctx.Err() != nil) {
					return
				}
				fn(vm)
			}
			if ownerSeq > 0 {
				r.loop.RunWithScope(ownerSeq, wrapped)
			} else {
				r.loop.RunOnLoop(wrapped)
			}
		}
		go func() {
			defer cleanup()
			if candidate != nil && candidate.aborted.Load() {
				return
			}

			res, err := invokeHostHandler(callCtx, hf, args)
			if err != nil {
				scheduleSettle(func(vm *goja.Runtime) {
					_ = reject(hostError(err))
				})
				return
			}

			retNode, warning, retErr := prepareHostResult(res, r.inputLimits, name)
			if retErr != nil {
				scheduleSettle(func(vm *goja.Runtime) {
					_ = reject(hostError(retErr))
				})
				return
			}

			scheduleSettle(func(vm *goja.Runtime) {
				value, err := r.deliverHostResult(vm, ownerScope, retNode, warning)
				if err != nil {
					_ = reject(hostError(err))
					return
				}
				_ = resolve(value)
			})
		}()

		return vm.ToValue(promise)
	})
	fnObj, _ = fnVal.(*goja.Object)
	r.recordHostDoc(fnObj, hostDoc{
		Name:        name,
		Description: hf.description,
		Detail:      hf.detail,
		Sync:        hf.sync,
		Native:      isNative,
	})
	return fnVal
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
