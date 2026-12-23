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
	Name    string
	Exports map[string]any
}

// Registry defines the controlled CommonJS module boundary consumed by the engine.
type Registry interface {
	LookupNative(name string) (*NativeModule, bool)
	LoadSource(virtualPath string) ([]byte, error)
	ListNative() []string
}

// StaticRegistry is a concurrency-safe in-memory Registry implementation.
// It never touches the host OS filesystem unless a caller explicitly supplies a SourceLoader.
// Importantly, LoadSource never holds StaticRegistry's mutex while invoking an external SourceLoader,
// so a blocking loader in one session cannot stall another session.
type StaticRegistry struct {
	mu      sync.RWMutex
	native  map[string]map[string]any
	sources map[string][]byte
	loader  SourceLoader
}

// NewStaticRegistry creates an empty StaticRegistry with an optional virtual SourceLoader.
func NewStaticRegistry(loader SourceLoader) *StaticRegistry {
	return &StaticRegistry{
		native:  make(map[string]map[string]any),
		sources: make(map[string][]byte),
		loader:  loader,
	}
}

// RegisterNative registers or replaces a host-provided native module by name.
func (r *StaticRegistry) RegisterNative(name string, exports map[string]any) error {
	name = strings.TrimSpace(name)
	if !isValidRegisteredName(name) {
		return fmt.Errorf("%w: %q", ErrInvalidModuleName, name)
	}
	copied := make(map[string]any, len(exports))
	maps.Copy(copied, exports)

	r.mu.Lock()
	r.native[name] = copied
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
	copied := make(map[string]any, len(exports))
	maps.Copy(copied, exports)
	r.mu.RUnlock()

	return &NativeModule{
		Name:    name,
		Exports: copied,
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
		strings.Contains(name, `\`) || strings.ContainsRune(name, '\x00') || hasDrivePrefix(name) {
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
