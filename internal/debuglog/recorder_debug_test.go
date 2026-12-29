//go:build debug

package debuglog

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func TestDebugBuildUnsetEnvIsDisabled(t *testing.T) {
	if !Enabled {
		t.Fatal("Enabled must be true in debug builds")
	}
	if BuildTag != "debug" {
		t.Fatalf("BuildTag = %q, want %q", BuildTag, "debug")
	}
	if rec := OpenFromEnv(func(string) string { return "" }, Meta{Mode: "mcp"}, nil); rec != nil {
		t.Fatal("expected nil recorder when DORO_DEBUG_LOG is unset")
	}
}

func TestDebugRecorderFileModeAndTruncation(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "nested", "usage.jsonl")
	var errOut bytes.Buffer
	rec := Open(logFile, Meta{
		Mode:     "mcp",
		Version:  "v0.1.0-dev",
		WorkDir:  `H:\Code\doro`,
		HostCaps: []string{"fs", "exec", "env"},
	}, &errOut)
	if rec == nil {
		t.Fatal("expected non-nil recorder")
	}
	defer func() { _ = rec.Close() }()

	longCode := strings.Repeat("中文代码", 20000)
	rec.Record(Execution{
		Session:        "work",
		SessionID:      "sess-1",
		SessionRebuilt: true,
		Code:           longCode,
		Inputs:         map[string]any{"b": 2, "a": strings.Repeat("x", 600)},
		Duration:       125 * time.Millisecond,
		Status:         "error",
		IsError:        true,
		ErrorStatus:    "runtime_error",
		ErrorMessage:   "boom",
		ErrorFilename:  "<eval>",
		ErrorLine:      3,
		ErrorColumn:    7,
		HasResult:      true,
		Result:         strings.Repeat("结果", 400),
		Preview:        true,
		Truncated:      true,
		LogsCount:      2,
		LogsDropped:    1,
		Notice:         "rebuilt",
	})
	if err := rec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if errOut.Len() != 0 {
		t.Fatalf("unexpected errOut: %q", errOut.String())
	}

	recs := readJSONL(t, logFile)
	if len(recs) != 1 {
		t.Fatalf("got %d records, want 1", len(recs))
	}
	got := recs[0]
	if got.Mode != "mcp" || got.Session != "work" || got.SessionID != "sess-1" || !got.SessionRebuilt {
		t.Fatalf("unexpected metadata: %+v", got)
	}
	if len(got.HostCaps) != 3 || got.HostCaps[0] != "fs" || got.HostCaps[1] != "exec" || got.HostCaps[2] != "env" {
		t.Fatalf("unexpected host_caps: %+v", got.HostCaps)
	}
	if !got.CodeTruncated || got.CodeBytes != len(longCode) || len(got.Code) > maxRecordedCodeBytes || !utf8.ValidString(got.Code) {
		t.Fatalf("unexpected code truncation: bytes=%d len=%d truncated=%v valid=%v", got.CodeBytes, len(got.Code), got.CodeTruncated, utf8.ValidString(got.Code))
	}
	if len(got.InputKeys) != 2 || got.InputKeys[0] != "a" || got.InputKeys[1] != "b" {
		t.Fatalf("expected sorted input keys [a b], got %+v", got.InputKeys)
	}
	if len(got.InputsPreview) > maxRecordedInputsBytes || !utf8.ValidString(got.InputsPreview) {
		t.Fatalf("invalid inputs preview: len=%d valid=%v", len(got.InputsPreview), utf8.ValidString(got.InputsPreview))
	}
	if len(got.ResultPreview) > maxRecordedResultBytes || !utf8.ValidString(got.ResultPreview) {
		t.Fatalf("invalid result preview: len=%d valid=%v", len(got.ResultPreview), utf8.ValidString(got.ResultPreview))
	}
	if got.DurationMS != 125 || got.ErrorMessage != "boom" || got.ErrorLine != 3 || got.ErrorColumn != 7 {
		t.Fatalf("unexpected error/timing fields: %+v", got)
	}
}

func TestDebugRecorderDirModeDailyRotationAndConcurrency(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	rec := Open(dir, Meta{Mode: "repl"}, nil)
	if rec == nil {
		t.Fatal("expected non-nil recorder")
	}
	defer func() { _ = rec.Close() }()

	day1 := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)

	rec.now = func() time.Time { return day1 }
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec.Record(Execution{Code: "1 + 1", Status: "completed", HasResult: true, Result: 2})
		}()
	}
	wg.Wait()

	rec.now = func() time.Time { return day2 }
	rec.Record(Execution{Code: "2 + 2", Status: "completed", HasResult: true, Result: 4})
	if err := rec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	day1Recs := readJSONL(t, filepath.Join(dir, "doro-2026-12-23.jsonl"))
	if len(day1Recs) != 16 {
		t.Fatalf("day1 count = %d, want 16", len(day1Recs))
	}
	day2Recs := readJSONL(t, filepath.Join(dir, "doro-2026-12-24.jsonl"))
	if len(day2Recs) != 1 || day2Recs[0].Code != "2 + 2" {
		t.Fatalf("unexpected day2 records: %+v", day2Recs)
	}
}

func TestDebugRecorderDegradesQuietlyOnIOError(t *testing.T) {
	// Point a file-mode target inside a path where parent is an existing regular file.
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	var errOut bytes.Buffer
	rec := Open(filepath.Join(blocker, "usage.jsonl"), Meta{Mode: "mcp"}, &errOut)
	if rec == nil {
		t.Fatal("expected recorder")
	}
	defer func() { _ = rec.Close() }()

	rec.Record(Execution{Code: "1", Status: "completed"})
	rec.Record(Execution{Code: "2", Status: "completed"})

	lines := strings.Split(strings.TrimSpace(errOut.String()), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], "doro debuglog:") {
		t.Fatalf("expected exactly one warning on stderr, got: %q", errOut.String())
	}
}

func readJSONL(t *testing.T, path string) []Record {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %q: %v", path, err)
	}
	defer f.Close()

	var out []Record
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		var rec Record
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
			t.Fatalf("unmarshal jsonl line: %v", err)
		}
		out = append(out, rec)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan %q: %v", path, err)
	}
	return out
}
