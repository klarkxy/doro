package mcpbridge

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func helpTurn(t *testing.T, s *mode.Session, code string) any {
	t.Helper()
	res, err := s.Submit(t.Context(), mode.Request{Code: code})
	if err != nil || res.Truncated || res.Preview {
		t.Fatalf("%s: %+v, %v", code, res, err)
	}
	return res.Value
}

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
		b, err := ConnectMCPBridgeWithOptions(ctx, []MCPServerSpec{{Name: "one", URL: ts.URL}, {Name: "two", URL: ts.URL}}, MCPBridgeOptions{Secrets: secrets.NewSecretScrubber("private-sample")})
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

func TestMCPIndexHardLimits(t *testing.T) {
	for _, tc := range []struct{ bytes, count int }{
		{16, maxIndexedTools},
		{2048, maxIndexBytes / 2048},
	} {
		var d toolIndexBuilder
		compact := strings.Repeat("x", tc.bytes-1)
		op := mode.Operation{Name: "a", Detail: compact + "more"}
		for i := range tc.count {
			if !d.add(op, compact) {
				t.Fatalf("rejected tool %d of %d", i+1, tc.count)
			}
		}
		if d.add(op, compact) || len(d.ops) != tc.count || d.size > maxIndexBytes {
			t.Fatalf("limit exceeded: %d tools, %d bytes", len(d.ops), d.size)
		}
	}
}

func TestMCPIndexBudgetAndPageLimit(t *testing.T) {
	const pageSize = 5
	const count = maxMCPToolsPages * pageSize
	srv := mcp.NewServer(&mcp.Implementation{Name: "paged", Version: "1"}, &mcp.ServerOptions{PageSize: pageSize})
	add := func(i int) {
		srv.AddTool(&mcp.Tool{
			Name:         fmt.Sprintf("tool%03d", i),
			Description:  "lookup private-sample",
			InputSchema:  map[string]any{"type": "object", "title": "query"},
			OutputSchema: map[string]any{"type": "object", "title": strings.Repeat("界", 1200)},
		}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return nil, fmt.Errorf("discovery must not invoke tools")
		})
	}
	for i := range count {
		add(i)
	}
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer ts.Close()
	b, err := ConnectMCPBridgeWithOptions(t.Context(), []MCPServerSpec{{Name: "paged", URL: ts.URL}}, MCPBridgeOptions{Secrets: secrets.NewSecretScrubber("private-sample")})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	entry, err := b.getSession("paged")
	if err != nil {
		t.Fatal(err)
	}
	// All input schemas fit, but retaining all output schemas would exceed 512 KiB.
	check := func(wantPartial bool) {
		t.Helper()
		var size, listed, detailed int
		var partial bool
		for _, op := range entry.index.snapshot() {
			if op.Source == "index" {
				if op.Status != "incomplete" || !strings.Contains(op.Summary, "partial") {
					t.Fatalf("misleading directory notice: %v", op)
				}
				partial = true
				continue
			}
			if op.Name != fmt.Sprintf("tool%03d", listed) || !strings.Contains(op.Detail, `"query"`) ||
				!strings.Contains(op.Detail, `require("mcp/paged").call("`+op.Name+`", args)`) {
				t.Fatalf("lost base metadata at %d: %s", listed, op.Name)
			}
			size += len(op.Name) + len(op.Summary) + len(op.Detail)
			listed++
			if strings.Contains(op.Detail, "界") && strings.Contains(op.Detail, "Example with authorized inputs.args") {
				detailed++
			}
		}
		if size > maxIndexBytes || listed != count || detailed == 0 || partial != wantPartial {
			t.Errorf("bytes=%d listed=%d detailed=%d partial=%v, want %d tools and partial=%v", size, listed, detailed, partial, count, wantPartial)
		}
	}
	check(false)
	r := mode.NewStaticRegistry(nil)
	if err := b.Register(r); err != nil {
		t.Fatal(err)
	}
	s, err := mode.New(mode.Options{Modules: r})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := helpTurn(t, s, `(await require("mcp/paged").tools()).length`); got != int64(count) {
		t.Fatalf("complete last page returned %v tools", got)
	}
	add(count)
	if _, err := b.fetchTools(t.Context(), "paged", entry, true); err != nil {
		t.Fatal(err)
	}
	check(true)
	if got := helpTurn(t, s, fmt.Sprintf(`const result = await require("mcp").tools("paged")
const search = help.search("tool%03d")
return result.partial === true && result.tools.length === %d &&
  !JSON.stringify(result.tools).includes("private-sample") &&
  search.partial && search.incomplete && search.matches.length === 0`, count, count)); got != true {
		t.Fatalf("expected a redacted partial listing and incomplete search, got %v", got)
	}
	check(true)
}

func TestMCPIndexEscapedMetadata(t *testing.T) {
	const secret = "quote\"\\&private"
	const endpoint = "https://localhost/service?params=a&token=secret"
	b := &MCPBridge{secrets: secrets.NewSecretScrubber(secret)}
	meta := map[string]any{secret: []any{endpoint, map[string]any{"description": secret}}}
	op, _, ok := b.describeTool("one", mcpServerEntry{rawURL: endpoint}, &mcp.Tool{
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
	op, _, ok = b.describeTool("one", mcpServerEntry{}, &mcp.Tool{Name: "huge", OutputSchema: map[string]any{"title": strings.Repeat("界", 2000)}})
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

func TestMCPIndexNoticeExplainsLimits(t *testing.T) {
	msg := indexNotice("incomplete")[0].Summary
	if !strings.Contains(msg, "limit") || !strings.Contains(msg, "tools()") {
		t.Fatal(msg)
	}
}

func TestMCPIndexWindowRedactorRunsBeforeClippingAndEscaping(t *testing.T) {
	const quoteSecret = `tok"en\val&secret`
	const spanSecret = "window-only-boundary-secret-token"
	b := &MCPBridge{secrets: secrets.NewSecretScrubber()}
	op, _, ok := b.describeTool("one", mcpServerEntry{}, &mcp.Tool{
		Name:        "inspect",
		Description: strings.Repeat("a", 310) + spanSecret + " tail",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"publicField": map[string]any{"type": "string", "default": quoteSecret},
				quoteSecret:   map[string]any{"type": "number"},
			},
		},
		OutputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"result": map[string]any{"type": "string", "default": quoteSecret},
			},
		},
	})
	if !ok {
		t.Fatal("expected tool to be described")
	}
	redact := func(s string) string {
		s = strings.ReplaceAll(s, quoteSecret, "[MASKED]")
		s = strings.ReplaceAll(s, spanSecret, "[MASKED]")
		return s
	}
	if op.FormatSummary == nil || op.FormatDetail == nil {
		t.Fatal("expected dynamic FormatSummary and FormatDetail hooks")
	}
	summary, cut := op.FormatSummary(redact)
	if cut || strings.Contains(summary, "window-only") || strings.Contains(summary, "boundary") || !strings.Contains(summary, "[MASKED]") {
		t.Fatalf("summary leaked or missed window redactor: cut=%v summary=%q", cut, summary)
	}
	detail := op.FormatDetail(redact)
	if strings.Contains(detail, "tok") || strings.Contains(detail, "val") || strings.Contains(detail, "secret") ||
		!strings.Contains(detail, `"publicField"`) || !strings.Contains(detail, `"[MASKED]"`) {
		t.Fatalf("detail leaked JSON-escaped window secret: %s", detail)
	}

	// Oversized raw description (> maxMCPDescriptionRawBytes) must be omitted under
	// a window redactor rather than exposing a cut prefix that could split a secret.
	hugeOp, _, ok := b.describeTool("one", mcpServerEntry{}, &mcp.Tool{
		Name:        "verbose",
		Description: strings.Repeat("b", maxMCPDescriptionRawBytes) + spanSecret,
	})
	if !ok {
		t.Fatal("expected huge-description tool to be described")
	}
	hugeSummary, hugeCut := hugeOp.FormatSummary(redact)
	if !hugeCut || hugeSummary != "" {
		t.Fatalf("expected oversized raw description omitted when redacted, got cut=%v summary=%q", hugeCut, hugeSummary)
	}

	// Redacted key collision must preserve untouched public keys deterministically.
	collide := mapMetadataStrings(map[string]any{
		"[MASKED]":  map[string]any{"type": "string"},
		quoteSecret: map[string]any{"type": "number"},
	}, redact).(map[string]any)
	if collide["[MASKED]"].(map[string]any)["type"] != "string" {
		t.Fatalf("redacted key overwrote public field definition: %+v", collide)
	}
}
