package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/klarkxy/doro/internal/llm"
)

func TestUsageAccumulatorThreeScopesAndNoDoubleCount(t *testing.T) {
	var acc usageAccumulator

	// Step 1 (OpenAI style: cached_tokens is subset of prompt_tokens, reasoning_tokens is subset of completion_tokens).
	acc.Add(llm.Usage{
		InputTokens:     llm.Int64Ptr(100),
		OutputTokens:    llm.Int64Ptr(40),
		CacheReadTokens: llm.Int64Ptr(30),
		ReasoningTokens: llm.Int64Ptr(25),
		TotalTokens:     llm.Int64Ptr(140),
	})
	// Step 2 (higher prompt context, omitted TotalTokens -> must use Input + Output without double-counting ReasoningTokens).
	acc.Add(llm.Usage{
		InputTokens:     llm.Int64Ptr(220),
		OutputTokens:    llm.Int64Ptr(60),
		CacheReadTokens: llm.Int64Ptr(100),
		ReasoningTokens: llm.Int64Ptr(35),
	})

	// 1. Cumulative Usage across steps.
	// Step 2 omitted TotalTokens, so cumulative TotalTokens must stay nil rather than a partial sum!
	cum := acc.Snapshot()
	if cum.InputTokens == nil || *cum.InputTokens != 320 ||
		cum.OutputTokens == nil || *cum.OutputTokens != 100 ||
		cum.CacheReadTokens == nil || *cum.CacheReadTokens != 130 ||
		cum.ReasoningTokens == nil || *cum.ReasoningTokens != 60 ||
		cum.CacheWriteTokens != nil ||
		cum.TotalTokens != nil {
		t.Fatalf("unexpected cumulative Snapshot(): %+v", cum)
	}

	// When EVERY step reports TotalTokens, cumulative TotalTokens equals their sum.
	var fullTotalAcc usageAccumulator
	fullTotalAcc.Add(llm.Usage{InputTokens: llm.Int64Ptr(100), OutputTokens: llm.Int64Ptr(40), TotalTokens: llm.Int64Ptr(140)})
	fullTotalAcc.Add(llm.Usage{InputTokens: llm.Int64Ptr(220), OutputTokens: llm.Int64Ptr(60), TotalTokens: llm.Int64Ptr(280)})
	if snap := fullTotalAcc.Snapshot(); snap.TotalTokens == nil || *snap.TotalTokens != 420 {
		t.Fatalf("expected cumulative TotalTokens=420 when all steps report it, got %+v", snap)
	}

	// BudgetedTokens sums Step 1 (140) + Step 2 (220+60=280) = 420 without double-counting reasoning or cache.
	if got := acc.BudgetedTokens(); got != 420 {
		t.Fatalf("BudgetedTokens() = %d, want 420", got)
	}

	// 2. Single-request Usage (latest request only).
	last := acc.LastRequest()
	if last.InputTokens == nil || *last.InputTokens != 220 ||
		last.OutputTokens == nil || *last.OutputTokens != 60 ||
		last.ReasoningTokens == nil || *last.ReasoningTokens != 35 ||
		last.TotalTokens != nil {
		t.Fatalf("unexpected LastRequest(): %+v", last)
	}

	// 3. Context Occupancy (derived strictly from latest single request, never cumulative).
	occOAI := acc.ContextOccupancy(llm.ProtocolOpenAI, 1000)
	if occOAI.InputTokens == nil || *occOAI.InputTokens != 220 {
		t.Fatalf("ContextOccupancy(OpenAI).InputTokens = %v, want 220", occOAI.InputTokens)
	}
	if ratio, ok := occOAI.Ratio(); !ok || ratio < 0.219 || ratio > 0.221 {
		t.Fatalf("ContextOccupancy(OpenAI).Ratio() = (%v, %v), want ~0.22", ratio, ok)
	}

	// Anthropic single-request context occupancy & BudgetedTokens both include cache_read + cache_write partitions.
	anthAcc := usageAccumulator{protocol: llm.ProtocolAnthropic}
	anthAcc.Add(llm.Usage{
		InputTokens:      llm.Int64Ptr(100),
		CacheReadTokens:  llm.Int64Ptr(50),
		CacheWriteTokens: llm.Int64Ptr(25),
		OutputTokens:     llm.Int64Ptr(30),
		ReasoningTokens:  llm.Int64Ptr(15),
	})
	occAnth := anthAcc.ContextOccupancy(llm.ProtocolAnthropic, 1000)
	if occAnth.InputTokens == nil || *occAnth.InputTokens != 175 {
		t.Fatalf("ContextOccupancy(Anthropic).InputTokens = %v, want 175", occAnth.InputTokens)
	}
	if got := anthAcc.BudgetedTokens(); got != 205 {
		t.Fatalf("Anthropic BudgetedTokens() = %d, want 205 (175 input+cache + 30 output, no reasoning double-count)", got)
	}

	// Failed attempt usage updates cumulative/budget without clobbering LastRequest;
	// a completed step with omitted usage clears LastRequest so ContextOccupancy never returns stale ratios.
	anthAcc.AddAttempt(llm.Usage{InputTokens: llm.Int64Ptr(999)})
	if lastAnth := anthAcc.LastRequest(); lastAnth.InputTokens == nil || *lastAnth.InputTokens != 100 {
		t.Fatalf("AddAttempt clobbered LastRequest: %+v", lastAnth)
	}
	anthAcc.RecordStep(llm.Usage{})
	if !anthAcc.LastRequest().IsEmpty() {
		t.Fatalf("RecordStep(empty) did not clear stale LastRequest: %+v", anthAcc.LastRequest())
	}
	if _, ok := anthAcc.ContextOccupancy(llm.ProtocolAnthropic, 1000).Ratio(); ok {
		t.Fatalf("expected ContextOccupancy.Ratio() ok=false after step with omitted usage")
	}
}

func TestLoopPassesEffortAndAccumulatesReasoningTokens(t *testing.T) {
	// Invalid effort rejected by NewLoop.
	if _, err := NewLoop(Config{
		Client: llm.NewMockClient(),
		Effort: llm.ReasoningEffort("invalid-level"),
	}); err == nil {
		t.Fatalf("expected NewLoop to reject invalid Effort")
	}

	var seenEfforts []llm.ReasoningEffort
	mockLLM := llm.NewMockClient(
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			seenEfforts = append(seenEfforts, req.Effort)
			u := llm.Usage{
				InputTokens:     llm.Int64Ptr(50),
				OutputTokens:    llm.Int64Ptr(20),
				ReasoningTokens: llm.Int64Ptr(12),
			}
			_ = emit(llm.Event{Type: llm.EventUsage, Model: "o3-mini", Usage: &u})
			return llm.Response{
				Model: "o3-mini",
				ToolCalls: []llm.ToolCall{{
					ID:        "c1",
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"code":"21*2"}`),
				}},
				Usage:      u,
				StopReason: llm.StopReasonToolUse,
			}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			seenEfforts = append(seenEfforts, req.Effort)
			u := llm.Usage{
				InputTokens:     llm.Int64Ptr(90),
				OutputTokens:    llm.Int64Ptr(15),
				ReasoningTokens: llm.Int64Ptr(8),
			}
			_ = emit(llm.Event{Type: llm.EventUsage, Model: "o3-mini", Usage: &u})
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "42"})
			return llm.Response{
				Model:      "o3-mini",
				Content:    "42",
				Usage:      u,
				StopReason: llm.StopReasonEndTurn,
			}, nil
		},
	)

	loop, err := NewLoop(Config{
		Client: mockLLM,
		Runner: RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
			return ExecResult{Status: StatusCompleted, HasResult: true, Value: 42}, nil
		}),
		Effort: llm.EffortHigh,
	})
	if err != nil {
		t.Fatalf("NewLoop: %v", err)
	}

	var stepUsages []llm.Usage
	var turnEndUsage *llm.Usage
	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "compute"}, func(ev Event) error {
		if ev.Type == EventUsage && ev.Usage != nil {
			stepUsages = append(stepUsages, ev.Usage.Usage.Clone())
		}
		if ev.Type == EventTurnEnd && ev.TurnEnd != nil && ev.TurnEnd.Usage != nil {
			u := ev.TurnEnd.Usage.Clone()
			turnEndUsage = &u
		}
		return nil
	})
	if err != nil || res.StopReason != StopCompleted {
		t.Fatalf("RunTurn failed: res=%+v err=%v", res, err)
	}

	if len(seenEfforts) != 2 || seenEfforts[0] != llm.EffortHigh || seenEfforts[1] != llm.EffortHigh {
		t.Fatalf("seenEfforts = %v, want [high high]", seenEfforts)
	}
	if len(stepUsages) != 2 || *stepUsages[0].ReasoningTokens != 12 || *stepUsages[1].ReasoningTokens != 8 {
		t.Fatalf("step EventUsage must preserve single-request ReasoningTokens, got %+v", stepUsages)
	}
	if res.Usage.ReasoningTokens == nil || *res.Usage.ReasoningTokens != 20 || res.Usage.TotalTokens != nil {
		t.Fatalf("cumulative TurnResult.Usage = %+v, want reasoning=20 total=nil", res.Usage)
	}
	if turnEndUsage == nil || turnEndUsage.ReasoningTokens == nil || *turnEndUsage.ReasoningTokens != 20 {
		t.Fatalf("TurnEndEvent.Usage = %+v, want reasoning=20", turnEndUsage)
	}
}
