package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/doro/desktop/internal/plugins"
)

func TestPluginsSidebarPinOpenActionUnloadAndFocus(t *testing.T) {
	workDir := t.TempDir()
	layoutPath := filepath.Join(t.TempDir(), "doro", "layout.json")

	// Seed a standard-only plugin (no GUI fields) AND one malformed plugin in workspace/.doro/plugins
	// to verify isolation and standard compatibility alongside the bundled sample.
	stdDir := filepath.Join(workDir, ".doro", "plugins", "std-only")
	if err := os.MkdirAll(stdDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stdDir, "plugin.json"), []byte(`{
		"$schema": "https://agent-plugins.org/schemas/1.1.0/plugin.schema.json",
		"name": "std-only-plugin",
		"displayName": "标准只读插件",
		"version": "1.0.0",
		"description": "无 GUI 字段的普通 Agent Plugin"
	}`), 0644); err != nil {
		t.Fatal(err)
	}
	badDir := filepath.Join(workDir, ".doro", "plugins", "broken-plugin")
	if err := os.MkdirAll(badDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badDir, "plugin.json"), []byte(`{
		"$schema": "https://agent-plugins.org/schemas/2.0.0/plugin.schema.json",
		"name": "broken-spec"
	}`), 0644); err != nil {
		t.Fatal(err)
	}

	a, err := newWorkspace(workDir, layoutPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	tt := ui.NewTester(a.view, 1140, 760)
	t.Cleanup(tt.Close)
	tt.Advance(350 * time.Millisecond)

	// 1. Open APP Manager from sidebar/top bar using unified uppercase "APP" entry.
	if err := tt.Click("APP"); err != nil {
		t.Fatalf("open APP manager: %v", err)
	}
	tt.Advance(300 * time.Millisecond)
	if !tt.HasText("已识别 APP（2）") || !tt.HasText("工作区速查样例") || !tt.HasText("标准只读插件") || !tt.HasText("能力支持矩阵（v0.1）") || !tt.HasText("校验失败（已隔离 1）") {
		t.Fatalf("missing APP manager content: %.1000s", strings.Join(tt.Texts(), " | "))
	}
	// Panel ID, state file path, and discovery roots must stay strictly backward-compatible.
	if a.plugins.panel.id != "doro.plugins" {
		t.Fatalf("panel id changed: got %q want doro.plugins", a.plugins.panel.id)
	}
	if filepath.Base(a.pluginStatePath()) != "plugins.json" {
		t.Fatalf("state path changed: %q", a.pluginStatePath())
	}
	capture(t, tt, "plugins-manager")

	// Rescan notice uses unified APP copy.
	if err := tt.Click("重新扫描 APP"); err != nil {
		t.Fatalf("rescan APP: %v", err)
	}
	tt.Advance(200 * time.Millisecond)
	if !tt.HasText("已完成 APP 目录扫描") {
		t.Fatalf("missing APP rescan notice: %.1000s", strings.Join(tt.Texts(), " | "))
	}

	// In-panel filter handles matches and empty state cleanly.
	a.plugins.query.Set("no-such-app-xyz")
	tt.Advance(150 * time.Millisecond)
	if !tt.HasText("没有匹配的 APP。") {
		t.Fatalf("missing APP filter empty state: %.1000s", strings.Join(tt.Texts(), " | "))
	}
	if err := tt.Click("清空 APP 筛选"); err != nil {
		t.Fatalf("clear APP filter: %v", err)
	}
	tt.Advance(150 * time.Millisecond)
	if !tt.HasText("工作区速查样例") {
		t.Fatalf("APP list did not recover after clearing filter")
	}

	// 2. Pin the bundled sample plugin to top navigation.
	basePanels := len(a.panels.Peek())
	if err := tt.Click("固定导航 doro-workbench-sample"); err != nil {
		t.Fatalf("pin sample: %v", err)
	}
	tt.Advance(250 * time.Millisecond)
	if len(a.panels.Peek()) != basePanels+1 {
		t.Fatalf("expected pinned panel registered, panels=%d", len(a.panels.Peek()))
	}

	// 3. Click the pinned top-bar navigation button to open the declarative right-sidebar view.
	if err := tt.Click("工作区速查"); err != nil {
		t.Fatalf("click pinned nav button: %v", err)
	}
	tt.Advance(300 * time.Millisecond)
	if !tt.HasText("声明式安全边界") || !tt.HasText("插入会话状态") || !tt.HasText("常用参考") || !tt.HasText("首版验收要点") || !tt.HasText("APP 管理") {
		t.Fatalf("declarative sidebar view missing content: %.1000s", strings.Join(tt.Texts(), " | "))
	}
	capture(t, tt, "plugin-sidebar-view")

	// 4. Invoke safe declarative action -> inserts template into active JS draft without executing!
	p := a.active()
	if err := tt.Click("插入会话状态"); err != nil {
		t.Fatalf("click declarative action: %v", err)
	}
	tt.Advance(250 * time.Millisecond)
	if p.draft.String() != "session.status()" || p.run.Peek() != nil || len(p.history) != 0 {
		t.Fatalf("expected safe draft insert without submit, draft=%q run=%v history=%d", p.draft.String(), p.run.Peek(), len(p.history))
	}

	// 5. Closing the right sidebar restores focus to the active prompt.
	if err := tt.Click("关闭详情"); err != nil {
		t.Fatalf("close right pane: %v", err)
	}
	tt.Advance(250 * time.Millisecond)
	if a.right.Peek() {
		t.Fatal("right pane remained open")
	}
	tt.Type(" // ok")
	if !strings.HasSuffix(p.draft.String(), " // ok") {
		t.Fatalf("focus did not return to active prompt after closing plugin view, draft=%q", p.draft.String())
	}

	// 6. Restart app with same layoutPath -> pinned plugin restored without duplicating panels/commands.
	a.close()
	tt.Close()

	a2, err := newWorkspace(workDir, layoutPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a2.close)
	if a2.active().state.Peek() == stateArchived {
		if err := a2.reopenArchivedSheet(a2.active().id, nil); err != nil {
			t.Fatalf("reopen archived sheet after restart: %v", err)
		}
	}
	tt2 := ui.NewTester(a2.view, 1140, 760)
	t.Cleanup(tt2.Close)
	tt2.Advance(350 * time.Millisecond)

	if len(a2.panels.Peek()) != basePanels+1 {
		t.Fatalf("restart duplicated or lost pinned panels: got %d want %d", len(a2.panels.Peek()), basePanels+1)
	}
	sampleCmdCount := len(plugins.BundledSample().Manifest.Doro.Commands)
	if a2.plugins.manager.Commands().Count() != sampleCmdCount {
		t.Fatalf("restart duplicated commands: got %d want %d", a2.plugins.manager.Commands().Count(), sampleCmdCount)
	}

	// Open pinned view directly after restart, then unload it -> closes view, removes button, clears commands, restores focus.
	if err := tt2.Click("工作区速查"); err != nil {
		t.Fatalf("open pinned view after restart: %v", err)
	}
	tt2.Advance(250 * time.Millisecond)
	if !tt2.HasText("声明式安全边界") {
		t.Fatal("pinned view did not render after restart")
	}

	if err := a2.plugins.manager.Unload("doro-workbench-sample"); err != nil {
		t.Fatal(err)
	}
	a2.plugins.bump()
	tt2.Advance(250 * time.Millisecond)

	if a2.right.Peek() || a2.panel.Peek() != nil {
		t.Fatal("unload did not close active plugin sidebar view")
	}
	if len(a2.panels.Peek()) != basePanels {
		t.Fatalf("unload left pinned panel behind: %d", len(a2.panels.Peek()))
	}
	if a2.plugins.manager.Commands().Count() != 0 || a2.plugins.manager.ActiveCallbackCount("doro-workbench-sample") != 0 {
		t.Fatal("unload leaked commands or callbacks")
	}
	tt2.Type("focus_after_unload")
	if a2.active().draft.String() != "focus_after_unload" {
		t.Fatalf("focus not restored after unloading open plugin view, draft=%q", a2.active().draft.String())
	}

	// 7. Second restart after unload -> stays unloaded, zero duplicate registrations.
	a2.close()
	tt2.Close()

	a3, err := newWorkspace(workDir, layoutPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a3.close)
	if len(a3.panels.Peek()) != basePanels || a3.plugins.manager.Commands().Count() != 0 {
		t.Fatalf("unloaded plugin re-registered after restart: panels=%d cmds=%d", len(a3.panels.Peek()), a3.plugins.manager.Commands().Count())
	}
}

func TestPluginAIDraftGuardAndLayoutPreservationOnClose(t *testing.T) {
	workDir := t.TempDir()
	layoutPath := filepath.Join(t.TempDir(), "doro", "layout.json")
	a, err := newWorkspace(workDir, layoutPath)
	if err != nil {
		t.Fatal(err)
	}
	tt := ui.NewTester(a.view, 1140, 760)
	t.Cleanup(tt.Close)
	tt.Advance(300 * time.Millisecond)

	// 1. Explicit target="ai" when no model is configured must return an error without touching JS draft.
	p := a.active()
	tt.Type("const keep = 1")
	err = a.insertPluginDraft("ai", "请总结")
	if err == nil {
		t.Fatal("expected error inserting into AI draft when model is not configured")
	}
	if p.draft.String() != "const keep = 1" {
		t.Fatalf("JS draft was modified on failed AI insert: %q", p.draft.String())
	}

	// 2. Closing app while a plugin sidebar view is open on wide layout preserves layout.Right == true.
	sample := a.plugins.manager.Lookup("doro-workbench-sample")
	if sample == nil || !sample.Plugin.HasSidebarViews() {
		t.Fatal("missing bundled sample")
	}
	a.openPluginView(sample.Plugin, sample.Plugin.Manifest.Doro.SidebarViews[0])
	tt.Advance(250 * time.Millisecond)
	if !a.right.Peek() {
		t.Fatal("expected right pane open")
	}
	a.close()
	saved := loadLayout(layoutPath)
	if !saved.Right {
		t.Fatalf("expected layout.Right preserved as true on close, got %+v", saved)
	}
}

func TestAppLegacyStateKeyboardSearchNarrowAndCollapsedSidebars(t *testing.T) {
	workDir := t.TempDir()
	stateDir := filepath.Join(t.TempDir(), "doro")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	layoutPath := filepath.Join(stateDir, "layout.json")

	// Seed a legacy plugins.json state file with pinned bundled sample.
	legacyState := `{
		"version": 1,
		"plugins": {
			"doro-workbench-sample": {
				"enabled": true,
				"pinned": true
			}
		}
	}`
	if err := os.WriteFile(filepath.Join(stateDir, "plugins.json"), []byte(legacyState), 0o644); err != nil {
		t.Fatal(err)
	}

	// Seed one broken plugin to ensure invalid diagnostics never leak into sidebar search.
	badDir := filepath.Join(workDir, ".doro", "plugins", "secret-broken")
	if err := os.MkdirAll(badDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badDir, "plugin.json"), []byte(`{
		"$schema": "https://agent-plugins.org/schemas/2.0.0/plugin.schema.json",
		"name": "broken-hidden-id"
	}`), 0o644); err != nil {
		t.Fatal(err)
	}

	a, err := newWorkspace(workDir, layoutPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	tt := ui.NewTester(a.view, 1140, 760)
	t.Cleanup(tt.Close)
	tt.Advance(300 * time.Millisecond)

	// 1. Legacy plugins.json state loads cleanly and preserves discovery roots.
	roots := a.pluginRoots()
	if len(roots) != 2 || !strings.HasSuffix(filepath.ToSlash(roots[0].Dir), "/.doro/plugins") || !strings.HasSuffix(filepath.ToSlash(roots[1].Dir), "/plugins") {
		t.Fatalf("unexpected plugin roots: %+v", roots)
	}
	if _, ok := tt.Find("工作区速查"); !ok {
		t.Fatalf("legacy pinned plugin not restored: %.800s", strings.Join(tt.Texts(), " | "))
	}

	// 2. Collapse BOTH sidebars -> full normal REPL operation still works.
	a.left.Set(false)
	a.right.Set(false)
	tt.Advance(200 * time.Millisecond)
	p := a.active()
	runLine(t, tt, p, "1+2")
	if !tt.HasExactText("3") {
		t.Fatalf("REPL did not run with both sidebars collapsed: %.800s", strings.Join(tt.Texts(), " | "))
	}

	// 3. Keyboard shortcut Ctrl+Shift+X opens APP manager, pressing again closes & restores focus.
	tt.Key(ui.Cmd|ui.Shift, ui.KeyX)
	tt.Advance(250 * time.Millisecond)
	if !a.right.Peek() || a.panel.Peek() != a.plugins.panel || !tt.HasText("已识别 APP（1）") {
		t.Fatalf("Ctrl+Shift+X did not open APP manager: right=%v panel=%v", a.right.Peek(), a.panel.Peek())
	}
	tt.Key(ui.Cmd|ui.Shift, ui.KeyX)
	tt.Advance(200 * time.Millisecond)
	if a.right.Peek() {
		t.Fatal("second Ctrl+Shift+X did not collapse APP manager")
	}
	tt.Type("after_shortcut")
	if p.draft.String() != "after_shortcut" {
		t.Fatalf("focus not restored after closing APP manager via shortcut: %q", p.draft.String())
	}
	p.draft.Set("")

	// 4. Window details panel lists concrete feature name "变量与结果" and "Ctrl + Shift + X".
	tt.Key(ui.Cmd, ui.KeyI)
	tt.Advance(200 * time.Millisecond)
	if !tt.HasText("变量与结果") || !tt.HasText("Ctrl + Shift + X") {
		t.Fatalf("details panel missing shortcut hint or concrete tool name: %.800s", strings.Join(tt.Texts(), " | "))
	}
	tt.Key(ui.Cmd, ui.KeyI)
	tt.Advance(150 * time.Millisecond)

	// 5. Sidebar search surfaces APP for "APP", legacy "插件", and "工作区速查", never leaks invalid plugins,
	// and never pollutes unrelated short/substring queries with the manager hit.
	for _, q := range []string{"a", "p", "管", "理", "插", "apple"} {
		for _, h := range a.searchApps(q) {
			if h.OpenManager {
				t.Fatalf("query %q unexpectedly matched APP manager: %+v", q, h)
			}
		}
	}
	if hits := a.searchApps("APP"); len(hits) == 0 || !hits[0].OpenManager || hits[0].Title != "APP" {
		t.Fatalf("searchApps(APP) = %+v", hits)
	}
	if hits := a.searchApps("插件"); len(hits) == 0 || !hits[0].OpenManager || hits[0].Title != "APP" {
		t.Fatalf("searchApps(插件) = %+v", hits)
	}
	if hits := a.searchApps("速查"); len(hits) != 1 || hits[0].PluginID != "doro-workbench-sample" {
		t.Fatalf("searchApps(速查) = %+v", hits)
	}
	if hits := a.searchApps("broken-hidden-id"); len(hits) != 0 {
		t.Fatalf("invalid plugin leaked into searchApps: %+v", hits)
	}

	// Clicking an APP manager search hit while APP manager is ALREADY open must keep it open (not toggle-close).
	a.left.Set(true)
	a.openPanel(a.plugins.panel)
	a.searchQuery.Set("APP")
	tt.Advance(200 * time.Millisecond)
	if !a.right.Peek() || a.panel.Peek() != a.plugins.panel {
		t.Fatal("precondition: APP manager should be open")
	}
	if err := tt.Click("APP: APP"); err != nil {
		t.Fatalf("click APP manager search hit: %v", err)
	}
	tt.Advance(200 * time.Millisecond)
	if !a.right.Peek() || a.panel.Peek() != a.plugins.panel {
		t.Fatalf("clicking APP manager search hit toggle-closed the open panel: right=%v panel=%v", a.right.Peek(), a.panel.Peek())
	}

	// Verify UI search renders APP result and clicking it opens the sample view.
	a.searchQuery.Set("速查")
	tt.Advance(200 * time.Millisecond)
	if !tt.HasText("APP: 工作区速查样例") && !tt.HasText("工作区速查样例") {
		t.Fatalf("sidebar search did not render APP hit: %.800s", strings.Join(tt.Texts(), " | "))
	}
	if err := tt.Click("APP: 工作区速查样例"); err != nil {
		t.Fatalf("click APP search hit: %v", err)
	}
	tt.Advance(250 * time.Millisecond)
	if !tt.HasText("声明式安全边界") || !tt.HasText("APP 管理") {
		t.Fatalf("clicking APP search hit did not open view: %.800s", strings.Join(tt.Texts(), " | "))
	}

	// 6. Narrow window layout renders APP drawer, manager, scan button, and cards cleanly without clipping.
	tt.Resize(520, 720)
	tt.Advance(300 * time.Millisecond)
	tt.Key(ui.Cmd, ui.KeyB) // open narrow left drawer
	tt.Advance(250 * time.Millisecond)
	if !tt.HasText("APP") {
		t.Fatalf("narrow drawer missing APP entry: %.800s", strings.Join(tt.Texts(), " | "))
	}
	if err := tt.Click("APP"); err != nil {
		t.Fatalf("open APP from narrow drawer: %v", err)
	}
	tt.Advance(300 * time.Millisecond)
	if !a.inspector.Peek() || a.drawer.Peek() {
		t.Fatalf("narrow APP open state wrong: drawer=%v inspector=%v", a.drawer.Peek(), a.inspector.Peek())
	}
	if _, ok := tt.Find("重新扫描 APP"); !ok {
		t.Fatalf("narrow APP manager missing expected copy: %.800s", strings.Join(tt.Texts(), " | "))
	}
	capture(t, tt, "app-manager-narrow")
	if b, ok := tt.Find("重新扫描 APP"); !ok || b.X < 0 || b.X+b.W > 520 {
		t.Fatalf("scan button clipped on narrow window: ok=%v bounds=%+v", ok, b)
	}

	// Verify unloading the last active APP shows the Chinese empty state with compatible directories.
	if err := a.plugins.manager.Unload("doro-workbench-sample"); err != nil {
		t.Fatal(err)
	}
	a.plugins.bump()
	tt.Advance(250 * time.Millisecond)
	if !tt.HasText("当前没有已加载的 APP。") || !tt.HasText("已卸载 APP（1）") || !tt.HasText(".doro/plugins") {
		t.Fatalf("missing APP empty/unloaded copy: %.1000s", strings.Join(tt.Texts(), " | "))
	}

	// Closing narrow APP drawer via Escape restores focus to active prompt
	// once the drawer's closing animation unmounts the overlay.
	tt.Key(0, ui.KeyEscape)
	tt.Advance(500 * time.Millisecond)
	if a.inspector.Peek() {
		t.Fatal("Escape did not close narrow APP drawer")
	}
	tt.Type("narrow_ok")
	if p.draft.String() != "narrow_ok" {
		t.Fatalf("focus not restored after narrow Escape: draft=%q fieldValid=%v fieldFocused=%v searchFocused=%v narrow=%v drawer=%v inspector=%v",
			p.draft.String(), p.field.Valid(), p.field.Focused(), a.isSearchFocused(), a.narrow(), a.drawer.Peek(), a.inspector.Peek())
	}
}
