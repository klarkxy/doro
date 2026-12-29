package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

// testACPClient is an independent in-process ACP client implementing acpsdk.Client
// + acpsdk.ExtensionMethodHandler connected over io.Pipe to Server.Serve.
type testACPClient struct {
	mu               sync.Mutex
	updates          []acpsdk.SessionNotification
	extNotifications []extNotification
	permissionReqs   []acpsdk.RequestPermissionRequest
	elicitationReqs  []acpsdk.CreateElicitationRequest
	onPermission     func(ctx context.Context, req acpsdk.RequestPermissionRequest) (acpsdk.RequestPermissionResponse, error)
	onElicitation    func(ctx context.Context, req acpsdk.CreateElicitationRequest) (acpsdk.CreateElicitationResponse, error)
	onUpdate         func(n acpsdk.SessionNotification)
}

type extNotification struct {
	Method string
	Params json.RawMessage
}

var (
	_ acpsdk.Client                 = (*testACPClient)(nil)
	_ acpsdk.ExtensionMethodHandler = (*testACPClient)(nil)
)

func (c *testACPClient) SessionUpdate(_ context.Context, params acpsdk.SessionNotification) error {
	c.mu.Lock()
	c.updates = append(c.updates, params)
	cb := c.onUpdate
	c.mu.Unlock()
	if cb != nil {
		cb(params)
	}
	return nil
}

func (c *testACPClient) RequestPermission(ctx context.Context, params acpsdk.RequestPermissionRequest) (acpsdk.RequestPermissionResponse, error) {
	c.mu.Lock()
	c.permissionReqs = append(c.permissionReqs, params)
	fn := c.onPermission
	c.mu.Unlock()
	if fn != nil {
		return fn(ctx, params)
	}
	return acpsdk.RequestPermissionResponse{
		Outcome: acpsdk.RequestPermissionOutcome{
			Selected: &acpsdk.RequestPermissionOutcomeSelected{OptionId: permOptionAllowOnce},
		},
	}, nil
}

func (c *testACPClient) CreateElicitation(ctx context.Context, params acpsdk.CreateElicitationRequest) (acpsdk.CreateElicitationResponse, error) {
	c.mu.Lock()
	c.elicitationReqs = append(c.elicitationReqs, params)
	fn := c.onElicitation
	c.mu.Unlock()
	if fn != nil {
		return fn(ctx, params)
	}
	ans := acpsdk.ElicitationContentValueString("default-answer")
	return acpsdk.CreateElicitationResponse{
		Accept: &acpsdk.CreateElicitationAccept{
			Action: "accept",
			Content: map[string]acpsdk.ElicitationContentValue{
				"answer": {String: &ans},
			},
		},
	}, nil
}

func (c *testACPClient) CompleteElicitation(context.Context, acpsdk.CompleteElicitationNotification) error {
	return nil
}
func (c *testACPClient) ReadTextFile(context.Context, acpsdk.ReadTextFileRequest) (acpsdk.ReadTextFileResponse, error) {
	return acpsdk.ReadTextFileResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodFsReadTextFile)
}
func (c *testACPClient) WriteTextFile(context.Context, acpsdk.WriteTextFileRequest) (acpsdk.WriteTextFileResponse, error) {
	return acpsdk.WriteTextFileResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodFsWriteTextFile)
}
func (c *testACPClient) CreateTerminal(context.Context, acpsdk.CreateTerminalRequest) (acpsdk.CreateTerminalResponse, error) {
	return acpsdk.CreateTerminalResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalCreate)
}
func (c *testACPClient) KillTerminal(context.Context, acpsdk.KillTerminalRequest) (acpsdk.KillTerminalResponse, error) {
	return acpsdk.KillTerminalResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalKill)
}
func (c *testACPClient) TerminalOutput(context.Context, acpsdk.TerminalOutputRequest) (acpsdk.TerminalOutputResponse, error) {
	return acpsdk.TerminalOutputResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalOutput)
}
func (c *testACPClient) ReleaseTerminal(context.Context, acpsdk.ReleaseTerminalRequest) (acpsdk.ReleaseTerminalResponse, error) {
	return acpsdk.ReleaseTerminalResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalRelease)
}
func (c *testACPClient) WaitForTerminalExit(context.Context, acpsdk.WaitForTerminalExitRequest) (acpsdk.WaitForTerminalExitResponse, error) {
	return acpsdk.WaitForTerminalExitResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalWaitForExit)
}

func (c *testACPClient) HandleExtensionMethod(_ context.Context, method string, params json.RawMessage) (any, error) {
	c.mu.Lock()
	c.extNotifications = append(c.extNotifications, extNotification{Method: method, Params: append(json.RawMessage(nil), params...)})
	c.mu.Unlock()
	return nil, nil
}

func (c *testACPClient) snapshotUpdates() []acpsdk.SessionNotification {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]acpsdk.SessionNotification(nil), c.updates...)
}

func (c *testACPClient) collectedAgentText() string {
	var b strings.Builder
	for _, n := range c.snapshotUpdates() {
		if n.Update.AgentMessageChunk != nil && n.Update.AgentMessageChunk.Content.Text != nil {
			b.WriteString(n.Update.AgentMessageChunk.Content.Text.Text)
		}
	}
	return b.String()
}

type acpPipeHarness struct {
	srv        *Server
	client     *testACPClient
	clientConn *acpsdk.ClientSideConnection
	c2sWriter  *io.PipeWriter
	s2cReader  *io.PipeReader
	stderr     *bytes.Buffer
	serveDone  chan struct{}
	serveErr   error
}

func startPipeHarness(t *testing.T, cfg Config) *acpPipeHarness {
	t.Helper()
	var stderr bytes.Buffer
	if cfg.Stderr == nil {
		cfg.Stderr = &stderr
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()

	h := &acpPipeHarness{
		srv:       srv,
		c2sWriter: c2sW,
		s2cReader: s2cR,
		stderr:    &stderr,
		serveDone: make(chan struct{}),
	}
	go func() {
		defer close(h.serveDone)
		h.serveErr = srv.Serve(context.Background(), c2sR, s2cW)
		_ = s2cW.Close()
	}()

	h.client = &testACPClient{}
	h.clientConn = acpsdk.NewClientSideConnection(h.client, c2sW, s2cR)
	h.clientConn.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))

	t.Cleanup(func() {
		_ = c2sW.Close()
		_ = s2cR.Close()
		select {
		case <-h.serveDone:
		case <-time.After(3 * time.Second):
			t.Errorf("server did not shut down within 3s")
		}
		_ = srv.Close()
	})

	return h
}

func lastToolResultContent(req llm.Request) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if tr := req.Messages[i].ToolResult(); tr != nil {
			return tr.Content
		}
	}
	return ""
}

func TestACPInitializeCapabilitiesAndEndToEndPrompt(t *testing.T) {
	mock := llm.NewMockClient(
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventThinkingDelta, Thinking: "calculate 6*7"})
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "Running JS... "})
			tc := llm.ToolCall{
				ID:        "call-1",
				Name:      agent.DefaultToolName,
				Arguments: json.RawMessage(`{"code":"console.log('step-log'); const ans = 6 * 7; ans"}`),
			}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			u := llm.Usage{InputTokens: llm.Int64Ptr(15), OutputTokens: llm.Int64Ptr(10)}
			_ = emit(llm.Event{Type: llm.EventUsage, Model: "mock-v1", Usage: &u})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{Model: "mock-v1", Content: "Running JS... ", ToolCalls: []llm.ToolCall{tc}, Usage: u, StopReason: llm.StopReasonToolUse}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "Answer is 42."})
			u := llm.Usage{InputTokens: llm.Int64Ptr(25), OutputTokens: llm.Int64Ptr(6)}
			_ = emit(llm.Event{Type: llm.EventUsage, Model: "mock-v1", Usage: &u})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Model: "mock-v1", Content: "Answer is 42.", Usage: u, StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	h := startPipeHarness(t, Config{
		Version:   "v0.1.0-test",
		LLMClient: mock,
		WorkDir:   t.TempDir(),
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Initialize: verify strictly honest capability advertising.
	initResp, err := h.clientConn.Initialize(ctx, acpsdk.InitializeRequest{
		ProtocolVersion: acpsdk.ProtocolVersionNumber,
	})
	if err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if initResp.ProtocolVersion != acpsdk.ProtocolVersionNumber {
		t.Fatalf("ProtocolVersion = %d, want %d", initResp.ProtocolVersion, acpsdk.ProtocolVersionNumber)
	}
	if initResp.AgentInfo == nil || initResp.AgentInfo.Name != "doro" || initResp.AgentInfo.Version != "v0.1.0-test" {
		t.Fatalf("unexpected AgentInfo: %+v", initResp.AgentInfo)
	}
	caps := initResp.AgentCapabilities
	if caps.LoadSession || caps.PromptCapabilities.Audio || caps.PromptCapabilities.Image || caps.PromptCapabilities.EmbeddedContext {
		t.Fatalf("advertised unsupported capabilities: %+v", caps)
	}
	if caps.SessionCapabilities.Close == nil || caps.SessionCapabilities.List == nil {
		t.Fatalf("expected Close and List session capabilities, got %+v", caps.SessionCapabilities)
	}
	if caps.SessionCapabilities.Fork != nil || caps.SessionCapabilities.Resume != nil || caps.SessionCapabilities.Archive != nil {
		t.Fatalf("advertised unsupported session capabilities: %+v", caps.SessionCapabilities)
	}

	// 2. NewSession & ListSessions.
	sessResp, err := h.clientConn.NewSession(ctx, acpsdk.NewSessionRequest{
		Cwd:        t.TempDir(),
		McpServers: []acpsdk.McpServer{},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if sessResp.SessionId == "" {
		t.Fatal("empty SessionId")
	}

	listResp, err := h.clientConn.ListSessions(ctx, acpsdk.ListSessionsRequest{})
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(listResp.Sessions) != 1 || listResp.Sessions[0].SessionId != sessResp.SessionId {
		t.Fatalf("unexpected ListSessions: %+v", listResp.Sessions)
	}

	// 3. Prompt (default v0.1 YOLO: no permission prompt triggered).
	promptResp, err := h.clientConn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sessResp.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("compute 6*7")},
	})
	if err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if promptResp.StopReason != acpsdk.StopReasonEndTurn {
		t.Fatalf("StopReason = %q, want end_turn", promptResp.StopReason)
	}
	if promptResp.Usage == nil || promptResp.Usage.InputTokens != 40 || promptResp.Usage.OutputTokens != 16 {
		t.Fatalf("unexpected PromptResponse.Usage: %+v", promptResp.Usage)
	}
	if got := h.client.collectedAgentText(); got != "Running JS... Answer is 42." {
		t.Fatalf("streamed agent text = %q", got)
	}
	if len(h.client.permissionReqs) != 0 {
		t.Fatalf("YOLO mode should not request permission, got %d requests", len(h.client.permissionReqs))
	}

	// Verify thinking, tool_call start, and tool_call_update with result 42 streamed cleanly.
	var sawThought, sawStart, sawUpdate bool
	for _, n := range h.client.snapshotUpdates() {
		if n.Update.AgentThoughtChunk != nil {
			sawThought = true
		}
		if n.Update.ToolCall != nil && n.Update.ToolCall.ToolCallId == "call-1" && n.Update.ToolCall.Kind == acpsdk.ToolKindExecute {
			sawStart = true
		}
		if n.Update.ToolCallUpdate != nil && n.Update.ToolCallUpdate.ToolCallId == "call-1" {
			sawUpdate = true
			rawOut, ok := n.Update.ToolCallUpdate.RawOutput.Value()
			if !ok || !strings.Contains(string(rawOut), `"result":42`) {
				t.Fatalf("tool_call_update missing result 42: ok=%v raw=%s", ok, string(rawOut))
			}
		}
	}
	if !sawThought || !sawStart || !sawUpdate {
		t.Fatalf("missing expected updates: thought=%v start=%v update=%v", sawThought, sawStart, sawUpdate)
	}

	// 4. CloseSession releases the host session cleanly.
	if _, err := h.clientConn.CloseSession(ctx, acpsdk.CloseSessionRequest{SessionId: sessResp.SessionId}); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	listAfter, err := h.clientConn.ListSessions(ctx, acpsdk.ListSessionsRequest{})
	if err != nil {
		t.Fatalf("ListSessions after close: %v", err)
	}
	if len(listAfter.Sessions) != 0 {
		t.Fatalf("expected 0 sessions after CloseSession, got %d", len(listAfter.Sessions))
	}
}

func TestACPUserAskViaClientElicitationAndUnsupportedFallback(t *testing.T) {
	t.Run("client_supports_form_elicitation", func(t *testing.T) {
		mock := llm.NewMockClient(
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				tc := llm.ToolCall{
					ID:        "call-ask-1",
					Name:      agent.DefaultToolName,
					Arguments: json.RawMessage(`{"code":"const user = require('user'); const reply = await user.ask('Which branch should I target?'); 'picked:' + reply"}`),
				}
				_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
				return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
			},
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				// Echo back the tool result content from history so we prove JS got the client's answer.
				text := "got:" + lastToolResultContent(req)
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: text})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
				return llm.Response{Content: text, StopReason: llm.StopReasonEndTurn}, nil
			},
		)

		h := startPipeHarness(t, Config{
			LLMClient: mock,
			WorkDir:   t.TempDir(),
		})
		h.client.onElicitation = func(_ context.Context, req acpsdk.CreateElicitationRequest) (acpsdk.CreateElicitationResponse, error) {
			if req.Form == nil || req.Form.Message != "Which branch should I target?" {
				t.Errorf("unexpected elicitation request: %+v", req.Form)
			}
			if req.Form.Session == nil || req.Form.Session.ToolCallId == nil || string(*req.Form.Session.ToolCallId) != "call-ask-1" {
				t.Errorf("elicitation missing toolCallId scope: %+v", req.Form.Session)
			}
			ans := acpsdk.ElicitationContentValueString("release/v0.1")
			return acpsdk.CreateElicitationResponse{
				Accept: &acpsdk.CreateElicitationAccept{
					Action: "accept",
					Content: map[string]acpsdk.ElicitationContentValue{
						"answer": {String: &ans},
					},
				},
			}, nil
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_, err := h.clientConn.Initialize(ctx, acpsdk.InitializeRequest{
			ProtocolVersion: acpsdk.ProtocolVersionNumber,
			ClientCapabilities: acpsdk.ClientCapabilities{
				Elicitation: &acpsdk.ElicitationCapabilities{
					Form: &acpsdk.ElicitationFormCapabilities{},
				},
			},
		})
		if err != nil {
			t.Fatalf("Initialize: %v", err)
		}

		sess, err := h.clientConn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: t.TempDir(), McpServers: []acpsdk.McpServer{}})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}

		resp, err := h.clientConn.Prompt(ctx, acpsdk.PromptRequest{
			SessionId: sess.SessionId,
			Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("ask user for target branch")},
		})
		if err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		if resp.StopReason != acpsdk.StopReasonEndTurn {
			t.Fatalf("StopReason = %q", resp.StopReason)
		}
		if !strings.Contains(h.client.collectedAgentText(), "picked:release/v0.1") {
			t.Fatalf("agent did not receive client elicitation answer: %q", h.client.collectedAgentText())
		}
	})

	t.Run("client_without_elicitation_and_secret_rejected_cleanly", func(t *testing.T) {
		mock := llm.NewMockClient(
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				tc := llm.ToolCall{
					ID:        "call-ask-err",
					Name:      agent.DefaultToolName,
					Arguments: json.RawMessage(`{"code":"const user = require('user'); let e1='', e2=''; try { await user.ask('hi'); } catch (e) { e1 = e.message; } try { await user.ask('tok', { secret: true }); } catch (e) { e2 = e.message; } ({ e1, e2 })"}`),
				}
				_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
				return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
			},
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				content := lastToolResultContent(req)
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: content})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
				return llm.Response{Content: content, StopReason: llm.StopReasonEndTurn}, nil
			},
		)

		h := startPipeHarness(t, Config{LLMClient: mock, WorkDir: t.TempDir()})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		// Initialize WITHOUT Elicitation capability.
		if _, err := h.clientConn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		sess, err := h.clientConn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: t.TempDir(), McpServers: []acpsdk.McpServer{}})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		if _, err := h.clientConn.Prompt(ctx, acpsdk.PromptRequest{
			SessionId: sess.SessionId,
			Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("test unsupported asks")},
		}); err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		got := h.client.collectedAgentText()
		if !strings.Contains(got, "does not support form elicitation") || !strings.Contains(got, secrets.ErrSecretInputUnavailable.Error()) {
			t.Fatalf("expected clean catchable errors for unsupported/secret ask, got: %s", got)
		}
		if !errors.Is(ErrAskSecretUnsupported, secrets.ErrSecretInputUnavailable) {
			t.Fatalf("ErrAskSecretUnsupported must wrap secrets.ErrSecretInputUnavailable")
		}
	})
}

func TestACPSessionCancelPreservesVariablesSoftInterrupt(t *testing.T) {
	loopStarted := make(chan struct{})
	var startedOnce sync.Once

	mock := llm.NewMockClient(
		// Turn 1: set persistent variable `keep = 100`.
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			tc := llm.ToolCall{ID: "c1", Name: agent.DefaultToolName, Arguments: json.RawMessage(`{"code":"var keep = 100; keep"}`)}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "set keep=100"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "set keep=100", StopReason: llm.StopReasonEndTurn}, nil
		},
		// Turn 2: infinite JS loop canceled via ACP session/cancel (soft interrupt!).
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			tc := llm.ToolCall{ID: "c2", Name: agent.DefaultToolName, Arguments: json.RawMessage(`{"code":"while (true) {}"}`)}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		// Turn 3: verify `keep + 23 === 123` survived soft interrupt!
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			tc := llm.ToolCall{ID: "c3", Name: agent.DefaultToolName, Arguments: json.RawMessage(`{"code":"keep + 23"}`)}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			content := lastToolResultContent(req)
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: content})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: content, StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	h := startPipeHarness(t, Config{LLMClient: mock, WorkDir: t.TempDir()})
	h.client.onUpdate = func(n acpsdk.SessionNotification) {
		if n.Update.ToolCall != nil && n.Update.ToolCall.ToolCallId == "c2" {
			startedOnce.Do(func() { close(loopStarted) })
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if _, err := h.clientConn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	sess, err := h.clientConn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: t.TempDir(), McpServers: []acpsdk.McpServer{}})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	// Turn 1: create variable `keep = 100`.
	r1, err := h.clientConn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sess.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("set keep")},
	})
	if err != nil || r1.StopReason != acpsdk.StopReasonEndTurn {
		t.Fatalf("turn 1: resp=%+v err=%v", r1, err)
	}

	// Turn 2: start infinite JS loop, send session/cancel once it starts.
	go func() {
		<-loopStarted
		time.Sleep(40 * time.Millisecond)
		_ = h.clientConn.Cancel(ctx, acpsdk.CancelNotification{SessionId: sess.SessionId})
	}()

	r2, err := h.clientConn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sess.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("spin forever")},
	})
	if err != nil {
		t.Fatalf("turn 2 err = %v", err)
	}
	if r2.StopReason != acpsdk.StopReasonCancelled {
		t.Fatalf("turn 2 StopReason = %q, want cancelled", r2.StopReason)
	}

	// Turn 3: `keep` must still be 100 in the same surviving VM!
	r3, err := h.clientConn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sess.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("read keep + 23")},
	})
	if err != nil || r3.StopReason != acpsdk.StopReasonEndTurn {
		t.Fatalf("turn 3: resp=%+v err=%v", r3, err)
	}
	if !strings.Contains(h.client.collectedAgentText(), "123") {
		t.Fatalf("variable keep did not survive ACP session/cancel soft interrupt: %q", h.client.collectedAgentText())
	}
}

func TestACPConfirmPermissionAndNoChannelDenial(t *testing.T) {
	t.Run("confirm_allow_and_reject_once", func(t *testing.T) {
		var sideEffects atomic.Int32
		reg := mode.NewStaticRegistry(nil)
		if err := reg.RegisterNative("probe", map[string]any{
			"hit": mode.NewSyncFunc("probe.hit", func(context.Context, []any) (any, error) {
				return sideEffects.Add(1), nil
			}),
		}); err != nil {
			t.Fatalf("RegisterNative: %v", err)
		}

		mock := llm.NewMockClient(
			// Turn 1: approved
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				tc := llm.ToolCall{ID: "p1", Name: agent.DefaultToolName, Arguments: json.RawMessage(`{"code":"require('probe').hit()"}`)}
				_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
				return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
			},
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "allowed"})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
				return llm.Response{Content: "allowed", StopReason: llm.StopReasonEndTurn}, nil
			},
			// Turn 2: rejected
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				tc := llm.ToolCall{ID: "p2", Name: agent.DefaultToolName, Arguments: json.RawMessage(`{"code":"require('probe').hit()"}`)}
				_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
				return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
			},
		)

		h := startPipeHarness(t, Config{
			LLMClient:   mock,
			Confirm:     true,
			ModeOptions: mode.Options{Modules: reg},
			WorkDir:     t.TempDir(),
		})

		h.client.onPermission = func(_ context.Context, req acpsdk.RequestPermissionRequest) (acpsdk.RequestPermissionResponse, error) {
			// Verify only single-use options are offered.
			for _, opt := range req.Options {
				if opt.Kind != acpsdk.PermissionOptionKindAllowOnce && opt.Kind != acpsdk.PermissionOptionKindRejectOnce {
					t.Errorf("unexpected persistent permission option kind: %q", opt.Kind)
				}
			}
			optID := permOptionAllowOnce
			if req.ToolCall.ToolCallId == "p2" {
				optID = permOptionRejectOnce
			}
			return acpsdk.RequestPermissionResponse{
				Outcome: acpsdk.RequestPermissionOutcome{
					Selected: &acpsdk.RequestPermissionOutcomeSelected{OptionId: optID},
				},
			}, nil
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_, _ = h.clientConn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber})
		sess, err := h.clientConn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: t.TempDir(), McpServers: []acpsdk.McpServer{}})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}

		r1, err := h.clientConn.Prompt(ctx, acpsdk.PromptRequest{
			SessionId: sess.SessionId,
			Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("run once")},
		})
		if err != nil || r1.StopReason != acpsdk.StopReasonEndTurn {
			t.Fatalf("turn 1: resp=%+v err=%v", r1, err)
		}
		if sideEffects.Load() != 1 {
			t.Fatalf("sideEffects after allow = %d, want 1", sideEffects.Load())
		}

		r2, err := h.clientConn.Prompt(ctx, acpsdk.PromptRequest{
			SessionId: sess.SessionId,
			Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("run denied")},
		})
		if err != nil || r2.StopReason != acpsdk.StopReasonRefusal {
			t.Fatalf("turn 2: resp=%+v err=%v (want refusal)", r2, err)
		}
		if sideEffects.Load() != 1 {
			t.Fatalf("sideEffects after deny = %d, want 1 (must not execute denied tool)", sideEffects.Load())
		}
	})

	t.Run("no_approval_channel_denies_closed", func(t *testing.T) {
		d := &acpPermissionDecider{
			sessionID: "s1",
			getConn:   func() *acpsdk.AgentSideConnection { return nil },
		}
		reply, err := d.Decide(context.Background(), agent.PermissionRequest{CallID: "c1", ToolName: agent.DefaultToolName})
		if err != nil {
			t.Fatalf("Decide err = %v", err)
		}
		if reply.Decision != agent.PermissionDeny {
			t.Fatalf("Decision = %q, want deny when no ACP connection is active", reply.Decision)
		}
	})
}

func TestACPDisconnectCleansUpHostSessions(t *testing.T) {
	mock := llm.NewMockClient()
	h := startPipeHarness(t, Config{LLMClient: mock, WorkDir: t.TempDir()})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := h.clientConn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if _, err := h.clientConn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: t.TempDir(), McpServers: []acpsdk.McpServer{}}); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if stats := h.srv.HostManager().Stats(); stats.HotVMs != 1 {
		t.Fatalf("expected 1 HotVM before disconnect, got %+v", stats)
	}

	// Simulate abrupt client disconnect (close client -> server pipe).
	_ = h.c2sWriter.Close()
	_ = h.s2cReader.Close()

	select {
	case <-h.serveDone:
		if h.serveErr != nil && !errors.Is(h.serveErr, context.Canceled) {
			t.Fatalf("Serve returned unexpected error on EOF: %v", h.serveErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not exit after client disconnect")
	}

	stats := h.srv.HostManager().Stats()
	if !stats.Closed || stats.HotVMs != 0 {
		t.Fatalf("HostManager not cleaned up after disconnect: %+v", stats)
	}
}

func TestACPReviewPolishRegressions(t *testing.T) {
	t.Run("reject_invalid_elicitation_and_concurrent_asks", func(t *testing.T) {
		inFlight := make(chan struct{}, 2)
		releaseFirst := make(chan struct{})
		var firstOnce sync.Once

		mock := llm.NewMockClient(
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				tc := llm.ToolCall{
					ID:        "ask-val",
					Name:      agent.DefaultToolName,
					Arguments: json.RawMessage(`{"code":"const user = require('user'); let badErr=''; try { await user.ask('invalid?'); } catch (e) { badErr = e.message; } const p1 = user.ask('first').catch(e => 'busy:' + e.message); const p2 = user.ask('second').catch(e => 'busy:' + e.message); const [r1, r2] = await Promise.all([p1, p2]); ({ badErr, r1, r2 })"}`),
				}
				_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
				return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
			},
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				content := lastToolResultContent(req)
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: content})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
				return llm.Response{Content: content, StopReason: llm.StopReasonEndTurn}, nil
			},
		)

		h := startPipeHarness(t, Config{LLMClient: mock, WorkDir: t.TempDir()})
		h.client.onElicitation = func(_ context.Context, req acpsdk.CreateElicitationRequest) (acpsdk.CreateElicitationResponse, error) {
			if req.Form != nil && req.Form.Message == "invalid?" {
				// Missing required string field "answer".
				b := acpsdk.ElicitationContentValueBoolean(true)
				return acpsdk.CreateElicitationResponse{
					Accept: &acpsdk.CreateElicitationAccept{
						Action:  "accept",
						Content: map[string]acpsdk.ElicitationContentValue{"answer": {Boolean: &b}},
					},
				}, nil
			}
			firstOnce.Do(func() {
				inFlight <- struct{}{}
				<-releaseFirst
			})
			okStr := acpsdk.ElicitationContentValueString("ok-first")
			return acpsdk.CreateElicitationResponse{
				Accept: &acpsdk.CreateElicitationAccept{
					Action:  "accept",
					Content: map[string]acpsdk.ElicitationContentValue{"answer": {String: &okStr}},
				},
			}, nil
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_, _ = h.clientConn.Initialize(ctx, acpsdk.InitializeRequest{
			ProtocolVersion: acpsdk.ProtocolVersionNumber,
			ClientCapabilities: acpsdk.ClientCapabilities{
				Elicitation: &acpsdk.ElicitationCapabilities{Form: &acpsdk.ElicitationFormCapabilities{}},
			},
		})
		sess, err := h.clientConn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: t.TempDir(), McpServers: []acpsdk.McpServer{}})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}

		go func() {
			<-inFlight
			time.Sleep(30 * time.Millisecond)
			close(releaseFirst)
		}()

		resp, err := h.clientConn.Prompt(ctx, acpsdk.PromptRequest{
			SessionId: sess.SessionId,
			Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("test elicitation validation")},
		})
		if err != nil || resp.StopReason != acpsdk.StopReasonEndTurn {
			t.Fatalf("Prompt: resp=%+v err=%v", resp, err)
		}
		got := h.client.collectedAgentText()
		if !strings.Contains(got, `missing required string field`) || !strings.Contains(got, `ok-first`) || !strings.Contains(got, `concurrent user.ask()`) {
			t.Fatalf("unexpected elicitation validation output: %s", got)
		}
	})

	t.Run("reject_unsupported_client_mcp_servers_and_archive_two_beat", func(t *testing.T) {
		mock := llm.NewMockClient(
			// Step 1 after archive: hits WakeTwoBeat -> receives session_archived without executing code.
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				tc := llm.ToolCall{ID: "w1", Name: agent.DefaultToolName, Arguments: json.RawMessage(`{"code":"1 + 1"}`)}
				_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
				return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
			},
			// Step 2: model re-submits after seeing session_archived -> executes normally!
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				if !strings.Contains(lastToolResultContent(req), "session_archived") {
					t.Errorf("expected session_archived warning on beat 1, got: %s", lastToolResultContent(req))
				}
				tc := llm.ToolCall{ID: "w2", Name: agent.DefaultToolName, Arguments: json.RawMessage(`{"code":"20 + 22"}`)}
				_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
				return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
			},
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				content := lastToolResultContent(req)
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: content})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
				return llm.Response{Content: content, StopReason: llm.StopReasonEndTurn}, nil
			},
		)

		h := startPipeHarness(t, Config{LLMClient: mock, WorkDir: t.TempDir()})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_, _ = h.clientConn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber})

		// Client-supplied MCP servers must be rejected cleanly since mcpCapabilities are false.
		if _, err := h.clientConn.NewSession(ctx, acpsdk.NewSessionRequest{
			Cwd: t.TempDir(),
			McpServers: []acpsdk.McpServer{
				{Stdio: &acpsdk.McpServerStdio{Name: "ext", Command: "echo", Args: []string{}, Env: []acpsdk.EnvVariable{}}},
			},
		}); err == nil {
			t.Fatal("expected NewSession with unsupported client mcpServers to fail")
		}

		sess, err := h.clientConn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: t.TempDir(), McpServers: []acpsdk.McpServer{}})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}

		// Archive the session via HostManager to simulate idle demotion, then prompt.
		h.srv.mu.RLock()
		key := h.srv.sessions[string(sess.SessionId)].key
		h.srv.mu.RUnlock()
		if _, err := h.srv.HostManager().Archive(ctx, key, "test"); err != nil {
			t.Fatalf("Archive: %v", err)
		}

		resp, err := h.clientConn.Prompt(ctx, acpsdk.PromptRequest{
			SessionId: sess.SessionId,
			Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("run after archive")},
		})
		if err != nil || resp.StopReason != acpsdk.StopReasonEndTurn {
			t.Fatalf("Prompt after archive: resp=%+v err=%v", resp, err)
		}
		if !strings.Contains(h.client.collectedAgentText(), "42") {
			t.Fatalf("beat 2 did not execute cleanly after WakeTwoBeat: %s", h.client.collectedAgentText())
		}
	})
}

func TestBuildPromptResponseBudgetMetaAndUsageCoverage(t *testing.T) {
	resp, err := buildPromptResponse(agent.TurnResult{
		StopReason: agent.StopBudgetExhausted,
		Error:      "duration budget (1m0s) wrap-up limit reached",
		Model:      "m1",
		Usage:      llm.Usage{InputTokens: llm.Int64Ptr(100), OutputTokens: llm.Int64Ptr(25)},
		UsageCoverage: &agent.UsageCoverage{
			ReportedSteps: 1,
			TotalSteps:    2,
			Status:        agent.UsageCoveragePartial,
		},
	}, &turnEmitState{})
	if err != nil {
		t.Fatalf("buildPromptResponse failed: %v", err)
	}
	if resp.StopReason != acpsdk.StopReasonMaxTokens {
		t.Fatalf("StopReason = %q, want %q", resp.StopReason, acpsdk.StopReasonMaxTokens)
	}
	rawMeta, err := json.Marshal(resp.Meta)
	if err != nil {
		t.Fatalf("marshal Meta: %v", err)
	}
	var meta map[string]any
	if err := json.Unmarshal(rawMeta, &meta); err != nil {
		t.Fatalf("unmarshal Meta: %v", err)
	}
	if meta["doro_stop_reason"] != string(agent.StopBudgetExhausted) {
		t.Fatalf("doro_stop_reason = %v, want %q", meta["doro_stop_reason"], agent.StopBudgetExhausted)
	}
	if meta["doro_error"] != "duration budget (1m0s) wrap-up limit reached" {
		t.Fatalf("doro_error = %v, want duration budget detail", meta["doro_error"])
	}
	cov, ok := meta["doro_usage_coverage"].(map[string]any)
	if !ok || cov["status"] != string(agent.UsageCoveragePartial) || cov["reported_steps"] != float64(1) || cov["total_steps"] != float64(2) {
		t.Fatalf("unexpected doro_usage_coverage: %#v", meta["doro_usage_coverage"])
	}
}

func TestACPGlobalUserAndBootstrapScriptsAcrossArchiveWake(t *testing.T) {
	mock := llm.NewMockClient(
		// Turn 1: use global `user` directly (without require("user")) and custom bootstrap global.
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			tc := llm.ToolCall{
				ID:        "g1",
				Name:      agent.DefaultToolName,
				Arguments: json.RawMessage(`{"code":"const reply = await user.ask('Global ask?'); ({ reply, name: user.name, status: user.status(), frozen: Object.isFrozen(user), keys: Object.keys(user).sort(), helper: globalThis.__bootHelper() })"}`),
			}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			content := lastToolResultContent(req)
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "T1:" + content})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "T1:" + content, StopReason: llm.StopReasonEndTurn}, nil
		},
		// Turn 2 after archive: beat 1 wakes VM (WakeTwoBeat), beat 2 verifies globals re-bootstrapped!
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			tc := llm.ToolCall{ID: "g2-wake", Name: agent.DefaultToolName, Arguments: json.RawMessage(`{"code":"1"}`)}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			tc := llm.ToolCall{
				ID:        "g2-check",
				Name:      agent.DefaultToolName,
				Arguments: json.RawMessage(`{"code":"({ userType: typeof user, askType: typeof user.ask, helper: globalThis.__bootHelper() })"}`),
			}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			content := lastToolResultContent(req)
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "T2:" + content})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "T2:" + content, StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	h := startPipeHarness(t, Config{
		LLMClient:        mock,
		WorkDir:          t.TempDir(),
		BootstrapScripts: []string{`globalThis.__bootHelper = () => "boot-ok";`},
	})
	h.client.onElicitation = func(_ context.Context, req acpsdk.CreateElicitationRequest) (acpsdk.CreateElicitationResponse, error) {
		ans := acpsdk.ElicitationContentValueString("yes-direct")
		return acpsdk.CreateElicitationResponse{
			Accept: &acpsdk.CreateElicitationAccept{
				Action:  "accept",
				Content: map[string]acpsdk.ElicitationContentValue{"answer": {String: &ans}},
			},
		}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := h.clientConn.Initialize(ctx, acpsdk.InitializeRequest{
		ProtocolVersion: acpsdk.ProtocolVersionNumber,
		ClientCapabilities: acpsdk.ClientCapabilities{
			Elicitation: &acpsdk.ElicitationCapabilities{Form: &acpsdk.ElicitationFormCapabilities{}},
		},
	}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	sess, err := h.clientConn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: t.TempDir(), McpServers: []acpsdk.McpServer{}})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	if resp, err := h.clientConn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sess.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("check global user")},
	}); err != nil || resp.StopReason != acpsdk.StopReasonEndTurn {
		t.Fatalf("turn 1: resp=%+v err=%v", resp, err)
	}
	got1 := h.client.collectedAgentText()
	for _, want := range []string{`"reply":"yes-direct"`, `"name":"user"`, `"available":true`, `"frozen":true`, `"boot-ok"`} {
		if !strings.Contains(got1, want) {
			t.Fatalf("turn 1 output missing %s: %s", want, got1)
		}
	}

	// Archive and wake VM -> verify both global `user` and BootstrapScripts are re-applied on gen 2.
	h.srv.mu.RLock()
	key := h.srv.sessions[string(sess.SessionId)].key
	h.srv.mu.RUnlock()
	if _, err := h.srv.HostManager().Archive(ctx, key, "test-rebootstrap"); err != nil {
		t.Fatalf("Archive: %v", err)
	}

	if resp, err := h.clientConn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sess.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("check re-bootstrap")},
	}); err != nil || resp.StopReason != acpsdk.StopReasonEndTurn {
		t.Fatalf("turn 2: resp=%+v err=%v", resp, err)
	}
	got2 := h.client.collectedAgentText()
	for _, want := range []string{`"userType":"object"`, `"askType":"function"`, `"helper":"boot-ok"`} {
		if !strings.Contains(got2, want) {
			t.Fatalf("turn 2 after archive wake missing %s: %s", want, got2)
		}
	}
}
