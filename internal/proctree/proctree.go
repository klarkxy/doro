// Package proctree provides cross-platform subprocess tree isolation and
// termination for exec.Cmd on Unix (process groups via Setpgid) and Windows
// (anonymous Job Objects with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE and
// race-free CREATE_SUSPENDED startup).
package proctree

// Options configures process-tree isolation behavior for Prepare.
type Options struct {
	// WireCancel sets cmd.Cancel to terminate the full process tree when cmd is
	// created with exec.CommandContext.
	WireCancel bool

	// FailClosed causes Prepare and AfterStart to return an error instead of
	// falling back to direct-process termination if platform process-tree setup
	// (such as Windows Job Object creation or assignment) fails.
	FailClosed bool

	// ErrorPrefix optionally prefixes returned errors (for example "bgproc").
	// When empty, "proctree" is used.
	ErrorPrefix string
}
