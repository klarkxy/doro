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

	// 1. Open Plugins Manager from top bar.
	if err := tt.Click("插件"); err != nil {
		t.Fatalf("open plugins manager: %v", err)
	}
	tt.Advance(300 * time.Millisecond)
	if !tt.HasText("工作区速查样例") || !tt.HasText("标准只读插件") || !tt.HasText("能力支持矩阵（v0.1）") || !tt.HasText("校验失败（已隔离 1）") {
		t.Fatalf("missing plugins manager content: %.1000s", strings.Join(tt.Texts(), " | "))
	}
	capture(t, tt, "plugins-manager")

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
	if !tt.HasText("声明式安全边界") || !tt.HasText("插入会话状态") || !tt.HasText("常用参考") || !tt.HasText("首版验收要点") {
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
