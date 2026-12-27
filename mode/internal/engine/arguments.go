package engine

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"

	"github.com/dop251/goja"
)

// --- JS -> Go argument extraction & validation ---

type jsExtractState struct {
	objectProto *goja.Object
	limits      InputLimits
	usedBytes   int
	visiting    map[*goja.Object]struct{}
}

func (s *jsExtractState) fail(cause error, path valuePath, msg string) error {
	return &InputError{
		Category: ErrInvalidArgument,
		Cause:    cause,
		Path:     string(path),
		Message:  msg,
	}
}

// Keep the full path on InputError for the host. Object keys in JS arguments
// may themselves be private paths or credentials, so only show indices in JS.
func argumentMessage(err error) string {
	// An outer error may already have redacted the message (for example,
	// when forwarding another session's failure). Only shorten paths in
	// its public text. Never rebuild the message from the private cause.
	return hideArgumentPaths(err.Error(), err)
}

// errors.As stops at the first match, but joined errors may display several
// private paths. Strip each one without formatting the underlying errors.
func hideArgumentPaths(msg string, err error) string {
	for err != nil {
		switch e := err.(type) {
		case *InputError:
			if e != nil && e.Path != "" {
				indices, _, private := strings.Cut(e.Path, ".")
				prefix := e.Path + ": "
				if private && !strings.Contains(msg, prefix) {
					// An upstream redactor may have changed part of the path.
					// Keys can contain ": " and newlines, so guessing the end
					// of the path could publish the rest of a private key.
					return "invalid argument (input path omitted)"
				}
				msg = strings.ReplaceAll(msg, prefix, trimToUTF8Bytes(indices, 64)+": ")
			}
			return msg
		case *goja.Exception, *exceptionCause, *hostExceptionBranch:
			return msg
		case interface{ Unwrap() []error }:
			for _, child := range e.Unwrap() {
				msg = hideArgumentPaths(msg, child)
			}
			return msg
		default:
			err = errors.Unwrap(err)
		}
	}
	return msg
}

// Goja makes the GoError's value and its exported methods callable from JS.
// Only restore the cause on the Go side, never via a JS-visible Unwrap.
type argumentFailure struct {
	message string
	cause   error
}

func (e *argumentFailure) Error() string { return e.message }

const maxArgumentBytes = 512

// BoundArgumentDiagnostic applies the budget after whole-message redaction.
// Never splice unredacted text back in, even when the hint itself expanded.
func BoundArgumentDiagnostic(original, redacted string) string {
	if !(strings.HasPrefix(original, "TypeError: host function ") || strings.HasPrefix(original, "GoError: host function ")) ||
		!strings.Contains(original, " (hint: ") {
		return redacted
	}
	redacted = strings.ToValidUTF8(redacted, "\uFFFD")
	if len(redacted) <= maxArgumentBytes {
		return redacted
	}
	const label = " (hint: "
	body, hint := redacted, ""
	if i := strings.LastIndex(redacted, label); i >= 0 {
		body, hint = redacted[:i], redacted[i:]
	}
	if hint == "" || len(hint) > maxHintBytes {
		// A replacement can consume the whole hint budget before the call.
		hint = ""
		if i := strings.LastIndex(redacted, " help("); i >= 0 {
			call := redacted[i+1:]
			if strings.HasPrefix(call, "help()") {
				hint = " (help())"
			} else if len(call) <= maxHintBytes {
				hint = " (" + call
			}
		}
	}
	return trimToUTF8Bytes(body, maxArgumentBytes-len(hint)-len("…")) + "…" + hint
}

// Reserve space for Goja's longer error prefix and the complete help call.
// Redact unquoted fields first so escaping or clipping cannot split a secret.
func (r *Runtime) argumentDiagnostic(fn *HostFunc, name, action string, err error, obj *goja.Object) string {
	const budget = maxArgumentBytes - len("TypeError: ")
	body := argumentMessage(err)
	if r.redact != nil {
		name = r.redact(name)
		body = r.redact(body)
	}
	hint := r.argumentHint(fn, name, obj)
	name, _ = truncateUTF8(strings.ToValidUTF8(name, "\uFFFD"), 96)
	quoted := strconv.Quote(name)
	// Escape sequences can expand even a short name beyond its share.
	if len(quoted) > 128 {
		quoted = strconv.Quote(trimToUTF8Bytes(name, 24) + "…")
	}
	prefix := "host function " + quoted + " " + action + ": "
	body, _ = truncateUTF8(strings.ToValidUTF8(body, "\uFFFD"), budget-len(prefix)-len(hint))
	return prefix + body + hint
}

func (s *jsExtractState) addBytes(n int, path valuePath) error {
	if s.limits.MaxBytes < 0 {
		return nil
	}
	if n < 0 || s.usedBytes > s.limits.MaxBytes-n {
		return s.fail(
			ErrInputSizeExceeded,
			path,
			fmt.Sprintf("arguments exceed maximum size of %d bytes", s.limits.MaxBytes),
		)
	}
	s.usedBytes += n
	return nil
}

func (s *jsExtractState) checkDepth(depth int, path valuePath) error {
	if s.limits.MaxDepth < 0 {
		return nil
	}
	if depth > s.limits.MaxDepth {
		return s.fail(
			ErrInputDepthExceeded,
			path,
			fmt.Sprintf("argument nesting depth %d exceeds maximum depth of %d", depth, s.limits.MaxDepth),
		)
	}
	return nil
}

func extractJSArgs(vm *goja.Runtime, objectProto *goja.Object, rawArgs []goja.Value, limits InputLimits) (out []any, err error) {
	if len(rawArgs) == 0 {
		return []any{}, nil
	}
	st := &jsExtractState{
		objectProto: objectProto,
		limits:      limits.normalize(),
		visiting:    make(map[*goja.Object]struct{}),
	}
	root := rootValuePath("arg")
	out = make([]any, len(rawArgs))
	// Let goja unwind a throwing getter or Proxy trap before constructing
	// the TypeError. A bare Go recover can leave the VM in the getter's frame.
	var path valuePath
	// Try restores the caller's frame but re-panics on stack overflow. If
	// this escapes an await continuation, the turn can lose its settlement.
	// Leave interrupts and other panics to the normal runtime handling.
	defer func() {
		if rec := recover(); rec != nil {
			if _, ok := rec.(*goja.StackOverflowError); !ok {
				panic(rec)
			}
			out = nil
			err = st.fail(ErrUnsupportedType, path, "stack overflow reading argument property; pass plain JSON data")
		}
	}()
	if ex := vm.Try(func() {
		for i, arg := range rawArgs {
			path = root.index(i)
			out[i], err = st.extract(arg, 0, path)
			if err != nil {
				return
			}
		}
	}); ex != nil {
		return nil, st.fail(ErrUnsupportedType, path, "failed reading argument property; pass plain JSON data")
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *jsExtractState) extract(v goja.Value, depth int, path valuePath) (any, error) {
	if v == nil || goja.IsUndefined(v) {
		return nil, s.fail(
			ErrUnsupportedType,
			path,
			"undefined is not a valid JSON argument; pass null or omit optional fields",
		)
	}
	if goja.IsNull(v) {
		if err := s.addBytes(4, path); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if goja.IsBigInt(v) {
		return nil, s.fail(
			ErrUnsafeInteger,
			path,
			"BigInt arguments are not supported; pass large integers as strings",
		)
	}
	if _, isSym := v.(*goja.Symbol); isSym {
		return nil, s.fail(ErrUnsupportedType, path, "Symbol is not a valid JSON argument")
	}

	if obj, isObj := v.(*goja.Object); isObj {
		return s.extractObject(obj, depth, path)
	}

	if goja.IsString(v) {
		str := v.String()
		if err := s.addBytes(len(str)+2, path); err != nil {
			return nil, err
		}
		return str, nil
	}

	if goja.IsNumber(v) {
		if goja.IsNaN(v) || goja.IsInfinity(v) {
			return nil, s.fail(
				ErrUnsupportedType,
				path,
				fmt.Sprintf("non-finite number %s is not a valid JSON argument", safeValueString(v)),
			)
		}
		exported := v.Export()
		switch num := exported.(type) {
		case int64:
			if num < MinSafeInteger || num > MaxSafeInteger {
				return nil, s.fail(
					ErrUnsafeInteger,
					path,
					fmt.Sprintf("integer %d exceeds JavaScript safe integer range [%d, %d]; pass large integers as strings", num, MinSafeInteger, MaxSafeInteger),
				)
			}
			if err := s.addBytes(integerBytes(num), path); err != nil {
				return nil, err
			}
			return num, nil
		case float64:
			if math.IsNaN(num) || math.IsInf(num, 0) {
				return nil, s.fail(
					ErrUnsupportedType,
					path,
					fmt.Sprintf("non-finite number %v is not a valid JSON argument", num),
				)
			}
			if math.Trunc(num) == num {
				if num > float64(MaxSafeInteger) || num < float64(MinSafeInteger) {
					return nil, s.fail(
						ErrUnsafeInteger,
						path,
						fmt.Sprintf("number %g exceeds JavaScript safe integer range [%d, %d]; pass large integers as strings", num, MinSafeInteger, MaxSafeInteger),
					)
				}
				iv := int64(num)
				if err := s.addBytes(integerBytes(iv), path); err != nil {
					return nil, err
				}
				return iv, nil
			}
			if err := s.addBytes(floatBytes(num), path); err != nil {
				return nil, err
			}
			return num, nil
		default:
			return nil, s.fail(ErrUnsupportedType, path, fmt.Sprintf("unsupported numeric value %T", exported))
		}
	}

	if b, ok := v.Export().(bool); ok {
		cost := 5
		if b {
			cost = 4
		}
		if err := s.addBytes(cost, path); err != nil {
			return nil, err
		}
		return b, nil
	}

	return nil, s.fail(ErrUnsupportedType, path, fmt.Sprintf("unsupported JS argument value %q", safeValueString(v)))
}

func (s *jsExtractState) extractObject(obj *goja.Object, depth int, path valuePath) (any, error) {
	if _, isFn := goja.AssertFunction(obj); isFn {
		return nil, s.fail(ErrUnsupportedType, path, "functions cannot be passed as arguments to host functions")
	}

	// A real Promise cannot cross the JSON boundary. Avoid consulting user
	// properties (including constructor and then) or guessing from its name.
	if obj.ExportType() == reflect.TypeFor[*goja.Promise]() {
		return nil, s.fail(ErrUnsupportedType, path, "Promise is not a JSON argument. Use await on the existing Promise first, or await Promise.all(...) for a list")
	}

	cls := obj.ClassName()
	switch cls {
	case "Array":
		if err := s.checkDepth(depth+1, path); err != nil {
			return nil, err
		}
		if err := s.addBytes(2, path); err != nil {
			return nil, err
		}
		if _, seen := s.visiting[obj]; seen {
			return nil, s.fail(ErrUnsupportedType, path, "circular reference detected in array argument")
		}
		s.visiting[obj] = struct{}{}
		defer delete(s.visiting, obj)

		rawLen := obj.Get("length").ToInteger()
		if rawLen < 0 || (s.limits.MaxBytes > 0 && rawLen > int64(s.limits.MaxBytes)) {
			return nil, s.fail(
				ErrInputSizeExceeded,
				path,
				fmt.Sprintf("array length %d exceeds maximum size budget of %d bytes", rawLen, s.limits.MaxBytes),
			)
		}
		n := int(rawLen)
		arr := make([]any, 0, min(n, 256))
		for i := range n {
			childPath := path.index(i)
			if i > 0 {
				if err := s.addBytes(1, childPath); err != nil {
					return nil, err
				}
			}
			elemVal := obj.Get(strconv.Itoa(i))
			elem, err := s.extract(elemVal, depth+1, childPath)
			if err != nil {
				return nil, err
			}
			arr = append(arr, elem)
		}
		return arr, nil

	case "Object":
		if !isPlainResultObject(obj, s.objectProto) {
			return nil, s.fail(
				ErrUnsupportedType,
				path,
				"unsupported non-plain JS object; pass plain JSON objects, arrays, or primitives",
			)
		}
		if err := s.checkDepth(depth+1, path); err != nil {
			return nil, err
		}
		if err := s.addBytes(2, path); err != nil {
			return nil, err
		}
		if _, seen := s.visiting[obj]; seen {
			return nil, s.fail(ErrUnsupportedType, path, "circular reference detected in object argument")
		}
		s.visiting[obj] = struct{}{}
		defer delete(s.visiting, obj)

		keys := obj.Keys()
		res := make(map[string]any, len(keys))
		for i, k := range keys {
			sep := 1
			if i > 0 {
				sep++
			}
			childPath := path.field(k)
			if err := s.addBytes(len(k)+2+sep, childPath); err != nil {
				return nil, err
			}
			propVal := obj.Get(k)
			extracted, err := s.extract(propVal, depth+1, childPath)
			if err != nil {
				return nil, err
			}
			res[k] = extracted
		}
		return res, nil

	default:
		return nil, s.fail(
			ErrUnsupportedType,
			path,
			fmt.Sprintf("unsupported JS object type %q; pass plain JSON objects, arrays, or primitives", cls),
		)
	}
}

func isPlainResultObject(obj, objectProto *goja.Object) bool {
	if obj == nil {
		return false
	}
	if et := obj.ExportType(); et != nil {
		// Reject exotic goja runtime objects such as *goja.Promise even if their prototype was altered.
		if et == reflect.TypeFor[*goja.Promise]() {
			return false
		}
	}
	proto := obj.Prototype()
	if proto == nil {
		// Object.create(null) is a plain null-prototype dictionary.
		return true
	}
	if objectProto != nil && proto.SameAs(objectProto) {
		return true
	}
	return false
}

func describeJSObject(obj *goja.Object) string {
	if obj == nil {
		return "Object"
	}
	if ctor, ok := safeGetProp(obj, "constructor"); ok && ctor != nil && !goja.IsUndefined(ctor) && !goja.IsNull(ctor) {
		if ctorObj, ok := ctor.(*goja.Object); ok {
			if nameVal, ok := safeGetProp(ctorObj, "name"); ok && nameVal != nil && goja.IsString(nameVal) && nameVal.String() != "" {
				return nameVal.String()
			}
		}
	}
	return obj.ClassName()
}

func safeGetPropErr(obj *goja.Object, name string) (val goja.Value, err error) {
	if obj == nil {
		return nil, errors.New("nil object")
	}
	defer func() {
		if rec := recover(); rec != nil {
			repanicInterrupt(rec)
			val = nil
			if e, ok := rec.(error); ok {
				err = e
				return
			}
			err = fmt.Errorf("%v", rec)
		}
	}()
	return obj.Get(name), nil
}

func safeObjectKeys(obj *goja.Object) (keys []string, err error) {
	if obj == nil {
		return nil, errors.New("nil object")
	}
	defer func() {
		if rec := recover(); rec != nil {
			repanicInterrupt(rec)
			keys = nil
			if e, ok := rec.(error); ok {
				err = e
				return
			}
			err = fmt.Errorf("%v", rec)
		}
	}()
	return obj.Keys(), nil
}
