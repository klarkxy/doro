package tui

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/klarkxy/doro/internal/catalog"
)

// Completer provides deterministic, capability-scoped completions for TUI and
// Desktop input prompts strictly backed by a catalog.DiscoverySnapshot (#439).
// Unauthorized modules and secret-tainted entries are never suggested.
type Completer struct {
	candidates []catalog.CompletionCandidate
}

// CapabilityCompleter constructs an immutable Completer from snap. A nil
// snapshot yields an empty completer that safely returns no matches.
func CapabilityCompleter(snap *catalog.DiscoverySnapshot) *Completer {
	if snap == nil {
		return &Completer{}
	}
	cands := snap.CompletionCandidates()
	return &Completer{
		candidates: slices.Clone(cands),
	}
}

// Candidates returns a defensive copy of all mounted completion candidates in
// deterministic order.
func (c *Completer) Candidates() []catalog.CompletionCandidate {
	if c == nil || len(c.candidates) == 0 {
		return nil
	}
	return slices.Clone(c.candidates)
}

// Complete returns all candidates matching prefix (case-insensitive prefix
// match on the full label, or on the sub-token after ":", "/", or "." when
// prefix does not itself contain a delimiter).
func (c *Completer) Complete(prefix string) []catalog.CompletionCandidate {
	if c == nil || len(c.candidates) == 0 {
		return nil
	}
	p := strings.ToLower(strings.TrimSpace(prefix))
	if p == "" {
		return slices.Clone(c.candidates)
	}
	hasDelim := strings.ContainsAny(p, ":/.")
	var exactPrefix []catalog.CompletionCandidate
	var segmentPrefix []catalog.CompletionCandidate
	for _, cand := range c.candidates {
		lower := strings.ToLower(cand.Label)
		if strings.HasPrefix(lower, p) {
			exactPrefix = append(exactPrefix, cand)
			continue
		}
		if !hasDelim {
			if tail := completionSubtoken(lower); tail != "" && strings.HasPrefix(tail, p) {
				segmentPrefix = append(segmentPrefix, cand)
			}
		}
	}
	return append(exactPrefix, segmentPrefix...)
}

// CompleteInput extracts the active JS specifier or dotted identifier token
// ending at byte offset cursor in line and returns the token start byte offset
// along with matching completion candidates. Cursor and start are always aligned
// to valid UTF-8 rune boundaries.
func (c *Completer) CompleteInput(line string, cursor int) (int, []catalog.CompletionCandidate) {
	if cursor < 0 {
		cursor = 0
	}
	if cursor > len(line) {
		cursor = len(line)
	}
	for cursor > 0 && cursor < len(line) && !utf8.RuneStart(line[cursor]) {
		cursor--
	}
	start := cursor
	for start > 0 {
		r, size := utf8.DecodeLastRuneInString(line[:start])
		if r == utf8.RuneError && size == 1 {
			break
		}
		if !isCompletionTokenRune(r) {
			break
		}
		start -= size
	}
	token := line[start:cursor]
	return start, c.Complete(token)
}

func completionSubtoken(label string) string {
	idx := strings.LastIndexAny(label, ":/.")
	if idx < 0 || idx+1 >= len(label) {
		return ""
	}
	return label[idx+1:]
}

func isCompletionTokenRune(r rune) bool {
	if r < 0x80 {
		return (r >= 'a' && r <= 'z') ||
			(r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') ||
			r == '_' || r == '$' || r == '-' || r == '.' || r == '/' || r == ':' || r == '@'
	}
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

func longestCommonCompletionPrefix(cands []catalog.CompletionCandidate) string {
	if len(cands) == 0 {
		return ""
	}
	prefix := cands[0].Label
	for _, cand := range cands[1:] {
		prefix = commonPrefixFold(prefix, cand.Label)
		if prefix == "" {
			return ""
		}
	}
	return prefix
}

func commonPrefixFold(a, b string) string {
	ia, ib := 0, 0
	for ia < len(a) && ib < len(b) {
		ra, sa := utf8.DecodeRuneInString(a[ia:])
		rb, sb := utf8.DecodeRuneInString(b[ib:])
		if unicode.ToLower(ra) != unicode.ToLower(rb) {
			break
		}
		ia += sa
		ib += sb
	}
	return a[:ia]
}
