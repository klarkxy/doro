package mcpserver

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/klarkxy/doro/mode"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPWindowBackgroundSourceWarnings(t *testing.T) {
	release := make(chan struct{})
	w := mode.SourceWarning{Source: "probe.page", Reason: "limit", Truncated: true, NextOffset: 2, Hint: "Continue at offset 2."}
	c := openAsyncWindow(t, map[string]any{
		"page": mode.NewFunc("probe.page", func(ctx context.Context, _ []any) (any, error) {
			select {
			case <-release:
				return mode.HostResult{Value: []any{2, 1}, ArrayProperties: map[string]any{"truncated": true}, SourceWarning: &w}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}),
		"release": mode.NewSyncFunc("probe.release", func(context.Context, []any) (any, error) {
			close(release)
			return nil, nil
		}),
	})
	first := c.run(t, "pages", `const pending = require("probe").page()`)
	c.want(t, "pages", `"unrelated"`, "unrelated")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reply, err := c.cs.CallTool(ctx, &mcp.CallToolParams{Name: RunCodeToolName, Arguments: map[string]any{
		"session": "pages", "code": `
			require("probe").release();
			const rows = await pending;
			return rows.truncated && rows.map(x => x).sort().pop();
		`,
	}})
	if err != nil {
		t.Fatal(err)
	}
	out := decodeRunCodeOutput(t, reply)
	want := []mode.BackgroundSourceWarning{{TurnSeq: first.TurnSeq, SourceWarning: w}}
	if reply.IsError || first.TurnSeq == 0 || out.Result != float64(2) || out.Truncated || out.Notice != "" ||
		!reflect.DeepEqual(out.BackgroundSourceWarnings, want) || out.BackgroundSourceWarningsDropped != 0 {
		t.Fatalf("aggregate: %+v", out)
	}
	var raw map[string]json.RawMessage
	if len(reply.Content) != 1 || json.Unmarshal([]byte(reply.Content[0].(*mcp.TextContent).Text), &raw) != nil ||
		raw["source_warnings"] != nil || raw["background_source_warnings"] == nil {
		t.Fatalf("unexpected text receipt: %+v", reply.Content)
	}
	if next := c.run(t, "pages", `(await pending).length`); len(next.BackgroundSourceWarnings) != 0 || next.Result != float64(2) {
		t.Fatalf("duplicate receipt: %+v", next)
	}
}
