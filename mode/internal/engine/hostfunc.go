package engine

import (
	"context"
	"fmt"
	"strings"

	"github.com/dop251/goja"
	"github.com/klarkxy/doro/mode/internal/modules"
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
}

// HostFunc is an explicit host-constructed callable function that may be placed
// in turn inputs or host-registered native module exports. Plain JSON values
// (maps, slices, primitives) can never construct or forge a HostFunc.
type HostFunc struct {
	name         string
	sync         bool
	minArgs      int
	maxArgs      int
	noArgs       bool
	validateArgs func(args []any) error
	handler      HostFuncHandler
}

// NewHostFunc constructs a controlled HostFunc using the given options and handler.
// Unless opts.Sync is explicitly true, the function executes asynchronously and returns a Promise.
func NewHostFunc(opts HostFuncOptions, handler HostFuncHandler) *HostFunc {
	return &HostFunc{
		name:         opts.Name,
		sync:         opts.Sync,
		minArgs:      opts.MinArgs,
		maxArgs:      opts.MaxArgs,
		noArgs:       opts.NoArgs,
		validateArgs: opts.ValidateArgs,
		handler:      handler,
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
		if vErr := h.validateArgs(args); vErr != nil {
			return &InputError{
				Category: ErrInvalidArgument,
				Cause:    vErr,
				Message:  vErr.Error(),
			}
		}
	}
	return nil
}

func (r *Runtime) setActiveContext(ctx context.Context) {
	r.ctxMu.Lock()
	r.activeCtx = ctx
	r.ctxMu.Unlock()
}

func (r *Runtime) clearActiveContext() {
	r.ctxMu.Lock()
	r.activeCtx = nil
	r.ctxMu.Unlock()
}

func (r *Runtime) deriveCallContext() (context.Context, func()) {
	r.ctxMu.RLock()
	parent := r.activeCtx
	r.ctxMu.RUnlock()
	if parent == nil {
		parent = r.baseCtx
	}
	if parent == nil {
		parent = context.Background()
	}
	callCtx, cancel := context.WithCancel(parent)
	var stopAfter func() bool
	if r.baseCtx != nil && parent != r.baseCtx {
		stopAfter = context.AfterFunc(r.baseCtx, cancel)
	}
	cleanup := func() {
		if stopAfter != nil {
			stopAfter()
		}
		cancel()
	}
	return callCtx, cleanup
}

// BindNativeExports validates and materializes a host-registered native module's
// exports onto vm using the exact same validation, snapshot, and HostFunc binding
// pipeline as turn inputs. Exposed for the CommonJS module loader (#19).
func (r *Runtime) BindNativeExports(vm *goja.Runtime, moduleName string, exports map[string]any) (*goja.Object, error) {
	prepared, err := prepareNativeExports(moduleName, exports, r.inputLimits)
	if err != nil {
		return nil, err
	}
	return r.materializeObject(vm, prepared.entries, fmt.Sprintf("module %q", moduleName)), nil
}

func (r *Runtime) materializeInputs(vm *goja.Runtime, prepared *preparedObject) *goja.Object {
	if prepared == nil {
		return vm.NewObject()
	}
	return r.materializeObject(vm, prepared.entries, "inputs")
}

func (r *Runtime) materializeObject(vm *goja.Runtime, entries []preparedEntry, path string) *goja.Object {
	obj := vm.NewObject()
	for _, entry := range entries {
		childPath := path + "." + entry.key
		jsVal := r.materializeValue(vm, entry.val, childPath)
		// DefineDataProperty installs an own data property even for keys like "__proto__",
		// preventing prototype-chain mutation.
		_ = obj.DefineDataProperty(entry.key, jsVal, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE)
	}
	return obj
}

func (r *Runtime) materializeValue(vm *goja.Runtime, pv preparedValue, path string) goja.Value {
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
			elems[i] = r.materializeValue(vm, item, fmt.Sprintf("%s[%d]", path, i))
		}
		return vm.NewArray(elems...)
	case kindObject:
		return r.materializeObject(vm, pv.objVal, path)
	case kindHostFunc:
		return r.wrapHostFunc(vm, pv.fnVal, path)
	default:
		return goja.Undefined()
	}
}

func (r *Runtime) wrapHostFunc(vm *goja.Runtime, hf *HostFunc, path string) goja.Value {
	name := hf.displayName(path)
	return vm.ToValue(func(call goja.FunctionCall) goja.Value {
		args, valErr := extractJSArgs(r.objectProto, call.Arguments, r.inputLimits)
		if valErr == nil {
			valErr = hf.validateArityAndCustom(args)
		}

		if valErr != nil {
			jsErr := newJSArgError(vm, name, valErr)
			if hf.sync {
				panic(jsErr)
			}
			promise, _, reject := vm.NewPromise()
			_ = reject(jsErr)
			return vm.ToValue(promise)
		}

		if hf.sync {
			callCtx, cleanup := r.deriveCallContext()
			defer cleanup()

			res, err := invokeHostHandler(callCtx, hf, args)
			if err != nil {
				panic(newJSHostError(vm, name, err))
			}
			retNode, retErr := prepareGoValue(res, r.inputLimits, false, name+" return")
			if retErr != nil {
				panic(newJSHostError(vm, name, retErr))
			}
			return r.materializeValue(vm, retNode, name+" return")
		}

		// Default async path: create Promise on the event loop, run business handler
		// in a goroutine, validate return value off-loop, and settle back via RunOnLoop.
		promise, resolve, reject := vm.NewPromise()
		callCtx, cleanup := r.deriveCallContext()
		go func() {
			defer cleanup()

			res, err := invokeHostHandler(callCtx, hf, args)
			if err != nil {
				r.loop.RunOnLoop(func(vm *goja.Runtime) {
					_ = reject(newJSHostError(vm, name, err))
				})
				return
			}

			retNode, retErr := prepareGoValue(res, r.inputLimits, false, name+" return")
			if retErr != nil {
				r.loop.RunOnLoop(func(vm *goja.Runtime) {
					_ = reject(newJSHostError(vm, name, retErr))
				})
				return
			}

			r.loop.RunOnLoop(func(vm *goja.Runtime) {
				_ = resolve(r.materializeValue(vm, retNode, name+" return"))
			})
		}()

		return vm.ToValue(promise)
	})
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

func newJSArgError(vm *goja.Runtime, fnName string, err error) *goja.Object {
	return vm.NewTypeError(fmt.Sprintf("host function %q invalid argument: %s", fnName, err.Error()))
}

func newJSHostError(vm *goja.Runtime, fnName string, err error) *goja.Object {
	return vm.NewGoError(fmt.Errorf("host function %q failed: %w", fnName, err))
}

// installControlledRequire installs the controlled require(name) function backed
// solely by host-registered modules in reg. Both native module exports and turn
// inputs bind host functions through the exact same BindNativeExports/wrapHostFunc path.
// Full CommonJS source loading builds on this boundary in #19.
func (r *Runtime) installControlledRequire(vm *goja.Runtime, reg modules.Registry) {
	cache := make(map[string]goja.Value)
	_ = vm.Set("require", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) == 0 || !goja.IsString(call.Argument(0)) {
			panic(vm.NewTypeError("require() expects a non-empty module name string"))
		}
		name := strings.TrimSpace(call.Argument(0).String())
		if name == "" {
			panic(vm.NewTypeError("require() expects a non-empty module name string"))
		}
		if cached, ok := cache[name]; ok {
			return cached
		}
		if reg != nil {
			if mod, ok := reg.LookupNative(name); ok {
				expObj, err := r.BindNativeExports(vm, name, mod.Exports)
				if err != nil {
					panic(vm.NewGoError(fmt.Errorf("failed to bind registered module %q: %w", name, err)))
				}
				cache[name] = expObj
				return expObj
			}
		}
		panic(vm.NewGoError(fmt.Errorf("%w: module %q is not registered by host", ErrCapabilityNotFound, name)))
	})
}
