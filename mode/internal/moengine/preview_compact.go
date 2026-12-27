package moengine

import (
	"maps"
	"slices"
)

// When a detached result misses its encoded budget, an equal split can
// replace every short value by ellipses. Try whole scalars first for a
// small, flat receipt. The bounded fallback handles long or nested data.
func (p *resultSampler) compactSnapshot(value any, room int) (any, bool) {
	if room > 192 {
		return nil, false
	}
	scalar := func(v any) bool {
		switch v.(type) {
		case []any, map[string]any:
			return false
		}
		return true
	}
	switch original := value.(type) {
	case []any:
		if len(original) == 0 || len(original) > maxPreviewItems {
			return nil, false
		}
		out := make([]any, len(original))
		for i, v := range original {
			if !scalar(v) {
				return nil, false
			}
			out[i] = "…"
		}
		kept := false
		for i, v := range original {
			if _, ok := encodeSample(v, room); !ok {
				continue
			}
			out[i] = v
			if _, ok := encodeSample(out, room); !ok {
				out[i] = "…"
				continue
			}
			kept = true
		}
		if kept {
			n := int64(len(out))
			p.coverage = PreviewCoverage{Kind: "array", Total: n, Head: (n + 1) / 2, Tail: n / 2}
			return out, true
		}
	case map[string]any:
		// Wider objects use the original ordering and identity fields from
		// the sampler. A compact receipt only needs a few scalar fields.
		if len(original) == 0 || len(original) > 4 {
			return nil, false
		}
		keys := slices.Sorted(maps.Keys(original))
		out := make(map[string]any)
		for _, key := range keys {
			v := original[key]
			if !scalar(v) {
				return nil, false
			}
			if len(key) > room {
				continue
			}
			if _, ok := encodeSample(v, room); !ok {
				continue
			}
			out[key] = v
			if _, ok := encodeSample(out, room); !ok {
				delete(out, key)
			}
		}
		if len(out) > 0 {
			p.coverage = PreviewCoverage{Kind: "object", Total: int64(len(original)), Head: int64(len(out))}
			// The outer receipt always carries counts, even when the
			// omission marker cannot fit alongside the first field.
			if missing := len(original) - len(out); missing > 0 {
				wrapped := map[string]any{"omitted": missing, "sample": out}
				if _, ok := encodeSample(wrapped, room); ok {
					return wrapped, true
				}
			}
			return out, true
		}
	}
	return nil, false
}
