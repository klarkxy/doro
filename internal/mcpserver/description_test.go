package mcpserver

import (
	"context"
	"strings"
	"testing"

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
			<-serveErr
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
