package console

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/mode"
)

func TestTranscriptProjector_AllEventCategoriesAndExplicitAttribution(t *testing.T) {
	p := NewTranscriptProjector()
	sub := SubmissionID{Window: 1, Number: 10}
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	// 1. User JS execution (`1 + 2` -> `_1 = 3`) with console log.
	if res := p.Apply(WindowEvent{
		Submission:   sub,
		Type:         EventInput,
		SessionID:    "sess-1",
		VMGeneration: 1,
		EventID:      "ev-u1",
		TurnSeq:      1,
		ShowIndex:    1,
		Actor:        "user",
		ActorKind:    ActorHuman,
		IsHuman:      true,
		Code:         "console.log('hi'); 1 + 2",
		Timestamp:    now,
	}); res.Ignored || res.EntryID != "ev-u1" {
		t.Fatalf("apply user input = %+v", res)
	}
	if res := p.Apply(WindowEvent{
		Submission:    sub,
		Type:          EventToolCallResult,
		SessionID:     "sess-1",
		VMGeneration:  1,
		EventID:       "ev-u1-res",
		ParentEventID: "ev-u1",
		TurnSeq:       1,
		ShowIndex:     1,
		TurnIndex:     1,
		Actor:         "user",
		ActorKind:     ActorHuman,
		SourceCode:    "console.log('hi'); 1 + 2",
		Timestamp:     now.Add(10 * time.Millisecond),
		ToolResult: &agent.ToolCallResultEvent{
			Status:    "completed",
			HasResult: true,
			Result:    int64(3),
			Logs:      []mode.LogEntry{{Level: "log", Message: "hi"}},
		},
	}); res.Ignored || res.EntryID != "ev-u1" {
		t.Fatalf("apply user result = %+v", res)
	}

	// 2. Question + Agent multi-step JS + nested user.ask + action approval + Deep View + error + background log.
	p.Apply(WindowEvent{
		Submission:    sub,
		Type:          EventInput,
		SessionID:     "sess-1",
		VMGeneration:  1,
		EventID:       "ev-q1",
		TurnSeq:       2,
		ShowIndex:     2,
		Actor:         "user",
		ActorKind:     ActorHuman,
		IsHuman:       true,
		IsCommentOnly: true,
		Code:          "// 分析并画图",
		Timestamp:     now.Add(20 * time.Millisecond),
	})
	p.Apply(WindowEvent{
		Submission:    sub,
		Type:          EventTextDelta,
		SessionID:     "sess-1",
		VMGeneration:  1,
		EventID:       "ev-d-txt-1",
		ParentEventID: "ev-q1",
		ParentTurnSeq: 2,
		FloorFrameID:  2,
		FloorDepth:    1,
		Actor:         "doro",
		ActorKind:     ActorAgent,
		Text:          "先查一下",
	})
	p.Apply(WindowEvent{
		Submission:    sub,
		Type:          EventTextDelta,
		SessionID:     "sess-1",
		VMGeneration:  1,
		EventID:       "ev-d-txt-2",
		ParentEventID: "ev-q1",
		ParentTurnSeq: 2,
		FloorFrameID:  2,
		FloorDepth:    1,
		Actor:         "doro",
		ActorKind:     ActorAgent,
		Text:          "数据。",
	})
	p.Apply(WindowEvent{
		Submission:    sub,
		Type:          EventToolCallStart,
		SessionID:     "sess-1",
		VMGeneration:  1,
		EventID:       "ev-d-c1",
		ParentEventID: "ev-q1",
		CallID:        "c1",
		ParentTurnSeq: 2,
		FloorFrameID:  2,
		FloorDepth:    1,
		Actor:         "doro",
		ActorKind:     ActorAgent,
		Code:          "const n = await user.ask('threshold?'); n * 2",
		ToolCall:      &agent.ToolCallStartEvent{CallID: "c1", ToolName: "run_code", Code: "const n = await user.ask('threshold?'); n * 2"},
	})
	p.Apply(WindowEvent{
		Submission:    sub,
		Type:          EventAskPrompt,
		SessionID:     "sess-1",
		VMGeneration:  1,
		EventID:       "ev-ask-1",
		ParentEventID: "ev-d-c1",
		CallID:        "c1",
		ParentTurnSeq: 3,
		FloorFrameID:  3,
		FloorDepth:    2,
		Actor:         "doro",
		ActorKind:     ActorAgent,
		AskPrompt:     &AskPromptEvent{FromActor: "doro", Question: "threshold?"},
	})
	p.Apply(WindowEvent{
		Submission:    sub,
		Type:          EventInput,
		SessionID:     "sess-1",
		VMGeneration:  1,
		EventID:       "ev-u-reply-1",
		ParentEventID: "ev-d-c1",
		CallID:        "c1",
		TurnSeq:       4,
		ShowIndex:     4,
		ParentTurnSeq: 3,
		FloorFrameID:  3,
		FloorDepth:    2,
		Actor:         "user",
		ActorKind:     ActorHuman,
		IsHuman:       true,
		Code:          "21",
	})
	p.Apply(WindowEvent{
		Submission:    sub,
		Type:          EventToolCallResult,
		SessionID:     "sess-1",
		VMGeneration:  1,
		EventID:       "ev-u-reply-1-res",
		ParentEventID: "ev-u-reply-1",
		CallID:        "c1",
		TurnSeq:       4,
		ShowIndex:     4,
		TurnIndex:     4,
		ParentTurnSeq: 3,
		FloorFrameID:  3,
		FloorDepth:    2,
		Actor:         "user",
		ActorKind:     ActorHuman,
		ToolResult:    &agent.ToolCallResultEvent{Status: "completed", HasResult: true, Result: int64(21)},
	})
	// doro c1 completes with receipt + file diff + rich view result.
	p.Apply(WindowEvent{
		Submission:    sub,
		Type:          EventToolCallResult,
		SessionID:     "sess-1",
		VMGeneration:  1,
		EventID:       "ev-d-c1-res",
		ParentEventID: "ev-d-c1",
		CallID:        "c1",
		TurnSeq:       3,
		ShowIndex:     3,
		TurnIndex:     3,
		ParentTurnSeq: 2,
		FloorFrameID:  2,
		FloorDepth:    1,
		Actor:         "doro",
		ActorKind:     ActorAgent,
		ToolResult: &agent.ToolCallResultEvent{
			CallID:    "c1",
			Status:    "completed",
			HasResult: true,
			Result:    int64(42),
		},
		Receipts: &receipts.TurnSummary{
			Total:        1,
			Completed:    1,
			MutatedPaths: []string{"report.json"},
			Items: []receipts.Receipt{{
				ID:       "r1",
				Kind:     receipts.KindFSWrite,
				Status:   receipts.StatusCompleted,
				Mutating: true,
				Target:   "report.json",
				Diff:     &receipts.DiffStat{ChangeType: "created", Additions: 5},
			}},
		},
		FileDiffs: []filediff.FileDiff{{ID: "d1", Path: "report.json", ChangeType: "created", Additions: 5}},
	})
	// Deep View display + blocking form lifecycle (`waiting` -> `submitted`).
	p.Apply(WindowEvent{
		Submission:    sub,
		Type:          EventView,
		SessionID:     "sess-1",
		VMGeneration:  1,
		EventID:       "ev-view-1",
		ParentEventID: "ev-d-c1",
		CallID:        "c1",
		FloorDepth:    1,
		Actor:         "doro",
		ActorKind:     ActorAgent,
		View:          &ViewEvent{RequestID: "view-1", CallID: "c1", Title: "月度趋势", Kind: "display", Status: "shown"},
	})
	p.Apply(WindowEvent{
		Submission:   sub,
		Type:         EventView,
		SessionID:    "sess-1",
		VMGeneration: 1,
		EventID:      "ev-form-1-wait",
		FloorDepth:   2,
		Actor:        "doro",
		ActorKind:    ActorAgent,
		View:         &ViewEvent{RequestID: "ask-1", Title: "选择导出格式", Kind: "form", Blocking: true, Status: "waiting"},
	})
	p.Apply(WindowEvent{
		Submission:   sub,
		Type:         EventView,
		SessionID:    "sess-1",
		VMGeneration: 1,
		EventID:      "ev-form-1-done",
		FloorDepth:   2,
		Actor:        "doro",
		ActorKind:    ActorAgent,
		View:         &ViewEvent{RequestID: "ask-1", Title: "选择导出格式", Kind: "form", Blocking: true, Status: "submitted", Summary: "CSV"},
	})
	// Action approval request + reply.
	p.Apply(WindowEvent{
		Submission:   sub,
		Type:         EventActionApprovalRequest,
		SessionID:    "sess-1",
		VMGeneration: 1,
		EventID:      "ev-apr-req",
		FloorDepth:   1,
		Actor:        "doro",
		ActorKind:    ActorAgent,
		ActionApprovalRequest: &ActionApprovalRequestEvent{
			Action: approval.Action{RequestID: "apr-1", Kind: approval.ActionExecRun, Target: "go test"},
		},
	})
	p.Apply(WindowEvent{
		Submission:   sub,
		Type:         EventActionApprovalReply,
		SessionID:    "sess-1",
		VMGeneration: 1,
		EventID:      "ev-apr-rep",
		FloorDepth:   1,
		Actor:        "doro",
		ActorKind:    ActorAgent,
		ActionApprovalReply: &ActionApprovalReplyEvent{
			RequestID: "apr-1",
			Decision:  approval.DenyOnce,
			Reason:    "not now",
		},
	})
	// Detached background timer log.
	p.Apply(WindowEvent{
		Submission:   sub,
		Type:         EventBackgroundLogs,
		SessionID:    "sess-1",
		VMGeneration: 1,
		EventID:      "ev-bg-1",
		FloorDepth:   0,
		Actor:        "user",
		ActorKind:    ActorHuman,
		Detached:     true,
		BackgroundLogs: &agent.BackgroundLogsEvent{
			Entries: []mode.LogEntry{{Level: "log", Message: "async timer tick"}},
		},
	})
	// Agent final prose after returning from nested depth -> must re-label speaker!
	p.Apply(WindowEvent{
		Submission:   sub,
		Type:         EventTextDelta,
		SessionID:    "sess-1",
		VMGeneration: 1,
		EventID:      "ev-d-txt-final",
		FloorDepth:   1,
		Actor:        "doro",
		ActorKind:    ActorAgent,
		Text:         "已完成分析。",
	})
	p.Apply(WindowEvent{
		Submission:   sub,
		Type:         EventTurnEnd,
		SessionID:    "sess-1",
		VMGeneration: 1,
		EventID:      "ev-d-end",
		FloorDepth:   1,
		Actor:        "doro",
		ActorKind:    ActorAgent,
		TurnEnd:      &agent.TurnEndEvent{StopReason: agent.StopCompleted, FinalText: "已完成分析。", Steps: 2, ToolCalls: 1},
	})

	snap := p.Snapshot()

	// Verify `_n` bindings match exact VMResultIndex & actors (_1 user, _3 doro, _4 nested user).
	if len(snap.Bindings) != 3 {
		t.Fatalf("expected 3 _n bindings, got %d: %+v", len(snap.Bindings), snap.Bindings)
	}
	wantBindings := []struct {
		name  string
		actor string
		depth int
		live  bool
	}{
		{"_1", "user", 0, true},
		{"_3", "doro", 1, true},
		{"_4", "user", 2, true},
	}
	for i, wb := range wantBindings {
		b := snap.Bindings[i]
		if b.Name != wb.name || b.Actor != wb.actor || b.FloorDepth != wb.depth || b.Live != wb.live {
			t.Fatalf("binding[%d] = %+v, want %+v", i, b, wb)
		}
	}

	// Verify side effects aggregated identically.
	if snap.SideEffects.Edits != 1 || !reflect.DeepEqual(snap.SideEffects.MutatedPaths, []string{"report.json"}) ||
		!reflect.DeepEqual(snap.SideEffects.DiffPaths, []string{"report.json"}) {
		t.Fatalf("unexpected SideEffects: %+v", snap.SideEffects)
	}

	// Verify form lifecycle updated in place (only 1 EntryRichView for ask-1, status=submitted).
	var formCount int
	var doroTextEntries []ProjectedEntry
	var bgEntry *ProjectedEntry
	for i := range snap.Entries {
		e := &snap.Entries[i]
		if e.Kind == EntryRichView && e.View != nil && e.View.RequestID == "ask-1" {
			formCount++
			if e.View.Status != "submitted" || e.View.Summary != "CSV" {
				t.Fatalf("form not settled in place: %+v", e.View)
			}
		}
		if e.Kind == EntryAgentText && e.Attribution.Actor == "doro" {
			doroTextEntries = append(doroTextEntries, *e)
		}
		if e.Kind == EntryLog && e.Background {
			bgEntry = e
		}
	}
	if formCount != 1 {
		t.Fatalf("expected 1 in-place form entry, got %d", formCount)
	}
	if len(doroTextEntries) != 2 || doroTextEntries[0].Text != "先查一下数据。" || doroTextEntries[1].Text != "已完成分析。" {
		t.Fatalf("unexpected doro text entries: %+v", doroTextEntries)
	}
	// First doro segment shows speaker; final doro segment after nested ask/bg log MUST re-label speaker!
	if !doroTextEntries[0].ShowSpeaker || !doroTextEntries[1].ShowSpeaker || doroTextEntries[0].SegmentID == doroTextEntries[1].SegmentID {
		t.Fatalf("expected speaker re-label after nested ask & bg log: [0]=(%v,%s) [1]=(%v,%s)",
			doroTextEntries[0].ShowSpeaker, doroTextEntries[0].SegmentID,
			doroTextEntries[1].ShowSpeaker, doroTextEntries[1].SegmentID)
	}
	// Background log must be detached and explicitly labeled.
	if bgEntry == nil || !bgEntry.Attribution.Detached || !bgEntry.ShowSpeaker || bgEntry.Attribution.Actor != "user" {
		t.Fatalf("background log attribution broken: %+v", bgEntry)
	}
}

func TestTranscriptProjector_OutOfOrderDuplicateLateAndPostCancel(t *testing.T) {
	p := NewTranscriptProjector()
	sub1 := SubmissionID{Window: 1, Number: 1}
	sub2 := SubmissionID{Window: 1, Number: 2}

	// 1. Out-of-order: EventToolCallResult arrives BEFORE EventToolCallStart for CallID "c1".
	r1 := p.Apply(WindowEvent{
		Submission:   sub1,
		Type:         EventToolCallResult,
		SessionID:    "sess-1",
		VMGeneration: 1,
		EventID:      "ev-c1-res",
		CallID:       "c1",
		TurnSeq:      1,
		ShowIndex:    1,
		TurnIndex:    1,
		Actor:        "doro",
		ActorKind:    ActorAgent,
		FloorDepth:   1,
		ToolResult:   &agent.ToolCallResultEvent{CallID: "c1", Status: "completed", HasResult: true, Result: int64(7)},
	})
	if r1.Ignored {
		t.Fatalf("out-of-order result should be accepted, got %+v", r1)
	}
	// Now the matching Start arrives late -> must backfill code without creating a duplicate execution!
	rStart := p.Apply(WindowEvent{
		Submission:   sub1,
		Type:         EventToolCallStart,
		SessionID:    "sess-1",
		VMGeneration: 1,
		EventID:      "ev-c1-start",
		CallID:       "c1",
		Actor:        "doro",
		ActorKind:    ActorAgent,
		FloorDepth:   1,
		Code:         "3 + 4",
		ToolCall:     &agent.ToolCallStartEvent{CallID: "c1", Code: "3 + 4"},
	})
	if rStart.Ignored || rStart.EntryID != r1.EntryID {
		t.Fatalf("out-of-order start should reconcile into %q, got %+v", r1.EntryID, rStart)
	}

	// 2. Duplicates: duplicate EventID, duplicate Start (new EventID, same CallID), duplicate Result -> all ignored!
	if dup := p.Apply(WindowEvent{EventID: "ev-c1-res", SessionID: "sess-1", Type: EventToolCallResult, ToolResult: &agent.ToolCallResultEvent{CallID: "c1", Status: "completed"}}); !dup.Ignored || dup.Reason != IgnoreDuplicate {
		t.Fatalf("expected duplicate EventID ignored, got %+v", dup)
	}
	if dupStart := p.Apply(WindowEvent{
		Submission: sub1, Type: EventToolCallStart, SessionID: "sess-1", VMGeneration: 1,
		EventID: "ev-c1-start-dup", CallID: "c1", Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, Code: "3 + 4",
	}); !dupStart.Ignored || dupStart.Reason != IgnoreDuplicate {
		t.Fatalf("expected duplicate CallID start ignored, got %+v", dupStart)
	}
	if dupRes := p.Apply(WindowEvent{
		Submission: sub1, Type: EventToolCallResult, SessionID: "sess-1", VMGeneration: 1,
		EventID: "ev-c1-res-dup", CallID: "c1", Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1,
		ToolResult: &agent.ToolCallResultEvent{CallID: "c1", Status: "completed", HasResult: true, Result: int64(999)},
	}); !dupRes.Ignored || dupRes.Reason != IgnoreDuplicate {
		t.Fatalf("expected duplicate CallID result ignored, got %+v", dupRes)
	}

	// 3. Interleaved multi-actor calls: doro (c2) and gemini (c3) overlap; c3 finishes before c2.
	p.Apply(WindowEvent{Submission: sub1, Type: EventToolCallStart, SessionID: "sess-1", VMGeneration: 1, EventID: "ev-c2", CallID: "c2", Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, Code: "doroStep()"})
	p.Apply(WindowEvent{Submission: sub1, Type: EventToolCallStart, SessionID: "sess-1", VMGeneration: 1, EventID: "ev-c3", CallID: "c3", Actor: "gemini", ActorKind: ActorAgent, FloorDepth: 1, Code: "geminiStep()"})
	p.Apply(WindowEvent{Submission: sub1, Type: EventToolCallResult, SessionID: "sess-1", VMGeneration: 1, EventID: "ev-c3-res", ParentEventID: "ev-c3", CallID: "c3", TurnSeq: 3, TurnIndex: 3, Actor: "gemini", ActorKind: ActorAgent, FloorDepth: 1, ToolResult: &agent.ToolCallResultEvent{CallID: "c3", Status: "completed", HasResult: true, Result: "from-gemini"}})
	p.Apply(WindowEvent{Submission: sub1, Type: EventToolCallResult, SessionID: "sess-1", VMGeneration: 1, EventID: "ev-c2-res", ParentEventID: "ev-c2", CallID: "c2", TurnSeq: 2, TurnIndex: 2, Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, ToolResult: &agent.ToolCallResultEvent{CallID: "c2", Status: "completed", HasResult: true, Result: "from-doro"}})

	// 4. Cancellation: start c4 under sub2, cancel sub2, then deliver post-cancel Start, TextDelta, and late Result!
	p.Apply(WindowEvent{Submission: sub2, Type: EventToolCallStart, SessionID: "sess-1", VMGeneration: 1, EventID: "ev-c4", CallID: "c4", Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, Code: "slowTask()"})
	p.MarkCanceled(ScopeKey{Submission: sub2})

	if postStart := p.Apply(WindowEvent{Submission: sub2, Type: EventToolCallStart, SessionID: "sess-1", VMGeneration: 1, EventID: "ev-c5-late", CallID: "c5", Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, Code: "mustNotRun()"}); !postStart.Ignored || postStart.Reason != IgnorePostCancel {
		t.Fatalf("post-cancel start must be rejected, got %+v", postStart)
	}
	if postDelta := p.Apply(WindowEvent{Submission: sub2, Type: EventTextDelta, SessionID: "sess-1", VMGeneration: 1, EventID: "ev-txt-late", Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, Text: "ghost text"}); !postDelta.Ignored || postDelta.Reason != IgnorePostCancel {
		t.Fatalf("post-cancel text delta must be rejected, got %+v", postDelta)
	}
	// Late drained result for already-canceled c4 preserves drained logs but stays canceled and does NOT bind `_n`.
	p.Apply(WindowEvent{
		Submission: sub2, Type: EventToolCallResult, SessionID: "sess-1", VMGeneration: 1,
		EventID: "ev-c4-res", ParentEventID: "ev-c4", CallID: "c4", TurnSeq: 4, TurnIndex: 4,
		Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1,
		ToolResult: &agent.ToolCallResultEvent{
			CallID:    "c4",
			Status:    "completed",
			HasResult: true,
			Result:    "late-val",
			Logs:      []mode.LogEntry{{Level: "log", Message: "drained-before-cancel"}},
		},
	})

	// 5. VM generation bump -> late gen-1 packet from doro arrives while gemini is active on gen-2.
	p.SetActiveVM("sess-1", 2)
	p.Apply(WindowEvent{
		Submission: SubmissionID{Window: 1, Number: 3}, Type: EventTextDelta,
		SessionID: "sess-1", VMGeneration: 2, EventID: "ev-g2-gem", Actor: "gemini", ActorKind: ActorAgent, FloorDepth: 1, Text: "gen2 gemini active",
	})
	lateRes := p.Apply(WindowEvent{
		Submission: sub1, Type: EventTextDelta,
		SessionID: "sess-1", VMGeneration: 1, EventID: "ev-g1-doro-late", Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, Text: "delayed from gen1 doro",
	})
	if lateRes.Ignored || !lateRes.Late {
		t.Fatalf("expected late gen-1 packet preserved with Late=true, got %+v", lateRes)
	}

	snap := p.Snapshot()

	// Verify exact execution count (c1, c2, c3, c4 — NO duplicate c1, NO c5!).
	var execs []ProjectedEntry
	for _, e := range snap.Entries {
		if e.Kind == EntryExecution {
			execs = append(execs, e)
		}
	}
	if len(execs) != 4 {
		t.Fatalf("expected 4 executions (c1, c2, c3, c4), got %d: %+v", len(execs), execs)
	}
	if execs[0].Execution.Code != "3 + 4" || execs[0].Execution.Result != int64(7) {
		t.Fatalf("c1 reconciliation mismatch: %+v", execs[0].Execution)
	}
	if execs[1].Attribution.Actor != "doro" || execs[1].Execution.Result != "from-doro" {
		t.Fatalf("c2 attribution mismatch: %+v", execs[1])
	}
	if execs[2].Attribution.Actor != "gemini" || execs[2].Execution.Result != "from-gemini" {
		t.Fatalf("c3 attribution mismatch: %+v", execs[2])
	}
	if execs[3].Execution.Status != ExecStatusCanceled || execs[3].Execution.VMResultIndex != 0 || len(execs[3].Execution.Logs) != 1 || execs[3].Execution.Logs[0].Message != "drained-before-cancel" {
		t.Fatalf("canceled c4 handling broken: %+v", execs[3].Execution)
	}

	// All gen-1 bindings must now be marked Live=false after VM generation bumped to 2.
	for _, b := range snap.Bindings {
		if b.VMGeneration == 1 && b.Live {
			t.Fatalf("gen-1 binding %+v should not be Live on gen-2", b)
		}
		if b.EntryID == execs[3].ID {
			t.Fatalf("canceled execution c4 must not bind _n: %+v", b)
		}
	}

	// Verify late gen-1 packet kept original actor "doro", gen 1, Late=true, Detached=true, ShowSpeaker=true.
	last := snap.Entries[len(snap.Entries)-1]
	if last.Text != "delayed from gen1 doro" || last.Attribution.Actor != "doro" || last.Attribution.VMGeneration != 1 ||
		!last.Attribution.Late || !last.Attribution.Detached || !last.ShowSpeaker {
		t.Fatalf("late gen-1 packet misattributed: %+v", last)
	}

	// 6. Fallback seq dedup (when EventID and Submission are empty) MUST scope by VMGeneration
	//    so a gen-2 event reusing Seq=1 is NOT falsely dropped as duplicate of a gen-1 Seq=1 event.
	p2 := NewTranscriptProjector()
	g1 := p2.Apply(WindowEvent{
		Type: EventTextDelta, SessionID: "sess-seq", VMGeneration: 1,
		Seq: 1, Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, Text: "gen1-seq1",
	})
	if g1.Ignored {
		t.Fatalf("gen1 seq=1 should be accepted, got %+v", g1)
	}
	g1Dup := p2.Apply(WindowEvent{
		Type: EventTextDelta, SessionID: "sess-seq", VMGeneration: 1,
		Seq: 1, Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, Text: "gen1-seq1",
	})
	if !g1Dup.Ignored || g1Dup.Reason != IgnoreDuplicate {
		t.Fatalf("gen1 seq=1 duplicate should be ignored, got %+v", g1Dup)
	}
	p2.SetActiveVM("sess-seq", 2)
	g2 := p2.Apply(WindowEvent{
		Type: EventTextDelta, SessionID: "sess-seq", VMGeneration: 2,
		Seq: 1, Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, Text: "gen2-seq1",
	})
	if g2.Ignored {
		t.Fatalf("gen2 seq=1 after VM reset must NOT be dropped as duplicate of gen1 seq=1, got %+v", g2)
	}
}

func TestTranscriptProjector_LegacyRecordsNeutralDegradationAndMinimalJSON(t *testing.T) {
	p := NewTranscriptProjector()

	// Seed a real attributed turn first to prove legacy records NEVER steal its actor.
	p.Apply(WindowEvent{
		Type: EventInput, SessionID: "sess-1", VMGeneration: 1, EventID: "ev-1",
		TurnSeq: 1, Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, Code: "1+1",
	})

	// Legacy event with NO Actor, NO ActorKind, NO SessionID, NO VMGeneration, NO EventID, NO CallID.
	res := p.Apply(WindowEvent{
		Type: EventToolCallResult,
		ToolResult: &agent.ToolCallResultEvent{
			Status:    "completed",
			HasResult: true,
			Result:    int64(99),
		},
	})
	if res.Ignored || !res.Legacy {
		t.Fatalf("expected legacy event accepted with Legacy=true, got %+v", res)
	}

	// Legacy archived turn via ApplyLegacyTurn with empty actor and missing session/gen.
	leg := p.ApplyLegacyTurn(LegacyTurnInput{
		TurnSeq:   10,
		Code:      "oldExpr()",
		Status:    mode.StatusCompleted,
		HasResult: true,
		Result:    "archived-val",
	})
	if leg.Ignored || !leg.Legacy {
		t.Fatalf("expected legacy turn accepted with Legacy=true, got %+v", leg)
	}

	snap := p.Snapshot()
	if len(snap.Entries) != 3 {
		t.Fatalf("expected 3 separate entries (legacy must not merge into prior doro turn), got %d", len(snap.Entries))
	}
	for _, idx := range []int{1, 2} {
		e := snap.Entries[idx]
		if e.Attribution.Actor != "" || e.Attribution.ActorKind != ActorUnknown || !e.Attribution.Legacy || e.ShowSpeaker {
			t.Fatalf("entry[%d] did not degrade neutrally: attr=%+v showSpeaker=%v", idx, e.Attribution, e.ShowSpeaker)
		}
	}

	// Verify minimal WindowEvent JSON omits all new optional attribution fields.
	minRaw, err := json.Marshal(WindowEvent{Type: EventTextDelta, Text: "ok"})
	if err != nil {
		t.Fatalf("marshal minimal event: %v", err)
	}
	for _, key := range []string{
		"session_id", "vm_generation", "event_id", "parent_event_id",
		"call_id", "turn_seq", "parent_turn_seq", "floor_frame_id",
		"actor_kind", "detached", "view",
	} {
		if strings.Contains(string(minRaw), `"`+key+`"`) {
			t.Fatalf("minimal JSON unexpectedly emitted %q: %s", key, minRaw)
		}
	}
}

func TestProjectView_GroupingBoundariesAndNonMutationOnFoldReplay(t *testing.T) {
	p := NewTranscriptProjector()

	// 1. Three human JS additions (`1+2`, `3+4`, `5+6`) -> MUST stay standalone entries (never trace cards!).
	for i, code := range []string{"1+2", "3+4", "5+6"} {
		turn := int64(i + 1)
		evID := "h-" + code
		p.Apply(WindowEvent{
			Type: EventInput, SessionID: "s1", VMGeneration: 1, EventID: evID,
			TurnSeq: turn, ShowIndex: int(turn), Actor: "user", ActorKind: ActorHuman, IsHuman: true, Code: code,
		})
		p.Apply(WindowEvent{
			Type: EventToolCallResult, SessionID: "s1", VMGeneration: 1, EventID: evID + "-r", ParentEventID: evID,
			TurnSeq: turn, ShowIndex: int(turn), TurnIndex: int(turn), Actor: "user", ActorKind: ActorHuman,
			ToolResult: &agent.ToolCallResultEvent{Status: "completed", HasResult: true, Result: int64(2*i + 3)},
		})
	}

	// 2. Three contiguous Agent JS steps (step 2 fails, step 3 has an object result).
	origResultObj := map[string]any{"count": 42, "tag": "immutable"}
	p.Apply(WindowEvent{Type: EventToolCallStart, SessionID: "s1", VMGeneration: 1, EventID: "a1", CallID: "c1", Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, Code: "step1()"})
	p.Apply(WindowEvent{Type: EventToolCallResult, SessionID: "s1", VMGeneration: 1, EventID: "a1-r", ParentEventID: "a1", CallID: "c1", TurnSeq: 4, TurnIndex: 4, Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, ToolResult: &agent.ToolCallResultEvent{CallID: "c1", Status: "completed", HasResult: true, Result: int64(10)}})

	p.Apply(WindowEvent{Type: EventToolCallStart, SessionID: "s1", VMGeneration: 1, EventID: "a2", CallID: "c2", Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, Code: "step2()"})
	p.Apply(WindowEvent{Type: EventToolCallResult, SessionID: "s1", VMGeneration: 1, EventID: "a2-r", ParentEventID: "a2", CallID: "c2", TurnSeq: 5, Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, ToolResult: &agent.ToolCallResultEvent{CallID: "c2", Status: "runtime_error", IsError: true, Error: &agent.ToolError{Status: "runtime_error", Message: "boom"}}})

	p.Apply(WindowEvent{Type: EventToolCallStart, SessionID: "s1", VMGeneration: 1, EventID: "a3", CallID: "c3", Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, Code: "step3()"})
	p.Apply(WindowEvent{Type: EventToolCallResult, SessionID: "s1", VMGeneration: 1, EventID: "a3-r", ParentEventID: "a3", CallID: "c3", TurnSeq: 6, TurnIndex: 6, Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, ToolResult: &agent.ToolCallResultEvent{CallID: "c3", Status: "completed", HasResult: true, Result: origResultObj}})

	// 3. Agent step with RichView (Deep View) -> MUST NOT merge into the previous trace group!
	p.Apply(WindowEvent{Type: EventToolCallStart, SessionID: "s1", VMGeneration: 1, EventID: "a4", CallID: "c4", Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, Code: "chart()"})
	p.Apply(WindowEvent{
		Type: EventToolCallResult, SessionID: "s1", VMGeneration: 1, EventID: "a4-r", ParentEventID: "a4", CallID: "c4",
		TurnSeq: 7, TurnIndex: 7, Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1,
		ToolResult: &agent.ToolCallResultEvent{CallID: "c4", Status: "completed", HasResult: true, Result: map[string]any{"type": "chart"}},
		View:       &ViewEvent{Title: "Sales", Kind: "result_card", Status: "shown"},
	})

	snapBefore := p.Snapshot()

	// Collapsed view (default).
	collapsed := ProjectView(snapBefore, ProjectionViewOptions{})
	// Expect: 3 standalone human entries + 1 collapsed Agent trace summary + 1 standalone Deep View entry = 5 items.
	if len(collapsed.Items) != 5 {
		t.Fatalf("collapsed items len = %d, want 5: %+v", len(collapsed.Items), collapsed.Items)
	}
	for i := range 3 {
		if collapsed.Items[i].Kind != ViewItemEntry {
			t.Fatalf("human JS item[%d] must stay standalone ViewItemEntry, got %+v", i, collapsed.Items[i])
		}
	}
	if collapsed.Items[3].Kind != ViewItemTraceSummary || collapsed.Items[3].GroupID != "group:a1" {
		t.Fatalf("expected Agent trace summary at index 3, got %+v", collapsed.Items[3])
	}
	if collapsed.Items[4].Kind != ViewItemEntry || collapsed.Items[4].EntryID != "a4" {
		t.Fatalf("Deep View step must remain inline outside trace group, got %+v", collapsed.Items[4])
	}
	// Failure must still be indexed even while collapsed!
	if len(collapsed.Failures) != 1 || collapsed.Failures[0].EntryID != "a2" || collapsed.Failures[0].GroupID != "group:a1" {
		t.Fatalf("collapsed failure index broken: %+v", collapsed.Failures)
	}

	// Expanded view.
	expandedMap := map[string]bool{"group:a1": true}
	expanded := ProjectView(snapBefore, ProjectionViewOptions{Expanded: expandedMap})
	// 3 human + 1 summary + 3 steps + 1 Deep View = 8 items.
	if len(expanded.Items) != 8 {
		t.Fatalf("expanded items len = %d, want 8", len(expanded.Items))
	}
	if expanded.Items[4].Kind != ViewItemTraceStep || expanded.Items[5].EntryID != "a2" || expanded.Items[6].EntryID != "a3" {
		t.Fatalf("expanded step ordering mismatch: %+v", expanded.Items[4:7])
	}

	// Mutating returned snapshot/view fields must NEVER mutate projector state or original values.
	expanded.Items[0].Entry.Execution.Code = "mutated"
	snapAfter := p.Snapshot()
	if !reflect.DeepEqual(snapBefore, snapAfter) {
		t.Fatalf("folding/replay mutated snapshot!\nbefore=%+v\nafter=%+v", snapBefore, snapAfter)
	}
	if origResultObj["count"] != 42 || origResultObj["tag"] != "immutable" {
		t.Fatalf("original JS result value was mutated: %+v", origResultObj)
	}
}

func TestProjectView_DisplayBudgetBoundariesAndNonMergingRules(t *testing.T) {
	// Verify documented display budget constants reuse console fold budgets.
	if DefaultAgentTraceStepThreshold != 2 ||
		DefaultAgentSingleStepCodeFoldLines != DefaultAgentCodeFoldLines ||
		DefaultAgentSingleStepOutputFoldLines != DefaultResultFoldLines {
		t.Fatalf("unexpected display budget constants: steps=%d code=%d out=%d",
			DefaultAgentTraceStepThreshold, DefaultAgentSingleStepCodeFoldLines, DefaultAgentSingleStepOutputFoldLines)
	}

	makeLines := func(n int) string {
		lines := make([]string, n)
		for i := range n {
			lines[i] = "line"
		}
		return strings.Join(lines, "\n")
	}

	// 1. Exact boundary check for single-step display budgets:
	//    15 code lines + 20 log lines + 20 result lines -> MUST stay inline!
	pInline := NewTranscriptProjector()
	pInline.Apply(WindowEvent{
		Type: EventToolCallStart, SessionID: "s1", VMGeneration: 1, EventID: "e-at-budget", CallID: "c-at",
		Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, Code: makeLines(DefaultAgentSingleStepCodeFoldLines),
	})
	pInline.Apply(WindowEvent{
		Type: EventToolCallResult, SessionID: "s1", VMGeneration: 1, EventID: "e-at-budget-r", ParentEventID: "e-at-budget", CallID: "c-at",
		TurnSeq: 1, TurnIndex: 1, Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1,
		ToolResult: &agent.ToolCallResultEvent{
			CallID: "c-at", Status: "completed", HasResult: true,
			Result: makeLines(DefaultAgentSingleStepOutputFoldLines),
			Logs:   []mode.LogEntry{{Level: "log", Message: makeLines(DefaultAgentSingleStepOutputFoldLines)}},
		},
	})
	docAt := ProjectView(pInline.Snapshot(), ProjectionViewOptions{})
	if len(docAt.Groups) != 0 || len(docAt.Items) != 1 || docAt.Items[0].Kind != ViewItemEntry {
		t.Fatalf("single step exactly at budget must stay inline: groups=%d items=%+v", len(docAt.Groups), docAt.Items)
	}

	// 2. Single step exceeding code budget (16 lines) -> collapses to 1-step trace group!
	pLongCode := NewTranscriptProjector()
	pLongCode.Apply(WindowEvent{
		Type: EventToolCallStart, SessionID: "s1", VMGeneration: 1, EventID: "e-long-code", CallID: "c-lc",
		Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, Code: makeLines(DefaultAgentSingleStepCodeFoldLines + 1),
	})
	pLongCode.Apply(WindowEvent{
		Type: EventToolCallResult, SessionID: "s1", VMGeneration: 1, EventID: "e-long-code-r", ParentEventID: "e-long-code", CallID: "c-lc",
		TurnSeq: 1, TurnIndex: 1, Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1,
		ToolResult: &agent.ToolCallResultEvent{CallID: "c-lc", Status: "completed", HasResult: true, Result: "ok"},
	})
	docLongCode := ProjectView(pLongCode.Snapshot(), ProjectionViewOptions{})
	if len(docLongCode.Groups) != 1 || len(docLongCode.Items) != 1 || docLongCode.Items[0].Kind != ViewItemTraceSummary {
		t.Fatalf("single step with %d code lines should collapse: groups=%d items=%+v",
			DefaultAgentSingleStepCodeFoldLines+1, len(docLongCode.Groups), docLongCode.Items)
	}

	// 3. Single step exceeding output budget (21 log lines or 21 result lines) -> collapses!
	pLongOut := NewTranscriptProjector()
	pLongOut.Apply(WindowEvent{
		Type: EventToolCallStart, SessionID: "s1", VMGeneration: 1, EventID: "e-long-out", CallID: "c-lo",
		Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, Code: "dump()",
	})
	pLongOut.Apply(WindowEvent{
		Type: EventToolCallResult, SessionID: "s1", VMGeneration: 1, EventID: "e-long-out-r", ParentEventID: "e-long-out", CallID: "c-lo",
		TurnSeq: 1, TurnIndex: 1, Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1,
		ToolResult: &agent.ToolCallResultEvent{
			CallID: "c-lo", Status: "completed", HasResult: true,
			Result: makeLines(DefaultAgentSingleStepOutputFoldLines + 1),
		},
	})
	docLongOut := ProjectView(pLongOut.Snapshot(), ProjectionViewOptions{})
	if len(docLongOut.Groups) != 1 || docLongOut.Items[0].Kind != ViewItemTraceSummary {
		t.Fatalf("single step with %d result lines should collapse: groups=%d items=%+v",
			DefaultAgentSingleStepOutputFoldLines+1, len(docLongOut.Groups), docLongOut.Items)
	}

	// 4. Single long human JS step (30 code lines + 30 result lines) -> NEVER collapses!
	pHumanLong := NewTranscriptProjector()
	pHumanLong.Apply(WindowEvent{
		Type: EventInput, SessionID: "s1", VMGeneration: 1, EventID: "h-long",
		TurnSeq: 1, Actor: "user", ActorKind: ActorHuman, IsHuman: true, Code: makeLines(30),
	})
	pHumanLong.Apply(WindowEvent{
		Type: EventToolCallResult, SessionID: "s1", VMGeneration: 1, EventID: "h-long-r", ParentEventID: "h-long",
		TurnSeq: 1, TurnIndex: 1, Actor: "user", ActorKind: ActorHuman,
		ToolResult: &agent.ToolCallResultEvent{Status: "completed", HasResult: true, Result: makeLines(30)},
	})
	docHuman := ProjectView(pHumanLong.Snapshot(), ProjectionViewOptions{})
	if len(docHuman.Groups) != 0 || len(docHuman.Items) != 1 || docHuman.Items[0].Kind != ViewItemEntry {
		t.Fatalf("human JS must never collapse even when long: groups=%d items=%+v", len(docHuman.Groups), docHuman.Items)
	}

	// 5. Strict non-merging boundaries: different authors, user question, approval,
	//    Deep View, and canceled step tracking inside a collapsed group.
	pBound := NewTranscriptProjector()
	// doro step 1 (short) followed immediately by gemini step 2 (short) -> NEVER merge across authors!
	pBound.Apply(WindowEvent{Type: EventToolCallStart, SessionID: "s1", VMGeneration: 1, EventID: "b1", CallID: "b1", Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, Code: "a()"})
	pBound.Apply(WindowEvent{Type: EventToolCallResult, SessionID: "s1", VMGeneration: 1, EventID: "b1-r", ParentEventID: "b1", CallID: "b1", TurnSeq: 1, TurnIndex: 1, Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, ToolResult: &agent.ToolCallResultEvent{CallID: "b1", Status: "completed", HasResult: true, Result: int64(1)}})
	pBound.Apply(WindowEvent{Type: EventToolCallStart, SessionID: "s1", VMGeneration: 1, EventID: "b2", CallID: "b2", Actor: "gemini", ActorKind: ActorAgent, FloorDepth: 1, Code: "b()"})
	pBound.Apply(WindowEvent{Type: EventToolCallResult, SessionID: "s1", VMGeneration: 1, EventID: "b2-r", ParentEventID: "b2", CallID: "b2", TurnSeq: 2, TurnIndex: 2, Actor: "gemini", ActorKind: ActorAgent, FloorDepth: 1, ToolResult: &agent.ToolCallResultEvent{CallID: "b2", Status: "completed", HasResult: true, Result: int64(2)}})
	// Approval separates gemini b2 from gemini b3 -> NEVER merge across approval!
	pBound.Apply(WindowEvent{Type: EventActionApprovalRequest, SessionID: "s1", VMGeneration: 1, EventID: "b-apr", Actor: "gemini", ActorKind: ActorAgent, FloorDepth: 1, ActionApprovalRequest: &ActionApprovalRequestEvent{Action: approval.Action{RequestID: "r1", Kind: approval.ActionFSWrite, Target: "a.txt"}}})
	pBound.Apply(WindowEvent{Type: EventToolCallStart, SessionID: "s1", VMGeneration: 1, EventID: "b3", CallID: "b3", Actor: "gemini", ActorKind: ActorAgent, FloorDepth: 1, Code: "c()"})
	pBound.Apply(WindowEvent{Type: EventToolCallResult, SessionID: "s1", VMGeneration: 1, EventID: "b3-r", ParentEventID: "b3", CallID: "b3", TurnSeq: 3, TurnIndex: 3, Actor: "gemini", ActorKind: ActorAgent, FloorDepth: 1, ToolResult: &agent.ToolCallResultEvent{CallID: "b3", Status: "completed", HasResult: true, Result: int64(3)}})
	// User question separates b3 from doro canceled+ok 2-step group!
	pBound.Apply(WindowEvent{Type: EventInput, SessionID: "s1", VMGeneration: 1, EventID: "b-q", Actor: "user", ActorKind: ActorHuman, IsHuman: true, IsCommentOnly: true, Code: "// 继续"})
	pBound.Apply(WindowEvent{Type: EventToolCallStart, SessionID: "s1", VMGeneration: 1, EventID: "b4", CallID: "b4", Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, Code: "d()"})
	pBound.Apply(WindowEvent{Type: EventToolCallResult, SessionID: "s1", VMGeneration: 1, EventID: "b4-r", ParentEventID: "b4", CallID: "b4", TurnSeq: 4, Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, ToolResult: &agent.ToolCallResultEvent{CallID: "b4", Status: "canceled", IsError: true, Error: &agent.ToolError{Status: "canceled", Message: "stopped"}}})
	pBound.Apply(WindowEvent{Type: EventToolCallStart, SessionID: "s1", VMGeneration: 1, EventID: "b5", CallID: "b5", Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, Code: "e()"})
	pBound.Apply(WindowEvent{Type: EventToolCallResult, SessionID: "s1", VMGeneration: 1, EventID: "b5-r", ParentEventID: "b5", CallID: "b5", TurnSeq: 5, TurnIndex: 5, Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, ToolResult: &agent.ToolCallResultEvent{CallID: "b5", Status: "completed", HasResult: true, Result: int64(5)}})

	docBound := ProjectView(pBound.Snapshot(), ProjectionViewOptions{})
	// Expect ONLY 1 trace group (b4+b5); b1, b2, approval, b3, question all stay standalone!
	if len(docBound.Groups) != 1 {
		t.Fatalf("expected exactly 1 trace group (b4+b5), got %d: %+v", len(docBound.Groups), docBound.Groups)
	}
	g := docBound.Groups["group:b4"]
	if len(g.StepIDs) != 2 || len(g.CanceledStepIDs) != 1 || g.CanceledStepIDs[0] != "b4" || g.Status != ExecStatusCanceled {
		t.Fatalf("unexpected canceled trace group metadata: %+v", g)
	}
	if len(docBound.Failures) != 0 {
		t.Fatalf("canceled step must not be indexed as a failure: %+v", docBound.Failures)
	}
}
