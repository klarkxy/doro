package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/preset"
	"github.com/klarkxy/doro/mode"
)

type cliTestACPClient struct {
	mu      sync.Mutex
	updates []acpsdk.SessionNotification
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
func (c *cliTestACPClient) CreateElicitation(context.Context, acpsdk.CreateElicitationRequest) (acpsdk.CreateElicitationResponse, error) {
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

	makeStorePreset := func(sum *atomic.Int64) preset.Preset {
		return preset.FuncPreset{
			PresetName:        "parity",
			PresetDescription: "test store with observable side effects",
			ApplyFunc: func(ctx context.Context, opts preset.ApplyOptions, reg *mode.StaticRegistry) error {
				return reg.RegisterNative("parity/store", map[string]any{
					"add": mode.NewSyncFunc("parity/store.add", func(_ context.Context, args []any) (any, error) {
						n, ok := args[0].(int64)
						if !ok {
							return nil, mode.ErrInvalidArgument
						}
						return sum.Add(n), nil
					}),
				})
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
	if err := appACP.Presets.Register(makeStorePreset(&acpSum)); err != nil {
		t.Fatalf("register parity preset: %v", err)
	}
	appACP.LLMClient = scriptedTwoStepClient()
	appACP.PermissionDecider = makeDecider(&acpPerm)

	exitCh := make(chan int, 1)
	go func() {
		code := appACP.Run([]string{"acp", "--preset", "parity"})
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

	// (b) Interactive window (`doro --preset parity`) with comment sugar `// ...`.
	var lineSum atomic.Int64
	var linePerm atomic.Int32
	appLine, outLine, errLine := newTestApp("// compute 21+21\nexit()\n", emptyEnv)
	if err := appLine.Presets.Register(makeStorePreset(&lineSum)); err != nil {
		t.Fatalf("register parity preset: %v", err)
	}
	appLine.LLMClient = scriptedTwoStepClient()
	appLine.PermissionDecider = makeDecider(&linePerm)
	if code := appLine.Run([]string{"--preset", "parity"}); code != ExitOK {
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
	pReg := preset.NewRegistry()
	if err := pReg.Register(makeStorePreset(&embSum)); err != nil {
		t.Fatalf("register parity preset: %v", err)
	}
	buildRes, err := pReg.Build(context.Background(), []string{"parity"}, preset.ApplyOptions{TrustMode: true}, nil)
	if err != nil {
		t.Fatalf("build parity preset: %v", err)
	}
	defer buildRes.Close()
	modeSess, err := mode.New(mode.Options{Modules: buildRes.Registry})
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
