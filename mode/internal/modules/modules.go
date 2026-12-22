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

var (
	// ErrModuleNotFound indicates that a requested module or virtual file is not registered.
	ErrModuleNotFound = errors.New("module not found")

	// ErrInvalidModuleName indicates an empty or malformed native module name.
	ErrInvalidModuleName = errors.New("invalid module name")
)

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
// Values in Exports must be plain Go values or functions (never goja types).
type NativeModule struct {
	Name    string
	Exports map[string]any
}

// Registry defines the controlled CommonJS module boundary consumed by the engine.
// Full CommonJS resolution, caching, and require.* helpers build on this interface in #19.
type Registry interface {
	LookupNative(name string) (*NativeModule, bool)
	LoadSource(virtualPath string) ([]byte, error)
	ListNative() []string
}

// StaticRegistry is a concurrency-safe in-memory Registry implementation.
// It never touches the host OS filesystem unless a caller explicitly supplies a SourceLoader.
type StaticRegistry struct {
	mu     sync.RWMutex
	native map[string]map[string]any
	loader SourceLoader
}

// NewStaticRegistry creates an empty StaticRegistry with an optional virtual SourceLoader.
func NewStaticRegistry(loader SourceLoader) *StaticRegistry {
	return &StaticRegistry{
		native: make(map[string]map[string]any),
		loader: loader,
	}
}

// RegisterNative registers or replaces a host-provided module by name.
func (r *StaticRegistry) RegisterNative(name string, exports map[string]any) error {
	name = strings.TrimSpace(name)
	if name == "" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "/") || strings.Contains(name, `\`) {
		return fmt.Errorf("%w: %q", ErrInvalidModuleName, name)
	}
	copied := make(map[string]any, len(exports))
	maps.Copy(copied, exports)

	r.mu.Lock()
	r.native[name] = copied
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

// LoadSource loads virtual CommonJS source bytes via the configured SourceLoader.
// If no SourceLoader is configured, it always returns ErrModuleNotFound.
func (r *StaticRegistry) LoadSource(virtualPath string) ([]byte, error) {
	if r == nil || r.loader == nil {
		return nil, ErrModuleNotFound
	}
	cleaned := ResolveVirtualPath("/", virtualPath)
	return r.loader.Load(cleaned)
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
