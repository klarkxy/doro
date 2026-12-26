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
func exampleLookup(t *testing.T, description string, product exampleProduct, calls *atomic.Int32) string {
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
	t.Cleanup(server.Close)
	return server.URL
}

func TestExamplesMCP(t *testing.T) {
	ws := newExampleWorkspace(t, "mcp")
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
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	proc := startRealMCPSubprocess(t, ctx, ws.bin, ws.env, ws.dir,
		"mcp", "--no-archive", "--preset", "readonly", "--workdir", ".", "--confine-workdir",
		"--mcp-server", "q7="+stock, "--mcp-server", "b2="+price)
	list, err := proc.session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Tools) != 1 || list.Tools[0].Name != "run_code" || !strings.Contains(list.Tools[0].Description, "help") {
		t.Fatalf("expected one run_code tool with discovery guidance: %+v", list.Tools)
	}
	desc := list.Tools[0].Description
	for module, term := range map[string]string{"mcp/q7": "库存", "mcp/b2": "单价"} {
		_, tail, found := strings.Cut(desc, module+" [")
		words, _, complete := strings.Cut(tail, "]")
		if !found || !complete || !strings.Contains(words, term) {
			t.Fatalf("missing %s task term %q before first call: %s", module, term, desc)
		}
	}
	t.Log("run_code:", desc)

	script := func(name string) string {
		t.Helper()
		code, err := os.ReadFile(filepath.Join(ws.dir, "examples", "mcp", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(code)
	}
	call := func(session, code string, inputs map[string]any) mcpserver.RunCodeOutput {
		t.Helper()
		args := map[string]any{"code": code}
		if session != "" {
			args["session"] = session
		}
		if inputs != nil {
			args["inputs"] = inputs
		}
		res, err := proc.session.CallTool(ctx, &mcp.CallToolParams{Name: "run_code", Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		return decodeMCPOutput(t, res)
	}

	discover := script("discover.js")
	queries := func(stock string) map[string]any {
		return map[string]any{"stockQuery": stock, "priceQuery": "单价"}
	}
	// A missing or ambiguous match must not fall through to the first tool.
	for query, message := range map[string]string{"快递": "0 matches", "lookup": "2 matches"} {
		out := call("", discover, queries(query))
		if out.Status != "runtime_error" || out.Error == nil || !strings.Contains(out.Error.Message, message) {
			t.Fatalf("query %q: want %s, got %+v", query, message, out)
		}
	}
	if out := call("", `help.search("exec.run").matches.some(m => m.module === "exec")`, nil); out.Status != "completed" || out.Result != false {
		t.Fatalf("readonly advertised command execution: %+v", out)
	}
	denied := call("", `require("exec")`, nil)
	if denied.Status != "runtime_error" || denied.Error == nil || !strings.Contains(denied.Error.Message, "module not found") || strings.Contains(denied.Error.Message, "exec") {
		t.Fatalf("readonly unexpectedly exposed exec: %+v", denied)
	}
	checkCalls(0)

	const window = "basket-example"
	var sessionID string
	var turn int64
	run := func(code string, inputs map[string]any, want string) {
		t.Helper()
		out := call(window, code, inputs)
		turn++
		if turn == 1 {
			sessionID = out.SessionID
			// One operation description per business query, before tools/call.
			if len(out.Logs) != 2 || out.LogsTruncated {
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
		if out.Status != "completed" || !out.HasResult || out.Preview || out.Truncated ||
			out.SessionID == "" || out.SessionID != sessionID || out.TurnSeq != turn || out.SessionClosed {
			t.Fatalf("unexpected turn %d: %+v", turn, out)
		}
		for _, entry := range out.Logs {
			t.Log(entry.Message)
		}
		data, err := json.Marshal(out.Result)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s turn %d: %s", window, turn, data)
		checkExampleJSON(t, string(data), want)
	}
	run(discover, queries("库存"), `{"stock":{"module":"mcp/q7","name":"lookup"},"price":{"module":"mcp/b2","name":"lookup"}}`)
	checkCalls(0)
	run(script("quote.js"), map[string]any{"sku": "tea"}, `{"sku":"tea","available":4,"cents":325}`)
	checkCalls(1)
	budget := script("budget.js")
	run(budget, map[string]any{"budgetCents": 1000}, `{"sku":"tea","units":3,"totalCents":975}`)
	run(budget, map[string]any{"budgetCents": 2000}, `{"sku":"tea","units":4,"totalCents":1300}`)
	checkCalls(1)

	if out := call("", `typeof quote`, nil); out.Status != "completed" || out.Result != "undefined" || !out.SessionClosed {
		t.Fatalf("one-shot window should be independent: %+v", out)
	}
	if out := call(window, "await session.close()", nil); out.Status != "completed" || !out.SessionClosed {
		t.Fatalf("session.close: %+v", out)
	}
	if err := proc.CloseGracefully(5 * time.Second); err != nil {
		t.Fatal(err)
	}
}
