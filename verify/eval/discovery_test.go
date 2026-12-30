package eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/cli"
	"github.com/klarkxy/doro/internal/mcpbridge"
	"github.com/klarkxy/doro/mode"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const shopCentsUsage = "shopctl cents <0..4294967295> (one decimal integer, bounds inclusive)"
const shopUsage = "usage: shopctl serve svc_a|svc_b OR " + shopCentsUsage

// Only the documented standalone name takes over no-argument and help runs.
func shopHelp(path string, args []string) bool {
	name := filepath.Base(path)
	if !strings.EqualFold(name, "shopctl") && !strings.EqualFold(name, "shopctl.exe") {
		return false
	}
	return len(args) == 0 || len(args) == 1 && (args[0] == "--help" || args[0] == "-h")
}

// Like internal/hostcap's parity helper, make the test binary itself usable
// as a local fixture. The same inputs can be mounted by an independent host
// without an installed business CLI, an account, or a listening port.
func TestMain(m *testing.M) {
	args := os.Args[1:]
	// The offline example supplies a private, already-created trace. Count
	// every launch, including accidental probes such as --help or no args.
	trace := os.Getenv("DORO_VERIFY_SHOPCTL_TRACE")
	if trace != "" {
		f, err := os.OpenFile(trace, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		err = json.NewEncoder(f).Encode(args)
		if closeErr := f.Close(); err != nil || closeErr != nil {
			fmt.Fprintln(os.Stderr, errors.Join(err, closeErr))
			os.Exit(1)
		}
	}
	if shopHelp(os.Args[0], args) {
		fmt.Println(shopUsage)
		return
	}
	if trace == "" && (len(args) == 0 || strings.HasPrefix(args[0], "-")) {
		os.Exit(m.Run())
	}
	if len(args) == 2 {
		switch args[0] {
		case "serve":
			for _, p := range shop() {
				if p.name == args[1] {
					if err := p.server().Run(context.Background(), &mcp.StdioTransport{}); err != nil {
						os.Exit(1)
					}
					os.Exit(0)
				}
			}
		case "cents":
			n, err := strconv.ParseUint(args[1], 10, 32)
			if err == nil {
				fmt.Printf("%d.%02d", n/100, n%100)
				os.Exit(0)
			}
		}
	}
	fmt.Fprintln(os.Stderr, shopUsage)
	os.Exit(2)
}

func TestShopHelp(t *testing.T) {
	for _, args := range [][]string{nil, {"--help"}, {"-h"}} {
		if !shopHelp("shopctl", args) || !shopHelp("bin/shopctl.exe", args) || shopHelp("eval.test", args) {
			t.Errorf("wrong help dispatch for %q", args)
		}
	}
	for _, flag := range []string{"-test.run=TestShopStdio", "-eval-fixtures", "-eval-observation", "cents", "serve"} {
		if shopHelp("shopctl", []string{flag}) {
			t.Errorf("unexpected help for %s", flag)
		}
	}
}

func TestShopCents(t *testing.T) {
	// The host gives both arms this part of the standalone usage before
	// the first choice. Neither arm needs permission to run --help.
	trials, err := os.ReadFile("TRIALS.md")
	check(t, err)
	if !strings.Contains(strings.ReplaceAll(string(trials), "\r\n", "\n"), "\n"+shopCentsUsage+"\n") {
		t.Fatal("missing shared shopctl argument reference")
	}
	exe, err := os.Executable()
	check(t, err)
	for _, tc := range []struct{ n, want string }{
		{"0", "0.00"}, {"210", "2.10"}, {"450", "4.50"}, {"4294967295", "42949672.95"},
		{"-1", ""}, {"1.5", ""}, {"4294967296", ""},
	} {
		cmd := exec.CommandContext(t.Context(), exe, "cents", tc.n)
		cmd.Env = []string{}
		out, err := cmd.Output()
		if tc.want == "" {
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 2 || len(out) != 0 {
				t.Errorf("expected usage error for cents %q, got %q, %v", tc.n, out, err)
			}
			continue
		}
		check(t, err)
		equal(t, string(out), tc.want)
	}
}

func TestShopStdio(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	exe, err := os.Executable()
	check(t, err)
	providers := shop()
	var specs []mcpbridge.MCPServerSpec
	for _, p := range providers {
		specs = append(specs, mcpbridge.MCPServerSpec{Name: p.name, Command: exe, Args: []string{"serve", p.name}})
	}
	s := newWindow(t, shopRegistry(t, ctx, specs))
	equal(t, turn(t, s, `
		const mcp = require("mcp");
		await Promise.all(mcp.servers().map(async name => {
			const [tool] = await mcp.tools(name);
			const {value} = await mcp.call(name,tool.name,{sku:"A"});
			return [name,tool.name,tool.description,value];
		}))
	`, nil), []any{[]any{"svc_a", "lookup", providers[0].summary, 2}, []any{"svc_b", "lookup", providers[1].summary, 120}})
}

// Freeze the fixture's own public metadata on the registered exports.
// This isolates #168 search from host indexing, description and routing tests.
func registerDiscovery(t *testing.T, reg *mode.StaticRegistry, providers []*provider, cliCalls *atomic.Int64) {
	t.Helper()
	for _, p := range providers {
		mod, ok := reg.LookupNative("mcp/" + p.name)
		if !ok {
			t.Fatalf("missing bridge for %s", p.name)
		}
		mod.Discover = func() []mode.Operation {
			return []mode.Operation{{Source: "mcp", Name: "lookup", Summary: p.summary, Detail: `call("lookup", {sku:"A"}) // sku: A or B`}}
		}
		check(t, reg.RegisterModule(*mod))
	}
	// Direct registration bypasses --cli parsing. Check the exact public
	// declaration with the MCP validator without loading a host config.
	shopctl := cli.CLIDeclaration{Command: "shopctl", Description: "金额格式化 - format currency"}
	flags := cli.DefaultCommonFlagsForMode(cli.ModeMCP)
	flags.MaxSessions = 1
	flags.CLI = []cli.CLIDeclaration{shopctl}
	check(t, flags.Validate(cli.ModeMCP))

	exe, err := os.Executable()
	check(t, err)
	check(t, reg.RegisterModule(mode.NativeModule{
		Name: "cli",
		Discover: func() []mode.Operation {
			return []mode.Operation{{Source: "cli", Name: shopctl.Command, Summary: shopctl.Description, Detail: "shopctl cents N via require(\"cli\").format(N)"}}
		},
		Exports: map[string]any{
			"format": mode.NewFunc("cli.format", func(ctx context.Context, args []any) (any, error) {
				cliCalls.Add(1)
				if len(args) != 1 {
					return nil, errors.New("expected cents")
				}
				n, ok := args[0].(int64)
				if !ok || n < 0 || n > 1<<32-1 {
					return nil, errors.New("invalid cents")
				}
				cmd := exec.CommandContext(ctx, exe, "cents", strconv.FormatInt(n, 10))
				cmd.Env = []string{}
				out, err := cmd.Output()
				return string(out), err
			}),
		},
	}))
}

func TestDiscoveryTasks(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	providers := shop()
	reg := shopRegistry(t, ctx, []mcpbridge.MCPServerSpec{providers[0].serve(t), providers[1].serve(t)})
	var cliCalls atomic.Int64
	registerDiscovery(t, reg, providers, &cliCalls)
	s := newWindow(t, reg)
	// Each query must independently resolve to the intended source(s).
	// Check the returned detail before using a discovered operation.
	for _, c := range []struct {
		query string
		ids   []string
	}{
		{"库存", []string{"mcp:mcp/svc_a:lookup"}},
		{"unit price", []string{"mcp:mcp/svc_b:lookup"}},
		{"lookup", []string{"mcp:mcp/svc_a:lookup", "mcp:mcp/svc_b:lookup"}},
		{"shopctl", []string{"cli:cli:shopctl"}},
		{"金额格式化", []string{"cli:cli:shopctl"}},
		{"format currency", []string{"cli:cli:shopctl"}},
		{"refund", []string{}},
	} {
		got := turn(t, s, `
			const page = help.search(inputs.query);
			if (page.partial || page.truncated) throw Error("incomplete index");
			page.matches.map(m => {
				const detail = help(m.id);
				const required = m.source === "mcp"
					? ['call("lookup", {sku:"A"})']
					: ['shopctl cents N', 'require("cli").format(N)'];
				if (!required.every(s => detail.includes(s))) throw Error("missing invocation details");
				return m.id;
			}).sort()
		`, map[string]any{"query": c.query})
		equal(t, got, c.ids)
		t.Logf("%q -> %v", c.query, got)
	}
	for _, p := range providers {
		p.checkCalls(t)
	}
	equal(t, cliCalls.Load(), 0)

	equal(t, turn(t, s, `
		const collect = async q => {
			const [m] = help.search(q).matches;
			return Promise.all(["A","B"].map(async sku => (await require(m.module).call(m.name,{sku})).value));
		};
		const [stock,price] = await Promise.all([collect("库存"),collect("unit price")]);
		const totals = stock.map((n,i) => n*price[i]);
		const fmt = require(help.search("shopctl").matches[0].module).format;
		[stock, price, await fmt(totals[0]+totals[1])]
	`, nil), []any{[]int{2, 3}, []int{120, 70}, "4.50"})
	for _, p := range providers {
		p.checkCalls(t, "A", "B")
	}
	equal(t, cliCalls.Load(), 1)
	equal(t, turn(t, s, `await fmt(totals[1])`, nil), "2.10")
	for _, p := range providers {
		p.checkCalls(t)
	}
	equal(t, cliCalls.Load(), 2)
}

func TestDirectReadControl(t *testing.T) {
	f := sources()
	root, s := files{"notes.md": f["notes.md"]}.workspace(t)
	data, err := fs.ReadFile(os.DirFS(root), "notes.md")
	check(t, err)
	equal(t, string(data), "ReadJob( WriteJob(\n")
	equal(t, turn(t, s, `
		if (help.search("shopctl").total || help.search("refund").total) throw Error("unmounted capability");
		await require("node:fs/promises").readFile("notes.md", "utf8")
	`, nil), string(data))
}
