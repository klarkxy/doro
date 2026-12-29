//go:build windows

package tui

import (
	"bytes"
	"context"
	"errors"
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
)

// TestConPTY_SecretTimeoutNoContentionAndStandaloneEsc verifies on a real Windows ConPTY:
//   - Finding #2 (dd0cf7571ae2): PromptSecret canceled by context timeout exits immediately
//     without leaking a contending reader; the subsequent prompt receives all typed input cleanly.
//   - Finding #5 (1af011cd4e71): Default ReadlineEditor (*standardTty) denies PromptActionApproval
//     immediately on a single standalone Esc press without blocking for a second keystroke,
//     while still ignoring bracketed-pasted "y".
func TestConPTY_SecretTimeoutNoContentionAndStandaloneEsc(t *testing.T) {
	if os.Getenv("DORO_TEST_SURFACES_CONPTY") == "1" {
		runSurfacesConPTYChild(t)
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
		t.Fatalf("UpdateProcThreadAttribute: %v", err)
	}

	var si windows.StartupInfoEx
	si.StartupInfo.Cb = uint32(unsafe.Sizeof(si))
	si.StartupInfo.Flags = windows.STARTF_USESTDHANDLES
	si.ProcThreadAttributeList = attrList.List()

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmdLineStr := syscall.EscapeArg(exe) + " -test.run=^TestConPTY_SecretTimeoutNoContentionAndStandaloneEsc$"
	cmdLine, err := windows.UTF16PtrFromString(cmdLineStr)
	if err != nil {
		t.Fatalf("UTF16PtrFromString: %v", err)
	}
	envBlock, err := buildUTF16EnvBlock(append(os.Environ(), "DORO_TEST_SURFACES_CONPTY=1", "NO_COLOR=1"))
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

	// 1. Secret prompt times out with no input -> child MUST exit PromptSecret promptly
	// without leaking a reader, then collect the next secret cleanly.
	waitForOut("SECRET_TIMEOUT_OK", 10*time.Second)
	waitForOut("Enter retry token", 10*time.Second)
	time.Sleep(50 * time.Millisecond)
	const retrySecret = "after-timeout-secret-4242"
	writeInput(retrySecret + "\r")
	waitForOut("RETRY_SECRET_OK=25", 10*time.Second)

	// 2. Approval prompt on default *standardTty: single standalone Esc MUST deny immediately!
	waitForOut("[confirm action] fs.write -> esc_test.go", 10*time.Second)
	time.Sleep(50 * time.Millisecond)
	writeInput("\x1b")
	waitForOut("STANDALONE_ESC_DENIED", 5*time.Second)

	// 3. Approval prompt: bracketed paste of "y" must be ignored, then explicit 'y' approves!
	waitForOut("[confirm action] fs.write -> paste_test.go", 10*time.Second)
	time.Sleep(50 * time.Millisecond)
	writeInput("\x1b[200~y\x1b[201~\r")
	waitForOut("pasted input ignored", 5*time.Second)
	time.Sleep(50 * time.Millisecond)
	writeInput("y\r")
	waitForOut("PASTE_SAFE_AND_EXPLICIT_ALLOW", 5*time.Second)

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
		t.Fatalf("ConPTY child exitCode=%d\nout=%s", exitCode, rawOut)
	}
	if strings.Contains(rawOut, retrySecret) {
		t.Fatalf("retry secret echoed on ConPTY output!\nraw=%q", rawOut)
	}
}

func runSurfacesConPTYChild(t *testing.T) {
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

	ui := New(Config{
		Stdin:    os.Stdin,
		Stdout:   os.Stdout,
		Stderr:   os.Stderr,
		HasModel: true,
	})
	defer ui.Close()

	// 1. Timed-out PromptSecret must return promptly with DeadlineExceeded.
	tCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	_, err = ui.PromptSecret(tCtx, "doro", 1, "Enter expiring token")
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timed-out PromptSecret err = %v, want context.DeadlineExceeded", err)
	}
	_, _ = io.WriteString(os.Stdout, "SECRET_TIMEOUT_OK\n")

	// 2. Subsequent PromptSecret must read every byte cleanly with no contention.
	sec, err := ui.PromptSecret(context.Background(), "doro", 1, "Enter retry token")
	if err != nil {
		t.Fatalf("retry PromptSecret error: %v", err)
	}
	_, _ = io.WriteString(os.Stdout, fmt.Sprintf("RETRY_SECRET_OK=%d\n", len(sec)))

	// 3. Single standalone Esc must deny PromptActionApproval immediately.
	rep, err := ui.PromptActionApproval(context.Background(), approval.Action{
		RequestID: "conpty_esc_1",
		Kind:      approval.ActionFSWrite,
		Target:    "esc_test.go",
	})
	if err != nil || rep.Decision != approval.DenyOnce || rep.Reason != "denied via Esc" {
		t.Fatalf("standalone Esc approval = (%+v, %v), want (DenyOnce, denied via Esc)", rep, err)
	}
	_, _ = io.WriteString(os.Stdout, "STANDALONE_ESC_DENIED\n")

	// 4. Bracketed paste "y" must be rejected as literal paste, then explicit "y" allowed.
	rep2, err := ui.PromptActionApproval(context.Background(), approval.Action{
		RequestID: "conpty_paste_1",
		Kind:      approval.ActionFSWrite,
		Target:    "paste_test.go",
	})
	if err != nil || rep2.Decision != approval.AllowOnce {
		t.Fatalf("paste-then-allow approval = (%+v, %v), want AllowOnce", rep2, err)
	}
	_, _ = io.WriteString(os.Stdout, "PASTE_SAFE_AND_EXPLICIT_ALLOW\n")
}
