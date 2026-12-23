//go:build !debug

package debuglog

import "io"

// Enabled is false in standard release builds so callers can let the compiler
// eliminate all debug-recording branches via dead-code elimination.
const Enabled = false

// BuildTag is empty in standard release builds.
const BuildTag = ""

// Recorder is a zero-size no-op stub in standard release builds.
type Recorder struct{}

// Open always returns nil in standard release builds.
func Open(string, Meta, io.Writer) *Recorder {
	return nil
}

// OpenFromEnv always returns nil in standard release builds.
func OpenFromEnv(func(string) string, Meta, io.Writer) *Recorder {
	return nil
}

// Record is a no-op in standard release builds.
func (*Recorder) Record(Execution) {}

// Close is a no-op in standard release builds.
func (*Recorder) Close() error {
	return nil
}
