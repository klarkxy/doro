package engine

import (
	"slices"

	"github.com/dop251/goja"
)

// A host may name object facades installed by its trusted bootstrap. Only
// capture identities then, never infer documentation from user-assigned names.
type globalHelpProvider interface{ HelpGlobals() []string }

func (r *Runtime) captureGlobalHelp(vm *goja.Runtime) {
	provider, ok := r.modLoader.reg.(globalHelpProvider)
	// Only the host's first script installs the lazy facade. Subsequent
	// preset scripts may replace it even before the first public turn.
	if !ok || r.bootstrapSeq.Load() != 1 {
		return
	}
	names := provider.HelpGlobals()
	for _, name := range names[:min(len(names), maxHelpItems)] {
		prop := r.safeOwnPropDesc(vm, vm.GlobalObject(), name)
		obj, ok := prop.value.(*goja.Object)
		if !ok || isJSProxy(obj) {
			continue
		}
		if _, known := r.modDocs[obj]; known {
			continue
		}
		r.recordModuleDoc(obj, moduleDoc{Name: name, Global: true})
		// A lazy JS facade delegates to the same-named visible module.
		// Direct host bindings already have docs and take precedence.
		for _, info := range r.modLoader.cachedAvailable {
			if info.Kind != "native" || info.Name != name {
				continue
			}
			mod, ok := r.modLoader.reg.LookupNative(name)
			if !ok || mod == nil {
				continue
			}
			members, _, _ := r.safeOwnPropNames(vm, obj, maxHelpItems)
			for _, member := range members {
				fn := hostFunction(mod.Exports[member])
				if fn == nil {
					continue
				}
				desc := r.safeOwnPropDesc(vm, obj, member)
				child, ok := desc.value.(*goja.Object)
				if !ok || isJSProxy(child) {
					continue
				}
				if _, exists := r.lookupHostDoc(child); exists {
					continue
				}
				if _, callable := goja.AssertFunction(child); callable {
					if r.lazyHelp == nil {
						r.lazyHelp = make(map[string][]*lazyHelpMember)
					}
					link := &lazyHelpMember{member: member}
					r.lazyHelp[name] = append(r.lazyHelp[name], link)
					r.recordHostDoc(child, hostDoc{Name: fn.name, Description: fn.description, Detail: fn.detail, Sync: fn.sync, Native: true, delegate: link})
				}
			}
		}
	}
}

func (r *Runtime) helpGlobal(vm *goja.Runtime, name string) *goja.Object {
	prop := r.safeOwnPropDesc(vm, vm.GlobalObject(), name)
	obj, _ := prop.value.(*goja.Object)
	if doc := r.modDocs[obj]; doc.Global && doc.Name == name && r.globalAttached(name) {
		return obj
	}
	return nil
}

func (r *Runtime) helpGlobals(vm *goja.Runtime) []string {
	var names []string
	for obj, doc := range r.modDocs {
		if doc.Global && r.helpGlobal(vm, doc.Name) == obj {
			names = append(names, doc.Name)
		}
	}
	slices.Sort(names)
	return names
}

// Until the first require(), a lazy facade delegates to the registered
// operation. After loading, only the original own function carries its help.
type lazyHelpMember struct {
	member          string
	exports, target *goja.Object
}

func (r *Runtime) bindLazyHelp(vm *goja.Runtime, name string, exports *goja.Object) {
	for _, link := range r.lazyHelp[name] {
		link.exports = exports
		link.target, _ = r.safeOwnPropDesc(vm, exports, link.member).value.(*goja.Object)
	}
}

func (link *lazyHelpMember) current(r *Runtime) bool {
	return link.exports == nil || (link.target != nil &&
		r.safeOwnPropDesc(r.loop.vm, link.exports, link.member).value == link.target)
}

// An interactive host may detach while its physical VM remains live.
type globalAttachment interface{ HelpGlobalAttached(name string) bool }

func (r *Runtime) globalAttached(name string) bool {
	provider, ok := r.modLoader.reg.(globalAttachment)
	return !ok || provider.HelpGlobalAttached(name)
}
