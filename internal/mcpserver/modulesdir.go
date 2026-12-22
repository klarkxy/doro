package mcpserver

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/klarkxy/doro/mode"
)

const maxModuleFileBytes = mode.DefaultMaxTotalBytes + 1

// NewDirSourceLoader validates dir and returns a read-only virtual CommonJS
// SourceLoader confined to dir. Host OS paths are never exposed in virtual IDs
// or errors, and symlinks escaping dir are strictly rejected.
func NewDirSourceLoader(dir string) (mode.SourceLoader, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, fmt.Errorf("modules-dir path is empty")
	}

	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve modules-dir: %w", err)
	}
	info, err := os.Stat(absDir)
	if err != nil {
		return nil, fmt.Errorf("stat modules-dir: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("modules-dir is not a directory")
	}
	realRoot, err := filepath.EvalSymlinks(absDir)
	if err != nil {
		return nil, fmt.Errorf("evaluate modules-dir symlinks: %w", err)
	}

	return mode.SourceLoaderFunc(func(virtualPath string) ([]byte, error) {
		return loadVirtualFileFromDir(realRoot, virtualPath)
	}), nil
}

// NewDirModuleRegistry mounts a host local directory as a read-only virtual
// CommonJS module registry. Scripts can only require modules inside dir;
// host OS paths are never exposed in virtual IDs or errors, and symlinks
// escaping dir are strictly rejected.
func NewDirModuleRegistry(dir string) (*mode.StaticRegistry, error) {
	loader, err := NewDirSourceLoader(dir)
	if err != nil {
		return nil, err
	}
	return mode.NewStaticRegistry(loader), nil
}

func loadVirtualFileFromDir(realRoot, virtualPath string) ([]byte, error) {
	rel := strings.TrimPrefix(virtualPath, "/")
	if rel == "" || strings.ContainsRune(rel, '\x00') || strings.Contains(rel, `\`) {
		return nil, fmt.Errorf("%w: %q", mode.ErrInvalidSpecifier, virtualPath)
	}

	// Support both <modules-dir>/node_modules/<pkg>/... and direct <modules-dir>/<pkg>/... layouts.
	candidates := []string{
		filepath.Join(realRoot, filepath.FromSlash(rel)),
	}
	if trimmed, ok := strings.CutPrefix(rel, "node_modules/"); ok && trimmed != "" {
		candidates = append(candidates, filepath.Join(realRoot, filepath.FromSlash(trimmed)))
	}

	for _, cand := range candidates {
		if !isWithinDir(realRoot, cand) {
			return nil, fmt.Errorf("%w: path %q escapes configured modules directory", mode.ErrInvalidSpecifier, virtualPath)
		}

		// Check Lstat first to detect broken or escaping symlinks before returning not-found.
		linfo, err := os.Lstat(cand)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, mode.ErrModuleNotFound
		}

		resolved, err := filepath.EvalSymlinks(cand)
		if err != nil {
			if linfo.Mode()&os.ModeSymlink != 0 {
				return nil, fmt.Errorf("%w: unresolvable symlink at %q", mode.ErrInvalidSpecifier, virtualPath)
			}
			continue
		}
		if !isWithinDir(realRoot, resolved) {
			return nil, fmt.Errorf("%w: symlink at %q escapes configured modules directory", mode.ErrInvalidSpecifier, virtualPath)
		}

		info, err := os.Stat(resolved)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if info.Size() > int64(maxModuleFileBytes) {
			return nil, fmt.Errorf("%w: module file %q exceeds maximum allowed file size", mode.ErrModuleLimitExceeded, virtualPath)
		}

		f, err := os.Open(resolved)
		if err != nil {
			return nil, mode.ErrModuleNotFound
		}
		data, readErr := io.ReadAll(io.LimitReader(f, int64(maxModuleFileBytes)+1))
		_ = f.Close()
		if readErr != nil {
			return nil, mode.ErrModuleNotFound
		}
		if len(data) > maxModuleFileBytes {
			return nil, fmt.Errorf("%w: module file %q exceeds maximum allowed file size", mode.ErrModuleLimitExceeded, virtualPath)
		}
		return data, nil
	}

	return nil, mode.ErrModuleNotFound
}

func isWithinDir(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}
