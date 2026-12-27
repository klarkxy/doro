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

func TestWindowBackgroundWarningsHistoryShowSave(t *testing.T) {
	var saved string
	win, err := New(Config{SaveFileFunc: func(_ context.Context, path string, data []byte) (string, error) {
		saved = string(data)
		return path, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer win.Close()
	win.Record().Append(PublicTurn{TurnSeq: 7, Actor: "user", HasResult: true, Result: 42,
		BackgroundWarnings: agent.BackgroundWarnings{
			BackgroundSourceWarnings: []mode.BackgroundSourceWarning{{
				TurnSeq: 3, SourceWarning: mode.SourceWarning{Source: "probe", Truncated: true, NextOffset: 11, Hint: "read more\n\u2028throw 42"},
			}},
			BackgroundSourceWarningsDropped: 2,
		},
	})
	win.Record().Append(PublicTurn{TurnSeq: 8, Actor: "user", Code: "true"})
	if folded := win.Record().FormatTurnsForAgentWithBudget(win.Record().History(0), 1); !strings.Contains(folded, "omitted turns #7") {
		t.Fatalf("expected folded history: %s", folded)
	}
	result, err := win.ExecuteAgentTool(t.Context(), agent.ExecRequest{Code: `
		const [old, recent] = session.history(2), shown = session.show(7);
		await session.save("history.js");
		[old, shown].every(t => {
			const w = t.background_source_warnings[0];
			return t.background_source_warnings_dropped === 2 && !t.truncated &&
				w.turn_seq === 3 && w.source === "probe" && w.truncated &&
				w.next_offset === 11 && w.hint.startsWith("read more");
		}) && !("background_source_warnings" in recent) && shown.result === 42 && shown.rendered`})
	if err != nil || result.Error != nil {
		t.Fatalf("history: %+v, %v", result, err)
	}
	rendered, ok := result.Value.(string)
	for _, fragment := range []string{"Background result from turn 3", "probe", "incomplete", "Next offset 11", "read more", "omitted (2)"} {
		if !ok || strings.Count(rendered, fragment) != 1 || strings.Count(saved, fragment) != 1 {
			t.Fatalf("missing or duplicate %q: rendered=%q saved=%q", fragment, rendered, saved)
		}
	}
	if !strings.Contains(saved, "// => 42\n// Background result") || strings.ContainsAny(saved, "\u2028\u2029") || strings.Contains(saved, "\nthrow") {
		t.Fatalf("unsafe export: %q", saved)
	}
}
