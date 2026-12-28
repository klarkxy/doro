package tui

import (
	"context"
	"errors"
	"io"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nyaosorg/go-readline-ny/keys"
	"github.com/nyaosorg/go-ttyadapter/auto"

	"github.com/klarkxy/doro/internal/console"
)

// Return from Consume only after the pending key has reached the old
// readline. The retry question is visible but its prompt is not reading yet.
type retryAnnouncement struct {
	EventConsumer
	visible func()
}

func (c retryAnnouncement) Consume(ev console.WindowEvent) error {
	err := c.EventConsumer.Consume(ev)
	if ev.AskPrompt != nil && ev.AskPrompt.Question == "retry?" {
		c.visible()
	}
	return err
}

func TestPromptKeyDuringRetryAnnouncement(t *testing.T) {
	for _, tc := range []struct {
		name string
		keys []string
	}{
		{"interrupt", []string{keys.CtrlC}},
		{"toggle", []string{keys.CtrlUnderbar, "exit(7)", keys.Enter}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				waiting, release := make(chan struct{}), make(chan struct{})
				pilot := &auto.Pilot{Text: slices.Clone(tc.keys)}
				pilot.OnGetKey = func(p *auto.Pilot) error {
					p.OnGetKey = nil
					close(waiting)
					<-release
					return nil
				}
				ed := NewReadlineEditor(ReadlineConfig{Writer: io.Discard, Tty: pilot})
				defer ed.Close()
				ui := New(Config{Editor: ed, HasModel: true, Stdout: io.Discard, Stderr: io.Discard})
				defer ui.Close()
				turn, finish := ui.interrupts.BeginExecution(t.Context(), nil)
				defer finish()
				tool, cancel := context.WithTimeout(turn, time.Second)
				defer cancel()
				expired := make(chan error, 1)
				ui.consumer = retryAnnouncement{ui.consumer, func() {
					close(release)
					if err := <-expired; !errors.Is(err, context.Canceled) {
						t.Fatalf("old prompt = %v", err)
					}
				}}
				go func() {
					_, err := ui.PromptAsk(tool, 2, "first?", false)
					expired <- err
				}()
				<-waiting
				<-tool.Done()
				got, err := ui.PromptAsk(turn, 2, "retry?", false)
				if tc.keys[0] == keys.CtrlC {
					if !errors.Is(err, ErrInterrupted) || turn.Err() == nil || !finish().SoftInterrupted {
						t.Fatalf("interrupt = %v, turn = %v", err, turn.Err())
					}
				} else if err != nil || got != "// exit(7)" || ui.inputMode != aiInput || turn.Err() != nil {
					t.Fatalf("got %q, err = %v, mode = %q, turn = %v", got, err, ui.inputMode, turn.Err())
				}
				if len(pilot.Text) != 0 || len(ed.History()) != 0 {
					t.Fatalf("keys = %q, JS history = %q", pilot.Text, ed.History())
				}
			})
		})
	}
}

func TestPromptAfterBothToolsExpire(t *testing.T) {
	for _, tc := range []struct {
		name        string
		keys        []string
		expireFirst bool
	}{
		{"interrupt", []string{keys.CtrlC, "42", keys.Enter}, true},
		{"interrupt after text", []string{"x", keys.CtrlC, "42", keys.Enter}, true},
		{"stale before handoff", []string{"x", "yes", keys.Enter, "n", keys.Enter}, true},
		{"stale after handoff", []string{"x", "yes", keys.Enter, "n", keys.Enter}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				waiting, release := make(chan struct{}), make(chan struct{})
				pilot := &auto.Pilot{Text: slices.Clone(tc.keys)}
				pilot.OnGetKey = func(p *auto.Pilot) error {
					p.OnGetKey = nil
					close(waiting)
					<-release
					return nil
				}
				ed := NewReadlineEditor(ReadlineConfig{Writer: io.Discard, Tty: pilot})
				defer ed.Close()
				done := make(chan error, 1)
				var old error
				editor := &promptEditor{read: func(ctx context.Context, prompt string) (string, error) {
					select {
					case <-waiting:
						if old != nil {
							return ed.ReadLine(ctx, prompt)
						}
						// Expire the recipient on either side of key delivery.
						if tc.expireFirst {
							<-ctx.Done()
						}
						close(release)
						old = <-done
						<-ctx.Done()
					default:
					}
					return ed.ReadLine(ctx, prompt)
				}}
				ui := New(Config{Editor: editor, Stdout: io.Discard, Stderr: io.Discard})
				defer ui.Close()
				turn, finish := ui.interrupts.BeginExecution(t.Context(), nil)
				defer finish()
				first, cancel := context.WithTimeout(turn, time.Second)
				defer cancel()
				go func() {
					_, err := ui.PromptAsk(first, 2, "first?", false)
					done <- err
				}()
				<-waiting
				<-first.Done()
				retry, cancelRetry := context.WithTimeout(turn, time.Second)
				defer cancelRetry()
				if got, err := ui.PromptAsk(retry, 2, "retry?", false); err == nil || got != "" || !errors.Is(retry.Err(), context.DeadlineExceeded) {
					t.Fatalf("expired retry = %q, %v, context = %v", got, err, retry.Err())
				}
				if !errors.Is(old, context.Canceled) {
					t.Fatalf("old prompt = %v", old)
				}
				if !slices.Contains(tc.keys, keys.CtrlC) {
					got, err := ui.PromptConfirmation(turn, "Allow?")
					if got != "n" || err != nil || turn.Err() != nil || len(pilot.Text) != 0 {
						t.Fatalf("approval %q, err=%v, turn=%v, remaining=%q", got, err, turn.Err(), pilot.Text)
					}
					return
				}
				if turn.Err() == nil {
					t.Fatal("turn was not canceled")
				}
				time.Sleep(time.Second)
				if out := finish(); !out.SoftInterrupted || out.HardDestroyed || !slices.Equal(pilot.Text, []string{"42", keys.Enter}) {
					t.Fatalf("outcome = %+v, remaining = %q", out, pilot.Text)
				}
			})
		})
	}
}

func TestPromptInterruptDuringExpiredDraft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pilot := &auto.Pilot{Text: []string{"y", keys.CtrlC, "42", keys.Enter}}
		ed := NewReadlineEditor(ReadlineConfig{Writer: io.Discard, Tty: pilot})
		defer ed.Close()
		ui := New(Config{Editor: ed, Stdout: io.Discard, Stderr: io.Discard})
		defer ui.Close()
		turn, finish := ui.interrupts.BeginExecution(t.Context(), nil)
		defer finish()
		tool, cancel := context.WithTimeout(turn, time.Second)
		defer cancel()
		pilot.OnGetKey = func(*auto.Pilot) error { <-tool.Done(); return nil }
		got, err := ui.PromptAsk(tool, 2, "first?", false)
		if got != "" || err == nil || turn.Err() == nil || len(ed.History()) != 0 || !slices.Equal(pilot.Text, []string{"42", keys.Enter}) {
			t.Fatalf("draft = %q, err=%v, turn=%v, history=%q, keys=%q", got, err, turn.Err(), ed.History(), pilot.Text)
		}
		if out := finish(); !out.SoftInterrupted || out.HardDestroyed {
			t.Fatalf("outcome = %+v", out)
		}
	})
}
