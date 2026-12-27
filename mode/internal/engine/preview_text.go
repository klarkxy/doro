package engine

import (
	"math"
	"reflect"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
	"weak"

	"github.com/dop251/goja"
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

func utf16Units(s string) int64 {
	var units int64
	for _, r := range s {
		units += int64(utf16.RuneLen(r))
	}
	return units
}

// Keep one count for consecutive returns without owning the import. A
// background callback can delete both history bindings between turns.
type importedPreviewLength struct {
	identity weak.Pointer[byte]
	units    int64
}

// Goja's pointer-backed import type is private. Use its address only for
// identity, never dereference it or keep a numeric address across GC.
func importedStringIdentity(v goja.Value) *byte {
	return (*byte)(reflect.ValueOf(v).UnsafePointer())
}

func (r *Runtime) rememberPreviewLength(v goja.Value, res ExecResult) {
	r.lastPreviewLength = importedPreviewLength{}
	if res.ResultRef != "" && res.Coverage.Kind == "string" && reflect.TypeOf(v) == r.hostStringType &&
		r.hostStringType.Kind() == reflect.Pointer {
		r.lastPreviewLength = importedPreviewLength{
			identity: weak.Make(importedStringIdentity(v)),
			units:    res.Coverage.Total,
		}
	}
}

func (r *Runtime) importedPreviewUnits(js goja.String) (int64, bool) {
	if key := r.lastPreviewLength.identity.Value(); key != nil && key == importedStringIdentity(js) {
		return r.lastPreviewLength.units, true
	}
	// Once JS has inspected a Go import, Goja has cached its length and
	// no longer serves its original lazy UTF-8 reader.
	if _, lazy := js.Reader().(*strings.Reader); !lazy {
		return int64(js.Length()), true
	}
	// Hold the scope for the scan even if a timed-out turn detaches.
	scope := r.previewScope()
	return countImportedUnits(js.String(), func() bool {
		return r.closed.Load() || scope.previewCanceled()
	})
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

func (r *Runtime) previewCanceled() bool {
	return r.closed.Load() || r.previewScope().previewCanceled()
}

// Goja interrupts cannot stop Go code. Check at rune boundaries so a
// multi-byte character crossing a checkpoint is always counted exactly once.
func countImportedUnits(s string, canceled func() bool) (int64, bool) {
	const chunkBytes = 32 << 10
	var units int64
	next := 0
	for i, ch := range s {
		if i >= next {
			if canceled() {
				return 0, false
			}
			next = i + chunkBytes
		}
		units += int64(utf16.RuneLen(ch))
	}
	return units, true
}

type stringWindow struct {
	total           int64 // -1 defers imported UTF-8 length accounting to top-level results
	whole, redacted bool
}

// stringEdges returns safe text before the caller applies the display budget.
// Overlapping windows are one bounded field. Opaque redactors must also see a
// whole field: bound the extra work and suppress larger unverifiable samples.
func (r *Runtime) stringEdges(js goja.String, limit int) (first, last string, w stringWindow) {
	var n int
	if reflect.TypeOf(js) == r.hostStringType {
		n = len(js.String())
		w.total = -1
	} else {
		// Native ASCII and UTF-16 strings already know their JS length.
		n = js.Length()
		w.total = int64(n)
	}
	opaque := r.redact != nil && r.redactPreviewEdge == nil
	// Allow one extra code unit per edge for straddling surrogate pairs.
	if n <= limit || n-limit-2 <= limit || opaque && n <= DefaultMaxResultBytes {
		w.whole = true
		s := js.String()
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
	if hasDirectString(js, r.hostStringType) {
		s := js.String()
		first = s[:previewByteCut(s, limit, false)]
		last = s[previewByteCut(s, n-limit, true):]
	} else {
		end, start := limit, n-limit
		if utf16.IsSurrogate(rune(js.CharAt(end - 1))) {
			end++
		}
		if utf16.IsSurrogate(rune(js.CharAt(start))) {
			start--
		}
		first, last = js.Substring(0, end).String(), js.Substring(start, n).String()
	}
	if r.redact != nil {
		var a, b bool
		first, a = r.redactPreviewEdge(first, false)
		if r.previewCanceled() {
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

// Match Goja's decoding of host strings, one U+FFFD per invalid byte.
// Repair only the bounded display text, after raw redaction and budgeting.
func previewUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return string([]rune(s))
}

// Go replaces unpaired UTF-16 surrogates with U+FFFD. Keep only the part
// of each displayed edge that a JS slice can reproduce, including genuine
// U+FFFD characters. Call this only on native UTF-16 values.
func reproducibleEdge(js goja.String, text string, tail bool) string {
	if !strings.ContainsRune(text, utf8.RuneError) {
		return text
	}
	offset := 0
	if tail {
		offset = js.Length() - int(utf16Units(text))
	}
	start := 0
	for i, ch := range text {
		if ch == utf8.RuneError && utf16.IsSurrogate(rune(js.CharAt(offset))) {
			if !tail {
				return text[:i]
			}
			start = i + utf8.RuneLen(ch)
		}
		offset += utf16.RuneLen(ch)
	}
	return text[start:]
}

func (r *Runtime) textPreview(js goja.String, maxBytes int) ExecResult {
	lookahead := min(maxBytes, math.MaxInt-previewRedactSlackBytes) + previewRedactSlackBytes
	first, last, w := r.stringEdges(js, lookahead)
	if r.previewCanceled() {
		return ExecResult{}
	}
	if w.total < 0 {
		var ok bool
		w.total, ok = r.importedPreviewUnits(js)
		if !ok {
			// sendResult discards aborted scopes before publishing history.
			return ExecResult{}
		}
	}
	return r.fitTextPreview(js, maxBytes, first, last, w)
}

// fitTextPreview budgets already redacted text. Only unmodified samples
// need the original JS value to check for unpaired surrogates.
func (r *Runtime) fitTextPreview(js goja.String, maxBytes int, first, last string, w stringWindow) ExecResult {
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
	if !c.Redacted && !hasDirectString(js, r.hostStringType) {
		first = reproducibleEdge(js, first, false)
		last = reproducibleEdge(js, last, true)
	}
	c.Head, c.Tail = utf16Units(first), utf16Units(last)
	return ExecResult{
		HasResult: true, Preview: true, Truncated: true,
		Value: previewUTF8(first + marker + last), Coverage: c,
	}
}
