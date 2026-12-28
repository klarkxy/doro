package window

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/preset"
	"github.com/klarkxy/doro/internal/tui"
	"github.com/klarkxy/doro/mode"
)

func TestSourceWarningsOnSharedWindow(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("hit"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ro, err := preset.DefaultRegistry().Build(t.Context(), []string{preset.ReadOnlyPresetName}, preset.ApplyOptions{
		WorkDir: root, ConfineWorkDir: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()

	var prompt, feedback string
	mock := llm.NewMockClient(
		func(_ context.Context, req llm.Request, _ func(llm.Event) error) (llm.Response, error) {
			prompt = req.Messages[len(req.Messages)-1].TextContent()
			call := llm.ToolCall{ID: "grep", Name: agent.DefaultToolName, Arguments: json.RawMessage(
				`{"code":"await user.ask('count?'); return (await require('fs').grep('hit',{maxMatches:1})).matches.length"}`)}
			return llm.Response{Model: "mock", ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(_ context.Context, req llm.Request, _ func(llm.Event) error) (llm.Response, error) {
			feedback = lastToolResultText(req)
			return llm.Response{Content: "done", StopReason: llm.StopReasonEndTurn}, nil
		},
	)
	win, err := New(Config{
		ModeOptions: mode.Options{Modules: ro.Registry},
		Agent:       &DoroConfig{Client: mock, Model: "mock"},
		UserAsker: TUIUserAsker(func(context.Context, int, string, bool) (string, error) {
			return `(await require("fs").list(".", {maxEntries:1})).length`, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer win.Close()

	var screen, stdout, stderr bytes.Buffer
	rich := tui.NewTUIConsumer(console.NewRenderer(&screen, console.RenderConfig{}))
	plain := tui.NewPlainConsumer(&stdout, &stderr, console.RenderConfig{})
	emit := func(ev console.WindowEvent) error {
		if tr := ev.ToolResult; tr != nil && tr.Notice != "" && (tr.Truncated || tr.Preview) {
			t.Errorf("source warning changed output metadata: %+v", tr)
		}
		if err := rich.Consume(ev); err != nil {
			return err
		}
		return plain.Consume(ev)
	}
	for _, code := range []string{`(await require("fs").read("a", {maxBytes:1})).bytes`, "// check the result", "42"} {
		if _, err := win.Submit(t.Context(), console.SubmitRequest{Actor: "user", Code: code}, emit); err != nil {
			t.Fatal(err)
		}
	}
	for _, source := range []string{"fs.read", "fs.list", "fs.grep"} {
		for _, rendered := range []string{screen.String(), stderr.String()} {
			if strings.Count(rendered, "Upstream "+source) != 1 {
				t.Errorf("%s notice missing or repeated: %q", source, rendered)
			}
		}
	}
	if strings.Contains(stdout.String(), "Upstream") || !strings.Contains(prompt, "Upstream fs.read") ||
		!strings.Contains(feedback, "Upstream fs.grep") || !strings.Contains(feedback, "offset: 1") {
		t.Errorf("stdout=%q prompt=%q feedback=%q", stdout.String(), prompt, feedback)
	}

	// Looking up earlier evidence must not turn it into a fresh warning.
	replay, err := win.ExecuteAgentTool(t.Context(), agent.ExecRequest{Code: `
		const history = session.history();
		const rows = history.filter(row => row.notice);
		return rows.length === 3 && !history.at(-1).notice && rows.every(row => {
			const shown = session.show(row.turn_seq);
			return shown.notice === row.notice && shown.rendered.includes(row.notice);
		});
	`})
	if err != nil || replay.Value != true || replay.Notice != "" || replay.SourceTruncated {
		t.Fatalf("history replay: %+v err=%v", replay, err)
	}
}

func TestWindowCancellationKeepsSourceAndVariableNotices(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stuck bool
		want  string
	}{
		{"soft", false, "variables were preserved"},
		{"hard", true, "previous variables were lost"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			win, err := New(Config{})
			if err != nil {
				t.Fatal(err)
			}
			defer win.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			release := make(chan struct{})
			defer close(release)
			runner := agent.RunnerFunc(func(ctx context.Context, req agent.ExecRequest) (agent.ExecResult, error) {
				req.Inputs = map[string]any{
					"page": mode.NewSyncFunc("page", func(context.Context, []any) (any, error) {
						return mode.HostResult{Value: 1, SourceWarning: &mode.SourceWarning{
							Source: "lookup", Reason: "limit", Truncated: true, Hint: "More rows available.",
						}}, nil
					}),
					"stop": mode.NewSyncFunc("stop", func(context.Context, []any) (any, error) {
						cancel()
						if tc.stuck {
							<-release // Force the runtime past its interrupt grace period.
						}
						return nil, nil
					}),
				}
				return win.ExecuteAgentTool(ctx, req)
			})
			client := llm.NewMockClient(func(context.Context, llm.Request, func(llm.Event) error) (llm.Response, error) {
				call := llm.ToolCall{ID: "page", Name: agent.DefaultToolName, Arguments: json.RawMessage(
					`{"code":"inputs.page(); inputs.stop(); while (true) {}"}`)}
				return llm.Response{ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
			})
			loop, err := agent.NewLoop(agent.Config{Client: client, Runner: runner})
			if err != nil {
				t.Fatal(err)
			}
			var receipt *agent.ToolCallResultEvent
			res, err := loop.RunTurn(ctx, agent.TurnInput{UserMessage: "read page"}, func(ev agent.Event) error {
				if ev.Type == agent.EventToolCallResult {
					receipt = ev.ToolResult
				}
				return nil
			})
			if err != nil || res.StopReason != agent.StopCanceled || receipt == nil || receipt.SessionClosed != tc.stuck {
				t.Fatalf("cancellation: receipt=%+v stop=%s err=%v", receipt, res.StopReason, err)
			}
			feedback := lastToolResultText(llm.Request{Messages: res.History})
			for _, notice := range []string{receipt.Notice, feedback} {
				if strings.Count(notice, tc.want) != 1 || strings.Count(notice, "Upstream lookup") != 1 {
					t.Errorf("missing or repeated cancellation/source notice: %q", notice)
				}
			}
		})
	}
}
