package hostcap

import (
	"reflect"
	"slices"
	"sync"

	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/mode"
)

// BoundaryMetadata captures the effective capability and workspace guardrail
// configuration compiled into a hostcap.Build registry so embedders supplying
// BuildResult.Registry without duplicating HostCaps/ConfineWorkDir/Guardrails
// still derive isolated archive boundaries accurately.
type BoundaryMetadata struct {
	Caps                 HostCaps
	WorkDirs             []string
	ConfineWorkDir       bool
	Guardrails           pathguard.PathGuardConfig
	RunMode              bool
	HasSourceLoader      bool
	ModulesDirConfigured string
	ModulesDirReal       string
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
		RunMode:              in.RunMode,
		HasSourceLoader:      in.HasSourceLoader,
		ModulesDirConfigured: in.ModulesDirConfigured,
		ModulesDirReal:       in.ModulesDirReal,
	}
}

var boundaryMetaStore sync.Map // map[mode.ModuleRegistry]BoundaryMetadata

func isComparableRegistry(reg mode.ModuleRegistry) bool {
	if reg == nil {
		return false
	}
	t := reflect.TypeOf(reg)
	return t != nil && t.Comparable()
}

func registerBoundaryMetadata(meta BoundaryMetadata, regs ...mode.ModuleRegistry) func() error {
	cp := cloneBoundaryMetadata(meta)
	var keys []mode.ModuleRegistry
	for _, r := range regs {
		if !isComparableRegistry(r) || slices.Contains(keys, r) {
			continue
		}
		boundaryMetaStore.Store(r, cp)
		keys = append(keys, r)
	}
	return func() error {
		for _, k := range keys {
			boundaryMetaStore.Delete(k)
		}
		return nil
	}
}

// BoundaryMetadataForRegistry returns the compiled BoundaryMetadata associated
// with reg (or any underlying registry reachable via UnwrapModuleSources) without
// requiring *mode.StaticRegistry to be wrapped in an overlay type.
func BoundaryMetadataForRegistry(reg mode.ModuleRegistry) (BoundaryMetadata, bool) {
	cur := reg
	for range 16 {
		if cur == nil {
			return BoundaryMetadata{}, false
		}
		if provider, ok := cur.(interface {
			HostCapBoundary() BoundaryMetadata
		}); ok {
			return cloneBoundaryMetadata(provider.HostCapBoundary()), true
		}
		if isComparableRegistry(cur) {
			if raw, ok := boundaryMetaStore.Load(cur); ok {
				if meta, ok := raw.(BoundaryMetadata); ok {
					return cloneBoundaryMetadata(meta), true
				}
			}
		}
		unwrapper, ok := cur.(interface{ UnwrapModuleSources() mode.ModuleRegistry })
		if !ok {
			return BoundaryMetadata{}, false
		}
		next := unwrapper.UnwrapModuleSources()
		if next == nil || next == cur {
			return BoundaryMetadata{}, false
		}
		cur = next
	}
	return BoundaryMetadata{}, false
}
