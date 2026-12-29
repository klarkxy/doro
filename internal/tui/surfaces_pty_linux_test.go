//go:build linux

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

	"golang.org/x/sys/unix"

	"github.com/klarkxy/doro/internal/approval"
)

// TestPTY_SecretSignalTimeoutNoLeakAndStandaloneEsc verifies on a real Linux PTY:
//   - Finding #1 (21c47aafec39): SIGINT during PromptSecret exits the read loop before
//     restoring terminal echo (so no partial secret is ever echoed) and restores termios.
//   - Finding #2 (dd0cf7571ae2): Context timeout exits PromptSecret cleanly without
//     leaking a contending reader; the next prompt reads all typed input cleanly.
//   - Finding #5 (1af011cd4e71): Default ReadlineEditor (*standardTty) denies
//     PromptActionApproval immediately on a single standalone Esc.
func TestPTY_SecretSignalTimeoutNoLeakAndStandaloneEsc(t *testing.T) {
	if os.Getenv("DORO_TEST_SURFACES_PTY") == "1" {
		runSurfacesLinuxPTYChild(t)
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
	if err := unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &unix.Winsize{Col: 90, Row: 24}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPTY_SecretSignalTimeoutNoLeakAndStandaloneEsc$")
	cmd.Env = append(os.Environ(), "DORO_TEST_SURFACES_PTY=1", "NO_COLOR=1")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start PTY child: %v", err)
	}
	_ = slave.Close()

	var ptyOut bytes.Buffer
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		buf := make([]byte, 4096)
		for {
			rn, rerr := master.Read(buf)
			if rn > 0 {
				ptyOut.Write(buf[:rn])
			}
			if rerr != nil {
				return
			}
		}
	}()

	const partialSecret = "never-echo-sigint-part"
	const retrySecret = "after-timeout-linux-9988"

	// 1. Type partial secret during PromptSecret #1, then send external SIGINT.
	time.Sleep(150 * time.Millisecond)
	_, _ = master.WriteString(partialSecret)
	time.Sleep(80 * time.Millisecond)
	_ = cmd.Process.Signal(syscall.SIGINT)

	// 2. PromptSecret #2 times out automatically; then PromptSecret #3 reads retrySecret.
	time.Sleep(450 * time.Millisecond)
	_, _ = master.WriteString(retrySecret + "\r")

	// 3. Approval prompt receives standalone Esc -> must deny immediately.
	time.Sleep(150 * time.Millisecond)
	_, _ = master.WriteString("\x1b")

	waitErr := cmd.Wait()
	_ = master.Close()
	<-readDone

	outStr := ptyOut.String()
	if waitErr != nil {
		t.Fatalf("PTY child failed: %v\noutput:\n%s", waitErr, outStr)
	}
	if strings.Contains(outStr, partialSecret) {
		t.Fatalf("partial secret echoed on SIGINT!\noutput:%q", outStr)
	}
	if strings.Contains(outStr, retrySecret) {
		t.Fatalf("retry secret echoed!\noutput:%q", outStr)
	}
	for _, want := range []string{
		"SECRET_SIGINT_OK",
		"SECRET_TIMEOUT_OK",
		"RETRY_SECRET_OK=24",
		"STANDALONE_ESC_DENIED",
	} {
		if !strings.Contains(outStr, want) {
			t.Fatalf("missing %q in PTY output:\n%s", want, outStr)
		}
	}
}

func runSurfacesLinuxPTYChild(t *testing.T) {
	ui := New(Config{
		Stdin:    os.Stdin,
		Stdout:   os.Stdout,
		Stderr:   os.Stderr,
		HasModel: true,
	})
	defer ui.Close()

	before, err := unix.IoctlGetTermios(int(os.Stdin.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatalf("TCGETS before: %v", err)
	}

	// 1. External SIGINT interrupts PromptSecret cleanly and restores termios.
	_, err = ui.PromptSecret(context.Background(), "doro", 1, "Enter SIGINT token")
	if !errors.Is(err, ErrInterrupted) {
		t.Fatalf("SIGINT PromptSecret err = %v, want ErrInterrupted", err)
	}
	afterSig, err := unix.IoctlGetTermios(int(os.Stdin.Fd()), unix.TCGETS)
	if err != nil || *afterSig != *before {
		t.Fatalf("termios not restored after SIGINT: got=%+v want=%+v err=%v", afterSig, before, err)
	}
	_, _ = io.WriteString(os.Stdout, "SECRET_SIGINT_OK\n")

	// 2. Context timeout exits PromptSecret cleanly without leaking a reader.
	tCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	_, err = ui.PromptSecret(tCtx, "doro", 1, "Enter expiring token")
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout PromptSecret err = %v, want DeadlineExceeded", err)
	}
	_, _ = io.WriteString(os.Stdout, "SECRET_TIMEOUT_OK\n")

	// 3. Subsequent PromptSecret receives full input with zero contention.
	sec, err := ui.PromptSecret(context.Background(), "doro", 1, "Enter retry token")
	if err != nil {
		t.Fatalf("retry PromptSecret err: %v", err)
	}
	_, _ = io.WriteString(os.Stdout, fmt.Sprintf("RETRY_SECRET_OK=%d\n", len(sec)))

	// 4. Standalone Esc immediately denies PromptActionApproval on default *standardTty.
	rep, err := ui.PromptActionApproval(context.Background(), approval.Action{
		RequestID: "linux_esc_1",
		Kind:      approval.ActionFSWrite,
		Target:    "esc.go",
	})
	if err != nil || rep.Decision != approval.DenyOnce || rep.Reason != "denied via Esc" {
		t.Fatalf("standalone Esc approval = (%+v, %v), want (DenyOnce, denied via Esc)", rep, err)
	}
	_, _ = io.WriteString(os.Stdout, "STANDALONE_ESC_DENIED\n")
}
