package hostcap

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
// Ordinary arguments (including spaces, paths, hyphens, slashes, and dots) are allowed.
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

// unixBuiltinHint returns a helpful cross-platform JS capability suggestion when
// a common Unix shell utility is missing on the host (especially Windows),
// gated by the window's active filesystem capability level so it never suggests
// unavailable fs.* methods.
func unixBuiltinHint(cmdName string, fsAccess FSAccess) string {
	base := strings.ToLower(strings.TrimSpace(filepath.Base(cmdName)))
	switch base {
	case "pwd":
		return "use pwd() or process.cwd() instead"
	case "ls", "dir":
		if fsAccess >= FSRead {
			return "use fs.list() or glob() instead"
		}
	case "cat", "head", "tail":
		if fsAccess >= FSRead {
			return "use fs.read(path, opts) instead"
		}
	case "grep", "egrep", "fgrep", "rg":
		if fsAccess >= FSRead {
			return "use fs.grep(pattern, opts) instead"
		}
	case "find":
		if fsAccess >= FSRead {
			return "use glob(pattern) or fs.list(dir, { recursive: true }) instead"
		}
	case "stat":
		if fsAccess >= FSRead {
			return "use fs.stat(path) instead"
		}
	case "rm", "rmdir":
		if fsAccess >= FSReadWrite {
			return "use fs.remove(path) instead"
		}
	case "touch":
		if fsAccess >= FSReadWrite {
			return "use fs.write(path, \"\") instead"
		}
	case "sed":
		if fsAccess >= FSReadWrite {
			return "use fs.edit(path, target, replacement) instead"
		}
	}
	return ""
}
