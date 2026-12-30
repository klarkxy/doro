package window

import (
	"slices"

	"github.com/klarkxy/doro/internal/catalog"
	"github.com/klarkxy/doro/internal/subagent"
	"github.com/klarkxy/doro/mode"
)

// Both standalone and deferred windows wrap the host registry. Snapshot its
// public candidates once per VM off the JS loop so session.status() cannot
// accidentally enumerate private natives or rescan a package directory.
type windowCatalog struct {
	entries  []mode.ModuleInfo
	registry mode.ModuleRegistry
	redact   func(string) string
	native   []string
}

func newWindowCatalog(opts mode.Options) windowCatalog {
	entries := slices.DeleteFunc(mode.ModuleCandidates(opts.Modules), func(info mode.ModuleInfo) bool {
		return info.Name == internalWindowModuleName || info.Name == internalWindowDoroModuleName ||
			!mode.VisibleModuleName(info.Name, opts.Redact)
	})
	catalog := windowCatalog{entries: entries, registry: opts.Modules, redact: opts.Redact}
	for _, info := range entries {
		if info.Kind != "native" || info.Name == subagent.ModuleName {
			continue
		}
		if _, visible := mode.VisibleModuleID(info, opts.Redact); visible && mode.HasNative(opts.Modules, info.Name) {
			catalog.native = append(catalog.native, info.Name)
		}
	}
	return catalog
}

func (c windowCatalog) ListAvailable() []mode.ModuleInfo {
	return slices.Clone(c.entries)
}

// Delegate only unchanged lookups on the exact receiver. A wrapper that
// embeds this registry may impose its own native visibility rules.
func (o *windowOverlayRegistry) CatalogNativeSource(owner mode.ModuleRegistry, name string) mode.ModuleRegistry {
	if owner != o || name == o.name {
		return nil
	}
	return o.base
}

func (d *deferredWindowOverlayRegistry) CatalogNativeSource(owner mode.ModuleRegistry, name string) mode.ModuleRegistry {
	if owner != d || name == internalWindowModuleName || name == internalWindowDoroModuleName {
		return nil
	}
	return d.base
}

// DiscoverySnapshot builds a live, capability-scoped catalog.DiscoverySnapshot
// from the window's active registry, reflecting mount changes, resets, and
// cold wakes without touching the JS loop or scanning package directories.
func (w *Window) DiscoverySnapshot() *catalog.DiscoverySnapshot {
	if w == nil || w.Closed() {
		return nil
	}
	cat := w.inspectionCatalog()
	var installed []catalog.InstalledPackage
	if w.cfg.InstalledPackagesProvider != nil {
		installed = w.cfg.InstalledPackagesProvider()
	}
	hasSession := true
	return catalog.BuildDiscoverySnapshot(cat.registry, catalog.DiscoveryOptions{
		Redact:             cat.redact,
		InstalledPackages:  installed,
		HasSessionControls: &hasSession,
	})
}
