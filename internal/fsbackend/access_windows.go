//go:build windows

package fsbackend

import (
	"io/fs"
	"os"
)

func checkOSAccess(absPath string, modeMask int) error {
	info, err := os.Stat(absPath)
	if err != nil {
		return err
	}
	if modeMask == F_OK {
		return nil
	}
	if modeMask&R_OK != 0 {
		f, err := os.Open(absPath)
		if err != nil {
			return err
		}
		_ = f.Close()
	}
	if modeMask&W_OK != 0 {
		if info.Mode().Perm()&0o200 == 0 {
			return fs.ErrPermission
		}
		if info.Mode().IsRegular() {
			f, err := os.OpenFile(absPath, os.O_WRONLY, 0)
			if err != nil {
				return err
			}
			_ = f.Close()
		}
	}
	// On Windows (matching libuv/Node.js fs.access), X_OK checks existence only.
	return nil
}
