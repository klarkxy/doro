package hostcap

import (
	"context"
	"slices"

	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/mode"
)

// BoundaryMetadata captures the effective capability and workspace guardrail
// configuration compiled into a hostcap.Build registry so embedders supplying
// BuildResult.Registry without duplicating HostCaps/ConfineWorkDir/Guardrails
// still derive isolated archive boundaries accurately.
type BoundaryMetadata struct {
	Caps            HostCaps
	WorkDirs        []string
	ConfineWorkDir  bool
	Guardrails      pathguard.PathGuardConfig
	RunMode         bool
	HasSourceLoader bool
}

func cloneBoundaryMetadata(in BoundaryMetadata) BoundaryMetadata {
	return BoundaryMetadata{
		Caps:           in.Caps.Normalize(),
		WorkDirs:       slices.Clone(in.WorkDirs),
		ConfineWorkDir: in.ConfineWorkDir,
		Guardrails: pathguard.PathGuardConfig{
			ProtectedPaths:      slices.Clone(in.Guardrails.ProtectedPaths),
			ProtectedWritePaths: slices.Clone(in.Guardrails.ProtectedWritePaths),
			AllowedPaths:        slices.Clone(in.Guardrails.AllowedPaths),
			HomeDir:             in.Guardrails.HomeDir,
			UserConfigDir:       in.Guardrails.UserConfigDir,
		},
		RunMode:         in.RunMode,
		HasSourceLoader: in.HasSourceLoader,
	}
}

// boundaryRegistry transparently wraps a hostcap-built ModuleRegistry while
// exposing its compiled BoundaryMetadata to archive-scope resolvers.
type boundaryRegistry struct {
	base mode.ModuleRegistry
	meta BoundaryMetadata
}

func wrapBoundaryRegistry(base mode.ModuleRegistry, meta BoundaryMetadata) mode.ModuleRegistry {
	if base == nil {
		return nil
	}
	return &boundaryRegistry{
		base: base,
		meta: cloneBoundaryMetadata(meta),
	}
}

// HostCapBoundary returns a defensive copy of the compiled hostcap boundary metadata.
func (r *boundaryRegistry) HostCapBoundary() BoundaryMetadata {
	return cloneBoundaryMetadata(r.meta)
}

func (r *boundaryRegistry) LookupNative(name string) (*mode.NativeModule, bool) {
	if r.base == nil {
		return nil, false
	}
	return r.base.LookupNative(name)
}

func (r *boundaryRegistry) CatalogNativeSource(owner mode.ModuleRegistry, name string) mode.ModuleRegistry {
	if owner != r {
		return nil
	}
	return r.base
}

func (r *boundaryRegistry) UnwrapModuleSources() mode.ModuleRegistry {
	return r.base
}

func (r *boundaryRegistry) LoadSourceWithOrigin(virtualPath string) ([]byte, string, error) {
	return mode.LoadSourceWithOrigin(r.base, virtualPath)
}

func (r *boundaryRegistry) LoadSource(virtualPath string) ([]byte, error) {
	if r.base == nil {
		return nil, mode.ErrModuleNotFound
	}
	return r.base.LoadSource(virtualPath)
}

func (r *boundaryRegistry) ListNative() []string {
	if r.base == nil {
		return nil
	}
	return r.base.ListNative()
}

func (r *boundaryRegistry) ListAvailable() []mode.ModuleInfo {
	return mode.ModuleCandidates(r.base)
}

func (r *boundaryRegistry) HostContextInitializer() func(context.Context) {
	if init, ok := r.base.(interface{ HostContextInitializer() func(context.Context) }); ok && init != nil {
		return init.HostContextInitializer()
	}
	return nil
}

func (r *boundaryRegistry) ListSourcePackages() []string {
	if sr, ok := r.base.(interface{ ListSourcePackages() []string }); ok && sr != nil {
		return sr.ListSourcePackages()
	}
	return nil
}
