//go:build !windows

package proctree

import (
	"context"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// Handle manages process-group isolation and termination for one started exec.Cmd
// on Unix systems.
type Handle struct {
	mu     sync.Mutex
	cmd    *exec.Cmd
	reaped bool
}

// Prepare configures cmd to start in its own Unix process group (pgid == pid).
// When opts.WireCancel is true, cmd.Cancel is wired to SIGKILL the entire
// process group (-pgid) so child and grandchild processes do not survive
// cancellation or timeout.
func Prepare(cmd *exec.Cmd, opts Options) (*Handle, error) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	h := &Handle{cmd: cmd}
	if opts.WireCancel {
		cmd.Cancel = func() error {
			return h.Kill()
		}
	}
	return h, nil
}

// AfterStart is a no-op on Unix because Setpgid takes effect atomically in the
// child before exec.
func (h *Handle) AfterStart() error {
	return nil
}

// KillAfterLeaderExit terminates any surviving process-group members immediately
// after the group leader exits (before MarkReaped closes off future PGID signals).
func (h *Handle) KillAfterLeaderExit() {
	_ = h.Kill()
}

// MarkReaped records that cmd.Wait has reaped the process group leader, ensuring
// subsequent Terminate, Kill, Stop, or Close calls never signal a potentially
// recycled PGID.
func (h *Handle) MarkReaped() {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.reaped = true
	h.mu.Unlock()
}

// Terminate sends SIGTERM to the entire process group (-pgid).
func (h *Handle) Terminate() error {
	return h.signalGroup(syscall.SIGTERM)
}

// Kill sends SIGKILL to the entire process group (-pgid).
func (h *Handle) Kill() error {
	return h.signalGroup(syscall.SIGKILL)
}

func (h *Handle) signalGroup(sig syscall.Signal) error {
	if h == nil || h.cmd == nil || h.cmd.Process == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.reaped {
		return nil
	}
	pid := h.cmd.Process.Pid
	if pid <= 0 {
		return nil
	}
	err := syscall.Kill(-pid, sig)
	if err == syscall.ESRCH {
		return nil
	}
	return err
}

func (h *Handle) isReaped() bool {
	h.mu.Lock()
	reaped := h.reaped
	h.mu.Unlock()
	return reaped
}

// Stop sends SIGTERM to the entire process group (-pgid), waits up to grace (or
// ctx cancellation) for doneCh to close, and escalates to SIGKILL on -pgid if
// the process has not exited.
func (h *Handle) Stop(ctx context.Context, grace time.Duration, doneCh <-chan struct{}) error {
	if h == nil || h.cmd == nil || h.cmd.Process == nil {
		return nil
	}
	if h.isReaped() {
		return nil
	}
	if grace > 0 {
		_ = h.Terminate()
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-doneCh:
			return nil
		case <-timer.C:
		case <-ctx.Done():
		}
	}
	return h.Kill()
}

// Close releases process-tree state. When killTree is true, it sends a final
// SIGKILL to any lingering process-group members before marking the leader
// reaped so no orphan grandchildren remain and no future calls can signal a
// recycled PGID. Callers must pass killTree=false (or use CloseAfterWait) after
// cmd.Wait has returned so signals are never sent to a potentially recycled PGID.
func (h *Handle) Close(killTree bool) {
	if h == nil {
		return
	}
	if killTree {
		_ = h.Kill()
	}
	h.MarkReaped()
}

// CloseAfterWait releases process-tree state after cmd.Wait has already
// returned and reaped the process group leader. On Unix it marks the handle
// reaped without signaling -pid (even when killTree is true) so a recycled
// PGID is never signaled.
func (h *Handle) CloseAfterWait(_ bool) {
	h.MarkReaped()
}
