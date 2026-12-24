package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/mode"
)

func TestSingleLoopNeverGrantsFuturePermissions(t *testing.T) {
	var deciderCalls int
	decider := PermissionDeciderFunc(func(ctx context.Context, req PermissionRequest) (PermissionReply, error) {
		deciderCalls++
		if deciderCalls == 1 {
			return PermissionReply{Decision: PermissionAllow, Reason: "approved once"}, nil
		}
		return PermissionReply{Decision: PermissionDeny, Reason: "second call denied"}, nil
	})

	var executed []string
	runner := RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
		executed = append(executed, req.CallID)
		return ExecResult{Status: StatusCompleted, HasResult: true, Value: "ok"}, nil
	})

	mockLLM := llm.NewMockClient(
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			return llm.Response{
				ToolCalls: []llm.ToolCall{
					{ID: "call_1", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"1"}`)},
					{ID: "call_2", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"2"}`)},
				},
			}, nil
		},
	)

	loop, err := NewLoop(Config{
		Client:            mockLLM,
		Runner:            runner,
		PermissionDecider: decider,
		OnPermissionDeny:  DenyStopTurn,
	})
	if err != nil {
		t.Fatal(err)
	}

	var replies []PermissionReplyEvent
	res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "run two"}, func(ev Event) error {
		if ev.Type == EventPermissionReply && ev.PermissionReply != nil {
			replies = append(replies, *ev.PermissionReply)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.StopReason != StopPermissionDenied {
		t.Fatalf("StopReason = %q, want %q", res.StopReason, StopPermissionDenied)
	}
	if deciderCalls != 2 {
		t.Fatalf("deciderCalls = %d, want 2 (first approval must NEVER grant future call)", deciderCalls)
	}
	if len(executed) != 1 || executed[0] != "call_1" {
		t.Fatalf("executed = %v, want [call_1] only", executed)
	}
	if len(replies) != 2 || replies[0].Scope != PermissionScopeOnce || replies[1].Scope != PermissionScopeOnce || replies[1].Decision != PermissionDeny {
		t.Fatalf("unexpected permission replies: %+v", replies)
	}
	if err := ValidateMessagePairs(res.History); err != nil {
		t.Fatalf("history pair violation: %v", err)
	}
}

func TestPermissionDenyFeedbackToModelAndMissingCapability(t *testing.T) {
	t.Run("deny feedback to model", func(t *testing.T) {
		mockLLM := llm.NewMockClient(
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				return llm.Response{
					ToolCalls: []llm.ToolCall{{ID: "c1", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"1"}`)}},
				}, nil
			},
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				last := req.Messages[len(req.Messages)-1]
				if tr := last.ToolResult(); last.Role != llm.RoleTool || tr == nil || !tr.IsError || !strings.Contains(tr.Content, "permission_denied") {
					t.Fatalf("expected permission_denied feedback, got %+v", last)
				}
				return llm.Response{Content: "Understood, I will not run that."}, nil
			},
		)

		loop, err := NewLoop(Config{
			Client: mockLLM,
			Runner: RunnerFunc(func(ctx context.Context, req ExecRequest) (ExecResult, error) {
				t.Errorf("runner must not execute when permission denied")
				return ExecResult{}, nil
			}),
			PermissionDecider: PermissionDeciderFunc(func(ctx context.Context, req PermissionRequest) (PermissionReply, error) {
				return PermissionReply{Decision: PermissionDeny, Reason: "policy blocked"}, nil
			}),
			OnPermissionDeny: DenyFeedbackToModel,
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "try"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.StopReason != StopCompleted || res.FinalText != "Understood, I will not run that." {
			t.Fatalf("unexpected result: %+v", res)
		}
	})

	t.Run("missing capability (unmounted module + unknown tool + nil runner)", func(t *testing.T) {
		sess, err := mode.New(mode.Options{}) // zero modules mounted
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()

		mockLLM := llm.NewMockClient(
			// Step 1: call an unknown tool + try require('fs') in zero-module session
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				return llm.Response{
					ToolCalls: []llm.ToolCall{
						{ID: "u1", Name: "shell_exec", Arguments: json.RawMessage(`{"cmd":"ls"}`)},
						{ID: "u2", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"require('fs')"}`)},
					},
				}, nil
			},
			// Step 2: verify both verifiable errors arrived cleanly
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				if len(req.Messages) < 4 {
					t.Fatalf("expected 2 tool results, got %d messages", len(req.Messages))
				}
				tr1 := req.Messages[len(req.Messages)-2].ToolResult()
				tr2 := req.Messages[len(req.Messages)-1].ToolResult()
				if tr1 == nil || !tr1.IsError || !strings.Contains(tr1.Content, StatusCapabilityMissing) {
					t.Fatalf("expected capability_missing for unknown tool, got %+v", tr1)
				}
				if tr2 == nil || !tr2.IsError || !strings.Contains(tr2.Content, "runtime_error") {
					t.Fatalf("expected verifiable runtime_error for missing module, got %+v", tr2)
				}
				return llm.Response{Content: "Missing capabilities reported cleanly."}, nil
			},
		)

		loop, err := NewLoop(Config{
			Client: mockLLM,
			Runner: NewSessionRunner(sess),
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: "check"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.StopReason != StopCompleted || res.FinalText != "Missing capabilities reported cleanly." {
			t.Fatalf("unexpected result: %+v", res)
		}

		// Also verify nil Runner returns verifiable capability_missing error without panic.
		nilRunnerLLM := llm.NewMockClient(
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				return llm.Response{
					ToolCalls: []llm.ToolCall{{ID: "n1", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"1+1"}`)}},
				}, nil
			},
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				last := req.Messages[len(req.Messages)-1].ToolResult()
				if last == nil || !strings.Contains(last.Content, StatusCapabilityMissing) {
					t.Fatalf("expected capability_missing for nil runner, got %+v", last)
				}
				return llm.Response{Content: "No window attached."}, nil
			},
		)
		nilLoop, err := NewLoop(Config{Client: nilRunnerLLM})
		if err != nil {
			t.Fatal(err)
		}
		nilRes, err := nilLoop.RunTurn(context.Background(), TurnInput{UserMessage: "calc"}, nil)
		if err != nil || nilRes.StopReason != StopCompleted {
			t.Fatalf("nil runner loop failed: res=%+v err=%v", nilRes, err)
		}
	})
}

func TestParallelLoopInstancesDoNotShareStateWindowOrCapabilities(t *testing.T) {
	const workers = 4
	var wg sync.WaitGroup
	errs := make(chan error, workers)

	for i := 0; i < workers; i++ {
		workerID := i
		wg.Add(1)
		go func() {
			defer wg.Done()

			// Even workers mount a private native module; odd workers have ZERO modules.
			var opts mode.Options
			if workerID%2 == 0 {
				reg := mode.NewStaticRegistry(nil)
				idCopy := workerID
				if err := reg.RegisterNative("secret_cap", map[string]any{
					"id": mode.NewSyncFunc("id", func(ctx context.Context, args []any) (any, error) {
						return idCopy, nil
					}),
				}); err != nil {
					errs <- err
					return
				}
				opts.Modules = reg
			}

			sess, err := mode.New(opts)
			if err != nil {
				errs <- err
				return
			}
			defer sess.Close()

			mockLLM := llm.NewMockClient(
				func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
					code := fmt.Sprintf("const tag = 'worker-%d'; let cap = 'none'; try { cap = String(require('secret_cap').id()); } catch (e) { cap = 'denied'; } ({ tag, cap })", workerID)
					args, _ := json.Marshal(map[string]any{"code": code})
					return llm.Response{
						ToolCalls: []llm.ToolCall{{
							ID:        fmt.Sprintf("call-%d", workerID),
							Name:      DefaultToolName,
							Arguments: args,
						}},
					}, nil
				},
				func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
					// Ensure history only contains this worker's own user prompt.
					wantPrompt := fmt.Sprintf("prompt-%d", workerID)
					if len(req.Messages) != 3 || req.Messages[0].TextContent() != wantPrompt {
						return llm.Response{}, fmt.Errorf("worker %d saw foreign history: %+v", workerID, req.Messages)
					}
					return llm.Response{Content: req.Messages[2].ToolResult().Content}, nil
				},
			)

			loop, err := NewLoop(Config{
				Client: mockLLM,
				Runner: NewSessionRunner(sess),
			})
			if err != nil {
				errs <- err
				return
			}

			res, err := loop.RunTurn(context.Background(), TurnInput{UserMessage: fmt.Sprintf("prompt-%d", workerID)}, nil)
			if err != nil {
				errs <- err
				return
			}
			wantTag := fmt.Sprintf(`"tag":"worker-%d"`, workerID)
			if !strings.Contains(res.FinalText, wantTag) {
				errs <- fmt.Errorf("worker %d missing %s in %s", workerID, wantTag, res.FinalText)
				return
			}
			if workerID%2 == 0 {
				wantCap := fmt.Sprintf(`"cap":"%d"`, workerID)
				if !strings.Contains(res.FinalText, wantCap) {
					errs <- fmt.Errorf("even worker %d expected %s in %s", workerID, wantCap, res.FinalText)
					return
				}
			} else if !strings.Contains(res.FinalText, `"cap":"denied"`) {
				errs <- fmt.Errorf("odd worker %d unexpectedly accessed secret_cap: %s", workerID, res.FinalText)
				return
			}
		}()
	}

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}
