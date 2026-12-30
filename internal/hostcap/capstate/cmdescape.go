package capstate

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// ErrBatchMetacharRejected indicates an argument passed to a Windows .cmd/.bat
// batch script contains shell metacharacters that cannot be safely escaped
// against cmd.exe command injection (CVE-2024-24576 / BatBadBut).
var ErrBatchMetacharRejected = errors.New("unsafe metacharacter in argument to Windows batch script")

// IsWindowsBatchCommand reports whether cmdName or its resolved executable path
// targets a Windows .cmd or .bat batch script.
func IsWindowsBatchCommand(cmdName, resolvedPath string) bool {
	for _, candidate := range []string{cmdName, resolvedPath} {
		ext := strings.ToLower(filepath.Ext(strings.TrimSpace(candidate)))
		if ext == ".cmd" || ext == ".bat" {
			return true
		}
	}
	return false
}

// ValidateBatchArgs inspects arguments destined for a Windows .cmd/.bat script
// and rejects any argument containing cmd.exe metacharacters or control bytes
// that could cause command injection or unintended environment expansion.
func ValidateBatchArgs(cmdName, resolvedPath string, args []string) error {
	if !IsWindowsBatchCommand(cmdName, resolvedPath) {
		return nil
	}
	for i, arg := range args {
		if bad, ok := firstDangerousBatchChar(arg); ok {
			return fmt.Errorf(
				"%w: refusing to invoke Windows batch script %q because args[%d] contains cmd.exe metacharacter %q (invoke the underlying executable directly instead of a .cmd/.bat wrapper)",
				ErrBatchMetacharRejected, cmdName, i, bad,
			)
		}
	}
	return nil
}

func firstDangerousBatchChar(s string) (rune, bool) {
	for _, r := range s {
		switch r {
		case '\x00', '\r', '\n', '&', '|', '<', '>', '^', '%', '!', '"', '(', ')':
			return r, true
		}
	}
	return 0, false
}
