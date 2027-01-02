//go:build windows

package proctree

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// assignProcessToJobHook allows unit tests to simulate Windows Job Object
// assignment failures (e.g. restricted nested-job host policies).
var assignProcessToJobHook func(job, proc windows.Handle) error

// resumeProcessThreadsHook allows unit tests to simulate thread-resume failures.
var resumeProcessThreadsHook func(pid uint32) error

// Handle manages Windows Job Object isolation and termination for one exec.Cmd.
type Handle struct {
	mu          sync.Mutex
	cmd         *exec.Cmd
	job         windows.Handle
	failClosed  bool
	errorPrefix string
	suspended   bool
	assigned    bool
	terminated  bool
	closed      bool
	assignHook  func(job, proc windows.Handle) error
	resumeHook  func(pid uint32) error
}

// Prepare creates an anonymous Windows Job Object configured with
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE and adds CREATE_SUSPENDED to
// cmd.SysProcAttr.CreationFlags so AfterStart can assign the process before any
// user instructions execute or descendants can spawn.
//
// When opts.WireCancel is true, cmd.Cancel is wired to terminate the full job.
// When opts.FailClosed is false and Job Object creation fails, Prepare falls
// back to direct-process termination without returning an error.
func Prepare(cmd *exec.Cmd, opts Options) (*Handle, error) {
	h := &Handle{
		cmd:         cmd,
		failClosed:  opts.FailClosed,
		errorPrefix: opts.ErrorPrefix,
	}

	job, err := windows.CreateJobObject(nil, nil)
	if err != nil || job == 0 {
		if opts.FailClosed {
			if err == nil {
				err = errors.New("null job handle")
			}
			return nil, wrapErr(opts.ErrorPrefix, "create windows job object", err)
		}
	} else {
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
		); setErr != nil {
			_ = windows.CloseHandle(job)
			if opts.FailClosed {
				return nil, wrapErr(opts.ErrorPrefix, "configure windows job object", setErr)
			}
		} else {
			h.job = job
			if cmd.SysProcAttr == nil {
				cmd.SysProcAttr = &syscall.SysProcAttr{}
			}
			cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED
			h.suspended = true
		}
	}

	if opts.WireCancel {
		cmd.Cancel = func() error {
			return h.Kill()
		}
	}
	return h, nil
}

// SetWindowsTestHooks installs optional Windows Job Object / thread-resume test
// hooks (intended for unit tests simulating host policy or resume failures).
func (h *Handle) SetWindowsTestHooks(assign func(job, proc windows.Handle) error, resume func(pid uint32) error) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.assignHook = assign
	h.resumeHook = resume
	h.mu.Unlock()
}

// AfterStart assigns the started (suspended) process to the Windows Job Object
// and resumes its threads so execution begins only after process-tree isolation
// is established.
func (h *Handle) AfterStart() error {
	if h == nil || h.cmd == nil || h.cmd.Process == nil {
		if h != nil && h.failClosed {
			return wrapErr(h.errorPrefix, "started process unavailable for job assignment", nil)
		}
		return nil
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	if h.job == 0 {
		if h.failClosed {
			_ = h.cmd.Process.Kill()
			return wrapErr(h.errorPrefix, "windows job object unavailable", nil)
		}
		return nil
	}

	pid := uint32(h.cmd.Process.Pid)
	proc, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION,
		false,
		pid,
	)
	if err != nil {
		_ = windows.CloseHandle(h.job)
		h.job = 0
		if h.failClosed || h.terminated {
			_ = h.cmd.Process.Kill()
			if h.failClosed {
				return wrapErr(h.errorPrefix, "open started process for job assignment", err)
			}
			return nil
		}
		if h.suspended {
			if resErr := h.resumeThreads(pid); resErr != nil {
				_ = h.cmd.Process.Kill()
				return wrapErr(h.errorPrefix, "resume suspended process", resErr)
			}
		}
		return nil
	}
	defer func() { _ = windows.CloseHandle(proc) }()

	assign := windows.AssignProcessToJobObject
	if h.assignHook != nil {
		assign = h.assignHook
	} else if assignProcessToJobHook != nil {
		assign = assignProcessToJobHook
	}
	if err := assign(h.job, proc); err != nil {
		_ = windows.CloseHandle(h.job)
		h.job = 0
		if h.failClosed || h.terminated {
			_ = windows.TerminateProcess(proc, 1)
			_ = h.cmd.Process.Kill()
			if h.failClosed {
				return wrapErr(h.errorPrefix, "assign process to windows job object", err)
			}
			return nil
		}
		if h.suspended {
			if resErr := h.resumeThreads(pid); resErr != nil {
				_ = windows.TerminateProcess(proc, 1)
				_ = h.cmd.Process.Kill()
				return wrapErr(h.errorPrefix, "resume suspended process", resErr)
			}
		}
		return nil
	}

	h.assigned = true
	if h.terminated {
		_ = windows.TerminateJobObject(h.job, 1)
		return nil
	}

	if h.suspended {
		if err := h.resumeThreads(pid); err != nil {
			_ = windows.TerminateJobObject(h.job, 1)
			_ = windows.CloseHandle(h.job)
			h.job = 0
			_ = windows.TerminateProcess(proc, 1)
			_ = h.cmd.Process.Kill()
			return wrapErr(h.errorPrefix, "resume suspended process", err)
		}
	}
	return nil
}

func (h *Handle) resumeThreads(pid uint32) error {
	resume := resumeProcessThreads
	if h.resumeHook != nil {
		resume = h.resumeHook
	} else if resumeProcessThreadsHook != nil {
		resume = resumeProcessThreadsHook
	}
	return resume(pid)
}

func resumeProcessThreads(pid uint32) error {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return fmt.Errorf("snapshot threads: %w", err)
	}
	defer func() { _ = windows.CloseHandle(snap) }()

	var te windows.ThreadEntry32
	te.Size = uint32(unsafe.Sizeof(te))
	if err := windows.Thread32First(snap, &te); err != nil {
		return fmt.Errorf("enumerate threads: %w", err)
	}

	resumed := 0
	var firstErr error
	for {
		if te.OwnerProcessID == pid {
			th, openErr := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, te.ThreadID)
			if openErr != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("open thread %d: %w", te.ThreadID, openErr)
				}
			} else {
				_, resErr := windows.ResumeThread(th)
				_ = windows.CloseHandle(th)
				if resErr != nil {
					if firstErr == nil {
						firstErr = fmt.Errorf("resume thread %d: %w", te.ThreadID, resErr)
					}
				} else {
					resumed++
				}
			}
		}
		te.Size = uint32(unsafe.Sizeof(te))
		if err := windows.Thread32Next(snap, &te); err != nil {
			if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
				break
			}
			if firstErr == nil {
				firstErr = fmt.Errorf("next thread: %w", err)
			}
			break
		}
	}
	if firstErr != nil {
		return firstErr
	}
	if resumed == 0 {
		return fmt.Errorf("no threads found for suspended pid %d", pid)
	}
	return nil
}

// KillAfterLeaderExit terminates any remaining descendants in the Job Object
// once the leader process has exited.
func (h *Handle) KillAfterLeaderExit() {
	if h == nil {
		return
	}
	h.mu.Lock()
	if h.job != 0 && h.assigned {
		_ = windows.TerminateJobObject(h.job, 1)
	}
	h.mu.Unlock()
}

// MarkReaped is a no-op on Windows because Job Objects are kernel handles
// rather than PID-indexed process groups.
func (h *Handle) MarkReaped() {}

// Terminate terminates the entire Windows Job Object without calling
// Process.Signal(syscall.SIGTERM), which is unsupported on Windows.
func (h *Handle) Terminate() error {
	return h.Kill()
}

// Kill forcefully terminates the entire Windows Job Object (killing both the
// direct process and every descendant process in the job). If no Job Object is
// attached yet, it falls back to cmd.Process.Kill().
func (h *Handle) Kill() error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	h.terminated = true
	if h.job != 0 && h.assigned {
		err := windows.TerminateJobObject(h.job, 1)
		h.mu.Unlock()
		if err == nil {
			return nil
		}
	} else {
		h.mu.Unlock()
	}
	if h.cmd != nil && h.cmd.Process != nil {
		return h.cmd.Process.Kill()
	}
	return nil
}

// Stop terminates the entire Windows Job Object immediately.
func (h *Handle) Stop(_ context.Context, _ time.Duration, _ <-chan struct{}) error {
	return h.Kill()
}

// Close releases the Windows Job Object handle cleanly. When killTree is true,
// any remaining processes in the job are terminated first; when killTree is
// false (normal exit), JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE is cleared before
// closing so detached behavior matches Unix.
func (h *Handle) Close(killTree bool) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	job := h.job
	h.job = 0

	if job != 0 {
		if killTree {
			_ = windows.TerminateJobObject(job, 1)
		} else {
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

// CloseAfterWait releases the Windows Job Object handle after cmd.Wait has
// returned. Unlike Unix PGIDs, a Windows Job Object is a kernel handle with no
// PID-reuse risk, so when killTree is true it terminates any surviving
// descendants in the job before closing the handle; when killTree is false it
// clears JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE before closing.
func (h *Handle) CloseAfterWait(killTree bool) {
	h.Close(killTree)
}

func wrapErr(prefix, msg string, err error) error {
	if prefix == "" {
		prefix = "proctree"
	}
	if err != nil {
		return fmt.Errorf("%s: %s: %w", prefix, msg, err)
	}
	return fmt.Errorf("%s: %s", prefix, msg)
}
