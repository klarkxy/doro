package mcpserver

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestMCPServerDoesNotExposeSubagentAndKeepsSingleRunCodeTool verifies #456:
//   - `doro mcp` exposes ONLY ONE tool (`run_code`).
//   - `require("subagent")` is NOT mounted or discoverable in MCP sessions.
func TestMCPServerDoesNotExposeSubagentAndKeepsSingleRunCodeTool(t *testing.T) {
	srv, err := New(Config{
		TrustMode:      true,
		DisableReaper:  true,
		DisableArchive: true,
	})
	if err != nil {
		t.Fatalf("mcpserver.New: %v", err)
	}
	cs, _, cleanup := connectTestClient(t, srv)
	defer cleanup()

	// 1. tools/list MUST contain strictly 1 tool: `run_code`.
	toolsRes, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(toolsRes.Tools) != 1 || toolsRes.Tools[0].Name != RunCodeToolName {
		names := make([]string, len(toolsRes.Tools))
		for i, tool := range toolsRes.Tools {
			names[i] = tool.Name
		}
		t.Fatalf("MCP server must expose ONLY [%s], got %v", RunCodeToolName, names)
	}

	// 2. require("subagent") MUST fail in MCP sessions and help() MUST NOT list "subagent".
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"code": `
				let reqErr = "";
				try {
					require("subagent");
				} catch (e) {
					reqErr = String(e);
				}
				const h = String(help());
				({ reqErr, hasSubagentHelp: h.includes("subagent") })
			`,
		},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	raw, _ := json.Marshal(res)
	out := string(raw)
	if strings.Contains(out, `"reqErr":""`) || (!strings.Contains(out, "module not found") && !strings.Contains(out, "capability not found")) {
		t.Fatalf("expected require('subagent') to throw module-not-found in MCP session; raw=%s", out)
	}
	if strings.Contains(out, `"hasSubagentHelp":true`) {
		t.Fatalf("MCP help() unexpectedly advertised subagent capability: %s", out)
	}
}
