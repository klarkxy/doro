//go:build windows

package proctree

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestWindowsFailClosedJobAssignAndResumeFailures(t *testing.T) {
	markerPath := filepath.Join(t.TempDir(), "must-not-run.txt")
	var assignedPID atomic.Uint32

	prevAssign := assignProcessToJobHook
	assignProcessToJobHook = func(_, proc windows.Handle) error {
		if pid, err := windows.GetProcessId(proc); err == nil {
			assignedPID.Store(pid)
		}
		return errors.New("simulated nested job policy denied")
	}
	t.Cleanup(func() { assignProcessToJobHook = prevAssign })

	cmd := exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"), "/d", "/c", "echo ran > "+markerPath)
	tree, err := Prepare(cmd, Options{FailClosed: true})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if err := cmd.Start(); err != nil {
		tree.Close(false)
		t.Fatalf("cmd.Start: %v", err)
	}
	if err := tree.AfterStart(); err == nil {
		tree.Close(true)
		_ = cmd.Wait()
		t.Fatalf("expected AfterStart error on simulated AssignProcessToJobObject failure")
	}
	_ = cmd.Wait()
	tree.Close(false)

	pid := int(assignedPID.Load())
	if pid <= 0 {
		t.Fatalf("assignProcessToJobHook did not receive a valid process handle")
	}
	waitForPIDExit(t, pid, 3*time.Second)
	if _, statErr := os.Stat(markerPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("child executed instructions before job assignment (marker %q stat err=%v)", markerPath, statErr)
	}

	assignProcessToJobHook = nil
	prevResume := resumeProcessThreadsHook
	var resumedPID atomic.Uint32
	resumeProcessThreadsHook = func(p uint32) error {
		resumedPID.Store(p)
		return errors.New("simulated resume failure")
	}
	t.Cleanup(func() { resumeProcessThreadsHook = prevResume })

	markerPath2 := filepath.Join(t.TempDir(), "must-not-run-resume.txt")
	cmd2 := exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"), "/d", "/c", "echo ran > "+markerPath2)
	tree2, err := Prepare(cmd2, Options{FailClosed: true})
	if err != nil {
		t.Fatalf("Prepare(2): %v", err)
	}
	if err := cmd2.Start(); err != nil {
		tree2.Close(false)
		t.Fatalf("cmd2.Start: %v", err)
	}
	if err := tree2.AfterStart(); err == nil {
		tree2.Close(true)
		_ = cmd2.Wait()
		t.Fatalf("expected AfterStart error on simulated resume failure")
	}
	_ = cmd2.Wait()
	tree2.Close(false)

	rpid := int(resumedPID.Load())
	if rpid <= 0 {
		t.Fatalf("resumeProcessThreadsHook did not receive started pid")
	}
	waitForPIDExit(t, rpid, 3*time.Second)
	if _, statErr := os.Stat(markerPath2); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("child executed despite resume failure (marker %q stat err=%v)", markerPath2, statErr)
	}
}

func TestWindowsConcurrentKillAndClose(t *testing.T) {
	selfExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(selfExe, "-test.run=^TestHelperProcTreeGrandchild$")
	cmd.Env = append(os.Environ(), "DORO_PROCTREE_HELPER_ROLE=grandchild")

	tree, err := Prepare(cmd, Options{})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if err := cmd.Start(); err != nil {
		tree.Close(false)
		t.Fatalf("cmd.Start: %v", err)
	}
	if err := tree.AfterStart(); err != nil {
		tree.Close(true)
		_ = cmd.Wait()
		t.Fatalf("AfterStart: %v", err)
	}

	var wg sync.WaitGroup
	startCh := make(chan struct{})
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startCh
			_ = tree.Kill()
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-startCh
		tree.Close(true)
	}()
	close(startCh)
	wg.Wait()

	_ = cmd.Wait()
	tree.Close(false)
}

func TestWindowsCloseAfterWaitTerminatesSurvivingDescendant(t *testing.T) {
	selfExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	pidFile := filepath.Join(t.TempDir(), "surviving-grandchild.pid")
	cmd := exec.Command(selfExe, "-test.run=^TestHelperProcTreeParent$")
	cmd.Env = append(os.Environ(),
		"DORO_PROCTREE_HELPER_ROLE=parent_exit_immediately",
		"DORO_PROCTREE_PID_FILE="+pidFile,
	)

	tree, err := Prepare(cmd, Options{})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if err := cmd.Start(); err != nil {
		tree.Close(false)
		t.Fatalf("cmd.Start: %v", err)
	}
	if err := tree.AfterStart(); err != nil {
		tree.Close(true)
		_ = cmd.Wait()
		t.Fatalf("AfterStart: %v", err)
	}

	// Wait for the parent to spawn the grandchild and exit normally while the
	// grandchild remains alive inside the Windows Job Object.
	if err := cmd.Wait(); err != nil {
		tree.CloseAfterWait(true)
		t.Fatalf("cmd.Wait: %v", err)
	}
	grandPID := waitForPIDFile(t, pidFile, 5*time.Second)
	if !testPIDAlive(grandPID) {
		tree.CloseAfterWait(true)
		t.Fatalf("expected grandchild pid %d to still be alive after parent exit", grandPID)
	}

	// CloseAfterWait(true) must terminate the Job Object instead of clearing
	// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE.
	tree.CloseAfterWait(true)
	waitForPIDExit(t, grandPID, 3*time.Second)
}
