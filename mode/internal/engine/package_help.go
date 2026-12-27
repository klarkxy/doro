package engine

import (
	"github.com/dop251/goja"
	"github.com/klarkxy/doro/mode/internal/modules"
)

// Match once after successful initialization, even when a subpath reached
// the entry first. Cache hits must not rebind help to reassigned properties.
func (m *moduleLoader) recordPackageHelp(vm *goja.Runtime, entry *modules.ResolvedModule, exports goja.Value) {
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

func (m *moduleLoader) bindPackageHelp(vm *goja.Runtime, info modules.ModuleInfo, exports goja.Value) {
	obj, ok := exports.(*goja.Object)
	if !ok || isJSProxy(obj) || obj == vm.GlobalObject() {
		return
	}
	record := func(v goja.Value, label, memberName, detail string, pkg *modules.ModuleInfo) {
		fn, ok := v.(*goja.Object)
		if !ok || isJSProxy(fn) {
			return
		}
		if _, ok := goja.AssertFunction(fn); !ok {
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
	record(obj, info.Name, "", info.Help.Detail, &info)
	scope := m.rt.getScope(m.rt.loop.CurrentExecScope())
	for member, detail := range info.Help.Members {
		if scope != nil && (scope.aborted.Load() || scope.ctx.Err() != nil) {
			return
		}
		// Even looking up an accessor on Goja's lazy Error.stack can
		// read user-defined name and message properties.
		if member == "stack" && obj.ClassName() == "Error" {
			continue
		}
		value, err := safeCallCallable(m.rt.safeOwnMemberFn, goja.Undefined(), obj, vm.ToValue(member))
		if err == nil {
			record(value, info.Name+"."+member, member, detail, nil)
		}
	}
}
