package engine

import (
	"slices"
	"strings"

	"github.com/klarkxy/doro/mode/internal/modules"
)

type discoveryRange struct {
	module string
	first  int
}

// Resolve against the same public scope as search. Static natives are live,
// whereas a wrapper's startup list is authoritative even for a known ID.
// Neither path needs a package rescan or an export enumeration.
func (m *moduleLoader) catalogModule(name string) (modules.ModuleInfo, *modules.NativeModule, bool) {
	info, mod := m.visibleModule(name)
	return info, mod, info.Kind != ""
}

// Look up a capability without building a potentially incomplete global
// index. Split only twice because the final, opaque name can contain colons.
func (m *moduleLoader) lookupCapability(scope *evalScope, id string) (modules.Capability, bool) {
	source, tail, _ := strings.Cut(id, ":")
	name, member, ok := strings.Cut(tail, ":")
	if !ok || source == "" || scope.catalogCanceled() {
		return modules.Capability{}, false
	}
	if source == "builtin" {
		if name != "" || !slices.Contains(defaultWindowBuiltins, member) {
			return modules.Capability{}, false
		}
		return modules.Capability{ID: id, Operation: modules.Operation{Source: source, Name: member, Status: "available"}}, true
	}
	info, mod, ok := m.catalogModule(name)
	if !ok || scope.catalogCanceled() {
		return modules.Capability{}, false
	}

	// Reuse the VM's validation, clipping, and callable descriptions.
	c := catalogIndex{bounded: true, scope: scope}
	switch source {
	case "module":
		if mod != nil {
			c.add(name, modules.Operation{Source: "module", Name: name, Summary: info.Description})
		}
	case "package":
		if mod == nil {
			op := modules.Operation{Source: "package", Name: name, Summary: info.Description, Status: "snapshot"}
			if info.Help != nil {
				op.Detail = trimToUTF8Bytes(info.Help.Detail, maxHelpBytes)
			}
			c.add(name, op)
		}
	case "function":
		if mod != nil {
			value := mod.Exports[member]
			c.addMember(name, member, value)
			// Keep long usage notes out of search. Read the selected export
			// from this same visible registration, including loaded instances.
			if fn := hostFunction(value); len(c.items) == 1 && fn != nil && fn.detail != "" {
				c.items[0].Detail += "\n" + trimToUTF8Bytes(fn.detail, maxHelpBytes)
			}
		}
	default:
		if mod == nil || mod.Discover == nil {
			return modules.Capability{}, false
		}
		ops := mod.Discover()
		// Check the first range and, for a deep continuation, the range
		// search just visited. Revalidate source and name on the live snapshot.
		find := func(first int) {
			window := ops[first:]
			for _, op := range window[:min(len(window), maxCatalogScan)] {
				if scope.catalogCanceled() {
					return
				}
				if op.Source == source && op.Name == member {
					c.add(name, op)
					return
				}
			}
		}
		find(0)
		if hint := m.discoveryHint; len(c.items) == 0 && hint.module == name && hint.first < len(ops) && len(ops) > maxCatalogScan {
			find(max(hint.first, maxCatalogScan))
		}
	}
	if len(c.items) == 1 && c.items[0].ID == id {
		return c.items[0], true
	}
	return modules.Capability{}, false
}
