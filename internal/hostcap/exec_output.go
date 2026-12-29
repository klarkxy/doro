package hostcap

import (
	"bytes"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/klarkxy/doro/internal/secrets"
)

// liveSecretScrubber composes registry-level, window-level, and per-command
// SecretScrubbers without mutating any shared scrubber, automatically refreshing
// its merged snapshot whenever any underlying scrubber registers new secrets.
type liveSecretScrubber struct {
	mu      sync.Mutex
	sources []*secrets.SecretScrubber
	vers    []uint64
	cached  *secrets.SecretScrubber
}

func newLiveSecretScrubber(sources ...*secrets.SecretScrubber) *liveSecretScrubber {
	var active []*secrets.SecretScrubber
	for _, s := range sources {
		if s == nil {
			continue
		}
		if !slices.Contains(active, s) {
			active = append(active, s)
		}
	}
	ls := &liveSecretScrubber{
		sources: active,
		vers:    make([]uint64, len(active)),
	}
	ls.current()
	return ls
}

func (l *liveSecretScrubber) current() *secrets.SecretScrubber {
	sc, _ := l.currentWithVersion()
	return sc
}

// currentWithVersion returns a scrubber snapshot paired with the exact source
// version sum sampled inside the snapshot critical section before reading each
// source's values, so any concurrent registration leaves sourceVersionSum()
// strictly greater than the returned version.
func (l *liveSecretScrubber) currentWithVersion() (*secrets.SecretScrubber, uint64) {
	if l == nil || len(l.sources) == 0 {
		return nil, 0
	}
	if len(l.sources) == 1 {
		v := l.sources[0].Version()
		return l.sources[0], v
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cached != nil {
		stale := false
		for i, s := range l.sources {
			if s.Version() != l.vers[i] {
				stale = true
				break
			}
		}
		if !stale {
			var sum uint64
			for _, v := range l.vers {
				sum += v
			}
			return l.cached, sum
		}
	}
	// Read each source's Version() BEFORE reading its values so a concurrent
	// AddValue always leaves Version() > l.vers[i] and forces a refresh next time.
	v0 := l.sources[0].Version()
	merged := l.sources[0].Clone()
	l.vers[0] = v0
	sum := v0
	for i := 1; i < len(l.sources); i++ {
		vi := l.sources[i].Version()
		merged = merged.Merge(l.sources[i])
		l.vers[i] = vi
		sum += vi
	}
	l.cached = merged
	return l.cached, sum
}

func (l *liveSecretScrubber) sourceVersionSum() uint64 {
	if l == nil {
		return 0
	}
	var sum uint64
	for _, s := range l.sources {
		sum += s.Version()
	}
	return sum
}

func finalizeExecStream(buf *limitedBuffer, maxOutput int, scrubber *secrets.SecretScrubber, interrupted bool) (string, bool) {
	decoded, captureTruncated := buf.decoded(interrupted)
	var stream secrets.Stream
	redactedStr := stream.Finish(decoded, scrubber, false, captureTruncated || interrupted)
	if len(redactedStr) > maxOutput {
		return secrets.TruncateUTF8Bytes(redactedStr, maxOutput), true
	}
	return redactedStr, captureTruncated
}

type redactingStreamWriter struct {
	mu       sync.Mutex
	stream   string
	secrets  *liveSecretScrubber
	emit     func(stream, chunk string)
	rawBuf   []byte
	pending  []byte
	redactor secrets.Stream
	maxBytes int
	emitted  int
	capped   bool
}

func newRedactingStreamWriter(stream string, maxBytes int, scrubber *secrets.SecretScrubber, emit func(stream, chunk string)) *redactingStreamWriter {
	return newLiveRedactingStreamWriter(stream, maxBytes, newLiveSecretScrubber(scrubber), emit)
}

func newLiveRedactingStreamWriter(stream string, maxBytes int, scrubber *liveSecretScrubber, emit func(stream, chunk string)) *redactingStreamWriter {
	return &redactingStreamWriter{
		stream:   stream,
		secrets:  scrubber,
		emit:     emit,
		maxBytes: maxBytes,
	}
}

func (w *redactingStreamWriter) Write(p []byte) (int, error) {
	if len(p) == 0 || w.emit == nil {
		return len(p), nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.capped {
		return len(p), nil
	}

	// stdout pipe reads can end anywhere in a UTF-8 rune. Decode only
	// complete bytes and retain the tail for the next call, even for
	// chunks larger than the legacy code-page fallback threshold.
	raw := p
	if len(w.rawBuf) != 0 {
		raw = append(w.rawBuf, p...)
	}
	complete := secrets.TruncateUTF8Bytes(raw, len(raw))
	switch {
	case utf8.Valid(complete):
		if runtime.GOOS == "windows" && len(complete) < len(raw) {
			// A legacy code-page character can also look like valid UTF-8.
			// If the next rune is incomplete, defer the ambiguous part of
			// this line until we can distinguish the two encodings.
			start := bytes.LastIndexByte(complete, '\n') + 1
			if len(complete)-start < 4096 {
				for i, b := range complete[start:] {
					if b >= utf8.RuneSelf {
						complete = complete[:start+i]
						break
					}
				}
			}
		}
		w.pushDecodedLocked(complete)
		raw = raw[len(complete):]
	default:
		// On Windows, preserve the existing OEM/ANSI fallback for
		// non-UTF-8 output, waiting for a newline or 4 KiB.
		end := bytes.LastIndexByte(raw, '\n') + 1
		if end == 0 && len(raw) >= 4096 {
			end = len(raw)
		}
		if end > 0 {
			w.pushDecodedLocked([]byte(decodeProcessOutput(raw[:end])))
			raw = raw[end:]
		}
	}
	// The caller owns p and can overwrite it immediately after Write.
	w.rawBuf = append(w.rawBuf[:0], raw...)
	return len(p), nil
}

func (w *redactingStreamWriter) emitBoundedLocked(chunk string) {
	if chunk == "" || w.capped {
		return
	}
	if w.maxBytes > 0 {
		rem := w.maxBytes - w.emitted
		if rem <= 0 {
			w.capped = true
			return
		}
		if len(chunk) > rem {
			chunk = secrets.TruncateUTF8Bytes(chunk, rem)
			w.capped = true
		}
	}
	if chunk != "" {
		w.emitted += len(chunk)
		w.emit(w.stream, chunk)
	}
}

func (w *redactingStreamWriter) pushDecodedLocked(decoded []byte) {
	if len(decoded) == 0 {
		return
	}
	sc := w.secrets.current()
	if sc.MaxSecretLen() == 0 {
		w.emitBoundedLocked(string(decoded))
		return
	}

	// Retain the raw suffix until the longest possible match is known.
	// Redacting a shorter prefix immediately would prevent a longer
	// registered value spanning a write boundary from matching.
	w.pending = append(w.pending, decoded...)
	var out strings.Builder
	used := w.redactor.WriteWindow(&out, w.pending, sc, false)
	w.pending = w.pending[:copy(w.pending, w.pending[used:])]
	w.emitBoundedLocked(out.String())
}

func (w *redactingStreamWriter) Flush(truncated bool) {
	if w.emit == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	if !w.capped {
		tail := string(w.pending) + decodeCapturedString(string(w.rawBuf), truncated)
		tail = w.redactor.Finish(tail, w.secrets.current(), false, truncated)
		w.emitBoundedLocked(tail)
	}
	w.rawBuf = nil
	w.pending = nil
}

// A capture limit can cut off a valid UTF-8 stream in the middle of a
// rune. Do not mistake that tail for a change of encoding.
func decodeCapturedString(text string, truncated bool) string {
	if truncated {
		if prefix := secrets.TruncateUTF8Bytes(text, len(text)); len(prefix) < len(text) && utf8.ValidString(prefix) {
			return prefix
		}
	}
	if runtime.GOOS == "windows" && !utf8.ValidString(text) {
		return decodeProcessOutput([]byte(text))
	}
	return text
}

type limitedBuffer struct {
	mu        sync.Mutex
	limit     int // static capture limit when liveLimit is nil
	liveLimit func() int
	buf       strings.Builder
	truncated bool
}

func (b *limitedBuffer) currentLimitLocked() int {
	if b.liveLimit != nil {
		return b.liveLimit()
	}
	return b.limit
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.truncated {
		return len(p), nil
	}
	limit := b.currentLimitLocked()
	if limit <= 0 {
		if len(p) > 0 {
			b.truncated = true
		}
		return len(p), nil
	}
	rem := limit - b.buf.Len()
	if rem > 0 {
		take := min(len(p), rem)
		if b.buf.Cap()-b.buf.Len() < take {
			// Double capacity up to the capture limit. The default
			// append growth path would copy large pipe writes repeatedly.
			capacity := max(b.buf.Cap()*2, b.buf.Len()+take)
			if capacity >= limit-take {
				capacity = limit
			}
			old := b.buf.String()
			b.buf.Reset()
			b.buf.Grow(capacity)
			b.buf.WriteString(old)
		}
		b.buf.Write(p[:take])
		if take < len(p) {
			b.truncated = true
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	return len(p), nil
}

func (b *limitedBuffer) hasOutput() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len() > 0 || b.truncated
}

func (b *limitedBuffer) decoded(interrupted bool) (string, bool) {
	b.mu.Lock()
	// Builder appends never modify bytes already returned by String.
	// Decode a legacy Windows code page after releasing the lock.
	text, truncated := b.buf.String(), b.truncated
	b.mu.Unlock()
	return decodeCapturedString(text, truncated || interrupted), truncated
}
