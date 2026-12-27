package engine

import (
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/dop251/goja"
)

// HostResult and *HostResult are optional HostFunc return envelopes.
// A nil *HostResult becomes JS null with no receipt. Only Value is
// delivered to JS. ArrayProperties adds non-enumerable, read-only properties
// to a returned array. Names that shadow its API or then/toJSON are
// rejected. SourceWarning describes an incomplete upstream call,
// independently of the JS return value and the output and console budgets.
type HostResult struct {
	Value           any
	ArrayProperties map[string]any
	SourceWarning   *SourceWarning
}

// SourceWarning reports one partial host call. Truncated means that more
// results are known to exist. Otherwise coverage could not be verified.
// Use short, non-sensitive descriptions, never paths or source content.
type SourceWarning struct {
	Source     string `json:"source"`
	Reason     string `json:"reason"`
	Truncated  bool   `json:"truncated"`
	NextOffset int    `json:"next_offset,omitempty"`
	Hint       string `json:"hint"`
}

const (
	MaxSourceNameBytes   = 64
	MaxSourceReasonBytes = 64
	MaxSourceHintBytes   = 512
	maxSourceWarnings    = 8
)

// An ArrayIndex is a canonical decimal name in [0, 2^32-2].
// "01" and "4294967295" are ordinary, non-index properties.
func isArrayIndex(name string) bool {
	n, err := strconv.ParseUint(name, 10, 32)
	return err == nil && n < math.MaxUint32 && strconv.FormatUint(n, 10) == name
}

// Validate the envelope only at the HostFunc boundary. JS maps, request
// inputs and nested values cannot supply receipts. Array properties share
// the value's byte budget and go through the same data-only validation.
func prepareHostResult(value any, limits InputLimits, name string) (preparedValue, *SourceWarning, error) {
	var result HostResult
	switch v := value.(type) {
	case HostResult:
		result = v
	case *HostResult:
		if v != nil {
			result = *v
		}
	default:
		pv, err := prepareGoValue(value, limits, false, name+" return")
		return pv, nil, err
	}
	st := newGoPrepState(limits, ErrInvalidInput, false)
	path := rootValuePath(name + " return")
	pv, err := st.prepare(result.Value, 0, path)
	if err != nil {
		return preparedValue{}, nil, err
	}
	if len(result.ArrayProperties) != 0 {
		if pv.kind != kindArray {
			return preparedValue{}, nil, st.fail(ErrUnsupportedType, path, "array properties require an array result")
		}
		props, err := st.prepare(result.ArrayProperties, 0, path)
		if err != nil {
			return preparedValue{}, nil, err
		}
		for _, prop := range props.objVal {
			if !utf8.ValidString(prop.key) {
				return preparedValue{}, nil, st.fail(ErrUnsupportedType, path, "array property names must be valid UTF-8")
			}
			if prop.key == "length" || isArrayIndex(prop.key) {
				return preparedValue{}, nil, st.fail(ErrUnsupportedType, path, "array properties cannot replace length or indices")
			}
		}
		pv.objVal = props.objVal
	}
	if result.SourceWarning == nil {
		return pv, nil, nil
	}
	warning := *result.SourceWarning
	if len(warning.Source) > MaxSourceNameBytes || len(warning.Reason) > MaxSourceReasonBytes || len(warning.Hint) > MaxSourceHintBytes {
		return preparedValue{}, nil, st.fail(ErrInputSizeExceeded, path, "source warning is too long")
	}
	// A short substring could otherwise retain an entire source buffer
	// for as long as a background receipt waits for collection.
	warning.Source = strings.Clone(warning.Source)
	warning.Reason = strings.Clone(warning.Reason)
	warning.Hint = strings.Clone(warning.Hint)
	return pv, &warning, nil
}

// Check for presence only. Even requesting a descriptor for a lazy Error.stack
// makes goja format the stack and read user-defined name and message getters.
func (r *Runtime) reservedArrayProperty(vm *goja.Runtime, name string) bool {
	if r.arrayReserved[name] || r.hasOwnProperty == nil {
		return true
	}
	key := vm.ToValue(name)
	for p, depth := r.arrayProto, 0; p != nil; p, depth = p.Prototype(), depth+1 {
		if depth >= DefaultMaxInputDepth || isJSProxy(p) || hasGoMapMethod(p, name) {
			return true
		}
		if own, err := safeCallCallable(r.hasOwnProperty, p, key); err != nil || own.ToBoolean() {
			return true
		}
	}
	return false
}

// Goja's reflected maps check only keys in hasOwnProperty, but expose
// methods from the pointer type even for a map passed by value. Inspect
// the type without exporting the object or materializing JS descriptors.
func hasGoMapMethod(obj *goja.Object, name string) bool {
	t := obj.ExportType()
	if t == nil {
		return false
	}
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Map || t.Name() == "" {
		return false
	}
	_, ok := reflect.PointerTo(t).MethodByName(name)
	return ok
}

// Synchronous calls deliver on return. Async calls pass a nil warning here
// and confirm delivery separately, inside the Promise resolution frame.
func (r *Runtime) deliverHostResult(vm *goja.Runtime, scope *evalScope, pv preparedValue, warning *SourceWarning) (goja.Value, error) {
	value := r.materializeValue(vm, pv, nil, false)
	if pv.kind == kindArray && len(pv.objVal) > 0 {
		arr := value.ToObject(vm)
		for _, prop := range pv.objVal {
			if r.reservedArrayProperty(vm, prop.key) {
				return nil, fmt.Errorf("%w: reserved or unverifiable array property %.80q", ErrUnsupportedType, prop.key)
			}
			v := r.materializeValue(vm, prop.val, nil, false)
			if err := arr.DefineDataProperty(prop.key, v, goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE); err != nil {
				return nil, err
			}
		}
	}
	if warning != nil {
		r.routeSourceWarning(scope, *warning)
	}
	return value, nil
}

// The functions returned by vm.NewPromise drain all reactions before they
// return to Go. Capture the same native resolvers via the original Promise
// constructor so we can confirm delivery before a reaction can end the turn.
type hostPromise struct {
	promise         *goja.Promise
	resolve, reject func(goja.FunctionCall) goja.Value
}

func (r *Runtime) newHostPromise(vm *goja.Runtime) hostPromise {
	var p hostPromise
	obj, err := vm.New(r.promiseCtor, vm.ToValue(func(c goja.FunctionCall) goja.Value {
		p.resolve = c.Argument(0).Export().(func(goja.FunctionCall) goja.Value)
		p.reject = c.Argument(1).Export().(func(goja.FunctionCall) goja.Value)
		return goja.Undefined()
	}))
	if err != nil {
		panic(err)
	}
	p.promise = nativePromise(obj)
	return p
}

// Goja consumes both resolvers before reading then. A stack overflow would
// escape its exception handler and strand every subscriber. On fresh host
// objects only, intercept that one lookup and turn overflow into a JS throw
// inside the resolver. Remove the guard before any user code sees the object;
// an own then from the data-only payload never needs guarding.
func (r *Runtime) resolveHostValue(vm *goja.Runtime, p hostPromise, c goja.FunctionCall) (overflow *goja.StackOverflowError) {
	obj, ok := c.Argument(0).(*goja.Object)
	if !ok {
		p.resolve(c)
		return nil
	}
	own, err := r.hasOwnProperty(obj, vm.ToValue("then"))
	if err != nil {
		panic(err)
	}
	if own.ToBoolean() {
		p.resolve(c)
		return nil
	}
	get := vm.ToValue(func(goja.FunctionCall) goja.Value {
		if err := obj.Delete("then"); err != nil {
			panic(err)
		}
		defer func() {
			if rec := recover(); rec != nil {
				stack, ok := rec.(*goja.StackOverflowError)
				if !ok {
					panic(rec)
				}
				overflow = stack
				reason, err := vm.New(r.rangeErrorCtor, vm.ToValue("Maximum call stack size exceeded"))
				if err != nil {
					panic(err)
				}
				panic(reason)
			}
		}()
		// Restore goja's stacks before constructing the rejection reason.
		var then goja.Value
		if ex := vm.Try(func() { then = obj.Get("then") }); ex != nil {
			panic(ex)
		}
		return then
	})
	if err := obj.DefineAccessorProperty("then", get, nil, goja.FLAG_TRUE, goja.FLAG_FALSE); err != nil {
		panic(err)
	}
	p.resolve(c)
	return overflow
}

// A native entry point gives goja one outer job drain without adding JS
// frames to the then getter. Only the resolver reads then. A throwing
// getter rejects the call and a callable then starts adoption, neither
// of which confirms that the original host value reached the caller.
func (r *Runtime) settleHostPromise(vm *goja.Runtime, scope *evalScope, p hostPromise, value goja.Value, rejected bool, warning *SourceWarning) {
	id := r.loop.CurrentExecScope()
	delivered := false
	deliver, _ := goja.AssertFunction(vm.ToValue(func(c goja.FunctionCall) goja.Value {
		var overflow *goja.StackOverflowError
		if rejected {
			p.reject(c)
		} else {
			overflow = r.resolveHostValue(vm, p, c)
		}
		delivered = true
		if !r.loop.finishHostCall(id, overflow == nil) {
			return goja.Undefined()
		}
		if overflow != nil {
			// Report this VM error once, even for a detached, unhandled call.
			delete(r.rejectionTracker, p.promise)
			r.reportHostDeliveryError(scope, id, overflow)
		} else if warning != nil &&
			p.promise.State() == goja.PromiseStateFulfilled && p.promise.Result().SameAs(value) {
			r.routeSourceWarning(scope, *warning)
		}
		return goja.Undefined()
	}))
	if _, err := deliver(goja.Undefined(), value); err != nil {
		if delivered {
			// The resolver returned. A later reaction failed in the drain.
			panic(err)
		}
		if r.loop.finishHostCall(id, false) {
			r.reportHostDeliveryError(scope, id, err)
		}
	}
}

func (r *Runtime) reportHostDeliveryError(scope *evalScope, id int64, err error) {
	if scope != nil && !scope.outcomeSent.Load() {
		scope.commitRuntimeError(err)
	} else if r.onConsole != nil && !r.loop.IsClosing() {
		r.onConsole(ConsoleEntry{
			Level: "error", Scope: id, Background: true,
			Message: "host delivery failed: " + r.mapRuntimeError("<host>", err).Error(),
		})
	}
}

// Return false only for work that outlived its foreground response.
// An interrupted scope must never produce a late receipt.
func (s *evalScope) recordSourceWarning(w SourceWarning) bool {
	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	if s.aborted.Load() {
		return true
	}
	if s.outcomeSent.Load() {
		return false
	}
	if slices.Contains(s.sourceWarnings, w) {
		return true
	}
	if len(s.sourceWarnings) < maxSourceWarnings {
		s.sourceWarnings = append(s.sourceWarnings, w)
	} else {
		s.sourceWarningsDropped++
	}
	return true
}

// An interrupt or Close can return while a synchronous handler is still on
// the event loop. Seal under the writer's lock before transferring ownership.
func (s *evalScope) takeSourceWarnings(result *ExecResult) {
	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	s.outcomeSent.Store(true)
	result.SourceWarnings, s.sourceWarnings = s.sourceWarnings, nil
	result.SourceWarningsDropped = s.sourceWarningsDropped
}

// BackgroundSourceWarning identifies the original public turn of a late
// delivery. The submission collecting this receipt may be unrelated.
type BackgroundSourceWarning struct {
	TurnSeq int64 `json:"turn_seq"`
	SourceWarning
}

type backgroundWarningBuffer struct {
	mu      sync.Mutex
	entries []BackgroundSourceWarning
	dropped int
}

func (r *Runtime) routeSourceWarning(scope *evalScope, warning SourceWarning) {
	if (scope != nil && scope.recordSourceWarning(warning)) || r.closed.Load() {
		return
	}
	// Timers and Promise reactions can initiate calls after unregisterScope.
	// Both sync delivery and async withAsyncScope retain the initiating ID.
	seq := r.loop.CurrentExecScope()
	if seq <= 0 || seq > MaxSafeInteger {
		return
	}
	entry := BackgroundSourceWarning{TurnSeq: seq, SourceWarning: warning}
	b := &r.backgroundWarnings
	b.mu.Lock()
	defer b.mu.Unlock()
	if slices.Contains(b.entries, entry) {
		return
	}
	if len(b.entries) < maxSourceWarnings {
		b.entries = append(b.entries, entry)
	} else {
		b.dropped++
	}
}

// DrainBackgroundSourceWarnings hands off a bounded snapshot, including
// deliveries that occurred while the caller was awaiting a saved Promise.
func (r *Runtime) DrainBackgroundSourceWarnings() ([]BackgroundSourceWarning, int) {
	b := &r.backgroundWarnings
	b.mu.Lock()
	defer b.mu.Unlock()
	entries, dropped := b.entries, b.dropped
	b.entries, b.dropped = nil, 0
	return entries, dropped
}
