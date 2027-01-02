// Package proctree provides cross-platform process-tree isolation and cleanup
// (Windows Job Objects and Unix process groups) shared by hostcap and bgproc.
package proctree

// Options controls how Prepare configures and manages a child process tree.
type Options struct {
	// FailClosed causes Prepare and AfterStart to return errors instead of
	// falling back to direct-process-only termination when OS process-tree
	// isolation cannot be established. On Windows, FailClosed also starts the
	// child with CREATE_SUSPENDED so zero instructions execute before Job
	// Object assignment succeeds.
	FailClosed bool

	// WireCancel sets cmd.Cancel to terminate the managed process tree when
	// cmd's context is cancelled or times out.
	WireCancel bool

	// ErrorPrefix optionally prefixes returned errors (for example "bgproc").
	ErrorPrefix string
}
