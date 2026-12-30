//go:build debug

package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/debuglog"
	"github.com/klarkxy/doro/mode"
)

func TestRecordExecution_Debug(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "exec.jsonl")
	var errOut bytes.Buffer
	rec := debuglog.Open(logPath, debuglog.Meta{Mode: "test"}, &errOut)
	if rec == nil {
		t.Fatal("debuglog.Open returned nil in debug build")
	}

	start := time.Now().Add(-15 * time.Millisecond)

	// 1. Successful execution with rich fields.
	RecordExecution(rec, start, ExecRequest{
		CallID: "call-1",
		Code:   "const x = 1; x",
		Inputs: map[string]any{"k": "v"},
	}, ExecResult{
		SessionID:               "sess-1",
		SessionRebuilt:          true,
		SessionClosed:           false,
		Status:                  StatusCompleted,
		HasResult:               true,
		Value:                   1,
		Preview:                 true,
		Truncated:               true,
		Logs:                    []mode.LogEntry{{Level: "info", Message: "a"}, {Level: "info", Message: "b"}},
		LogsTruncated:           true,
		LogsDropped:             4,
		BackgroundLogs:          []mode.LogEntry{{Level: "warn", Message: "bg"}},
		BackgroundLogsTruncated: true,
		BackgroundLogsDropped:   2,
		Notice:                  "session rebuilt",
	}, nil)

	// 2. Interrupted execution with structured ToolError.
	RecordExecution(rec, start, ExecRequest{
		CallID: "call-2",
		Code:   "while(true){}",
	}, ExecResult{
		SessionID:     "sess-2",
		SessionClosed: true,
		Status:        string(mode.StatusCanceled),
		Error: &ToolError{
			Status:   string(mode.StatusCanceled),
			Message:  "interrupted",
			Filename: "turn.js",
			Line:     1,
			Column:   12,
		},
		Notice: "interrupted notice",
	}, errors.New("canceled"))

	// 3. Execution with execErr fallback when out.Error is nil.
	RecordExecution(rec, start, ExecRequest{
		CallID: "call-3",
		Code:   "boom()",
	}, ExecResult{
		SessionID: "sess-3",
		Status:    string(mode.StatusRuntimeError),
	}, errors.New("fallback err"))

	if err := rec.Close(); err != nil {
		t.Fatalf("rec.Close: %v", err)
	}
	if errOut.Len() != 0 {
		t.Fatalf("unexpected recorder stderr: %s", errOut.String())
	}

	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d JSONL lines, want 3:\n%s", len(lines), string(raw))
	}

	var recs [3]debuglog.Record
	for i, line := range lines {
		if err := json.Unmarshal([]byte(line), &recs[i]); err != nil {
			t.Fatalf("unmarshal line %d: %v", i, err)
		}
	}

	r0 := recs[0]
	if r0.SessionID != "sess-1" || !r0.SessionRebuilt || r0.SessionClosed || r0.CallID != "call-1" ||
		r0.Interrupted || r0.Code != "const x = 1; x" || len(r0.InputKeys) != 1 || r0.InputKeys[0] != "k" ||
		r0.Status != StatusCompleted || r0.IsError || !r0.HasResult || !r0.Preview || !r0.Truncated ||
		r0.LogsCount != 2 || !r0.LogsTruncated || r0.LogsDropped != 4 ||
		r0.BackgroundLogsCount != 1 || !r0.BackgroundLogsTruncated || r0.BackgroundLogsDropped != 2 ||
		r0.Notice != "session rebuilt" {
		t.Fatalf("unexpected record 0: %+v", r0)
	}

	r1 := recs[1]
	if r1.SessionID != "sess-2" || !r1.SessionClosed || r1.CallID != "call-2" ||
		!r1.Interrupted || !r1.IsError || r1.Status != string(mode.StatusCanceled) ||
		r1.ErrorStatus != string(mode.StatusCanceled) || r1.ErrorMessage != "interrupted" ||
		r1.ErrorFilename != "turn.js" || r1.ErrorLine != 1 || r1.ErrorColumn != 12 ||
		r1.Notice != "interrupted notice" {
		t.Fatalf("unexpected record 1: %+v", r1)
	}

	r2 := recs[2]
	if r2.SessionID != "sess-3" || r2.CallID != "call-3" || r2.Interrupted || !r2.IsError ||
		r2.ErrorStatus != "" || r2.ErrorMessage != "fallback err" {
		t.Fatalf("unexpected record 2: %+v", r2)
	}
}
