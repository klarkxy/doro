package engine

import (
	"bytes"
	"encoding/json"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/MoeForge/moejs"
	moejsengine "github.com/MoeForge/moejs/engine"
)

// A truncated structured result is still a preview string on the wire.
// Reserve space for its outer JSON quotes and charge the escaped form of
// *all* samples, separators and omission markers.
func (p *resultSampler) structuredPreview(v any, maxBytes int) (ExecResult, bool) {
	var sample any
	if obj, ok := v.(*moejs.Object); ok {
		sample = p.container(obj, maxBytes-2, 0)
	} else if compact, ok := p.compactSnapshot(v, maxBytes-2); ok {
		sample = compact
	} else {
		sample = p.detached(v, maxBytes-2, 0)
	}
	if p.coverage.Kind == "" {
		return ExecResult{}, false
	}
	raw, ok := encodeSample(sample, maxBytes-2)
	if !ok {
		// The smallest array or object cannot fit. Keep the reference and
		// total in the receipt, without sending a broken JSON fragment.
		raw = ""
		if maxBytes >= 4 {
			if p.coverage.Kind == "array" {
				raw = "[]"
			} else {
				raw = "{}"
			}
		}
		p.coverage.Head, p.coverage.Tail = 0, 0
	}
	return ExecResult{HasResult: true, Preview: true, Truncated: true, Value: raw, Coverage: p.coverage}, true
}

const (
	minSampleBytes     = 7 // escaped JSON string containing one ellipsis
	maxSampleTextBytes = 512
)

type resultSampler struct {
	scope    *evalScope
	rt       *Runtime
	vm       *moejs.Runtime
	visiting map[*moejs.Object]struct{}
	coverage PreviewCoverage

	// Only this result can share masked fields between the non-JSON
	// formatter and the sampler. Never retain a JS object across turns.
	names     map[previewField]string
	texts     map[previewField]maskedText
	numbers   map[previewNumber]any
	ambiguous map[*moejs.Object]map[string]bool
	orders    map[reflect.Value]*snapshotKeys
	prefixes  map[*moejs.Object]previewPrefix

	// One whole-field conversion per sampler, never a mask shared across fields.
	lastNative *moejsengine.String
	lastUTF8   string
}

// On an early budget exit, keep the converted siblings of the failed
// field at each level. Only the unread suffix still needs live descriptors.
type previewPrefix struct {
	items      []any
	total      int64
	fields     map[string]any
	keys       []string
	hasStopped bool
	stoppedAt  string
	value      moejs.Value
}

func (s *jsonResultState) rememberPrefix(obj *moejs.Object, prefix previewPrefix) {
	// A detached prefix is safe for direct display only without redaction.
	if !s.samplePreviews || !s.oversized || s.sampler == nil || s.sampler.rt.redact != nil {
		return
	}
	if s.sampler.prefixes == nil {
		s.sampler.prefixes = make(map[*moejs.Object]previewPrefix)
	}
	s.sampler.prefixes[obj] = prefix
}

// Keep JS enumeration order per detached map, even for different snapshots
// of the same object. Use original names for selection and only final names
// for lookup and display, including collision suffixes.
type snapshotKeys struct {
	original []string
	renamed  map[string]string
}

func (p *resultSampler) rememberKeys(obj map[string]any, keys []string) {
	if p.orders == nil {
		p.orders = make(map[reflect.Value]*snapshotKeys)
	}
	p.orders[reflect.ValueOf(obj)] = &snapshotKeys{original: keys}
}

func (p *resultSampler) moveKeys(from, to map[string]any) *snapshotKeys {
	order := p.orders[reflect.ValueOf(from)]
	delete(p.orders, reflect.ValueOf(from))
	order.renamed = make(map[string]string)
	p.orders[reflect.ValueOf(to)] = order
	return order
}

func (s snapshotKeys) name(key string) string {
	if masked, ok := s.renamed[key]; ok {
		return masked
	}
	return key
}

type previewField struct {
	obj *moejs.Object
	key string
}

// A getter can return different numbers on successive visits to the same field.
type previewNumber struct {
	field previewField
	value any
}

type maskedText struct {
	first, last string
	whole       bool
}

func (p *resultSampler) name(obj *moejs.Object, key string) string {
	if p.scope.previewCanceled() {
		return ""
	}
	if p.rt.redact == nil {
		return key
	}
	field := previewField{obj, key}
	if name, ok := p.names[field]; ok {
		return name
	}
	if p.names == nil {
		p.names = make(map[previewField]string)
	}
	name := p.rt.redact(key)
	p.names[field] = name
	return name
}

func encodeSample(value any, room int) (string, bool) {
	b, err := json.Marshal(value)
	if err != nil || len(b) > room {
		return "", false
	}
	s := string(b)
	return s, len(takeJSONText(s, room, false)) == len(s)
}

// Keep descriptor reads bounded even for sparse arrays and aliased trees.
// Additional sampling (especially the tail) must never run user getters.
func (p *resultSampler) field(parent any, key string, room, textRoom, depth int) any {
	if p.scope.previewCanceled() {
		return nil
	}
	switch data := parent.(type) {
	case []any:
		index, _ := strconv.Atoi(key)
		return p.detached(data[index], room, depth)
	case map[string]any:
		if _, text := data[key].(string); text {
			room = textRoom
		}
		return p.detached(data[key], room, depth)
	}
	obj := parent.(*moejs.Object)
	const omitted = "…"
	var value moejs.Value
	hasValue := false
	if prefix, ok := p.prefixes[obj]; ok {
		if prefix.items != nil {
			if i, err := strconv.Atoi(key); err == nil && i >= 0 && i < len(prefix.items) {
				return p.detached(prefix.items[i], room, depth)
			}
		} else if _, known := prefix.fields[key]; known {
			return p.field(prefix.fields, key, room, textRoom, depth)
		}
		if prefix.hasStopped && key == prefix.stoppedAt {
			value = prefix.value
			hasValue = true
		}
	}
	if !hasValue {
		d := p.rt.safeOwnPropDesc(p.vm, obj, key)
		if d.readErr != nil || !d.exists || d.isAccessor {
			return omitted
		}
		value = d.value
	}
	switch value.Type() {
	case moejsengine.TypeString:
		return p.text(previewField{obj, key}, value.AsString(), textRoom)
	case moejsengine.TypeObject:
		return p.container(value.AsObject(), room, depth)
	case moejsengine.TypeNull:
		return nil
	case moejsengine.TypeBoolean:
		return value.AsBool()
	case moejsengine.TypeNumber:
		f := value.AsNumber()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return omitted
		}
		sample := exportJSNumber(f)
		if p.rt.redact != nil {
			sample = p.number(previewField{obj, key}, sample)
		}
		return sample
	default:
		// undefined, hole, symbol, bigint
		return omitted
	}
}

func (p *resultSampler) fieldText(field previewField, js *moejsengine.String, room int) maskedText {
	if p.scope.previewCanceled() {
		return maskedText{}
	}
	if m, ok := p.texts[field]; ok {
		return m
	}
	// An alias can get a larger slot later. Mask once with enough context
	// for any sample, or for the mixed formatter's larger first pass.
	limit := max(room, maxSampleTextBytes)
	m := p.maskText(js, limit+previewRedactSlackBytes)
	if p.rt.redact != nil {
		if p.texts == nil {
			p.texts = make(map[previewField]maskedText)
		}
		cached := m.forCache(limit)
		p.texts[field] = cached
		if cached.whole {
			return cached // The sample itself must not pin a larger backing string.
		}
	}
	return m
}

func (p *resultSampler) maskText(js *moejsengine.String, limit int) maskedText {
	// Opaque redactors need the entire field up to stringEdges' native
	// limit. A repeated UTF-16 value would otherwise allocate a fresh
	// conversion for every key.
	if p.rt.redact != nil && p.rt.redactPreviewEdge == nil {
		if n := js.Len(); n > maxSampleTextBytes && n <= DefaultMaxResultBytes {
			if p.lastNative == nil || (p.lastNative != js && !js.Equals(p.lastNative)) {
				p.lastNative, p.lastUTF8 = js, js.GoString()
			}
			s := p.rt.redact(p.lastUTF8)
			return maskedText{s, s, true}
		}
	}
	first, last, w := p.rt.stringEdges(js, limit, p.scope)
	return maskedText{first, last, w.whole}
}

// Clone even short masks: the redactor may return a slice of a large UTF-8
// conversion. Only the formatter can reuse a whole field over the sample cap,
// and it stops as soon as the output exceeds its budget.
func (m maskedText) forCache(limit int) maskedText {
	if m.whole && len(m.first) <= limit {
		s := strings.Clone(m.first)
		return maskedText{s, s, true}
	}
	// sampleText spends at most a quarter of a slot on each escaped edge.
	const edge = maxSampleTextBytes / 4
	return maskedText{
		first: strings.Clone(takeJSONText(m.first, edge, false)),
		last:  strings.Clone(takeJSONText(m.last, edge, true)),
	}
}

func (p *resultSampler) text(field previewField, js *moejsengine.String, room int) string {
	// A single field is only a sample. Do not let it consume the result.
	room = min(room, maxSampleTextBytes)
	return sampleText(p.fieldText(field, js, room), room)
}

func sampleText(m maskedText, room int) string {
	if m.whole && len(m.first) <= room {
		if _, ok := encodeSample(m.first, room); ok {
			return m.first
		}
	}
	// Each escape can double again inside the outer preview string.
	budget := (room - 4) / 2
	if budget < 5 {
		return "…"
	}
	return takeJSONText(m.first, (budget-3)/2, false) + "…" + takeJSONText(m.last, (budget-3)/2, true)
}

func (p *resultSampler) ensureVisiting() map[*moejs.Object]struct{} {
	if p.visiting == nil {
		p.visiting = make(map[*moejs.Object]struct{})
	}
	return p.visiting
}

func (p *resultSampler) container(obj *moejs.Object, room, depth int) any {
	if _, seen := p.visiting[obj]; seen || depth >= maxPreviewDepth || isJSProxy(obj) {
		return "…"
	}
	visiting := p.ensureVisiting()
	visiting[obj] = struct{}{}
	defer delete(visiting, obj)
	if prefix, ok := p.prefixes[obj]; ok {
		if prefix.items != nil {
			return p.array(obj, prefix.total, room, depth)
		}
		return p.object(obj, snapshotKeys{original: prefix.keys}, room, depth)
	}
	switch obj.Class() {
	case moejsengine.ClassArray:
		if n, ok := p.rt.safeArrayLength(p.vm, obj); ok {
			return p.array(obj, n, room, depth)
		}
	case moejsengine.ClassObject:
		if isPlainSnapshotObject(obj, p.rt.objectProto) {
			if keys, err := previewObjectKeys(p.vm.Realm(), obj); err == nil {
				return p.object(obj, snapshotKeys{original: keys}, room, depth)
			}
		}
	}
	return "…"
}

func (p *resultSampler) array(obj any, total int64, room, depth int) any {
	if depth == 0 {
		p.coverage = PreviewCoverage{Kind: "array", Total: total}
	}
	// Reserve a fair share for the last group even if the first is huge.
	count := int(min(total, int64(min(maxPreviewItems, max(2, room/192)))))
	// A marker for a single missing entry can be larger than a useful
	// sample of that entry, especially between two very long values.
	if total == int64(count)+1 && count < maxPreviewItems {
		count++
	}
	out := make([]any, 0, count+1)
	if count == 0 {
		return out
	}
	gap := total - int64(count)
	remaining := room - 2 - (count - 1)
	if gap > 0 {
		// {"omitted":N}, including escaped quotes and one separator.
		remaining -= len(`{\"omitted\":},`) + len(strconv.FormatInt(gap, 10))
	}
	share := remaining / count
	if share < 1 {
		if depth != 0 {
			return "…"
		}
		return out
	}
	head := (count + 1) / 2
	var borrowed []int
	for i := range count {
		index := int64(i)
		if i == head && gap > 0 {
			out = append(out, map[string]any{"omitted": gap})
		}
		if i >= head {
			index += gap
		}
		value := p.field(obj, strconv.FormatInt(index, 10), share, share, depth+1)
		// Check the entire child, including nested omission markers, on
		// both the live and detached paths. Numbers are indivisible: let
		// them share unused bytes before replacing any with an ellipsis.
		switch value.(type) {
		case int64, float64:
			if raw, ok := encodeSample(value, remaining); !ok {
				value = "…"
			} else if len(raw) > max(share, minSampleBytes) {
				borrowed = append(borrowed, len(out))
			}
		default:
			if _, ok := encodeSample(value, share); !ok {
				value = "…"
			}
		}
		out = append(out, value)
	}
	if len(borrowed) > 0 {
		if _, ok := encodeSample(out, room); !ok {
			for _, i := range borrowed {
				out[i] = "…"
			}
		}
	}
	if depth == 0 {
		p.coverage.Head = int64(head)
		p.coverage.Tail = int64(count - head)
	}
	return out
}

// Prefer identifiers and paths, then alternate between the first and last
// enumerable keys. Keys are never shortened into ambiguous new names.
func sampleKeys(keys []string, count int) []string {
	if len(keys) <= count {
		return keys
	}
	out := make([]string, 0, count)
	for _, key := range keys {
		switch key {
		case "id", "path":
			out = append(out, key)
		}
	}
	for i := 0; len(out) < count; i++ {
		j := i / 2
		if i%2 != 0 {
			j = len(keys) - 1 - j
		}
		if keys[j] != "id" && keys[j] != "path" {
			out = append(out, keys[j])
		}
	}
	return out
}

func (p *resultSampler) object(obj any, fields snapshotKeys, room, depth int) any {
	keys := fields.original
	total := len(keys)
	if depth == 0 {
		p.coverage = PreviewCoverage{Kind: "object", Total: int64(total)}
	}
	selected := sampleKeys(keys, min(maxPreviewItems, max(4, room/128)))
	out := make(map[string]any, len(selected))
	type member struct {
		name       string
		identifier bool
		share      int
	}
	var order []member
	if total == 0 {
		return out
	}
	// Charge each key for a comma, then return the first comma's byte.
	remaining := room - 2 + 1
	if len(selected) < total {
		remaining -= len(`{\"omitted\":,\"sample\":}`) + len(strconv.Itoa(total-len(selected)))
	}
	share := remaining / len(selected)
	for _, k := range selected {
		keyName := fields.name(k)
		if len(keyName) > max(0, share)+previewRedactSlackBytes {
			continue
		}
		name := keyName
		if live, ok := obj.(*moejs.Object); ok {
			if p.ambiguousKey(live, k, keys) {
				continue
			}
			name = p.name(live, k)
		}
		if _, collision := out[name]; collision {
			continue
		}
		encoded, err := json.Marshal(name)
		if err != nil {
			continue
		}
		key, _ := json.Marshal(string(encoded))
		// The two outer quotes cancel the colon and comma allowance.
		identifier := k == "id" || k == "path"
		fair := share - len(key)
		budget := fair
		if identifier {
			// Let short identifiers borrow unused space. Nested containers
			// still get only their share to keep recursive work bounded.
			budget = remaining - len(key)
		}
		if budget < 1 {
			continue
		}
		value := p.field(obj, keyName, max(1, fair), budget, depth+1)
		if _, ok := encodeSample(value, budget); !ok {
			if budget < minSampleBytes {
				continue
			}
			value = "…"
		}
		out[name] = value
		order = append(order, member{name, identifier, fair})
	}
	// Try the entire selection first. If a large identifier crowds out
	// other fields, shorten its already masked sample before dropping keys.
	for len(order) > 0 {
		result := out
		if len(out) != total {
			result = map[string]any{"omitted": total - len(out), "sample": out}
		}
		if _, ok := encodeSample(result, room); ok {
			if depth == 0 {
				p.coverage.Head = int64(len(out))
			}
			return result
		}
		shortened := false
		for _, m := range order {
			if !m.identifier || m.share < minSampleBytes {
				continue
			}
			value := out[m.name]
			if _, fits := encodeSample(value, m.share); fits {
				continue
			}
			out[m.name] = "…"
			if s, ok := value.(string); ok {
				out[m.name] = sampleText(maskedText{first: s, last: s, whole: true}, m.share)
			}
			shortened = true
		}
		if shortened {
			continue
		}
		drop := len(order) - 1
		for i := drop; i >= 0; i-- {
			if !order[i].identifier {
				drop = i
				break
			}
		}
		delete(out, order[drop].name)
		order = slices.Delete(order, drop, drop+1)
	}
	if depth == 0 {
		p.coverage.Head = 0
		// A fully masked snapshot may contain only an oversized renamed
		// key. Show it as preview text, never as a partial field name.
		if _, detached := obj.(map[string]any); detached && total == 1 {
			name := fields.name(keys[0])
			hint := map[string]any{"omitted": 1, "keyPreview": sampleText(maskedText{first: name, last: name, whole: true}, room-32)}
			if _, ok := encodeSample(hint, room); ok {
				return hint
			}
		}
	}
	wrapped := map[string]any{"omitted": total, "sample": out}
	if _, ok := encodeSample(wrapped, room); ok {
		return wrapped
	}
	if depth != 0 {
		return "…"
	}
	p.coverage.Head = 0
	return map[string]any{}
}

// Encode an already detached and redacted tree. Never re-enter the VM or
// invoke the redactor again after the first complete snapshot failed to fit.
func (p *resultSampler) detached(value any, room, depth int) any {
	switch v := value.(type) {
	case string:
		return sampleText(maskedText{first: v, last: v, whole: true}, min(room, maxSampleTextBytes))
	case []any:
		if depth < maxPreviewDepth {
			return p.array(v, int64(len(v)), room, depth)
		}
	case map[string]any:
		if depth < maxPreviewDepth {
			if len(v) == 0 {
				return v
			}
			return p.object(v, *p.orders[reflect.ValueOf(v)], room, depth)
		}
	default:
		return value
	}
	return "…"
}

const smallIntTableLimit = 10000

var (
	smallIntOnce sync.Once
	smallIntBuf  string
	smallIntOffs [smallIntTableLimit + 1]uint32
	smallIntVals [smallIntTableLimit]int64
	smallIntAny  [smallIntTableLimit]any
)

func initSmallIntStrings() {
	var b strings.Builder
	b.Grow(smallIntTableLimit * 4)
	var tmp [16]byte
	for i := range smallIntTableLimit {
		smallIntOffs[i] = uint32(b.Len())
		b.Write(strconv.AppendInt(tmp[:0], int64(i), 10))
		smallIntVals[i] = int64(i)
		smallIntAny[i] = smallIntVals[i]
	}
	smallIntOffs[smallIntTableLimit] = uint32(b.Len())
	smallIntBuf = b.String()
}

func boxInt64(n int64) any {
	if n >= 0 && n < smallIntTableLimit {
		smallIntOnce.Do(initSmallIntStrings)
		return smallIntAny[n]
	}
	return n
}

func formatInt64(n int64) string {
	if n >= 0 && n < smallIntTableLimit {
		smallIntOnce.Do(initSmallIntStrings)
		return smallIntBuf[smallIntOffs[n]:smallIntOffs[n+1]]
	}
	return strconv.FormatInt(n, 10)
}

// redactInt64 redacts an int64 without boxing into any or invoking efaceeq.
// Returns (masked, true, false) when replaced, ("", false, false) when unchanged,
// or ("", false, true) when canceled.
func redactInt64(n int64, redact func(string) string, canceled func() bool) (string, bool, bool) {
	var raw string
	if n >= 0 && n < smallIntTableLimit {
		raw = smallIntBuf[smallIntOffs[n]:smallIntOffs[n+1]]
	} else {
		raw = strconv.FormatInt(n, 10)
	}
	masked := redact(raw)
	if canceled != nil && canceled() {
		return "", false, true
	}
	changed := masked != raw
	// For integers strictly within (-1e6, 1e6), float64(n) is exact and both
	// 'f' and 'g' produce the exact same decimal spelling as raw.
	if n <= -1_000_000 || n >= 1_000_000 {
		number := float64(n)
		var buf [32]byte
		formats := []byte{'g'}
		if n < MinSafeInteger || n > MaxSafeInteger {
			formats = []byte{'f', 'g'}
		}
		var prevBuf [32]byte
		prev := append(prevBuf[:0], raw...)
		for _, format := range formats {
			if canceled != nil && canceled() {
				return "", false, true
			}
			altBytes := strconv.AppendFloat(buf[:0], number, format, -1, 64)
			if !bytes.Equal(altBytes, prev) && string(altBytes) != raw {
				text := string(altBytes)
				if alt := redact(text); alt != text {
					if canceled != nil && canceled() {
						return "", false, true
					}
					if changed && masked != alt {
						return "***", true, false
					}
					masked, changed = alt, true
				}
			}
			prev = append(prevBuf[:0], altBytes...)
		}
	}
	if changed {
		if strings.ContainsAny(masked, "0123456789") {
			return "***", true, false
		}
		return masked, true, false
	}
	return "", false, false
}

// appendJSONFloat formats a finite float64 identically to encoding/json.Marshal.
func appendJSONFloat(dst []byte, f float64) []byte {
	abs := math.Abs(f)
	fmtByte := byte('f')
	if abs != 0 && (abs < 1e-6 || abs >= 1e21) {
		fmtByte = 'e'
	}
	dst = strconv.AppendFloat(dst, f, fmtByte, -1, 64)
	if fmtByte == 'e' {
		// Match encoding/json: clean up e-09 to e-9.
		n := len(dst)
		if n >= 4 && dst[n-4] == 'e' && dst[n-3] == '-' && dst[n-2] == '0' {
			dst[n-2] = dst[n-1]
			dst = dst[:n-1]
		}
	}
	return dst
}

// A registered literal may also be the JSON spelling of a number. Keep
// its numeric type unless the configured redactor actually replaced it.
func redactNumber(value any, redact func(string) string) any {
	return redactNumberWhile(value, redact, nil)
}

func redactNumberWhile(value any, redact func(string) string, canceled func() bool) any {
	if canceled != nil && canceled() {
		return nil
	}
	switch n := value.(type) {
	case int64:
		smallIntOnce.Do(initSmallIntStrings)
		masked, changed, isCanceled := redactInt64(n, redact, canceled)
		if isCanceled {
			return nil
		}
		if changed {
			return masked
		}
		return value

	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return value
		}
		var rawBuf [32]byte
		rawBytes := appendJSONFloat(rawBuf[:0], n)
		raw := string(rawBytes)
		masked := redact(raw)
		if canceled != nil && canceled() {
			return nil
		}
		changed := masked != raw
		abs := math.Abs(n)
		// For 0 or [1e-4, 1e6), JSON, 'f', and 'g' all produce identical spellings.
		if abs != 0 && (abs < 1e-4 || abs >= 1e6) {
			formats := []byte{'f', 'g'}
			// In [1e-6, 1e21), JSON uses 'f', so 'f' is identical to raw.
			if abs >= 1e-6 && abs < 1e21 {
				formats = []byte{'g'}
			}
			var altBuf, prevBuf [32]byte
			prev := append(prevBuf[:0], rawBytes...)
			for _, format := range formats {
				if canceled != nil && canceled() {
					return nil
				}
				altBytes := strconv.AppendFloat(altBuf[:0], n, format, -1, 64)
				if !bytes.Equal(altBytes, rawBytes) && !bytes.Equal(altBytes, prev) {
					text := string(altBytes)
					if alt := redact(text); alt != text {
						if canceled != nil && canceled() {
							return nil
						}
						if changed && masked != alt {
							return "***"
						}
						masked, changed = alt, true
					}
				}
				prev = append(prevBuf[:0], altBytes...)
			}
		}
		if changed {
			if strings.ContainsAny(masked, "0123456789") {
				return "***"
			}
			return masked
		}
		return value

	default:
		return value
	}
}

func (p *resultSampler) number(field previewField, value any) any {
	if p.scope.previewCanceled() {
		return nil
	}
	key := previewNumber{field, value}
	if masked, ok := p.numbers[key]; ok {
		return masked
	}
	if p.numbers == nil {
		p.numbers = make(map[previewNumber]any)
	}
	masked := redactNumberWhile(value, p.rt.redact, p.scope.previewCanceled)
	if p.scope.previewCanceled() {
		return nil
	}
	p.numbers[key] = masked
	return masked
}

// A lone surrogate and a literal U+FFFD decode to the same Go key. A
// unique decoded name is safe only if the exact replacement-character
// spelling is itself enumerable. Hidden properties must never supply values.
func (p *resultSampler) ambiguousKey(obj *moejs.Object, key string, keys []string) bool {
	if !strings.ContainsRune(key, '\ufffd') {
		return false
	}
	if p.ambiguous == nil {
		p.ambiguous = make(map[*moejs.Object]map[string]bool)
	}
	duplicates, cached := p.ambiguous[obj]
	if !cached {
		duplicates = make(map[string]bool)
		for _, k := range keys {
			if strings.ContainsRune(k, '\ufffd') {
				_, seen := duplicates[k]
				duplicates[k] = seen
			}
		}
		p.ambiguous[obj] = duplicates
	}
	return duplicates[key] || !p.rt.safeOwnPropDesc(p.vm, obj, key).enumerable
}

// Retry the mixed formatter only when reserving later array slots stopped
// a string that previously fit. It reads data descriptors, never more getters.
func (s *jsonResultState) checkMixedArray(value moejs.Value, i, n int) {
	if !value.IsString() || !s.samplePreviews || !s.oversized || s.sampler.rt.redact == nil || i+1 >= n || n > maxPreviewItems {
		return
	}
	// Each following slot holds one digit and its comma. The current
	// string still needs its two quotes.
	room := s.maxBytes - s.usedBytes + 2*(n-i-1) - 2
	_, s.tryMixed = fitJSString(value.AsString(), room)
}

// Keep structured coverage for oversized JSON. Only a complete mixed
// rendering (including nested non-JSON members) can supersede the sample.
func (s *jsonResultState) preview(v moejs.Value) ExecResult {
	p, limit := s.sampler, s.maxBytes
	if s.samplePreviews && s.oversized && !s.tryMixed {
		if v.IsString() {
			return p.rt.textPreview(v.AsString(), limit, p.scope)
		}
		if v.IsObject() {
			if sample, ok := p.structuredPreview(v.AsObject(), limit); ok {
				return sample
			}
		}
	}
	f := previewFormatter{resultSampler: p, maxBytes: limit}
	text, trunc := f.formatPreview(v)
	if s.samplePreviews && (trunc || s.tryMixed && !f.mixed) {
		if v.IsObject() {
			if sample, ok := p.structuredPreview(v.AsObject(), limit); ok {
				return sample
			}
		}
	}
	if s.oversized && !trunc && (!s.tryMixed || !f.mixed) {
		if !s.samplePreviews {
			text = forceTruncateUTF8(text, limit)
		}
		trunc = true
	}
	return ExecResult{HasResult: true, Value: text, Preview: true, Truncated: trunc}
}
