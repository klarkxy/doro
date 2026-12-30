package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

func TestArchiveReplayReadOnlyNoSideEffectsAndSnapshotIsolation(t *testing.T) {
	// Start a local HTTP canary server; archive replay MUST make ZERO network requests.
	var httpHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		httpHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	root := t.TempDir()
	proj := filepath.Join(root, "proj")
	layoutPath := filepath.Join(root, "state", "layout.json")
	a, err := newWorkspace(proj, layoutPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	tt := ui.NewTester(a.view, 1200, 820)
	t.Cleanup(tt.Close)
	tt.Advance(250 * time.Millisecond)

	p := a.active()

	// 1. Seed live JS state, a Deep View chart, a settled ask_view form, and a historical approval row.
	runLine(t, tt, p, fmt.Sprintf(`globalThis.replayMarker = "executed-once"; const canaryURL = %q; %s`, srv.URL, viewSetup))
	runLine(t, tt, p, plotJS)
	p.draft.Set(`await ask_view({ title: "归档测试表单", view: { type: "stack", children: [{ type: "input", id: "note", label: "说明", value: "旧备注" }, { type: "submit", id: "go", label: "提交表单" }] } })`)
	a.submit(p)
	awaitUI(t, tt, p, func() bool { return p.waiting.Peek() != nil && p.waiting.Peek().viewPrompt != nil })
	clickCard(t, tt, "提交表单")
	awaitUI(t, tt, p, func() bool { return p.run.Peek() == nil })
	tt.Advance(250 * time.Millisecond)

	// Record a historical approval note row.
	p.beforeTail(&row{id: 888, kind: "note", caption: "授权", text: "已允许写入 output.txt"})
	tt.Advance(150 * time.Millisecond)

	// 2. Archive the window and verify archived view previews read-only snapshot counts without side effects.
	if err := a.archiveSheet(p.id); err != nil {
		t.Fatalf("archiveSheet: %v", err)
	}
	tt.Advance(250 * time.Millisecond)
	if !tt.HasText("归档只读快照包含") {
		t.Fatalf("archived view missing read-only snapshot preview: %.900s", strings.Join(tt.Texts(), " "))
	}

	// 3. Reopen the archived window (no variables restored).
	if err := a.reopenArchivedSheet(p.id, nil); err != nil {
		t.Fatalf("reopenArchivedSheet: %v", err)
	}
	tt.Advance(350 * time.Millisecond)

	// Replay MUST NOT make any network requests!
	if hits := httpHits.Load(); hits != 0 {
		t.Fatalf("archive replay triggered %d unexpected HTTP requests", hits)
	}

	// Replay MUST NOT execute historical JS code (`replayMarker` must be undefined in the new VM).
	runLine(t, tt, p, `typeof replayMarker`)
	if !tt.HasText("undefined") {
		t.Fatalf("archive replay unexpectedly executed historical JS code: %.900s", strings.Join(tt.Texts(), " "))
	}

	// Reopened document must display read-only historical form and read-only historical approval
	// with ZERO active submit/approval buttons!
	if !tt.HasText("归档测试表单") || !tt.HasText("已提交") {
		t.Fatalf("reopened archive missing read-only settled form: %.1000s", strings.Join(tt.Texts(), " "))
	}
	if !tt.HasText("历史审批") || !tt.HasText("已允许写入 output.txt") {
		t.Fatalf("reopened archive missing read-only historical approval: %.1000s", strings.Join(tt.Texts(), " "))
	}
	if tt.HasExactText("提交表单") || tt.HasExactText("允许本次") || tt.HasExactText("拒绝本次") {
		t.Fatalf("reopened archive rendered active form/approval action buttons: %.1000s", strings.Join(tt.Texts(), " "))
	}

	// 4. Snapshot vs Live VM distinction: define a NEW live VM variable with the SAME name `visits`.
	runLine(t, tt, p, `const visits = [999, 888, 777, 666, 555]; visits[0]`)
	tt.Advance(250 * time.Millisecond)
	if !tt.HasExactText("999") {
		t.Fatalf("live VM variable visits[0] should be 999: %.900s", strings.Join(tt.Texts(), " "))
	}
	// Old archived chart MUST display archive snapshot badge and keep its frozen value (12), NOT 999.
	if !tt.HasText("归档快照 · VM 代次 1（只读）") {
		t.Fatalf("archived chart missing read-only archive snapshot badge: %.1000s", strings.Join(tt.Texts(), " "))
	}
	clickCard(t, tt, "下一个数据点")
	if !tt.HasText("周一 · 访问 12 次") {
		t.Fatalf("archived chart lost frozen snapshot data (12): %.1000s", strings.Join(tt.Texts(), " "))
	}
	if tt.HasText("周一 · 访问 999 次") {
		t.Fatal("archived chart accidentally read newly defined live VM variable visits!")
	}
}

func TestArchiveReplayBoundedRecordsCap(t *testing.T) {
	root := t.TempDir()
	proj := filepath.Join(root, "proj")
	layoutPath := filepath.Join(root, "state", "layout.json")
	a, err := newWorkspace(proj, layoutPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	tt := ui.NewTester(a.view, 1100, 760)
	t.Cleanup(tt.Close)
	tt.Advance(200 * time.Millisecond)

	p := a.active()
	// Run 1 real line so the session has a live VM to archive, then append 65 synthetic rows.
	runLine(t, tt, p, `const base = 1; base`)
	for i := 1; i <= 65; i++ {
		p.beforeTail(&row{id: 1000 + i, kind: "log", caption: "日志", text: fmt.Sprintf("bounded-log-%02d", i)})
	}
	tt.Advance(150 * time.Millisecond)

	if err := a.archiveSheet(p.id); err != nil {
		t.Fatalf("archiveSheet: %v", err)
	}
	if err := a.reopenArchivedSheet(p.id, nil); err != nil {
		t.Fatalf("reopenArchivedSheet: %v", err)
	}
	tt.Advance(250 * time.Millisecond)

	// Reopened rows must be strictly bounded to maxArchivedReplayRows + recovery/prompt overhead.
	if got := len(p.rows.Peek()); got > maxArchivedReplayRows+8 {
		t.Fatalf("reopened archive rows exceeded bounded cap: got=%d maxReplay=%d", got, maxArchivedReplayRows)
	}
	// Archived normal logs must NOT be falsely labeled as background ("后台") logs.
	if tt.HasExactText("后台") {
		t.Fatalf("normal archived logs were falsely tagged as background logs: %.900s", strings.Join(tt.Texts(), " "))
	}
	p.list.ScrollTo(0, style.Start)
	tt.Advance(200 * time.Millisecond)
	if !tt.HasText(fmt.Sprintf("已按上限展示最近 %d 条历史记录", maxArchivedReplayRows)) {
		t.Fatalf("missing bounded replay notice: %.900s", strings.Join(tt.Texts(), " "))
	}
}

func TestArchiveReplayDiskRestartReconstructsReadOnlyHistory(t *testing.T) {
	root := t.TempDir()
	proj := filepath.Join(root, "proj")
	layoutPath := filepath.Join(root, "state", "layout.json")

	a1, err := newWorkspace(proj, layoutPath)
	if err != nil {
		t.Fatal(err)
	}
	tt1 := ui.NewTester(a1.view, 1100, 760)
	tt1.Advance(200 * time.Millisecond)
	w1 := a1.active()
	w1ID := w1.id

	runLine(t, tt1, w1, `globalThis.diskReplaySideEffect = true; const persistedNum = 77; persistedNum`)
	w1.draft.Set(`await ask_view({ title: "落盘表单", view: { type: "submit", id: "ok", label: "落盘提交" } })`)
	a1.submit(w1)
	awaitUI(t, tt1, w1, func() bool { return w1.waiting.Peek() != nil && w1.waiting.Peek().viewPrompt != nil })
	clickCard(t, tt1, "落盘提交")
	awaitUI(t, tt1, w1, func() bool { return w1.run.Peek() == nil })
	tt1.Advance(200 * time.Millisecond)

	if err := a1.archiveSheet(w1ID); err != nil {
		t.Fatalf("archiveSheet: %v", err)
	}
	a1.close()
	tt1.Close()

	// Clear in-memory replay cache to simulate a brand-new process reading strictly from disk.
	clearArchivedReplayRows(w1ID)

	a2, err := newWorkspace(proj, layoutPath)
	if err != nil {
		t.Fatalf("reopen workspace: %v", err)
	}
	t.Cleanup(a2.close)
	tt2 := ui.NewTester(a2.view, 1100, 760)
	t.Cleanup(tt2.Close)
	tt2.Advance(250 * time.Millisecond)

	if err := a2.reopenArchivedSheet(w1ID, nil); err != nil {
		t.Fatalf("reopenArchivedSheet after restart: %v", err)
	}
	tt2.Advance(300 * time.Millisecond)
	reopened := a2.sheetByID(w1ID)
	if reopened == nil {
		t.Fatal("missing reopened sheet")
	}

	// Historical JS must NOT have executed on reopen.
	runLine(t, tt2, reopened, `typeof diskReplaySideEffect`)
	if !tt2.HasText("undefined") {
		t.Fatalf("disk reopen executed historical JS: %.900s", strings.Join(tt2.Texts(), " "))
	}
	// Reconstructed form from disk history must be read-only with NO active submit button.
	if !tt2.HasText("历史表单") || tt2.HasExactText("落盘提交") {
		t.Fatalf("expected read-only reconstructed form from disk history: %.1000s", strings.Join(tt2.Texts(), " "))
	}
}
