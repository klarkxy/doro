package window_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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

// Replay the same nested evaluation and error through independent consumers.
// Ignore wall clocks and VM identity, never actor, depth or result order.
func TestInteractiveTranscriptParity(t *testing.T) {
	run := func(terminal bool) []string {
		t.Helper()
		var trace []string
		var output bytes.Buffer
		consumer := tui.NewTUIConsumer(console.NewRenderer(&output, console.RenderConfig{}))
		emit := func(ev console.WindowEvent) error {
			if ev.Submission.Window == 0 || ev.Submission.Number == 0 {
				t.Errorf("unscoped %s", ev.Type)
			}
			entry := fmt.Sprintf("%s %s %d %s", ev.Type, ev.Actor, ev.FloorDepth, ev.Code)
			if ev.AskPrompt != nil {
				entry += " " + ev.AskPrompt.Question
			}
			if r := ev.ToolResult; r != nil {
				entry += fmt.Sprintf(" %s %v %v", r.Status, r.Logs, r.Result)
				if r.Error != nil {
					entry += " " + r.Error.Message
				}
			}
			trace = append(trace, entry)
			if terminal {
				return consumer.Consume(ev)
			}
			return nil
		}
		responder := window.TUIUserAsker(func(context.Context, int, string, bool) (string, error) { return "40+2", nil })
		if !terminal {
			prompts := make(chan *window.Prompt)
			responder = window.PromptAsker(prompts)
			go func() {
				select {
				case p := <-prompts:
					p.Reply(p.Request.Submission, window.UserAskReply{EvaluateAsJS: true, RawInput: "40+2"})
				case <-t.Context().Done():
				}
			}()
		}
		ask := window.JSONEventUserAsker(emit, responder)
		w, err := window.New(window.Config{UserAsker: ask})
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		for _, code := range []string{"const v=await user.ask('number?'); console.log('answer'); v", "throw new Error('boom')"} {
			out, err := w.Submit(t.Context(), console.SubmitRequest{Actor: "doro", Code: code}, emit)
			if err != nil {
				t.Fatal(err)
			}
			trace = append(trace, fmt.Sprint("end ", out.TurnIndex))
		}
		if terminal {
			for _, part := range []string{"number?", "42", "answer", "boom"} {
				if !strings.Contains(output.String(), part) {
					t.Errorf("missing %q in %q", part, output.String())
				}
			}
		}
		return trace
	}
	if term, plain := run(true), run(false); !slices.Equal(term, plain) {
		t.Fatalf("terminal %v, structured %v", term, plain)
	}
}
