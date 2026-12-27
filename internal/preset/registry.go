package preset

import (
	"slices"

	"github.com/klarkxy/doro/mode"
)

// DefaultRegistry returns a new Registry pre-populated with doro's built-in presets.
//
// Important: registering a preset here only makes it selectable via `--preset <name>`.
// All CLI modes still start with zero active presets and zero modules until the user
// explicitly enables a preset.
func DefaultRegistry() *Registry {
	reg := NewRegistry()
	_ = reg.Register(NewCodingPreset())
	_ = reg.Register(NewReadOnlyPreset())
	return reg
}

// EnsureRegistry returns r.Registry if non-nil, or creates a new mode.StaticRegistry
// and stores it on r. Used when attaching dynamic modules (such as --mcp-server)
// onto a BuildResult alongside presets.
func (r *BuildResult) EnsureRegistry(loader mode.SourceLoader) *mode.StaticRegistry {
	if r.Registry == nil {
		r.Registry = mode.NewStaticRegistry(loader)
	}
	return r.Registry
}

// AddCleanup appends a cleanup callback to run when BuildResult.Close is called.
func (r *BuildResult) AddCleanup(fn func() error) {
	if r == nil || fn == nil {
		return
	}
	r.cleanups = append(r.cleanups, fn)
}

// PrependCleanup registers a resource acquired before the presets were built.
// Close runs callbacks in reverse order, so presets can use it during cleanup.
func (r *BuildResult) PrependCleanup(fn func() error) {
	if r == nil || fn == nil {
		return
	}
	r.cleanups = slices.Insert(r.cleanups, 0, fn)
}

// RefreshModules recomputes BuildResult.Modules from Registry.ListNative().
func (r *BuildResult) RefreshModules() {
	if r == nil {
		return
	}
	if r.Registry == nil {
		r.Modules = []string{}
		return
	}
	mods := r.Registry.ListNative()
	if mods == nil {
		mods = []string{}
	}
	r.Modules = mods
}
