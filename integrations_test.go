package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestIntegrationsPluginBundleConsistency(t *testing.T) {
	// 1. Standalone universal skill and plugin-bundled skill must remain byte-identical.
	srcSkillPath := filepath.Join("integrations", "doro-code-mode", "SKILL.md")
	bundledSkillPath := filepath.Join("integrations", "doro-plugin", "skills", "doro-code-mode", "SKILL.md")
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
}
