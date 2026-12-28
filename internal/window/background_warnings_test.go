package window

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/llm"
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
					interactive := tui.NewTUIConsumer(console.NewRenderer(&screen, console.RenderConfig{}))
					plain := tui.NewPlainConsumer(&stdout, &stderr, console.RenderConfig{})
					var result agent.ExecResult
					_, err := win.Submit(ctx, console.SubmitRequest{Code: req.Code}, func(ev console.WindowEvent) error {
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

func TestOuterAskBackgroundWarningsOnce(t *testing.T) {
	for _, code := range []string{"// primary", "await doro.ask('primary'); 'outer-only'"} {
		t.Run(code, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			release, delivered := make(chan struct{}), make(chan struct{})
			page := mode.NewFunc("page", func(ctx context.Context, _ []any) (any, error) {
				select {
				case <-release:
					return mode.HostResult{Value: 42, SourceWarning: &mode.SourceWarning{Source: "late-page", Hint: "continue reading"}}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			})
			done := mode.NewSyncFunc("done", func(context.Context, []any) (any, error) {
				close(delivered)
				return nil, nil
			})
			var prompts []string
			capture := func(_ context.Context, req llm.Request, _ func(llm.Event) error) (llm.Response, error) {
				prompts = append(prompts, req.Messages[len(req.Messages)-1].TextContent())
				return llm.Response{Content: "done", StopReason: llm.StopReasonEndTurn}, nil
			}
			mock := llm.NewMockClient(
				func(context.Context, llm.Request, func(llm.Event) error) (llm.Response, error) {
					return llm.Response{ToolCalls: []llm.ToolCall{{ID: "inner", Name: agent.DefaultToolName,
						Arguments: json.RawMessage(`{"code":"21*2"}`)}}, StopReason: llm.StopReasonToolUse}, nil
				},
				func(ctx context.Context, _ llm.Request, _ func(llm.Event) error) (llm.Response, error) {
					// The inner tool has committed a higher public sequence already.
					close(release)
					select {
					case <-delivered:
						return llm.Response{Content: "first answer", StopReason: llm.StopReasonEndTurn}, nil
					case <-ctx.Done():
						return llm.Response{}, ctx.Err()
					}
				}, capture, capture,
			)
			win, err := New(Config{Agent: &DoroConfig{Client: mock, Model: "mock"}})
			if err != nil {
				t.Fatal(err)
			}
			defer win.Close()
			first, err := win.ExecuteAgentTool(ctx, agent.ExecRequest{
				Inputs: map[string]any{"page": page, "done": done},
				Code:   "const saved = inputs.page().then(() => inputs.done());",
			})
			if err != nil || first.Error != nil {
				t.Fatalf("setup: %+v, %v", first, err)
			}
			for _, input := range []string{code, "// follow-up", "// again"} {
				if _, err := win.Submit(ctx, console.SubmitRequest{Code: input}, nil); err != nil {
					t.Fatal(err)
				}
			}
			outer, ok := win.Record().Get(2)
			if !ok || !outer.HasBackgroundWarnings() || len(prompts) != 2 ||
				strings.Count(prompts[0], "late-page") != 1 || !strings.Contains(prompts[0], "turn 1") ||
				strings.Contains(prompts[0], "primary") || strings.Contains(prompts[0], "first answer") ||
				strings.Contains(prompts[0], "outer-only") || strings.Contains(prompts[1], "late-page") {
				t.Fatalf("outer=%+v prompts=%q", outer, prompts)
			}
		})
	}
}

func TestNestedReplyBackgroundWarningsOnce(t *testing.T) {
	var feedback, repeated, nextPrompt string
	mock := llm.NewMockClient(
		func(context.Context, llm.Request, func(llm.Event) error) (llm.Response, error) {
			return llm.Response{ToolCalls: []llm.ToolCall{{ID: "ask", Name: agent.DefaultToolName,
				Arguments: json.RawMessage(`{"code":"const answer = await user.ask('value?'); releaseOuter(); await outer; answer + 1"}`)}}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(_ context.Context, req llm.Request, _ func(llm.Event) error) (llm.Response, error) {
			feedback = lastToolResultText(req)
			return llm.Response{ToolCalls: []llm.ToolCall{{ID: "again", Name: agent.DefaultToolName,
				Arguments: json.RawMessage(`{"code":"await saved"}`)}}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(_ context.Context, req llm.Request, _ func(llm.Event) error) (llm.Response, error) {
			repeated = lastToolResultText(req)
			return llm.Response{Content: "done", StopReason: llm.StopReasonEndTurn}, nil
		},
		func(_ context.Context, req llm.Request, _ func(llm.Event) error) (llm.Response, error) {
			nextPrompt = req.Messages[len(req.Messages)-1].TextContent()
			return llm.Response{Content: "done", StopReason: llm.StopReasonEndTurn}, nil
		},
	)
	win, err := New(Config{
		Agent: &DoroConfig{Client: mock, Model: "mock"},
		UserAsker: TUIUserAsker(func(context.Context, int, string, bool) (string, error) {
			return "release(); await saved", nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer win.Close()
	page := mode.NewSyncFunc("page", func(_ context.Context, args []any) (any, error) {
		return mode.HostResult{Value: 42, SourceWarning: &mode.SourceWarning{
			Source: args[0].(string), Truncated: true, NextOffset: 11, Hint: "continue",
		}}, nil
	})
	first, err := win.ExecuteAgentTool(t.Context(), agent.ExecRequest{Inputs: map[string]any{"page": page}, Code: `
		let release, releaseOuter;
		const saved = new Promise(r => { release = r }).then(() => {
			for (let i=0; i<9; i++) inputs.page("reply-page-" + i);
			return 42;
		});
		const outer = new Promise(r => { releaseOuter = r }).then(() => inputs.page("tool-page"));
	`})
	if err != nil || first.Error != nil {
		t.Fatalf("setup: %+v, %v", first, err)
	}
	var screen strings.Builder
	for _, code := range []string{"// start", "// next"} {
		_, err := win.Submit(t.Context(), console.SubmitRequest{Code: code}, func(ev console.WindowEvent) error {
			if tr := ev.ToolResult; tr != nil {
				screen.WriteString(tr.BackgroundNotice())
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	var got struct {
		agent.BackgroundWarnings
		Result    int
		Truncated bool
	}
	if json.Unmarshal([]byte(feedback), &got) != nil || got.Result != 43 || got.Truncated ||
		len(got.BackgroundSourceWarnings) != 8 || got.BackgroundSourceWarningsDropped != 2 ||
		strings.Count(feedback, "reply-page") != 7 || strings.Count(feedback, "tool-page") != 1 {
		t.Fatalf("waiting model feedback: %s", feedback)
	}
	for _, w := range got.BackgroundSourceWarnings {
		if w.TurnSeq != first.Index || w.Hint != "continue" || w.NextOffset != 11 {
			t.Fatalf("lost origin or hint: %+v", w)
		}
	}
	if repeated == "" || strings.Contains(repeated, "background_source_warnings") || nextPrompt != "next" {
		t.Fatalf("replayed receipt: %q, %q", repeated, nextPrompt)
	}
	for _, text := range []string{screen.String(), win.Record().ExportJS()} {
		if strings.Count(text, `for "reply-page-`) != 8 || strings.Count(text, `for "tool-page"`) != 1 || strings.Count(text, "omitted (1)") != 1 {
			t.Fatalf("duplicate or missing public notice: %s", text)
		}
	}
}
