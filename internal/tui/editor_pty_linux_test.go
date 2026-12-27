package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nyaosorg/go-readline-ny"
	"github.com/nyaosorg/go-readline-ny/keys"
	"golang.org/x/sys/unix"
)

// Run the default /dev/tty adapter in a private session. Sending input
// from AfterCommand hits the interval between reads without sleep or races.
func TestReadlineKeysDuringPaint(t *testing.T) {
	if os.Getenv("DORO_TEST_EDIT_PTY") == "1" {
		checkKeysDuringPaint(t)
		return
	}

	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("PTY unavailable: %v", err)
	}
	defer master.Close()
	fd := int(master.Fd())
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer slave.Close()
	if err := unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &unix.Winsize{Col: 80, Row: 24}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestReadlineKeysDuringPaint$")
	cmd.Env = append(os.Environ(), "DORO_TEST_EDIT_PTY=1")
	cmd.Stdin, cmd.Stderr = slave, slave
	cmd.ExtraFiles = []*os.File{master}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if out, err := cmd.Output(); err != nil {
		t.Fatalf("PTY editor: %v (%v)\n%s", err, ctx.Err(), out)
	}
}

func checkKeysDuringPaint(t *testing.T) {
	master := os.NewFile(3, "ptmx")
	defer master.Close()
	state := func() unix.Termios {
		s, err := unix.IoctlGetTermios(int(os.Stdin.Fd()), unix.TCGETS)
		if err != nil {
			t.Fatal(err)
		}
		return *s
	}
	before := state()
	var out bytes.Buffer
	ed := NewReadlineEditor(ReadlineConfig{Writer: &out})
	defer ed.Close()
	send := func(s string) {
		if _, err := master.WriteString(s); err != nil {
			t.Fatal(err)
		}
	}
	// The adapter reads 1024 bytes at a time. A three-byte rune spans
	// the first boundary when the terminal delivers a full chunk.
	paste := strings.Repeat("中", 600) + "\t!"
	for _, wrapped := range []bool{false, true} {
		ctx := t.Context()
		if wrapped {
			owner := new(TUI)
			p := &inputPrompt{owner: owner}
			owner.promptGeneration.Store(p)
			ctx = context.WithValue(ctx, lineInputKey{}, &lineInput{prompt: p, mode: jsInput, first: true})
		}
		for _, tc := range []struct {
			first, during, want string
			err                 error
		}{
			{"a", keys.Backspace + "b" + keys.Enter, "b", nil},
			{"a", keys.CtrlC, "", ErrInterrupted},
			{keys.CtrlD, "", "", io.EOF},
			{paste + keys.Enter, "", paste, nil},
		} {
			ed.editor.OnAfterRender = func(*readline.Buffer, int) {
				ed.editor.OnAfterRender = nil
				send(tc.first)
			}
			during := tc.during
			ed.editor.AfterCommand = func(*readline.Buffer) {
				if during == "" {
					return
				}
				if state().Lflag&unix.ICANON != 0 {
					t.Fatal("terminal would consume editing keys during the edit")
				}
				send(during)
				during = ""
			}
			out.Reset()
			got, err := ed.ReadLine(ctx, "first\nsecond\r\np> ")
			prefix := "first\r\nsecond\r\np> \x1b[4G"
			if wrapped {
				prefix = "\x1b[?2004h" + prefix
				if !strings.HasSuffix(out.String(), "\x1b[?2004l") {
					t.Fatal("bracketed paste left active after reading the prompt")
				}
			}
			if !strings.HasPrefix(out.String(), prefix) {
				t.Fatalf("incorrect initial prompt or cursor column: %.80q", out.String())
			}
			if !errors.Is(err, tc.err) || got != tc.want {
				t.Fatalf("input %q: got %q, err=%v", tc.first+tc.during, got, err)
			}
			if state() != before || ed.editor.LineFeedWriter != nil || !bytes.Contains(out.Bytes(), []byte("\r\n")) {
				t.Fatalf("terminal or newline handling changed after %q: %q", tc.first+tc.during, out.Bytes())
			}
		}
	}
}
