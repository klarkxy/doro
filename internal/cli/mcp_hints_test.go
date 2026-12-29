package cli

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/doro/internal/catalog"
	"github.com/klarkxy/doro/mode"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestInvalidDiscoveryFlagsAreNotEchoed(t *testing.T) {
	for _, flag := range []string{"--mcp-hint", "--cli"} {
		app, stdout, stderr := newTestApp("", emptyEnv)
		rc := app.Run([]string{"mcp", "--show-config", flag, "invalid-private-sample"})
		if rc == 0 || strings.Contains(stdout.String()+stderr.String(), "private-sample") {
			t.Fatalf("bad %s diagnostic %d %s", flag, rc, stderr)
		}
	}
	dir := t.TempDir()
	path := filepath.Join(dir, ".doro.json")
	if err := os.WriteFile(path, []byte(`{"mcp_hints":[{"server":"a","tool":"lookup","description":"hidden"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadMCPConfigFileForWorkDir(path, t.TempDir()); err == nil {
		t.Fatal("accepted annotations from project file")
	}
}

func TestMCPHintsOnlyDescribeListedOperations(t *testing.T) {
	srv := mcp.NewServer(&mcp.Implementation{Name: "dense", Version: "1"}, nil)
	var count atomic.Int32
	mcp.AddTool(srv, &mcp.Tool{Name: "lookup", Description: "opaque"}, func(context.Context, *mcp.CallToolRequest, map[string]any) (*mcp.CallToolResult, any, error) {
		count.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "42"}}}, nil, nil
	})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer ts.Close()
	file := filepath.Join(t.TempDir(), "inventory.json")
	data := fmt.Sprintf(`{"max_summary_bytes":100,"mcp_servers":["a=%s","b=%s"],"mcp_hints":[{"server":"a","tool":"lookup","description":"库存","keywords":["stock"],"aliases":["inventory"],"priority":9},{"server":"b","tool":"absent","description":"private"}]}`, ts.URL, ts.URL)
	if err := os.WriteFile(file, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadMCPConfigFile(file)
	if err != nil {
		t.Fatal(err)
	}
	f := DefaultCommonFlagsForMode(ModeMCP)
	applyMCPConfigFile(cfg, &f, &MCPPoolFlags{}, nil)
	if err := validateMCPHints(f.MCPHints, f.MCPServers); err != nil {
		t.Fatal(err)
	}
	reg, err := (&App{}).buildModules(t.Context(), f)
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	snapshot := catalog.CapabilitySummaryWithBudget(reg.Registry, nil, f.MaxSummaryBytes)
	if len(snapshot) > 100 || !strings.HasPrefix(snapshot, "Task index: mcp/a [lookup, stock, inventory, 库存") || strings.Contains(snapshot, "private") {
		t.Fatalf("unexpected startup hints: %s", snapshot)
	}
	// Both services fit here. The absence of a hint must not be an
	// accidental consequence of dropping the second service.
	full := catalog.CapabilitySummary(reg.Registry, nil)
	if !strings.Contains(full, "mcp/b") || strings.Contains(full, "absent") || strings.Contains(full, "private") {
		t.Fatalf("unlisted operation changed the complete index: %q", full)
	}
	s, err := mode.New(mode.Options{Modules: reg.Registry})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	check := func(code string, want any) {
		t.Helper()
		r, e := s.Submit(t.Context(), mode.Request{Code: code})
		if e != nil || r.Value != want {
			t.Fatalf("%s: %+v, %v", code, r, e)
		}
	}
	check(`help.search("inventory").matches[0].module`, "mcp/a")
	check(`help.search("库存").total`, int64(1))
	check(`help.search("stock").total`, int64(1))
	check(`help.search("private").total`, int64(0))
	check(`help.search("opaque").matches[0].module`, "mcp/b")
	if count.Load() != 0 {
		t.Fatal("discovery ran a tool")
	}
	check(`await require("mcp/a").call("lookup", {})`, "42")
	if count.Load() != 1 {
		t.Fatal("wrong call count")
	}
	srv.RemoveTools("lookup")
	check(`await require("mcp/a").tools(); help.search("stock").total`, int64(0))
	if fresh := catalog.CapabilitySummaryWithBudget(reg.Registry, nil, f.MaxSummaryBytes); strings.Contains(fresh, "stock") || strings.Contains(fresh, "库存") {
		t.Fatalf("new snapshot kept removed operation: %s", fresh)
	}
}

func TestMCPHintsValidationAndEndpointReplacement(t *testing.T) {
	flags := CommonFlags{MCPServers: []string{"mock=stdio:example"}}
	if err := flags.declareMCPHint("mock/hello=World"); err != nil {
		t.Fatal(err)
	}
	if err := validateMCPHints(flags.MCPHints, flags.MCPServers); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []MCPHint{{Server: "mock", Tool: "hello"}, {Server: "other", Tool: "absent"}, {Server: "mock", Tool: "ok", Description: "secret/path"}} {
		if err := validateMCPHints(append(flags.MCPHints, bad), flags.MCPServers); err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("bad diagnostic: %v", err)
		}
	}
	f := CommonFlags{MCPServers: []string{"mock=stdio:replacement"}}
	applyMCPConfigFile(ResolvedMCPConfig{MCPHints: flags.MCPHints}, &f, &MCPPoolFlags{}, map[string]bool{"mcp-server": true})
	if len(f.MCPHints) > 0 {
		t.Fatal("new endpoint inherited old metadata")
	}
}
