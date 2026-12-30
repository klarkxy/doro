package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/doro/internal/cli"
	"github.com/klarkxy/doro/internal/host"
)

func TestAutoTitleAndManualProtection(t *testing.T) {
	a, tt := fixture(t)
	p := a.active()
	if p.title.Peek() != "窗口 1" || p.titleSource != titleDefault {
		t.Fatalf("initial title=%q source=%q", p.title.Peek(), p.titleSource)
	}

	// Empty comments and punctuation-only inputs must not lock or overwrite default title.
	runLine(t, tt, p, "//")
	runLine(t, tt, p, ";;;")
	if p.title.Peek() != "窗口 1" || p.titleSource != titleDefault {
		t.Fatalf("non-meaningful input changed title=%q source=%q", p.title.Peek(), p.titleSource)
	}

	// First meaningful input generates an initial title (with control chars stripped).
	runLine(t, tt, p, "// 分析 Q4 营收增长\nconst q4 = 120")
	if p.title.Peek() != "分析 Q4 营收增长" || p.titleSource != titleAuto {
		t.Fatalf("auto title=%q source=%q", p.title.Peek(), p.titleSource)
	}

	// Later submissions must not overwrite an already auto-titled window.
	runLine(t, tt, p, "const later = 999")
	if p.title.Peek() != "分析 Q4 营收增长" {
		t.Fatalf("later input overwrote auto title: %q", p.title.Peek())
	}

	// Manual rename via dialog permanently protects the title.
	if err := tt.Click("重命名窗口"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(200 * time.Millisecond)
	a.renameInput.Set("  核心财务排查\x1b[31m  ")
	tt.Frame()
	if err := tt.Click("保存标题"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(200 * time.Millisecond)
	if p.title.Peek() != "核心财务排查" || p.titleSource != titleManual {
		t.Fatalf("manual title=%q source=%q", p.title.Peek(), p.titleSource)
	}

	// Even if a fresh window is manually renamed BEFORE its first submission,
	// its first meaningful input must NEVER overwrite the manual title.
	tt.Key(ui.Cmd, ui.KeyN)
	tt.Advance(200 * time.Millisecond)
	p2 := a.active()
	if err := a.renameSheet(p2.id, "自定义固定标题"); err != nil {
		t.Fatal(err)
	}
	runLine(t, tt, p2, "const shouldNotOverwrite = 1")
	if p2.title.Peek() != "自定义固定标题" || p2.titleSource != titleManual {
		t.Fatalf("first input overwrote manual title: %q (%q)", p2.title.Peek(), p2.titleSource)
	}
}

func TestMultiProjectNavigationAndDuplicateBasenames(t *testing.T) {
	root := t.TempDir()
	projA := filepath.Join(root, "team-a", "app")
	projB := filepath.Join(root, "team-b", "app")
	if err := os.MkdirAll(projA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(projB, 0o755); err != nil {
		t.Fatal(err)
	}

	a, err := newWorkspace(projA, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	tt := ui.NewTester(a.view, 1180, 760)
	t.Cleanup(tt.Close)
	tt.Advance(300 * time.Millisecond)

	// Single project shows concise basename.
	if got := a.projectLabel(a.projects.Peek()[0].ID); got != "app" {
		t.Fatalf("single project label=%q want app", got)
	}

	// Add second project with identical basename via UI dialog.
	if err := tt.Click("添加项目"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(200 * time.Millisecond)
	a.addProjectInput.Set(projB)
	tt.Frame()
	if err := tt.Click("添加项目"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(250 * time.Millisecond)

	if len(a.projects.Peek()) != 2 {
		t.Fatalf("projects=%d want 2", len(a.projects.Peek()))
	}
	// Adding the same canonical path again must deduplicate.
	if _, err := a.addProject(projB); err != nil {
		t.Fatal(err)
	}
	if len(a.projects.Peek()) != 2 {
		t.Fatalf("duplicate project added: %d", len(a.projects.Peek()))
	}

	labelA := a.projectLabel(projectIDForDir(projA))
	labelB := a.projectLabel(projectIDForDir(projB))
	if labelA == labelB || !strings.Contains(labelA, "team-a") || !strings.Contains(labelB, "team-b") {
		t.Fatalf("duplicate basenames not disambiguated: A=%q B=%q", labelA, labelB)
	}

	// Create a window under projB and verify isolation & project assignment.
	if err := a.addSheetInProject(projectIDForDir(projB)); err != nil {
		t.Fatal(err)
	}
	tt.Advance(200 * time.Millisecond)
	winB := a.active()
	if winB.projectID != projectIDForDir(projB) || normalizedPathKey(winB.cwd.Peek()) != normalizedPathKey(projB) {
		t.Fatalf("winB project=%q cwd=%q", winB.projectID, winB.cwd.Peek())
	}

	// Removing a project while one of its windows is running must be rejected.
	tt.Type("await sleep(30000)")
	tt.Key(ui.Cmd, ui.KeyEnter)
	waitExecuting(t, winB)
	if err := a.removeProject(projectIDForDir(projB)); err == nil {
		t.Fatal("removed project with running window")
	}
	winB.stop()
	waitIdle(t, tt, winB)

	// Once idle, removing projB succeeds and revokes it from authorized projects.
	if err := a.removeProject(projectIDForDir(projB)); err != nil {
		t.Fatal(err)
	}
	if len(a.projects.Peek()) != 1 {
		t.Fatalf("expected 1 project after removal, got %d", len(a.projects.Peek()))
	}
}

func TestSearchWithinProjectAndCrossProjectAuthorizedScope(t *testing.T) {
	root := t.TempDir()
	projA := filepath.Join(root, "alpha")
	projB := filepath.Join(root, "beta")
	projUnauthorized := filepath.Join(root, "unauthorized")
	for _, d := range []string{projA, projB, projUnauthorized} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stateDir := filepath.Join(root, "state")
	layoutPath := filepath.Join(stateDir, "layout.json")

	a, err := newWorkspace(projA, layoutPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	tt := ui.NewTester(a.view, 1180, 760)
	t.Cleanup(tt.Close)
	tt.Advance(300 * time.Millisecond)

	winA := a.active()
	if err := a.renameSheet(winA.id, "账单核对 Alpha"); err != nil {
		t.Fatal(err)
	}
	runLine(t, tt, winA, "const invoiceNeedle = 'INV-ALPHA'")

	// Seed an unauthorized project's archive directly in the disk FileArchiveStore.
	unauthBoundary := defaultBoundaryForDir(projUnauthorized)
	_, err = a.archiveStore.Save(context.Background(), host.PersistedSession{
		SessionID: "sess_unauth",
		Key:       host.SessionKey{Namespace: unauthBoundary.namespace(), Name: "win_secret"},
		CWD:       projUnauthorized,
		History:   []host.TurnRecord{{Turn: 1, Code: "const invoiceNeedle = 'SECRET-UNAUTH'"}},
		Archive:   host.ArchiveRecord{ArchivedAt: time.Now(), Reason: host.ArchiveReasonManual},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Add authorized Project B and create a window with matching keyword.
	pB, err := a.addProject(projB)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.addSheetInProject(pB.ID); err != nil {
		t.Fatal(err)
	}
	tt.Advance(200 * time.Millisecond)
	winB := a.active()
	if err := a.renameSheet(winB.id, "账单核对 Beta"); err != nil {
		t.Fatal(err)
	}
	runLine(t, tt, winB, "const invoiceNeedle = 'INV-BETA'")

	// Within-project search (selected project is beta) only matches winB.
	a.searchScope.Set(searchScopeProject)
	a.searchQuery.Set("账单核对")
	tt.Frame()
	hits := a.searchWindows("账单核对", searchScopeProject)
	if len(hits) != 1 || hits[0].WindowID != winB.id {
		t.Fatalf("project-scoped hits=%+v want only winB", hits)
	}

	// Cross-project search matches both authorized projects, shows source labels,
	// and never returns the unauthorized project's archive.
	a.searchScope.Set(searchScopeAll)
	tt.Advance(300 * time.Millisecond)
	allHits := a.searchWindows("账单核对", searchScopeAll)
	if len(allHits) != 2 {
		t.Fatalf("cross-project hits=%+v want 2", allHits)
	}
	if !tt.HasText("来源:alpha") || !tt.HasText("来源:beta") {
		t.Fatalf("missing source project labels in search UI: %v", tt.Texts())
	}
	capture(t, tt, "nav-cross-project-search")
	for _, h := range a.searchWindows("SECRET-UNAUTH", searchScopeAll) {
		t.Fatalf("unauthorized session leaked into search: %+v", h)
	}

	// Removing Project B revokes it from cross-project search immediately.
	if err := a.removeProject(pB.ID); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	afterRemoval := a.searchWindows("账单核对", searchScopeAll)
	if len(afterRemoval) != 1 || afterRemoval[0].WindowID != winA.id {
		t.Fatalf("removed project still appeared in search: %+v", afterRemoval)
	}
}

func TestStableWindowIDBindingAcrossFilterRenameReorder(t *testing.T) {
	a, tt := fixture(t)
	w1 := a.active()
	if err := a.renameSheet(w1.id, "任务一"); err != nil {
		t.Fatal(err)
	}

	// Start background execution in w1, then open w2 and w3.
	tt.Type("await sleep(60); 7770 + 7")
	tt.Key(ui.Cmd, ui.KeyEnter)
	tt.Key(ui.Cmd, ui.KeyN)
	tt.Advance(150 * time.Millisecond)
	w2 := a.active()
	if err := a.renameSheet(w2.id, "活跃窗口"); err != nil {
		t.Fatal(err)
	}
	tt.Key(ui.Cmd, ui.KeyN)
	tt.Advance(150 * time.Millisecond)
	w3 := a.active()
	if err := a.renameSheet(w3.id, "同名标题"); err != nil {
		t.Fatal(err)
	}
	a.selectWindow(w2.id)
	tt.Frame()

	// Wait for w1 to complete in background; w1 must gain unread state.
	waitIdle(t, tt, w1)
	if w1.unread.Peek() == 0 {
		t.Fatal("expected unread count on background window w1")
	}
	if w2.unread.Peek() != 0 {
		t.Fatalf("active window w2 unexpectedly marked unread=%d", w2.unread.Peek())
	}

	// Rename w1 to the EXACT same title as w3 and reorder sheets slice.
	if err := a.renameSheet(w1.id, "同名标题"); err != nil {
		t.Fatal(err)
	}
	a.sheets.Set([]*sheet{w3, w2, w1})
	// Apply a search filter that HIDES the currently active window w2.
	a.searchQuery.Set("同名标题")
	tt.Frame()

	// Active window must remain w2 (no panic, no accidental switch).
	if a.active() != w2 {
		t.Fatalf("filter changed active window to %s", a.active().id)
	}
	// w1 still owns its unread badge even after rename, reorder, and filter.
	if w1.unread.Peek() == 0 || w3.unread.Peek() != 0 {
		t.Fatalf("unread state drifted: w1=%d w3=%d", w1.unread.Peek(), w3.unread.Peek())
	}
	if !tt.HasText("未读") {
		t.Fatalf("missing unread indicator in filtered sidebar: %v", tt.Texts())
	}

	// Selecting w1 by stable ID clears ONLY w1's unread and shows w1's result 7777.
	a.selectWindow(w1.id)
	tt.Advance(200 * time.Millisecond)
	if a.active() != w1 || w1.unread.Peek() != 0 || !tt.HasExactText("7777") {
		t.Fatalf("stable selection failed: active=%s unread=%d texts=%v", a.active().id, w1.unread.Peek(), tt.Texts())
	}
}

func TestWindowIsolationSameVarNamesAndBackgroundRun(t *testing.T) {
	a, tt := agentFixture(t, "mock", mockAgent())
	w1 := a.active()
	switchMode(t, tt, w1, false)
	runLine(t, tt, w1, "const shared = 100")
	// Add long log and set both JS and AI drafts on w1 before scrolling away.
	runLine(t, tt, w1, `console.log(Array.from({length:160},(_,i)=>'w1-line-'+i).join("\n"))`)
	tt.Type("shared + 1")
	switchMode(t, tt, w1, true)
	tt.Type("请总结窗口一")
	tt.Frame()
	w1.list.ScrollBy(-800)
	tt.Frame()
	if w1.list.AtEnd() {
		t.Fatal("w1 did not scroll away from end")
	}
	var w1Log string
	for _, r := range w1.rows.Peek() {
		if r.kind == "log" {
			w1Log = r.text
		}
	}
	w1Before, ok := tt.Find(w1Log)
	if !ok {
		t.Fatal("missing scrolled w1 log bounds")
	}

	// Open w2 with identical JS variable name `shared`.
	tt.Key(ui.Cmd, ui.KeyN)
	tt.Advance(250 * time.Millisecond)
	w2 := a.active()
	switchMode(t, tt, w2, false)
	runLine(t, tt, w2, "const shared = 200")
	tt.Type("shared + 2")
	switchMode(t, tt, w2, true)
	tt.Type("请总结窗口二")

	// Switch back to w1: scroll position, both AI/JS drafts, and variable value stay intact.
	a.selectWindow(w1.id)
	tt.Advance(250 * time.Millisecond)
	if w1.draft.String() != "请总结窗口一" || w1.alternate.String() != "shared + 1" {
		t.Fatalf("w1 drafts corrupted: ai=%q js=%q", w1.draft.String(), w1.alternate.String())
	}
	w1After, ok := tt.Find(w1Log)
	if !ok || w1After.Y != w1Before.Y {
		t.Fatalf("w1 scroll moved from %v to %v", w1Before.Y, w1After.Y)
	}

	// Start a background run in w1 (asking tool permission) and switch away to w2.
	// Switching must NEVER implicitly cancel w1's execution.
	tt.Key(ui.Cmd, ui.KeyEnter)
	awaitUI(t, tt, w1, func() bool { return w1.waiting.Peek() != nil })
	a.selectWindow(w2.id)
	tt.Advance(250 * time.Millisecond)

	if w1.run.Peek() == nil || w1.waiting.Peek() == nil {
		t.Fatal("switching away canceled w1 background execution or cleared pending prompt")
	}
	if !tt.HasText("待答") {
		t.Fatalf("sidebar missing pending prompt indicator for w1: %v", tt.Texts())
	}
	// Meanwhile w2 still has its own independent drafts and `shared === 200`.
	if w2.draft.String() != "请总结窗口二" || w2.alternate.String() != "shared + 2" {
		t.Fatalf("w2 drafts corrupted: ai=%q js=%q", w2.draft.String(), w2.alternate.String())
	}
	switchMode(t, tt, w2, false)
	tt.Key(ui.Cmd, ui.KeyEnter)
	waitIdle(t, tt, w2)
	if !tt.HasExactText("202") {
		t.Fatalf("w2 shared variable polluted: %v", tt.Texts())
	}

	// Switch back to w1, deny permission so turn finishes cleanly, and verify JS draft + shared === 100.
	a.selectWindow(w1.id)
	tt.Advance(250 * time.Millisecond)
	if err := tt.Click("拒绝"); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, tt, w1)
	switchMode(t, tt, w1, false)
	if w1.draft.String() != "shared + 1" {
		t.Fatalf("w1 JS draft lost after AI turn & switch: %q", w1.draft.String())
	}
	tt.Key(ui.Cmd, ui.KeyEnter)
	waitIdle(t, tt, w1)
	if !tt.HasExactText("101") {
		t.Fatalf("w1 shared variable polluted: %v", tt.Texts())
	}
}

func TestReopenHotArchivedClosedAndSelectiveRestoreNoReplay(t *testing.T) {
	root := t.TempDir()
	proj := filepath.Join(root, "project")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	layoutPath := filepath.Join(root, "state", "layout.json")

	a, err := newWorkspace(proj, layoutPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	tt := ui.NewTester(a.view, 1180, 780)
	t.Cleanup(tt.Close)
	tt.Advance(300 * time.Millisecond)

	// Window 1 (to be archived): mix of restorable const/let and non-restorable function.
	w1 := a.active()
	if err := a.renameSheet(w1.id, "可归档会话"); err != nil {
		t.Fatal(err)
	}
	runLine(t, tt, w1, `const keepMe = {n: 42}; let skipMe = "unchosen"; let replayMarker = 1; const unserializableFn = () => 99; keepMe.n`)

	// Window 2 (stays HOT).
	tt.Key(ui.Cmd, ui.KeyN)
	tt.Advance(200 * time.Millisecond)
	w2 := a.active()
	if err := a.renameSheet(w2.id, "仍热会话"); err != nil {
		t.Fatal(err)
	}
	runLine(t, tt, w2, `const stillHot = "live-vm-ok"`)
	hotGen := w2.generation.Peek()

	// Window 3 (to be CLOSED permanently).
	tt.Key(ui.Cmd, ui.KeyN)
	tt.Advance(200 * time.Millisecond)
	w3 := a.active()
	if err := a.renameSheet(w3.id, "将关闭会话"); err != nil {
		t.Fatal(err)
	}
	runLine(t, tt, w3, `const goneVar = 123`)
	if err := a.closeSheet(w3.id); err != nil {
		t.Fatal(err)
	}

	// Archive Window 1.
	if err := a.archiveSheet(w1.id); err != nil {
		t.Fatal(err)
	}
	tt.Advance(200 * time.Millisecond)

	// Verify explicit HOT / ARCHIVED / CLOSED state distinction.
	if w2.state.Peek() != stateHot || w1.state.Peek() != stateArchived || w3.state.Peek() != stateClosed {
		t.Fatalf("states: w1=%s w2=%s w3=%s", w1.state.Peek(), w2.state.Peek(), w3.state.Peek())
	}

	// Re-selecting HOT w2 keeps the exact live VM (no new VM generation) and
	// computes a derived value never seen in earlier input/output.
	a.selectWindow(w2.id)
	tt.Advance(200 * time.Millisecond)
	if w2.generation.Peek() != hotGen {
		t.Fatalf("hot window created new VM: gen %d -> %d", hotGen, w2.generation.Peek())
	}
	runLine(t, tt, w2, `stillHot + "-verified-" + (40 + 2)`)
	if !tt.HasText("live-vm-ok-verified-42") {
		t.Fatalf("hot window lost live binding: %v", tt.Texts())
	}

	// Selecting CLOSED w3 shows explicit closed view and creates a brand-new window on reopen.
	a.selectWindow(w3.id)
	tt.Advance(200 * time.Millisecond)
	if !tt.HasText("已关闭窗口") || !tt.HasText("没有可恢复的变量绑定") {
		t.Fatalf("missing closed view notice: %v", tt.Texts())
	}
	beforeCount := len(a.sheets.Peek())
	if err := tt.Click("在同项目新建窗口"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(200 * time.Millisecond)
	if len(a.sheets.Peek()) != beforeCount+1 || a.active().id == w3.id {
		t.Fatal("reopening closed session did not open a fresh window")
	}

	// Selecting ARCHIVED w1 shows new-VM notice, restorable bindings, and skipped bindings with reason.
	a.selectWindow(w1.id)
	tt.Advance(250 * time.Millisecond)
	if !tt.HasText("已归档窗口") || !tt.HasText("不会重放任何历史代码") || !tt.HasText("跳过的绑定") || !tt.HasText("unserializableFn") {
		t.Fatalf("archived view missing recovery details: %v", tt.Texts())
	}
	capture(t, tt, "nav-archive-recovery")
	rec := w1.recovery.Peek()
	if rec == nil || rec.selected["keepMe"] == nil || rec.selected["skipMe"] == nil {
		t.Fatalf("unexpected recovery state: %+v", rec)
	}

	// Check ONLY `keepMe` and reopen into a new VM.
	rec.selected["keepMe"].Set(true)
	tt.Frame()
	if err := tt.Click("重新打开（创建新 VM）"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(300 * time.Millisecond)

	if w1.state.Peek() != stateHot || w1.generation.Peek() < 2 {
		t.Fatalf("reopened archived window state=%s gen=%d", w1.state.Peek(), w1.generation.Peek())
	}
	// Verify ONLY user-selected `keepMe` was restored, while `skipMe`, `replayMarker`,
	// and `unserializableFn` do NOT exist (confirming NO historical code was replayed).
	runLine(t, tt, w1, `JSON.stringify({keep: keepMe.n, skip: typeof skipMe, replay: typeof replayMarker, fn: typeof unserializableFn})`)
	if !tt.HasText(`{"keep":42,"skip":"undefined","replay":"undefined","fn":"undefined"}`) {
		t.Fatalf("selective restore / no-replay check failed: %v", tt.Texts())
	}

	// Verify inline recovery banner can restore an additional binding on demand
	// and immediately re-renders the restored checkmark.
	liveRec := w1.recovery.Peek()
	if liveRec == nil || liveRec.selected["skipMe"] == nil {
		t.Fatalf("missing inline recovery banner state: %+v", liveRec)
	}
	liveRec.selected["skipMe"].Set(true)
	tt.Frame()
	if err := tt.Click("恢复所选变量"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(150 * time.Millisecond)
	if !tt.HasText("✓ skipMe") {
		t.Fatalf("inline recovery banner did not re-render restored checkmark: %v", tt.Texts())
	}
	runLine(t, tt, w1, `skipMe`)
	if !tt.HasText("unchosen") {
		t.Fatalf("inline restored binding missing: %v", tt.Texts())
	}
}

func TestRestartDuplicateBasenamesAndCapabilityBoundaryChange(t *testing.T) {
	root := t.TempDir()
	projAlpha := filepath.Join(root, "alpha", "repo")
	projBeta := filepath.Join(root, "beta", "repo")
	subDir := filepath.Join(projAlpha, "sub")
	for _, d := range []string{projAlpha, projBeta, subDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	layoutPath := filepath.Join(root, "state", "layout.json")

	wideBoundary := capabilityBoundary{
		Version:        archiveScopeVersion,
		PrimaryWorkDir: projAlpha,
		WorkDirs:       []string{projAlpha},
		Capabilities:   []string{"fs", "exec"},
		TrustMode:      true,
		ConfineWorkDir: false,
	}

	// --- Run 1: create two same-basename projects, populate variables, rename manually, shut down ---
	app1, err := workspaceWithOptions(projAlpha, layoutPath, standalone, workspaceOptions{Boundary: &wideBoundary})
	if err != nil {
		t.Fatal(err)
	}
	tt1 := ui.NewTester(app1.view, 1180, 760)
	tt1.Advance(300 * time.Millisecond)

	wAlpha := app1.active()
	if err := app1.renameSheet(wAlpha.id, "生产排查"); err != nil {
		t.Fatal(err)
	}
	runLine(t, tt1, wAlpha, `const alphaUniqueBinding = "from-alpha"; const origin = "from-alpha"; origin`)
	// Simulate CWD having been inside subDir before shutdown.
	wAlpha.cwd.Set(subDir)
	if wAlpha.mgr != nil {
		_, _ = wAlpha.mgr.UpdateEnvironment(wAlpha.sessionKey, &subDir, nil, nil)
	}

	pBeta, err := app1.addProject(projBeta)
	if err != nil {
		t.Fatal(err)
	}
	if err := app1.addSheetInProject(pBeta.ID); err != nil {
		t.Fatal(err)
	}
	tt1.Advance(200 * time.Millisecond)
	wBeta := app1.active()
	runLine(t, tt1, wBeta, `const origin = "from-beta"; origin`)

	// Graceful app close archives idle hot windows and writes workspace.json.
	app1.close()
	tt1.Close()

	// Remove subDir before restart to verify CWD fallback notice on reopen.
	if err := os.Remove(subDir); err != nil {
		t.Fatal(err)
	}

	// --- Run 2: restart under SAME capability boundary ---
	app2, err := workspaceWithOptions(projAlpha, layoutPath, standalone, workspaceOptions{Boundary: &wideBoundary})
	if err != nil {
		t.Fatal(err)
	}
	tt2 := ui.NewTester(app2.view, 1180, 760)
	tt2.Advance(300 * time.Millisecond)

	if len(app2.projects.Peek()) != 2 {
		t.Fatalf("restart lost projects: %d", len(app2.projects.Peek()))
	}
	rAlpha := app2.sheetByID(wAlpha.id)
	rBeta := app2.sheetByID(wBeta.id)
	if rAlpha == nil || rBeta == nil {
		t.Fatalf("restart lost windows: alpha=%v beta=%v", rAlpha, rBeta)
	}
	if rAlpha.state.Peek() != stateArchived || rBeta.state.Peek() != stateArchived {
		t.Fatalf("expected archived after restart: alpha=%s beta=%s", rAlpha.state.Peek(), rBeta.state.Peek())
	}
	if rAlpha.title.Peek() != "生产排查" || rAlpha.titleSource != titleManual {
		t.Fatalf("manual title lock lost across restart: %q (%q)", rAlpha.title.Peek(), rAlpha.titleSource)
	}
	// Under the same boundary, the unique archived binding name IS searchable.
	if hits := app2.searchWindows("alphaUniqueBinding", searchScopeAll); len(hits) != 1 || hits[0].WindowID != rAlpha.id {
		t.Fatalf("compatible archived binding not searchable: %+v", hits)
	}

	// Reopen both same-basename project windows and verify zero archive collision + CWD fallback!
	if err := app2.reopenArchivedSheet(rAlpha.id, []string{"origin"}); err != nil {
		t.Fatal(err)
	}
	tt2.Advance(250 * time.Millisecond)
	if normalizedPathKey(rAlpha.cwd.Peek()) != normalizedPathKey(projAlpha) {
		t.Fatalf("missing CWD fallback: got %q want %q", rAlpha.cwd.Peek(), projAlpha)
	}
	if !tt2.HasText("已退回项目根目录") {
		t.Fatalf("missing CWD fallback notice: %v", tt2.Texts())
	}
	runLine(t, tt2, rAlpha, "origin")
	if !tt2.HasText("from-alpha") {
		t.Fatalf("alpha archive polluted: %v", tt2.Texts())
	}
	// Manual title must STILL be protected after restart + reopen + new input.
	if rAlpha.title.Peek() != "生产排查" {
		t.Fatalf("manual title overwritten after restart: %q", rAlpha.title.Peek())
	}

	if err := app2.reopenArchivedSheet(rBeta.id, []string{"origin"}); err != nil {
		t.Fatal(err)
	}
	tt2.Advance(250 * time.Millisecond)
	runLine(t, tt2, rBeta, `origin + "-verified-" + (40 + 2)`)
	if !tt2.HasText("from-beta-verified-42") {
		t.Fatalf("beta archive polluted: %v", tt2.Texts())
	}
	app2.close()
	tt2.Close()

	// --- Run 3: restart with CHANGED (narrower) capability boundary ---
	narrowBoundary := capabilityBoundary{
		Version:        archiveScopeVersion,
		PrimaryWorkDir: projAlpha,
		WorkDirs:       []string{projAlpha},
		Capabilities:   []string{"fs:read"},
		TrustMode:      false,
		ConfineWorkDir: true,
	}
	app3, err := workspaceWithOptions(projAlpha, layoutPath, standalone, workspaceOptions{Boundary: &narrowBoundary})
	if err != nil {
		t.Fatal(err)
	}
	tt3 := ui.NewTester(app3.view, 1180, 760)
	tt3.Advance(300 * time.Millisecond)

	bAlpha := app3.sheetByID(wAlpha.id)
	if bAlpha == nil || !bAlpha.boundaryChanged.Peek() {
		t.Fatalf("expected boundaryChanged=true for alpha window under narrower boundary")
	}
	app3.selectWindow(bAlpha.id)
	tt3.Advance(200 * time.Millisecond)
	if !tt3.HasText("能力边界已变更") {
		t.Fatalf("missing capability boundary change notice in UI: %v", tt3.Texts())
	}
	if rec := bAlpha.recovery.Peek(); rec == nil || len(rec.restorable) != 0 {
		t.Fatalf("mismatched boundary exposed restorable bindings: %+v", rec)
	}
	if err := app3.reopenArchivedSheet(bAlpha.id, []string{"origin"}); err == nil {
		t.Fatal("bypassed capability boundary check on reopen")
	}
	// Search must NOT leak old-boundary archived binding names or history.
	if hits := app3.searchWindows("alphaUniqueBinding", searchScopeAll); len(hits) != 0 {
		t.Fatalf("old-boundary archived binding leaked into search: %+v", hits)
	}
	if hits := app3.searchWindows("from-alpha", searchScopeAll); len(hits) != 0 {
		t.Fatalf("old-boundary archived history leaked into search: %+v", hits)
	}
	app3.close()
	tt3.Close()

	// --- Run 4: reverting to original capability boundary recovers original archive cleanly ---
	app4, err := workspaceWithOptions(projAlpha, layoutPath, standalone, workspaceOptions{Boundary: &wideBoundary})
	if err != nil {
		t.Fatal(err)
	}
	defer app4.close()
	tt4 := ui.NewTester(app4.view, 1180, 760)
	defer tt4.Close()
	tt4.Advance(300 * time.Millisecond)

	revAlpha := app4.sheetByID(wAlpha.id)
	if revAlpha == nil || revAlpha.boundaryChanged.Peek() {
		t.Fatalf("reverting boundary did not restore compatibility: %+v", revAlpha)
	}
	if err := app4.reopenArchivedSheet(revAlpha.id, []string{"origin"}); err != nil {
		t.Fatalf("reopen after reverting boundary failed: %v", err)
	}
	tt4.Advance(250 * time.Millisecond)
	runLine(t, tt4, revAlpha, "origin")
	if !tt4.HasText("from-alpha") {
		t.Fatalf("original archive lost after reverting boundary: %v", tt4.Texts())
	}
}

func TestCapabilityBoundaryFingerprintInvariants(t *testing.T) {
	root := t.TempDir()
	dirA := filepath.Join(root, "a")
	dirB := filepath.Join(root, "b")

	// Equivalent capability/host_caps order must produce identical namespace.
	b1 := capabilityBoundary{PrimaryWorkDir: dirA, WorkDirs: []string{dirA, dirB}, Capabilities: []string{"fs", "exec"}, HostCaps: []string{"fs", "exec", "env"}}
	b2 := capabilityBoundary{PrimaryWorkDir: dirA, WorkDirs: []string{dirB, dirA}, Capabilities: []string{"exec", "fs", "fs"}, HostCaps: []string{"env", "exec", "fs", "fs"}}
	if b1.namespace() != b2.namespace() {
		t.Fatalf("order-equivalent boundaries differed: %s vs %s", b1.namespace(), b2.namespace())
	}

	// Swapping PrimaryWorkDir must produce distinct namespace.
	bPrimarySwap := capabilityBoundary{PrimaryWorkDir: dirB, WorkDirs: []string{dirB, dirA}, Capabilities: []string{"fs", "exec"}, HostCaps: []string{"fs", "exec", "env"}}
	if b1.namespace() == bPrimarySwap.namespace() {
		t.Fatal("different PrimaryWorkDir produced identical namespace")
	}

	// Changing TrustMode, ConfineWorkDir, HostCaps, GuardrailsHash, ModulesDir, or MCPDigest must isolate namespace.
	variants := []capabilityBoundary{
		{PrimaryWorkDir: dirA, WorkDirs: []string{dirA, dirB}, Capabilities: []string{"fs", "exec"}, HostCaps: []string{"fs", "exec", "env"}, TrustMode: true},
		{PrimaryWorkDir: dirA, WorkDirs: []string{dirA, dirB}, Capabilities: []string{"fs", "exec"}, HostCaps: []string{"fs", "exec", "env"}, ConfineWorkDir: true},
		{PrimaryWorkDir: dirA, WorkDirs: []string{dirA, dirB}, Capabilities: []string{"fs", "exec"}, HostCaps: []string{"fs:read"}},
		{PrimaryWorkDir: dirA, WorkDirs: []string{dirA, dirB}, Capabilities: []string{"fs", "exec"}, HostCaps: []string{"fs", "exec", "env"}, GuardrailsHash: "g1"},
		{PrimaryWorkDir: dirA, WorkDirs: []string{dirA, dirB}, Capabilities: []string{"fs", "exec"}, HostCaps: []string{"fs", "exec", "env"}, ModulesDir: dirB},
		{PrimaryWorkDir: dirA, WorkDirs: []string{dirA, dirB}, Capabilities: []string{"fs", "exec"}, HostCaps: []string{"fs", "exec", "env"}, MCPDigest: "mcp-1"},
	}
	seen := []string{b1.namespace()}
	for i, v := range variants {
		ns := v.namespace()
		if slices.Contains(seen, ns) {
			t.Fatalf("variant %d collided with existing namespace %s", i, ns)
		}
		seen = append(seen, ns)
	}
}

func TestConfiguredBoundaryChangeAndNoSecretCodeInWorkspaceJSON(t *testing.T) {
	root := t.TempDir()
	proj := filepath.Join(root, "proj")
	home := filepath.Join(root, "home")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	layoutPath := filepath.Join(root, "state", "layout.json")

	// Run 1: configured() with a short secret API key that fits inside the 48-byte title limit.
	const shortSecret = "sk-doro-9876"
	envWithSecret := func(app *cli.App) {
		app.Getenv = func(k string) string {
			switch k {
			case "DORO_API_KEY":
				return shortSecret
			case "HOME", "APPDATA", "USERPROFILE", "XDG_CONFIG_HOME":
				return home
			}
			return ""
		}
	}
	cfgPath := filepath.Join(home, "cfg.json")
	if err := os.WriteFile(cfgPath, []byte(`{"protocol":"openai","model":"mock","base_url":"http://127.0.0.1:3425/v1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	app1, err := workspaceWith(proj, layoutPath, configured(envWithSecret, "--config", cfgPath, "--workdir", proj))
	if err != nil {
		t.Fatal(err)
	}
	tt1 := ui.NewTester(app1.view, 1100, 720)
	tt1.Advance(300 * time.Millisecond)
	w1 := app1.active()
	if !w1.boundary.TrustMode {
		t.Fatalf("configured boundary did not inherit CLI TrustMode=true: %+v", w1.boundary)
	}
	switchMode(t, tt1, w1, false)
	runLine(t, tt1, w1, `const token = "`+shortSecret+`"; 42`)
	if strings.Contains(w1.title.Peek(), shortSecret) {
		t.Fatalf("secret leaked into auto-title: %q", w1.title.Peek())
	}
	if hits := app1.searchWindows(shortSecret, searchScopeAll); len(hits) != 0 {
		t.Fatalf("secret matched in search: %+v", hits)
	}
	app1.close()
	tt1.Close()

	// Verify workspace.json never persists the short secret in titles or metadata.
	rawState, err := os.ReadFile(workspaceStatePath(layoutPath))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawState), shortSecret) {
		t.Fatal("secret leaked into workspace.json")
	}

	// Run 2: restart configured() with --confine-workdir (real CLI capability boundary change).
	app2, err := workspaceWith(proj, layoutPath, configured(envWithSecret, "--config", cfgPath, "--workdir", proj, "--confine-workdir"))
	if err != nil {
		t.Fatal(err)
	}
	defer app2.close()
	tt2 := ui.NewTester(app2.view, 1100, 720)
	defer tt2.Close()
	tt2.Advance(300 * time.Millisecond)

	w2 := app2.sheetByID(w1.id)
	if w2 == nil || !w2.boundaryChanged.Peek() {
		t.Fatalf("real configured() boundary change was not detected on restart: %+v", w2)
	}
	if err := app2.reopenArchivedSheet(w2.id, []string{"token"}); err == nil {
		t.Fatal("configured() bypassed capability boundary mismatch on reopen")
	}
}

func TestMargoRegressionSuite(t *testing.T) {
	// 1. Single multibyte CJK rune & OSC sequences in title sanitization must never panic.
	if got := autoTitleFromInput("。", false); got != "" {
		t.Fatalf("single CJK punctuation generated title=%q", got)
	}
	if got := autoTitleFromInput("中", false); got != "中" {
		t.Fatalf("single CJK rune title=%q want 中", got)
	}
	if got := autoTitleFromInput("\x1b]0;osc-payload\x07//", false); got != "" {
		t.Fatalf("OSC-only comment generated title=%q", got)
	}

	// 2. Unicode case-folding length expansion in matchSnippet must never panic.
	if sn := matchSnippet(strings.Repeat("İ", 30)+"targetValue", "targetvalue"); !strings.Contains(sn, "targetValue") {
		t.Fatalf("unicode case-fold snippet failed: %q", sn)
	}

	// 3. Expired/missing disk archive clears stale checkboxes and reports blank session on reopen.
	root := t.TempDir()
	proj := filepath.Join(root, "proj")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	layoutPath := filepath.Join(root, "state", "layout.json")
	a, err := newWorkspace(proj, layoutPath)
	if err != nil {
		t.Fatal(err)
	}
	tt := ui.NewTester(a.view, 1100, 720)
	tt.Advance(250 * time.Millisecond)
	w := a.active()
	runLine(t, tt, w, `const ephemeralVal = 99`)
	if err := a.archiveSheet(w.id); err != nil {
		t.Fatal(err)
	}
	// Delete underlying archive from store to simulate expiration, then re-select
	// the window through normal UI switching to trigger live refresh.
	if err := a.archiveStore.Delete(context.Background(), w.sessionKey); err != nil {
		t.Fatal(err)
	}
	if err := a.addSheet(); err != nil {
		t.Fatal(err)
	}
	a.selectWindow(w.id)
	tt.Frame()
	if rec := w.recovery.Peek(); rec == nil || rec.status != archiveStatusMissing || len(rec.restorable) != 0 {
		t.Fatalf("missing archive still exposed restorable items: %+v", rec)
	}
	if !tt.HasText("归档快照已过期或不存在") {
		t.Fatalf("missing expired-archive notice in UI: %v", tt.Texts())
	}
	if err := a.reopenArchivedSheet(w.id, nil); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("原磁盘归档已过期或不存在") {
		t.Fatalf("expected missing-archive reopen notice: %v", tt.Texts())
	}
	a.close()
	tt.Close()

	// 3b. Unsupported workspace.json version must NOT be overwritten on startup/close.
	badLayout := filepath.Join(root, "unsupported-state", "layout.json")
	badStatePath := workspaceStatePath(badLayout)
	if err := os.MkdirAll(filepath.Dir(badStatePath), 0o700); err != nil {
		t.Fatal(err)
	}
	futureJSON := `{"version":999,"projects":[{"id":"p1","dir":"future"}]}`
	if err := os.WriteFile(badStatePath, []byte(futureJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	roApp, err := newWorkspace(proj, badLayout)
	if err != nil {
		t.Fatal(err)
	}
	roApp.close()
	gotFuture, err := os.ReadFile(badStatePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotFuture) != futureJSON {
		t.Fatalf("unsupported workspace.json was overwritten: %q", string(gotFuture))
	}

	// 4. Two concurrent desktop instances sharing workspace.json preserve each other's projects/windows
	// and never collide on archive keys.
	proj2 := filepath.Join(root, "proj2")
	if err := os.MkdirAll(proj2, 0o755); err != nil {
		t.Fatal(err)
	}
	instA, err := newWorkspace(proj, layoutPath)
	if err != nil {
		t.Fatal(err)
	}
	instB, err := newWorkspace(proj, layoutPath)
	if err != nil {
		instA.close()
		t.Fatal(err)
	}
	if err := instA.addSheet(); err != nil {
		t.Fatal(err)
	}
	idA := instA.active().id
	if _, err := instB.addProject(proj2); err != nil {
		t.Fatal(err)
	}
	if err := instB.addSheetInProject(projectIDForDir(proj2)); err != nil {
		t.Fatal(err)
	}
	idB := instB.active().id
	if idA == idB {
		t.Fatalf("concurrent instances collided on window ID %q", idA)
	}
	instA.close()
	instB.close()

	instC, err := newWorkspace(proj, layoutPath)
	if err != nil {
		t.Fatal(err)
	}
	defer instC.close()
	if instC.sheetByID(idA) == nil || instC.sheetByID(idB) == nil {
		t.Fatalf("concurrent instance merge lost windows: idA=%v idB=%v", instC.sheetByID(idA), instC.sheetByID(idB))
	}
	if instC.projectByID(projectIDForDir(proj2)) == nil {
		t.Fatal("concurrent instance merge lost project2")
	}

	// 5. Reopening a configured window archived in JS mode preserves JS mode & JS draft.
	home := filepath.Join(root, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgApp, err := testAgentWorkspace(proj, home, "mock", mockAgent())
	if err != nil {
		t.Fatal(err)
	}
	defer cfgApp.close()
	ttCfg := ui.NewTester(cfgApp.view, 1100, 720)
	defer ttCfg.Close()
	ttCfg.Advance(250 * time.Millisecond)
	cw := cfgApp.active()
	if cw.win.Doro() == nil || !cw.ai.Peek() {
		t.Fatal("configured window did not start in AI mode with model")
	}
	switchMode(t, ttCfg, cw, false)
	ttCfg.Type("const jsDraft = 123")
	if err := cfgApp.archiveSheet(cw.id); err != nil {
		t.Fatal(err)
	}
	if err := cfgApp.reopenArchivedSheet(cw.id, nil); err != nil {
		t.Fatal(err)
	}
	ttCfg.Advance(200 * time.Millisecond)
	if cw.win.Doro() == nil || cw.ai.Peek() || cw.draft.String() != "const jsDraft = 123" {
		t.Fatalf("reopened JS-mode window corrupted mode/draft: doro=%v ai=%t draft=%q", cw.win.Doro() != nil, cw.ai.Peek(), cw.draft.String())
	}

	// 6. Archived desktop turns populate redacted history for post-restart search
	// without exposing raw code, and concurrent multi-instance reopen/close/rename
	// of the SAME archived window is blocked by an exclusive OS session lease.
	leaseRoot := t.TempDir()
	leaseProj := filepath.Join(leaseRoot, "lease-proj")
	if err := os.MkdirAll(leaseProj, 0o755); err != nil {
		t.Fatal(err)
	}
	leaseLayout := filepath.Join(leaseRoot, "state", "layout.json")
	seedApp, err := newWorkspace(leaseProj, leaseLayout)
	if err != nil {
		t.Fatal(err)
	}
	seedTT := ui.NewTester(seedApp.view, 1100, 720)
	seedTT.Advance(250 * time.Millisecond)
	seedWin := seedApp.active()
	if err := seedApp.renameSheet(seedWin.id, "Lease History Window"); err != nil {
		t.Fatal(err)
	}
	runLine(t, seedTT, seedWin, `"archived-needle-summary-991"`)
	seedID := seedWin.id
	seedApp.close()
	seedTT.Close()

	// Restart into two concurrent instances sharing the same workspace.json & archive dir.
	rA, err := newWorkspace(leaseProj, leaseLayout)
	if err != nil {
		t.Fatal(err)
	}
	defer rA.close()
	rB, err := newWorkspace(leaseProj, leaseLayout)
	if err != nil {
		t.Fatal(err)
	}
	defer rB.close()

	// Post-restart search must match the redacted archived turn history (NOT title).
	histHits := rA.searchWindows("archived-needle-summary-991", searchScopeAll)
	if len(histHits) != 1 || histHits[0].WindowID != seedID || histHits[0].MatchField != "历史" {
		t.Fatalf("post-restart archived history search failed: %+v", histHits)
	}
	origHistCount := len(rA.sheetByID(seedID).archivedHistory)
	if origHistCount == 0 {
		t.Fatal("expected archived history entries after restart")
	}

	// Instance A reopens the archived window and acquires the exclusive session lease.
	if err := rA.reopenArchivedSheet(seedID, nil); err != nil {
		t.Fatalf("rA reopen failed: %v", err)
	}
	// Instance B must be blocked from reopening, renaming, or closing the same live session.
	if err := rB.reopenArchivedSheet(seedID, nil); !errors.Is(err, errSessionLocked) {
		t.Fatalf("rB concurrent reopen err=%v want errSessionLocked", err)
	}
	if err := rB.renameSheet(seedID, "Conflicting Title"); !errors.Is(err, errSessionLocked) {
		t.Fatalf("rB concurrent rename err=%v want errSessionLocked", err)
	}
	if err := rB.closeSheet(seedID); !errors.Is(err, errSessionLocked) {
		t.Fatalf("rB concurrent close err=%v want errSessionLocked", err)
	}

	// Once Instance A archives the window and releases the lease, history must NOT
	// duplicate across reopen+re-archive, and Instance B can reopen it.
	if err := rA.archiveSheet(seedID); err != nil {
		t.Fatalf("rA archive failed: %v", err)
	}
	if gotCount := len(rA.sheetByID(seedID).archivedHistory); gotCount != origHistCount {
		t.Fatalf("reopen+re-archive duplicated history: got %d want %d", gotCount, origHistCount)
	}
	if err := rB.reopenArchivedSheet(seedID, nil); err != nil {
		t.Fatalf("rB reopen after rA release failed: %v", err)
	}
}

func TestDesktopUpgradeLegacyPresetsWorkspaceReopensSafely(t *testing.T) {
	root := t.TempDir()
	projDir := filepath.Join(root, "repo")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	layoutPath := filepath.Join(root, "state", "layout.json")
	statePath := workspaceStatePath(layoutPath)
	cfg := host.DefaultFileArchiveStoreConfig()
	cfg.Dir = archiveStoreDir(layoutPath)
	store, err := host.NewFileArchiveStore(cfg)
	if err != nil {
		t.Fatal(err)
	}

	// Build a genuine pre-upgrade v1 workspace.json with legacy `presets` + `pr` fingerprint.
	legacyCodingBoundary := capabilityBoundary{
		Version:        archiveScopeVersion,
		PrimaryWorkDir: projDir,
		WorkDirs:       []string{projDir},
		LegacyPresets:  []string{"coding"},
		Capabilities:   []string{"exec", "fs", "workspace"},
		TrustMode:      true,
		ConfineWorkDir: false,
	}.normalize()
	legacyCodingFP := legacyCodingBoundary.fingerprint()
	legacyCodingKey := host.SessionKey{Namespace: legacyCodingBoundary.namespace(), Name: "win_legacy_coding"}

	legacyReadOnlyBoundary := capabilityBoundary{
		Version:        archiveScopeVersion,
		PrimaryWorkDir: projDir,
		WorkDirs:       []string{projDir},
		LegacyPresets:  []string{"readonly"},
		Capabilities:   []string{"fs", "workspace"},
		TrustMode:      false,
		ConfineWorkDir: true,
	}.normalize()
	legacyROFP := legacyReadOnlyBoundary.fingerprint()
	legacyROKey := host.SessionKey{Namespace: legacyReadOnlyBoundary.namespace(), Name: "win_legacy_ro"}

	// Also seed a tampered legacy record (wrong fingerprint) to confirm tamper checks stay strict.
	tamperedKey := host.SessionKey{Namespace: legacyCodingBoundary.namespace(), Name: "win_tampered"}

	// Seed real persisted archive snapshots under the legacy `pr` namespace keys.
	seedArchive := func(key host.SessionKey, varName, valJSON string) {
		t.Helper()
		_, err := store.Save(context.Background(), host.PersistedSession{
			Key:          key,
			CWD:          projDir,
			VMGeneration: 1,
			Archive: host.ArchiveRecord{
				Reason:     host.ArchiveReasonManual,
				ArchivedAt: time.Now().UTC(),
				Bindings: []host.BindingSummary{
					{Name: varName, Type: "string", Restorable: true},
				},
				Snapshots: map[string]json.RawMessage{
					varName: json.RawMessage(valJSON),
				},
			},
			History: []host.TurnRecord{{Turn: 1, VMGeneration: 1, ResultSummary: "legacy-turn"}},
		}, nil)
		if err != nil {
			t.Fatalf("seed archive %v: %v", key, err)
		}
	}
	seedArchive(legacyCodingKey, "legacyToken", `"from-pre-upgrade-coding"`)
	seedArchive(legacyROKey, "roVal", `"from-pre-upgrade-readonly"`)
	seedArchive(tamperedKey, "tamperedVal", `"must-not-load"`)

	projID := projectIDForDir(projDir)
	persisted := persistedWorkspaceState{
		Version:         desktopStateVersion,
		Revision:        1,
		NextSeq:         4,
		SelectedProject: projID,
		ActiveWindowID:  "win_legacy_coding",
		Projects: []persistedProject{
			{ID: projID, Dir: projDir, Boundary: legacyCodingBoundary},
		},
		Windows: []persistedWindow{
			{
				ID:                  "win_legacy_coding",
				ProjectID:           projID,
				Title:               "Legacy Coding",
				TitleSource:         titleManual,
				State:               stateArchived,
				SessionKey:          legacyCodingKey,
				Boundary:            legacyCodingBoundary,
				BoundaryFingerprint: legacyCodingFP,
				CWD:                 projDir,
				VMGeneration:        1,
			},
			{
				ID:                  "win_legacy_ro",
				ProjectID:           projID,
				Title:               "Legacy ReadOnly",
				TitleSource:         titleManual,
				State:               stateArchived,
				SessionKey:          legacyROKey,
				Boundary:            legacyReadOnlyBoundary,
				BoundaryFingerprint: legacyROFP,
				CWD:                 projDir,
				VMGeneration:        1,
			},
			{
				ID:                  "win_tampered",
				ProjectID:           projID,
				Title:               "Tampered Legacy",
				TitleSource:         titleManual,
				State:               stateArchived,
				SessionKey:          tamperedKey,
				Boundary:            legacyCodingBoundary,
				BoundaryFingerprint: "000000000000000000000000",
				CWD:                 projDir,
				VMGeneration:        1,
			},
		},
	}
	if err := saveWorkspaceState(statePath, persisted); err != nil {
		t.Fatal(err)
	}

	// 1. Reopen under upgraded equivalent HostCaps boundary (coding == fs,exec,env).
	upgradedCodingBoundary := capabilityBoundary{
		Version:        archiveScopeVersion,
		PrimaryWorkDir: projDir,
		WorkDirs:       []string{projDir},
		HostCaps:       []string{"fs", "exec", "env"},
		Capabilities:   []string{"exec", "fs", "workspace"},
		TrustMode:      true,
		ConfineWorkDir: false,
	}.normalize()

	app1, err := workspaceWithOptions(projDir, layoutPath, standalone, workspaceOptions{Boundary: &upgradedCodingBoundary})
	if err != nil {
		t.Fatal(err)
	}
	tt1 := ui.NewTester(app1.view, 1180, 760)
	tt1.Advance(300 * time.Millisecond)

	sCoding := app1.sheetByID("win_legacy_coding")
	if sCoding == nil || sCoding.identityCorrupt || sCoding.boundaryChanged.Peek() {
		t.Fatalf("equivalent legacy coding archive should be compatible: sheet=%+v corrupt=%v changed=%v diff=%v",
			sCoding, sCoding != nil && sCoding.identityCorrupt, sCoding != nil && sCoding.boundaryChanged.Peek(), sCoding.boundaryDiff)
	}
	// Legacy readonly window MUST remain isolated under coding boundary (never widen privileges!).
	sRO := app1.sheetByID("win_legacy_ro")
	if sRO == nil || !sRO.boundaryChanged.Peek() {
		t.Fatalf("legacy readonly window must be isolated under wider coding boundary")
	}
	if err := app1.reopenArchivedSheet(sRO.id, []string{"roVal"}); !errors.Is(err, errBoundaryMismatch) {
		t.Fatalf("reopening readonly legacy archive under coding boundary err=%v want errBoundaryMismatch", err)
	}
	// Tampered legacy window MUST remain corrupt and blocked.
	sTampered := app1.sheetByID("win_tampered")
	if sTampered == nil || !sTampered.identityCorrupt || !sTampered.boundaryChanged.Peek() {
		t.Fatalf("tampered legacy window must stay identityCorrupt and isolated")
	}
	if err := app1.reopenArchivedSheet(sTampered.id, []string{"tamperedVal"}); !errors.Is(err, errBoundaryMismatch) {
		t.Fatalf("reopening tampered legacy archive err=%v want errBoundaryMismatch", err)
	}

	// Reopen the compatible legacy coding archive and restore its pre-upgrade binding!
	if err := app1.reopenArchivedSheet(sCoding.id, []string{"legacyToken"}); err != nil {
		t.Fatalf("reopen legacy coding archive failed: %v", err)
	}
	tt1.Advance(250 * time.Millisecond)
	runLine(t, tt1, sCoding, `legacyToken`)
	if !tt1.HasText("from-pre-upgrade-coding") {
		t.Fatalf("restored legacy binding missing after reopen: %v", tt1.Texts())
	}

	// Shut down cleanly -> migrates archive to new hc namespace and cleans up legacy key.
	app1.close()
	tt1.Close()

	// 2. Restart again under the same upgraded HostCaps boundary: migrated archive still reopens cleanly!
	app2, err := workspaceWithOptions(projDir, layoutPath, standalone, workspaceOptions{Boundary: &upgradedCodingBoundary})
	if err != nil {
		t.Fatal(err)
	}
	tt2 := ui.NewTester(app2.view, 1180, 760)
	tt2.Advance(300 * time.Millisecond)
	sCoding2 := app2.sheetByID("win_legacy_coding")
	if sCoding2 == nil || sCoding2.identityCorrupt || sCoding2.boundaryChanged.Peek() {
		t.Fatalf("post-migration restart broke compatibility: corrupt=%v changed=%v", sCoding2.identityCorrupt, sCoding2.boundaryChanged.Peek())
	}
	if err := app2.reopenArchivedSheet(sCoding2.id, []string{"legacyToken"}); err != nil {
		t.Fatalf("reopen post-migration archive failed: %v", err)
	}
	tt2.Advance(250 * time.Millisecond)
	runLine(t, tt2, sCoding2, `legacyToken`)
	if !tt2.HasText("from-pre-upgrade-coding") {
		t.Fatalf("post-migration binding missing: %v", tt2.Texts())
	}
	app2.close()
	tt2.Close()

	// 3. Restart under matching upgraded readonly HostCaps boundary: legacy readonly archive reopens cleanly,
	// while coding archive is isolated!
	upgradedROBoundary := capabilityBoundary{
		Version:        archiveScopeVersion,
		PrimaryWorkDir: projDir,
		WorkDirs:       []string{projDir},
		HostCaps:       []string{"fs:read"},
		Capabilities:   []string{"fs", "workspace"},
		TrustMode:      false,
		ConfineWorkDir: true,
	}.normalize()
	app3, err := workspaceWithOptions(projDir, layoutPath, standalone, workspaceOptions{Boundary: &upgradedROBoundary})
	if err != nil {
		t.Fatal(err)
	}
	defer app3.close()
	tt3 := ui.NewTester(app3.view, 1180, 760)
	defer tt3.Close()
	tt3.Advance(300 * time.Millisecond)

	sRO3 := app3.sheetByID("win_legacy_ro")
	if sRO3 == nil || sRO3.identityCorrupt || sRO3.boundaryChanged.Peek() {
		t.Fatalf("legacy readonly window should reopen under matching fs:read boundary: corrupt=%v changed=%v",
			sRO3 != nil && sRO3.identityCorrupt, sRO3 != nil && sRO3.boundaryChanged.Peek())
	}
	if err := app3.reopenArchivedSheet(sRO3.id, []string{"roVal"}); err != nil {
		t.Fatalf("reopen legacy readonly archive under fs:read failed: %v", err)
	}
	tt3.Advance(250 * time.Millisecond)
	runLine(t, tt3, sRO3, `roVal`)
	if !tt3.HasText("from-pre-upgrade-readonly") {
		t.Fatalf("legacy readonly binding missing after reopen: %v", tt3.Texts())
	}
	sCoding3 := app3.sheetByID("win_legacy_coding")
	if sCoding3 == nil || !sCoding3.boundaryChanged.Peek() {
		t.Fatalf("coding archive must remain isolated under narrower fs:read boundary")
	}
}

func TestLegacyMigration_ConflictingPresetsInterruptedSaveLeasesAndExit(t *testing.T) {
	// F6: Conflicting legacy presets ["coding", "readonly"] must be rejected.
	if caps, ok := mapLegacyPresetsToHostCaps([]string{"coding", "readonly"}); ok || len(caps) != 0 {
		t.Fatalf("conflicting legacy presets [coding, readonly] should be rejected, got (%v, %t)", caps, ok)
	}

	// F2 & F8: Migration interrupted after saving new archive & deleting legacy archive,
	// before workspace.json was updated -> restart must still find the migrated archive!
	projDir := canonicalProjectDir(t.TempDir())
	stateDir := t.TempDir()
	layoutPath := filepath.Join(stateDir, "layout.json")
	statePath := workspaceStatePath(layoutPath)
	archDir := archiveStoreDir(layoutPath)

	legacyBoundary := capabilityBoundary{
		Version:        archiveScopeVersion,
		PrimaryWorkDir: projDir,
		WorkDirs:       []string{projDir},
		LegacyPresets:  []string{"coding"},
		Capabilities:   []string{"exec", "fs", "workspace"},
		TrustMode:      true,
		ConfineWorkDir: true,
	}.normalize()
	upgradedBoundary := capabilityBoundary{
		Version:        archiveScopeVersion,
		PrimaryWorkDir: projDir,
		WorkDirs:       []string{projDir},
		HostCaps:       []string{"fs", "exec", "env"},
		Capabilities:   []string{"exec", "fs", "workspace"},
		TrustMode:      true,
		ConfineWorkDir: true,
	}.normalize()

	legacyKey := host.SessionKey{Namespace: fmt.Sprintf("desk_v%d_%s", archiveScopeVersion, legacyBoundary.fingerprint()), Name: "win_interrupted"}
	newKey := host.SessionKey{Namespace: upgradedBoundary.namespace(), Name: "win_interrupted"}

	store, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{Dir: archDir})
	if err != nil {
		t.Fatal(err)
	}
	// Save ONLY under newKey (simulating crash right after new save + legacy delete, before workspace.json update).
	if _, err := store.Save(context.Background(), host.PersistedSession{
		SessionID:    "sess_interrupted",
		Key:          newKey,
		VMGeneration: 2,
		CWD:          projDir,
		Archive: host.ArchiveRecord{
			ArchivedAt:   time.Now().UTC(),
			Reason:       host.ArchiveReasonManual,
			VMGeneration: 2,
			Bindings:     []host.BindingSummary{{Name: "migratedVal", Type: "string", Restorable: true}},
			Snapshots:    map[string]json.RawMessage{"migratedVal": json.RawMessage(`"survived-crash"`)},
		},
	}, nil); err != nil {
		t.Fatal(err)
	}
	projID := projectIDForDir(projDir)
	wsState := persistedWorkspaceState{
		Version:         desktopStateVersion,
		Revision:        1,
		NextSeq:         2,
		SelectedProject: projID,
		ActiveWindowID:  "win_interrupted",
		Projects:        []persistedProject{{ID: projID, Dir: projDir, Boundary: legacyBoundary}},
		Windows: []persistedWindow{{
			ID:                  "win_interrupted",
			ProjectID:           projID,
			Title:               "interrupted",
			State:               stateArchived,
			SessionKey:          legacyKey,
			Boundary:            legacyBoundary,
			BoundaryFingerprint: legacyBoundary.fingerprint(),
			CWD:                 projDir,
			VMGeneration:        1,
		}},
	}
	if err := saveWorkspaceState(statePath, wsState); err != nil {
		t.Fatal(err)
	}

	app, err := workspaceWithOptions(projDir, layoutPath, standalone, workspaceOptions{Boundary: &upgradedBoundary})
	if err != nil {
		t.Fatal(err)
	}
	defer app.close()
	s := app.sheetByID("win_interrupted")
	if s == nil {
		t.Fatalf("missing restored sheet")
	}
	rec := s.recovery.Peek()
	if rec == nil || rec.status != archiveStatusAvailable || len(rec.restorable) != 1 || rec.restorable[0].Name != "migratedVal" {
		t.Fatalf("interrupted migration recovery state = %+v, want archiveStatusAvailable with migratedVal", rec)
	}

	// F3: Closing an archived legacy window must acquire the NEW key lease too, so an active
	// instance holding newKey cannot have its archive deleted by an older instance holding legacyKey!
	appB, err := workspaceWithOptions(projDir, layoutPath, standalone, workspaceOptions{Boundary: &upgradedBoundary})
	if err != nil {
		t.Fatal(err)
	}
	defer appB.close()
	holdLease, err := tryAcquireSessionLease(archDir, newKey)
	if err != nil {
		t.Fatalf("acquire newKey lease: %v", err)
	}
	defer holdLease.Release()
	// Simulate instance B still holding legacyArchiveKey pointing at the same window.
	sB := appB.sheetByID("win_interrupted")
	sB.legacyArchiveKey = legacyKey
	sB.sessionKey = legacyKey
	if err := appB.closeSheet("win_interrupted"); !errors.Is(err, errSessionLocked) {
		t.Fatalf("closeSheet with active newKey lease = %v, want errSessionLocked", err)
	}

	// F5: wakeArchiveStore.Delete must propagate legacy delete errors and retain legacyKey.
	failStore := &failingLegacyDeleteStore{base: store, failKey: legacyKey}
	wStore := newWakeArchiveStore(failStore, newKey, legacyKey, projDir, true, nil)
	if err := wStore.Delete(context.Background(), newKey); err == nil {
		t.Fatalf("expected wakeArchiveStore.Delete to report legacy delete failure")
	}
	wStore.mu.Lock()
	keptLegacy := wStore.legacyKey
	wStore.mu.Unlock()
	if keptLegacy != legacyKey {
		t.Fatalf("wakeArchiveStore cleared legacyKey despite delete error: got %+v", keptLegacy)
	}
}

type failingLegacyDeleteStore struct {
	base    host.ArchiveStore
	failKey host.SessionKey
}

func (f *failingLegacyDeleteStore) Save(ctx context.Context, snap host.PersistedSession, vm host.VM) (*host.ArchiveRecord, error) {
	return f.base.Save(ctx, snap, vm)
}
func (f *failingLegacyDeleteStore) Load(ctx context.Context, key host.SessionKey) (*host.PersistedSession, error) {
	return f.base.Load(ctx, key)
}
func (f *failingLegacyDeleteStore) Delete(ctx context.Context, key host.SessionKey) error {
	if key.Normalize() == f.failKey.Normalize() {
		return errors.New("simulated legacy delete permission denied")
	}
	return f.base.Delete(ctx, key)
}

func TestReopenArchivedSheet_FailureRefreshesChangedBoundaryAndSearch(t *testing.T) {
	projDir := t.TempDir()
	layoutPath := filepath.Join(t.TempDir(), "layout.json")
	fullBoundary := capabilityBoundary{
		Version:        archiveScopeVersion,
		PrimaryWorkDir: projDir,
		WorkDirs:       []string{projDir},
		HostCaps:       []string{"fs", "exec", "env"},
	}.normalize()
	narrowBoundary := capabilityBoundary{
		Version:        archiveScopeVersion,
		PrimaryWorkDir: projDir,
		WorkDirs:       []string{projDir},
		HostCaps:       []string{"fs:read"},
	}.normalize()

	app, err := workspaceWithOptions(projDir, layoutPath, standalone, workspaceOptions{Boundary: &fullBoundary})
	if err != nil {
		t.Fatal(err)
	}
	defer app.close()

	projs := app.projects.Peek()
	if len(projs) == 0 {
		t.Fatalf("expected at least one project")
	}
	proj := projs[0]
	p := newSheetShell("win_reopen_fail", proj, "reopen-fail", titleManual, stateArchived)
	p.ws = app
	p.boundary = proj.Boundary.normalize()
	p.sessionKey = host.SessionKey{Namespace: p.boundary.namespace(), Name: p.id}
	if _, err := app.archiveStore.Save(context.Background(), host.PersistedSession{
		SessionID:    "sess_reopen_fail",
		Key:          p.sessionKey,
		VMGeneration: 1,
		CWD:          projDir,
		History:      []host.TurnRecord{{Turn: 1, Code: "code", ResultSummary: "uniqueArchiveNeedlePhrase"}},
		Archive: host.ArchiveRecord{
			ArchivedAt:   time.Now().UTC(),
			Reason:       host.ArchiveReasonManual,
			VMGeneration: 1,
			Bindings:     []host.BindingSummary{{Name: "secretBindingName", Type: "string", Summary: "old-boundary-val", Restorable: true}},
			Snapshots:    map[string]json.RawMessage{"secretBindingName": json.RawMessage(`"old-boundary-val"`)},
		},
	}, nil); err != nil {
		t.Fatalf("seed archive: %v", err)
	}
	p.recovery.Set(app.buildArchiveRecoveryState(p))
	app.sheets.Set(append(app.sheets.Peek(), p))

	// Sanity: before boundary change, search matches both archived result summary and binding name.
	app.searchQuery.Set("uniqueArchiveNeedlePhrase")
	beforeHits := app.searchWindows("uniqueArchiveNeedlePhrase", searchScopeAll)
	if len(beforeHits) == 0 {
		t.Fatalf("expected archived history summary to be searchable before boundary change")
	}
	if bindHits := app.searchWindows("secretBindingName", searchScopeAll); len(bindHits) == 0 {
		t.Fatalf("expected archived binding name to be searchable before boundary change")
	}
	beforeRev := app.searchRev.Peek()

	// Simulate real desktop backend detecting changed user config during reopen:
	// a.open updates the project boundary while p.reopening == true, then fails with errBoundaryMismatch.
	app.open = func(a *workspace, s *sheet) error {
		a.updateProjectBoundary(s.projectID, narrowBoundary)
		return errBoundaryMismatch
	}

	if err := app.reopenArchivedSheet(p.id, []string{"secretBindingName"}); !errors.Is(err, errBoundaryMismatch) {
		t.Fatalf("reopenArchivedSheet = %v, want errBoundaryMismatch", err)
	}

	if !p.boundaryChanged.Peek() {
		t.Fatalf("failed reopen rollback did not mark boundaryChanged=true")
	}
	rec := p.recovery.Peek()
	if rec == nil || rec.status != archiveStatusBoundaryChanged {
		t.Fatalf("recovery state after failed reopen = %+v, want archiveStatusBoundaryChanged", rec)
	}
	if app.searchRev.Peek() <= beforeRev {
		t.Fatalf("searchRev did not advance after failed reopen boundary refresh: before=%d after=%d", beforeRev, app.searchRev.Peek())
	}
	if afterHits := app.searchWindows("uniqueArchiveNeedlePhrase", searchScopeAll); len(afterHits) != 0 {
		t.Fatalf("stale archived history remained searchable after boundary change: %+v", afterHits)
	}
	if afterBindHits := app.searchWindows("secretBindingName", searchScopeAll); len(afterBindHits) != 0 {
		t.Fatalf("stale archived binding remained searchable after boundary change: %+v", afterBindHits)
	}
}

func TestCloseSheet_PartialNewDeleteFailurePreservesLegacyIdentityForRetry(t *testing.T) {
	projDir := t.TempDir()
	layoutPath := filepath.Join(t.TempDir(), "layout.json")
	archDir := archiveStoreDir(layoutPath)
	store, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{
		Dir:            archDir,
		SnapshotPolicy: host.DefaultSnapshotPolicy(),
	})
	if err != nil {
		t.Fatal(err)
	}

	legacyBoundary := capabilityBoundary{LegacyPresets: []string{"coding"}}.normalize()
	upgradedBoundary := capabilityBoundary{HostCaps: []string{"fs", "exec", "env"}}.normalize()
	winID := "win_partial_del"
	legacyKey := host.SessionKey{Namespace: legacyBoundary.namespace(), Name: winID}
	newKey := host.SessionKey{Namespace: upgradedBoundary.namespace(), Name: winID}

	for _, key := range []host.SessionKey{legacyKey, newKey} {
		snap := host.PersistedSession{
			SessionID:    "sess_partial_del",
			Key:          key,
			VMGeneration: 1,
			CWD:          projDir,
			Archive: host.ArchiveRecord{
				ArchivedAt:   time.Now().UTC(),
				Reason:       host.ArchiveReasonManual,
				VMGeneration: 1,
				Bindings:     []host.BindingSummary{{Name: "val", Type: "string", Restorable: true}},
				Snapshots:    map[string]json.RawMessage{"val": json.RawMessage(`"ok"`)},
			},
		}
		if _, err := store.Save(context.Background(), snap, nil); err != nil {
			t.Fatalf("seed archive %+v: %v", key, err)
		}
	}

	app, err := workspaceWithOptions(projDir, layoutPath, standalone, workspaceOptions{Boundary: &upgradedBoundary})
	if err != nil {
		t.Fatal(err)
	}
	defer app.close()

	failNew := &failingLegacyDeleteStore{base: store, failKey: newKey}
	app.archiveStore = failNew

	projs := app.projects.Peek()
	if len(projs) == 0 {
		t.Fatalf("expected at least one project")
	}
	proj := projs[0]
	s := newSheetShell(winID, proj, "partial-del", titleManual, stateArchived)
	s.ws = app
	s.boundary = proj.Boundary.normalize()
	s.sessionKey = legacyKey
	s.legacyArchiveKey = legacyKey
	s.legacyPresets = []string{"coding"}
	app.sheets.Set(append(app.sheets.Peek(), s))

	// First close: newKey delete fails while legacyKey delete succeeds.
	if err := app.closeSheet(winID); err == nil {
		t.Fatalf("expected first closeSheet to fail when newKey deletion fails")
	}
	if s.legacyArchiveKey != legacyKey || len(s.legacyPresets) == 0 {
		t.Fatalf("partial delete failure cleared legacy identity prematurely: key=%+v presets=%v", s.legacyArchiveKey, s.legacyPresets)
	}

	// Second close after transient delete failure resolves must succeed and remove newKey from disk.
	app.archiveStore = store
	if err := app.closeSheet(winID); err != nil {
		t.Fatalf("retry closeSheet failed: %v", err)
	}
	if snap, err := store.Load(context.Background(), newKey); err != nil || snap != nil {
		t.Fatalf("newKey archive survived retry closeSheet: snap=%+v err=%v", snap, err)
	}
}
