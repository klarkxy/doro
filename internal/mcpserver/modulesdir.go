package mcpserver

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"unicode/utf16"

	"github.com/klarkxy/doro/internal/preset"
	"github.com/klarkxy/doro/mode"
)

const (
	maxModuleFileBytes    = mode.DefaultMaxTotalBytes + 1
	maxScannedModuleNames = 64
	maxModuleLinkHops     = 40
)

// ListPackages checks the same read rules as Load, including before scanning
// a scoped package or the optional node_modules directory.
func (l *dirSourceLoader) ListPackages() []string {
	root, err := l.openRoot()
	if err != nil {
		return nil
	}
	defer root.Close()
	return l.listPackages(root)
}

func (l *dirSourceLoader) listPackages(root *os.Root) []string {
	// Validate names in require order, including shadowing across both
	// layouts. Only package manifests need their contents read for discovery.
	reg := mode.NewStaticRegistry(mode.SourceLoaderFunc(func(p string) ([]byte, error) {
		src, _, err := l.load(root, p, true)
		return src, err
	}))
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
		if reg.CanResolvePackage(spec) {
			names = append(names, spec)
		}
	}

	readDir := func(name string) []fs.DirEntry {
		target, info, err := l.resolve(root, name)
		if err != nil || !info.IsDir() {
			return nil
		}
		entries, err := fs.ReadDir(root.FS(), filepath.ToSlash(target))
		if err != nil {
			return nil
		}
		return entries
	}
	for _, container := range []string{".", "node_modules"} {
		if len(names) >= maxScannedModuleNames {
			break
		}
		entries := readDir(container)
		if container == "." && len(entries) == 0 {
			return nil
		}
		for _, entry := range entries {
			if len(names) >= maxScannedModuleNames {
				break
			}
			name := entry.Name()
			if strings.HasPrefix(name, ".") || name == "node_modules" {
				continue
			}
			full := filepath.Join(container, name)
			if strings.HasPrefix(name, "@") {
				for _, child := range readDir(full) {
					if len(names) >= maxScannedModuleNames {
						break
					}
					if !strings.HasPrefix(child.Name(), ".") && (child.IsDir() || child.Type()&os.ModeSymlink != 0) {
						add(name + "/" + child.Name())
					}
				}
				continue
			}
			_, info, err := l.resolve(root, full)
			if err != nil {
				continue
			}
			if info.IsDir() {
				add(name)
			} else if container == "." && info.Mode().IsRegular() && name != "package.json" {
				switch ext := filepath.Ext(name); ext {
				case ".js", ".cjs", ".json":
					add(strings.TrimSuffix(name, ext))
				}
			}
		}
	}
	// An open handle continues to refer to a renamed directory. Do not
	// advertise its packages if subsequent loads would reject the mount.
	if st, err := os.Stat(l.realRoot); err != nil || l.closed.Load() || !os.SameFile(l.rootInfo, st) {
		return nil
	}
	slices.Sort(names)
	return names
}

// ModuleMount pins the canonical directory and its identity across VM builds.
// Each read or scan still opens the canonical path and checks its identity.
type ModuleMount struct {
	configuredRoot string
	realRoot       string
	rootInfo       os.FileInfo
	pin            *os.Root
	closed         atomic.Bool
}

// Close releases the directory pin and disables all loaders for this mount.
func (m *ModuleMount) Close() error {
	if !m.closed.Swap(true) && m.pin != nil {
		return m.pin.Close()
	}
	return nil
}

type dirSourceLoader struct {
	*ModuleMount
	guard *preset.ModuleReadGuard
}

func (l *dirSourceLoader) Load(virtualPath string) ([]byte, error) {
	src, _, err := l.LoadSourceWithOrigin(virtualPath)
	return src, err
}

// NewDirSourceLoader validates dir and returns a read-only virtual CommonJS
// SourceLoader (also implementing mode.PackageLister and io.Closer) confined to dir. Host OS
// paths are never exposed in virtual IDs or errors, and symlinks escaping dir
// are strictly rejected.
func NewDirSourceLoader(dir string) (mode.SourceLoader, error) {
	return NewGuardedDirSourceLoader(dir, preset.PathGuardConfig{})
}

// NewGuardedDirSourceLoader treats the explicitly mounted directory as its
// own read boundary, independently of the current window's mutable cwd.
func NewGuardedDirSourceLoader(dir string, cfg preset.PathGuardConfig) (mode.SourceLoader, error) {
	mount, err := NewModuleMount(dir)
	if err != nil {
		return nil, err
	}
	loader, err := mount.Loader(nil, cfg)
	if err != nil {
		mount.Close()
	}
	return loader, err
}

// NewModuleMount resolves the host-supplied directory once at startup.
// Call Close when all loaders for this mount are no longer needed.
func NewModuleMount(dir string) (*ModuleMount, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, fmt.Errorf("modules-dir path is empty")
	}

	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve modules-dir: %w", err)
	}
	// On Windows os.Stat may defer the file ID lookup until SameFile.
	// Capture it from the open directory before a deployment can replace it.
	root, err := openModuleRoot(absDir)
	if err != nil {
		return nil, fmt.Errorf("open modules-dir: %w", err)
	}
	defer root.Close()
	return pinModuleRoot(absDir, root)
}

func pinModuleRoot(absDir string, root *os.Root) (*ModuleMount, error) {
	info, err := root.Stat(".")
	if err != nil {
		return nil, fmt.Errorf("stat modules-dir: %w", err)
	}
	realRoot, err := filepath.EvalSymlinks(absDir)
	if err != nil {
		return nil, fmt.Errorf("evaluate modules-dir symlinks: %w", err)
	}

	// EvalSymlinks may have followed a different deployment than the initial
	// open. Verify the canonical path while the first handle is still live.
	m := &ModuleMount{configuredRoot: absDir, realRoot: realRoot, rootInfo: info}
	verified, err := m.openRoot()
	if err != nil {
		return nil, fmt.Errorf("verify modules-dir identity: %w", err)
	}
	if runtime.GOOS == "windows" {
		// Go opens directories without FILE_SHARE_DELETE. Keeping that handle
		// would block deployment renames. Keep using the captured file ID.
		verified.Close()
	} else {
		// Keep the inode allocated even if the original directory is removed.
		m.pin = verified
	}
	return m, nil
}

// Loader applies workspace rules to a pinned mount. A nil mount means no
// local modules. The root handle enforces confinement independently of the
// rule matcher. For mounts outside all workspaces, match relative to the mount.
func (m *ModuleMount) Loader(workDirs []string, cfg preset.PathGuardConfig) (mode.SourceLoader, error) {
	if m == nil {
		return nil, nil
	}
	if m.closed.Load() {
		return nil, fs.ErrClosed
	}
	guard, err := preset.NewModuleReadGuard(workDirs, m.realRoot, cfg)
	if err != nil {
		return nil, err
	}
	return &dirSourceLoader{ModuleMount: m, guard: guard}, nil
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

// LoadSourceWithOrigin distinguishes the two layouts even when they share a
// virtual ID. Pin the resolved path too, so retargeting an in-tree link is a
// source change, while an editor replacing the file at the same path is fine.
func (l *dirSourceLoader) LoadSourceWithOrigin(virtualPath string) ([]byte, string, error) {
	root, err := l.openRoot()
	if err != nil {
		return nil, "", deniedModuleRead(virtualPath)
	}
	defer root.Close()
	return l.load(root, virtualPath, false)
}

// OpenRoot may block opening a non-directory such as a POSIX FIFO. Check
// the type first, but always take the identity from the open handle.
func openModuleRoot(dir string) (*os.Root, error) {
	st, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("modules-dir is not a directory")
	}
	return os.OpenRoot(dir)
}

func (m *ModuleMount) openRoot() (*os.Root, error) {
	root, err := openModuleRoot(m.realRoot)
	if err != nil {
		return nil, err
	}
	if st, err := root.Stat("."); err != nil || m.closed.Load() || !os.SameFile(m.rootInfo, st) {
		root.Close()
		return nil, fs.ErrPermission
	}
	return root, nil
}

func (l *dirSourceLoader) load(root *os.Root, virtualPath string, probe bool) ([]byte, string, error) {
	rel := strings.TrimPrefix(virtualPath, "/")
	if !fs.ValidPath(rel) || !filepath.IsLocal(rel) || strings.ContainsAny(rel, "\\:\x00") {
		return nil, "", fmt.Errorf("%w: %q", mode.ErrInvalidSpecifier, virtualPath)
	}
	candidates := []string{rel}
	if trimmed, ok := strings.CutPrefix(rel, "node_modules/"); ok && trimmed != "" {
		candidates = append(candidates, trimmed)
	}
	for _, name := range candidates {
		target, info, err := l.resolve(root, name)
		if errors.Is(err, mode.ErrModuleNotFound) {
			continue
		}
		if err != nil {
			return nil, "", deniedModuleRead(virtualPath)
		}
		if !info.Mode().IsRegular() {
			continue
		}
		src, err := readModuleFile(root, target, info, virtualPath, probe)
		if err != nil {
			return nil, "", err
		}
		return src, name + "\x00" + filepath.ToSlash(target), nil
	}
	return nil, "", mode.ErrModuleNotFound
}

// Extension probes can exceed the filesystem's component limit even
// when the package directory itself is valid. Never retry on permission errors.
func missingModuleCandidate(name string, err error) bool {
	if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ENAMETOOLONG) {
		return true
	}
	// NTFS also reports ERROR_INVALID_NAME for a component over 255 UTF-16 units.
	const invalidName = syscall.Errno(123)
	return runtime.GOOS == "windows" && errors.Is(err, invalidName) && len(utf16.Encode([]rune(filepath.Base(name)))) > 255
}

// resolve walks link targets through the same handle used to read the file.
// Cleaning a target such as "link/../file" up front would skip the link and
// could change both the protected path and the source identity.
func (l *dirSourceLoader) resolve(root *os.Root, name string) (string, os.FileInfo, error) {
	var hops []string
	addHop := func(rel string) {
		hops = append(hops, filepath.Join(l.realRoot, rel))
		if l.configuredRoot != l.realRoot {
			hops = append(hops, filepath.Join(l.configuredRoot, rel))
		}
	}
	var links int
	var walk func(string, string) (string, os.FileInfo, error)
	walk = func(dir, path string) (string, os.FileInfo, error) {
		var info os.FileInfo
		parts := strings.Split(filepath.ToSlash(path), "/")
		// Keep the full spelling of intermediate link targets too. Only the
		// component walk below can interpret a target containing "..".
		if len(hops) != 0 && !slices.Contains(parts, "..") {
			addHop(filepath.Join(dir, path))
		}
		for _, part := range parts {
			if info != nil && !info.IsDir() {
				return "", nil, mode.ErrModuleNotFound
			}
			next := filepath.Join(dir, part)
			if !filepath.IsLocal(next) {
				return "", nil, fs.ErrPermission
			}
			st, err := root.Lstat(next)
			if err != nil {
				if missingModuleCandidate(next, err) {
					return "", nil, mode.ErrModuleNotFound
				}
				return "", nil, err
			}
			if st.Mode()&(os.ModeSymlink|fs.ModeIrregular) == 0 {
				dir, info = next, st
				continue
			}
			links++
			if links > maxModuleLinkHops {
				return "", nil, fs.ErrPermission
			}
			dest, err := root.Readlink(next)
			if err != nil {
				return "", nil, err
			}
			if filepath.IsAbs(dest) {
				dest, err = l.relativeLink(dest)
				if err != nil {
					return "", nil, err
				}
				dir = "."
			}
			addHop(next)
			dir, info, err = walk(dir, dest)
			if err != nil {
				// A dangling link is an existing candidate, not a miss.
				return "", nil, fs.ErrPermission
			}
			addHop(dir)
		}
		return dir, info, nil
	}
	target, info, err := walk(".", name)
	if err != nil {
		return "", nil, err
	}
	raw, resolved := filepath.Join(l.realRoot, name), filepath.Join(l.realRoot, target)
	// Absolute protection rules may use the configured spelling of the mount.
	if l.configuredRoot != l.realRoot {
		hops = append(hops, filepath.Join(l.configuredRoot, name))
		if target != name {
			hops = append(hops, filepath.Join(l.configuredRoot, target))
		}
	}
	err = l.guard.Check(raw, resolved, name, hops)
	return target, info, err
}

func (l *dirSourceLoader) relativeLink(dest string) (string, error) {
	if runtime.GOOS == "windows" {
		if !isWithinDir(l.realRoot, dest) {
			return "", fs.ErrPermission
		}
		return filepath.Rel(l.realRoot, dest)
	}
	if dest == l.realRoot {
		return ".", nil
	}
	// filepath.Rel would clean away ".." before following POSIX symlinks.
	rel, ok := strings.CutPrefix(dest, strings.TrimSuffix(l.realRoot, "/")+"/")
	if !ok {
		return "", fs.ErrPermission
	}
	return rel, nil
}

// Never propagate OS errors or guard configuration (including absolute paths)
// to the VM. A denied read is terminal, not a reason to try the other layout.
func deniedModuleRead(virtualPath string) error {
	return fmt.Errorf("%w: access denied reading module %q", mode.ErrInvalidSpecifier, virtualPath)
}

func readModuleFile(root *os.Root, target string, info os.FileInfo, virtualPath string, probe bool) ([]byte, error) {
	if info.Size() > int64(maxModuleFileBytes) {
		return nil, fmt.Errorf("%w: module file %q exceeds maximum allowed file size", mode.ErrModuleLimitExceeded, virtualPath)
	}
	f, err := root.Open(target)
	if err != nil {
		return nil, deniedModuleRead(virtualPath)
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !os.SameFile(info, st) {
		return nil, deniedModuleRead(virtualPath)
	}
	if probe && !strings.HasSuffix(virtualPath, "/package.json") {
		return nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(maxModuleFileBytes)+1))
	if err != nil {
		return nil, deniedModuleRead(virtualPath)
	}
	if len(data) > maxModuleFileBytes {
		return nil, fmt.Errorf("%w: module file %q exceeds maximum allowed file size", mode.ErrModuleLimitExceeded, virtualPath)
	}
	return data, nil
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
