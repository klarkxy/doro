package window

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/tui"
	"github.com/klarkxy/doro/mode"
)

func TestWindowAgentBackgroundWarnings(t *testing.T) {
	for _, name := range []string{"shared", "floor", "floor exit", "human"} {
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
			if name == "human" {
				execute = func(ctx context.Context, req agent.ExecRequest) (agent.ExecResult, error) {
					var screen, stdout, stderr bytes.Buffer
					interactive := tui.NewTUIConsumer(tui.NewRenderer(&screen, tui.RenderConfig{}))
					plain := tui.NewPlainConsumer(&stdout, &stderr, tui.RenderConfig{})
					var result agent.ExecResult
					_, err := win.Submit(ctx, tui.SubmitRequest{Code: req.Code}, func(ev tui.WindowEvent) error {
						if tr := ev.ToolResult; tr != nil {
							result.BackgroundWarnings, result.Value, result.Truncated = tr.BackgroundWarnings, tr.Result, tr.Truncated
						}
						return errors.Join(interactive.Consume(ev), plain.Consume(ev))
					})
					if strings.Contains(stdout.String(), "probe") || len(plain.Summary().Notices) != 1 ||
						strings.Count(stderr.String(), "uncertain coverage") != 1 || strings.Count(screen.String(), "uncertain coverage") != 1 {
						t.Fatalf("screen=%q stdout=%q stderr=%q", screen.String(), stdout.String(), stderr.String())
					}
					return result, err
				}
			} else if name != "shared" {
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
			got.BackgroundSourceWarnings[0].Source = "modified"
			history := win.Record().History(1)
			if len(history) != 1 || len(history[0].BackgroundSourceWarnings) != 1 || history[0].BackgroundSourceWarnings[0].Source != "probe" {
				t.Fatalf("warning missing or aliased in shared history: %+v", history)
			}
			history[0].BackgroundSourceWarnings[0].Source = "modified"
			text := win.Record().FormatTurnsForAgentWithBudget(win.Record().History(1), 0)
			if !strings.Contains(text, "turn 1") || !strings.Contains(text, "probe") || strings.Contains(text, "modified") {
				t.Fatalf("shared context: %s", text)
			}
		})
	}
}
