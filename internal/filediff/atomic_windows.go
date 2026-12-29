//go:build windows

package filediff

import (
	"os"

	"golang.org/x/sys/windows"
)

func isIgnorableChmodErr(_ error) bool {
	return true
}

// replaceFileAtomic atomically replaces dstPath with tmpPath on Windows using
// MoveFileExW(MOVEFILE_REPLACE_EXISTING | MOVEFILE_WRITE_THROUGH).
func replaceFileAtomic(tmpPath, dstPath string) error {
	srcPtr, err := windows.UTF16PtrFromString(tmpPath)
	if err != nil {
		return err
	}
	dstPtr, err := windows.UTF16PtrFromString(dstPath)
	if err != nil {
		return err
	}
	err = windows.MoveFileEx(
		srcPtr,
		dstPtr,
		windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH,
	)
	if err != nil {
		return &os.LinkError{Op: "replace", Old: tmpPath, New: dstPath, Err: err}
	}
	return nil
}
