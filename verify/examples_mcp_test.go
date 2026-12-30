package verify

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/klarkxy/doro/internal/mcpserver"
)

type exampleProduct struct {
	Available int `json:"available,omitempty"`
	Cents     int `json:"cents,omitempty"`
}

// The alias and tool name reveal no business purpose. Count tools/call only,
// so initialization and tools/list can run freely during discovery.
func exampleLookup(t *testing.T, description string, product exampleProduct, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := mcp.NewServer(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
	// Count even calls rejected before argument validation reaches the handler.
	srv.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "tools/call" {
				calls.Add(1)
			}
			return next(ctx, method, req)
		}
	})
	type query struct {
		SKU string `json:"sku"`
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "lookup", Description: description},
		func(_ context.Context, _ *mcp.CallToolRequest, in query) (*mcp.CallToolResult, exampleProduct, error) {
			if in.SKU != "tea" {
				return nil, exampleProduct{}, fmt.Errorf("unknown sku %q", in.SKU)
			}
			return nil, product, nil
		})
	server := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return srv
	}, nil))
	t.Cleanup(func() {
		server.Close()
		// In the offline case the listener is already gone, so the client
		// cannot DELETE its session. Close any remaining SDK readers here.
		for session := range srv.Sessions() {
			if err := session.Close(); err != nil {
				t.Errorf("close example session: %v", err)
			}
		}
		for range srv.Sessions() {
			t.Error("example MCP session still registered after cleanup")
		}
	})
	return server
}

const basketWindow = "basket-example"

type exampleMCP struct {
	t            *testing.T
	ctx          context.Context
	proc         *mcpSubprocess
	ws           exampleWorkspace
	description  string
	instructions string
	sessionID    string
	turn         int64
}

func (ws exampleWorkspace) startMCP(t *testing.T, args ...string) *exampleMCP {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	flags := []string{"mcp", "--no-archive", "--workdir", ".", "--confine-workdir"}
	proc := startRealMCPSubprocess(t, ctx, ws.bin, ws.env, ws.dir, append(flags, args...)...)
	t.Cleanup(func() {
		if err := proc.CloseGracefully(5 * time.Second); err != nil {
			t.Error(err)
		}
	})
	list, err := proc.session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Tools) != 1 || list.Tools[0].Name != "run_code" {
		t.Fatalf("expected one run_code tool: %+v", list.Tools)
	}
	desc := list.Tools[0].Description
	t.Log("run_code:", desc)
	return &exampleMCP{
		t: t, ctx: ctx, proc: proc, ws: ws,
		description: desc, instructions: proc.session.InitializeResult().Instructions,
	}
}

func (m *exampleMCP) checkSummary(module, term string, exclude ...string) {
	m.t.Helper()
	for _, summary := range []string{m.description, m.instructions} {
		_, tail, found := strings.Cut(summary, module+" [")
		words, _, complete := strings.Cut(tail, "]")
		for _, other := range exclude {
			if strings.Contains(words, other) {
				m.t.Fatalf("%s wrongly advertises %q: %s", module, other, summary)
			}
		}
		if !found || !complete || !strings.Contains(words, term) || !strings.Contains(summary, "help.search") {
			m.t.Fatalf("missing %s task term %q before first call: %s", module, term, summary)
		}
	}
}

func (m *exampleMCP) script(name string) string {
	m.t.Helper()
	code, err := os.ReadFile(filepath.Join(m.ws.dir, "examples", "mcp", name))
	if err != nil {
		m.t.Fatal(err)
	}
	return string(code)
}

func (m *exampleMCP) call(session, code string, inputs map[string]any) mcpserver.RunCodeOutput {
	m.t.Helper()
	args := map[string]any{"code": code}
	if session != "" {
		args["session"] = session
	}
	if inputs != nil {
		args["inputs"] = inputs
	}
	res, err := m.proc.session.CallTool(m.ctx, &mcp.CallToolParams{Name: "run_code", Arguments: args})
	if err != nil {
		m.t.Fatal(err)
	}
	return decodeMCPOutput(m.t, res)
}

func (m *exampleMCP) run(name string, inputs map[string]any, want string) mcpserver.RunCodeOutput {
	t := m.t
	t.Helper()
	out := m.call(basketWindow, m.script(name), inputs)
	m.turn++
	if m.turn == 1 {
		m.sessionID = out.SessionID
	}
	if out.Status != "completed" || !out.HasResult || out.Preview || out.Truncated || out.LogsTruncated ||
		out.SessionID == "" || out.SessionID != m.sessionID || out.TurnSeq != m.turn || out.SessionClosed {
		t.Fatalf("unexpected %s turn %d: %+v", name, m.turn, out)
	}
	for _, entry := range out.Logs {
		t.Log(entry.Message)
	}
	data, err := json.Marshal(out.Result)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s turn %d (%s): %s", basketWindow, m.turn, name, data)
	checkExampleJSON(t, string(data), want)
	return out
}

func (m *exampleMCP) closeWindow() {
	m.t.Helper()
	if out := m.call(basketWindow, "await session.close()", nil); out.Status != "completed" || !out.SessionClosed {
		m.t.Fatalf("session.close: %+v", out)
	}
}

func startBasket(t *testing.T, ws exampleWorkspace, args ...string) (*exampleMCP, func(int32)) {
	t.Helper()
	var stockCalls, priceCalls atomic.Int32
	stock := exampleLookup(t, "按商品查询库存", exampleProduct{Available: 4}, &stockCalls)
	price := exampleLookup(t, "按商品查询单价（分）", exampleProduct{Cents: 325}, &priceCalls)
	checkCalls := func(want int32) {
		t.Helper()
		a, b := stockCalls.Load(), priceCalls.Load()
		t.Logf("cumulative tools/call: stock=%d price=%d", a, b)
		if a != want || b != want {
			t.Fatalf("stock calls=%d, price calls=%d, want %d each", a, b, want)
		}
	}
	m := ws.startMCP(t, append(args, "--mcp-server", "q7="+stock.URL, "--mcp-server", "b2="+price.URL)...)
	m.checkSummary("mcp/q7", "库存", "单价")
	m.checkSummary("mcp/b2", "单价", "库存")
	return m, checkCalls
}

func basketQueries(stock string) map[string]any {
	return map[string]any{"stockQuery": stock, "priceQuery": "单价"}
}

func (m *exampleMCP) discoverBasket() {
	t := m.t
	t.Helper()
	out := m.run("discover.js", basketQueries("库存"), `{"stock":{"module":"mcp/q7","name":"lookup"},"price":{"module":"mcp/b2","name":"lookup"}}`)
	// One operation description per business query, before tools/call.
	if len(out.Logs) != 2 {
		t.Fatalf("incomplete discovery guide: %+v", out)
	}
	for i, module := range []string{"mcp/q7", "mcp/b2"} {
		detail := out.Logs[i].Message
		invocation := fmt.Sprintf(`require(%q).call("lookup", args)`, module)
		if !strings.Contains(detail, invocation) || !strings.Contains(detail, `"sku":{"type":"string"}`) {
			t.Fatalf("incomplete operation help for %s: %s", module, detail)
		}
	}
}

func TestExamplesMCP(t *testing.T) {
	m, checkCalls := startBasket(t, newExampleWorkspace(t, "mcp"), "--cap", "fs:read")
	discover := m.script("discover.js")
	// A missing or ambiguous match must not fall through to the first tool.
	for query, message := range map[string]string{"快递": "0 matches", "lookup": "2 matches"} {
		out := m.call("", discover, basketQueries(query))
		if out.Status != "runtime_error" || out.Error == nil || !strings.Contains(out.Error.Message, message) {
			t.Fatalf("query %q: want %s, got %+v", query, message, out)
		}
	}
	if out := m.call("", `help.search("exec.run").matches.some(m => m.module === "exec")`, nil); out.Status != "completed" || out.Result != false {
		t.Fatalf("readonly advertised command execution: %+v", out)
	}
	denied := m.call("", `require("exec")`, nil)
	if denied.Status != "runtime_error" || denied.Error == nil || !strings.Contains(denied.Error.Message, "module not found") || !strings.Contains(denied.Error.Message, "requires command execution capability") {
		t.Fatalf("readonly unexpectedly exposed exec: %+v", denied)
	}
	checkCalls(0)

	m.discoverBasket()
	checkCalls(0)
	m.run("quote.js", map[string]any{"sku": "tea"}, `{"sku":"tea","available":4,"cents":325}`)
	checkCalls(1)
	m.run("budget.js", map[string]any{"budgetCents": 1000}, `{"sku":"tea","units":3,"totalCents":975}`)
	m.run("budget.js", map[string]any{"budgetCents": 2000}, `{"sku":"tea","units":4,"totalCents":1300}`)
	checkCalls(1)

	if out := m.call("", `typeof quote`, nil); out.Status != "completed" || out.Result != "undefined" || !out.SessionClosed {
		t.Fatalf("one-shot window should be independent: %+v", out)
	}
	m.closeWindow()
}

func TestExamplesMCPOffline(t *testing.T) {
	ws := newExampleWorkspace(t, "mcp")
	var calls atomic.Int32
	stock := exampleLookup(t, "按商品查询库存", exampleProduct{Available: 4}, &calls)
	price := exampleLookup(t, "按商品查询单价（分）", exampleProduct{Cents: 325}, &calls)
	m := ws.startMCP(t, "--cap", "fs:read", "--mcp-server", "q7="+stock.URL, "--mcp-server", "b2="+price.URL)
	m.checkSummary("mcp/q7", "库存", "单价")
	m.checkSummary("mcp/b2", "单价", "库存")

	// The startup snapshot still names q7. Rechecking its schema must
	// stop discovery when the actual source has gone away.
	stock.Close()
	out := m.call("", m.script("discover.js"), basketQueries("库存"))
	if out.Status != "runtime_error" || out.Error == nil || !strings.Contains(out.Error.Message, "list tools") {
		t.Fatalf("expected a failed directory refresh: %+v", out)
	}
	out = m.call("", `const page = help.search("库存");
		const price = help.search("单价");
		page.partial && !page.matches.some(item => item.status === "listed") &&
			price.matches.some(item => item.module === "mcp/b2" && item.status === "listed")`, nil)
	if out.Status != "completed" || out.Result != true || calls.Load() != 0 {
		t.Fatalf("offline source still usable: calls=%d, %+v", calls.Load(), out)
	}
}
