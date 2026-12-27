package window

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/tui"
	"github.com/klarkxy/doro/mode"
)

func TestNestedInterruptCannotResumeOuterCatch(t *testing.T) {
	client := llm.NewMockClient(func(ctx context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		tc := llm.ToolCall{ID: "ask", Name: agent.DefaultToolName, Arguments: json.RawMessage(`{"code":"await user.ask('continue?')"}`)}
		_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
		_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
		return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
	})
	win, err := New(Config{
		Agent: &DoroConfig{Client: client, Model: "m1"},
		UserAsker: TUIUserAsker(func(context.Context, int, string, bool) (string, error) {
			return "", tui.ErrInterrupted
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer win.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, _ = win.Submit(ctx, tui.SubmitRequest{Actor: "user", Code: `
		globalThis.marker = "kept";
		try { await doro.ask("question") } catch (e) { globalThis.marker = "caught" }
		globalThis.marker = "continued"
	`}, nil)
	res, err := win.currentSession().Submit(ctx, mode.Request{Actor: "user", Code: "globalThis.marker"})
	if err != nil || res.Value != "kept" || len(client.Requests()) != 1 {
		t.Fatalf("outer JS resumed or the window was lost: value=%v requests=%d err=%v", res.Value, len(client.Requests()), err)
	}
}
