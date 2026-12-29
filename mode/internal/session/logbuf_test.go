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
		turnBuf := &boundedLogBuffer{maxBytes: capBytes}
		s := &Session{
			maxLogBytes: capBytes, bgLogs: newBoundedLogBuffer(capBytes),
			turnLogMap: map[int64]*turnLogSink{1: {buf: turnBuf, turnSeq: 1}},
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
		buf := turnBuf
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

func TestLogRedactionWithConsoleObserver(t *testing.T) {
	const capBytes = 64
	const key = "synthetic-secret"
	var observed []ConsoleEvent
	turnBuf := &boundedLogBuffer{maxBytes: capBytes}
	s := &Session{
		id:          "sess-test",
		maxLogBytes: capBytes,
		bgLogs:      newBoundedLogBuffer(capBytes),
		turnLogMap:  map[int64]*turnLogSink{1: {buf: turnBuf, turnSeq: 1, actor: "user", floorDepth: 0}},
		redact: func(v string) string {
			return strings.ReplaceAll(v, key, "***")
		},
		redactEdge: func(v string, tail bool) (string, bool) {
			t.Fatalf("redactEdge should not truncate messages sent to OnConsole observer")
			return v, false
		},
		onConsole: func(ev ConsoleEvent) {
			observed = append(observed, ev)
		},
	}

	longMsg := strings.Repeat("a", 80) + "-" + key + "-tail"
	s.appendConsole(LogEntry{Level: "log", Message: longMsg}, 1, false)
	s.appendConsole(LogEntry{Level: "warn", Message: "second-" + key}, 1, false)
	// Background diagnostic (timer error / unhandled rejection) must NOT invoke OnConsole.
	s.appendBackground(LogEntry{Level: "error", Message: "timer error: " + key})

	if len(observed) != 2 {
		t.Fatalf("observed %d events, want 2: %+v", len(observed), observed)
	}
	wantFirst := strings.Repeat("a", 80) + "-***-tail"
	if observed[0].Entry.Message != wantFirst || !observed[0].Buffered || observed[0].Background || observed[0].TurnSeq != 1 || observed[0].Actor != "user" {
		t.Fatalf("observed[0] = %+v, want full redacted buffered event", observed[0])
	}
	if observed[1].Entry.Message != "second-***" || observed[1].Entry.Level != "warn" || observed[1].Buffered {
		t.Fatalf("observed[1] = %+v, want redacted unbuffered event", observed[1])
	}

	turnSnap := turnBuf.drain()
	if !turnSnap.truncated || turnSnap.dropped != 1 || len(turnSnap.entries) != 1 || len(turnSnap.entries[0].Message) > capBytes-5 {
		t.Fatalf("turnSnap = %+v", turnSnap)
	}
	if strings.Contains(turnSnap.entries[0].Message, key) {
		t.Fatalf("secret leaked in turnSnap: %q", turnSnap.entries[0].Message)
	}
	bgSnap := s.bgLogs.drain()
	if len(bgSnap.entries) != 1 || bgSnap.entries[0].Message != "timer error: ***" {
		t.Fatalf("bgSnap = %+v", bgSnap)
	}
}

func TestLogObserverSuppressesUnscopedAndInternalWhilePreservingBackgroundLogs(t *testing.T) {
	var observed []ConsoleEvent
	s := &Session{
		id:          "sess-unscoped",
		maxLogBytes: 256,
		bgLogs:      newBoundedLogBuffer(256),
		turnLogMap:  map[int64]*turnLogSink{},
		onConsole: func(ev ConsoleEvent) {
			observed = append(observed, ev)
		},
	}

	// Unscoped (scope == 0) async continuation: MUST NOT emit OnConsole, MUST preserve bgLogs.
	s.appendLog(LogEntry{Level: "log", Message: "unscoped-msg"}, 0, true, true, true)
	// Internal scope (> MaxSafeInteger): MUST NOT emit OnConsole, MUST preserve bgLogs.
	s.appendLog(LogEntry{Level: "warn", Message: "internal-bg"}, (1<<53)+1, true, true, true)
	// Scoped background log (from public turn 1): MUST emit OnConsole with Background=true AND buffer in bgLogs.
	s.appendLog(LogEntry{Level: "info", Message: "public-bg"}, 1, true, true, true)

	if len(observed) != 1 || observed[0].Entry.Message != "public-bg" || !observed[0].Background {
		t.Fatalf("observed = %+v, want only [public-bg]", observed)
	}
	bgSnap := s.bgLogs.drain()
	if len(bgSnap.entries) != 3 ||
		bgSnap.entries[0].Message != "unscoped-msg" ||
		bgSnap.entries[1].Message != "internal-bg" ||
		bgSnap.entries[2].Message != "public-bg" {
		t.Fatalf("bgSnap = %+v, want all 3 messages preserved in BackgroundLogs", bgSnap)
	}
}
