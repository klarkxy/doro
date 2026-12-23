package modules

import (
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"sync"
)

const (
	// DefaultMaxModuleDepth is the default maximum nested require() call depth per session.
	DefaultMaxModuleDepth = 64

	// DefaultMaxModules is the default maximum number of distinct modules loaded per session.
	DefaultMaxModules = 512

	// DefaultMaxTotalBytes is the default maximum total source bytes loaded across all modules in a session (32 MiB).
	DefaultMaxTotalBytes = 32 * 1024 * 1024
)

var (
	// ErrModuleNotFound indicates that a requested module or virtual file is not registered.
	ErrModuleNotFound = errors.New("module not found")

	// ErrInvalidModuleName indicates an empty or malformed registered module name.
	ErrInvalidModuleName = errors.New("invalid module name")

	// ErrInvalidSpecifier indicates a forbidden or malformed require() specifier
	// (such as host OS paths, drive letters, UNC paths, or package-escaping traversals).
	ErrInvalidSpecifier = errors.New("invalid module specifier")

	// ErrModuleLimitExceeded indicates that a module loading limit (depth, count, or total bytes) was exceeded.
	ErrModuleLimitExceeded = errors.New("module limit exceeded")

	// ErrUnsupportedFormat indicates an unsupported module format such as ESM (.mjs / "type":"module") or native addons (.node).
	ErrUnsupportedFormat = errors.New("unsupported module format")

	// ErrSubpathNotExported indicates that a package's package.json "exports" blocks the requested subpath or lacks a CommonJS entry.
	ErrSubpathNotExported = errors.New("package subpath is not exported for CommonJS")
)

// Limits bounds CommonJS module loading within a single session.
// Zero or negative values fall back to the corresponding DefaultMax* constant.
type Limits struct {
	MaxDepth      int
	MaxModules    int
	MaxTotalBytes int
}

// Normalize returns a copy of l with zero/negative fields replaced by defaults.
func (l Limits) Normalize() Limits {
	if l.MaxDepth <= 0 {
		l.MaxDepth = DefaultMaxModuleDepth
	}
	if l.MaxModules <= 0 {
		l.MaxModules = DefaultMaxModules
	}
	if l.MaxTotalBytes <= 0 {
		l.MaxTotalBytes = DefaultMaxTotalBytes
	}
	return l
}

// SourceLoader resolves virtual CommonJS source files without direct host filesystem access.
// Implementations must return ErrModuleNotFound when a virtual path does not exist.
type SourceLoader interface {
	Load(virtualPath string) ([]byte, error)
}

// SourceLoaderFunc adapts a function to the SourceLoader interface.
type SourceLoaderFunc func(virtualPath string) ([]byte, error)

// Load invokes f(virtualPath).
func (f SourceLoaderFunc) Load(virtualPath string) ([]byte, error) {
	return f(virtualPath)
}

// NativeModule describes a host-registered module with Go-typed exports.
// Values in Exports must be plain Go values or HostFuncs (never goja types).
type NativeModule struct {
	Name        string
	Description string
	Exports     map[string]any
}

// ModuleInfo describes a module exposed by a Registry for introspection
// (such as help() and require.available()). It never contains host OS paths.
type ModuleInfo struct {
	Name        string `json:"name"`
	Kind        string `json:"kind"` // "native" or "package"
	Description string `json:"description,omitempty"`
}

// Registry defines the controlled CommonJS module boundary consumed by the engine.
type Registry interface {
	LookupNative(name string) (*NativeModule, bool)
	LoadSource(virtualPath string) ([]byte, error)
	ListNative() []string
}

// AvailableLister is an optional Registry extension that reports all loadable
// native modules and virtual packages (without leaking host filesystem paths).
type AvailableLister interface {
	ListAvailable() []ModuleInfo
}

// PackageLister is an optional SourceLoader extension that advertises virtual
// package names loadable via require("<pkg>") without exposing host OS paths.
type PackageLister interface {
	ListPackages() []string
}

// StaticRegistry is a concurrency-safe in-memory Registry implementation.
// It never touches the host OS filesystem unless a caller explicitly supplies a SourceLoader.
// Importantly, LoadSource never holds StaticRegistry's mutex while invoking an external SourceLoader,
// so a blocking loader in one session cannot stall another session.
type StaticRegistry struct {
	mu         sync.RWMutex
	native     map[string]map[string]any
	nativeDesc map[string]string
	sources    map[string][]byte
	loader     SourceLoader
}

// NewStaticRegistry creates an empty StaticRegistry with an optional virtual SourceLoader.
func NewStaticRegistry(loader SourceLoader) *StaticRegistry {
	return &StaticRegistry{
		native:     make(map[string]map[string]any),
		nativeDesc: make(map[string]string),
		sources:    make(map[string][]byte),
		loader:     loader,
	}
}

// RegisterNative registers or replaces a host-provided native module by name.
func (r *StaticRegistry) RegisterNative(name string, exports map[string]any) error {
	return r.RegisterNativeWithDescription(name, "", exports)
}

// RegisterNativeWithDescription registers or replaces a host-provided native module
// along with a concise one-line description surfaced by help().
func (r *StaticRegistry) RegisterNativeWithDescription(name, description string, exports map[string]any) error {
	name = strings.TrimSpace(name)
	if !isValidRegisteredName(name) {
		return fmt.Errorf("%w: %q", ErrInvalidModuleName, name)
	}
	copied := make(map[string]any, len(exports))
	maps.Copy(copied, exports)

	r.mu.Lock()
	r.native[name] = copied
	if desc := strings.TrimSpace(description); desc != "" {
		r.nativeDesc[name] = desc
	} else {
		delete(r.nativeDesc, name)
	}
	r.mu.Unlock()
	return nil
}

// RegisterSource registers an in-memory virtual source file at virtualPath (e.g. "/node_modules/mod-a/index.js").
func (r *StaticRegistry) RegisterSource(virtualPath string, source []byte) error {
	cleaned, err := cleanRegisteredVirtualPath(virtualPath)
	if err != nil {
		return err
	}
	copied := make([]byte, len(source))
	copy(copied, source)

	r.mu.Lock()
	r.sources[cleaned] = copied
	r.mu.Unlock()
	return nil
}

// RegisterPackage registers a virtual CommonJS package under /node_modules/<pkgName>/
// with relative file paths (such as "package.json", "index.js", "lib/helper.js").
func (r *StaticRegistry) RegisterPackage(pkgName string, files map[string]string) error {
	pkgName = strings.TrimSpace(pkgName)
	if !isValidPackageName(pkgName) {
		return fmt.Errorf("%w: %q", ErrInvalidModuleName, pkgName)
	}
	pkgRoot := "/node_modules/" + pkgName

	prepared := make(map[string][]byte, len(files))
	for rel, content := range files {
		if strings.ContainsRune(rel, '\x00') || strings.Contains(rel, `\`) || hasDrivePrefix(rel) || strings.HasPrefix(rel, "/") {
			return fmt.Errorf("%w: invalid package file path %q", ErrInvalidSpecifier, rel)
		}
		joined, err := joinWithinRoot(pkgRoot, pkgRoot, rel)
		if err != nil || joined == pkgRoot {
			return fmt.Errorf("%w: package file %q escapes package %q", ErrInvalidSpecifier, rel, pkgName)
		}
		prepared[joined] = []byte(content)
	}

	r.mu.Lock()
	for p, b := range prepared {
		r.sources[p] = b
	}
	r.mu.Unlock()
	return nil
}

// LookupNative returns a shallow copy of the registered native module's exports.
func (r *StaticRegistry) LookupNative(name string) (*NativeModule, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	exports, ok := r.native[name]
	if !ok {
		r.mu.RUnlock()
		return nil, false
	}
	desc := r.nativeDesc[name]
	copied := make(map[string]any, len(exports))
	maps.Copy(copied, exports)
	r.mu.RUnlock()

	return &NativeModule{
		Name:        name,
		Description: desc,
		Exports:     copied,
	}, true
}

// LoadSource loads virtual CommonJS source bytes from registered in-memory sources
// or, on miss, via the configured SourceLoader WITHOUT holding StaticRegistry's lock.
func (r *StaticRegistry) LoadSource(virtualPath string) ([]byte, error) {
	if r == nil {
		return nil, ErrModuleNotFound
	}
	cleaned, err := cleanRegisteredVirtualPath(virtualPath)
	if err != nil {
		return nil, err
	}

	r.mu.RLock()
	if src, ok := r.sources[cleaned]; ok {
		copied := make([]byte, len(src))
		copy(copied, src)
		r.mu.RUnlock()
		return copied, nil
	}
	loader := r.loader
	r.mu.RUnlock()

	if loader == nil {
		return nil, ErrModuleNotFound
	}
	return loader.Load(cleaned)
}

// ListNative returns the sorted names of all registered native modules.
func (r *StaticRegistry) ListNative() []string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	names := make([]string, 0, len(r.native))
	for name := range r.native {
		names = append(names, name)
	}
	r.mu.RUnlock()
	slices.Sort(names)
	return names
}

// ListAvailable returns the sorted list of all loadable native modules and virtual
// packages registered in this registry (never exposing host OS filesystem paths).
// Note: PackageLister implementations should be non-blocking and in-memory.
func (r *StaticRegistry) ListAvailable() []ModuleInfo {
	if r == nil {
		return nil
	}
	seen := make(map[string]ModuleInfo)
	var candidatePkgs []string

	r.mu.RLock()
	for name := range r.native {
		seen[name] = ModuleInfo{
			Name:        name,
			Kind:        "native",
			Description: r.nativeDesc[name],
		}
	}
	pkgSet := make(map[string]struct{})
	for vp := range r.sources {
		if pkg, ok := virtualPackageNameFromPath(vp); ok {
			if _, exists := seen[pkg]; !exists {
				pkgSet[pkg] = struct{}{}
			}
		}
	}
	for pkg := range pkgSet {
		candidatePkgs = append(candidatePkgs, pkg)
	}
	loader := r.loader
	r.mu.RUnlock()

	// Verify each in-memory candidate package actually resolves via CommonJS rules
	// (avoiding advertising .txt-only, ESM-only, or broken-exports packages).
	for _, pkg := range candidatePkgs {
		if _, err := Resolve(r, "", "", pkg); err == nil {
			seen[pkg] = ModuleInfo{
				Name: pkg,
				Kind: "package",
			}
		}
	}

	if pl, ok := loader.(PackageLister); ok {
		for _, rawPkg := range pl.ListPackages() {
			pkg := strings.TrimSpace(rawPkg)
			if isValidPackageName(pkg) {
				if _, exists := seen[pkg]; !exists {
					seen[pkg] = ModuleInfo{
						Name: pkg,
						Kind: "package",
					}
				}
			}
		}
	}

	out := make([]ModuleInfo, 0, len(seen))
	for _, info := range seen {
		out = append(out, info)
	}
	slices.SortFunc(out, func(a, b ModuleInfo) int {
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

func virtualPackageNameFromPath(vp string) (string, bool) {
	const prefix = "/node_modules/"
	if !strings.HasPrefix(vp, prefix) {
		return "", false
	}
	rest := strings.TrimPrefix(vp, prefix)
	parts := strings.Split(rest, "/")
	if len(parts) == 1 {
		// Support single-file virtual modules like /node_modules/foo.js or /node_modules/foo.json.
		file := parts[0]
		for _, ext := range []string{".js", ".json"} {
			if strings.HasSuffix(file, ext) {
				pkg := strings.TrimSuffix(file, ext)
				return pkg, isValidPackageName(pkg)
			}
		}
		return "", false
	}
	if strings.HasPrefix(parts[0], "@") {
		if len(parts) == 2 {
			file := parts[1]
			for _, ext := range []string{".js", ".json"} {
				if strings.HasSuffix(file, ext) {
					pkg := parts[0] + "/" + strings.TrimSuffix(file, ext)
					return pkg, isValidPackageName(pkg)
				}
			}
			return "", false
		}
		pkg := parts[0] + "/" + parts[1]
		return pkg, isValidPackageName(pkg)
	}
	return parts[0], isValidPackageName(parts[0])
}

// ResolveVirtualPath resolves a CommonJS path in pure POSIX virtual space rooted at "/".
// It normalizes backslashes and clamps ".." segments at "/" so paths cannot escape the virtual root.
func ResolveVirtualPath(base, target string) string {
	target = strings.ReplaceAll(target, `\`, `/`)
	base = strings.ReplaceAll(base, `\`, `/`)
	if path.IsAbs(target) {
		return path.Clean(target)
	}
	if base == "" || base == "." {
		return path.Clean("/" + target)
	}
	return path.Clean("/" + path.Join(base, target))
}

func isValidRegisteredName(name string) bool {
	if name == "" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "/") ||
		strings.Contains(name, `\`) || strings.Contains(name, `:`) ||
		strings.ContainsRune(name, '\x00') || hasDrivePrefix(name) {
		return false
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func isValidPackageName(name string) bool {
	if !isValidRegisteredName(name) {
		return false
	}
	parts := strings.Split(name, "/")
	if strings.HasPrefix(name, "@") {
		return len(parts) == 2 && len(parts[0]) > 1 && len(parts[1]) > 0
	}
	return len(parts) == 1
}

func cleanRegisteredVirtualPath(p string) (string, error) {
	if p == "" || strings.ContainsRune(p, '\x00') || strings.Contains(p, `\`) || hasDrivePrefix(p) || strings.HasPrefix(p, "//") {
		return "", fmt.Errorf("%w: %q", ErrInvalidSpecifier, p)
	}
	// Reject any ".." segment escaping "/"
	rel := strings.TrimPrefix(p, "/")
	joined, err := joinWithinRoot("/", "/", rel)
	if err != nil || joined == "/" {
		return "", fmt.Errorf("%w: %q", ErrInvalidSpecifier, p)
	}
	return joined, nil
}
