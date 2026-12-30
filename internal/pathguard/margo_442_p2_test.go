package pathguard

import (
	"errors"
	"io/fs"
	"os"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

func TestMargo442_26752542564d_WindowsFilenameExceededRangeIsPathInspection(t *testing.T) {
	// 1. pathInspectionError preserves BOTH ErrPathInspection AND underlying syscall.Errno
	//    (such as Windows ERROR_FILENAME_EXCED_RANGE=206) without leaking host OS paths.
	hostLeak := `C:\Users\secret-user\workspace\very-long`
	rawErr := &os.PathError{Op: "lstat", Path: hostLeak, Err: syscall.Errno(206)}
	wrapped := pathInspectionError("long-rel-path", rawErr)
	if !errors.Is(wrapped, ErrPathInspection) {
		t.Fatalf("expected ErrPathInspection, got %v", wrapped)
	}
	if errors.Is(wrapped, fs.ErrNotExist) {
		t.Fatalf("ERROR_FILENAME_EXCED_RANGE must NOT be misclassified as fs.ErrNotExist: %v", wrapped)
	}
	var errno syscall.Errno
	if !errors.As(wrapped, &errno) || errno != syscall.Errno(206) {
		t.Fatalf("expected preserved syscall.Errno(206), got errno=%v err=%v", errno, wrapped)
	}
	if strings.Contains(wrapped.Error(), "secret-user") {
		t.Fatalf("pathInspectionError leaked host path: %q", wrapped.Error())
	}

	// 2. On Windows, resolving a path with an invalid-name component (e.g. glob pattern "**/*.js")
	//    or overlong component must return ErrPathInspection (not fs.ErrNotExist) while preserving
	//    the underlying Win32 errno for Node fs adapters.
	if runtime.GOOS == "windows" {
		ws := t.TempDir()
		g, err := NewPathGuard([]string{ws}, true, PathGuardConfig{})
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = g.ResolvePath("**/*.js", false)
		if !errors.Is(err, ErrPathInspection) || errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("ResolvePath(\"**/*.js\") = %v, want ErrPathInspection (not fs.ErrNotExist)", err)
		}
		var winErrno syscall.Errno
		if !errors.As(err, &winErrno) || winErrno != syscall.Errno(123) {
			t.Fatalf("ResolvePath(\"**/*.js\") errno = %v, want 123 (ERROR_INVALID_NAME)", winErrno)
		}

		longSeg := strings.Repeat("a", 300)
		_, _, err = g.ResolvePath(longSeg, false)
		if !errors.Is(err, ErrPathInspection) || errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("ResolvePath(300-char seg) = %v, want ErrPathInspection (not fs.ErrNotExist)", err)
		}
	}
}
