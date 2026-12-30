package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/secrets"
)

// TestMain-free subprocess helpers invoked via `go test -run TestACPSubprocessHelper*`
// so real-subprocess ACP stdio and bgproc orphan-reaping tests run deterministically
// on Windows, Linux, and macOS with zero external tool dependencies.
func TestACPSubprocessHelper(t *testing.T) {
	if os.Getenv("DORO_TEST_SLEEPER") == "1" {
		pidFile := os.Getenv("DORO_TEST_PID_FILE")
		if pidFile != "" {
			_ = os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600)
		}
		fmt.Println("SLEEPER_READY")
		time.Sleep(60 * time.Second)
		os.Exit(0)
	}
	if os.Getenv("DORO_TEST_ACP_SUBPROCESS") == "1" {
		rawArgs := os.Getenv("DORO_TEST_ACP_ARGS")
		var args []string
		if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
			fmt.Fprintf(os.Stderr, "bad DORO_TEST_ACP_ARGS: %v\n", err)
			os.Exit(2)
		}
		app := NewApp("v0.1.0-subprocess", os.Stdin, os.Stdout, os.Stderr)
		os.Exit(app.Run(args))
	}
}

type wave3ACPClient struct {
	mu           sync.Mutex
	updates      []acpsdk.SessionNotification
	permReqs     []acpsdk.RequestPermissionRequest
	onPermission func(ctx context.Context, req acpsdk.RequestPermissionRequest) (acpsdk.RequestPermissionResponse, error)
}

var _ acpsdk.Client = (*wave3ACPClient)(nil)

func (c *wave3ACPClient) SessionUpdate(_ context.Context, params acpsdk.SessionNotification) error {
	c.mu.Lock()
	c.updates = append(c.updates, params)
	c.mu.Unlock()
	return nil
}

func (c *wave3ACPClient) RequestPermission(ctx context.Context, req acpsdk.RequestPermissionRequest) (acpsdk.RequestPermissionResponse, error) {
	c.mu.Lock()
	c.permReqs = append(c.permReqs, req)
	fn := c.onPermission
	c.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return acpsdk.RequestPermissionResponse{
		Outcome: acpsdk.RequestPermissionOutcome{
			Selected: &acpsdk.RequestPermissionOutcomeSelected{OptionId: "allow_once"},
		},
	}, nil
}

func (c *wave3ACPClient) CreateElicitation(context.Context, acpsdk.CreateElicitationRequest) (acpsdk.CreateElicitationResponse, error) {
	return acpsdk.CreateElicitationResponse{Decline: &acpsdk.CreateElicitationDecline{Action: "decline"}}, nil
}
func (c *wave3ACPClient) CompleteElicitation(context.Context, acpsdk.CompleteElicitationNotification) error {
	return nil
}
func (c *wave3ACPClient) ReadTextFile(context.Context, acpsdk.ReadTextFileRequest) (acpsdk.ReadTextFileResponse, error) {
	return acpsdk.ReadTextFileResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodFsReadTextFile)
}
func (c *wave3ACPClient) WriteTextFile(context.Context, acpsdk.WriteTextFileRequest) (acpsdk.WriteTextFileResponse, error) {
	return acpsdk.WriteTextFileResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodFsWriteTextFile)
}
func (c *wave3ACPClient) CreateTerminal(context.Context, acpsdk.CreateTerminalRequest) (acpsdk.CreateTerminalResponse, error) {
	return acpsdk.CreateTerminalResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalCreate)
}
func (c *wave3ACPClient) KillTerminal(context.Context, acpsdk.KillTerminalRequest) (acpsdk.KillTerminalResponse, error) {
	return acpsdk.KillTerminalResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalKill)
}
func (c *wave3ACPClient) TerminalOutput(context.Context, acpsdk.TerminalOutputRequest) (acpsdk.TerminalOutputResponse, error) {
	return acpsdk.TerminalOutputResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalOutput)
}
func (c *wave3ACPClient) ReleaseTerminal(context.Context, acpsdk.ReleaseTerminalRequest) (acpsdk.ReleaseTerminalResponse, error) {
	return acpsdk.ReleaseTerminalResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalRelease)
}
func (c *wave3ACPClient) WaitForTerminalExit(context.Context, acpsdk.WaitForTerminalExitRequest) (acpsdk.WaitForTerminalExitResponse, error) {
	return acpsdk.WaitForTerminalExitResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalWaitForExit)
}

func (c *wave3ACPClient) snapshotUpdates() []acpsdk.SessionNotification {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]acpsdk.SessionNotification(nil), c.updates...)
}

func (c *wave3ACPClient) textForSession(sid acpsdk.SessionId) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var b strings.Builder
	for _, n := range c.updates {
		if n.SessionId == sid && n.Update.AgentMessageChunk != nil && n.Update.AgentMessageChunk.Content.Text != nil {
			b.WriteString(n.Update.AgentMessageChunk.Content.Text.Text)
		}
	}
	return b.String()
}

func startWave3CLITestACP(
	t *testing.T,
	args []string,
	env func(string) string,
	workDir string,
	mock llm.Client,
) (*wave3ACPClient, *acpsdk.ClientSideConnection, func() (int, string)) {
	t.Helper()
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	var stderr bytes.Buffer

	app := NewApp("v0.1.0-test", c2sR, s2cW, &stderr)
	app.Getenv = env
	app.WorkDir = workDir
	app.LLMClient = mock

	exitCh := make(chan int, 1)
	go func() {
		code := app.Run(args)
		_ = s2cW.Close()
		exitCh <- code
	}()

	client := &wave3ACPClient{}
	conn := acpsdk.NewClientSideConnection(client, c2sW, s2cR)
	conn.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))

	var stopOnce sync.Once
	var exitCode int
	stop := func() (int, string) {
		stopOnce.Do(func() {
			_ = c2sW.Close()
			_ = s2cR.Close()
			exitCode = <-exitCh
		})
		return exitCode, stderr.String()
	}
	t.Cleanup(func() { _, _ = stop() })
	return client, conn, stop
}

// TestACPWave3_ParallelOpposingRuleProjectsFullIsolation verifies #409 + #410 + #415 (DEV-11):
// two concurrent ACP sessions on projects with opposing AGENTS.md rules and .doro.json
// protected_paths receive completely isolated system prompts, permissions, diffs, and history.
func TestACPWave3_ParallelOpposingRuleProjectsFullIsolation(t *testing.T) {
	parent := t.TempDir()
	launchDir := filepath.Join(parent, "launch")
	projA := filepath.Join(parent, "proj-alpha")
	projB := filepath.Join(parent, "proj-beta")
	for _, d := range []string{launchDir, projA, projB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	if err := os.WriteFile(filepath.Join(projA, "AGENTS.md"), []byte("Rule Alpha: always prefix generated IDs with ALPHA-.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projA, ".doro.json"), []byte(`{"guardrails":{"protected_paths":["*.alpha_secret"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projA, "guard.alpha_secret"), []byte("ALPHA_PRIVATE"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projA, "alpha.go"), []byte("package alpha\nconst ID = \"old\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(projB, "AGENTS.md"), []byte("Rule Beta: always prefix generated IDs with BETA-.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projB, ".doro.json"), []byte(`{"guardrails":{"protected_paths":["*.beta_secret"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projB, "guard.beta_secret"), []byte("BETA_PRIVATE"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projB, "beta.go"), []byte("package beta\nconst ID = \"old\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var sysMu sync.Mutex
	seenSystems := map[string]string{}

	mock := llm.NewMockClient(
		// Prompt A step 1: inspect system prompt, edit alpha.go, try reading forbidden secret.
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			userMsg := req.Messages[len(req.Messages)-1].TextContent()
			sysMu.Lock()
			seenSystems[userMsg] = req.System
			sysMu.Unlock()
			var code, callID string
			if strings.Contains(userMsg, "task-alpha") {
				callID = "call_alpha"
				code = `
					await require("doro/edit").edit("alpha.go", 'const ID = "old"', 'const ID = "ALPHA-1"');
					let secErr = "";
					try { await require("node:fs/promises").readFile("guard.alpha_secret", "utf8"); } catch (e) { secErr = e.message; }
					({ secErr })
				`
			} else {
				callID = "call_beta"
				code = `
					await require("doro/edit").edit("beta.go", 'const ID = "old"', 'const ID = "BETA-2"');
					let secErr = "";
					try { await require("node:fs/promises").readFile("guard.beta_secret", "utf8"); } catch (e) { secErr = e.message; }
					({ secErr })
				`
			}
			rawArgs, _ := json.Marshal(map[string]any{"code": code})
			tc := llm.ToolCall{ID: callID, Name: agent.DefaultToolName, Arguments: rawArgs}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			var res string
			for i := len(req.Messages) - 1; i >= 0; i-- {
				if tr := req.Messages[i].ToolResult(); tr != nil {
					res = tr.Content
					break
				}
			}
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: res})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: res, StopReason: llm.StopReasonEndTurn}, nil
		},
		// Prompt B step 1:
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			userMsg := req.Messages[len(req.Messages)-1].TextContent()
			sysMu.Lock()
			seenSystems[userMsg] = req.System
			sysMu.Unlock()
			code := `
				await require("doro/edit").edit("beta.go", 'const ID = "old"', 'const ID = "BETA-2"');
				let secErr = "";
				try { await require("node:fs/promises").readFile("guard.beta_secret", "utf8"); } catch (e) { secErr = e.message; }
				({ secErr })
			`
			rawArgs, _ := json.Marshal(map[string]any{"code": code})
			tc := llm.ToolCall{ID: "call_beta", Name: agent.DefaultToolName, Arguments: rawArgs}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			var res string
			for i := len(req.Messages) - 1; i >= 0; i-- {
				if tr := req.Messages[i].ToolResult(); tr != nil {
					res = tr.Content
					break
				}
			}
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: res})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: res, StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	client, conn, stop := startWave3CLITestACP(
		t,
		[]string{"acp", "--cap", "fs,exec", "--confine-workdir"},
		emptyEnv,
		launchDir,
		mock,
	)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if _, err := conn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	// Open BOTH sessions concurrently before running prompts!
	sessA, err := conn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: projA, McpServers: []acpsdk.McpServer{}})
	if err != nil {
		t.Fatalf("NewSession A: %v", err)
	}
	sessB, err := conn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: projB, McpServers: []acpsdk.McpServer{}})
	if err != nil {
		t.Fatalf("NewSession B: %v", err)
	}

	if resp, err := conn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sessA.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("task-alpha")},
	}); err != nil || resp.StopReason != acpsdk.StopReasonEndTurn {
		t.Fatalf("Prompt A: resp=%+v err=%v", resp, err)
	}
	if resp, err := conn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sessB.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("task-beta")},
	}); err != nil || resp.StopReason != acpsdk.StopReasonEndTurn {
		t.Fatalf("Prompt B: resp=%+v err=%v", resp, err)
	}

	if code, errOut := stop(); code != ExitOK {
		t.Fatalf("doro acp exit = %d, stderr = %q", code, errOut)
	}

	// Verify opposing AGENTS.md isolation + #57 coding workflow in each session's system prompt!
	sysA := seenSystems["task-alpha"]
	sysB := seenSystems["task-beta"]
	if !strings.Contains(sysA, "ALPHA-") || strings.Contains(sysA, "BETA-") {
		t.Fatalf("session A system prompt cross-contaminated or missing ALPHA-:\n%s", sysA)
	}
	if !strings.Contains(sysB, "BETA-") || strings.Contains(sysB, "ALPHA-") {
		t.Fatalf("session B system prompt cross-contaminated or missing BETA-:\n%s", sysB)
	}
	if !strings.Contains(sysA, "Coding workflow:") || !strings.Contains(sysB, "Coding workflow:") {
		t.Fatalf("expected #57 Coding workflow guidance in ACP dev system prompts")
	}

	// Verify .doro.json protected_paths blocked each project's secret cleanly.
	if gotA := client.textForSession(sessA.SessionId); !strings.Contains(gotA, "*.alpha_secret") || strings.Contains(gotA, "ALPHA_PRIVATE") {
		t.Fatalf("session A failed protected_paths check: %s", gotA)
	}
	if gotB := client.textForSession(sessB.SessionId); !strings.Contains(gotB, "*.beta_secret") || strings.Contains(gotB, "BETA_PRIVATE") {
		t.Fatalf("session B failed protected_paths check: %s", gotB)
	}

	// Verify ACP ToolDiffContent + ToolCallLocation emitted cleanly per session!
	var sawDiffA, sawDiffB bool
	for _, n := range client.snapshotUpdates() {
		upd := n.Update.ToolCallUpdate
		if upd == nil {
			continue
		}
		contents, hasContents := upd.Content.Value()
		_, hasLocs := upd.Locations.Value()
		if !hasContents || !hasLocs {
			continue
		}
		for _, c := range contents {
			if c.Diff == nil {
				continue
			}
			if n.SessionId == sessA.SessionId && strings.HasSuffix(filepath.ToSlash(c.Diff.Path), "/alpha.go") && strings.Contains(c.Diff.NewText, "ALPHA-1") {
				sawDiffA = true
			}
			if n.SessionId == sessB.SessionId && strings.HasSuffix(filepath.ToSlash(c.Diff.Path), "/beta.go") && strings.Contains(c.Diff.NewText, "BETA-2") {
				sawDiffB = true
			}
		}
	}
	if !sawDiffA || !sawDiffB {
		t.Fatalf("expected isolated ACP diffs per session: sawDiffA=%v sawDiffB=%v", sawDiffA, sawDiffB)
	}
}

// TestACPWave3_ApprovalModeFlagAndSecretAskFailClosed verifies --approval mutating
// via CLI flag gates writes without blocking safe local reads, and user.ask({secret:true})
// fails closed with secrets.ErrSecretInputUnavailable.
func TestACPWave3_ApprovalModeFlagAndSecretAskFailClosed(t *testing.T) {
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, "readme.txt"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	code := `
		const fsp = require("node:fs/promises");
		const txt = (await fsp.readFile("readme.txt", "utf8")).trim();
		let writeErr = "", secretErr = "";
		try { await fsp.writeFile("blocked.txt", "no"); } catch (e) { writeErr = e.message; }
		try { await user.ask("token", { secret: true }); } catch (e) { secretErr = e.message; }
		({ txt, writeErr, secretErr })
	`

	client, conn, stop := startWave3CLITestACP(
		t,
		[]string{"acp", "--cap", "fs,exec", "--approval", "mutating"},
		emptyEnv,
		t.TempDir(),
		runSingleTurnCodeClient(code),
	)

	var permCount int
	client.onPermission = func(_ context.Context, req acpsdk.RequestPermissionRequest) (acpsdk.RequestPermissionResponse, error) {
		permCount++
		return acpsdk.RequestPermissionResponse{
			Outcome: acpsdk.RequestPermissionOutcome{
				Selected: &acpsdk.RequestPermissionOutcomeSelected{OptionId: "reject_once"},
			},
		}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if _, err := conn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	sess, err := conn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: wsDir, McpServers: []acpsdk.McpServer{}})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if resp, err := conn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sess.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("verify approval mutating")},
	}); err != nil || resp.StopReason != acpsdk.StopReasonEndTurn {
		t.Fatalf("Prompt: resp=%+v err=%v", resp, err)
	}
	if code, errOut := stop(); code != ExitOK {
		t.Fatalf("doro acp exit = %d, stderr = %q", code, errOut)
	}

	if permCount != 1 {
		t.Fatalf("permCount = %d, want 1 (only fs.write should prompt under --approval mutating; fs.read auto-allows)", permCount)
	}
	if _, statErr := os.Stat(filepath.Join(wsDir, "blocked.txt")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("blocked.txt should not exist after reject_once: statErr=%v", statErr)
	}
	got := client.textForSession(sess.SessionId)
	if !strings.Contains(got, `"txt":"hello"`) || !strings.Contains(got, approval.ErrDenied.Error()) || !strings.Contains(got, secrets.ErrSecretInputUnavailable.Error()) {
		t.Fatalf("unexpected output:\n%s", got)
	}
}

// TestACPWave3_RealSubprocessAbruptDisconnectKillsBGProcZeroOrphans runs a REAL
// OS subprocess executing `doro acp --cap fs,exec`, spawns a long-lived child via
// `exec.start`, abruptly closes stdin (simulating an editor crash), and verifies
// the spawned child process is terminated with 0 orphan processes (#413/#415/DEV-07).
func TestACPWave3_RealSubprocessAbruptDisconnectKillsBGProcZeroOrphans(t *testing.T) {
	wsDir := t.TempDir()
	pidFile := filepath.Join(wsDir, "child.pid")
	testBin, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	// Minimal local OpenAI-compatible mock SSE server for the real subprocess.
	var callNum int
	var srvMu sync.Mutex
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srvMu.Lock()
		callNum++
		n := callNum
		srvMu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		if n == 1 {
			// Launch our own test binary as a deterministic cross-platform sleeper child.
			binJSON, _ := json.Marshal(testBin)
			pidJSON, _ := json.Marshal(pidFile)
			jsCode := fmt.Sprintf(`
				const proc = await exec.start(%s, ["-test.run=^TestACPSubprocessHelper$"], {
					env: { DORO_TEST_SLEEPER: "1", DORO_TEST_PID_FILE: %s }
				});
				await exec.waitReady(proc.id, { pattern: "SLEEPER_READY", timeoutMs: 10000 });
				proc.id
			`, string(binJSON), string(pidJSON))
			argJSON, _ := json.Marshal(map[string]any{"code": jsCode})
			chunk := map[string]any{
				"id":     "chatcmpl-1",
				"object": "chat.completion.chunk",
				"model":  "gpt-test",
				"choices": []map[string]any{{
					"index": 0,
					"delta": map[string]any{
						"role": "assistant",
						"tool_calls": []map[string]any{{
							"index": 0,
							"id":    "tc_bg_1",
							"type":  "function",
							"function": map[string]any{
								"name":      agent.DefaultToolName,
								"arguments": string(argJSON),
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			}
			b, _ := json.Marshal(chunk)
			fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
			if flusher != nil {
				flusher.Flush()
			}
			return
		}

		chunk := map[string]any{
			"id":     "chatcmpl-2",
			"object": "chat.completion.chunk",
			"model":  "gpt-test",
			"choices": []map[string]any{{
				"index": 0,
				"delta": map[string]any{
					"role":    "assistant",
					"content": "bg started",
				},
				"finish_reason": "stop",
			}},
		}
		b, _ := json.Marshal(chunk)
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer mockLLM.Close()

	// Write isolated model config for the subprocess.
	cfgPath := filepath.Join(t.TempDir(), "model.json")
	cfgBody, _ := json.Marshal(map[string]any{
		"protocol": "openai",
		"base_url": mockLLM.URL,
		"model":    "gpt-test",
		"api_key":  "sk-subprocess-test-key-0000",
	})
	if err := os.WriteFile(cfgPath, cfgBody, 0o600); err != nil {
		t.Fatal(err)
	}

	acpArgs, _ := json.Marshal([]string{"acp", "--cap", "fs,exec", "--config", cfgPath, "--allow-nested"})
	cmd := exec.Command(testBin, "-test.run=^TestACPSubprocessHelper$")
	cmd.Env = append(os.Environ(),
		"DORO_TEST_ACP_SUBPROCESS=1",
		"DORO_TEST_ACP_ARGS="+string(acpArgs),
	)
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		t.Fatalf("start ACP subprocess: %v", err)
	}

	client := &wave3ACPClient{}
	conn := acpsdk.NewClientSideConnection(client, stdinPipe, stdoutPipe)
	conn.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if _, err := conn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("subprocess Initialize: %v (stderr=%q)", err, stderrBuf.String())
	}
	sess, err := conn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: wsDir, McpServers: []acpsdk.McpServer{}})
	if err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("subprocess NewSession: %v (stderr=%q)", err, stderrBuf.String())
	}
	resp, err := conn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sess.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("start sleeper")},
	})
	if err != nil || resp.StopReason != acpsdk.StopReasonEndTurn {
		_ = cmd.Process.Kill()
		t.Fatalf("subprocess Prompt: resp=%+v err=%v (stderr=%q)", resp, err, stderrBuf.String())
	}

	// Read spawned child PID and verify it is alive BEFORE disconnect.
	pidRaw, err := os.ReadFile(pidFile)
	if err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("read child.pid: %v (stderr=%q)", err, stderrBuf.String())
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(string(pidRaw)))
	if err != nil || childPID <= 0 {
		_ = cmd.Process.Kill()
		t.Fatalf("invalid child PID %q: %v", string(pidRaw), err)
	}
	t.Cleanup(func() {
		if p, pErr := os.FindProcess(childPID); pErr == nil {
			_ = p.Kill()
		}
	})
	if !isTestProcessAlive(childPID) {
		t.Fatalf("expected child PID %d to be alive before abrupt disconnect", childPID)
	}

	// Simulate abrupt editor disconnect by closing stdin EOF without session/close!
	_ = stdinPipe.Close()

	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	select {
	case waitErr := <-waitDone:
		if waitErr != nil {
			t.Fatalf("doro acp subprocess exited with error after EOF: %v (stderr=%q)", waitErr, stderrBuf.String())
		}
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("doro acp subprocess hung after stdin EOF (stderr=%q)", stderrBuf.String())
	}

	// Poll briefly for OS process table cleanup and assert 0 orphan processes!
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if !isTestProcessAlive(childPID) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("ORPHAN DETECTED: child PID %d is still alive after abrupt ACP subprocess disconnect!", childPID)
}

func isTestProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if runtime.GOOS == "windows" {
		out, err := exec.Command("tasklist", "/FI", fmt.Sprintf("PID eq %d", pid), "/NH").CombinedOutput()
		if err != nil {
			return false
		}
		return strings.Contains(string(out), strconv.Itoa(pid))
	}
	err := exec.Command("kill", "-0", strconv.Itoa(pid)).Run()
	return err == nil
}

// TestACPWave3_PinnedWorkDirResetReapsBGProcAndGen2WakeUsesFreshState verifies
// #113 P1-1 & P1-2: in pinned --workdir mode, session.reset() closes Gen 1's
// WindowState (reaping exec.start children immediately), and Gen 2 wakes with
// a fresh, working WindowState (bgproc + Tracker + diffs).
func TestACPWave3_PinnedWorkDirResetReapsBGProcAndGen2WakeUsesFreshState(t *testing.T) {
	wsDir := t.TempDir()
	pidFile1 := filepath.Join(wsDir, "gen1.pid")
	pidFile2 := filepath.Join(wsDir, "gen2.pid")
	testBin, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	binJSON, _ := json.Marshal(testBin)
	pid1JSON, _ := json.Marshal(pidFile1)
	pid2JSON, _ := json.Marshal(pidFile2)

	codeTurn1 := fmt.Sprintf(`
		const p1 = await exec.start(%s, ["-test.run=^TestACPSubprocessHelper$"], {
			env: { DORO_TEST_SLEEPER: "1", DORO_TEST_PID_FILE: %s }
		});
		await exec.waitReady(p1.id, { pattern: "SLEEPER_READY", timeoutMs: 10000 });
		p1.id
	`, string(binJSON), string(pid1JSON))

	codeTurn2 := fmt.Sprintf(`
		const p2 = await exec.start(%s, ["-test.run=^TestACPSubprocessHelper$"], {
			env: { DORO_TEST_SLEEPER: "1", DORO_TEST_PID_FILE: %s }
		});
		await exec.waitReady(p2.id, { pattern: "SLEEPER_READY", timeoutMs: 10000 });
		await require("node:fs/promises").writeFile("gen2.txt", "from-gen-2\n");
		p2.id
	`, string(binJSON), string(pid2JSON))

	mock := llm.NewMockClient(
		// Turn 1: launch Gen 1 sleeper.
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			rawArgs, _ := json.Marshal(map[string]any{"code": codeTurn1})
			tc := llm.ToolCall{ID: "tc_gen1", Name: agent.DefaultToolName, Arguments: rawArgs}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			var toolOut string
			for i := len(req.Messages) - 1; i >= 0; i-- {
				if tr := req.Messages[i].ToolResult(); tr != nil {
					toolOut = tr.Content
					break
				}
			}
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "GEN1:" + toolOut})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "GEN1:" + toolOut, StopReason: llm.StopReasonEndTurn}, nil
		},
		// Turn 2 (Gen 2): launch Gen 2 sleeper + write gen2.txt!
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			rawArgs, _ := json.Marshal(map[string]any{"code": codeTurn2})
			tc := llm.ToolCall{ID: "tc_gen2", Name: agent.DefaultToolName, Arguments: rawArgs}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			var toolOut string
			for i := len(req.Messages) - 1; i >= 0; i-- {
				if tr := req.Messages[i].ToolResult(); tr != nil {
					toolOut = tr.Content
					break
				}
			}
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "GEN2:" + toolOut})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "GEN2:" + toolOut, StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	// Explicitly pass --workdir to exercise PINNED mode!
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	var stderr bytes.Buffer

	app := NewApp("v0.1.0-test", c2sR, s2cW, &stderr)
	app.Getenv = emptyEnv
	app.WorkDir = wsDir
	app.LLMClient = mock

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	srv, srvCleanup, code := app.buildACPServer(ctx, []string{"--workdir", wsDir, "--cap", "fs,exec"})
	if code != ExitOK || srv == nil {
		t.Fatalf("buildACPServer code=%d stderr=%q", code, stderr.String())
	}
	t.Cleanup(srvCleanup)

	serveDone := make(chan error, 1)
	go func() {
		err := srv.Serve(ctx, c2sR, s2cW)
		_ = s2cW.Close()
		serveDone <- err
	}()
	t.Cleanup(func() {
		_ = c2sW.Close()
		_ = s2cR.Close()
		err := <-serveDone
		_ = err
	})

	client := &wave3ACPClient{}
	conn := acpsdk.NewClientSideConnection(client, c2sW, s2cR)
	conn.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))

	if _, err := conn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	sess, err := conn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: wsDir, McpServers: []acpsdk.McpServer{}})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	// Turn 1 starts Gen 1 bgproc; verify alive, then invoke host.Manager.Reset (VMGeneration 1 -> 2)!
	if resp, err := conn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sess.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("gen1")},
	}); err != nil || resp.StopReason != acpsdk.StopReasonEndTurn {
		t.Fatalf("Turn 1: resp=%+v err=%v", resp, err)
	}
	if got1 := client.textForSession(sess.SessionId); strings.Contains(got1, "runtime_error") {
		t.Fatalf("Turn 1 tool call failed: %s", got1)
	}

	pid1Bytes, err := os.ReadFile(pidFile1)
	if err != nil {
		t.Fatalf("read gen1.pid: %v", err)
	}
	pid1, _ := strconv.Atoi(strings.TrimSpace(string(pid1Bytes)))
	if pid1 <= 0 {
		t.Fatalf("invalid pid1 %q", string(pid1Bytes))
	}
	t.Cleanup(func() {
		if p, e := os.FindProcess(pid1); e == nil {
			_ = p.Kill()
		}
	})
	if !isTestProcessAlive(pid1) {
		t.Fatalf("expected Gen 1 bgproc PID %d to be alive before host Reset", pid1)
	}

	// Reset the pinned-mode session in host.Manager (Gen 1 -> Gen 2): MUST reap Gen 1 bgproc immediately!
	key := host.SessionKey{Namespace: "acp", Name: string(sess.SessionId)}
	snap, err := srv.HostManager().Reset(ctx, key)
	if err != nil || snap.VMGeneration != 2 {
		t.Fatalf("HostManager.Reset: snap=%+v err=%v", snap, err)
	}

	deadline1 := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline1) && isTestProcessAlive(pid1) {
		time.Sleep(100 * time.Millisecond)
	}
	if isTestProcessAlive(pid1) {
		t.Fatalf("pinned-mode host.Manager.Reset leaked Gen 1 bgproc PID %d!", pid1)
	}

	// Turn 2 runs on Gen 2 -> fresh WindowState must allow exec.start + emit ACP diff for gen2.txt!
	if resp, err := conn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sess.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("gen2")},
	}); err != nil || resp.StopReason != acpsdk.StopReasonEndTurn {
		t.Fatalf("Turn 2: resp=%+v err=%v", resp, err)
	}
	if got2 := client.textForSession(sess.SessionId); strings.Contains(got2, "runtime_error") {
		t.Fatalf("Turn 2 tool call failed: %s", got2)
	}

	pid2Bytes, err := os.ReadFile(pidFile2)
	if err != nil {
		t.Fatalf("read gen2.pid: %v", err)
	}
	pid2, _ := strconv.Atoi(strings.TrimSpace(string(pid2Bytes)))
	if pid2 <= 0 {
		t.Fatalf("invalid pid2 %q", string(pid2Bytes))
	}
	t.Cleanup(func() {
		if p, e := os.FindProcess(pid2); e == nil {
			_ = p.Kill()
		}
	})
	if !isTestProcessAlive(pid2) {
		t.Fatalf("expected Gen 2 bgproc PID %d to be alive before session/close", pid2)
	}

	// Verify Gen 2 emitted ACP ToolDiffContent for gen2.txt.
	var sawGen2Diff bool
	for _, n := range client.snapshotUpdates() {
		upd := n.Update.ToolCallUpdate
		if upd == nil || upd.ToolCallId != "tc_gen2" {
			continue
		}
		if contents, ok := upd.Content.Value(); ok {
			for _, c := range contents {
				if c.Diff != nil && strings.HasSuffix(filepath.ToSlash(c.Diff.Path), "/gen2.txt") && strings.Contains(c.Diff.NewText, "from-gen-2") {
					sawGen2Diff = true
				}
			}
		}
	}
	if !sawGen2Diff {
		t.Fatalf("Gen 2 ToolCallUpdate missing ToolDiffContent for gen2.txt")
	}

	// CloseSession must reap Gen 2 bgproc cleanly before server shutdown.
	if _, err := conn.CloseSession(ctx, acpsdk.CloseSessionRequest{SessionId: sess.SessionId}); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	deadline2 := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline2) && isTestProcessAlive(pid2) {
		time.Sleep(100 * time.Millisecond)
	}
	if isTestProcessAlive(pid2) {
		t.Fatalf("CloseSession leaked Gen 2 bgproc PID %d!", pid2)
	}
}

// TestACPWave3_FSOnlyCapsDoesNotSnapshotHostEnv verifies #113 P1-3: --cap fs / fs:read
// without env/exec passes empty InitialEnv so host os.Environ() and dev secrets are
// never snapshotted into WindowState or Vault.
func TestACPWave3_FSOnlyCapsDoesNotSnapshotHostEnv(t *testing.T) {
	wsDir := t.TempDir()
	const hostSecretKey = "DORO_TEST_HOST_DEV_TOKEN_W3ACP"
	const hostSecretVal = "synth-dev-secret-should-not-snapshot-5544"
	t.Setenv(hostSecretKey, hostSecretVal)
	t.Setenv("DORO_TEST_PLAIN_HOST_VAR_W3ACP", "plain-host-val")

	fsOnly := hostcap.HostCaps{FS: hostcap.FSReadWrite}
	opts := normalizeACPApplyOpts(hostcap.ApplyOptions{
		WorkDir:            wsDir,
		ConfineWorkDir:     true,
		ExtraSecretEnvVars: []string{hostSecretKey},
	}, fsOnly)
	ws, err := hostcap.NewWindowState(opts)
	if err != nil {
		t.Fatalf("NewWindowState: %v", err)
	}
	defer func() { _ = ws.CloseResources() }()

	if len(ws.EnvKeys()) != 0 {
		t.Fatalf("expected empty WindowState env for fs-only caps, got keys: %v", ws.EnvKeys())
	}
	if len(ws.HiddenEnvNames()) != 0 {
		t.Fatalf("expected no host secrets seeded into Vault for fs-only caps, got: %v", ws.HiddenEnvNames())
	}
	if _, ok, err := ws.Vault().ResolveForSubprocess(hostSecretKey); err != nil || ok {
		t.Fatalf("fs-only Vault unexpectedly resolved host env secret %s (ok=%v err=%v)", hostSecretKey, ok, err)
	}
}
