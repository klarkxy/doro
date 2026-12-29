//go:build windows

package devfixture

import "golang.org/x/sys/windows"

// processAlive returns true if pid refers to a currently active Windows process.
// Uses SYNCHRONIZE + WaitForSingleObject(h, 0) == WAIT_TIMEOUT to avoid the
// STILL_ACTIVE (259) exit-code ambiguity on processes that exit with code 259.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		// ERROR_ACCESS_DENIED means the process exists under another privilege level.
		return err == windows.ERROR_ACCESS_DENIED
	}
	defer windows.CloseHandle(h)

	event, err := windows.WaitForSingleObject(h, 0)
	if err != nil {
		return false
	}
	return event == uint32(windows.WAIT_TIMEOUT)
}
