//go:build windows

package bgproc

import (
	"os/exec"

	"github.com/klarkxy/doro/internal/proctree"
	"golang.org/x/sys/windows"
)

// assignProcessToJobHook allows unit tests to simulate Windows Job Object
// assignment failures (e.g. restricted nested-job host policies).
var assignProcessToJobHook func(job, proc windows.Handle) error

// resumeProcessThreadsHook allows unit tests to simulate thread-resume failures.
var resumeProcessThreadsHook func(pid uint32) error

func prepareProcessTree(cmd *exec.Cmd) (*proctree.Handle, error) {
	h, err := proctree.Prepare(cmd, proctree.Options{
		FailClosed:  true,
		ErrorPrefix: "bgproc",
	})
	if err != nil {
		return nil, err
	}
	if assignProcessToJobHook != nil || resumeProcessThreadsHook != nil {
		h.SetWindowsTestHooks(assignProcessToJobHook, resumeProcessThreadsHook)
	}
	return h, nil
}
