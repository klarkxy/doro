package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/llm"
)

func TestTimeLimitWindowsCapsAndPercentages(t *testing.T) {
	cases := []struct {
		name      string
		maxDur    time.Duration
		wantSoft  time.Duration
		wantFinal time.Duration
	}{
		{"zero", 0, 0, 0},
		{"negative", -time.Second, 0, 0},
		{"short_60s", 60 * time.Second, 9 * time.Second, 3 * time.Second},
		{"boundary_200s", 200 * time.Second, 30 * time.Second, 10 * time.Second},
		{"long_1h_capped", time.Hour, 30 * time.Second, 10 * time.Second},
		{"tiny_100ms", 100 * time.Millisecond, 15 * time.Millisecond, 5 * time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			soft, final := timeLimitWindows(tc.maxDur)
			if soft != tc.wantSoft || final != tc.wantFinal {
				t.Fatalf("timeLimitWindows(%v) = (%v, %v), want (%v, %v)", tc.maxDur, soft, final, tc.wantSoft, tc.wantFinal)
			}
		})
	}
}

func TestTimeBudgetSoftAndFinalConvergence(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	step := 0
	var seenToolCounts []int
	var seenLastUser []string

	mockLLM := llm.ClientFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		step++
		seenToolCounts = append(seenToolCounts, len(req.Tools))
		seenLastUser = append(seenLastUser, req.Messages[len(req.Messages)-1].TextContent())

		switch step {
		case 1:
			// Advance clock into soft window (12s remaining <= 15s soft window of 100s).
			now = now.Add(88 * time.Second)
			return llm.Response{
				Model: "m1",
				ToolCalls: []llm.ToolCall{{
					ID:        "c1",
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"code":"1"}`),
				}},
				StopReason: llm.StopReasonToolUse,
			}, nil
		case 2:
			// Advance clock into final window (4s remaining <= 5s final window of 100s).
			now = now.Add(8 * time.Second)
			return llm.Response{
				Model: "m1",
				ToolCalls: []llm.ToolCall{{
					ID:        "c2",
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"code":"2"}`),
				}},
				StopReason: llm.StopReasonToolUse,
			}, nil
		default:
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "final answer before deadline"})
			return llm.Response{
				Model:      "m1",
				Content:    "final answer before deadline",
				StopReason: llm.StopReasonEndTurn,
			}, nil
		}
	})

	loop, err := NewLoop(Config{
		Client: mockLLM,
		Runner: RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
			return ExecResult{Status: StatusCompleted, HasResult: true, Value: 1}, nil
		}),
		Budget: Budget{MaxDuration: 100 * time.Second},
	})
	if err != nil {
		t.Fatal(err)
	}
	loop.now = func() time.Time { return now }

	var reminders []LimitReminderEvent
	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "work"}, func(ev Event) error {
		if ev.Type == EventLimitReminder && ev.LimitReminder != nil {
			reminders = append(reminders, *ev.LimitReminder)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if res.StopReason != StopCompleted || res.FinalText != "final answer before deadline" {
		t.Fatalf("unexpected TurnResult: %+v", res)
	}
	// Step 1: tool enabled; Step 2 (soft): tool enabled; Step 3 (final): tool disabled.
	wantTools := []int{1, 1, 0}
	if len(seenToolCounts) != len(wantTools) {
		t.Fatalf("seenToolCounts = %v, want %v", seenToolCounts, wantTools)
	}
	for i := range wantTools {
		if seenToolCounts[i] != wantTools[i] {
			t.Fatalf("seenToolCounts = %v, want %v", seenToolCounts, wantTools)
		}
	}
	if len(reminders) != 2 {
		t.Fatalf("expected 2 time_limit reminders (soft + final), got %+v", reminders)
	}
	soft := reminders[0]
	if soft.Reason != LimitReminderReasonTimeLimit || soft.FinalStep || soft.ToolsDisabled ||
		soft.MaxDurationMs != 100000 || soft.RemainingDurationMs == nil || *soft.RemainingDurationMs != 12000 {
		t.Fatalf("unexpected soft time reminder: %+v", soft)
	}
	final := reminders[1]
	if final.Reason != LimitReminderReasonTimeLimit || !final.FinalStep || !final.ToolsDisabled ||
		final.MaxDurationMs != 100000 || final.RemainingDurationMs == nil || *final.RemainingDurationMs != 4000 {
		t.Fatalf("unexpected final time reminder: %+v", final)
	}
	if !strings.Contains(seenLastUser[2], "Time budget is nearly exhausted") {
		t.Fatalf("final step message missing time notice: %q", seenLastUser[2])
	}
	// Ephemeral reminders must never leak into persisted history.
	for _, m := range res.History {
		if strings.Contains(m.TextContent(), "System budget notice") {
			t.Fatalf("ephemeral time reminder leaked into history: %+v", m)
		}
	}
}

func TestTimeBudgetFinalWindowDisallowsIgnoredToolCalls(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	step := 0
	execCount := 0
	mockLLM := llm.ClientFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		step++
		if step == 1 {
			now = now.Add(97 * time.Second) // 3s remaining -> final window of 100s
		}
		return llm.Response{
			Model: "m1",
			ToolCalls: []llm.ToolCall{{
				ID:        "c" + string(rune('0'+step)),
				Name:      DefaultToolName,
				Arguments: json.RawMessage(`{"code":"1"}`),
			}},
			StopReason: llm.StopReasonToolUse,
		}, nil
	})

	loop, err := NewLoop(Config{
		Client: mockLLM,
		Runner: RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
			execCount++
			return ExecResult{Status: StatusCompleted, HasResult: true, Value: 1}, nil
		}),
		Budget: Budget{MaxDuration: 100 * time.Second},
	})
	if err != nil {
		t.Fatal(err)
	}
	loop.now = func() time.Time { return now }

	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "stubborn"}, nil)
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if res.StopReason != StopBudgetExhausted {
		t.Fatalf("StopReason = %q, want %q", res.StopReason, StopBudgetExhausted)
	}
	if execCount != 1 {
		t.Fatalf("execCount = %d, want 1 (step 2 tool call must not execute in final time window)", execCount)
	}
	if err := ValidateMessagePairs(res.History); err != nil {
		t.Fatalf("history pair violation: %v", err)
	}
}

func TestTokenBudgetSoftFinalClampingAndIndependence(t *testing.T) {
	step := 0
	var seenMaxTokens []int
	var seenToolCounts []int

	mockLLM := llm.ClientFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		step++
		seenMaxTokens = append(seenMaxTokens, req.MaxTokens)
		seenToolCounts = append(seenToolCounts, len(req.Tools))

		switch step {
		case 1:
			// 700 tokens used -> remaining 300 (> 200 soft window, < Config.MaxTokens 500).
			return llm.Response{
				Model: "m1",
				ToolCalls: []llm.ToolCall{{
					ID:        "c1",
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"code":"1"}`),
				}},
				Usage:      llm.Usage{InputTokens: llm.Int64Ptr(600), OutputTokens: llm.Int64Ptr(100)},
				StopReason: llm.StopReasonToolUse,
			}, nil
		case 2:
			// +150 => 850 used -> remaining 150 (soft window: <= 200, > 100).
			return llm.Response{
				Model: "m1",
				ToolCalls: []llm.ToolCall{{
					ID:        "c2",
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"code":"2"}`),
				}},
				Usage:      llm.Usage{InputTokens: llm.Int64Ptr(100), OutputTokens: llm.Int64Ptr(50)},
				StopReason: llm.StopReasonToolUse,
			}, nil
		case 3:
			// +70 => 920 used -> remaining 80 (final window: <= 100).
			return llm.Response{
				Model: "m1",
				ToolCalls: []llm.ToolCall{{
					ID:        "c3",
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"code":"3"}`),
				}},
				Usage:      llm.Usage{InputTokens: llm.Int64Ptr(50), OutputTokens: llm.Int64Ptr(20)},
				StopReason: llm.StopReasonToolUse,
			}, nil
		default:
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "converged within token budget"})
			return llm.Response{
				Model:      "m1",
				Content:    "converged within token budget",
				Usage:      llm.Usage{InputTokens: llm.Int64Ptr(40), OutputTokens: llm.Int64Ptr(20)},
				StopReason: llm.StopReasonEndTurn,
			}, nil
		}
	})

	loop, err := NewLoop(Config{
		Client: mockLLM,
		Runner: RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
			return ExecResult{Status: StatusCompleted, HasResult: true, Value: 1}, nil
		}),
		MaxTokens:    500,
		Capabilities: llm.Capabilities{ContextWindow: 100000, MaxOutputTokens: 4096},
		Budget:       Budget{MaxTotalTokens: 1000},
	})
	if err != nil {
		t.Fatal(err)
	}

	var reminders []LimitReminderEvent
	var turnEndEv *TurnEndEvent
	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "budgeted"}, func(ev Event) error {
		if ev.Type == EventLimitReminder && ev.LimitReminder != nil {
			reminders = append(reminders, *ev.LimitReminder)
		}
		if ev.Type == EventTurnEnd && ev.TurnEnd != nil {
			cp := *ev.TurnEnd
			turnEndEv = &cp
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if res.StopReason != StopCompleted || res.FinalText != "converged within token budget" {
		t.Fatalf("unexpected TurnResult: %+v", res)
	}
	// Step 1: 500 (unclamped); Step 2: clamped to 300; Step 3: clamped to 150; Step 4: clamped to 80.
	wantMaxTokens := []int{500, 300, 150, 80}
	if len(seenMaxTokens) != len(wantMaxTokens) {
		t.Fatalf("seenMaxTokens = %v, want %v", seenMaxTokens, wantMaxTokens)
	}
	for i := range wantMaxTokens {
		if seenMaxTokens[i] != wantMaxTokens[i] {
			t.Fatalf("seenMaxTokens = %v, want %v", seenMaxTokens, wantMaxTokens)
		}
	}
	// Tools enabled on steps 1-3, disabled on step 4 (token final window).
	wantTools := []int{1, 1, 1, 0}
	for i := range wantTools {
		if seenToolCounts[i] != wantTools[i] {
			t.Fatalf("seenToolCounts = %v, want %v", seenToolCounts, wantTools)
		}
	}
	if len(reminders) != 2 {
		t.Fatalf("expected 2 token_limit reminders (step 3 soft, step 4 final), got %+v", reminders)
	}
	soft := reminders[0]
	if soft.Reason != LimitReminderReasonTokenLimit || soft.FinalStep || soft.ToolsDisabled ||
		soft.MaxTotalTokens != 1000 || soft.UsedTokens != 850 || soft.RemainingTokens == nil || *soft.RemainingTokens != 150 ||
		soft.UsageCoverage == nil || soft.UsageCoverage.Status != UsageCoverageComplete ||
		soft.UsageCoverage.ReportedSteps != 2 || soft.UsageCoverage.TotalSteps != 2 {
		t.Fatalf("unexpected soft token reminder: %+v", soft)
	}
	final := reminders[1]
	if final.Reason != LimitReminderReasonTokenLimit || !final.FinalStep || !final.ToolsDisabled ||
		final.MaxTotalTokens != 1000 || final.UsedTokens != 920 || final.RemainingTokens == nil || *final.RemainingTokens != 80 {
		t.Fatalf("unexpected final token reminder: %+v", final)
	}
	if res.UsageCoverage == nil || res.UsageCoverage.Status != UsageCoverageComplete || res.UsageCoverage.ReportedSteps != 4 || res.UsageCoverage.TotalSteps != 4 {
		t.Fatalf("unexpected res.UsageCoverage: %+v", res.UsageCoverage)
	}
	if turnEndEv == nil || turnEndEv.UsageCoverage == nil || turnEndEv.UsageCoverage.Status != UsageCoverageComplete {
		t.Fatalf("unexpected TurnEndEvent.UsageCoverage: %+v", turnEndEv)
	}
}

func TestTokenBudgetPartialUsageCoverageReporting(t *testing.T) {
	step := 0
	mockLLM := llm.ClientFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		step++
		switch step {
		case 1:
			// Provider omits usage on step 1.
			return llm.Response{
				Model: "m1",
				ToolCalls: []llm.ToolCall{{
					ID:        "c1",
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"code":"1"}`),
				}},
			}, nil
		case 2:
			// Provider reports 850 tokens on step 2 (remaining 150 -> soft window).
			return llm.Response{
				Model: "m1",
				ToolCalls: []llm.ToolCall{{
					ID:        "c2",
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"code":"2"}`),
				}},
				Usage: llm.Usage{TotalTokens: llm.Int64Ptr(850)},
			}, nil
		default:
			return llm.Response{
				Model:   "m1",
				Content: "done",
				Usage:   llm.Usage{TotalTokens: llm.Int64Ptr(50)},
			}, nil
		}
	})

	loop, err := NewLoop(Config{
		Client: mockLLM,
		Runner: RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
			return ExecResult{Status: StatusCompleted, HasResult: true, Value: 1}, nil
		}),
		Budget: Budget{MaxTotalTokens: 1000},
	})
	if err != nil {
		t.Fatal(err)
	}

	var reminders []LimitReminderEvent
	var turnEndEv *TurnEndEvent
	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "partial"}, func(ev Event) error {
		if ev.Type == EventLimitReminder && ev.LimitReminder != nil {
			reminders = append(reminders, *ev.LimitReminder)
		}
		if ev.Type == EventTurnEnd && ev.TurnEnd != nil {
			cp := *ev.TurnEnd
			turnEndEv = &cp
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if len(reminders) != 1 {
		t.Fatalf("expected 1 token reminder, got %+v", reminders)
	}
	if reminders[0].UsageCoverage == nil || reminders[0].UsageCoverage.Status != UsageCoveragePartial ||
		reminders[0].UsageCoverage.ReportedSteps != 1 || reminders[0].UsageCoverage.TotalSteps != 2 ||
		!strings.Contains(reminders[0].Message, "1/2 prior steps") {
		t.Fatalf("expected partial coverage info in reminder, got %+v", reminders[0])
	}
	if res.UsageCoverage == nil || res.UsageCoverage.Status != UsageCoveragePartial ||
		res.UsageCoverage.ReportedSteps != 2 || res.UsageCoverage.TotalSteps != 3 {
		t.Fatalf("unexpected res.UsageCoverage: %+v", res.UsageCoverage)
	}
	if turnEndEv == nil || turnEndEv.UsageCoverage == nil || turnEndEv.UsageCoverage.Status != UsageCoveragePartial {
		t.Fatalf("unexpected TurnEndEvent.UsageCoverage: %+v", turnEndEv)
	}
}

func TestClampStepMaxTokensWhenConfigMaxTokensZero(t *testing.T) {
	if got := clampStepMaxTokens(0, 500, 4096, 128000, llm.ProtocolOpenAI, llm.EffortDefault, false); got != 0 {
		t.Fatalf("before convergence with Config.MaxTokens=0: got %d, want 0", got)
	}
	if got := clampStepMaxTokens(0, 150, 4096, 128000, llm.ProtocolOpenAI, llm.EffortDefault, true); got != 150 {
		t.Fatalf("in convergence with remaining < capMaxOutput: got %d, want 150", got)
	}
	if got := clampStepMaxTokens(0, 50000, 4096, 128000, llm.ProtocolOpenAI, llm.EffortDefault, true); got != 4096 {
		t.Fatalf("in convergence with remaining >= capMaxOutput: got %d, want 4096", got)
	}
	// When Capabilities.MaxOutputTokens is unknown (0), cap to safe fallback
	// min(rem, defaultReservedOutputTokens, contextWindow/4) rather than leaving
	// MaxTokens unbounded (0) or blowing past ContextWindow.
	if got := clampStepMaxTokens(0, 150000, 0, 128000, llm.ProtocolOpenAI, llm.EffortDefault, true); got != defaultReservedOutputTokens {
		t.Fatalf("unknown MaxOutputTokens with huge remaining: got %d, want %d", got, defaultReservedOutputTokens)
	}
	if got := clampStepMaxTokens(0, 600, 0, 2000, llm.ProtocolOpenAI, llm.EffortDefault, true); got != 500 {
		t.Fatalf("unknown MaxOutputTokens with remaining >= contextWindow/4: got %d, want 500", got)
	}
	if got := clampStepMaxTokens(0, 150, 0, 2000, llm.ProtocolOpenAI, llm.EffortDefault, true); got != 150 {
		t.Fatalf("unknown MaxOutputTokens with small remaining: got %d, want 150", got)
	}
	if got := clampStepMaxTokens(1000, 250, 4096, 128000, llm.ProtocolOpenAI, llm.EffortDefault, false); got != 250 {
		t.Fatalf("configured MaxTokens > remaining: got %d, want 250", got)
	}
	// Anthropic active thinking effort must never clamp below minAnthropicThinkingMaxTokens (1280 > 1024).
	if got := clampStepMaxTokens(0, 500, 0, 200000, llm.ProtocolAnthropic, llm.EffortHigh, true); got != minAnthropicThinkingMaxTokens {
		t.Fatalf("Anthropic active effort with remaining=500: got %d, want %d", got, minAnthropicThinkingMaxTokens)
	}
	if got := clampStepMaxTokens(4096, 500, 0, 200000, llm.ProtocolAnthropic, llm.EffortHigh, true); got != minAnthropicThinkingMaxTokens {
		t.Fatalf("Anthropic active effort with configured=4096 remaining=500: got %d, want %d", got, minAnthropicThinkingMaxTokens)
	}
	if got := clampStepMaxTokens(4096, 2000, 0, 200000, llm.ProtocolAnthropic, llm.EffortHigh, true); got != 2000 {
		t.Fatalf("Anthropic active effort with configured=4096 remaining=2000: got %d, want 2000", got)
	}
}

func TestTokenBudgetClampWithAnthropicActiveThinkingSucceeds(t *testing.T) {
	reqCount := 0
	var seenMaxTokens []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount++
		var body struct {
			MaxTokens int `json:"max_tokens"`
			Thinking  *struct {
				Type         string `json:"type"`
				BudgetTokens int    `json:"budget_tokens"`
			} `json:"thinking"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request %d: %v", reqCount, err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		seenMaxTokens = append(seenMaxTokens, body.MaxTokens)
		if body.Thinking == nil || body.Thinking.Type != "enabled" || body.MaxTokens <= body.Thinking.BudgetTokens || body.Thinking.BudgetTokens < 1024 {
			t.Errorf("request %d violated Anthropic thinking constraint: max_tokens=%d thinking=%+v", reqCount, body.MaxTokens, body.Thinking)
			http.Error(w, "invalid thinking budget", http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		if reqCount == 1 {
			// Consume 4500 of 5000 tokens -> remaining 500 (final window, < 1024).
			// Include a signed thinking block before tool_use so Anthropic keeps
			// active thinking enabled on step 2 as well.
			fmt.Fprint(w,
				"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"model\":\"claude-sonnet-4-5\",\"usage\":{\"input_tokens\":4000}}}\n\n"+
					"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\n"+
					"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"checking\"}}\n\n"+
					"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"sig_test_1\"}}\n\n"+
					"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"+
					"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"run_code\"}}\n\n"+
					"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"code\\\":\\\"1\\\"}\"}}\n\n"+
					"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n"+
					"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":500}}\n\n"+
					"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			)
			return
		}
		fmt.Fprint(w,
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m2\",\"model\":\"claude-sonnet-4-5\",\"usage\":{\"input_tokens\":200}}}\n\n"+
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"+
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"final answer\"}}\n\n"+
				"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"+
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":40}}\n\n"+
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		)
	}))
	defer srv.Close()

	client, err := llm.NewClient(llm.Config{
		Protocol: llm.ProtocolAnthropic,
		APIKey:   llm.NewSecret("test-key"),
		BaseURL:  srv.URL,
		Model:    "claude-sonnet-4-5",
	})
	if err != nil {
		t.Fatalf("llm.NewClient: %v", err)
	}

	loop, err := NewLoop(Config{
		Client:   client,
		Protocol: llm.ProtocolAnthropic,
		Model:    "claude-sonnet-4-5",
		Effort:   llm.EffortHigh,
		Runner: RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
			return ExecResult{Status: StatusCompleted, HasResult: true, Value: 1}, nil
		}),
		Budget: Budget{MaxTotalTokens: 5000},
	})
	if err != nil {
		t.Fatalf("NewLoop: %v", err)
	}

	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "think and converge"}, nil)
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if res.StopReason != StopCompleted || res.FinalText != "final answer" {
		t.Fatalf("expected StopCompleted with final answer (not stream_error), got: %+v", res)
	}
	if len(seenMaxTokens) != 2 || seenMaxTokens[1] != minAnthropicThinkingMaxTokens {
		t.Fatalf("seenMaxTokens = %v, want step 2 clamped safely to %d", seenMaxTokens, minAnthropicThinkingMaxTokens)
	}
}

func TestStreamRetryEntersTokenConvergenceAndClampsMaxTokens(t *testing.T) {
	attempt := 0
	var seenMaxTokens []int
	mockLLM := llm.ClientFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		attempt++
		seenMaxTokens = append(seenMaxTokens, req.MaxTokens)
		if attempt == 1 {
			// Emit partial usage pushing remaining from 20000 down to 3500 (<= 20% soft threshold 4000).
			_ = emit(llm.Event{
				Type:  llm.EventUsage,
				Model: "m1",
				Usage: &llm.Usage{InputTokens: llm.Int64Ptr(16000), OutputTokens: llm.Int64Ptr(500)},
			})
			return llm.Response{}, &llm.APIError{Kind: llm.ErrKindNetwork, Message: "transient reset"}
		}
		return llm.Response{
			Model:   "m1",
			Content: "recovered",
			Usage:   llm.Usage{InputTokens: llm.Int64Ptr(100), OutputTokens: llm.Int64Ptr(20)},
		}, nil
	})

	loop, err := NewLoop(Config{
		Client:       mockLLM,
		Capabilities: llm.Capabilities{MaxOutputTokens: 4096},
		Budget:       Budget{MaxTotalTokens: 20000},
		StreamRetry: StreamRetryPolicy{
			MaxRetries: 2,
			Sleep:      func(ctx context.Context, d time.Duration) error { return nil },
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "retry clamp"}, nil)
	if err != nil || res.StopReason != StopCompleted {
		t.Fatalf("RunTurn failed: res=%+v err=%v", res, err)
	}
	if len(seenMaxTokens) != 2 || seenMaxTokens[0] != 0 || seenMaxTokens[1] != 3500 {
		t.Fatalf("seenMaxTokens = %v, want [0 3500]", seenMaxTokens)
	}

	// If retry succeeds without reporting usage after attempt 1 reported partial
	// usage, UsageCoverage must be partial (never none while TurnResult.Usage is non-empty).
	var acc usageAccumulator
	acc.AddAttempt(llm.Usage{InputTokens: llm.Int64Ptr(100), OutputTokens: llm.Int64Ptr(20)})
	acc.RecordStep(llm.Usage{})
	if cov := acc.Coverage(); cov == nil || cov.Status != UsageCoveragePartial || cov.ReportedSteps != 0 || cov.TotalSteps != 1 {
		t.Fatalf("expected partial UsageCoverage after retry attempt usage + empty completed step, got %+v", cov)
	}
}

func TestEarlierContextDeadlineTightensTimeLimitReminder(t *testing.T) {
	// Outer ctx has a 2s deadline while Budget.MaxDuration is 100s (soft=15s, final=5s).
	// Even on step 1, remaining duration should reflect the 2s ctx deadline -> final time_limit reminder.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	var seenTools int
	mockLLM := llm.ClientFunc(func(sctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		seenTools = len(req.Tools)
		return llm.Response{Model: "m1", Content: "quick final"}, nil
	})

	loop, err := NewLoop(Config{
		Client: mockLLM,
		Budget: Budget{MaxDuration: 100 * time.Second},
	})
	if err != nil {
		t.Fatal(err)
	}

	var reminders []LimitReminderEvent
	res, err := loop.RunTurn(ctx, TurnInput{UserMessage: "tight ctx"}, func(ev Event) error {
		if ev.Type == EventLimitReminder && ev.LimitReminder != nil {
			reminders = append(reminders, *ev.LimitReminder)
		}
		return nil
	})
	if err != nil || res.StopReason != StopCompleted {
		t.Fatalf("RunTurn failed: res=%+v err=%v", res, err)
	}
	if len(reminders) != 1 || reminders[0].Reason != LimitReminderReasonTimeLimit || !reminders[0].FinalStep || !reminders[0].ToolsDisabled {
		t.Fatalf("expected final time_limit reminder from tighter ctx deadline, got %+v", reminders)
	}
	if reminders[0].RemainingDurationMs == nil || *reminders[0].RemainingDurationMs > 2000 {
		t.Fatalf("expected RemainingDurationMs <= 2000ms, got %+v", reminders[0].RemainingDurationMs)
	}
	if seenTools != 0 {
		t.Fatalf("expected tools disabled under tight ctx deadline, got %d tools", seenTools)
	}

	// If the model ignores disabled tools on a ctx-tightened final step and emits
	// empty text + tool call, StopReason must be StopCanceled (consistent with ctx deadline).
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	loop2, err := NewLoop(Config{
		Client: llm.ClientFunc(func(sctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			return llm.Response{
				Model: "m1",
				ToolCalls: []llm.ToolCall{{
					ID:        "c1",
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"code":"1"}`),
				}},
			}, nil
		}),
		Budget: Budget{MaxDuration: 100 * time.Second},
	})
	if err != nil {
		t.Fatal(err)
	}
	res2, err := loop2.RunTurn(ctx2, TurnInput{UserMessage: "ignore disabled"}, nil)
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if res2.StopReason != StopCanceled {
		t.Fatalf("StopReason = %q, want %q when final wrap-up was driven by outer ctx deadline", res2.StopReason, StopCanceled)
	}

	// If outer ctx.Deadline() has already elapsed according to Loop's clock
	// (ctxRem <= 0), RunTurn must return StopCanceled immediately without calling Client.Stream.
	ctx3, cancel3 := context.WithDeadline(context.Background(), time.Now().Add(10*time.Second))
	defer cancel3()
	streamCalled := false
	loop3, err := NewLoop(Config{
		Client: llm.ClientFunc(func(sctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			streamCalled = true
			return llm.Response{Model: "m1", Content: "unexpected"}, nil
		}),
		Budget: Budget{MaxDuration: 100 * time.Second},
	})
	if err != nil {
		t.Fatal(err)
	}
	futureNow := time.Now().Add(20 * time.Second)
	loop3.now = func() time.Time { return futureNow }
	res3, err := loop3.RunTurn(ctx3, TurnInput{UserMessage: "expired ctx clock"}, nil)
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if res3.StopReason != StopCanceled || streamCalled {
		t.Fatalf("got StopReason=%q streamCalled=%v, want canceled/false", res3.StopReason, streamCalled)
	}

	// If turnCtx is canceled before attempt 0 invokes Client.Stream (e.g. during
	// EventLimitReminder emit on step 2 after step 1 completed with usage),
	// UsageCoverage must NOT inflate TotalSteps for the unstarted step 2.
	ctx4, cancel4 := context.WithCancel(context.Background())
	defer cancel4()
	step4 := 0
	loop4, err := NewLoop(Config{
		Client: llm.ClientFunc(func(sctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			step4++
			if step4 == 1 {
				return llm.Response{
					Model: "m1",
					ToolCalls: []llm.ToolCall{{
						ID:        "c1",
						Name:      DefaultToolName,
						Arguments: json.RawMessage(`{"code":"1"}`),
					}},
					Usage: llm.Usage{InputTokens: llm.Int64Ptr(850), OutputTokens: llm.Int64Ptr(10)},
				}, nil
			}
			t.Errorf("step 2 Client.Stream should not be invoked after cancel in EventLimitReminder")
			return llm.Response{Model: "m1", Content: "unexpected"}, nil
		}),
		Runner: RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
			return ExecResult{Status: StatusCompleted, HasResult: true, Value: 1}, nil
		}),
		Budget: Budget{MaxTotalTokens: 1000},
	})
	if err != nil {
		t.Fatal(err)
	}
	res4, err := loop4.RunTurn(ctx4, TurnInput{UserMessage: "cancel before attempt 0"}, func(ev Event) error {
		if ev.Type == EventLimitReminder {
			cancel4()
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if res4.StopReason != StopCanceled {
		t.Fatalf("StopReason = %q, want %q", res4.StopReason, StopCanceled)
	}
	if res4.UsageCoverage == nil || res4.UsageCoverage.Status != UsageCoverageComplete ||
		res4.UsageCoverage.ReportedSteps != 1 || res4.UsageCoverage.TotalSteps != 1 {
		t.Fatalf("unstarted attempt 0 inflated UsageCoverage: %+v, want complete 1/1", res4.UsageCoverage)
	}
}

func TestTokenClampDoesNotDriftThinkingPrunerAvailableWindow(t *testing.T) {
	// ContextWindow=8000, Config.MaxTokens=4096 -> stable AvailableWindow=3904.
	// Step 1 reports InputTokens=3750 (~92% of 3904 even after omitting tool schema
	// on the final step -> >= 90% WarnThreshold), OutputTokens=50,
	// with MaxTotalTokens=4000 -> remaining=200 (clamps req.MaxTokens to 200).
	// ThinkingPruner MUST still use stable AvailableWindow=3904 and fire context_limit,
	// rather than drifting AvailableWindow up to 7800!
	step := 0
	mockLLM := llm.ClientFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		step++
		if step == 1 {
			return llm.Response{
				Model: "m1",
				ToolCalls: []llm.ToolCall{{
					ID:        "c1",
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"code":"1"}`),
				}},
				Usage: llm.Usage{InputTokens: llm.Int64Ptr(3750), OutputTokens: llm.Int64Ptr(50)},
			}, nil
		}
		return llm.Response{Model: "m1", Content: "done"}, nil
	})

	loop, err := NewLoop(Config{
		Client:    mockLLM,
		Runner:    RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) { return ExecResult{Status: StatusCompleted, HasResult: true, Value: 1}, nil }),
		MaxTokens: 4096,
		Compactor: NewThinkingPruner(ThinkingPrunerConfig{ContextWindow: 8000}),
		Budget:    Budget{MaxTotalTokens: 4000},
	})
	if err != nil {
		t.Fatal(err)
	}

	var step2Rem *LimitReminderEvent
	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "stable window"}, func(ev Event) error {
		if ev.Type == EventLimitReminder && ev.Step == 2 && ev.LimitReminder != nil {
			cp := *ev.LimitReminder
			step2Rem = &cp
		}
		return nil
	})
	if err != nil || res.StopReason != StopCompleted {
		t.Fatalf("RunTurn failed: res=%+v err=%v", res, err)
	}
	if step2Rem == nil || step2Rem.ContextOccupancy == nil {
		t.Fatalf("expected merged token_limit + context_limit reminder on step 2, got %+v", step2Rem)
	}
	if step2Rem.ContextOccupancy.AvailableWindow != 3904 {
		t.Fatalf("AvailableWindow drifted to %d, want stable 3904", step2Rem.ContextOccupancy.AvailableWindow)
	}
}

func TestUnifiedLimitReminderMergesMultipleLimitsWithStrictestPolicy(t *testing.T) {
	t.Run("step_soft + time_final + token_soft + context_limit merges into single final reminder", func(t *testing.T) {
		now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
		step := 0
		var step3Req llm.Request

		// ContextWindow=10000, ReservedOutput=1000 -> AvailableWindow=9000.
		// After step 2: provider reports InputTokens=8300 (~90.6% of 9000 even after
		// omitting tool schema on the final step -> >= 90% WarnThreshold),
		// cumulative tokens = 8600/10000 (soft token window, remaining 1400 <= 2000),
		// MaxSteps=4 so step 3 has RemainingSteps=2 (soft step window),
		// MaxDuration=100s with 4s remaining (final time window <= 5s -> ToolsDisabled=true).
		mockLLM := llm.ClientFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			step++
			switch step {
			case 1:
				return llm.Response{
					Model: "m1",
					ToolCalls: []llm.ToolCall{{
						ID:        "c1",
						Name:      DefaultToolName,
						Arguments: json.RawMessage(`{"code":"1"}`),
					}},
					Usage: llm.Usage{InputTokens: llm.Int64Ptr(100), OutputTokens: llm.Int64Ptr(100)},
				}, nil
			case 2:
				// Advance into final time window (4s remaining of 100s).
				now = now.Add(96 * time.Second)
				return llm.Response{
					Model: "m1",
					ToolCalls: []llm.ToolCall{{
						ID:        "c2",
						Name:      DefaultToolName,
						Arguments: json.RawMessage(`{"code":"2"}`),
					}},
					Usage: llm.Usage{InputTokens: llm.Int64Ptr(8300), OutputTokens: llm.Int64Ptr(100)},
				}, nil
			default:
				step3Req = req
				return llm.Response{
					Model:      "m1",
					Content:    "merged wrap-up answer",
					StopReason: llm.StopReasonEndTurn,
				}, nil
			}
		})

		pruner := NewThinkingPruner(ThinkingPrunerConfig{
			ContextWindow:        10000,
			ReservedOutputTokens: 1000,
		})
		loop, err := NewLoop(Config{
			Client:    mockLLM,
			Runner:    RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) { return ExecResult{Status: StatusCompleted, HasResult: true, Value: 1}, nil }),
			Compactor: pruner,
			Budget: Budget{
				MaxSteps:       4,
				MaxDuration:    100 * time.Second,
				MaxTotalTokens: 10000,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		loop.now = func() time.Time { return now }

		var step3Reminders []LimitReminderEvent
		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "all limits"}, func(ev Event) error {
			if ev.Type == EventLimitReminder && ev.Step == 3 && ev.LimitReminder != nil {
				step3Reminders = append(step3Reminders, *ev.LimitReminder)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("RunTurn failed: %v", err)
		}
		if res.StopReason != StopCompleted || res.FinalText != "merged wrap-up answer" {
			t.Fatalf("unexpected result: %+v", res)
		}
		// Must emit EXACTLY ONE merged LimitReminderEvent on step 3.
		if len(step3Reminders) != 1 {
			t.Fatalf("expected 1 merged LimitReminderEvent on step 3, got %d: %+v", len(step3Reminders), step3Reminders)
		}
		rem := step3Reminders[0]
		wantReasons := []string{
			LimitReminderReasonStepLimit,
			LimitReminderReasonTimeLimit,
			LimitReminderReasonTokenLimit,
			LimitReminderReasonContextLimit,
		}
		if len(rem.Reasons) != len(wantReasons) {
			t.Fatalf("Reasons = %v, want %v", rem.Reasons, wantReasons)
		}
		for i := range wantReasons {
			if rem.Reasons[i] != wantReasons[i] {
				t.Fatalf("Reasons = %v, want %v", rem.Reasons, wantReasons)
			}
		}
		// Strictest policy: time_limit entered final window -> primary Reason is time_limit, FinalStep=true, ToolsDisabled=true.
		if rem.Reason != LimitReminderReasonTimeLimit || !rem.FinalStep || !rem.ToolsDisabled {
			t.Fatalf("expected strictest final policy from time_limit, got %+v", rem)
		}
		if rem.MaxSteps != 4 || rem.RemainingSteps != 2 {
			t.Fatalf("missing step budget info in merged reminder: %+v", rem)
		}
		if rem.RemainingDurationMs == nil || *rem.RemainingDurationMs != 4000 {
			t.Fatalf("missing time budget info in merged reminder: %+v", rem)
		}
		if rem.RemainingTokens == nil || *rem.RemainingTokens != 1400 || rem.UsedTokens != 8600 {
			t.Fatalf("missing token budget info in merged reminder: %+v", rem)
		}
		if rem.ContextOccupancy == nil || rem.ContextOccupancy.ContextWindow != 10000 {
			t.Fatalf("missing context occupancy in merged reminder: %+v", rem)
		}
		// Tools must be disabled on step 3, and only ONE transient budget notice appended to step3Req.Messages.
		if len(step3Req.Tools) != 0 {
			t.Fatalf("expected tools disabled on merged final step, got %+v", step3Req.Tools)
		}
		noticeCount := 0
		for _, m := range step3Req.Messages {
			if strings.Contains(m.TextContent(), "System budget notice") || strings.Contains(m.TextContent(), "System context limit notice") {
				noticeCount++
			}
		}
		if noticeCount != 1 {
			t.Fatalf("expected exactly 1 merged transient reminder message in req.Messages, got %d", noticeCount)
		}
	})

	t.Run("multiple soft limits merge without disabling tools", func(t *testing.T) {
		ev, ok := mergeLimitReminders(3, []LimitReminderEvent{
			{
				Reason:           LimitReminderReasonContextLimit,
				Step:             3,
				ContextOccupancy: &ContextEstimate{ContextWindow: 1000, AvailableWindow: 900, EstimatedTokens: 820, Ratio: 0.91},
				Message:          "[System context limit notice] high",
			},
			{
				Reason:         LimitReminderReasonStepLimit,
				Step:           3,
				MaxSteps:       4,
				RemainingSteps: 2,
				Message:        "[System budget notice] 2 steps left",
			},
		})
		if !ok {
			t.Fatal("expected merged reminder")
		}
		if ev.FinalStep || ev.ToolsDisabled {
			t.Fatalf("soft-only merge must not disable tools: %+v", ev)
		}
		if ev.Reason != LimitReminderReasonStepLimit || len(ev.Reasons) != 2 ||
			ev.Reasons[0] != LimitReminderReasonStepLimit || ev.Reasons[1] != LimitReminderReasonContextLimit {
			t.Fatalf("unexpected canonical merge order: %+v", ev)
		}
	})
}

func TestCancelTimeoutAndPendingVerificationPreserveUsageAndStopSemantics(t *testing.T) {
	t.Run("outer ctx cancel mid-stream preserves prior and partial attempt usage", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		step := 0
		mockLLM := llm.ClientFunc(func(sctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			step++
			if step == 1 {
				return llm.Response{
					Model: "m1",
					ToolCalls: []llm.ToolCall{{
						ID:        "c1",
						Name:      DefaultToolName,
						Arguments: json.RawMessage(`{"code":"1"}`),
					}},
					Usage: llm.Usage{InputTokens: llm.Int64Ptr(100), OutputTokens: llm.Int64Ptr(20)},
				}, nil
			}
			_ = emit(llm.Event{
				Type:  llm.EventUsage,
				Model: "m1",
				Usage: &llm.Usage{InputTokens: llm.Int64Ptr(150), OutputTokens: llm.Int64Ptr(10)},
			})
			cancel()
			return llm.Response{}, context.Canceled
		})

		loop, err := NewLoop(Config{
			Client: mockLLM,
			Runner: RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
				return ExecResult{Status: StatusCompleted, HasResult: true, Value: 1}, nil
			}),
			Budget: Budget{MaxDuration: 10 * time.Second},
		})
		if err != nil {
			t.Fatal(err)
		}

		var turnEndUsage *llm.Usage
		res, err := loop.RunTurn(ctx, TurnInput{UserMessage: "cancel me"}, func(ev Event) error {
			if ev.Type == EventTurnEnd && ev.TurnEnd != nil && ev.TurnEnd.Usage != nil {
				u := ev.TurnEnd.Usage.Clone()
				turnEndUsage = &u
			}
			return nil
		})
		if err != nil {
			t.Fatalf("RunTurn failed: %v", err)
		}
		if res.StopReason != StopCanceled {
			t.Fatalf("StopReason = %q, want %q", res.StopReason, StopCanceled)
		}
		if res.Usage.InputTokens == nil || *res.Usage.InputTokens != 250 ||
			res.Usage.OutputTokens == nil || *res.Usage.OutputTokens != 30 {
			t.Fatalf("TurnResult.Usage lost tokens on cancel: %+v", res.Usage)
		}
		if turnEndUsage == nil || *turnEndUsage.InputTokens != 250 || *turnEndUsage.OutputTokens != 30 {
			t.Fatalf("TurnEndEvent.Usage lost tokens on cancel: %+v", turnEndUsage)
		}
		if res.UsageCoverage == nil || res.UsageCoverage.Status != UsageCoveragePartial ||
			res.UsageCoverage.ReportedSteps != 1 || res.UsageCoverage.TotalSteps != 2 {
			t.Fatalf("expected partial UsageCoverage (1/2) on mid-step-2 cancel, got %+v", res.UsageCoverage)
		}
	})

	t.Run("real MaxDuration timeout mid-stream returns StopBudgetExhausted and preserves usage", func(t *testing.T) {
		mockLLM := llm.ClientFunc(func(sctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{
				Type:  llm.EventUsage,
				Model: "m1",
				Usage: &llm.Usage{InputTokens: llm.Int64Ptr(77), OutputTokens: llm.Int64Ptr(11)},
			})
			<-sctx.Done()
			return llm.Response{}, sctx.Err()
		})

		loop, err := NewLoop(Config{
			Client: mockLLM,
			Budget: Budget{MaxDuration: 40 * time.Millisecond},
		})
		if err != nil {
			t.Fatal(err)
		}

		var turnEndUsage *llm.Usage
		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "timeout"}, func(ev Event) error {
			if ev.Type == EventTurnEnd && ev.TurnEnd != nil && ev.TurnEnd.Usage != nil {
				u := ev.TurnEnd.Usage.Clone()
				turnEndUsage = &u
			}
			return nil
		})
		if err != nil {
			t.Fatalf("RunTurn failed: %v", err)
		}
		if res.StopReason != StopBudgetExhausted {
			t.Fatalf("StopReason = %q, want %q", res.StopReason, StopBudgetExhausted)
		}
		if res.Usage.InputTokens == nil || *res.Usage.InputTokens != 77 ||
			res.Usage.OutputTokens == nil || *res.Usage.OutputTokens != 11 {
			t.Fatalf("TurnResult.Usage lost tokens on duration timeout: %+v", res.Usage)
		}
		if turnEndUsage == nil || *turnEndUsage.InputTokens != 77 || *turnEndUsage.OutputTokens != 11 {
			t.Fatalf("TurnEndEvent.Usage lost tokens on duration timeout: %+v", turnEndUsage)
		}
		if res.UsageCoverage == nil || res.UsageCoverage.Status != UsageCoveragePartial ||
			res.UsageCoverage.ReportedSteps != 0 || res.UsageCoverage.TotalSteps != 1 {
			t.Fatalf("expected partial UsageCoverage (0/1) on timed-out step with partial usage, got %+v", res.UsageCoverage)
		}
	})

	t.Run("stream finishing right as MaxDuration expires still preserves resp.Usage", func(t *testing.T) {
		mockLLM := llm.ClientFunc(func(sctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			<-sctx.Done()
			// Simulate client returning nil error with populated resp.Usage right as deadline hit.
			return llm.Response{
				Model:   "m1",
				Content: "just finished",
				Usage:   llm.Usage{InputTokens: llm.Int64Ptr(88), OutputTokens: llm.Int64Ptr(12)},
			}, nil
		})

		loop, err := NewLoop(Config{
			Client: mockLLM,
			Budget: Budget{MaxDuration: 30 * time.Millisecond},
		})
		if err != nil {
			t.Fatal(err)
		}

		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "race"}, nil)
		if err != nil {
			t.Fatalf("RunTurn failed: %v", err)
		}
		if res.StopReason != StopBudgetExhausted {
			t.Fatalf("StopReason = %q, want %q", res.StopReason, StopBudgetExhausted)
		}
		if res.Usage.InputTokens == nil || *res.Usage.InputTokens != 88 ||
			res.Usage.OutputTokens == nil || *res.Usage.OutputTokens != 12 {
			t.Fatalf("TurnResult.Usage lost resp.Usage on deadline race: %+v", res.Usage)
		}
		if res.UsageCoverage == nil || res.UsageCoverage.Status != UsageCoverageComplete ||
			res.UsageCoverage.ReportedSteps != 1 || res.UsageCoverage.TotalSteps != 1 {
			t.Fatalf("expected complete UsageCoverage (1/1) when full resp.Usage arrived on deadline race, got %+v", res.UsageCoverage)
		}
	})

	t.Run("pending_verification preserved under active budgets with accumulated usage", func(t *testing.T) {
		mockLLM := llm.ClientFunc(func(sctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			return llm.Response{
				Model: "m1",
				ToolCalls: []llm.ToolCall{{
					ID:        "c1",
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"code":"write()"}`),
				}},
				Usage: llm.Usage{InputTokens: llm.Int64Ptr(60), OutputTokens: llm.Int64Ptr(15)},
			}, nil
		})

		loop, err := NewLoop(Config{
			Client: mockLLM,
			Runner: RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
				return ExecResult{
					Status:      StatusUnconfirmedWrite,
					Unconfirmed: true,
				}, ErrUnconfirmedWrite
			}),
			Budget: Budget{
				MaxSteps:       4,
				MaxDuration:    30 * time.Second,
				MaxTotalTokens: 1000,
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "write"}, nil)
		if err != nil {
			t.Fatalf("RunTurn failed: %v", err)
		}
		if res.StopReason != StopPendingVerification {
			t.Fatalf("StopReason = %q, want %q", res.StopReason, StopPendingVerification)
		}
		if res.Usage.InputTokens == nil || *res.Usage.InputTokens != 60 ||
			res.Usage.OutputTokens == nil || *res.Usage.OutputTokens != 15 {
			t.Fatalf("TurnResult.Usage lost on pending_verification: %+v", res.Usage)
		}
		if res.UsageCoverage == nil || res.UsageCoverage.Status != UsageCoverageComplete {
			t.Fatalf("expected complete UsageCoverage, got %+v", res.UsageCoverage)
		}
	})
}
