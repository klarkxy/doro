package acp

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/klarkxy/doro/internal/llm"
)

type acpBoundaryMockLLM struct {
	mu        sync.Mutex
	seenTools [][]string
	toolOut   []string
	step      int
}

func (m *acpBoundaryMockLLM) Stream(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	names := make([]string, len(req.Tools))
	for i, td := range req.Tools {
		names[i] = td.Name
	}
	m.seenTools = append(m.seenTools, names)
	for _, msg := range req.Messages {
		if tr := msg.ToolResult(); tr != nil {
			m.toolOut = append(m.toolOut, tr.Content)
		}
		for _, blk := range msg.Blocks {
			if blk.Type == llm.BlockToolResult && blk.ToolResult != nil {
				m.toolOut = append(m.toolOut, blk.ToolResult.Content)
			}
		}
	}
	m.step++
	if m.step == 1 {
		args, _ := json.Marshal(map[string]any{
			"code": `
				let reqErr = "";
				try {
					require("subagent");
				} catch (e) {
					reqErr = String(e);
				}
				const h = String(help());
				({ reqErr, hasSubagentHelp: h.includes("subagent") })
			`,
		})
		tc := llm.ToolCall{ID: "acp-c1", Name: "run_code", Arguments: args}
		if emit != nil {
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
		}
		return llm.Response{
			Model:      req.Model,
			ToolCalls:  []llm.ToolCall{tc},
			StopReason: llm.StopReasonToolUse,
		}, nil
	}
	if emit != nil {
		_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "checked"})
		_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
	}
	return llm.Response{
		Model:      req.Model,
		Content:    "checked",
		StopReason: llm.StopReasonEndTurn,
	}, nil
}

// TestACPServerDoesNotExposeSubagentAndKeepsSingleRunCodeTool verifies #456:
//   - `doro acp` exposes ONLY ONE tool (`run_code`) to the model.
//   - `require("subagent")` is NOT mounted or discoverable in ACP sessions.
func TestACPServerDoesNotExposeSubagentAndKeepsSingleRunCodeTool(t *testing.T) {
	mock := &acpBoundaryMockLLM{}
	h := startPipeHarness(t, Config{
		LLMClient: mock,
		Model:     "mock-acp-model",
		WorkDir:   t.TempDir(),
	})

	ctx := t.Context()
	if _, err := h.clientConn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	sessResp, err := h.clientConn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: h.srv.cfg.WorkDir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if _, err := h.clientConn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sessResp.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("probe subagent boundary")},
	}); err != nil {
		t.Fatalf("Prompt: %v", err)
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.seenTools) < 2 {
		t.Fatalf("expected >= 2 LLM calls, got %d", len(mock.seenTools))
	}
	for i, tools := range mock.seenTools {
		if len(tools) != 1 || tools[0] != "run_code" {
			t.Fatalf("ACP step %d exposed tools %v; MUST expose ONLY [run_code]", i, tools)
		}
	}
	joinedOut := strings.Join(mock.toolOut, "\n")
	if strings.Contains(joinedOut, `"reqErr":""`) || (!strings.Contains(joinedOut, "module not found") && !strings.Contains(joinedOut, "capability not found")) {
		t.Fatalf("expected require('subagent') to fail with module-not-found inside ACP session; toolOut=%s", joinedOut)
	}
	if strings.Contains(joinedOut, `"hasSubagentHelp":true`) {
		t.Fatalf("ACP help() unexpectedly advertised subagent capability; toolOut=%s", joinedOut)
	}
}
