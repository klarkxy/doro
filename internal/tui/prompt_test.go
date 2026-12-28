package tui

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nyaosorg/go-readline-ny"
	"github.com/nyaosorg/go-readline-ny/keys"
	"github.com/nyaosorg/go-ttyadapter/auto"

	"github.com/klarkxy/doro/internal/console"
)

type promptEditor struct {
	read    func(context.Context, string) (string, error)
	history []string
}

func (e *promptEditor) ReadLine(ctx context.Context, prompt string) (string, error) {
	return e.read(ctx, prompt)
}

func (e *promptEditor) AddHistory(entry string) { e.history = append(e.history, entry) }
func (*promptEditor) Close() error              { return nil }

func TestPromptLateBorrowDuringMainRead(t *testing.T) {
	for _, canceled := range []bool{true, false} {
		name := "superseded main prompt retries"
		if canceled {
			name = "already canceled borrow leaves main input intact"
		}
		t.Run(name, func(t *testing.T) {
			ed := &promptEditor{}
			var submitted []string
			ui := New(Config{
				Editor: ed, Stdout: io.Discard, Stderr: io.Discard,
				Backend: console.WindowBackendFunc{SubmitFunc: func(_ context.Context, req console.SubmitRequest, _ func(console.WindowEvent) error) (console.SubmitOutcome, error) {
					submitted = append(submitted, req.Code)
					return console.SubmitOutcome{Exit: true}, nil
				}},
			})
			defer ui.Close()
			borrow, cancel := context.WithCancel(t.Context())
			defer cancel()
			if canceled {
				cancel()
			}
			reads := 0
			ed.read = func(context.Context, string) (string, error) {
				reads++
				switch reads {
				case 1:
					// A detached callback reaches the TUI after the main read started.
					_, err := ui.PromptAskInput(borrow, 1, false)
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("borrow: %v", err)
					}
					return "41", nil
				case 2:
					cancel()
					return ".mode ai", nil
				case 3:
					return "42", nil
				}
				return "", io.EOF
			}
			if err := ui.Run(t.Context()); err != nil {
				t.Fatal(err)
			}
			want := []string{"42"}
			if canceled {
				want = []string{"41"}
			}
			if !slices.Equal(submitted, want) || !slices.Equal(ed.history, want) {
				t.Fatalf("submitted %q, history %q, want %q", submitted, ed.history, want)
			}
		})
	}
}

func TestPromptInterruptAfterToolTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pilot := &auto.Pilot{Text: []string{"draft", keys.CtrlC}}
		ed := NewReadlineEditor(ReadlineConfig{Writer: io.Discard, Tty: pilot})
		defer ed.Close()
		ui := New(Config{Editor: ed, Stdout: io.Discard, Stderr: io.Discard})
		defer ui.Close()
		turn, finish := ui.InterruptController().BeginExecution(t.Context(), nil)
		defer finish()
		tool, cancel := context.WithTimeout(turn, time.Second)
		defer cancel()
		pilot.OnGetKey = func(p *auto.Pilot) error {
			if p.Text[0] == keys.CtrlC {
				<-tool.Done()
				if !errors.Is(tool.Err(), context.DeadlineExceeded) || turn.Err() != nil {
					t.Fatal("expected only the tool deadline to expire")
				}
			}
			return nil
		}
		_, _, err := ui.PromptAnswer(tool, "doro", 2, "continue?", false)
		if !errors.Is(err, ErrInterrupted) || !errors.Is(turn.Err(), context.Canceled) {
			t.Fatalf("nested Ctrl+C = %v, turn = %v", err, turn.Err())
		}
		time.Sleep(time.Second)
		if out := finish(); !out.SoftInterrupted || out.HardDestroyed || len(ed.History()) != 0 {
			t.Fatalf("interrupt = %+v, history = %q", out, ed.History())
		}
	})
}

// Hold the first physical key read across a tool deadline. The second
// user.ask has already announced its question but cannot lock readline yet.
func TestPromptRetryAfterToolTimeout(t *testing.T) {
	for _, tc := range []struct {
		name        string
		draft, keys []string
		newTurn     bool
	}{
		{"interrupt", []string{"old draft"}, []string{keys.CtrlC}, false},
		{"toggle", nil, []string{keys.CtrlUnderbar, "exit(7)", keys.Enter}, false},
		{"toggle after continuation", []string{"1 +", keys.Enter, "2"}, []string{keys.CtrlUnderbar, "exit(7)", keys.Enter}, false},
		{"command", []string{"old draft"}, []string{".", "m", "o", "d", "e", " ", "a", "i", keys.Enter, "exit(7)", keys.Enter}, false},
		{"stale interrupt", nil, []string{keys.CtrlC, "42", keys.Enter}, true},
		{"stale toggle", nil, []string{keys.CtrlUnderbar, "42", keys.Enter}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				waiting, retry := make(chan struct{}), make(chan struct{})
				pilot := &auto.Pilot{Text: slices.Concat(tc.draft, tc.keys)}
				pilot.OnGetKey = func(p *auto.Pilot) error {
					if len(p.Text) == len(tc.keys) {
						close(waiting)
						<-retry
					}
					return nil
				}
				ed := NewReadlineEditor(ReadlineConfig{Writer: io.Discard, Tty: pilot})
				defer ed.Close()
				resume := sync.OnceFunc(func() { close(retry) })
				// Signal at the LineEditor boundary, before taking the editor lock.
				wrapped := &promptEditor{read: func(ctx context.Context, prompt string) (string, error) {
					select {
					case <-waiting:
						resume()
					default:
					}
					return ed.ReadLine(ctx, prompt)
				}}
				ui := New(Config{Editor: wrapped, HasModel: true, Stdout: io.Discard, Stderr: io.Discard})
				defer ui.Close()
				turn, finish := ui.InterruptController().BeginExecution(t.Context(), nil)
				defer finish()
				tool, cancel := context.WithTimeout(turn, time.Second)
				defer cancel()
				done := make(chan error, 1)
				go func() {
					_, _, err := ui.PromptAnswer(tool, "doro", 2, "first?", false)
					done <- err
				}()
				<-waiting
				<-tool.Done()
				if tc.newTurn {
					finish()
					turn, finish = ui.InterruptController().BeginExecution(t.Context(), nil)
					defer finish()
				}
				raw, cls, err := ui.PromptAnswer(turn, "doro", 2, "again?", false)
				if old := <-done; !errors.Is(old, context.Canceled) {
					t.Fatalf("expired prompt returned %v", old)
				}
				if tc.newTurn {
					if err != nil || turn.Err() != nil || raw != "42" || cls.Kind != console.InputCode || !slices.Equal(wrapped.history, []string{"42"}) {
						t.Fatalf("new turn = %q, %+v, %v, turn = %v, history = %q", raw, cls, err, turn.Err(), wrapped.history)
					}
					return
				}
				if len(wrapped.history) != 0 || len(ed.History()) != 0 || len(pilot.Text) != 0 {
					t.Fatalf("JS history %q / %q, keys left %q", wrapped.history, ed.History(), pilot.Text)
				}
				if tc.keys[0] == keys.CtrlC {
					if !errors.Is(err, ErrInterrupted) || !errors.Is(turn.Err(), context.Canceled) || ed.aiHistory.Len() != 0 {
						t.Fatalf("retry interrupt = %v, turn = %v, AI entries = %d", err, turn.Err(), ed.aiHistory.Len())
					}
					time.Sleep(time.Second)
					if out := finish(); !out.SoftInterrupted || out.HardDestroyed {
						t.Fatalf("interrupt = %+v", out)
					}
					return
				}
				if err != nil || raw != "// exit(7)" || cls.CommentText != "exit(7)" || ui.inputMode != aiInput ||
					ed.aiHistory.Len() != 1 || ed.aiHistory.At(0) != "exit(7)" || turn.Err() != nil {
					t.Fatalf("retry = %q, %+v, %v, mode = %v, AI entries = %d, turn = %v", raw, cls, err, ui.inputMode, ed.aiHistory.Len(), turn.Err())
				}
			})
		})
	}
}

func TestPromptStaleInterruptCannotCancelAnotherReadOrTurn(t *testing.T) {
	for _, newTurn := range []bool{false, true} {
		name := "new prompt"
		if newTurn {
			name = "new turn"
		}
		t.Run(name, func(t *testing.T) {
			ed := &promptEditor{}
			ui := New(Config{Editor: ed, Stdout: io.Discard, Stderr: io.Discard})
			defer ui.Close()
			ic := ui.InterruptController()
			turn, finish := ic.BeginExecution(t.Context(), nil)
			defer func() { finish() }()
			ed.read = func(context.Context, string) (string, error) {
				if newTurn {
					finish()
					turn, finish = ic.BeginExecution(t.Context(), nil)
				} else {
					ed.read = func(context.Context, string) (string, error) { return "42", nil }
					if got, err := ui.PromptAskInput(turn, 2, false); err != nil || got != "42" {
						t.Fatalf("new prompt: %q, %v", got, err)
					}
				}
				return "", ErrInterrupted
			}
			_, err := ui.PromptAskInput(turn, 1, false)
			if !errors.Is(err, context.Canceled) || errors.Is(err, ErrInterrupted) || turn.Err() != nil {
				t.Fatalf("stale interrupt = %v, active turn = %v", err, turn.Err())
			}
			if outcome := finish(); outcome.SoftInterrupted || outcome.HardDestroyed {
				t.Fatalf("active turn was interrupted: %+v", outcome)
			}
		})
	}
}

func TestExpiredAnswerCannotReachAnotherPrompt(t *testing.T) {
	for _, tc := range []struct {
		name    string
		keys    []string
		want    string
		confirm bool
	}{
		{"interrupt confirmation", []string{keys.CtrlC, "42", keys.Enter}, "42", true},
		{"interrupt while discarding", []string{"y", "es", keys.CtrlC, "42", keys.Enter}, "42", true},
		{"approval after paste", []string{"\x1b[200", "~", "old", keys.Enter, "yes", keys.Enter, "\x1b[201", "~", keys.Enter, "n", keys.Enter}, "n", true},
		{"top-level after paste", []string{"old", "\x1b[200~", keys.Enter, "exit(7)", keys.Enter, "\x1b[201~", keys.Enter, "42", keys.Enter}, "42", false},
		{"approval", []string{"y", keys.Enter, "n", keys.Enter}, "n", true},
		{"approval with draft", []string{"y", "es", keys.CtrlJ, "continued", keys.Enter, "n", keys.Enter}, "n", true},
		{"top-level", []string{"/", "/ old answer", keys.Enter, "42", keys.Enter}, "42", false},
		{"top-level pasted", []string{"old", " draft", keys.Enter, "42", keys.Enter}, "42", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				waiting, resume := make(chan struct{}), make(chan struct{})
				pilot := &auto.Pilot{Text: slices.Clone(tc.keys)}
				pilot.OnGetKey = func(p *auto.Pilot) error {
					if len(p.Text) == len(tc.keys) {
						close(waiting)
						<-resume
					}
					return nil
				}
				ed := NewReadlineEditor(ReadlineConfig{Writer: io.Discard, Tty: pilot})
				defer ed.Close()
				release := sync.OnceFunc(func() { close(resume) })
				editor := &promptEditor{read: func(ctx context.Context, prompt string) (string, error) {
					select {
					case <-waiting:
						release()
					default:
					}
					return ed.ReadLine(ctx, prompt)
				}}
				ui := New(Config{Editor: editor, HasModel: true, Stdout: io.Discard, Stderr: io.Discard})
				defer ui.Close()
				turn, finish := ui.InterruptController().BeginExecution(t.Context(), nil)
				tool, cancel := context.WithTimeout(turn, time.Second)
				defer cancel()
				done := make(chan error, 1)
				go func() {
					_, _, err := ui.PromptAnswer(tool, "doro", 2, "first?", false)
					done <- err
				}()
				<-waiting
				interrupt := slices.Contains(tc.keys, keys.CtrlC)
				if interrupt {
					<-tool.Done()
				} else {
					cancel()
				}
				var got string
				var err error
				var wantHistory []string
				if tc.confirm {
					got, err = ui.PromptConfirmation(turn, "Allow the next call?")
					if interrupt {
						if got != "" || !errors.Is(err, ErrInterrupted) || !errors.Is(turn.Err(), context.Canceled) {
							t.Fatalf("confirmation = %q, %v, turn = %v", got, err, turn.Err())
						}
						time.Sleep(time.Second)
						if out := finish(); !out.SoftInterrupted || out.HardDestroyed || len(editor.history) != 0 {
							t.Fatalf("interrupt = %+v, history = %q", out, editor.history)
						}
					}
				}
				finish()
				// An interrupted confirmation must leave the next command intact.
				if !tc.confirm || interrupt {
					got, _, err = ui.readSubmission(t.Context(), 0)
					wantHistory = []string{tc.want}
				}
				if old := <-done; !errors.Is(old, context.Canceled) {
					t.Fatalf("expired read: %v", old)
				}
				if err != nil || got != tc.want || !slices.Equal(editor.history, wantHistory) || len(pilot.Text) != 0 {
					t.Fatalf("got %q err=%v; history=%q, remaining=%q", got, err, editor.history, pilot.Text)
				}
			})
		})
	}
}

func TestPromptSupersededDraftCannotLeakSuffix(t *testing.T) {
	for _, tc := range []struct {
		name             string
		suffix           []string
		between, confirm bool
	}{
		{"between keys to approval", []string{"yes"}, true, true},
		{"between keys to JS", []string{"exit(7)"}, true, false},
		{"delete in draft", []string{keys.CtrlD, "yes"}, false, true},
		{"toggle in draft", []string{keys.CtrlUnderbar, "yes"}, false, true},
		{"delete during discard", []string{"x", keys.CtrlD, "exit(7)"}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			waiting, resume := make(chan struct{}), make(chan struct{})
			pause := sync.OnceFunc(func() { close(waiting); <-resume })
			want := "42"
			if tc.confirm {
				want = "n"
			}
			pilot := &auto.Pilot{Text: slices.Concat([]string{"draft"}, tc.suffix, []string{keys.Enter, want, keys.Enter})}
			ed := NewReadlineEditor(ReadlineConfig{Writer: io.Discard, Tty: pilot})
			defer ed.Close()
			if tc.between {
				ed.editor.AfterCommand = func(*readline.Buffer) { pause() }
			} else {
				pilot.OnGetKey = func(p *auto.Pilot) error {
					if p.Text[0] != "draft" {
						pause()
					}
					return nil
				}
			}
			editor := &promptEditor{read: func(ctx context.Context, prompt string) (string, error) {
				select {
				case <-waiting:
					close(resume)
				default:
				}
				return ed.ReadLine(ctx, prompt)
			}}
			ui := New(Config{Editor: editor, Stdout: io.Discard, Stderr: io.Discard, HasModel: true})
			defer ui.Close()
			turn, finish := ui.interrupts.BeginExecution(t.Context(), nil)
			defer finish()
			tool, cancel := context.WithCancel(turn)
			defer cancel()
			done := make(chan error, 1)
			go func() { _, err := ui.PromptAsk(tool, 2, "first?", false); done <- err }()
			<-waiting
			cancel()
			var got string
			var err error
			var history []string
			if tc.confirm {
				got, err = ui.PromptConfirmation(turn, "Allow?")
			} else {
				finish()
				got, _, err = ui.readSubmission(t.Context(), 0)
				history = []string{want}
			}
			if old := <-done; !errors.Is(old, context.Canceled) {
				t.Fatalf("expired read: %v", old)
			}
			if err != nil || got != want || len(pilot.Text) != 0 || !slices.Equal(editor.history, history) || ui.inputMode != jsInput {
				t.Fatalf("got=%q, err=%v, remaining=%q, history=%q, mode=%s", got, err, pilot.Text, editor.history, ui.inputMode)
			}
		})
	}
}
