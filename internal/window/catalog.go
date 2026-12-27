package window

import (
	"slices"

	"github.com/klarkxy/doro/mode"
)

// Both standalone and deferred windows wrap the host registry. Snapshot its
// public candidates once per VM off the JS loop so session.status() cannot
// accidentally enumerate private natives or rescan a package directory.
type windowCatalog struct {
	entries []mode.ModuleInfo
	native  []string
}

func newWindowCatalog(opts mode.Options) windowCatalog {
	entries := slices.DeleteFunc(mode.ModuleCandidates(opts.Modules), func(info mode.ModuleInfo) bool {
		return info.Name == internalWindowModuleName || info.Name == internalWindowDoroModuleName ||
			opts.Redact != nil && opts.Redact(info.Name) != info.Name
	})
	catalog := windowCatalog{entries: entries}
	for _, info := range entries {
		if info.Kind == "native" && mode.HasNative(opts.Modules, info.Name) {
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
