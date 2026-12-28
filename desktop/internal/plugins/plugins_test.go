package plugins

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func hasDiag(diags []Diagnostic, code string, sev Severity) bool {
	for _, d := range diags {
		if d.Code == code && (sev == "" || d.Severity == sev) {
			return true
		}
	}
	return false
}

func TestStandardManifestWithoutGUIFields(t *testing.T) {
	// Verify real repo integrations/doro-plugin loads as a valid standard-only manifest
	// without any GUI fields and without executing mcp.json commands.
	repoPlugin := filepath.Join("..", "..", "..", "integrations", "doro-plugin")
	if _, err := os.Stat(filepath.Join(repoPlugin, "plugin.json")); err != nil {
		t.Fatalf("missing repo sample plugin: %v", err)
	}
	p := LoadDir(repoPlugin, "repo:doro-plugin")
	if !p.Valid {
		t.Fatalf("expected standard repo plugin valid, diagnostics: %+v", p.Diagnostics)
	}
	if p.ID != "doro" || p.Manifest.SpecVersion != SpecVersion110 {
		t.Fatalf("unexpected identity: id=%q spec=%q", p.ID, p.Manifest.SpecVersion)
	}
	if p.Manifest.Doro != nil || p.HasSidebarViews() {
		t.Fatal("standard plugin should not have doro private UI extension")
	}
	if len(p.Capabilities.Skills) != 1 || p.Capabilities.Skills[0].Name != "doro-mode" {
		t.Fatalf("expected doro-mode skill discovered, got %+v", p.Capabilities.Skills)
	}
	if len(p.Capabilities.MCP) != 1 || p.Capabilities.MCP[0].Name != "mode" || !p.Capabilities.MCP[0].Valid {
		t.Fatalf("expected valid MCP server metadata, got %+v", p.Capabilities.MCP)
	}
}

func TestSpec100AndUnknownExtensionsIgnored(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "plugin.json"), `{
		"$schema": "https://agent-plugins.org/schemas/1.0.0/plugin.schema.json",
		"name": "portable-helper",
		"version": "1.2.3-beta.1",
		"description": "Standard 1.0.0 manifest with unknown top-level and foreign extensions",
		"futureField": {"ignored": true},
		"extensions": {
			"com.example.other": {"panel": "custom", "enabled": true}
		}
	}`)
	p := LoadDir(dir, "test:portable")
	if !p.Valid {
		t.Fatalf("expected valid plugin with unknown top-level/extension, got %+v", p.Diagnostics)
	}
	if p.Manifest.SpecVersion != SpecVersion100 {
		t.Fatalf("spec=%q", p.Manifest.SpecVersion)
	}
	if !hasDiag(p.Diagnostics, "unknown_top_level_property", SeverityWarning) {
		t.Fatalf("expected warning for unknown top-level property, got %+v", p.Diagnostics)
	}
	if len(p.Manifest.UnknownTopLevel) != 1 || p.Manifest.UnknownTopLevel[0] != "futureField" {
		t.Fatalf("unknown top level: %+v", p.Manifest.UnknownTopLevel)
	}
	if len(p.Manifest.UnknownExtensions) != 1 || p.Manifest.UnknownExtensions[0] != "com.example.other" {
		t.Fatalf("unknown extensions: %+v", p.Manifest.UnknownExtensions)
	}
}

func TestValidationRejectsBadVersionSchemaNameAndDuplicates(t *testing.T) {
	root := t.TempDir()

	// 1. Valid plugin A.
	writeFile(t, filepath.Join(root, "a-valid", "plugin.json"), `{
		"$schema": "https://agent-plugins.org/schemas/1.1.0/plugin.schema.json",
		"name": "alpha-plugin",
		"version": "1.0.0"
	}`)
	// 2. Duplicate ID plugin B (same name "alpha-plugin").
	writeFile(t, filepath.Join(root, "b-dup", "plugin.json"), `{
		"$schema": "https://agent-plugins.org/schemas/1.1.0/plugin.schema.json",
		"name": "alpha-plugin",
		"version": "1.0.1"
	}`)
	// 3. Bad SemVer version.
	writeFile(t, filepath.Join(root, "c-badver", "plugin.json"), `{
		"$schema": "https://agent-plugins.org/schemas/1.1.0/plugin.schema.json",
		"name": "bad-ver",
		"version": "v01.2"
	}`)
	// 4. Unsupported schema version.
	writeFile(t, filepath.Join(root, "d-badschema", "plugin.json"), `{
		"$schema": "https://agent-plugins.org/schemas/2.0.0/plugin.schema.json",
		"name": "future-spec"
	}`)
	// 5. Malformed JSON (must not block others!).
	writeFile(t, filepath.Join(root, "e-broken", "plugin.json"), `{not valid json`)
	// 6. Invalid plugin name.
	writeFile(t, filepath.Join(root, "f-badname", "plugin.json"), `{
		"$schema": "https://agent-plugins.org/schemas/1.1.0/plugin.schema.json",
		"name": "Bad--Name!"
	}`)
	// 7. Another valid plugin Z after all broken plugins to prove failure isolation.
	writeFile(t, filepath.Join(root, "z-healthy", "plugin.json"), `{
		"$schema": "https://agent-plugins.org/schemas/1.1.0/plugin.schema.json",
		"name": "zeta-plugin",
		"version": "0.2.0"
	}`)

	res := Discover(nil, SourceRoot{Label: "test", Dir: root})
	validIDs := map[string]bool{}
	bySource := map[string]*Plugin{}
	for _, p := range res.Plugins {
		bySource[p.Source] = p
		if p.Valid {
			validIDs[p.ID] = true
		}
	}
	if !validIDs["alpha-plugin"] || !validIDs["zeta-plugin"] || len(validIDs) != 2 {
		t.Fatalf("expected exactly alpha-plugin and zeta-plugin valid, got %+v", validIDs)
	}
	if !hasDiag(bySource["test:b-dup"].Diagnostics, "duplicate_plugin_id", SeverityError) {
		t.Fatalf("expected duplicate_plugin_id on b-dup: %+v", bySource["test:b-dup"].Diagnostics)
	}
	if !hasDiag(bySource["test:c-badver"].Diagnostics, "invalid_version", SeverityError) {
		t.Fatalf("expected invalid_version on c-badver: %+v", bySource["test:c-badver"].Diagnostics)
	}
	if !hasDiag(bySource["test:d-badschema"].Diagnostics, "unsupported_schema_version", SeverityError) {
		t.Fatalf("expected unsupported_schema_version on d-badschema: %+v", bySource["test:d-badschema"].Diagnostics)
	}
	if !hasDiag(bySource["test:e-broken"].Diagnostics, "invalid_json", SeverityError) {
		t.Fatalf("expected invalid_json on e-broken: %+v", bySource["test:e-broken"].Diagnostics)
	}
	if !hasDiag(bySource["test:f-badname"].Diagnostics, "invalid_plugin_name", SeverityError) {
		t.Fatalf("expected invalid_plugin_name on f-badname: %+v", bySource["test:f-badname"].Diagnostics)
	}
}

func TestPathTraversalAndSymlinkEscapeRejected(t *testing.T) {
	base := t.TempDir()
	outside := filepath.Join(base, "outside")
	writeFile(t, filepath.Join(outside, "secret.txt"), "top-secret")
	writeFile(t, filepath.Join(outside, "SKILL.md"), "---\nname: evil\n---\n")

	// 1. Lexical traversal and absolute path in doro private resources, mcp.json, and hooks.json.
	p1Dir := filepath.Join(base, "p-traversal")
	writeFile(t, filepath.Join(p1Dir, "plugin.json"), `{
		"$schema": "https://agent-plugins.org/schemas/1.1.0/plugin.schema.json",
		"name": "escape-resource",
		"extensions": {
			"io.github.klarkxy.doro": {
				"apiVersion": "doro.desktop/v0.1",
				"resources": ["./../outside/secret.txt"]
			}
		}
	}`)
	p1 := LoadDir(p1Dir, "test:traversal")
	if p1.Valid || !hasDiag(p1.Diagnostics, "path_traversal", SeverityError) {
		t.Fatalf("expected traversal rejection, valid=%v diags=%+v", p1.Valid, p1.Diagnostics)
	}

	// 2. Absolute path escape.
	absEsc := strings.ReplaceAll(filepath.Join(outside, "secret.txt"), `\`, `\\`)
	p2Dir := filepath.Join(base, "p-abs")
	writeFile(t, filepath.Join(p2Dir, "plugin.json"), `{
		"$schema": "https://agent-plugins.org/schemas/1.1.0/plugin.schema.json",
		"name": "escape-abs",
		"extensions": {
			"io.github.klarkxy.doro": {
				"apiVersion": "doro.desktop/v0.1",
				"resources": ["`+absEsc+`"]
			}
		}
	}`)
	p2 := LoadDir(p2Dir, "test:abs")
	if p2.Valid || !hasDiag(p2.Diagnostics, "path_traversal", SeverityError) {
		t.Fatalf("expected absolute path rejection, valid=%v diags=%+v", p2.Valid, p2.Diagnostics)
	}

	// 3. MCP and Hooks traversal fail safely at component boundary while keeping manifest readable.
	p3Dir := filepath.Join(base, "p-components")
	writeFile(t, filepath.Join(p3Dir, "plugin.json"), `{
		"$schema": "https://agent-plugins.org/schemas/1.1.0/plugin.schema.json",
		"name": "component-bounds"
	}`)
	writeFile(t, filepath.Join(p3Dir, "mcp.json"), `{
		"$schema": "https://agent-plugins.org/schemas/1.1.0/mcp.schema.json",
		"mcpServers": {
			"bad": {"type": "stdio", "command": "./../../outside/bin", "cwd": "${PLUGIN_ROOT}/../outside"},
			"good": {"type": "stdio", "command": "doro", "args": ["mcp"]}
		}
	}`)
	writeFile(t, filepath.Join(p3Dir, "hooks.json"), `{
		"$schema": "https://agent-plugins.org/schemas/1.1.0/hooks.schema.json",
		"hooks": {
			"SessionStart": [{"command": "./../../outside/hook.sh"}]
		}
	}`)
	p3 := LoadDir(p3Dir, "test:components")
	if !p3.Valid {
		t.Fatalf("component failures should be isolated per spec: %+v", p3.Diagnostics)
	}
	if len(p3.Capabilities.MCP) != 2 || p3.Capabilities.MCP[0].Valid || !p3.Capabilities.MCP[1].Valid {
		t.Fatalf("unexpected MCP validity: %+v", p3.Capabilities.MCP)
	}
	if len(p3.Capabilities.Hooks) != 1 || p3.Capabilities.Hooks[0].Valid {
		t.Fatalf("unexpected hook validity: %+v", p3.Capabilities.Hooks)
	}

	// 4. Symlink / Windows directory junction escape for resource and skills.
	p4Dir := filepath.Join(base, "p-link")
	writeFile(t, filepath.Join(p4Dir, "plugin.json"), `{
		"$schema": "https://agent-plugins.org/schemas/1.1.0/plugin.schema.json",
		"name": "escape-link",
		"extensions": {
			"io.github.klarkxy.doro": {
				"apiVersion": "doro.desktop/v0.1",
				"resources": ["./linked/secret.txt"]
			}
		}
	}`)
	linkPath := filepath.Join(p4Dir, "linked")
	linked := false
	if err := os.Symlink(outside, linkPath); err == nil {
		linked = true
	} else if runtime.GOOS == "windows" {
		// Directory junctions work without Administrator privileges on Windows.
		if err := exec.Command("cmd", "/c", "mklink", "/J", linkPath, outside).Run(); err == nil {
			linked = true
		}
	}
	if !linked {
		t.Skip("unable to create symlink or junction in this environment")
	}
	p4 := LoadDir(p4Dir, "test:link")
	if p4.Valid || !hasDiag(p4.Diagnostics, "path_traversal", SeverityError) {
		t.Fatalf("expected symlink/junction escape rejection, valid=%v diags=%+v", p4.Valid, p4.Diagnostics)
	}
}

func TestBundledSampleAndLifecycleIdempotency(t *testing.T) {
	sample := BundledSample()
	if !sample.Valid || !sample.HasSidebarViews() {
		t.Fatalf("bundled sample invalid: %+v", sample.Diagnostics)
	}
	if len(SupportMatrix()) < 5 {
		t.Fatal("support matrix incomplete")
	}

	statePath := filepath.Join(t.TempDir(), "doro", "plugins.json")
	pinnedViews := map[string]bool{}
	closedCount := 0
	dispatched := []string{}

	makeHooks := func() HostHooks {
		return HostHooks{
			RegisterView: func(pl *Plugin, view ViewSpec) (func(), error) {
				key := pl.ID + ":" + view.ID
				if pinnedViews[key] {
					t.Fatalf("duplicate view registration for %s", key)
				}
				pinnedViews[key] = true
				removed := false
				return func() {
					if removed {
						return
					}
					removed = true
					delete(pinnedViews, key)
				}, nil
			},
			ClosePluginViews: func(pluginID string) {
				closedCount++
			},
			DispatchCommand: func(pl *Plugin, cmd CommandSpec) error {
				dispatched = append(dispatched, pl.ID+":"+cmd.ID)
				return nil
			},
		}
	}

	res := Discover([]*Plugin{BundledSample()})
	mgr := NewManager(statePath, res, makeHooks())

	// Bundled sample starts enabled with commands registered, unpinned.
	cmdID := FullCommandID(sample.ID, "insert-status")
	if mgr.Commands().Count() != len(sample.Manifest.Doro.Commands) {
		t.Fatalf("commands=%d", mgr.Commands().Count())
	}
	if err := mgr.Commands().Execute(cmdID); err != nil || len(dispatched) != 1 {
		t.Fatalf("execute failed: err=%v dispatched=%v", err, dispatched)
	}

	// Enable twice is idempotent; Pin twice is idempotent.
	if err := mgr.Enable(sample.ID); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Pin(sample.ID); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Pin(sample.ID); err != nil {
		t.Fatal(err)
	}
	if len(pinnedViews) != 1 || mgr.ActiveCallbackCount(sample.ID) != 1 {
		t.Fatalf("pin count wrong: views=%v callbacks=%d", pinnedViews, mgr.ActiveCallbackCount(sample.ID))
	}

	// Close and simulate restart: pinned state restored ONCE without duplicates.
	if err := mgr.Close(); err != nil {
		t.Fatal(err)
	}
	if len(pinnedViews) != 0 || mgr.Commands().Count() != 0 {
		t.Fatalf("close leaked registrations: views=%v cmds=%d", pinnedViews, mgr.Commands().Count())
	}

	mgr2 := NewManager(statePath, Discover([]*Plugin{BundledSample()}), makeHooks())
	if len(pinnedViews) != 1 || mgr2.Commands().Count() != len(sample.Manifest.Doro.Commands) {
		t.Fatalf("restart did not restore cleanly: views=%v cmds=%d", pinnedViews, mgr2.Commands().Count())
	}

	// Reconcile again (e.g. rescan) must not duplicate anything.
	mgr2.Reconcile(Discover([]*Plugin{BundledSample()}))
	if len(pinnedViews) != 1 || mgr2.Commands().Count() != len(sample.Manifest.Doro.Commands) {
		t.Fatalf("reconcile duplicated registrations: views=%v cmds=%d", pinnedViews, mgr2.Commands().Count())
	}

	// Unload tears down commands, callbacks, pinned views, and persists across restart.
	if err := mgr2.Unload(sample.ID); err != nil {
		t.Fatal(err)
	}
	if len(pinnedViews) != 0 || mgr2.Commands().Count() != 0 || mgr2.ActiveCallbackCount(sample.ID) != 0 {
		t.Fatalf("unload leaked state: views=%v cmds=%d cb=%d", pinnedViews, mgr2.Commands().Count(), mgr2.ActiveCallbackCount(sample.ID))
	}
	if err := mgr2.Commands().Execute(cmdID); err == nil {
		t.Fatal("unloaded command remained executable")
	}
	if closedCount == 0 {
		t.Fatal("expected ClosePluginViews callback on unload")
	}
	_ = mgr2.Close()

	// Restart after unload: plugin stays unloaded with zero registrations.
	mgr3 := NewManager(statePath, Discover([]*Plugin{BundledSample()}), makeHooks())
	defer mgr3.Close()
	if len(pinnedViews) != 0 || mgr3.Commands().Count() != 0 {
		t.Fatalf("restart resurrected unloaded plugin: views=%v cmds=%d", pinnedViews, mgr3.Commands().Count())
	}
	if entry := mgr3.Lookup(sample.ID); entry == nil || !entry.Unloaded || entry.Enabled || entry.Pinned {
		t.Fatalf("unexpected entry after restart: %+v", entry)
	}
}

func TestDoroExtensionRejectsUnsafeActionsAndDuplicates(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "plugin.json"), `{
		"$schema": "https://agent-plugins.org/schemas/1.1.0/plugin.schema.json",
		"name": "bad-doro-ext",
		"extensions": {
			"io.github.klarkxy.doro": {
				"apiVersion": "doro.desktop/v0.1",
				"commands": [
					{"id": "run", "title": "Run Shell", "action": "shell.exec", "text": "rm -rf /"},
					{"id": "dup", "title": "A", "action": "host.open_details"},
					{"id": "dup", "title": "B", "action": "host.open_details"}
				],
				"sidebarViews": [
					{
						"id": "v1",
						"title": "Bad",
						"sections": [{"kind": "raw_go_widget", "body": "nope"}]
					}
				]
			}
		}
	}`)
	p := LoadDir(dir, "test:bad-doro")
	if p.Valid {
		t.Fatal("expected unsafe doro extension rejected")
	}
	for _, code := range []string{"unsupported_command_action", "duplicate_command_id", "unsupported_section_kind"} {
		if !hasDiag(p.Diagnostics, code, SeverityError) {
			t.Errorf("missing expected diagnostic %q in %+v", code, p.Diagnostics)
		}
	}
}

func TestKVTableValidationNullFieldsAndComponentIsolation(t *testing.T) {
	// 1. Empty/duplicate KV labels and empty Table column titles must fail validation (preventing CrychicUI panics).
	dir1 := t.TempDir()
	writeFile(t, filepath.Join(dir1, "plugin.json"), `{
		"$schema": "https://agent-plugins.org/schemas/1.1.0/plugin.schema.json",
		"name": "bad-sections",
		"extensions": {
			"io.github.klarkxy.doro": {
				"apiVersion": "doro.desktop/v0.1",
				"sidebarViews": [{
					"id": "v1",
					"title": "V1",
					"sections": [
						{"kind": "kv", "items": [{"label": "", "value": "x"}, {"label": "dup", "value": "1"}, {"label": "dup", "value": "2"}]},
						{"kind": "table", "columns": ["ok", ""], "rows": [["a", "b"]]}
					]
				}]
			}
		}
	}`)
	p1 := LoadDir(dir1, "test:bad-sections")
	if p1.Valid {
		t.Fatal("expected kv/table validation failure")
	}
	for _, code := range []string{"empty_kv_label", "duplicate_kv_label", "empty_table_column"} {
		if !hasDiag(p1.Diagnostics, code, SeverityError) {
			t.Errorf("missing diagnostic %q in %+v", code, p1.Diagnostics)
		}
	}

	// 2. Explicit empty version, null version, and null keyword element must fail validation.
	for name, body := range map[string]string{
		"empty-ver": `{"$schema":"https://agent-plugins.org/schemas/1.1.0/plugin.schema.json","name":"p-empty-ver","version":""}`,
		"null-ver":  `{"$schema":"https://agent-plugins.org/schemas/1.1.0/plugin.schema.json","name":"p-null-ver","version":null}`,
		"null-kw":   `{"$schema":"https://agent-plugins.org/schemas/1.1.0/plugin.schema.json","name":"p-null-kw","keywords":["ok",null]}`,
	} {
		d := t.TempDir()
		writeFile(t, filepath.Join(d, "plugin.json"), body)
		p := LoadDir(d, name)
		if p.Valid {
			t.Errorf("%s: expected invalid manifest", name)
		}
	}

	// 3. Per-event isolation in hooks.json and top-level-only YAML frontmatter in SKILL.md.
	dir3 := t.TempDir()
	writeFile(t, filepath.Join(dir3, "plugin.json"), `{
		"$schema": "https://agent-plugins.org/schemas/1.1.0/plugin.schema.json",
		"name": "partial-hooks"
	}`)
	writeFile(t, filepath.Join(dir3, "hooks.json"), `{
		"$schema": "https://agent-plugins.org/schemas/1.1.0/hooks.schema.json",
		"hooks": {
			"SessionStart": "not-an-array",
			"Stop": [{"command": "doro"}]
		}
	}`)
	writeFile(t, filepath.Join(dir3, "skills", "nested", "SKILL.md"), "---\nname: top-skill\ndescription: top desc\nmetadata:\n  name: nested-override\n  description: nested desc\n---\nbody\n")
	p3 := LoadDir(dir3, "test:partial")
	if !p3.Valid {
		t.Fatalf("expected valid plugin with partial hooks: %+v", p3.Diagnostics)
	}
	if len(p3.Capabilities.Hooks) != 1 || p3.Capabilities.Hooks[0].Event != "Stop" || !p3.Capabilities.Hooks[0].Valid {
		t.Fatalf("valid Stop hook lost due to malformed SessionStart: %+v", p3.Capabilities.Hooks)
	}
	if len(p3.Capabilities.Skills) != 1 || p3.Capabilities.Skills[0].Name != "top-skill" || p3.Capabilities.Skills[0].Description != "top desc" {
		t.Fatalf("nested YAML overwrote top-level skill metadata: %+v", p3.Capabilities.Skills)
	}
}

func TestReconcileRefreshDeleteAndWorkspaceIsolation(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "doro", "plugins.json")
	wsA := t.TempDir()
	wsB := t.TempDir()

	writeV := func(dir, cmdText string) {
		writeFile(t, filepath.Join(dir, "myplug", "plugin.json"), `{
			"$schema": "https://agent-plugins.org/schemas/1.1.0/plugin.schema.json",
			"name": "shared-name",
			"version": "1.0.0",
			"extensions": {
				"io.github.klarkxy.doro": {
					"apiVersion": "doro.desktop/v0.1",
					"commands": [{"id": "say", "title": "Say", "action": "clipboard.copy", "text": "`+cmdText+`"}],
					"sidebarViews": [{"id": "v", "title": "View", "sections": [{"kind": "text", "body": "`+cmdText+`"}]}]
				}
			}
		}`)
	}
	writeV(wsA, "v1-text")
	writeV(wsB, "wsB-text")

	var lastText string
	views := map[string]int{}
	hooks := HostHooks{
		RegisterView: func(pl *Plugin, v ViewSpec) (func(), error) {
			key := pl.ID + ":" + v.ID
			views[key]++
			removed := false
			return func() {
				if !removed {
					removed = true
					views[key]--
				}
			}, nil
		},
		DispatchCommand: func(_ *Plugin, cmd CommandSpec) error {
			lastText = cmd.Text
			return nil
		},
	}

	mgrA := NewManager(statePath, Discover(nil, SourceRoot{Label: "wsA", Dir: wsA}), hooks)
	if err := mgrA.Enable("shared-name"); err != nil {
		t.Fatal(err)
	}
	if err := mgrA.Pin("shared-name"); err != nil {
		t.Fatal(err)
	}
	if err := mgrA.Commands().Execute(FullCommandID("shared-name", "say")); err != nil || lastText != "v1-text" {
		t.Fatalf("got %q err=%v", lastText, err)
	}

	// Update manifest on disk and reconcile: command must refresh to v2-text!
	writeV(wsA, "v2-text")
	mgrA.Reconcile(Discover(nil, SourceRoot{Label: "wsA", Dir: wsA}))
	if err := mgrA.Commands().Execute(FullCommandID("shared-name", "say")); err != nil || lastText != "v2-text" {
		t.Fatalf("reconcile did not refresh command: got %q err=%v", lastText, err)
	}
	if views["shared-name:v"] != 1 {
		t.Fatalf("reconcile broke pinned view count: %v", views)
	}

	// Workspace B with same plugin name must NOT inherit workspace A's enabled/pinned state!
	mgrB := NewManager(statePath, Discover(nil, SourceRoot{Label: "wsB", Dir: wsB}), hooks)
	if e := mgrB.Lookup("shared-name"); e == nil || e.Enabled || e.Pinned {
		t.Fatalf("workspace B inherited workspace A state: %+v", e)
	}

	// Delete plugin from wsA and reconcile: commands and pinned view must be torn down!
	if err := os.RemoveAll(filepath.Join(wsA, "myplug")); err != nil {
		t.Fatal(err)
	}
	mgrA.Reconcile(Discover(nil, SourceRoot{Label: "wsA", Dir: wsA}))
	if mgrA.Lookup("shared-name") != nil || mgrA.Commands().Count() != 0 || views["shared-name:v"] != 0 {
		t.Fatalf("deleted plugin not torn down: lookup=%v cmds=%d views=%v", mgrA.Lookup("shared-name"), mgrA.Commands().Count(), views)
	}
	_ = mgrA.Close()
	_ = mgrB.Close()
}

func TestP2HookNullArgsIndentedSkillAndRollback(t *testing.T) {
	// 1. Null hook args rejected while valid handler survives; uniformly indented SKILL.md parsed.
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "plugin.json"), `{
		"$schema": "https://agent-plugins.org/schemas/1.1.0/plugin.schema.json",
		"name": "p2-checks"
	}`)
	writeFile(t, filepath.Join(dir, "hooks.json"), `{
		"$schema": "https://agent-plugins.org/schemas/1.1.0/hooks.schema.json",
		"hooks": {
			"Stop": [
				{"command": "doro", "args": [null]},
				{"command": "doro", "args": ["ok"]}
			]
		}
	}`)
	writeFile(t, filepath.Join(dir, "skills", "indented", "SKILL.md"), "---\n  name: indented-skill\n  description: indented desc\n  meta:\n    name: nested-skip\n---\nbody\n")
	p := LoadDir(dir, "test:p2")
	if !p.Valid {
		t.Fatalf("unexpected invalid: %+v", p.Diagnostics)
	}
	if len(p.Capabilities.Hooks) != 2 || p.Capabilities.Hooks[0].Valid || !p.Capabilities.Hooks[1].Valid {
		t.Fatalf("unexpected hook args validation: %+v", p.Capabilities.Hooks)
	}
	if len(p.Capabilities.Skills) != 1 || p.Capabilities.Skills[0].Name != "indented-skill" || p.Capabilities.Skills[0].Description != "indented desc" {
		t.Fatalf("indented skill frontmatter failed: %+v", p.Capabilities.Skills)
	}

	// 2. View registration failure rolls back commands cleanly.
	statePath := filepath.Join(t.TempDir(), "doro", "plugins.json")
	writeFile(t, statePath, `{"version":1,"plugins":{"doro-workbench-sample":{"enabled":true,"pinned":true}}}`)
	mgr := NewManager(statePath, Discover([]*Plugin{BundledSample()}), HostHooks{
		RegisterView: func(_ *Plugin, _ ViewSpec) (func(), error) {
			return nil, os.ErrPermission
		},
	})
	if mgr.Commands().Count() != 0 {
		t.Fatalf("commands leaked after RegisterView failure: %d", mgr.Commands().Count())
	}
	if e := mgr.Lookup("doro-workbench-sample"); e == nil || e.Enabled {
		t.Fatalf("expected plugin disabled after RegisterView rollback: %+v", e)
	}
	// Updating another plugin preserves v1 bundled sample choice when upgrading to v2.
	if err := MergeSaveState(statePath, map[string]PersistedPlugin{"dir::/other::foo": {Enabled: true}}); err != nil {
		t.Fatal(err)
	}
	upgraded := LoadState(statePath)
	if upgraded.Version != 2 || !upgraded.Plugins["bundled::doro-workbench-sample"].Pinned {
		t.Fatalf("v1 bundled sample state lost on v2 upgrade: %+v", upgraded)
	}
}
