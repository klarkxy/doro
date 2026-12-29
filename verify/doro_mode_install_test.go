package verify

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Execute the published examples verbatim, including on CRLF checkouts.
func integrationExample(t *testing.T, file, info string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(verifyRepoRoot(t), "integrations", file))
	if err != nil {
		t.Fatal(err)
	}
	doc := strings.ReplaceAll(string(raw), "\r\n", "\n")
	start := "```" + info + "\n"
	_, rest, found := strings.Cut(doc, start)
	code, _, closed := strings.Cut(rest, "\n```")
	if !found || !closed || strings.Count(doc, start) != 1 {
		t.Fatalf("expected a single fenced %q example in %s", info, file)
	}
	return code
}

// Read the installed files too. A host's plugin inventory cannot tell us
// what description its configured subprocess would actually return.
func modeServerArgs(t *testing.T, file, key string) []string {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		MCPServers map[string]struct {
			Command string
			Args    []string
			Tools   map[string]struct{ Eager bool }
		}
	}
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatal(err)
	}
	srv := config.MCPServers[key]
	if len(config.MCPServers) != 1 || srv.Command != "doro" || len(srv.Args) == 0 || srv.Args[0] != "mcp" {
		t.Fatalf("expected one doro mcp server under %q in %s", key, file)
	}
	if key == "mode" && filepath.Base(file) == "mcp_config.json" && !srv.Tools["run_code"].Eager {
		t.Fatal("Antigravity compatibility template lost tools.run_code.eager")
	}
	return srv.Args
}

// Use the same published arguments and receipt checks for direct stdio
// and for host APIs that actually support invoking an MCP tool.
func checkModeWindow(t *testing.T, call func(map[string]any) mcpserver.RunCodeOutput) {
	t.Helper()
	examples := strings.Split(integrationExample(t, "MIGRATION.md", "jsonl"), "\n")
	if len(examples) != 2 {
		t.Fatalf("expected two run_code calls, got %d", len(examples))
	}
	var turns [2]mcpserver.RunCodeOutput
	for i, line := range examples {
		var args map[string]any
		if err := json.Unmarshal([]byte(line), &args); err != nil {
			t.Fatal(err)
		}
		out := call(args)
		if out.Status != "completed" || out.TurnSeq != int64(i+1) || out.Session != args["session"] ||
			out.Error != nil || out.SessionRebuilt || out.SessionClosed {
			t.Fatalf("unexpected call %d: status=%s, turn=%d", i+1, out.Status, out.TurnSeq)
		}
		turns[i] = out
	}
	a, b := turns[0], turns[1]
	if a.HasResult || !b.HasResult || b.Result != float64(43) ||
		a.Session == "" || a.Session != b.Session || a.SessionID == "" || a.SessionID != b.SessionID ||
		a.VMGeneration != 1 || b.VMGeneration != a.VMGeneration {
		t.Fatal("expected declaration then 43 in one named window and VM")
	}
	t.Log("run_code: completed twice in the same window, turns 1/2, generation 1, result 43")
}

func checkModeDescription(t *testing.T, field, value string, withCLI bool) {
	t.Helper()
	for _, term := range []string{"help.search", "filesystem", "subprocess", "workspace"} {
		if !strings.Contains(value, term) {
			t.Fatalf("%s missing %q", field, term)
		}
	}
	for _, term := range []string{"shopctl", "金额格式化"} {
		if strings.Contains(value, term) != withCLI {
			t.Fatalf("%s: expected %q present=%t", field, term, withCLI)
		}
	}
}

const shopCLIHint = "shopctl=金额格式化 format currency"

func addShopStub(t *testing.T, path string) {
	t.Helper()
	// An empty executable is sufficient for a PATH lookup. Never run it.
	// Keep it on PATH in both arms to catch accidental implicit discovery.
	name := "shopctl"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if err := os.WriteFile(filepath.Join(path, name), nil, 0700); err != nil {
		t.Fatal(err)
	}
}

func checkModeStdio(t *testing.T, bin string, args []string, withCLI bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	home, path := t.TempDir(), t.TempDir()
	addShopStub(t, path)
	if withCLI {
		args = append(args, "--cli", shopCLIHint)
	}
	env := []string{"HOME=" + home, "USERPROFILE=" + home, "APPDATA=" + home, "LOCALAPPDATA=" + home,
		"XDG_CONFIG_HOME=" + home, "TEMP=" + home, "TMP=" + home, "TMPDIR=" + home, "PATH=" + path, "PATHEXT=.EXE"}
	p := startRealMCPSubprocess(t, ctx, bin, env, t.TempDir(), args...)
	init := p.session.InitializeResult()
	if init == nil || init.ServerInfo == nil || init.ServerInfo.Name != "doro" {
		t.Fatal("expected doro in the SDK session metadata")
	}
	list, err := p.session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if list.NextCursor != "" || len(list.Tools) != 1 || list.Tools[0].Name != "run_code" {
		t.Fatal("expected exactly one run_code tool")
	}
	checkModeDescription(t, "server instructions", init.Instructions, withCLI)
	checkModeDescription(t, "run_code.description", list.Tools[0].Description, withCLI)
	t.Logf("stdio protocol %s: server instructions and run_code.description include fs,exec tasks, help.search, declared CLI=%t", init.ProtocolVersion, withCLI)
	call := func(args map[string]any) mcpserver.RunCodeOutput {
		t.Helper()
		res, err := p.session.CallTool(ctx, &mcp.CallToolParams{Name: "run_code", Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		if res.IsError {
			t.Fatal("run_code returned an MCP error")
		}
		return decodeMCPOutput(t, res)
	}
	checkModeWindow(t, call)
	checkModeSearch(t, call, withCLI)
	if err := p.CloseGracefully(5 * time.Second); err != nil {
		t.Fatal(err)
	}
}

func checkModeSearch(t *testing.T, call func(map[string]any) mcpserver.RunCodeOutput, withCLI bool) {
	t.Helper()
	// Inspect the live index separately from metadata seen before tools/call.
	for _, query := range []string{"金额格式化", "shopctl"} {
		out := call(map[string]any{
			"inputs": map[string]any{"q": query},
			"code": `const page = help.search(inputs.q);
				if (page.partial || page.truncated) throw Error("incomplete search");
				page.matches.filter(m => m.source === "cli" && m.name === "shopctl").length`,
		})
		want := 0
		if withCLI {
			want = 1
		}
		if out.Status != "completed" || out.Result != float64(want) {
			t.Fatalf("help.search(%q): got %v, want %d shopctl matches", query, out.Result, want)
		}
	}
}

func TestDoroModeInstallTemplates(t *testing.T) {
	bin := buildSharedDoroBinary(t)
	for _, tc := range []struct{ file, key string }{
		{".mcp.json", "doro"},
		{"doro-plugin/mcp.json", "mode"},
		{"doro-plugin/mcp_config.json", "mode"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			args := modeServerArgs(t, filepath.Join(verifyRepoRoot(t), "integrations", tc.file), tc.key)
			// Only substitute the local binary in the first arm.
			checkModeStdio(t, bin, args, false)
			t.Run("declared-cli", func(t *testing.T) { checkModeStdio(t, bin, args, true) })
		})
	}
}
