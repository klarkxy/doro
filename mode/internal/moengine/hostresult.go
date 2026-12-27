// Baseline MoeJS HostResult & hostPromise settlement for Wave 1 (#348).
// TODO(#349): complete full HostResult array property validation and settlement edge cases in #349.
package moengine

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/MoeForge/moejs"
)

// HostResult and *HostResult are optional HostFunc return envelopes.
type HostResult struct {
	Value           any
	ArrayProperties map[string]any
	SourceWarning   *SourceWarning
}

func isArrayIndex(name string) bool {
	n, err := strconv.ParseUint(name, 10, 32)
	return err == nil && n < math.MaxUint32 && strconv.FormatUint(n, 10) == name
}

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
	warning.Source = strings.Clone(warning.Source)
	warning.Reason = strings.Clone(warning.Reason)
	warning.Hint = strings.Clone(warning.Hint)
	return pv, &warning, nil
}

func (r *Runtime) reservedArrayProperty(vm *moejs.Runtime, name string) bool {
	if r.arrayReserved[name] {
		return true
	}
	key := vm.Realm().KeyFromGoString(name)
	for p, depth := r.arrayProto, 0; p != nil; p, depth = p.Proto(), depth+1 {
		if depth >= DefaultMaxInputDepth || isJSProxy(p) {
			return true
		}
		if p.HasOwnProperty(key) {
			return true
		}
	}
	return false
}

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

type hostPromise struct {
	promise *moejs.Object
	resolve func(moejs.Value) error
	reject  func(moejs.Value) error
}

func (r *Runtime) newHostPromise(vm *moejs.Runtime) hostPromise {
	pVal, resolve, reject := vm.NewPromise()
	return hostPromise{
		promise: pVal.AsObject(),
		resolve: resolve,
		reject:  reject,
	}
}

func (r *Runtime) settleHostPromise(vm *moejs.Runtime, scope *evalScope, p hostPromise, value moejs.Value, rejected bool, warning *SourceWarning) {
	id := r.loop.CurrentExecScope()
	var err error
	if rejected {
		err = p.reject(value)
	} else {
		err = p.resolve(value)
	}
	delivered := err == nil
	if !r.loop.finishHostCall(id, delivered) {
		return
	}
	if err != nil {
		r.reportHostDeliveryError(scope, id, err)
		return
	}
	if warning != nil {
		state, res, ok := p.promise.PromiseResult()
		if ok && state == moejs.PromiseFulfilled && sameValue(res, value) {
			r.routeSourceWarning(scope, *warning)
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
