package preset

import (
	"bytes"
	"io"
	"slices"
	"strings"
	"unicode/utf8"
)

// A raw boundary is safe to commit only if every ordered ReplaceAll pass
// can also stop there. Keep original bytes, never intermediate masks, for
// the next read: new registrations can change the order of the passes.
type redactionStream struct {
	ends, work []int
	suppress   bool
}

type redactionWriter interface {
	io.Writer
	io.StringWriter
}

func replacement(secret string, preserveLines bool) string {
	if preserveLines {
		return maskPreservingLines(secret)
	}
	return SecretMask
}

// An empty index denotes an unchanged input. Otherwise ends[i] is the raw
// byte count at the end of output byte i, or -1 inside an indivisible mask.
func (r *redactionStream) copyEnds(start, end int) {
	if len(r.ends) > 0 {
		r.work = append(r.work, r.ends[start:end]...)
		return
	}
	for i := start; i < end; i++ {
		r.work = append(r.work, i+1)
	}
}

// stablePass commits every complete, nonoverlapping match. Of the final
// unmatched run, only the last len(secret)-1 bytes could still change.
func (r *redactionStream) stablePass(text, secret string, preserveLines bool) string {
	at := strings.Index(text, secret)
	if at < 0 {
		return text[:max(0, len(text)-len(secret)+1)]
	}
	mask := replacement(secret, preserveLines)
	r.work = slices.Grow(r.work[:0], len(text))
	var out strings.Builder
	out.Grow(len(text))
	start := 0
	for at >= 0 {
		end := start + at
		out.WriteString(text[start:end])
		r.copyEnds(start, end)
		out.WriteString(mask)
		for i := 1; i < len(mask); i++ {
			r.work = append(r.work, -1)
		}
		start = end + len(secret)
		r.copyEnds(start-1, start)
		at = strings.Index(text[start:], secret)
	}
	end := max(start, len(text)-len(secret)+1)
	out.WriteString(text[start:end])
	r.copyEnds(start, end)
	r.ends, r.work = r.work, r.ends
	return out.String()
}

// writeWindow returns the number of original bytes consumed. Hold a raw
// suffix for hard cutoffs as well as the dependencies of later passes.
func (r *redactionStream) writeWindow(dst redactionWriter, raw []byte, s *SecretScrubber, preserveLines bool) int {
	vals, patterns := s.snapshot()
	if len(vals) == 0 {
		_, _ = dst.Write(raw)
		return len(raw)
	}
	keep := len(vals[0])
	if len(raw) <= keep {
		return 0
	}
	if r.suppress {
		_, _ = dst.WriteString(replacement(string(raw), preserveLines))
		return len(raw)
	}
	// The common no-match case needs neither strings nor an offset index.
	reserve := keep
	matched := false
	for _, pattern := range patterns {
		reserve += len(pattern) - 1
		if !matched && bytes.Contains(raw, pattern) {
			matched = true
		}
	}
	if !matched {
		chunk := truncateUTF8Bytes(raw, len(raw)-reserve)
		_, _ = dst.Write(chunk)
		return len(chunk)
	}
	r.ends = r.ends[:0]
	text := string(raw[:len(raw)-keep])
	for _, secret := range vals {
		text = r.stablePass(text, secret, preserveLines)
		if len(text) == 0 {
			break
		}
	}
	for cut := len(text); cut > 0; cut-- {
		used := cut
		if len(r.ends) > 0 {
			used = r.ends[cut-1]
		}
		if used > 0 && (utf8.RuneStart(raw[used]) || len(truncateUTF8Bytes(raw, used)) == used) {
			_, _ = dst.WriteString(text[:cut])
			return used
		}
	}
	// Literals containing the replacement token can interlock arbitrarily
	// many masks. Bound retained input even when no raw boundary survives.
	if len(raw) > max(256<<10, 2*reserve) {
		r.suppress = true
		_, _ = dst.WriteString(replacement(string(raw), preserveLines))
		return len(raw)
	}
	return 0
}

func (r *redactionStream) finish(text string, s *SecretScrubber, preserveLines, truncated bool) string {
	text, _ = r.finishWithTail(text, s, preserveLines, truncated)
	return text
}

// finishWithTail also reports the number of trailing output bytes masked
// only as a precaution at a hard cutoff. Locate the partial suffix before
// a shorter match can erase it, then carry its boundary through each pass.
func (r *redactionStream) finishWithTail(text string, s *SecretScrubber, preserveLines, truncated bool) (string, int) {
	vals, _ := s.snapshot()
	if r.suppress {
		if text == "" {
			return "", 0
		}
		mask := replacement(text, preserveLines)
		if truncated {
			return mask, len(mask)
		}
		return mask, 0
	}
	raw := text
	var confirmed string
	cut := -1
	if truncated {
		if start := trailingPrefixStart(text, vals); start < len(text) {
			cut = start
		}
	}
	for i, secret := range vals {
		if !strings.Contains(text, secret) {
			continue
		}
		mask := replacement(secret, preserveLines)
		if cut >= 0 {
			offset, delta := 0, 0
			for offset < cut {
				at := strings.Index(text[offset:], secret)
				if at < 0 || offset+at >= cut {
					break
				}
				offset += at
				if offset+len(secret) > cut {
					// Keep masking the entire overlap. Complete lines in this
					// match are stable unless an earlier replacement could
					// still consume part of it when more input arrives.
					confirmed = ""
					if len(mask) > len(SecretMask) && trailingPrefixStart(raw, vals[:i]) == len(raw) {
						confirmed = mask[:len(mask)-len(SecretMask)]
					}
					cut = offset
					break
				}
				delta += len(mask) - len(secret)
				offset += len(secret)
			}
			cut += delta
		}
		text = strings.ReplaceAll(text, secret, mask)
	}
	*r = redactionStream{}
	if cut >= 0 {
		tail := replacement(text[cut:], preserveLines)
		return text[:cut] + tail, len(strings.TrimPrefix(tail, confirmed))
	}
	return text, 0
}
