package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/mode"
)

func TestAgentLoop_ToolTimeoutSoftInterruptPreservesWindowAndStuckDestroys(t *testing.T) {
	t.Run("ToolTimeoutSoftInterruptPreservesVarsForNextStep", func(t *testing.T) {
		sess, err := mode.New(mode.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()

		if _, err := sess.Submit(context.Background(), mode.Request{Code: `const seed = 42`}); err != nil {
			t.Fatalf("seed: %v", err)
		}

		mockLLM := llm.NewMockClient(
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				return llm.Response{
					Model: "m1",
					ToolCalls: []llm.ToolCall{{
						ID:        "call_to",
						Name:      DefaultToolName,
						Arguments: json.RawMessage(`{"code":"while (true) {}"}`),
					}},
					StopReason: llm.StopReasonToolUse,
				}, nil
			},
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				last := req.Messages[len(req.Messages)-1]
				if last.ToolResult == nil || !strings.Contains(last.ToolResult.Content, `"status":"timeout"`) ||
					!strings.Contains(last.ToolResult.Content, `"state_partial":true`) {
					t.Errorf("expected soft timeout feedback, got %+v", last.ToolResult)
				}
				return llm.Response{
					Model: "m1",
					ToolCalls: []llm.ToolCall{{
						ID:        "call_check",
						Name:      DefaultToolName,
						Arguments: json.RawMessage(`{"code":"seed"}`),
					}},
					StopReason: llm.StopReasonToolUse,
				}, nil
			},
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				last := req.Messages[len(req.Messages)-1]
				if last.ToolResult == nil || !strings.Contains(last.ToolResult.Content, `"result":42`) {
					t.Errorf("expected seed=42 to survive soft timeout, got %+v", last.ToolResult)
				}
				return llm.Response{
					Model:      "m1",
					Content:    "recovered with seed=42",
					StopReason: llm.StopReasonEndTurn,
				}, nil
			},
		)

		loop, err := NewLoop(Config{
			Client:      mockLLM,
			Runner:      NewSessionRunner(sess),
			ToolTimeout: 50 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}

		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "test tool timeout"}, nil)
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.StopReason != StopCompleted || res.SessionClosed || sess.Closed() || res.FinalText != "recovered with seed=42" {
			t.Fatalf("unexpected RunTurn result: %+v closed=%v", res, sess.Closed())
		}
	})

	t.Run("StuckSyncHostCallDestroysWindowAfterGrace", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		finished := make(chan struct{})

		reg := mode.NewStaticRegistry(nil)
		_ = reg.RegisterNative("stuck", map[string]any{
			"hang": mode.NewSyncFunc("stuck.hang", func(context.Context, []any) (any, error) {
				close(started)
				defer close(finished)
				<-release
				return nil, nil
			}),
		})

		sess, err := mode.New(mode.Options{
			Modules:        reg,
			InterruptGrace: 50 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		mockLLM := llm.NewMockClient(func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			return llm.Response{
				Model: "m1",
				ToolCalls: []llm.ToolCall{{
					ID:        "call_hang",
					Name:      DefaultToolName,
					Arguments: json.RawMessage(`{"code":"require('stuck').hang()"}`),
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

		go func() {
			<-started
			cancel()
		}()

		var toolEv *ToolCallResultEvent
		res, err := loop.RunTurn(ctx, TurnInput{UserMessage: "hang"}, func(ev Event) error {
			if ev.Type == EventToolCallResult {
				toolEv = ev.ToolResult
			}
			return nil
		})
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.StopReason != StopCanceled || !res.SessionClosed || !sess.Closed() {
			t.Fatalf("stuck sync host call should destroy session: res=%+v closed=%v", res, sess.Closed())
		}
		if toolEv == nil || !toolEv.SessionClosed || !strings.Contains(strings.ToLower(toolEv.Notice), "destroyed") {
			t.Fatalf("expected destroyed notice on tool_call_result, got %+v", toolEv)
		}

		close(release)
		<-finished
	})
}
