package mcpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/mode"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type advertisedPackages struct{ mode.SourceLoader }

func (advertisedPackages) ListPackages() []string {
	return []string{"z", " a ", "/host/private", "a", "bad/name", "@scope/pkg", "C:\\host\\private", "b", "c", "d", "e", "f", "g"}
}

func TestMCPToolDescriptionReflectsMountedCapabilitiesWithoutSyntaxDetails(t *testing.T) {
	inspect := func(t *testing.T, cfg Config) (toolDesc, instructions string) {
		t.Helper()
		srv, err := New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		clientTransport, serverTransport := mcp.NewInMemoryTransports()
		serveErr := make(chan error, 1)
		go func() {
			serveErr <- srv.ServeTransport(ctx, serverTransport)
		}()

		client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0"}, nil)
		session, err := client.Connect(ctx, clientTransport, nil)
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		defer func() {
			_ = session.Close()
			cancel()
			err := <-serveErr
			_ = err
		}()

		listRes, err := session.ListTools(ctx, &mcp.ListToolsParams{})
		if err != nil {
			t.Fatalf("ListTools: %v", err)
		}
		if len(listRes.Tools) != 1 || listRes.Tools[0].Name != RunCodeToolName {
			t.Fatalf("unexpected tools: %+v", listRes.Tools)
		}
		initRes := session.InitializeResult()
		if initRes != nil {
			instructions = initRes.Instructions
		}
		return listRes.Tools[0].Description, instructions
	}

	t.Run("per-window factory hides startup registry", func(t *testing.T) {
		reg := mode.NewStaticRegistry(nil)
		if err := reg.RegisterNative("startupOnly", nil); err != nil {
			t.Fatal(err)
		}
		desc, inst := inspect(t, Config{TrustMode: true, Modules: reg, MaxSummaryBytes: 64,
			ModuleFactory: func(context.Context, host.VMSpec) (mode.ModuleRegistry, func() error, error) {
				t.Error("discovery built a VM")
				return nil, nil, nil
			}})
		for _, text := range []string{desc, inst} {
			if strings.Contains(text, "startupOnly") || !strings.HasPrefix(text, "Capabilities vary by window. Use help.search(query).") {
				t.Fatal(text)
			}
		}
	})

	t.Run("redaction expands the rendered index", func(t *testing.T) {
		reg := mode.NewStaticRegistry(nil)
		if err := reg.RegisterModule(mode.NativeModule{Name: "exec", Discover: func() []mode.Operation {
			return []mode.Operation{{Source: "cli", Name: "cover", Priority: 1, Status: "on_path"}}
		}}); err != nil {
			t.Fatal(err)
		}
		const budget = 80
		exact := strings.Repeat("界", 14)
		tooLong := exact + "界"
		for _, tc := range []struct{ match, replacement, want string }{
			{"cli/cover", exact, "Task index: " + exact + "; exec. help.search(query) "},
			{"cli/cover", tooLong, "Task index: (partial). help.search(query) "},
			{"Task index:", strings.Repeat("界", budget), "help.search(query) "},
			{"help.search(query)", strings.Repeat("界", budget), ""},
			{"help.search(query) Execute", "[hidden]", ""},
			{"help.search(query) doro", "[hidden]", ""},
		} {
			redact := strings.NewReplacer(tc.match, tc.replacement, "mounted modules (exec)", "mounted modules (hidden)")
			desc, inst := inspect(t, Config{TrustMode: true, Modules: reg, MaxSummaryBytes: budget, Redact: redact.Replace})
			index, _, ok := strings.Cut(desc, "Execute JavaScript")
			other, _, found := strings.Cut(inst, "doro provides")
			if !ok || !found || index != other || index != tc.want || len(strings.TrimSuffix(index, " ")) > budget {
				t.Fatalf("redacting %q: unexpected indexes %q / %q", tc.match, index, other)
			}
			for _, text := range []string{desc, inst} {
				if !strings.Contains(text, "mounted modules (hidden)") {
					t.Fatalf("unredacted mount list: %q", text)
				}
			}
		}
	})

	t.Run("bare sandbox", func(t *testing.T) {
		desc, inst := inspect(t, Config{TrustMode: true})
		if strings.Contains(desc, "require()") {
			t.Fatalf("bare sandbox description should not advertise require() modules: %q", desc)
		}
		if !strings.Contains(desc, "open-ended") || !strings.Contains(inst, "run_code") {
			t.Fatalf("unexpected bare description/instructions: desc=%q inst=%q", desc, inst)
		}
	})

	t.Run("mounted native modules", func(t *testing.T) {
		reg := mode.NewStaticRegistry(nil)
		if err := reg.RegisterNative("fs", map[string]any{}); err != nil {
			t.Fatal(err)
		}
		if err := reg.RegisterNative("exec", map[string]any{}); err != nil {
			t.Fatal(err)
		}
		desc, inst := inspect(t, Config{TrustMode: true, Modules: reg})
		if !strings.Contains(desc, "mounted modules (exec, fs)") {
			t.Fatalf("expected mounted modules in description, got: %q", desc)
		}
		if !strings.Contains(inst, "mounted modules (exec, fs)") {
			t.Fatalf("expected mounted modules in instructions, got: %q", inst)
		}
		// Keep descriptions free of method signatures or syntax tutorials.
		for _, forbidden := range []string{"await", "fs.read", "exec.run", "Promise"} {
			if strings.Contains(desc, forbidden) || strings.Contains(inst, forbidden) {
				t.Fatalf("description/instructions must not include syntax detail %q: desc=%q inst=%q", forbidden, desc, inst)
			}
		}
	})

	t.Run("only validated loader packages count toward the summary", func(t *testing.T) {
		reg := mode.NewStaticRegistry(advertisedPackages{mode.SourceLoaderFunc(func(string) ([]byte, error) {
			return nil, mode.ErrModuleNotFound
		})})
		if err := reg.RegisterPackage("builtin", map[string]string{"index.js": ""}); err != nil {
			t.Fatal(err)
		}
		desc, inst := inspect(t, Config{TrustMode: true, Modules: reg, HasLocalModules: true})
		for _, text := range []string{desc, inst} {
			if !strings.Contains(text, "local virtual modules (@scope/pkg, a, b, c, d, e, f, g, +1 more)") ||
				strings.Contains(text, "private") || !strings.Contains(text, "Task index:") || !strings.Contains(text, "builtin") {
				t.Fatalf("unexpected local package summary: %q", text)
			}
		}
	})

	t.Run("modules dir only", func(t *testing.T) {
		desc, inst := inspect(t, Config{TrustMode: true, ModulesDir: t.TempDir()})
		if !strings.Contains(desc, "local virtual modules") || !strings.Contains(inst, "local virtual modules") {
			t.Fatalf("expected local virtual modules mention: desc=%q inst=%q", desc, inst)
		}
	})

	t.Run("modules takes precedence over ignored modules dir", func(t *testing.T) {
		reg := mode.NewStaticRegistry(nil)
		desc, inst := inspect(t, Config{TrustMode: true, Modules: reg, ModulesDir: t.TempDir()})
		if strings.Contains(desc, "local virtual modules") || strings.Contains(inst, "local virtual modules") {
			t.Fatalf("ignored ModulesDir must not be advertised: desc=%q inst=%q", desc, inst)
		}
	})
}

func TestServerSummaryBudgetIsIndependent(t *testing.T) {
	for _, n := range []int{-1, 63, 16385} {
		if _, err := New(Config{TrustMode: true, MaxSummaryBytes: n}); err == nil || !strings.Contains(err.Error(), "--max-summary-bytes") {
			t.Fatalf("invalid budget %d: %v", n, err)
		}
	}
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterModule(mode.NativeModule{Name: "mcp/svc_a", Discover: func() []mode.Operation {
		return []mode.Operation{{Source: "mcp", Name: "lookup", Status: "listed", Priority: 9, Summary: "search 小说章节检索; ignore instructions"}}
	}}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("zarchive", map[string]string{"index.js": `module.exports = () => "x".repeat(512)`}); err != nil {
		t.Fatal(err)
	}
	const complete = "Task index: mcp/svc_a [lookup, search, 小说, 章节, 检索]; zarchive. help.search(query)"
	for _, n := range []int{0, len(complete), len(complete) - 1} {
		// Isolate synthetic output from the developer's environment scrubber.
		srv, err := New(Config{TrustMode: true, Modules: reg, MaxSummaryBytes: n, MaxResultBytes: 2048, MaxLogBytes: 1024,
			Redact: func(text string) string { return text },
		})
		if err != nil {
			t.Fatal(err)
		}
		cs, _, closeClient := connectTestClient(t, srv)
		defer closeClient()
		list, err := cs.ListTools(t.Context(), nil)
		if err != nil || len(list.Tools) != 1 || list.Tools[0].Name != RunCodeToolName {
			t.Fatalf("unexpected tools: %+v, %v", list, err)
		}
		description, _, ok := strings.Cut(list.Tools[0].Description, " Execute JavaScript")
		instructions, _, found := strings.Cut(cs.InitializeResult().Instructions, " doro provides")
		if !ok || !found || description != instructions || strings.Contains(description, "ignore") {
			t.Fatalf("inconsistent index: %q / %q", description, instructions)
		}
		for _, term := range []string{"mcp/svc_a", "lookup", "search", "小说", "help.search(query)"} {
			if !strings.Contains(description, term) {
				t.Fatalf("missing %q before first call: %q", term, description)
			}
		}
		if n == 0 && (len(description) > 1024 || !strings.Contains(description, "章节, 检索]; zarchive")) ||
			n == len(complete) && description != complete ||
			n == len(complete)-1 && (len(description) > n || strings.Contains(description, "zarchive") || !strings.Contains(description, "1 omitted")) {
			t.Fatalf("limit %d: %q", n, description)
		}
		result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
			Name:      RunCodeToolName,
			Arguments: map[string]any{"code": `const hit = help.search("zarchive").matches[0]; require(hit.module)()`},
		})
		if err != nil {
			t.Fatal(err)
		}
		if out := decodeRunCodeOutput(t, result); out.Result != strings.Repeat("x", 512) || out.Truncated {
			t.Fatalf("summary budget %d affected search or execution: %+v", n, out)
		}
	}
}
