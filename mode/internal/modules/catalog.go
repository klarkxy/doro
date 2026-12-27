package modules

// Operation is descriptive metadata, never an executable handle or a grant.
// Native adapters must publish only public information visible in this registry.
// Summary is compact. Detail (usage, constraints, schemas) is for on-demand help.
type Operation struct {
	Source   string
	Name     string
	Summary  string
	Keywords []string
	Detail   string
	Status   string
	// Priority orders equally relevant search hits, highest first.
	// A higher value does not grant permission or override an exact match.
	Priority int
	// FormatSummary, if non-nil, renders Summary after applying the caller's
	// redactor to raw provider text before whitespace folding or clipping.
	// The boolean reports whether oversized raw text had to be omitted.
	FormatSummary func(redact func(string) string) (string, bool) `json:"-"`
	// FormatDetail, if non-nil, renders Detail after applying the caller's
	// redactor to raw structured metadata before escaping or JSON encoding.
	FormatDetail func(redact func(string) string) string `json:"-"`
}

// Capability identifies a single operation in a specific visible module.
// IDs are opaque keys for help, not paths or names to pass to require.
type Capability struct {
	ID     string
	Module string
	Operation
}

// FitsWindowLimits checks only the identity and status byte limits shared
// by search and help(id). Visibility, redaction and execution policy are
// separate checks. Host metadata can retain operations beyond these limits.
func (c Capability) FitsWindowLimits() bool {
	return len(c.Source)+len(c.Module)+len(c.Name) <= 384 && len(c.Status) <= 64
}

// NativeCatalogCount detects additions because StaticRegistry only supports
// registering and replacing native modules. Replacements keep the same name.
func NativeCatalogCount(r *StaticRegistry) int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.native)
}

// NativeCatalogInfo takes a lightweight snapshot without copying exports
// or consulting a SourceLoader. canceled must only check the execution flag.
func NativeCatalogInfo(r *StaticRegistry, canceled func() bool) []ModuleInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]ModuleInfo, 0, len(r.native))
	for name, mod := range r.native {
		if canceled() {
			return nil
		}
		// Do not hash a potentially oversized name again on the VM loop.
		out = append(out, ModuleInfo{Name: name, Kind: "native", Description: mod.Description})
	}
	return out
}

// Only an explicit, per-name delegation can skip an overlay's LookupNative.
// UnwrapModuleSources says nothing about native visibility. Pass the current
// registry so a promoted method can decline on behalf of an outer wrapper.
func catalogNativeSource(reg Registry, name string) Registry {
	current := reg
	// A cycle or an unusually deep chain falls back to normal host lookup.
	for range 16 {
		overlay, ok := current.(interface {
			CatalogNativeSource(Registry, string) Registry
		})
		if !ok {
			return current
		}
		base := overlay.CatalogNativeSource(current, name)
		if base == nil {
			return current
		}
		current = base
	}
	return reg
}

// LookupCatalogNative borrows a registration for read-only inspection.
// RegisterModule clones the exports once and never mutates that map. This
// lets the VM check len(Exports) before doing any work proportional to it.
// Wrappers must retain their own lookup and visibility rules.
func LookupCatalogNative(reg Registry, name string) (*NativeModule, bool) {
	reg = catalogNativeSource(reg, name)
	if r, ok := reg.(*StaticRegistry); ok && r != nil {
		r.mu.RLock()
		m, exists := r.native[name]
		r.mu.RUnlock()
		if !exists {
			return nil, false
		}
		return &m, true
	}
	if reg == nil {
		return nil, false
	}
	return reg.LookupNative(name)
}
