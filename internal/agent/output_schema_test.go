package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/llm"
)

func mustTestOutputSchema(t *testing.T) *llm.OutputSchema {
	t.Helper()
	s, err := llm.CompileOutputSchema("answer", []byte(`{
		"type": "object",
		"properties": {
			"answer": {"type": "integer"},
			"summary": {"type": "string"}
		},
		"required": ["answer", "summary"],
		"additionalProperties": false
	}`))
	if err != nil {
		t.Fatalf("CompileOutputSchema: %v", err)
	}
	return s
}

func TestLoopOutputSchema_FirstPassValidWithIntermediateToolCall(t *testing.T) {
	schema := mustTestOutputSchema(t)
	runner := RunnerFunc(func(_ context.Context, _ ExecRequest) (ExecResult, error) {
		return ExecResult{Status: StatusCompleted, HasResult: true, Value: 42}, nil
	})

	client := llm.NewMockClient(
		func(_ context.Context, req llm.Request, _ func(llm.Event) error) (llm.Response, error) {
			if req.OutputSchema == nil || len(req.Tools) != 1 || req.Tools[0].Name != DefaultToolName {
				t.Errorf("step 1 expected OutputSchema + run_code tool, got schema=%v tools=%+v", req.OutputSchema != nil, req.Tools)
			}
			return llm.Response{
				Model: "gpt-5",
				ToolCalls: []llm.ToolCall{{
					ID:        "call_1",
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"code":"6*7"}`),
				}},
				StopReason: llm.StopReasonToolUse,
			}, nil
		},
		func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			out := `{"answer":42,"summary":"six times seven"}`
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: out})
			return llm.Response{Model: "gpt-5", Content: out, StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	loop, err := NewLoop(Config{
		Client:       client,
		Runner:       runner,
		OutputSchema: schema,
	})
	if err != nil {
		t.Fatalf("NewLoop: %v", err)
	}

	var failedEvents int
	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "compute 6*7"}, func(ev Event) error {
		if ev.Type == EventOutputValidationFailed {
			failedEvents++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunTurn error: %v", err)
	}
	if res.StopReason != StopCompleted || res.Outcome != OutcomeCompleted || res.ErrorCategory != "" {
		t.Fatalf("unexpected outcome: stop=%q outcome=%q errCat=%q err=%q", res.StopReason, res.Outcome, res.ErrorCategory, res.Error)
	}
	if failedEvents != 0 || res.Steps != 2 || res.ToolCalls != 1 || res.FinalText != `{"answer":42,"summary":"six times seven"}` {
		t.Fatalf("unexpected result: failed=%d steps=%d calls=%d text=%q", failedEvents, res.Steps, res.ToolCalls, res.FinalText)
	}
}

func TestLoopOutputSchema_SingleToolDisabledRepairSucceeds(t *testing.T) {
	schema := mustTestOutputSchema(t)
	runner := RunnerFunc(func(_ context.Context, _ ExecRequest) (ExecResult, error) {
		return ExecResult{Status: StatusCompleted, HasResult: true, Value: 42}, nil
	})

	client := llm.NewMockClient(
		// Step 1: executes run_code.
		func(_ context.Context, req llm.Request, _ func(llm.Event) error) (llm.Response, error) {
			return llm.Response{
				Model: "gpt-5",
				ToolCalls: []llm.ToolCall{{
					ID:        "call_1",
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"code":"6*7"}`),
				}},
				StopReason: llm.StopReasonToolUse,
			}, nil
		},
		// Step 2: returns markdown-wrapped JSON (fails local validation).
		func(_ context.Context, req llm.Request, _ func(llm.Event) error) (llm.Response, error) {
			return llm.Response{
				Model:      "gpt-5",
				Content:    "```json\n{\"answer\":42,\"summary\":\"ok\"}\n```",
				StopReason: llm.StopReasonEndTurn,
			}, nil
		},
		// Step 3 (repair): MUST have Tools == nil and receive repair notice.
		func(_ context.Context, req llm.Request, _ func(llm.Event) error) (llm.Response, error) {
			if len(req.Tools) != 0 {
				t.Errorf("repair step must disable tools, got %+v", req.Tools)
			}
			lastMsg := req.Messages[len(req.Messages)-1]
			if lastMsg.Role != llm.RoleUser || !strings.Contains(lastMsg.TextContent(), "[System output schema notice]") {
				t.Errorf("repair step missing repair notice, got %+v", lastMsg)
			}
			return llm.Response{
				Model:      "gpt-5",
				Content:    `{"answer":42,"summary":"ok"}`,
				StopReason: llm.StopReasonEndTurn,
			}, nil
		},
	)

	loop, err := NewLoop(Config{
		Client:       client,
		Runner:       runner,
		OutputSchema: schema,
	})
	if err != nil {
		t.Fatalf("NewLoop: %v", err)
	}

	var valEvents []OutputValidationFailedEvent
	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "compute"}, func(ev Event) error {
		if ev.Type == EventOutputValidationFailed && ev.OutputValidationFailed != nil {
			valEvents = append(valEvents, *ev.OutputValidationFailed)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunTurn error: %v", err)
	}
	if res.StopReason != StopCompleted || res.Outcome != OutcomeCompleted {
		t.Fatalf("expected repaired OutcomeCompleted, got stop=%q outcome=%q err=%q", res.StopReason, res.Outcome, res.Error)
	}
	if res.FinalText != `{"answer":42,"summary":"ok"}` || res.Steps != 3 || res.ToolCalls != 1 {
		t.Fatalf("unexpected repair result: text=%q steps=%d calls=%d", res.FinalText, res.Steps, res.ToolCalls)
	}
	if len(valEvents) != 1 || valEvents[0].Attempt != 1 || !valEvents[0].WillRepair {
		t.Fatalf("unexpected validation events: %+v", valEvents)
	}
	// History must end cleanly with the repaired assistant message (no consecutive assistant turns).
	if err := ValidateMessagePairs(res.History); err != nil {
		t.Fatalf("ValidateMessagePairs failed: %v", err)
	}
	if len(res.History) < 2 || res.History[len(res.History)-1].TextContent() != `{"answer":42,"summary":"ok"}` {
		t.Fatalf("history did not replace invalid draft with repaired JSON: %+v", res.History)
	}
}

func TestLoopOutputSchema_RepairStillFailsStopsAtOneAttempt(t *testing.T) {
	schema := mustTestOutputSchema(t)

	client := llm.NewMockClient(
		func(_ context.Context, _ llm.Request, _ func(llm.Event) error) (llm.Response, error) {
			return llm.Response{Model: "gpt-5", Content: `{"answer":"wrong_type","summary":"x"}`, StopReason: llm.StopReasonEndTurn}, nil
		},
		func(_ context.Context, req llm.Request, _ func(llm.Event) error) (llm.Response, error) {
			if len(req.Tools) != 0 {
				t.Errorf("repair step must disable tools")
			}
			return llm.Response{Model: "gpt-5", Content: `still not json`, StopReason: llm.StopReasonEndTurn}, nil
		},
		// Must never be reached!
		func(_ context.Context, _ llm.Request, _ func(llm.Event) error) (llm.Response, error) {
			t.Errorf("must not execute more than one repair step")
			return llm.Response{Content: `{"answer":1,"summary":"late"}`}, nil
		},
	)

	loop, err := NewLoop(Config{
		Client:       client,
		OutputSchema: schema,
		Budget:       Budget{MaxSteps: 10},
	})
	if err != nil {
		t.Fatalf("NewLoop: %v", err)
	}

	var valEvents []OutputValidationFailedEvent
	var turnEnd *TurnEndEvent
	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "hi"}, func(ev Event) error {
		if ev.Type == EventOutputValidationFailed && ev.OutputValidationFailed != nil {
			valEvents = append(valEvents, *ev.OutputValidationFailed)
		}
		if ev.Type == EventTurnEnd && ev.TurnEnd != nil {
			cp := *ev.TurnEnd
			turnEnd = &cp
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunTurn error: %v", err)
	}
	if res.Outcome != OutcomeOutputInvalid || res.ErrorCategory != OutcomeOutputInvalid || !errors.Is(res.Err, ErrOutputValidationFailed) {
		t.Fatalf("expected OutcomeOutputInvalid, got outcome=%q errCat=%q err=%v", res.Outcome, res.ErrorCategory, res.Err)
	}
	if res.Steps != 2 || len(client.Requests()) != 2 {
		t.Fatalf("expected exactly 2 steps (initial + 1 repair), got steps=%d reqs=%d", res.Steps, len(client.Requests()))
	}
	if len(valEvents) != 2 || !valEvents[0].WillRepair || valEvents[1].WillRepair || valEvents[1].SkipReason != "repair_exhausted" {
		t.Fatalf("unexpected validation events: %+v", valEvents)
	}
	if turnEnd == nil || turnEnd.Outcome != OutcomeOutputInvalid || turnEnd.ErrorCategory != OutcomeOutputInvalid {
		t.Fatalf("unexpected turn_end: %+v", turnEnd)
	}
}

func TestLoopOutputSchema_RepairDisallowsToolCallsAndRespectsBudgets(t *testing.T) {
	schema := mustTestOutputSchema(t)

	t.Run("step budget exhausted skips repair", func(t *testing.T) {
		client := llm.NewMockClient(
			func(_ context.Context, _ llm.Request, _ func(llm.Event) error) (llm.Response, error) {
				return llm.Response{Model: "gpt-5", Content: "bad output", StopReason: llm.StopReasonEndTurn}, nil
			},
		)
		loop, err := NewLoop(Config{
			Client:       client,
			OutputSchema: schema,
			Budget:       Budget{MaxSteps: 1},
		})
		if err != nil {
			t.Fatal(err)
		}
		var valEvs []OutputValidationFailedEvent
		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "hi"}, func(ev Event) error {
			if ev.Type == EventOutputValidationFailed && ev.OutputValidationFailed != nil {
				valEvs = append(valEvs, *ev.OutputValidationFailed)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Outcome != OutcomeOutputInvalid || res.Steps != 1 || len(valEvs) != 1 || valEvs[0].WillRepair || valEvs[0].SkipReason != "step_budget_exhausted" {
			t.Fatalf("unexpected step-budget skip: res=%+v valEvs=%+v", res, valEvs)
		}
	})

	t.Run("token budget exhausted skips repair", func(t *testing.T) {
		client := llm.NewMockClient(
			func(_ context.Context, _ llm.Request, _ func(llm.Event) error) (llm.Response, error) {
				return llm.Response{
					Model:      "gpt-5",
					Content:    "bad output",
					Usage:      llm.Usage{InputTokens: llm.Int64Ptr(60), OutputTokens: llm.Int64Ptr(40), TotalTokens: llm.Int64Ptr(100)},
					StopReason: llm.StopReasonEndTurn,
				}, nil
			},
		)
		loop, err := NewLoop(Config{
			Client:       client,
			OutputSchema: schema,
			Budget:       Budget{MaxSteps: 5, MaxTotalTokens: 100},
		})
		if err != nil {
			t.Fatal(err)
		}
		var valEvs []OutputValidationFailedEvent
		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "hi"}, func(ev Event) error {
			if ev.Type == EventOutputValidationFailed && ev.OutputValidationFailed != nil {
				valEvs = append(valEvs, *ev.OutputValidationFailed)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Outcome != OutcomeOutputInvalid || res.Steps != 1 || len(valEvs) != 1 || valEvs[0].WillRepair || valEvs[0].SkipReason != "token_budget_exhausted" {
			t.Fatalf("unexpected token-budget skip: res=%+v valEvs=%+v", res, valEvs)
		}
	})

	t.Run("duration budget exhausted skips repair", func(t *testing.T) {
		now := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
		client := llm.NewMockClient(
			func(_ context.Context, _ llm.Request, _ func(llm.Event) error) (llm.Response, error) {
				now = now.Add(2 * time.Second)
				return llm.Response{Model: "gpt-5", Content: "bad output", StopReason: llm.StopReasonEndTurn}, nil
			},
		)
		loop, err := NewLoop(Config{
			Client:       client,
			OutputSchema: schema,
			Budget:       Budget{MaxSteps: 5, MaxDuration: time.Second},
		})
		if err != nil {
			t.Fatal(err)
		}
		loop.now = func() time.Time { return now }
		var valEvs []OutputValidationFailedEvent
		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "hi"}, func(ev Event) error {
			if ev.Type == EventOutputValidationFailed && ev.OutputValidationFailed != nil {
				valEvs = append(valEvs, *ev.OutputValidationFailed)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Outcome != OutcomeOutputInvalid || res.Steps != 1 || len(valEvs) != 1 || valEvs[0].WillRepair || valEvs[0].SkipReason != "time_budget_exhausted" {
			t.Fatalf("unexpected time-budget skip: res=%+v valEvs=%+v", res, valEvs)
		}
	})

	t.Run("tool call emitted during repair step is never executed", func(t *testing.T) {
		execCount := 0
		runner := RunnerFunc(func(_ context.Context, _ ExecRequest) (ExecResult, error) {
			execCount++
			return ExecResult{Status: StatusCompleted, HasResult: true, Value: "ran"}, nil
		})
		client := llm.NewMockClient(
			func(_ context.Context, _ llm.Request, _ func(llm.Event) error) (llm.Response, error) {
				return llm.Response{Model: "gpt-5", Content: "bad", StopReason: llm.StopReasonEndTurn}, nil
			},
			func(_ context.Context, _ llm.Request, _ func(llm.Event) error) (llm.Response, error) {
				return llm.Response{
					Model: "gpt-5",
					ToolCalls: []llm.ToolCall{{
						ID:        "call_forbidden",
						Name:      DefaultToolName,
						Arguments: json.RawMessage(`{"code":"1+1"}`),
					}},
					StopReason: llm.StopReasonToolUse,
				}, nil
			},
		)
		loop, err := NewLoop(Config{
			Client:       client,
			Runner:       runner,
			OutputSchema: schema,
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "hi"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if execCount != 0 {
			t.Fatalf("repair step executed tool %d times, want 0", execCount)
		}
		if res.Outcome != OutcomeOutputInvalid {
			t.Fatalf("expected OutcomeOutputInvalid, got %q", res.Outcome)
		}
	})

	t.Run("insufficient context window skips repair before emitting will_repair=true", func(t *testing.T) {
		client := llm.NewMockClient(
			func(_ context.Context, _ llm.Request, _ func(llm.Event) error) (llm.Response, error) {
				return llm.Response{
					Model:      "gpt-5",
					Content:    strings.Repeat("not json ", 60),
					Usage:      llm.Usage{InputTokens: llm.Int64Ptr(850), OutputTokens: llm.Int64Ptr(50)},
					StopReason: llm.StopReasonEndTurn,
				}, nil
			},
		)
		loop, err := NewLoop(Config{
			Client:       client,
			Protocol:     llm.ProtocolOpenAIResponses,
			Model:        "gpt-5",
			MaxTokens:    100,
			Capabilities: llm.Capabilities{ContextWindow: 1000},
			Compactor:    NewThinkingPruner(ThinkingPrunerConfig{}),
			OutputSchema: schema,
			Budget:       Budget{MaxSteps: 5},
		})
		if err != nil {
			t.Fatal(err)
		}
		var valEvs []OutputValidationFailedEvent
		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "hi"}, func(ev Event) error {
			if ev.Type == EventOutputValidationFailed && ev.OutputValidationFailed != nil {
				valEvs = append(valEvs, *ev.OutputValidationFailed)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Outcome != OutcomeOutputInvalid || res.Steps != 1 || len(valEvs) != 1 || valEvs[0].WillRepair || valEvs[0].SkipReason != "context_budget_exhausted" {
			t.Fatalf("expected context_budget_exhausted skip with OutcomeOutputInvalid, got res=%+v valEvs=%+v", res, valEvs)
		}
	})

	t.Run("repair step on penultimate step does not emit contradictory tools-enabled reminder", func(t *testing.T) {
		step := 0
		var repairPromptSeen string
		var repairToolsCount int
		client := llm.ClientFunc(func(_ context.Context, req llm.Request, _ func(llm.Event) error) (llm.Response, error) {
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
					StopReason: llm.StopReasonToolUse,
				}, nil
			case 2:
				// Step 2 of 4 returns invalid JSON -> triggers repair on step 3 (remaining == 2).
				return llm.Response{
					Model:      "m1",
					Content:    "not json",
					StopReason: llm.StopReasonEndTurn,
				}, nil
			default:
				repairToolsCount = len(req.Tools)
				repairPromptSeen = req.Messages[len(req.Messages)-1].TextContent()
				return llm.Response{
					Model:      "m1",
					Content:    `{"answer":42,"summary":"ok"}`,
					StopReason: llm.StopReasonEndTurn,
				}, nil
			}
		})

		loop, err := NewLoop(Config{
			Client:       client,
			Runner:       RunnerFunc(func(_ context.Context, _ ExecRequest) (ExecResult, error) { return ExecResult{Status: StatusCompleted, HasResult: true, Value: 1}, nil }),
			OutputSchema: schema,
			Budget:       Budget{MaxSteps: 4},
		})
		if err != nil {
			t.Fatal(err)
		}

		var repairReminders []LimitReminderEvent
		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "go"}, func(ev Event) error {
			if ev.Type == EventLimitReminder && ev.Step == 3 && ev.LimitReminder != nil {
				repairReminders = append(repairReminders, *ev.LimitReminder)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Outcome != OutcomeCompleted || res.Steps != 3 {
			t.Fatalf("unexpected repair result: %+v", res)
		}
		if repairToolsCount != 0 {
			t.Fatalf("repair step must disable tools, got %d", repairToolsCount)
		}
		if len(repairReminders) != 0 {
			t.Fatalf("penultimate repair step must not emit soft tools-enabled reminder: %+v", repairReminders)
		}
		if strings.Contains(repairPromptSeen, "last step with tools enabled") || !strings.Contains(repairPromptSeen, "Tools are disabled for this single repair turn") {
			t.Fatalf("unexpected repair step prompt: %q", repairPromptSeen)
		}
	})
}
