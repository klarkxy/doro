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
	rich := tui.NewTUIConsumer(tui.NewRenderer(&screen, tui.RenderConfig{}))
	plain := tui.NewPlainConsumer(&stdout, &stderr, tui.RenderConfig{})
	emit := func(ev tui.WindowEvent) error {
		if tr := ev.ToolResult; tr != nil && tr.Notice != "" && (tr.Truncated || tr.Preview) {
			t.Errorf("source warning changed output metadata: %+v", tr)
		}
		if err := rich.Consume(ev); err != nil {
			return err
		}
		return plain.Consume(ev)
	}
	for _, code := range []string{`(await require("fs").read("a", {maxBytes:1})).bytes`, "// check the result", "42"} {
		if _, err := win.Submit(t.Context(), tui.SubmitRequest{Actor: "user", Code: code}, emit); err != nil {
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
