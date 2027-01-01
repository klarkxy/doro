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

	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/mode"
)

const (
	maxModuleFileBytes = mode.DefaultMaxTotalBytes + 1
	maxModuleLinkHops  = 40

	// Discovery is a best-effort hint. Explicit require uses the normal limits.
	maxScannedModuleNames = 64
	maxModuleCandidates   = 256
	maxModuleEntries      = 1024
	maxModuleProbes       = 1024
	maxManifestBytes      = 1 << 20
	maxProbeNameBytes     = 384 // same name bound as the capability catalog
)

var errScriptManifest = errors.New("cannot inspect a script as a manifest during discovery")

type moduleScanBudget struct {
	entries       int
	probes        int
	manifestBytes int64
}

func newModuleScanBudget() *moduleScanBudget {
	return &moduleScanBudget{entries: maxModuleEntries, probes: maxModuleProbes, manifestBytes: maxManifestBytes}
}

func (b *moduleScanBudget) exhausted() bool {
	return b.probes == 0 || b.manifestBytes == 0
}

// An entry changed between inspection and open. A retry can classify it,
// but this scan has no evidence for either presence or absence.
var errProbeChanged = errors.New("module identity unverified")

// ProbeLocalModules checks exact bare names, including exported subpaths, on
// a loader from ModuleMount.Loader or NewGuardedDirSourceLoader. It checks
// files and reads manifests only, without listing directories or running JS.
// A present key reports whether the local entry resolves. Missing keys are
// unverified (unavailable loader, script-backed manifest or scan limit). Pass all
// declarations together in priority order so they share one scan budget.
func ProbeLocalModules(loader mode.SourceLoader, names []string) map[string]bool {
	l, ok := loader.(*dirSourceLoader)
	if !ok || l == nil || len(names) == 0 {
		return nil
	}
	root, err := l.openRoot()
	if err != nil {
		return nil
	}
	defer root.Close()
	budget := newModuleScanBudget()
	reg := mode.NewStaticRegistry(l.probeLoader(root, budget))
	results := make(map[string]bool)
	for _, name := range names[:min(len(names), maxModuleCandidates)] {
		if budget.exhausted() {
			break
		}
		if len(name) > maxProbeNameBytes {
			continue
		}
		if _, seen := results[name]; seen {
			continue
		}
		err := reg.CheckBareSpecifier(name)
		if errors.Is(err, mode.ErrModuleLimitExceeded) || errors.Is(err, errScriptManifest) || errors.Is(err, errProbeChanged) {
			continue
		}
		results[name] = err == nil
	}
	if l.currentRoot() == nil {
		return nil
	}
	return results
}

// ListPackages captures an independent, bounded view at window creation.
// A nested manifest can change without updating the root directory's mtime.
// Sharing a result across builds would pin stale names in the next VM.
func (l *dirSourceLoader) ListPackages() []string {
	return l.ListPackagesMatching(nil)
}

func (l *dirSourceLoader) ListPackagesMatching(include func(string) bool) []string {
	return l.ListPackagesWithProbe(func(probe mode.SourceLoader) func(string) bool {
		reg := mode.NewStaticRegistry(probe)
		return func(name string) bool {
			return (include == nil || include(name)) && reg.CanResolvePackage(name)
		}
	})
}

// ListPackagesWithProbe binds memory and directory candidates to one root
// and budget. The probe is only valid for the duration of the scan.
func (l *dirSourceLoader) ListPackagesWithProbe(prepare func(mode.SourceLoader) func(string) bool) []string {
	budget := newModuleScanBudget()
	root, err := l.openRoot()
	if err != nil {
		prepare(l.probeLoader(nil, budget))
		return nil
	}
	defer root.Close()
	accept := prepare(l.probeLoader(root, budget))
	names, valid := l.listPackages(root, budget, accept)
	if !valid {
		// Recheck mixed sources offline without resetting the manifest budget.
		prepare(l.probeLoader(nil, budget))
	}
	return names
}

func (m *ModuleMount) currentRoot() os.FileInfo {
	st, err := os.Stat(m.realRoot)
	if err != nil || m.closed.Load() || !os.SameFile(m.rootInfo, st) {
		return nil
	}
	return st
}

type moduleProbe struct {
	loader *dirSourceLoader
	root   *os.Root
	budget *moduleScanBudget
}

func (l *dirSourceLoader) probeLoader(root *os.Root, budget *moduleScanBudget) mode.SourceLoader {
	return moduleProbe{l, root, budget}
}

// ChargeManifest shares the disk scan's byte limit with in-memory manifests.
func (p moduleProbe) ChargeManifest(size int) bool {
	if size < 0 || int64(size) > p.budget.manifestBytes {
		return false
	}
	p.budget.manifestBytes -= int64(size)
	return true
}

// The zero value reads a runtime source. Discovery either reads bounded
// metadata or only checks that the entry can be opened.
type moduleRead struct {
	manifest  *moduleScanBudget
	entryOnly bool
}

func (p moduleProbe) Load(path string) ([]byte, error) {
	if strings.HasSuffix(path, "/package.json") {
		return p.probe(path, moduleRead{manifest: p.budget})
	}
	return nil, p.CheckModuleEntry(path)
}

// CheckModuleEntry also handles entries named package.json.
func (p moduleProbe) CheckModuleEntry(path string) error {
	_, err := p.probe(path, moduleRead{entryOnly: true})
	return err
}

// A single candidate can make many probes through nested package mains.
func (p moduleProbe) probe(path string, read moduleRead) ([]byte, error) {
	if p.root == nil {
		return nil, deniedModuleRead(path)
	}
	if p.budget.probes == 0 {
		return nil, mode.ErrModuleLimitExceeded
	}
	p.budget.probes--
	src, _, err := p.loader.load(p.root, path, read)
	return src, err
}

func (l *dirSourceLoader) readModuleDir(root *os.Root, name string, budget *moduleScanBudget) []fs.DirEntry {
	if budget.entries == 0 {
		return nil
	}
	target, info, err := l.resolve(root, name, false)
	if err != nil || !info.IsDir() {
		return nil
	}
	dir, err := root.Open(target)
	if err != nil {
		return nil
	}
	defer dir.Close()
	if st, err := dir.Stat(); err != nil || !os.SameFile(info, st) {
		return nil
	}
	entries, err := dir.ReadDir(budget.entries)
	budget.entries -= len(entries)
	if err != nil {
		return nil
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return entries
}

func (l *dirSourceLoader) listPackages(root *os.Root, budget *moduleScanBudget, accept func(string) bool) ([]string, bool) {
	seen := make(map[string]struct{})
	var names []string
	done := func() bool {
		return len(names) >= maxScannedModuleNames || len(seen) >= maxModuleCandidates || budget.exhausted()
	}
	add := func(dir, scope string, entry fs.DirEntry) {
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			return
		}
		kind := entry.Type()
		if kind&(os.ModeSymlink|fs.ModeIrregular) != 0 {
			_, info, err := l.resolve(root, filepath.Join(dir, name), false)
			// A confined directory link can have an explicitly allowed
			// entry even when the directory itself cannot be listed.
			// Only classify it here. accept probes the guarded file.
			if err != nil && (info == nil || !info.IsDir() || !errors.Is(err, pathguard.ErrPathGuardDenied)) {
				return
			}
			kind = info.Mode()
		}
		if !kind.IsDir() {
			if !kind.IsRegular() || name == "package.json" {
				return
			}
			switch ext := filepath.Ext(name); ext {
			case ".js", ".cjs", ".json":
				// The resolver rejects .mjs and .node before adding extensions.
				stem := strings.TrimSuffix(name, ext)
				if inner := strings.ToLower(filepath.Ext(stem)); inner != ".mjs" && inner != ".node" {
					name = stem
				}
			default:
				return
			}
		}
		// Only the resolver knows which layout and extension win. In
		// particular, a protected root file may have a readable shadow.
		spec := scope + name
		if _, dup := seen[spec]; dup {
			return
		}
		seen[spec] = struct{}{}
		if accept(spec) {
			names = append(names, spec)
		}
	}

	for _, container := range []string{".", "node_modules"} {
		if done() {
			break
		}
		entries := l.readModuleDir(root, container, budget)
		if container == "." && len(entries) == 0 {
			break
		}
		for _, entry := range entries {
			if done() {
				break
			}
			name := entry.Name()
			if name == "node_modules" {
				continue
			}
			if strings.HasPrefix(name, "@") {
				dir := filepath.Join(container, name)
				for _, child := range l.readModuleDir(root, dir, budget) {
					if done() {
						break
					}
					add(dir, name+"/", child)
				}
				continue
			}
			add(container, "", entry)
		}
	}
	// A scan handle can outlive a rename. Don't publish a replaced mount.
	if l.currentRoot() == nil {
		return nil, false
	}
	slices.Sort(names)
	return names, true
}

// ModuleMount pins the canonical directory and its identity across VM builds.
// Each read or scan, including cache hits, checks the canonical path again.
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
	guard *pathguard.ModuleReadGuard
}

func (l *dirSourceLoader) Load(virtualPath string) ([]byte, error) {
	src, _, err := l.LoadSourceWithOrigin(virtualPath)
	return src, err
}

// DirSourceLoader owns a read-only CommonJS mount. The caller must close it.
type DirSourceLoader interface {
	mode.SourceLoader
	io.Closer
}

// NewDirSourceLoader confines reads to dir and implements mode.PackageLister.
// Virtual IDs and errors omit host OS paths. Links cannot escape dir.
func NewDirSourceLoader(dir string) (DirSourceLoader, error) {
	return NewGuardedDirSourceLoader(dir, pathguard.PathGuardConfig{})
}

// NewGuardedDirSourceLoader treats the explicitly mounted directory as its
// own read boundary, independently of the current window's mutable cwd.
func NewGuardedDirSourceLoader(dir string, cfg pathguard.PathGuardConfig) (DirSourceLoader, error) {
	mount, err := NewModuleMount(dir)
	if err != nil {
		return nil, err
	}
	loader, err := mount.newLoader(nil, cfg)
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

// Loader borrows the mount with workspace-specific rules. Only the owner
// closes the mount, after all windows finish. A nil mount means no modules.
func (m *ModuleMount) Loader(workDirs []string, cfg pathguard.PathGuardConfig) (mode.SourceLoader, error) {
	if m == nil {
		return nil, nil
	}
	return m.newLoader(workDirs, cfg)
}

// ConfiguredRoot returns the cleaned absolute directory path configured for
// this mount without following symlinks.
func (m *ModuleMount) ConfiguredRoot() string {
	if m == nil {
		return ""
	}
	return m.configuredRoot
}

// RealRoot returns the symlink-resolved canonical directory path verified when
// opening this mount.
func (m *ModuleMount) RealRoot() string {
	if m == nil {
		return ""
	}
	return m.realRoot
}

// The root handle enforces confinement independently of the rule matcher.
// For mounts outside all workspaces, match relative to the mount.
func (m *ModuleMount) newLoader(workDirs []string, cfg pathguard.PathGuardConfig) (DirSourceLoader, error) {
	if m.closed.Load() {
		return nil, fs.ErrClosed
	}
	guard, err := pathguard.NewModuleReadGuard(workDirs, m.realRoot, cfg)
	if err != nil {
		return nil, err
	}
	return &dirSourceLoader{ModuleMount: m, guard: guard}, nil
}

// NewDirModuleRegistry mounts a host local directory as a read-only virtual
// CommonJS module registry. Scripts can only require modules inside dir;
// host OS paths are never exposed in virtual IDs or errors, and symlinks
// escaping dir are strictly rejected. Call the returned cleanup after the
// last user of the registry has stopped.
func NewDirModuleRegistry(dir string) (*mode.StaticRegistry, func() error, error) {
	loader, err := NewDirSourceLoader(dir)
	if err != nil {
		return nil, nil, err
	}
	return mode.NewStaticRegistry(loader), loader.Close, nil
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
	return l.load(root, virtualPath, moduleRead{})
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

func (l *dirSourceLoader) load(root *os.Root, virtualPath string, read moduleRead) ([]byte, string, error) {
	rel := strings.TrimPrefix(virtualPath, "/")
	if !fs.ValidPath(rel) || !filepath.IsLocal(rel) || strings.ContainsAny(rel, "\\:\x00") {
		return nil, "", fmt.Errorf("%w: %q", mode.ErrInvalidSpecifier, virtualPath)
	}
	candidates := []string{rel}
	if trimmed, ok := strings.CutPrefix(rel, "node_modules/"); ok && trimmed != "" {
		candidates = append(candidates, trimmed)
	}
	for _, name := range candidates {
		target, info, err := l.resolve(root, name, read.manifest != nil)
		if errors.Is(err, errScriptManifest) {
			return nil, "", err
		}
		if errors.Is(err, mode.ErrModuleNotFound) {
			continue
		}
		if err != nil {
			return nil, "", deniedModuleRead(virtualPath)
		}
		if !info.Mode().IsRegular() {
			continue
		}
		src, err := readModuleFile(root, target, info, virtualPath, read)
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
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ENAMETOOLONG) {
		return true
	}
	// NTFS also reports ERROR_INVALID_NAME for a component over 255 UTF-16 units.
	const invalidName = syscall.Errno(123)
	return runtime.GOOS == "windows" && errors.Is(err, invalidName) && len(utf16.Encode([]rune(filepath.Base(name)))) > 255
}

// resolve walks link targets through the same handle used to read the file.
// Cleaning a target such as "link/../file" up front would skip the link and
// could change both the protected path and the source identity.
func (l *dirSourceLoader) resolve(root *os.Root, name string, manifest bool) (string, os.FileInfo, error) {
	var hops []string
	var nonJSONFile bool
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
		// Only file aliases matter. A directory link may have any name, but
		// every file name in a manifest chain must identify JSON. Even an
		// extensionless file can be a CommonJS entry via exports.
		if manifest && info.Mode().IsRegular() && !strings.EqualFold(filepath.Ext(path), ".json") {
			nonJSONFile = true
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
	if err == nil && nonJSONFile {
		err = errScriptManifest
	}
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
	return fmt.Errorf("%w: %q", mode.ErrModuleAccessDenied, virtualPath)
}

func readModuleFile(root *os.Root, target string, info os.FileInfo, virtualPath string, read moduleRead) ([]byte, error) {
	if info.Size() > int64(maxModuleFileBytes) {
		return nil, fmt.Errorf("%w: module file %q exceeds maximum allowed file size", mode.ErrModuleLimitExceeded, virtualPath)
	}
	unverified := func() error {
		if read.entryOnly || read.manifest != nil {
			return errProbeChanged
		}
		return deniedModuleRead(virtualPath)
	}
	f, err := root.Open(target)
	if err != nil {
		return nil, unverified()
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !os.SameFile(info, st) {
		return nil, unverified()
	}
	if read.entryOnly {
		return nil, nil
	}
	limit := int64(maxModuleFileBytes) + 1
	scan := read.manifest
	if scan != nil {
		if st.Size() > scan.manifestBytes {
			return nil, mode.ErrModuleLimitExceeded
		}
		limit = scan.manifestBytes
	}
	data, err := io.ReadAll(io.LimitReader(f, limit))
	if scan != nil {
		scan.manifestBytes -= int64(len(data))
		// Don't accept a valid JSON prefix if the file grew past our budget.
		if scan.manifestBytes == 0 {
			if end, err := f.Stat(); err != nil || end.Size() != int64(len(data)) {
				return nil, mode.ErrModuleLimitExceeded
			}
		}
	}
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
