package tui

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nyaosorg/go-readline-ny/keys"
	"github.com/nyaosorg/go-ttyadapter/auto"
)

func TestReadlineEditorWithAutoPilotCJKAndEditing(t *testing.T) {
	var out bytes.Buffer
	ed := NewReadlineEditor(ReadlineConfig{
		Writer: &out,
		Color:  true,
		Tty: &auto.Pilot{
			Text: []string{"const x = \"你好世", "界\"", keys.Left, keys.Left, "!", "\r"},
		},
	})
	defer ed.Close()

	line, err := ed.ReadLine(context.Background(), "user › ")
	if err != nil {
		t.Fatalf("ReadLine failed: %v", err)
	}
	want := `const x = "你好世!界"`
	if line != want {
		t.Fatalf("ReadLine = %q, want %q", line, want)
	}

	ed.AddHistory(line)
	hist := ed.History()
	if len(hist) != 1 || hist[0] != want {
		t.Fatalf("History = %v, want [%q]", hist, want)
	}
}

func TestReadlineEditorCtrlCAndEOF(t *testing.T) {
	// Ctrl+C returns ErrInterrupted.
	ed1 := NewReadlineEditor(ReadlineConfig{
		Writer: io.Discard,
		Tty: &auto.Pilot{
			Text: []string{"partial", keys.CtrlC},
		},
	})
	defer ed1.Close()
	if _, err := ed1.ReadLine(context.Background(), "user › "); !errors.Is(err, ErrInterrupted) {
		t.Fatalf("Ctrl+C err = %v, want ErrInterrupted", err)
	}

	// Ctrl+D on empty line returns io.EOF.
	ed2 := NewReadlineEditor(ReadlineConfig{
		Writer: io.Discard,
		Tty: &auto.Pilot{
			Text: []string{keys.CtrlD},
		},
	})
	defer ed2.Close()
	if _, err := ed2.ReadLine(context.Background(), "user › "); !errors.Is(err, io.EOF) {
		t.Fatalf("Ctrl+D err = %v, want io.EOF", err)
	}
}

func TestReadMultilineContinuationAndComments(t *testing.T) {
	var promptOut bytes.Buffer
	input := strings.Join([]string{
		"const obj = {",
		"  name: '你好',",
		"  value: 1 +",
		"    2",
		"}",
		"// 直接问 doro",
		"1 + \\",
		"2",
		"",
	}, "\n")

	ed := NewReaderEditor(strings.NewReader(input), &promptOut, true, nil)
	defer ed.Close()

	// 1. Multiline object with trailing operator uses `user › ` then `     · `.
	got1, err := ReadMultiline(context.Background(), ed, "user › ", "     · ")
	if err != nil {
		t.Fatalf("ReadMultiline 1 err = %v", err)
	}
	want1 := "const obj = {\n  name: '你好',\n  value: 1 +\n    2\n}"
	if got1 != want1 {
		t.Fatalf("submission 1 = %q, want %q", got1, want1)
	}

	// 2. Comment-only line submits immediately.
	got2, err := ReadMultiline(context.Background(), ed, "user › ", "     · ")
	if err != nil {
		t.Fatalf("ReadMultiline 2 err = %v", err)
	}
	if got2 != "// 直接问 doro" {
		t.Fatalf("submission 2 = %q, want comment", got2)
	}

	// 3. Explicit trailing backslash line continuation.
	got3, err := ReadMultiline(context.Background(), ed, "user › ", "     · ")
	if err != nil {
		t.Fatalf("ReadMultiline 3 err = %v", err)
	}
	if got3 != "1 + \n2" {
		t.Fatalf("submission 3 = %q, want %q", got3, "1 + \n2")
	}

	// 4. EOF after input ends.
	if _, err := ReadMultiline(context.Background(), ed, "user › ", "     · "); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF, got %v", err)
	}

	// Verify continuation prompt appeared for multiline lines.
	prompts := promptOut.String()
	if !strings.Contains(prompts, "user › ") || !strings.Contains(prompts, "     · ") {
		t.Fatalf("missing expected primary/continuation prompts: %q", prompts)
	}
}

func TestReadMultilineCtrlCClearsBuffer(t *testing.T) {
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()

	intCh := make(chan struct{}, 1)
	ed := NewReaderEditor(pr, io.Discard, false, intCh)
	defer ed.Close()

	go func() {
		_, _ = io.WriteString(pw, "function f() {\n")
		time.Sleep(20 * time.Millisecond)
		intCh <- struct{}{}
	}()

	got, err := ReadMultiline(context.Background(), ed, "user › ", "     · ")
	if !errors.Is(err, ErrInterrupted) {
		t.Fatalf("err = %v, want ErrInterrupted", err)
	}
	if got != "" {
		t.Fatalf("expected cleared empty buffer on Ctrl+C, got %q", got)
	}
}

func TestReaderEditorCloseUnblocksReadLine(t *testing.T) {
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()

	ed := NewReaderEditor(pr, io.Discard, false, nil)
	errCh := make(chan error, 1)
	go func() {
		_, err := ed.ReadLine(context.Background(), "")
		errCh <- err
	}()
	time.Sleep(20 * time.Millisecond)
	_ = ed.Close()

	select {
	case err := <-errCh:
		if !errors.Is(err, io.EOF) {
			t.Fatalf("ReadLine after Close err = %v, want io.EOF", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("ReadLine remained blocked after ReaderEditor.Close()")
	}
}

func TestInterruptControllerTwoStageAndGrace(t *testing.T) {
	t.Run("idle_clears_buffer", func(t *testing.T) {
		ic := NewInterruptController(100 * time.Millisecond)
		if act := ic.HandleCtrlC(); act != InterruptClearBuffer {
			t.Fatalf("idle HandleCtrlC = %v, want InterruptClearBuffer", act)
		}
	})

	t.Run("soft_interrupt_preserves_window", func(t *testing.T) {
		ic := NewInterruptController(40 * time.Millisecond)
		intCh := make(chan struct{}, 2)
		var hardCalls atomic.Int32
		started := make(chan struct{})

		go func() {
			<-started
			intCh <- struct{}{}
		}()

		outcome, err := ic.RunWithInterrupt(
			context.Background(),
			intCh,
			func(ctx context.Context) error {
				close(started)
				<-ctx.Done()
				return ctx.Err()
			},
			func() { hardCalls.Add(1) },
		)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if !outcome.SoftInterrupted || outcome.HardDestroyed {
			t.Fatalf("unexpected outcome: %+v", outcome)
		}
		if hardCalls.Load() != 0 {
			t.Fatalf("onHard called %d times on soft interrupt", hardCalls.Load())
		}
		// Wait well past the 40ms grace period to verify finish() stopped the timer.
		time.Sleep(110 * time.Millisecond)
		if hardCalls.Load() != 0 {
			t.Fatalf("onHard fired after turn finished")
		}
	})

	t.Run("root_cancel_graceful_shutdown_no_hard_destroy", func(t *testing.T) {
		ic := NewInterruptController(200 * time.Millisecond)
		rootCtx, cancel := context.WithCancel(context.Background())
		var hardCalls atomic.Int32
		started := make(chan struct{})

		go func() {
			<-started
			cancel()
		}()

		outcome, err := ic.RunWithInterrupt(
			rootCtx,
			nil,
			func(ctx context.Context) error {
				close(started)
				<-ctx.Done()
				return ctx.Err()
			},
			func() { hardCalls.Add(1) },
		)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if outcome.HardDestroyed || hardCalls.Load() != 0 {
			t.Fatalf("graceful root cancel should not trigger hard destroy: outcome=%+v hardCalls=%d", outcome, hardCalls.Load())
		}
	})

	t.Run("second_ctrl_c_triggers_hard_destroy", func(t *testing.T) {
		ic := NewInterruptController(5 * time.Second)
		intCh := make(chan struct{}, 2)
		var hardCalls atomic.Int32
		started := make(chan struct{})
		unblock := make(chan struct{})

		go func() {
			<-started
			intCh <- struct{}{} // 1st: soft
			time.Sleep(20 * time.Millisecond)
			intCh <- struct{}{} // 2nd: hard
		}()

		outcome, _ := ic.RunWithInterrupt(
			context.Background(),
			intCh,
			func(ctx context.Context) error {
				close(started)
				<-unblock // stuck ignoring soft ctx cancel until hard destroy closes it
				return errors.New("hard destroyed")
			},
			func() {
				hardCalls.Add(1)
				close(unblock)
			},
		)
		if !outcome.SoftInterrupted || !outcome.HardDestroyed || outcome.HardReason != "second_ctrl_c" {
			t.Fatalf("unexpected outcome: %+v", outcome)
		}
		if hardCalls.Load() != 1 {
			t.Fatalf("onHard calls = %d, want 1", hardCalls.Load())
		}
	})

	t.Run("grace_expiry_triggers_hard_destroy", func(t *testing.T) {
		ic := NewInterruptController(40 * time.Millisecond)
		intCh := make(chan struct{}, 1)
		var hardCalls atomic.Int32
		started := make(chan struct{})
		unblock := make(chan struct{})

		go func() {
			<-started
			intCh <- struct{}{} // 1st: soft; grace timer expires at 40ms
		}()

		outcome, _ := ic.RunWithInterrupt(
			context.Background(),
			intCh,
			func(ctx context.Context) error {
				close(started)
				<-unblock
				return errors.New("grace expired")
			},
			func() {
				hardCalls.Add(1)
				close(unblock)
			},
		)
		if !outcome.SoftInterrupted || !outcome.HardDestroyed || outcome.HardReason != "grace_timeout" {
			t.Fatalf("unexpected outcome: %+v", outcome)
		}
		if hardCalls.Load() != 1 {
			t.Fatalf("onHard calls = %d, want 1", hardCalls.Load())
		}
	})
}
