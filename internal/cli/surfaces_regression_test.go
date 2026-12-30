package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/tui"
)

func startMockDownstreamMCPServer(t *testing.T, onWrite func()) *httptest.Server {
	t.Helper()
	srv := mcp.NewServer(&mcp.Implementation{Name: "demo", Version: "0.1.0"}, nil)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "write",
		Description: "Mutating demo tool",
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ map[string]any) (*mcp.CallToolResult, map[string]any, error) {
		if onWrite != nil {
			onWrite()
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "written"}},
		}, map[string]any{"ok": true}, nil
	})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	t.Cleanup(ts.Close)
	return ts
}

// TestWindowCLI_PreconnectedMCPPreservesWindowBindingAndConfirmOnTimers verifies:
//   - Finding #4 (7a23dcf99baa): With pre-connected --mcp-server + host caps,
//     cd() and process.env updates propagate through windowBinding to logicalSession
//     (session.status().cwd matches pwd() and survives session.reset()).
//   - Finding #3 (6cd7b5e376e4): With --confirm and pre-connected --mcp-server
//     (without explicit --approval), a background timer firing AFTER the foreground
//     submit finishes still passes through the per-action approval engine and cannot
//     call downstream MCP tools without confirmation.
func TestWindowCLI_PreconnectedMCPPreservesWindowBindingAndConfirmOnTimers(t *testing.T) {
	t.Run("cwd_and_env_survive_reset_with_preconnected_mcp", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Mkdir(filepath.Join(root, "sub"), 0o700); err != nil {
			t.Fatal(err)
		}
		ts := startMockDownstreamMCPServer(t, nil)

		script := strings.Join([]string{
			`cd('sub'); process.env.DORO_TEST_MCP_WIN='kept'; void 0`,
			`[session.status().cwd.replace(/\\/g,'/')===pwd(), pwd().endsWith('/sub')].join('|')`,
			`session.reset()`,
			`[process.env.DORO_TEST_MCP_WIN, pwd().endsWith('/sub'), typeof require('mcp/demo').call].join('|')`,
		}, "\n") + "\n"
		app, stdout, stderr := newTestApp(script, emptyEnv)
		app.WorkDir = root
		rc := app.Run([]string{
			"repl",
			"--trust-mode",
			"--cap", "fs,exec,env",
			"--confine-workdir",
			"--mcp-server", "demo=" + ts.URL,
		})
		if rc != ExitOK {
			t.Fatalf("exit=%d stderr=%s stdout=%s", rc, stderr.String(), stdout.String())
		}
		for _, want := range []string{"true|true", "kept|true|function"} {
			if !strings.Contains(stdout.String(), want) {
				t.Errorf("missing %q in stdout=%q stderr=%q", want, stdout.String(), stderr.String())
			}
		}
	})

	t.Run("confirm_enforces_approval_on_background_timer_mcp_call", func(t *testing.T) {
		root := t.TempDir()
		var writeCalls atomic.Int32
		ts := startMockDownstreamMCPServer(t, func() {
			writeCalls.Add(1)
		})

		// Non-interactive window with --confirm + --mcp-server (and NO explicit --approval):
		// outer JS submits a setTimeout that invokes require("mcp/demo").call("write", {})
		// AFTER the foreground turn ends. Because the window is non-interactive, the
		// --confirm ModeMutating approval engine must deny with ErrNoChannel (0 writes).
		script := strings.Join([]string{
			`globalThis.__bgErr = null; setTimeout(() => { require("mcp/demo").call("write", {}).catch(e => { globalThis.__bgErr = String(e); }); }, 20); "scheduled"`,
			`await new Promise(r => setTimeout(r, 150)); globalThis.__bgErr || "no-error"`,
		}, "\n") + "\n"
		app, stdout, stderr := newTestApp(script, emptyEnv)
		app.WorkDir = root
		rc := app.Run([]string{
			"--no-setup",
			"--trust-mode",
			"--confirm",
			"--cap", "fs",
			"--mcp-server", "demo=" + ts.URL,
		})
		if rc != ExitOK {
			t.Fatalf("exit=%d stderr=%s stdout=%s", rc, stderr.String(), stdout.String())
		}
		if got := writeCalls.Load(); got != 0 {
			t.Fatalf("background timer bypassed --confirm approval and invoked downstream MCP write %d time(s)", got)
		}
		if !strings.Contains(stdout.String(), "approval") && !strings.Contains(stdout.String(), "channel") {
			t.Fatalf("expected approval error recorded on background MCP call; stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
	})

	t.Run("confirm_invokes_action_decider_on_background_timer_with_no_host_caps", func(t *testing.T) {
		root := t.TempDir()
		var writeCalls atomic.Int32
		ts := startMockDownstreamMCPServer(t, func() {
			writeCalls.Add(1)
		})

		var (
			decMu   sync.Mutex
			targets []string
		)
		script := strings.Join([]string{
			`globalThis.__bgRes = null; setTimeout(() => { require("mcp/demo").call("write", {}).then(() => { globalThis.__bgRes = "allowed"; }, e => { globalThis.__bgRes = "denied:" + String(e); }); }, 20); "scheduled"`,
			`await new Promise(r => setTimeout(r, 150)); globalThis.__bgRes || "pending"`,
		}, "\n") + "\n"
		app, stdout, stderr := newTestApp(script, emptyEnv)
		app.WorkDir = root
		app.ActionDecider = approval.DeciderFunc(func(_ context.Context, act approval.Action) (approval.Reply, error) {
			decMu.Lock()
			targets = append(targets, act.Target)
			decMu.Unlock()
			return approval.Reply{Decision: approval.DenyOnce, Reason: "blocked-in-test"}, nil
		})
		// --cap none exercises the resolvedCaps.IsEmpty() path with --confirm + --mcp-server.
		rc := app.Run([]string{
			"--no-setup",
			"--trust-mode",
			"--confirm",
			"--cap", "none",
			"--mcp-server", "demo=" + ts.URL,
		})
		if rc != ExitOK {
			t.Fatalf("exit=%d stderr=%s stdout=%s", rc, stderr.String(), stdout.String())
		}
		if got := writeCalls.Load(); got != 0 {
			t.Fatalf("denied background MCP call executed %d times", got)
		}
		decMu.Lock()
		gotTargets := append([]string(nil), targets...)
		decMu.Unlock()
		if len(gotTargets) == 0 || !strings.Contains(gotTargets[0], "mcp/demo.write") {
			t.Fatalf("expected ActionDecider called for mcp/demo.write, got %v (stdout=%q)", gotTargets, stdout.String())
		}
	})
}

// TestWindowCLI_EmptyCapsSecretVaultSurvivesReset verifies that when resolvedCaps.IsEmpty(),
// session.reset() attaches the new generation's WindowState/Vault so user.ask({secret:true})
// returns a live Vault handle instead of an empty handle from gen 1's closed Vault.
func TestWindowCLI_EmptyCapsSecretVaultSurvivesReset(t *testing.T) {
	root := t.TempDir()
	var (
		resMu       sync.Mutex
		toolResults []string
	)
	mockClient := llm.NewMockClient(
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			rawArgs, _ := json.Marshal(map[string]any{
				"code": `const h = await user.ask("Token?", { secret: true }); "HANDLE:" + h.id`,
			})
			tc := llm.ToolCall{ID: "tc_sec", Name: agent.DefaultToolName, Arguments: rawArgs}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			for i := len(req.Messages) - 1; i >= 0; i-- {
				if tr := req.Messages[i].ToolResult(); tr != nil {
					resMu.Lock()
					toolResults = append(toolResults, tr.Content)
					resMu.Unlock()
					break
				}
			}
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "done"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "done", StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	script := strings.Join([]string{
		`session.reset()`,
		`await doro.ask("collect token")`,
	}, "\n") + "\n"
	app, stdout, stderr := newTestApp(script, emptyEnv)
	app.WorkDir = root
	app.LLMClient = mockClient

	flags := DefaultCommonFlagsForMode(ModeAgent)
	flags.HostCaps = hostcap.HostCaps{}
	eff, err := app.EffectiveConfig(context.Background(), ModeAgent, flags)
	if err != nil {
		t.Fatal(err)
	}

	var readerCalls atomic.Int32
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ed := tui.NewReaderEditor(strings.NewReader(script), stderr, false, nil)
	code := app.runInteractiveWindow(ctx, interactiveWindowOptions{
		Mode:        ModeAgent,
		Common:      flags,
		Effective:   eff,
		HasModel:    true,
		ForcePrompt: true,
		Editor:      ed,
		SecretReader: func(_ context.Context, _ string) (string, error) {
			readerCalls.Add(1)
			return "post-reset-secret-998877", nil
		},
	})
	if code != ExitOK {
		t.Fatalf("exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if readerCalls.Load() != 1 {
		t.Fatalf("SecretReader calls = %d, want 1 (stdout=%q stderr=%q)", readerCalls.Load(), stdout.String(), stderr.String())
	}
	resMu.Lock()
	joined := strings.Join(toolResults, "\n")
	resMu.Unlock()
	if !strings.Contains(joined, "HANDLE:sec_") {
		t.Fatalf("expected live sec_ handle after session.reset() with empty caps, got toolResults=%q stdout=%q", joined, stdout.String())
	}
}

// TestACPSession_PreservesCWDAndEnvAcrossArchiveWake verifies finding #8 (44c07775203d):
// In both pinned (--workdir) and unpinned modes, cd() and process.env mutations propagate
// via windowBinding to host.Manager, survive archive/wake (VMGeneration > 1), and preserve
// original workspace confinement.
func TestACPSession_PreservesCWDAndEnvAcrossArchiveWake(t *testing.T) {
	for _, tc := range []struct {
		name   string
		pinned bool
	}{
		{name: "pinned_workdir", pinned: true},
		{name: "unpinned_workdir", pinned: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			sub := filepath.Join(root, "sub")
			if err := os.MkdirAll(sub, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(`{"where":"root"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(sub, "config.json"), []byte(`{"where":"sub"}`), 0o600); err != nil {
				t.Fatal(err)
			}

			var (
				resMu       sync.Mutex
				toolResults []string
			)
			makeToolTurn := func(callID, code string) func(context.Context, llm.Request, func(llm.Event) error) (llm.Response, error) {
				return func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
					rawArgs, _ := json.Marshal(map[string]any{"code": code})
					tc := llm.ToolCall{ID: callID, Name: agent.DefaultToolName, Arguments: rawArgs}
					_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
					_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
					return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
				}
			}
			captureResultTurn := func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				for i := len(req.Messages) - 1; i >= 0; i-- {
					if tr := req.Messages[i].ToolResult(); tr != nil {
						resMu.Lock()
						toolResults = append(toolResults, tr.Content)
						resMu.Unlock()
						break
					}
				}
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "done"})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
				return llm.Response{Content: "done", StopReason: llm.StopReasonEndTurn}, nil
			}
			readCode := `JSON.stringify({ cfg: JSON.parse(await require("node:fs/promises").readFile("config.json", "utf8")).where, env: process.env.ACP_PERSIST, removed: process.env.ACP_REMOVE === undefined })`
			mockClient := llm.NewMockClient(
				makeToolTurn("tc_1", `require("workspace").cd("sub"); process.env.ACP_PERSIST = "kept"; delete process.env.ACP_REMOVE; "mutated"`),
				captureResultTurn,
				makeToolTurn("tc_2", readCode),
				captureResultTurn,
				makeToolTurn("tc_3", readCode),
				captureResultTurn,
			)

			args := []string{"acp", "--trust-mode", "--cap", "fs,exec,env", "--confine-workdir"}
			if tc.pinned {
				args = append(args, "--workdir", root)
			}
			env := func(k string) string {
				if k == "ACP_REMOVE" {
					return "initial-val"
				}
				return ""
			}

			app, _, stderr := newTestApp("", env)
			app.WorkDir = root
			app.LLMClient = mockClient
			srv, cleanup, code := app.buildACPServer(context.Background(), args[1:])
			if code != 0 || srv == nil {
				t.Fatalf("buildACPServer code=%d stderr=%s", code, stderr.String())
			}
			defer cleanup()

			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			sessResp, err := srv.NewSession(ctx, acpsdk.NewSessionRequest{
				Cwd:        root,
				McpServers: []acpsdk.McpServer{},
			})
			if err != nil {
				t.Fatalf("NewSession: %v", err)
			}

			// Turn 1: cd("sub") + set/unset env.
			if _, err := srv.Prompt(ctx, acpsdk.PromptRequest{
				SessionId: sessResp.SessionId,
				Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("step 1")},
			}); err != nil {
				t.Fatalf("Prompt 1: %v", err)
			}

			// Verify host.Manager recorded sub CWD before archive.
			key := host.SessionKey{Namespace: "acp", Name: string(sessResp.SessionId)}
			st, err := srv.HostManager().SessionControl(key).Status()
			if err != nil {
				t.Fatalf("Status: %v", err)
			}
			if !strings.HasSuffix(filepath.ToSlash(st.CWD), "/sub") {
				t.Fatalf("logical session CWD before archive = %q, want suffix /sub", st.CWD)
			}

			// Archive the session (simulating idle archive / eviction).
			if _, err := srv.HostManager().Archive(ctx, key, host.ArchiveReasonManual); err != nil {
				t.Fatalf("Archive: %v", err)
			}

			// Turn 2: wake session (WakeTwoBeat re-attaches VMGeneration=2).
			if _, err := srv.Prompt(ctx, acpsdk.PromptRequest{
				SessionId: sessResp.SessionId,
				Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("step 2")},
			}); err != nil {
				t.Fatalf("Prompt 2: %v", err)
			}
			// Turn 3: execute readCode inside woken VMGeneration=2.
			if _, err := srv.Prompt(ctx, acpsdk.PromptRequest{
				SessionId: sessResp.SessionId,
				Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("step 3")},
			}); err != nil {
				t.Fatalf("Prompt 3: %v", err)
			}

			resMu.Lock()
			results := append([]string(nil), toolResults...)
			resMu.Unlock()
			var decodedResult string
			for _, raw := range results {
				var env struct {
					Result string `json:"result"`
				}
				if err := json.Unmarshal([]byte(raw), &env); err == nil && strings.Contains(env.Result, `"cfg"`) {
					decodedResult = env.Result
				}
			}
			if !strings.Contains(decodedResult, `"cfg":"sub"`) {
				t.Fatalf("woken ACP session lost cd('sub') and read wrong config.json! decoded=%q all=%v", decodedResult, results)
			}
			if !strings.Contains(decodedResult, `"env":"kept"`) {
				t.Fatalf("woken ACP session lost process.env.ACP_PERSIST! decoded=%q all=%v", decodedResult, results)
			}
			if !strings.Contains(decodedResult, `"removed":true`) {
				t.Fatalf("woken ACP session lost delete process.env.ACP_REMOVE! decoded=%q all=%v", decodedResult, results)
			}
		})
	}
}

// TestACPSession_PinnedSymlinkWorkdirSurvivesRetargetAcrossArchiveWake verifies Round-2
// finding #3 (00621706b52c): When --workdir points to a symlink `current -> A`,
// retargeting `current -> B` before archive/wake must NOT switch the woken VM to B.
func TestACPSession_PinnedSymlinkWorkdirSurvivesRetargetAcrossArchiveWake(t *testing.T) {
	base := t.TempDir()
	dirA := filepath.Join(base, "A")
	dirB := filepath.Join(base, "B")
	for _, d := range []struct {
		path string
		tag  string
	}{
		{dirA, "from-A"},
		{dirB, "from-B"},
	} {
		if err := os.MkdirAll(d.path, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d.path, "tag.txt"), []byte(d.tag), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(base, "current")
	if err := os.Symlink(dirA, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	var (
		resMu       sync.Mutex
		toolResults []string
	)
	makeToolTurn := func(callID, code string) func(context.Context, llm.Request, func(llm.Event) error) (llm.Response, error) {
		return func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			rawArgs, _ := json.Marshal(map[string]any{"code": code})
			tc := llm.ToolCall{ID: callID, Name: agent.DefaultToolName, Arguments: rawArgs}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		}
	}
	captureResultTurn := func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		for i := len(req.Messages) - 1; i >= 0; i-- {
			if tr := req.Messages[i].ToolResult(); tr != nil {
				resMu.Lock()
				toolResults = append(toolResults, tr.Content)
				resMu.Unlock()
				break
			}
		}
		_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "done"})
		_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
		return llm.Response{Content: "done", StopReason: llm.StopReasonEndTurn}, nil
	}
	readTag := `await require("node:fs/promises").readFile("tag.txt", "utf8")`
	mockClient := llm.NewMockClient(
		makeToolTurn("tc_1", readTag),
		captureResultTurn,
		makeToolTurn("tc_2", readTag),
		captureResultTurn,
		makeToolTurn("tc_3", readTag),
		captureResultTurn,
	)

	app, _, stderr := newTestApp("", emptyEnv)
	app.WorkDir = base
	app.LLMClient = mockClient
	srv, cleanup, code := app.buildACPServer(context.Background(), []string{
		"--workdir", link,
		"--confine-workdir",
		"--trust-mode",
		"--cap", "fs",
	})
	if code != 0 || srv == nil {
		t.Fatalf("buildACPServer code=%d stderr=%s", code, stderr.String())
	}
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	sessResp, err := srv.NewSession(ctx, acpsdk.NewSessionRequest{
		Cwd:        link,
		McpServers: []acpsdk.McpServer{},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if _, err := srv.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sessResp.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("read before retarget")},
	}); err != nil {
		t.Fatalf("Prompt 1: %v", err)
	}

	// Retarget the symlink `current` from A to B BEFORE archive and wake!
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dirB, link); err != nil {
		t.Fatal(err)
	}

	key := host.SessionKey{Namespace: "acp", Name: string(sessResp.SessionId)}
	if _, err := srv.HostManager().Archive(ctx, key, host.ArchiveReasonManual); err != nil {
		t.Fatalf("Archive: %v", err)
	}
	// Turn 2 hits WakeTwoBeat; Turn 3 reads tag.txt in woken VMGeneration=2.
	if _, err := srv.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sessResp.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("wake")},
	}); err != nil {
		t.Fatalf("Prompt 2: %v", err)
	}
	if _, err := srv.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sessResp.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("read after wake")},
	}); err != nil {
		t.Fatalf("Prompt 3: %v", err)
	}

	resMu.Lock()
	results := append([]string(nil), toolResults...)
	resMu.Unlock()
	joined := strings.Join(results, "\n")
	if strings.Contains(joined, "from-B") {
		t.Fatalf("woken ACP VM switched to retargeted symlink B! toolResults:\n%s", joined)
	}
	if strings.Count(joined, "from-A") < 2 {
		t.Fatalf("expected both pre-archive and post-wake reads from pinned A, got:\n%s", joined)
	}
}
