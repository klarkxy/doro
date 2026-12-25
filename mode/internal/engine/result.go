package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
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
	defer func() {
		if rec := recover(); rec != nil {
			repanicInterrupt(rec)
			raw := fmt.Sprintf("[Unserializable value: %v]", rec)
			if r.redact != nil {
				raw = r.redact(raw)
			}
			msg, trunc := truncateUTF8(raw, maxBytes)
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
		preview, trunc := truncateUTF8(raw, maxBytes)
		return ExecResult{
			HasResult: true,
			IsUndef:   true,
			Value:     preview,
			Preview:   true,
			Truncated: trunc,
		}
	}

	val, ok, oversized := r.tryConvertJSONResult(v, maxBytes)
	if ok {
		if r.redact != nil {
			val = redactValue(val, r.redact)
		}
		encoded, err := json.Marshal(val)
		if err == nil {
			if len(encoded) <= maxBytes {
				return ExecResult{
					HasResult: true,
					Value:     val,
				}
			}
			preview, _ := truncateUTF8(string(encoded), maxBytes)
			return ExecResult{
				HasResult: true,
				Value:     preview,
				Preview:   true,
				Truncated: true,
			}
		}
	}

	preview, trunc := r.formatPreview(vm, v, maxBytes)
	if oversized && !trunc {
		// Structure exceeded byte budget even if preview representation happened to fit;
		// ensure the caller always receives an explicit Truncated signal.
		preview = forceTruncateUTF8(preview, maxBytes)
		trunc = true
	}
	return ExecResult{
		HasResult: true,
		Value:     preview,
		Preview:   true,
		Truncated: trunc,
	}
}

type jsonResultState struct {
	objectProto *goja.Object
	maxBytes    int
	usedBytes   int
	oversized   bool
	visiting    map[*goja.Object]struct{}
}

func (s *jsonResultState) addBytes(n int) bool {
	if n < 0 || s.usedBytes > s.maxBytes-n {
		s.oversized = true
		return false
	}
	s.usedBytes += n
	return true
}

func (r *Runtime) tryConvertJSONResult(v goja.Value, maxBytes int) (any, bool, bool) {
	st := &jsonResultState{
		objectProto: r.objectProto,
		maxBytes:    maxBytes,
		visiting:    make(map[*goja.Object]struct{}),
	}
	val, ok := st.convert(v, 0)
	return val, ok, st.oversized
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
	if goja.IsString(v) {
		str := v.String()
		if !s.addBytes(len(str) + 2) {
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
			if !s.addBytes(len(strconv.FormatInt(num, 10))) {
				return nil, false
			}
			return num, true
		case float64:
			if math.IsNaN(num) || math.IsInf(num, 0) {
				return nil, false
			}
			if !s.addBytes(len(strconv.FormatFloat(num, 'g', -1, 64))) {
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
		// Each array element takes at least 1 byte (+ separator), so length > maxBytes guarantees overflow.
		if rawLen > int64(s.maxBytes) {
			s.oversized = true
			return nil, false
		}

		s.visiting[obj] = struct{}{}
		defer delete(s.visiting, obj)

		n := int(rawLen)
		arr := make([]any, 0, min(n, 256))
		for i := range n {
			if i > 0 && !s.addBytes(1) {
				return nil, false
			}
			elemVal, err := safeGetPropErr(obj, strconv.Itoa(i))
			if err != nil {
				return nil, false
			}
			elem, ok := s.convert(elemVal, depth+1)
			if !ok {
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
		out := make(map[string]any, len(keys))
		for i, k := range keys {
			sep := 1
			if i > 0 {
				sep++
			}
			if !s.addBytes(len(k) + 2 + sep) {
				return nil, false
			}
			propVal, err := safeGetPropErr(obj, k)
			if err != nil {
				return nil, false
			}
			val, ok := s.convert(propVal, depth+1)
			if !ok {
				return nil, false
			}
			out[k] = val
		}
		return out, true

	default:
		return nil, false
	}
}

func isPlainResultObject(obj *goja.Object, objectProto *goja.Object) bool {
	if obj == nil {
		return false
	}
	if et := obj.ExportType(); et != nil {
		if et.String() == "*goja.Promise" {
			return false
		}
	}
	proto := obj.Prototype()
	if proto == nil {
		return true
	}
	return objectProto != nil && proto.SameAs(objectProto)
}

// --- Bounded deterministic preview formatter ---

type previewFormatter struct {
	rt        *Runtime
	vm        *goja.Runtime
	maxBytes  int
	truncated bool
	buf       strings.Builder
	visiting  map[*goja.Object]struct{}
}

func (r *Runtime) formatPreview(vm *goja.Runtime, v goja.Value, maxBytes int) (string, bool) {
	f := &previewFormatter{
		rt:       r,
		vm:       vm,
		maxBytes: maxBytes,
		visiting: make(map[*goja.Object]struct{}),
	}
	f.writeValue(v, 0)
	s := f.buf.String()
	if r.redact != nil {
		s = r.redact(s)
	}
	if f.truncated || len(s) > maxBytes {
		return forceTruncateUTF8(s, maxBytes), true
	}
	return s, false
}

// redactValue recursively applies redact to string values and map keys/values
// in converted Go egress values without touching any live JS objects in the VM.
func redactValue(v any, redact func(string) string) any {
	if redact == nil || v == nil {
		return v
	}
	switch x := v.(type) {
	case string:
		return redact(x)
	case []any:
		out := make([]any, len(x))
		for i, elem := range x {
			out[i] = redactValue(elem, redact)
		}
		return out
	case map[string]any:
		if len(x) == 0 {
			return map[string]any{}
		}
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		if len(keys) > 1 {
			slices.Sort(keys)
		}
		out := make(map[string]any, len(x))
		for _, k := range keys {
			rk := redact(k)
			if _, exists := out[rk]; exists {
				for idx := 2; ; idx++ {
					cand := fmt.Sprintf("%s [%d]", rk, idx)
					if _, taken := out[cand]; !taken {
						rk = cand
						break
					}
				}
			}
			out[rk] = redactValue(x[k], redact)
		}
		return out
	default:
		return v
	}
}

func (f *previewFormatter) slackBytes() int {
	if f.rt != nil && f.rt.redact != nil {
		return previewRedactSlackBytes
	}
	return previewSlackBytes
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
	remaining := (f.maxBytes + f.slackBytes()) - f.buf.Len()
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
		f.writeStr("undefined")
		return
	}
	if goja.IsNull(v) {
		f.writeStr("null")
		return
	}
	if goja.IsBigInt(v) {
		f.writeStr(safeValueString(v) + "n")
		return
	}
	if sym, isSym := v.(*goja.Symbol); isSym {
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
	if goja.IsString(v) {
		str := v.String()
		if depth == 0 {
			f.writeStr(str)
			return
		}
		// Avoid quoting gigantic strings before checking bounds while keeping
		// enough slack for redaction to match long secrets near the truncation boundary.
		// Redact the raw JS string before strconv.Quote so secrets containing quotes,
		// backslashes, or newlines are scrubbed before escaping alters their literal form.
		maxUnquoted := f.maxBytes + f.slackBytes()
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
			f.writeStr("NaN")
			return
		}
		if goja.IsInfinity(v) {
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

func (f *previewFormatter) writeObject(obj *goja.Object, depth int) {
	if _, isFn := goja.AssertFunction(obj); isFn {
		name := ""
		if nameVal, ok := safeGetProp(obj, "name"); ok && nameVal != nil && goja.IsString(nameVal) {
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
		f.writeStr("[Promise]")
		return
	}

	proto := obj.Prototype()
	if proto != nil && f.rt.mapProto != nil && proto.SameAs(f.rt.mapProto) {
		f.writeMap(obj, depth)
		return
	}
	if proto != nil && f.rt.setProto != nil && proto.SameAs(f.rt.setProto) {
		f.writeSet(obj, depth)
		return
	}

	cls := obj.ClassName()
	switch cls {
	case "Date":
		if f.rt.dateToISO != nil {
			if iso, err := safeCallCallable(f.rt.dateToISO, obj); err == nil && iso != nil && goja.IsString(iso) {
				f.writeStr("Date(" + iso.String() + ")")
				return
			}
		}
		f.writeStr("Date(" + safeValueString(obj) + ")")
		return
	case "RegExp", "Error":
		f.writeStr(safeValueString(obj))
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
		f.writeStr("[" + describeJSObject(obj) + "]")
		return
	}

	f.visiting[obj] = struct{}{}
	defer delete(f.visiting, obj)

	prefix := ""
	if cls != "Object" || !isPlainResultObject(obj, f.rt.objectProto) {
		desc := describeJSObject(obj)
		if desc != "" && desc != "Object" {
			prefix = desc + " "
		}
	}

	keys, err := safeObjectKeys(obj)
	if err != nil {
		f.writeStr(fmt.Sprintf("[%s: %v]", describeJSObject(obj), err))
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
		f.writeStr(k + ": ")
		propVal, pErr := safeGetPropErr(obj, k)
		if pErr != nil {
			f.writeStr(fmt.Sprintf("[Getter threw: %v]", pErr))
			continue
		}
		f.writeValue(propVal, depth+1)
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
		elemVal, pErr := safeGetPropErr(obj, strconv.Itoa(i))
		if pErr != nil {
			f.writeStr(fmt.Sprintf("[Getter threw: %v]", pErr))
			continue
		}
		f.writeValue(elemVal, depth+1)
	}
	if rawLen > int64(limit) {
		f.writeStr(fmt.Sprintf(", ... %d more items", rawLen-int64(limit)))
		f.truncated = true
	}
	f.writeStr(" ]")
}

func (f *previewFormatter) writeMap(obj *goja.Object, depth int) {
	if _, seen := f.visiting[obj]; seen {
		f.writeStr("[Circular]")
		return
	}
	size := int64(0)
	if szVal, ok := safeGetProp(obj, "size"); ok && szVal != nil {
		size = szVal.ToInteger()
	}
	if depth >= maxPreviewDepth {
		f.writeStr(fmt.Sprintf("Map(%d)", size))
		return
	}

	f.visiting[obj] = struct{}{}
	defer delete(f.visiting, obj)

	if size == 0 || f.rt.mapForEach == nil || f.vm == nil {
		f.writeStr(fmt.Sprintf("Map(%d) {}", size))
		return
	}

	f.writeStr(fmt.Sprintf("Map(%d) { ", size))
	count := 0
	cb := f.vm.ToValue(func(call goja.FunctionCall) goja.Value {
		if f.truncated || count >= maxPreviewItems {
			panic(errPreviewStop)
		}
		if count > 0 {
			f.writeStr(", ")
		}
		f.writeValue(call.Argument(1), depth+1)
		f.writeStr(" => ")
		f.writeValue(call.Argument(0), depth+1)
		count++
		return goja.Undefined()
	})
	_, _ = safeCallCallable(f.rt.mapForEach, obj, cb)
	if size > int64(count) {
		f.writeStr(fmt.Sprintf(", ... %d more entries", size-int64(count)))
		f.truncated = true
	}
	f.writeStr(" }")
}

func (f *previewFormatter) writeSet(obj *goja.Object, depth int) {
	if _, seen := f.visiting[obj]; seen {
		f.writeStr("[Circular]")
		return
	}
	size := int64(0)
	if szVal, ok := safeGetProp(obj, "size"); ok && szVal != nil {
		size = szVal.ToInteger()
	}
	if depth >= maxPreviewDepth {
		f.writeStr(fmt.Sprintf("Set(%d)", size))
		return
	}

	f.visiting[obj] = struct{}{}
	defer delete(f.visiting, obj)

	if size == 0 || f.rt.setForEach == nil || f.vm == nil {
		f.writeStr(fmt.Sprintf("Set(%d) {}", size))
		return
	}

	f.writeStr(fmt.Sprintf("Set(%d) { ", size))
	count := 0
	cb := f.vm.ToValue(func(call goja.FunctionCall) goja.Value {
		if f.truncated || count >= maxPreviewItems {
			panic(errPreviewStop)
		}
		if count > 0 {
			f.writeStr(", ")
		}
		f.writeValue(call.Argument(0), depth+1)
		count++
		return goja.Undefined()
	})
	_, _ = safeCallCallable(f.rt.setForEach, obj, cb)
	if size > int64(count) {
		f.writeStr(fmt.Sprintf(", ... %d more items", size-int64(count)))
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
