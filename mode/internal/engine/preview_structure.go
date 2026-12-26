package engine

import (
	"encoding/json"
	"strconv"

	"github.com/dop251/goja"
)

// A truncated structured result is still a preview string on the wire.
// Reserve space for its outer JSON quotes and charge the escaped form of
// *all* samples, separators and omission markers.
func (r *Runtime) structuredPreview(vm *goja.Runtime, v goja.Value, maxBytes int) (ExecResult, bool) {
	obj, ok := v.(*goja.Object)
	if !ok || isJSProxy(obj) {
		return ExecResult{}, false
	}
	p := resultSampler{rt: r, vm: vm, visiting: make(map[*goja.Object]bool)}
	sample := p.container(obj, maxBytes-2, 0)
	if p.coverage.Kind == "" {
		return ExecResult{}, false
	}
	raw, ok := encodeSample(sample, maxBytes-2)
	if !ok {
		// The smallest array or object cannot fit. Keep the reference and
		// total in the receipt, without sending a broken JSON fragment.
		raw = ""
		p.coverage.Head, p.coverage.Tail = 0, 0
	}
	return ExecResult{HasResult: true, Preview: true, Truncated: true, Value: raw, Coverage: p.coverage}, true
}

const minSampleBytes = 7 // escaped JSON string containing one ellipsis

type resultSampler struct {
	rt       *Runtime
	vm       *goja.Runtime
	visiting map[*goja.Object]bool
	coverage PreviewCoverage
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
func (p *resultSampler) field(obj *goja.Object, key string, room, depth int) any {
	const omitted = "…"
	d := p.rt.safeOwnPropDesc(p.vm, obj, key)
	if d.readErr != nil || !d.exists || d.isAccessor || d.value == nil {
		return omitted
	}
	var sample any
	switch x := d.value.(type) {
	case goja.String:
		sample = p.text(x, room)
	case *goja.Object:
		sample = p.container(x, room, depth)
	default:
		if goja.IsUndefined(x) || goja.IsBigInt(x) {
			return omitted
		}
		if _, sym := x.(*goja.Symbol); sym {
			return omitted
		}
		sample = x.Export()
	}
	if _, ok := encodeSample(sample, room); !ok {
		return omitted
	}
	return sample
}

func (p *resultSampler) text(js goja.String, room int) string {
	// A single field is only a sample. Do not let it consume the result.
	room = min(room, 512)
	plain, fits := fitJSString(js, p.rt.hostStringType, room)
	if fits {
		if p.rt.redact != nil {
			plain = p.rt.redact(plain)
		}
		if _, ok := encodeSample(plain, room); ok {
			return plain
		}
	}
	// Reuse the first mask even when escaping makes it too large.
	// stringEdges already redacts fields that failed the raw size check.
	first, last := plain, plain
	if !fits {
		first, last, _ = p.rt.stringEdges(js, room+previewRedactSlackBytes)
	}
	// Each escape can double again inside the outer preview string.
	budget := (room - 4) / 2
	if budget < 5 {
		return "…"
	}
	return takeJSONText(first, (budget-3)/2, false) + "…" + takeJSONText(last, (budget-3)/2, true)
}

func (p *resultSampler) container(obj *goja.Object, room, depth int) any {
	if depth >= maxPreviewDepth || p.visiting[obj] || isJSProxy(obj) {
		return "…"
	}
	p.visiting[obj] = true
	defer delete(p.visiting, obj)
	switch obj.ClassName() {
	case "Array":
		n, err := safeGetPropErr(obj, "length")
		if err == nil && n != nil && goja.IsNumber(n) && n.ToInteger() >= 0 {
			return p.array(obj, n.ToInteger(), room, depth)
		}
	case "Object":
		if isPlainResultObject(obj, p.rt.objectProto) {
			if keys, err := safeObjectKeys(obj); err == nil {
				return p.object(obj, keys, room, depth)
			}
		}
	}
	return "…"
}

func (p *resultSampler) array(obj *goja.Object, total int64, room, depth int) any {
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
	if share < minSampleBytes {
		if depth != 0 {
			return "…"
		}
		return out
	}
	head := (count + 1) / 2
	for i := range count {
		index := int64(i)
		if i == head && gap > 0 {
			out = append(out, map[string]any{"omitted": gap})
		}
		if i >= head {
			index += gap
		}
		out = append(out, p.field(obj, strconv.FormatInt(index, 10), share, depth+1))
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

func (p *resultSampler) object(obj *goja.Object, keys []string, room, depth int) any {
	total := len(keys)
	if depth == 0 {
		p.coverage = PreviewCoverage{Kind: "object", Total: int64(total)}
	}
	selected := sampleKeys(keys, min(maxPreviewItems, max(4, room/128)))
	out := make(map[string]any, len(selected))
	if total == 0 {
		return out
	}
	// The wrapper is only needed for omitted keys. Reserve enough for
	// the largest possible omission count when deliberately sampling.
	remaining := room - 2
	if len(selected) < total {
		remaining -= len(`{\"omitted\":,\"sample\":}`) + len(strconv.Itoa(total))
	}
	share := remaining / len(selected)
	for _, k := range selected {
		if len(k) > max(0, share)+previewRedactSlackBytes {
			continue
		}
		name := k
		if p.rt.redact != nil {
			name = p.rt.redact(name)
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
		if budget := share - len(key); budget >= minSampleBytes {
			out[name] = p.field(obj, k, budget, depth+1)
		}
	}
	if depth == 0 {
		p.coverage.Head = int64(len(out))
	}
	if len(out) == total {
		return out
	}
	wrapped := map[string]any{"omitted": total - len(out), "sample": out}
	if _, ok := encodeSample(wrapped, room); ok {
		return wrapped
	}
	if depth != 0 {
		return "…"
	}
	p.coverage.Head = 0
	return map[string]any{}
}
