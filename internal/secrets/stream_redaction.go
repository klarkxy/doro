package secrets

import (
	"bytes"
	"context"
	"io"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

// offsetPiece maps a contiguous range of output bytes in Stream's fallback
// multi-pass reducer back to original raw byte offsets without allocating
// per-byte []int slices.
type offsetPiece struct {
	outEnd   int // exclusive byte offset in current text
	rawStart int // >= 0: 1-to-1 copy from raw[rawStart..rawEnd); < 0: indivisible mask
	rawEnd   int // raw byte count at outEnd-1, or -1 if ending inside an earlier mask
}

// A raw boundary is safe to commit only if every ordered ReplaceAll pass
// can also stop there. Keep original bytes, never intermediate masks, for
// the next read: new registrations can change the order of the passes.
type Stream struct {
	pieces, workPieces []offsetPiece
	matches            []rawMatch
	suppress           bool
}

// Writer receives committed redacted output from Stream.WriteWindow.
type Writer interface {
	io.Writer
	io.StringWriter
}

func replacement(secret string, preserveLines bool) string {
	if preserveLines {
		return maskPreservingLines(secret)
	}
	return SecretMask
}

func pieceStart(pieces []offsetPiece, idx int) int {
	if idx == 0 {
		return 0
	}
	return pieces[idx-1].outEnd
}

func (r *Stream) copyPieces(cur *int, workOutLen *int, start, end int) {
	if start >= end {
		return
	}
	for *cur < len(r.pieces) && r.pieces[*cur].outEnd <= start {
		*cur++
	}
	pos := start
	for pos < end && *cur < len(r.pieces) {
		p := r.pieces[*cur]
		pStart := pieceStart(r.pieces, *cur)
		segStart := max(pos, pStart)
		segEnd := min(end, p.outEnd)
		segLen := segEnd - segStart
		*workOutLen += segLen
		if p.rawStart >= 0 {
			rStart := p.rawStart + (segStart - pStart)
			rEnd := rStart + segLen
			if n := len(r.workPieces); n > 0 && r.workPieces[n-1].rawStart >= 0 && r.workPieces[n-1].rawEnd == rStart {
				r.workPieces[n-1].outEnd = *workOutLen
				r.workPieces[n-1].rawEnd = rEnd
			} else {
				r.workPieces = append(r.workPieces, offsetPiece{
					outEnd:   *workOutLen,
					rawStart: rStart,
					rawEnd:   rEnd,
				})
			}
		} else {
			rEnd := -1
			if segEnd == p.outEnd {
				rEnd = p.rawEnd
			}
			r.workPieces = append(r.workPieces, offsetPiece{
				outEnd:   *workOutLen,
				rawStart: -1,
				rawEnd:   rEnd,
			})
		}
		pos = segEnd
		if pos == p.outEnd {
			*cur++
		}
	}
}

func (r *Stream) rawEndAt(cur *int, idx int) int {
	for *cur < len(r.pieces) && r.pieces[*cur].outEnd <= idx {
		*cur++
	}
	if *cur >= len(r.pieces) {
		return -1
	}
	p := r.pieces[*cur]
	if p.rawStart >= 0 {
		return p.rawStart + (idx - pieceStart(r.pieces, *cur)) + 1
	}
	if idx == p.outEnd-1 {
		return p.rawEnd
	}
	return -1
}

func (r *Stream) clipPieces(newLen int) {
	for len(r.pieces) > 0 {
		last := len(r.pieces) - 1
		pStart := pieceStart(r.pieces, last)
		if pStart >= newLen {
			r.pieces = r.pieces[:last]
			continue
		}
		if r.pieces[last].outEnd > newLen {
			if r.pieces[last].rawStart >= 0 {
				r.pieces[last].rawEnd = r.pieces[last].rawStart + (newLen - pStart)
			} else {
				r.pieces[last].rawEnd = -1
			}
			r.pieces[last].outEnd = newLen
		}
		break
	}
}

// stablePass commits every complete, nonoverlapping match. Of the final
// unmatched run, only the last len(secret)-1 bytes could still change.
func (r *Stream) stablePass(text, secret string, preserveLines bool) string {
	at := strings.Index(text, secret)
	if at < 0 {
		newLen := max(0, len(text)-len(secret)+1)
		r.clipPieces(newLen)
		return text[:newLen]
	}
	mask := replacement(secret, preserveLines)
	r.workPieces = r.workPieces[:0]
	var out strings.Builder
	out.Grow(len(text))
	start := 0
	cur := 0
	workOutLen := 0
	for at >= 0 {
		end := start + at
		out.WriteString(text[start:end])
		r.copyPieces(&cur, &workOutLen, start, end)
		out.WriteString(mask)
		start = end + len(secret)
		rEnd := r.rawEndAt(&cur, start-1)
		workOutLen += len(mask)
		r.workPieces = append(r.workPieces, offsetPiece{
			outEnd:   workOutLen,
			rawStart: -1,
			rawEnd:   rEnd,
		})
		at = strings.Index(text[start:], secret)
	}
	end := max(start, len(text)-len(secret)+1)
	out.WriteString(text[start:end])
	r.copyPieces(&cur, &workOutLen, start, end)
	r.pieces, r.workPieces = r.workPieces, r.pieces
	return out.String()
}

func alignDisjointStreamCut(raw []byte, matches []rawMatch, cut int) int {
	for cut > 0 {
		// Ensure cut does not land inside any match span.
		adjusted := false
		for i := len(matches) - 1; i >= 0; i-- {
			m := matches[i]
			if m.start >= cut {
				continue
			}
			if cut < m.end {
				cut = m.start
				adjusted = true
				break
			}
			if cut == m.end {
				if utf8.RuneStart(raw[cut]) || len(TruncateUTF8Bytes(raw, cut)) == cut {
					return cut
				}
				cut = m.start
				adjusted = true
				break
			}
			break
		}
		if adjusted {
			continue
		}
		if utf8.RuneStart(raw[cut]) || len(TruncateUTF8Bytes(raw, cut)) == cut {
			return cut
		}
		cut--
	}
	return 0
}

// WriteWindow returns the number of original bytes consumed. Hold a raw
// suffix for hard cutoffs as well as the dependencies of later passes.
func (r *Stream) WriteWindow(dst Writer, raw []byte, s *SecretScrubber, preserveLines bool) int {
	vals, _, wm := s.snapshotWithMatcher()
	if len(vals) == 0 || wm == nil {
		_, _ = dst.Write(raw)
		return len(raw)
	}
	keep := wm.maxLen
	if len(raw) <= keep {
		return 0
	}
	if r.suppress {
		_, _ = dst.WriteString(replacement(string(raw), preserveLines))
		return len(raw)
	}
	reserve := wm.reserve

	// Single-pass multi-pattern scan over raw bytes (no string conversion).
	// For '*'-containing scrubbers we only need a quick hit check before
	// delegating to the exact ordered multi-pass reducer.
	if wm.hasStar {
		if !wm.containsAnyBytes(raw) {
			chunk := TruncateUTF8Bytes(raw, len(raw)-reserve)
			_, _ = dst.Write(chunk)
			return len(chunk)
		}
	} else {
		matches, overlapped := wm.findAllBytes(raw, r.matches)
		if !overlapped && cap(matches) <= 4096 {
			r.matches = matches
		} else {
			r.matches = nil
		}
		if !overlapped && len(matches) == 0 {
			chunk := TruncateUTF8Bytes(raw, len(raw)-reserve)
			_, _ = dst.Write(chunk)
			return len(chunk)
		}

		// Single-pass zero-allocation fast path when no secret contains '*' and
		// all matches in raw are pairwise disjoint: sequential longest-first
		// ReplaceAll is mathematically identical to direct in-order substitution.
		// Never commit past len(raw)-reserve so dynamic mid-stream secret
		// registrations always retain sufficient raw lookahead.
		if !overlapped {
			plainLimit := max(0, len(raw)-reserve)
			capLimit := plainLimit
			for _, m := range matches {
				if m.start >= plainLimit {
					break
				}
				if m.end > plainLimit {
					capLimit = m.start
					break
				}
			}
			cut := alignDisjointStreamCut(raw, matches, capLimit)
			if cut > 0 {
				pos := 0
				for _, m := range matches {
					if m.start >= cut {
						break
					}
					if m.start > pos {
						_, _ = dst.Write(raw[pos:m.start])
					}
					_, _ = dst.WriteString(wm.maskFor(m.patIdx, preserveLines))
					pos = m.end
				}
				if pos < cut {
					_, _ = dst.Write(raw[pos:cut])
				}
				return cut
			}
			if len(raw) > max(256<<10, 2*reserve) {
				r.suppress = true
				_, _ = dst.WriteString(replacement(string(raw), preserveLines))
				return len(raw)
			}
			return 0
		}
	}

	// Exact ordered multi-pass fallback using compact interval piece tracking
	// for overlapping or '*'-containing secrets.
	text := string(raw[:len(raw)-keep])
	r.pieces = append(r.pieces[:0], offsetPiece{
		outEnd:   len(text),
		rawStart: 0,
		rawEnd:   len(text),
	})
	for _, secret := range vals {
		text = r.stablePass(text, secret, preserveLines)
		if len(text) == 0 {
			break
		}
	}
	for i := len(r.pieces) - 1; i >= 0; i-- {
		p := r.pieces[i]
		pStart := pieceStart(r.pieces, i)
		if p.rawStart < 0 {
			if used := p.rawEnd; used > 0 && (utf8.RuneStart(raw[used]) || len(TruncateUTF8Bytes(raw, used)) == used) {
				_, _ = dst.WriteString(text[:p.outEnd])
				return used
			}
			continue
		}
		for cut := p.outEnd; cut > pStart; cut-- {
			used := p.rawStart + (cut - pStart)
			if used > 0 && (utf8.RuneStart(raw[used]) || len(TruncateUTF8Bytes(raw, used)) == used) {
				_, _ = dst.WriteString(text[:cut])
				return used
			}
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

func (r *Stream) Finish(text string, s *SecretScrubber, preserveLines, truncated bool) string {
	text, _ = r.FinishWithTail(text, s, preserveLines, truncated)
	return text
}

// FinishWithTail also reports the number of trailing output bytes masked
// only as a precaution at a hard cutoff. Locate the partial suffix before
// a shorter match can erase it, then carry its boundary through each pass.
func (r *Stream) FinishWithTail(text string, s *SecretScrubber, preserveLines, truncated bool) (string, int) {
	vals, _, wm := s.snapshotWithMatcher()
	if r.suppress {
		*r = Stream{}
		if text == "" {
			return "", 0
		}
		mask := replacement(text, preserveLines)
		if truncated {
			return mask, len(mask)
		}
		return mask, 0
	}
	if !truncated {
		*r = Stream{}
		if len(vals) == 0 {
			return text, 0
		}
		return redactLiteralsWithMatcher(text, wm, vals, preserveLines), 0
	}
	raw := text
	var confirmed string
	cut := -1
	if start := trailingPrefixStart(text, vals); start < len(text) {
		cut = start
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
	*r = Stream{}
	if cut >= 0 {
		tail := replacement(text[cut:], preserveLines)
		return text[:cut] + tail, len(strings.TrimPrefix(tail, confirmed))
	}
	return text, 0
}

const (
	streamMaxCascadePasses  = 32
	streamMaxPendingDefault = 256 << 10
	streamWriteChunkSize    = 64 << 10
)

// StreamRedactorOptions configures a StreamRedactor.
type StreamRedactorOptions struct {
	// MaxBytes caps total emitted output bytes (<= 0 means unlimited).
	// Redaction always occurs before applying MaxBytes so a secret spanning
	// or ending at the byte cap never leaks a partial prefix or split UTF-8
	// rune, and SecretMask is never emitted partially.
	MaxBytes int

	// PreserveLines replaces multiline secrets with newline-preserving masks
	// (***\n*** / ***\r\n***) so physical line numbers stay aligned.
	PreserveLines bool

	// OnEmit is an optional callback invoked with each committed redacted
	// chunk. When both dst and OnEmit are configured, dst receives the chunk
	// before OnEmit is invoked.
	OnEmit func(chunk string)
}

// StreamRedactor is a thread-safe streaming redactor that handles arbitrary
// chunk splits (including 1-byte chunks and split UTF-8 runes), overlapping
// secrets, cascading "***"-formed secrets (fixed-point bounded to 32 passes),
// JSON/URL-escaped values registered in the SecretScrubber, hard output byte
// caps without leaking partial secret prefixes, and safe cancellation/flushing.
type StreamRedactor struct {
	mu            sync.Mutex
	dst           io.Writer
	scrubber      *SecretScrubber
	maxBytes      int
	preserveLines bool
	onEmit        func(chunk string)

	pending   []byte
	emitted   int
	capped    bool
	truncated bool
	suppress  bool
	flushed   bool
	canceled  bool
}

// NewStreamRedactor constructs a StreamRedactor writing committed, redacted
// UTF-8-safe chunks to dst (and/or opts.OnEmit). Either dst or opts.OnEmit
// (or both) may be non-nil.
func NewStreamRedactor(dst io.Writer, scrubber *SecretScrubber, opts StreamRedactorOptions) *StreamRedactor {
	return &StreamRedactor{
		dst:           dst,
		scrubber:      scrubber,
		maxBytes:      opts.MaxBytes,
		preserveLines: opts.PreserveLines,
		onEmit:        opts.OnEmit,
	}
}

// Write ingests p, buffers any lookahead needed to prevent partial-secret or
// cascading-mask leaks, and emits all provably safe redacted chunks.
func (r *StreamRedactor) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.canceled {
		return 0, context.Canceled
	}
	if r.flushed {
		return 0, io.ErrClosedPipe
	}
	if len(p) == 0 {
		return 0, nil
	}
	if r.capped {
		r.truncated = true
		return len(p), nil
	}
	if r.suppress {
		return len(p), nil
	}

	// Process large writes in bounded chunks so ordinary multi-MiB payloads
	// stream smoothly without tripping the pending-cascade safety cap.
	vals, _, wm := r.scrubber.snapshotWithMatcher()
	chunkSize := streamWriteChunkSize
	if len(vals) > 0 && 2*len(vals[0]) > chunkSize {
		chunkSize = 2 * len(vals[0])
	}

	written := 0
	for len(p) > 0 {
		take := min(len(p), chunkSize)
		part := p[:take]
		p = p[take:]

		if err := r.ingestChunkLocked(part, vals, wm); err != nil {
			return written, err
		}
		written += take
		if r.capped || r.suppress {
			if r.capped && len(p) > 0 {
				r.truncated = true
			}
			written += len(p)
			break
		}
		// Refresh snapshot between chunks in case another goroutine registered
		// new secrets mid-write.
		if len(p) > 0 {
			vals, _, wm = r.scrubber.snapshotWithMatcher()
		}
	}
	return written, nil
}

// WriteString writes string s to r.
func (r *StreamRedactor) WriteString(s string) (int, error) {
	return r.Write([]byte(s))
}

// Flush redacts and emits all remaining buffered bytes. When truncated is true,
// any trailing partial prefix (>= 4 bytes) of a registered secret is masked
// before redaction so cutoffs never expose secret prefixes.
// Flush is idempotent; subsequent calls return nil.
func (r *StreamRedactor) Flush(truncated bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.flushLocked(truncated)
}

// Cancel marks the stream canceled, flushes remaining buffered bytes as
// truncated (masking any trailing partial secret prefix), and causes future
// Write calls to fail with context.Canceled. Cancel is idempotent.
func (r *StreamRedactor) Cancel() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.canceled = true
	if r.flushed {
		return nil
	}
	return r.flushLocked(true)
}

// Close flushes the stream as non-truncated if it has not already been flushed
// or canceled. Close is idempotent.
func (r *StreamRedactor) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.flushed {
		return nil
	}
	return r.flushLocked(false)
}

// Truncated reports whether output was truncated either by MaxBytes, an
// upstream truncated flush/cancel, or fail-closed cascade suppression.
func (r *StreamRedactor) Truncated() bool {
	r.mu.Lock()
	v := r.truncated
	r.mu.Unlock()
	return v
}

// Canceled reports whether Cancel has been called on r.
func (r *StreamRedactor) Canceled() bool {
	r.mu.Lock()
	v := r.canceled
	r.mu.Unlock()
	return v
}

// BytesEmitted returns the total number of redacted bytes emitted so far.
func (r *StreamRedactor) BytesEmitted() int {
	r.mu.Lock()
	n := r.emitted
	r.mu.Unlock()
	return n
}

func (r *StreamRedactor) ingestChunkLocked(part []byte, vals []string, wm *multiMatcher) error {
	r.pending = append(r.pending, part...)

	// Fast path when no secrets are registered: emit all complete UTF-8 bytes
	// while retaining at most an incomplete trailing UTF-8 sequence (<= 3 bytes).
	if len(vals) == 0 || wm == nil {
		complete := TruncateUTF8Bytes(r.pending, len(r.pending))
		if len(complete) == 0 {
			return nil
		}
		if err := r.emitPlainLocked(string(complete)); err != nil {
			return err
		}
		if r.capped {
			r.pending = nil
			return nil
		}
		r.consumePendingLocked(len(complete))
		return nil
	}

	maxLen := wm.maxLen
	if len(r.pending) <= maxLen {
		return nil
	}

	hasStar := wm.hasStar
	if !wm.containsAnyBytes(r.pending) {
		limit := len(r.pending) - maxLen
		if hasStar {
			limit = pullBackForLeftCascade(r.pending, limit, vals, maxLen)
		}
		if limit > 0 {
			safe := TruncateUTF8Bytes(r.pending[:limit], limit)
			if len(safe) > 0 {
				if err := r.emitPlainLocked(string(safe)); err != nil {
					return err
				}
				if r.capped {
					r.pending = nil
					return nil
				}
				r.consumePendingLocked(len(safe))
				return nil
			}
		}
		return r.enforcePendingBoundLocked(maxLen)
	}

	// One or more secrets matched inside pending. Run fixed-point overlapping
	// redaction tracking exact raw spans for every resulting mask.
	raw := string(r.pending)
	spans, failClosed := redactRawSpans(raw, wm, vals, r.preserveLines, false)
	if failClosed {
		return r.enterSuppressLocked()
	}

	// Determine the largest raw offset safeCut where committed bytes and masks
	// cannot be altered by any future input bytes.
	safeCut := computeSafeRawCut(r.pending, spans, vals, maxLen, hasStar)
	if safeCut > 0 {
		if err := r.emitSpansUpToLocked(raw, spans, safeCut); err != nil {
			return err
		}
		if r.capped {
			r.pending = nil
			return nil
		}
		r.consumePendingLocked(safeCut)
		return nil
	}

	return r.enforcePendingBoundLocked(maxLen)
}

func (r *StreamRedactor) flushLocked(truncated bool) error {
	if r.flushed {
		return nil
	}
	r.flushed = true
	if truncated {
		r.truncated = true
	}
	if r.capped || r.suppress || len(r.pending) == 0 {
		r.pending = nil
		return nil
	}

	raw := string(r.pending)
	r.pending = nil

	vals, _, wm := r.scrubber.snapshotWithMatcher()
	if len(vals) == 0 {
		return r.emitPlainLocked(raw)
	}

	spans, failClosed := redactRawSpans(raw, wm, vals, r.preserveLines, truncated)
	if failClosed {
		return r.enterSuppressLocked()
	}
	return r.emitSpansUpToLocked(raw, spans, len(raw))
}

func (r *StreamRedactor) enforcePendingBoundLocked(maxLen int) error {
	bound := max(streamMaxPendingDefault, 4*maxLen)
	if len(r.pending) > bound {
		return r.enterSuppressLocked()
	}
	return nil
}

func (r *StreamRedactor) enterSuppressLocked() error {
	r.suppress = true
	r.truncated = true
	r.pending = nil
	return r.emitMaskLocked(SecretMask)
}

func (r *StreamRedactor) consumePendingLocked(n int) {
	if n <= 0 {
		return
	}
	if n >= len(r.pending) {
		r.pending = r.pending[:0]
		return
	}
	rem := copy(r.pending, r.pending[n:])
	r.pending = r.pending[:rem]
}

// emitPlainLocked emits plain (non-mask) safe text while strictly enforcing
// MaxBytes and UTF-8 rune boundaries.
func (r *StreamRedactor) emitPlainLocked(chunk string) error {
	if chunk == "" || r.capped {
		if chunk != "" && r.capped {
			r.truncated = true
		}
		return nil
	}
	if r.maxBytes > 0 {
		rem := r.maxBytes - r.emitted
		if rem <= 0 {
			r.capped = true
			r.truncated = true
			return nil
		}
		if len(chunk) > rem {
			chunk = TruncateUTF8Bytes(chunk, rem)
			r.capped = true
			r.truncated = true
		}
	}
	if chunk == "" {
		return nil
	}
	return r.writeOutputLocked(chunk)
}

// emitMaskLocked emits an atomic replacement mask (e.g. "***" or "***\n***").
// When MaxBytes does not have enough room for a complete SecretMask, it caps
// cleanly rather than emitting a partial mask fragment.
func (r *StreamRedactor) emitMaskLocked(mask string) error {
	if mask == "" || r.capped {
		if mask != "" && r.capped {
			r.truncated = true
		}
		return nil
	}
	if r.maxBytes > 0 {
		rem := r.maxBytes - r.emitted
		if rem < len(mask) {
			// If preserveLines produced a multiline mask ("***\n***"), emit as
			// many whole masked lines as fit, never a partial "***" token.
			if r.preserveLines && strings.Contains(mask, "\n") {
				fit := fitCompleteMaskLines(mask, rem)
				r.capped = true
				r.truncated = true
				if fit == "" {
					return nil
				}
				return r.writeOutputLocked(fit)
			}
			r.capped = true
			r.truncated = true
			return nil
		}
	}
	return r.writeOutputLocked(mask)
}

func fitCompleteMaskLines(mask string, rem int) string {
	if rem < len(SecretMask) {
		return ""
	}
	best := 0
	pos := 0
	for pos < len(mask) {
		nl := strings.IndexByte(mask[pos:], '\n')
		if nl < 0 {
			if len(mask) <= rem {
				best = len(mask)
			}
			break
		}
		lineEnd := pos + nl + 1
		if lineEnd <= rem {
			best = lineEnd
			pos = lineEnd
			continue
		}
		// Check if the "***" before the newline still fits without the newline.
		beforeNL := pos + nl
		if beforeNL > pos && mask[beforeNL-1] == '\r' {
			beforeNL--
		}
		if beforeNL <= rem {
			best = beforeNL
		}
		break
	}
	return mask[:best]
}

func (r *StreamRedactor) writeOutputLocked(chunk string) error {
	if r.dst != nil {
		if _, err := io.WriteString(r.dst, chunk); err != nil {
			return err
		}
	}
	r.emitted += len(chunk)
	if r.onEmit != nil {
		r.onEmit(chunk)
	}
	return nil
}

type rawMaskSpan struct {
	start int // inclusive byte offset in raw pending
	end   int // exclusive byte offset in raw pending
}

func (r *StreamRedactor) emitSpansUpToLocked(raw string, spans []rawMaskSpan, cut int) error {
	pos := 0
	for _, sp := range spans {
		if sp.start >= cut {
			break
		}
		if sp.start > pos {
			if err := r.emitPlainLocked(raw[pos:sp.start]); err != nil {
				return err
			}
			if r.capped {
				return nil
			}
		}
		end := min(sp.end, cut)
		mask := replacement(raw[sp.start:end], r.preserveLines)
		if err := r.emitMaskLocked(mask); err != nil {
			return err
		}
		if r.capped {
			return nil
		}
		pos = end
	}
	if pos < cut {
		return r.emitPlainLocked(raw[pos:cut])
	}
	return nil
}

// redactRawSpans computes merged raw byte intervals that must be masked in raw,
// iterating to fixed point whenever any secret contains "*" (so replacements
// cannot reform another secret). Returns failClosed=true if cascade passes
// exceed streamMaxCascadePasses.
func redactRawSpans(raw string, wm *multiMatcher, vals []string, preserveLines, truncated bool) ([]rawMaskSpan, bool) {
	spans := findMergedSpans(raw, wm, vals)
	if truncated {
		if cut := trailingPrefixStart(raw, vals); cut < len(raw) {
			spans = mergeAdditionalSpan(spans, rawMaskSpan{start: cut, end: len(raw)})
		}
	}
	if len(spans) == 0 {
		return nil, false
	}
	if wm == nil || !wm.hasStar {
		return spans, false
	}

	// Build current rendered text and per-output-byte raw span mappings so
	// subsequent fixed-point passes map matches back to exact original raw spans.
	cur, rawStart, rawEnd := renderWithRawMap(raw, spans, preserveLines)
	for pass := 0; ; pass++ {
		nextSpans := findMergedSpans(cur, wm, vals)
		if len(nextSpans) == 0 && truncated {
			// Also check post-replacement trailing partial prefixes (e.g.
			// "AAAAAAAA" -> "***" forming prefix "***SUPER_SE" of "***SUPER_SECRET").
			if cut := trailingPrefixStart(cur, vals); cut < len(cur) {
				nextSpans = []rawMaskSpan{{start: cut, end: len(cur)}}
			}
		}
		if len(nextSpans) == 0 {
			break
		}
		if pass >= streamMaxCascadePasses {
			return nil, true
		}
		// Lift matches in cur back to exact original raw spans and merge with
		// existing raw spans.
		prevSpans := slices.Clone(spans)
		for _, sp := range nextSpans {
			rs := rawStart[sp.start]
			re := rawEnd[sp.end-1]
			spans = mergeAdditionalSpan(spans, rawMaskSpan{start: rs, end: re})
		}
		if slices.Equal(spans, prevSpans) {
			break
		}
		cur, rawStart, rawEnd = renderWithRawMap(raw, spans, preserveLines)
	}
	return spans, false
}

func mergeAdditionalSpan(spans []rawMaskSpan, extra rawMaskSpan) []rawMaskSpan {
	if extra.start >= extra.end {
		return spans
	}
	out := make([]rawMaskSpan, 0, len(spans)+1)
	inserted := false
	for _, sp := range spans {
		if sp.end <= extra.start {
			out = append(out, sp)
			continue
		}
		if sp.start >= extra.end {
			if !inserted {
				out = append(out, extra)
				inserted = true
			}
			out = append(out, sp)
			continue
		}
		// Overlapping interval: expand extra to absorb sp.
		if sp.start < extra.start {
			extra.start = sp.start
		}
		if sp.end > extra.end {
			extra.end = sp.end
		}
	}
	if !inserted {
		out = append(out, extra)
	}
	return out
}

func renderWithRawMap(raw string, spans []rawMaskSpan, preserveLines bool) (string, []int, []int) {
	var sb strings.Builder
	sb.Grow(len(raw))
	rawStart := make([]int, 0, len(raw))
	rawEnd := make([]int, 0, len(raw))
	pos := 0
	for _, sp := range spans {
		for i := pos; i < sp.start; i++ {
			sb.WriteByte(raw[i])
			rawStart = append(rawStart, i)
			rawEnd = append(rawEnd, i+1)
		}
		mask := replacement(raw[sp.start:sp.end], preserveLines)
		sb.WriteString(mask)
		for range len(mask) {
			rawStart = append(rawStart, sp.start)
			rawEnd = append(rawEnd, sp.end)
		}
		pos = sp.end
	}
	for i := pos; i < len(raw); i++ {
		sb.WriteByte(raw[i])
		rawStart = append(rawStart, i)
		rawEnd = append(rawEnd, i+1)
	}
	return sb.String(), rawStart, rawEnd
}

// computeSafeRawCut returns the largest raw byte offset <= len(pending)-maxLen
// that is guaranteed invariant under any future appended bytes and falls on a
// valid UTF-8 boundary outside every uncommitted mask span.
func computeSafeRawCut(pending []byte, spans []rawMaskSpan, vals []string, maxLen int, hasStar bool) int {
	n := len(pending)
	limit := n - maxLen
	if limit <= 0 {
		return 0
	}

	if !hasStar {
		// Pull limit back if any span straddles limit.
		for _, sp := range spans {
			if sp.start >= limit {
				break
			}
			if sp.end > limit {
				limit = sp.start
				break
			}
		}
		return alignCutToUTF8(pending, spans, limit)
	}

	// With "*"-containing secrets, a future mask at >= limit can cascade left
	// through matching prefixes, and an existing mask within maxLen-1 bytes of
	// limit could combine with bytes at >= limit in a future pass.
	limit = pullBackForLeftCascade(pending, limit, vals, maxLen)
	for {
		prev := limit
		for i := len(spans) - 1; i >= 0; i-- {
			sp := spans[i]
			if sp.start >= limit {
				continue
			}
			if sp.end > limit-(maxLen-1) {
				limit = sp.start
			}
		}
		if limit == prev {
			break
		}
		limit = pullBackForLeftCascade(pending, limit, vals, maxLen)
		if limit <= 0 {
			return 0
		}
	}
	return alignCutToUTF8(pending, spans, limit)
}

// alignCutToUTF8 ensures cut does not split a multi-byte UTF-8 rune outside a
// mask span (if cut lands exactly on a span's end, that span already ends on
// an atomic mask boundary).
func alignCutToUTF8(pending []byte, spans []rawMaskSpan, cut int) int {
	if cut <= 0 {
		return 0
	}
	for _, sp := range spans {
		if sp.end == cut {
			return cut
		}
		if sp.start < cut && cut < sp.end {
			cut = sp.start
			break
		}
	}
	if cut <= 0 {
		return 0
	}
	aligned := len(TruncateUTF8Bytes(pending[:cut], cut))
	// Ensure backing up for an incomplete UTF-8 rune did not step inside an
	// earlier mask span.
	for _, sp := range spans {
		if sp.start < aligned && aligned < sp.end {
			return sp.start
		}
	}
	return aligned
}

// pullBackForLeftCascade walks backwards from limit to ensure no future "***"
// generated at >= limit can cascade leftward across the returned offset via
// any "*"-containing secret's prefix before any "*" run.
func pullBackForLeftCascade(pending []byte, limit int, vals []string, maxLen int) int {
	if limit <= 0 {
		return 0
	}
	var prefixes [][]byte
	seen := make(map[string]struct{})
	for _, v := range vals {
		for i := 1; i < len(v); i++ {
			if v[i] == '*' {
				pre := v[:i]
				if _, dup := seen[pre]; !dup {
					seen[pre] = struct{}{}
					prefixes = append(prefixes, []byte(pre))
				}
			}
		}
	}
	if len(prefixes) == 0 {
		return limit
	}

	// Track reachable positions indexed backwards by offset = limit - pos so the
	// common case (cascade dies within maxLen bytes) uses zero heap allocations.
	n := len(pending)
	var small [128]bool
	reach := small[:1]
	reach[0] = true // pos == limit
	maxReachOffset := 0
	for pos := limit - 1; pos >= 0; pos-- {
		offset := limit - pos
		if offset-maxReachOffset > maxLen {
			break
		}
		reach = append(reach, false)
		for _, pre := range prefixes {
			end := pos + len(pre)
			if end > n || !bytes.Equal(pending[pos:end], pre) {
				continue
			}
			// Check whether end (or up to 2 bytes earlier in case of raw "*"
			// overlap with SecretMask) reaches a future mask position.
			lo := max(pos+1, end-2)
			hi := min(end, limit)
			hit := end >= limit
			for j := lo; !hit && j <= hi; j++ {
				if reach[limit-j] {
					hit = true
				}
			}
			if hit {
				reach[offset] = true
				maxReachOffset = offset
				break
			}
		}
	}
	return limit - maxReachOffset
}
