package tui

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nyaosorg/go-readline-ny/keys"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/secrets"
)

// TestDecodeStandardKey_StandaloneEscAndSplitSequences verifies finding #5 (1af011cd4e71):
//   - Standalone "\x1b" returns keys.Escape after the bounded timeout without blocking.
//   - Split arrow key ("\x1b" + "[A") and split bracketed paste ("\x1b" + "[200~...")
//     arriving within the bounded window still assemble intact.
func TestDecodeStandardKey_StandaloneEscAndSplitSequences(t *testing.T) {
	t.Run("standalone_esc_returns_promptly", func(t *testing.T) {
		var buf []byte
		calls := 0
		readChunk := func(timeout time.Duration) ([]byte, bool, error) {
			calls++
			if calls == 1 {
				if timeout != 0 {
					t.Fatalf("initial read expected blocking timeout=0, got %v", timeout)
				}
				return []byte{0x1b}, true, nil
			}
			if timeout <= 0 {
				t.Fatalf("escape prefix lookahead expected bounded timeout > 0, got %v", timeout)
			}
			return nil, false, nil
		}
		got, err := decodeStandardKey(&buf, readChunk, nil, true, false, 25*time.Millisecond)
		if err != nil {
			t.Fatalf("decodeStandardKey error: %v", err)
		}
		if got != keys.Escape {
			t.Fatalf("got %q, want %q", got, keys.Escape)
		}
		if calls != 2 {
			t.Fatalf("expected 2 reads (ESC + bounded peek), got %d", calls)
		}
	})

	t.Run("split_arrow_key_preserved", func(t *testing.T) {
		var buf []byte
		chunks := [][]byte{[]byte("\x1b"), []byte("[A")}
		idx := 0
		readChunk := func(timeout time.Duration) ([]byte, bool, error) {
			if idx >= len(chunks) {
				return nil, false, io.EOF
			}
			c := chunks[idx]
			idx++
			return c, true, nil
		}
		got, err := decodeStandardKey(&buf, readChunk, nil, true, false, 25*time.Millisecond)
		if err != nil {
			t.Fatalf("decodeStandardKey error: %v", err)
		}
		if got != "\x1b[A" {
			t.Fatalf("got %q, want %q", got, "\x1b[A")
		}
	})

	t.Run("split_bracketed_paste_preserved", func(t *testing.T) {
		var buf []byte
		chunks := [][]byte{[]byte("\x1b"), []byte("[200~y\x1b[201~")}
		idx := 0
		readChunk := func(timeout time.Duration) ([]byte, bool, error) {
			if idx >= len(chunks) {
				return nil, false, io.EOF
			}
			c := chunks[idx]
			idx++
			return c, true, nil
		}
		got, err := decodeStandardKey(&buf, readChunk, nil, true, false, 25*time.Millisecond)
		if err != nil {
			t.Fatalf("decodeStandardKey error: %v", err)
		}
		if got != "\x1b[200" {
			t.Fatalf("got %q, want %q", got, "\x1b[200")
		}
		if string(buf) != "~y\x1b[201~" {
			t.Fatalf("remaining buf = %q, want %q", string(buf), "~y\x1b[201~")
		}
	})

	t.Run("bounded_initial_timeout_returns_empty_without_eof", func(t *testing.T) {
		var buf []byte
		readChunk := func(timeout time.Duration) ([]byte, bool, error) {
			if timeout <= 0 {
				t.Fatalf("expected bounded initial timeout > 0, got %v", timeout)
			}
			return nil, false, nil
		}
		got, err := decodeStandardKey(&buf, readChunk, nil, true, true, 25*time.Millisecond)
		if err != nil || got != "" {
			t.Fatalf("got (%q, %v), want (\"\", nil)", got, err)
		}
	})
}

// TestNewReadlineEditor_DefaultsToEscAwareStandardTty verifies that NewReadlineEditor
// with nil Tty installs *standardTty rather than blocking *fav.Tty.
func TestNewReadlineEditor_DefaultsToEscAwareStandardTty(t *testing.T) {
	ed := NewReadlineEditor(ReadlineConfig{Writer: &bytes.Buffer{}})
	if _, ok := ed.editor.Tty.(*standardTty); !ok {
		t.Fatalf("default ReadlineEditor.Tty = %T, want *standardTty", ed.editor.Tty)
	}
	if !isStandardTty(ed.editor.Tty) {
		t.Fatalf("isStandardTty(*standardTty) = false, want true")
	}
}

// TestWithTerminalReadLock_SerializesWithReadlineEditor verifies Round-1 #2 (dd0cf7571ae2)
// and Round-2 #6 (fad1caa8557c):
//   - real-TTY secret reads share terminal read ownership with ReadlineEditor.acquireTerminal
//   - waiting for terminal read ownership honors ctx.Done() and returns promptly on timeout.
func TestWithTerminalReadLock_SerializesWithReadlineEditor(t *testing.T) {
	ed := NewReadlineEditor(ReadlineConfig{Writer: &bytes.Buffer{}})
	ui := New(Config{
		Stdin:  strings.NewReader(""),
		Stdout: &bytes.Buffer{},
		Stderr: &bytes.Buffer{},
		Editor: ed,
	})

	entered := make(chan struct{})
	release := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = ui.withTerminalReadLock(context.Background(), func() (string, error) {
			close(entered)
			<-release
			return "ok", nil
		})
	}()

	<-entered
	// While withTerminalReadLock holds terminal ownership, a timed-out acquireTerminal
	// must fail promptly with context.DeadlineExceeded rather than blocking indefinitely.
	shortCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	start := time.Now()
	err := ed.acquireTerminal(shortCtx)
	elapsed := time.Since(start)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		close(release)
		wg.Wait()
		t.Fatalf("acquireTerminal while held = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > 500*time.Millisecond {
		close(release)
		wg.Wait()
		t.Fatalf("acquireTerminal blocked too long (%v)", elapsed)
	}
	close(release)
	wg.Wait()
	if err := ed.acquireTerminal(context.Background()); err != nil {
		t.Fatalf("acquireTerminal after release failed: %v", err)
	}
	ed.releaseTerminal()
}

// TestSupportsProtectedSecretInput_RejectsReaderEditor verifies Round-2 finding #5 (f788e99e5693):
// When ReaderEditor is active (e.g. redirected stdout or PlainMode), SupportsProtectedSecretInput
// returns false and PromptSecret fails closed with ErrSecretInputUnavailable without printing a banner.
func TestSupportsProtectedSecretInput_RejectsReaderEditor(t *testing.T) {
	var out, errBuf bytes.Buffer
	ed := NewReaderEditor(strings.NewReader("secret\n"), &errBuf, false, nil)
	defer ed.Close()
	ui := New(Config{
		Stdin:  strings.NewReader(""),
		Stdout: &out,
		Stderr: &errBuf,
		Editor: ed,
	})
	if ui.SupportsProtectedSecretInput() {
		t.Fatalf("SupportsProtectedSecretInput() = true with ReaderEditor, want false")
	}
	_, err := ui.PromptSecret(context.Background(), "doro", 1, "Enter token")
	if !errors.Is(err, secrets.ErrSecretInputUnavailable) {
		t.Fatalf("PromptSecret err = %v, want ErrSecretInputUnavailable", err)
	}
	if strings.Contains(out.String(), "echo disabled") || strings.Contains(errBuf.String(), "echo disabled") {
		t.Fatalf("PromptSecret printed banner despite failing closed: out=%q err=%q", out.String(), errBuf.String())
	}
}

// TestConfirmationStandaloneEsc_WithFakeStandardChunkTty exercises PromptActionApproval
// end-to-end with a custom chunk-based ttyadapter verifying standalone Esc denies
// immediately and does not hang.
func TestConfirmationStandaloneEsc_WithFakeStandardChunkTty(t *testing.T) {
	var out bytes.Buffer
	tty := &scriptedSlowChunkTty{chunks: [][]byte{[]byte("\x1b")}}
	ed := NewReadlineEditor(ReadlineConfig{Writer: &out, Tty: tty})
	ui := New(Config{
		Stdin:  strings.NewReader(""),
		Stdout: &out,
		Stderr: &out,
		Editor: ed,
	})
	defer ui.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	rep, err := ui.PromptActionApproval(ctx, approval.Action{
		RequestID: "esc_1",
		Kind:      approval.ActionFSWrite,
		Target:    "app.go",
	})
	if err != nil {
		t.Fatalf("PromptActionApproval error: %v", err)
	}
	if rep.Decision != approval.DenyOnce {
		t.Fatalf("Decision = %v, want DenyOnce", rep.Decision)
	}
}

type scriptedSlowChunkTty struct {
	mu     sync.Mutex
	open   bool
	chunks [][]byte
	idx    int
	buf    []byte
}

func (s *scriptedSlowChunkTty) Open(func(int, int)) error {
	s.mu.Lock()
	s.open = true
	s.mu.Unlock()
	return nil
}

func (s *scriptedSlowChunkTty) IsOpen() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.open
}

func (s *scriptedSlowChunkTty) Size() (int, int, error) { return 80, 24, nil }

func (s *scriptedSlowChunkTty) Close() error {
	s.mu.Lock()
	s.open = false
	s.mu.Unlock()
	return nil
}

func (s *scriptedSlowChunkTty) GetKey() (string, error) {
	return decodeStandardKey(&s.buf, func(timeout time.Duration) ([]byte, bool, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.idx >= len(s.chunks) {
			if timeout > 0 {
				return nil, false, nil
			}
			return nil, false, io.EOF
		}
		c := s.chunks[s.idx]
		s.idx++
		return c, true, nil
	}, nil, true, false, 15*time.Millisecond)
}
