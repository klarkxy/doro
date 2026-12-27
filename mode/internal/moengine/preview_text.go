package moengine

import (
	"math"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
	"weak"

	"github.com/MoeForge/moejs"
	moejsengine "github.com/MoeForge/moejs/engine"
)

// PreviewCoverage describes samples of the top-level JS value, not upstream
// input. Head and Tail are counts in the same units as Total.
type PreviewCoverage struct {
	Kind              string
	Total, Head, Tail int64
	Redacted          bool // replacements may have shifted string offsets
}

// takeJSONText returns a prefix or suffix that fits inside a JSON string.
// Charge the same escapes as encoding/json.Marshal without encoding the
// entire value or cutting through an escape sequence.
func takeJSONText(s string, budget int, tail bool) string {
	rest := s
	for len(rest) > 0 && budget > 0 {
		var ch rune
		var width int
		if tail {
			ch, width = utf8.DecodeLastRuneInString(rest)
		} else {
			ch, width = utf8.DecodeRuneInString(rest)
		}
		cost := width
		switch ch {
		case '"', '\\', '\b', '\f', '\n', '\r', '\t':
			cost = 2
		case '<', '>', '&', '\u2028', '\u2029':
			cost = 6
		default:
			if ch < ' ' || ch == utf8.RuneError && width == 1 {
				cost = 6
			}
		}
		if cost > budget {
			break
		}
		budget -= cost
		if tail {
			rest = rest[:len(rest)-width]
		} else {
			rest = rest[width:]
		}
	}
	if tail {
		return s[len(rest):]
	}
	return s[:len(s)-len(rest)]
}

func fitPreview(s string, maxBytes int) (string, bool) {
	// Even an empty JSON string needs two quotes. MCP omits a cut empty
	// preview while keeping the result flags and live reference.
	if maxBytes < 2 {
		return "", true
	}
	room := maxBytes - 2
	if len(takeJSONText(s, room, false)) == len(s) {
		return s, false
	}
	const ellipsis = "…"
	if room <= len(ellipsis) {
		return takeJSONText(s, room, false), true
	}
	return takeJSONText(s, room-len(ellipsis), false) + ellipsis, true
}

// Keep one weak count for consecutive returns without owning the string.
// A background callback can delete both history bindings between turns.
type importedPreviewLength struct {
	identity weak.Pointer[moejsengine.String]
	units    int64
}

func (r *Runtime) rememberPreviewLength(v moejs.Value, res ExecResult) {
	r.lastPreviewLength = importedPreviewLength{}
	if res.ResultRef != "" && res.Coverage.Kind == "string" && v.IsString() {
		r.lastPreviewLength = importedPreviewLength{
			identity: weak.Make(v.AsString()),
			units:    res.Coverage.Total,
		}
	}
}

func (r *Runtime) importedPreviewUnits(js *moejsengine.String, scope *evalScope) (int64, bool) {
	if js == nil {
		return 0, false
	}
	if key := r.lastPreviewLength.identity.Value(); key != nil && key == js {
		return r.lastPreviewLength.units, true
	}
	if r.previewCanceled(scope) {
		return 0, false
	}
	// MoeJS strings (ASCII, UTF-16, rope, and lazy host strings) store their
	// exact UTF-16 code unit length in O(1) without decoding or flattening.
	return int64(js.Len()), true
}

func (r *Runtime) previewScope() *evalScope {
	if r.loop == nil {
		return nil
	}
	return r.getScope(r.loop.CurrentExecScope())
}

// A host callback can cancel synchronously, before the interrupt watcher
// has marked the scope aborted. Check both before starting more Go work.
func (s *evalScope) previewCanceled() bool {
	return s != nil && (s.aborted.Load() || s.ctx != nil && s.ctx.Err() != nil)
}

func (r *Runtime) previewCanceled(scope *evalScope) bool {
	return r.closed.Load() || scope.previewCanceled()
}

// countImportedUnits counts UTF-16 code units with periodic cancellation checkpoints.
func countImportedUnits(s string, canceled func() bool) (int64, bool) {
	const chunkBytes = 32 << 10
	var units int64
	next := 0
	for i, ch := range s {
		if i >= next {
			if canceled != nil && canceled() {
				return 0, false
			}
			next = i + chunkBytes
		}
		if ch >= 0x10000 {
			units += 2
		} else {
			units++
		}
	}
	return units, true
}

type stringWindow struct {
	total           int64
	whole, redacted bool
}

// stringEdges returns safe text before the caller applies the display budget.
// Overlapping windows are one bounded field. Opaque redactors must also see a
// whole field: bound the extra work and suppress larger unverifiable samples.
func (r *Runtime) stringEdges(js *moejsengine.String, limit int, scope *evalScope) (first, last string, w stringWindow) {
	n := js.Len()
	w.total = int64(n)
	opaque := r.redact != nil && r.redactPreviewEdge == nil
	// Allow one extra code unit per edge for straddling surrogate pairs.
	if n <= limit || n-limit-2 <= limit || opaque && n <= DefaultMaxResultBytes {
		w.whole = true
		s := js.GoString()
		if r.redact != nil {
			masked := r.redact(s)
			w.redacted = masked != s
			s = masked
		}
		return s, s, w
	}
	if opaque {
		w.redacted = true
		return "", "", w
	}
	end, start := limit, n-limit
	firstSub := js.Substring(0, end)
	if firstSub.Len() > 0 && isHighSurrogate(firstSub.At(firstSub.Len()-1)) && end < n {
		end++
		firstSub = js.Substring(0, end)
	}
	lastSub := js.Substring(start, n)
	if lastSub.Len() > 0 && isLowSurrogate(lastSub.At(0)) && start > 0 {
		start--
		lastSub = js.Substring(start, n)
	}
	first, last = firstSub.GoString(), lastSub.GoString()
	if r.redact != nil {
		var a, b bool
		first, a = r.redactPreviewEdge(first, false)
		if r.previewCanceled(scope) {
			return "", "", stringWindow{}
		}
		last, b = r.redactPreviewEdge(last, true)
		w.redacted = a || b
	}
	return first, last, w
}

// Move an inner cut only if it splits a valid multi-byte rune. Standalone
// continuation bytes each represent one JS replacement character.
func previewByteCut(s string, cut int, tail bool) int {
	for i := cut - 1; i >= 0 && cut-i < utf8.UTFMax; i-- {
		_, width := utf8.DecodeRuneInString(s[i:])
		if i+width > cut {
			if tail {
				return i + width
			}
			return i
		}
	}
	return cut
}

// Repair any invalid UTF-8 bytes to U+FFFD for safe JSON egress.
func previewUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return string([]rune(s))
}

// Go replaces unpaired UTF-16 surrogates with U+FFFD. Keep only the part
// of each displayed edge that a JS slice can reproduce, including genuine
// U+FFFD characters.
func reproducibleEdge(js *moejsengine.String, text string, tail bool) string {
	if !strings.ContainsRune(text, utf8.RuneError) {
		return text
	}
	units := int(utf16Units(text))
	if units == 0 || units > js.Len() {
		return text
	}
	var sub *moejsengine.String
	if tail {
		sub = js.Substring(js.Len()-units, js.Len())
	} else {
		sub = js.Substring(0, units)
	}
	offset := 0
	start := 0
	for i, ch := range text {
		if ch == utf8.RuneError && offset < sub.Len() && utf16.IsSurrogate(rune(sub.At(offset))) {
			if !tail {
				return text[:i]
			}
			start = i + utf8.RuneLen(ch)
		}
		if ch >= 0x10000 {
			offset += 2
		} else {
			offset++
		}
	}
	return text[start:]
}

func (r *Runtime) textPreview(js *moejsengine.String, maxBytes int, scope *evalScope) ExecResult {
	lookahead := min(maxBytes, math.MaxInt-previewRedactSlackBytes) + previewRedactSlackBytes
	first, last, w := r.stringEdges(js, lookahead, scope)
	if r.previewCanceled(scope) {
		return ExecResult{}
	}
	return r.fitTextPreview(js, maxBytes, first, last, w)
}

// fitTextPreview budgets already redacted text. Only unmodified samples
// need the original JS value to check for unpaired surrogates.
func (r *Runtime) fitTextPreview(js *moejsengine.String, maxBytes int, first, last string, w stringWindow) ExecResult {
	c := PreviewCoverage{Kind: "string", Total: w.total, Redacted: w.redacted}
	room := maxBytes - 2
	if w.whole && w.redacted && len(takeJSONText(first, room, false)) == len(first) {
		// A shrinking mask can make the entire field fit.
		return ExecResult{HasResult: true, Preview: true, Truncated: true, Value: previewUTF8(first), Coverage: c}
	}
	marker := truncatedResultSuffix
	if room < len(marker)+2*utf8.UTFMax {
		marker = "…"
	}
	if room < len(marker) {
		marker, last = "", ""
	}
	room -= len(marker)
	first = takeJSONText(first, (room+1)/2, false)
	last = takeJSONText(last, room/2, true)
	if !c.Redacted && js != nil {
		first = reproducibleEdge(js, first, false)
		last = reproducibleEdge(js, last, true)
	}
	c.Head, c.Tail = utf16Units(first), utf16Units(last)
	return ExecResult{
		HasResult: true, Preview: true, Truncated: true,
		Value: previewUTF8(first + marker + last), Coverage: c,
	}
}
