package engine

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/klarkxy/doro/mode/internal/modules"
)

const (
	maxCatalogItems = 8192
	// Bound even providers dominated by duplicates or reserved records.
	maxCatalogScan = 4 * maxCatalogItems
)

// A zero-value catalog is the complete off-loop host view. A VM may have
// no foreground scope (e.g. a timer), but must still enforce its budget.
type catalogIndex struct {
	reg     modules.Registry
	items   []modules.Capability
	seen    map[string]struct{}
	scope   *evalScope
	scanned int
	bounded bool
	partial bool
}

// Capabilities enumerates host metadata off-loop without VM clipping.
func Capabilities(reg modules.Registry) []modules.Capability {
	c := catalogIndex{reg: reg}
	c.collect(func(name string) (*modules.NativeModule, bool) {
		return modules.LookupCatalogNative(reg, name)
	}, snapshotAvailableModules(reg))
	slices.SortFunc(c.items, func(a, b modules.Capability) int {
		return strings.Compare(a.ID, b.ID)
	})
	return c.items
}

func (m *moduleLoader) capabilities() catalogIndex {
	scope := m.rt.getScope(m.rt.loop.CurrentExecScope())
	c := catalogIndex{reg: m.reg, bounded: true, scope: scope}
	c.collect(m.catalogNative, m.availableInfos(scope))
	return c
}

func (s *evalScope) catalogCanceled() bool {
	return s != nil && s.aborted.Load()
}

// Keep the lexically first public description per (name, kind). A listed
// native may disappear while a package of the same name is still available.
func sortedModuleInfos(infos []modules.ModuleInfo) []modules.ModuleInfo {
	return sortedRegistryInfos(nil, infos)
}

// Only the off-loop snapshot of a custom listing may consult the source
// registry to distinguish verified manuals for the same virtual path.
func sortedRegistryInfos(reg modules.Registry, infos []modules.ModuleInfo) []modules.ModuleInfo {
	infos = slices.DeleteFunc(infos, func(info modules.ModuleInfo) bool {
		return info.Kind != "native" && info.Kind != "package"
	})
	compare := func(a, b modules.ModuleInfo) int {
		if a.Name != b.Name {
			return strings.Compare(a.Name, b.Name)
		}
		if a.Kind != b.Kind {
			return strings.Compare(a.Kind, b.Kind)
		}
		if a.Description != b.Description || a.Kind != "package" {
			return strings.Compare(a.Description, b.Description)
		}
		// Keep the whole documented entry, including its source identity.
		// Never graft one registration's manual onto another registration.
		switch {
		case a.Help == b.Help:
			return 0
		case a.Help == nil:
			return 1
		case b.Help == nil:
			return -1
		case a.Help.Detail == "" && b.Help.Detail != "":
			return 1
		case b.Help.Detail == "" && a.Help.Detail != "":
			return -1
		}
		if a.Help.Detail != b.Help.Detail {
			return strings.Compare(a.Help.Detail, b.Help.Detail)
		}
		// With identical manuals prefer a verified entry over static-only help.
		return strings.Compare(modules.HelpEntryID(b.Help), modules.HelpEntryID(a.Help))
	}
	slices.SortFunc(infos, compare)
	n := 0
	for i := 0; i < len(infos); {
		best := infos[i]
		j := i + 1
		if best.Kind == "package" && best.Help != nil {
			for j < len(infos) && compare(best, infos[j]) == 0 {
				j++
			}
			if j > i+1 {
				best = modules.SelectPackageHelp(reg, infos[i:j])
			}
		}
		for j < len(infos) && infos[j].Name == best.Name && infos[j].Kind == best.Kind {
			j++
		}
		infos[n] = best
		n++
		i = j
	}
	clear(infos[n:])
	return infos[:n]
}

// Resolve each sorted name once. A private native shadows a public package
// without becoming visible itself. The native candidate sorts first.
func resolveCatalogCandidate(infos []modules.ModuleInfo, i int, reg modules.Registry, lookup func(string) (*modules.NativeModule, bool)) (modules.ModuleInfo, *modules.NativeModule) {
	info := infos[i]
	if i > 0 && infos[i-1].Name == info.Name {
		return modules.ModuleInfo{}, nil
	}
	if mod, ok := lookup(info.Name); ok && mod != nil {
		if info.Kind == "native" {
			// Explicit public listings can hide or replace the native description.
			if _, listed := reg.(modules.AvailableLister); !listed {
				info.Description = mod.Description
			}
			return info, mod
		}
	} else {
		if i+1 < len(infos) && infos[i+1].Name == info.Name {
			info = infos[i+1]
		}
		if info.Kind == "package" {
			return info, nil
		}
	}
	return modules.ModuleInfo{}, nil
}

// A top-level require(name) may already resolve to a package even after a
// native registration. Loading a subpath or a nested dependency is different.
func (m *moduleLoader) resolvedPackage(name string) bool {
	entry := m.cache[m.resolvedIDs[resolveKey{spec: name}]]
	return entry != nil && entry.loaded && entry.native == nil
}

func (m *moduleLoader) catalogNative(name string) (*modules.NativeModule, bool) {
	if m.resolvedPackage(name) {
		return nil, false
	}
	if entry := m.cache["native:"+name]; entry != nil && entry.native != nil {
		// Reuse the registration that created this instance, including its
		// live Discover callback. Do not inspect mutable JavaScript exports.
		return entry.native, true
	}
	return modules.LookupCatalogNative(m.reg, name)
}

func jsStringLiteral(s string) string {
	raw, _ := json.Marshal(s)
	return string(raw)
}

// Call only when there is more work. Cancellation ends the request, while
// running out of room produces a usable page with explicit partial coverage.
func (c *catalogIndex) stop() bool {
	if c.scope.catalogCanceled() {
		return true
	}
	if c.bounded && (len(c.items) >= maxCatalogItems || c.scanned >= maxCatalogScan) {
		c.partial = true
		return true
	}
	c.scanned++
	return false
}

func (c *catalogIndex) add(module string, op modules.Operation) {
	if c.bounded && (len(op.Name)+len(module)+len(op.Source) > 384 || len(op.Status) > 64) {
		c.partial = true
		return
	}
	if (op.Name == "" && op.Source != "function") || op.Source == "" || strings.Contains(op.Source, ":") {
		return
	}
	if !utf8.ValidString(op.Name) || !utf8.ValidString(op.Source) {
		c.partial = true
		return
	}
	// The final field may itself contain colons. Only distinct public IDs
	// count against the item budget. The first declaration owns the detail.
	id := op.Source + ":" + module + ":" + op.Name
	if c.seen != nil {
		if _, exists := c.seen[id]; exists {
			return
		}
		c.seen[id] = struct{}{}
	}
	if c.bounded && (len(op.Summary) > modules.MaxSummaryBytes || len(op.Keywords) > 32) {
		c.partial = true
		op.Summary = trimToUTF8Bytes(op.Summary, modules.MaxSummaryBytes)
		op.Keywords = op.Keywords[:min(len(op.Keywords), 32)]
	}
	op.Keywords = slices.Clone(op.Keywords)
	if c.bounded {
		for i, k := range op.Keywords {
			if len(k) > 128 {
				c.partial = true
				op.Keywords[i] = trimToUTF8Bytes(k, 128)
			}
		}
	}
	if op.Status == "" {
		op.Status = "registered"
	}
	c.items = append(c.items, modules.Capability{ID: id, Module: module, Operation: op})
}

func (c *catalogIndex) collect(lookup func(string) (*modules.NativeModule, bool), visible []modules.ModuleInfo) {
	if c.scope.catalogCanceled() {
		return
	}
	c.seen = make(map[string]struct{})
	for _, name := range defaultWindowBuiltins {
		c.add("", modules.Operation{Source: "builtin", Name: name, Status: "available"})
	}
	for i, candidate := range visible {
		if c.stop() {
			return
		}
		name := candidate.Name
		if (c.bounded && len(name) > 384) || !utf8.ValidString(name) || strings.Contains(name, ":") || !modules.ValidCatalogName(name) {
			c.partial = true
			continue
		}
		info, mod := resolveCatalogCandidate(visible, i, c.reg, lookup)
		if info.Kind == "" {
			continue
		}
		if mod == nil {
			c.partial = c.partial || modules.DescriptionClipped(info)
			c.add(name, modules.Operation{Source: "package", Name: name, Summary: info.Description, Status: "snapshot"})
			continue
		}
		c.add(name, modules.Operation{Source: "module", Name: name, Summary: info.Description})
		if c.bounded && len(mod.Exports) > maxCatalogItems {
			c.partial = true
		} else if len(mod.Exports) > 0 {
			if c.stop() {
				return
			}
			for _, member := range slices.Sorted(maps.Keys(mod.Exports)) {
				if c.stop() {
					return
				}
				c.addMember(name, member, mod.Exports[member])
			}
		}
		if mod.Discover != nil {
			if c.stop() {
				return
			}
			for _, op := range mod.Discover() {
				if c.stop() {
					return
				}
				switch op.Source {
				case "builtin", "function", "module", "package":
					continue // reserved for actual exports
				}
				c.add(name, op)
			}
		}
	}
}

func (c *catalogIndex) addMember(name, member string, v any) {
	if c.bounded && len(member) > 384 {
		c.partial = true
		return
	}
	fn := hostFunction(v)
	if fn == nil {
		return
	}
	await := "await "
	if fn.IsSync() {
		await = ""
	}
	c.add(name, modules.Operation{
		Source: "function", Name: member, Summary: fn.Description(),
		Detail: fmt.Sprintf("%srequire(%s)[%s](...args)", await, jsStringLiteral(name), jsStringLiteral(member)),
	})
}
