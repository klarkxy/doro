//go:build windows

package bgproc

import (
	"context"
	"os/exec"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

type processTree struct {
	mu         sync.Mutex
	cmd        *exec.Cmd
	job        windows.Handle
	terminated bool
}

// prepareProcessTree creates an anonymous Windows Job Object configured with
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE so stopping the background process or
// closing the manager terminates the process and its entire descendant tree.
func prepareProcessTree(cmd *exec.Cmd) *processTree {
	pt := &processTree{cmd: cmd}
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
			pt.job = job
		} else {
			_ = windows.CloseHandle(job)
		}
	}
	return pt
}

func (pt *processTree) afterStart() error {
	if pt == nil || pt.cmd == nil || pt.cmd.Process == nil {
		return nil
	}
	pt.mu.Lock()
	defer pt.mu.Unlock()

	if pt.job == 0 {
		if pt.terminated {
			_ = pt.cmd.Process.Kill()
		}
		return nil
	}

	proc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pt.cmd.Process.Pid))
	if err != nil {
		_ = windows.CloseHandle(pt.job)
		pt.job = 0
		if pt.terminated {
			_ = pt.cmd.Process.Kill()
		}
		return nil
	}
	defer windows.CloseHandle(proc)

	if err := windows.AssignProcessToJobObject(pt.job, proc); err != nil {
		_ = windows.CloseHandle(pt.job)
		pt.job = 0
		if pt.terminated {
			_ = pt.cmd.Process.Kill()
		}
		return nil
	}

	if pt.terminated {
		_ = windows.TerminateJobObject(pt.job, 1)
	}
	return nil
}

func (pt *processTree) markReaped() {}

// stopTree forcefully terminates the entire Windows Job Object (killing both the
// direct process and all spawned child helpers so inherited stdio pipes close
// cleanly without deadlocking Wait).
func (pt *processTree) stopTree(_ context.Context, _ time.Duration, _ <-chan struct{}) error {
	if pt == nil {
		return nil
	}
	pt.mu.Lock()
	pt.terminated = true
	if pt.job != 0 {
		err := windows.TerminateJobObject(pt.job, 1)
		pt.mu.Unlock()
		if err == nil {
			return nil
		}
	} else {
		pt.mu.Unlock()
	}
	if pt.cmd != nil && pt.cmd.Process != nil {
		return pt.cmd.Process.Kill()
	}
	return nil
}

// close terminates any lingering descendants in the job and releases the handle.
func (pt *processTree) close() {
	if pt == nil {
		return
	}
	pt.mu.Lock()
	defer pt.mu.Unlock()
	if pt.job != 0 {
		_ = windows.TerminateJobObject(pt.job, 1)
		_ = windows.CloseHandle(pt.job)
		pt.job = 0
	}
}
