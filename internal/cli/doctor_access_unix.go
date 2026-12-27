//go:build unix

package cli

import "golang.org/x/sys/unix"

func doctorDirectoryAccess(path string, want doctorAccess) bool {
	if want == doctorListWorkspace {
		return unix.Access(path, unix.R_OK|unix.X_OK) == nil
	}
	if want == doctorCreateFile {
		return unix.Access(path, unix.R_OK|unix.W_OK|unix.X_OK) == nil
	}
	// An ancestor only needs creation and traversal permissions.
	return unix.Access(path, unix.W_OK|unix.X_OK) == nil
}
