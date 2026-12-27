package moengine

import (
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/MoeForge/moejs"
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

// Check for presence only via trap-free, getter-free HasOwnProperty so
// user-installed getters, Proxies, and lazy Error.stack never run.
func (r *Runtime) reservedArrayProperty(vm *moejs.Runtime, name string) bool {
	if r.arrayReserved[name] {
		return true
	}
	proto := r.arrayProto
	if proto == nil {
		proto = vm.Realm().ArrayPrototype
	}
	key := vm.Realm().KeyFromGoString(name)
	for p, depth := proto, 0; p != nil; p, depth = p.Proto(), depth+1 {
		if depth >= DefaultMaxInputDepth || isJSProxy(p) || hasGoMapMethod(p, name) {
			return true
		}
		if p.HasOwnProperty(key) {
			return true
		}
	}
	return false
}

// If a prototype object is a MoeJS host node wrapping a named Go map type,
// also reject names matching pointer methods on that map type.
func hasGoMapMethod(obj *moejs.Object, name string) bool {
	src, ok := obj.HostValue()
	if !ok || src == nil {
		return false
	}
	t := reflect.TypeOf(src)
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Map || t.Name() == "" {
		return false
	}
	_, found := reflect.PointerTo(t).MethodByName(name)
	return found
}

// Synchronous calls deliver on return. Async calls pass a nil warning here
// and confirm delivery separately, inside the Promise resolution frame.
func (r *Runtime) deliverHostResult(vm *moejs.Runtime, scope *evalScope, pv preparedValue, warning *SourceWarning) (moejs.Value, error) {
	value := r.materializeValue(vm, pv, nil, false, nil)
	if pv.kind == kindArray && len(pv.objVal) > 0 && value.IsObject() {
		arr := value.AsObject()
		realm := vm.Realm()
		for _, prop := range pv.objVal {
			if r.reservedArrayProperty(vm, prop.key) {
				return moejs.Undefined(), fmt.Errorf("%w: reserved or unverifiable array property %.80q", ErrUnsupportedType, prop.key)
			}
			v := r.materializeValue(vm, prop.val, nil, false, nil)
			if err := defineDataProp(realm, arr, prop.key, v, false, false, false); err != nil {
				return moejs.Undefined(), err
			}
		}
	}
	if warning != nil {
		r.routeSourceWarning(scope, *warning)
	}
	return value, nil
}

// hostPromise wraps a MoeJS host promise settled directly via Realm.SettlePromise
// while holding jobs so delivery accounting and SourceWarning routing complete
// strictly before any JS reaction runs and can finish the turn.
type hostPromise struct {
	promise *moejs.Object
}

func (r *Runtime) newHostPromise(vm *moejs.Runtime) hostPromise {
	return hostPromise{
		promise: vm.Realm().NewHostPromise(),
	}
}

func (r *Runtime) settleHostPromise(vm *moejs.Runtime, scope *evalScope, p hostPromise, value moejs.Value, rejected bool, warning *SourceWarning) {
	id := r.loop.CurrentExecScope()
	rlm := vm.Realm()

	// Hold jobs while settling so finishHostCall and SourceWarning routing
	// run before reactions can observe Activity() or complete the turn.
	rlm.HoldJobs()
	_, settleErr := r.loop.callWithDepthLimit(func() (moejs.Value, error) {
		return moejs.Undefined(), rlm.SettlePromise(p.promise, value, rejected)
	})
	delivered := settleErr == nil
	confirmed := r.loop.finishHostCall(id, delivered)
	if confirmed && settleErr == nil && warning != nil {
		state, res, ok := p.promise.PromiseResult()
		if ok && state == moejs.PromiseFulfilled && sameValue(res, value) {
			r.routeSourceWarning(scope, *warning)
		}
	}

	// Clear execScope before the outermost background drain so untracked native
	// continuations (e.g. dynamic eval) never borrow a completed turn's scope;
	// tracked reactions restore their own registering origin explicitly.
	// Keep execScope while the creating foreground turn is still live so
	// direct awaits inside that turn retain their own scope attribution.
	if rlm.CallDepth() == 1 && (scope == nil || scope.outcomeSent.Load()) {
		r.loop.clearExecScopeForDrain()
	}
	drainErr := rlm.ReleaseJobs(settleErr)

	if settleErr != nil {
		if confirmed {
			r.reportHostDeliveryError(scope, id, settleErr)
		}
		return
	}
	if drainErr != nil {
		if _, isInt := drainErr.(*moejs.InterruptedError); !isInt {
			r.reportAsyncError(id, drainErr)
		}
	}
}

func (r *Runtime) reportHostDeliveryError(scope *evalScope, id int64, err error) {
	if scope != nil && !scope.outcomeSent.Load() && scope.commitRuntimeError != nil {
		scope.commitRuntimeError(err)
	} else if r.onConsole != nil && !r.loop.IsClosing() {
		r.onConsole(ConsoleEntry{
			Level: "error", Scope: id, Background: true,
			Message: "host delivery failed: " + r.mapRuntimeError("<host>", err).Error(),
		})
	}
}
