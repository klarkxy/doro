//go:build !windows

package fsbackend

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

var errNonRegularFile = errors.New("operation not supported on non-regular file")

// openRegularFileNoBlock opens absPath read-only with O_NONBLOCK so FIFOs
// without writers never block, then verifies via fstat that the opened fd is a
// regular file (rejecting directories with EISDIR and special files with EINVAL).
func openRegularFileNoBlock(absPath string) (*os.File, fs.FileInfo, error) {
	f, err := os.OpenFile(absPath, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if info.IsDir() {
		_ = f.Close()
		return nil, info, syscallEISDIR()
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, info, errNonRegularFile
	}
	return f, info, nil
}
