package console

import (
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/agent"
)

func TestFix462_DeepViewFallbackWideContainerBoundedOmission(t *testing.T) {
	children := make([]any, 5000)
	for i := range children {
		children[i] = map[string]any{"type": "text", "text": "x"}
	}
	payload := map[string]any{
		"type":     "stack",
		"children": children,
	}
	res := RenderDeepViewFallback("宽容器测试", payload, DefaultTheme(false))
	lines := strings.Split(res.Text, "\n")
	if len(lines) > 80 {
		t.Fatalf("wide container output exceeded node budget: got %d lines", len(lines))
	}
	omitNotices := strings.Count(res.Text, "已省略其余")
	if omitNotices != 1 {
		t.Fatalf("expected exactly 1 aggregated omission notice, got %d:\n%s", omitNotices, res.Text)
	}
}

func TestFix462_ProjectorVMRebuildAdvancesActiveSessionAndGeneration(t *testing.T) {
	p := NewTranscriptProjector()
	sub1 := SubmissionID{Window: 1, Number: 1}
	sub2 := SubmissionID{Window: 1, Number: 2}

	// Gen 1 on sess-1.
	p.Apply(WindowEvent{
		Submission: sub1, Type: EventToolCallStart, SessionID: "sess-1", VMGeneration: 1,
		EventID: "g1-s1", CallID: "c1", Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, Code: "1 + 1",
		ToolCall: &agent.ToolCallStartEvent{CallID: "c1", Code: "1 + 1"},
	})
	p.Apply(WindowEvent{
		Submission: sub1, Type: EventToolCallResult, SessionID: "sess-1", VMGeneration: 1,
		EventID: "g1-r1", ParentEventID: "g1-s1", CallID: "c1", TurnSeq: 1, ShowIndex: 1, TurnIndex: 1,
		Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1,
		ToolResult: &agent.ToolCallResultEvent{CallID: "c1", Status: "completed", HasResult: true, Result: int64(2)},
	})

	// VM rebuild / session.reset(): brand new SessionID "sess-2" with VMGeneration 2!
	for i, code := range []string{"10 + 1", "20 + 2"} {
		cid := "g2-c" + string(rune('1'+i))
		startID := "g2-s" + string(rune('1'+i))
		resID := "g2-r" + string(rune('1'+i))
		rStart := p.Apply(WindowEvent{
			Submission: sub2, Type: EventToolCallStart, SessionID: "sess-2", VMGeneration: 2,
			EventID: startID, CallID: cid, Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, Code: code,
			ToolCall: &agent.ToolCallStartEvent{CallID: cid, Code: code},
		})
		if rStart.Late {
			t.Fatalf("post-reset gen-2 start must NOT be marked Late: %+v", rStart)
		}
		rRes := p.Apply(WindowEvent{
			Submission: sub2, Type: EventToolCallResult, SessionID: "sess-2", VMGeneration: 2,
			EventID: resID, ParentEventID: startID, CallID: cid, TurnSeq: int64(i + 1), ShowIndex: i + 1, TurnIndex: i + 1,
			Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1,
			ToolResult: &agent.ToolCallResultEvent{CallID: cid, Status: "completed", HasResult: true, Result: int64(11 + i*11)},
		})
		if rRes.Late {
			t.Fatalf("post-reset gen-2 result must NOT be marked Late: %+v", rRes)
		}
	}

	// Late packet from retired sess-1 (gen 1) MUST still be marked Late & Detached.
	lateOld := p.Apply(WindowEvent{
		Submission: sub1, Type: EventTextDelta, SessionID: "sess-1", VMGeneration: 1,
		EventID: "g1-late", Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, Text: "old-vm-late",
	})
	if !lateOld.Late {
		t.Fatalf("expected retired sess-1 gen-1 packet to be Late=true: %+v", lateOld)
	}

	// Foreign mismatched session at same generation (gen 2) MUST still be marked Late.
	foreign := p.Apply(WindowEvent{
		Submission: sub2, Type: EventTextDelta, SessionID: "sess-foreign", VMGeneration: 2,
		EventID: "foreign-g2", Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, Text: "foreign",
	})
	if !foreign.Late {
		t.Fatalf("expected foreign session at same generation to be Late=true: %+v", foreign)
	}

	snap := p.Snapshot()
	if snap.ActiveSessionID != "sess-2" || snap.ActiveVMGeneration != 2 {
		t.Fatalf("expected active VM sess-2 gen 2, got %q gen %d", snap.ActiveSessionID, snap.ActiveVMGeneration)
	}

	// Verify gen-2 `_1` and `_2` bindings are Live=true and gen-1 binding is Live=false.
	liveGen2 := 0
	for _, b := range snap.Bindings {
		if b.SessionID == "sess-1" && b.Live {
			t.Fatalf("retired sess-1 binding should not be Live: %+v", b)
		}
		if b.SessionID == "sess-2" && b.Live {
			liveGen2++
		}
	}
	if liveGen2 != 2 {
		t.Fatalf("expected 2 live bindings on sess-2 gen-2, got %d (all=%+v)", liveGen2, snap.Bindings)
	}

	// Verify the 2 contiguous gen-2 Agent steps properly form a trace group in ProjectView.
	doc := ProjectView(snap, ProjectionViewOptions{})
	if len(doc.Groups) != 1 {
		t.Fatalf("expected 1 collapsed Agent trace group for post-reset gen-2 steps, got %d: %+v", len(doc.Groups), doc.Groups)
	}
}

func TestFix462_CanceledInnerAgentTurnDoesNotDiscardOuterHumanResult(t *testing.T) {
	p := NewTranscriptProjector()
	sub1 := SubmissionID{Window: 1, Number: 1}

	// Outer human JS turn starts at FloorDepth 0, FloorFrameID 1.
	p.Apply(WindowEvent{
		Submission: sub1, Type: EventInput, SessionID: "sess-1", VMGeneration: 1,
		EventID: "ev-human-in", TurnSeq: 1, ShowIndex: 1,
		Actor: "user", ActorKind: ActorHuman, IsHuman: true, FloorDepth: 0, FloorFrameID: 1,
		Code: `let r = "ok"; try { await doro.ask("x"); } catch {} r`,
	})
	// Inner Agent turn at FloorDepth 1, FloorFrameID 2 ends with StopCanceled.
	p.Apply(WindowEvent{
		Submission: sub1, Type: EventTurnEnd, SessionID: "sess-1", VMGeneration: 1,
		EventID: "ev-doro-cancel", Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, FloorFrameID: 2,
		TurnEnd: &agent.TurnEndEvent{StopReason: agent.StopCanceled},
	})

	// Late text delta belonging to the canceled inner doro turn MUST be rejected.
	lateInner := p.Apply(WindowEvent{
		Submission: sub1, Type: EventTextDelta, SessionID: "sess-1", VMGeneration: 1,
		EventID: "ev-doro-ghost", Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, FloorFrameID: 2,
		Text: "ghost",
	})
	if !lateInner.Ignored || lateInner.Reason != IgnorePostCancel {
		t.Fatalf("expected late inner doro delta rejected with IgnorePostCancel, got %+v", lateInner)
	}

	// Outer human JS turn survives and emits its normal ToolCallResult!
	outerRes := p.Apply(WindowEvent{
		Submission: sub1, Type: EventToolCallResult, SessionID: "sess-1", VMGeneration: 1,
		EventID: "ev-human-res", ParentEventID: "ev-human-in", TurnSeq: 1, ShowIndex: 1, TurnIndex: 1,
		Actor: "user", ActorKind: ActorHuman, IsHuman: true, FloorDepth: 0, FloorFrameID: 1,
		ToolResult: &agent.ToolCallResultEvent{Status: "completed", HasResult: true, Result: "ok"},
	})
	if outerRes.Ignored || outerRes.Late {
		t.Fatalf("outer surviving human result was wrongly rejected/marked late: %+v", outerRes)
	}

	snap := p.Snapshot()
	var humanExec *ProjectedEntry
	for i := range snap.Entries {
		if snap.Entries[i].Kind == EntryExecution && snap.Entries[i].Attribution.Actor == "user" {
			humanExec = &snap.Entries[i]
			break
		}
	}
	if humanExec == nil || humanExec.Execution == nil {
		t.Fatal("missing outer human execution entry")
	}
	if humanExec.Canceled || humanExec.Execution.Status != ExecStatusDone || humanExec.Execution.Result != "ok" || humanExec.Execution.VMResultIndex != 1 {
		t.Fatalf("outer human execution was corrupted by inner cancel: entry=%+v exec=%+v", humanExec, humanExec.Execution)
	}
}

func TestFix462_ProjectorSplitsAgentTraceAcrossDeepViewResult(t *testing.T) {
	p := NewTranscriptProjector()
	sub := SubmissionID{Window: 1, Number: 1}
	deepViewResult := map[string]any{
		"deepui": map[string]any{
			"title": "趋势图",
			"view": map[string]any{
				"type":       "chart",
				"kind":       "line",
				"categories": []any{"周一", "周二"},
				"series":     []any{map[string]any{"name": "访问", "values": []any{10.0, 20.0}}},
			},
		},
	}

	steps := []struct {
		id  string
		res any
	}{
		{"c1", int64(3)},
		{"c2", deepViewResult},
		{"c3", int64(7)},
	}
	for i, st := range steps {
		p.Apply(WindowEvent{
			Submission: sub, Type: EventToolCallStart, SessionID: "s1", VMGeneration: 1,
			EventID: "s-" + st.id, CallID: st.id, Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, Code: "step()",
			ToolCall: &agent.ToolCallStartEvent{CallID: st.id, Code: "step()"},
		})
		p.Apply(WindowEvent{
			Submission: sub, Type: EventToolCallResult, SessionID: "s1", VMGeneration: 1,
			EventID: "r-" + st.id, ParentEventID: "s-" + st.id, CallID: st.id,
			TurnSeq: int64(i + 1), ShowIndex: i + 1, TurnIndex: i + 1,
			Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1,
			ToolResult: &agent.ToolCallResultEvent{CallID: st.id, Status: "completed", HasResult: true, Result: st.res},
		})
	}

	snap := p.Snapshot()
	if snap.Entries[1].Execution == nil || snap.Entries[1].Execution.RichView == nil {
		t.Fatalf("expected Deep View envelope in step 2 to populate RichView, got %+v", snap.Entries[1].Execution)
	}
	doc := ProjectView(snap, ProjectionViewOptions{})
	if len(doc.Groups) != 0 {
		t.Fatalf("Deep View result in step 2 must split Agent trace grouping (expected 0 groups, got %d): %+v", len(doc.Groups), doc.Groups)
	}
	if len(doc.Items) != 3 {
		t.Fatalf("expected 3 standalone ViewItemEntry items, got %d", len(doc.Items))
	}
}
