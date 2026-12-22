package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/mode"
)

func TestWindowCompactorNeverSplitsToolPairs(t *testing.T) {
	history := []llm.Message{
		llm.TextMessage(llm.RoleSystem, "system rule"),
		llm.TextMessage(llm.RoleUser, "turn 1"),
		{
			Role: llm.RoleAssistant,
			ToolCalls: []llm.ToolCall{
				{ID: "c1", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"1"}`)},
				{ID: "c2", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"2"}`)},
			},
		},
		llm.ToolResultMessage("c1", DefaultToolName, `{"status":"completed","result":1}`, false),
		llm.ToolResultMessage("c2", DefaultToolName, `{"status":"completed","result":2}`, false),
		llm.TextMessage(llm.RoleAssistant, "done 1"),
		llm.TextMessage(llm.RoleUser, "turn 2"),
		{
			Role: llm.RoleAssistant,
			ToolCalls: []llm.ToolCall{
				{ID: "c3", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"3"}`)},
			},
		},
		llm.ToolResultMessage("c3", DefaultToolName, `{"status":"completed","result":3}`, false),
		llm.TextMessage(llm.RoleUser, "turn 3"),
	}

	if err := ValidateMessagePairs(history); err != nil {
		t.Fatalf("initial history invalid: %v", err)
	}

	for maxMsgs := 1; maxMsgs <= len(history)+1; maxMsgs++ {
		compacted, err := (WindowCompactor{MaxMessages: maxMsgs}).Compact(context.Background(), history)
		if err != nil {
			t.Fatalf("Compact(MaxMessages=%d): %v", maxMsgs, err)
		}
		if err := ValidateMessagePairs(compacted); err != nil {
			t.Fatalf("Compact(MaxMessages=%d) split tool_use/tool_result pair: %v\nmsgs=%+v", maxMsgs, err, compacted)
		}
		if len(compacted) == 0 || compacted[0].Role != llm.RoleSystem {
			t.Fatalf("Compact(MaxMessages=%d) lost system message: %+v", maxMsgs, compacted)
		}
		if compacted[len(compacted)-1].Content != "turn 3" {
			t.Fatalf("Compact(MaxMessages=%d) dropped latest user turn: %+v", maxMsgs, compacted)
		}
	}

	for maxChars := 10; maxChars <= 400; maxChars += 25 {
		compacted, err := (WindowCompactor{MaxChars: maxChars}).Compact(context.Background(), history)
		if err != nil {
			t.Fatalf("Compact(MaxChars=%d): %v", maxChars, err)
		}
		if err := ValidateMessagePairs(compacted); err != nil {
			t.Fatalf("Compact(MaxChars=%d) split pair: %v", maxChars, err)
		}
	}
}

func TestEmbedderHistoryTakeoverHandoffAndBadCompactorGuard(t *testing.T) {
	var seenMsgs []llm.Message
	mockLLM := llm.NewMockClient(
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			seenMsgs = req.Messages
			return llm.Response{Content: "ack"}, nil
		},
	)

	loop, err := NewLoop(Config{
		Client: mockLLM,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Embedder hands off external history directly into SetHistory and mutates its own slice afterward.
	external := []llm.Message{
		llm.TextMessage(llm.RoleUser, "prior context"),
		llm.TextMessage(llm.RoleAssistant, "prior answer"),
	}
	loop.SetHistory(external)
	external[0].Content = "MUTATED_OUTSIDE"

	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "next question"}, nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if len(seenMsgs) != 3 || seenMsgs[0].Content != "prior context" || seenMsgs[2].Content != "next question" {
		t.Fatalf("embedder handoff history corrupted or missing: %+v", seenMsgs)
	}

	// Mutating returned TurnResult.History must not mutate internal Loop.History().
	res.History[0].Content = "MUTATED_RESULT"
	snap := loop.History()
	if snap[0].Content != "prior context" {
		t.Fatalf("Loop internal history mutated through TurnResult.History")
	}

	// Compactor that illegally splits tool_use / tool_result is rejected cleanly.
	badLoop, err := NewLoop(Config{
		Client: llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			return llm.Response{Content: "unreachable"}, nil
		}),
		Compactor: CompactorFunc(func(ctx context.Context, messages []llm.Message) ([]llm.Message, error) {
			return []llm.Message{llm.ToolResultMessage("orphan", DefaultToolName, "{}", false)}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := badLoop.RunTurn(context.Background(), TurnInput{UserMessage: "hi"}, nil); err == nil || !strings.Contains(err.Error(), "pairing") {
		t.Fatalf("expected pairing guard error, got %v", err)
	}
}

func TestACPShapedEventStreamJSONRoundTripAndNullableUsage(t *testing.T) {
	mockLLM := llm.NewMockClient(
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventThinkingDelta, Thinking: "plan"})
			u := llm.Usage{InputTokens: llm.Int64Ptr(10), OutputTokens: llm.Int64Ptr(5)}
			_ = emit(llm.Event{Type: llm.EventUsage, Model: "acp-model-1", Usage: &u})
			return llm.Response{
				Model: "acp-model-1",
				ToolCalls: []llm.ToolCall{{
					ID:        "call_acp_1",
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"code":"42"}`),
				}},
				Usage:      u,
				StopReason: llm.StopReasonToolUse,
			}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "42"})
			return llm.Response{
				Model:      "acp-model-1",
				Content:    "42",
				StopReason: llm.StopReasonEndTurn,
			}, nil
		},
	)

	runner := RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
		return ExecResult{
			Status:         StatusCompleted,
			HasResult:      true,
			Value:          42,
			Logs:           []mode.LogEntry{{Level: "log", Message: "fg"}},
			BackgroundLogs: []mode.LogEntry{{Level: "log", Message: "bg"}},
		}, nil
	})

	loop, err := NewLoop(Config{
		Client: mockLLM,
		Runner: runner,
		PermissionDecider: PermissionDeciderFunc(func(ctx context.Context, req PermissionRequest) (PermissionReply, error) {
			return PermissionReply{Decision: PermissionAllow}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}

	var (
		lines []string
		types []EventType
		prev  int64
	)
	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "answer"}, func(ev Event) error {
		if ev.Seq <= prev {
			t.Errorf("non-monotonic seq: %d <= %d", ev.Seq, prev)
		}
		prev = ev.Seq
		if ev.Timestamp.IsZero() {
			t.Errorf("event %d missing timestamp", ev.Seq)
		}
		raw, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		lines = append(lines, string(raw))
		types = append(types, ev.Type)
		return nil
	})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.StopReason != StopCompleted {
		t.Fatalf("StopReason = %q, want completed", res.StopReason)
	}

	wantOrder := []EventType{
		EventThinkingDelta,
		EventUsage,
		EventToolCallStart,
		EventPermissionRequest,
		EventPermissionReply,
		EventBackgroundLogs,
		EventToolCallResult,
		EventTextDelta,
		EventTurnEnd,
	}
	if len(types) != len(wantOrder) {
		t.Fatalf("event types = %v, want %v", types, wantOrder)
	}
	for i := range wantOrder {
		if types[i] != wantOrder[i] {
			t.Fatalf("event[%d] = %q, want %q (all=%v)", i, types[i], wantOrder[i], types)
		}
	}

	// Confirm nullable usage fields (total_tokens/cache_*) were NOT zero-filled in serialized JSON.
	for _, line := range lines {
		if strings.Contains(line, `"type":"usage"`) || strings.Contains(line, `"type":"turn_end"`) {
			if strings.Contains(line, `"total_tokens":0`) || strings.Contains(line, `"cache_read_tokens":0`) {
				t.Fatalf("missing usage field was zero-filled in JSON: %s", line)
			}
		}
	}
}
