// Package filediff provides atomic file writes, text encoding/CRLF/permission
// preservation, optimistic concurrency version checks, bounded secret-redacted
// unified diff generation, pre-existing Git/non-Git baseline separation, and
// conflict-checked undo for current-task edits (#410).
package filediff

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// WriteFileAtomic writes data to path via a temporary file in the same
// directory followed by a sync and atomic rename/replace. On context
// cancellation or any I/O error, the temporary file is removed and any
// pre-existing target file is left completely untouched (never truncated).
func WriteFileAtomic(ctx context.Context, path string, data []byte, perm fs.FileMode) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if strings.TrimSpace(path) == "" {
		return errors.New("filediff: target path must not be empty")
	}
	target := path

	// Preserve existing permissions when perm == 0. Use Lstat so inspecting a
	// symlink does not read permissions from an arbitrary link target.
	mode := perm.Perm()
	if info, err := os.Lstat(target); err == nil {
		if info.IsDir() {
			return fmt.Errorf("filediff: cannot overwrite directory %q", target)
		}
		if mode == 0 && info.Mode().IsRegular() {
			mode = info.Mode().Perm()
		}
	}
	if mode == 0 {
		mode = 0o644
	}

	dir := filepath.Dir(target)
	if dir == "" {
		dir = "."
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("filediff: create parent dir: %w", err)
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, ".doro-edit-*.tmp")
	if err != nil {
		return fmt.Errorf("filediff: create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			// Clear read-only attribute before removing temp file (Windows
			// refuses os.Remove on files marked read-only via os.Chmod).
			_ = os.Chmod(tmpPath, 0o600)
			_ = os.Remove(tmpPath)
		}
	}()

	if len(data) > 0 {
		if _, err := tmp.Write(data); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("filediff: write temp file: %w", err)
		}
	}
	if err := tmp.Chmod(mode | 0o200); err != nil {
		// Best-effort on filesystems that don't support chmod; ignore only if
		// Windows ACLs reject POSIX bits, otherwise propagate.
		if !isIgnorableChmodErr(err) {
			_ = tmp.Close()
			return fmt.Errorf("filediff: chmod temp file: %w", err)
		}
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("filediff: sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("filediff: close temp file: %w", err)
	}

	// Apply exact final permissions before replace when non-owner-write bits matter.
	_ = os.Chmod(tmpPath, mode)

	if err := ctx.Err(); err != nil {
		return err
	}

	if err := replaceFileAtomic(tmpPath, target); err != nil {
		return fmt.Errorf("filediff: atomic replace %q: %w", target, err)
	}
	cleanup = false
	return nil
}
