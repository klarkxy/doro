package window

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/mode"
)

func TestWindowAgentBackgroundWarnings(t *testing.T) {
	for _, name := range []string{"shared", "floor", "floor exit"} {
		t.Run(name, func(t *testing.T) {
			win, err := New(Config{})
			if err != nil {
				t.Fatal(err)
			}
			defer win.Close()
			page := mode.NewFunc("page", func(context.Context, []any) (any, error) {
				return mode.HostResult{Value: 42, SourceWarning: &mode.SourceWarning{
					Source: "probe", Reason: "unknown", Hint: "verify",
				}}, nil
			})
			first, err := win.ExecuteAgentTool(t.Context(), agent.ExecRequest{
				CallID: "start", Inputs: map[string]any{"page": page}, Timeout: 2 * time.Second,
				Code: `let release; const saved = new Promise(r => { release = r }).then(() => inputs.page());`,
			})
			if err != nil || first.Index == 0 || len(first.BackgroundSourceWarnings) != 0 {
				t.Fatalf("setup: %+v, err=%v", first, err)
			}
			execute := win.ExecuteAgentTool
			if name != "shared" {
				floor := &windowFloorRunner{win: win, sess: win.Session(), actor: "doro", floorDepth: 1}
				execute = floor.Execute
			}
			req := agent.ExecRequest{CallID: "collect", Code: "release(); await saved", Timeout: 2 * time.Second}
			var wantErr error
			if name == "floor exit" {
				req.Code += "; exit(7)"
				wantErr = mode.ErrClosed
			}
			got, err := execute(t.Context(), req)
			if !errors.Is(err, wantErr) || len(got.BackgroundSourceWarnings) != 1 || got.BackgroundSourceWarningsDropped != 0 ||
				got.SourceTruncated || got.Truncated || (wantErr == nil && got.Value != int64(42)) {
				t.Fatalf("collector: %+v, err=%v", got, err)
			}
			if w := got.BackgroundSourceWarnings[0]; w.TurnSeq != first.Index || w.Source != "probe" || w.Truncated || w.Hint != "verify" {
				t.Fatalf("wrong warning: %+v", w)
			}
		})
	}
}
