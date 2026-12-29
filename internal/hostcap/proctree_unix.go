//go:build !windows

package hostcap

import (
	"os/exec"
	"syscall"
)

type processTreeHandle struct {
	cmd *exec.Cmd
}

// prepareProcessTree configures cmd to start in its own Unix process group and
// overrides cmd.Cancel to SIGKILL the entire process group (-pgid) so child and
// grandchild processes never survive timeout or soft interruption.
func prepareProcessTree(cmd *exec.Cmd) *processTreeHandle {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	h := &processTreeHandle{cmd: cmd}
	cmd.Cancel = func() error {
		return h.killGroup()
	}
	return h
}

func (h *processTreeHandle) afterStart() error {
	return nil
}

func (h *processTreeHandle) killGroup() error {
	if h == nil || h.cmd == nil || h.cmd.Process == nil {
		return nil
	}
	pid := h.cmd.Process.Pid
	if pid <= 0 {
		return nil
	}
	err := syscall.Kill(-pid, syscall.SIGKILL)
	if err == syscall.ESRCH {
		return nil
	}
	return err
}

// close terminates any lingering members of the child's process group after
// cmd.Wait completes when killed/canceled so no orphan grandchildren remain.
func (h *processTreeHandle) close(killTree bool) {
	if killTree {
		_ = h.killGroup()
	}
}
