package window

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/tui"
	"github.com/klarkxy/doro/mode"
)

// Leave the expired user.ask callback detached while the same VM admits a
// new root turn. Exercise both sides of the old cancellation call.
func TestDetachedInterruptStaysWithOriginalSubmit(t *testing.T) {
	for _, raw := range []bool{true, false} {
		name := "late reply during Window.Submit"
		if raw {
			name = "cancel releases slot before Session.Submit"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var win *Window
				interrupt := make(chan struct{})
				resume := make(chan struct{})
				client := llm.NewMockClient(
					func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
						if raw {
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
						if raw {
							close(interrupt)
							<-ctx.Done()
							return llm.Response{}, ctx.Err()
						}
						return llm.Response{Content: "done", StopReason: llm.StopReasonEndTurn}, nil
					},
				)
				var err error
				win, err = New(Config{
					Agent: &DoroConfig{Client: client, Model: "mock", ToolTimeout: time.Second},
					UserAsker: TUIUserAsker(func(context.Context, int, string, bool) (string, error) {
						if raw {
							<-interrupt
						} else {
							<-resume
						}
						return "", tui.ErrInterrupted
					}),
				})
				if err != nil {
					t.Fatal(err)
				}
				defer win.Close()
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				_, _ = win.Submit(ctx, tui.SubmitRequest{Code: "// first"}, nil)
				reqs := client.Requests()
				if len(reqs) != 2 || !strings.Contains(lastToolResultText(reqs[1]), `"status":"timeout"`) {
					close(resume)
					t.Fatalf("expected a timed-out tool before the next turn: %+v", reqs)
				}
				// Fake time advances only once the new evaluation is waiting.
				time.AfterFunc(time.Millisecond, func() { close(resume) })
				const code = "await sleep(25); 42"
				var got any
				if raw {
					var result mode.Result
					result, err = win.Session().Submit(ctx, mode.Request{Actor: "user", Code: code})
					got = result.Value
				} else {
					_, err = win.Submit(ctx, tui.SubmitRequest{Code: code}, func(ev tui.WindowEvent) error {
						if ev.ToolResult != nil {
							got = ev.ToolResult.Result
						}
						return nil
					})
				}
				if err != nil || got != int64(42) || ctx.Err() != nil || win.Session().Closed() {
					t.Fatalf("next turn = %v, err=%v, context=%v, closed=%t", got, err, ctx.Err(), win.Session().Closed())
				}
			})
		})
	}
}

func TestDirectSessionPromptInterrupt(t *testing.T) {
	win, err := New(Config{UserAsker: TUIUserAsker(func(context.Context, int, string, bool) (string, error) {
		return "", tui.ErrInterrupted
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
			return "", tui.ErrInterrupted
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer win.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, _ = win.Submit(ctx, tui.SubmitRequest{Actor: "user", Code: `
		globalThis.marker = "kept";
		try { await doro.ask("question") } catch (e) { globalThis.marker = "caught" }
		globalThis.marker = "continued"
	`}, nil)
	res, err := win.currentSession().Submit(ctx, mode.Request{Actor: "user", Code: "globalThis.marker"})
	if err != nil || res.Value != "kept" || len(client.Requests()) != 1 {
		t.Fatalf("outer JS resumed or the window was lost: value=%v requests=%d err=%v", res.Value, len(client.Requests()), err)
	}
}
