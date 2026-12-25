package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/mode"
)

func TestNearMaxStepsSoftReminderTriggersAndProducesFinalText(t *testing.T) {
	t.Run("MaxSteps=6 triggers soft reminder at step 4 (remaining=3) and completes cleanly", func(t *testing.T) {
		var sawReminderInReq bool
		var toolsAtStep4 int
		step := 0

		mockLLM := llm.ClientFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			step++
			lastMsg := req.Messages[len(req.Messages)-1]
			hasNotice := lastMsg.Role == llm.RoleUser && strings.Contains(lastMsg.TextContent(), "System budget notice")
			if step < 4 && hasNotice {
				t.Errorf("step %d unexpectedly received limit reminder: %q", step, lastMsg.TextContent())
			}
			if step == 4 {
				sawReminderInReq = hasNotice
				toolsAtStep4 = len(req.Tools)
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "Converged answer from evidence."})
				return llm.Response{
					Model:      "test-model",
					Content:    "Converged answer from evidence.",
					Usage:      llm.Usage{InputTokens: llm.Int64Ptr(50), OutputTokens: llm.Int64Ptr(12)},
					StopReason: llm.StopReasonEndTurn,
				}, nil
			}
			return llm.Response{
				Model: "test-model",
				ToolCalls: []llm.ToolCall{{
					ID:        fmt.Sprintf("call_%d", step),
					Name:      DefaultToolName,
					Arguments: json.RawMessage(fmt.Sprintf(`{"code":"%d"}`, step)),
				}},
				Usage:      llm.Usage{InputTokens: llm.Int64Ptr(20), OutputTokens: llm.Int64Ptr(5)},
				StopReason: llm.StopReasonToolUse,
			}, nil
		})

		loop, err := NewLoop(Config{
			Client: mockLLM,
			Runner: RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
				return ExecResult{Status: StatusCompleted, HasResult: true, Value: req.Code}, nil
			}),
			Budget: Budget{MaxSteps: 6},
		})
		if err != nil {
			t.Fatal(err)
		}

		var reminders []LimitReminderEvent
		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "investigate"}, func(ev Event) error {
			if ev.Type == EventLimitReminder && ev.LimitReminder != nil {
				reminders = append(reminders, *ev.LimitReminder)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("RunTurn failed: %v", err)
		}
		if res.StopReason != StopCompleted {
			t.Fatalf("StopReason = %q, want %q", res.StopReason, StopCompleted)
		}
		if res.FinalText != "Converged answer from evidence." {
			t.Fatalf("FinalText = %q, want converged answer", res.FinalText)
		}
		if res.Steps != 4 || res.ToolCalls != 3 {
			t.Fatalf("steps=%d toolCalls=%d, want 4/3", res.Steps, res.ToolCalls)
		}
		if !sawReminderInReq {
			t.Fatalf("expected convergence reminder in step 4 request")
		}
		if toolsAtStep4 != 1 {
			t.Fatalf("toolsAtStep4 = %d, want 1 (soft reminder keeps tool available)", toolsAtStep4)
		}
		if len(reminders) != 1 || reminders[0].Step != 4 || reminders[0].MaxSteps != 6 || reminders[0].RemainingSteps != 3 || reminders[0].FinalStep || reminders[0].ToolsDisabled {
			t.Fatalf("unexpected reminder events: %+v", reminders)
		}
		// Ephemeral reminder must NOT pollute persisted conversation history.
		for _, m := range res.History {
			if strings.Contains(m.TextContent(), "System budget notice") {
				t.Fatalf("ephemeral limit reminder leaked into persisted history: %+v", m)
			}
		}
		if err := ValidateMessagePairs(res.History); err != nil {
			t.Fatalf("history pair violation: %v", err)
		}
	})

	t.Run("MaxSteps=4 triggers soft reminder at step 3 (remaining=2)", func(t *testing.T) {
		step := 0
		mockLLM := llm.ClientFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			step++
			if step == 3 {
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "Done at step 3"})
				return llm.Response{Model: "m1", Content: "Done at step 3", StopReason: llm.StopReasonEndTurn}, nil
			}
			return llm.Response{
				Model: "m1",
				ToolCalls: []llm.ToolCall{{
					ID:        fmt.Sprintf("c%d", step),
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"code":"1"}`),
				}},
			}, nil
		})

		loop, err := NewLoop(Config{
			Client: mockLLM,
			Runner: RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
				return ExecResult{Status: StatusCompleted, HasResult: true, Value: 1}, nil
			}),
			Budget: Budget{MaxSteps: 4},
		})
		if err != nil {
			t.Fatal(err)
		}

		var reminders []LimitReminderEvent
		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "go"}, func(ev Event) error {
			if ev.Type == EventLimitReminder && ev.LimitReminder != nil {
				reminders = append(reminders, *ev.LimitReminder)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("RunTurn failed: %v", err)
		}
		if res.StopReason != StopCompleted || res.FinalText != "Done at step 3" || res.Steps != 3 {
			t.Fatalf("unexpected TurnResult: %+v", res)
		}
		if len(reminders) != 1 || reminders[0].Step != 3 || reminders[0].RemainingSteps != 2 || reminders[0].FinalStep {
			t.Fatalf("unexpected reminders: %+v", reminders)
		}
	})
}

func TestNearMaxStepsDoesNotTriggerWhenMaxStepsBelow4(t *testing.T) {
	for _, maxSteps := range []int{1, 2, 3} {
		t.Run(fmt.Sprintf("MaxSteps=%d", maxSteps), func(t *testing.T) {
			step := 0
			mockLLM := llm.ClientFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				step++
				if len(req.Tools) != 1 || req.Tools[0].Name != DefaultToolName {
					t.Errorf("step %d: expected tool %q exposed when MaxSteps=%d, got %+v", step, DefaultToolName, maxSteps, req.Tools)
				}
				for _, m := range req.Messages {
					if strings.Contains(m.TextContent(), "System budget notice") {
						t.Errorf("step %d: unexpected limit reminder when MaxSteps=%d", step, maxSteps)
					}
				}
				return llm.Response{
					ToolCalls: []llm.ToolCall{{
						ID:        fmt.Sprintf("c%d", step),
						Name:      DefaultToolName,
						Arguments: json.RawMessage(`{"code":"1"}`),
					}},
				}, nil
			})

			loop, err := NewLoop(Config{
				Client: mockLLM,
				Runner: RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
					return ExecResult{Status: StatusCompleted, HasResult: true, Value: 1}, nil
				}),
				Budget: Budget{MaxSteps: maxSteps},
			})
			if err != nil {
				t.Fatal(err)
			}

			var reminderCount int
			res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "loop"}, func(ev Event) error {
				if ev.Type == EventLimitReminder {
					reminderCount++
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if reminderCount != 0 {
				t.Fatalf("reminderCount = %d, want 0 for MaxSteps=%d", reminderCount, maxSteps)
			}
			if res.StopReason != StopMaxTurns || res.Steps != maxSteps {
				t.Fatalf("got StopReason=%q steps=%d, want max_turns/%d", res.StopReason, res.Steps, maxSteps)
			}
		})
	}
}

func TestFinalStepGracefulWrapUpDisablesToolsAndCompletes(t *testing.T) {
	step := 0
	var seenToolCounts []int
	mockLLM := llm.ClientFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		step++
		seenToolCounts = append(seenToolCounts, len(req.Tools))
		if len(req.Tools) == 0 {
			last := req.Messages[len(req.Messages)-1]
			if !strings.Contains(last.TextContent(), "final step") || !strings.Contains(last.TextContent(), "tools are now disabled") {
				t.Errorf("final step prompt missing wrap-up instructions: %q", last.TextContent())
			}
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "Final synthesized answer after 3 tool steps."})
			return llm.Response{
				Model:      "m1",
				Content:    "Final synthesized answer after 3 tool steps.",
				Usage:      llm.Usage{InputTokens: llm.Int64Ptr(90), OutputTokens: llm.Int64Ptr(25)},
				StopReason: llm.StopReasonEndTurn,
			}, nil
		}
		return llm.Response{
			Model: "m1",
			ToolCalls: []llm.ToolCall{{
				ID:        fmt.Sprintf("call_%d", step),
				Name:      DefaultToolName,
				Arguments: json.RawMessage(fmt.Sprintf(`{"code":"%d * 10"}`, step)),
			}},
			Usage:      llm.Usage{InputTokens: llm.Int64Ptr(30), OutputTokens: llm.Int64Ptr(10)},
			StopReason: llm.StopReasonToolUse,
		}, nil
	})

	execCount := 0
	loop, err := NewLoop(Config{
		Client: mockLLM,
		Runner: RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
			execCount++
			return ExecResult{Status: StatusCompleted, HasResult: true, Value: execCount * 10}, nil
		}),
		Budget: Budget{MaxSteps: 4},
	})
	if err != nil {
		t.Fatal(err)
	}

	var reminders []LimitReminderEvent
	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "push to limit"}, func(ev Event) error {
		if ev.Type == EventLimitReminder && ev.LimitReminder != nil {
			reminders = append(reminders, *ev.LimitReminder)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if res.StopReason != StopCompleted {
		t.Fatalf("StopReason = %q, want %q", res.StopReason, StopCompleted)
	}
	if res.FinalText != "Final synthesized answer after 3 tool steps." {
		t.Fatalf("FinalText = %q", res.FinalText)
	}
	if res.Steps != 4 || res.ToolCalls != 3 || execCount != 3 {
		t.Fatalf("steps=%d toolCalls=%d execCount=%d, want 4/3/3", res.Steps, res.ToolCalls, execCount)
	}
	// Steps 1, 2, 3 expose 1 tool; step 4 (final step) exposes 0 tools.
	wantTools := []int{1, 1, 1, 0}
	if len(seenToolCounts) != len(wantTools) {
		t.Fatalf("seenToolCounts = %v, want %v", seenToolCounts, wantTools)
	}
	for i := range wantTools {
		if seenToolCounts[i] != wantTools[i] {
			t.Fatalf("seenToolCounts = %v, want %v", seenToolCounts, wantTools)
		}
	}
	if len(reminders) != 2 {
		t.Fatalf("expected 2 reminders (soft on step 3, final on step 4), got %+v", reminders)
	}
	if reminders[0].FinalStep || reminders[0].ToolsDisabled || reminders[0].RemainingSteps != 2 {
		t.Fatalf("unexpected soft reminder: %+v", reminders[0])
	}
	if !reminders[1].FinalStep || !reminders[1].ToolsDisabled || reminders[1].RemainingSteps != 1 {
		t.Fatalf("unexpected final reminder: %+v", reminders[1])
	}
	if err := ValidateMessagePairs(res.History); err != nil {
		t.Fatalf("history pair violation: %v", err)
	}
}

func TestFinalStepDisallowsToolExecutionIfModelIgnoresNoTools(t *testing.T) {
	t.Run("with wrap-up text completes cleanly without executing tool", func(t *testing.T) {
		step := 0
		mockLLM := llm.ClientFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			step++
			return llm.Response{
				Model:   "m1",
				Content: fmt.Sprintf("step-%d text", step),
				ToolCalls: []llm.ToolCall{{
					ID:        fmt.Sprintf("call_%d", step),
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"code":"1"}`),
				}},
				StopReason: llm.StopReasonToolUse,
			}, nil
		})

		execCount := 0
		loop, err := NewLoop(Config{
			Client: mockLLM,
			Runner: RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
				execCount++
				return ExecResult{Status: StatusCompleted, HasResult: true, Value: 1}, nil
			}),
			Budget: Budget{MaxSteps: 4},
		})
		if err != nil {
			t.Fatal(err)
		}

		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "stubborn"}, nil)
		if err != nil {
			t.Fatalf("RunTurn failed: %v", err)
		}
		if res.StopReason != StopCompleted {
			t.Fatalf("StopReason = %q, want %q when final wrap-up produced text", res.StopReason, StopCompleted)
		}
		if res.Notice == "" {
			t.Fatalf("expected wrap-up Notice explaining disallowed tool execution")
		}
		if res.Steps != 4 || execCount != 3 {
			t.Fatalf("steps=%d execCount=%d, want 4/3 (step 4 tool call must NOT execute)", res.Steps, execCount)
		}
		if res.FinalText != "step-4 text" {
			t.Fatalf("FinalText = %q, want %q", res.FinalText, "step-4 text")
		}
		if err := ValidateMessagePairs(res.History); err != nil {
			t.Fatalf("history pair violation when final step tool call disallowed: %v", err)
		}
	})

	t.Run("with empty text returns StopMaxTurns without executing tool", func(t *testing.T) {
		step := 0
		mockLLM := llm.ClientFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			step++
			return llm.Response{
				Model: "m1",
				ToolCalls: []llm.ToolCall{{
					ID:        fmt.Sprintf("call_%d", step),
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"code":"1"}`),
				}},
				StopReason: llm.StopReasonToolUse,
			}, nil
		})

		execCount := 0
		loop, err := NewLoop(Config{
			Client: mockLLM,
			Runner: RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
				execCount++
				return ExecResult{Status: StatusCompleted, HasResult: true, Value: 1}, nil
			}),
			Budget: Budget{MaxSteps: 4},
		})
		if err != nil {
			t.Fatal(err)
		}

		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "stubborn-empty"}, nil)
		if err != nil {
			t.Fatalf("RunTurn failed: %v", err)
		}
		if res.StopReason != StopMaxTurns {
			t.Fatalf("StopReason = %q, want %q when final wrap-up returned no text", res.StopReason, StopMaxTurns)
		}
		if res.Steps != 4 || execCount != 3 {
			t.Fatalf("steps=%d execCount=%d, want 4/3", res.Steps, execCount)
		}
		if err := ValidateMessagePairs(res.History); err != nil {
			t.Fatalf("history pair violation: %v", err)
		}
	})
}

func TestUnlimitedMaxStepsZeroAllowsManyStepsWithoutReminder(t *testing.T) {
	const totalSteps = 20 // exceeds DefaultMaxSteps (16)
	step := 0
	mockLLM := llm.ClientFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		step++
		if step == totalSteps {
			return llm.Response{Model: "m1", Content: "finished 20 steps", StopReason: llm.StopReasonEndTurn}, nil
		}
		return llm.Response{
			Model: "m1",
			ToolCalls: []llm.ToolCall{{
				ID:        fmt.Sprintf("c%d", step),
				Name:      DefaultToolName,
				Arguments: json.RawMessage(`{"code":"1"}`),
			}},
		}, nil
	})

	loop, err := NewLoop(Config{
		Client: mockLLM,
		Runner: RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
			return ExecResult{Status: StatusCompleted, HasResult: true, Value: 1}, nil
		}),
		Budget: Budget{MaxSteps: 0},
	})
	if err != nil {
		t.Fatal(err)
	}

	reminderCount := 0
	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "long run"}, func(ev Event) error {
		if ev.Type == EventLimitReminder {
			reminderCount++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if res.StopReason != StopCompleted || res.Steps != totalSteps || res.FinalText != "finished 20 steps" {
		t.Fatalf("unexpected TurnResult: %+v", res)
	}
	if reminderCount != 0 {
		t.Fatalf("reminderCount = %d, want 0 when MaxSteps=0 (unlimited)", reminderCount)
	}
}

func TestStreamRetrySucceedsWithoutDuplicatingToolsAndPreservesUsage(t *testing.T) {
	sess, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	execCalls := 0
	realRunner := NewSessionRunner(sess)
	countingRunner := RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
		execCalls++
		return realRunner.Execute(ctx, req)
	})

	var sleepDelays []time.Duration
	mockLLM := llm.NewMockClient(
		// Step 1: succeeds and runs a stateful tool call (increments counter once).
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			u := llm.Usage{InputTokens: llm.Int64Ptr(100), OutputTokens: llm.Int64Ptr(20)}
			_ = emit(llm.Event{Type: llm.EventUsage, Model: "m-retry", Usage: &u})
			return llm.Response{
				Model: "m-retry",
				ToolCalls: []llm.ToolCall{{
					ID:        "call_once",
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"code":"var n = (typeof n === 'undefined' ? 0 : n) + 1; n"}`),
				}},
				Usage:      u,
				StopReason: llm.StopReasonToolUse,
			}, nil
		},
		// Step 2 attempt 1: emits partial text, thinking, and input usage, then drops with unexpected EOF.
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventThinkingDelta, Thinking: "partial thought"})
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "discarded partial "})
			partialU := llm.Usage{InputTokens: llm.Int64Ptr(150)}
			_ = emit(llm.Event{Type: llm.EventUsage, Model: "m-retry", Usage: &partialU})
			return llm.Response{}, &llm.APIError{
				Kind:      llm.ErrKindStream,
				Protocol:  llm.ProtocolAnthropic,
				Message:   "unexpected EOF before message_stop",
				Transient: true,
			}
		},
		// Step 2 attempt 2: fails with HTTP 429 + Retry-After: 2s (before any output).
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			return llm.Response{}, &llm.APIError{
				Kind:       llm.ErrKindRateLimit,
				Protocol:   llm.ProtocolAnthropic,
				StatusCode: 429,
				RetryAfter: 2 * time.Second,
				Message:    "rate limited",
			}
		},
		// Step 2 attempt 3: succeeds cleanly with final text.
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			// Verify Step 1's tool result is intact in req.Messages and no corrupted partial assistant turn was added.
			last := req.Messages[len(req.Messages)-1]
			if tr := last.ToolResult(); last.Role != llm.RoleTool || tr == nil || !strings.Contains(tr.Content, `"result":1`) {
				t.Errorf("unexpected last message on retry attempt: %+v", last)
			}
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "Clean final answer (n=1)."})
			u := llm.Usage{InputTokens: llm.Int64Ptr(150), OutputTokens: llm.Int64Ptr(35)}
			_ = emit(llm.Event{Type: llm.EventUsage, Model: "m-retry", Usage: &u})
			return llm.Response{
				Model:      "m-retry",
				Content:    "Clean final answer (n=1).",
				Usage:      u,
				StopReason: llm.StopReasonEndTurn,
			}, nil
		},
	)

	loop, err := NewLoop(Config{
		Client: mockLLM,
		Runner: countingRunner,
		StreamRetry: StreamRetryPolicy{
			MaxRetries: 3,
			BaseDelay:  500 * time.Millisecond,
			MaxDelay:   5 * time.Second,
			RandFloat:  func() float64 { return 0.5 },
			Sleep: func(ctx context.Context, d time.Duration) error {
				sleepDelays = append(sleepDelays, d)
				return nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	var retries []StreamRetryEvent
	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "increment once"}, func(ev Event) error {
		if ev.Type == EventStreamRetry && ev.StreamRetry != nil {
			retries = append(retries, *ev.StreamRetry)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if res.StopReason != StopCompleted {
		t.Fatalf("StopReason = %q, want %q", res.StopReason, StopCompleted)
	}
	if execCalls != 1 || res.ToolCalls != 1 {
		t.Fatalf("execCalls=%d res.ToolCalls=%d, want 1/1 (must not duplicate executed tools)", execCalls, res.ToolCalls)
	}
	if res.Steps != 2 {
		t.Fatalf("res.Steps = %d, want 2 (retries must not consume extra steps)", res.Steps)
	}
	if res.FinalText != "Clean final answer (n=1)." {
		t.Fatalf("FinalText = %q, want clean retry answer without partial prefix", res.FinalText)
	}
	// Usage = Step 1 (100 in, 20 out) + Step 2 attempt 1 reported (150 in) + Step 2 attempt 3 (150 in, 35 out).
	if res.Usage.InputTokens == nil || *res.Usage.InputTokens != 400 {
		t.Fatalf("InputTokens = %v, want 400", res.Usage.InputTokens)
	}
	if res.Usage.OutputTokens == nil || *res.Usage.OutputTokens != 55 {
		t.Fatalf("OutputTokens = %v, want 55", res.Usage.OutputTokens)
	}
	if res.Usage.TotalTokens != nil {
		t.Fatalf("TotalTokens = %v, want nil (never fabricate missing usage)", *res.Usage.TotalTokens)
	}
	// Backoff delays: attempt 1 -> 500ms, attempt 2 -> Retry-After 2s (> exponential 1s).
	if len(sleepDelays) != 2 || sleepDelays[0] != 500*time.Millisecond || sleepDelays[1] != 2*time.Second {
		t.Fatalf("sleepDelays = %v, want [500ms 2s]", sleepDelays)
	}
	if len(retries) != 2 {
		t.Fatalf("retries = %+v, want 2", retries)
	}
	if retries[0].Attempt != 1 || retries[0].MaxRetries != 3 || !retries[0].HadPartialOutput || retries[0].ErrorKind != llm.ErrKindStream {
		t.Fatalf("unexpected retry[0]: %+v", retries[0])
	}
	if retries[1].Attempt != 2 || retries[1].DelayMs != 2000 || retries[1].HadPartialOutput || retries[1].ErrorKind != llm.ErrKindRateLimit {
		t.Fatalf("unexpected retry[1]: %+v", retries[1])
	}
	// Persisted transcript must contain clean final assistant message only.
	lastMsg := res.History[len(res.History)-1]
	if lastMsg.Role != llm.RoleAssistant || lastMsg.TextContent() != "Clean final answer (n=1)." {
		t.Fatalf("corrupted final assistant message in history: %+v", lastMsg)
	}
	if err := ValidateMessagePairs(res.History); err != nil {
		t.Fatalf("history pair violation: %v", err)
	}
}

func TestStreamRetryExponentialBackoffAndExhaustion(t *testing.T) {
	calls := 0
	mockLLM := llm.ClientFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		calls++
		return llm.Response{}, &llm.APIError{
			Kind:       llm.ErrKindServer,
			StatusCode: 503,
			Message:    fmt.Sprintf("upstream unavailable #%d", calls),
		}
	})

	var sleepDelays []time.Duration
	loop, err := NewLoop(Config{
		Client: mockLLM,
		StreamRetry: StreamRetryPolicy{
			MaxRetries: 3,
			BaseDelay:  100 * time.Millisecond,
			MaxDelay:   350 * time.Millisecond,
			RandFloat:  func() float64 { return 0.5 },
			Sleep: func(ctx context.Context, d time.Duration) error {
				sleepDelays = append(sleepDelays, d)
				return nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	var retryEvents int
	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "fail"}, func(ev Event) error {
		if ev.Type == EventStreamRetry {
			retryEvents++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunTurn returned fatal err: %v", err)
	}
	if res.StopReason != StopStreamError {
		t.Fatalf("StopReason = %q, want %q", res.StopReason, StopStreamError)
	}
	if calls != 4 {
		t.Fatalf("calls = %d, want 4 (1 initial + 3 retries)", calls)
	}
	if retryEvents != 3 {
		t.Fatalf("retryEvents = %d, want 3", retryEvents)
	}
	wantDelays := []time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 350 * time.Millisecond}
	if len(sleepDelays) != len(wantDelays) {
		t.Fatalf("sleepDelays = %v, want %v", sleepDelays, wantDelays)
	}
	for i := range wantDelays {
		if sleepDelays[i] != wantDelays[i] {
			t.Fatalf("sleepDelays = %v, want %v", sleepDelays, wantDelays)
		}
	}
}

func TestStreamRetryNonRetryable4xxNeverRetries(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{name: "400 bad request", err: &llm.APIError{Kind: llm.ErrKindBadRequest, StatusCode: 400, Message: "invalid params"}},
		{name: "401 unauthorized", err: &llm.APIError{Kind: llm.ErrKindAuth, StatusCode: 401, Message: "bad key"}},
		{name: "403 forbidden", err: &llm.APIError{Kind: llm.ErrKindAuth, StatusCode: 403, Message: "forbidden"}},
		{name: "invalid tool args", err: &llm.APIError{Kind: llm.ErrKindInvalidToolArgs, Message: "truncated tool JSON"}},
		{name: "deterministic stream protocol error", err: &llm.APIError{Kind: llm.ErrKindStream, Message: "invalid SSE JSON", Transient: false}},
		{name: "config error", err: &llm.ConfigError{Field: "model", Message: "missing"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			sleeps := 0
			loop, err := NewLoop(Config{
				Client: llm.ClientFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
					calls++
					return llm.Response{}, tc.err
				}),
				StreamRetry: StreamRetryPolicy{
					MaxRetries: 3,
					Sleep: func(ctx context.Context, d time.Duration) error {
						sleeps++
						return nil
					},
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			retryEvents := 0
			res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "hi"}, func(ev Event) error {
				if ev.Type == EventStreamRetry {
					retryEvents++
				}
				return nil
			})
			if err != nil {
				t.Fatalf("RunTurn returned unexpected err: %v", err)
			}
			if res.StopReason != StopStreamError {
				t.Fatalf("StopReason = %q, want %q", res.StopReason, StopStreamError)
			}
			if calls != 1 || sleeps != 0 || retryEvents != 0 {
				t.Fatalf("non-retryable error retried: calls=%d sleeps=%d retryEvents=%d", calls, sleeps, retryEvents)
			}
		})
	}
}

func TestStreamRetryContextCancelAbortsBackoffImmediately(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	calls := 0
	mockLLM := llm.ClientFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		calls++
		return llm.Response{}, &llm.APIError{
			Kind:    llm.ErrKindNetwork,
			Message: "connection reset by peer",
		}
	})

	loop, err := NewLoop(Config{
		Client: mockLLM,
		StreamRetry: StreamRetryPolicy{
			MaxRetries: 3,
			BaseDelay:  10 * time.Second, // long real backoff; ctx cancel must abort immediately
			MaxDelay:   30 * time.Second,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	res, err := loop.RunTurn(ctx, TurnInput{UserMessage: "cancel during backoff"}, func(ev Event) error {
		if ev.Type == EventStreamRetry {
			go func() {
				time.Sleep(20 * time.Millisecond)
				cancel()
			}()
		}
		return nil
	})
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("RunTurn returned fatal err: %v", err)
	}
	if res.StopReason != StopCanceled {
		t.Fatalf("StopReason = %q, want %q", res.StopReason, StopCanceled)
	}
	if !errors.Is(res.Err, context.Canceled) {
		t.Fatalf("res.Err = %v, want context.Canceled", res.Err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1 (must not re-invoke Stream after cancel)", calls)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("cancel during backoff took too long: %s", elapsed)
	}
}

func TestStreamRetryEndToEndWithHTTPClient(t *testing.T) {
	handler := llm.NewMockHandler(
		// Attempt 1: HTTP 502 bad gateway
		llm.MockStep{
			StatusCode:  http.StatusBadGateway,
			ContentType: "application/json",
			Body:        `{"error":{"type":"server_error","message":"temporary gateway error"}}`,
		},
		// Attempt 2: mid-stream unexpected EOF before [DONE]
		llm.MockStep{
			Chunks: []llm.MockChunk{
				{Data: `{"model":"gpt-4o","choices":[{"index":0,"delta":{"content":"cut off..."}}]}`},
			},
		},
		// Attempt 3: clean complete SSE stream
		llm.MockStep{
			Chunks: []llm.MockChunk{
				{Data: `{"model":"gpt-4o","choices":[{"index":0,"delta":{"content":"Recovered cleanly!"}}]}`},
				{Data: `{"model":"gpt-4o","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`},
				{Data: `{"model":"gpt-4o","choices":[],"usage":{"prompt_tokens":25,"completion_tokens":5,"total_tokens":30}}`},
				{Data: `[DONE]`},
			},
		},
	)
	srv := httptest.NewServer(handler)
	defer srv.Close()

	client, err := llm.NewClient(llm.Config{
		Protocol: llm.ProtocolOpenAI,
		BaseURL:  srv.URL,
		Model:    "gpt-4o",
		APIKey:   llm.NewSecret("sk-test-e2e-retry"),
	}, llm.WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	loop, err := NewLoop(Config{
		Client: client,
		StreamRetry: StreamRetryPolicy{
			MaxRetries: 3,
			Sleep:      func(context.Context, time.Duration) error { return nil },
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "hello"}, nil)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.StopReason != StopCompleted || res.FinalText != "Recovered cleanly!" {
		t.Fatalf("unexpected TurnResult: %+v", res)
	}
	if len(handler.Recorded()) != 3 {
		t.Fatalf("HTTP requests = %d, want 3", len(handler.Recorded()))
	}
	if res.Usage.TotalTokens == nil || *res.Usage.TotalTokens != 30 {
		t.Fatalf("unexpected usage: %+v", res.Usage)
	}
}

func TestStreamRetryPolicyValidationAndCustomSleepCancelGuard(t *testing.T) {
	// MaxDelay < BaseDelay is rejected by NewLoop.
	if _, err := NewLoop(Config{
		Client: llm.NewMockClient(),
		StreamRetry: StreamRetryPolicy{
			BaseDelay: 5 * time.Second,
			MaxDelay:  1 * time.Second,
		},
	}); err == nil {
		t.Fatalf("expected error when MaxDelay < BaseDelay")
	}

	// MaxDelay smaller than DefaultStreamRetryBaseDelay caps delay strictly.
	policy := StreamRetryPolicy{MaxDelay: 100 * time.Millisecond}
	if got := policy.backoffDelay(1, &llm.APIError{Kind: llm.ErrKindRateLimit, RetryAfter: 5 * time.Second}); got != 100*time.Millisecond {
		t.Fatalf("backoffDelay = %s, want 100ms cap", got)
	}

	// Custom Sleep that cancels ctx and returns nil must NOT invoke Stream again.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	calls := 0
	loop, err := NewLoop(Config{
		Client: llm.ClientFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			calls++
			if calls == 1 {
				return llm.Response{}, &llm.APIError{Kind: llm.ErrKindNetwork, Message: "reset"}
			}
			return llm.Response{Content: "should never run"}, nil
		}),
		StreamRetry: StreamRetryPolicy{
			MaxRetries: 2,
			Sleep: func(ctx context.Context, d time.Duration) error {
				cancel()
				return nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := loop.RunTurn(ctx, TurnInput{UserMessage: "hi"}, nil)
	if err != nil {
		t.Fatalf("RunTurn fatal err: %v", err)
	}
	if res.StopReason != StopCanceled || !errors.Is(res.Err, context.Canceled) || calls != 1 {
		t.Fatalf("expected StopCanceled with calls=1, got stop=%q err=%v calls=%d", res.StopReason, res.Err, calls)
	}
}

func TestStreamRetryJitterBoundsAndValidation(t *testing.T) {
	// Invalid Jitter values are rejected by NewLoop.
	for _, bad := range []float64{-0.1, 1.1, math.NaN(), math.Inf(1)} {
		if _, err := NewLoop(Config{
			Client:      llm.NewMockClient(),
			StreamRetry: StreamRetryPolicy{Jitter: bad},
		}); err == nil {
			t.Fatalf("expected error for invalid Jitter %v", bad)
		}
	}

	// Default jitter (±25%) stays strictly within [0.75*expected, min(1.25*expected, maxD)]
	// and varies across calls.
	policy := StreamRetryPolicy{
		BaseDelay: 500 * time.Millisecond,
		MaxDelay:  2 * time.Second,
	}
	seen := make(map[time.Duration]bool)
	for i := 0; i < 32; i++ {
		d1 := policy.backoffDelay(1, nil)
		if d1 < 375*time.Millisecond || d1 > 625*time.Millisecond {
			t.Fatalf("attempt 1 jittered delay %s out of [375ms, 625ms]", d1)
		}
		seen[d1] = true

		// Attempt 3 base = 2s (equals MaxDelay) -> jitter must never exceed MaxDelay.
		d3 := policy.backoffDelay(3, nil)
		if d3 < 1500*time.Millisecond || d3 > 2*time.Second {
			t.Fatalf("attempt 3 jittered delay %s out of [1.5s, 2s]", d3)
		}

		// Provider Retry-After acts as floor (capped at MaxDelay).
		dRA := policy.backoffDelay(1, &llm.APIError{Kind: llm.ErrKindRateLimit, RetryAfter: 1500 * time.Millisecond})
		if dRA != 1500*time.Millisecond {
			t.Fatalf("Retry-After delay = %s, want 1.5s", dRA)
		}
	}
	if len(seen) < 2 {
		t.Fatalf("expected default jitter to vary delays across samples, got %v", seen)
	}

	// Extreme MaxInt64 delays must saturate cleanly without int64 overflow to 1ms.
	maxPolicyExact := StreamRetryPolicy{
		BaseDelay: time.Duration(math.MaxInt64),
		MaxDelay:  time.Duration(math.MaxInt64),
		RandFloat: func() float64 { return 0.5 },
	}
	if got := maxPolicyExact.backoffDelay(1, nil); got != time.Duration(math.MaxInt64) {
		t.Fatalf("MaxInt64 delay with r=0.5 = %v, want MaxInt64", got)
	}
	maxPolicyHigh := StreamRetryPolicy{
		BaseDelay: time.Duration(math.MaxInt64),
		MaxDelay:  time.Duration(math.MaxInt64),
		RandFloat: func() float64 { return 0.99 },
	}
	if got := maxPolicyHigh.backoffDelay(1, nil); got != time.Duration(math.MaxInt64) {
		t.Fatalf("MaxInt64 delay with r=0.99 = %v, want MaxInt64", got)
	}
}

func TestStreamRetryOpenAIMidReplyGatewayErrorAndTCPDropPreservesJSState(t *testing.T) {
	sess, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	execCalls := 0
	realRunner := NewSessionRunner(sess)
	countingRunner := RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
		execCalls++
		return realRunner.Execute(ctx, req)
	})

	reqNum := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqNum++
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		writeChunk := func(data string) {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
			if flusher != nil {
				flusher.Flush()
			}
		}

		switch reqNum {
		case 1:
			// Step 1: set persistent JS window state once.
			writeChunk(`{"model":"deepseek-v4.1-flash","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_step1","type":"function","function":{"name":"run_code","arguments":"{\"code\":\"var persisted = 'from-step-1'; persisted\"}"}}]}}]}`)
			writeChunk(`{"model":"deepseek-v4.1-flash","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`)
			writeChunk(`[DONE]`)
		case 2:
			// Step 2 attempt 1: partial output then Magpie-style SSE api_error mid-reply.
			writeChunk(`{"model":"deepseek-v4.1-flash","choices":[{"index":0,"delta":{"content":"halfway..."}}]}`)
			writeChunk(`{"error":{"type":"api_error","message":"Remote magpie: connection lost mid-reply (http2: client connection force closed via ClientConn.Close)"}}`)
		case 3:
			// Step 2 attempt 2: partial output then abrupt mid-stream TCP disconnect.
			writeChunk(`{"model":"deepseek-v4.1-flash","choices":[{"index":0,"delta":{"content":"dropped..."}}]}`)
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
					return
				}
			}
		case 4:
			// Step 2 attempt 3: succeeds and reads persisted JS state from Step 1.
			writeChunk(`{"model":"deepseek-v4.1-flash","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_step2","type":"function","function":{"name":"run_code","arguments":"{\"code\":\"persisted + ':ok'\"}"}}]}}]}`)
			writeChunk(`{"model":"deepseek-v4.1-flash","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`)
			writeChunk(`[DONE]`)
		default:
			// Step 3: final answer confirming preserved state.
			writeChunk(`{"model":"deepseek-v4.1-flash","choices":[{"index":0,"delta":{"content":"Completed cleanly with persisted state."}}]}`)
			writeChunk(`{"model":"deepseek-v4.1-flash","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)
			writeChunk(`[DONE]`)
		}
	}))
	defer srv.Close()

	client, err := llm.NewClient(llm.Config{
		Protocol: llm.ProtocolOpenAI,
		BaseURL:  srv.URL,
		Model:    "deepseek-v4.1-flash",
		APIKey:   llm.NewSecret("sk-test-magpie-retry"),
	}, llm.WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	loop, err := NewLoop(Config{
		Client: client,
		Runner: countingRunner,
		StreamRetry: StreamRetryPolicy{
			MaxRetries: 3,
			Sleep:      func(context.Context, time.Duration) error { return nil },
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	var retries []StreamRetryEvent
	var toolResults []string
	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "verify retry"}, func(ev Event) error {
		if ev.Type == EventStreamRetry && ev.StreamRetry != nil {
			retries = append(retries, *ev.StreamRetry)
		}
		if ev.Type == EventToolCallResult && ev.ToolResult != nil {
			toolResults = append(toolResults, fmt.Sprint(ev.ToolResult.Result))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if res.StopReason != StopCompleted || res.FinalText != "Completed cleanly with persisted state." {
		t.Fatalf("unexpected TurnResult: %+v", res)
	}
	if execCalls != 2 || res.ToolCalls != 2 || res.Steps != 3 {
		t.Fatalf("execCalls=%d toolCalls=%d steps=%d, want 2/2/3", execCalls, res.ToolCalls, res.Steps)
	}
	if len(toolResults) != 2 || toolResults[0] != "from-step-1" || toolResults[1] != "from-step-1:ok" {
		t.Fatalf("JS window state not preserved across retries: %v", toolResults)
	}
	if len(retries) != 2 {
		t.Fatalf("expected 2 StreamRetry events, got %+v", retries)
	}
	if retries[0].Attempt != 1 || retries[0].ErrorKind != llm.ErrKindServer || !retries[0].HadPartialOutput {
		t.Fatalf("unexpected retry[0]: %+v", retries[0])
	}
	if retries[1].Attempt != 2 || !retries[1].HadPartialOutput {
		t.Fatalf("unexpected retry[1]: %+v", retries[1])
	}
}

func TestDefaultMaxSteps32ConvergenceProgression(t *testing.T) {
	const maxSteps = 32
	step := 0
	var seenToolCounts []int
	var penultimateMsg string
	var finalMsg string

	mockLLM := llm.ClientFunc(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		step++
		seenToolCounts = append(seenToolCounts, len(req.Tools))
		last := req.Messages[len(req.Messages)-1]
		hasNotice := last.Role == llm.RoleUser && strings.Contains(last.TextContent(), "System budget notice")
		if step < 30 && hasNotice {
			t.Errorf("step %d unexpectedly received budget notice: %q", step, last.TextContent())
		}
		if step == 31 {
			penultimateMsg = last.TextContent()
		}
		if step == 32 {
			finalMsg = last.TextContent()
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "Synthesized final summary at step 32."})
			return llm.Response{
				Model:      "m1",
				Content:    "Synthesized final summary at step 32.",
				StopReason: llm.StopReasonEndTurn,
			}, nil
		}
		return llm.Response{
			Model: "m1",
			ToolCalls: []llm.ToolCall{{
				ID:        fmt.Sprintf("c%d", step),
				Name:      DefaultToolName,
				Arguments: json.RawMessage(fmt.Sprintf(`{"code":"%d"}`, step)),
			}},
			StopReason: llm.StopReasonToolUse,
		}, nil
	})

	loop, err := NewLoop(Config{
		Client: mockLLM,
		Runner: RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
			return ExecResult{Status: StatusCompleted, HasResult: true, Value: req.Code}, nil
		}),
		Budget: Budget{MaxSteps: maxSteps},
	})
	if err != nil {
		t.Fatal(err)
	}

	var reminders []LimitReminderEvent
	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "deep review"}, func(ev Event) error {
		if ev.Type == EventLimitReminder && ev.LimitReminder != nil {
			reminders = append(reminders, *ev.LimitReminder)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if res.StopReason != StopCompleted || res.Steps != 32 || res.ToolCalls != 31 {
		t.Fatalf("unexpected TurnResult: %+v", res)
	}
	if res.FinalText != "Synthesized final summary at step 32." {
		t.Fatalf("FinalText = %q", res.FinalText)
	}
	if len(reminders) != 3 {
		t.Fatalf("expected 3 reminders (steps 30, 31, 32), got %d: %+v", len(reminders), reminders)
	}
	if reminders[0].Step != 30 || reminders[0].RemainingSteps != 3 || reminders[0].ToolsDisabled {
		t.Fatalf("unexpected step 30 reminder: %+v", reminders[0])
	}
	if reminders[1].Step != 31 || reminders[1].RemainingSteps != 2 || reminders[1].ToolsDisabled || !strings.Contains(penultimateMsg, "last step with tools enabled") {
		t.Fatalf("unexpected step 31 penultimate reminder: %+v msg=%q", reminders[1], penultimateMsg)
	}
	if reminders[2].Step != 32 || reminders[2].RemainingSteps != 1 || !reminders[2].FinalStep || !reminders[2].ToolsDisabled || !strings.Contains(finalMsg, "tools are now disabled") {
		t.Fatalf("unexpected step 32 final reminder: %+v msg=%q", reminders[2], finalMsg)
	}
	if len(seenToolCounts) != 32 || seenToolCounts[30] != 1 || seenToolCounts[31] != 0 {
		t.Fatalf("expected tools enabled through step 31 and disabled on step 32, got counts[30]=%d counts[31]=%d", seenToolCounts[30], seenToolCounts[31])
	}
}
