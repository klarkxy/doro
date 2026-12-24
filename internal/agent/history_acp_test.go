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
		llm.AssistantMessage("",
			llm.ToolCall{ID: "c1", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"1"}`)},
			llm.ToolCall{ID: "c2", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"2"}`)},
		),
		llm.ToolResultMessage("c1", DefaultToolName, `{"status":"completed","result":1}`, false),
		llm.ToolResultMessage("c2", DefaultToolName, `{"status":"completed","result":2}`, false),
		llm.TextMessage(llm.RoleAssistant, "done 1"),
		llm.TextMessage(llm.RoleUser, "turn 2"),
		llm.AssistantMessage("",
			llm.ToolCall{ID: "c3", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"3"}`)},
		),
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
		if compacted[len(compacted)-1].TextContent() != "turn 3" {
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
	external[0].Blocks[0].Text = "MUTATED_OUTSIDE"

	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "next question"}, nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if len(seenMsgs) != 3 || seenMsgs[0].TextContent() != "prior context" || seenMsgs[2].TextContent() != "next question" {
		t.Fatalf("embedder handoff history corrupted or missing: %+v", seenMsgs)
	}

	// Mutating returned TurnResult.History must not mutate internal Loop.History().
	res.History[0].Blocks[0].Text = "MUTATED_RESULT"
	snap := loop.History()
	if snap[0].TextContent() != "prior context" {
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

func TestCloneMessagesAndValidatePairsWithBlocksAndProviderPayloads(t *testing.T) {
	orig := []llm.Message{
		llm.TextMessage(llm.RoleUser, "run two tools"),
		llm.BlocksMessage(
			llm.RoleAssistant,
			llm.ThinkingContentBlock("plan carefully", "sig-anth-42", llm.ProtocolAnthropic),
			llm.ProviderBlock(llm.ProtocolAnthropic, "redacted_thinking", json.RawMessage(`{"type":"redacted_thinking","data":"secret-blob"}`)),
			llm.TextBlock("executing"),
			llm.ToolCallBlock(llm.ToolCall{ID: "c1", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"1+1"}`)}),
			llm.ToolCallBlock(llm.ToolCall{ID: "c2", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"2+2"}`)}),
		),
		llm.ToolResultMessage("c1", DefaultToolName, `{"result":2}`, false),
		llm.ToolResultMessage("c2", DefaultToolName, `{"result":4}`, false),
	}

	if err := ValidateMessagePairs(orig); err != nil {
		t.Fatalf("ValidateMessagePairs(orig): %v", err)
	}

	// Verify multi-result RoleTool message also validates cleanly.
	multiResult := []llm.Message{
		orig[0],
		orig[1],
		llm.BlocksMessage(
			llm.RoleTool,
			llm.ToolResultBlock(llm.ToolResult{ToolCallID: "c1", Name: DefaultToolName, Content: "2"}),
			llm.ToolResultBlock(llm.ToolResult{ToolCallID: "c2", Name: DefaultToolName, Content: "4"}),
		),
	}
	if err := ValidateMessagePairs(multiResult); err != nil {
		t.Fatalf("ValidateMessagePairs(multiResult): %v", err)
	}

	// Verify invalid pairing cases fail cleanly.
	invalidCases := []struct {
		name string
		msgs []llm.Message
	}{
		{
			name: "missing tool_result block",
			msgs: []llm.Message{
				llm.AssistantMessage("", llm.ToolCall{ID: "c1", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"1"}`)}),
				{Role: llm.RoleTool},
			},
		},
		{
			name: "unmatched second tool_call",
			msgs: orig[:3],
		},
		{
			name: "unexpected tool_call_id",
			msgs: []llm.Message{
				llm.AssistantMessage("", llm.ToolCall{ID: "c1", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"1"}`)}),
				llm.ToolResultMessage("wrong_id", DefaultToolName, "1", false),
			},
		},
		{
			name: "duplicate tool_result for same call id",
			msgs: []llm.Message{
				llm.AssistantMessage("", llm.ToolCall{ID: "c1", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"1"}`)}),
				llm.ToolResultMessage("c1", DefaultToolName, "1", false),
				llm.ToolResultMessage("c1", DefaultToolName, "1", false),
			},
		},
		{
			name: "tool_result inside user message rejected",
			msgs: []llm.Message{
				llm.BlocksMessage(llm.RoleUser, llm.ToolResultBlock(llm.ToolResult{ToolCallID: "c1", Name: DefaultToolName, Content: "1"})),
			},
		},
		{
			name: "tool_call inside user message rejected",
			msgs: []llm.Message{
				llm.BlocksMessage(llm.RoleUser, llm.ToolCallBlock(llm.ToolCall{ID: "c1", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"1"}`)})),
			},
		},
		{
			name: "tool_result inside assistant message rejected",
			msgs: []llm.Message{
				llm.BlocksMessage(llm.RoleAssistant, llm.ToolResultBlock(llm.ToolResult{ToolCallID: "c1", Name: DefaultToolName, Content: "1"})),
			},
		},
	}
	for _, tc := range invalidCases {
		if err := ValidateMessagePairs(tc.msgs); err == nil {
			t.Errorf("%s: expected pairing error, got nil", tc.name)
		}
	}

	// Empty-ID + normal-ID tool calls must stay grouped atomically by WindowCompactor.
	mixedIDs := []llm.Message{
		llm.TextMessage(llm.RoleUser, "turn 1"),
		llm.AssistantMessage("",
			llm.ToolCall{ID: "", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"1"}`)},
			llm.ToolCall{ID: "c2", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"2"}`)},
		),
		llm.ToolResultMessage("", DefaultToolName, "1", false),
		llm.ToolResultMessage("c2", DefaultToolName, "2", false),
		llm.TextMessage(llm.RoleUser, "turn 2"),
	}
	if err := ValidateMessagePairs(mixedIDs); err != nil {
		t.Fatalf("ValidateMessagePairs(mixedIDs): %v", err)
	}
	for maxMsgs := 1; maxMsgs <= len(mixedIDs); maxMsgs++ {
		compacted, err := (WindowCompactor{MaxMessages: maxMsgs}).Compact(context.Background(), mixedIDs)
		if err != nil {
			t.Fatalf("Compact(MaxMessages=%d): %v", maxMsgs, err)
		}
		if err := ValidateMessagePairs(compacted); err != nil {
			t.Fatalf("Compact(MaxMessages=%d) split mixed-ID pair: %v\nmsgs=%+v", maxMsgs, err, compacted)
		}
	}

	// Deep copy safety: mutating cloned bytes/slices/pointers must not affect original.
	cloned := cloneMessages(orig)
	cloned[1].Blocks[0].Thinking.Signature = "MUTATED"
	cloned[1].Blocks[1].Provider.Data[0] = 'X'
	cloned[1].Blocks[3].ToolCall.Arguments[0] = 'Y'
	cloned[2].Blocks[0].ToolResult.Content = "MUTATED"

	if orig[1].Blocks[0].Thinking.Signature != "sig-anth-42" {
		t.Fatalf("orig thinking signature mutated")
	}
	if string(orig[1].Blocks[1].Provider.Data) != `{"type":"redacted_thinking","data":"secret-blob"}` {
		t.Fatalf("orig provider data mutated: %s", orig[1].Blocks[1].Provider.Data)
	}
	if string(orig[1].Blocks[3].ToolCall.Arguments) != `{"code":"1+1"}` {
		t.Fatalf("orig tool_call arguments mutated: %s", orig[1].Blocks[3].ToolCall.Arguments)
	}
	if orig[2].ToolResult().Content != `{"result":2}` {
		t.Fatalf("orig tool_result mutated")
	}
}

func TestLoopPreservesOrderedBlocksAndIsolatesProviderPayloadFromPublicEvents(t *testing.T) {
	const (
		privateSig  = "sig_loop_private_123"
		privateBlob = "redacted_loop_private_456"
	)

	var step2Messages []llm.Message
	mockLLM := llm.NewMockClient(
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventThinkingDelta, Thinking: "thought"})
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "step 1 text"})
			tc := llm.ToolCall{ID: "call_blk_1", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"40+2"}`)}
			return llm.Response{
				Model:    "claude-sonnet-4-5",
				Content:  "step 1 text",
				Thinking: "thought",
				Blocks: []llm.ContentBlock{
					llm.ThinkingContentBlock("thought", privateSig, llm.ProtocolAnthropic),
					llm.ProviderBlock(llm.ProtocolAnthropic, "redacted_thinking", json.RawMessage(`{"type":"redacted_thinking","data":"`+privateBlob+`"}`)),
					llm.TextBlock("step 1 text"),
					llm.ToolCallBlock(tc),
				},
				ToolCalls:  []llm.ToolCall{tc},
				StopReason: llm.StopReasonToolUse,
			}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			step2Messages = llm.CloneMessages(req.Messages)
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "42"})
			return llm.Response{
				Model:      "claude-sonnet-4-5",
				Content:    "42",
				Blocks:     []llm.ContentBlock{llm.TextBlock("42")},
				StopReason: llm.StopReasonEndTurn,
			}, nil
		},
	)

	loop, err := NewLoop(Config{
		Client: mockLLM,
		Runner: RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
			return ExecResult{Status: StatusCompleted, HasResult: true, Value: 42}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}

	var eventDump strings.Builder
	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "compute"}, func(ev Event) error {
		raw, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		eventDump.Write(raw)
		eventDump.WriteByte('\n')
		return nil
	})
	if err != nil || res.StopReason != StopCompleted {
		t.Fatalf("RunTurn failed: res=%+v err=%v", res, err)
	}

	// Public ACP-shaped event stream must never leak private provider payload or signature.
	if strings.Contains(eventDump.String(), privateSig) || strings.Contains(eventDump.String(), privateBlob) {
		t.Fatalf("private provider payload leaked into public agent.Event stream: %s", eventDump.String())
	}

	// Step 2 must receive the exact ordered assistant blocks (thinking + provider + text + tool_call) and paired tool_result.
	if len(step2Messages) != 3 {
		t.Fatalf("len(step2Messages) = %d, want 3", len(step2Messages))
	}
	asst := step2Messages[1]
	wantOrder := []llm.BlockType{llm.BlockThinking, llm.BlockProvider, llm.BlockText, llm.BlockToolCall}
	if len(asst.Blocks) != len(wantOrder) {
		t.Fatalf("step2 assistant blocks = %+v, want %d blocks", asst.Blocks, len(wantOrder))
	}
	for i, wt := range wantOrder {
		if asst.Blocks[i].Type != wt {
			t.Fatalf("asst.Blocks[%d].Type = %q, want %q", i, asst.Blocks[i].Type, wt)
		}
	}
	if asst.Blocks[0].Thinking.Signature != privateSig || !strings.Contains(string(asst.Blocks[1].Provider.Data), privateBlob) {
		t.Fatalf("step2 assistant lost private thinking/provider payload: %+v", asst.Blocks)
	}
	if tr := step2Messages[2].ToolResult(); tr == nil || tr.ToolCallID != "call_blk_1" {
		t.Fatalf("step2 tool result linkage broken: %+v", step2Messages[2])
	}
}
