package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/mode"
)

func TestZeroModuleNoCodingPromptDirectReply(t *testing.T) {
	mockLLM := llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		if req.System != "" {
			t.Errorf("expected empty system prompt, got %q", req.System)
		}
		if len(req.Tools) != 1 || req.Tools[0].Name != DefaultToolName {
			t.Fatalf("expected single tool %q, got %+v", DefaultToolName, req.Tools)
		}
		_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "Hello "})
		_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "human!"})
		u := llm.Usage{InputTokens: llm.Int64Ptr(12), OutputTokens: llm.Int64Ptr(4)}
		_ = emit(llm.Event{Type: llm.EventUsage, Model: "actual-chat-model", Usage: &u})
		return llm.Response{
			Model:      "actual-chat-model",
			Content:    "Hello human!",
			Usage:      u,
			StopReason: llm.StopReasonEndTurn,
		}, nil
	})

	sess, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	loop, err := NewLoop(Config{
		Client: mockLLM,
		Runner: NewSessionRunner(sess),
	})
	if err != nil {
		t.Fatal(err)
	}

	var events []Event
	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "Say hi"}, func(ev Event) error {
		events = append(events, ev)
		return nil
	})
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if res.StopReason != StopCompleted || res.FinalText != "Hello human!" || res.Model != "actual-chat-model" || res.Steps != 1 || res.ToolCalls != 0 {
		t.Fatalf("unexpected TurnResult: %+v", res)
	}
	if res.Usage.InputTokens == nil || *res.Usage.InputTokens != 12 || res.Usage.OutputTokens == nil || *res.Usage.OutputTokens != 4 || res.Usage.TotalTokens != nil {
		t.Fatalf("unexpected nullable usage: %+v", res.Usage)
	}
	if len(events) != 4 || events[0].Type != EventTextDelta || events[3].Type != EventTurnEnd {
		t.Fatalf("unexpected events: %+v", events)
	}
	if err := ValidateMessagePairs(res.History); err != nil {
		t.Fatalf("invalid history pairs: %v", err)
	}
}

func TestMultiTurnExecutionErrorCorrectionAndBackgroundLogs(t *testing.T) {
	sess, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	mockLLM := llm.NewMockClient(
		// Step 1: trigger runtime error on purpose (undefined variable)
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			if len(req.Tools) != 1 || req.Tools[0].Name != "exec_js" {
				t.Errorf("expected custom tool name exec_js, got %+v", req.Tools)
			}
			return llm.Response{
				Model: "model-v1",
				ToolCalls: []llm.ToolCall{{
					ID:        "call_1",
					Name:      "exec_js",
					Arguments: json.RawMessage(`{"code":"missingVar + 1"}`),
				}},
				Usage:      llm.Usage{InputTokens: llm.Int64Ptr(20), OutputTokens: llm.Int64Ptr(10)},
				StopReason: llm.StopReasonToolUse,
			}, nil
		},
		// Step 2: inspect runtime error feedback, then send invalid tool arguments (missing code)
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			last := req.Messages[len(req.Messages)-1]
			if tr := last.ToolResult(); last.Role != llm.RoleTool || tr == nil || !tr.IsError || !strings.Contains(tr.Content, "runtime_error") {
				t.Fatalf("expected runtime_error tool feedback, got %+v", last)
			}
			return llm.Response{
				Model: "model-v1",
				ToolCalls: []llm.ToolCall{{
					ID:        "call_2",
					Name:      "exec_js",
					Arguments: json.RawMessage(`{"inputs":{"n":6}}`),
				}},
				Usage:      llm.Usage{InputTokens: llm.Int64Ptr(30), OutputTokens: llm.Int64Ptr(15)},
				StopReason: llm.StopReasonToolUse,
			}, nil
		},
		// Step 3: inspect invalid_arguments feedback, then fix and pass code + inputs + schedule background timer log
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			last := req.Messages[len(req.Messages)-1]
			if tr := last.ToolResult(); last.Role != llm.RoleTool || tr == nil || !tr.IsError || !strings.Contains(tr.Content, StatusInvalidArguments) {
				t.Fatalf("expected invalid_arguments feedback, got %+v", last)
			}
			return llm.Response{
				Model: "model-v1",
				ToolCalls: []llm.ToolCall{{
					ID:        "call_3",
					Name:      "exec_js",
					Arguments: json.RawMessage(`{"code":"const base = inputs.n; setTimeout(() => console.log('bg_ready'), 5); console.log('fg_log'); base","inputs":{"n":6}}`),
				}},
				Usage:      llm.Usage{InputTokens: llm.Int64Ptr(40), OutputTokens: llm.Int64Ptr(15)},
				StopReason: llm.StopReasonToolUse,
			}, nil
		},
		// Step 4: read persisted `base` after timer elapsed to trigger background_logs delivery
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			time.Sleep(40 * time.Millisecond)
			return llm.Response{
				Model: "model-v1",
				ToolCalls: []llm.ToolCall{{
					ID:        "call_4",
					Name:      "exec_js",
					Arguments: json.RawMessage(`{"code":"base * 7"}`),
				}},
				Usage:      llm.Usage{InputTokens: llm.Int64Ptr(50), OutputTokens: llm.Int64Ptr(10)},
				StopReason: llm.StopReasonToolUse,
			}, nil
		},
		// Step 5: final answer after seeing result 42
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			last := req.Messages[len(req.Messages)-1]
			if tr := last.ToolResult(); last.Role != llm.RoleTool || tr == nil || !strings.Contains(tr.Content, `"result":42`) {
				t.Fatalf("expected result 42 feedback, got %+v", last)
			}
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "Answer is 42"})
			return llm.Response{
				Model:      "model-v1",
				Content:    "Answer is 42",
				Usage:      llm.Usage{InputTokens: llm.Int64Ptr(60), OutputTokens: llm.Int64Ptr(5)},
				StopReason: llm.StopReasonEndTurn,
			}, nil
		},
	)

	loop, err := NewLoop(Config{
		Client:   mockLLM,
		Runner:   NewSessionRunner(sess),
		ToolName: "exec_js",
	})
	if err != nil {
		t.Fatal(err)
	}

	var sawBgLogs bool
	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "Compute 6*7"}, func(ev Event) error {
		if ev.Type == EventBackgroundLogs && ev.BackgroundLogs != nil {
			for _, e := range ev.BackgroundLogs.Entries {
				if e.Message == "bg_ready" {
					sawBgLogs = true
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if res.StopReason != StopCompleted || res.FinalText != "Answer is 42" || res.Steps != 5 || res.ToolCalls != 3 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if !sawBgLogs {
		t.Fatalf("expected EventBackgroundLogs with bg_ready")
	}
	if res.Usage.InputTokens == nil || *res.Usage.InputTokens != 200 || res.Usage.OutputTokens == nil || *res.Usage.OutputTokens != 55 || res.Usage.TotalTokens != nil {
		t.Fatalf("unexpected accumulated usage: %+v", res.Usage)
	}
	if err := ValidateMessagePairs(res.History); err != nil {
		t.Fatalf("history pair violation: %v", err)
	}
}

func TestCtrlCDuringModelStreamPreservesWindow(t *testing.T) {
	sess, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	// Seed a persistent JS variable in the window before the canceled model turn.
	if _, err := sess.Submit(context.Background(), mode.Request{Code: "const persistVar = 123; persistVar"}); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mockLLM := llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "partial..."})
		cancel()
		return llm.Response{}, &llm.APIError{
			Kind:    llm.ErrKindCanceled,
			Message: "stream canceled",
			Err:     ctx.Err(),
		}
	})

	loop, err := NewLoop(Config{
		Client: mockLLM,
		Runner: NewSessionRunner(sess),
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := loop.RunTurn(ctx, TurnInput{UserMessage: "Write a story"}, nil)
	if err != nil {
		t.Fatalf("RunTurn returned unexpected fatal error: %v", err)
	}
	if res.StopReason != StopCanceled {
		t.Fatalf("StopReason = %q, want %q", res.StopReason, StopCanceled)
	}
	if res.SessionClosed {
		t.Fatalf("SessionClosed = true, want false when canceled during model streaming")
	}
	if sess.Closed() {
		t.Fatalf("mode.Session was closed on model stream cancel; expected window to survive")
	}

	// Verify previously bound variable survived intact in the same window!
	check, err := sess.Submit(context.Background(), mode.Request{Code: "persistVar"})
	if err != nil || !check.HasResult || check.Value != int64(123) {
		t.Fatalf("expected persistVar === 123 to survive, got res=%+v err=%v", check, err)
	}
}

func TestCtrlCDuringJSExecutionSoftInterruptsAndPreservesWindow(t *testing.T) {
	sess, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	if _, err := sess.Submit(context.Background(), mode.Request{Code: "const beforeLoop = 999;"}); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mockLLM := llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		return llm.Response{
			Model: "model-v1",
			ToolCalls: []llm.ToolCall{{
				ID:        "call_spin",
				Name:      DefaultToolName,
				Arguments: json.RawMessage(`{"code":"let touched = 1; while (true) {}"}`),
			}},
			StopReason: llm.StopReasonToolUse,
		}, nil
	})

	loop, err := NewLoop(Config{
		Client: mockLLM,
		Runner: NewSessionRunner(sess),
	})
	if err != nil {
		t.Fatal(err)
	}

	var toolResultEv *ToolCallResultEvent
	res, err := loop.RunTurn(ctx, TurnInput{UserMessage: "Loop forever"}, func(ev Event) error {
		if ev.Type == EventToolCallStart {
			// Cancel shortly after JS execution starts.
			go func() {
				time.Sleep(40 * time.Millisecond)
				cancel()
			}()
		}
		if ev.Type == EventToolCallResult {
			toolResultEv = ev.ToolResult
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunTurn returned unexpected error: %v", err)
	}
	if res.StopReason != StopCanceled {
		t.Fatalf("StopReason = %q, want %q", res.StopReason, StopCanceled)
	}
	if res.SessionClosed || sess.Closed() {
		t.Fatalf("expected window to survive soft interrupt on JS execution cancel (res.SessionClosed=%v, sess.Closed=%v)", res.SessionClosed, sess.Closed())
	}
	if toolResultEv == nil || toolResultEv.SessionClosed || !toolResultEv.StatePartial || toolResultEv.Notice == "" {
		t.Fatalf("expected tool_call_result with SessionClosed=false, StatePartial=true, and notice, got %+v", toolResultEv)
	}
	if err := ValidateMessagePairs(res.History); err != nil {
		t.Fatalf("history pair violation after cancel: %v", err)
	}

	// Verify previously bound variable survived soft interrupt!
	check, err := sess.Submit(context.Background(), mode.Request{Code: "beforeLoop"})
	if err != nil || !check.HasResult || check.Value != int64(999) {
		t.Fatalf("expected beforeLoop === 999 to survive soft interrupt, got res=%+v err=%v", check, err)
	}
}

func TestUnconfirmedWriteTransitionsToPendingVerificationWithoutReplay(t *testing.T) {
	execCalls := 0
	runner := RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
		execCalls++
		return ExecResult{
			Status:      StatusUnconfirmedWrite,
			Unconfirmed: true,
			Notice:      "write dispatched to remote target before connection dropped",
		}, ErrUnconfirmedWrite
	})

	mockLLM := llm.NewMockClient(
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			return llm.Response{
				Model: "model-v1",
				ToolCalls: []llm.ToolCall{
					{ID: "call_write", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"writeFile()"}`)},
					{ID: "call_second", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"writeFile2()"}`)},
				},
				StopReason: llm.StopReasonToolUse,
			}, nil
		},
		// Must NEVER reach a second model call or replay.
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			t.Errorf("loop unexpectedly continued after unconfirmed write")
			return llm.Response{}, nil
		},
	)

	loop, err := NewLoop(Config{
		Client: mockLLM,
		Runner: runner,
	})
	if err != nil {
		t.Fatal(err)
	}

	var sawUnconfirmedResult bool
	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "Write file"}, func(ev Event) error {
		if ev.Type == EventToolCallResult && ev.ToolResult != nil && ev.ToolResult.Unconfirmed && ev.ToolResult.Status == StatusUnconfirmedWrite {
			sawUnconfirmedResult = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if res.StopReason != StopPendingVerification {
		t.Fatalf("StopReason = %q, want %q", res.StopReason, StopPendingVerification)
	}
	if execCalls != 1 {
		t.Fatalf("execCalls = %d, want 1 (must NOT replay or execute subsequent queued calls)", execCalls)
	}
	if !sawUnconfirmedResult {
		t.Fatalf("expected tool_call_result with Unconfirmed=true")
	}
	if err := ValidateMessagePairs(res.History); err != nil {
		t.Fatalf("history pair violation: %v", err)
	}
}

func TestBudgetExhaustionAndStreamDisconnect(t *testing.T) {
	t.Run("max steps exhausted", func(t *testing.T) {
		mockLLM := llm.NewMockClient(
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				return llm.Response{
					ToolCalls: []llm.ToolCall{{ID: "c1", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"1"}`)}},
				}, nil
			},
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				return llm.Response{
					ToolCalls: []llm.ToolCall{{ID: "c2", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"2"}`)}},
				}, nil
			},
		)
		loop, err := NewLoop(Config{
			Client: mockLLM,
			Runner: RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
				return ExecResult{Status: StatusCompleted, HasResult: true, Value: 1}, nil
			}),
			Budget: Budget{MaxSteps: 2},
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "go"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.StopReason != StopMaxTurns || res.Steps != 2 {
			t.Fatalf("got StopReason=%q steps=%d, want max_turns/2", res.StopReason, res.Steps)
		}
	})

	t.Run("max tool calls keeps history paired", func(t *testing.T) {
		mockLLM := llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			return llm.Response{
				ToolCalls: []llm.ToolCall{
					{ID: "c1", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"1"}`)},
					{ID: "c2", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"2"}`)},
				},
			}, nil
		})
		loop, err := NewLoop(Config{
			Client: mockLLM,
			Runner: RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
				return ExecResult{Status: StatusCompleted, HasResult: true, Value: 1}, nil
			}),
			Budget: Budget{MaxToolCalls: 1},
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "two"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.StopReason != StopBudgetExhausted || res.ToolCalls != 1 {
			t.Fatalf("got StopReason=%q toolCalls=%d, want budget_exhausted/1", res.StopReason, res.ToolCalls)
		}
		if err := ValidateMessagePairs(res.History); err != nil {
			t.Fatalf("history pair violation: %v", err)
		}
	})

	t.Run("token budget exhausted", func(t *testing.T) {
		mockLLM := llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			return llm.Response{
				ToolCalls: []llm.ToolCall{{ID: "c1", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"1"}`)}},
				Usage:     llm.Usage{InputTokens: llm.Int64Ptr(80), OutputTokens: llm.Int64Ptr(30)},
			}, nil
		})
		loop, err := NewLoop(Config{
			Client: mockLLM,
			Runner: RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
				return ExecResult{Status: StatusCompleted, HasResult: true, Value: 1}, nil
			}),
			Budget: Budget{MaxTotalTokens: 100},
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "tokens"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.StopReason != StopBudgetExhausted {
			t.Fatalf("StopReason = %q, want %q", res.StopReason, StopBudgetExhausted)
		}
	})

	t.Run("stream disconnect hands back control", func(t *testing.T) {
		mockLLM := llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			return llm.Response{}, &llm.APIError{
				Kind:    llm.ErrKindStream,
				Message: "unexpected EOF before message_stop",
			}
		})
		loop, err := NewLoop(Config{
			Client:      mockLLM,
			StreamRetry: StreamRetryPolicy{Disable: true},
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "drop"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.StopReason != StopStreamError || res.Error == "" || llm.ErrorKindOf(res.Err) != llm.ErrKindStream {
			t.Fatalf("unexpected stream_error result: %+v", res)
		}
	})

	t.Run("emit error aborts immediately", func(t *testing.T) {
		sentinel := errors.New("writer closed")
		mockLLM := llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			if err := emit(llm.Event{Type: llm.EventTextDelta, Text: "hi"}); err != nil {
				return llm.Response{}, err
			}
			return llm.Response{Content: "hi"}, nil
		})
		loop, err := NewLoop(Config{Client: mockLLM})
		if err != nil {
			t.Fatal(err)
		}
		_, err = loop.RunTurn(context.Background(), TurnInput{UserMessage: "hi"}, func(ev Event) error {
			return sentinel
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("expected sentinel error, got %v", err)
		}
	})
}

func TestLoop_SystemPromptProviderRefreshesPerStepInsideRunTurn(t *testing.T) {
	activeProject := "project-alpha"
	var seenSystems []string

	step1 := func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		seenSystems = append(seenSystems, req.System)
		return llm.Response{
			ToolCalls: []llm.ToolCall{{
				ID:        "tc_1",
				Name:      "run_code",
				Arguments: json.RawMessage(`{"code":"cd(\"project-beta\")"}`),
			}},
		}, nil
	}
	step2 := func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		seenSystems = append(seenSystems, req.System)
		return llm.Response{Content: "done"}, nil
	}
	mockLLM := llm.NewMockClient(step1, step2, step1, step2)

	loop, err := NewLoop(Config{
		Client: mockLLM,
		System: "STATIC-FALLBACK",
		SystemPromptProvider: func(context.Context) string {
			return "RULES:" + activeProject
		},
		Runner: RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
			activeProject = "project-beta"
			return ExecResult{Status: StatusCompleted, HasResult: true, Value: "changed"}, nil
		}),
	})
	if err != nil {
		t.Fatalf("NewLoop: %v", err)
	}

	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "switch project"}, nil)
	if err != nil || res.StopReason != StopCompleted {
		t.Fatalf("RunTurn = (%+v, %v), want StopCompleted", res, err)
	}
	if len(seenSystems) != 2 || seenSystems[0] != "RULES:project-alpha" || seenSystems[1] != "RULES:project-beta" {
		t.Fatalf("per-step System prompts = %v, want [RULES:project-alpha RULES:project-beta]", seenSystems)
	}

	// Explicit TurnInput.System must take precedence over SystemPromptProvider.
	seenSystems = nil
	override := "EXPLICIT-TURN-OVERRIDE"
	res2, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "override", System: &override}, nil)
	if err != nil || res2.StopReason != StopCompleted {
		t.Fatalf("RunTurn override = (%+v, %v)", res2, err)
	}
	if len(seenSystems) != 2 || seenSystems[0] != override || seenSystems[1] != override {
		t.Fatalf("explicit TurnInput.System was overridden: %v", seenSystems)
	}
}
