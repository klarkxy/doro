package mcpserver

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"testing/synctest"

	"github.com/klarkxy/doro/mode"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// All three subscribers share a wakeup. Distinct sources make a missing
// or misattributed receipt visible even when the deliveries are reordered.
func TestMCPWindowSubscriberThenableWarnings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := openAsyncWindow(t, map[string]any{
			"work": mode.NewFunc("probe.work", func(_ context.Context, args []any) (any, error) {
				w := mode.SourceWarning{Source: args[0].(string), Reason: "limit"}
				return mode.HostResult{Value: 42, SourceWarning: &w}, nil
			}),
		})
		first := c.run(t, "subscribers", "const source = sleep(10);")
		second := c.run(t, "subscribers", `
			const thenable = name => ({ then(resolve) { resolve(require("probe").work(name)) } });
			const saved = [
				source.then(() => Promise.resolve(thenable("resolve"))),
				source.then(() => new Promise(resolve => resolve(thenable("constructor")))),
				source.then(() => thenable("direct"))
			];
		`)
		if first.TurnSeq != 1 || second.TurnSeq != 2 || len(first.BackgroundSourceWarnings) != 0 || len(second.BackgroundSourceWarnings) != 0 {
			t.Fatalf("setup: first=%+v second=%+v", first, second)
		}
		reply, err := c.cs.CallTool(t.Context(), &mcp.CallToolParams{Name: RunCodeToolName, Arguments: map[string]any{
			"session": "subscribers", "code": "await Promise.all(saved)",
		}})
		if err != nil {
			t.Fatal(err)
		}
		out := decodeRunCodeOutput(t, reply)
		values := []any{float64(42), float64(42), float64(42)}
		if reply.IsError || out.Status != "completed" || out.TurnSeq != 3 || !reflect.DeepEqual(out.Result, values) ||
			len(out.BackgroundSourceWarnings) != 3 || out.BackgroundSourceWarningsDropped != 0 {
			t.Fatalf("collector: %+v", out)
		}
		want := map[string]bool{"resolve": true, "constructor": true, "direct": true}
		for _, w := range out.BackgroundSourceWarnings {
			if !want[w.Source] || w.Reason != "limit" || w.TurnSeq != second.TurnSeq {
				t.Fatalf("wrong or duplicate origin: %+v", out.BackgroundSourceWarnings)
			}
			delete(want, w.Source)
		}
		var wire struct {
			Warnings   []mode.BackgroundSourceWarning `json:"background_source_warnings"`
			Foreground json.RawMessage                `json:"source_warnings"`
		}
		if len(reply.Content) != 1 {
			t.Fatalf("expected one text receipt, got %d entries", len(reply.Content))
		}
		text, ok := reply.Content[0].(*mcp.TextContent)
		if !ok || json.Unmarshal([]byte(text.Text), &wire) != nil || wire.Foreground != nil ||
			!reflect.DeepEqual(wire.Warnings, out.BackgroundSourceWarnings) {
			t.Fatalf("text receipt: %+v", reply.Content)
		}
	})
}
