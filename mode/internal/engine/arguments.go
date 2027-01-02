package engine

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/MoeForge/moejs"
	moejsengine "github.com/MoeForge/moejs/engine"
)

// --- JS -> Go argument extraction & validation ---

const (
	maxArgumentBytes     = 512
	maxArgumentHintBytes = 384
)

type jsExtractState struct {
	realm       *moejs.Realm
	objectProto *moejs.Object
	limits      InputLimits
	usedBytes   int
	visiting    map[*moejs.Object]struct{}
}

func (s *jsExtractState) fail(cause error, path valuePath, msg string) error {
	return &InputError{
		Category: ErrInvalidArgument,
		Cause:    cause,
		Path:     string(path),
		Message:  msg,
	}
}

func (s *jsExtractState) getterFail(err error, path valuePath) error {
	if ex, ok := err.(*moejs.Exception); ok && ex.Name() == "RangeError" &&
		strings.Contains(ex.Message(), "call stack") {
		return s.fail(ErrUnsupportedType, path, "stack overflow reading argument property; pass plain JSON data")
	}
	return s.fail(ErrUnsupportedType, path, "failed reading argument property; pass plain JSON data")
}

// Keep the full path on InputError for the host. Object keys in JS arguments
// may themselves be private paths or credentials, so only show indices in JS.
func argumentMessage(err error) string {
	if err == nil {
		return ""
	}
	// An outer error may already have redacted the message (for example,
	// when forwarding another session's failure). Only shorten paths in
	// its public text. Never rebuild the message from the private cause.
	return hideArgumentPaths(err.Error(), err, make(map[string]int))
}

// errors.As stops at the first match, but joined errors may display several
// private paths. Strip each one without formatting the underlying errors.
func hideArgumentPaths(msg string, err error, covered map[string]int) string {
	for err != nil {
		switch e := err.(type) {
		case *InputError:
			if e == nil || e.Path == "" {
				return msg
			}
			indices, _, private := strings.Cut(e.Path, ".")
			prefix := e.Path + ": "
			if private {
				// ReplaceAll handles repeated paths in one pass. Account
				// for each match just once across the joined errors.
				if covered[prefix] > 0 {
					covered[prefix]--
					return msg
				}
				n := strings.Count(msg, prefix)
				if n == 0 {
					// A redactor may have changed part of the path. Keys
					// can contain ": " and newlines, so don't guess its end.
					return "invalid argument (input path omitted)"
				}
				if n > 1 {
					covered[prefix] = n - 1
				}
			}
			return strings.ReplaceAll(msg, prefix, trimToUTF8Bytes(indices, 64)+": ")
		case *moejs.Exception, *exceptionCause, *hostErrorBranch:
			return msg
		case interface{ Unwrap() []error }:
			for _, child := range e.Unwrap() {
				msg = hideArgumentPaths(msg, child, covered)
			}
			return msg
		default:
			err = errors.Unwrap(err)
		}
	}
	return msg
}

// BoundArgumentDiagnostic applies the budget after whole-message redaction.
// Never splice unredacted text back in, even when the hint itself expanded.
func BoundArgumentDiagnostic(original, redacted string) string {
	if (!strings.HasPrefix(original, "TypeError: host function ") && !strings.HasPrefix(original, "GoError: host function ")) ||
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
	if hint == "" || len(hint) > maxArgumentHintBytes {
		// A replacement can consume the whole hint budget before the call.
		hint = ""
		if i := strings.LastIndex(redacted, " help("); i >= 0 {
			call := redacted[i+1:]
			if strings.HasPrefix(call, "help()") {
				hint = " (help())"
			} else if len(call) <= maxArgumentHintBytes {
				hint = " (" + call
			}
		}
	}
	return trimToUTF8Bytes(body, maxArgumentBytes-len(hint)-len("…")) + "…" + hint
}

// Reserve space for the longer error prefix and the complete help call.
// Redact unquoted fields first so escaping or clipping cannot split a secret.
func (r *Runtime) argumentDiagnostic(fn *HostFunc, name, action string, err error, obj *moejs.Object) string {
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

// extractJSArgs validates and converts JS call arguments into plain JSON-safe Go values.
// A *moejs.InterruptedError raised inside a getter propagates unmodified so turn
// interruption or exit() is never masked as an argument error.
func extractJSArgs(vm *moejs.Runtime, objectProto *moejs.Object, rawArgs []moejs.Value, limits InputLimits) ([]any, error) {
	if len(rawArgs) == 0 {
		return []any{}, nil
	}
	norm := limits.normalize()
	// Fast path for primitive-only arguments: avoids jsExtractState / valuePath
	// setup and boxes small safe integers without heap allocation.
	hasObject := false
	for _, a := range rawArgs {
		if a.IsObject() {
			hasObject = true
			break
		}
	}
	if !hasObject {
		out := make([]any, len(rawArgs))
		usedBytes := 0
		maxBytes := norm.MaxBytes
		for i, arg := range rawArgs {
			switch arg.Type() {
			case moejsengine.TypeNumber:
				num := arg.AsNumber()
				if math.IsNaN(num) || math.IsInf(num, 0) {
					goto slowPath
				}
				if math.Trunc(num) == num {
					const maxUnsafeIntFloat = float64(int64(1) << 53)
					if num >= maxUnsafeIntFloat || num <= -maxUnsafeIntFloat || num > float64(MaxSafeInteger) || num < float64(MinSafeInteger) {
						goto slowPath
					}
					iv := int64(num)
					if iv > MaxSafeInteger || iv < MinSafeInteger || float64(iv) != num {
						goto slowPath
					}
					cost := integerBytes(iv)
					if maxBytes >= 0 && usedBytes > maxBytes-cost {
						goto slowPath
					}
					usedBytes += cost
					out[i] = boxInt64(iv)
				} else {
					cost := floatBytes(num)
					if maxBytes >= 0 && usedBytes > maxBytes-cost {
						goto slowPath
					}
					usedBytes += cost
					out[i] = num
				}
			case moejsengine.TypeString:
				jsStr := arg.AsString()
				if maxBytes >= 0 {
					minBytes := jsStr.Len() + 2
					if minBytes < 0 || usedBytes > maxBytes-minBytes {
						goto slowPath
					}
				}
				str := jsStr.GoString()
				cost := len(str) + 2
				if maxBytes >= 0 && usedBytes > maxBytes-cost {
					goto slowPath
				}
				usedBytes += cost
				out[i] = str
			case moejsengine.TypeBoolean:
				b := arg.AsBool()
				cost := 5
				if b {
					cost = 4
				}
				if maxBytes >= 0 && usedBytes > maxBytes-cost {
					goto slowPath
				}
				usedBytes += cost
				out[i] = b
			case moejsengine.TypeNull:
				if maxBytes >= 0 && usedBytes > maxBytes-4 {
					goto slowPath
				}
				usedBytes += 4
				out[i] = nil
			default:
				goto slowPath
			}
		}
		return out, nil
	}

slowPath:
	realm := vm.Realm()
	if objectProto == nil {
		objectProto = realm.ObjectPrototype
	}
	st := jsExtractState{
		realm:       realm,
		objectProto: objectProto,
		limits:      norm,
	}
	var pathBuf [64]byte
	root := append(valuePath(pathBuf[:0]), "arg"...)
	out := make([]any, len(rawArgs))
	for i, arg := range rawArgs {
		val, err := st.extract(arg, 0, root.index(i))
		if err != nil {
			return nil, err
		}
		out[i] = val
	}
	return out, nil
}

func (s *jsExtractState) ensureVisiting() map[*moejs.Object]struct{} {
	if s.visiting == nil {
		s.visiting = make(map[*moejs.Object]struct{})
	}
	return s.visiting
}

func (s *jsExtractState) extract(v moejs.Value, depth int, path valuePath) (any, error) {
	switch v.Type() {
	case moejsengine.TypeUndefined, moejsengine.TypeHole:
		return nil, s.fail(
			ErrUnsupportedType,
			path,
			"undefined is not a valid JSON argument; pass null or omit optional fields",
		)

	case moejsengine.TypeNull:
		if err := s.addBytes(4, path); err != nil {
			return nil, err
		}
		return nil, nil

	case moejsengine.TypeBigInt:
		return nil, s.fail(
			ErrUnsafeInteger,
			path,
			"BigInt arguments are not supported; pass large integers as strings",
		)

	case moejsengine.TypeSymbol:
		return nil, s.fail(ErrUnsupportedType, path, "Symbol is not a valid JSON argument")

	case moejsengine.TypeBoolean:
		b := v.AsBool()
		cost := 5
		if b {
			cost = 4
		}
		if err := s.addBytes(cost, path); err != nil {
			return nil, err
		}
		return b, nil

	case moejsengine.TypeString:
		jsStr := v.AsString()
		// Every UTF-16 code unit encodes to at least 1 UTF-8 byte, so check the
		// lower bound before materializing a huge JS string into Go memory.
		if s.limits.MaxBytes >= 0 {
			minBytes := jsStr.Len() + 2
			if minBytes < 0 || s.usedBytes > s.limits.MaxBytes-minBytes {
				return nil, s.fail(
					ErrInputSizeExceeded,
					path,
					fmt.Sprintf("arguments exceed maximum size of %d bytes", s.limits.MaxBytes),
				)
			}
		}
		str := jsStr.GoString()
		if err := s.addBytes(len(str)+2, path); err != nil {
			return nil, err
		}
		return str, nil

	case moejsengine.TypeNumber:
		num := v.AsNumber()
		if math.IsNaN(num) || math.IsInf(num, 0) {
			return nil, s.fail(
				ErrUnsupportedType,
				path,
				fmt.Sprintf("non-finite number %s is not a valid JSON argument", safeValueString(v)),
			)
		}
		if math.Trunc(num) == num {
			const maxUnsafeIntFloat = float64(int64(1) << 53)
			if num >= maxUnsafeIntFloat || num <= -maxUnsafeIntFloat || num > float64(MaxSafeInteger) || num < float64(MinSafeInteger) {
				return nil, s.fail(
					ErrUnsafeInteger,
					path,
					fmt.Sprintf("number %g exceeds JavaScript safe integer range [%d, %d]; pass large integers as strings", num, MinSafeInteger, MaxSafeInteger),
				)
			}
			iv := int64(num)
			if iv > MaxSafeInteger || iv < MinSafeInteger || float64(iv) != num {
				return nil, s.fail(
					ErrUnsafeInteger,
					path,
					fmt.Sprintf("number %g exceeds JavaScript safe integer range [%d, %d]; pass large integers as strings", num, MinSafeInteger, MaxSafeInteger),
				)
			}
			if err := s.addBytes(integerBytes(iv), path); err != nil {
				return nil, err
			}
			return iv, nil
		}
		if err := s.addBytes(floatBytes(num), path); err != nil {
			return nil, err
		}
		return num, nil

	case moejsengine.TypeObject:
		return s.extractObject(v.AsObject(), depth, path)

	default:
		return nil, s.fail(ErrUnsupportedType, path, fmt.Sprintf("unsupported JS argument value %q", safeValueString(v)))
	}
}

func (s *jsExtractState) extractObject(obj *moejs.Object, depth int, path valuePath) (any, error) {
	if obj.IsCallable() {
		return nil, s.fail(ErrUnsupportedType, path, "functions cannot be passed as arguments to host functions")
	}

	// A real Promise cannot cross the JSON boundary. Avoid consulting user
	// properties (including constructor and then) or guessing from its name.
	if obj.Class() == moejsengine.ClassPromise {
		return nil, s.fail(ErrUnsupportedType, path, "Promise is not a JSON argument. Use await on the existing Promise first, or await Promise.all(...) for a list")
	}

	switch obj.Class() {
	case moejsengine.ClassArray:
		if err := s.checkDepth(depth+1, path); err != nil {
			return nil, err
		}
		if err := s.addBytes(2, path); err != nil {
			return nil, err
		}
		if _, seen := s.visiting[obj]; seen {
			return nil, s.fail(ErrUnsupportedType, path, "circular reference detected in array argument")
		}
		visiting := s.ensureVisiting()
		visiting[obj] = struct{}{}
		defer delete(visiting, obj)

		rawLen := int64(obj.ArrayLength())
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
			elemVal, err := obj.GetIndex(s.realm, uint32(i))
			if err != nil {
				if _, isInt := err.(*moejs.InterruptedError); isInt {
					return nil, err
				}
				return nil, s.getterFail(err, childPath)
			}
			elem, err := s.extract(elemVal, depth+1, childPath)
			if err != nil {
				return nil, err
			}
			arr = append(arr, elem)
		}
		return arr, nil

	case moejsengine.ClassObject:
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
		visiting := s.ensureVisiting()
		visiting[obj] = struct{}{}
		defer delete(visiting, obj)

		keys := obj.OwnEnumerableStringKeys()
		res := make(map[string]any, len(keys))
		idx := 0
		for _, k := range keys {
			ks, ok := propKeyToString(k)
			if !ok {
				continue
			}
			sep := 1
			if idx > 0 {
				sep++
			}
			idx++
			childPath := path.field(ks)
			if k.IsString() && hasLoneSurrogate(k.String(), ks) {
				return nil, s.fail(
					ErrUnsupportedType,
					childPath,
					"object property key contains an unpaired UTF-16 surrogate",
				)
			}
			if _, dup := res[ks]; dup {
				return nil, s.fail(
					ErrUnsupportedType,
					childPath,
					"duplicate converted object property key",
				)
			}
			if err := s.addBytes(len(ks)+2+sep, childPath); err != nil {
				return nil, err
			}
			propVal, err := obj.GetProp(s.realm, k)
			if err != nil {
				if _, isInt := err.(*moejs.InterruptedError); isInt {
					return nil, err
				}
				return nil, s.getterFail(err, childPath)
			}
			extracted, err := s.extract(propVal, depth+1, childPath)
			if err != nil {
				return nil, err
			}
			res[ks] = extracted
		}
		return res, nil

	default:
		cls := obj.ClassName()
		if obj.Class() == moejsengine.ClassProxy {
			cls = "Proxy"
		}
		return nil, s.fail(
			ErrUnsupportedType,
			path,
			fmt.Sprintf("unsupported JS object type %q; pass plain JSON objects, arrays, or primitives", cls),
		)
	}
}

func isPlainResultObject(obj, objectProto *moejs.Object) bool {
	if obj == nil || obj.Class() != moejsengine.ClassObject {
		return false
	}
	proto := obj.Proto()
	if proto == nil {
		// Object.create(null) is a plain null-prototype dictionary.
		return true
	}
	return objectProto != nil && proto == objectProto
}
