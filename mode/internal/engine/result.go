package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/dop251/goja"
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

// buildResult converts a JS turn return value into a JSON-safe Go value or a
// deterministic bounded preview string (Preview: true). It never panics and
// never corrupts the runtime.
func (r *Runtime) buildResult(vm *goja.Runtime, v goja.Value) (res ExecResult) {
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
			repanicInterrupt(rec)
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

	if v == nil {
		return ExecResult{HasResult: false}
	}
	if r.noResSym != nil && v.SameAs(r.noResSym) {
		return ExecResult{HasResult: false}
	}
	if goja.IsNull(v) {
		return ExecResult{HasResult: true, IsNull: true, Value: nil}
	}
	if goja.IsUndefined(v) {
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

	p := resultSampler{rt: r, vm: vm, scope: scope, visiting: make(map[*goja.Object]struct{})}
	st := jsonResultState{
		sampler:     &p,
		scope:       scope,
		objectProto: r.objectProto, directStringType: r.importedStringType(vm), maxBytes: maxBytes,
		samplePreviews: r.samplePreviews,
		visiting:       p.visiting,
	}
	val, ok := st.convert(v, 0)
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
			if js, text := v.(goja.String); r.samplePreviews && text {
				masked := val.(string)
				w := stringWindow{whole: true, redacted: masked != rawText, total: utf16Units(rawText)}
				return r.fitTextPreview(js, maxBytes, masked, masked, w)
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
	sampler          *resultSampler
	scope            *evalScope
	objectProto      *goja.Object
	directStringType reflect.Type
	samplePreviews   bool
	maxBytes         int
	usedBytes        int
	oversized        bool
	tryMixed         bool
	needsMarshal     bool
	visiting         map[*goja.Object]struct{}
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

func (s *jsonResultState) convert(v goja.Value, depth int) (any, bool) {
	if v == nil || goja.IsUndefined(v) {
		return nil, false
	}
	if goja.IsNull(v) {
		if !s.addBytes(4) {
			return nil, false
		}
		return nil, true
	}
	if goja.IsBigInt(v) {
		return nil, false
	}
	if _, isSym := v.(*goja.Symbol); isSym {
		return nil, false
	}
	if obj, isObj := v.(*goja.Object); isObj {
		return s.convertObject(obj, depth)
	}
	if js, ok := v.(goja.String); ok {
		str, fits := fitJSString(js, s.directStringType, s.maxBytes-s.usedBytes-2)
		if !fits {
			s.oversized = true
			return nil, false
		}
		if !s.addString(str) {
			return nil, false
		}
		return str, true
	}
	if goja.IsNumber(v) {
		if goja.IsNaN(v) || goja.IsInfinity(v) {
			return nil, false
		}
		exported := v.Export()
		switch num := exported.(type) {
		case int64:
			if !s.addBytes(integerBytes(num)) {
				return nil, false
			}
			return num, true
		case float64:
			s.needsMarshal = true
			if math.IsNaN(num) || math.IsInf(num, 0) {
				return nil, false
			}
			// Preflight must not reject an exact-fit JSON result before
			// marshal. In the ranges where 'g' uses exponents, its width
			// can differ in either direction from encoding/json's.
			if a := math.Abs(num); s.samplePreviews && (a < 1e-4 || a >= 1e6) {
				encoded, _ := json.Marshal(num) // finite by the check above
				// Correct overestimates without abandoning a snapshot
				// that the original preflight could finish. A longer JSON
				// spelling is charged by the mandatory marshal above, so
				// overflow can reuse the first reads of getters and proxies.
				return num, s.addBytes(min(floatBytes(num), len(encoded)))
			}
			if !s.addBytes(floatBytes(num)) {
				return nil, false
			}
			return num, true
		default:
			return nil, false
		}
	}
	if b, ok := v.Export().(bool); ok {
		cost := 5
		if b {
			cost = 4
		}
		if !s.addBytes(cost) {
			return nil, false
		}
		return b, true
	}
	return nil, false
}

// Keep field identity until redaction, without calling the redactor on an
// incomplete conversion or reading the live property again.
func (s *jsonResultState) convertField(obj *goja.Object, key string, v goja.Value, depth int) (any, bool) {
	value, ok := s.convert(v, depth)
	if ok && s.samplePreviews && s.sampler.rt.redact != nil && goja.IsNumber(v) {
		return previewNumber{previewField{obj, key}, value}, true
	}
	return value, ok
}

func (s *jsonResultState) convertObject(obj *goja.Object, depth int) (any, bool) {
	if _, isFn := goja.AssertFunction(obj); isFn {
		return nil, false
	}
	if depth >= maxResultJSONDepth {
		return nil, false
	}

	switch obj.ClassName() {
	case "Array":
		if _, seen := s.visiting[obj]; seen {
			return nil, false
		}
		if !s.addBytes(2) {
			return nil, false
		}
		lenVal, err := safeGetPropErr(obj, "length")
		if err != nil {
			return nil, false
		}
		rawLen := lenVal.ToInteger()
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

		s.visiting[obj] = struct{}{}
		defer delete(s.visiting, obj)

		arr := make([]any, 0, min(n, 256))
		for i := range n {
			if s.samplePreviews {
				s.usedBytes--
			} else if i > 0 && !s.addBytes(1) {
				return nil, false
			}
			key := strconv.Itoa(i)
			elemVal, err := safeGetPropErr(obj, key)
			if err != nil {
				return nil, false
			}
			elem, ok := s.convertField(obj, key, elemVal, depth+1)
			if !ok {
				s.checkMixedArray(elemVal, i, n)
				s.rememberPrefix(obj, previewPrefix{items: arr, total: rawLen, stoppedAt: key, value: elemVal})
				return nil, false
			}
			arr = append(arr, elem)
		}
		return arr, true

	case "Object":
		if !isPlainResultObject(obj, s.objectProto) {
			return nil, false
		}
		if _, seen := s.visiting[obj]; seen {
			return nil, false
		}
		if !s.addBytes(2) {
			return nil, false
		}

		s.visiting[obj] = struct{}{}
		defer delete(s.visiting, obj)

		keys, err := safeObjectKeys(obj)
		if err != nil {
			return nil, false
		}
		if s.samplePreviews {
			// Reserve every key and a one-digit value before reading any
			// properties. The same reservation survives recursive conversion.
			for i, k := range keys {
				if s.sampler != nil && s.sampler.ambiguousKey(obj, k, keys) {
					s.oversized = true
					return nil, false
				}
				if !s.addBytes(1) || !s.addKey(k, i) {
					return nil, false
				}
			}
		}
		// A result with many keys can exceed the byte budget after just
		// a few properties. Avoid reserving a full map before we know.
		out := make(map[string]any, min(len(keys), (s.maxBytes-s.usedBytes)/4))
		for i, k := range keys {
			if s.samplePreviews {
				s.usedBytes--
			} else if !s.addKey(k, i) {
				return nil, false
			}
			propVal, err := safeGetPropErr(obj, k)
			if err != nil {
				return nil, false
			}
			val, ok := s.convertField(obj, k, propVal, depth+1)
			if !ok {
				s.rememberPrefix(obj, previewPrefix{fields: out, keys: keys, stoppedAt: k, value: propVal})
				return nil, false
			}
			out[k] = val
		}
		if s.samplePreviews && len(keys) != 0 {
			s.sampler.rememberKeys(out, keys)
		}
		return out, true

	default:
		return nil, false
	}
}

// --- Bounded deterministic preview formatter ---

type previewFormatter struct {
	*resultSampler
	maxBytes  int
	truncated bool
	omitted   bool
	mixed     bool
	regexps   map[*goja.Object]string
	buf       strings.Builder
}

func (f *previewFormatter) formatPreview(v goja.Value) (string, bool) {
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
	case int64, float64:
		if s.samplePreviews {
			if masked := redactNumber(x, redact); masked != x {
				s.needsMarshal = true
				return masked
			}
		}
	case string:
		if masked := redact(x); masked != x {
			s.needsMarshal = true
			return masked
		}
	case []any:
		for i, elem := range x {
			if s.scope.previewCanceled() {
				return nil
			}
			x[i] = s.redactValue(elem, redact)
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

func (f *previewFormatter) writeValue(v goja.Value, depth int) {
	if f.truncated {
		return
	}
	if v == nil || goja.IsUndefined(v) {
		f.mixed = true
		f.writeStr("undefined")
		return
	}
	if goja.IsNull(v) {
		f.writeStr("null")
		return
	}
	if goja.IsBigInt(v) {
		f.mixed = true
		f.writeStr(safeValueString(v) + "n")
		return
	}
	if sym, isSym := v.(*goja.Symbol); isSym {
		f.mixed = true
		desc := sym.String()
		if desc == "" {
			f.writeStr("Symbol()")
		} else {
			f.writeStr("Symbol(" + desc + ")")
		}
		return
	}
	if obj, isObj := v.(*goja.Object); isObj {
		f.writeObject(obj, depth)
		return
	}
	if js, ok := v.(goja.String); ok {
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
	}
	if goja.IsNumber(v) {
		if goja.IsNaN(v) {
			f.mixed = true
			f.writeStr("NaN")
			return
		}
		if goja.IsInfinity(v) {
			f.mixed = true
			f.writeStr(safeValueString(v))
			return
		}
		f.writeStr(safeValueString(v))
		return
	}
	if b, ok := v.Export().(bool); ok {
		if b {
			f.writeStr("true")
		} else {
			f.writeStr("false")
		}
		return
	}
	f.writeStr(safeValueString(v))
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
func (f *previewFormatter) writeField(obj *goja.Object, key string, depth int) {
	if !f.rt.samplePreviews {
		v, err := safeGetPropErr(obj, key)
		if err != nil {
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
	if d.isAccessor {
		f.writeStr(d.accessorLabel)
		return
	}
	if js, ok := d.value.(goja.String); ok && f.rt.redact != nil {
		m := f.fieldText(previewField{obj, key}, js, f.previewLimit()-previewRedactSlackBytes)
		f.writeMaskedString(m.first, m.whole)
		return
	}
	f.writeFieldValue(obj, key, d.value, depth)
}

// Collection entries need the same per-literal check as ordinary fields.
// Separate the key and value slots so aliases reuse the first mask.
func (f *previewFormatter) writeFieldValue(obj *goja.Object, key string, v goja.Value, depth int) {
	if !f.truncated && f.rt.samplePreviews && f.rt.redact != nil && v != nil && goja.IsNumber(v) {
		if masked, ok := f.number(previewField{obj, key}, v.Export()).(string); ok {
			f.writeMaskedString(masked, true)
			return
		}
	}
	f.writeValue(v, depth)
}

func (f *previewFormatter) writeObject(obj *goja.Object, depth int) {
	if f.rt.samplePreviews && isJSProxy(obj) {
		f.mixed = true
		f.writeStr("[Proxy]")
		return
	}
	if _, isFn := goja.AssertFunction(obj); isFn {
		f.mixed = true
		name := ""
		if f.rt.samplePreviews {
			name = f.rt.safeFuncName(f.vm, obj)
		} else if nameVal, ok := safeGetProp(obj, "name"); ok && nameVal != nil && goja.IsString(nameVal) {
			name = nameVal.String()
		}
		if name != "" {
			f.writeStr("[Function: " + name + "]")
		} else {
			f.writeStr("[Function (anonymous)]")
		}
		return
	}

	if et := obj.ExportType(); et != nil && et.String() == "*goja.Promise" {
		f.mixed = true
		f.writeStr("[Promise]")
		return
	}

	proto := obj.Prototype()
	cls := obj.ClassName()
	if cls != "Array" && (cls != "Object" || proto != nil && proto != f.rt.objectProto) {
		f.mixed = true
	}
	if proto != nil && f.rt.mapProto != nil && proto.SameAs(f.rt.mapProto) {
		f.writeCollection(obj, depth, true)
		return
	}
	if proto != nil && f.rt.setProto != nil && proto.SameAs(f.rt.setProto) {
		f.writeCollection(obj, depth, false)
		return
	}

	switch cls {
	case "Date":
		if f.rt.dateToISO != nil {
			if iso, err := safeCallCallable(f.rt.dateToISO, obj); err == nil && iso != nil && goja.IsString(iso) {
				f.writeStr("Date(" + iso.String() + ")")
				return
			}
		}
		if f.rt.samplePreviews {
			f.writeStr("Date(Invalid Date)")
			return
		}
		f.writeStr("Date(" + safeValueString(obj) + ")")
		return
	case "RegExp":
		if f.rt.samplePreviews || f.rt.redact != nil {
			f.writeRegExp(obj)
		} else {
			f.writeStr(safeValueString(obj))
		}
		return
	case "Error":
		if f.rt.samplePreviews {
			f.writeError(obj)
		} else {
			f.writeStr(safeValueString(obj))
		}
		return
	case "Array":
		f.writeArray(obj, depth)
		return
	}

	if _, seen := f.visiting[obj]; seen {
		f.writeStr("[Circular]")
		return
	}
	if depth >= maxPreviewDepth {
		f.omitted = true
		if !f.rt.samplePreviews {
			cls = describeJSObject(obj)
		}
		f.writeStr("[" + cls + "]")
		return
	}

	f.visiting[obj] = struct{}{}
	defer delete(f.visiting, obj)

	prefix := ""
	if cls != "Object" || !isPlainResultObject(obj, f.rt.objectProto) {
		desc := cls
		if !f.rt.samplePreviews {
			desc = describeJSObject(obj)
		} else if cls == "Object" && proto != nil {
			desc = f.className(proto)
		}
		if desc != "" && desc != "Object" {
			prefix = desc + " "
		}
	}

	keys, err := safeObjectKeys(obj)
	if err != nil {
		if !f.rt.samplePreviews {
			cls = describeJSObject(obj)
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

func (f *previewFormatter) writeArray(obj *goja.Object, depth int) {
	if _, seen := f.visiting[obj]; seen {
		f.writeStr("[Circular]")
		return
	}
	if depth >= maxPreviewDepth {
		f.omitted = true
		f.writeStr("[Array]")
		return
	}

	f.visiting[obj] = struct{}{}
	defer delete(f.visiting, obj)

	lenVal, err := safeGetPropErr(obj, "length")
	if err != nil {
		f.writeStr("[Array]")
		return
	}
	rawLen := lenVal.ToInteger()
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

func (f *previewFormatter) writeCollection(obj *goja.Object, depth int, isMap bool) {
	if _, seen := f.visiting[obj]; seen {
		f.writeStr("[Circular]")
		return
	}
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
		v, err := safeCallCallable(getSize, obj)
		if err != nil || !goja.IsNumber(v) {
			f.writeStr("[Object]")
			return
		}
		size = v.ToInteger()
		if depth > 0 && size > maxPreviewItems {
			f.truncated = true
			return
		}
	} else if val, ok := safeGetProp(obj, "size"); ok && val != nil {
		size = val.ToInteger()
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

	f.visiting[obj] = struct{}{}
	defer delete(f.visiting, obj)
	f.writeStr(" { ")
	count := 0
	cb := f.vm.ToValue(func(call goja.FunctionCall) goja.Value {
		if f.truncated || count >= maxPreviewItems {
			panic(errPreviewStop)
		}
		if count > 0 {
			f.writeStr(", ")
		}
		if isMap {
			f.writeFieldValue(obj, strconv.Itoa(2*count), call.Argument(1), depth+1)
			f.writeStr(" => ")
		}
		f.writeFieldValue(obj, strconv.Itoa(2*count+1), call.Argument(0), depth+1)
		count++
		return goja.Undefined()
	})
	_, _ = safeCallCallable(each, obj, cb)
	if size > int64(count) {
		f.writeStr(fmt.Sprintf(", ... %d more %s", size-int64(count), unit))
		f.truncated = true
	}
	f.writeStr(" }")
}

func safeCallCallable(fn goja.Callable, this goja.Value, args ...goja.Value) (val goja.Value, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			val = nil
			if e, ok := rec.(error); ok {
				err = e
				return
			}
			err = fmt.Errorf("%v", rec)
		}
	}()
	return fn(this, args...)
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

func trimToUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	// Step back until we land on a valid UTF-8 rune start boundary.
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
