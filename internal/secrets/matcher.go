package secrets

import (
	"bytes"
	"encoding/binary"
	"strings"
)

const (
	wmTableBits = 14
	wmTableSize = 1 << wmTableBits // 16 KiB shift table: collision-free for all 7-bit ASCII 2-byte pairs
)

type wmCandidate struct {
	prefix4 uint32 // first 4 bytes of pattern (all secrets have len >= MinRedactSecretLen == 8)
	pat     []byte
	patStr  string
	idx     int // index into SecretScrubber.sorted (longest-first order)
}

type rawMatch struct {
	start  int
	end    int
	patIdx int
}

// multiMatcher is an immutable, precompiled pure-Go Wu-Manber multi-pattern
// matcher built once per SecretScrubber snapshot. Because MinRedactSecretLen
// is 8, the minimum pattern length m is always >= 8, enabling large average
// skips (up to m-1 bytes per step) with a 16 KiB L1-friendly shift table.
type multiMatcher struct {
	vals       []string
	pats       [][]byte
	minLen     int // capped at 255 for uint8 shift table
	maxLen     int
	reserve    int // len(vals[0]) + sum(len(v)-1)
	hasStar    bool
	useWM      bool
	shift      [wmTableSize]uint8
	buckets    map[uint16][]wmCandidate
	masksPlain []string // SecretMask for every pattern
	masksLines []string // maskPreservingLines(v) for every pattern
}

func wmHash2(b0, b1 byte) uint16 {
	return (uint16(b0&0x7F) << 7) | uint16(b1&0x7F)
}

func newMultiMatcher(vals []string, pats [][]byte) *multiMatcher {
	if len(vals) == 0 {
		return nil
	}
	maxLen := len(vals[0])
	minLen := len(vals[len(vals)-1])
	reserve := maxLen
	hasStar := false
	masksPlain := make([]string, len(vals))
	masksLines := make([]string, len(vals))
	for i, v := range vals {
		reserve += len(v) - 1
		if !hasStar && strings.IndexByte(v, '*') >= 0 {
			hasStar = true
		}
		masksPlain[i] = SecretMask
		masksLines[i] = maskPreservingLines(v)
	}

	m := &multiMatcher{
		vals:       vals,
		pats:       pats,
		minLen:     min(minLen, 255),
		maxLen:     maxLen,
		reserve:    reserve,
		hasStar:    hasStar,
		masksPlain: masksPlain,
		masksLines: masksLines,
	}

	// Single-pattern scrubbing uses Go's AVX2 bytes.Index / strings.Index directly.
	if len(vals) < 2 || m.minLen < 4 {
		return m
	}

	m.useWM = true
	defaultShift := uint8(m.minLen - 1)
	for i := range m.shift {
		m.shift[i] = defaultShift
	}
	m.buckets = make(map[uint16][]wmCandidate, len(vals))

	wmLen := m.minLen
	for i, p := range pats {
		// Record shift values for every 2-byte window in p[0:wmLen].
		for j := 0; j <= wmLen-2; j++ {
			h := wmHash2(p[j], p[j+1])
			s := uint8(wmLen - 2 - j)
			if s < m.shift[h] {
				m.shift[h] = s
			}
		}
		// Suffix bucket for p[wmLen-2 : wmLen]. Since vals is sorted longest-first,
		// candidates in each bucket are also ordered longest-first.
		hEnd := wmHash2(p[wmLen-2], p[wmLen-1])
		m.buckets[hEnd] = append(m.buckets[hEnd], wmCandidate{
			prefix4: binary.LittleEndian.Uint32(p[:4]),
			pat:     p,
			patStr:  vals[i],
			idx:     i,
		})
	}
	return m
}

func (m *multiMatcher) maskFor(patIdx int, preserveLines bool) string {
	if preserveLines {
		return m.masksLines[patIdx]
	}
	return m.masksPlain[patIdx]
}

func (m *multiMatcher) containsAnyBytes(raw []byte) bool {
	if m == nil || len(raw) < m.minLen {
		return false
	}
	if !m.useWM {
		for _, p := range m.pats {
			if bytes.Contains(raw, p) {
				return true
			}
		}
		return false
	}
	n := len(raw)
	wmLen := m.minLen
	shift := &m.shift
	pos := wmLen - 1
	for pos < n {
		h := (uint16(raw[pos-1]&0x7F) << 7) | uint16(raw[pos]&0x7F)
		if s := shift[h]; s > 0 {
			pos += int(s)
			continue
		}
		start := pos - (wmLen - 1)
		p4 := binary.LittleEndian.Uint32(raw[start : start+4])
		for _, cand := range m.buckets[h] {
			if cand.prefix4 == p4 && start+len(cand.pat) <= n && bytes.Equal(raw[start:start+len(cand.pat)], cand.pat) {
				return true
			}
		}
		pos++
	}
	return false
}

func (m *multiMatcher) containsAnyString(text string) bool {
	if m == nil || len(text) < m.minLen {
		return false
	}
	if !m.useWM {
		for _, v := range m.vals {
			if strings.Contains(text, v) {
				return true
			}
		}
		return false
	}
	n := len(text)
	wmLen := m.minLen
	shift := &m.shift
	pos := wmLen - 1
	for pos < n {
		h := (uint16(text[pos-1]&0x7F) << 7) | uint16(text[pos]&0x7F)
		if s := shift[h]; s > 0 {
			pos += int(s)
			continue
		}
		start := pos - (wmLen - 1)
		p4 := uint32(text[start]) | uint32(text[start+1])<<8 | uint32(text[start+2])<<16 | uint32(text[start+3])<<24
		for _, cand := range m.buckets[h] {
			if cand.prefix4 == p4 && start+len(cand.patStr) <= n && text[start:start+len(cand.patStr)] == cand.patStr {
				return true
			}
		}
		pos++
	}
	return false
}

// findAllBytes scans raw in a single pass and appends all matches to dst[:0].
// overlapped is true if any two matches share at least one byte (or multiple
// patterns match at the same starting offset).
// For single-pattern matchers, matches are collected left-to-right non-overlapping
// (matching strings.ReplaceAll semantics directly).
func (m *multiMatcher) findAllBytes(raw []byte, dst []rawMatch) (matches []rawMatch, overlapped bool) {
	matches = dst[:0]
	if m == nil || len(raw) < m.minLen {
		return matches, false
	}
	if !m.useWM {
		if len(m.pats) == 1 {
			pat := m.pats[0]
			off := 0
			for off < len(raw) {
				at := bytes.Index(raw[off:], pat)
				if at < 0 {
					break
				}
				start := off + at
				end := start + len(pat)
				matches = append(matches, rawMatch{start: start, end: end, patIdx: 0})
				off = end
			}
			return matches, false
		}
		// Fallback for edge cases with m.minLen < 4 (cannot occur in SecretScrubber).
		return nil, true
	}

	n := len(raw)
	wmLen := m.minLen
	shift := &m.shift
	pos := wmLen - 1
	maxEnd := 0
	for pos < n {
		h := (uint16(raw[pos-1]&0x7F) << 7) | uint16(raw[pos]&0x7F)
		if s := shift[h]; s > 0 {
			pos += int(s)
			continue
		}
		start := pos - (wmLen - 1)
		p4 := binary.LittleEndian.Uint32(raw[start : start+4])
		for _, cand := range m.buckets[h] {
			if cand.prefix4 == p4 && start+len(cand.pat) <= n && bytes.Equal(raw[start:start+len(cand.pat)], cand.pat) {
				end := start + len(cand.pat)
				if start < maxEnd {
					overlapped = true
				}
				if end > maxEnd {
					maxEnd = end
				}
				matches = append(matches, rawMatch{start: start, end: end, patIdx: cand.idx})
			}
		}
		pos++
	}
	return matches, overlapped
}

// findAllString is the string counterpart of findAllBytes (zero []byte copy).
func (m *multiMatcher) findAllString(text string, dst []rawMatch) (matches []rawMatch, overlapped bool) {
	matches = dst[:0]
	if m == nil || len(text) < m.minLen {
		return matches, false
	}
	if !m.useWM {
		if len(m.vals) == 1 {
			pat := m.vals[0]
			off := 0
			for off < len(text) {
				at := strings.Index(text[off:], pat)
				if at < 0 {
					break
				}
				start := off + at
				end := start + len(pat)
				matches = append(matches, rawMatch{start: start, end: end, patIdx: 0})
				off = end
			}
			return matches, false
		}
		return nil, true
	}

	n := len(text)
	wmLen := m.minLen
	shift := &m.shift
	pos := wmLen - 1
	maxEnd := 0
	for pos < n {
		h := (uint16(text[pos-1]&0x7F) << 7) | uint16(text[pos]&0x7F)
		if s := shift[h]; s > 0 {
			pos += int(s)
			continue
		}
		start := pos - (wmLen - 1)
		p4 := uint32(text[start]) | uint32(text[start+1])<<8 | uint32(text[start+2])<<16 | uint32(text[start+3])<<24
		for _, cand := range m.buckets[h] {
			if cand.prefix4 == p4 && start+len(cand.patStr) <= n && text[start:start+len(cand.patStr)] == cand.patStr {
				end := start + len(cand.patStr)
				if start < maxEnd {
					overlapped = true
				}
				if end > maxEnd {
					maxEnd = end
				}
				matches = append(matches, rawMatch{start: start, end: end, patIdx: cand.idx})
			}
		}
		pos++
	}
	return matches, overlapped
}

// findMergedSpans locates every occurrence of patterns in text and merges
// overlapping (non-adjacent) intervals into sorted disjoint spans.
// Adjacent matches remain distinct spans so back-to-back secrets keep
// distinct masks. Shared by RedactOverlapping, RedactPreviewEdge,
// RedactLinesPreservingNewlines, and StreamRedactor.
func findMergedSpans(text string, m *multiMatcher, vals []string) []rawMaskSpan {
	if text == "" || len(vals) == 0 {
		return nil
	}
	if m != nil && m.useWM {
		if len(text) < m.minLen {
			return nil
		}
		n := len(text)
		wmLen := m.minLen
		shift := &m.shift
		pos := wmLen - 1
		var spans []rawMaskSpan
		for pos < n {
			h := (uint16(text[pos-1]&0x7F) << 7) | uint16(text[pos]&0x7F)
			if s := shift[h]; s > 0 {
				pos += int(s)
				continue
			}
			start := pos - (wmLen - 1)
			p4 := uint32(text[start]) | uint32(text[start+1])<<8 | uint32(text[start+2])<<16 | uint32(text[start+3])<<24
			bestEnd := -1
			for _, cand := range m.buckets[h] {
				if cand.prefix4 == p4 && start+len(cand.patStr) <= n && text[start:start+len(cand.patStr)] == cand.patStr {
					if end := start + len(cand.patStr); end > bestEnd {
						bestEnd = end
					}
				}
			}
			if bestEnd > 0 {
				if len(spans) > 0 && start < spans[len(spans)-1].end {
					if bestEnd > spans[len(spans)-1].end {
						spans[len(spans)-1].end = bestEnd
					}
				} else {
					spans = append(spans, rawMaskSpan{start: start, end: bestEnd})
				}
			}
			pos++
		}
		return spans
	}

	// Single-pattern or uncompiled fallback using shared per-pattern cursor helper.
	return findMergedSpansLinear(text, vals)
}

func findMergedSpansLinear(text string, vals []string) []rawMaskSpan {
	var small [8]int
	next := small[:]
	if len(vals) > len(small) {
		next = make([]int, len(vals))
	}
	next = next[:len(vals)]
	find := func(i, off int) {
		at := strings.Index(text[off:], vals[i])
		if at < 0 {
			next[i] = len(text)
		} else {
			next[i] = off + at
		}
	}
	for i := range vals {
		find(i, 0)
	}

	var spans []rawMaskSpan
	for {
		start, index := len(text), -1
		for i, at := range next {
			if at < start {
				start, index = at, i
			}
		}
		if index < 0 {
			break
		}
		key := vals[index]
		off := start + len(key)
		window := text[start : off+min(len(key)-1, len(text)-off)]
		end := off + strings.LastIndex(window, key)
		find(index, off)

		if len(spans) > 0 && start < spans[len(spans)-1].end {
			if end > spans[len(spans)-1].end {
				spans[len(spans)-1].end = end
			}
		} else {
			spans = append(spans, rawMaskSpan{start: start, end: end})
		}
	}
	return spans
}
