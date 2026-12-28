package window_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/tui"
	"github.com/klarkxy/doro/internal/window"
)

func TestFrontendContract(t *testing.T) {
	prompts := make(chan *window.Prompt)
	client := llm.NewMockClient(
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			args, _ := json.Marshal(map[string]string{"code": "const x = await user.ask('n'); const y=await user.ask('n'); console.log('value'); x+y"})
			call := llm.ToolCall{ID: "ask", Name: agent.DefaultToolName, Arguments: args}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "finished"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "finished", StopReason: llm.StopReasonEndTurn}, nil
		},
	)
	win, err := window.New(window.Config{Agent: &window.DoroConfig{Client: client, Model: "mock"}, UserAsker: window.PromptAsker(prompts)})
	if err != nil {
		t.Fatal(err)
	}
	defer win.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	var buf bytes.Buffer
	terminal := tui.NewTUIConsumer(console.NewRenderer(&buf, console.RenderConfig{Color: true}))
	var events []console.WindowEvent
	var result console.SubmitOutcome
	var submitErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		result, submitErr = win.Submit(ctx, console.SubmitRequest{Code: "// add"},
			func(ev console.WindowEvent) error {
				events = append(events, ev)
				return terminal.Consume(ev)
			})
	}()
	var first *window.Prompt
	for i, n := range []int{40, 2} {
		select {
		case p := <-prompts:
			id := p.Request.Submission
			if id.Window == 0 || id.Number == 0 || p.Request.FloorDepth != 2 || p.Request.Question != "n" {
				t.Fatalf("bad prompt: %+v", p.Request)
			}
			if i == 0 {
				first = p
			} else if first == p || id != first.Request.Submission {
				t.Fatal("nested prompt identity")
			}
			value := window.UserAskReply{HasDirectValue: true, DirectValue: n}
			if p.Reply(console.SubmissionID{Window: id.Window + 1, Number: id.Number}, value) ||
				p.Reply(console.SubmissionID{Window: id.Window, Number: id.Number + 1}, value) ||
				!p.Reply(id, value) || first.Reply(id, value) {
				t.Fatal("wrong answer routing")
			}
		case <-done:
			t.Fatalf("ended before question %d: %v / %+v", i, submitErr, events)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if submitErr != nil || result.VMGeneration != 1 || result.Submission != first.Request.Submission {
		t.Fatalf("submit %+v, %v", result, submitErr)
	}
	if len(events) < 2 || events[0].Type != console.EventInput || events[0].Actor != "user" {
		t.Fatalf("events %+v", events)
	}
	for _, ev := range events {
		if ev.Submission != result.Submission {
			t.Fatalf("event not scoped to submission %+v", ev)
		}
		data, err := json.Marshal(ev)
		if err != nil || bytes.Contains(data, []byte("Submission")) || bytes.Contains(data, []byte("u001b")) {
			t.Fatalf("CLI wire change: %s, %v", data, err)
		}
	}
	var last console.WindowEvent
	for _, ev := range events {
		if ev.ToolResult != nil && ev.Actor == "doro" {
			last = ev
		}
	}
	if last.Type != console.EventToolCallResult || last.ToolResult == nil || len(last.ToolResult.Logs) != 1 ||
		last.ToolResult.Logs[0].Message != "value" || last.ToolResult.Result == nil {
		t.Fatalf("structured result %+v", last.ToolResult)
	}
	plain := console.StripANSI(buf.String())
	if !strings.Contains(plain, "42") || !strings.Contains(plain, "value") {
		t.Fatalf("terminal: %q", plain)
	}
	reset, err := win.Submit(ctx, console.SubmitRequest{Code: "session.reset()"}, nil)
	if err != nil || reset.VMGeneration <= result.VMGeneration || reset.Submission == result.Submission {
		t.Fatalf("reset %+v,%v", reset, err)
	}
}

func TestPromptCancellation(t *testing.T) {
	ch := make(chan *window.Prompt, 1)
	ask := window.PromptAsker(ch)
	timeout, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	ctx, cancel := context.WithCancel(timeout)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := ask(ctx, window.UserAskRequest{}); done <- err }()
	var old *window.Prompt
	select {
	case old = <-ch:
	case <-timeout.Done():
		t.Fatal(timeout.Err())
	}
	cancel()
	if old.Reply(old.Request.Submission, window.UserAskReply{}) {
		t.Fatal("accepted expired prompt")
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-timeout.Done():
		t.Fatal(timeout.Err())
	}
	// A detached view must not leave the floor blocked trying to post a new question.
	_, err := window.PromptAsker(make(chan *window.Prompt))(ctx, window.UserAskRequest{})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
