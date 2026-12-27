package acp

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/mode"
)

func TestACPBackgroundWarningsInToolUpdate(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	page := mode.NewSyncFunc("page", func(_ context.Context, args []any) (any, error) {
		return mode.HostResult{Value: 42, SourceWarning: &mode.SourceWarning{
			Source: "probe", Truncated: true, NextOffset: int(args[0].(int64)),
		}}, nil
	})
	if err := reg.RegisterNative("probe", map[string]any{"page": page}); err != nil {
		t.Fatal(err)
	}
	mock := llm.NewMockClient(
		func(context.Context, llm.Request, func(llm.Event) error) (llm.Response, error) {
			return llm.Response{ToolCalls: []llm.ToolCall{
				{ID: "start", Name: agent.DefaultToolName, Arguments: json.RawMessage(`{"code":"let release; const saved = new Promise(r => { release = r }).then(() => { for(let i=1; i<=9; i++) require('probe').page(i) })"}`)},
				{ID: "collect", Name: agent.DefaultToolName, Arguments: json.RawMessage(`{"code":"release(); await saved; 42"}`)},
			}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(context.Context, llm.Request, func(llm.Event) error) (llm.Response, error) {
			return llm.Response{Content: "done", StopReason: llm.StopReasonEndTurn}, nil
		},
	)
	dir := t.TempDir()
	h := startPipeHarness(t, Config{LLMClient: mock, WorkDir: dir, ModeOptions: mode.Options{Modules: reg}})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := h.clientConn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
		t.Fatal(err)
	}
	s, err := h.clientConn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: dir, McpServers: []acpsdk.McpServer{}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.clientConn.Prompt(ctx, acpsdk.PromptRequest{SessionId: s.SessionId, Prompt: []acpsdk.ContentBlock{acpsdk.TextBlock("collect")}})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range h.client.snapshotUpdates() {
		u := n.Update.ToolCallUpdate
		if u == nil || u.ToolCallId != "collect" {
			continue
		}
		raw, ok := u.RawOutput.Value()
		var receipt mode.Result
		if !ok || json.Unmarshal(raw, &receipt) != nil || receipt.Truncated || len(receipt.BackgroundSourceWarnings) != 8 ||
			receipt.BackgroundSourceWarnings[0].TurnSeq != 1 || receipt.BackgroundSourceWarningsDropped != 1 {
			t.Fatalf("unexpected ACP output: %s", raw)
		}
		return
	}
	t.Fatal("missing ACP tool update")
}
