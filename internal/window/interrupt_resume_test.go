package window

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/mode"
)

// Leave the expired user.ask callback detached while the same VM admits a
// new root turn. Exercise both sides of the old cancellation call.
func TestDetachedInterruptStaysWithOriginalSubmit(t *testing.T) {
	for _, tc := range []struct {
		name      string
		raw       bool
		nextAgent bool
		answer    string
	}{
		{name: "cancel releases slot before Session.Submit", raw: true},
		{name: "late reply during Window.Submit"},
		{name: "successful late text", answer: "// stale answer"},
		{name: "successful late JS", answer: "globalThis.stale = 1"},
		{name: "late reply during next Agent call", nextAgent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var win *Window
				interrupt := make(chan struct{})
				resume := make(chan struct{})
				client := llm.NewMockClient(
					func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
						if tc.raw {
							// Hold the callback just after its cancellation takes effect.
							win.activeMu.Lock()
							cancel := win.activeCancel
							win.activeCancel = func() {
								cancel()
								<-resume
							}
							win.activeMu.Unlock()
						}
						call := llm.ToolCall{ID: "expired", Name: agent.DefaultToolName, Arguments: json.RawMessage(`{"code":"await user.ask('wait?')"}`)}
						_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
						return llm.Response{ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
					},
					func(ctx context.Context, _ llm.Request, _ func(llm.Event) error) (llm.Response, error) {
						if tc.raw {
							close(interrupt)
							<-ctx.Done()
							return llm.Response{}, ctx.Err()
						}
						return llm.Response{Content: "done", StopReason: llm.StopReasonEndTurn}, nil
					},
					func(ctx context.Context, _ llm.Request, _ func(llm.Event) error) (llm.Response, error) {
						// Deliver the old Ctrl+C while a new Agent is streaming.
						close(resume)
						synctest.Wait()
						if ctx.Err() != nil {
							t.Errorf("late interrupt canceled the next Agent: %v", ctx.Err())
						}
						return llm.Response{Content: "42", StopReason: llm.StopReasonEndTurn}, nil
					},
				)
				var err error
				win, err = New(Config{
					Agent: &DoroConfig{Client: client, Model: "mock", ToolTimeout: time.Second},
					UserAsker: TUIUserAsker(func(context.Context, int, string, bool) (string, error) {
						if tc.raw {
							<-interrupt
						} else {
							<-resume
						}
						if tc.answer != "" {
							return tc.answer, nil
						}
						return "", console.ErrInterrupted
					}),
				})
				if err != nil {
					t.Fatal(err)
				}
				defer win.Close()
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				_, _ = win.Submit(ctx, console.SubmitRequest{Code: "// first"}, nil)
				reqs := client.Requests()
				if len(reqs) != 2 || !strings.Contains(lastToolResultText(reqs[1]), `"status":"timeout"`) {
					close(resume)
					t.Fatalf("expected a timed-out tool before the next turn: %+v", reqs)
				}
				code := "await sleep(25); 42"
				if tc.nextAgent {
					code = `Number(await doro.ask("second"))`
				} else {
					// Fake time advances only once the new evaluation is waiting.
					time.AfterFunc(time.Millisecond, func() { close(resume) })
				}
				var got any
				if tc.raw {
					var result mode.Result
					result, err = win.Session().Submit(ctx, mode.Request{Actor: "user", Code: code})
					got = result.Value
				} else {
					_, err = win.Submit(ctx, console.SubmitRequest{Code: code}, func(ev console.WindowEvent) error {
						if tc.answer != "" && ev.Code == tc.answer {
							t.Errorf("stale event %+v", ev)
						}
						if ev.ToolResult != nil {
							got = ev.ToolResult.Result
						}
						return nil
					})
				}
				if tc.answer != "" {
					for _, turn := range win.Record().Since(0) {
						if turn.Code == tc.answer {
							t.Errorf("late reply appended to public record: %s", tc.answer)
						}
					}
				}
				if err != nil || got != int64(42) || ctx.Err() != nil || win.Session().Closed() {
					t.Fatalf("next turn = %v, err=%v, context=%v, closed=%t", got, err, ctx.Err(), win.Session().Closed())
				}
			})
		})
	}
}

// Hold back propagation from the outer JS evaluation until the Agent
// finishes. A timed-out tool may return as soon as the user floor pops.
func TestNestedInterruptCancelsAgentBeforeTimeoutRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var win *Window
		pending := make(chan context.CancelFunc, 1)
		client := llm.NewMockClient(func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			win.activeMu.Lock()
			cancel := win.activeCancel
			win.activeCancel = func() { pending <- cancel }
			win.activeMu.Unlock()
			call := llm.ToolCall{ID: "expired", Name: agent.DefaultToolName, Arguments: json.RawMessage(`{"code":"await user.ask('continue?')"}`)}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
			return llm.Response{ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
		})
		var err error
		win, err = New(Config{
			Agent: &DoroConfig{Client: client, Model: "mock", ToolTimeout: time.Second},
			UserAsker: TUIUserAsker(func(ctx context.Context, _ int, _ string, _ bool) (string, error) {
				<-ctx.Done()
				synctest.Wait()
				return "", console.ErrInterrupted
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer win.Close()

		var status string
		var stop agent.StopReason
		_, _ = win.Submit(t.Context(), console.SubmitRequest{Code: "// ask me"}, func(ev console.WindowEvent) error {
			if ev.ToolResult != nil && ev.ToolResult.CallID == "expired" {
				status = ev.ToolResult.Status
			}
			if ev.TurnEnd != nil {
				stop = ev.TurnEnd.StopReason
				select {
				case cancel := <-pending:
					cancel()
				default:
					t.Error("Agent finished before the outer interrupt was requested")
				}
			}
			return nil
		})
		if n := len(client.Requests()); n != 1 || status != string(mode.StatusTimeout) || stop != agent.StopCanceled || win.Session().Closed() {
			t.Fatalf("requests=%d tool=%s stop=%s closed=%t", n, status, stop, win.Session().Closed())
		}
	})
}

func TestDirectSessionPromptInterrupt(t *testing.T) {
	win, err := New(Config{UserAsker: TUIUserAsker(func(context.Context, int, string, bool) (string, error) {
		return "", console.ErrInterrupted
	})})
	if err != nil {
		t.Fatal(err)
	}
	defer win.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	res, err := win.Session().Submit(ctx, mode.Request{
		Actor: "doro", Code: `try { await user.ask("continue?") } catch (e) { globalThis.caught = true }`,
	})
	if res.Status != mode.StatusInterrupted && res.Status != mode.StatusCanceled {
		t.Fatalf("direct interruption = %s, %v", res.Status, err)
	}
	res, err = win.Session().Submit(ctx, mode.Request{Actor: "user", Code: "typeof globalThis.caught"})
	if err != nil || res.Value != "undefined" {
		t.Fatalf("direct interrupt resumed JS: value=%v, err=%v", res.Value, err)
	}
}

func TestNestedInterruptCannotResumeOuterCatch(t *testing.T) {
	client := llm.NewMockClient(func(ctx context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		tc := llm.ToolCall{ID: "ask", Name: agent.DefaultToolName, Arguments: json.RawMessage(`{"code":"await user.ask('continue?')"}`)}
		_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
		_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
		return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
	})
	win, err := New(Config{
		Agent: &DoroConfig{Client: client, Model: "m1"},
		UserAsker: TUIUserAsker(func(context.Context, int, string, bool) (string, error) {
			return "", console.ErrInterrupted
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer win.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, _ = win.Submit(ctx, console.SubmitRequest{Actor: "user", Code: `
		globalThis.marker = "kept";
		try { await doro.ask("question") } catch (e) { globalThis.marker = "caught" }
		globalThis.marker = "continued"
	`}, nil)
	res, err := win.currentSession().Submit(ctx, mode.Request{Actor: "user", Code: "globalThis.marker"})
	if err != nil || res.Value != "kept" || len(client.Requests()) != 1 {
		t.Fatalf("outer JS resumed or the window was lost: value=%v requests=%d err=%v", res.Value, len(client.Requests()), err)
	}
}
