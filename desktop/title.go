package main

import (
	"errors"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/host"
)

var (
	oscSeqRe = regexp.MustCompile(`(?:\x1b\]|\x9d)[^\x07\x1b\x9c]*(?:\x07|\x1b\\|\x9c|$)`)
	escSeqRe = regexp.MustCompile(`\x1b[@-_]`)
)

type titleSource string

const (
	titleDefault titleSource = "default"
	titleAuto    titleSource = "auto"
	titleManual  titleSource = "manual"

	maxWindowTitleBytes = 64
	maxAutoTitleBytes   = 48
)

var errEmptyTitle = errors.New("窗口标题不能为空")

// sanitizeTitle strips terminal escape sequences (OSC/CSI/ESC), control characters,
// bidirectional override marks, and collapses whitespace into single spaces,
// capping the result at maxBytes UTF-8 bytes without splitting runes.
func sanitizeTitle(raw string, maxBytes int) string {
	clean := oscSeqRe.ReplaceAllString(raw, "")
	clean = console.StripANSI(clean)
	clean = escSeqRe.ReplaceAllString(clean, "")
	var b strings.Builder
	b.Grow(len(clean))
	lastSpace := false
	for _, r := range clean {
		if isDisallowedTitleRune(r) {
			continue
		}
		if unicode.IsSpace(r) {
			if !lastSpace && b.Len() > 0 {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		b.WriteRune(r)
		lastSpace = false
	}
	out := strings.TrimSpace(b.String())
	if maxBytes > 0 && len(out) > maxBytes {
		out = truncateTitleUTF8(out, maxBytes)
	}
	return strings.TrimSpace(out)
}

func isDisallowedTitleRune(r rune) bool {
	if r < 0x20 && r != '\t' && r != '\n' && r != '\r' {
		return true
	}
	if r == 0x7f || (r >= 0x80 && r <= 0x9f) {
		return true
	}
	switch {
	case r == 0x200b, r == 0x200e, r == 0x200f, r == 0xfeff:
		return true
	case r >= 0x202a && r <= 0x202e:
		return true
	case r >= 0x2060 && r <= 0x2064:
		return true
	case r >= 0x2066 && r <= 0x206f:
		return true
	}
	return false
}

func truncateTitleUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	const ellipsis = "…"
	if maxBytes <= len(ellipsis) {
		return cutUTF8(s, maxBytes)
	}
	return strings.TrimRight(cutUTF8(s, maxBytes-len(ellipsis)), " ") + ellipsis
}

func cutUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	used := 0
	for i, r := range s {
		n := utf8.RuneLen(r)
		if used+n > maxBytes {
			return s[:i]
		}
		used += n
	}
	return s
}

func stripOuterQuotes(s string) string {
	s = strings.TrimSpace(s)
	if len(s) < 2 {
		return s
	}
	first, firstSize := utf8.DecodeRuneInString(s)
	last, lastSize := utf8.DecodeLastRuneInString(s)
	if firstSize+lastSize > len(s) {
		return s
	}
	inner := s[firstSize : len(s)-lastSize]
	switch {
	case (first == '"' && last == '"') || (first == '\'' && last == '\'') || (first == '`' && last == '`'):
		if strings.ContainsRune(inner, first) {
			return s
		}
		return strings.TrimSpace(inner)
	case (first == '“' && last == '”') || (first == '‘' && last == '’'):
		if strings.ContainsRune(inner, first) || strings.ContainsRune(inner, last) {
			return s
		}
		return strings.TrimSpace(inner)
	default:
		return s
	}
}

func hasMeaningfulContent(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

// autoTitleFromInput derives an initial window title from the first meaningful
// user submission without invoking any extra LLM call. Pure whitespace, empty
// comments (e.g. "//"), or punctuation-only inputs return "" so the next
// meaningful input can still generate a title.
func autoTitleFromInput(raw string, isAI bool) string {
	normalized := strings.ReplaceAll(strings.ReplaceAll(raw, "\r\n", "\n"), "\r", "\n")
	for line := range strings.SplitSeq(normalized, "\n") {
		cand := strings.TrimSpace(line)
		if cand == "" {
			continue
		}
		if strings.HasPrefix(cand, "```") || strings.HasPrefix(cand, "~~~") {
			continue
		}
		// Strip leading comment markers so comment-based prompts ("// 分析销量")
		// or block comments become clean titles, while bare "//" stays empty.
		if strings.HasPrefix(cand, "//") {
			cand = strings.TrimSpace(strings.TrimLeft(cand, "/"))
		} else if strings.HasPrefix(cand, "/*") {
			cand = strings.TrimPrefix(cand, "/*")
			cand = strings.TrimSuffix(cand, "*/")
			cand = strings.TrimSpace(cand)
		} else if isAI && strings.HasPrefix(cand, "#") {
			cand = strings.TrimSpace(strings.TrimLeft(cand, "#"))
		}
		cand = stripOuterQuotes(cand)
		cand = sanitizeTitle(cand, maxAutoTitleBytes)
		if cand == "" || !hasMeaningfulContent(cand) {
			continue
		}
		return cand
	}
	return ""
}

// applyAutoTitle sets an initial auto-generated title on the first meaningful
// submission. Manual titles (and previously auto-titled windows) are never
// overwritten. Full-input display redaction runs before truncation so secrets
// never leak into persisted titles, search results, or workspace.json.
func (a *workspace) applyAutoTitle(s *sheet, raw string, isAI bool) bool {
	if s == nil || s.titleSource != titleDefault {
		return false
	}
	// First check whether the raw input is meaningful at all; punctuation-only
	// or empty-comment inputs must leave titleDefault intact.
	if autoTitleFromInput(raw, isAI) == "" {
		return false
	}
	if s.redact != nil && s.redact(raw) != raw {
		// A secret matched anywhere in the submission: avoid persisting
		// even a partial literal prefix into workspace.json.
		s.title.Set("受保护输入")
		s.titleSource = titleAuto
		a.persistState()
		return true
	}
	title := autoTitleFromInput(raw, isAI)
	if title == "" {
		return false
	}
	if s.redact != nil && s.redact(title) != title {
		title = "受保护输入"
	}
	s.title.Set(title)
	s.titleSource = titleAuto
	a.persistState()
	return true
}

// renameSheet applies a user-initiated rename and permanently protects the
// title from future auto-title overwrites.
func (a *workspace) renameSheet(windowID, raw string) error {
	s := a.sheetByID(windowID)
	if s == nil {
		return errors.New("未找到目标窗口")
	}
	title := sanitizeTitle(raw, maxWindowTitleBytes)
	if title == "" {
		return errEmptyTitle
	}
	if s.redact != nil && s.redact(title) != title {
		return errors.New("窗口标题包含受保护的敏感内容，请更换名称")
	}
	if s.state.Peek() == stateArchived {
		expectedKey := s.sessionKey
		if expectedKey.Name == "" {
			expectedKey = host.SessionKey{Namespace: s.boundary.normalize().namespace(), Name: s.id}
		}
		lease, err := tryAcquireSessionLease(archiveStoreDir(a.path), expectedKey)
		if err != nil {
			return err
		}
		defer lease.Release()
	}
	s.title.Set(title)
	s.titleSource = titleManual
	a.ownedWindows[s.id] = true
	a.persistState()
	return nil
}
