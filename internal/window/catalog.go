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
		if info.Kind == "native" {
			if mod, ok := opts.Modules.LookupNative(info.Name); ok && mod != nil {
				catalog.native = append(catalog.native, info.Name)
			}
		}
	}
	return catalog
}

func (c windowCatalog) ListAvailable() []mode.ModuleInfo {
	return slices.Clone(c.entries)
}
