package agent

import (
	"context"
	"encoding/json"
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
		soft.UsageCoverage != string(UsageCoverageComplete) {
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
	if reminders[0].UsageCoverage != string(UsageCoveragePartial) || !strings.Contains(reminders[0].Message, "1/2 prior steps") {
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
	if got := clampStepMaxTokens(0, 500, 4096, false); got != 0 {
		t.Fatalf("before convergence with Config.MaxTokens=0: got %d, want 0", got)
	}
	if got := clampStepMaxTokens(0, 150, 4096, true); got != 150 {
		t.Fatalf("in convergence with remaining < capMaxOutput: got %d, want 150", got)
	}
	if got := clampStepMaxTokens(0, 50000, 4096, true); got != 0 {
		t.Fatalf("in convergence with remaining >= capMaxOutput: got %d, want 0", got)
	}
	if got := clampStepMaxTokens(1000, 250, 4096, false); got != 250 {
		t.Fatalf("configured MaxTokens > remaining: got %d, want 250", got)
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
