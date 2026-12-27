// Baseline MoeJS result conversion & bounded preview for Wave 1 (#348).
// TODO(#351): complete full preview sampling, coverage metadata, redaction edge, and preview_* helpers in #351.
package moengine

import (
	"encoding/json"
	"fmt"
	"math"
	"unicode/utf8"

	"github.com/MoeForge/moejs"
	moejsengine "github.com/MoeForge/moejs/engine"
)

const (
	// DefaultMaxResultBytes is the default maximum byte size for serialized JSON
	// results or preview strings returned from a turn (64 KiB).
	DefaultMaxResultBytes = 64 * 1024

	maxResultJSONDepth      = 64
	maxPreviewDepth         = 8
	maxPreviewItems         = 100
	previewSlackBytes       = 64
	previewRedactSlackBytes = 4096
	truncatedResultSuffix   = "... [truncated]"
)

// PreviewCoverage describes samples of the top-level JS value, not upstream input.
type PreviewCoverage struct {
	Kind              string
	Total, Head, Tail int64
	Redacted          bool
}

type importedPreviewLength struct {
	ref   string
	units int64
}

func normalizeMaxResultBytes(n int) int {
	if n <= 0 {
		return DefaultMaxResultBytes
	}
	return n
}

func (r *Runtime) rememberPreviewLength(_ moejs.Value, _ ExecResult) {}

// buildResult converts a JS turn return value into a JSON-safe Go value or a
// deterministic bounded preview string.
func (r *Runtime) buildResult(vm *moejs.Runtime, v moejs.Value) (res ExecResult) {
	maxBytes := normalizeMaxResultBytes(r.maxResultBytes)
	if v.IsHole() {
		return ExecResult{HasResult: false}
	}
	if !r.noResSym.IsUndefined() && sameValue(v, r.noResSym) {
		return ExecResult{HasResult: false}
	}
	if v.IsNull() {
		return ExecResult{HasResult: true, IsNull: true, Value: nil}
	}
	if v.IsUndefined() {
		raw := "undefined"
		if r.redact != nil {
			raw = r.redact(raw)
		}
		preview, trunc := truncateUTF8(raw, maxBytes)
		return ExecResult{
			HasResult: true,
			IsUndef:   true,
			Value:     preview,
			Preview:   true,
			Truncated: trunc,
		}
	}

	st := jsonResultState{
		realm:    vm.Realm(),
		maxBytes: maxBytes,
		visiting: make(map[*moejs.Object]struct{}),
	}
	if val, ok := st.convert(v, 0); ok {
		if r.redact != nil {
			val = redactGoValue(val, r.redact)
		}
		if encoded, err := json.Marshal(val); err == nil {
			if len(encoded) <= maxBytes {
				return ExecResult{HasResult: true, Value: val}
			}
			preview, _ := truncateUTF8(string(encoded), maxBytes)
			return ExecResult{HasResult: true, Value: preview, Preview: true, Truncated: true}
		}
	}

	raw := safeValueString(v)
	if r.redact != nil {
		raw = r.redact(raw)
	}
	preview, trunc := truncateUTF8(raw, maxBytes)
	return ExecResult{
		HasResult: true,
		Value:     preview,
		Preview:   true,
		Truncated: trunc,
	}
}

type jsonResultState struct {
	realm     *moejs.Realm
	maxBytes  int
	usedBytes int
	visiting  map[*moejs.Object]struct{}
}

func (s *jsonResultState) addBytes(n int) bool {
	if n < 0 || s.usedBytes > s.maxBytes-n {
		return false
	}
	s.usedBytes += n
	return true
}

func (s *jsonResultState) convert(v moejs.Value, depth int) (any, bool) {
	if depth > maxResultJSONDepth {
		return nil, false
	}
	switch v.Type() {
	case moejsengine.TypeNull:
		if !s.addBytes(4) {
			return nil, false
		}
		return nil, true
	case moejsengine.TypeBoolean:
		n := 5
		if v.AsBool() {
			n = 4
		}
		if !s.addBytes(n) {
			return nil, false
		}
		return v.AsBool(), true
	case moejsengine.TypeNumber:
		f := v.AsNumber()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, false
		}
		if math.Trunc(f) == f && f >= float64(MinSafeInteger) && f <= float64(MaxSafeInteger) && !(f == 0 && math.Signbit(f)) {
			i := int64(f)
			if !s.addBytes(integerBytes(i)) {
				return nil, false
			}
			return i, true
		}
		if !s.addBytes(floatBytes(f)) {
			return nil, false
		}
		return f, true
	case moejsengine.TypeString:
		str := v.AsString().GoString()
		if !s.addBytes(len(str) + 2) {
			return nil, false
		}
		return str, true
	case moejsengine.TypeObject:
		obj := v.AsObject()
		if isJSProxy(obj) {
			return nil, false
		}
		if _, seen := s.visiting[obj]; seen {
			return nil, false
		}
		s.visiting[obj] = struct{}{}
		defer delete(s.visiting, obj)

		switch obj.Class() {
		case moejsengine.ClassArray:
			n := int(obj.ArrayLength())
			if !s.addBytes(2) {
				return nil, false
			}
			out := make([]any, n)
			for i := range n {
				if i > 0 && !s.addBytes(1) {
					return nil, false
				}
				elem, err := obj.GetIndex(s.realm, uint32(i))
				if err != nil {
					return nil, false
				}
				val, ok := s.convert(elem, depth+1)
				if !ok {
					return nil, false
				}
				out[i] = val
			}
			return out, true
		case moejsengine.ClassObject:
			if !isPlainObject(s.realm, obj) {
				return nil, false
			}
			if !s.addBytes(2) {
				return nil, false
			}
			keys := obj.OwnEnumerableStringKeys()
			out := make(map[string]any, len(keys))
			for idx, k := range keys {
				ks, ok := propKeyToString(k)
				if !ok {
					continue
				}
				if idx > 0 && !s.addBytes(1) {
					return nil, false
				}
				if !s.addBytes(len(ks) + 3) {
					return nil, false
				}
				desc, has := obj.GetOwnProperty(k)
				if !has || desc.IsAccessorDescriptor() {
					return nil, false
				}
				val, ok := s.convert(desc.Value, depth+1)
				if !ok {
					return nil, false
				}
				out[ks] = val
			}
			return out, true
		default:
			return nil, false
		}
	default:
		return nil, false
	}
}

func redactGoValue(val any, redact func(string) string) any {
	switch v := val.(type) {
	case string:
		return redact(v)
	case []any:
		for i, elem := range v {
			v[i] = redactGoValue(elem, redact)
		}
		return v
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, elem := range v {
			out[redact(k)] = redactGoValue(elem, redact)
		}
		return out
	default:
		return val
	}
}

func truncateUTF8(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s, false
	}
	suffix := truncatedResultSuffix
	if maxBytes <= len(suffix) {
		return trimToUTF8Bytes(s, maxBytes), true
	}
	cut := maxBytes - len(suffix)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return fmt.Sprintf("%s%s", s[:cut], suffix), true
}
