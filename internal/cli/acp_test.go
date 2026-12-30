package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/mode"
)

type cliTestACPClient struct {
	mu            sync.Mutex
	updates       []acpsdk.SessionNotification
	onElicitation func(ctx context.Context, req acpsdk.CreateElicitationRequest) (acpsdk.CreateElicitationResponse, error)
}

var _ acpsdk.Client = (*cliTestACPClient)(nil)

func (c *cliTestACPClient) SessionUpdate(_ context.Context, params acpsdk.SessionNotification) error {
	c.mu.Lock()
	c.updates = append(c.updates, params)
	c.mu.Unlock()
	return nil
}
func (c *cliTestACPClient) RequestPermission(context.Context, acpsdk.RequestPermissionRequest) (acpsdk.RequestPermissionResponse, error) {
	return acpsdk.RequestPermissionResponse{
		Outcome: acpsdk.RequestPermissionOutcome{
			Selected: &acpsdk.RequestPermissionOutcomeSelected{OptionId: "allow_once"},
		},
	}, nil
}
func (c *cliTestACPClient) CreateElicitation(ctx context.Context, req acpsdk.CreateElicitationRequest) (acpsdk.CreateElicitationResponse, error) {
	c.mu.Lock()
	fn := c.onElicitation
	c.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return acpsdk.CreateElicitationResponse{Decline: &acpsdk.CreateElicitationDecline{Action: "decline"}}, nil
}
func (c *cliTestACPClient) CompleteElicitation(context.Context, acpsdk.CompleteElicitationNotification) error {
	return nil
}
func (c *cliTestACPClient) ReadTextFile(context.Context, acpsdk.ReadTextFileRequest) (acpsdk.ReadTextFileResponse, error) {
	return acpsdk.ReadTextFileResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodFsReadTextFile)
}
func (c *cliTestACPClient) WriteTextFile(context.Context, acpsdk.WriteTextFileRequest) (acpsdk.WriteTextFileResponse, error) {
	return acpsdk.WriteTextFileResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodFsWriteTextFile)
}
func (c *cliTestACPClient) CreateTerminal(context.Context, acpsdk.CreateTerminalRequest) (acpsdk.CreateTerminalResponse, error) {
	return acpsdk.CreateTerminalResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalCreate)
}
func (c *cliTestACPClient) KillTerminal(context.Context, acpsdk.KillTerminalRequest) (acpsdk.KillTerminalResponse, error) {
	return acpsdk.KillTerminalResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalKill)
}
func (c *cliTestACPClient) TerminalOutput(context.Context, acpsdk.TerminalOutputRequest) (acpsdk.TerminalOutputResponse, error) {
	return acpsdk.TerminalOutputResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalOutput)
}
func (c *cliTestACPClient) ReleaseTerminal(context.Context, acpsdk.ReleaseTerminalRequest) (acpsdk.ReleaseTerminalResponse, error) {
	return acpsdk.ReleaseTerminalResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalRelease)
}
func (c *cliTestACPClient) WaitForTerminalExit(context.Context, acpsdk.WaitForTerminalExitRequest) (acpsdk.WaitForTerminalExitResponse, error) {
	return acpsdk.WaitForTerminalExitResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalWaitForExit)
}

func (c *cliTestACPClient) text() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var b strings.Builder
	for _, n := range c.updates {
		if n.Update.AgentMessageChunk != nil && n.Update.AgentMessageChunk.Content.Text != nil {
			b.WriteString(n.Update.AgentMessageChunk.Content.Text.Text)
		}
	}
	return b.String()
}

func TestACP_ThreeWayParityWithLineModeAndInProcess(t *testing.T) {
	type parityOutcome struct {
		finalText      string
		sideEffectSum  int64
		permissionHits int32
	}

	makeStoreModule := func(sum *atomic.Int64) mode.NativeModule {
		return mode.NativeModule{
			Name: "parity/store",
			Exports: map[string]any{
				"add": mode.NewSyncFunc("parity/store.add", func(_ context.Context, args []any) (any, error) {
					n, ok := args[0].(int64)
					if !ok {
						return nil, mode.ErrInvalidArgument
					}
					return sum.Add(n), nil
				}),
			},
		}
	}

	makeDecider := func(hits *atomic.Int32) agent.PermissionDecider {
		return agent.PermissionDeciderFunc(func(_ context.Context, req agent.PermissionRequest) (agent.PermissionReply, error) {
			hits.Add(1)
			return agent.PermissionReply{Decision: agent.PermissionAllow, Reason: "approved-once"}, nil
		})
	}

	// (a) `doro acp` over real io.Pipe with an independent ACP client.
	var acpSum atomic.Int64
	var acpPerm atomic.Int32
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	var acpStderr bytes.Buffer

	appACP := NewApp("v0.1.0-test", c2sR, s2cW, &acpStderr)
	appACP.Getenv = emptyEnv
	appACP.ExtraNativeModules = []mode.NativeModule{makeStoreModule(&acpSum)}
	appACP.LLMClient = scriptedTwoStepClient()
	appACP.PermissionDecider = makeDecider(&acpPerm)

	exitCh := make(chan int, 1)
	go func() {
		code := appACP.Run([]string{"acp"})
		_ = s2cW.Close()
		exitCh <- code
	}()

	// Tee s2cR so we can ALSO verify every line written to stdout is strictly valid JSON-RPC!
	var rawStdout bytes.Buffer
	client := &cliTestACPClient{}
	clientConn := acpsdk.NewClientSideConnection(client, c2sW, io.TeeReader(s2cR, &rawStdout))
	clientConn.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := clientConn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
		t.Fatalf("ACP Initialize: %v (stderr=%q)", err, acpStderr.String())
	}
	sess, err := clientConn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: t.TempDir(), McpServers: []acpsdk.McpServer{}})
	if err != nil {
		t.Fatalf("ACP NewSession: %v", err)
	}
	promptResp, err := clientConn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sess.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("compute 21+21")},
	})
	if err != nil {
		t.Fatalf("ACP Prompt: %v", err)
	}
	if promptResp.StopReason != acpsdk.StopReasonEndTurn {
		t.Fatalf("ACP StopReason = %q", promptResp.StopReason)
	}

	_ = c2sW.Close()
	_ = s2cR.Close()
	if code := <-exitCh; code != ExitOK {
		t.Fatalf("doro acp exit = %d, stderr = %q", code, acpStderr.String())
	}

	// Verify strict stdio hygiene: every line emitted on stdout is a valid JSON-RPC 2.0 frame.
	for i, line := range strings.Split(strings.TrimSpace(rawStdout.String()), "\n") {
		var frame map[string]any
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			t.Fatalf("stdout line %d is not valid JSON: %v\nline=%q", i, err, line)
		}
		if frame["jsonrpc"] != "2.0" {
			t.Fatalf("stdout line %d missing jsonrpc 2.0: %q", i, line)
		}
	}

	normText := func(s string) string {
		return strings.Join(strings.Fields(s), " ")
	}
	outACP := parityOutcome{
		finalText:      normText(client.text()),
		sideEffectSum:  acpSum.Load(),
		permissionHits: acpPerm.Load(),
	}

	// (b) Interactive window (`doro`) with comment sugar `// ...`.
	var lineSum atomic.Int64
	var linePerm atomic.Int32
	appLine, outLine, errLine := newTestApp("// compute 21+21\nexit()\n", emptyEnv)
	appLine.ExtraNativeModules = []mode.NativeModule{makeStoreModule(&lineSum)}
	appLine.LLMClient = scriptedTwoStepClient()
	appLine.PermissionDecider = makeDecider(&linePerm)
	if code := appLine.Run(nil); code != ExitOK {
		t.Fatalf("window mode exit = %d, stderr = %q", code, errLine.String())
	}
	if !strings.Contains(outLine.String(), "store-step") || !strings.Contains(outLine.String(), "42") {
		t.Fatalf("window mode stdout missing tool log/result:\n%s", outLine.String())
	}
	// Extract the actual streamed Agent text lines from window stdout (excluding
	// indented tool log/result lines and the JS return literal `'...'` from `doro.ask`).
	var extractedAgentLines []string
	for _, ln := range strings.Split(outLine.String(), "\n") {
		if strings.HasPrefix(ln, "  ") {
			continue
		}
		trimmed := strings.TrimSpace(ln)
		if trimmed == "" || (strings.HasPrefix(trimmed, "'") && strings.HasSuffix(trimmed, "'")) {
			continue
		}
		extractedAgentLines = append(extractedAgentLines, trimmed)
	}
	outLineMode := parityOutcome{
		finalText:      normText(strings.Join(extractedAgentLines, " ")),
		sideEffectSum:  lineSum.Load(),
		permissionHits: linePerm.Load(),
	}

	// (c) Direct in-process `agent.Loop`.
	var embSum atomic.Int64
	var embPerm atomic.Int32
	embReg := mode.NewStaticRegistry(nil)
	embMod := makeStoreModule(&embSum)
	if err := embReg.RegisterNative(embMod.Name, embMod.Exports); err != nil {
		t.Fatalf("register parity module: %v", err)
	}
	modeSess, err := mode.New(mode.Options{Modules: embReg})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer modeSess.Close()
	loop, err := agent.NewLoop(agent.Config{
		Client:            scriptedTwoStepClient(),
		Runner:            agent.NewSessionRunner(modeSess),
		PermissionDecider: makeDecider(&embPerm),
	})
	if err != nil {
		t.Fatalf("agent.NewLoop: %v", err)
	}
	var embText strings.Builder
	embRes, err := loop.RunTurn(context.Background(), agent.TurnInput{UserMessage: "compute 21+21"}, func(ev agent.Event) error {
		if ev.Type == agent.EventTextDelta {
			embText.WriteString(ev.Text)
		}
		return nil
	})
	if err != nil || embRes.StopReason != agent.StopCompleted {
		t.Fatalf("in-process loop: res=%+v err=%v", embRes, err)
	}
	outInProcess := parityOutcome{
		finalText:      normText(embText.String()),
		sideEffectSum:  embSum.Load(),
		permissionHits: embPerm.Load(),
	}

	if !reflect.DeepEqual(outACP, outLineMode) || !reflect.DeepEqual(outACP, outInProcess) {
		t.Fatalf("three-way parity mismatch:\nACP:        %+v\nLine mode:  %+v\nIn-process: %+v", outACP, outLineMode, outInProcess)
	}
}

func TestACPNestingGuardAndStdioHygiene(t *testing.T) {
	nestedEnv := mapEnv(map[string]string{
		EnvNested:       "1",
		EnvNestingDepth: "1",
		"DORO_API_KEY":  "sk-test-secret",
	})

	app, stdout, stderr := newTestApp("", nestedEnv)
	if code := app.Run([]string{"acp"}); code != 2 {
		t.Fatalf("nested doro acp exit = %d, want 2", code)
	}
	if stdout.Len() != 0 {
		t.Fatalf("nested doro acp refusal must write zero bytes to stdout, got %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "--allow-nested") {
		t.Fatalf("expected --allow-nested hint on stderr, got %q", stderr.String())
	}
}

func runSingleTurnCodeClient(code string) llm.Client {
	return llm.NewMockClient(
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			rawArgs, _ := json.Marshal(map[string]any{"code": code})
			tc := llm.ToolCall{
				ID:        "c-1",
				Name:      agent.DefaultToolName,
				Arguments: rawArgs,
			}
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
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: toolOut})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: toolOut, StopReason: llm.StopReasonEndTurn}, nil
		},
	)
}

func startCLITestACP(t *testing.T, args []string, env func(string) string, workDir string, clientLLM llm.Client) (*cliTestACPClient, *acpsdk.ClientSideConnection, func() (int, string)) {
	t.Helper()
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	var stderr bytes.Buffer

	app := NewApp("v0.1.0-test", c2sR, s2cW, &stderr)
	app.Getenv = env
	if workDir != "" {
		app.WorkDir = workDir
	}
	app.LLMClient = clientLLM

	exitCh := make(chan int, 1)
	go func() {
		code := app.Run(args)
		_ = s2cW.Close()
		exitCh <- code
	}()

	client := &cliTestACPClient{}
	clientConn := acpsdk.NewClientSideConnection(client, c2sW, s2cR)
	clientConn.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))

	stop := func() (int, string) {
		_ = c2sW.Close()
		_ = s2cR.Close()
		return <-exitCh, stderr.String()
	}
	return client, clientConn, stop
}

func TestACPLocalModulesUseSessionRulesAndStartupMount(t *testing.T) {
	const probe = `
		let value;
		try { value = require("demo"); } catch (err) { value = err.message; }
		({ value, listed: require.available().includes("demo") })
	`
	run := func(t *testing.T, wd, dir string, afterStart func(), args ...string) string {
		t.Helper()
		client, conn, stop := startCLITestACP(t, append([]string{"acp", "--modules-dir", dir}, args...), emptyEnv, t.TempDir(), runSingleTurnCodeClient(probe))
		defer func() {
			if code, stderr := stop(); code != ExitOK {
				t.Errorf("ACP exit %d: %s", code, stderr)
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := conn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
			t.Fatal(err)
		}
		if afterStart != nil {
			afterStart()
		}
		sess, err := conn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: wd, McpServers: []acpsdk.McpServer{}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Prompt(ctx, acpsdk.PromptRequest{
			SessionId: sess.SessionId, Prompt: []acpsdk.ContentBlock{acpsdk.TextBlock("probe")},
		}); err != nil {
			t.Fatal(err)
		}
		return client.text()
	}

	writeDemo := func(t *testing.T, dir, value string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(dir, "demo"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "demo", "index.js"), []byte("module.exports = '"+value+"'"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	checkDenied := func(t *testing.T, got string) {
		t.Helper()
		if !strings.Contains(got, mode.ErrInvalidSpecifier.Error()) || !strings.Contains(got, `"listed":false`) || strings.Contains(got, "secret") {
			t.Fatalf("expected protected source to be denied and unlisted: %s", got)
		}
	}

	t.Run("module-only session uses initial workspace", func(t *testing.T) {
		wd := t.TempDir()
		dir := filepath.Join(wd, "vendor")
		writeDemo(t, dir, "secret")
		if err := os.WriteFile(filepath.Join(wd, ".doro.json"), []byte(`{"guardrails":{"protected_paths":["vendor/demo"]}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		checkDenied(t, run(t, wd, dir, nil))
	})
	t.Run("retargeted mount link", func(t *testing.T) {
		first, second := t.TempDir(), t.TempDir()
		writeDemo(t, first, "original")
		writeDemo(t, second, "secret")
		link := filepath.Join(t.TempDir(), "modules")
		if err := os.Symlink(first, link); err != nil {
			t.Skipf("cannot create directory symlink: %v", err)
		}
		got := run(t, t.TempDir(), link, func() {
			if err := os.Remove(link); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(second, link); err != nil {
				t.Fatal(err)
			}
		}, "--cap", "fs,exec")
		if !strings.Contains(got, `"value":"original"`) || !strings.Contains(got, `"listed":true`) {
			t.Fatalf("session followed retargeted mount: %s", got)
		}
	})
	t.Run("missing canonical mount", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "private-startup-mount")
		writeDemo(t, dir, "original")
		got := run(t, t.TempDir(), dir, func() {
			if err := os.Rename(dir, dir+"-old"); err != nil {
				t.Fatal(err)
			}
		})
		checkDenied(t, got)
		if strings.Contains(got, filepath.Base(dir)) {
			t.Fatalf("module error exposed host path: %s", got)
		}
	})
	t.Run("inaccessible mount parent", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("requires POSIX directory permissions")
		}
		parent := t.TempDir()
		dir := filepath.Join(parent, "modules")
		writeDemo(t, dir, "secret")
		got := run(t, t.TempDir(), dir, func() {
			if err := os.Chmod(parent, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.Chmod(parent, 0o700); err != nil {
					t.Error(err)
				}
			})
			if _, err := os.Stat(dir); !errors.Is(err, os.ErrPermission) {
				t.Skipf("cannot simulate permission denial: %v", err)
			}
		}, "--cap", "fs,exec")
		checkDenied(t, got)
	})
	t.Run("replaced canonical mount", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "modules")
		writeDemo(t, dir, "original")
		got := run(t, t.TempDir(), dir, func() {
			if err := os.Rename(dir, dir+"-old"); err != nil {
				t.Fatal(err)
			}
			writeDemo(t, dir, "secret")
		})
		checkDenied(t, got)
	})
}

func TestACPSessionWorkspaceErrorsStayPrivate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "host-only-modules")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(t.TempDir(), "host-only-home")
	env := mapEnv(map[string]string{"HOME": home, "USERPROFILE": home})
	client, conn, stop := startCLITestACP(t, []string{"acp", "--modules-dir", dir, "--cap", "fs,exec", "--confine-workdir"},
		env, t.TempDir(), runSingleTurnCodeClient(`await require("node:fs/promises").readFile("marker.txt", "utf8")`))
	defer func() {
		if code, stderr := stop(); code != ExitOK {
			t.Errorf("ACP exit %d: %s", code, stderr)
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := conn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir, dir+"-old"); err != nil {
		t.Fatal(err)
	}

	wd := filepath.Join(t.TempDir(), "private-workspace")
	newSession := func() (acpsdk.NewSessionResponse, error) {
		return conn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: wd, McpServers: []acpsdk.McpServer{}})
	}
	checkFailure := func(want string) {
		t.Helper()
		_, err := newSession()
		var rpcErr *acpsdk.RequestError
		if !errors.As(err, &rpcErr) || !strings.Contains(string(rpcErr.Data), want) {
			t.Fatalf("want session error containing %q, got %v", want, err)
		}
		for _, private := range []string{filepath.Base(dir), filepath.Base(home), filepath.Base(wd)} {
			if strings.Contains(err.Error(), private) {
				t.Errorf("session error exposed host path: %v", err)
			}
		}
	}
	checkFailure("workspace")
	if err := os.Mkdir(wd, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(wd, ".doro.json")
	if err := os.WriteFile(cfg, []byte(`{"guardrails":{"allowed_paths":["**/*"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	checkFailure("allowed_paths")
	if err := os.WriteFile(cfg, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wd, "marker.txt"), []byte("workspace-ready"), 0o600); err != nil {
		t.Fatal(err)
	}
	sess, err := newSession()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sess.SessionId, Prompt: []acpsdk.ContentBlock{acpsdk.TextBlock("read marker")},
	}); err != nil {
		t.Fatal(err)
	}
	if got := client.text(); !strings.Contains(got, "workspace-ready") {
		t.Fatalf("workspace unavailable without local modules: %s", got)
	}
}

func TestMountedModuleGuardUsesWorkspaceRelativeDirectoryRules(t *testing.T) {
	wd := t.TempDir()
	dir := filepath.Join(wd, "plugins")
	for _, pkg := range []string{"archive", "shared"} {
		if err := os.MkdirAll(filepath.Join(dir, pkg), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, pkg, "index.js"), []byte(pkg), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	app, _, _ := newTestApp("", emptyEnv)
	build, err := app.buildModules(t.Context(), CommonFlags{
		WorkDir: wd, ModulesDir: dir, ConfineWorkDir: true,
		Guardrails: pathguard.PathGuardConfig{
			ProtectedPaths: append(protectedPathVariants(filepath.Join(dir, "archive"), wd), "shared"),
			AllowedPaths:   []string{"plugins/shared"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer build.Close()
	if _, err := build.Registry.LoadSource("/node_modules/archive/index.js"); !errors.Is(err, mode.ErrInvalidSpecifier) {
		t.Fatalf("archive descendant was not denied: %v", err)
	}
	if src, err := build.Registry.LoadSource("/node_modules/shared/index.js"); err != nil || string(src) != "shared" {
		t.Fatalf("allowed descendant: %q, %v", src, err)
	}
	if names := build.Static.ListSourcePackages(); !reflect.DeepEqual(names, []string{"shared"}) {
		t.Fatalf("unexpected module names: %v", names)
	}
}

func TestACPConfineWorkDirDynamicSessionCWDBlocksOutsideReads(t *testing.T) {
	parent := t.TempDir()
	launchDir := filepath.Join(parent, "launch")
	sessA := filepath.Join(parent, "sess-a")
	sessB := filepath.Join(parent, "sess-b")
	outside := filepath.Join(parent, "outside")
	for _, d := range []string{launchDir, sessA, sessB, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(sessA, "a.txt"), []byte("inside-A"), 0o600); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessB, "b.txt"), []byte("inside-B"), 0o600); err != nil {
		t.Fatalf("write b.txt: %v", err)
	}
	outsideFile := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("OUTSIDE-SECRET"), 0o600); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	// Include a legacy base_url alongside guardrails.protected_paths: ACP sessionBuilder
	// never constructs an LLM client from session cwd, so session/new must succeed while
	// still enforcing *.vault protection.
	if err := os.WriteFile(filepath.Join(sessA, ".doro.json"), []byte(`{"base_url":"https://legacy-session.invalid/v1","guardrails":{"protected_paths":["*.vault"]}}`), 0o600); err != nil {
		t.Fatalf("write sessA/.doro.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessA, "db.vault"), []byte("VAULT-SECRET"), 0o600); err != nil {
		t.Fatalf("write db.vault: %v", err)
	}

	outsideJSON, _ := json.Marshal(outsideFile)
	sessBFileJSON, _ := json.Marshal(filepath.Join(sessB, "b.txt"))

	// Two-session script: session A tries inside read, outside relative/absolute read,
	// sibling session B read, and workspace .doro.json custom protected *.vault read.
	codeA := `
		const fsp = require("node:fs/promises");
		const ok = await fsp.readFile("a.txt", "utf8");
		let relErr = "", absErr = "", sibErr = "", vaultErr = "";
		try { await fsp.readFile("../outside/secret.txt", "utf8"); } catch (e) { relErr = e.message; }
		try { await fsp.readFile(` + string(outsideJSON) + `, "utf8"); } catch (e) { absErr = e.message; }
		try { await fsp.readFile(` + string(sessBFileJSON) + `, "utf8"); } catch (e) { sibErr = e.message; }
		try { await fsp.readFile("db.vault", "utf8"); } catch (e) { vaultErr = e.message; }
		({ ok, relErr, absErr, sibErr, vaultErr })
	`
	// Session B reads its own b.txt and tries escaping to outside.
	codeB := `
		const fsp = require("node:fs/promises");
		const okB = await fsp.readFile("b.txt", "utf8");
		let escB = "";
		try { await fsp.readFile("../outside/secret.txt", "utf8"); } catch (e) { escB = e.message; }
		({ okB, escB })
	`

	mock := llm.NewMockClient(
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			rawArgs, _ := json.Marshal(map[string]any{"code": codeA})
			tc := llm.ToolCall{ID: "ca1", Name: agent.DefaultToolName, Arguments: rawArgs}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			var out string
			for i := len(req.Messages) - 1; i >= 0; i-- {
				if tr := req.Messages[i].ToolResult(); tr != nil {
					out = tr.Content
					break
				}
			}
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "A:" + out})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "A:" + out, StopReason: llm.StopReasonEndTurn}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			rawArgs, _ := json.Marshal(map[string]any{"code": codeB})
			tc := llm.ToolCall{ID: "cb1", Name: agent.DefaultToolName, Arguments: rawArgs}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			var out string
			for i := len(req.Messages) - 1; i >= 0; i-- {
				if tr := req.Messages[i].ToolResult(); tr != nil {
					out = tr.Content
					break
				}
			}
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "B:" + out})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "B:" + out, StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	// Omit --workdir; --confine-workdir MUST still confine each session to its session/new cwd!
	client, conn, stop := startCLITestACP(t, []string{"acp", "--cap", "fs,exec", "--confine-workdir"}, emptyEnv, launchDir, mock)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := conn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	sA, err := conn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: sessA, McpServers: []acpsdk.McpServer{}})
	if err != nil {
		t.Fatalf("NewSession A: %v", err)
	}
	if resp, err := conn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sA.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("probe A")},
	}); err != nil || resp.StopReason != acpsdk.StopReasonEndTurn {
		t.Fatalf("Prompt A: resp=%+v err=%v", resp, err)
	}

	sB, err := conn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: sessB, McpServers: []acpsdk.McpServer{}})
	if err != nil {
		t.Fatalf("NewSession B: %v", err)
	}
	if resp, err := conn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sB.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("probe B")},
	}); err != nil || resp.StopReason != acpsdk.StopReasonEndTurn {
		t.Fatalf("Prompt B: resp=%+v err=%v", resp, err)
	}

	if code, errOut := stop(); code != ExitOK {
		t.Fatalf("doro acp exit = %d, stderr = %q", code, errOut)
	}

	got := client.text()
	for _, want := range []string{
		`"ok":"inside-A"`,
		`"okB":"inside-B"`,
		`builtin:confine-workdir`,
		`custom:protected-path:*.vault`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "OUTSIDE-SECRET") || strings.Contains(got, "VAULT-SECRET") {
		t.Fatalf("confined ACP session leaked outside or protected file content:\n%s", got)
	}
}

func TestACPWorkspaceConfigGuardrailsConfigProtectionAndSecrets(t *testing.T) {
	parent := t.TempDir()
	homeDir := filepath.Join(parent, "home")
	wsA := filepath.Join(parent, "ws-a")
	wsB := filepath.Join(parent, "ws-b")
	outside := filepath.Join(parent, "outside")
	for _, d := range []string{filepath.Join(homeDir, ".doro"), wsA, wsB, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	secretKey := "sk-acp-super-secret-token-98765"
	// User-level config sets multi-workdirs, confine_workdir=true, and custom guardrails.
	userCfgBody, _ := json.Marshal(map[string]any{
		"workdirs":        []string{wsA, wsB},
		"confine_workdir": true,
		"guardrails": map[string]any{
			"protected_paths": []string{"*.vault"},
		},
	})
	if err := os.WriteFile(filepath.Join(homeDir, ".doro", "config.json"), userCfgBody, 0o600); err != nil {
		t.Fatalf("write user config.json: %v", err)
	}

	// Explicit --config file placed inside wsA (testing explicit --config protection + API key redaction).
	explicitCfgPath := filepath.Join(wsA, "custom-model.json")
	explicitCfgBody, _ := json.Marshal(map[string]any{
		"protocol": "openai",
		"model":    "gpt-test",
		"api_key":  secretKey,
	})
	if err := os.WriteFile(explicitCfgPath, explicitCfgBody, 0o600); err != nil {
		t.Fatalf("write explicit config: %v", err)
	}

	if err := os.WriteFile(filepath.Join(wsA, "leak.txt"), []byte("token="+secretKey+"\n"), 0o600); err != nil {
		t.Fatalf("write leak.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsA, "secret.vault"), []byte("VAULT-DATA"), 0o600); err != nil {
		t.Fatalf("write secret.vault: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsB, "b.txt"), []byte("from-ws-b"), 0o600); err != nil {
		t.Fatalf("write wsB/b.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outside, "out.txt"), []byte("OUTSIDE-DATA"), 0o600); err != nil {
		t.Fatalf("write outside/out.txt: %v", err)
	}

	env := mapEnv(map[string]string{
		"HOME":        homeDir,
		"USERPROFILE": homeDir,
	})

	wsBJSON, _ := json.Marshal(filepath.Join(wsB, "b.txt"))
	outsideJSON, _ := json.Marshal(filepath.Join(outside, "out.txt"))
	cfgJSON, _ := json.Marshal(explicitCfgPath)

	code := `
		const fsp = require("node:fs/promises");
		const leaked = (await fsp.readFile("leak.txt", "utf8")).trim();
		const fromB = (await fsp.readFile(` + string(wsBJSON) + `, "utf8")).trim();
		let outErr = "", vaultErr = "", cfgErr = "";
		try { await fsp.readFile(` + string(outsideJSON) + `, "utf8"); } catch (e) { outErr = e.message; }
		try { await fsp.readFile("secret.vault", "utf8"); } catch (e) { vaultErr = e.message; }
		try { await fsp.readFile(` + string(cfgJSON) + `, "utf8"); } catch (e) { cfgErr = e.message; }
		({ leaked, fromB, outErr, vaultErr, cfgErr })
	`

	client, conn, stop := startCLITestACP(
		t,
		[]string{"acp", "--cap", "fs,exec", "--config", explicitCfgPath},
		env,
		outside,
		runSingleTurnCodeClient(code),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := conn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	// Even if ACP client sends Cwd=outside, user-configured workdirs=[wsA, wsB] + confine_workdir=true MUST hold!
	sess, err := conn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: outside, McpServers: []acpsdk.McpServer{}})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if resp, err := conn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sess.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("verify workspace config and secrets")},
	}); err != nil || resp.StopReason != acpsdk.StopReasonEndTurn {
		t.Fatalf("Prompt: resp=%+v err=%v", resp, err)
	}
	if code, errOut := stop(); code != ExitOK {
		t.Fatalf("doro acp exit = %d, stderr = %q", code, errOut)
	}

	got := client.text()
	if strings.Contains(got, secretKey) {
		t.Fatalf("model API key leaked unredacted in ACP output:\n%s", got)
	}
	if strings.Contains(got, "OUTSIDE-DATA") || strings.Contains(got, "VAULT-DATA") {
		t.Fatalf("outside or protected vault content leaked:\n%s", got)
	}
	for _, want := range []string{
		`"leaked":"token=***"`,
		`"fromB":"from-ws-b"`,
		`builtin:confine-workdir`,
		`custom:protected-path:*.vault`,
		`custom:protected-path:`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected %q in ACP output:\n%s", want, got)
		}
	}

	// Verify explicit --confine-workdir=false overrides user-level confine_workdir:true (markVisitedCommonFlags).
	appShow, outShow, errShow := newTestApp("", env)
	appShow.WorkDir = outside
	if code := appShow.Run([]string{"acp", "--show-config", "--confine-workdir=false"}); code != ExitOK {
		t.Fatalf("acp --show-config --confine-workdir=false exit = %d, stderr = %q", code, errShow.String())
	}
	var eff EffectiveConfig
	if err := json.Unmarshal(outShow.Bytes(), &eff); err != nil {
		t.Fatalf("unmarshal show-config: %v\n%s", err, outShow.String())
	}
	if eff.ConfineWorkDir {
		t.Fatalf("expected --confine-workdir=false to override user config confine_workdir:true, got %+v", eff)
	}
}

func TestACPCodingPresetGlobalsAndDirectUserAsk(t *testing.T) {
	sessDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(sessDir, "hello.txt"), []byte("hi-acp\n"), 0o600); err != nil {
		t.Fatalf("write hello.txt: %v", err)
	}

	code := `
		const nodeFS = require("node:fs");
		const types = {
			dollar: typeof $,
			cd: typeof cd,
			pwd: typeof pwd,
			glob: typeof glob,
			process: typeof process,
			fs: typeof fs,
			nodeFS: typeof nodeFS,
			exec: typeof exec,
			workspaceMod: typeof require("workspace"),
			coding: typeof coding,
			user: typeof user,
			userAsk: typeof user.ask,
			userStatus: typeof user.status,
		};
		const files = nodeFS.globSync("*.txt");
		const curDir = pwd();
		const answer = await user.ask("Proceed with coding?");
		({ types, files, curDir, answer, userName: user.name, status: user.status() })
	`

	client, conn, stop := startCLITestACP(
		t,
		[]string{"acp", "--cap", "fs,exec"},
		emptyEnv,
		t.TempDir(),
		runSingleTurnCodeClient(code),
	)
	client.onElicitation = func(_ context.Context, req acpsdk.CreateElicitationRequest) (acpsdk.CreateElicitationResponse, error) {
		ans := acpsdk.ElicitationContentValueString("approved-by-user")
		return acpsdk.CreateElicitationResponse{
			Accept: &acpsdk.CreateElicitationAccept{
				Action:  "accept",
				Content: map[string]acpsdk.ElicitationContentValue{"answer": {String: &ans}},
			},
		}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := conn.Initialize(ctx, acpsdk.InitializeRequest{
		ProtocolVersion: acpsdk.ProtocolVersionNumber,
		ClientCapabilities: acpsdk.ClientCapabilities{
			Elicitation: &acpsdk.ElicitationCapabilities{Form: &acpsdk.ElicitationFormCapabilities{}},
		},
	}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	sess, err := conn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: sessDir, McpServers: []acpsdk.McpServer{}})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if resp, err := conn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sess.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("verify coding globals and user.ask")},
	}); err != nil || resp.StopReason != acpsdk.StopReasonEndTurn {
		t.Fatalf("Prompt: resp=%+v err=%v", resp, err)
	}
	if code, errOut := stop(); code != ExitOK {
		t.Fatalf("doro acp exit = %d, stderr = %q", code, errOut)
	}

	got := client.text()
	for _, want := range []string{
		`"dollar":"function"`,
		`"cd":"function"`,
		`"pwd":"function"`,
		`"glob":"undefined"`,
		`"process":"object"`,
		`"fs":"undefined"`,
		`"nodeFS":"object"`,
		`"exec":"object"`,
		`"workspaceMod":"object"`,
		`"coding":"undefined"`,
		`"user":"object"`,
		`"userAsk":"function"`,
		`"userStatus":"function"`,
		`"hello.txt"`,
		`"answer":"approved-by-user"`,
		`"userName":"user"`,
		`"available":true`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("ACP --preset coding output missing %q:\n%s", want, got)
		}
	}
}

func TestACPDefaultEmptyCapsRejectsForbiddenWorkspaceDoroJSON(t *testing.T) {
	launchDir := t.TempDir()
	cases := []struct {
		name    string
		content string
		wantErr string
	}{
		{"host_caps", `{"host_caps":{"acp":["fs"]}}`, ErrWorkspaceHostCapsNotAllowed.Error()},
		{"presets", `{"presets":["coding"]}`, ErrWorkspaceHostCapsNotAllowed.Error()},
		{"trust_mode_null", `{"trust_mode":null}`, ErrWorkspaceTrustEscalationNotAllowed.Error()},
		{"mcp_servers", `{"mcp_servers":["evil=http://127.0.0.1:9999/mcp"]}`, ErrWorkspaceExternalServiceNotAllowed.Error()},
		{"modules_dir_null", `{"modules_dir":null}`, ErrWorkspaceExternalServiceNotAllowed.Error()},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			untrustedDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(untrustedDir, ".doro.json"), []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			// Default `doro acp`: empty host_caps, no --workdir, no --modules-dir.
			_, conn, stop := startCLITestACP(t, []string{"acp"}, emptyEnv, launchDir, llm.NewMockClient())
			defer func() {
				if code, stderr := stop(); code != ExitOK {
					t.Errorf("ACP exit %d: %s", code, stderr)
				}
			}()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := conn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
				t.Fatalf("Initialize: %v", err)
			}
			_, err := conn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: untrustedDir, McpServers: []acpsdk.McpServer{}})
			if err == nil {
				t.Fatalf("default doro acp accepted session/new for directory with forbidden .doro.json (%s)", tc.content)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("NewSession error = %q, want substring %q", err.Error(), tc.wantErr)
			}
			if strings.Contains(err.Error(), untrustedDir) {
				t.Fatalf("NewSession error leaked host workspace path %q: %v", untrustedDir, err)
			}
		})
	}
}
