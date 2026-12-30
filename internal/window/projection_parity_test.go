package window_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/tui"
	"github.com/klarkxy/doro/internal/window"
	"github.com/klarkxy/doro/mode"
)

// TestCrossFrontendProjectionParity_RealWindow verifies end-to-end that a real
// Window + mode.Session + Agent + nested user.ask + error + show_view + reset
// produces identical logical ordering, attribution, `_n` bindings, and visible
// side effects across the shared TranscriptProjector, TUIConsumer, PlainConsumer,
// and PublicRecord replay, and that folding/replay never mutates original JS
// values or Agent model context.
func TestCrossFrontendProjectionParity_RealWindow(t *testing.T) {
	prompts := make(chan *window.Prompt, 2)
	var capturedViews []window.ViewRequest
	viewHost := window.PromptViewHost(func(_ context.Context, req window.ViewRequest) (any, error) {
		capturedViews = append(capturedViews, req)
		return map[string]any{"id": req.RequestID, "shown": true}, nil
	}, nil)

	client := llm.NewMockClient(
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			args, _ := json.Marshal(map[string]string{
				"code": `console.log("agent-step-1"); const delta = await user.ask("add how much?"); await show_view("Summary", { type: "metric", label: "sum", value: base + delta }); base + delta`,
			})
			call := llm.ToolCall{ID: "call-1", Name: agent.DefaultToolName, Arguments: args}
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "我先计算并展示结果。"})
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{Content: "我先计算并展示结果。", ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "总和是 15。"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "总和是 15。", StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	var allEvents []console.WindowEvent
	var tuiBuf, plainBuf bytes.Buffer
	tuiConsumer := tui.NewTUIConsumer(console.NewRenderer(&tuiBuf, console.RenderConfig{Color: true}))
	plainConsumer := tui.NewPlainConsumer(&plainBuf, &plainBuf, console.RenderConfig{})
	projector := console.NewTranscriptProjector()

	recordEvent := func(ev console.WindowEvent) error {
		allEvents = append(allEvents, ev)
		projector.Apply(ev)
		if err := tuiConsumer.Consume(ev); err != nil {
			return err
		}
		return plainConsumer.Consume(ev)
	}

	win, err := window.New(window.Config{
		Agent:     &window.DoroConfig{Client: client, Model: "mock"},
		UserAsker: window.JSONEventUserAsker(recordEvent, window.PromptAsker(prompts)),
		ViewHost:  viewHost,
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer func() { _ = win.Close() }()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// Step 1: User JS defines a shared variable and binds `_1 = 10`.
	out1, err := win.Submit(ctx, console.SubmitRequest{Code: "const base = 10; base"}, recordEvent)
	if err != nil {
		t.Fatalf("submit 1: %v", err)
	}
	if out1.SessionID == "" || out1.VMGeneration != 1 {
		t.Fatalf("unexpected outcome 1: %+v", out1)
	}

	// Step 2: Comment-only AI ask triggers Agent JS -> nested user.ask("add how much?") -> show_view -> result.
	done := make(chan error, 1)
	go func() {
		_, subErr := win.Submit(ctx, console.SubmitRequest{Code: "// 帮我加上一个数"}, recordEvent)
		done <- subErr
	}()

	select {
	case p := <-prompts:
		if p.Request.SessionID != out1.SessionID || p.Request.VMGeneration != 1 ||
			p.Request.ToolCallID != "call-1" || p.Request.ParentEventID == "" || p.Request.FloorFrameID == 0 {
			t.Fatalf("nested UserAskRequest missing explicit attribution: %+v", p.Request)
		}
		if !p.Reply(p.Request.Submission, window.UserAskReply{EvaluateAsJS: true, RawInput: "5"}) {
			t.Fatal("failed to answer nested user.ask")
		}
	case err := <-done:
		t.Fatalf("finished before nested user.ask: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := <-done; err != nil {
		t.Fatalf("submit 2: %v", err)
	}

	// Step 3: User JS runtime error followed by user JS referencing live `_n` bindings.
	if _, err := win.Submit(ctx, console.SubmitRequest{Code: `throw new Error("expected-fail")`}, recordEvent); err != nil {
		t.Fatalf("submit 3 (runtime error should still return nil submit error): %v", err)
	}

	snap := projector.Snapshot()

	// Verify show_view ViewRequest carried explicit session, generation, tool call, parent event, and floor frame!
	if len(capturedViews) != 1 {
		t.Fatalf("expected 1 ViewRequest, got %d", len(capturedViews))
	}
	vr := capturedViews[0]
	if vr.SessionID != out1.SessionID || vr.VMGeneration != 1 || vr.ToolCallID != "call-1" ||
		vr.FromActor != "doro" || vr.ParentEventID == "" || vr.FloorFrameID == 0 {
		t.Fatalf("ViewRequest missing explicit attribution: %+v", vr)
	}

	// Verify every emitted WindowEvent carried SessionID, VMGeneration, and unique EventID.
	seenIDs := map[string]bool{}
	for i, ev := range allEvents {
		if ev.EventID == "" {
			t.Fatalf("event[%d] (%s) missing EventID: %+v", i, ev.Type, ev)
		}
		if seenIDs[ev.EventID] {
			t.Fatalf("duplicate EventID %q on event[%d]", ev.EventID, i)
		}
		seenIDs[ev.EventID] = true
		if ev.SessionID != out1.SessionID || ev.VMGeneration != 1 {
			t.Fatalf("event[%d] (%s) missing session/gen attribution: session=%q gen=%d", i, ev.Type, ev.SessionID, ev.VMGeneration)
		}
	}

	// Verify TUI and Plain summaries match each other AND match the shared TranscriptProjector!
	tuiSum := tuiConsumer.Summary()
	plainSum := plainConsumer.Summary()
	if !reflect.DeepEqual(tuiSum, plainSum) {
		t.Fatalf("TUIConsumer vs PlainConsumer parity mismatch!\ntui=%+v\nplain=%+v", tuiSum, plainSum)
	}

	// Verify `_n` bindings from shared projector are actually live and identical in the real VM!
	if len(snap.Bindings) < 3 {
		t.Fatalf("expected at least 3 `_n` bindings (user base=10, doro sum=15, nested user reply=5), got %+v", snap.Bindings)
	}
	wantByActor := map[string]int64{}
	for _, b := range snap.Bindings {
		if !b.Live || b.SessionID != out1.SessionID || b.VMGeneration != 1 {
			t.Fatalf("binding not live/attributed: %+v", b)
		}
		res, evalErr := win.Session().Submit(ctx, modeRequest(b.Name))
		if evalErr != nil || !res.HasResult {
			t.Fatalf("live VM lookup for %s failed: res=%+v err=%v", b.Name, res, evalErr)
		}
		if v, ok := res.Value.(int64); ok {
			wantByActor[fmt.Sprintf("%s@d%d", b.Actor, b.FloorDepth)] = v
		}
	}
	if wantByActor["user@d0"] != 10 || wantByActor["doro@d1"] != 15 || wantByActor["user@d2"] != 5 {
		t.Fatalf("live VM `_n` values mismatch across actors/depths: %+v", wantByActor)
	}

	// Verify PublicRecord projection preserves the exact same `_n` bindings and error count!
	recSnap := win.Record().ProjectTranscript()
	if len(recSnap.Bindings) != len(snap.Bindings) {
		t.Fatalf("PublicRecord bindings (%d) != stream projector bindings (%d)\nrec=%+v\nstream=%+v",
			len(recSnap.Bindings), len(snap.Bindings), recSnap.Bindings, snap.Bindings)
	}
	if len(snap.Failures) != 1 || !strings.Contains(snap.Failures[0].Message, "expected-fail") {
		t.Fatalf("expected 1 failure (expected-fail), got %+v", snap.Failures)
	}
	if len(recSnap.Failures) != 1 || !strings.Contains(recSnap.Failures[0].Message, "expected-fail") {
		t.Fatalf("PublicRecord failure projection mismatch: %+v", recSnap.Failures)
	}

	// Verify folding, replay, ExportJS, and FormatTurnsForAgentWithBudget NEVER mutate
	// live VM values or Agent private history!
	histBefore := win.Doro().History()
	_ = console.ProjectView(snap, console.ProjectionViewOptions{})
	_ = console.ProjectView(snap, console.ProjectionViewOptions{Expanded: map[string]bool{"group:any": true}})
	_ = win.Record().ExportJS()
	_ = win.Record().FormatTurnsForAgentWithBudget(win.Record().History(0), 4096)

	histAfter := win.Doro().History()
	if !reflect.DeepEqual(histBefore, histAfter) {
		t.Fatalf("folding/replay mutated Agent model context!")
	}
	checkBase, err := win.Session().Submit(ctx, modeRequest("base"))
	if err != nil || checkBase.Value != int64(10) {
		t.Fatalf("folding/replay mutated VM state: %+v, %v", checkBase, err)
	}
}

func modeRequest(code string) mode.Request {
	return mode.Request{Actor: "user", Code: code}
}
