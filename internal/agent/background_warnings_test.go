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

func TestAgentDeliversBackgroundWarningsOnce(t *testing.T) {
	s, err := mode.New(mode.Options{Redact: func(s string) string {
		return strings.ReplaceAll(s, "private", "redacted")
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	page := mode.NewSyncFunc("page", func(_ context.Context, args []any) (any, error) {
		return mode.HostResult{Value: 42, SourceWarning: &mode.SourceWarning{
			Source: "page", Reason: "limit", Truncated: true, NextOffset: int(args[0].(int64)), Hint: "private",
		}}, nil
	})
	first, err := s.Submit(t.Context(), mode.Request{
		MinTurnSeq: 40, Inputs: map[string]any{"page": page},
		Code: `let release;
			const saved = new Promise(r => { release = r }).then(() => {
				for (let i = 1; i <= 10; i++) inputs.page(i);
				return 42;
			});`,
	})
	if err != nil || first.TurnSeq != 40 {
		t.Fatalf("setup: %+v, err=%v", first, err)
	}
	check := func(data []byte, collect bool) {
		t.Helper()
		var receipt mode.Result
		if err := json.Unmarshal(data, &receipt); err != nil {
			t.Fatal(err)
		}
		if !collect {
			if strings.Contains(string(data), "background_source_warnings") {
				t.Fatalf("duplicate warnings: %s", data)
			}
			return
		}
		if len(receipt.BackgroundSourceWarnings) != 8 || receipt.BackgroundSourceWarningsDropped != 2 ||
			receipt.Truncated || len(receipt.SourceWarnings) != 0 || strings.Contains(string(data), "private") {
			t.Fatalf("missing or misclassified warnings: %s", data)
		}
		for i, w := range receipt.BackgroundSourceWarnings {
			if w.TurnSeq != first.TurnSeq || w.Source != "page" || !w.Truncated || w.Hint != "redacted" || w.NextOffset != i+1 {
				t.Fatalf("warning %d: %+v", i, w)
			}
		}
	}
	step := 0
	client := mockStreamFunc(func(_ context.Context, req llm.Request, _ func(llm.Event) error) (llm.Response, error) {
		step++
		if step > 1 {
			msg := req.Messages[len(req.Messages)-1].ToolResult()
			if msg == nil || msg.IsError != (step == 2) {
				t.Fatalf("step %d: %+v", step, msg)
			}
			check([]byte(msg.Content), step == 2)
		}
		switch step {
		case 1:
			return llm.Response{ToolCalls: []llm.ToolCall{{
				ID: "collect", Name: DefaultToolName,
				Arguments: json.RawMessage(`{"code":"release(); await saved; throw Error('unrelated')"}`),
			}}}, nil
		case 2:
			return llm.Response{ToolCalls: []llm.ToolCall{{
				ID: "again", Name: DefaultToolName, Arguments: json.RawMessage(`{"code":"await saved"}`),
			}}}, nil
		default:
			return llm.Response{Content: "done", StopReason: llm.StopReasonEndTurn}, nil
		}
	})
	loop, err := NewLoop(Config{Client: client, Runner: NewSessionRunner(s), ToolTimeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	events := 0
	res, err := loop.RunTurn(t.Context(), TurnInput{UserMessage: "collect"}, func(ev Event) error {
		if ev.ToolResult != nil {
			events++
			raw, err := json.Marshal(ev.ToolResult)
			if err != nil {
				return err
			}
			check(raw, ev.ToolResult.CallID == "collect")
		}
		return nil
	})
	if err != nil || res.StopReason != StopCompleted || events != 2 || step != 3 {
		t.Fatalf("events=%d steps=%d stop=%s err=%v", events, step, res.StopReason, err)
	}
}

func TestLoopGuardBackgroundWarnings(t *testing.T) {
	guard := newLoopGuard()
	observe := func(seq int64, offset, dropped int, want bool) {
		t.Helper()
		ev := ToolCallResultEvent{Status: StatusCompleted, HasResult: true, Result: 42}
		ev.BackgroundSourceWarnings = []mode.BackgroundSourceWarning{{
			TurnSeq: seq, SourceWarning: mode.SourceWarning{Source: "page", NextOffset: offset},
		}}
		ev.BackgroundSourceWarningsDropped = dropped
		got, warned := guard.Observe(DefaultToolName, "id", true, "poll()", nil, ev, nil)
		if warned != want || (warned && got.Reason != LoopGuardRepeatedCall) || ev.BackgroundSourceWarnings[0].TurnSeq != seq {
			t.Fatalf("turn %d offset %d dropped %d: %+v, want warning=%v", seq, offset, dropped, got, want)
		}
	}
	observe(1, 10, 0, false)
	observe(2, 10, 0, false)
	observe(3, 11, 0, false) // An advancing offset breaks the streak.
	observe(4, 11, 0, false)
	observe(5, 11, 0, true)
	observe(6, 12, 0, false)
	observe(7, 12, 0, false)
	for range 3 {
		observe(7, 12, 1, false) // Omitted warnings may still differ.
	}
	observe(8, 12, 0, false)
	observe(9, 12, 0, false)
	observe(10, 12, 0, true)
}
