//go:build windows

package tui

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/receipts"
)

// TestConPTY_SecretNoEchoApprovalAndNoColor runs a real Windows ConPTY child
// test verifying real TTY term.ReadPassword no-echo secret input, IME/bare-Enter
// safe dispatch-time confirmation with queued draft preservation, and NO_COLOR
// compliance on Windows.
func TestConPTY_SecretNoEchoApprovalAndNoColor(t *testing.T) {
	if os.Getenv("DORO_TEST_W3_CONPTY") == "1" {
		runWindowsConPTYChild(t)
		return
	}

	var inRead, inWrite windows.Handle
	if err := windows.CreatePipe(&inRead, &inWrite, nil, 0); err != nil {
		t.Fatalf("CreatePipe(in): %v", err)
	}
	defer windows.CloseHandle(inWrite)

	var outRead, outWrite windows.Handle
	if err := windows.CreatePipe(&outRead, &outWrite, nil, 0); err != nil {
		windows.CloseHandle(inRead)
		t.Fatalf("CreatePipe(out): %v", err)
	}
	defer windows.CloseHandle(outRead)

	var hpc windows.Handle
	if err := windows.CreatePseudoConsole(windows.Coord{X: 100, Y: 30}, inRead, outWrite, 0, &hpc); err != nil {
		windows.CloseHandle(inRead)
		windows.CloseHandle(outWrite)
		t.Skipf("CreatePseudoConsole unavailable: %v", err)
	}
	// Pseudo-console duplicated these ends; close our copies so EOF propagates when hpc closes.
	_ = windows.CloseHandle(inRead)
	_ = windows.CloseHandle(outWrite)
	hpcClosed := false
	closeHPC := func() {
		if !hpcClosed {
			hpcClosed = true
			windows.ClosePseudoConsole(hpc)
		}
	}
	defer closeHPC()

	attrList, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		t.Fatalf("NewProcThreadAttributeList: %v", err)
	}
	defer attrList.Delete()
	if err := updateConPTYAttribute(attrList.List(), hpc); err != nil {
		t.Fatalf("UpdateProcThreadAttribute(PSEUDOCONSOLE): %v", err)
	}

	var si windows.StartupInfoEx
	si.StartupInfo.Cb = uint32(unsafe.Sizeof(si))
	si.StartupInfo.Flags = windows.STARTF_USESTDHANDLES
	si.ProcThreadAttributeList = attrList.List()

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmdLineStr := syscall.EscapeArg(exe) + " -test.run=^TestConPTY_SecretNoEchoApprovalAndNoColor$"
	cmdLine, err := windows.UTF16PtrFromString(cmdLineStr)
	if err != nil {
		t.Fatalf("UTF16PtrFromString(cmdLine): %v", err)
	}
	envBlock, err := buildUTF16EnvBlock(append(os.Environ(), "DORO_TEST_W3_CONPTY=1", "NO_COLOR=1"))
	if err != nil {
		t.Fatalf("buildUTF16EnvBlock: %v", err)
	}

	var pi windows.ProcessInformation
	flags := uint32(windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_UNICODE_ENVIRONMENT)
	if err := windows.CreateProcess(nil, cmdLine, nil, nil, false, flags, &envBlock[0], nil, &si.StartupInfo, &pi); err != nil {
		t.Fatalf("CreateProcess under ConPTY: %v", err)
	}
	defer func() {
		_ = windows.CloseHandle(pi.Thread)
		_ = windows.CloseHandle(pi.Process)
	}()

	// Drain ConPTY output concurrently.
	var (
		outMu  sync.Mutex
		outBuf bytes.Buffer
	)
	readFile := os.NewFile(uintptr(outRead), "conpty-out")
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		tmp := make([]byte, 4096)
		for {
			n, rerr := readFile.Read(tmp)
			if n > 0 {
				outMu.Lock()
				outBuf.Write(tmp[:n])
				outMu.Unlock()
			}
			if rerr != nil {
				return
			}
		}
	}()

	snapshotOut := func() string {
		outMu.Lock()
		defer outMu.Unlock()
		return outBuf.String()
	}
	waitForOut := func(substr string, timeout time.Duration) {
		t.Helper()
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			if strings.Contains(console.StripANSI(snapshotOut()), substr) {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %q on ConPTY;\nraw=%q", substr, snapshotOut())
	}
	writeInput := func(s string) {
		t.Helper()
		var written uint32
		raw := []byte(s)
		if err := windows.WriteFile(inWrite, raw, &written, nil); err != nil {
			t.Fatalf("WriteFile(%q): %v", s, err)
		}
	}

	const secretVal = "conpty-secret-value-887766"

	// 1. Wait for secret prompt and send secret — MUST NOT echo on ConPTY output!
	waitForOut("Enter ConPTY token (secret input", 10*time.Second)
	time.Sleep(50 * time.Millisecond)
	writeInput(secretVal + "\r")
	waitForOut("SECRET_OK=26", 10*time.Second)

	// 2. Wait for dispatch-time confirmation prompt; send bare Enter, stray key, then explicit 'n'.
	waitForOut("[confirm action] fs.write -> app.go", 10*time.Second)
	time.Sleep(50 * time.Millisecond)
	writeInput("\r")
	waitForOut("explicit confirmation required", 10*time.Second)
	writeInput("k\r")
	time.Sleep(80 * time.Millisecond)
	writeInput("n\r")
	waitForOut("APPROVAL_DENIED_DRAFT_INTACT", 10*time.Second)
	waitForOut("CONPTY_ALL_OK", 10*time.Second)

	// Wait for child exit, then close pseudo-console so reader sees EOF.
	waitRes, err := windows.WaitForSingleObject(pi.Process, 10_000)
	if err != nil || waitRes != windows.WAIT_OBJECT_0 {
		_ = windows.TerminateProcess(pi.Process, 1)
		t.Fatalf("child did not exit cleanly: res=%v err=%v\nout=%q", waitRes, err, snapshotOut())
	}
	var exitCode uint32
	if err := windows.GetExitCodeProcess(pi.Process, &exitCode); err != nil {
		t.Fatalf("GetExitCodeProcess: %v", err)
	}

	closeHPC()
	<-readDone

	rawOut := snapshotOut()
	if exitCode != 0 {
		t.Fatalf("ConPTY child exitCode = %d\nout=%s", exitCode, rawOut)
	}
	if strings.Contains(rawOut, secretVal) {
		t.Fatalf("secret echoed on ConPTY output stream!\nraw=%q", rawOut)
	}
}

func runWindowsConPTYChild(t *testing.T) {
	conIn, err := os.OpenFile("CONIN$", os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open CONIN$: %v", err)
	}
	defer conIn.Close()
	conOut, err := os.OpenFile("CONOUT$", os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open CONOUT$: %v", err)
	}
	defer conOut.Close()
	os.Stdin = conIn
	os.Stdout = conOut
	os.Stderr = conOut

	if !IsTTYFile(os.Stdin) || !IsTTYFile(os.Stdout) {
		t.Fatalf("expected real TTY stdin/stdout inside ConPTY")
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

	// Verify NO_COLOR renders zero ANSI across new TUI formatters.
	noColorTheme := ui.Renderer().Theme()
	for name, s := range map[string]string{
		"badge": FormatReceiptBadge(&receipts.TurnSummary{
			Total:     2,
			Completed: 2,
			Items: []receipts.Receipt{
				{Kind: receipts.KindFSEdit, Status: receipts.StatusCompleted, Target: "app.go"},
				{Kind: receipts.KindExecRun, Status: receipts.StatusCompleted, Target: "go"},
			},
		}, 0, noColorTheme),
		"diff": FormatFileDiffStats([]filediff.FileDiff{{Path: "app.go", ChangeType: "modified", Additions: 2, Deletions: 1}}, 0, noColorTheme, true),
		"approval": FormatActionApprovalRequest(approval.Action{
			Kind:           approval.ActionExecRun,
			Target:         "go",
			SecretEnvNames: []string{"TOKEN"},
			BoundaryNote:   "no OS sandbox",
		}, 0, noColorTheme),
		"failures": FormatCommandFailures(&CommandFailureSummary{
			ExitCode: 1,
			Lines:    []FailureLine{{Stream: "stdout", LineNo: 10, Text: "--- FAIL: TestX"}},
		}, 0, noColorTheme),
	} {
		if strings.ContainsRune(s, '\x1b') {
			t.Fatalf("NO_COLOR formatter %s emitted ANSI: %q", name, s)
		}
	}

	// 1. Real term.ReadPassword over ConPTY TTY.
	sec, err := ui.PromptSecret(context.Background(), "doro", 1, "Enter ConPTY token")
	if err != nil {
		t.Fatalf("PromptSecret error: %v", err)
	}
	_, _ = io.WriteString(os.Stdout, fmt.Sprintf("SECRET_OK=%d\n", len(sec)))

	// 2. Real IME/bare-Enter-safe dispatch-time approval with queued draft preserved.
	ui.SetQueuedDraft("const keepDraft = 1")
	rep, err := ui.PromptActionApproval(context.Background(), approval.Action{
		RequestID: "conpty_act_1",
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
	_, _ = io.WriteString(os.Stdout, "APPROVAL_DENIED_DRAFT_INTACT\n")

	_ = ui.consumer.Consume(console.WindowEvent{
		Type: console.EventToolCallResult,
		Receipts: &receipts.TurnSummary{
			Total:     1,
			Completed: 1,
			Items:     []receipts.Receipt{{Kind: receipts.KindFSEdit, Status: receipts.StatusCompleted, Target: "app.go"}},
		},
		FileDiffs: []filediff.FileDiff{{Path: "app.go", ChangeType: "modified", Additions: 2, Deletions: 1}},
	})
	_, _ = io.WriteString(os.Stdout, "CONPTY_ALL_OK\n")
}

func updateConPTYAttribute(list *windows.ProcThreadAttributeList, hpc windows.Handle) error {
	proc := windows.NewLazySystemDLL("kernel32.dll").NewProc("UpdateProcThreadAttribute")
	r1, _, err := proc.Call(
		uintptr(unsafe.Pointer(list)),
		0,
		windows.PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE,
		uintptr(hpc),
		unsafe.Sizeof(hpc),
		0,
		0,
	)
	if r1 == 0 {
		return err
	}
	return nil
}

func buildUTF16EnvBlock(env []string) ([]uint16, error) {
	var block []uint16
	for _, entry := range env {
		if strings.ContainsRune(entry, '\x00') {
			continue
		}
		u16, err := windows.UTF16FromString(entry)
		if err != nil {
			return nil, err
		}
		block = append(block, u16...)
	}
	block = append(block, 0)
	return block, nil
}
