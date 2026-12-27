package mcpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/doro/internal/preset"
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
	bridge, err := preset.ConnectMCPBridge(t.Context(), []preset.MCPServerSpec{{Name: "stock", URL: httpServer.URL}}, nil)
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
