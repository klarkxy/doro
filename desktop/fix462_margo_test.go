package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/mode"
)

func TestFix462_ArchivedReplayNoLiveVarCitation(t *testing.T) {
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
	tt.Advance(200 * time.Millisecond)

	p := a.active()
	runLine(t, tt, p, `1 + 2`)

	if err := a.archiveSheet(p.id); err != nil {
		t.Fatalf("archiveSheet: %v", err)
	}
	if err := a.reopenArchivedSheet(p.id, nil); err != nil {
		t.Fatalf("reopenArchivedSheet: %v", err)
	}
	tt.Advance(250 * time.Millisecond)

	// Run a brand-new turn in the reopened VM so `_1` now exists with a DIFFERENT value (100).
	runLine(t, tt, p, `10 * 10`)
	tt.Advance(200 * time.Millisecond)

	var archivedInput, archivedResult *row
	for _, r := range p.rows.Peek() {
		if r == nil || !r.archivedReplay {
			continue
		}
		if r.kind == "input" && archivedInput == nil {
			archivedInput = r
		}
		if r.kind == "result" && archivedResult == nil {
			archivedResult = r
		}
	}
	if archivedInput == nil || archivedResult == nil {
		t.Fatalf("expected archived replay input and result rows after reopen, got %d rows", len(p.rows.Peek()))
	}
	if !archivedResult.expired(p) || !archivedInput.expired(p) {
		t.Fatalf("archived replay rows must always report expired(p)=true on reopened live VM")
	}

	// Verify live reference menu gating NEVER allows "引用结果 _1" or "插入引用 _1" on archived rows,
	// while still allowing it on the newly executed live row.
	if ref, ok := canReferenceRowResult(p, archivedInput, archivedResult); ok {
		t.Fatalf("archived input row must not offer live reference insertion, got %q", ref)
	}
	if ref, ok := canReferenceRowResult(p, archivedResult, nil); ok {
		t.Fatalf("archived result row must not offer live reference insertion, got %q", ref)
	}
	var liveResult *row
	for _, r := range p.rows.Peek() {
		if r != nil && !r.archivedReplay && r.kind == "result" && strings.HasPrefix(r.caption, "_") {
			liveResult = r
		}
	}
	if liveResult == nil {
		t.Fatal("expected a live result row in reopened VM")
	}
	if ref, ok := canReferenceRowResult(p, liveResult, nil); !ok || ref != liveResult.caption {
		t.Fatalf("expected live reopened result row to allow reference %q, got (%q, %v)", liveResult.caption, ref, ok)
	}

	// Verify Inspector on archived result row NEVER offers "插入 _1".
	a.inspectRow(p, archivedResult)
	tt.Advance(200 * time.Millisecond)
	if tt.HasText("插入 _1") {
		t.Fatalf("inspector must not offer live variable insertion for archived row: %.600s", strings.Join(tt.Texts(), " "))
	}
	if !tt.HasText("归档历史快照（只读，不可引用当前活 VM 变量）") {
		t.Fatalf("inspector missing read-only archive notice: %.600s", strings.Join(tt.Texts(), " "))
	}
}

func TestFix462_DiskArchiveReplayBoundedToMaxRows(t *testing.T) {
	// 30 turns × 3 rows each (input + result + error) = 90 candidate rows.
	history := make([]host.TurnRecord, 0, 30)
	for i := 1; i <= 30; i++ {
		history = append(history, host.TurnRecord{
			Turn:          i,
			VMGeneration:  1,
			Participant:   "user",
			Code:          "step()",
			Status:        mode.StatusCompleted,
			HasResult:     true,
			ResultSummary: "ok",
			ErrorMessage:  "warn",
		})
	}
	rows, omitted := buildReadOnlyRowsFromHistory(history, nil)
	if len(rows) != maxArchivedReplayRows {
		t.Fatalf("expected strictly %d rows, got %d", maxArchivedReplayRows, len(rows))
	}
	if omitted != 90-maxArchivedReplayRows {
		t.Fatalf("expected omitted=%d, got %d", 90-maxArchivedReplayRows, omitted)
	}
	for i, r := range rows {
		if !r.archivedReplay {
			t.Fatalf("row %d missing archivedReplay=true", i)
		}
	}
}

func TestFix462_RemoveProjectReleasesDraftCitations(t *testing.T) {
	root := t.TempDir()
	projA := filepath.Join(root, "projA")
	projB := filepath.Join(root, "projB")
	if err := os.MkdirAll(projA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(projB, 0o755); err != nil {
		t.Fatal(err)
	}
	a, err := newWorkspace(projA, filepath.Join(root, "state", "layout.json"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)

	recB, err := a.addProject(projB)
	if err != nil {
		t.Fatalf("addProject: %v", err)
	}
	if err := a.addSheetInProject(recB.ID); err != nil {
		t.Fatalf("addSheetInProject: %v", err)
	}
	var target *sheet
	for _, sh := range a.sheets.Peek() {
		if sh.projectID == recB.ID {
			target = sh
			break
		}
	}
	if target == nil {
		t.Fatal("missing sheet in projB")
	}

	target.addDraftCitation(draftCitation{Kind: "chart", Title: "T", Detail: "D", Line: "引用行"})
	target.queuePendingCitation(draftCitation{Kind: "table", Title: "T2", Detail: "D2", Line: "待插入行"})

	sheetCitationsMu.Lock()
	_, hadCite := sheetCitationsMap[target]
	_, hadPending := sheetPendingCitationsMap[target]
	sheetCitationsMu.Unlock()
	if !hadCite || !hadPending {
		t.Fatalf("expected citations registered before removeProject: cite=%v pending=%v", hadCite, hadPending)
	}

	if err := a.removeProject(recB.ID); err != nil {
		t.Fatalf("removeProject: %v", err)
	}

	sheetCitationsMu.Lock()
	_, stillCite := sheetCitationsMap[target]
	_, stillPending := sheetPendingCitationsMap[target]
	sheetCitationsMu.Unlock()
	if stillCite || stillPending {
		t.Fatalf("sheet leaked in citation maps after removeProject: cite=%v pending=%v", stillCite, stillPending)
	}
}

func TestFix462_RecipientScopedDraftCitationsPreservedAcrossSwitch(t *testing.T) {
	a, tt := agentFixture(t, "mock", mockAgent())
	p := a.active()
	p.setAvailableRecipients([]string{"doro", "Gemini"})
	tt.Frame()

	// Add citation to doro's AI draft.
	citeLine := "请分析图表《访问》中的数据点「周一：12」。"
	p.draft.Set(citeLine + "\n额外问题")
	p.addDraftCitation(draftCitation{
		ID:     "cite-doro-1",
		Kind:   "chart",
		Title:  "访问",
		Detail: "周一：12",
		Line:   citeLine,
	})
	tt.Frame()
	if !tt.HasText("周一：12") {
		t.Fatalf("expected citation chip for doro: %v", tt.Texts())
	}

	// Switch to Gemini (empty draft) and render multiple frames so reconcileDraftCitations runs.
	if err := p.selectRecipient("Gemini"); err != nil {
		t.Fatalf("selectRecipient(Gemini): %v", err)
	}
	tt.Frame()
	p.reconcileDraftCitations()
	tt.Frame()
	// Gemini must NOT display doro's citation chip.
	if tt.HasText("移除来源 周一：12") {
		t.Fatalf("Gemini draft should not display doro's citation chip")
	}

	// Switch back to doro -> doro's citation MUST still be intact and removable!
	if err := p.selectRecipient("doro"); err != nil {
		t.Fatalf("selectRecipient(doro): %v", err)
	}
	tt.Frame()
	list := p.draftCitationsList()
	if len(list) != 1 || list[0].ID != "cite-doro-1" || list[0].Recipient != "doro" {
		t.Fatalf("doro citation lost across recipient switch: %+v", list)
	}
	if !p.removeDraftCitation("cite-doro-1") {
		t.Fatal("expected removeDraftCitation to succeed after switching back to doro")
	}
	if strings.Contains(p.draft.String(), citeLine) || !strings.Contains(p.draft.String(), "额外问题") {
		t.Fatalf("removing citation failed to strip line cleanly: %q", p.draft.String())
	}
}

func TestFix462_SidebarSearchMatchesSpecificAppView(t *testing.T) {
	root := t.TempDir()
	pluginDir := filepath.Join(root, ".doro", "plugins", "multi-view-app")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `{
  "$schema": "https://agent-plugins.org/schemas/1.1.0/plugin.schema.json",
  "name": "multi-view-app",
  "displayName": "运维助手",
  "version": "1.0.0",
  "description": "多视图演示插件",
  "extensions": {
    "io.github.klarkxy.doro": {
      "apiVersion": "doro.desktop/v0.1",
      "sidebarViews": [
        {"id": "overview", "title": "总览", "summary": "系统整体状态", "icon": "activity", "sections": [{"kind": "text", "body": "总览内容"}]},
        {"id": "audit", "title": "审计日志", "summary": "查看安全操作历史", "icon": "file-text", "sections": [{"kind": "text", "body": "审计记录"}]}
      ]
    }
  }
}`
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}

	a, err := newWorkspace(root, filepath.Join(t.TempDir(), "state", "layout.json"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	if a.plugins == nil || a.plugins.manager == nil {
		t.Fatal("missing plugin manager")
	}
	if err := a.plugins.manager.Enable("multi-view-app"); err != nil {
		t.Fatalf("Enable(multi-view-app): %v", err)
	}

	hits := a.searchApps("审计")
	idx := slices.IndexFunc(hits, func(h appSearchHit) bool { return h.PluginID == "multi-view-app" })
	if idx < 0 {
		t.Fatalf("expected search hit for multi-view-app, got %+v", hits)
	}
	hit := hits[idx]
	if hit.View == nil || hit.View.ID != "audit" || hit.View.Title != "审计日志" {
		t.Fatalf("expected matched view 'audit' (审计日志), got %+v", hit.View)
	}
	if hit.Subtitle != "侧栏: 审计日志" {
		t.Fatalf("expected subtitle '侧栏: 审计日志', got %q", hit.Subtitle)
	}
	if hit.Glyph != "file-text" {
		t.Fatalf("expected matched view icon 'file-text', got %q", hit.Glyph)
	}

	// Searching by plugin name itself still falls back to SidebarViews[0].
	byName := a.searchApps("运维助手")
	idx2 := slices.IndexFunc(byName, func(h appSearchHit) bool { return h.PluginID == "multi-view-app" })
	if idx2 < 0 || byName[idx2].View == nil || byName[idx2].View.ID != "overview" {
		t.Fatalf("expected plugin-name search to fall back to first view 'overview', got %+v", byName)
	}
}
