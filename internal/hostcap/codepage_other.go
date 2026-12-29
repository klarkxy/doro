//go:build !windows

package hostcap

// decodeProcessOutput returns child process output bytes as a UTF-8 string on
// non-Windows platforms.
func decodeProcessOutput(raw []byte) string {
	return string(raw)
}
