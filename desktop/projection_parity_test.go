package main

import (
	"bytes"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/tui"
	"github.com/klarkxy/doro/mode"
)

// TestCrossFrontendParity_DesktopGUIAndTUI feeds the exact same canonical
// WindowEvent sequence into:
//  1. Shared console.TranscriptProjector + console.ProjectView
//  2. Desktop GUI (sheet.consume + projectDocumentItems)
//  3. TUI (tui.TUIConsumer + tui.PlainConsumer)
//
// and proves identical logical ordering, attribution, `_n` bindings, failure
// indexing, and visible side effects across both frontends without mutating
// original rows, values, or user drafts during folding/replay.
func TestCrossFrontendParity_DesktopGUIAndTUI(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()
	p.draft.Set("keep-my-draft")
	tt.Frame()

	now := time.Date(2026, 12, 30, 12, 30, 0, 0, time.UTC)
	sub := console.SubmissionID{Window: 1, Number: 1}
	editReceipt := &receipts.TurnSummary{
		Total:        2,
		Completed:    1,
		Denied:       1,
		MutatedPaths: []string{"calc.js"},
		Items: []receipts.Receipt{
			{
				ID:       "rcpt-edit",
				Kind:     receipts.KindFSWrite,
				Status:   receipts.StatusCompleted,
				Mutating: true,
				Target:   "calc.js",
				Diff:     &receipts.DiffStat{ChangeType: "modified", Additions: 3, Deletions: 1},
			},
			{
				ID:     "rcpt-deny",
				Kind:   receipts.KindExecRun,
				Status: receipts.StatusDenied,
				Target: "rm",
			},
		},
	}
	diffs := []filediff.FileDiff{{ID: "diff-1", Path: "calc.js", ChangeType: "modified", Additions: 3, Deletions: 1}}

	// Canonical cross-frontend event fixture:
	// - Agent 3-step run (step 1 succeeds with _1 + receipt + diff; step 2 fails; step 3 logs + succeeds with _3)
	// - Detached background timer log (must never fold into step 3)
	// - Agent final prose
	events := []console.WindowEvent{
		{
			Submission: sub, Type: console.EventToolCallStart, SessionID: "sess-parity", VMGeneration: 1,
			EventID: "ev-s1", CallID: "c1", Actor: "doro", ActorKind: console.ActorAgent, FloorDepth: 1,
			Code: "const a = 1 + 2; a", Timestamp: now,
			ToolCall: &agent.ToolCallStartEvent{CallID: "c1", ToolName: "run_code", Code: "const a = 1 + 2; a"},
		},
		{
			Submission: sub, Type: console.EventToolCallResult, SessionID: "sess-parity", VMGeneration: 1,
			EventID: "ev-s1-r", ParentEventID: "ev-s1", CallID: "c1", TurnSeq: 1, ShowIndex: 1, TurnIndex: 1,
			Actor: "doro", ActorKind: console.ActorAgent, FloorDepth: 1, Duration: 15 * time.Millisecond,
			SourceCode: "const a = 1 + 2; a",
			ToolResult: &agent.ToolCallResultEvent{
				CallID: "c1", Status: "completed", HasResult: true, Result: int64(3), Receipts: editReceipt,
			},
			Receipts:  editReceipt,
			FileDiffs: diffs,
		},
		{
			Submission: sub, Type: console.EventToolCallStart, SessionID: "sess-parity", VMGeneration: 1,
			EventID: "ev-s2", CallID: "c2", Actor: "doro", ActorKind: console.ActorAgent, FloorDepth: 1,
			Code: "throw new Error('parity-boom')", Timestamp: now.Add(20 * time.Millisecond),
			ToolCall: &agent.ToolCallStartEvent{CallID: "c2", ToolName: "run_code", Code: "throw new Error('parity-boom')"},
		},
		{
			Submission: sub, Type: console.EventToolCallResult, SessionID: "sess-parity", VMGeneration: 1,
			EventID: "ev-s2-r", ParentEventID: "ev-s2", CallID: "c2", TurnSeq: 2, ShowIndex: 2,
			Actor: "doro", ActorKind: console.ActorAgent, FloorDepth: 1, Duration: 8 * time.Millisecond,
			SourceCode: "throw new Error('parity-boom')",
			ToolResult: &agent.ToolCallResultEvent{
				CallID: "c2", Status: "runtime_error", IsError: true,
				Error: &agent.ToolError{Status: "runtime_error", Message: "parity-boom"},
			},
		},
		{
			Submission: sub, Type: console.EventToolCallStart, SessionID: "sess-parity", VMGeneration: 1,
			EventID: "ev-s3", CallID: "c3", Actor: "doro", ActorKind: console.ActorAgent, FloorDepth: 1,
			Code: "console.log('step3-ok'); a + 4", Timestamp: now.Add(35 * time.Millisecond),
			ToolCall: &agent.ToolCallStartEvent{CallID: "c3", ToolName: "run_code", Code: "console.log('step3-ok'); a + 4"},
		},
		{
			Submission: sub, Type: console.EventToolCallResult, SessionID: "sess-parity", VMGeneration: 1,
			EventID: "ev-s3-r", ParentEventID: "ev-s3", CallID: "c3", TurnSeq: 3, ShowIndex: 3, TurnIndex: 3,
			Actor: "doro", ActorKind: console.ActorAgent, FloorDepth: 1, Duration: 12 * time.Millisecond,
			SourceCode: "console.log('step3-ok'); a + 4",
			ToolResult: &agent.ToolCallResultEvent{
				CallID: "c3", Status: "completed", HasResult: true, Result: int64(7),
				Logs: []mode.LogEntry{{Level: "log", Message: "step3-ok"}},
			},
		},
		{
			Submission: sub, Type: console.EventBackgroundLogs, SessionID: "sess-parity", VMGeneration: 1,
			EventID: "ev-bg", Actor: "doro", ActorKind: console.ActorAgent, FloorDepth: 1, Detached: true,
			BackgroundLogs: &agent.BackgroundLogsEvent{Entries: []mode.LogEntry{{Level: "log", Message: "bg-timer"}}},
		},
		{
			Submission: sub, Type: console.EventTextDelta, SessionID: "sess-parity", VMGeneration: 1,
			EventID: "ev-txt", Actor: "doro", ActorKind: console.ActorAgent, FloorDepth: 1, Text: "已完成三步计算。",
		},
		{
			Submission: sub, Type: console.EventTurnEnd, SessionID: "sess-parity", VMGeneration: 1,
			EventID: "ev-end", Actor: "doro", ActorKind: console.ActorAgent, FloorDepth: 1,
			TurnEnd: &agent.TurnEndEvent{StopReason: agent.StopCompleted, FinalText: "已完成三步计算。", Steps: 2, ToolCalls: 3},
		},
	}

	// Feed the EXACT same events into shared projector, TUI, Plain, and Desktop GUI!
	proj := console.NewTranscriptProjector()
	var tuiBuf, plainBuf bytes.Buffer
	tuiConsumer := tui.NewTUIConsumer(console.NewRenderer(&tuiBuf, console.RenderConfig{Color: true}))
	plainConsumer := tui.NewPlainConsumer(&plainBuf, &plainBuf, console.RenderConfig{})

	// Remove initial prompt row before feeding events cleanly into sheet.consume.
	p.rows.Set(nil)
	p.number = 0
	for _, ev := range events {
		proj.Apply(ev)
		if err := tuiConsumer.Consume(ev); err != nil {
			t.Fatalf("tui consume: %v", err)
		}
		if err := plainConsumer.Consume(ev); err != nil {
			t.Fatalf("plain consume: %v", err)
		}
		p.consume(ev)
	}
	p.append("prompt", "", "")
	tt.Frame()

	// 1. Compare shared projector vs Desktop GUI projectDocumentItems.
	snap := proj.Snapshot()
	sharedDoc := console.ProjectView(snap, console.ProjectionViewOptions{})
	guiItems, guiGroups, guiFailures := projectDocumentItems(p.rows.Peek(), nil)

	if len(sharedDoc.Groups) != 1 || len(guiGroups) != 1 {
		t.Fatalf("trace group count mismatch: shared=%d gui=%d", len(sharedDoc.Groups), len(guiGroups))
	}
	var sharedGroup console.ProjectedTraceGroup
	for _, g := range sharedDoc.Groups {
		sharedGroup = g
	}
	var guiGroup *traceGroup
	for _, g := range guiGroups {
		guiGroup = g
	}

	// Logical step order, call IDs, actors, `_n` bindings, failures, and receipt side effects MUST match!
	if len(sharedGroup.StepIDs) != 3 || len(guiGroup.steps) != 3 {
		t.Fatalf("step count mismatch: shared=%d gui=%d", len(sharedGroup.StepIDs), len(guiGroup.steps))
	}
	wantCalls := []string{"c1", "c2", "c3"}
	for i, wantCall := range wantCalls {
		if guiGroup.steps[i].callID != wantCall || guiGroup.steps[i].actor != "doro" {
			t.Fatalf("gui step[%d] = (%s, %s), want (%s, doro)", i, guiGroup.steps[i].callID, guiGroup.steps[i].actor, wantCall)
		}
	}
	if !reflect.DeepEqual(sharedGroup.ResultLabels, guiGroup.resultLabels) || !reflect.DeepEqual(sharedGroup.ResultLabels, []string{"_1", "_3"}) {
		t.Fatalf("_n binding labels mismatch: shared=%v gui=%v", sharedGroup.ResultLabels, guiGroup.resultLabels)
	}
	if len(sharedDoc.Failures) != 1 || len(guiFailures) != 1 {
		t.Fatalf("failure count mismatch: shared=%d gui=%d", len(sharedDoc.Failures), len(guiFailures))
	}
	if sharedGroup.SideEffects.Edits != guiGroup.receiptCounts.edits ||
		sharedGroup.SideEffects.Commands != guiGroup.receiptCounts.cmds ||
		sharedGroup.SideEffects.Denied != guiGroup.receiptCounts.denied ||
		sharedGroup.SideEffects.HasUnknownWrite != guiGroup.receiptCounts.hasUnknownWrite {
		t.Fatalf("side-effect counts mismatch: shared=%+v gui=%+v", sharedGroup.SideEffects, guiGroup.receiptCounts)
	}

	// Detached background log MUST stay outside the trace group in BOTH GUI and shared projection!
	foundGUIBg := false
	for _, it := range guiItems {
		if it.kind == docItemRow && it.raw != nil && it.raw.kind == "log" && it.raw.caption == "后台" {
			foundGUIBg = true
		}
	}
	foundSharedBg := false
	for _, it := range sharedDoc.Items {
		if it.Kind == console.ViewItemEntry && it.Entry != nil && it.Entry.Kind == console.EntryLog && it.Entry.Background {
			foundSharedBg = true
		}
	}
	if !foundGUIBg || !foundSharedBg {
		t.Fatalf("detached background log parity broken: gui=%v shared=%v", foundGUIBg, foundSharedBg)
	}

	// 2. Compare TUI & Plain summaries against shared projector!
	tuiSum := tuiConsumer.Summary()
	plainSum := plainConsumer.Summary()
	if !reflect.DeepEqual(tuiSum, plainSum) {
		t.Fatalf("TUI vs Plain summary mismatch")
	}
	if len(tuiSum.ToolCalls) != 3 || len(tuiSum.ToolResults) != 3 || len(tuiSum.BackgroundLogs) != 1 ||
		tuiSum.BackgroundLogs[0].Message != "bg-timer" || tuiSum.FinalText != "已完成三步计算。" {
		t.Fatalf("TUI summary mismatch: %+v", tuiSum)
	}
	tuiSideEffects := console.SideEffectSummary{}
	for i := range tuiSum.Receipts {
		tuiSideEffects = tuiSideEffects.Merge(console.SummarizeReceipts(&tuiSum.Receipts[i]))
	}
	tuiSideEffects = tuiSideEffects.Merge(console.SummarizeSideEffects(nil, tuiSum.FileDiffs))
	if tuiSideEffects.Edits != sharedGroup.SideEffects.Edits ||
		tuiSideEffects.Denied != sharedGroup.SideEffects.Denied ||
		!reflect.DeepEqual(tuiSideEffects.DiffPaths, sharedGroup.SideEffects.DiffPaths) {
		t.Fatalf("TUI vs shared side effects mismatch: tui=%+v shared=%+v", tuiSideEffects, sharedGroup.SideEffects)
	}

	// 3. Toggling GUI fold & shared fold MUST NOT mutate raw rows or user draft.
	rawBefore := len(p.rows.Peek())
	p.toggleTraceOpen(guiGroup.groupID, true)
	tt.Frame()
	p.toggleTraceOpen(guiGroup.groupID, false)
	tt.Frame()
	if got := len(p.rows.Peek()); got != rawBefore {
		t.Fatalf("GUI fold mutated raw row count: %d -> %d", rawBefore, got)
	}
	if got := p.draft.String(); got != "keep-my-draft" {
		t.Fatalf("GUI fold mutated user draft: %q", got)
	}
	_ = fmt.Sprint(tuiBuf.Len(), plainBuf.Len())
}
