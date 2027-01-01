package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/debuglog"
	"github.com/klarkxy/doro/internal/llm"
)

func TestCLIDebugLogAcrossModesAndVersionTag(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "cli-usage.jsonl")
	env := func(key string) string {
		if key == debuglog.EnvDebugLog {
			return logPath
		}
		return ""
	}

	// 1. Version tag reflects debug vs release build.
	{
		var stdout, stderr bytes.Buffer
		app := NewApp("v0.1.0-test", strings.NewReader(""), &stdout, &stderr)
		if code := app.Run([]string{"version"}); code != 0 {
			t.Fatalf("version exit = %d, stderr = %q", code, stderr.String())
		}
		hasDebugTag := strings.Contains(stdout.String(), ", debug)")
		if debuglog.Enabled && !hasDebugTag {
			t.Fatalf("debug build version missing debug tag: %q", stdout.String())
		}
		if !debuglog.Enabled && hasDebugTag {
			t.Fatalf("release build version must not contain debug tag: %q", stdout.String())
		}
	}

	// 2. doro run
	{
		script := filepath.Join(t.TempDir(), "calc.js")
		if err := os.WriteFile(script, []byte("inputs.n * 2"), 0o600); err != nil {
			t.Fatalf("write script: %v", err)
		}
		var stdout, stderr bytes.Buffer
		app := NewApp("v0.1.0-test", strings.NewReader(""), &stdout, &stderr)
		app.Getenv = env
		if code := app.Run([]string{"run", "--inputs", `{"n":21}`, script}); code != ExitOK {
			t.Fatalf("run exit = %d, stderr = %q", code, stderr.String())
		}
	}

	// 3. doro repl
	{
		var stdout, stderr bytes.Buffer
		app := NewApp("v0.1.0-test", strings.NewReader("let x = 10\nx + 5\n"), &stdout, &stderr)
		app.Getenv = env
		if code := app.Run([]string{"repl"}); code != ExitOK {
			t.Fatalf("repl exit = %d, stderr = %q", code, stderr.String())
		}
	}

	// 4. doro -p (Agent mode with mock LLM)
	{
		mockClient := llm.NewMockClient(
			func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				tc := llm.ToolCall{
					ID:        "call-debug-1",
					Name:      "run_code",
					Arguments: json.RawMessage(`{"code":"6 * 7"}`),
				}
				_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
				return llm.Response{
					Model:      "mock-model",
					ToolCalls:  []llm.ToolCall{tc},
					StopReason: llm.StopReasonToolUse,
				}, nil
			},
			func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "42"})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
				return llm.Response{
					Model:      "mock-model",
					Content:    "42",
					StopReason: llm.StopReasonEndTurn,
				}, nil
			},
		)
		var stdout, stderr bytes.Buffer
		app := NewApp("v0.1.0-test", strings.NewReader(""), &stdout, &stderr)
		app.Getenv = env
		app.LLMClient = mockClient
		if code := app.Run([]string{"-p", "compute 6*7", "--trust-mode"}); code != ExitOK {
			t.Fatalf("prompt exit = %d, stderr = %q", code, stderr.String())
		}
	}

	if !debuglog.Enabled {
		if _, err := os.Stat(logPath); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("release build must not create %q (err=%v)", logPath, err)
		}
		return
	}

	f, err := os.Open(logPath)
	if err != nil {
		t.Fatalf("open cli debug log: %v", err)
	}
	defer f.Close()

	var recs []debuglog.Record
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var r debuglog.Record
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatalf("unmarshal record: %v", err)
		}
		recs = append(recs, r)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan: %v", err)
	}

	// Expected: 1 run + 2 repl + 1 prompt = 4 records
	if len(recs) != 4 {
		t.Fatalf("got %d records, want 4: %+v", len(recs), recs)
	}
	if recs[0].Mode != "run" || recs[0].ResultPreview != "42" {
		t.Fatalf("unexpected run record: %+v", recs[0])
	}
	if recs[1].Mode != "repl" || recs[2].Mode != "repl" || recs[2].ResultPreview != "15" {
		t.Fatalf("unexpected repl records: %+v, %+v", recs[1], recs[2])
	}
	if recs[3].Mode != "prompt" || recs[3].CallID != "call-debug-1" || recs[3].ResultPreview != "42" {
		t.Fatalf("unexpected agent record: %+v", recs[3])
	}
}
