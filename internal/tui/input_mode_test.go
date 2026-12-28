package tui

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/nyaosorg/go-readline-ny/keys"
	"github.com/nyaosorg/go-ttyadapter/auto"

	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/mode"
)

func TestAIInputIsOnlyJSComments(t *testing.T) {
	sess, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	for _, tc := range []struct{ text, code string }{
		{"", ""},
		{" \t\n　", ""},
		{"你好！", "// 你好！"},
		{"*/ throw 1; /*", "// */ throw 1; /*"},
		{"  第一行\n\n  第二行\n", "//   第一行\n// \n//   第二行\n// "},
		{"/*\r\n*/\rthrow 1;\nthrow 2;\u2028throw 3;\u2029throw 4;",
			"// /*\n// */\n// throw 1;\n// throw 2;\n// throw 3;\n// throw 4;"},
		{"'\")\n.mode js\nexit(7)", "// '\")\n// .mode js\n// exit(7)"},
	} {
		code, cls := aiInput.prepare(tc.text)
		if code != tc.code {
			t.Errorf("prepare(%q) = %q, want %q", tc.text, code, tc.code)
		}
		if tc.code == "" {
			if cls.Kind != console.InputEmpty {
				t.Errorf("blank input classified as %v", cls)
			}
			continue
		}
		if cls.Kind != console.InputCommentOnly || cls.CommentText != tc.text || console.ClassifyInput(code).Kind != console.InputCommentOnly {
			t.Errorf("lost question or executable code: %q => %q, %+v", tc.text, code, cls)
		}
		// Exercise the real JS parser too. console.ClassifyInput alone cannot prove
		// that CR and Unicode line separators cannot escape a line comment.
		res, err := sess.Submit(t.Context(), mode.Request{Code: code + "\n'after'"})
		if err != nil || res.Error != nil || res.Value != "after" {
			t.Fatalf("replaying %q: result=%+v, err=%v", code, res, err)
		}
	}
}

func TestInputModeReadline(t *testing.T) {
	ed := NewReadlineEditor(ReadlineConfig{
		Writer: io.Discard, Color: true,
		Tty: &auto.Pilot{Text: []string{
			"1 +", keys.Enter, keys.CtrlUnderbar, "2", keys.Enter,
			"\x1f",
			"中", keys.CtrlUnderbar, "文？(", keys.Enter,
			"第一行\\", keys.Enter, "\\", keys.Enter, keys.CtrlUnderbar, ".mode js", keys.Enter,
			"丢弃\\", keys.Enter, "草稿", keys.CtrlC,
			keys.Up, keys.Enter,
			".mode js", keys.Enter,
			keys.Up, keys.Enter,
			" ", keys.CtrlUnderbar, "3", keys.Enter,
			".mode ai", keys.Enter,
			".mode toggle", keys.Enter,
			keys.CtrlD,
		}},
	})
	defer ed.Close()
	for i, tc := range []struct {
		mode inputMode
		text string
		next inputMode
		err  error
	}{
		{jsInput, "1 +\n2", "", nil},
		{jsInput, "", aiInput, nil},
		{aiInput, "中文？(", "", nil},
		{aiInput, "第一行\n\n.mode js", "", nil},
		{aiInput, "", "", ErrInterrupted},
		{aiInput, "第一行\n\n.mode js", "", nil},
		{aiInput, "", jsInput, nil},
		{jsInput, "1 +\n2", "", nil},
		{jsInput, " 3", "", nil},
		{jsInput, "", aiInput, nil},
		{aiInput, "", jsInput, nil},
		{jsInput, "", "", io.EOF},
	} {
		text, next, err := tc.mode.readInput(t.Context(), ed, "> ", ". ")
		if text != tc.text || next != tc.next || !errors.Is(err, tc.err) {
			t.Fatalf("step %d: got (%q, %q, %v), want %+v", i, text, next, err, tc)
		}
	}
	if got := ed.History(); !slices.Equal(got, []string{"1 +\n2", "1 +\n2", " 3"}) {
		t.Errorf("executable history = %q", got)
	}
	if got := ed.aiHistory.Len(); got != 3 {
		t.Errorf("AI history has %d entries, want 3", got)
	}
	if _, bound := ed.editor.KeyMap.Lookup(keys.CtrlUnderbar); bound || len(ed.editor.Highlight) == 0 {
		t.Error("mode-specific key or highlighting leaked out of the submission")
	}
}

// Exercise both method promotion and a decorator exposing only LineEditor.
func TestInputModeWrappedEditorHistory(t *testing.T) {
	for _, tc := range []struct {
		name string
		wrap func(*ReadlineEditor) LineEditor
	}{
		{"embedded", func(ed *ReadlineEditor) LineEditor { return struct{ *ReadlineEditor }{ed} }},
		{"generic", func(ed *ReadlineEditor) LineEditor { return struct{ LineEditor }{ed} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pilot := &auto.Pilot{Text: []string{
				"40 + 2", keys.Enter,
				".mode ai", keys.Enter,
				keys.Up, keys.Enter, // no AI history yet, must not recall JS
				"exit(7)", keys.Enter,
				keys.Up, keys.Enter,
				keys.CtrlUnderbar, keys.Up, keys.Enter,
			}}
			ed := NewReadlineEditor(ReadlineConfig{Writer: io.Discard, Tty: pilot})
			defer ed.Close()
			ui := New(Config{Editor: tc.wrap(ed), Stdout: io.Discard, Stderr: io.Discard, HasModel: true})
			defer ui.Close()

			if got, _, err := ui.readSubmission(t.Context(), 0); err != nil || got != "40 + 2" {
				t.Fatalf("initial JS = %q, %v", got, err)
			}
			got, err := ui.PromptAskInput(t.Context(), 1, false)
			if err != nil || got != "// exit(7)" {
				t.Fatalf("AI reply = %q, %v", got, err)
			}
			got, cls, err := ui.readSubmission(t.Context(), 0)
			if err != nil || got != "// exit(7)" || cls.CommentText != "exit(7)" {
				t.Fatalf("AI recall = %q, %+v, %v", got, cls, err)
			}
			code, cls, err := ui.readSubmission(t.Context(), 0)
			if err != nil || code != "40 + 2" || cls.Kind != console.InputCode || len(pilot.Text) != 0 {
				t.Fatalf("JS recall = %q, %+v, %v, remaining %q", code, cls, err, pilot.Text)
			}
			if got := ed.History(); !slices.Equal(got, []string{"40 + 2", "40 + 2"}) {
				t.Fatalf("executable history = %q", got)
			}
		})
	}
}

func TestInputModeConfirmationHistory(t *testing.T) {
	pilot := &auto.Pilot{Text: []string{
		"40 + 2", keys.Enter,
		".mode ai", keys.Enter, "question", keys.Enter,
		"y", keys.Enter, keys.Up, keys.Enter,
		".mode js", keys.Enter, keys.Up, keys.Enter,
		".mode ai", keys.Enter, keys.Up, keys.Enter,
	}}
	ed := NewReadlineEditor(ReadlineConfig{Writer: io.Discard, Tty: pilot})
	defer ed.Close()
	ui := New(Config{Editor: ed, Stdout: io.Discard, Stderr: io.Discard, HasModel: true})
	defer ui.Close()

	read := func(want string) {
		t.Helper()
		if got, _, err := ui.readSubmission(t.Context(), 0); err != nil || got != want {
			t.Fatalf("submission = %q, %v, want %q", got, err, want)
		}
	}
	confirm := func(want string) {
		t.Helper()
		if got, err := ui.PromptConfirmation(t.Context(), "Allow run_code?"); err != nil || got != want {
			t.Fatalf("confirmation = %q, %v, want %q", got, err, want)
		}
	}
	read("40 + 2")
	read("// question")
	confirm("y")
	read("// question")
	read("40 + 2")
	confirm(".mode ai") // literal even when typed in JS mode
	read("40 + 2")
	if len(pilot.Text) != 0 || ed.aiHistory.Len() != 2 || !slices.Equal(ed.History(), []string{"40 + 2", "40 + 2", "40 + 2"}) {
		t.Fatalf("remaining %q, AI entries %d, JS history %q", pilot.Text, ed.aiHistory.Len(), ed.History())
	}
}

type cancelEditor struct {
	LineEditor
	cancel context.CancelFunc
}

func (e cancelEditor) ReadLine(context.Context, string) (string, error) {
	e.cancel()
	return ".mode ai", nil
}

func TestCanceledPromptCannotChangeMode(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ed := NewReaderEditor(strings.NewReader(""), io.Discard, false, nil)
	ui := New(Config{Editor: cancelEditor{ed, cancel}, Stdout: io.Discard, Stderr: io.Discard, HasModel: true})
	defer ui.Close()
	if _, _, err := ui.readSubmission(ctx, 1); !errors.Is(err, context.Canceled) || ui.inputMode != jsInput {
		t.Fatal(err, ui.inputMode)
	}
	if aiInput.command("\x1f") != "" {
		t.Fatal("literal character interpreted as a switch")
	}
}

func TestModeCommandsDoNotAffectRawReads(t *testing.T) {
	for _, line := range []string{".mode ai", ".mode js", ".mode toggle", "\x1f"} {
		ed := NewReaderEditor(strings.NewReader(line+"\n"), io.Discard, false, nil)
		got, err := ReadMultiline(t.Context(), ed, "", "")
		ed.Close()
		if err != nil || got != line {
			t.Errorf("stream or confirmation input %q became %q, err=%v", line, got, err)
		}
	}
}

type narrowPilot struct{ *auto.Pilot }

func (n narrowPilot) Size() (int, int, error) { return 16, 24, nil }

func TestNarrowNestedAIReply(t *testing.T) {
	ed := NewReadlineEditor(ReadlineConfig{Writer: io.Discard, Tty: narrowPilot{&auto.Pilot{Text: []string{
		".mode ai", keys.Enter, "  ", keys.Enter, "B", keys.CtrlA, "A", keys.Enter,
	}}}})
	defer ed.Close()
	ui := New(Config{Editor: ed, Stdout: io.Discard, Stderr: io.Discard, HasModel: true})
	defer ui.Close()
	text, err := ui.PromptAskInput(t.Context(), 1, false)
	if err != nil || text != "// AB" || ed.aiHistory.Len() != 1 {
		t.Fatalf("answer %q, %v", text, err)
	}
}

func TestInputModeIsWindowLocalAndIgnoresSecrets(t *testing.T) {
	ed := NewReadlineEditor(ReadlineConfig{
		Writer: io.Discard,
		Tty: &auto.Pilot{Text: []string{
			".mode ai", keys.Enter, "问题", keys.Enter,
			".mode js", keys.Enter, // literal secret, never an editor command
			"exit(9)", keys.Enter,
			"2 + 2", keys.Enter,
		}},
	})
	defer ed.Close()
	cfg := Config{Editor: ed, Stdout: io.Discard, Stderr: io.Discard, HasModel: true}
	first := New(cfg)
	defer first.Close()
	for _, tc := range []struct {
		secret bool
		want   string
	}{
		{false, "// 问题"},
		{true, ".mode js"},
		{false, "// exit(9)"},
	} {
		got, err := first.PromptAskInput(t.Context(), 1, tc.secret)
		if err != nil || got != tc.want {
			t.Fatalf("nested reply = %q, %v, want %q", got, err, tc.want)
		}
	}
	if len(ed.History()) != 0 || ed.aiHistory.Len() != 2 {
		t.Fatal("secret or mode command entered editor history")
	}

	// Even reusing the same line editor must not select AI in a new window.
	second := New(cfg)
	defer second.Close()
	code, cls, err := second.readSubmission(t.Context(), 0)
	if err != nil || code != "2 + 2" || cls.Kind != console.InputCode {
		t.Fatalf("second window: code=%q classification=%+v err=%v", code, cls, err)
	}
}
