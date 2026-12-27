package moengine

import (
	"errors"
	"fmt"
	"math"

	"github.com/MoeForge/moejs"
	moejsengine "github.com/MoeForge/moejs/engine"
)

// Property attribute helper builders using MoeJS's public PropertyDescriptor API
// so no file in package moengine depends on unexported engine bit masks.
func makeDataDesc(val moejs.Value, writable, enumerable, configurable bool) moejsengine.PropertyDescriptor {
	var d moejsengine.PropertyDescriptor
	d.SetValue(val)
	d.SetWritable(writable)
	d.SetEnumerable(enumerable)
	d.SetConfigurable(configurable)
	return d
}

func makeAccessorDesc(getter, setter *moejs.Object, enumerable, configurable bool) moejsengine.PropertyDescriptor {
	var d moejsengine.PropertyDescriptor
	if getter != nil {
		d.SetGet(moejsengine.ObjectValue(getter))
	} else {
		d.SetGet(moejs.Undefined())
	}
	if setter != nil {
		d.SetSet(moejsengine.ObjectValue(setter))
	} else {
		d.SetSet(moejs.Undefined())
	}
	d.SetEnumerable(enumerable)
	d.SetConfigurable(configurable)
	return d
}

// defineDataProp defines an own data property on obj with explicit attributes.
func defineDataProp(r *moejs.Realm, obj *moejs.Object, name string, val moejs.Value, writable, enumerable, configurable bool) error {
	if obj == nil {
		return errors.New("moengine: nil target object")
	}
	return obj.DefinePropertyOrThrow(r, r.KeyFromGoString(name), makeDataDesc(val, writable, enumerable, configurable))
}

// defineDataPropKey defines an own data property by PropertyKey.
func defineDataPropKey(r *moejs.Realm, obj *moejs.Object, key moejsengine.PropertyKey, val moejs.Value, writable, enumerable, configurable bool) error {
	if obj == nil {
		return errors.New("moengine: nil target object")
	}
	return obj.DefinePropertyOrThrow(r, key, makeDataDesc(val, writable, enumerable, configurable))
}

// defineAccessorProp defines an own accessor property on obj with explicit attributes.
func defineAccessorProp(r *moejs.Realm, obj *moejs.Object, name string, getter, setter *moejs.Object, enumerable, configurable bool) error {
	if obj == nil {
		return errors.New("moengine: nil target object")
	}
	return obj.DefinePropertyOrThrow(r, r.KeyFromGoString(name), makeAccessorDesc(getter, setter, enumerable, configurable))
}

// defineGlobalProp installs a writable, configurable, non-enumerable global property
// (matching vm.Set semantics on the global object).
func defineGlobalProp(r *moejs.Realm, name string, val moejs.Value) error {
	return r.Global.SetProp(r, r.KeyFromGoString(name), val)
}

// getGlobal reads a property from the realm's global object without throwing on missing keys.
func getGlobal(r *moejs.Realm, name string) moejs.Value {
	v, err := r.Global.GetProp(r, r.KeyFromGoString(name))
	if err != nil {
		return moejs.Undefined()
	}
	return v
}

// getProp reads a property from obj, returning any JS error or interrupt.
func getProp(r *moejs.Realm, obj *moejs.Object, name string) (moejs.Value, error) {
	if obj == nil {
		return moejs.Undefined(), nil
	}
	return obj.GetProp(r, r.KeyFromGoString(name))
}

// safeGetProp reads a property from obj without returning an error unless interrupted.
// Returns (val, true) on success, or (Undefined, false) if a getter/trap threw.
// If an *moejs.InterruptedError occurs, it returns (Undefined, false) leaving the
// realm's interrupt pending so the enclosing call observes it.
func safeGetProp(r *moejs.Realm, obj *moejs.Object, name string) (moejs.Value, bool) {
	if obj == nil {
		return moejs.Undefined(), false
	}
	v, err := obj.GetProp(r, r.KeyFromGoString(name))
	if err != nil {
		return moejs.Undefined(), false
	}
	return v, true
}

// setProp assigns a property on obj.
func setProp(r *moejs.Realm, obj *moejs.Object, name string, val moejs.Value) error {
	if obj == nil {
		return errors.New("moengine: nil target object")
	}
	return obj.SetProp(r, r.KeyFromGoString(name), val)
}

// deleteProp deletes an own property from obj.
func deleteProp(r *moejs.Realm, obj *moejs.Object, name string) bool {
	if obj == nil {
		return false
	}
	return obj.Delete(r, r.KeyFromGoString(name))
}

// callJS calls a JS callable through rt.CallFunction (with panic guard and job drain when outermost).
func callJS(rt *moejs.Runtime, fn moejs.Value, this moejs.Value, args ...moejs.Value) (moejs.Value, error) {
	return rt.CallFunction(fn, this, args...)
}

// callObj invokes a callable *moejs.Object directly on r without bypassing HoldJobs.
func callObj(r *moejs.Realm, fn *moejs.Object, this moejs.Value, args ...moejs.Value) (moejs.Value, error) {
	if fn == nil {
		return moejs.Undefined(), moejs.ErrNotCallable
	}
	return r.CallObject(fn, this, args)
}

// makeHostFunc creates a JS host function object on r.
func makeHostFunc(r *moejs.Realm, name string, length int, fn moejs.NativeFunc) *moejs.Object {
	if length < 0 {
		length = 0
	}
	return r.NewHostFunction(moejsengine.FromGoString(name), length, fn)
}

// isJSProxy reports whether obj is a JS Proxy.
func isJSProxy(obj *moejs.Object) bool {
	return obj != nil && obj.Class() == moejsengine.ClassProxy
}

// isCallable reports whether v is a callable JS value.
func isCallable(v moejs.Value) bool {
	return moejsengine.IsCallable(v)
}

// isArray reports whether v is a JS Array object.
func isArray(v moejs.Value) bool {
	return moejsengine.IsArray(v)
}

// isPlainObject reports whether obj is an ordinary JS object whose prototype
// is either nil or the realm's original Object.prototype.
func isPlainObject(r *moejs.Realm, obj *moejs.Object) bool {
	if obj == nil || obj.Class() != moejsengine.ClassObject {
		return false
	}
	proto := obj.Proto()
	return proto == nil || proto == r.ObjectPrototype
}

// nativePromise returns obj if v is a native Promise object, else nil.
func nativePromise(v moejs.Value) *moejs.Object {
	if !v.IsObject() {
		return nil
	}
	o := v.AsObject()
	if o.Class() == moejsengine.ClassPromise {
		return o
	}
	return nil
}

// sameValue implements ECMAScript SameValue.
func sameValue(a, b moejs.Value) bool {
	return moejsengine.SameValue(a, b)
}

// strictEquals implements ECMAScript ===.
func strictEquals(a, b moejs.Value) bool {
	return moejsengine.StrictEquals(a, b)
}

// toBoolean implements ECMAScript ToBoolean (never throws).
func toBoolean(v moejs.Value) bool {
	return moejsengine.ToBoolean(v)
}

// toStringSafe formats a moejs.Value without running user code or panicking.
func toStringSafe(v moejs.Value) string {
	return safeValueString(v)
}

// safeValueString renders v safely without invoking getters, Proxy traps, or throwing toString().
func safeValueString(v moejs.Value) string {
	switch v.Type() {
	case moejsengine.TypeUndefined, moejsengine.TypeHole:
		return "undefined"
	case moejsengine.TypeNull:
		return "null"
	case moejsengine.TypeBoolean:
		if v.AsBool() {
			return "true"
		}
		return "false"
	case moejsengine.TypeNumber:
		return moejsengine.NumberToGoString(v.AsNumber())
	case moejsengine.TypeString:
		return v.AsString().GoString()
	case moejsengine.TypeSymbol:
		return v.String()
	case moejsengine.TypeBigInt:
		return v.AsBigInt().ToString()
	case moejsengine.TypeObject:
		o := v.AsObject()
		if o.Class() == moejsengine.ClassError {
			return (&moejs.Exception{Value: v}).Error()
		}
		if cls := o.ClassName(); cls != "" {
			return "[object " + cls + "]"
		}
		return "[object Object]"
	default:
		return "[unprintable value]"
	}
}

// valueToString tries ECMAScript ToString on r, falling back to safeValueString on error.
func valueToString(r *moejs.Realm, v moejs.Value) (string, error) {
	if v.IsString() {
		return v.AsString().GoString(), nil
	}
	if v.IsUndefined() || v.IsHole() {
		return "undefined", nil
	}
	if v.IsNull() {
		return "null", nil
	}
	if v.IsBool() {
		if v.AsBool() {
			return "true", nil
		}
		return "false", nil
	}
	if v.IsNumber() {
		return moejsengine.NumberToGoString(v.AsNumber()), nil
	}
	s, err := r.ToString(v)
	if err != nil {
		if _, isInt := err.(*moejs.InterruptedError); isInt {
			return "", err
		}
		return safeValueString(v), nil
	}
	return s.GoString(), nil
}

// valueToInt64 extracts an exact int64 from a finite integral JS Number.
func valueToInt64(v moejs.Value) (int64, bool) {
	if !v.IsNumber() {
		return 0, false
	}
	f := v.AsNumber()
	if math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
		return 0, false
	}
	if f < float64(MinSafeInteger) || f > float64(MaxSafeInteger) {
		return 0, false
	}
	return int64(f), true
}

// valueToInteger mimics ToIntegerOrInfinity clamped to int64.
func valueToInteger(v moejs.Value) int64 {
	if !v.IsNumber() {
		return 0
	}
	f := v.AsNumber()
	if math.IsNaN(f) || f == 0 {
		return 0
	}
	if math.IsInf(f, 1) || f >= float64(math.MaxInt64) {
		return math.MaxInt64
	}
	if math.IsInf(f, -1) || f <= float64(math.MinInt64) {
		return math.MinInt64
	}
	return int64(math.Trunc(f))
}

// newJSError creates a standard Error object on r.
func newJSError(r *moejs.Realm, msg string) *moejs.Object {
	return r.NewError(moejsengine.KindError, "%s", msg)
}

// newTypeError creates a TypeError object on r.
func newTypeError(r *moejs.Realm, format string, args ...any) *moejs.Object {
	return r.NewError(moejsengine.KindTypeError, format, args...)
}

// newRangeError creates a RangeError object on r.
func newRangeError(r *moejs.Realm, format string, args ...any) *moejs.Object {
	return r.NewError(moejsengine.KindRangeError, format, args...)
}

// throwTypeError returns a thrown TypeError *moejs.Exception for use in NativeFunc returns.
func throwTypeError(r *moejs.Realm, format string, args ...any) error {
	return r.TypeError(format, args...)
}

// throwRangeError returns a thrown RangeError *moejs.Exception for use in NativeFunc returns.
func throwRangeError(r *moejs.Realm, format string, args ...any) error {
	return r.RangeError(format, args...)
}

// wrapGoError converts a Go error into a JS value suitable for throwing or rejecting.
func wrapGoError(r *moejs.Realm, err error) moejs.Value {
	if err == nil {
		return moejs.Undefined()
	}
	if v, ok := r.ThrownValue(err); ok {
		return v
	}
	return moejsengine.ObjectValue(r.NewError(moejsengine.KindError, "%s", err.Error()))
}

// objVal converts an *moejs.Object to moejs.Value (or Undefined if nil).
func objVal(o *moejs.Object) moejs.Value {
	if o == nil {
		return moejs.Undefined()
	}
	return moejsengine.ObjectValue(o)
}

// strVal converts a Go string to a moejs.Value.
func strVal(s string) moejs.Value {
	return moejs.String(s)
}

// propKeyToString extracts a Go string from a string/index PropertyKey.
func propKeyToString(k moejsengine.PropertyKey) (string, bool) {
	if k.IsSymbol() || k.IsPrivate() {
		return "", false
	}
	if k.IsString() {
		return k.String().GoString(), true
	}
	return fmt.Sprintf("%d", k.Index()), true
}
