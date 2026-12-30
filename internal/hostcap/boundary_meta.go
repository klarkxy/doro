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
	CompatLegacyFS       bool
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
		CompatLegacyFS:       in.CompatLegacyFS,
		HasSourceLoader:      in.HasSourceLoader,
		ModulesDirConfigured: in.ModulesDirConfigured,
		ModulesDirReal:       in.ModulesDirReal,
	}
}

type boundaryMetaEntry struct {
	meta  BoundaryMetadata
	state *WindowState
}

var boundaryMetaStore sync.Map // map[mode.ModuleRegistry]boundaryMetaEntry

func isComparableRegistry(reg mode.ModuleRegistry) bool {
	if reg == nil {
		return false
	}
	t := reflect.TypeOf(reg)
	return t != nil && t.Comparable()
}

func registerBoundaryMetadata(meta BoundaryMetadata, state *WindowState, regs ...mode.ModuleRegistry) func() error {
	entry := boundaryMetaEntry{
		meta:  cloneBoundaryMetadata(meta),
		state: state,
	}
	var keys []mode.ModuleRegistry
	for _, r := range regs {
		if !isComparableRegistry(r) || slices.Contains(keys, r) {
			continue
		}
		boundaryMetaStore.Store(r, entry)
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
		if optProvider, ok := cur.(interface {
			HostCapBoundaryOptional() (BoundaryMetadata, bool)
		}); ok {
			if meta, found := optProvider.HostCapBoundaryOptional(); found {
				return cloneBoundaryMetadata(meta), true
			}
			return BoundaryMetadata{}, false
		}
		if isComparableRegistry(cur) {
			if raw, ok := boundaryMetaStore.Load(cur); ok {
				if entry, ok := raw.(boundaryMetaEntry); ok {
					return cloneBoundaryMetadata(entry.meta), true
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

// WindowStateForRegistry resolves the base *WindowState associated with reg
// (used by standalone/print-mode windows without BindWindow) without wrapping
// *mode.StaticRegistry in an overlay type.
func WindowStateForRegistry(reg mode.ModuleRegistry) *WindowState {
	cur := reg
	for range 16 {
		if cur == nil {
			return nil
		}
		if provider, ok := cur.(interface{ HostWindowState() *WindowState }); ok {
			if ws := provider.HostWindowState(); ws != nil {
				return ws
			}
		}
		if isComparableRegistry(cur) {
			if raw, ok := boundaryMetaStore.Load(cur); ok {
				if entry, ok := raw.(boundaryMetaEntry); ok && entry.state != nil {
					return entry.state
				}
			}
		}
		unwrapper, ok := cur.(interface{ UnwrapModuleSources() mode.ModuleRegistry })
		if !ok {
			return nil
		}
		next := unwrapper.UnwrapModuleSources()
		if next == nil || next == cur {
			return nil
		}
		cur = next
	}
	return nil
}
