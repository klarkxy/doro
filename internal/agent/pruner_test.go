package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/llm"
)

type capMockClient struct {
	proto  llm.Protocol
	caps   llm.Capabilities
	stream func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error)
}

func (c *capMockClient) Protocol() llm.Protocol { return c.proto }
func (c *capMockClient) Capabilities(string) llm.Capabilities {
	return c.caps
}
func (c *capMockClient) Stream(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
	return c.stream(ctx, req, emit)
}

func boolPtr(v bool) *bool { return &v }

func TestThinkingPruner_BatchPrunesHistoricalThinkingPreservingAllOtherContent(t *testing.T) {
	bigThought1 := strings.Repeat("reasoning-turn-1 ", 60) // ~1020 chars (~255 tokens)
	bigThought2 := strings.Repeat("reasoning-turn-2 ", 60) // ~1020 chars (~255 tokens)

	okCall := llm.ToolCall{ID: "call_ok", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"const a = 1 + 1; a"}`)}
	failCall := llm.ToolCall{ID: "call_fail", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"missingVar + 1"}`)}

	initial := []llm.Message{
		llm.TextMessage(llm.RoleUser, "turn 1 user prompt"),
		llm.BlocksMessage(llm.RoleAssistant,
			llm.ThinkingContentBlock(bigThought1, "", llm.ProtocolOpenAI),
			llm.TextBlock("checking ok script"),
			llm.ToolCallBlock(okCall),
		),
		llm.ToolResultMessage("call_ok", DefaultToolName, `{"status":"completed","has_result":true,"result":2}`, false),
		llm.BlocksMessage(llm.RoleAssistant,
			llm.ThinkingContentBlock(bigThought2, "", llm.ProtocolOpenAI),
			llm.TextBlock("trying failing script"),
			llm.ToolCallBlock(failCall),
		),
		llm.ToolResultMessage("call_fail", DefaultToolName, `{"status":"runtime_error","error":{"message":"missingVar is not defined"}}`, true),
		llm.TextMessage(llm.RoleAssistant, "turn 1 final answer"),
	}

	var sentMsgs []llm.Message
	client := &capMockClient{
		proto: llm.ProtocolOpenAI,
		caps:  llm.Capabilities{ContextWindow: 1000, MaxOutputTokens: 100},
		stream: func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			sentMsgs = llm.CloneMessages(req.Messages)
			return llm.Response{
				Content: "turn 2 answer",
				Usage:   llm.Usage{InputTokens: llm.Int64Ptr(300), OutputTokens: llm.Int64Ptr(20)},
			}, nil
		},
	}

	loop, err := NewLoop(Config{
		Client:         client,
		Model:          "gpt-test",
		MaxTokens:      100, // AvailableWindow = 900; initial ~760 tokens (> 75% of 900 = 675)
		Compactor:      NewThinkingPruner(ThinkingPrunerConfig{}),
		InitialHistory: initial,
	})
	if err != nil {
		t.Fatal(err)
	}

	var prunedEvents []ContextPrunedEvent
	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "turn 2 user prompt"}, func(ev Event) error {
		if ev.Type == EventContextPruned && ev.ContextPruned != nil {
			prunedEvents = append(prunedEvents, *ev.ContextPruned)
		}
		return nil
	})
	if err != nil || res.StopReason != StopCompleted {
		t.Fatalf("RunTurn failed: res=%+v err=%v", res, err)
	}

	if len(prunedEvents) != 1 {
		t.Fatalf("expected 1 batch context_pruned event, got %d: %+v", len(prunedEvents), prunedEvents)
	}
	pe := prunedEvents[0]
	if pe.Step != 1 || pe.RemovedBlocks != 2 || pe.Source != OccupancySourceHeuristic || pe.ContextWindow != 1000 || pe.AvailableWindow != 900 {
		t.Fatalf("unexpected context_pruned event: %+v", pe)
	}
	// Heuristic estimates are low-confidence (Reliable=false) so EstimatedTokensBefore/After are omitted.
	if pe.EstimatedTokensBefore != nil || pe.EstimatedTokensAfter != nil {
		t.Fatalf("heuristic context_pruned should omit unreliable token estimates, got %+v", pe)
	}

	// Verify BOTH historical thinking blocks were removed, while ALL user inputs,
	// assistant texts, successful AND failed scripts, and tool results stayed intact.
	if len(sentMsgs) != len(initial)+1 {
		t.Fatalf("message count changed: got %d, want %d", len(sentMsgs), len(initial)+1)
	}
	if sentMsgs[0].TextContent() != "turn 1 user prompt" || sentMsgs[6].TextContent() != "turn 2 user prompt" {
		t.Fatalf("user messages mutated: %+v", sentMsgs)
	}
	if sentMsgs[1].ThinkingContent() != "" || sentMsgs[3].ThinkingContent() != "" {
		t.Fatalf("expected historical thinking blocks pruned, got %q and %q", sentMsgs[1].ThinkingContent(), sentMsgs[3].ThinkingContent())
	}
	if sentMsgs[1].TextContent() != "checking ok script" || sentMsgs[3].TextContent() != "trying failing script" || sentMsgs[5].TextContent() != "turn 1 final answer" {
		t.Fatalf("assistant text mutated after pruning")
	}
	okCalls := sentMsgs[1].ToolCalls()
	failCalls := sentMsgs[3].ToolCalls()
	if len(okCalls) != 1 || string(okCalls[0].Arguments) != string(okCall.Arguments) {
		t.Fatalf("successful script mutated: %+v", okCalls)
	}
	if len(failCalls) != 1 || string(failCalls[0].Arguments) != string(failCall.Arguments) {
		t.Fatalf("failed script mutated: %+v", failCalls)
	}
	if tr := sentMsgs[2].ToolResult(); tr == nil || tr.IsError || !strings.Contains(tr.Content, `"result":2`) {
		t.Fatalf("successful tool_result mutated: %+v", tr)
	}
	if tr := sentMsgs[4].ToolResult(); tr == nil || !tr.IsError || !strings.Contains(tr.Content, "missingVar") {
		t.Fatalf("failed tool_result mutated: %+v", tr)
	}
}

func TestThinkingPruner_ProtocolRetentionConstraints(t *testing.T) {
	t.Run("anthropic_preserves_active_turn_thinking_and_redacted_thinking", func(t *testing.T) {
		big := strings.Repeat("thought ", 160) // ~1280 chars
		redacted := llm.ProviderBlock(llm.ProtocolAnthropic, "redacted_thinking", json.RawMessage(`{"type":"redacted_thinking","data":"opaque123"}`))
		tc := llm.ToolCall{ID: "c1", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"1"}`)}

		msgs := []llm.Message{
			llm.TextMessage(llm.RoleUser, "old user turn"),
			llm.BlocksMessage(llm.RoleAssistant,
				llm.ThinkingContentBlock(big, "sig_old", llm.ProtocolAnthropic),
				redacted,
				llm.TextBlock("old answer"),
			),
			llm.TextMessage(llm.RoleUser, "active user turn"),
			llm.BlocksMessage(llm.RoleAssistant,
				llm.ThinkingContentBlock(big, "sig_active", llm.ProtocolAnthropic),
				redacted,
				llm.ToolCallBlock(tc),
			),
			llm.ToolResultMessage("c1", DefaultToolName, `{"status":"completed","result":1}`, false),
		}

		pruner := NewThinkingPruner(ThinkingPrunerConfig{ContextWindow: 1000, ReservedOutputTokens: 100})
		pol := llm.DefaultReasoningPrunePolicy(llm.ProtocolAnthropic, llm.CompatConfig{})
		est := estimateContextOccupancy(nil, msgs, "", nil, llm.ProtocolAnthropic, 1000, 100, 0, 0)
		res := pruner.evaluateAndPrune(msgs, est, pol, 0)

		if !res.Pruned || res.RemovedBlocks != 1 {
			t.Fatalf("expected exactly 1 old Anthropic thinking block pruned, got pruned=%v removed=%d", res.Pruned, res.RemovedBlocks)
		}
		// Historical turn: signed thinking pruned, redacted_thinking preserved, text preserved.
		if res.Messages[1].ThinkingContent() != "" {
			t.Fatalf("expected historical Anthropic thinking pruned")
		}
		if len(res.Messages[1].ProviderPayloadsFor(llm.ProtocolAnthropic)) != 1 {
			t.Fatalf("historical redacted_thinking BlockProvider must be preserved")
		}
		// Active turn: signed thinking AND redacted_thinking AND tool call all preserved.
		if res.Messages[3].ThinkingContent() != big {
			t.Fatalf("active-turn Anthropic signed thinking must be preserved")
		}
		if len(res.Messages[3].ProviderPayloadsFor(llm.ProtocolAnthropic)) != 1 {
			t.Fatalf("active-turn redacted_thinking BlockProvider must be preserved")
		}
		if len(res.Messages[3].ToolCalls()) != 1 {
			t.Fatalf("active-turn tool call must be preserved")
		}
	})

	t.Run("deepseek_preserve_turn_reasoning_keeps_active_turn_prunes_prior_turn", func(t *testing.T) {
		big := strings.Repeat("reason ", 220)
		tc := llm.ToolCall{ID: "ds1", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"1"}`)}
		msgs := []llm.Message{
			llm.TextMessage(llm.RoleUser, "turn 1"),
			llm.BlocksMessage(llm.RoleAssistant,
				llm.ThinkingContentBlock(big, "", llm.ProtocolOpenAI),
				llm.TextBlock("reply 1"),
			),
			llm.TextMessage(llm.RoleUser, "turn 2"),
			llm.BlocksMessage(llm.RoleAssistant,
				llm.ThinkingContentBlock(big, "", llm.ProtocolOpenAI),
				llm.ToolCallBlock(tc),
			),
			llm.ToolResultMessage("ds1", DefaultToolName, `{"status":"completed","result":1}`, false),
		}

		pruner := NewThinkingPruner(ThinkingPrunerConfig{ContextWindow: 1000, ReservedOutputTokens: 100})
		// DeepSeek Reasoner defaults to PreserveTurnReasoning=true even without explicit compat flag.
		pol := llm.DefaultReasoningPrunePolicyForModel(llm.ProtocolOpenAI, "deepseek-reasoner", llm.CompatConfig{})
		est := estimateContextOccupancy(nil, msgs, "", nil, llm.ProtocolOpenAI, 1000, 100, 0, 0)
		res := pruner.evaluateAndPrune(msgs, est, pol, 0)

		if !res.Pruned || res.RemovedBlocks != 1 {
			t.Fatalf("expected 1 prior-turn thinking pruned, got pruned=%v removed=%d", res.Pruned, res.RemovedBlocks)
		}
		if res.Messages[1].ThinkingContent() != "" {
			t.Fatalf("prior-turn thinking should have been pruned")
		}
		if res.Messages[3].ThinkingContent() != big {
			t.Fatalf("active-turn thinking must be preserved when PreserveTurnReasoning=true")
		}
	})

	t.Run("openai_preserves_signed_foreign_provider_and_unknown_blocks", func(t *testing.T) {
		big := strings.Repeat("thought ", 180)
		tc := llm.ToolCall{ID: "oa1", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"1"}`)}
		unknownBlock := llm.ContentBlock{Type: llm.BlockType("custom_future_block"), Text: "opaque"}
		encProvider := llm.ProviderBlock(llm.ProtocolOpenAI, "encrypted_reasoning", json.RawMessage(`{"encrypted_content":"abc"}`))

		msgs := []llm.Message{
			llm.TextMessage(llm.RoleUser, "turn 1"),
			llm.BlocksMessage(llm.RoleAssistant,
				llm.ThinkingContentBlock(big, "", llm.ProtocolOpenAI),               // removable
				llm.ThinkingContentBlock("signed", "sig_xyz", llm.ProtocolOpenAI),   // signed on non-Anthropic -> KEEP
				llm.ThinkingContentBlock("foreign", "", llm.ProtocolAnthropic),      // foreign protocol -> KEEP
				encProvider,                                                          // BlockProvider -> KEEP
				unknownBlock,                                                         // unknown BlockType -> KEEP
				llm.ToolCallBlock(tc),
			),
			llm.ToolResultMessage("oa1", DefaultToolName, `{"status":"completed","result":1}`, false),
		}

		pruner := NewThinkingPruner(ThinkingPrunerConfig{ContextWindow: 600, ReservedOutputTokens: 100})
		pol := llm.DefaultReasoningPrunePolicy(llm.ProtocolOpenAI, llm.CompatConfig{
			PreserveTurnReasoning: boolPtr(false),
		})
		est := estimateContextOccupancy(nil, msgs, "", nil, llm.ProtocolOpenAI, 600, 100, 0, 0)
		res := pruner.evaluateAndPrune(msgs, est, pol, 0)

		if !res.Pruned || res.RemovedBlocks != 1 {
			t.Fatalf("expected only the 1 plain unsigned OpenAI thinking block pruned, got pruned=%v removed=%d", res.Pruned, res.RemovedBlocks)
		}
		// Remaining blocks in assistant message: signed, foreign, provider, unknown, tool_call = 5 blocks.
		if len(res.Messages[1].Blocks) != 5 {
			t.Fatalf("expected 5 preserved blocks, got %d: %+v", len(res.Messages[1].Blocks), res.Messages[1].Blocks)
		}
	})

	t.Run("unknown_protocol_preserves_all_thinking_and_never_creates_empty_assistant", func(t *testing.T) {
		big := strings.Repeat("thought ", 220)
		msgs := []llm.Message{
			llm.TextMessage(llm.RoleUser, "turn 1"),
			llm.BlocksMessage(llm.RoleAssistant,
				llm.ThinkingContentBlock(big, "", ""),
				llm.TextBlock("reply"),
			),
			llm.TextMessage(llm.RoleUser, "turn 2"),
		}
		pruner := NewThinkingPruner(ThinkingPrunerConfig{ContextWindow: 500, ReservedOutputTokens: 100})
		pol := llm.DefaultReasoningPrunePolicy("", llm.CompatConfig{})
		est := estimateContextOccupancy(nil, msgs, "", nil, "", 500, 100, 0, 0)
		res := pruner.evaluateAndPrune(msgs, est, pol, 0)
		if res.Pruned || res.RemovedBlocks != 0 {
			t.Fatalf("unknown protocol must preserve all thinking blocks, got pruned=%v removed=%d", res.Pruned, res.RemovedBlocks)
		}

		// Thinking-only assistant message must not be emptied into an invalid shell even on concrete protocol.
		thinkingOnly := []llm.Message{
			llm.TextMessage(llm.RoleUser, "turn 1"),
			llm.BlocksMessage(llm.RoleAssistant, llm.ThinkingContentBlock(big, "", llm.ProtocolOpenAI)),
			llm.TextMessage(llm.RoleUser, "turn 2"),
		}
		polOA := llm.DefaultReasoningPrunePolicy(llm.ProtocolOpenAI, llm.CompatConfig{})
		estOA := estimateContextOccupancy(nil, thinkingOnly, "", nil, llm.ProtocolOpenAI, 500, 100, 0, 0)
		resOA := pruner.evaluateAndPrune(thinkingOnly, estOA, polOA, 0)
		if resOA.Pruned || len(resOA.Messages[1].Blocks) != 1 {
			t.Fatalf("thinking-only assistant message must not be emptied, got pruned=%v blocks=%d", resOA.Pruned, len(resOA.Messages[1].Blocks))
		}
	})
}

func TestThinkingPruner_NoRepeatedRewriteWhenNoNewRemovableBlocks(t *testing.T) {
	bigThought := strings.Repeat("old-thought ", 100) // ~1200 chars (~300 tokens)
	bigPayload := strings.Repeat("kept-text ", 220)   // ~2200 chars (~550 tokens) -> stays >= 75% of 900 after prune

	initial := []llm.Message{
		llm.TextMessage(llm.RoleUser, "old user"),
		llm.BlocksMessage(llm.RoleAssistant,
			llm.ThinkingContentBlock(bigThought, "", llm.ProtocolOpenAI),
			llm.TextBlock(bigPayload),
		),
	}

	step := 0
	client := &capMockClient{
		proto: llm.ProtocolOpenAI,
		caps:  llm.Capabilities{ContextWindow: 1000, MaxOutputTokens: 100},
		stream: func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			step++
			if step == 1 {
				return llm.Response{
					Blocks: []llm.ContentBlock{
						llm.ThinkingContentBlock("active thought kept by PreserveTurnReasoning", "", llm.ProtocolOpenAI),
						llm.ToolCallBlock(llm.ToolCall{ID: "c1", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"1"}`)}),
					},
					Usage: llm.Usage{InputTokens: llm.Int64Ptr(680), OutputTokens: llm.Int64Ptr(20)},
				}, nil
			}
			return llm.Response{
				Content: "done",
				Usage:   llm.Usage{InputTokens: llm.Int64Ptr(720), OutputTokens: llm.Int64Ptr(10)},
			}, nil
		},
	}

	pruner := NewThinkingPruner(ThinkingPrunerConfig{})
	loop, err := NewLoop(Config{
		Client:         client,
		Runner:         RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) { return ExecResult{Status: StatusCompleted, HasResult: true, Value: 1}, nil }),
		MaxTokens:      100, // AvailableWindow = 900
		Compat:         llm.CompatConfig{PreserveTurnReasoning: boolPtr(true)},
		Compactor:      pruner,
		InitialHistory: initial,
	})
	if err != nil {
		t.Fatal(err)
	}

	var pruneCount int
	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "continue"}, func(ev Event) error {
		if ev.Type == EventContextPruned {
			pruneCount++
		}
		return nil
	})
	if err != nil || res.StopReason != StopCompleted {
		t.Fatalf("RunTurn failed: res=%+v err=%v", res, err)
	}
	if pruneCount != 1 {
		t.Fatalf("expected exactly 1 prune pass (step 2 had no new removable blocks), got %d", pruneCount)
	}
}

func TestThinkingPruner_SkipsWhenContextWindowUnknown(t *testing.T) {
	bigThought := strings.Repeat("huge-thought ", 500)
	initial := []llm.Message{
		llm.TextMessage(llm.RoleUser, "turn 1"),
		llm.BlocksMessage(llm.RoleAssistant,
			llm.ThinkingContentBlock(bigThought, "", llm.ProtocolOpenAI),
			llm.TextBlock("reply 1"),
		),
	}

	var sent []llm.Message
	client := &capMockClient{
		proto: llm.ProtocolOpenAI,
		caps:  llm.Capabilities{ContextWindow: 0}, // unknown!
		stream: func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			sent = llm.CloneMessages(req.Messages)
			return llm.Response{Content: "ok"}, nil
		},
	}

	loop, err := NewLoop(Config{
		Client:         client,
		Compactor:      NewThinkingPruner(ThinkingPrunerConfig{}),
		InitialHistory: initial,
	})
	if err != nil {
		t.Fatal(err)
	}

	var pruned, reminders int
	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "turn 2"}, func(ev Event) error {
		if ev.Type == EventContextPruned {
			pruned++
		}
		if ev.Type == EventLimitReminder {
			reminders++
		}
		return nil
	})
	if err != nil || res.StopReason != StopCompleted {
		t.Fatalf("RunTurn failed: res=%+v err=%v", res, err)
	}
	if pruned != 0 || reminders != 0 {
		t.Fatalf("unknown context_window must skip pruning and reminders, got pruned=%d reminders=%d", pruned, reminders)
	}
	if sent[1].ThinkingContent() != bigThought {
		t.Fatalf("thinking block was modified despite unknown context_window")
	}
}

func TestThinkingPruner_CustomCompactorOverridesWithoutDoubleRunning(t *testing.T) {
	bigThought := strings.Repeat("thought ", 400)
	initial := []llm.Message{
		llm.TextMessage(llm.RoleUser, "turn 1"),
		llm.BlocksMessage(llm.RoleAssistant,
			llm.ThinkingContentBlock(bigThought, "", llm.ProtocolOpenAI),
			llm.TextBlock("reply 1"),
		),
	}

	customCalls := 0
	client := &capMockClient{
		proto: llm.ProtocolOpenAI,
		caps:  llm.Capabilities{ContextWindow: 1000, MaxOutputTokens: 100},
		stream: func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			if req.Messages[1].ThinkingContent() != bigThought {
				t.Errorf("default ThinkingPruner should not have pruned when custom Compactor is configured")
			}
			return llm.Response{Content: "ok"}, nil
		},
	}

	loop, err := NewLoop(Config{
		Client:    client,
		MaxTokens: 100,
		Compactor: CompactorFunc(func(ctx context.Context, msgs []llm.Message) ([]llm.Message, error) {
			customCalls++
			return msgs, nil
		}),
		InitialHistory: initial,
	})
	if err != nil {
		t.Fatal(err)
	}

	var pruned int
	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "turn 2"}, func(ev Event) error {
		if ev.Type == EventContextPruned {
			pruned++
		}
		return nil
	})
	if err != nil || res.StopReason != StopCompleted {
		t.Fatalf("RunTurn failed: res=%+v err=%v", res, err)
	}
	if customCalls != 1 || pruned != 0 {
		t.Fatalf("expected custom compactor called once and 0 context_pruned events, got custom=%d pruned=%d", customCalls, pruned)
	}
}

func TestThinkingPruner_ContextLimitReminderAt90PercentAndErrorOver100Percent(t *testing.T) {
	t.Run("still_above_90_percent_after_prune_emits_context_limit_reminder", func(t *testing.T) {
		// AvailableWindow = 1000 - 100 = 900.
		// Non-prunable text + default toolDef overhead lands squarely in [90%, 100%] after pruning 80 tokens of thinking.
		removableThought := strings.Repeat("t", 320) // ~80 tokens
		heavyText := strings.Repeat("a", 2650)       // ~663 tokens + ~180 overhead => ~843 tokens (~94% of 900)

		initial := []llm.Message{
			llm.TextMessage(llm.RoleUser, "old user"),
			llm.BlocksMessage(llm.RoleAssistant,
				llm.ThinkingContentBlock(removableThought, "", llm.ProtocolOpenAI),
				llm.TextBlock(heavyText),
			),
		}

		var sawReminderInReq bool
		client := &capMockClient{
			proto: llm.ProtocolOpenAI,
			caps:  llm.Capabilities{ContextWindow: 1000, MaxOutputTokens: 100},
			stream: func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				last := req.Messages[len(req.Messages)-1]
				sawReminderInReq = last.Role == llm.RoleUser && strings.Contains(last.TextContent(), "System context limit notice")
				return llm.Response{Content: "synthesized answer"}, nil
			},
		}

		loop, err := NewLoop(Config{
			Client:         client,
			MaxTokens:      100,
			Compactor:      NewThinkingPruner(ThinkingPrunerConfig{}),
			InitialHistory: initial,
		})
		if err != nil {
			t.Fatal(err)
		}

		var prunedEv *ContextPrunedEvent
		var limitEv *LimitReminderEvent
		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "wrap up"}, func(ev Event) error {
			if ev.Type == EventContextPruned && ev.ContextPruned != nil {
				cp := *ev.ContextPruned
				prunedEv = &cp
			}
			if ev.Type == EventLimitReminder && ev.LimitReminder != nil && ev.LimitReminder.Reason == LimitReminderReasonContextLimit {
				cp := *ev.LimitReminder
				limitEv = &cp
			}
			return nil
		})
		if err != nil || res.StopReason != StopCompleted {
			t.Fatalf("RunTurn failed: res=%+v err=%v", res, err)
		}
		if prunedEv == nil || prunedEv.RemovedBlocks != 1 {
			t.Fatalf("expected context_pruned event with RemovedBlocks=1, got %+v", prunedEv)
		}
		if limitEv == nil || limitEv.Reason != LimitReminderReasonContextLimit || !sawReminderInReq {
			t.Fatalf("expected context_limit reminder event and request injection, got ev=%+v inReq=%v", limitEv, sawReminderInReq)
		}
	})

	t.Run("exceeds_available_window_returns_explicit_context_limit_error", func(t *testing.T) {
		// Provider-anchored baseline (Reliable=true) where AvailableWindow = 500 - 100 = 400
		// and even after pruning 50 tokens of historical thinking, estimated tokens remain > 400.
		initial := []llm.Message{
			llm.TextMessage(llm.RoleUser, "old user"),
			llm.BlocksMessage(llm.RoleAssistant,
				llm.ThinkingContentBlock(strings.Repeat("t", 200), "", llm.ProtocolOpenAI),
				llm.TextBlock(strings.Repeat("x", 1600)),
			),
		}

		streamCalls := 0
		client := &capMockClient{
			proto: llm.ProtocolOpenAI,
			caps:  llm.Capabilities{ContextWindow: 500, MaxOutputTokens: 100},
			stream: func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				streamCalls++
				return llm.Response{Content: "unreachable"}, nil
			},
		}

		loop, err := NewLoop(Config{
			Client:         client,
			Model:          "gpt-test",
			MaxTokens:      100,
			Compactor:      NewThinkingPruner(ThinkingPrunerConfig{}),
			InitialHistory: initial,
			InitialBaseline: &ContextBaselineSnapshot{
				Valid:       true,
				Model:       "gpt-test",
				InputTokens: 520,
				MsgCount:    len(initial),
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		var prunedEv *ContextPrunedEvent
		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "unsent next prompt"}, func(ev Event) error {
			if ev.Type == EventContextPruned && ev.ContextPruned != nil {
				cp := *ev.ContextPruned
				prunedEv = &cp
			}
			return nil
		})
		if err != nil {
			t.Fatalf("unexpected fatal RunTurn err: %v", err)
		}
		if streamCalls != 0 {
			t.Fatalf("oversized request should not have been sent to provider, got %d calls", streamCalls)
		}
		if prunedEv == nil || prunedEv.RemovedBlocks != 1 || prunedEv.EstimatedTokensBefore == nil || prunedEv.EstimatedTokensAfter == nil {
			t.Fatalf("expected reliable provider_delta context_pruned before failing, got %+v", prunedEv)
		}
		if res.StopReason != StopBudgetExhausted || !errors.Is(res.Err, ErrContextLimitExceeded) || !strings.Contains(res.Error, "context window limit exceeded") {
			t.Fatalf("expected explicit context limit error, got res=%+v", res)
		}
		// Unsent user prompt must NOT be committed into persisted history on pre-request failure.
		if len(res.History) != len(initial) {
			t.Fatalf("unsent user message leaked into persisted history: len=%d want=%d", len(res.History), len(initial))
		}
	})

	t.Run("typed_nil_thinking_pruner_does_not_panic", func(t *testing.T) {
		var nilPruner *ThinkingPruner
		loop, err := NewLoop(Config{
			Client: &capMockClient{
				proto: llm.ProtocolOpenAI,
				stream: func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
					return llm.Response{Content: "ok"}, nil
				},
			},
			Compactor: nilPruner,
		})
		if err != nil {
			t.Fatalf("NewLoop with typed-nil ThinkingPruner failed: %v", err)
		}
		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "hi"}, nil)
		if err != nil || res.StopReason != StopCompleted {
			t.Fatalf("RunTurn with typed-nil ThinkingPruner failed: res=%+v err=%v", res, err)
		}
		out, err := nilPruner.Compact(context.Background(), []llm.Message{llm.TextMessage(llm.RoleUser, "hi")})
		if err != nil || len(out) != 1 {
			t.Fatalf("nilPruner.Compact failed: out=%+v err=%v", out, err)
		}
	})
}

func TestThinkingPruner_ProviderDeltaEstimation(t *testing.T) {
	// Step 1 reports real provider InputTokens=600 on ContextWindow=1000, MaxTokens=100 (Available=900).
	// Step 1 returns a big thinking block (~200 tokens) + tool_call; tool returns ~100 tokens.
	// Before Step 2, provider_delta estimates ~900 tokens (>= 75%), prunes Step 1's unsigned OpenAI thinking,
	// and reports Source="provider_delta" with accurate before/after token counts.
	step := 0
	client := &capMockClient{
		proto: llm.ProtocolOpenAI,
		caps:  llm.Capabilities{ContextWindow: 1000, MaxOutputTokens: 100},
		stream: func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			step++
			if step == 1 {
				return llm.Response{
					Blocks: []llm.ContentBlock{
						llm.ThinkingContentBlock(strings.Repeat("plan ", 120), "", llm.ProtocolOpenAI), // 600 chars = 150 tokens
						llm.ToolCallBlock(llm.ToolCall{ID: "p1", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"1"}`)}),
					},
					Usage: llm.Usage{InputTokens: llm.Int64Ptr(580), OutputTokens: llm.Int64Ptr(40)},
				}, nil
			}
			return llm.Response{
				Content: "done",
				Usage:   llm.Usage{InputTokens: llm.Int64Ptr(620), OutputTokens: llm.Int64Ptr(10)},
			}, nil
		},
	}

	loop, err := NewLoop(Config{
		Client: client,
		Runner: RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
			return ExecResult{Status: StatusCompleted, HasResult: true, Value: strings.Repeat("r", 200)}, nil
		}),
		MaxTokens: 100,
		Compactor: NewThinkingPruner(ThinkingPrunerConfig{}),
	})
	if err != nil {
		t.Fatal(err)
	}

	var prunedEv *ContextPrunedEvent
	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "start"}, func(ev Event) error {
		if ev.Type == EventContextPruned && ev.ContextPruned != nil {
			cp := *ev.ContextPruned
			prunedEv = &cp
		}
		return nil
	})
	if err != nil || res.StopReason != StopCompleted {
		t.Fatalf("RunTurn failed: res=%+v err=%v", res, err)
	}
	if prunedEv == nil {
		t.Fatalf("expected context_pruned event on step 2 via provider_delta")
	}
	if prunedEv.Step != 2 || prunedEv.Source != OccupancySourceProviderDelta || prunedEv.Confidence != OccupancyConfidenceMedium || prunedEv.RemovedBlocks != 1 {
		t.Fatalf("unexpected provider_delta context_pruned event: %+v", prunedEv)
	}
	if prunedEv.EstimatedTokensBefore == nil || prunedEv.EstimatedTokensAfter == nil || *prunedEv.EstimatedTokensBefore <= *prunedEv.EstimatedTokensAfter {
		t.Fatalf("expected before > after tokens, got %+v", prunedEv)
	}
}
