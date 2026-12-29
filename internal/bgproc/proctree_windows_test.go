//go:build windows

package bgproc

import (
	"context"
	"errors"
	"os"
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

// Regression for 3486983596e8: Windows Job Object assignment failure must fail
// Manager.Start cleanly and kill the spawned process instead of leaving it unmanaged.
func TestWindowsJobAssignFailureFailsLaunchAndKillsProcess(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	prev := assignProcessToJobHook
	assignProcessToJobHook = func(_, _ windows.Handle) error {
		return errors.New("simulated nested job policy denied")
	}
	t.Cleanup(func() { assignProcessToJobHook = prev })

	mgr := NewManager(1, 4, nil)
	defer mgr.CloseAll(time.Second)

	info, err := mgr.Start(context.Background(), StartSpec{
		Command: exe,
		Args:    []string{"-test.run=^TestHelperBGProcChildExitsEarly$"},
		Env:     append(os.Environ(), "DORO_BGPROC_HELPER_MODE=sleeper"),
	})
	if err == nil {
		t.Fatalf("expected Start to fail when AssignProcessToJobObject fails, got info=%+v", info)
	}
	if info.Status != StateFailed {
		t.Fatalf("status = %s, want %s", info.Status, StateFailed)
	}
	if info.PID > 0 {
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if !bgTestPIDAlive(info.PID) {
				break
			}
			time.Sleep(30 * time.Millisecond)
		}
		if bgTestPIDAlive(info.PID) {
			t.Fatalf("failed-start pid %d remained alive after job assignment failure", info.PID)
		}
	}
}
