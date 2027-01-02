package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MoeForge/moejs"
	moejsengine "github.com/MoeForge/moejs/engine"
)

var errPreviewStop = errors.New("preview iteration limit reached")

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

func normalizeMaxResultBytes(n int) int {
	if n <= 0 {
		return DefaultMaxResultBytes
	}
	return n
}

func isInterruptedErr(err error) bool {
	if err == nil {
		return false
	}
	var intErr *moejs.InterruptedError
	return errors.As(err, &intErr)
}

func exportJSNumber(f float64) any {
	if math.Trunc(f) == f && f >= float64(MinSafeInteger) && f <= float64(MaxSafeInteger) && !(f == 0 && math.Signbit(f)) {
		return int64(f)
	}
	return f
}

func isPlainSnapshotObject(obj, objectProto *moejs.Object) bool {
	if obj == nil || obj.Class() != moejsengine.ClassObject {
		return false
	}
	proto := obj.Proto()
	if proto == nil {
		return true
	}
	return objectProto != nil && proto == objectProto
}

func isPlainPreviewObject(obj, objectProto *moejs.Object) bool {
	if obj == nil {
		return false
	}
	if obj.Class() == moejsengine.ClassProxy {
		// Treat non-revoked Proxies as eligible for plain-object JSON
		// conversion without invoking their getPrototypeOf trap; any failing
		// ownKeys/get trap or non-JSON field degrades cleanly to [Proxy].
		return !obj.IsRevokedProxy()
	}
	if obj.Class() != moejsengine.ClassObject {
		return false
	}
	proto := obj.Proto()
	if proto == nil {
		return true
	}
	return objectProto != nil && proto == objectProto
}

func describePreviewObject(realm *moejs.Realm, obj *moejs.Object) string {
	if obj == nil {
		return "Object"
	}
	if realm != nil {
		if ctor, ok := safeGetProp(realm, obj, "constructor"); ok && ctor.IsObject() {
			if nameVal, ok := safeGetProp(realm, ctor.AsObject(), "name"); ok && nameVal.IsString() {
				if name := nameVal.AsString().GoString(); name != "" {
					return name
				}
			}
		}
	}
	return obj.ClassName()
}

func previewGetPropErr(realm *moejs.Realm, obj *moejs.Object, name string) (moejs.Value, error) {
	if obj == nil {
		return moejs.Undefined(), errors.New("nil object")
	}
	return obj.GetProp(realm, realm.KeyFromGoString(name))
}

func previewObjectRawKeys(realm *moejs.Realm, obj *moejs.Object) ([]moejsengine.PropertyKey, error) {
	if obj == nil {
		return nil, errors.New("nil object")
	}
	if isJSProxy(obj) {
		return realm.EnumerableOwnKeys(obj)
	}
	return obj.OwnEnumerableStringKeys(), nil
}

func previewObjectKeys(realm *moejs.Realm, obj *moejs.Object) ([]string, error) {
	rawKeys, err := previewObjectRawKeys(realm, obj)
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(rawKeys))
	for _, k := range rawKeys {
		if name, ok := propKeyToString(k); ok {
			keys = append(keys, name)
		}
	}
	return keys, nil
}

// buildResult converts a JS turn return value into a JSON-safe Go value or a
// deterministic bounded preview string (Preview: true). It never panics and
// never corrupts the runtime.
func (r *Runtime) buildResult(vm *moejs.Runtime, v moejs.Value) (res ExecResult) {
	maxBytes := normalizeMaxResultBytes(r.maxResultBytes)
	clip := truncateUTF8
	var scope *evalScope
	if r.samplePreviews {
		// A callback can outlive EvalWithOptions and scope registration.
		// Keep the same cancellation source throughout result construction.
		scope = r.previewScope()
		clip = fitPreview
	}
	defer func() {
		if rec := recover(); rec != nil {
			if _, isInt := rec.(*moejs.InterruptedError); isInt {
				panic(rec)
			}
			raw := fmt.Sprintf("[Unserializable value: %v]", rec)
			if r.redact != nil {
				raw = r.redact(raw)
			}
			msg, trunc := clip(raw, maxBytes)
			res = ExecResult{
				HasResult: true,
				Value:     msg,
				Preview:   true,
				Truncated: trunc,
			}
		}
	}()

	if v.IsHole() {
		return ExecResult{HasResult: false}
	}
	if r.noResSym.IsSymbol() && sameValue(v, r.noResSym) {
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
		preview, trunc := clip(raw, maxBytes)
		return ExecResult{
			HasResult: true,
			IsUndef:   true,
			Value:     preview,
			Preview:   true,
			Truncated: trunc,
		}
	}

	realm := vm.Realm()
	objectProto := r.objectProto
	if objectProto == nil {
		objectProto = realm.ObjectPrototype
	}
	p := resultSampler{rt: r, vm: vm, scope: scope}
	st := jsonResultState{
		realm:          realm,
		sampler:        &p,
		scope:          scope,
		objectProto:    objectProto,
		maxBytes:       maxBytes,
		samplePreviews: r.samplePreviews,
	}
	val, ok := st.convert(v, 0)
	if st.interrupted {
		return ExecResult{}
	}
	if ok {
		rawText, _ := val.(string)
		if r.redact != nil {
			val = st.redactValue(val, r.redact)
			if r.samplePreviews && r.previewCanceled(scope) {
				return ExecResult{}
			}
		}
		if !st.needsMarshal {
			// No escapes, floating-point formatting or redaction changes.
			// The preflight already counted the exact serialized size.
			return ExecResult{HasResult: true, Value: val}
		}
		encoded, err := json.Marshal(val)
		if err == nil {
			if len(encoded) <= maxBytes {
				return ExecResult{
					HasResult: true,
					Value:     val,
				}
			}
			// Reuse the first snapshot. Redactors, getters and proxy traps
			// can all return different values on a second read.
			if r.samplePreviews && v.IsString() {
				masked := val.(string)
				w := stringWindow{whole: true, redacted: masked != rawText, total: int64(v.AsString().Len())}
				return r.fitTextPreview(v.AsString(), maxBytes, masked, masked, w)
			}
			if r.samplePreviews {
				if sample, ok := p.structuredPreview(val, maxBytes); ok {
					return sample
				}
			}
			preview, _ := clip(string(encoded), maxBytes)
			return ExecResult{HasResult: true, Value: preview, Preview: true, Truncated: true}
		}
	}

	return st.preview(v)
}

type jsonResultState struct {
	realm          *moejs.Realm
	sampler        *resultSampler
	scope          *evalScope
	objectProto    *moejs.Object
	samplePreviews bool
	maxBytes       int
	usedBytes      int
	oversized      bool
	interrupted    bool
	tryMixed       bool
	needsMarshal   bool
	ranUserCode    bool
}

func (s *jsonResultState) ensureVisiting() map[*moejs.Object]struct{} {
	return s.sampler.ensureVisiting()
}

func (s *jsonResultState) addBytes(n int) bool {
	if n < 0 || s.usedBytes > s.maxBytes-n {
		s.oversized = true
		return false
	}
	s.usedBytes += n
	return true
}

// addString accounts for the unescaped string and its quotes. Keep the
// original pre-redaction byte budget. Fall back to encoding/json for the
// final size check whenever escaping might expand the result.
func (s *jsonResultState) addString(str string) bool {
	if !s.addBytes(len(str) + 2) {
		return false
	}
	if !s.needsMarshal {
		for _, ch := range str {
			if ch < ' ' || ch == '"' || ch == '\\' || ch == '<' || ch == '>' || ch == '&' ||
				ch == '\u2028' || ch == '\u2029' || ch == utf8.RuneError {
				s.needsMarshal = true
				break
			}
		}
	}
	return true
}

func (s *jsonResultState) addKey(key string, index int) bool {
	// Colon and (except for the first member) comma.
	sep := 1
	if index > 0 {
		sep++
	}
	if !s.addBytes(sep) || !s.addString(key) {
		return false
	}
	// A redactor can rename the key. Otherwise its escapes are unavoidable,
	// even when they belong to a sibling we have not yet visited.
	if s.samplePreviews && s.needsMarshal && (s.sampler == nil || s.sampler.rt.redact == nil) &&
		len(takeJSONText(key, len(key), false)) != len(key) {
		quoted, _ := json.Marshal(key)
		return s.addBytes(len(quoted) - len(key) - 2)
	}
	return true
}

func (s *jsonResultState) convert(v moejs.Value, depth int) (any, bool) {
	switch v.Type() {
	case moejsengine.TypeUndefined, moejsengine.TypeHole, moejsengine.TypeBigInt, moejsengine.TypeSymbol:
		return nil, false
	case moejsengine.TypeNull:
		if !s.addBytes(4) {
			return nil, false
		}
		return nil, true
	case moejsengine.TypeBoolean:
		b := v.AsBool()
		cost := 5
		if b {
			cost = 4
		}
		if !s.addBytes(cost) {
			return nil, false
		}
		return b, true
	case moejsengine.TypeString:
		str, fits := fitJSString(v.AsString(), s.maxBytes-s.usedBytes-2)
		if !fits {
			s.oversized = true
			return nil, false
		}
		if !s.addString(str) {
			return nil, false
		}
		return str, true
	case moejsengine.TypeNumber:
		f := v.AsNumber()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, false
		}
		if math.Trunc(f) == f && f >= float64(MinSafeInteger) && f <= float64(MaxSafeInteger) && !(f == 0 && math.Signbit(f)) {
			num := int64(f)
			if !s.addBytes(integerBytes(num)) {
				return nil, false
			}
			return boxInt64(num), true
		}
		s.needsMarshal = true
		// Preflight must not reject an exact-fit JSON result before
		// marshal. In the ranges where 'g' uses exponents, its width
		// can differ in either direction from encoding/json's.
		if a := math.Abs(f); s.samplePreviews && (a < 1e-4 || a >= 1e6) {
			var buf [32]byte
			encodedLen := len(appendJSONFloat(buf[:0], f))
			// Correct overestimates without abandoning a snapshot
			// that the original preflight could finish. A longer JSON
			// spelling is charged by the mandatory marshal above, so
			// overflow can reuse the first reads of getters and proxies.
			return f, s.addBytes(min(floatBytes(f), encodedLen))
		}
		if !s.addBytes(floatBytes(f)) {
			return nil, false
		}
		return f, true
	case moejsengine.TypeObject:
		return s.convertObject(v.AsObject(), depth)
	default:
		return nil, false
	}
}

// Keep field identity until redaction, without calling the redactor on an
// incomplete conversion or reading the live property again.
func (s *jsonResultState) convertField(obj *moejs.Object, key string, v moejs.Value, depth int) (any, bool) {
	value, ok := s.convert(v, depth)
	if ok && s.samplePreviews && s.sampler.rt.redact != nil && v.IsNumber() {
		return previewNumber{previewField{obj, key}, value}, true
	}
	return value, ok
}

func (s *jsonResultState) convertObject(obj *moejs.Object, depth int) (any, bool) {
	if obj.IsCallable() {
		return nil, false
	}
	if depth >= maxResultJSONDepth {
		return nil, false
	}

	cls := obj.Class()
	isProxy := cls == moejsengine.ClassProxy
	isArr := cls == moejsengine.ClassArray
	if isProxy {
		s.ranUserCode = true
		var err error
		isArr, err = s.realm.IsArray(objVal(obj))
		if err != nil {
			return nil, false
		}
	}
	if isArr {
		if _, seen := s.sampler.visiting[obj]; seen {
			return nil, false
		}
		if !s.addBytes(2) {
			return nil, false
		}
		dense := cls == moejsengine.ClassArray && obj.IsDenseArray()
		var rawLen int64
		if dense {
			rawLen = int64(obj.ArrayLength())
		} else {
			s.ranUserCode = true
			lenVal, err := previewGetPropErr(s.realm, obj, "length")
			if err != nil {
				if isInterruptedErr(err) {
					s.interrupted = true
				}
				return nil, false
			}
			rawLen = valueToInteger(lenVal)
		}
		if rawLen < 0 {
			return nil, false
		}
		if rawLen > int64(s.maxBytes) {
			s.oversized = true
			return nil, false
		}
		n := int(rawLen)
		// Charge commas and one digit per entry up front. Release only the
		// current digit so nested containers cannot spend their siblings' room.
		if s.samplePreviews && n > 0 && (!s.addBytes(n) || !s.addBytes(n-1)) {
			return nil, false
		}

		var elems []moejs.Value
		if dense {
			elems = obj.Elements()
		}
		needFieldNumberKey := s.samplePreviews && s.sampler.rt.redact != nil

		visited := false
		defer func() {
			if visited {
				delete(s.sampler.visiting, obj)
			}
		}()

		capHint := min(n, 256)
		if s.samplePreviews || (dense && depth == 0) {
			capHint = n
			if !s.samplePreviews {
				if budgetCap := max(0, (s.maxBytes-s.usedBytes+1)/2); capHint > budgetCap {
					capHint = budgetCap
				}
			}
		}
		smallIntOnce.Do(initSmallIntStrings)
		arr := make([]any, 0, capHint)
		for i := range n {
			if s.samplePreviews {
				s.usedBytes--
			} else if i > 0 && !s.addBytes(1) {
				return nil, false
			}
			var elemVal moejs.Value
			var err error
			if elems != nil && i < len(elems) && !elems[i].IsHole() {
				elemVal = elems[i]
			} else {
				s.ranUserCode = true
				elemVal, err = obj.GetIndex(s.realm, uint32(i))
				if err != nil {
					if isInterruptedErr(err) {
						s.interrupted = true
					}
					return nil, false
				}
			}
			// Fast inline path for finite integer numbers in dense arrays.
			if !needFieldNumberKey && elemVal.IsNumber() {
				f := elemVal.AsNumber()
				if !math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f &&
					f >= float64(MinSafeInteger) && f <= float64(MaxSafeInteger) && !(f == 0 && math.Signbit(f)) {
					num := int64(f)
					if !s.addBytes(integerBytes(num)) {
						s.rememberPrefix(obj, previewPrefix{items: arr, total: rawLen, hasStopped: true, stoppedAt: strconv.Itoa(i), value: elemVal})
						return nil, false
					}
					if num >= 0 && num < smallIntTableLimit {
						arr = append(arr, smallIntAny[num])
					} else {
						arr = append(arr, num)
					}
					continue
				}
			}
			isObjElem := elemVal.IsObject()
			if isObjElem && !visited {
				s.ensureVisiting()[obj] = struct{}{}
				visited = true
			}
			prevRanUserCode := s.ranUserCode
			var elem any
			var ok bool
			if needFieldNumberKey && elemVal.IsNumber() {
				elem, ok = s.convertField(obj, strconv.Itoa(i), elemVal, depth+1)
			} else {
				elem, ok = s.convert(elemVal, depth+1)
			}
			if !ok {
				if s.interrupted {
					return nil, false
				}
				s.checkMixedArray(elemVal, i, n)
				s.rememberPrefix(obj, previewPrefix{items: arr, total: rawLen, hasStopped: true, stoppedAt: strconv.Itoa(i), value: elemVal})
				return nil, false
			}
			if isObjElem && elems != nil && s.ranUserCode != prevRanUserCode {
				// User JS ran while converting the child (getter/proxy) and could
				// have mutated the outer array; drop the dense slice fast path
				// instead of rescanning IsDenseArray() in O(N).
				elems = nil
			}
			arr = append(arr, elem)
		}
		return arr, true
	}

	if !isPlainPreviewObject(obj, s.objectProto) {
		return nil, false
	}
	if _, seen := s.sampler.visiting[obj]; seen {
		return nil, false
	}
	if !s.addBytes(2) {
		return nil, false
	}

	visiting := s.ensureVisiting()
	visiting[obj] = struct{}{}
	defer delete(visiting, obj)

	if isProxy {
		s.ranUserCode = true
	}
	rawKeys, err := previewObjectRawKeys(s.realm, obj)
	if err != nil {
		if isInterruptedErr(err) {
			s.interrupted = true
		}
		return nil, false
	}

	// Fast path for non-sampled plain objects: avoid allocating a separate keys
	// slice and avoid re-interning string keys back to PropertyKey.
	if !s.samplePreviews {
		if !isProxy && s.sampler != nil {
			// Check for ambiguous replacement-character keys before reading any
			// properties so earlier getters never run twice on collision fallback.
			hasNonASCII := false
			for _, rk := range rawKeys {
				if rk.IsString() && !rk.String().IsASCII() {
					hasNonASCII = true
					break
				}
			}
			if hasNonASCII {
				keysForAmbig := make([]string, 0, len(rawKeys))
				for _, rk := range rawKeys {
					if name, nameOK := propKeyToString(rk); nameOK {
						keysForAmbig = append(keysForAmbig, name)
					}
				}
				for _, k := range keysForAmbig {
					if s.sampler.ambiguousKey(obj, k, keysForAmbig) {
						return nil, false
					}
				}
			}
		}
		out := make(map[string]any, min(len(rawKeys), max(0, (s.maxBytes-s.usedBytes)/4)))
		idx := 0
		for _, rk := range rawKeys {
			k, ok := propKeyToString(rk)
			if !ok {
				continue
			}
			if !s.addKey(k, idx) {
				return nil, false
			}
			idx++
			var propVal moejs.Value
			if !isProxy {
				if v, own := obj.GetOwnDataValue(rk); own {
					propVal = v
				} else {
					s.ranUserCode = true
					propVal, err = obj.GetProp(s.realm, rk)
					if err != nil {
						if isInterruptedErr(err) {
							s.interrupted = true
						}
						return nil, false
					}
				}
			} else {
				s.ranUserCode = true
				propVal, err = obj.GetProp(s.realm, rk)
				if err != nil {
					if isInterruptedErr(err) {
						s.interrupted = true
					}
					return nil, false
				}
			}
			val, convOK := s.convert(propVal, depth+1)
			if !convOK {
				return nil, false
			}
			out[k] = val
		}
		return out, true
	}

	keys := make([]string, 0, len(rawKeys))
	strRawKeys := make([]moejsengine.PropertyKey, 0, len(rawKeys))
	for _, rk := range rawKeys {
		if name, ok := propKeyToString(rk); ok {
			keys = append(keys, name)
			strRawKeys = append(strRawKeys, rk)
		}
	}
	if !isProxy && s.sampler != nil {
		for _, k := range keys {
			if s.sampler.ambiguousKey(obj, k, keys) {
				s.oversized = true
				return nil, false
			}
		}
	}
	// Reserve every key and a one-digit value before reading any
	// properties. The same reservation survives recursive conversion.
	for i, k := range keys {
		if !s.addBytes(1) || !s.addKey(k, i) {
			return nil, false
		}
	}
	// A result with many keys can exceed the byte budget after just
	// a few properties. Avoid reserving a full map before we know.
	out := make(map[string]any, min(len(keys), max(0, (s.maxBytes-s.usedBytes)/4)))
	for i, k := range keys {
		s.usedBytes--
		rk := strRawKeys[i]
		var propVal moejs.Value
		if !isProxy {
			if v, own := obj.GetOwnDataValue(rk); own {
				propVal = v
			} else {
				s.ranUserCode = true
				propVal, err = obj.GetProp(s.realm, rk)
				if err != nil {
					if isInterruptedErr(err) {
						s.interrupted = true
					}
					return nil, false
				}
			}
		} else {
			s.ranUserCode = true
			propVal, err = obj.GetProp(s.realm, rk)
			if err != nil {
				if isInterruptedErr(err) {
					s.interrupted = true
				}
				return nil, false
			}
		}
		val, ok := s.convertField(obj, k, propVal, depth+1)
		if !ok {
			if s.interrupted {
				return nil, false
			}
			s.rememberPrefix(obj, previewPrefix{fields: out, keys: keys, hasStopped: true, stoppedAt: k, value: propVal})
			return nil, false
		}
		out[k] = val
	}
	if len(keys) != 0 {
		s.sampler.rememberKeys(out, keys)
	}
	return out, true
}

// --- Bounded deterministic preview formatter ---

type previewFormatter struct {
	*resultSampler
	maxBytes  int
	truncated bool
	omitted   bool
	mixed     bool
	regexps   map[*moejs.Object]string
	buf       strings.Builder
}

func (f *previewFormatter) formatPreview(v moejs.Value) (string, bool) {
	r, maxBytes := f.rt, f.maxBytes
	scope := f.scope
	f.writeValue(v, 0)
	s := f.buf.String()
	if r.redact != nil {
		if r.samplePreviews && r.previewCanceled(scope) {
			return "", true
		}
		s = r.redact(s)
	}
	if !r.samplePreviews {
		if f.truncated {
			return forceTruncateUTF8(s, maxBytes), true
		}
		return truncateUTF8(s, maxBytes)
	}
	if f.truncated {
		s += truncatedResultSuffix
	}
	s, clipped := fitPreview(s, maxBytes)
	return s, f.truncated || f.omitted || clipped
}

// redactValue owns the detached tree produced by convert. Reuse its slices
// and maps without touching live JS objects. Only a renamed key requires a new
// map, since it might otherwise overwrite another entry before we visit it.
func (s *jsonResultState) redactValue(v any, redact func(string) string) any {
	switch x := v.(type) {
	case previewNumber:
		masked := s.sampler.number(x.field, x.value)
		if masked != x.value {
			s.needsMarshal = true
		}
		return masked
	case int64:
		smallIntOnce.Do(initSmallIntStrings)
		if masked, changed, _ := redactInt64(x, redact, nil); changed {
			s.needsMarshal = true
			return masked
		}
	case float64:
		if masked := redactNumber(x, redact); masked != x {
			s.needsMarshal = true
			return masked
		}
	case string:
		if masked := redact(x); masked != x {
			s.needsMarshal = true
			return masked
		}
	case []any:
		smallIntOnce.Do(initSmallIntStrings)
		hasScope := s.scope != nil
		for i, elem := range x {
			if hasScope && s.scope.previewCanceled() {
				return nil
			}
			switch ev := elem.(type) {
			case int64:
				if masked, changed, _ := redactInt64(ev, redact, nil); changed {
					s.needsMarshal = true
					x[i] = masked
				}
			case string:
				if masked := redact(ev); masked != ev {
					s.needsMarshal = true
					x[i] = masked
				}
			case bool, nil:
				// Booleans and null are never redacted.
			default:
				x[i] = s.redactValue(elem, redact)
			}
		}
	case map[string]any:
		var small [8]string
		keys := small[:0]
		if len(x) > len(small) {
			keys = make([]string, 0, len(x))
		}
		for k := range x {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		var renamed map[string]any
		var order *snapshotKeys
		var suffix map[string]int
		for i, k := range keys {
			if s.scope.previewCanceled() {
				return nil
			}
			rk := redact(k)
			if s.scope.previewCanceled() {
				return nil
			}
			if renamed == nil && rk == k {
				x[k] = s.redactValue(x[k], redact)
				continue
			}
			if renamed == nil {
				s.needsMarshal = true
				renamed = make(map[string]any, len(x))
				if s.samplePreviews {
					order = s.sampler.moveKeys(x, renamed)
				}
				for _, prev := range keys[:i] {
					renamed[prev] = x[prev]
				}
			}
			if _, exists := renamed[rk]; exists {
				if suffix == nil {
					suffix = make(map[string]int)
				}
				for idx := max(2, suffix[rk]); ; idx++ {
					candidate := fmt.Sprintf("%s [%d]", rk, idx)
					if _, taken := renamed[candidate]; !taken {
						suffix[rk] = idx + 1
						rk = candidate
						break
					}
				}
			}
			if order != nil && rk != k {
				order.renamed[k] = rk
			}
			renamed[rk] = s.redactValue(x[k], redact)
		}
		if renamed != nil {
			return renamed
		}
	}
	return v
}

func (f *previewFormatter) previewLimit() int {
	slack := previewSlackBytes
	if f.rt != nil && f.rt.redact != nil {
		slack = previewRedactSlackBytes
	}
	return min(f.maxBytes, math.MaxInt-slack) + slack
}

func (f *previewFormatter) writeStr(s string) bool {
	if f.truncated {
		return false
	}
	// Allow slack past maxBytes before stopping traversal so secrets starting
	// before maxBytes remain intact for redaction before final truncation.
	if f.buf.Len() > f.maxBytes {
		f.truncated = true
		return false
	}
	remaining := f.previewLimit() - f.buf.Len()
	if len(s) > remaining {
		if remaining > 0 {
			f.buf.WriteString(trimToUTF8Bytes(s, remaining))
		}
		f.truncated = true
		return false
	}
	f.buf.WriteString(s)
	if f.buf.Len() > f.maxBytes {
		f.truncated = true
		return false
	}
	return true
}

func (f *previewFormatter) writeValue(v moejs.Value, depth int) {
	if f.truncated {
		return
	}
	switch v.Type() {
	case moejsengine.TypeUndefined, moejsengine.TypeHole:
		f.mixed = true
		f.writeStr("undefined")
		return
	case moejsengine.TypeNull:
		f.writeStr("null")
		return
	case moejsengine.TypeBigInt:
		f.mixed = true
		f.writeStr(v.AsBigInt().ToString() + "n")
		return
	case moejsengine.TypeSymbol:
		f.mixed = true
		f.writeStr(v.String())
		return
	case moejsengine.TypeObject:
		f.writeObject(v.AsObject(), depth)
		return
	case moejsengine.TypeString:
		js := v.AsString()
		maxUnquoted := f.previewLimit()
		if depth > 0 && f.rt.samplePreviews && f.rt.redact != nil {
			// Protect the raw cut before quoting or clipping a nested field.
			first, _, w := f.rt.stringEdges(js, maxUnquoted, f.scope)
			if f.rt.previewCanceled(f.scope) {
				f.truncated = true
				return
			}
			f.writeMaskedString(first, w.whole)
			return
		}
		str := previewString(js, maxUnquoted)
		if depth == 0 {
			f.writeStr(str)
			return
		}
		// Avoid quoting gigantic strings before checking bounds while keeping
		// enough slack for redaction to match long secrets near the truncation boundary.
		// Redact the raw JS string before strconv.Quote so secrets containing quotes,
		// backslashes, or newlines are scrubbed before escaping alters their literal form.
		bounded := str
		clipped := false
		if len(bounded) > maxUnquoted {
			bounded = trimToUTF8Bytes(bounded, maxUnquoted)
			clipped = true
		}
		if f.rt != nil && f.rt.redact != nil {
			bounded = f.rt.redact(bounded)
		}
		f.writeStr(strconv.Quote(bounded))
		if clipped {
			f.truncated = true
		}
		return
	case moejsengine.TypeNumber:
		num := v.AsNumber()
		if math.IsNaN(num) {
			f.mixed = true
			f.writeStr("NaN")
			return
		}
		if math.IsInf(num, 0) {
			f.mixed = true
			f.writeStr(moejsengine.NumberToGoString(num))
			return
		}
		if (!f.rt.samplePreviews || depth == 0) && f.rt.redact != nil {
			if masked, ok := redactNumber(exportJSNumber(num), f.rt.redact).(string); ok {
				f.writeMaskedString(masked, true)
				return
			}
		}
		f.writeStr(moejsengine.NumberToGoString(num))
		return
	case moejsengine.TypeBoolean:
		if v.AsBool() {
			f.writeStr("true")
		} else {
			f.writeStr("false")
		}
		return
	default:
		f.writeStr(safeValueString(v))
	}
}

func (f *previewFormatter) writeMaskedString(first string, whole bool) {
	limit := f.previewLimit()
	f.writeStr(strconv.Quote(trimToUTF8Bytes(first, limit)))
	if !whole || len(first) > limit {
		f.truncated = true
	}
}

// JSON conversion may already have read a getter before encountering
// a non-JSON member. Sample only own data properties on this second pass.
func (f *previewFormatter) writeField(obj *moejs.Object, key string, depth int) {
	if !f.rt.samplePreviews {
		v, err := previewGetPropErr(f.vm.Realm(), obj, key)
		if err != nil {
			if isInterruptedErr(err) {
				f.truncated = true
				return
			}
			f.writeStr(fmt.Sprintf("[Getter threw: %v]", err))
			return
		}
		f.writeValue(v, depth)
		return
	}
	d := f.rt.safeOwnPropDesc(f.vm, obj, key)
	if d.readErr != nil {
		f.writeStr("[Unreadable]")
		return
	}
	if !d.exists {
		f.writeValue(moejs.Undefined(), depth)
		return
	}
	if d.isAccessor {
		f.writeStr(d.accessorLabel)
		return
	}
	if d.value.IsString() && f.rt.redact != nil {
		m := f.fieldText(previewField{obj, key}, d.value.AsString(), f.previewLimit()-previewRedactSlackBytes)
		f.writeMaskedString(m.first, m.whole)
		return
	}
	f.writeFieldValue(obj, key, d.value, depth)
}

// Collection entries need the same per-literal check as ordinary fields.
// Separate the key and value slots so aliases reuse the first mask.
func (f *previewFormatter) writeFieldValue(obj *moejs.Object, key string, v moejs.Value, depth int) {
	if !f.truncated && f.rt.samplePreviews && f.rt.redact != nil && v.IsNumber() {
		num := v.AsNumber()
		if !math.IsNaN(num) && !math.IsInf(num, 0) {
			if masked, ok := f.number(previewField{obj, key}, exportJSNumber(num)).(string); ok {
				f.writeMaskedString(masked, true)
				return
			}
		}
	}
	f.writeValue(v, depth)
}

func (f *previewFormatter) writeObject(obj *moejs.Object, depth int) {
	if f.rt.samplePreviews && isJSProxy(obj) {
		f.mixed = true
		f.writeStr("[Proxy]")
		return
	}
	if obj.IsCallable() {
		f.mixed = true
		name := ""
		if f.rt.samplePreviews {
			name = f.rt.safeFuncName(f.vm, obj)
		} else if nameVal, ok := safeGetProp(f.vm.Realm(), obj, "name"); ok && nameVal.IsString() {
			name = nameVal.AsString().GoString()
		}
		if name != "" {
			f.writeStr("[Function: " + name + "]")
		} else {
			f.writeStr("[Function (anonymous)]")
		}
		return
	}

	if obj.Class() == moejsengine.ClassPromise {
		f.mixed = true
		f.writeStr("[Promise]")
		return
	}

	realm := f.vm.Realm()
	proto := obj.Proto()
	cls := obj.ClassName()
	objectProto := f.rt.objectProto
	if objectProto == nil {
		objectProto = realm.ObjectPrototype
	}
	if obj.Class() != moejsengine.ClassArray && (obj.Class() != moejsengine.ClassObject || proto != nil && proto != objectProto) {
		f.mixed = true
	}
	if (proto != nil && f.rt.mapProto != nil && proto == f.rt.mapProto) || obj.Class() == moejsengine.ClassMap {
		f.writeCollection(obj, depth, true)
		return
	}
	if (proto != nil && f.rt.setProto != nil && proto == f.rt.setProto) || obj.Class() == moejsengine.ClassSet {
		f.writeCollection(obj, depth, false)
		return
	}

	switch obj.Class() {
	case moejsengine.ClassDate:
		if f.rt.dateToISO != nil {
			if iso, err := callObj(realm, f.rt.dateToISO, objVal(obj)); err == nil && iso.IsString() {
				f.writeStr("Date(" + iso.AsString().GoString() + ")")
				return
			}
		} else if tv, ok := obj.DateValue(); ok && !math.IsNaN(tv) {
			f.writeStr("Date(" + time.UnixMilli(int64(tv)).UTC().Format("2006-01-02T15:04:05.000Z") + ")")
			return
		}
		if f.rt.samplePreviews {
			f.writeStr("Date(Invalid Date)")
			return
		}
		s, _ := consoleValueToString(realm, objVal(obj))
		f.writeStr("Date(" + s + ")")
		return
	case moejsengine.ClassRegExp:
		if f.rt.samplePreviews || f.rt.redact != nil {
			f.writeRegExp(obj)
		} else {
			s, _ := consoleValueToString(realm, objVal(obj))
			f.writeStr(s)
		}
		return
	case moejsengine.ClassError:
		if f.rt.samplePreviews {
			f.writeError(obj)
		} else {
			s, _ := consoleValueToString(realm, objVal(obj))
			f.writeStr(s)
		}
		return
	case moejsengine.ClassArray:
		f.writeArray(obj, depth)
		return
	case moejsengine.ClassTypedArray:
		f.writeTypedArray(obj, depth)
		return
	}

	if _, seen := f.visiting[obj]; seen {
		f.writeStr("[Circular]")
		return
	}
	if depth >= maxPreviewDepth {
		f.omitted = true
		if !f.rt.samplePreviews {
			cls = describePreviewObject(realm, obj)
		}
		f.writeStr("[" + cls + "]")
		return
	}

	visiting := f.ensureVisiting()
	visiting[obj] = struct{}{}
	defer delete(visiting, obj)

	prefix := ""
	if obj.Class() != moejsengine.ClassObject || !isPlainSnapshotObject(obj, objectProto) {
		desc := cls
		if !f.rt.samplePreviews {
			desc = describePreviewObject(realm, obj)
		} else if obj.Class() == moejsengine.ClassObject && proto != nil {
			desc = f.className(proto)
		}
		if desc != "" && desc != "Object" {
			prefix = desc + " "
		}
	}

	if !f.rt.samplePreviews {
		rawKeys, err := previewObjectRawKeys(realm, obj)
		if err != nil {
			cls = describePreviewObject(realm, obj)
			f.writeStr(fmt.Sprintf("[%s: %v]", cls, err))
			return
		}
		if len(rawKeys) == 0 {
			f.writeStr(prefix + "{}")
			return
		}
		f.writeStr(prefix + "{ ")
		limit := min(len(rawKeys), maxPreviewItems)
		for i := range limit {
			if f.truncated {
				return
			}
			if i > 0 {
				f.writeStr(", ")
			}
			rawKey := rawKeys[i]
			name, _ := propKeyToString(rawKey)
			if !f.writeStr(name + ": ") {
				return
			}
			v, err := obj.GetProp(realm, rawKey)
			if err != nil {
				if isInterruptedErr(err) {
					f.truncated = true
					return
				}
				f.writeStr(fmt.Sprintf("[Getter threw: %v]", err))
				return
			}
			f.writeValue(v, depth+1)
		}
		if len(rawKeys) > limit {
			f.writeStr(fmt.Sprintf(", ... %d more keys", len(rawKeys)-limit))
			f.truncated = true
		}
		f.writeStr(" }")
		return
	}

	keys, err := previewObjectKeys(realm, obj)
	if err != nil {
		if !f.rt.samplePreviews {
			cls = describePreviewObject(realm, obj)
		}
		f.writeStr(fmt.Sprintf("[%s: %v]", cls, err))
		return
	}
	if len(keys) == 0 {
		f.writeStr(prefix + "{}")
		return
	}

	f.writeStr(prefix + "{ ")
	limit := min(len(keys), maxPreviewItems)
	for i := range limit {
		if f.truncated {
			return
		}
		if i > 0 {
			f.writeStr(", ")
		}
		k := keys[i]
		name := k
		if f.rt.samplePreviews {
			if f.ambiguousKey(obj, k, keys) {
				f.omitted = true
				return
			}
			// An exact-field redactor cannot recognize a key after formatting.
			name = f.name(obj, k)
			if f.rt.previewCanceled(f.scope) {
				f.truncated = true
				return
			}
		}
		if !f.writeStr(name + ": ") {
			return
		}
		f.writeField(obj, k, depth+1)
	}
	if len(keys) > limit {
		f.writeStr(fmt.Sprintf(", ... %d more keys", len(keys)-limit))
		f.truncated = true
	}
	f.writeStr(" }")
}

func (f *previewFormatter) writeTypedArray(obj *moejs.Object, depth int) {
	if _, seen := f.visiting[obj]; seen {
		f.writeStr("[Circular]")
		return
	}
	name := "TypedArray"
	if proto := obj.Proto(); proto != nil {
		if f.rt.samplePreviews {
			if cn := f.className(proto); cn != "" {
				name = cn
			}
		} else if cn := describePreviewObject(f.vm.Realm(), obj); cn != "" {
			name = cn
		}
	}
	if depth >= maxPreviewDepth {
		f.omitted = true
		f.writeStr("[" + name + "]")
		return
	}
	visiting := f.ensureVisiting()
	visiting[obj] = struct{}{}
	defer delete(visiting, obj)

	elems, ok := obj.TypedArrayElements()
	if !ok {
		f.writeStr(name + " {}")
		return
	}
	var total int
	switch s := elems.(type) {
	case []int8:
		total = len(s)
	case []uint8:
		total = len(s)
	case []int16:
		total = len(s)
	case []uint16:
		total = len(s)
	case []int32:
		total = len(s)
	case []uint32:
		total = len(s)
	case []float32:
		total = len(s)
	case []float64:
		total = len(s)
	case []int64:
		total = len(s)
	case []uint64:
		total = len(s)
	default:
		f.writeStr(name + " {}")
		return
	}
	if total == 0 {
		f.writeStr(name + " {}")
		return
	}
	f.writeStr(name + " { ")
	limit := min(total, maxPreviewItems)
	for i := range limit {
		if f.truncated {
			return
		}
		if i > 0 {
			f.writeStr(", ")
		}
		if !f.writeStr(strconv.Itoa(i) + ": ") {
			return
		}
		if v, exists := obj.GetOwnDataValue(moejsengine.IndexKey(uint32(i))); exists {
			f.writeFieldValue(obj, strconv.Itoa(i), v, depth+1)
		} else {
			f.writeValue(moejs.Undefined(), depth+1)
		}
	}
	if total > limit {
		f.writeStr(fmt.Sprintf(", ... %d more items", total-limit))
		f.truncated = true
	}
	f.writeStr(" }")
}

func (f *previewFormatter) writeArray(obj *moejs.Object, depth int) {
	if _, seen := f.visiting[obj]; seen {
		f.writeStr("[Circular]")
		return
	}
	if depth >= maxPreviewDepth {
		f.omitted = true
		f.writeStr("[Array]")
		return
	}

	visiting := f.ensureVisiting()
	visiting[obj] = struct{}{}
	defer delete(visiting, obj)

	var rawLen int64
	if f.rt.samplePreviews {
		var ok bool
		rawLen, ok = f.rt.safeArrayLength(f.vm, obj)
		if !ok {
			f.writeStr("[Array]")
			return
		}
	} else {
		lenVal, err := previewGetPropErr(f.vm.Realm(), obj, "length")
		if err != nil {
			f.writeStr("[Array]")
			return
		}
		rawLen = valueToInteger(lenVal)
	}
	if rawLen <= 0 {
		f.writeStr("[]")
		return
	}

	f.writeStr("[ ")
	limit := int(min(rawLen, int64(maxPreviewItems)))
	for i := range limit {
		if f.truncated {
			return
		}
		if i > 0 {
			f.writeStr(", ")
		}
		f.writeField(obj, strconv.Itoa(i), depth+1)
	}
	if rawLen > int64(limit) {
		f.writeStr(fmt.Sprintf(", ... %d more items", rawLen-int64(limit)))
		f.truncated = true
	}
	f.writeStr(" ]")
}

func (f *previewFormatter) writeCollection(obj *moejs.Object, depth int, isMap bool) {
	if _, seen := f.visiting[obj]; seen {
		f.writeStr("[Circular]")
		return
	}
	realm := f.vm.Realm()
	kind, unit := "Set", "items"
	getSize, each := f.rt.setSize, f.rt.setForEach
	if isMap {
		kind, unit = "Map", "entries"
		getSize, each = f.rt.mapSize, f.rt.mapForEach
	}
	var size int64
	if f.rt.samplePreviews {
		if !isPreviewCollection(obj, isMap) {
			f.writeStr("[Object]")
			return
		}
		if getSize == nil {
			f.writeStr("[Object]")
			return
		}
		v, err := callObj(realm, getSize, objVal(obj))
		if err != nil || !v.IsNumber() {
			f.writeStr("[Object]")
			return
		}
		size = valueToInteger(v)
		if depth > 0 && size > maxPreviewItems {
			f.truncated = true
			return
		}
	} else if val, ok := safeGetProp(realm, obj, "size"); ok && val.IsNumber() {
		size = valueToInteger(val)
	}
	f.writeStr(fmt.Sprintf("%s(%d)", kind, size))
	if depth >= maxPreviewDepth {
		f.omitted = true
		return
	}
	if size == 0 || each == nil || f.vm == nil {
		f.writeStr(" {}")
		return
	}

	visiting := f.ensureVisiting()
	visiting[obj] = struct{}{}
	defer delete(visiting, obj)
	f.writeStr(" { ")
	count := 0
	cb := makeHostFunc(realm, "previewEach", 2, func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		if f.truncated || count >= maxPreviewItems {
			return moejs.Undefined(), errPreviewStop
		}
		if count > 0 {
			f.writeStr(", ")
		}
		if isMap {
			f.writeFieldValue(obj, strconv.Itoa(2*count), moejs.Arg(args, 1), depth+1)
			f.writeStr(" => ")
		}
		f.writeFieldValue(obj, strconv.Itoa(2*count+1), moejs.Arg(args, 0), depth+1)
		count++
		return moejs.Undefined(), nil
	})
	_, _ = callObj(realm, each, objVal(obj), objVal(cb))
	if size > int64(count) {
		f.writeStr(fmt.Sprintf(", ... %d more %s", size-int64(count), unit))
		f.truncated = true
	}
	f.writeStr(" }")
}

func truncateUTF8(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s, false
	}
	return forceTruncateUTF8(s, maxBytes), true
}

func forceTruncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if maxBytes <= len(truncatedResultSuffix) {
		return trimToUTF8Bytes(s, maxBytes)
	}
	prefixBudget := maxBytes - len(truncatedResultSuffix)
	prefix := trimToUTF8Bytes(s, prefixBudget)
	return prefix + truncatedResultSuffix
}
