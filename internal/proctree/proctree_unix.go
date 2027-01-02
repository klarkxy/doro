//go:build !windows

package proctree

import (
	"context"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// Handle manages a child process and its descendants via a Unix process group.
type Handle struct {
	mu     sync.Mutex
	cmd    *exec.Cmd
	reaped bool
}

// Prepare configures cmd to start in its own Unix process group (pgid == pid).
// When opts.WireCancel is true, cmd.Cancel is set to SIGKILL the entire process group.
func Prepare(cmd *exec.Cmd, opts Options) (*Handle, error) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	h := &Handle{cmd: cmd}
	if opts.WireCancel {
		cmd.Cancel = func() error {
			return h.Terminate()
		}
	}
	return h, nil
}

// AfterStart is a no-op on Unix because Setpgid takes effect at fork/exec time.
func (h *Handle) AfterStart() error {
	return nil
}

// KillAfterLeaderExit terminates any surviving process-group members immediately
// after the group leader exits (before MarkReaped closes off future PGID signals).
func (h *Handle) KillAfterLeaderExit() {
	_ = h.killGroup(syscall.SIGKILL)
}

// MarkReaped records that cmd.Wait has reaped the process group leader, so
// subsequent Stop/Close calls never signal a potentially recycled PGID.
func (h *Handle) MarkReaped() {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.reaped = true
	h.mu.Unlock()
}

func (h *Handle) killGroup(sig syscall.Signal) error {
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

// Terminate sends SIGKILL to the managed process group.
func (h *Handle) Terminate() error {
	return h.killGroup(syscall.SIGKILL)
}

// Stop sends SIGTERM to the entire process group (-pgid), waits up to grace
// (or ctx cancellation) for doneCh, and escalates to SIGKILL on -pgid if any
// process remains alive.
func (h *Handle) Stop(ctx context.Context, grace time.Duration, doneCh <-chan struct{}) error {
	if h == nil || h.cmd == nil || h.cmd.Process == nil {
		return nil
	}

	if grace > 0 {
		_ = h.killGroup(syscall.SIGTERM)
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

	return h.killGroup(syscall.SIGKILL)
}

// Close sends a best-effort SIGKILL to the process group when killTree is true
// and the leader has not yet been reaped.
func (h *Handle) Close(killTree bool) {
	if killTree {
		_ = h.killGroup(syscall.SIGKILL)
	}
}
