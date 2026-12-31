package session

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sync/atomic"
	"unicode/utf8"
)

const truncatedLogSuffix = "... [truncated]"

var fallbackSessionSeq atomic.Uint64

func newSessionID() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return "sess-" + hex.EncodeToString(buf[:])
	}
	return fmt.Sprintf("sess-seq-%d", fallbackSessionSeq.Add(1))
}

type logSnapshot struct {
	entries   []LogEntry
	truncated bool
	dropped   int
}

// boundedLogBuffer caps buffered console/background log entries by estimated byte size.
// Once full, additional entries are dropped deterministically and counted in dropped.
type boundedLogBuffer struct {
	maxBytes  int
	usedBytes int
	entries   []LogEntry
	truncated bool
	dropped   int
}

func newBoundedLogBuffer(maxBytes int) boundedLogBuffer {
	return boundedLogBuffer{maxBytes: maxBytes}
}

func logEntryCost(e LogEntry) int {
	// Account for level + message + minimal separator overhead.
	return len(e.Level) + len(e.Message) + 2
}

func (b *boundedLogBuffer) append(entry LogEntry) bool {
	if b.maxBytes <= 0 {
		return false
	}
	cost := logEntryCost(entry)
	if b.usedBytes+cost <= b.maxBytes {
		b.entries = append(b.entries, entry)
		b.usedBytes += cost
		return true
	}

	// If the buffer is still empty and a single entry exceeds maxBytes, keep a
	// bounded prefix of that entry so callers still see the start of the message.
	if len(b.entries) == 0 {
		overhead := len(entry.Level) + 2
		msgBudget := b.maxBytes - overhead
		if msgBudget > 0 {
			entry.Message = truncateLogMessage(entry.Message, msgBudget)
			b.entries = append(b.entries, entry)
			b.usedBytes = logEntryCost(entry)
			b.truncated = true
			return true
		}
	}

	b.truncated = true
	b.dropped++
	return false
}

func (b *boundedLogBuffer) drain() logSnapshot {
	snap := logSnapshot{
		entries:   b.entries,
		truncated: b.truncated,
		dropped:   b.dropped,
	}
	b.entries = nil
	b.usedBytes = 0
	b.truncated = false
	b.dropped = 0
	return snap
}

func truncateLogMessage(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= len(truncatedLogSuffix) {
		return trimUTF8(s, maxBytes)
	}
	return trimUTF8(s, maxBytes-len(truncatedLogSuffix)) + truncatedLogSuffix
}

func trimUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

type turnLogSink struct {
	buf           *boundedLogBuffer
	turnSeq       int64
	actor         string
	floorDepth    int
	frameID       uint64
	parentFrameID uint64
	parentTurnSeq int64
	internal      bool
}

// turnSink requires s.mu. Returns nil when the scope is background or detached.
func (s *Session) turnSink(scope int64) *turnLogSink {
	if scope <= 0 {
		return nil
	}
	sink := s.turnLogMap[scope]
	if sink == nil || sink.buf == nil {
		return nil
	}
	return sink
}

// logBufferForSink requires s.mu. Detached scopes log to the background buffer.
func (s *Session) logBufferForSink(sink *turnLogSink) *boundedLogBuffer {
	if sink != nil && sink.buf != nil {
		return sink.buf
	}
	return &s.bgLogs
}

func (s *Session) redactLogMessage(text string) string {
	if s.redactEdge != nil {
		// A protected prefix longer than either buffer suffices for both
		// truncation and drop accounting. Grow only if masks or the guard
		// leave too little to tell. Opaque callbacks see the entire field.
		limit := max(s.maxLogBytes, s.bgLogs.maxBytes)
		for n := limit; n > 0 && n < len(text)-n; n *= 2 {
			if head, _ := s.redactEdge(text[:2*n], false); len(head) > limit {
				return head
			}
		}
	}
	return s.redact(text)
}
