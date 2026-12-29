//go:build !windows

package bgproc_test

import "syscall"

func testPIDAlivePlatform(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}
