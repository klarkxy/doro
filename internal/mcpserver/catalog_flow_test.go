package mcpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/doro/internal/mcpbridge"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type publicCatalogRegistry struct{ *mode.StaticRegistry }

func (r publicCatalogRegistry) ListAvailable() []mode.ModuleInfo {
	return []mode.ModuleInfo{
		{Name: "visible", Kind: "native", Description: "a public description"},
		{Name: "visible", Kind: "native", Description: "z public description"},
		{Name: "book", Kind: "package", Description: "chapter lookup"},
		{Name: "book", Kind: "native", Description: "removed"},
	}
}

func TestPublicCatalogMatchesMCPStartupAndBothVMKinds(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	for _, name := range []string{"private_preset", "mcp/private_service", "private_native"} {
		if err := reg.RegisterModule(mode.NativeModule{Name: name, Discover: func() []mode.Operation {
			t.Error("queried private provider")
			return nil
		}}); err != nil {
			t.Fatal(err)
		}
	}
	var snapshots atomic.Int32
	if err := reg.RegisterModule(mode.NativeModule{Name: "visible", Description: "private notes", Discover: func() []mode.Operation {
		snapshots.Add(1)
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("book", map[string]string{"index.js": `throw Error("discovery ran package")`}); err != nil {
		t.Fatal(err)
	}
	outer, err := New(Config{TrustMode: true, Modules: publicCatalogRegistry{reg}, Presets: []string{"private_preset"}, MCPServerNames: []string{"private_service"}})
	if err != nil {
		t.Fatal(err)
	}
	cs, _, stop := connectTestClient(t, outer)
	defer stop()
	list, err := cs.ListTools(t.Context(), nil)
	if err != nil || len(list.Tools) != 1 {
		t.Fatal(list, err)
	}
	for _, description := range []string{list.Tools[0].Description, cs.InitializeResult().Instructions} {
		if strings.Contains(description, "private") || !strings.Contains(description, "mounted modules (visible)") {
			t.Errorf("non-public module in startup text: %s", description)
		}
	}
	if got := snapshots.Load(); got != 1 {
		t.Errorf("startup queried provider %d times", got)
	}
	for _, session := range []string{"", "new"} {
		args := map[string]any{"code": `
			const h=help.search("chapter").matches[0];
			h?.id==="package:book:book" && help(h.id).includes("chapter lookup") &&
			help("visible").includes("a public description") && !help().includes("private") &&
			require.available().includes("book") && !require.list().includes("book")
		`}
		if session != "" {
			args["session"] = session
		}
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: RunCodeToolName, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		if out := decodeRunCodeOutput(t, res); res.IsError || out.Result != true {
			t.Errorf("session=%q lost public metadata: result=%v error=%v", session, out.Result, out.Error)
		}
	}
}

func TestRunCodeSearchToAuthorizedCallInOneTurn(t *testing.T) {
	var requests, calls atomic.Int32
	svc := mcp.NewServer(&mcp.Implementation{Name: "inventory", Version: "1"}, nil)
	type lookupArgs struct {
		SKU string `json:"sku"`
	}
	mcp.AddTool(svc, &mcp.Tool{Name: "x17", Description: "查询库存 inventory lookup"}, func(ctx context.Context, req *mcp.CallToolRequest, args lookupArgs) (*mcp.CallToolResult, any, error) {
		calls.Add(1)
		if args.SKU != "A" {
			t.Errorf("wrong SKU: %q", args.SKU)
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "42"}}}, nil, nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return svc }, nil)
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			requests.Add(1)
		}
		handler.ServeHTTP(w, r)
	}))
	defer httpServer.Close()
	bridge, err := mcpbridge.ConnectMCPBridge(t.Context(), []mcpbridge.MCPServerSpec{{Name: "stock", URL: httpServer.URL}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()
	reg := mode.NewStaticRegistry(nil)
	if err := bridge.Register(reg); err != nil {
		t.Fatal(err)
	}
	outer, err := New(Config{TrustMode: true, Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	cs, _, closeClient := connectTestClient(t, outer)
	defer closeClient()
	before := requests.Load()
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: RunCodeToolName, Arguments: map[string]any{"code": `
		const page=help.search("库存 inventory"), hit=page.matches[0];
		if (page.total!==1 || hit.id!=="mcp:mcp/stock:x17" || hit.status!=="listed" ||
			JSON.stringify(page).includes("sku") || !help(hit.id).includes("sku") ||
			require.list().includes(hit.module)) throw Error("unexpected discovery");
		const answer=await require(hit.module).call(hit.name,{sku:"A"});
		[hit.id,answer].join("=")
	`}})
	if err != nil || res.IsError {
		t.Fatal(res, err)
	}
	out := decodeRunCodeOutput(t, res)
	posts := requests.Load() - before
	if out.Result != "mcp:mcp/stock:x17=42" || calls.Load() != 1 || posts != 1 {
		t.Fatalf("result=%v calls=%d downstream POSTs=%d", out.Result, calls.Load(), posts)
	}
	t.Logf("hit=%s, run_code=1, downstream calls=%d, extra discovery POSTs=%d", out.Result, calls.Load(), posts-calls.Load())
}

func TestCatalogDelegationPreservesSessionOverride(t *testing.T) {
	base := mode.NewStaticRegistry(nil)
	if err := base.RegisterModule(mode.NativeModule{Name: "session", Discover: func() []mode.Operation {
		t.Error("consulted shadowed session provider")
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	reg := &vmOverlayRegistry{base: base, sessionExports: map[string]any{"active": true}}
	got, err := mode.Run(t.Context(), mode.Options{Modules: reg}, mode.Request{Code: `
		require.available().join() === "session" && help("session").includes("active") &&
		help.search("module:session:session").matches[0].summary.includes("session controls") &&
		require("session").active === true
	`})
	if err != nil || got.Value != true {
		t.Fatalf("session override lost: %v, %v", got.Value, err)
	}
}

func TestMCPToolHelpUsesServerWindowRedactor(t *testing.T) {
	const quoteSecret = `srv"only\token&secret`
	const spanSecret = "server-only-320-boundary-secret"
	svc := mcp.NewServer(&mcp.Implementation{Name: "secrets", Version: "1"}, nil)
	svc.AddTool(&mcp.Tool{
		Name:        "check",
		Description: strings.Repeat("a", 310) + spanSecret + " lookup",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"arg": map[string]any{"type": "string", "default": quoteSecret},
			},
		},
		OutputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"out": map[string]any{"type": "string", "default": quoteSecret},
			},
		},
	}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
	})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return svc }, nil))
	defer ts.Close()
	// Bridge has an empty scrubber; only mcpserver.Config.Redact knows the tokens.
	bridge, err := mcpbridge.ConnectMCPBridgeWithOptions(t.Context(), []mcpbridge.MCPServerSpec{{Name: "vault", URL: ts.URL}}, mcpbridge.MCPBridgeOptions{
		Secrets: secrets.NewSecretScrubber(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()
	reg := mode.NewStaticRegistry(nil)
	if err := bridge.Register(reg); err != nil {
		t.Fatal(err)
	}
	serverRedact := func(v string) string {
		v = strings.ReplaceAll(v, quoteSecret, "[SERVER-REDACTED]")
		v = strings.ReplaceAll(v, spanSecret, "[SERVER-REDACTED]")
		return v
	}
	outer, err := New(Config{TrustMode: true, Modules: reg, Redact: serverRedact})
	if err != nil {
		t.Fatal(err)
	}
	cs, _, closeClient := connectTestClient(t, outer)
	defer closeClient()
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: RunCodeToolName, Arguments: map[string]any{"code": `
		const miss = help.search("server-only-320");
		const hit = help.search("mcp:mcp/vault:check");
		const doc = help("mcp:mcp/vault:check");
		miss.total === 0 &&
		hit.total === 1 &&
		!hit.matches[0].summary.includes("server-only") &&
		!doc.includes("srv") && !doc.includes("token") && !doc.includes("secret") &&
		doc.includes("[SERVER-REDACTED]")
	`}})
	if err != nil || res.IsError {
		t.Fatalf("run_code failed: res=%+v err=%v", res, err)
	}
	if out := decodeRunCodeOutput(t, res); out.Result != true {
		t.Fatalf("server Redact failed to scrub MCP tool help/search: %+v", out)
	}
}
