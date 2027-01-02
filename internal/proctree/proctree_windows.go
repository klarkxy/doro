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

// Handle manages a child process and its descendants via a Windows Job Object.
type Handle struct {
	mu          sync.Mutex
	cmd         *exec.Cmd
	job         windows.Handle
	terminated  bool
	failClosed  bool
	errorPrefix string
	assignHook  func(job, proc windows.Handle) error
	resumeHook  func(pid uint32) error
}

// Prepare creates an anonymous Windows Job Object configured with
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE for cmd. When opts.FailClosed is true,
// failure to create or configure the Job Object returns an error and the child
// is launched with CREATE_SUSPENDED so zero instructions execute before
// AfterStart assigns it to the job.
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
		}
	}

	if opts.FailClosed {
		// Start the child suspended so ZERO user instructions can execute (and no
		// descendant processes can be spawned) until AssignProcessToJobObject succeeds.
		if cmd.SysProcAttr == nil {
			cmd.SysProcAttr = &syscall.SysProcAttr{}
		}
		cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED
	}

	if opts.WireCancel {
		cmd.Cancel = func() error {
			return h.Terminate()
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

// AfterStart assigns the started child process to the Windows Job Object and,
// in FailClosed mode, resumes its suspended threads only after assignment succeeds.
func (h *Handle) AfterStart() error {
	if h == nil || h.cmd == nil || h.cmd.Process == nil {
		if h != nil && h.failClosed {
			return wrapErr(h.errorPrefix, "started process unavailable for job assignment", nil)
		}
		return nil
	}
	if h.failClosed {
		return h.afterStartFailClosed()
	}
	return h.afterStartBestEffort()
}

func (h *Handle) afterStartBestEffort() error {
	h.mu.Lock()
	job := h.job
	h.mu.Unlock()
	if job == 0 {
		return nil
	}

	proc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(h.cmd.Process.Pid))
	if err != nil {
		// Clear empty job handle so Terminate() falls back to cmd.Process.Kill().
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

	// If Terminate() raced ahead of AssignProcessToJobObject, terminate the job now.
	h.mu.Lock()
	alreadyTerminated := h.terminated
	curJob := h.job
	h.mu.Unlock()
	if alreadyTerminated && curJob != 0 {
		_ = windows.TerminateJobObject(curJob, 1)
	}
	return nil
}

func (h *Handle) afterStartFailClosed() error {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.job == 0 {
		_ = h.cmd.Process.Kill()
		return wrapErr(h.errorPrefix, "windows job object unavailable", nil)
	}

	pid := uint32(h.cmd.Process.Pid)
	proc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		_ = windows.CloseHandle(h.job)
		h.job = 0
		_ = h.cmd.Process.Kill()
		return wrapErr(h.errorPrefix, "open started process for job assignment", err)
	}
	defer windows.CloseHandle(proc)

	assign := windows.AssignProcessToJobObject
	if h.assignHook != nil {
		assign = h.assignHook
	}
	if err := assign(h.job, proc); err != nil {
		_ = windows.CloseHandle(h.job)
		h.job = 0
		_ = windows.TerminateProcess(proc, 1)
		_ = h.cmd.Process.Kill()
		return wrapErr(h.errorPrefix, "assign process to windows job object", err)
	}

	if h.terminated {
		_ = windows.TerminateJobObject(h.job, 1)
		return nil
	}

	resume := resumeProcessThreads
	if h.resumeHook != nil {
		resume = h.resumeHook
	}
	if err := resume(pid); err != nil {
		_ = windows.TerminateJobObject(h.job, 1)
		_ = windows.CloseHandle(h.job)
		h.job = 0
		_ = windows.TerminateProcess(proc, 1)
		_ = h.cmd.Process.Kill()
		return wrapErr(h.errorPrefix, "resume suspended process", err)
	}
	return nil
}

func resumeProcessThreads(pid uint32) error {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return fmt.Errorf("snapshot threads: %w", err)
	}
	defer windows.CloseHandle(snap)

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

// Terminate forcefully terminates the Windows Job Object (or falls back to
// killing the direct process if no job handle is bound).
func (h *Handle) Terminate() error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	h.terminated = true
	if h.job != 0 {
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

// KillAfterLeaderExit terminates any remaining descendants in the Job Object
// once the leader process has exited.
func (h *Handle) KillAfterLeaderExit() {
	if h == nil {
		return
	}
	h.mu.Lock()
	if h.job != 0 {
		_ = windows.TerminateJobObject(h.job, 1)
	}
	h.mu.Unlock()
}

// MarkReaped is a no-op on Windows where Job Object handles do not recycle like PGIDs.
func (h *Handle) MarkReaped() {}

// Stop forcefully terminates the entire Windows Job Object so inherited stdio
// pipes close cleanly without deadlocking Wait.
func (h *Handle) Stop(_ context.Context, _ time.Duration, _ <-chan struct{}) error {
	return h.Terminate()
}

// Close releases the Job Object handle. When killTree is true, all remaining
// descendants are terminated first; when false, KILL_ON_JOB_CLOSE is cleared
// before closing so intentionally detached children survive normal exit.
func (h *Handle) Close(killTree bool) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.job != 0 {
		job := h.job
		h.job = 0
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

func wrapErr(prefix, msg string, err error) error {
	if prefix != "" {
		if err != nil {
			return fmt.Errorf("%s: %s: %w", prefix, msg, err)
		}
		return fmt.Errorf("%s: %s", prefix, msg)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", msg, err)
	}
	return fmt.Errorf("%s", msg)
}
