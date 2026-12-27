package moengine

import (
	"slices"

	"github.com/MoeForge/moejs"
)

// A host may name object facades installed by its trusted bootstrap. Only
// capture identities then, never infer documentation from user-assigned names.
type globalHelpProvider interface{ HelpGlobals() []string }

func (r *Runtime) captureGlobalHelp(vm *moejs.Runtime) {
	rlm := vm.Realm()
	// Presets also bind enumerable shortcuts (e.g. fs or pwd). Remember
	// their identities for dir() without granting them module/member docs.
	clear(r.bootstrapGlobals)
	// Reserved facades have their own identity checks. A later script
	// can make a replacement enumerable without making it a shortcut.
	var reserved []string
	if p, ok := r.modLoader.reg.(globalHelpProvider); ok {
		reserved = p.HelpGlobals()
	}
	rawKeys := rlm.Global.OwnEnumerableStringKeys()
	for _, k := range rawKeys[:min(len(rawKeys), maxDirItems)] {
		if len(r.bootstrapGlobals) == maxHelpItems {
			break
		}
		name, ok := propKeyToString(k)
		if !ok {
			continue
		}
		if _, builtin := defaultWindowBuiltins[name]; builtin || name == "inputs" || slices.Contains(reserved, name) || !r.publicName(name) {
			continue
		}
		prop := r.safeOwnPropDesc(vm, rlm.Global, name)
		if !prop.value.IsObject() {
			continue
		}
		obj := prop.value.AsObject()
		if isJSProxy(obj) || !r.visibleShortcut(name, obj) {
			continue
		}
		if r.bootstrapGlobals == nil {
			r.bootstrapGlobals = make(map[string]*moejs.Object)
		}
		r.bootstrapGlobals[name] = obj
	}

	provider, ok := r.modLoader.reg.(globalHelpProvider)
	// Only the host's first script installs the lazy facade. Subsequent
	// preset scripts may replace it even before the first public turn.
	if !ok || r.bootstrapSeq.Load() != 1 {
		return
	}
	names := provider.HelpGlobals()
	for _, name := range names[:min(len(names), maxHelpItems)] {
		if !r.publicName(name) {
			continue
		}
		prop := r.safeOwnPropDesc(vm, rlm.Global, name)
		if !prop.value.IsObject() {
			continue
		}
		obj := prop.value.AsObject()
		if isJSProxy(obj) {
			continue
		}
		if _, known := r.modDocs[obj]; known {
			continue
		}
		r.recordModuleDoc(obj, moduleDoc{Name: name, Global: true})
		// A lazy JS facade delegates to the same-named visible module.
		// Direct host bindings already have docs and take precedence.
		if _, mod, visible := r.modLoader.catalogModule(name); visible && mod != nil {
			members, _, _ := r.safeOwnPropNames(vm, obj, maxHelpItems)
			for _, member := range members {
				fn := hostFunction(mod.Exports[member])
				if fn == nil {
					continue
				}
				desc := r.safeOwnPropDesc(vm, obj, member)
				if !desc.value.IsObject() {
					continue
				}
				child := desc.value.AsObject()
				if isJSProxy(child) {
					continue
				}
				if _, exists := r.lookupHostDoc(child); exists {
					continue
				}
				if child.IsCallable() {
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

func (r *Runtime) helpGlobal(vm *moejs.Runtime, name string) *moejs.Object {
	if !r.publicName(name) {
		return nil
	}
	prop := r.safeOwnPropDesc(vm, vm.Realm().Global, name)
	if !prop.value.IsObject() {
		return nil
	}
	obj := prop.value.AsObject()
	if doc := r.modDocs[obj]; doc.Global && doc.Name == name && r.globalAttached(name) {
		return obj
	}
	return nil
}

func (r *Runtime) visibleShortcut(name string, obj *moejs.Object) bool {
	if !r.publicName(name) {
		return false
	}
	doc, ok := r.lookupHostDoc(obj)
	return (ok && doc.Native && doc.Name == name) || r.modLoader.visibleKind(name) != ""
}

func (r *Runtime) helpGlobals(vm *moejs.Runtime) []string {
	rlm := vm.Realm()
	var names []string
	for obj, doc := range r.modDocs {
		if doc.Global && r.helpGlobal(vm, doc.Name) == obj {
			names = append(names, doc.Name)
		}
	}
	for name, original := range r.bootstrapGlobals {
		prop := r.safeOwnPropDesc(vm, rlm.Global, name)
		if prop.value.IsObject() && prop.value.AsObject() == original && r.visibleShortcut(name, original) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// Until the first require(), a lazy facade delegates to the registered
// operation. After loading, only the original own function carries its help.
type lazyHelpMember struct {
	member          string
	exports, target *moejs.Object
}

func (r *Runtime) bindLazyHelp(vm *moejs.Runtime, name string, exports *moejs.Object) {
	for _, link := range r.lazyHelp[name] {
		link.exports = exports
		desc := r.safeOwnPropDesc(vm, exports, link.member)
		if desc.value.IsObject() {
			link.target = desc.value.AsObject()
		} else {
			link.target = nil
		}
	}
}

func (link *lazyHelpMember) current(r *Runtime) bool {
	if link.exports == nil {
		return true
	}
	if link.target == nil {
		return false
	}
	desc := r.safeOwnPropDesc(r.loop.vm, link.exports, link.member)
	return desc.value.IsObject() && desc.value.AsObject() == link.target
}

// An interactive host may detach while its physical VM remains live.
type globalAttachment interface{ HelpGlobalAttached(name string) bool }

func (r *Runtime) globalAttached(name string) bool {
	provider, ok := r.modLoader.reg.(globalAttachment)
	return !ok || provider.HelpGlobalAttached(name)
}
