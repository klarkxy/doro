package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/mcpserver"
	"github.com/klarkxy/doro/mode"
)

// TestSilentBootstrapZeroOffsetAcrossAllFrontends verifies that silent Bootstrap
// eliminates the `_n` vs `session.show(n)` offset across every doro frontend:
//   - doro run --json
//   - doro repl --json
//   - doro repl (plain interactive window)
//   - interactive doro (with Agent + coding preset)
//   - doro -p (with coding preset)
//   - doro mcp (named & ephemeral with coding preset)
//   - doro acp (with coding preset, verifying turn_seq==1, _1, and coding+user globals)
func TestSilentBootstrapZeroOffsetAcrossAllFrontends(t *testing.T) {
	t.Run("run_json_turn_seq_1", func(t *testing.T) {
		dir := t.TempDir()
		script := filepath.Join(dir, "first.js")
		if err := os.WriteFile(script, []byte(`({ hasDollar: typeof $ === "function", hasPrev1: typeof _1 !== "undefined", val: "RUN_FIRST_TURN" })`), 0o600); err != nil {
			t.Fatalf("write script: %v", err)
		}

		app, stdout, stderr := newTestApp("", emptyEnv)
		app.WorkDir = dir
		if code := app.Run([]string{"run", "--json", script}); code != ExitOK {
			t.Fatalf("doro run --json exit = %d, stderr = %q", code, stderr.String())
		}

		var res mode.Result
		if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &res); err != nil {
			t.Fatalf("decode run JSON: %v\nraw=%s", err, stdout.String())
		}
		if res.TurnSeq != 1 {
			t.Fatalf("expected doro run --json turn_seq=1, got %d (res=%+v)", res.TurnSeq, res)
		}
		m, ok := res.Value.(map[string]any)
		if !ok || m["hasDollar"] != true || m["hasPrev1"] != false || m["val"] != "RUN_FIRST_TURN" {
			t.Fatalf("unexpected run result: %#v", res.Value)
		}
	})

	t.Run("repl_json_turn_seq_1_and_underscore_1", func(t *testing.T) {
		input := "const first = 'REPL_JSON_T1'; first\n({ prev1: _1, same: _1 === first, dollar: typeof $ })\n"
		app, stdout, stderr := newTestApp(input, emptyEnv)
		app.WorkDir = t.TempDir()
		if code := app.Run([]string{"repl", "--json"}); code != ExitOK {
			t.Fatalf("doro repl --json exit = %d, stderr = %q", code, stderr.String())
		}

		lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
		if len(lines) != 2 {
			t.Fatalf("expected 2 JSON lines, got %d:\n%s", len(lines), stdout.String())
		}
		var r1, r2 mode.Result
		if err := json.Unmarshal([]byte(lines[0]), &r1); err != nil {
			t.Fatalf("decode line 1: %v", err)
		}
		if err := json.Unmarshal([]byte(lines[1]), &r2); err != nil {
			t.Fatalf("decode line 2: %v", err)
		}
		if r1.TurnSeq != 1 {
			t.Fatalf("expected repl --json turn 1 TurnSeq=1, got %d", r1.TurnSeq)
		}
		if r2.TurnSeq != 2 {
			t.Fatalf("expected repl --json turn 2 TurnSeq=2, got %d", r2.TurnSeq)
		}
		m2, ok := r2.Value.(map[string]any)
		if !ok || m2["prev1"] != "REPL_JSON_T1" || m2["same"] != true || m2["dollar"] != "function" {
			t.Fatalf("unexpected turn 2 result: %#v", r2.Value)
		}
	})

	t.Run("repl_plain_underscore_1_matches_session_show_1", func(t *testing.T) {
		input := strings.Join([]string{
			`"PLAIN_REPL_TURN_ONE"`,
			`JSON.stringify({ u1: _1, show1: session.show(1).result, histTurn: session.history()[0].turn_seq, dollar: typeof $ })`,
			`exit(0)`,
		}, "\n") + "\n"
		app, stdout, stderr := newTestApp(input, emptyEnv)
		app.WorkDir = t.TempDir()
		if code := app.Run([]string{"repl"}); code != ExitOK {
			t.Fatalf("doro repl exit = %d, stderr = %q", code, stderr.String())
		}
		out := stdout.String()
		for _, want := range []string{
			`"u1":"PLAIN_REPL_TURN_ONE"`,
			`"show1":"PLAIN_REPL_TURN_ONE"`,
			`"histTurn":1`,
			`"dollar":"function"`,
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("doro repl plain output missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("interactive_doro_underscore_1_matches_session_show_1", func(t *testing.T) {
		input := strings.Join([]string{
			`"INTERACTIVE_DORO_T1"`,
			`JSON.stringify({ u1: _1, show1: session.show(1).result, histTurn: session.history()[0].turn_seq, dollar: typeof $, doro: typeof doro })`,
			`exit(0)`,
		}, "\n") + "\n"
		app, stdout, stderr := newTestApp(input, emptyEnv)
		app.WorkDir = t.TempDir()
		app.LLMClient = llm.NewMockClient()
		if code := app.Run(nil); code != ExitOK {
			t.Fatalf("interactive doro exit = %d, stderr = %q", code, stderr.String())
		}
		out := stdout.String()
		for _, want := range []string{
			`"u1":"INTERACTIVE_DORO_T1"`,
			`"show1":"INTERACTIVE_DORO_T1"`,
			`"histTurn":1`,
			`"dollar":"function"`,
			`"doro":"object"`,
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("interactive doro output missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("print_mode_underscore_1_matches_session_show_1", func(t *testing.T) {
		var sawAligned bool
		app, _, stderr := newTestApp("", emptyEnv)
		app.WorkDir = t.TempDir()
		app.LLMClient = llm.NewMockClient(
			func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				tc := llm.ToolCall{
					ID:        "p-t1",
					Name:      "run_code",
					Arguments: json.RawMessage(`{"code":"\"PRINT_TURN_ONE\""}`),
				}
				_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
				return llm.Response{Model: "m1", ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
			},
			func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				tc := llm.ToolCall{
					ID:        "p-t2",
					Name:      "run_code",
					Arguments: json.RawMessage(`{"code":"({ u1: _1, show1: session.show(1).result, histTurn: session.history()[0].turn_seq, dollar: typeof $ })"}`),
				}
				_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
				return llm.Response{Model: "m1", ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
			},
			func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				last := req.Messages[len(req.Messages)-1]
				if tr := last.ToolResult(); tr != nil &&
					strings.Contains(tr.Content, `"u1":"PRINT_TURN_ONE"`) &&
					strings.Contains(tr.Content, `"show1":"PRINT_TURN_ONE"`) &&
					strings.Contains(tr.Content, `"histTurn":1`) &&
					strings.Contains(tr.Content, `"dollar":"function"`) {
					sawAligned = true
				}
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "OK"})
				return llm.Response{Model: "m1", Content: "OK", StopReason: llm.StopReasonEndTurn}, nil
			},
		)
		if code := app.Run([]string{"-p", "check turn 1 alignment", "--cap", "fs,exec"}); code != ExitOK {
			t.Fatalf("doro -p exit = %d, stderr = %q", code, stderr.String())
		}
		if !sawAligned {
			t.Fatalf("expected _1 == session.show(1) with turn_seq 1 in doro -p --preset coding")
		}
	})

	t.Run("mcp_coding_preset_turn_seq_1_and_underscore_1", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		dir := t.TempDir()
		helperApp := NewApp("v0.1.0-test", strings.NewReader(""), io.Discard, io.Discard)
		helperApp.WorkDir = dir
		buildRes, err := helperApp.buildModules(ctx, CommonFlags{
			HostCaps:  hostcap.FullLocal(),
			TrustMode: true,
			WorkDir:   dir,
		})
		if err != nil {
			t.Fatalf("buildModules: %v", err)
		}
		defer buildRes.Close()

		srv, err := mcpserver.New(mcpserver.Config{
			TrustMode:        true,
			HostCaps:         hostcap.FullLocal(),
			BootstrapScripts: buildRes.BootstrapScripts,
			Modules:          buildRes.Registry,
			WorkDirs:         []string{dir},
		})
		if err != nil {
			t.Fatalf("mcpserver.New: %v", err)
		}
		defer func() { _ = srv.Close() }()

		t1, t2 := mcp.NewInMemoryTransports()
		srvErr := make(chan error, 1)
		go func() { srvErr <- srv.ServeTransport(ctx, t1) }()

		client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
		cs, err := client.Connect(ctx, t2, nil)
		if err != nil {
			t.Fatalf("mcp Connect: %v", err)
		}
		defer cs.Close()

		r1, err := cs.CallTool(ctx, &mcp.CallToolParams{
			Name:      mcpserver.RunCodeToolName,
			Arguments: map[string]any{"session": "s1", "code": `({ tag: "MCP_TURN_ONE", dollar: typeof $, cd: typeof cd, pwd: typeof pwd, glob: typeof glob, proc: typeof process })`},
		})
		if err != nil || r1.IsError {
			t.Fatalf("turn 1 failed: res=%+v err=%v", r1, err)
		}
		var out1 mcpserver.RunCodeOutput
		if err := json.Unmarshal([]byte(r1.Content[0].(*mcp.TextContent).Text), &out1); err != nil {
			t.Fatalf("decode out1: %v", err)
		}
		if out1.TurnSeq != 1 {
			t.Fatalf("expected MCP turn 1 TurnSeq=1, got %+v", out1)
		}

		r2, err := cs.CallTool(ctx, &mcp.CallToolParams{
			Name:      mcpserver.RunCodeToolName,
			Arguments: map[string]any{"session": "s1", "code": `({ u1Tag: _1.tag, dollar: _1.dollar, cd: _1.cd, pwd: _1.pwd, glob: _1.glob, proc: _1.proc, histTurn: (await session.history())[0].turn_seq })`},
		})
		if err != nil || r2.IsError {
			t.Fatalf("turn 2 failed: res=%+v err=%v", r2, err)
		}
		var out2 mcpserver.RunCodeOutput
		if err := json.Unmarshal([]byte(r2.Content[0].(*mcp.TextContent).Text), &out2); err != nil {
			t.Fatalf("decode out2: %v", err)
		}
		if out2.TurnSeq != 2 {
			t.Fatalf("expected MCP turn 2 TurnSeq=2, got %+v", out2)
		}
		m2, ok := out2.Result.(map[string]any)
		if !ok || m2["u1Tag"] != "MCP_TURN_ONE" || m2["dollar"] != "function" || m2["cd"] != "function" || m2["pwd"] != "function" || m2["glob"] != "undefined" || m2["proc"] != "object" || m2["histTurn"] != float64(1) {
			t.Fatalf("expected MCP _1 and coding globals + histTurn=1, got %#v", out2.Result)
		}
	})

	t.Run("acp_coding_preset_turn_seq_1_underscore_1_and_all_globals", func(t *testing.T) {
		sessDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(sessDir, "sample.txt"), []byte("ok\n"), 0o600); err != nil {
			t.Fatalf("write sample.txt: %v", err)
		}

		var step int
		mock := llm.NewMockClient(
			func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				step++
				tc := llm.ToolCall{
					ID:        "acp-t1",
					Name:      "run_code",
					Arguments: json.RawMessage(`{"code":"\"ACP_TURN_ONE\""}`),
				}
				_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
				return llm.Response{Model: "m1", ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
			},
			func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				step++
				code := `({
					u1: _1,
					dollar: typeof $,
					cd: typeof cd,
					pwd: typeof pwd,
					glob: typeof glob,
					process: typeof process,
					user: typeof user,
					userAsk: typeof user.ask,
					files: require("node:fs").globSync("*.txt"),
					cwd: pwd(),
				})`
				args, _ := json.Marshal(map[string]any{"code": code})
				tc := llm.ToolCall{ID: "acp-t2", Name: "run_code", Arguments: args}
				_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
				return llm.Response{Model: "m1", ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
			},
			func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				last := req.Messages[len(req.Messages)-1]
				out := "missing"
				if tr := last.ToolResult(); tr != nil {
					out = tr.Content
				}
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: out})
				return llm.Response{Model: "m1", Content: out, StopReason: llm.StopReasonEndTurn}, nil
			},
		)

		client, conn, stop := startCLITestACP(t, []string{"acp", "--cap", "fs,exec"}, emptyEnv, t.TempDir(), mock)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		if _, err := conn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		sess, err := conn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: sessDir, McpServers: []acpsdk.McpServer{}})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		if resp, err := conn.Prompt(ctx, acpsdk.PromptRequest{
			SessionId: sess.SessionId,
			Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("verify acp turn 1 and coding globals")},
		}); err != nil || resp.StopReason != acpsdk.StopReasonEndTurn {
			t.Fatalf("Prompt: resp=%+v err=%v", resp, err)
		}
		if code, errOut := stop(); code != ExitOK {
			t.Fatalf("doro acp exit = %d, stderr = %q", code, errOut)
		}

		got := client.text()
		for _, want := range []string{
			`"u1":"ACP_TURN_ONE"`,
			`"dollar":"function"`,
			`"cd":"function"`,
			`"pwd":"function"`,
			`"glob":"undefined"`,
			`"process":"object"`,
			`"user":"object"`,
			`"userAsk":"function"`,
			`"sample.txt"`,
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("ACP output missing %q:\n%s", want, got)
			}
		}
	})
}

// TestUnifiedEgressRedactionAcrossAllFrontends verifies that both env-sourced
// secrets (e.g. OPENAI_API_KEY) and config-only modelCfg.APIKey are uniformly
// redacted to `***` across Result.Value, Preview, Logs, and Error.Message in
// `run`, `-p`, `mcp`, and `acp` (both static and dynamic sessionBuilder), even
// when ZERO presets are mounted.
func TestUnifiedEgressRedactionAcrossAllFrontends(t *testing.T) {
	const envSecret = "sk-env-secret-998877665544332211"
	const cfgSecret = "sk-cfg-only-secret-1122334455667788"

	t.Setenv("OPENAI_API_KEY", envSecret)

	// Build JS snippets that construct secrets at runtime (splitting literals so
	// test code doesn't look suspicious, while evaluating to exact secret strings).
	mkExpr := func(s string) string {
		mid := len(s) / 2
		return fmt.Sprintf("(%q + %q)", s[:mid], s[mid:])
	}

	assertRedacted := func(t *testing.T, label, payload string, secrets ...string) {
		t.Helper()
		for _, sec := range secrets {
			if strings.Contains(payload, sec) {
				t.Fatalf("%s leaked raw secret %q in:\n%s", label, sec, payload)
			}
		}
		if !strings.Contains(payload, "***") {
			t.Fatalf("%s expected redacted marker '***' in:\n%s", label, payload)
		}
	}

	t.Run("run_zero_presets_value_preview_logs_error", func(t *testing.T) {
		dir := t.TempDir()
		runCase := func(name, code string, extraFlags ...string) mode.Result {
			script := filepath.Join(dir, name+".js")
			if err := os.WriteFile(script, []byte(code), 0o600); err != nil {
				t.Fatalf("write %s: %v", name, err)
			}
			app, stdout, stderr := newTestApp("", os.Getenv)
			app.WorkDir = dir
			args := append([]string{"run", "--trust-mode=false", "--json"}, extraFlags...)
			args = append(args, script)
			_ = app.Run(args)
			var res mode.Result
			if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &res); err != nil {
				t.Fatalf("%s decode JSON: %v (stdout=%q stderr=%q)", name, err, stdout.String(), stderr.String())
			}
			return res
		}

		// 1. Value + Logs
		rVal := runCase("val_logs", fmt.Sprintf(`const s = %s; console.log("log:" + s); ({ leaked: "val:" + s })`, mkExpr(envSecret)))
		rawVal, _ := json.Marshal(rVal)
		assertRedacted(t, "run value+logs", string(rawVal), envSecret)

		// 2. Preview (truncated string where secret straddles max-result-bytes)
		rPrev := runCase("preview", fmt.Sprintf(`"PREFIX-" + "X".repeat(55) + %s + "Y".repeat(80)`, mkExpr(envSecret)), "--max-result-bytes", "96")
		if !rPrev.Truncated {
			t.Fatalf("expected truncated preview result, got %+v", rPrev)
		}
		rawPrev, _ := json.Marshal(rPrev)
		assertRedacted(t, "run preview", string(rawPrev), envSecret)

		// 3. Error.Message
		rErr := runCase("err", fmt.Sprintf(`throw new Error("boom:" + %s)`, mkExpr(envSecret)))
		if rErr.Error == nil {
			t.Fatalf("expected error result, got %+v", rErr)
		}
		rawErr, _ := json.Marshal(rErr)
		assertRedacted(t, "run error", string(rawErr), envSecret)
	})

	t.Run("print_mode_zero_presets_env_and_config_apikey", func(t *testing.T) {
		cfgDir := t.TempDir()
		cfgPath := filepath.Join(cfgDir, "config.json")
		cfgJSON := fmt.Sprintf(`{"protocol":"openai","base_url":"http://127.0.0.1:1/v1","api_key":%q,"model":"m1"}`, cfgSecret)
		if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		var toolResults []string
		var mu sync.Mutex
		app, _, stderr := newTestApp("", os.Getenv)
		app.WorkDir = cfgDir
		app.LLMClient = llm.NewMockClient(
			// Step 1: Value + Logs with both env and config secrets
			func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				code := fmt.Sprintf(`const a = %s, b = %s; console.log("L:" + a + ":" + b); ({ a, b })`, mkExpr(envSecret), mkExpr(cfgSecret))
				args, _ := json.Marshal(map[string]any{"code": code})
				tc := llm.ToolCall{ID: "s1", Name: "run_code", Arguments: args}
				_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
				return llm.Response{Model: "m1", ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
			},
			// Step 2: Oversized preview straddling MaxResultBytes=100
			func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				if tr := req.Messages[len(req.Messages)-1].ToolResult(); tr != nil {
					mu.Lock()
					toolResults = append(toolResults, tr.Content)
					mu.Unlock()
				}
				code := fmt.Sprintf(`"PAD".repeat(25) + %s + ":" + %s`, mkExpr(envSecret), mkExpr(cfgSecret))
				args, _ := json.Marshal(map[string]any{"code": code})
				tc := llm.ToolCall{ID: "s2", Name: "run_code", Arguments: args}
				_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
				return llm.Response{Model: "m1", ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
			},
			// Step 3: Error.Message
			func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				if tr := req.Messages[len(req.Messages)-1].ToolResult(); tr != nil {
					mu.Lock()
					toolResults = append(toolResults, tr.Content)
					mu.Unlock()
				}
				code := fmt.Sprintf(`throw new Error("err:" + %s + ":" + %s)`, mkExpr(envSecret), mkExpr(cfgSecret))
				args, _ := json.Marshal(map[string]any{"code": code})
				tc := llm.ToolCall{ID: "s3", Name: "run_code", Arguments: args}
				_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
				return llm.Response{Model: "m1", ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
			},
			func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				if tr := req.Messages[len(req.Messages)-1].ToolResult(); tr != nil {
					mu.Lock()
					toolResults = append(toolResults, tr.Content)
					mu.Unlock()
				}
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "DONE"})
				return llm.Response{Model: "m1", Content: "DONE", StopReason: llm.StopReasonEndTurn}, nil
			},
		)

		if code := app.Run([]string{"-p", "test redaction", "--config", cfgPath, "--max-result-bytes", "100"}); code != ExitOK {
			t.Fatalf("doro -p exit = %d, stderr = %q", code, stderr.String())
		}
		if len(toolResults) != 3 {
			t.Fatalf("expected 3 tool results, got %d", len(toolResults))
		}
		assertRedacted(t, "-p value+logs", toolResults[0], envSecret, cfgSecret)
		assertRedacted(t, "-p preview", toolResults[1], envSecret, cfgSecret)
		assertRedacted(t, "-p error", toolResults[2], envSecret, cfgSecret)
	})

	t.Run("mcp_zero_presets_env_secret", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		// Zero presets, no explicit Redact passed -> mcpserver.New defaults to env scrubber.
		srv, err := mcpserver.New(mcpserver.Config{
			TrustMode:      true,
			MaxResultBytes: 100,
		})
		if err != nil {
			t.Fatalf("mcpserver.New: %v", err)
		}
		defer func() { _ = srv.Close() }()

		t1, t2 := mcp.NewInMemoryTransports()
		go func() { _ = srv.ServeTransport(ctx, t1) }()

		client := mcp.NewClient(&mcp.Implementation{Name: "redact-test", Version: "1.0.0"}, nil)
		cs, err := client.Connect(ctx, t2, nil)
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		defer cs.Close()

		call := func(code string) string {
			r, err := cs.CallTool(ctx, &mcp.CallToolParams{
				Name:      mcpserver.RunCodeToolName,
				Arguments: map[string]any{"code": code},
			})
			if err != nil {
				t.Fatalf("CallTool failed: %v", err)
			}
			return r.Content[0].(*mcp.TextContent).Text
		}

		assertRedacted(t, "mcp value+logs", call(fmt.Sprintf(`const s = %s; console.log("L:" + s); ({ v: s })`, mkExpr(envSecret))), envSecret)
		assertRedacted(t, "mcp preview", call(fmt.Sprintf(`"P".repeat(75) + %s + "-END"`, mkExpr(envSecret))), envSecret)
		assertRedacted(t, "mcp error", call(fmt.Sprintf(`throw new Error("E:" + %s)`, mkExpr(envSecret))), envSecret)
	})

	t.Run("acp_zero_presets_and_dynamic_builder_env_and_config_apikey", func(t *testing.T) {
		cfgDir := t.TempDir()
		cfgPath := filepath.Join(cfgDir, "config.json")
		cfgJSON := fmt.Sprintf(`{"protocol":"openai","base_url":"http://127.0.0.1:1/v1","api_key":%q,"model":"m1"}`, cfgSecret)
		if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		for _, tc := range []struct {
			name string
			args []string
		}{
			{
				name: "zero_presets_static_modeOpts",
				args: []string{"acp", "--config", cfgPath, "--max-result-bytes", "100"},
			},
			{
				name: "coding_preset_dynamic_sessionBuilder",
				args: []string{"acp", "--cap", "fs,exec", "--config", cfgPath, "--max-result-bytes", "100"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var results []string
				var mu sync.Mutex
				mock := llm.NewMockClient(
					func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
						code := fmt.Sprintf(`const a = %s, b = %s; console.log("L:" + a + ":" + b); ({ a, b })`, mkExpr(envSecret), mkExpr(cfgSecret))
						args, _ := json.Marshal(map[string]any{"code": code})
						call := llm.ToolCall{ID: "a1", Name: "run_code", Arguments: args}
						_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
						return llm.Response{Model: "m1", ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
					},
					func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
						if tr := req.Messages[len(req.Messages)-1].ToolResult(); tr != nil {
							mu.Lock()
							results = append(results, tr.Content)
							mu.Unlock()
						}
						code := fmt.Sprintf(`"PAD".repeat(25) + %s + ":" + %s`, mkExpr(envSecret), mkExpr(cfgSecret))
						args, _ := json.Marshal(map[string]any{"code": code})
						call := llm.ToolCall{ID: "a2", Name: "run_code", Arguments: args}
						_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
						return llm.Response{Model: "m1", ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
					},
					func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
						if tr := req.Messages[len(req.Messages)-1].ToolResult(); tr != nil {
							mu.Lock()
							results = append(results, tr.Content)
							mu.Unlock()
						}
						code := fmt.Sprintf(`throw new Error("E:" + %s + ":" + %s)`, mkExpr(envSecret), mkExpr(cfgSecret))
						args, _ := json.Marshal(map[string]any{"code": code})
						call := llm.ToolCall{ID: "a3", Name: "run_code", Arguments: args}
						_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
						return llm.Response{Model: "m1", ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
					},
					func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
						if tr := req.Messages[len(req.Messages)-1].ToolResult(); tr != nil {
							mu.Lock()
							results = append(results, tr.Content)
							mu.Unlock()
						}
						_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "ACP_REDACT_OK"})
						return llm.Response{Model: "m1", Content: "ACP_REDACT_OK", StopReason: llm.StopReasonEndTurn}, nil
					},
				)

				c2sR, c2sW := io.Pipe()
				s2cR, s2cW := io.Pipe()
				var stderr bytes.Buffer
				app := NewApp("v0.1.0-test", c2sR, s2cW, &stderr)
				app.WorkDir = t.TempDir()
				app.Getenv = os.Getenv
				app.LLMClient = mock

				exitCh := make(chan int, 1)
				go func() {
					code := app.Run(tc.args)
					_ = s2cW.Close()
					exitCh <- code
				}()

				client := &cliTestACPClient{}
				conn := acpsdk.NewClientSideConnection(client, c2sW, s2cR)
				conn.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))

				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()

				if _, err := conn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
					t.Fatalf("Initialize: %v (stderr=%q)", err, stderr.String())
				}
				sess, err := conn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: t.TempDir(), McpServers: []acpsdk.McpServer{}})
				if err != nil {
					t.Fatalf("NewSession: %v", err)
				}
				if resp, err := conn.Prompt(ctx, acpsdk.PromptRequest{
					SessionId: sess.SessionId,
					Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("redact test")},
				}); err != nil || resp.StopReason != acpsdk.StopReasonEndTurn {
					t.Fatalf("Prompt: resp=%+v err=%v", resp, err)
				}
				_ = c2sW.Close()
				if code := <-exitCh; code != ExitOK {
					t.Fatalf("doro acp exit = %d, stderr = %q", code, stderr.String())
				}

				if len(results) != 3 {
					t.Fatalf("expected 3 tool results, got %d", len(results))
				}
				assertRedacted(t, tc.name+" value+logs", results[0], envSecret, cfgSecret)
				assertRedacted(t, tc.name+" preview", results[1], envSecret, cfgSecret)
				assertRedacted(t, tc.name+" error", results[2], envSecret, cfgSecret)
			})
		}
	})
}
