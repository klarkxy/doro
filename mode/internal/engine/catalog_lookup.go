package engine

import (
	"container/list"
	"slices"
	"strings"

	"github.com/MoeForge/moejs"
	"github.com/klarkxy/doro/mode/internal/modules"
)

// Remember only raw scan positions for the most recently returned deep IDs.
// A short last page or a repeated query must not invalidate a full segment.
type catalogHints struct {
	byID  map[string]*list.Element
	order list.List
}

type catalogHint struct {
	id    string
	first int
}

func (h *catalogHints) remember(id string, first int) {
	if h.byID == nil {
		h.byID = make(map[string]*list.Element)
	}
	hint := catalogHint{id, first}
	if old := h.byID[id]; old != nil {
		old.Value = hint
		h.order.MoveToBack(old)
		return
	}
	if len(h.byID) == maxCatalogItems {
		oldest := h.order.Remove(h.order.Front()).(catalogHint)
		delete(h.byID, oldest.id)
	}
	h.byID[id] = h.order.PushBack(hint)
}

// Resolve against the same public scope as search. Static natives are live,
// whereas a wrapper's startup list is authoritative even for a known ID.
// Neither path needs a package rescan or an export enumeration.
func (m *moduleLoader) catalogModule(name string) (modules.ModuleInfo, *modules.NativeModule, bool) {
	if !VisibleModuleName(name, m.rt.redact) {
		return modules.ModuleInfo{}, nil, false
	}
	if m.rt.getScope(m.rt.loop.CurrentExecScope()).catalogCanceled() {
		return modules.ModuleInfo{}, nil, false
	}
	infos := m.cachedAvailable
	_, static := m.reg.(*modules.StaticRegistry)
	if static {
		if mod, ok := m.catalogNative(name); ok && mod != nil {
			return modules.ModuleInfo{Name: name, Kind: "native", Description: mod.Description}, mod, true
		}
		infos = m.cachedPackages
	}
	i, found := slices.BinarySearchFunc(infos, name, func(info modules.ModuleInfo, key string) int {
		return strings.Compare(info.Name, key)
	})
	if !found {
		return modules.ModuleInfo{}, nil, false
	}
	if static {
		return infos[i], nil, true
	}
	info, mod, ok := resolveCatalogCandidate(infos, i, m.catalogNative)
	if ok && mod != nil && useNativeDescription(m.reg) {
		info.Description = mod.Description
	}
	return info, mod, ok
}

// VisibleCapabilityID validates public identity without loading a module,
// enumerating its exports or invoking a dynamic discovery callback.
func VisibleCapabilityID(module string, op modules.Operation, redact func(string) string) (string, bool) {
	if module != "" && !VisibleModuleName(module, redact) {
		return "", false
	}
	c := catalogIndex{bounded: true, redact: redact}
	item, ok := c.identify(module, op)
	return item.ID, ok
}

// VisibleModuleID checks only the public identity. Listing and resolving
// must not invoke a redactor on summaries, enumerate exports or load sources.
func VisibleModuleID(info modules.ModuleInfo, redact func(string) string) (string, bool) {
	if (info.Kind != "native" && info.Kind != "package") || !modules.ValidCatalogName(info.Name) {
		return "", false
	}
	c := catalogIndex{bounded: true, redact: redact}
	item, ok := c.identify(info.Name, c.moduleOperation(info))
	return item.ID, ok
}

const resolveHelp = "Return a visible top-level module ID for help(id) or null without loading the module."

// Local require functions share the window's top-level catalog. Neither
// relative resolution nor inspecting the source or its operations is needed.
func (m *moduleLoader) installResolve(vm *moejs.Runtime, require *moejs.Object, local bool) {
	rlm := vm.Realm()
	fn := makeHostFunc(rlm, "resolve", 1, func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		arg := moejs.Arg(args, 0)
		if !arg.IsString() {
			return moejs.Null(), nil
		}
		js := arg.AsString()
		raw, fits := fitJSString(js, maxQueryBytes)
		if !fits || hasLoneSurrogate(js, raw) {
			return moejs.Null(), nil
		}
		name := strings.TrimSpace(raw)
		info, _, visible := m.catalogModule(name)
		if !visible {
			return moejs.Null(), nil
		}
		// Apply the same combined ID length and redaction checks as search.
		id, ok := VisibleModuleID(info, m.rt.redact)
		if !ok {
			return moejs.Null(), nil
		}
		return strVal(id), nil
	})
	doc := hostDoc{
		Name: "require.resolve(name)", Description: resolveHelp, Sync: true, Builtin: true,
		Detail: "Uses the VM startup snapshot for packages. Does not probe files or return paths.",
	}
	if !local {
		m.rt.recordHostDoc(fn, doc)
	} else {
		m.rt.recordRequireDoc(fn, doc)
	}
	_ = defineDataProp(rlm, require, "resolve", objVal(fn), true, true, true)
}

// Look up a capability without building a potentially incomplete global
// index. Split only twice because the final, opaque name can contain colons.
func (m *moduleLoader) lookupCapability(scope *evalScope, id string) (modules.Capability, bool) {
	source, tail, _ := strings.Cut(id, ":")
	name, member, ok := strings.Cut(tail, ":")
	if !ok || source == "" || scope.catalogCanceled() {
		return modules.Capability{}, false
	}
	c := catalogIndex{bounded: true, scope: scope, redact: m.rt.redact}
	if source == "builtin" {
		summary, exists := defaultWindowBuiltins[member]
		if name != "" || !exists {
			return modules.Capability{}, false
		}
		return c.candidate("", modules.Operation{Source: source, Name: member, Summary: summary, Status: "available"})
	}
	info, mod, ok := m.catalogModule(name)
	if !ok || scope.catalogCanceled() {
		return modules.Capability{}, false
	}

	// Reuse the VM's validation, clipping, and callable descriptions.
	switch source {
	case "module", "package":
		op := c.moduleOperation(info)
		if op.Source == source && member == name {
			if mod == nil && info.Help != nil {
				op.Detail = m.rt.helpText(info.Help.Detail)
			}
			c.add(name, op)
		}
	case "function":
		if mod != nil {
			value := mod.Exports[member]
			c.addMember(name, member, value)
			// catalogModule selected the same registration as require().
			// Keep its usage notes with that export even after replacement.
			if fn := hostFunction(value); len(c.items) == 1 && fn != nil && fn.detail != "" {
				c.items[0].Detail += "\n" + m.rt.helpText(fn.detail)
			}
		}
	default:
		if mod == nil || mod.Discover == nil {
			return modules.Capability{}, false
		}
		ops := mod.Discover()
		// Check the first range and the range that returned this deep ID.
		// Revalidate both source and name on the current snapshot.
		find := func(first int) {
			window := ops[first:]
			for _, op := range window[:min(len(window), maxCatalogScan)] {
				if scope.catalogCanceled() {
					return
				}
				if op.Source == source && op.Name == member {
					c.add(name, op)
					if len(c.items) != 0 {
						detail := op.Detail
						if m.rt.redact != nil && op.FormatDetail != nil {
							detail = op.FormatDetail(m.rt.redact)
						}
						c.items[0].Detail = m.rt.helpText(detail)
						return
					}
				}
			}
		}
		find(0)
		if hint := m.discoveryHints.byID[id]; hint != nil && len(c.items) == 0 && len(ops) > maxCatalogScan {
			if first := hint.Value.(catalogHint).first; first < len(ops) {
				find(max(first, maxCatalogScan))
			}
		}
	}
	if len(c.items) == 1 && c.items[0].ID == id {
		return c.items[0], true
	}
	return modules.Capability{}, false
}

// Count every preceding export as a possible entry. Never call Discover on
// an error path. An unknown or excessive cost rules out a link, not help(fn).
func (m *moduleLoader) argumentTarget(module, member string, fn *HostFunc) (visible, listed bool) {
	// A custom registry may block even on LookupNative. Its snapshot
	// proves module visibility alone. Check the bound export separately.
	_, static := m.reg.(*modules.StaticRegistry)
	if !static {
		return slices.ContainsFunc(m.cachedAvailable, func(info modules.ModuleInfo) bool { return info.Name == module && info.Kind == "native" }), false
	}
	remaining := maxCatalogItems - len(defaultWindowBuiltins)
	for _, info := range m.availableInfos(m.rt.getScope(m.rt.loop.CurrentExecScope())) {
		remaining-- // module or package
		if info.Kind != "native" || (remaining <= 0 && info.Name != module) {
			continue
		}
		mod, ok := m.catalogNative(info.Name)
		if !ok || mod == nil {
			continue
		}
		remaining -= len(mod.Exports)
		if info.Name == module {
			visible = hostFunction(mod.Exports[member]) == fn
			return visible, visible && remaining >= 0
		}
		if mod.Discover != nil {
			remaining = 0
		}
	}
	return false, false
}
