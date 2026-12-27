package moengine

import (
	"github.com/MoeForge/moejs"
	moejsengine "github.com/MoeForge/moejs/engine"
	"github.com/klarkxy/doro/mode/internal/modules"
)

// Match once after successful initialization, even when a subpath reached
// the entry first. Cache hits must not rebind help to reassigned properties.
func (m *moduleLoader) recordPackageHelp(vm *moejs.Runtime, entry *modules.ResolvedModule, exports moejs.Value) {
	for _, info := range m.cachedPackages {
		if info.Help != nil && info.Help.MatchesEntry(entry) {
			m.cache[entry.ID].packageHelp = info.Help
			if entry.Kind == modules.KindJS {
				m.bindPackageHelp(vm, info, exports)
			}
			return
		}
	}
}

func (m *moduleLoader) bindPackageHelp(vm *moejs.Runtime, info modules.ModuleInfo, exports moejs.Value) {
	if !exports.IsObject() {
		return
	}
	rlm := vm.Realm()
	obj := exports.AsObject()
	if isJSProxy(obj) || obj == rlm.Global {
		return
	}
	record := func(v moejs.Value, label, memberName, detail string, pkg *modules.ModuleInfo) {
		if !v.IsObject() {
			return
		}
		fn := v.AsObject()
		if isJSProxy(fn) || !fn.IsCallable() {
			return
		}
		if _, exists := m.rt.lookupHostDoc(fn); !exists {
			m.rt.recordHostDoc(fn, hostDoc{
				Name:          label,
				packageInfo:   pkg,
				packageName:   info.Name,
				packageMember: memberName,
				Detail:        detail,
				Builtin:       true,
			})
		}
	}
	infoCopy := info
	record(exports, info.Name, "", info.Help.Detail, &infoCopy)
	scope := m.rt.getScope(m.rt.loop.CurrentExecScope())
	for member, detail := range info.Help.Members {
		if scope != nil && (scope.aborted.Load() || scope.ctx.Err() != nil) {
			return
		}
		// Never materialize an Error's lazy stack accessor.
		if member == "stack" && obj.Class() == moejsengine.ClassError {
			continue
		}
		desc := m.rt.safeOwnPropDesc(vm, obj, member)
		if desc.readErr == nil && desc.exists && !desc.isAccessor {
			record(desc.value, info.Name+"."+member, member, detail, nil)
		}
	}
}
