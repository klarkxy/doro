package session

import (
	"strings"
	"testing"
)

func TestLogRedactionBudget(t *testing.T) {
	const capBytes = 64
	const key = "synthetic-key"
	huge := key + strings.Repeat("x", 1<<20)
	for _, bg := range []bool{false, true} {
		var whole, edges int
		s := &Session{
			maxLogBytes: capBytes, bgLogs: newBoundedLogBuffer(capBytes),
			turnLogMap: map[int64]*boundedLogBuffer{1: {maxBytes: capBytes}},
			redact: func(v string) string {
				whole++
				return strings.ReplaceAll(v, key, "***")
			},
			redactEdge: func(v string, tail bool) (string, bool) {
				edges++
				if tail || len(v) > 2*capBytes {
					t.Fatalf("unexpected log window: tail=%v bytes=%d", tail, len(v))
				}
				return strings.ReplaceAll(v[:len(v)-len(key)+1], key, "***"), true
			},
		}
		appendLine := func(msg string) {
			s.appendConsole(LogEntry{Level: "log", Message: msg}, 1, bg)
		}
		buf := s.turnLogMap[1]
		if bg {
			buf = &s.bgLogs
		}
		appendLine(huge)
		appendLine(huge)
		if bg {
			s.appendBackground(LogEntry{Level: "error", Message: huge})
		}
		snap := buf.drain()
		wantDrops := 1
		if bg {
			wantDrops++
		}
		if whole != 0 || edges != 1 || !snap.truncated || snap.dropped != wantDrops || len(snap.entries) != 1 ||
			snap.entries[0].Message != truncateLogMessage("***"+huge[len(key):], capBytes-5) {
			t.Fatalf("bg=%v whole=%d edges=%d snap=%+v", bg, whole, edges, snap)
		}

		// Even an oversized input can fit after masking. The protected
		// prefix alone is too short to decide, so use the complete value.
		appendLine(strings.Repeat(key, 12))
		snap = buf.drain()
		if snap.truncated || len(snap.entries) != 1 || snap.entries[0].Message != strings.Repeat("***", 12) {
			t.Fatalf("bg=%v shrunk entry: %+v", bg, snap)
		}
	}
}
