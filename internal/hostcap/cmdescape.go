package hostcap

import (
	"path/filepath"
	"strings"

	"github.com/klarkxy/doro/internal/hostcap/capstate"
)

// ErrBatchMetacharRejected indicates an argument passed to a Windows .cmd/.bat
// batch script contains shell metacharacters that cannot be safely escaped
// against cmd.exe command injection (CVE-2024-24576 / BatBadBut).
var ErrBatchMetacharRejected = capstate.ErrBatchMetacharRejected

// IsWindowsBatchCommand reports whether cmdName or its resolved executable path
// targets a Windows .cmd or .bat batch script.
func IsWindowsBatchCommand(cmdName, resolvedPath string) bool {
	return capstate.IsWindowsBatchCommand(cmdName, resolvedPath)
}

// ValidateBatchArgs inspects arguments destined for a Windows .cmd/.bat script
// and rejects any argument containing cmd.exe metacharacters or control bytes.
func ValidateBatchArgs(cmdName, resolvedPath string, args []string) error {
	return capstate.ValidateBatchArgs(cmdName, resolvedPath, args)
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
			return `use fs.promises.readdir() or fs.promises.glob() from require("node:fs") instead`
		}
	case "cat", "head", "tail":
		if fsAccess >= FSRead {
			return `use fs.promises.readFile(path, "utf8") from require("node:fs") instead`
		}
	case "grep", "egrep", "fgrep", "rg":
		if fsAccess >= FSRead {
			return `use grep(pattern, opts) from require("doro/grep") instead`
		}
	case "find":
		if fsAccess >= FSRead {
			return `use fs.promises.glob(pattern) or fs.promises.readdir(dir, { recursive: true }) instead`
		}
	case "stat":
		if fsAccess >= FSRead {
			return `use fs.promises.stat(path) from require("node:fs") instead`
		}
	case "rm", "rmdir":
		if fsAccess >= FSReadWrite {
			return `use fs.promises.rm(path, { recursive: true, force: true }) instead`
		}
	case "touch":
		if fsAccess >= FSReadWrite {
			return `use fs.promises.writeFile(path, "") instead`
		}
	case "sed":
		if fsAccess >= FSReadWrite {
			return `use edit(path, { target, replacement }) from require("doro/edit") instead`
		}
	}
	return ""
}
