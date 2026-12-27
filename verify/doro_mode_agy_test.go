package verify

import (
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var agyBinary = flag.String("agy-bin", "", "absolute path to agy for the offline plugin test")

type agyPlugin struct {
	Name, Path                string
	Enabled                   bool
	Skills, Rules, MCPServers []string
}

func TestDoroModeAntigravity(t *testing.T) {
	h := newModeHost(t, *agyBinary, "agy-bin")
	current := filepath.Join(t.TempDir(), "current")
	h.must(os.CopyFS(current, os.DirFS(filepath.Join(h.templates, "doro-plugin"))))
	config := filepath.Join(h.home, ".gemini", "config")
	active := filepath.Join(config, "plugins", "doro")
	list := func() []agyPlugin {
		t.Helper()
		var plugins []agyPlugin
		h.inventory(&plugins, "plugin", "list", "--json")
		return plugins
	}
	check := func(enabled bool, skills ...string) {
		t.Helper()
		plugins := list()
		if len(plugins) != 1 || plugins[0].Name != "doro" || filepath.Clean(plugins[0].Path) != active {
			t.Fatal("expected exactly one plugin at the temporary install path")
		}
		p := plugins[0]
		slices.Sort(p.Skills)
		slices.Sort(skills)
		if p.Enabled != enabled || !slices.Equal(p.Skills, skills) ||
			!slices.Equal(p.Rules, []string{"AGENTS.md"}) || !slices.Equal(p.MCPServers, []string{"mode"}) {
			t.Fatalf("unexpected plugin inventory, expected enabled=%t skills=%v rules=AGENTS.md mcp=mode", enabled, skills)
		}
		for _, id := range skills {
			if h.read(filepath.Join(active, "skills", id, "SKILL.md")) != h.skill(id) {
				t.Fatalf("installed Skill %q differs from the matching standalone copy", id)
			}
		}
		t.Logf("agy plugin list: doro enabled=%t skills=%v rules=AGENTS.md mcp=mode", enabled, skills)
	}
	validate := func(dir string) {
		t.Helper()
		var report struct {
			Name             string
			AgentPluginsSpec bool
			Components       struct{ MCPServers, Rules, Skills int }
		}
		h.inventory(&report, "plugin", "validate", dir, "--strict", "--json")
		c := report.Components
		if report.Name != "doro" || !report.AgentPluginsSpec || c.MCPServers != 1 || c.Rules != 1 || c.Skills != 1 {
			t.Fatal("expected strict Agent Plugins validation with one server, rule and Skill")
		}
	}
	checkInstalled := func() {
		t.Helper()
		validate(active)
		for _, file := range []string{"mcp.json", "mcp_config.json"} {
			if h.read(filepath.Join(active, file)) != h.read(filepath.Join(current, file)) {
				t.Fatalf("installed %s differs from the shipped registration", file)
			}
			// agy has no direct tools/call subcommand. Use an independent
			// MCP client with the installed arguments, never a model prompt.
			checkModeStdio(t, h.bin, modeServerArgs(t, filepath.Join(active, file), "mode"), false)
		}
	}

	// Verify the discovery root by a manual copy before any CLI mutation.
	h.must(os.CopyFS(active, os.DirFS(current)))
	check(true, modeSkill)
	h.run("plugin", "uninstall", "doro")
	if len(list()) != 0 {
		t.Fatal("plugin still listed after uninstall")
	}
	validate(current)
	h.run("plugin", "install", current)
	check(true, modeSkill)
	checkInstalled()
	h.run("plugin", "disable", "doro")
	check(false, modeSkill)
	h.run("plugin", "install", current)
	check(false, modeSkill)
	h.run("plugin", "enable", "doro")
	check(true, modeSkill)

	// Standalone and plugin registrations have different inventories.
	standalone := func(state string) {
		t.Helper()
		var rows [][]string
		for line := range strings.Lines(h.run("mcp", "list")) {
			fields := strings.Fields(line)
			if len(fields) > 0 && (fields[0] == "doro" || fields[0] == "mode") {
				rows = append(rows, fields)
			}
		}
		if state == "" {
			if len(rows) != 0 {
				t.Fatal("unexpected standalone provider")
			}
			return
		}
		want := []string{"doro", "stdio", state, "doro", "mcp", "--preset", "coding"}
		if len(rows) != 1 || !slices.Equal(rows[0], want) {
			t.Fatalf("expected exactly one standalone doro registration (%s)", state)
		}
		t.Logf("agy mcp list: doro stdio %s", state)
	}
	standalone("")
	for range 2 {
		h.run("mcp", "add", "doro", "--", "doro", "mcp", "--preset", "coding")
	}
	standalone("enabled")
	check(true, modeSkill)
	h.run("mcp", "disable", "doro")
	standalone("disabled")
	h.run("mcp", "enable", "doro")
	standalone("enabled")
	checkModeStdio(t, h.bin, modeServerArgs(t, filepath.Join(config, "mcp_config.json"), "doro"), false)
	h.run("mcp", "remove", "doro")
	standalone("")
	check(true, modeSkill)

	// Reproduce a stale directory left by a manual overlay, then replace
	// the entire bundle via the CLI and check rollback from a full backup.
	legacy := filepath.Join(t.TempDir(), "legacy")
	h.must(os.CopyFS(legacy, os.DirFS(current)))
	skills := filepath.Join(legacy, "skills")
	h.must(os.Rename(filepath.Join(skills, modeSkill), filepath.Join(skills, legacyModeSkill)))
	h.write(filepath.Join(skills, legacyModeSkill, "SKILL.md"), h.skill(legacyModeSkill))
	rule := filepath.Join("rules", "AGENTS.md")
	shipped := h.read(filepath.Join(current, rule))
	if !strings.Contains(shipped, modeSkill) || strings.Contains(shipped, legacyModeSkill) {
		t.Fatal("the routing rule must reference the current Skill")
	}
	const custom = "\nKeep this synthetic project convention.\n"
	previous := strings.ReplaceAll(shipped, modeSkill, legacyModeSkill) + custom
	h.write(filepath.Join(legacy, rule), previous)
	h.run("plugin", "uninstall", "doro")
	h.run("plugin", "install", legacy)
	check(true, legacyModeSkill)
	checkInstalled()
	backup := filepath.Join(t.TempDir(), "backup")
	h.must(os.CopyFS(backup, os.DirFS(active)))
	if h.read(filepath.Join(backup, rule)) != previous {
		t.Fatal("backup lost the custom rule")
	}
	h.write(filepath.Join(active, "skills", modeSkill, "SKILL.md"), h.skill(modeSkill))
	check(true, legacyModeSkill, modeSkill)
	h.run("plugin", "install", current)
	check(true, modeSkill)
	activeRule := filepath.Join(active, rule)
	if h.read(activeRule) != shipped {
		t.Fatal("expected a whole-bundle replacement of the legacy routing rule")
	}
	// Manual reapplication, distinct from what agy preserved on install.
	h.write(activeRule, shipped+custom)
	checkInstalled()
	if h.read(activeRule) != strings.ReplaceAll(previous, legacyModeSkill, modeSkill) {
		t.Fatal("unexpected change outside the Skill reference")
	}
	h.run("plugin", "install", backup)
	check(true, legacyModeSkill)
	if h.read(activeRule) != previous {
		t.Fatal("rollback lost the legacy reference or custom rule")
	}
	checkInstalled()
}
