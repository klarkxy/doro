//go:build !windows

package bgproc

import (
	"context"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

type processTree struct {
	mu     sync.Mutex
	cmd    *exec.Cmd
	reaped bool
}

// prepareProcessTree places the background process into its own Unix process
// group (pgid == pid) so Stop and CloseAll can signal and reap the entire
// process tree cleanly.
func prepareProcessTree(cmd *exec.Cmd) (*processTree, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return &processTree{cmd: cmd}, nil
}

func (pt *processTree) afterStart() error {
	return nil
}

// killAfterLeaderExit terminates any surviving process-group members immediately
// after the group leader exits (before markReaped closes off future PGID signals),
// preventing orphaned grandchildren whether they inherited stdio or redirected it.
func (pt *processTree) killAfterLeaderExit() {
	_ = pt.killGroup(syscall.SIGKILL)
}

// markReaped records that cmd.Wait has reaped the process group leader, so
// subsequent stopTree/close calls never signal a potentially recycled PGID.
func (pt *processTree) markReaped() {
	if pt == nil {
		return
	}
	pt.mu.Lock()
	pt.reaped = true
	pt.mu.Unlock()
}

func (pt *processTree) killGroup(sig syscall.Signal) error {
	if pt == nil || pt.cmd == nil || pt.cmd.Process == nil {
		return nil
	}
	pt.mu.Lock()
	defer pt.mu.Unlock()
	if pt.reaped {
		return nil
	}
	pid := pt.cmd.Process.Pid
	if pid <= 0 {
		return nil
	}
	err := syscall.Kill(-pid, sig)
	if err == syscall.ESRCH {
		return nil
	}
	return err
}

// stopTree sends SIGTERM to the entire process group (-pgid), waits up to grace
// (or ctx cancellation) for doneCh, and escalates to SIGKILL on -pgid if any
// process remains alive.
func (pt *processTree) stopTree(ctx context.Context, grace time.Duration, doneCh <-chan struct{}) error {
	if pt == nil || pt.cmd == nil || pt.cmd.Process == nil {
		return nil
	}

	if grace > 0 {
		_ = pt.killGroup(syscall.SIGTERM)
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-doneCh:
			// Already reaped when doneCh closes; killGroup is a safe no-op.
			return nil
		case <-timer.C:
		case <-ctx.Done():
		}
	}

	return pt.killGroup(syscall.SIGKILL)
}

// close sends a best-effort SIGKILL to the process group only if the leader has
// not yet been reaped (preventing PID/PGID reuse races after cmd.Wait).
func (pt *processTree) close() {
	_ = pt.killGroup(syscall.SIGKILL)
}
