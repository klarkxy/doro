package proctree

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestHelperProcTreeParent spawns a sleeping grandchild (inheriting stdout) and
// writes the grandchild PID to DORO_PROCTREE_PID_FILE before sleeping.
func TestHelperProcTreeParent(t *testing.T) {
	role := os.Getenv("DORO_PROCTREE_HELPER_ROLE")
	if role != "parent" && role != "parent_exit_immediately" {
		return
	}
	pidFile := os.Getenv("DORO_PROCTREE_PID_FILE")
	selfExe, err := os.Executable()
	if err != nil {
		os.Exit(2)
	}
	grand := exec.Command(selfExe, "-test.run=^TestHelperProcTreeGrandchild$")
	grand.Env = append(os.Environ(), "DORO_PROCTREE_HELPER_ROLE=grandchild")
	if role == "parent" {
		grand.Stdout = os.Stdout
		grand.Stderr = os.Stderr
	}
	if err := grand.Start(); err != nil {
		os.Exit(3)
	}
	tmp := pidFile + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.Itoa(grand.Process.Pid)), 0o600); err != nil {
		os.Exit(4)
	}
	if err := os.Rename(tmp, pidFile); err != nil {
		os.Exit(5)
	}
	if role == "parent_exit_immediately" {
		os.Exit(0)
	}
	time.Sleep(30 * time.Second)
	os.Exit(0)
}

func TestHelperProcTreeGrandchild(t *testing.T) {
	if os.Getenv("DORO_PROCTREE_HELPER_ROLE") != "grandchild" {
		return
	}
	time.Sleep(30 * time.Second)
	os.Exit(0)
}

func waitForPIDFile(t *testing.T, path string, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path)
		if err == nil {
			s := strings.TrimSpace(string(raw))
			if pid, parseErr := strconv.Atoi(s); parseErr == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for grandchild pid file %q", path)
	return 0
}

func waitForPIDExit(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !testPIDAlive(pid) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("grandchild pid %d still alive after %v", pid, timeout)
}

func TestPrepareWireCancelKillsGrandchildTree(t *testing.T) {
	selfExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cmd := exec.CommandContext(ctx, selfExe, "-test.run=^TestHelperProcTreeParent$")
	cmd.Env = append(os.Environ(),
		"DORO_PROCTREE_HELPER_ROLE=parent",
		"DORO_PROCTREE_PID_FILE="+pidFile,
	)
	cmd.WaitDelay = 2 * time.Second

	tree, err := Prepare(cmd, Options{WireCancel: true})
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

	grandPID := waitForPIDFile(t, pidFile, 5*time.Second)
	if !testPIDAlive(grandPID) {
		t.Fatalf("expected grandchild pid %d to be alive before cancel", grandPID)
	}

	cancelStart := time.Now()
	cancel()
	_ = cmd.Wait()
	tree.Close(false)
	elapsed := time.Since(cancelStart)

	if elapsed >= 2*time.Second {
		t.Errorf("cancel + Wait took %v, expected prompt exit without WaitDelay stall", elapsed)
	}
	waitForPIDExit(t, grandPID, 3*time.Second)

	// Subsequent Close / Kill / Terminate calls after Close must be safe no-ops.
	if err := tree.Terminate(); err != nil {
		t.Errorf("Terminate after Close: %v", err)
	}
	if err := tree.Kill(); err != nil {
		t.Errorf("Kill after Close: %v", err)
	}
	tree.Close(true)
}

func TestStopGracefulToForcedKillsGrandchildTree(t *testing.T) {
	selfExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	pidFile := filepath.Join(t.TempDir(), "grandchild-stop.pid")

	cmd := exec.Command(selfExe, "-test.run=^TestHelperProcTreeParent$")
	cmd.Env = append(os.Environ(),
		"DORO_PROCTREE_HELPER_ROLE=parent",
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

	grandPID := waitForPIDFile(t, pidFile, 5*time.Second)
	if !testPIDAlive(grandPID) {
		t.Fatalf("expected grandchild pid %d to be alive before Stop", grandPID)
	}

	doneCh := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(doneCh)
	}()

	if err := tree.Stop(context.Background(), 200*time.Millisecond, doneCh); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for cmd.Wait after Stop")
	}
	tree.Close(false)
	waitForPIDExit(t, grandPID, 3*time.Second)
}

func TestMarkReapedGuardsSubsequentSignals(t *testing.T) {
	selfExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	// Run a quick no-op test invocation that exits immediately.
	cmd := exec.Command(selfExe, "-test.run=^TestHelperProcTreeGrandchild$")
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
	if err := cmd.Wait(); err != nil {
		tree.Close(false)
		t.Fatalf("cmd.Wait: %v", err)
	}
	tree.MarkReaped()
	tree.Close(false)

	if err := tree.Terminate(); err != nil {
		t.Errorf("Terminate after MarkReaped: %v", err)
	}
	if err := tree.Kill(); err != nil {
		t.Errorf("Kill after MarkReaped: %v", err)
	}
	if runtime.GOOS != "windows" {
		stopStart := time.Now()
		if err := tree.Stop(context.Background(), 2*time.Second, nil); err != nil {
			t.Errorf("Stop after MarkReaped: %v", err)
		}
		if elapsed := time.Since(stopStart); elapsed >= 500*time.Millisecond {
			t.Errorf("Stop after MarkReaped with nil doneCh took %v, expected immediate return", elapsed)
		}
	}
}

func TestCloseAfterWait(t *testing.T) {
	selfExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	for _, killTree := range []bool{false, true} {
		cmd := exec.Command(selfExe, "-test.run=^TestHelperProcTreeGrandchild$")
		tree, err := Prepare(cmd, Options{})
		if err != nil {
			t.Fatalf("Prepare(killTree=%v): %v", killTree, err)
		}
		if err := cmd.Start(); err != nil {
			tree.Close(false)
			t.Fatalf("cmd.Start(killTree=%v): %v", killTree, err)
		}
		if err := tree.AfterStart(); err != nil {
			tree.Close(true)
			_ = cmd.Wait()
			t.Fatalf("AfterStart(killTree=%v): %v", killTree, err)
		}
		if err := cmd.Wait(); err != nil {
			tree.CloseAfterWait(false)
			t.Fatalf("cmd.Wait(killTree=%v): %v", killTree, err)
		}
		tree.CloseAfterWait(killTree)
		if err := tree.Kill(); err != nil {
			t.Errorf("Kill after CloseAfterWait(%v): %v", killTree, err)
		}
	}
}
