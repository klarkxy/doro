//go:build unix

package fsbackend

import (
	"os"

	"golang.org/x/sys/unix"
)

func checkOSAccess(absPath string, modeMask int) error {
	if _, err := os.Stat(absPath); err != nil {
		return err
	}
	if modeMask == F_OK {
		return nil
	}
	var unixMode uint32
	if modeMask&R_OK != 0 {
		unixMode |= unix.R_OK
	}
	if modeMask&W_OK != 0 {
		unixMode |= unix.W_OK
	}
	if modeMask&X_OK != 0 {
		unixMode |= unix.X_OK
	}
	return unix.Access(absPath, unixMode)
}
