package mcpserver

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/klarkxy/doro/mode"
)

const (
	maxModuleFileBytes    = mode.DefaultMaxTotalBytes + 1
	maxScannedModuleNames = 64
)

// ScanDirModuleNames safely discovers top-level virtual module specifiers inside dir
// (both direct `<dir>/<name>` and `<dir>/node_modules/<name>` layouts, including scoped
// `@scope/<pkg>` packages). Host OS paths are never returned, and symlinks escaping dir
// are strictly skipped.
func ScanDirModuleNames(dir string) []string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil
	}
	realRoot, err := filepath.EvalSymlinks(absDir)
	if err != nil {
		return nil
	}
	info, err := os.Stat(realRoot)
	if err != nil || !info.IsDir() {
		return nil
	}

	seen := make(map[string]struct{})
	var names []string
	add := func(spec string) {
		if len(names) >= maxScannedModuleNames || spec == "" {
			return
		}
		if _, dup := seen[spec]; dup {
			return
		}
		seen[spec] = struct{}{}
		names = append(names, spec)
	}

	scanContainer := func(container string, allowRootFiles bool) {
		entries, err := os.ReadDir(container)
		if err != nil {
			return
		}
		for _, entry := range entries {
			if len(names) >= maxScannedModuleNames {
				return
			}
			name := entry.Name()
			if name == "" || strings.HasPrefix(name, ".") || name == "node_modules" {
				continue
			}
			full := filepath.Join(container, name)
			resolved, err := filepath.EvalSymlinks(full)
			if err != nil || !isWithinDir(realRoot, resolved) {
				continue
			}
			st, err := os.Stat(resolved)
			if err != nil {
				continue
			}
			if st.IsDir() {
				if strings.HasPrefix(name, "@") {
					scopedEntries, err := os.ReadDir(resolved)
					if err != nil {
						continue
					}
					for _, se := range scopedEntries {
						if len(names) >= maxScannedModuleNames {
							return
						}
						sname := se.Name()
						if sname == "" || strings.HasPrefix(sname, ".") {
							continue
						}
						sFull := filepath.Join(resolved, sname)
						sRes, err := filepath.EvalSymlinks(sFull)
						if err != nil || !isWithinDir(realRoot, sRes) {
							continue
						}
						if sst, err := os.Stat(sRes); err == nil && sst.IsDir() && hasModuleEntry(realRoot, sRes) {
							add(name + "/" + sname)
						}
					}
					continue
				}
				if hasModuleEntry(realRoot, resolved) {
					add(name)
				}
				continue
			}
			if allowRootFiles && st.Mode().IsRegular() {
				switch {
				case strings.HasSuffix(name, ".js"):
					add(strings.TrimSuffix(name, ".js"))
				case strings.HasSuffix(name, ".cjs"):
					add(strings.TrimSuffix(name, ".cjs"))
				case strings.HasSuffix(name, ".json") && name != "package.json":
					add(strings.TrimSuffix(name, ".json"))
				}
			}
		}
	}

	scanContainer(realRoot, true)
	nmDir := filepath.Join(realRoot, "node_modules")
	if nmRes, err := filepath.EvalSymlinks(nmDir); err == nil && isWithinDir(realRoot, nmRes) {
		if st, err := os.Stat(nmRes); err == nil && st.IsDir() {
			scanContainer(nmRes, false)
		}
	}

	slices.Sort(names)
	return names
}

func hasModuleEntry(realRoot, dir string) bool {
	for _, cand := range []string{"package.json", "index.js", "index.cjs", "index.json"} {
		full := filepath.Join(dir, cand)
		res, err := filepath.EvalSymlinks(full)
		if err != nil || !isWithinDir(realRoot, res) {
			continue
		}
		if st, err := os.Stat(res); err == nil && st.Mode().IsRegular() {
			return true
		}
	}
	return false
}

type dirSourceLoader struct {
	realRoot string
}

func (l *dirSourceLoader) Load(virtualPath string) ([]byte, error) {
	return loadVirtualFileFromDir(l.realRoot, virtualPath)
}

func (l *dirSourceLoader) ListPackages() []string {
	return ScanDirModuleNames(l.realRoot)
}

// NewDirSourceLoader validates dir and returns a read-only virtual CommonJS
// SourceLoader (also implementing mode.PackageLister) confined to dir. Host OS
// paths are never exposed in virtual IDs or errors, and symlinks escaping dir
// are strictly rejected.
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

	return &dirSourceLoader{realRoot: realRoot}, nil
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
