// Package fsbackend implements doro's unified, host-governed filesystem backend
// for node:fs, node:fs/promises, transitive npm packages, and optional helpers
// (#435). Every operation passes through one non-bypassable pipeline:
// HostCaps -> PathGuard -> Receipts -> Approval (non-blocking fail-closed for
// *Sync) -> Post-Approval Target Re-Verification -> FileDiff Concurrency &
// Baseline -> Safe/Atomic OS Execution -> Diff & Receipt Finalization.
package fsbackend

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"strings"
	"syscall"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/pathguard"
)

// Standard Node.js POSIX error codes plus doro-specific coded diagnostics.
const (
	CodeENOENT               = "ENOENT"
	CodeEACCES               = "EACCES"
	CodeEROFS                = "EROFS"
	CodeEISDIR               = "EISDIR"
	CodeENOTDIR              = "ENOTDIR"
	CodeEEXIST               = "EEXIST"
	CodeENOTEMPTY            = "ENOTEMPTY"
	CodeEFBIG                = "EFBIG"
	CodeEPERM                = "EPERM"
	CodeEINVAL               = "EINVAL"
	CodeEXDEV                = "EXDEV"
	CodeEIO                  = "EIO"
	CodeConflict             = "ERR_DORO_CONFLICT"
	CodeSyncApprovalRequired = "ERR_DORO_SYNC_APPROVAL_REQUIRED"
	CodeMethodNotImplemented = "ERR_METHOD_NOT_IMPLEMENTED"
	CodeTooManyEntries       = "ERR_FS_TOO_MANY_ENTRIES"
	CodeInvalidArgType       = "ERR_INVALID_ARG_TYPE"
)

// Sentinel errors for Go callers inspecting fsbackend failures via errors.Is.
var (
	ErrSyncApprovalRequired = errors.New("fsbackend: synchronous operation requires interactive approval")
	ErrMethodNotImplemented = errors.New("fsbackend: method not implemented")
	ErrFileTooLarge         = errors.New("fsbackend: file exceeds maximum allowed size")
	ErrTooManyEntries       = errors.New("fsbackend: directory listing exceeded maximum entry limit")
)

// Wire prefix used by internal bridge HostFuncs so JS wrappers reconstruct
// real Node-compatible Error instances with .code, .errno, .syscall, .path, .dest.
const wireFSErrorPrefix = "__DORO_FS_ERR__:"

// FSError represents a Node.js-compatible filesystem error carrying standard
// POSIX/Node error metadata and optional secret-redacted path fields.
type FSError struct {
	Code    string `json:"code"`
	Errno   int    `json:"errno,omitempty"`
	Syscall string `json:"syscall,omitempty"`
	Path    string `json:"path,omitempty"`
	Dest    string `json:"dest,omitempty"`
	Message string `json:"message"`
	Cause   error  `json:"-"`
}

func (e *FSError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	var b strings.Builder
	if e.Code != "" {
		b.WriteString(e.Code)
		b.WriteString(": ")
	}
	if e.Syscall != "" {
		b.WriteString(e.Syscall)
	} else {
		b.WriteString("fs operation failed")
	}
	if e.Path != "" {
		fmt.Fprintf(&b, " %q", e.Path)
	}
	if e.Dest != "" {
		fmt.Fprintf(&b, " -> %q", e.Dest)
	}
	return b.String()
}

func (e *FSError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func errnoForCode(code string) int {
	switch code {
	case CodeEPERM:
		return -1
	case CodeENOENT:
		return -2
	case CodeEIO:
		return -5
	case CodeEACCES, CodeSyncApprovalRequired:
		return -13
	case CodeEEXIST:
		return -17
	case CodeEXDEV:
		return -18
	case CodeENOTDIR:
		return -20
	case CodeEISDIR:
		return -21
	case CodeEINVAL:
		return -22
	case CodeEFBIG:
		return -27
	case CodeEROFS:
		return -30
	case CodeENOTEMPTY:
		return -39
	default:
		return 0
	}
}

func newFSError(code, syscallName, path, dest, detail string, cause error) *FSError {
	var msg strings.Builder
	if code != "" {
		msg.WriteString(code)
		msg.WriteString(": ")
	}
	if detail != "" {
		msg.WriteString(detail)
	} else {
		msg.WriteString("filesystem operation failed")
	}
	if syscallName != "" {
		fmt.Fprintf(&msg, ", %s", syscallName)
	}
	if path != "" {
		fmt.Fprintf(&msg, " '%s'", path)
	}
	if dest != "" {
		fmt.Fprintf(&msg, " -> '%s'", dest)
	}
	return &FSError{
		Code:    code,
		Errno:   errnoForCode(code),
		Syscall: syscallName,
		Path:    path,
		Dest:    dest,
		Message: msg.String(),
		Cause:   cause,
	}
}

func newMethodNotImplementedError(name string) *FSError {
	return &FSError{
		Code:    CodeMethodNotImplemented,
		Syscall: name,
		Message: fmt.Sprintf("%s: fs.%s is not implemented in doro's governed filesystem backend", CodeMethodNotImplemented, name),
		Cause:   ErrMethodNotImplemented,
	}
}

func newLegacyCollisionError(method, suggestion string) *FSError {
	return &FSError{
		Code:    CodeInvalidArgType,
		Syscall: method,
		Message: fmt.Sprintf("%s: fs.%s(fd, ...) expects a numeric file descriptor, not a string path (legacy doro fs.%s is incompatible with Node.js node:fs); %s", CodeInvalidArgType, method, method, suggestion),
		Cause:   ErrMethodNotImplemented,
	}
}

func encodeWireError(err error) error {
	if err == nil {
		return nil
	}
	var fsErr *FSError
	if !errors.As(err, &fsErr) {
		return err
	}
	raw, mErr := json.Marshal(fsErr)
	if mErr != nil {
		return err
	}
	return fmt.Errorf("%s%s", wireFSErrorPrefix, string(raw))
}

func mapOSError(err error, syscallName, displayPath, displayDest string) *FSError {
	if err == nil {
		return nil
	}
	var existing *FSError
	if errors.As(err, &existing) {
		return existing
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		if runtime.GOOS == "windows" {
			switch errno {
			case syscall.Errno(2), syscall.Errno(3), syscall.Errno(123), syscall.Errno(161), syscall.Errno(206):
				// Windows ERROR_FILE_NOT_FOUND, ERROR_PATH_NOT_FOUND, ERROR_INVALID_NAME
				// (e.g. stat on glob pattern "**/*.js"), ERROR_BAD_PATHNAME, ERROR_FILENAME_EXCED_RANGE
				// all map to ENOENT in Node.js/libuv.
				return newFSError(CodeENOENT, syscallName, displayPath, displayDest, "no such file or directory", err)
			}
		}
		switch errno {
		case syscall.ENOTEMPTY, syscall.Errno(145): // POSIX ENOTEMPTY + Windows ERROR_DIR_NOT_EMPTY
			return newFSError(CodeENOTEMPTY, syscallName, displayPath, displayDest, "directory not empty", err)
		case syscall.ENOTDIR, syscall.Errno(267): // POSIX ENOTDIR + Windows ERROR_DIRECTORY
			return newFSError(CodeENOTDIR, syscallName, displayPath, displayDest, "not a directory", err)
		case syscall.EISDIR:
			return newFSError(CodeEISDIR, syscallName, displayPath, displayDest, "illegal operation on a directory", err)
		case syscall.ENOENT:
			return newFSError(CodeENOENT, syscallName, displayPath, displayDest, "no such file or directory", err)
		case syscall.EEXIST:
			return newFSError(CodeEEXIST, syscallName, displayPath, displayDest, "file already exists", err)
		case syscall.EACCES:
			return newFSError(CodeEACCES, syscallName, displayPath, displayDest, "permission denied", err)
		case syscall.EPERM:
			return newFSError(CodeEPERM, syscallName, displayPath, displayDest, "operation not permitted", err)
		case syscall.EROFS:
			return newFSError(CodeEROFS, syscallName, displayPath, displayDest, "read-only file system", err)
		case syscall.EXDEV:
			return newFSError(CodeEXDEV, syscallName, displayPath, displayDest, "cross-device link not permitted", err)
		case syscall.EINVAL:
			return newFSError(CodeEINVAL, syscallName, displayPath, displayDest, "invalid argument", err)
		}
	}

	switch {
	case errors.Is(err, approval.ErrWriteConflict):
		return newFSError(CodeConflict, syscallName, displayPath, displayDest, err.Error(), err)
	case errors.Is(err, filediff.ErrConcurrentModification):
		return newFSError(CodeConflict, syscallName, displayPath, displayDest, "file changed on disk since last read or write", err)
	case errors.Is(err, approval.ErrStaleApproval):
		return newFSError(CodeEACCES, syscallName, displayPath, displayDest, err.Error(), err)
	case errors.Is(err, approval.ErrApprovalRevoked):
		return newFSError(CodeEACCES, syscallName, displayPath, displayDest, err.Error(), err)
	case errors.Is(err, pathguard.ErrPathGuardDenied):
		detail := "permission denied by path guardrail"
		if msg := err.Error(); strings.Contains(msg, "(rule: ") {
			if idx := strings.LastIndex(msg, "(rule: "); idx >= 0 {
				if end := strings.IndexByte(msg[idx:], ')'); end > 0 {
					detail += " " + msg[idx:idx+end+1]
				}
			}
		}
		return newFSError(CodeEACCES, syscallName, displayPath, displayDest, detail, err)
	case errors.Is(err, approval.ErrNoChannel):
		return newFSError(CodeEACCES, syscallName, displayPath, displayDest, approval.ErrNoChannel.Error(), err)
	case errors.Is(err, approval.ErrDenied):
		return newFSError(CodeEACCES, syscallName, displayPath, displayDest, approval.ErrDenied.Error(), err)
	case errors.Is(err, fs.ErrNotExist) || os.IsNotExist(err):
		return newFSError(CodeENOENT, syscallName, displayPath, displayDest, "no such file or directory", err)
	case errors.Is(err, fs.ErrExist) || os.IsExist(err):
		return newFSError(CodeEEXIST, syscallName, displayPath, displayDest, "file already exists", err)
	case errors.Is(err, fs.ErrPermission) || os.IsPermission(err):
		return newFSError(CodeEACCES, syscallName, displayPath, displayDest, "permission denied", err)
	}

	low := strings.ToLower(err.Error())
	switch {
	case strings.Contains(low, "not empty"):
		return newFSError(CodeENOTEMPTY, syscallName, displayPath, displayDest, "directory not empty", err)
	case strings.Contains(low, "is a directory"):
		return newFSError(CodeEISDIR, syscallName, displayPath, displayDest, "illegal operation on a directory", err)
	case strings.Contains(low, "not a directory"):
		return newFSError(CodeENOTDIR, syscallName, displayPath, displayDest, "not a directory", err)
	case strings.Contains(low, "escapes workspace") || strings.Contains(low, "outside workspace") || strings.Contains(low, "protected"):
		return newFSError(CodeEACCES, syscallName, displayPath, displayDest, "permission denied by path guardrail", err)
	default:
		return newFSError(CodeEIO, syscallName, displayPath, displayDest, "i/o error", err)
	}
}

func receiptErrorCategory(err error, fallback string) string {
	if err == nil {
		return ""
	}
	var fsErr *FSError
	if errors.As(err, &fsErr) {
		switch fsErr.Code {
		case CodeConflict:
			return "conflict"
		case CodeSyncApprovalRequired:
			return "sync_approval_required"
		case CodeEFBIG:
			return "file_too_large"
		case CodeTooManyEntries:
			return "too_many_entries"
		case CodeENOENT:
			return "not_found"
		case CodeEEXIST:
			return "already_exists"
		case CodeEACCES, CodeEROFS, CodeEPERM:
			if errors.Is(err, pathguard.ErrPathGuardDenied) {
				return "path_guard"
			}
			if errors.Is(err, approval.ErrDenied) || errors.Is(err, approval.ErrNoChannel) {
				return "approval_denied"
			}
			return "permission_denied"
		}
	}
	if errors.Is(err, filediff.ErrConcurrentModification) || errors.Is(err, approval.ErrWriteConflict) {
		return "conflict"
	}
	if errors.Is(err, pathguard.ErrPathGuardDenied) {
		return "path_guard"
	}
	if fallback != "" {
		return fallback
	}
	return "io_error"
}
