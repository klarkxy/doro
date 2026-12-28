package tui

import (
	"errors"
	"io"
	"slices"
	"testing"

	"github.com/nyaosorg/go-readline-ny/keys"
	"github.com/nyaosorg/go-ttyadapter/auto"

	"github.com/klarkxy/doro/internal/console"
)

func TestInputModeBracketedPaste(t *testing.T) {
	for _, tc := range []struct {
		name string
		keys []string
		want string
	}{
		// The default tty10pe adapter stops assembling a key before '~'.
		{"terminal", []string{"\x1b[200", "~", "  问", keys.Enter, ".mode js", keys.Enter, "exit(7)", keys.Enter, "\x1b[201", "~"}, "  问\r.mode js\rexit(7)\r"},
		{"byte by byte", []string{"\x1b", "[", "2", "0", "0", "~", ".mode js", keys.Enter, "exit(7)", "\x1b", "[", "2", "0", "1", "~"}, ".mode js\rexit(7)"},
		{"arrow suffix", []string{"\x1b[200~[D\x1b[201~"}, "[D"},
		{"whole markers", []string{"\x1b[200~", ".mode toggle", "\r\n", "exit(8)", "\x1b[201~"}, ".mode toggle\r\nexit(8)"},
		{"command alone", []string{"\x1b[200~", ".mode js", "\x1b[201~"}, ".mode js"},
		{"control key alone", []string{"\x1b[200~", keys.CtrlUnderbar, "\x1b[201~"}, keys.CtrlUnderbar},
		{"inside draft", []string{"ac", keys.Left, "\x1b[200~", keys.CtrlC, keys.Enter, "b", "\x1b[201~"}, "a\x03\rbc"},
		{"single event", []string{"\x1b[200~.mode js\rexit(9)\x1b[201~"}, ".mode js\rexit(9)"},
		{"already grouped", []string{"x\r.mode js\rexit(10)"}, "x\r.mode js\rexit(10)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := []string{".mode js", keys.Enter, "42", keys.Enter}
			pilot := &auto.Pilot{Text: slices.Concat([]string{keys.CtrlUnderbar}, tc.keys, []string{keys.Enter}, next)}
			ed := NewReadlineEditor(ReadlineConfig{Writer: io.Discard, Tty: pilot})
			defer ed.Close()
			ui := New(Config{Editor: ed, HasModel: true, Stdout: io.Discard, Stderr: io.Discard})
			defer ui.Close()
			code, cls, err := ui.readSubmission(t.Context(), 0)
			if err != nil || ui.inputMode != aiInput || cls.CommentText != tc.want ||
				console.ClassifyInput(code).Kind != console.InputCommentOnly || !slices.Equal(pilot.Text, next) {
				t.Fatalf("mode %q, code %q, question %q, err %v, remaining %q", ui.inputMode, code, cls.CommentText, err, pilot.Text)
			}
			if ed.aiHistory.Len() != 1 || ed.aiHistory.At(0) != tc.want || len(ed.History()) != 0 {
				t.Fatalf("AI history %d, JS history %q", ed.aiHistory.Len(), ed.History())
			}
			code, cls, err = ui.readSubmission(t.Context(), 0)
			if err != nil || code != "42" || cls.Kind != console.InputCode || ui.inputMode != jsInput || len(pilot.Text) != 0 {
				t.Fatalf("ordinary mode command: %q, %+v, %v, remaining %q", code, cls, err, pilot.Text)
			}
		})
	}
}

func TestInputModePastedCommandRecallAndClear(t *testing.T) {
	pilot := &auto.Pilot{Text: []string{
		"\x1b[200~.mode js\x1b[201~", keys.Enter, keys.Up, keys.Enter,
		"\x1b[200~draft\x1b[201~", keys.CtrlU, ".mode js", keys.Enter,
		"\x1b[200~draft\x1b[201~", keys.CtrlU, keys.CtrlUnderbar,
	}}
	ed := NewReadlineEditor(ReadlineConfig{Writer: io.Discard, Tty: pilot})
	defer ed.Close()
	for _, want := range []inputMode{"", "", jsInput, jsInput} {
		text, next, err := aiInput.readInput(t.Context(), ed, "", "")
		if err != nil || next != want || (want == "" && text != ".mode js") {
			t.Fatalf("text %q, switch %q, want %q, err %v", text, next, want, err)
		}
	}
}

func TestInputModePasteNeedsExplicitSubmit(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  []string
		err  error
	}{
		{"cancel", []string{"\x1b[201~", keys.CtrlC}, ErrInterrupted},
		{"no enter", []string{"\x1b[201~"}, io.EOF},
		{"truncated", nil, io.EOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pilot := &auto.Pilot{Text: append([]string{"\x1b[200~", "exit(7)", keys.Enter}, tc.end...)}
			ed := NewReadlineEditor(ReadlineConfig{Writer: io.Discard, Tty: pilot})
			defer ed.Close()
			text, next, err := jsInput.readInput(t.Context(), ed, "", "")
			if !errors.Is(err, tc.err) || text != "" || next != "" || len(ed.History()) != 0 {
				t.Fatalf("paste submitted: %q, %q, %v, history %q", text, next, err, ed.History())
			}
		})
	}
}
