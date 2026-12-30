// Package filediff provides atomic file writes, text encoding/CRLF/permission
// preservation, optimistic concurrency version checks, bounded secret-redacted
// unified diff generation, pre-existing Git/non-Git baseline separation, and
// conflict-checked undo for current-task edits (#410).
package filediff

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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

// writeFileAnchoredAtomic recreates any task-removed missingDirs step-by-step
// from a verified existing anchorDir handle using os.OpenRoot (refusing any
// concurrent symlink/junction swap at every directory level and at the leaf)
// and publishes data atomically inside the final directory handle.
func writeFileAnchoredAtomic(ctx context.Context, anchorDir string, missingDirs []string, dirPerms []fs.FileMode, baseName string, data []byte, perm fs.FileMode) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if anchorDir == "" || baseName == "" || baseName == "." || baseName == ".." || strings.ContainsAny(baseName, `/\`) {
		return fmt.Errorf("%w: invalid anchored undo target", ErrUndoConflict)
	}

	cur, err := os.OpenRoot(anchorDir)
	if err != nil {
		return fmt.Errorf("%w: open anchor dir: %v", ErrUndoConflict, err)
	}
	defer func() {
		if cur != nil {
			_ = cur.Close()
		}
	}()

	for i, seg := range missingDirs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, `/\`) {
			return fmt.Errorf("%w: invalid missing directory segment %q", ErrUndoConflict, seg)
		}
		dirPerm := fs.FileMode(0o700)
		if i < len(dirPerms) && dirPerms[i].Perm() != 0 {
			dirPerm = dirPerms[i].Perm()
		}
		if mkErr := cur.Mkdir(seg, dirPerm); mkErr != nil {
			if !errors.Is(mkErr, fs.ErrExist) {
				return fmt.Errorf("filediff: recreate dir %q: %w", seg, mkErr)
			}
		}
		// Reject any concurrent symlink/junction or non-directory at seg before descending.
		lfi, stErr := cur.Lstat(seg)
		if stErr != nil {
			return fmt.Errorf("%w: inspect recreated dir %q: %v", ErrUndoConflict, seg, stErr)
		}
		if lfi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !lfi.IsDir() {
			return fmt.Errorf("%w: concurrent non-directory or symlink at %q", ErrUndoConflict, seg)
		}
		next, openErr := cur.OpenRoot(seg)
		if openErr != nil {
			return fmt.Errorf("%w: open recreated dir %q: %v", ErrUndoConflict, seg, openErr)
		}
		_ = cur.Close()
		cur = next
	}

	// Verify target leaf inside the bound parent handle.
	mode := perm.Perm()
	if lfi, stErr := cur.Lstat(baseName); stErr == nil {
		if lfi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return fmt.Errorf("%w: refusing to undo symlink or reparse point %q", ErrUndoConflict, baseName)
		}
		if lfi.IsDir() {
			return fmt.Errorf("%w: target replaced by directory %q", ErrUndoConflict, baseName)
		}
		if mode == 0 && lfi.Mode().IsRegular() {
			mode = lfi.Mode().Perm()
		}
	} else if !errors.Is(stErr, os.ErrNotExist) {
		return fmt.Errorf("%w: inspect target %q: %v", ErrUndoConflict, baseName, stErr)
	}
	if mode == 0 {
		mode = 0o644
	}

	var tmp *os.File
	var tmpName string
	for attempt := 0; attempt < 16; attempt++ {
		var rnd [8]byte
		_, _ = rand.Read(rnd[:])
		cand := ".doro-undo-" + hex.EncodeToString(rnd[:]) + ".tmp"
		f, openErr := cur.OpenFile(cand, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode|0o200)
		if openErr == nil {
			tmp = f
			tmpName = cand
			break
		}
		if !errors.Is(openErr, fs.ErrExist) {
			return fmt.Errorf("filediff: create anchored temp file: %w", openErr)
		}
	}
	if tmp == nil {
		return errors.New("filediff: exhausted anchored temp file attempts")
	}

	cleanup := true
	defer func() {
		if cleanup {
			_ = cur.Chmod(tmpName, 0o600)
			_ = cur.Remove(tmpName)
		}
	}()

	if len(data) > 0 {
		if _, err := tmp.Write(data); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("filediff: write anchored temp file: %w", err)
		}
	}
	if err := tmp.Chmod(mode); err != nil && !isIgnorableChmodErr(err) {
		_ = tmp.Close()
		return fmt.Errorf("filediff: chmod anchored temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("filediff: sync anchored temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("filediff: close anchored temp file: %w", err)
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	if err := cur.Rename(tmpName, baseName); err != nil {
		return fmt.Errorf("filediff: anchored atomic replace %q: %w", baseName, err)
	}
	cleanup = false
	return nil
}

// removeFileAnchored removes baseName strictly inside an os.OpenRoot handle on
// parentDir after verifying baseName is neither a symlink/junction nor a dir.
func removeFileAnchored(parentDir, baseName string) error {
	if parentDir == "" || baseName == "" || baseName == "." || baseName == ".." || strings.ContainsAny(baseName, `/\`) {
		return fmt.Errorf("%w: invalid anchored remove target", ErrUndoConflict)
	}
	root, err := os.OpenRoot(parentDir)
	if err != nil {
		return fmt.Errorf("%w: open parent dir: %v", ErrUndoConflict, err)
	}
	defer root.Close()

	lfi, err := root.Lstat(baseName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("%w: inspect created file %q: %v", ErrUndoConflict, baseName, err)
	}
	if lfi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || lfi.IsDir() {
		return fmt.Errorf("%w: refusing to remove symlink or directory %q", ErrUndoConflict, baseName)
	}
	if err := root.Remove(baseName); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
