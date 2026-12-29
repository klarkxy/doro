//go:build windows

package hostcap

import (
	"os/exec"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

type processTreeHandle struct {
	mu         sync.Mutex
	cmd        *exec.Cmd
	job        windows.Handle
	terminated bool
}

// prepareProcessTree creates an anonymous Windows Job Object configured with
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE so that cancelling, timing out, or closing
// the handle terminates the child process and every descendant process in its tree.
func prepareProcessTree(cmd *exec.Cmd) *processTreeHandle {
	h := &processTreeHandle{cmd: cmd}

	job, err := windows.CreateJobObject(nil, nil)
	if err == nil && job != 0 {
		info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
			BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
				LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
			},
		}
		if _, setErr := windows.SetInformationJobObject(
			job,
			windows.JobObjectExtendedLimitInformation,
			uintptr(unsafe.Pointer(&info)),
			uint32(unsafe.Sizeof(info)),
		); setErr == nil {
			h.job = job
		} else {
			_ = windows.CloseHandle(job)
		}
	}

	cmd.Cancel = func() error {
		return h.terminate()
	}
	return h
}

func (h *processTreeHandle) afterStart() error {
	if h == nil || h.cmd == nil || h.cmd.Process == nil {
		return nil
	}
	h.mu.Lock()
	job := h.job
	h.mu.Unlock()
	if job == 0 {
		return nil
	}

	proc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(h.cmd.Process.Pid))
	if err != nil {
		// Clear empty job handle so terminate() falls back to cmd.Process.Kill().
		h.mu.Lock()
		if h.job != 0 {
			_ = windows.CloseHandle(h.job)
			h.job = 0
		}
		h.mu.Unlock()
		return nil
	}
	defer windows.CloseHandle(proc)

	// Best-effort assignment: on Windows 8+ nested Job Objects are supported;
	// if restricted by host policy, fall back to cmd.Process.Kill() on cancel.
	if err := windows.AssignProcessToJobObject(job, proc); err != nil {
		h.mu.Lock()
		if h.job != 0 {
			_ = windows.CloseHandle(h.job)
			h.job = 0
		}
		h.mu.Unlock()
		return nil
	}

	// If terminate() raced ahead of AssignProcessToJobObject, terminate the job now.
	h.mu.Lock()
	alreadyTerminated := h.terminated
	curJob := h.job
	h.mu.Unlock()
	if alreadyTerminated && curJob != 0 {
		_ = windows.TerminateJobObject(curJob, 1)
	}
	return nil
}

func (h *processTreeHandle) terminate() error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	h.terminated = true
	job := h.job
	h.mu.Unlock()
	if job != 0 {
		if err := windows.TerminateJobObject(job, 1); err == nil {
			return nil
		}
	}
	if h.cmd != nil && h.cmd.Process != nil {
		return h.cmd.Process.Kill()
	}
	return nil
}

func (h *processTreeHandle) close(killTree bool) {
	if h == nil {
		return
	}
	h.mu.Lock()
	job := h.job
	h.job = 0
	h.mu.Unlock()
	if job != 0 {
		if killTree {
			_ = windows.TerminateJobObject(job, 1)
		} else {
			// Match Unix semantics: on normal command exit, clear KILL_ON_JOB_CLOSE
			// before closing the handle so intentionally detached background children
			// are not killed when the parent exits normally.
			var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
			_, _ = windows.SetInformationJobObject(
				job,
				windows.JobObjectExtendedLimitInformation,
				uintptr(unsafe.Pointer(&info)),
				uint32(unsafe.Sizeof(info)),
			)
		}
		_ = windows.CloseHandle(job)
	}
}
