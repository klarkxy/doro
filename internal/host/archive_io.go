package host

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
)

var errNonRegularArchive = errors.New("host: archive path is not a regular file")

func (s *FileArchiveStore) readScopeEntries(dir string) ([]os.DirEntry, error) {
	if runtime.GOOS == "windows" {
		s.mu.RLock()
		defer s.mu.RUnlock()
	}
	return os.ReadDir(dir)
}

// readArchiveFile returns a consistent regular file and its identity for conditional
// cleanup. Symlinks and other non-regular files are rejected consistently across
// Load, List, LookupSessionID, and CountScopeArchives.
// Save uses atomic replacement. On Windows an open handle may block replacement,
// so protect only the lifetime of that handle, never decoding or a whole scan.
func (s *FileArchiveStore) readArchiveFile(ctx context.Context, path string) ([]byte, os.FileInfo, error) {
	if runtime.GOOS == "windows" {
		s.mu.RLock()
		defer s.mu.RUnlock()
	}
	return readRegularArchiveFile(ctx, path)
}

func readRegularArchiveFile(ctx context.Context, path string) ([]byte, os.FileInfo, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
	}
	linfo, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if !linfo.Mode().IsRegular() {
		return nil, nil, errNonRegularArchive
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() || !os.SameFile(linfo, info) {
		return nil, nil, errNonRegularArchive
	}
	var buf bytes.Buffer
	// Leave enough room for ReadFrom's final EOF probe. Bound the hint
	// without imposing a new limit on the size of a valid archive.
	if size := info.Size(); size > 0 {
		buf.Grow(int(min(size, 16<<20)) + bytes.MinRead)
	}
	if _, err := buf.ReadFrom(f); err != nil {
		return nil, nil, err
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
	}
	return buf.Bytes(), info, nil
}

// A concurrent Save can replace path while we decode an expired or damaged
// envelope. Only unlink the regular file actually read, with the same guard as prune.
func (s *FileArchiveStore) removeIfUnchanged(path string, original os.FileInfo, cleanupDir bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, err := os.Lstat(path)
	if err != nil || !current.Mode().IsRegular() || !os.SameFile(original, current) ||
		!original.ModTime().Equal(current.ModTime()) || original.Size() != current.Size() {
		return false, nil
	}
	scopePath := filepath.Dir(path)
	preDirInfo, preDirErr := os.Stat(scopePath)
	preRootInfo, preRootErr := os.Stat(s.dir)
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if cleanupDir {
		removeDirIfEmpty(scopePath)
	}
	dirInfo, dErr := os.Stat(scopePath)
	rootInfo, rErr := os.Stat(s.dir)
	s.indexRecordDelete(filepath.Base(scopePath), filepath.Base(path), preDirInfo, preDirErr, dirInfo, dErr, preRootInfo, preRootErr, rootInfo, rErr)
	return true, nil
}
