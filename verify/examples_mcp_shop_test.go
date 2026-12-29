package verify

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const shopDeclaration = "shopctl=金额格式化 format currency"
const shopFormatterResult = `{"formatter":"cli:exec:shopctl","receipt":"package:receipt:receipt"}`

// Unix PATH has no escape for ':'. Keep the executable on the caller's
// filesystem. Only the link needs a PATH-safe name, even on a noexec /tmp.
func shopctlDir(t *testing.T, dir string) string {
	t.Helper()
	if runtime.GOOS == "windows" || !strings.ContainsRune(dir, os.PathListSeparator) {
		return dir
	}
	root := os.TempDir()
	if !filepath.IsAbs(root) || strings.ContainsRune(root, os.PathListSeparator) {
		root = "/tmp"
	}
	safe, err := os.MkdirTemp(root, "doro-shopctl-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(safe); err != nil {
			t.Error(err)
		}
	})
	link := filepath.Join(safe, "bin")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	return link
}

// Build the real cents command used by verify/eval, outside the workspace.
func buildShopctl(t *testing.T) string {
	t.Helper()
	dir := shopctlDir(t, t.TempDir())
	exe := filepath.Join(dir, "shopctl")
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "test", "-c", "-o", exe, "./verify/eval")
	cmd.Dir = verifyRepoRoot(t)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOPROXY=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build shopctl: %v\n%s", err, out)
	}
	return dir
}

// Only the child sees this PATH. Record actual argv, including startup probes.
func (ws *exampleWorkspace) useShopctl(t *testing.T, dir string) func(...string) {
	t.Helper()
	// Startup LookPath and the window's exec.run both use filepath.SplitList.
	path := dir
	if runtime.GOOS == "windows" && strings.ContainsRune(dir, os.PathListSeparator) {
		path = `"` + dir + `"`
	}
	if dirs := filepath.SplitList(path); len(dirs) != 1 || dirs[0] != dir || !filepath.IsAbs(dir) {
		t.Fatalf("shopctl needs a single absolute PATH entry, got %q", path)
	}
	trace := filepath.Join(t.TempDir(), "calls.jsonl")
	if err := os.WriteFile(trace, nil, 0600); err != nil {
		t.Fatal(err)
	}
	ws.env = append(ws.env, "PATH="+path, "PATHEXT=.EXE", "NoDefaultCurrentDirectoryInExePath=1", "DORO_VERIFY_SHOPCTL_TRACE="+trace)
	return func(want ...string) {
		t.Helper()
		raw, err := os.ReadFile(trace)
		if err != nil {
			t.Fatal(err)
		}
		var expected strings.Builder
		for _, cents := range want {
			fmt.Fprintf(&expected, `["cents",%q]`+"\n", cents)
		}
		if string(raw) != expected.String() {
			t.Fatalf("shopctl argv: %q, want %q", raw, expected.String())
		}
		t.Logf("cumulative shopctl calls=%d, cents=%v", len(want), want)
	}
}

func TestExamplesMCPShop(t *testing.T) {
	dir := buildShopctl(t)
	t.Run("checkout", func(t *testing.T) { testCheckout(t, dir) })
	t.Run("boundaries", func(t *testing.T) { testShopBoundaries(t, dir) })
	t.Run("pagination", func(t *testing.T) { testShopPagination(t, dir) })
	t.Run("path_separator", func(t *testing.T) {
		// Put a real executable behind the same lookup and invocation as checkout.
		candidate := filepath.Join(t.TempDir(), "shop"+string(os.PathListSeparator)+" bin")
		bin := shopctlDir(t, candidate)
		if err := os.CopyFS(bin, os.DirFS(dir)); err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" {
			got, err := os.Stat(bin)
			want, origErr := os.Stat(candidate)
			if err != nil || origErr != nil || !os.SameFile(got, want) {
				t.Fatalf("PATH alias moved fixture off its original filesystem: %v, %v", err, origErr)
			}
		}
		ws := newExampleWorkspace(t, "mcp")
		checkCLI := ws.useShopctl(t, bin)
		m := ws.startMCP(t, "--cap", "fs,exec", "--cli", shopDeclaration)
		m.checkSummary("cli/shopctl", "金额格式化")
		checkCLI()
		out := m.call("", `(await require("exec").run("shopctl", ["cents", "450"])).stdout`, nil)
		if out.Status != "completed" || out.Result != "4.50" || !out.SessionClosed {
			t.Fatalf("shopctl lookup with PATH separator: %+v", out)
		}
		checkCLI("450")
	})
}

func testCheckout(t *testing.T, dir string) {
	ws := newExampleWorkspace(t, "mcp")
	checkCLI := ws.useShopctl(t, dir)
	m, checkCalls := startBasket(t, ws, "--cap", "fs,exec", "--cli", shopDeclaration,
		"--modules-dir", "examples/mcp/modules")
	m.checkSummary("cli/shopctl", "金额格式化")
	for _, summary := range []string{m.description, m.instructions} {
		if !strings.Contains(summary, "receipt") || strings.Contains(summary, dir) || strings.Contains(summary, ws.dir) {
			t.Fatalf("missing local package or leaked private directory: %s", summary)
		}
	}
	checkCalls(0)
	checkCLI()

	discoverFormatter := func(query string) {
		t.Helper()
		t.Logf("formatting query: %q", query)
		out := m.run("formatter.js", map[string]any{"query": query}, shopFormatterResult)
		if len(out.Logs) != 2 || !strings.Contains(out.Logs[0].Message, `require("exec").run("shopctl", args)`) ||
			!strings.Contains(out.Logs[0].Message, "on_path") || !strings.Contains(out.Logs[1].Message, `require("receipt")`) {
			t.Fatalf("missing formatter or package details: %+v", out)
		}
		for _, entry := range out.Logs {
			if strings.Contains(entry.Message, dir) || strings.Contains(entry.Message, ws.dir) {
				t.Fatal("operation help leaked a private directory")
			}
		}
	}

	m.discoverBasket()
	discoverFormatter("金额格式化")
	checkCalls(0)
	checkCLI()
	m.run("quote.js", map[string]any{"sku": "tea"}, `{"sku":"tea","available":4,"cents":325}`)
	checkCalls(1)
	checkCLI()
	m.run("budget.js", map[string]any{"budgetCents": 1000}, `{"sku":"tea","units":3,"totalCents":975}`)
	m.run("checkout.js", nil, `{"sku":"tea","units":3,"amount":"9.75"}`)
	checkCalls(1)
	checkCLI("975")

	discoverFormatter("shopctl")
	checkCLI("975")
	m.run("budget.js", map[string]any{"budgetCents": 2000}, `{"sku":"tea","units":4,"totalCents":1300}`)
	m.run("checkout.js", nil, `{"sku":"tea","units":4,"amount":"13.00"}`)
	// Both windows can resolve the package. Check the loaded ID before and
	// after require(), and mark the actual exports object in each VM.
	probe := func(window, marker, wantPrevious string) {
		t.Helper()
		named := window != ""
		out := m.call(window, `
			const loaded = () => require.list().includes("/node_modules/receipt.js");
			if (!require.available().includes("receipt") || loaded() !== inputs.named) {
			  throw Error("unexpected modules before require: " + require.list());
			}
			if (!inputs.named && (typeof quote !== "undefined" || typeof receipt !== "undefined" ||
			    typeof formatter !== "undefined" || typeof printReceipt !== "undefined")) {
			  throw Error("inherited checkout bindings");
			}
			const pkg = require("receipt");
			if (!loaded() || typeof pkg.printerFor !== "function") throw Error("receipt not loaded");
			const previous = pkg.marker ?? "fresh";
			pkg.marker = inputs.marker;
			previous;
		`, map[string]any{"named": named, "marker": marker})
		if out.Status != "completed" || out.Result != wantPrevious || out.SessionClosed != (window == "") ||
			(named && out.SessionID != m.sessionID) {
			t.Fatalf("receipt in %q: want previous marker %q, got %+v", window, wantPrevious, out)
		}
		t.Logf("receipt marker: %s -> %s, closed=%t", out.Result, marker, out.SessionClosed)
	}
	probe(basketWindow, "basket", "fresh")
	probe("", "one-shot", "fresh")
	probe(basketWindow, "basket", "basket")
	m.closeWindow()
	checkCalls(1)
	checkCLI("975", "1300")
}

func testShopPagination(t *testing.T, dir string) {
	ws := newExampleWorkspace(t, "mcp")
	checkCLI := ws.useShopctl(t, dir)
	// Names outrank descriptions. These packages put shopctl's task keywords
	// on a later page, while the exact receipt package stays on page one.
	modules := filepath.Join(ws.dir, "examples", "mcp", "modules")
	for i := range 24 {
		file := filepath.Join(modules, fmt.Sprintf("receipt-format-currency-%02d.js", i))
		if err := os.WriteFile(file, []byte(`throw Error("unexpected package")`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var calls atomic.Int32
	svc := exampleLookup(t, "查库存", exampleProduct{Available: 4}, &calls)
	m := ws.startMCP(t, "--cap", "fs,exec", "--cli", shopDeclaration, "--cli", "currency=alternate",
		"--modules-dir", "examples/mcp/modules", "--mcp-server", "q7="+svc.URL)
	out := m.call("", `
		const pkg = help.search("receipt");
		const task = help.search("format");
		pkg.truncated && !pkg.partial && pkg.matches.some(x => x.id === "package:receipt:receipt") &&
		task.truncated && !task.partial && !task.matches.some(x => x.source === "cli")
	`, nil)
	if out.Status != "completed" || out.Result != true {
		t.Fatalf("expected a paginated catalog with the package first and CLI later: %+v", out)
	}
	for _, query := range []string{"shopctl", "format"} {
		m.run("formatter.js", map[string]any{"query": query}, shopFormatterResult)
	}
	m.closeWindow()

	expectError := func(query, message string) {
		t.Helper()
		out := m.call("", m.script("formatter.js"), map[string]any{"query": query})
		if out.Status != "runtime_error" || out.Error == nil || !strings.Contains(out.Error.Message, message) {
			t.Fatalf("query %q: want %q, got %+v", query, message, out)
		}
	}
	// One command on the first page and a second one on a later page.
	expectError("currency", "2 commands")
	// A fresh VM rescans the private copy. Similar names cannot stand in for receipt.
	if err := os.Remove(filepath.Join(modules, "receipt.js")); err != nil {
		t.Fatal(err)
	}
	expectError("shopctl", "missing receipt package")
	svc.Close()
	out = m.call("", `await require("mcp/q7").tools()`, nil)
	if out.Status != "runtime_error" || out.Error == nil || !strings.Contains(out.Error.Message, "list tools") {
		t.Fatalf("expected directory refresh to fail: %+v", out)
	}
	expectError("shopctl", "search incomplete")
	if n := calls.Load(); n != 0 {
		t.Fatalf("discovery made %d business calls", n)
	}
	checkCLI()
}

func testShopBoundaries(t *testing.T, dir string) {
	// This project can see shopctl on PATH. Without explicit trusted CLI flags
	// it must neither register that command nor promote a window's host_caps,
	// and a workspace .doro.json declaring host_caps/modules_dir/mcp_servers/cli
	// must be rejected outright without starting any downstream service.
	ws := newExampleWorkspace(t, "mcp")
	checkCLI := ws.useShopctl(t, dir)
	var rejectHTTPRequests atomic.Int32
	rejectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rejectHTTPRequests.Add(1)
		http.Error(w, "unmounted service must not be contacted", http.StatusInternalServerError)
	}))
	defer rejectSrv.Close()

	for _, tc := range []struct {
		name string
		args []string
		exec bool
	}{
		{"unregistered", []string{"--cap", "fs,exec"}, true},
		{"readonly", []string{"--cap", "fs:read", "--cli", shopDeclaration}, false},
		{"no_cap", []string{"--cli", shopDeclaration}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := ws.startMCP(t, tc.args...)
			for _, term := range []string{"shopctl", "金额格式化", "receipt", "mcp/x9", "退款"} {
				if strings.Contains(m.description+m.instructions, term) {
					t.Fatalf("advertised an unmounted capability: %s", term)
				}
			}
			// Reusing the session name must not import the other workspace's
			// services, CommonJS mount, results or command registration.
			out := m.call(basketWindow, `
				typeof quote === "undefined" && typeof receipt === "undefined" &&
				!require.available().some(name => name === "receipt" || name.startsWith("mcp/")) &&
				["shopctl","金额格式化","库存","单价","退款"].every(q => help.search(q).total === 0) &&
				require.available().includes("exec") === inputs.exec
			`, map[string]any{"exec": tc.exec})
			if out.Status != "completed" || out.Result != true {
				t.Fatalf("unexpected capability or window state: %+v", out)
			}
			out = m.call("", m.script("formatter.js"), map[string]any{"query": "金额格式化"})
			if out.Status != "runtime_error" || out.Error == nil || !strings.Contains(out.Error.Message, "0 commands") {
				t.Fatalf("unexpected CLI fallback: %+v", out)
			}
			if !tc.exec {
				blocked := m.call("", `await require("exec").run("shopctl", ["cents", "1"])`, nil)
				if blocked.Status != "runtime_error" || blocked.Error == nil || !strings.Contains(blocked.Error.Message, "module not found") {
					t.Fatalf("declaration granted execution: %+v", blocked)
				}
			}
			m.closeWindow()
		})
		checkCLI()
	}

	t.Run("missing_package", func(t *testing.T) {
		// The CLI is available. The project still cannot mount its own code.
		m := ws.startMCP(t, "--cap", "fs,exec", "--cli", shopDeclaration)
		out := m.call("", m.script("formatter.js"), map[string]any{"query": "format currency"})
		if out.Status != "runtime_error" || out.Error == nil || !strings.Contains(out.Error.Message, "missing receipt package") ||
			len(out.Logs) != 1 || !strings.Contains(out.Logs[0].Message, "shopctl (cli) [on_path]") {
			t.Fatalf("expected the registered command but no receipt package: %+v", out)
		}
		m.closeWindow()
	})

	// Workspace .doro.json declaring host_caps, external services, modules_dir, or cli
	// must be strictly rejected both implicitly and via explicit --config .doro.json.
	for _, tc := range []struct {
		name    string
		body    string
		args    []string
		message string
	}{
		{
			"workspace_host_caps_rejected_implicitly",
			fmt.Sprintf(`{"host_caps":["fs","exec"],"modules_dir":"examples/mcp/modules","mcp_servers":["x9=%s"]}`, rejectSrv.URL),
			[]string{"--cap", "fs,exec"},
			"workspace .doro.json must not configure host_caps",
		},
		{
			"workspace_host_caps_rejected_explicit_config",
			fmt.Sprintf(`{"host_caps":["fs","exec"],"modules_dir":"examples/mcp/modules","mcp_servers":["x9=%s"]}`, rejectSrv.URL),
			[]string{"--config", ".doro.json"},
			"workspace .doro.json must not configure host_caps",
		},
		{
			"explicit_project_config_cli",
			`{"cli":[{"command":"shopctl","description":"金额格式化"}]}`,
			[]string{"--config", ".doro.json"},
			"CLI discovery requires explicit host configuration",
		},
		{
			"duplicate_command",
			``,
			[]string{"--cli", shopDeclaration, "--cli", "SHOPCTL=duplicate"},
			"repeats a command or alias",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doroCfg := filepath.Join(ws.dir, ".doro.json")
			if tc.body != "" {
				if err := os.WriteFile(doroCfg, []byte(tc.body), 0600); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Remove(doroCfg) })
			} else {
				_ = os.Remove(doroCfg)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			args := append([]string{"mcp", "--no-archive"}, tc.args...)
			out, stderr, code, err := runDoroCmd(ctx, ws.bin, ws.env, ws.dir, "", args...)
			if err != nil || code != 2 || out != "" || !strings.Contains(stderr, tc.message) {
				t.Fatalf("bad declaration: exit %d, err=%v, stdout=%q stderr=%q", code, err, out, stderr)
			}
		})
	}

	t.Run("missing_executable", func(t *testing.T) {
		// A different workspace has an empty PATH but a trusted declaration.
		missing := newExampleWorkspace(t, "mcp")
		missing.env = append(missing.env, "PATH=", "NoDefaultCurrentDirectoryInExePath=1")
		m := missing.startMCP(t, "--cap", "fs,exec", "--cli", shopDeclaration)
		if strings.Contains(m.description+m.instructions, "shopctl") {
			t.Fatal("missing program advertised before first call")
		}
		out := m.call("", m.script("formatter.js"), map[string]any{"query": "shopctl"})
		if out.Status != "runtime_error" || out.Error == nil || !strings.Contains(out.Error.Message, "formatter unavailable") ||
			len(out.Logs) != 1 || !strings.Contains(out.Logs[0].Message, "not_found") || strings.Contains(out.Logs[0].Message, ".run(") {
			t.Fatalf("expected a missing command with no invocation advice: %+v", out)
		}
	})
	checkCLI()
	if n := rejectHTTPRequests.Load(); n != 0 {
		t.Fatalf("rejected workspace MCP service received %d HTTP requests (including initialize/tools/list)", n)
	}
}
