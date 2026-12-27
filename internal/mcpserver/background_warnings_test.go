package mcpserver

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"testing/synctest"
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
				return mode.HostResult{Value: []any{2, 1}, ArrayProperties: map[string]any{"truncated": true, "nextOffset": w.NextOffset}, SourceWarning: &w}, nil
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
			return rows.truncated && rows.nextOffset === 2 && rows.map(x => x).sort().pop();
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

func TestMCPWindowBackgroundWarningOnTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := mode.SourceWarning{Source: "probe.page", Reason: "limit", Truncated: true, NextOffset: 1}
		c := openAsyncWindow(t, map[string]any{
			"page": mode.NewFunc("probe.page", func(context.Context, []any) (any, error) {
				return mode.HostResult{Value: []any{42}, SourceWarning: &w}, nil
			}),
		})
		first := c.run(t, "slow", `
			let release;
			const saved = new Promise(r => { release = r }).then(() => require("probe").page());
		`)
		res, err := c.cs.CallTool(t.Context(), &mcp.CallToolParams{Name: RunCodeToolName, Arguments: map[string]any{
			"session": "slow", "timeout_ms": 250,
			"code": `release(); await saved; await sleep(1000)`,
		}})
		if err != nil || !res.IsError {
			t.Fatalf("expected soft timeout: %v, %v", res, err)
		}
		out := decodeRunCodeOutput(t, res)
		want := []mode.BackgroundSourceWarning{{TurnSeq: first.TurnSeq, SourceWarning: w}}
		if out.Status != "timeout" || out.SessionClosed || !out.StatePartial || !reflect.DeepEqual(out.BackgroundSourceWarnings, want) {
			t.Fatalf("timed out while collecting a late result: %+v", out)
		}
		var text RunCodeOutput
		if len(res.Content) != 1 || json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &text) != nil ||
			!reflect.DeepEqual(text.BackgroundSourceWarnings, want) {
			t.Fatalf("text receipt: %+v", res.Content)
		}
		next := c.run(t, "slow", `(await saved)[0]`)
		if next.Result != float64(42) || len(next.BackgroundSourceWarnings) != 0 || next.SessionID != first.SessionID {
			t.Fatalf("after soft timeout: %+v", next)
		}
		c.want(t, "slow", readActivity, "idle|0|0|0|4")
	})
}
