// Baseline MoeJS host function argument extraction for Wave 1 (#348).
// TODO(#349): complete full JS->Go argument extraction, path redaction, and diagnostic bounding in #349.
package moengine

import (
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/MoeForge/moejs"
	moejsengine "github.com/MoeForge/moejs/engine"
)

const (
	maxArgumentBytes = 512
	maxHintBytes     = 192
)

func argumentMessage(err error) string {
	if err == nil {
		return ""
	}
	return hideArgumentPaths(err.Error(), err, make(map[string]int))
}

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
				if covered[prefix] > 0 {
					covered[prefix]--
					return msg
				}
				n := strings.Count(msg, prefix)
				if n == 0 {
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

type jsExtractState struct {
	realm     *moejs.Realm
	limits    InputLimits
	usedBytes int
	visiting  map[*moejs.Object]struct{}
}

func extractHostArgs(r *moejs.Realm, args []moejs.Value, limits InputLimits) ([]any, error) {
	st := &jsExtractState{
		realm:    r,
		limits:   limits.normalize(),
		visiting: make(map[*moejs.Object]struct{}),
	}
	out := make([]any, len(args))
	for i, arg := range args {
		val, err := st.extract(arg, 0, rootValuePath(fmt.Sprintf("arg[%d]", i)))
		if err != nil {
			return nil, err
		}
		out[i] = val
	}
	return out, nil
}

func (s *jsExtractState) fail(cause error, path valuePath, msg string) error {
	return &InputError{
		Category: ErrInvalidArgument,
		Cause:    cause,
		Path:     string(path),
		Message:  msg,
	}
}

func (s *jsExtractState) addBytes(n int, path valuePath) error {
	if s.limits.MaxBytes < 0 {
		return nil
	}
	if n < 0 || s.usedBytes > s.limits.MaxBytes-n {
		return s.fail(ErrInputSizeExceeded, path, fmt.Sprintf("argument exceeds maximum size of %d bytes", s.limits.MaxBytes))
	}
	s.usedBytes += n
	return nil
}

func (s *jsExtractState) extract(v moejs.Value, depth int, path valuePath) (any, error) {
	switch v.Type() {
	case moejsengine.TypeUndefined, moejsengine.TypeNull, moejsengine.TypeHole:
		if err := s.addBytes(4, path); err != nil {
			return nil, err
		}
		return nil, nil
	case moejsengine.TypeBoolean:
		if err := s.addBytes(5, path); err != nil {
			return nil, err
		}
		return v.AsBool(), nil
	case moejsengine.TypeNumber:
		f := v.AsNumber()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, s.fail(ErrUnsupportedType, path, "non-finite number is not supported")
		}
		if math.Trunc(f) == f && f >= float64(MinSafeInteger) && f <= float64(MaxSafeInteger) && !(f == 0 && math.Signbit(f)) {
			i := int64(f)
			if err := s.addBytes(integerBytes(i), path); err != nil {
				return nil, err
			}
			return i, nil
		}
		if err := s.addBytes(floatBytes(f), path); err != nil {
			return nil, err
		}
		return f, nil
	case moejsengine.TypeString:
		str := v.AsString().GoString()
		if err := s.addBytes(len(str)+2, path); err != nil {
			return nil, err
		}
		return str, nil
	case moejsengine.TypeObject:
		obj := v.AsObject()
		if s.limits.MaxDepth >= 0 && depth+1 > s.limits.MaxDepth {
			return nil, s.fail(ErrInputDepthExceeded, path, fmt.Sprintf("nesting depth exceeds maximum %d", s.limits.MaxDepth))
		}
		if _, seen := s.visiting[obj]; seen {
			return nil, s.fail(ErrUnsupportedType, path, "circular reference is not supported")
		}
		s.visiting[obj] = struct{}{}
		defer delete(s.visiting, obj)

		if obj.Class() == moejsengine.ClassArray {
			n := int(obj.ArrayLength())
			if err := s.addBytes(2, path); err != nil {
				return nil, err
			}
			arr := make([]any, n)
			for i := range n {
				elem, err := obj.GetIndex(s.realm, uint32(i))
				if err != nil {
					return nil, err
				}
				val, err := s.extract(elem, depth+1, path.index(i))
				if err != nil {
					return nil, err
				}
				arr[i] = val
			}
			return arr, nil
		}
		if !isPlainObject(s.realm, obj) {
			return nil, s.fail(ErrUnsupportedType, path, fmt.Sprintf("unsupported JS object type %s", obj.ClassName()))
		}
		if err := s.addBytes(2, path); err != nil {
			return nil, err
		}
		keys := obj.OwnEnumerableStringKeys()
		m := make(map[string]any, len(keys))
		for _, k := range keys {
			ks, ok := propKeyToString(k)
			if !ok {
				continue
			}
			if err := s.addBytes(len(ks)+4, path); err != nil {
				return nil, err
			}
			propVal, err := obj.GetProp(s.realm, k)
			if err != nil {
				return nil, err
			}
			val, err := s.extract(propVal, depth+1, path.field(ks))
			if err != nil {
				return nil, err
			}
			m[ks] = val
		}
		return m, nil
	default:
		return nil, s.fail(ErrUnsupportedType, path, "unsupported JS argument type")
	}
}
