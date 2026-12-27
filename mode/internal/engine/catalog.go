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

// Capabilities builds a host-side catalog. Inside a VM, use the same logic
// with the startup package list to avoid probing files on the event loop.
func Capabilities(reg modules.Registry) []modules.Capability {
	return catalog(reg, func(name string) (*modules.NativeModule, bool) {
		return modules.LookupCatalogNative(reg, name)
	}, snapshotAvailableModules(reg), nil)
}

func (m *moduleLoader) capabilities() []modules.Capability {
	scope := m.rt.getScope(m.rt.loop.CurrentExecScope())
	return catalog(m.reg, m.catalogNative, m.availableInfos(scope), scope)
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

func catalog(reg modules.Registry, lookup func(string) (*modules.NativeModule, bool), visible []modules.ModuleInfo, scope *evalScope) []modules.Capability {
	var out []modules.Capability
	// A host may expose many adapters. Bound synchronous VM work and signal
	// incomplete coverage explicitly rather than silently cutting the catalog.
	const maxItems = 8192
	partial := false
	stop := func() bool { return len(out) >= maxItems || scope.catalogCanceled() }
	add := func(module string, op modules.Operation) {
		if (op.Name == "" && op.Source != "function") || op.Source == "" || strings.Contains(op.Source, ":") {
			return
		}
		// Registered module names cannot contain ':'. Operation names may
		// contain dots, colons and slashes, so keep them in the last field.
		if len(op.Name)+len(module)+len(op.Source) > 384 || len(op.Status) > 64 || !utf8.ValidString(op.Name) || !utf8.ValidString(op.Source) {
			partial = true
			return
		}
		id := op.Source + ":" + module + ":" + op.Name
		if len(op.Summary) > modules.MaxSummaryBytes {
			partial = true
			op.Summary = trimToUTF8Bytes(op.Summary, modules.MaxSummaryBytes)
		}
		if len(op.Keywords) > 32 {
			partial = true
		}
		op.Keywords = slices.Clone(op.Keywords[:min(len(op.Keywords), 32)])
		for i, k := range op.Keywords {
			if len(k) > 128 {
				partial = true
				op.Keywords[i] = trimToUTF8Bytes(k, 128)
			}
		}
		if op.Status == "" {
			op.Status = "registered"
		}
		out = append(out, modules.Capability{ID: id, Module: module, Operation: op})
	}
	for _, name := range defaultWindowBuiltins {
		add("", modules.Operation{Source: "builtin", Name: name, Status: "available"})
	}
	for i, candidate := range visible {
		if stop() {
			partial = true
			break
		}
		name := candidate.Name
		if len(name) > 384 || !utf8.ValidString(name) || strings.Contains(name, ":") || !modules.ValidCatalogName(name) {
			partial = true
			continue
		}
		info, mod := resolveCatalogCandidate(visible, i, reg, lookup)
		if info.Kind == "" {
			continue
		}
		if mod == nil {
			partial = partial || modules.DescriptionClipped(info)
			add(name, modules.Operation{Source: "package", Name: name, Summary: info.Description, Status: "snapshot"})
			continue
		}
		add(name, modules.Operation{Source: "module", Name: name, Summary: info.Description})
		if len(mod.Exports) > maxItems || stop() {
			partial = true
			continue
		}
		members := slices.Sorted(maps.Keys(mod.Exports))
		for _, member := range members {
			if stop() {
				partial = true
				break
			}
			if len(member) > 384 {
				partial = true
				continue
			}
			fn := hostFunction(mod.Exports[member])
			if fn == nil {
				continue
			}
			await := "await "
			if fn.IsSync() {
				await = ""
			}
			add(name, modules.Operation{
				Source: "function", Name: member, Summary: fn.Description(),
				Detail: fmt.Sprintf("%srequire(%s)[%s](...args)", await, jsStringLiteral(name), jsStringLiteral(member)),
			})
		}
		if mod.Discover != nil && !stop() {
			ops := mod.Discover()
			// Reject an oversize provider atomically: an unstable enumeration
			// order must not change which operations survive a page boundary.
			if len(ops) > maxItems-len(out) {
				partial = true
				continue
			}
			for _, op := range ops {
				if stop() {
					partial = true
					break
				}
				switch op.Source {
				case "builtin", "function", "module", "package":
					continue // reserved for the actual exports above
				}
				add(name, op)
			}
		}
	}
	if partial {
		add("", modules.Operation{Source: "index", Name: "catalog", Status: "incomplete", Summary: "Host catalog limits reached. Inspect a specific module with help(name)."})
	}
	slices.SortFunc(out, func(a, b modules.Capability) int {
		return strings.Compare(a.ID, b.ID)
	})
	return slices.CompactFunc(out, func(a, b modules.Capability) bool { return a.ID == b.ID })
}
