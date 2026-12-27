// Baseline MoeJS CommonJS loader for Wave 1 (#348).
// TODO(#350): complete full CommonJS resolution, cycles, virtual files, JSON modules, and reload in #350.
package moengine

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/MoeForge/moejs"
	"github.com/klarkxy/doro/mode/internal/modules"
)

const (
	cjsWrapperHeader  = "(function(exports, require, module, __filename, __dirname) { "
	cjsWrapperFooter  = "\n})"
	maxRecordedCycles = 32
)

type cjsModule struct {
	id          string
	packageRoot string
	moduleObj   *moejs.Object
	native      *modules.NativeModule
	loaded      bool
	origin      string
	sourceBytes int
	packageHelp *modules.PackageHelp
	pins        map[string]string
}

type moduleLoader struct {
	rt              *Runtime
	reg             modules.Registry
	limits          modules.Limits
	cachedAvailable []modules.ModuleInfo
	cache           map[string]*cjsModule
	reload          *reloadAttempt
}

func newModuleLoader(rt *Runtime, reg modules.Registry, limits modules.Limits, precomputedAvailable []modules.ModuleInfo) *moduleLoader {
	return &moduleLoader{
		rt:              rt,
		reg:             reg,
		limits:          limits.Normalize(),
		cachedAvailable: precomputedAvailable,
		cache:           make(map[string]*cjsModule),
	}
}

// ModuleCandidates returns an owned public listing for overlays.
func ModuleCandidates(reg modules.Registry) []modules.ModuleInfo {
	infos := snapshotAvailableModules(reg)
	if _, listed := reg.(modules.AvailableLister); !listed && reg != nil {
		for i := range infos {
			if mod, ok := reg.LookupNative(infos[i].Name); ok && mod != nil {
				infos[i].Description = mod.Description
			}
		}
	}
	return infos
}

func snapshotAvailableModules(reg modules.Registry) []modules.ModuleInfo {
	if reg == nil {
		return nil
	}
	if sr, ok := reg.(*modules.StaticRegistry); ok {
		return sr.ListAvailable()
	}
	if al, ok := reg.(modules.AvailableLister); ok {
		infos := modules.SnapshotListing(al.ListAvailable())
		slices.SortFunc(infos, func(a, b modules.ModuleInfo) int {
			return strings.Compare(a.Name, b.Name)
		})
		return infos
	}
	names := reg.ListNative()
	slices.Sort(names)
	out := make([]modules.ModuleInfo, 0, len(names))
	for _, name := range names {
		out = append(out, modules.ModuleInfo{Name: name, Kind: "native"})
	}
	return out
}

func (m *moduleLoader) makeRequireFunc(vm *moejs.Runtime, parent *cjsModule) moejs.Value {
	rlm := vm.Realm()
	parentID := ""
	parentPkgRoot := ""
	if parent != nil {
		parentID = parent.id
		parentPkgRoot = parent.packageRoot
	}
	reqFn := makeHostFunc(rlm, "require", 1, func(rm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		if len(args) == 0 || !args[0].IsString() {
			return moejs.Undefined(), throwTypeError(rm, "require(name) expects a string module specifier")
		}
		spec := args[0].AsString().GoString()
		val, err := m.requireModule(vm, parentID, parentPkgRoot, spec)
		if err != nil {
			return moejs.Undefined(), err
		}
		return val, nil
	})
	availFn := makeHostFunc(rlm, "available", 0, func(rm *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
		elems := make([]moejs.Value, 0, len(m.cachedAvailable))
		for _, info := range m.cachedAvailable {
			if VisibleModuleName(info.Name, m.rt.redact) {
				elems = append(elems, strVal(info.Name))
			}
		}
		return objVal(rm.NewArrayFromSlice(elems)), nil
	})
	listFn := makeHostFunc(rlm, "list", 0, func(rm *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
		ids := make([]string, 0, len(m.cache))
		for id := range m.cache {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		elems := make([]moejs.Value, len(ids))
		for i, id := range ids {
			elems[i] = strVal(id)
		}
		return objVal(rm.NewArrayFromSlice(elems)), nil
	})
	resolveFn := makeHostFunc(rlm, "resolve", 1, func(rm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		if len(args) == 0 || !args[0].IsString() {
			return moejs.Undefined(), throwTypeError(rm, "require.resolve(name) expects a string module specifier")
		}
		if m.reg == nil {
			return moejs.Undefined(), &moejs.Exception{Value: objVal(m.rt.newGoError(vm, fmt.Errorf("%w: %s", ErrCapabilityNotFound, args[0].AsString().GoString())))}
		}
		resolved, err := modules.Resolve(m.reg, parentID, parentPkgRoot, args[0].AsString().GoString())
		if err != nil {
			return moejs.Undefined(), &moejs.Exception{Value: objVal(m.rt.newGoError(vm, err))}
		}
		return strVal(resolved.ID), nil
	})
	_ = defineDataProp(rlm, reqFn, "available", objVal(availFn), true, true, true)
	_ = defineDataProp(rlm, reqFn, "list", objVal(listFn), true, true, true)
	_ = defineDataProp(rlm, reqFn, "resolve", objVal(resolveFn), true, true, true)
	return objVal(reqFn)
}

func (m *moduleLoader) requireModule(vm *moejs.Runtime, fromID, fromPkgRoot, spec string) (moejs.Value, error) {
	if m.reg == nil {
		return moejs.Undefined(), &moejs.Exception{Value: objVal(m.rt.newGoError(vm, fmt.Errorf("%w: module %q is not registered", ErrCapabilityNotFound, spec)))}
	}
	resolved, err := modules.Resolve(m.reg, fromID, fromPkgRoot, spec)
	if err != nil {
		return moejs.Undefined(), &moejs.Exception{Value: objVal(m.rt.newGoError(vm, err))}
	}
	rlm := vm.Realm()
	if cached, ok := m.cache[resolved.ID]; ok && cached.moduleObj != nil {
		return getProp(rlm, cached.moduleObj, "exports")
	}
	switch resolved.Kind {
	case modules.KindNative:
		exportsObj, err := m.rt.BindNativeExports(vm, resolved.Native.Name, resolved.Native.Exports)
		if err != nil {
			return moejs.Undefined(), &moejs.Exception{Value: objVal(m.rt.newGoError(vm, err))}
		}
		modObj := rlm.NewObject()
		_ = defineDataProp(rlm, modObj, "id", strVal(resolved.ID), true, true, true)
		_ = defineDataProp(rlm, modObj, "exports", objVal(exportsObj), true, true, true)
		_ = defineDataProp(rlm, modObj, "loaded", moejs.Bool(true), true, true, true)
		m.cache[resolved.ID] = &cjsModule{id: resolved.ID, moduleObj: modObj, native: resolved.Native, loaded: true}
		return objVal(exportsObj), nil
	case modules.KindJSON:
		parsed, err := vm.ParseJSON(resolved.Source)
		if err != nil {
			return moejs.Undefined(), &moejs.Exception{Value: objVal(m.rt.newGoError(vm, err))}
		}
		modObj := rlm.NewObject()
		_ = defineDataProp(rlm, modObj, "id", strVal(resolved.ID), true, true, true)
		_ = defineDataProp(rlm, modObj, "exports", parsed, true, true, true)
		_ = defineDataProp(rlm, modObj, "loaded", moejs.Bool(true), true, true, true)
		m.cache[resolved.ID] = &cjsModule{id: resolved.ID, packageRoot: resolved.PackageRoot, moduleObj: modObj, loaded: true, sourceBytes: len(resolved.Source)}
		return parsed, nil
	case modules.KindJS:
		modObj := rlm.NewObject()
		exportsObj := rlm.NewObject()
		_ = defineDataProp(rlm, modObj, "id", strVal(resolved.ID), true, true, true)
		_ = defineDataProp(rlm, modObj, "exports", objVal(exportsObj), true, true, true)
		_ = defineDataProp(rlm, modObj, "loaded", moejs.Bool(false), true, true, true)
		entry := &cjsModule{id: resolved.ID, packageRoot: resolved.PackageRoot, moduleObj: modObj, sourceBytes: len(resolved.Source)}
		m.cache[resolved.ID] = entry
		wrapped := cjsWrapperHeader + string(resolved.Source) + cjsWrapperFooter
		script, err := moejs.CompileScript(resolved.ID, wrapped)
		if err != nil {
			delete(m.cache, resolved.ID)
			return moejs.Undefined(), &moejs.Exception{Value: objVal(m.rt.newGoError(vm, err))}
		}
		fnVal, err := vm.RunScript(script)
		if err != nil || !isCallable(fnVal) {
			delete(m.cache, resolved.ID)
			if err == nil {
				err = fmt.Errorf("compiled module %q did not evaluate to function", resolved.ID)
			}
			return moejs.Undefined(), err
		}
		localReq := m.makeRequireFunc(vm, entry)
		dir := path.Dir(resolved.ID)
		_, err = m.rt.loop.callWithDepthLimit(func() (moejs.Value, error) {
			return rlm.CallObject(fnVal.AsObject(), objVal(exportsObj), []moejs.Value{
				objVal(exportsObj), localReq, objVal(modObj), strVal(resolved.ID), strVal(dir),
			})
		})
		if err != nil {
			delete(m.cache, resolved.ID)
			return moejs.Undefined(), err
		}
		entry.loaded = true
		_ = setProp(rlm, modObj, "loaded", moejs.Bool(true))
		return getProp(rlm, modObj, "exports")
	default:
		return moejs.Undefined(), &moejs.Exception{Value: objVal(m.rt.newGoError(vm, fmt.Errorf("%w: unsupported module kind for %q", modules.ErrUnsupportedFormat, spec)))}
	}
}
