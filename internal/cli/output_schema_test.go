package cli

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/llm"
)

func TestCLI_OutputSchemaStartupValidationAndHelp(t *testing.T) {
	// --help documents --output-schema.
	appHelp, outHelp, _ := newTestApp("", emptyEnv)
	if code := appHelp.Run([]string{"--help"}); code != ExitOK {
		t.Fatalf("--help exit = %d, want 0", code)
	}
	if !strings.Contains(outHelp.String(), "--output-schema") {
		t.Fatalf("--help missing --output-schema: %s", outHelp.String())
	}

	dir := t.TempDir()
	badRefPath := filepath.Join(dir, "extref.json")
	if err := os.WriteFile(badRefPath, []byte(`{"$ref":"https://example.com/a.json"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	badFormatPath := filepath.Join(dir, "format.json")
	if err := os.WriteFile(badFormatPath, []byte(`{"type":"object","properties":{"e":{"type":"string","format":"email"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	badDialectPath := filepath.Join(dir, "draft04.json")
	if err := os.WriteFile(badDialectPath, []byte(`{"$schema":"http://json-schema.org/draft-04/schema#","type":"object"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	validPath := filepath.Join(dir, "valid.json")
	if err := os.WriteFile(validPath, []byte(`{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"],"additionalProperties":false}`), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		args []string
	}{
		{"empty path", []string{"-p", "hi", "--json", "--output-schema", "   ", "--trust-mode"}},
		{"missing file", []string{"-p", "hi", "--json", "--output-schema", filepath.Join(dir, "nope.json"), "--trust-mode"}},
		{"external ref", []string{"-p", "hi", "--json", "--output-schema", badRefPath, "--trust-mode"}},
		{"unsupported format keyword", []string{"-p", "hi", "--json", "--output-schema", badFormatPath, "--trust-mode"}},
		{"unsupported draft-04 dialect", []string{"-p", "hi", "--json", "--output-schema", badDialectPath, "--trust-mode"}},
		{"requires -p", []string{"--output-schema", validPath, "--trust-mode"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mockClient := llm.NewMockClient()
			app, outBuf, _ := newTestApp("", emptyEnv)
			app.LLMClient = mockClient
			code := app.Run(tc.args)
			if code != ExitSyntaxError {
				t.Fatalf("exit = %d, want %d", code, ExitSyntaxError)
			}
			if len(mockClient.Requests()) != 0 {
				t.Fatalf("startup schema failure must not issue any model call")
			}
			if strings.Contains(strings.Join(tc.args, " "), "--json") {
				var ev agent.Event
				if err := json.Unmarshal([]byte(strings.TrimSpace(outBuf.String())), &ev); err != nil {
					t.Fatalf("expected config_error JSON event, got %q: %v", outBuf.String(), err)
				}
				if ev.Type != agent.EventTurnEnd || ev.TurnEnd == nil || ev.TurnEnd.Outcome != agent.OutcomeConfigError {
					t.Fatalf("unexpected error event: %+v", ev)
				}
			}
		})
	}
}

func TestCLI_OutputSchemaEndToEndRepairAndAtomicFileGating(t *testing.T) {
	dir := t.TempDir()
	schemaPath := filepath.Join(dir, "calc.schema.json")
	schemaJSON := `{"type":"object","properties":{"value":{"type":"integer"}},"required":["value"],"additionalProperties":false}`
	if err := os.WriteFile(schemaPath, []byte(schemaJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("run_code then invalid draft repaired without tools writes -o atomically", func(t *testing.T) {
		outFile := filepath.Join(dir, "repaired.json")
		handler := llm.NewMockHandler(
			// Step 1: call run_code (must NOT be blocked by native text.format).
			llm.MockStep{
				Chunks: []llm.MockChunk{
					{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","status":"in_progress","call_id":"call_1","name":"run_code","arguments":""}}`},
					{Event: "response.function_call_arguments.done", Data: `{"type":"response.function_call_arguments.done","item_id":"fc_1","output_index":0,"arguments":"{\"code\":\"21*2\"}"}`},
					{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_1","type":"function_call","status":"completed","call_id":"call_1","name":"run_code","arguments":"{\"code\":\"21*2\"}"}}`},
					{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"r1","model":"gpt-5","status":"completed"}}`},
				},
			},
			// Step 2: prose-wrapped invalid output -> triggers output_validation_failed + repair.
			llm.MockStep{
				Chunks: []llm.MockChunk{
					{Event: "response.output_text.delta", Data: `{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"Answer: {\"value\":42}"}`},
					{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"r2","model":"gpt-5","status":"completed"}}`},
				},
			},
			// Step 3: tool-disabled repair returns strict valid JSON.
			llm.MockStep{
				Chunks: []llm.MockChunk{
					{Event: "response.output_text.delta", Data: `{"type":"response.output_text.delta","item_id":"msg_2","output_index":0,"content_index":0,"delta":"{\"value\":42}"}`},
					{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"r3","model":"gpt-5","status":"completed"}}`},
				},
			},
		)
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)

		env := map[string]string{"DORO_API_KEY": "sk-cli-schema-1"}
		app, outBuf, errBuf := newTestApp("", func(k string) string { return env[k] })
		code := app.Run([]string{
			"-p", "compute 21*2",
			"--protocol", "openai-responses",
			"--base-url", srv.URL,
			"--model", "gpt-5",
			"--output-schema", schemaPath,
			"-o", outFile,
			"--json",
			"--trust-mode",
		})
		if code != ExitOK {
			t.Fatalf("exit = %d, want 0 (stderr=%q)", code, errBuf.String())
		}
		gotFile, err := os.ReadFile(outFile)
		if err != nil {
			t.Fatalf("read -o file: %v", err)
		}
		if string(gotFile) != `{"value":42}` {
			t.Fatalf("-o file = %q, want %q", string(gotFile), `{"value":42}`)
		}

		// Verify wire requests: step 1 had text.format + tools; step 3 (repair) had text.format and NO tools.
		recs := handler.Recorded()
		if len(recs) != 3 {
			t.Fatalf("recorded %d HTTP requests, want 3", len(recs))
		}
		var req1, req3 map[string]any
		_ = json.Unmarshal(recs[0].Body, &req1)
		_ = json.Unmarshal(recs[2].Body, &req3)
		if _, hasTools1 := req1["tools"]; !hasTools1 {
			t.Fatalf("step 1 missing tools")
		}
		if _, hasText1 := req1["text"]; !hasText1 {
			t.Fatalf("step 1 missing native text.format")
		}
		if _, hasTools3 := req3["tools"]; hasTools3 {
			t.Fatalf("repair step 3 must disable tools, got %v", req3["tools"])
		}

		// Verify NDJSON events include output_validation_failed and single completed turn_end.
		var sawValFailed bool
		var turnEnds int
		for _, line := range strings.Split(strings.TrimSpace(outBuf.String()), "\n") {
			var ev agent.Event
			if err := json.Unmarshal([]byte(line), &ev); err != nil {
				t.Fatalf("invalid NDJSON %q: %v", line, err)
			}
			if ev.Type == agent.EventOutputValidationFailed && ev.OutputValidationFailed != nil && ev.OutputValidationFailed.WillRepair {
				sawValFailed = true
			}
			if ev.Type == agent.EventTurnEnd {
				turnEnds++
				if ev.TurnEnd == nil || ev.TurnEnd.Outcome != agent.OutcomeCompleted {
					t.Fatalf("unexpected turn_end: %+v", ev.TurnEnd)
				}
			}
		}
		if !sawValFailed || turnEnds != 1 {
			t.Fatalf("sawValFailed=%v turnEnds=%d, want true/1", sawValFailed, turnEnds)
		}
	})

	t.Run("failed repair preserves pre-existing -o file and exits non-zero with output_invalid", func(t *testing.T) {
		outFile := filepath.Join(dir, "existing.json")
		const sentinel = `{"value":999}`
		if err := os.WriteFile(outFile, []byte(sentinel), 0o644); err != nil {
			t.Fatal(err)
		}

		handler := llm.NewMockHandler(
			llm.MockStep{
				Chunks: []llm.MockChunk{
					{Event: "response.output_text.delta", Data: `{"type":"response.output_text.delta","item_id":"m1","output_index":0,"content_index":0,"delta":"not json 1"}`},
					{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"r1","model":"gpt-5","status":"completed"}}`},
				},
			},
			llm.MockStep{
				Chunks: []llm.MockChunk{
					{Event: "response.output_text.delta", Data: `{"type":"response.output_text.delta","item_id":"m2","output_index":0,"content_index":0,"delta":"not json 2"}`},
					{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"r2","model":"gpt-5","status":"completed"}}`},
				},
			},
		)
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)

		env := map[string]string{"DORO_API_KEY": "sk-cli-schema-2"}
		app, outBuf, _ := newTestApp("", func(k string) string { return env[k] })
		code := app.Run([]string{
			"-p", "fail",
			"--protocol", "openai-responses",
			"--base-url", srv.URL,
			"--model", "gpt-5",
			"--output-schema", schemaPath,
			"-o", outFile,
			"--json",
			"--trust-mode",
		})
		if code != ExitRuntimeError {
			t.Fatalf("exit = %d, want %d", code, ExitRuntimeError)
		}

		// Pre-existing -o target MUST remain untouched!
		got, err := os.ReadFile(outFile)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != sentinel {
			t.Fatalf("existing -o file was overwritten: got %q, want %q", string(got), sentinel)
		}

		var valFailedCount int
		var lastTurnEnd *agent.TurnEndEvent
		for _, line := range strings.Split(strings.TrimSpace(outBuf.String()), "\n") {
			var ev agent.Event
			if err := json.Unmarshal([]byte(line), &ev); err != nil {
				t.Fatalf("invalid NDJSON %q: %v", line, err)
			}
			if ev.Type == agent.EventOutputValidationFailed {
				valFailedCount++
			}
			if ev.Type == agent.EventTurnEnd && ev.TurnEnd != nil {
				cp := *ev.TurnEnd
				lastTurnEnd = &cp
			}
		}
		if valFailedCount != 2 || lastTurnEnd == nil || lastTurnEnd.Outcome != agent.OutcomeOutputInvalid || lastTurnEnd.ErrorCategory != agent.OutcomeOutputInvalid {
			t.Fatalf("unexpected failure events: valFailedCount=%d turnEnd=%+v", valFailedCount, lastTurnEnd)
		}
	})

	t.Run("step budget exhausted skips repair and does not create -o file", func(t *testing.T) {
		outFile := filepath.Join(dir, "never-created.json")
		handler := llm.NewMockHandler(
			llm.MockStep{
				Chunks: []llm.MockChunk{
					{Event: "response.output_text.delta", Data: `{"type":"response.output_text.delta","item_id":"m1","output_index":0,"content_index":0,"delta":"bad"}`},
					{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"r1","model":"gpt-5","status":"completed"}}`},
				},
			},
		)
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)

		env := map[string]string{"DORO_API_KEY": "sk-cli-schema-3"}
		app, _, _ := newTestApp("", func(k string) string { return env[k] })
		code := app.Run([]string{
			"-p", "budget",
			"--protocol", "openai-responses",
			"--base-url", srv.URL,
			"--model", "gpt-5",
			"--max-steps", "1",
			"--output-schema", schemaPath,
			"-o", outFile,
			"--trust-mode",
		})
		if code != ExitRuntimeError {
			t.Fatalf("exit = %d, want %d", code, ExitRuntimeError)
		}
		if _, err := os.Stat(outFile); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("-o file must not be created on output_invalid")
		}
		if len(handler.Recorded()) != 1 {
			t.Fatalf("expected exactly 1 model request under --max-steps 1, got %d", len(handler.Recorded()))
		}
	})
}
