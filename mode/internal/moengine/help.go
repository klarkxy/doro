// Baseline help() and runtime error enrichment hooks for Wave 1 (#348).
// TODO(#350): complete full help(), global help, package help, search(), and misuse hints in #350.
package moengine

import (
	"fmt"
	"slices"
	"strings"

	"github.com/MoeForge/moejs"
)

func (r *Runtime) installSearch(vm *moejs.Runtime, helpObj *moejs.Object) {
	if helpObj == nil {
		return
	}
	rlm := vm.Realm()
	searchFn := makeHostFunc(rlm, "search", 1, func(_ *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
		return strVal("No matches."), nil
	})
	_ = defineDataProp(rlm, helpObj, "search", objVal(searchFn), true, true, true)
}

func (r *Runtime) formatGlobalHelp(vm *moejs.Runtime) string {
	names := r.listWindowSymbols(vm)
	return "Window symbols: " + strings.Join(names, ", ")
}

func (r *Runtime) formatValueHelp(_ *moejs.Runtime, v moejs.Value) string {
	if v.IsObject() {
		if doc, ok := r.lookupHostDoc(v.AsObject()); ok {
			if doc.Description != "" {
				return fmt.Sprintf("%s: %s", doc.Name, doc.Description)
			}
			return doc.Name
		}
	}
	return safeValueString(v)
}

func (r *Runtime) helpGlobals(_ *moejs.Runtime) []string {
	if len(r.bootstrapGlobals) == 0 {
		return nil
	}
	out := make([]string, 0, len(r.bootstrapGlobals))
	for name := range r.bootstrapGlobals {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

func (r *Runtime) captureGlobalHelp(_ *moejs.Runtime) {}

func (r *Runtime) globalAttached(name string) bool {
	if len(r.bootstrapGlobals) == 0 {
		return false
	}
	_, ok := r.bootstrapGlobals[name]
	return ok
}

func (r *Runtime) enrichRuntimeError(_ *EvalError) {}
