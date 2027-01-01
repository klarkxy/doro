package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/cli"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/mode"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestIntegrationsPluginBundleConsistency(t *testing.T) {
	// 1. Standalone universal skill and plugin-bundled skill must remain byte-identical.
	srcSkillPath := filepath.Join("integrations", "doro-mode", "SKILL.md")
	bundledSkillPath := filepath.Join("integrations", "doro-plugin", "skills", "doro-mode", "SKILL.md")
	srcSkill, err := os.ReadFile(srcSkillPath)
	if err != nil {
		t.Fatalf("read %s: %v", srcSkillPath, err)
	}
	bundledSkill, err := os.ReadFile(bundledSkillPath)
	if err != nil {
		t.Fatalf("read %s: %v", bundledSkillPath, err)
	}
	if !bytes.Equal(srcSkill, bundledSkill) {
		t.Fatalf("%s and %s diverged; keep them byte-identical", srcSkillPath, bundledSkillPath)
	}

	// Read the two plain scalar fields the Skill publishes. No YAML dependency.
	front, _, closed := strings.Cut(strings.ReplaceAll(string(srcSkill), "\r\n", "\n"), "\n---\n")
	if !closed || !strings.HasPrefix(front, "---\n") {
		t.Fatal("missing Skill front matter")
	}
	var name, description string
	for _, line := range strings.Split(front, "\n") {
		key, value, _ := strings.Cut(line, ":")
		switch key {
		case "name":
			name = strings.TrimSpace(value)
		case "description":
			description = strings.TrimSpace(value)
		}
	}
	if name != "doro-mode" || name != filepath.Base(filepath.Dir(srcSkillPath)) || name != filepath.Base(filepath.Dir(bundledSkillPath)) {
		t.Fatalf("Skill name %q must match both doro-mode directories", name)
	}
	for _, base := range []string{"integrations", "integrations/doro-plugin/skills"} {
		old := filepath.Join(base, "doro-code-mode")
		if _, err := os.Lstat(old); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("legacy Skill must be absent at %s (stat error: %v)", old, err)
		}
	}
	for _, path := range []string{"README.md", "integrations/README.md", "integrations/doro-plugin/README.md", "integrations/doro-plugin/rules/AGENTS.md"} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		doc := strings.ToLower(string(raw))
		if !strings.Contains(doc, name) || strings.Contains(doc, "doro-code-mode") || strings.Contains(doc, "doro code mode") {
			t.Errorf("check doro mode references in %s; keep legacy spellings in MIGRATION.md", path)
		}
	}

	// 2. Validate Agent Plugins 1.1.0 plugin.json closed top-level schema.
	pluginJSONPath := filepath.Join("integrations", "doro-plugin", "plugin.json")
	pluginRaw, err := os.ReadFile(pluginJSONPath)
	if err != nil {
		t.Fatalf("read %s: %v", pluginJSONPath, err)
	}
	var pluginMap map[string]any
	if err := json.Unmarshal(pluginRaw, &pluginMap); err != nil {
		t.Fatalf("unmarshal %s: %v", pluginJSONPath, err)
	}
	if got, _ := pluginMap["$schema"].(string); got != "https://agent-plugins.org/schemas/1.1.0/plugin.schema.json" {
		t.Fatalf("plugin.json $schema = %q, want Agent Plugins 1.1.0 plugin schema", got)
	}
	if got, _ := pluginMap["name"].(string); got != "doro" {
		t.Fatalf("plugin.json name = %q, want %q", got, "doro")
	}
	pluginDescription, _ := pluginMap["description"].(string)
	for _, term := range []string{"doro mode", "run_code", "persistent JavaScript window", "batch", "cross-turn"} {
		if !strings.Contains(description, term) || !strings.Contains(pluginDescription, term) {
			t.Errorf("Skill and plugin descriptions should both mention %q", term)
		}
	}
	keywords, _ := pluginMap["keywords"].([]any)
	if !slices.Contains(keywords, any("code-mode")) {
		t.Error("plugin should retain the generic code-mode keyword")
	}
	allowedPluginKeys := map[string]bool{
		"$schema":           true,
		"name":              true,
		"version":           true,
		"displayName":       true,
		"description":       true,
		"author":            true,
		"homepage":          true,
		"repository":        true,
		"license":           true,
		"privacyPolicyUrl":  true,
		"termsOfServiceUrl": true,
		"keywords":          true,
		"extensions":        true,
	}
	for k := range pluginMap {
		if !allowedPluginKeys[k] {
			t.Fatalf("plugin.json contains unrecognized Agent Plugins 1.1.0 top-level key %q", k)
		}
	}

	// 3. Validate Agent Plugins 1.1.0 mcp.json closed schema and parity with mcp_config.json.
	mcpJSONPath := filepath.Join("integrations", "doro-plugin", "mcp.json")
	mcpRaw, err := os.ReadFile(mcpJSONPath)
	if err != nil {
		t.Fatalf("read %s: %v", mcpJSONPath, err)
	}
	var mcpDoc struct {
		Schema     string `json:"$schema"`
		MCPServers map[string]struct {
			Type    string   `json:"type"`
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(mcpRaw, &mcpDoc); err != nil {
		t.Fatalf("unmarshal %s: %v", mcpJSONPath, err)
	}
	if mcpDoc.Schema != "https://agent-plugins.org/schemas/1.1.0/mcp.schema.json" {
		t.Fatalf("mcp.json $schema = %q, want Agent Plugins 1.1.0 mcp schema", mcpDoc.Schema)
	}
	var mcpTop map[string]any
	if err := json.Unmarshal(mcpRaw, &mcpTop); err != nil {
		t.Fatalf("unmarshal top-level %s: %v", mcpJSONPath, err)
	}
	if len(mcpTop) != 2 {
		t.Fatalf("mcp.json must have exactly $schema and mcpServers at top level, got keys: %v", mcpTop)
	}
	modeSrv, ok := mcpDoc.MCPServers["mode"]
	if !ok {
		t.Fatalf("mcp.json missing mcpServers.mode")
	}
	if modeSrv.Type != "stdio" || modeSrv.Command == "" {
		t.Fatalf("mcp.json mcpServers.mode must be stdio with non-empty command, got %+v", modeSrv)
	}

	mcpCfgPath := filepath.Join("integrations", "doro-plugin", "mcp_config.json")
	mcpCfgRaw, err := os.ReadFile(mcpCfgPath)
	if err != nil {
		t.Fatalf("read %s: %v", mcpCfgPath, err)
	}
	var mcpCfgDoc struct {
		MCPServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(mcpCfgRaw, &mcpCfgDoc); err != nil {
		t.Fatalf("unmarshal %s: %v", mcpCfgPath, err)
	}
	compatSrv, ok := mcpCfgDoc.MCPServers["mode"]
	if !ok {
		t.Fatalf("mcp_config.json missing mcpServers.mode")
	}
	if compatSrv.Command != modeSrv.Command || !reflect.DeepEqual(compatSrv.Args, modeSrv.Args) {
		t.Fatalf("mcp_config.json mode server (%q %v) drifted from mcp.json (%q %v)",
			compatSrv.Command, compatSrv.Args, modeSrv.Command, modeSrv.Args)
	}

	// 4. Verify official MCP templates and Skill use HostCaps (--cap / host_caps)
	// and never guide users to removed --preset / "presets" / coding / readonly facades.
	hasLegacyPresetArg := func(args []string) bool {
		for _, arg := range args {
			if arg == "--preset" || strings.HasPrefix(arg, "--preset=") ||
				arg == "-preset" || strings.HasPrefix(arg, "-preset=") {
				return true
			}
		}
		return false
	}
	for _, args := range [][]string{modeSrv.Args, compatSrv.Args} {
		if hasLegacyPresetArg(args) {
			t.Fatalf("plugin MCP template must not pass removed --preset flag: %v", args)
		}
		if idx := slices.Index(args, "--cap"); idx < 0 || idx+1 >= len(args) || args[idx+1] != "fs,exec" {
			t.Fatalf("plugin MCP template must pass --cap fs,exec, got %v", args)
		}
	}
	dotMCPPath := filepath.Join("integrations", ".mcp.json")
	dotMCPRaw, err := os.ReadFile(dotMCPPath)
	if err != nil {
		t.Fatalf("read %s: %v", dotMCPPath, err)
	}
	var dotMCPDoc struct {
		MCPServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(dotMCPRaw, &dotMCPDoc); err != nil {
		t.Fatalf("unmarshal %s: %v", dotMCPPath, err)
	}
	if doroSrv, ok := dotMCPDoc.MCPServers["doro"]; !ok || hasLegacyPresetArg(doroSrv.Args) {
		t.Fatalf("%s must define doro server without --preset, got %+v", dotMCPPath, dotMCPDoc.MCPServers)
	} else if idx := slices.Index(doroSrv.Args, "--cap"); idx < 0 || idx+1 >= len(doroSrv.Args) || doroSrv.Args[idx+1] != "fs,exec" {
		t.Fatalf("%s must pass --cap fs,exec, got %v", dotMCPPath, doroSrv.Args)
	}

	exampleCfgPath := filepath.Join("integrations", "doro.mcp.example.json")
	exampleCfgRaw, err := os.ReadFile(exampleCfgPath)
	if err != nil {
		t.Fatalf("read %s: %v", exampleCfgPath, err)
	}
	var exampleCfg map[string]any
	if err := json.Unmarshal(exampleCfgRaw, &exampleCfg); err != nil {
		t.Fatalf("unmarshal %s: %v", exampleCfgPath, err)
	}
	if _, legacy := exampleCfg["presets"]; legacy {
		t.Fatalf("%s must not contain removed presets field", exampleCfgPath)
	}
	capsRaw, ok := exampleCfg["host_caps"].([]any)
	if !ok || !reflect.DeepEqual(capsRaw, []any{"fs", "exec"}) {
		t.Fatalf("%s host_caps = %#v, want [\"fs\", \"exec\"]", exampleCfgPath, exampleCfg["host_caps"])
	}
	resolvedDev, err := cli.LoadMCPConfigFile(exampleCfgPath)
	if err != nil {
		t.Fatalf("LoadMCPConfigFile(%s): %v", exampleCfgPath, err)
	}
	if !resolvedDev.HostCapsSet || !resolvedDev.HostCaps.Equal(hostcap.FullLocal()) {
		t.Fatalf("%s resolved host_caps = %s, want fs,exec,env", exampleCfgPath, resolvedDev.HostCaps)
	}

	readonlyCfgPath := filepath.Join("integrations", "doro.mcp.readonly.example.json")
	resolvedRO, err := cli.LoadMCPConfigFile(readonlyCfgPath)
	if err != nil {
		t.Fatalf("LoadMCPConfigFile(%s): %v", readonlyCfgPath, err)
	}
	if !resolvedRO.HostCapsSet || !resolvedRO.HostCaps.Equal(hostcap.ReadOnly()) {
		t.Fatalf("%s resolved host_caps = %s, want fs:read", readonlyCfgPath, resolvedRO.HostCaps)
	}
	if resolvedRO.ConfineWorkDir == nil || !*resolvedRO.ConfineWorkDir {
		t.Fatalf("%s should default confine_workdir=true", readonlyCfgPath)
	}
	if !resolvedRO.ApprovalSet || resolvedRO.Approval != approval.ModeReadOnly {
		t.Fatalf("%s approval = %q (set=%t), want readonly", readonlyCfgPath, resolvedRO.Approval, resolvedRO.ApprovalSet)
	}

	skillText := string(srcSkill)
	for _, forbidden := range []string{"--preset", `"presets"`, `require("coding")`, `require("readonly")`} {
		if strings.Contains(skillText, forbidden) {
			t.Fatalf("%s contains removed contract token %q", srcSkillPath, forbidden)
		}
	}
	for _, required := range []string{
		"--cap fs:read",
		"--cap fs,exec",
		"session.diff(",
		"exec.start(",
		"exec.waitReady(",
		"exec.logs(",
		"exec.stop(",
		"`receipts`",
		"`diff_summary`",
		"`reconcile`",
		"approval_required",
	} {
		if !strings.Contains(skillText, required) {
			t.Fatalf("%s missing required Wave 2B/3 guidance token %q", srcSkillPath, required)
		}
	}

	// Verify HOSTS.md, MIGRATION.md, and plugin README document read-only vs dev
	// profiles and clean Codex/Antigravity disable + rollback without duplicates.
	hostsRaw, err := os.ReadFile(filepath.Join("integrations", "HOSTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	hostsText := string(hostsRaw)
	for _, tok := range []string{"--cap fs:read", "--cap fs,exec", "agy plugin disable", "enabled = false", "Rollback", "doro doctor"} {
		if !strings.Contains(hostsText, tok) {
			t.Errorf("integrations/HOSTS.md missing %q", tok)
		}
	}

	migrationRaw, err := os.ReadFile(filepath.Join("integrations", "MIGRATION.md"))
	if err != nil {
		t.Fatal(err)
	}
	migrationText := string(migrationRaw)
	for _, tok := range []string{"doro.mcp.readonly.example.json", "doro.mcp.example.json", "agy plugin disable", "codex mcp list", "session.diff(", "reconcile"} {
		if !strings.Contains(migrationText, tok) {
			t.Errorf("integrations/MIGRATION.md missing %q", tok)
		}
	}

	pluginReadmeRaw, err := os.ReadFile(filepath.Join("integrations", "doro-plugin", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	pluginReadmeText := string(pluginReadmeRaw)
	for _, tok := range []string{"--cap fs:read", "--cap fs,exec", "session.diff(", "exec.start", "receipts", "agy plugin disable", "Rollback"} {
		if !strings.Contains(pluginReadmeText, tok) {
			t.Errorf("integrations/doro-plugin/README.md missing %q", tok)
		}
	}

	// Scope `.cwd(` check strictly to the `$` chain documentation lines so valid
	// `process.cwd()` examples elsewhere in SKILL.md / API.md remain allowed.
	checkDollarDocLine := func(path, content, marker string) {
		t.Helper()
		idx := strings.Index(content, marker)
		if idx < 0 {
			t.Fatalf("%s missing $ documentation marker %q", path, marker)
		}
		lineEnd := strings.IndexByte(content[idx:], '\n')
		section := content[idx:]
		if lineEnd >= 0 {
			// Inspect the marker block up to the next blank line or next top-level bullet.
			if nextBullet := strings.Index(content[idx+1:], "\n- "); nextBullet >= 0 {
				section = content[idx : idx+1+nextBullet]
			}
		}
		if strings.Contains(section, ".cwd(") {
			t.Fatalf("%s $ documentation advertises nonexistent .cwd(...) chain method:\n%s", path, section)
		}
	}
	checkDollarDocLine(srcSkillPath, skillText, "``$`cmd ${arg}` ``")
	apiRaw, err := os.ReadFile("API.md")
	if err != nil {
		t.Fatalf("read API.md: %v", err)
	}
	checkDollarDocLine("API.md", string(apiRaw), "`` $`...` ``")

	// Mount the real `$` module in a JS VM and verify wrapper methods match SKILL.md
	// (rather than matching source comments), and confirm wrapper.cwd is undefined.
	ctx := context.Background()
	buildRes, err := hostcap.Build(ctx, hostcap.HostCaps{Exec: true}.Normalize(), hostcap.ApplyOptions{
		WorkDir:   t.TempDir(),
		TrustMode: true,
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build(exec): %v", err)
	}
	defer buildRes.Close()
	sess, err := mode.New(buildRes.ApplyModeOptions(mode.Options{}))
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	if err := hostcap.BootstrapSession(ctx, sess, buildRes.BootstrapScripts); err != nil {
		t.Fatalf("BootstrapSession: %v", err)
	}
	evalRes, err := sess.Submit(ctx, mode.Request{Code: `
		const w = require("$")` + "`dummy-unstarted-cmd`" + `;
		const methods = ["env", "nothrow", "quiet", "timeout", "stdin", "text", "lines", "json", "bytes"];
		({
			missing: methods.filter(m => typeof w[m] !== "function"),
			hasCwd: typeof w.cwd !== "undefined",
		})
	`})
	if err != nil || evalRes.Status != mode.StatusCompleted {
		t.Fatalf("inspect real $ wrapper failed: res=%+v err=%v", evalRes, err)
	}
	got, _ := evalRes.Value.(map[string]any)
	if missing, _ := got["missing"].([]any); len(missing) != 0 {
		t.Fatalf("real $ wrapper missing documented methods: %v", missing)
	}
	if hasCwd, _ := got["hasCwd"].(bool); hasCwd {
		t.Fatalf("real $ wrapper unexpectedly defines .cwd")
	}
	for _, method := range []string{".env(", ".nothrow(", ".quiet(", ".timeout(", ".stdin(", ".text(", ".lines(", ".json(", ".bytes("} {
		if !strings.Contains(skillText, method) {
			t.Fatalf("%s missing documented $ method %q", srcSkillPath, method)
		}
	}
}
