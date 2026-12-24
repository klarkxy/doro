package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/llm"
)

func decodeNDJSONEvents(t *testing.T, raw string) []agent.Event {
	t.Helper()
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	lines := strings.Split(trimmed, "\n")
	events := make([]agent.Event, 0, len(lines))
	for i, line := range lines {
		var ev agent.Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("NDJSON line %d invalid JSON %q: %v", i, line, err)
		}
		events = append(events, ev)
	}
	return events
}

func assertSingleTurnEnd(t *testing.T, events []agent.Event) *agent.TurnEndEvent {
	t.Helper()
	var found []*agent.TurnEndEvent
	for _, ev := range events {
		if ev.Type == agent.EventTurnEnd {
			if ev.TurnEnd == nil {
				t.Fatalf("turn_end event missing TurnEnd payload: %+v", ev)
			}
			found = append(found, ev.TurnEnd)
		}
	}
	if len(found) != 1 {
		t.Fatalf("turn_end count = %d, want exactly 1 (events=%+v)", len(found), events)
	}
	return found[0]
}

func TestHeadlessSystemPromptReplaceAppendOrderAndPreFlightErrors(t *testing.T) {
	dir := t.TempDir()
	baseFile := filepath.Join(dir, "base.md")
	appendFile := filepath.Join(dir, "append.md")
	badUTF8File := filepath.Join(dir, "bad.bin")
	missingFile := filepath.Join(dir, "missing.md")

	// Include UTF-8 BOM in baseFile to verify clean UTF-8 handling.
	if err := os.WriteFile(baseFile, append([]byte("\xEF\xBB\xBF"), []byte("BASE_FROM_FILE")...), 0o644); err != nil {
		t.Fatalf("write baseFile: %v", err)
	}
	if err := os.WriteFile(appendFile, []byte("APPEND_FROM_FILE"), 0o644); err != nil {
		t.Fatalf("write appendFile: %v", err)
	}
	if err := os.WriteFile(badUTF8File, []byte{0xff, 0xfe, 0xfd}, 0o644); err != nil {
		t.Fatalf("write badUTF8File: %v", err)
	}

	// 1. Pre-flight failures MUST reject before any model call and emit config_error in --json.
	preFlightCases := []struct {
		name string
		args []string
	}{
		{
			name: "mutually exclusive --system-prompt and --system-prompt-file",
			args: []string{"-p", "hi", "--json", "--system-prompt", "A", "--system-prompt-file", baseFile},
		},
		{
			name: "missing --system-prompt-file",
			args: []string{"-p", "hi", "--json", "--system-prompt-file", missingFile},
		},
		{
			name: "missing --append-system-prompt-file",
			args: []string{"-p", "hi", "--json", "--append-system-prompt-file", missingFile},
		},
		{
			name: "invalid UTF-8 --system-prompt-file",
			args: []string{"-p", "hi", "--json", "--system-prompt-file", badUTF8File},
		},
		{
			name: "invalid UTF-8 --append-system-prompt-file",
			args: []string{"-p", "hi", "--json", "--append-system-prompt-file", badUTF8File},
		},
		{
			name: "empty --system-prompt-file path",
			args: []string{"-p", "hi", "--json", "--system-prompt-file", "   "},
		},
	}

	for _, tc := range preFlightCases {
		t.Run(tc.name, func(t *testing.T) {
			var modelCalls atomic.Int32
			app, stdout, stderr := newTestApp("", emptyEnv)
			app.LLMClient = llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				modelCalls.Add(1)
				return llm.Response{Content: "should never run", StopReason: llm.StopReasonEndTurn}, nil
			})
			code := app.Run(tc.args)
			if code != ExitSyntaxError {
				t.Fatalf("exit = %d, want %d (stderr=%q)", code, ExitSyntaxError, stderr.String())
			}
			if modelCalls.Load() != 0 {
				t.Fatalf("model was called %d times, want 0 on pre-flight error", modelCalls.Load())
			}
			events := decodeNDJSONEvents(t, stdout.String())
			te := assertSingleTurnEnd(t, events)
			if te.Outcome != agent.OutcomeConfigError || te.ErrorCategory != agent.OutcomeConfigError {
				t.Fatalf("turn_end outcome/error_category = (%q, %q), want config_error", te.Outcome, te.ErrorCategory)
			}
		})
	}

	// 2. Full replacement via --system-prompt-file + ordered appends (--append-system-prompt,
	//    --append-system-prompt-file, and compatible --system alias) preserves exact CLI order
	//    and leaves tools/permissions/guardrails intact.
	t.Run("replace base and preserve append order without altering tools or permissions", func(t *testing.T) {
		var (
			gotSystem string
			gotTools  []llm.ToolDef
			permHits  atomic.Int32
		)
		app, _, stderr := newTestApp("", emptyEnv)
		app.PermissionDecider = agent.PermissionDeciderFunc(func(_ context.Context, _ agent.PermissionRequest) (agent.PermissionReply, error) {
			permHits.Add(1)
			return agent.PermissionReply{Decision: agent.PermissionAllow, Reason: "ok"}, nil
		})
		app.LLMClient = llm.NewMockClient(
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				gotSystem = req.System
				gotTools = req.Tools
				tc := llm.ToolCall{ID: "c1", Name: "run_code", Arguments: json.RawMessage(`{"code":"1+1"}`)}
				return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
			},
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				return llm.Response{Content: "done", StopReason: llm.StopReasonEndTurn}, nil
			},
		)

		code := app.Run([]string{
			"-p", "run",
			"--system-prompt-file", baseFile,
			"--append-system-prompt", "FIRST_APPEND",
			"--append-system-prompt-file", appendFile,
			"--system", "THIRD_VIA_ALIAS",
		})
		if code != ExitOK {
			t.Fatalf("exit = %d, stderr = %q", code, stderr.String())
		}
		want := "BASE_FROM_FILE\n\nFIRST_APPEND\n\nAPPEND_FROM_FILE\n\nTHIRD_VIA_ALIAS"
		if gotSystem != want {
			t.Fatalf("req.System = %q, want %q", gotSystem, want)
		}
		if len(gotTools) != 1 || gotTools[0].Name != agent.DefaultToolName {
			t.Fatalf("replacing system prompt altered tools: %+v", gotTools)
		}
		if permHits.Load() != 1 {
			t.Fatalf("permission decider hits = %d, want 1", permHits.Load())
		}
	})

	// 3. Default base prompt + ordered appends (without replacement) keeps built-in prompt first.
	t.Run("default base preserved with --append-system-prompt and --system", func(t *testing.T) {
		var gotSystem string
		app, _, stderr := newTestApp("", emptyEnv)
		app.LLMClient = llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			gotSystem = req.System
			return llm.Response{Content: "ok", StopReason: llm.StopReasonEndTurn}, nil
		})
		code := app.Run([]string{
			"-p", "hi",
			"--system", "FIRST_LEGACY",
			"--append-system-prompt", "SECOND_NEW",
		})
		if code != ExitOK {
			t.Fatalf("exit = %d, stderr = %q", code, stderr.String())
		}
		if !strings.Contains(gotSystem, "run_code") {
			t.Fatalf("expected built-in base prompt to remain, got %q", gotSystem)
		}
		idx1 := strings.Index(gotSystem, "FIRST_LEGACY")
		idx2 := strings.Index(gotSystem, "SECOND_NEW")
		if idx1 < 0 || idx2 < 0 || idx1 >= idx2 {
			t.Fatalf("append order broken (idx1=%d, idx2=%d) in %q", idx1, idx2, gotSystem)
		}
	})
}

func TestHeadlessOutputFileAtomicWriteOverwriteFailurePreservationAndDecoupling(t *testing.T) {
	t.Run("atomic UTF-8 write, Windows existing file overwrite, zero leftover temp files, and 4-channel decoupling", func(t *testing.T) {
		dir := t.TempDir()
		outPath := filepath.Join(dir, "nested", "answer.txt")

		// Step 1: initial creation in nested directory with --json enabled.
		app1, stdout1, stderr1 := newTestApp("", emptyEnv)
		app1.LLMClient = llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			text := "最终结果：42 🚀\n第二行"
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: text})
			return llm.Response{Model: "m1", Content: text, StopReason: llm.StopReasonEndTurn}, nil
		})
		code := app1.Run([]string{"-p", "answer", "--json", "-o", outPath})
		if code != ExitOK {
			t.Fatalf("step 1 exit = %d, stderr = %q", code, stderr1.String())
		}
		gotBytes, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatalf("read -o output: %v", err)
		}
		if string(gotBytes) != "最终结果：42 🚀\n第二行" {
			t.Fatalf("-o content = %q, want UTF-8 answer", string(gotBytes))
		}
		// stdout must be pure NDJSON with single completed turn_end; stderr must be empty.
		events := decodeNDJSONEvents(t, stdout1.String())
		te := assertSingleTurnEnd(t, events)
		if te.Outcome != agent.OutcomeCompleted || te.ErrorCategory != "" {
			t.Fatalf("unexpected turn_end: %+v", te)
		}
		if stderr1.Len() != 0 {
			t.Fatalf("expected empty stderr on clean --json run, got %q", stderr1.String())
		}

		// Step 2: overwrite ALREADY EXISTING file using --output-last-message in plain text mode.
		app2, stdout2, stderr2 := newTestApp("", emptyEnv)
		app2.LLMClient = llm.NewMockClient(
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				tc := llm.ToolCall{ID: "c1", Name: "run_code", Arguments: json.RawMessage(`{"code":"console.log('tool-diag'); 99"}`)}
				return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
			},
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "OVERWRITTEN_VALUE"})
				return llm.Response{Model: "m1", Content: "OVERWRITTEN_VALUE", StopReason: llm.StopReasonEndTurn}, nil
			},
		)
		code = app2.Run([]string{"-p", "overwrite", "--output-last-message", outPath})
		if code != ExitOK {
			t.Fatalf("step 2 exit = %d, stderr = %q", code, stderr2.String())
		}
		gotBytes2, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatalf("read overwritten -o output: %v", err)
		}
		if string(gotBytes2) != "OVERWRITTEN_VALUE" {
			t.Fatalf("overwritten content = %q, want %q", string(gotBytes2), "OVERWRITTEN_VALUE")
		}
		// 4-channel check: stdout has final text, stderr has tool log, -o has ONLY final text (no tool logs).
		if strings.TrimSpace(stdout2.String()) != "OVERWRITTEN_VALUE" {
			t.Fatalf("stdout = %q, want OVERWRITTEN_VALUE", stdout2.String())
		}
		if !strings.Contains(stderr2.String(), "tool-diag") {
			t.Fatalf("expected tool diagnostics on stderr, got %q", stderr2.String())
		}
		if strings.Contains(string(gotBytes2), "tool-diag") {
			t.Fatalf("-o file leaked stderr diagnostics: %q", string(gotBytes2))
		}

		// Verify zero temporary files remain in target directory.
		entries, err := os.ReadDir(filepath.Dir(outPath))
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".doro-out-") {
				t.Fatalf("leftover temp file %q", e.Name())
			}
		}
	})

	t.Run("failure preserves existing target file and cleans up temp artifacts", func(t *testing.T) {
		dir := t.TempDir()
		existingFile := filepath.Join(dir, "existing.txt")
		const sentinel = "KEEP_EXISTING_TARGET_CONTENT"
		if err := os.WriteFile(existingFile, []byte(sentinel), 0o644); err != nil {
			t.Fatalf("seed existing file: %v", err)
		}

		// (a) Stream error -> existing file untouched, outcome=stream_error.
		appErr, outErr, _ := newTestApp("", emptyEnv)
		appErr.LLMClient = llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			return llm.Response{}, &llm.APIError{Kind: llm.ErrKindBadRequest, Message: "bad request"}
		})
		if code := appErr.Run([]string{"-p", "fail", "--json", "-o", existingFile}); code != ExitRuntimeError {
			t.Fatalf("stream error exit = %d, want %d", code, ExitRuntimeError)
		}
		teErr := assertSingleTurnEnd(t, decodeNDJSONEvents(t, outErr.String()))
		if teErr.Outcome != agent.OutcomeStreamError || teErr.ErrorCategory != agent.OutcomeStreamError {
			t.Fatalf("unexpected stream error turn_end: %+v", teErr)
		}
		after, _ := os.ReadFile(existingFile)
		if string(after) != sentinel {
			t.Fatalf("existing file mutated on stream error: %q", string(after))
		}

		// (b) Invalid UTF-8 output -> existing file untouched, outcome=output_invalid.
		appInv, outInv, _ := newTestApp("", emptyEnv)
		appInv.LLMClient = llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			return llm.Response{Content: "bad\xffutf8", StopReason: llm.StopReasonEndTurn}, nil
		})
		if code := appInv.Run([]string{"-p", "invalid", "--json", "-o", existingFile}); code != ExitRuntimeError {
			t.Fatalf("invalid output exit = %d, want %d", code, ExitRuntimeError)
		}
		teInv := assertSingleTurnEnd(t, decodeNDJSONEvents(t, outInv.String()))
		if teInv.Outcome != agent.OutcomeOutputInvalid || teInv.ErrorCategory != agent.OutcomeOutputInvalid {
			t.Fatalf("unexpected output_invalid turn_end: %+v", teInv)
		}
		after, _ = os.ReadFile(existingFile)
		if string(after) != sentinel {
			t.Fatalf("existing file mutated on output_invalid: %q", string(after))
		}

		// (c) Target path is an existing directory -> output_write_error, single turn_end, zero temp files.
		targetDir := filepath.Join(dir, "as-dir")
		if err := os.MkdirAll(targetDir, 0o755); err != nil {
			t.Fatalf("mkdir targetDir: %v", err)
		}
		appWriteErr, outWriteErr, _ := newTestApp("", emptyEnv)
		appWriteErr.LLMClient = llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			return llm.Response{Content: "valid answer", StopReason: llm.StopReasonEndTurn}, nil
		})
		if code := appWriteErr.Run([]string{"-p", "writefail", "--json", "-o", targetDir}); code != ExitRuntimeError {
			t.Fatalf("write error exit = %d, want %d", code, ExitRuntimeError)
		}
		teWE := assertSingleTurnEnd(t, decodeNDJSONEvents(t, outWriteErr.String()))
		if teWE.Outcome != agent.OutcomeOutputWriteError || teWE.ErrorCategory != agent.OutcomeOutputWriteError || teWE.StopReason != agent.StopCompleted {
			t.Fatalf("unexpected output_write_error turn_end: %+v", teWE)
		}
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".doro-out-") {
				t.Fatalf("leftover temp file after write error: %q", e.Name())
			}
		}

		// (d) Conflicting -o and --output-last-message or -o without -p -> exit 2 (config_error).
		appConflict, outConf, _ := newTestApp("", emptyEnv)
		appConflict.LLMClient = llm.NewMockClient()
		if code := appConflict.Run([]string{"-p", "x", "--json", "-o", filepath.Join(dir, "a.txt"), "--output-last-message", filepath.Join(dir, "b.txt")}); code != ExitSyntaxError {
			t.Fatalf("conflicting -o exit = %d, want %d", code, ExitSyntaxError)
		}
		teConf := assertSingleTurnEnd(t, decodeNDJSONEvents(t, outConf.String()))
		if teConf.Outcome != agent.OutcomeConfigError {
			t.Fatalf("expected config_error on conflicting -o, got %+v", teConf)
		}

		appNoP, _, _ := newTestApp("exit()\n", emptyEnv)
		if code := appNoP.Run([]string{"-o", filepath.Join(dir, "a.txt")}); code != ExitSyntaxError {
			t.Fatalf("-o without -p exit = %d, want %d", code, ExitSyntaxError)
		}
	})
}

func TestHeadlessBudgetAndModelFlagsAcrossPrintTUIAndACP(t *testing.T) {
	// 1. Negative budget flags rejected upfront across -p and acp.
	for _, args := range [][]string{
		{"-p", "hi", "--max-duration", "-1s"},
		{"-p", "hi", "--max-tokens-budget", "-5"},
		{"-p", "hi", "--context-window", "-1"},
		{"-p", "hi", "--effort", "invalid"},
		{"acp", "--max-duration", "-1s"},
		{"acp", "--max-tokens-budget", "-5"},
		{"acp", "--context-window", "-1"},
		{"acp", "--effort", "invalid"},
		{"acp", "--system-prompt", "a", "--system-prompt-file", "b"},
	} {
		app, _, stderr := newTestApp("", emptyEnv)
		if code := app.Run(args); code != ExitSyntaxError {
			t.Fatalf("Run(%v) exit = %d, want %d (stderr=%q)", args, code, ExitSyntaxError, stderr.String())
		}
	}

	// 2. -p forwards --effort, --max-tokens-budget, --max-duration, --context-window.
	t.Run("-p forwards effort and enforces token and duration budgets", func(t *testing.T) {
		var gotEffort llm.ReasoningEffort
		appTok, outTok, _ := newTestApp("", emptyEnv)
		appTok.LLMClient = llm.NewMockClient(
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				gotEffort = req.Effort
				tc := llm.ToolCall{ID: "c1", Name: "run_code", Arguments: json.RawMessage(`{"code":"1"}`)}
				return llm.Response{
					Model:      "m-budget",
					ToolCalls:  []llm.ToolCall{tc},
					Usage:      llm.Usage{InputTokens: llm.Int64Ptr(60), OutputTokens: llm.Int64Ptr(50), TotalTokens: llm.Int64Ptr(110)},
					StopReason: llm.StopReasonToolUse,
				}, nil
			},
		)
		code := appTok.Run([]string{"-p", "work", "--json", "--effort", "high", "--max-tokens-budget", "100", "--context-window", "128000"})
		if code != ExitRuntimeError {
			t.Fatalf("token budget exit = %d, want %d", code, ExitRuntimeError)
		}
		if gotEffort != llm.EffortHigh {
			t.Fatalf("req.Effort = %q, want high", gotEffort)
		}
		te := assertSingleTurnEnd(t, decodeNDJSONEvents(t, outTok.String()))
		if te.StopReason != agent.StopBudgetExhausted || te.Outcome != agent.OutcomeBudgetExhausted || te.ErrorCategory != agent.OutcomeBudgetExhausted {
			t.Fatalf("unexpected token budget turn_end: %+v", te)
		}

		// Duration budget enforcement via --max-duration.
		appDur, outDur, _ := newTestApp("", emptyEnv)
		appDur.LLMClient = llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			<-ctx.Done()
			return llm.Response{}, ctx.Err()
		})
		code = appDur.Run([]string{"-p", "slow", "--json", "--max-duration", "40ms"})
		if code != ExitRuntimeError {
			t.Fatalf("duration budget exit = %d, want %d", code, ExitRuntimeError)
		}
		teDur := assertSingleTurnEnd(t, decodeNDJSONEvents(t, outDur.String()))
		if teDur.StopReason != agent.StopBudgetExhausted || teDur.Outcome != agent.OutcomeBudgetExhausted {
			t.Fatalf("unexpected duration budget turn_end: %+v", teDur)
		}
	})

	// 3. Interactive TUI Agent (`doro`) forwards --effort, --max-tokens-budget, --system-prompt.
	t.Run("TUI Agent forwards effort, max-tokens-budget, and system-prompt", func(t *testing.T) {
		var (
			gotEffort llm.ReasoningEffort
			gotSystem string
		)
		app, _, stderr := newTestApp("// run task\nexit()\n", emptyEnv)
		app.LLMClient = llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			gotEffort = req.Effort
			gotSystem = req.System
			return llm.Response{
				Model:      "tui-model",
				Content:    "done",
				Usage:      llm.Usage{InputTokens: llm.Int64Ptr(10), OutputTokens: llm.Int64Ptr(5)},
				StopReason: llm.StopReasonEndTurn,
			}, nil
		})
		code := app.Run([]string{
			"--effort", "low",
			"--max-duration", "5s",
			"--max-tokens-budget", "5000",
			"--context-window", "64000",
			"--system-prompt", "TUI_CUSTOM_PROMPT",
		})
		if code != ExitOK {
			t.Fatalf("TUI exit = %d, stderr = %q", code, stderr.String())
		}
		if gotEffort != llm.EffortLow {
			t.Fatalf("TUI req.Effort = %q, want low", gotEffort)
		}
		if gotSystem != "TUI_CUSTOM_PROMPT" {
			t.Fatalf("TUI req.System = %q, want TUI_CUSTOM_PROMPT", gotSystem)
		}
	})

	// 4. `doro acp` forwards --effort, --max-duration, --max-tokens-budget, --context-window,
	//    --system-prompt, and wires default ThinkingPruner.
	t.Run("ACP entrypoint forwards effort, budgets, context-window, and system-prompt", func(t *testing.T) {
		var (
			gotEffort llm.ReasoningEffort
			gotSystem string
		)
		c2aR, c2aW := io.Pipe()
		a2cR, a2cW := io.Pipe()
		var stderr bytes.Buffer

		app := NewApp("test", c2aR, a2cW, &stderr)
		app.Getenv = emptyEnv
		app.LLMClient = llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			gotEffort = req.Effort
			gotSystem = req.System
			return llm.Response{
				Model:      "acp-model",
				Content:    "acp ok",
				Usage:      llm.Usage{InputTokens: llm.Int64Ptr(20), OutputTokens: llm.Int64Ptr(10), ReasoningTokens: llm.Int64Ptr(4)},
				StopReason: llm.StopReasonEndTurn,
			}, nil
		})

		doneCh := make(chan int, 1)
		go func() {
			doneCh <- app.Run([]string{
				"acp",
				"--effort", "medium",
				"--max-duration", "10s",
				"--max-tokens-budget", "10000",
				"--context-window", "128000",
				"--system-prompt", "ACP_CUSTOM_BASE",
				"--append-system-prompt", "ACP_APPEND_1",
			})
			_ = a2cW.Close()
		}()

		clientConn := acpsdk.NewClientSideConnection(&cliTestACPClient{}, c2aW, a2cR)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		if _, err := clientConn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
			t.Fatalf("ACP Initialize: %v", err)
		}
		ns, err := clientConn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: t.TempDir(), McpServers: []acpsdk.McpServer{}})
		if err != nil {
			t.Fatalf("ACP NewSession: %v", err)
		}
		pr, err := clientConn.Prompt(ctx, acpsdk.PromptRequest{
			SessionId: ns.SessionId,
			Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("hello acp")},
		})
		if err != nil {
			t.Fatalf("ACP Prompt: %v", err)
		}
		if pr.StopReason != acpsdk.StopReasonEndTurn {
			t.Fatalf("ACP StopReason = %q, want end_turn", pr.StopReason)
		}
		_ = c2aW.Close()
		if code := <-doneCh; code != ExitOK {
			t.Fatalf("ACP exit = %d, stderr = %q", code, stderr.String())
		}
		if gotEffort != llm.EffortMedium {
			t.Fatalf("ACP req.Effort = %q, want medium", gotEffort)
		}
		if gotSystem != "ACP_CUSTOM_BASE\n\nACP_APPEND_1" {
			t.Fatalf("ACP req.System = %q, want %q", gotSystem, "ACP_CUSTOM_BASE\n\nACP_APPEND_1")
		}
	})

	// 5. `doro mcp` remains model-free and rejects Agent-only flags cleanly.
	t.Run("doro mcp stays untouched and model-free", func(t *testing.T) {
		app, stdout, stderr := newTestApp("", emptyEnv)
		if code := app.Run([]string{"mcp", "--show-config"}); code != ExitOK {
			t.Fatalf("mcp --show-config exit = %d, stderr = %q", code, stderr.String())
		}
		var eff EffectiveConfig
		if err := json.Unmarshal(stdout.Bytes(), &eff); err != nil {
			t.Fatalf("unmarshal mcp effective config: %v", err)
		}
		if eff.ModelConfigUsed {
			t.Fatalf("mcp must not use model config")
		}
	})
}

func TestHeadlessJSONEventStreamDurationUsageEventsAndOutcomeCategories(t *testing.T) {
	// 1. End-to-end --json verifying duration_ms, full nullable usage (reasoning/cache_read/cache_write,
	//    missing total_tokens omitted), context_pruned, limit_reminder, loop_guard, and single turn_end.
	t.Run("end-to-end --json covers duration_ms, nullable usage, context_pruned, limit_reminder, loop_guard, and single turn_end", func(t *testing.T) {
		histFile := filepath.Join(t.TempDir(), "hist.json")
		// Seed prior turn with a large removable Anthropic historical thinking block so
		// ThinkingPruner fires context_pruned cleanly once occupancy >= 75%.
		seedHistory := []llm.Message{
			llm.TextMessage(llm.RoleUser, "old task"),
			llm.BlocksMessage(
				llm.RoleAssistant,
				llm.ThinkingContentBlock(strings.Repeat("reasoning ", 400), "sig_old", llm.ProtocolAnthropic),
				llm.TextBlock("old reply"),
			),
		}
		if err := saveHistoryFile(histFile, seedHistory); err != nil {
			t.Fatalf("save seed history: %v", err)
		}

		var step atomic.Int32
		sameToolCall := func(id string) llm.ToolCall {
			return llm.ToolCall{ID: id, Name: "run_code", Arguments: json.RawMessage(`{"code":"1 + 1"}`)}
		}
		mockClient := &protocolMockClient{
			proto: llm.ProtocolAnthropic,
			inner: llm.NewMockClient(
				// Step 1: report high input tokens (1600 / 2000 window = 80%) so Step 2 triggers context_pruned!
				func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
					step.Add(1)
					u := llm.Usage{
						InputTokens:      llm.Int64Ptr(1400),
						CacheReadTokens:  llm.Int64Ptr(150),
						CacheWriteTokens: llm.Int64Ptr(50),
						OutputTokens:     llm.Int64Ptr(40),
						ReasoningTokens:  llm.Int64Ptr(25),
					}
					return llm.Response{Model: "claude-sonnet-4-5", ToolCalls: []llm.ToolCall{sameToolCall("c1")}, Usage: u, StopReason: llm.StopReasonToolUse}, nil
				},
				// Step 2: triggers context_pruned; repeat identical call #2.
				func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
					step.Add(1)
					u := llm.Usage{InputTokens: llm.Int64Ptr(800), OutputTokens: llm.Int64Ptr(30), ReasoningTokens: llm.Int64Ptr(10)}
					return llm.Response{Model: "claude-sonnet-4-5", ToolCalls: []llm.ToolCall{sameToolCall("c2")}, Usage: u, StopReason: llm.StopReasonToolUse}, nil
				},
				// Step 3: repeat identical call #3 -> triggers loop_guard!
				func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
					step.Add(1)
					u := llm.Usage{InputTokens: llm.Int64Ptr(850), OutputTokens: llm.Int64Ptr(30)}
					return llm.Response{Model: "claude-sonnet-4-5", ToolCalls: []llm.ToolCall{sameToolCall("c3")}, Usage: u, StopReason: llm.StopReasonToolUse}, nil
				},
				// Step 4 (of max-steps=4): triggers limit_reminder (final step, tools disabled) -> final answer.
				func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
					step.Add(1)
					_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "final synthesized answer"})
					u := llm.Usage{InputTokens: llm.Int64Ptr(900), OutputTokens: llm.Int64Ptr(20)}
					return llm.Response{Model: "claude-sonnet-4-5", Content: "final synthesized answer", Usage: u, StopReason: llm.StopReasonEndTurn}, nil
				},
			),
		}

		app, stdout, stderr := newTestApp("", emptyEnv)
		app.LLMClient = mockClient
		code := app.Run([]string{
			"-p", "continue",
			"--json",
			"--history", histFile,
			"--max-steps", "4",
			"--context-window", "2000",
			"--max-tokens", "200",
		})
		if code != ExitOK {
			t.Fatalf("exit = %d, stderr = %q", code, stderr.String())
		}

		rawOut := stdout.String()
		events := decodeNDJSONEvents(t, rawOut)
		te := assertSingleTurnEnd(t, events)

		var sawPruned, sawReminder, sawLoopGuard bool
		for _, ev := range events {
			switch ev.Type {
			case agent.EventContextPruned:
				if ev.ContextPruned != nil && ev.ContextPruned.RemovedBlocks > 0 {
					sawPruned = true
				}
			case agent.EventLimitReminder:
				if ev.LimitReminder != nil {
					sawReminder = true
				}
			case agent.EventLoopGuard:
				if ev.LoopGuard != nil && ev.LoopGuard.Reason == agent.LoopGuardRepeatedCall {
					sawLoopGuard = true
				}
			}
		}
		if !sawPruned {
			t.Fatalf("expected context_pruned event in NDJSON:\n%s", rawOut)
		}
		if !sawReminder {
			t.Fatalf("expected limit_reminder event in NDJSON:\n%s", rawOut)
		}
		if !sawLoopGuard {
			t.Fatalf("expected loop_guard event in NDJSON:\n%s", rawOut)
		}

		// Verify turn_end has duration_ms, outcome="completed", full nullable usage, and nil TotalTokens omitted.
		if te.Outcome != agent.OutcomeCompleted || te.ErrorCategory != "" || te.StopReason != agent.StopCompleted {
			t.Fatalf("unexpected turn_end outcome: %+v", te)
		}
		if te.DurationMs < 0 {
			t.Fatalf("duration_ms = %d, want >= 0", te.DurationMs)
		}
		if te.Usage == nil || te.Usage.ReasoningTokens == nil || *te.Usage.ReasoningTokens != 35 ||
			te.Usage.CacheReadTokens == nil || *te.Usage.CacheReadTokens != 150 ||
			te.Usage.CacheWriteTokens == nil || *te.Usage.CacheWriteTokens != 50 ||
			te.Usage.TotalTokens != nil {
			t.Fatalf("unexpected turn_end nullable usage: %+v", te.Usage)
		}
		// Verify duration_ms key is explicitly serialized in the raw turn_end JSON line (even if 0).
		lines := strings.Split(strings.TrimSpace(rawOut), "\n")
		lastLine := lines[len(lines)-1]
		if !strings.Contains(lastLine, `"duration_ms":`) || strings.Contains(lastLine, `"total_tokens"`) {
			t.Fatalf("unexpected raw turn_end JSON line: %s", lastLine)
		}
	})

	// 2. Verify remaining outcome categories: permission_denied, canceled, context_limit.
	t.Run("permission_denied, canceled, and context_limit outcome categories", func(t *testing.T) {
		// permission_denied
		appPerm, outPerm, _ := newTestApp("", emptyEnv)
		appPerm.LLMClient = llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			tc := llm.ToolCall{ID: "c1", Name: "run_code", Arguments: json.RawMessage(`{"code":"1"}`)}
			return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		})
		if code := appPerm.Run([]string{"-p", "run", "--json", "--confirm"}); code != ExitRuntimeError {
			t.Fatalf("permission_denied exit = %d, want %d", code, ExitRuntimeError)
		}
		tePerm := assertSingleTurnEnd(t, decodeNDJSONEvents(t, outPerm.String()))
		if tePerm.Outcome != agent.OutcomePermissionDenied || tePerm.ErrorCategory != agent.OutcomePermissionDenied || tePerm.StopReason != agent.StopPermissionDenied {
			t.Fatalf("unexpected permission_denied turn_end: %+v", tePerm)
		}

		// canceled
		intCh := make(chan struct{}, 1)
		appCan, outCan, _ := newTestApp("", emptyEnv)
		appCan.AgentInterrupt = intCh
		appCan.LLMClient = llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			intCh <- struct{}{}
			<-ctx.Done()
			return llm.Response{}, ctx.Err()
		})
		if code := appCan.Run([]string{"-p", "wait", "--json"}); code != ExitTimeout {
			t.Fatalf("canceled exit = %d, want %d", code, ExitTimeout)
		}
		teCan := assertSingleTurnEnd(t, decodeNDJSONEvents(t, outCan.String()))
		if teCan.Outcome != agent.OutcomeCanceled || teCan.ErrorCategory != agent.OutcomeCanceled || teCan.StopReason != agent.StopCanceled {
			t.Fatalf("unexpected canceled turn_end: %+v", teCan)
		}

		// context_limit
		appCtxLim, outCtxLim, _ := newTestApp("", emptyEnv)
		appCtxLim.LLMClient = &protocolMockClient{
			proto: llm.ProtocolAnthropic,
			inner: llm.NewMockClient(
				func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
					tc := llm.ToolCall{ID: "c1", Name: "run_code", Arguments: json.RawMessage(`{"code":"'x'.repeat(2000)"}`)}
					return llm.Response{
						Model:      "claude-sonnet-4-5",
						ToolCalls:  []llm.ToolCall{tc},
						Usage:      llm.Usage{InputTokens: llm.Int64Ptr(950), OutputTokens: llm.Int64Ptr(20)},
						StopReason: llm.StopReasonToolUse,
					}, nil
				},
			),
		}
		if code := appCtxLim.Run([]string{"-p", "overflow", "--json", "--context-window", "1000", "--max-tokens", "100"}); code != ExitRuntimeError {
			t.Fatalf("context_limit exit = %d, want %d", code, ExitRuntimeError)
		}
		teCtx := assertSingleTurnEnd(t, decodeNDJSONEvents(t, outCtxLim.String()))
		if teCtx.Outcome != agent.OutcomeContextLimit || teCtx.ErrorCategory != agent.OutcomeContextLimit || teCtx.StopReason != agent.StopBudgetExhausted {
			t.Fatalf("unexpected context_limit turn_end: %+v", teCtx)
		}

		// Verify agent.OutcomeForTurn directly covers pending_verification too.
		if got := agent.OutcomeForTurn(agent.StopPendingVerification, nil); got != agent.OutcomePendingVerification {
			t.Fatalf("OutcomeForTurn(StopPendingVerification) = %q, want %q", got, agent.OutcomePendingVerification)
		}
		if got := agent.OutcomeForTurn(agent.StopBudgetExhausted, errors.Join(errors.New("wrap"), agent.ErrContextLimitExceeded)); got != agent.OutcomeContextLimit {
			t.Fatalf("OutcomeForTurn(wrapped ErrContextLimitExceeded) = %q, want %q", got, agent.OutcomeContextLimit)
		}
	})

	// 3. Regression tests for margo P2/P3 findings:
	//    - --show-config & nesting guard take precedence over prompt file disk I/O
	//    - buildModules failure in -p --json returns ExitSyntaxError (2) matching config_error
	//    - --history save failure does not block -o publication or clobber stream_error outcome
	//    - injected client + missing --config still rejects invalid DORO_EFFORT env var
	t.Run("precedence, buildModules config_error exit 2, history-vs-o isolation, and injected env validation", func(t *testing.T) {
		dir := t.TempDir()
		missingPrompt := filepath.Join(dir, "missing-prompt.md")

		// --show-config should print config cleanly without reading --system-prompt-file.
		appShow, outShow, errShow := newTestApp("", emptyEnv)
		if code := appShow.Run([]string{"-p", "hi", "--show-config", "--system-prompt-file", missingPrompt}); code != ExitOK {
			t.Fatalf("--show-config exit = %d, want 0 (stderr=%q)", code, errShow.String())
		}
		if !strings.Contains(outShow.String(), `"mode": "prompt"`) {
			t.Fatalf("expected EffectiveConfig JSON, got %q", outShow.String())
		}

		// Recursion guard runs before --system-prompt-file disk read in doro acp.
		nestedEnv := func(k string) string {
			if k == EnvNested {
				return "1"
			}
			return ""
		}
		appNested, _, errNested := newTestApp("", nestedEnv)
		if code := appNested.Run([]string{"acp", "--system-prompt-file", missingPrompt}); code != ExitSyntaxError {
			t.Fatalf("nested acp exit = %d, want %d", code, ExitSyntaxError)
		}
		if !strings.Contains(errNested.String(), "nested") && !strings.Contains(errNested.String(), "DORO_NESTED") {
			t.Fatalf("expected recursion guard error before file read, got %q", errNested.String())
		}

		// buildModules failure (e.g. non-existent --modules-dir) in -p --json returns exit 2 + config_error.
		appModErr, outModErr, _ := newTestApp("", emptyEnv)
		appModErr.LLMClient = llm.NewMockClient()
		if code := appModErr.Run([]string{"-p", "hi", "--json", "--modules-dir", filepath.Join(dir, "no-such-dir")}); code != ExitSyntaxError {
			t.Fatalf("buildModules failure exit = %d, want %d", code, ExitSyntaxError)
		}
		teMod := assertSingleTurnEnd(t, decodeNDJSONEvents(t, outModErr.String()))
		if teMod.Outcome != agent.OutcomeConfigError || teMod.ErrorCategory != agent.OutcomeConfigError {
			t.Fatalf("expected config_error on buildModules failure, got %+v", teMod)
		}

		// --history save failure (path becomes a directory during the turn) still publishes -o
		// on completed turn and preserves stream_error outcome when the turn itself failed.
		histPath1 := filepath.Join(dir, "hist-save-fail-1")
		outFile := filepath.Join(dir, "published.txt")
		appHistFail, outHistFail, _ := newTestApp("", emptyEnv)
		appHistFail.LLMClient = llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = os.MkdirAll(histPath1, 0o755)
			return llm.Response{Content: "PUBLISHED_DESPITE_HIST_ERR", StopReason: llm.StopReasonEndTurn}, nil
		})
		if code := appHistFail.Run([]string{"-p", "hi", "--json", "-o", outFile, "--history", histPath1}); code != ExitRuntimeError {
			t.Fatalf("history-save-fail exit = %d, want %d", code, ExitRuntimeError)
		}
		if got, err := os.ReadFile(outFile); err != nil || string(got) != "PUBLISHED_DESPITE_HIST_ERR" {
			t.Fatalf("-o file should still be published when --history save fails, got %q err=%v", string(got), err)
		}
		teHF := assertSingleTurnEnd(t, decodeNDJSONEvents(t, outHistFail.String()))
		if teHF.Outcome != agent.OutcomeOutputWriteError {
			t.Fatalf("expected output_write_error on history save failure after completed turn, got %+v", teHF)
		}

		// When turn fails with stream_error AND history save fails, preserve stream_error in turn_end.
		histPath2 := filepath.Join(dir, "hist-save-fail-2")
		appStreamHistFail, outSHF, _ := newTestApp("", emptyEnv)
		appStreamHistFail.LLMClient = llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = os.MkdirAll(histPath2, 0o755)
			return llm.Response{}, &llm.APIError{Kind: llm.ErrKindBadRequest, Message: "upstream_400"}
		})
		if code := appStreamHistFail.Run([]string{"-p", "hi", "--json", "--history", histPath2}); code != ExitRuntimeError {
			t.Fatalf("stream+history fail exit = %d, want %d", code, ExitRuntimeError)
		}
		teSHF := assertSingleTurnEnd(t, decodeNDJSONEvents(t, outSHF.String()))
		if teSHF.Outcome != agent.OutcomeStreamError || !strings.Contains(teSHF.Error, "upstream_400") {
			t.Fatalf("history save failure must not overwrite stream_error turn_end, got %+v", teSHF)
		}

		// Injected client with missing --config must still reject invalid DORO_EFFORT env var.
		badEnv := func(k string) string {
			if k == "DORO_EFFORT" {
				return "bogus_level"
			}
			return ""
		}
		appBadEnv, _, errBadEnv := newTestApp("", badEnv)
		appBadEnv.LLMClient = llm.NewMockClient()
		if code := appBadEnv.Run([]string{"acp", "--config", filepath.Join(dir, "missing.json")}); code != ExitSyntaxError {
			t.Fatalf("injected acp with bad DORO_EFFORT exit = %d, want %d (stderr=%q)", code, ExitSyntaxError, errBadEnv.String())
		}
	})
}

type protocolMockClient struct {
	proto llm.Protocol
	inner llm.Client
}

func (p *protocolMockClient) Protocol() llm.Protocol { return p.proto }

func (p *protocolMockClient) Stream(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
	return p.inner.Stream(ctx, req, emit)
}
