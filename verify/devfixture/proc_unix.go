//go:build !windows

package devfixture

import "syscall"

// processAlive returns true if pid refers to a live or unreaped Unix process.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}
