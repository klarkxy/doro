package preset

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/mode"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPIndexRefreshVisibilityAndRedaction(t *testing.T) {
	var calls atomic.Int32
	srv := mcp.NewServer(&mcp.Implementation{Name: "opaque", Version: "1"}, &mcp.ServerOptions{PageSize: 1})
	add := func(name string) {
		mcp.AddTool(srv, &mcp.Tool{Name: name, Description: "章节检索\nprivate-sample"}, func(context.Context, *mcp.CallToolRequest, map[string]any) (*mcp.CallToolResult, any, error) {
			calls.Add(1)
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil, nil
		})
	}
	add("a")
	add("b")
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer ts.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	connect := func() (*MCPBridge, *mode.StaticRegistry) {
		b, err := ConnectMCPBridgeWithOptions(ctx, []MCPServerSpec{{Name: "one", URL: ts.URL}, {Name: "two", URL: ts.URL}}, MCPBridgeOptions{Secrets: NewSecretScrubber("private-sample")})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = b.Close() })
		reg := mode.NewStaticRegistry(nil)
		if err := b.Register(reg); err != nil {
			t.Fatal(err)
		}
		return b, reg
	}
	b, r := connect()
	mcpIDs := func(reg *mode.StaticRegistry) string {
		var ids []string
		for _, op := range mode.Capabilities(reg) {
			if op.Source != "mcp" {
				continue
			}
			if strings.Contains(fmt.Sprint(op), "private-sample") || !strings.Contains(op.Summary, "章节检索") || !strings.Contains(op.Detail, fmt.Sprintf("require(%q).call(%q,", op.Module, op.Name)) {
				t.Fatalf("bad metadata %v", op)
			}
			ids = append(ids, op.ID)
		}
		return strings.Join(ids, ",")
	}
	if got := mcpIDs(r); got != "mcp:mcp/one:a,mcp:mcp/one:b,mcp:mcp/two:a,mcp:mcp/two:b" {
		t.Fatal(got)
	}
	srv.RemoveTools("a")
	add("c")
	// Streamable HTTP without a standalone SSE listener uses explicit refresh.
	result, err := b.listTools(ctx, "one")
	if err != nil || strings.Contains(fmt.Sprint(result), "private-sample") {
		t.Fatal(result, err)
	}
	if got := mcpIDs(r); !strings.Contains(got, "mcp/one:c") || strings.Contains(got, "mcp/one:a") {
		t.Fatal(got)
	}
	s, err := mode.New(mode.Options{Modules: r})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	doc := helpTurn(t, s, `help(help.search("mcp:mcp/one:c").matches[0].id)`).(string)
	_, example, ok := strings.Cut(doc, "\nExample with authorized inputs.args:\n")
	if !ok || !strings.Contains(doc, "structured data") || !strings.Contains(doc, "unknown") ||
		helpTurn(t, s, example) != "Supply inputs.args" || helpTurn(t, s, "require.list().length") != int64(0) || calls.Load() != 0 {
		t.Fatalf("discovery or missing inputs invoked a tool or lacked help: %s", doc)
	}
	helpTurn(t, s, `Object.prototype.args = {}`)
	if helpTurn(t, s, example) != "Supply inputs.args" || helpTurn(t, s, "require.list().length") != int64(0) || calls.Load() != 0 {
		t.Fatal("inherited args loaded the module or invoked the tool")
	}
	out, err := s.Submit(ctx, mode.Request{Code: example, Inputs: map[string]any{"args": map[string]any{}}})
	if err != nil || out.Value != "ok" || calls.Load() != 1 {
		t.Fatal(out, err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if got := mcpIDs(r); got != "" {
		t.Fatal(got)
	}
	_, r2 := connect()
	if got := mcpIDs(r2); !strings.Contains(got, "mcp/one:c") {
		t.Fatal(got)
	}
}

func TestMCPIndexEscapedMetadata(t *testing.T) {
	const secret = "quote\"\\&private"
	const endpoint = "https://localhost/service?params=a&token=secret"
	b := &MCPBridge{secrets: NewSecretScrubber(secret)}
	meta := map[string]any{secret: []any{endpoint, map[string]any{"description": secret}}}
	op, ok := b.describeTool("one", mcpServerEntry{rawURL: endpoint}, &mcp.Tool{
		Name: "quoted\a", Description: secret, InputSchema: meta,
		OutputSchema: map[string]any{"properties": meta, "type": "object"},
		Annotations:  &mcp.ToolAnnotations{ReadOnlyHint: true},
	})
	if !ok || strings.Contains(op.Detail, "private") || strings.Contains(op.Detail, "token=") || strings.Contains(op.Summary, "private") || !strings.Contains(op.Detail, `call("quoted\u0007", args)`) {
		t.Fatalf("unsafe metadata %v", op)
	}
	if !strings.Contains(op.Detail, "read-only hint") || !strings.Contains(op.Detail, `"properties"`) {
		t.Fatal("missing output schema or effects hint")
	}
	b.maxResultBytes = 1234
	op, ok = b.describeTool("one", mcpServerEntry{}, &mcp.Tool{Name: "huge", OutputSchema: map[string]any{"title": strings.Repeat("界", 2000)}})
	if !ok || strings.Contains(op.Detail, "界") || !strings.Contains(op.Detail, "unknown (large schema)") || !strings.Contains(op.Detail, "1234 bytes") {
		t.Fatalf("unbounded schema or wrong bridge limit: %s", op.Detail)
	}
}

func TestMCPIndexAging(t *testing.T) {
	x := &toolIndex{http: true}
	x.publish(x.begin(), []mode.Operation{{Source: "mcp", Name: "recent", Status: "listed"}})
	x.expires = time.Now().Add(-time.Second)
	if got := x.snapshot(); len(got) != 2 || got[1].Status != "unverified" {
		t.Fatal(got)
	}
	x.publish(x.begin(), indexNotice("incomplete"))
	if got := x.snapshot(); len(got) != 2 || got[1].Name != "recent" || got[1].Status != "unverified" {
		t.Fatal(got)
	}
	x.publish(x.begin(), nil)
	if got := x.snapshot(); len(got) != 0 {
		t.Fatal(got)
	}
}

func TestMCPIndexInvalidationWinsAgainstLateRefresh(t *testing.T) {
	x := &toolIndex{changed: make(chan struct{}, 1)}
	stale := x.begin()
	x.invalidate(false)
	x.invalidate(false)
	x.publish(stale, []mode.Operation{{Name: "stale"}})
	if data := x.snapshot(); len(data) != 1 || data[0].Status != "incomplete" || len(x.changed) != 1 {
		t.Fatal(data)
	}
	x.invalidate(true)
	x.publish(x.begin(), nil)
	if data := x.snapshot(); len(data) != 1 || data[0].Status != "offline" {
		t.Fatal(data)
	}
}
