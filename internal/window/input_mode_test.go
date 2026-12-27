package window

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/nyaosorg/go-readline-ny/keys"
	"github.com/nyaosorg/go-ttyadapter/auto"

	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/tui"
	"github.com/klarkxy/doro/mode"
)

func TestAIInputPreservesQuestionThroughDoroAsk(t *testing.T) {
	client := llm.NewMockClient(func(context.Context, llm.Request, func(llm.Event) error) (llm.Response, error) {
		return llm.Response{Content: "ok", StopReason: llm.StopReasonEndTurn}, nil
	})
	win, err := New(Config{Agent: &DoroConfig{Client: client, Model: "mock"}})
	if err != nil {
		t.Fatal(err)
	}
	defer win.Close()
	if _, err := win.Doro().Ask(t.Context(), " \t\n　"); !errors.Is(err, mode.ErrInvalidArgument) {
		t.Fatalf("blank question: %v", err)
	}

	const first, last = "    if ready:", "        run() \t "
	pilot := &auto.Pilot{Text: []string{
		".mode ai", keys.Enter, first + "\\", keys.Enter, last, keys.Enter, keys.CtrlD,
	}}
	ed := tui.NewReadlineEditor(tui.ReadlineConfig{Tty: pilot, Writer: io.Discard})
	defer ed.Close()
	ui := tui.New(tui.Config{Editor: ed, Backend: win, HasModel: true, Stdout: io.Discard, Stderr: io.Discard})
	defer ui.Close()
	if err := ui.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := first + "\n" + last
	history := win.Record().History(0)
	if len(history) == 0 || history[0].CommentText != want {
		t.Fatalf("public question: %+v", history)
	}
	reqs := client.Requests()
	if len(reqs) != 1 || len(reqs[0].Messages) == 0 {
		t.Fatalf("model requests: %+v", reqs)
	}
	msgs := reqs[0].Messages
	if got := msgs[len(msgs)-1].TextContent(); got != want {
		t.Fatalf("model question = %q, want %q", got, want)
	}
}
