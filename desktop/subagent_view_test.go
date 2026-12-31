package main

import (
	"context"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/doro/internal/subagent"
	"github.com/klarkxy/doro/mode"
)

func TestDesktopSubagentLightweightEntryPanelCancelAndNoFocusSteal(t *testing.T) {
	root := t.TempDir()
	proj := filepath.Join(root, "proj")
	layoutPath := filepath.Join(root, "state", "layout.json")
	a, err := newWorkspace(proj, layoutPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if p := a.active(); p != nil {
			cleanupSubagentsOnClose(p.id)
		}
		a.close()
	})
	tt := ui.NewTester(a.view, 1280, 820)
	t.Cleanup(tt.Close)
	tt.Advance(250 * time.Millisecond)

	p := a.active()

	// 1. Seed main window `_` = 3 via `1 + 2` and type a user draft in the active prompt.
	runLine(t, tt, p, `1 + 2`)
	p.draft.Set("user_unsent_draft")
	tt.Advance(100 * time.Millisecond)

	// 2. Attach a live subagent.Manager wired to Desktop's lightweight event observer.
	mgr := subagent.NewManager(subagent.ManagerConfig{
		ParentSessionID: p.id,
		Budget:          subagent.Budget{MaxConcurrent: 3, MaxDuration: 15 * time.Second},
		Getenv:          func(string) string { return "" },
		OnTaskEvent: func(ev subagent.TaskEvent) {
			a.handleSubagentTaskEvent(p, ev)
		},
	})
	a.attachSubagentManager(p, mgr)

	// Spawn 2 concurrent subagents: one finishes in background with private log, one stays running.
	t1, err := mgr.Spawn(t.Context(), subagent.SpawnRequest{
		Title: "架构调研",
		Code:  `console.log("subwindow-only-log-alpha"); await new Promise(r => setTimeout(r, 30)); ({ modules: 3 })`,
	})
	if err != nil {
		t.Fatalf("spawn t1: %v", err)
	}
	t2, err := mgr.Spawn(t.Context(), subagent.SpawnRequest{
		Title: "长期扫描",
		Code:  `await new Promise(r => setTimeout(r, 5000)); "slow"`,
	})
	if err != nil {
		t.Fatalf("spawn t2: %v", err)
	}

	// Wait for t1 to finish completely in background while main window stays untouched.
	if _, err := mgr.Wait(t.Context(), t1.ID, 5*time.Second); err != nil {
		t.Fatalf("wait t1: %v", err)
	}
	tt.Advance(250 * time.Millisecond)

	// Main window MUST show lightweight task entries (t1, t2) WITHOUT dumping subagent logs inline!
	if !tt.HasText(t1.ID) || !tt.HasText("架构调研") || !tt.HasText(t2.ID) || !tt.HasText("长期扫描") {
		t.Fatalf("main document missing lightweight subagent task entries: %.1000s", strings.Join(tt.Texts(), " "))
	}
	if tt.HasText("subwindow-only-log-alpha") {
		t.Fatalf("subagent private execution log leaked into main document before opening sub-window!")
	}
	// Background completion MUST NOT overwrite user's active draft or steal right panel automatically!
	if gotDraft := p.draft.String(); gotDraft != "user_unsent_draft" {
		t.Fatalf("background subagent completion mutated user draft: got=%q", gotDraft)
	}
	if a.right.Peek() {
		t.Fatalf("background subagent completion unexpectedly opened panel / stole focus!")
	}
	// Background completion MUST NOT pollute main VM `_` or `_1`!
	// Clear the preserved draft now so runLine can submit the inspection check cleanly.
	p.draft.Reset("")
	tt.Advance(50 * time.Millisecond)
	runLine(t, tt, p, `JSON.stringify({ prev: _, first: _1 })`)
	if !tt.HasText(`"prev":3`) || !tt.HasText(`"first":3`) {
		t.Fatalf("background subagent completion polluted main VM _ or _1: %.1000s", strings.Join(tt.Texts(), " "))
	}

	// 3. Open sub-window for t1 -> full subagent transcript appears ONLY inside sub-window panel!
	a.openSubagentTask(p, t1.ID)
	tt.Advance(250 * time.Millisecond)
	if !tt.HasText("独立子任务") || !tt.HasText("subwindow-only-log-alpha") {
		t.Fatalf("sub-window panel did not display independent subagent transcript: %.1200s", strings.Join(tt.Texts(), " "))
	}

	// 4. Cancel t2 individually -> t2 becomes canceled while t1 remains completed!
	if _, _, canceled, err := mgr.Cancel(t2.ID, "cancel t2"); err != nil || !canceled {
		t.Fatalf("cancel t2: canceled=%v err=%v", canceled, err)
	}
	tt.Advance(200 * time.Millisecond)
	st1, _ := mgr.Status(t1.ID)
	st2, _ := mgr.Status(t2.ID)
	if st1.Status != subagent.StatusCompleted || st2.Status != subagent.StatusCanceled {
		t.Fatalf("unexpected statuses after individual cancel: t1=%s t2=%s", st1.Status, st2.Status)
	}
}

func TestDesktopArchiveSubagentReadOnlyNeverReDispatches(t *testing.T) {
	root := t.TempDir()
	proj := filepath.Join(root, "proj")
	layoutPath := filepath.Join(root, "state", "layout.json")
	a, err := newWorkspace(proj, layoutPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if p := a.active(); p != nil {
			cleanupSubagentsOnClose(p.id)
		}
		a.close()
	})
	tt := ui.NewTester(a.view, 1280, 820)
	t.Cleanup(tt.Close)
	tt.Advance(250 * time.Millisecond)

	p := a.active()
	runLine(t, tt, p, `const liveBase = 10; liveBase`)

	var dispatchCount atomic.Int32
	mgr := subagent.NewManager(subagent.ManagerConfig{
		ParentSessionID: p.id,
		Getenv:          func(string) string { return "" },
		ChildSessionFactory: func(_ context.Context, params subagent.ChildSessionParams) (*mode.Session, func() error, error) {
			dispatchCount.Add(1)
			s, err := mode.New(mode.Options{MaxResultBytes: params.MaxResultBytes})
			return s, nil, err
		},
		OnTaskEvent: func(ev subagent.TaskEvent) {
			a.handleSubagentTaskEvent(p, ev)
		},
	})
	a.attachSubagentManager(p, mgr)

	snap, err := mgr.Spawn(t.Context(), subagent.SpawnRequest{
		Title: "归档测试子任务",
		Code:  `"archived-value"`,
	})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	if _, err := mgr.Wait(t.Context(), snap.ID, 5*time.Second); err != nil {
		t.Fatalf("wait: %v", err)
	}
	tt.Advance(200 * time.Millisecond)
	if dispatchCount.Load() != 1 {
		t.Fatalf("expected 1 initial dispatch, got %d", dispatchCount.Load())
	}

	// Archive the sheet -> live subagent manager is closed & read-only snapshot captured.
	if err := a.archiveSheet(p.id); err != nil {
		t.Fatalf("archiveSheet: %v", err)
	}
	tt.Advance(250 * time.Millisecond)
	if !mgr.Closed() {
		t.Fatalf("expected live subagent manager to be closed when window archives")
	}
	if !tt.HasText("历史子任务") || !tt.HasText("归档测试子任务") {
		t.Fatalf("archived view missing read-only archived subagent summary: %.1000s", strings.Join(tt.Texts(), " "))
	}

	// Reopen the archived window -> MUST display read-only archived task snapshot and NEVER re-dispatch!
	if err := a.reopenArchivedSheet(p.id, nil); err != nil {
		t.Fatalf("reopenArchivedSheet: %v", err)
	}
	tt.Advance(300 * time.Millisecond)

	if dispatchCount.Load() != 1 {
		t.Fatalf("reopening archived window unexpectedly re-dispatched subagent! count=%d", dispatchCount.Load())
	}
	if !tt.HasText("归档只读") || !tt.HasText("归档测试子任务") {
		t.Fatalf("reopened document missing read-only archived subagent entry: %.1000s", strings.Join(tt.Texts(), " "))
	}
	// Archived read-only task MUST NOT render an active cancel button!
	if tt.HasExactText("取消") {
		t.Fatalf("reopened archived subagent row unexpectedly rendered active cancel button!")
	}

	// Open the archived task in the sub-window panel -> displays frozen read-only banner with zero dispatches.
	a.openSubagentTask(p, snap.ID)
	tt.Advance(200 * time.Millisecond)
	if !tt.HasText("历史归档子任务（只读快照，不自动重派、不执行代码）") {
		t.Fatalf("sub-window panel missing read-only archived notice: %.1200s", strings.Join(tt.Texts(), " "))
	}
	if dispatchCount.Load() != 1 {
		t.Fatalf("inspecting archived subagent unexpectedly re-dispatched! count=%d", dispatchCount.Load())
	}
}
