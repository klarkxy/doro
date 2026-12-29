package bgproc

import (
	"bytes"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/klarkxy/doro/internal/secrets"
)

const (
	// DefaultMaxLogBytes is the default per-stream in-memory log retention cap (1 MiB).
	DefaultMaxLogBytes = 1 << 20

	// HardMaxLogBytes is the upper limit allowed for per-stream log retention (8 MiB).
	HardMaxLogBytes = 8 << 20

	// DefaultLogsMaxBytes is the default byte budget returned by a single Logs() call (64 KiB).
	DefaultLogsMaxBytes = 64 << 10

	// maxPendingIngestBytes caps uncommitted lookahead bytes in streamIngester
	// so pathological streams cannot cause unbounded memory growth.
	maxPendingIngestBytes = 256 << 10
)

// LogChunk is one ordered, UTF-8-safe, redacted chunk emitted by a background process.
type LogChunk struct {
	Seq       int64     `json:"seq"`
	Stream    string    `json:"stream"` // "stdout" | "stderr"
	Text      string    `json:"text"`
	Timestamp time.Time `json:"timestamp"`
}

// LogsOptions controls incremental log reads from a background process.
type LogsOptions struct {
	After     int64
	Stream    string // "" | "all" | "stdout" | "stderr"
	MaxBytes  int    // default DefaultLogsMaxBytes (64 KiB)
	TailLines int
}

// LogsResult is the bounded snapshot returned by Manager.Logs.
type LogsResult struct {
	ID           string     `json:"id"`
	Status       State      `json:"status"`
	Chunks       []LogChunk `json:"chunks"`
	NextCursor   int64      `json:"next_cursor"`
	DroppedBytes int64      `json:"dropped_bytes,omitempty"`
	Truncated    bool       `json:"truncated,omitempty"`
}

type streamRing struct {
	chunks       []LogChunk
	liveBytes    int
	totalBytes   int64
	droppedBytes int64
	maxBytes     int
}

func (r *streamRing) append(chunk LogChunk) {
	if chunk.Text == "" {
		return
	}
	rawLen := len(chunk.Text)
	r.totalBytes += int64(rawLen)

	// If a single chunk exceeds the entire per-stream budget, retain a UTF-8-safe
	// tail and account the omitted prefix in droppedBytes.
	if rawLen > r.maxBytes {
		tail := tailUTF8Bytes(chunk.Text, r.maxBytes)
		r.droppedBytes += int64(rawLen - len(tail))
		chunk.Text = tail
	}

	r.chunks = append(r.chunks, chunk)
	r.liveBytes += len(chunk.Text)

	evicted := 0
	for r.liveBytes > r.maxBytes && evicted < len(r.chunks) {
		r.liveBytes -= len(r.chunks[evicted].Text)
		r.droppedBytes += int64(len(r.chunks[evicted].Text))
		evicted++
	}
	if evicted > 0 {
		// Copy remaining chunks into a fresh slice when the head offset grows
		// large so evicted strings can be GC'd promptly.
		remaining := len(r.chunks) - evicted
		if remaining == 0 {
			r.chunks = r.chunks[:0]
		} else if evicted >= 32 || evicted*2 >= len(r.chunks) {
			compacted := make([]LogChunk, remaining)
			copy(compacted, r.chunks[evicted:])
			r.chunks = compacted
		} else {
			for i := 0; i < evicted; i++ {
				r.chunks[i] = LogChunk{}
			}
			r.chunks = r.chunks[evicted:]
		}
	}
}

// logBuffer stores bounded, redacted stdout and stderr chunks with a shared
// monotonic sequence cursor and broadcast wakeups for WaitReady.
type logBuffer struct {
	mu       sync.Mutex
	nextSeq  int64
	stdout   streamRing
	stderr   streamRing
	notifyCh chan struct{}
}

func newLogBuffer(maxPerStream int) *logBuffer {
	if maxPerStream <= 0 {
		maxPerStream = DefaultMaxLogBytes
	}
	if maxPerStream > HardMaxLogBytes {
		maxPerStream = HardMaxLogBytes
	}
	return &logBuffer{
		stdout:   streamRing{maxBytes: maxPerStream},
		stderr:   streamRing{maxBytes: maxPerStream},
		notifyCh: make(chan struct{}),
	}
}

func (b *logBuffer) appendChunk(stream, text string, ts time.Time) {
	if text == "" {
		return
	}
	b.mu.Lock()
	b.nextSeq++
	chunk := LogChunk{
		Seq:       b.nextSeq,
		Stream:    stream,
		Text:      text,
		Timestamp: ts,
	}
	if stream == "stderr" {
		b.stderr.append(chunk)
	} else {
		chunk.Stream = "stdout"
		b.stdout.append(chunk)
	}
	close(b.notifyCh)
	b.notifyCh = make(chan struct{})
	b.mu.Unlock()
}

func (b *logBuffer) waitCh() <-chan struct{} {
	b.mu.Lock()
	ch := b.notifyCh
	b.mu.Unlock()
	return ch
}

type logStats struct {
	stdoutBytes        int64
	stderrBytes        int64
	stdoutDroppedBytes int64
	stderrDroppedBytes int64
	nextCursor         int64
}

func (b *logBuffer) stats() logStats {
	b.mu.Lock()
	defer b.mu.Unlock()
	return logStats{
		stdoutBytes:        b.stdout.totalBytes,
		stderrBytes:        b.stderr.totalBytes,
		stdoutDroppedBytes: b.stdout.droppedBytes,
		stderrDroppedBytes: b.stderr.droppedBytes,
		nextCursor:         b.nextSeq,
	}
}

func (b *logBuffer) read(id string, status State, opts LogsOptions) LogsResult {
	stream := strings.ToLower(strings.TrimSpace(opts.Stream))
	if stream == "" {
		stream = "all"
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultLogsMaxBytes
	}

	b.mu.Lock()
	latestSeq := b.nextSeq
	var selected []LogChunk
	var dropped int64

	switch stream {
	case "stdout":
		dropped = b.stdout.droppedBytes
		selected = filterAfter(b.stdout.chunks, opts.After)
	case "stderr":
		dropped = b.stderr.droppedBytes
		selected = filterAfter(b.stderr.chunks, opts.After)
	default:
		dropped = b.stdout.droppedBytes + b.stderr.droppedBytes
		selected = mergeAfter(b.stdout.chunks, b.stderr.chunks, opts.After)
	}
	b.mu.Unlock()

	truncated := false

	// Optional TailLines keeps the last opts.TailLines lines across selected chunks.
	if opts.TailLines > 0 && len(selected) > 0 {
		var tailTrunc bool
		selected, tailTrunc = applyTailLines(selected, opts.TailLines)
		if tailTrunc {
			truncated = true
		}
	}

	// Enforce MaxBytes on the returned chunk payload without losing unread bytes
	// on incremental After pagination: if at least one whole chunk already fits,
	// stop before an overflowing chunk so NextCursor points to the last complete
	// chunk and the next poll retrieves the full overflowing chunk losslessly.
	bounded := make([]LogChunk, 0, len(selected))
	usedBytes := 0
	for _, ch := range selected {
		if usedBytes >= maxBytes {
			truncated = true
			break
		}
		rem := maxBytes - usedBytes
		if len(ch.Text) <= rem {
			bounded = append(bounded, ch)
			usedBytes += len(ch.Text)
			continue
		}
		if len(bounded) > 0 {
			truncated = true
			break
		}
		// Single chunk exceeds maxBytes on its own: return a UTF-8-safe prefix so
		// callers still make forward progress instead of stalling indefinitely.
		cut := secrets.TruncateUTF8Bytes(ch.Text, rem)
		if cut != "" {
			ch.Text = cut
			bounded = append(bounded, ch)
			usedBytes += len(cut)
		}
		truncated = true
		break
	}

	nextCursor := latestSeq
	if truncated {
		if len(bounded) > 0 {
			nextCursor = bounded[len(bounded)-1].Seq
		} else {
			nextCursor = opts.After
		}
	} else if nextCursor < opts.After {
		nextCursor = opts.After
	}

	return LogsResult{
		ID:           id,
		Status:       status,
		Chunks:       bounded,
		NextCursor:   nextCursor,
		DroppedBytes: dropped,
		Truncated:    truncated,
	}
}

// snapshotAfter returns all currently buffered chunks matching stream with Seq > after.
func (b *logBuffer) snapshotAfter(stream string, after int64) ([]LogChunk, int64) {
	stream = strings.ToLower(strings.TrimSpace(stream))
	if stream == "" {
		stream = "all"
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	switch stream {
	case "stdout":
		return filterAfter(b.stdout.chunks, after), b.nextSeq
	case "stderr":
		return filterAfter(b.stderr.chunks, after), b.nextSeq
	default:
		return mergeAfter(b.stdout.chunks, b.stderr.chunks, after), b.nextSeq
	}
}

func filterAfter(chunks []LogChunk, after int64) []LogChunk {
	if len(chunks) == 0 {
		return nil
	}
	// Binary search first chunk with Seq > after.
	lo, hi := 0, len(chunks)
	for lo < hi {
		mid := lo + (hi-lo)/2
		if chunks[mid].Seq <= after {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo >= len(chunks) {
		return nil
	}
	out := make([]LogChunk, len(chunks)-lo)
	copy(out, chunks[lo:])
	return out
}

func mergeAfter(a, b []LogChunk, after int64) []LogChunk {
	fa := filterAfter(a, after)
	fb := filterAfter(b, after)
	if len(fa) == 0 {
		return fb
	}
	if len(fb) == 0 {
		return fa
	}
	out := make([]LogChunk, 0, len(fa)+len(fb))
	i, j := 0, 0
	for i < len(fa) && j < len(fb) {
		if fa[i].Seq <= fb[j].Seq {
			out = append(out, fa[i])
			i++
		} else {
			out = append(out, fb[j])
			j++
		}
	}
	out = append(out, fa[i:]...)
	out = append(out, fb[j:]...)
	return out
}

func applyTailLines(chunks []LogChunk, tailLines int) ([]LogChunk, bool) {
	if tailLines <= 0 || len(chunks) == 0 {
		return chunks, false
	}
	// Walk backwards counting newline-terminated lines. A final trailing '\n'
	// terminates the last line rather than starting an extra empty line.
	lines := 0
	lastIdx := len(chunks) - 1
	trailingNL := strings.HasSuffix(chunks[lastIdx].Text, "\n")

	for ci := lastIdx; ci >= 0; ci-- {
		txt := chunks[ci].Text
		end := len(txt)
		if ci == lastIdx && trailingNL {
			end--
		}
		for pos := end - 1; pos >= 0; pos-- {
			if txt[pos] == '\n' {
				lines++
				if lines >= tailLines {
					startPos := pos + 1
					truncated := ci > 0 || startPos > 0
					out := make([]LogChunk, 0, len(chunks)-ci)
					if startPos < len(txt) {
						first := chunks[ci]
						first.Text = txt[startPos:]
						out = append(out, first)
					}
					out = append(out, chunks[ci+1:]...)
					return out, truncated
				}
			}
		}
	}
	return chunks, false
}

// tailUTF8Bytes keeps at most maxBytes from the end of s without splitting a UTF-8 rune.
func tailUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

// splitCompleteUTF8 returns the longest prefix length of p that does not end in
// an incomplete valid UTF-8 multi-byte sequence. Invalid interior bytes are not
// held indefinitely; only a genuine 1..3-byte incomplete rune prefix at EOF of p
// is retained for the next Read.
func splitCompleteUTF8(p []byte) int {
	n := len(p)
	if n == 0 {
		return 0
	}
	start := max(0, n-utf8.UTFMax+1)
	for i := n - 1; i >= start; i-- {
		if utf8.RuneStart(p[i]) {
			rem := p[i:]
			if utf8.FullRune(rem) {
				return n
			}
			// Only hold if rem is actually a valid prefix of a multi-byte UTF-8 rune.
			if isValidUTF8Prefix(rem) {
				return i
			}
			return n
		}
	}
	return n
}

func isValidUTF8Prefix(b []byte) bool {
	if len(b) == 0 || len(b) >= utf8.UTFMax {
		return false
	}
	lead := b[0]
	var want int
	switch {
	case lead >= 0xC2 && lead <= 0xDF:
		want = 2
	case lead >= 0xE0 && lead <= 0xEF:
		want = 3
	case lead >= 0xF0 && lead <= 0xF4:
		want = 4
	default:
		return false
	}
	if len(b) >= want {
		return false
	}
	for i := 1; i < len(b); i++ {
		if b[i]&0xC0 != 0x80 {
			return false
		}
	}
	return true
}

// streamIngester incrementally feeds arbitrary pipe reads into a logBuffer while:
//   - preserving split multi-byte UTF-8 runes across read boundaries,
//   - redacting secrets split across arbitrary chunk boundaries (including
//     cross-chunk cascading "***" mask secrets via raw lookahead + fixed-point
//     RedactOverlapping; Wave 2B can also drop in secrets.StreamRedactor), and
//   - flushing safe complete lines (such as "READY addr=...\n") immediately so
//     WaitReady never stalls waiting on lookahead bytes.
type streamIngester struct {
	stream   string
	buf      *logBuffer
	scrubber *secrets.SecretScrubber
	pending  []byte
}

func newStreamIngester(stream string, buf *logBuffer, scrubber *secrets.SecretScrubber) *streamIngester {
	return &streamIngester{
		stream:   stream,
		buf:      buf,
		scrubber: scrubber,
	}
}

func (in *streamIngester) Write(p []byte) {
	if len(p) == 0 {
		return
	}
	in.pending = append(in.pending, p...)
	now := time.Now().UTC()

	completeEnd := splitCompleteUTF8(in.pending)
	if completeEnd == 0 {
		return
	}

	if in.scrubber == nil || in.scrubber.MaxSecretLen() == 0 {
		out := string(in.pending[:completeEnd])
		in.consume(completeEnd)
		in.buf.appendChunk(in.stream, out, now)
		return
	}

	// Fast path: when no registered secret contains a newline, '\n' cannot
	// straddle any secret or cascading "***" mask match, so every complete line
	// up through '\n' can be redacted with fixed-point RedactOverlapping and
	// flushed immediately (keeping WaitReady responsive even under long secrets).
	if nlIdx := bytes.LastIndexByte(in.pending[:completeEnd], '\n'); nlIdx >= 0 {
		lineEnd := nlIdx + 1
		if in.canFlushLineDirectly(in.pending[:lineEnd]) {
			redacted := in.scrubber.RedactOverlapping(string(in.pending[:lineEnd]))
			in.consume(lineEnd)
			in.buf.appendChunk(in.stream, redacted, now)
			completeEnd = splitCompleteUTF8(in.pending)
			if completeEnd == 0 {
				return
			}
		}
	}

	// Newline-less or multiline-secret path: retain raw lookahead rather than
	// committing intermediate single-pass masks so cross-chunk cascading "***"
	// secrets (e.g. inner "12345678" + outer "abcd***efgh") never split across
	// emitted chunks.
	maxLen := in.scrubber.MaxSecretLen()
	holdback := max(2*maxLen, 64)
	if completeEnd > holdback {
		raw := string(in.pending[:completeEnd])
		if in.scrubber.RedactOverlapping(raw) == raw {
			// Zero secret matches anywhere in pending; the prefix leaving at
			// least holdback raw bytes at the tail cannot be touched by a future
			// match or single-step leftward cascade.
			safeEnd := splitCompleteUTF8(in.pending[:completeEnd-holdback])
			if safeEnd > 0 {
				out := string(in.pending[:safeEnd])
				in.consume(safeEnd)
				in.buf.appendChunk(in.stream, out, now)
				return
			}
		}
	}

	// Bound pending bytes if a newline-less stream continuously triggers matches
	// without reaching EOF (fail-closed with trailing-prefix redaction).
	if len(in.pending) > maxPendingIngestBytes {
		raw := string(in.pending[:completeEnd])
		in.consume(completeEnd)
		flushed := in.scrubber.RedactOverlapping(in.scrubber.RedactTrailingPrefix(raw))
		if flushed != "" {
			in.buf.appendChunk(in.stream, flushed, now)
		}
	}
}

// canFlushLineDirectly reports whether flushing up to a '\n' boundary is safe.
// When no registered secret spans a newline (HasMultilineSecret() == false),
// neither raw literals nor SecretMask ("***") contain '\n', so '\n' is an exact
// boundary that cannot split any secret or cascading mask match.
func (in *streamIngester) canFlushLineDirectly(prefix []byte) bool {
	if len(prefix) == 0 || prefix[len(prefix)-1] != '\n' {
		return false
	}
	return !in.scrubber.HasMultilineSecret()
}

func (in *streamIngester) FlushEOF() {
	if len(in.pending) == 0 {
		return
	}
	now := time.Now().UTC()
	raw := string(in.pending)
	in.pending = nil

	if in.scrubber == nil {
		in.buf.appendChunk(in.stream, raw, now)
		return
	}
	flushed := in.scrubber.RedactOverlapping(raw)
	if flushed != "" {
		in.buf.appendChunk(in.stream, flushed, now)
	}
}

func (in *streamIngester) consume(n int) {
	if n <= 0 {
		return
	}
	if n >= len(in.pending) {
		in.pending = in.pending[:0]
		return
	}
	copy(in.pending, in.pending[n:])
	in.pending = in.pending[:len(in.pending)-n]
}
