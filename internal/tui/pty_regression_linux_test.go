//go:build linux

package tui

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/receipts"
)

var reSGRColor = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// TestPTY_SecretNoEchoApprovalAndNoColor exercises real TTY password reading
// (term.ReadPassword), IME-safe approval rejection, draft preservation, and
// NO_COLOR zero-SGR rendering inside a real Linux PTY.
func TestPTY_SecretNoEchoApprovalAndNoColor(t *testing.T) {
	if os.Getenv("DORO_TEST_W3_PTY") == "1" {
		runLinuxPTYChild(t)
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
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPTY_SecretNoEchoApprovalAndNoColor$")
	cmd.Env = append(os.Environ(), "DORO_TEST_W3_PTY=1", "NO_COLOR=1")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}

	if err := cmd.Start(); err != nil {
		t.Fatalf("start PTY child: %v", err)
	}
	_ = slave.Close()

	const secretVal = "pty-secret-value-556677"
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

	// Wait briefly for secret prompt, type secret (must NOT echo!), then send
	// bare Enter + IME text + explicit 'n' for approval.
	time.Sleep(150 * time.Millisecond)
	_, _ = master.WriteString(secretVal + "\r")
	time.Sleep(150 * time.Millisecond)
	_, _ = master.WriteString("\r")
	time.Sleep(80 * time.Millisecond)
	_, _ = master.WriteString("是\r")
	time.Sleep(80 * time.Millisecond)
	_, _ = master.WriteString("n\r")

	waitErr := cmd.Wait()
	_ = master.Close()
	<-readDone

	outStr := ptyOut.String()
	if waitErr != nil {
		t.Fatalf("PTY child failed: %v\noutput:\n%s", waitErr, outStr)
	}
	if strings.Contains(outStr, secretVal) {
		t.Fatalf("secret echoed on PTY stream!\noutput:\n%q", outStr)
	}
	if reSGRColor.MatchString(outStr) {
		t.Fatalf("NO_COLOR=1 PTY output contained ANSI SGR color escape:\n%q", outStr)
	}
	for _, want := range []string{
		"Enter PTY token (secret input — echo disabled)",
		"SECRET_OK=23",
		"[confirm action] fs.write -> app.go",
		"explicit confirmation required",
		"APPROVAL_DENIED_DRAFT_INTACT",
		"receipts: 1 edit · 0 denied",
	} {
		if !strings.Contains(outStr, want) {
			t.Errorf("PTY output missing %q:\n%s", want, outStr)
		}
	}
}

func runLinuxPTYChild(t *testing.T) {
	if !IsTTYFile(os.Stdin) || !IsTTYFile(os.Stdout) {
		t.Fatalf("expected real TTY stdin/stdout inside PTY")
	}
	ui := New(Config{
		Stdin:    os.Stdin,
		Stdout:   os.Stdout,
		Stderr:   os.Stderr,
		HasModel: true,
	})
	defer ui.Close()

	if ui.ColorEnabled() {
		t.Fatalf("expected ColorEnabled()==false under NO_COLOR=1")
	}
	sec, err := ui.PromptSecret(context.Background(), "doro", 1, "Enter PTY token")
	if err != nil {
		t.Fatalf("PromptSecret error: %v", err)
	}
	fmt.Printf("SECRET_OK=%d\n", len(sec))

	ui.SetQueuedDraft("const keepDraft = 1")
	rep, err := ui.PromptActionApproval(context.Background(), approval.Action{
		RequestID: "pty_act_1",
		Kind:      approval.ActionFSWrite,
		Target:    "app.go",
		Detail:    "bytes=12",
	})
	if err != nil || rep.Decision != approval.DenyOnce {
		t.Fatalf("PromptActionApproval = (%+v, %v), want DenyOnce", rep, err)
	}
	if ui.QueuedDraft() != "const keepDraft = 1" {
		t.Fatalf("queued draft lost: %q", ui.QueuedDraft())
	}
	fmt.Println("APPROVAL_DENIED_DRAFT_INTACT")

	_ = ui.consumer.Consume(console.WindowEvent{
		Type: console.EventToolCallResult,
		Receipts: &receipts.TurnSummary{
			Total:     1,
			Completed: 1,
			Items:     []receipts.Receipt{{Kind: receipts.KindFSEdit, Status: receipts.StatusCompleted, Target: "app.go"}},
		},
		FileDiffs: []filediff.FileDiff{{Path: "app.go", ChangeType: "modified", Additions: 2, Deletions: 1}},
	})
}
