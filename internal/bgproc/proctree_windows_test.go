//go:build windows

package bgproc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func bgTestPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return err == windows.ERROR_ACCESS_DENIED
	}
	defer windows.CloseHandle(h)
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	const winStillActive = 259
	return code == winStillActive
}

// Regression for 3486983596e8: Windows Job Object assignment must occur while
// the child is CREATE_SUSPENDED so ZERO user instructions run (and ZERO
// descendants can spawn) if assignment fails, and both assign and resume
// failures must cleanly kill the process.
func TestWindowsJobAssignFailureFailsLaunchAndKillsProcess(t *testing.T) {
	markerPath := filepath.Join(t.TempDir(), "must-not-run.txt")
	var assignedPID atomic.Uint32

	prev := assignProcessToJobHook
	assignProcessToJobHook = func(_, proc windows.Handle) error {
		pid, err := windows.GetProcessId(proc)
		if err == nil {
			assignedPID.Store(pid)
		}
		return errors.New("simulated nested job policy denied")
	}
	t.Cleanup(func() { assignProcessToJobHook = prev })

	mgr := NewManager(1, 4, nil)
	defer mgr.CloseAll(time.Second)

	info, err := mgr.Start(context.Background(), StartSpec{
		Command: filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"),
		Args:    []string{"/d", "/c", "echo ran > " + markerPath},
	})
	if err == nil {
		t.Fatalf("expected Start to fail when AssignProcessToJobObject fails, got info=%+v", info)
	}
	if info.Status != StateFailed {
		t.Fatalf("status = %s, want %s", info.Status, StateFailed)
	}
	pid := int(assignedPID.Load())
	if pid <= 0 {
		t.Fatalf("assignProcessToJobHook did not receive a valid started process handle")
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !bgTestPIDAlive(pid) {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if bgTestPIDAlive(pid) {
		t.Fatalf("failed-start pid %d remained alive after job assignment failure", pid)
	}
	if _, statErr := os.Stat(markerPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("child executed instructions before job assignment (marker %q stat err=%v)", markerPath, statErr)
	}

	// Resume failure must also terminate the suspended process cleanly and run 0 instructions.
	assignProcessToJobHook = nil
	prevResume := resumeProcessThreadsHook
	var resumedPID atomic.Uint32
	resumeProcessThreadsHook = func(p uint32) error {
		resumedPID.Store(p)
		return errors.New("simulated resume failure")
	}
	t.Cleanup(func() { resumeProcessThreadsHook = prevResume })

	markerPath2 := filepath.Join(t.TempDir(), "must-not-run-resume.txt")
	info2, err2 := mgr.Start(context.Background(), StartSpec{
		Command: filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"),
		Args:    []string{"/d", "/c", "echo ran > " + markerPath2},
	})
	if err2 == nil || info2.Status != StateFailed {
		t.Fatalf("resume failure Start = (%+v, %v), want StateFailed + error", info2, err2)
	}
	rpid := int(resumedPID.Load())
	if rpid <= 0 {
		t.Fatalf("resumeProcessThreadsHook did not receive started pid")
	}
	deadline2 := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline2) {
		if !bgTestPIDAlive(rpid) {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if bgTestPIDAlive(rpid) {
		t.Fatalf("suspended pid %d remained alive after resume failure", rpid)
	}
	if _, statErr := os.Stat(markerPath2); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("child executed despite resume failure (marker %q stat err=%v)", markerPath2, statErr)
	}
}
