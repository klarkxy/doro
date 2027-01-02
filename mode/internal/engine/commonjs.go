package engine

import (
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
	"weak"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/compiler"
	"github.com/MoeForge/moejs/syntax"
	"github.com/klarkxy/doro/mode/internal/modules"
)

const (
	// Keep real filenames and lines even in Error.stack read directly by JS.
	cjsWrapperHeader  = "(function(exports, require, module, __filename, __dirname) { "
	cjsWrapperFooter  = "\n})"
	maxRecordedCycles = 32
)

type cjsModule struct {
	id           string
	packageRoot  string
	moduleObj    *moejs.Object
	native       *modules.NativeModule // registration bound to this instance
	loaded       bool
	isESM        bool
	esmValue     moejs.Value
	origin       string
	sourceBytes  int
	packageHelp  *modules.PackageHelp
	lockedRoot   string
	lockedPkgCtx *modules.PackageContext
	pins         map[string]string // used only after this instance is discarded
}

// moduleLoader implements a per-Runtime (per-Session) controlled CommonJS loader
// and cache. It is accessed exclusively on the Runtime's single event loop goroutine.
type moduleLoader struct {
	rt                         *Runtime
	reg                        modules.Registry
	limits                     modules.Limits
	cachedAvailable            []modules.ModuleInfo
	cachedNativeCount          int
	catalogClipped             bool
	cachedPackages             []modules.ModuleInfo
	hasCachedAvailable         bool
	discoveryHints             catalogHints
	loading                    []string
	lockedCtxByRoot            map[string]*modules.PackageContext
	retainedRolledBackESMMods  int
	retainedRolledBackESMBytes int
	moduleCache
	reload *reloadAttempt
}

type moduleCache struct {
	cache       map[string]*cjsModule
	resolvedIDs map[resolveKey]string
	pendingIDs  map[resolveKey][]string // reentrant reads in completion order
	cycles      [][]string
	loadedCount int
	totalBytes  int
}

func newModuleLoader(rt *Runtime, reg modules.Registry, limits modules.Limits, precomputedAvailable []modules.ModuleInfo) *moduleLoader {
	var pkgs []modules.ModuleInfo
	for _, info := range precomputedAvailable {
		if info.Kind != "native" {
			pkgs = append(pkgs, info)
		}
	}
	m := &moduleLoader{
		rt:                 rt,
		reg:                reg,
		limits:             limits.Normalize(),
		cachedNativeCount:  len(precomputedAvailable) - len(pkgs),
		cachedPackages:     pkgs,
		hasCachedAvailable: true,
		moduleCache: moduleCache{
			cache:       make(map[string]*cjsModule),
			resolvedIDs: make(map[resolveKey]string),
			pendingIDs:  make(map[resolveKey][]string),
		},
	}
	m.cachedAvailable = m.windowInfos(precomputedAvailable)
	return m
}

// Filter owned snapshots before sorting or comparing adjacent names on the
// loop. Keep the full native count so filtered names do not force refreshes.
func (m *moduleLoader) windowInfos(infos []modules.ModuleInfo) []modules.ModuleInfo {
	visible := slices.DeleteFunc(infos, func(info modules.ModuleInfo) bool { return len(info.Name) > 384 })
	m.catalogClipped = len(visible) != len(infos)
	return visible
}

// ModuleCandidates returns an owned public listing for overlays. Unlike
// the VM's name snapshot, the listing needs standalone descriptions even
// when the base registry only implements ListNative.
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
		return sr.ListAvailable() // Already detached, including help and member maps.
	}
	if al, ok := reg.(modules.AvailableLister); ok {
		return sortedRegistryInfos(reg, modules.SnapshotListing(al.ListAvailable()))
	}
	// ListNative publishes names only. Select the description together
	// with the effective registration, which can change before first use.
	native := reg.ListNative()
	out := make([]modules.ModuleInfo, 0, len(native))
	for _, name := range native {
		out = append(out, modules.ModuleInfo{Name: name, Kind: "native"})
	}
	return sortedModuleInfos(out)
}

func (m *moduleLoader) makeRequireFunc(vm *moejs.Runtime, parent *cjsModule) moejs.Value {
	rlm := vm.Realm()
	recordDoc := func(obj *moejs.Object, name, description string) *moejs.Object {
		doc := hostDoc{Name: name, Description: description, Sync: true, Builtin: true}
		if parent == nil {
			m.rt.recordHostDoc(obj, doc)
		} else {
			m.rt.recordRequireDoc(obj, doc)
		}
		return obj
	}
	var candidate *evalScope
	if m.reload != nil {
		candidate = m.reload.owner
	}
	parseKey := func(rm *moejs.Realm, args []moejs.Value, name string) (resolveKey, error) {
		arg := moejs.Arg(args, 0)
		var k resolveKey
		if arg.IsString() {
			k.spec = strings.TrimSpace(arg.AsString().GoString())
		}
		if k.spec == "" {
			return resolveKey{}, throwTypeError(rm, "%s() expects a non-empty module name string (hint: %s)", name, discoverHint)
		}
		if parent != nil {
			k.fromID, k.fromPkgRoot = parent.id, parent.packageRoot
			// A dependency can finish before the enclosing reload rolls back.
			if (!parent.loaded && m.cache[parent.id] != parent) || (candidate != nil && candidate.aborted.Load()) {
				k.discarded = parent
			}
		}
		return k, nil
	}
	nativeRequire := makeHostFunc(rlm, "require", 1, func(rm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		k, err := parseKey(rm, args, "require")
		if err != nil {
			return moejs.Undefined(), err
		}
		return m.requireFrom(vm, k)
	})
	nativeReload := makeHostFunc(rlm, "reload", 1, func(rm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		k, err := parseKey(rm, args, "require.reload")
		if err != nil {
			return moejs.Undefined(), err
		}
		return m.reloadFrom(vm, k)
	})
	var req, reload *moejs.Object
	if m.rt.wrapRequire != nil {
		wrapped, err := callObj(rlm, m.rt.wrapRequire, moejs.Undefined(), objVal(nativeRequire), objVal(nativeReload))
		if err == nil && wrapped.IsObject() {
			methods := wrapped.AsObject()
			if v, ok := safeGetProp(rlm, methods, "require"); ok && isCallable(v) {
				req = v.AsObject()
			}
			if v, ok := safeGetProp(rlm, methods, "reload"); ok && isCallable(v) {
				reload = v.AsObject()
			}
		}
	}
	if req == nil {
		req = nativeRequire
	}
	if reload == nil {
		reload = nativeReload
	}
	recordDoc(req, "require(name)", "Load a registered module in this window. See require.available(), require.resolve(name) for a help ID, require.list() and require.reload(name)")
	list := recordDoc(makeHostFunc(rlm, "list", 0, func(rm *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
		loaded := m.listLoaded()
		elems := make([]moejs.Value, len(loaded))
		for i, id := range loaded {
			elems[i] = strVal(id)
		}
		return objVal(rm.NewArrayFromSlice(elems)), nil
	}), "require.list()", "Return sorted loaded IDs (public native names and virtual CommonJS paths). Use require.resolve(name) for a help ID.")
	available := recordDoc(makeHostFunc(rlm, "available", 0, func(rm *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
		var elems []moejs.Value
		for info := range m.visibleModules {
			elems = append(elems, strVal(info.Name))
		}
		return objVal(rm.NewArrayFromSlice(elems)), nil
	}), "require.available()", "List visible module names without loading them. Packages reflect the VM startup snapshot.")
	recordDoc(reload, "require.reload(name)", "Reinitialize one loaded local module in this window. Old references and cached dependencies stay unchanged. Failure keeps the cache without retrying. External effects cannot be undone.")
	_ = defineDataProp(rlm, req, "list", objVal(list), true, true, true)
	_ = defineDataProp(rlm, req, "available", objVal(available), true, true, true)
	_ = defineDataProp(rlm, req, "reload", objVal(reload), true, true, true)
	m.installResolve(vm, req, parent != nil)
	return objVal(req)
}

func (m *moduleLoader) visibleCache() *moduleCache {
	if m.reload != nil {
		return &m.reload.published
	}
	return &m.moduleCache
}

func (m *moduleLoader) listLoaded() []string {
	cache := m.visibleCache().cache
	ids := make([]string, 0, len(cache))
	for id, entry := range cache {
		if entry == nil || !entry.loaded || entry.isESM {
			continue
		}
		if name, native := strings.CutPrefix(id, "native:"); native {
			if m.visibleKind(name) == "native" {
				ids = append(ids, name)
			}
		} else if m.rt.redact == nil || m.rt.redact(id) == id {
			// Loaded virtual files may have no top-level package entry.
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

func (m *moduleLoader) lookupLoadedPackage(name string) (*cjsModule, bool) {
	visible := m.visibleCache()
	// A subpath and a dependency inside another package can share this
	// name. Only the exact top-level require identifies the public exports.
	entry := visible.cache[visible.resolvedIDs[resolveKey{spec: name}]]
	return entry, entry != nil && entry.loaded && entry.native == nil && !entry.isESM
}

func (m *moduleLoader) availableStatus(info modules.ModuleInfo) string {
	visible := m.visibleCache()
	id := "native:" + info.Name
	if info.Kind != "native" {
		if info.Help == nil {
			if m.resolvedPackage(info.Name) {
				return "loaded"
			}
			return ""
		}
		// An alias may reach the verified entry before the top-level name.
		// A different file or registration cannot inherit its documentation.
		id = modules.HelpEntryID(info.Help)
		actual := visible.resolvedIDs[resolveKey{spec: info.Name}]
		if id == "" || (actual != "" && actual != id) {
			return "startup snapshot only"
		}
		if entry := visible.cache[id]; entry != nil && entry.loaded && !modules.SameHelpEntry(entry.packageHelp, info.Help) {
			return "startup snapshot only"
		}
	}
	if entry := visible.cache[id]; entry != nil && entry.loaded {
		return "loaded"
	}
	return ""
}

func (m *moduleLoader) availableInfos(scope *evalScope) []modules.ModuleInfo {
	if scope.catalogCanceled() {
		return nil
	}
	// Only a direct StaticRegistry advertises live native registrations.
	// Package visibility remains the off-loop startup snapshot.
	if sr, ok := m.reg.(*modules.StaticRegistry); ok && sr != nil {
		out := modules.NativeCatalogInfo(sr, scope.catalogCanceled)
		// Keep both candidates. A top-level package may still be initializing
		// when a new native name triggers this refresh. Resolve the winner
		// at use time, just as for public listings from wrappers.
		if scope.catalogCanceled() {
			return nil
		}
		out = append(out, m.cachedPackages...)
		return sortedModuleInfos(m.windowInfos(out))
	}
	if m.hasCachedAvailable {
		return m.cachedAvailable
	}
	return snapshotAvailableModules(m.reg)
}

// Hints follow the same visible list as help.search. A loaded module or
// private overlay may be resolvable without being advertised by the host.
func (m *moduleLoader) visibleKind(name string) string {
	if m != nil {
		if info, _, ok := m.catalogModule(name); ok {
			return info.Kind
		}
	}
	return ""
}

func (m *moduleLoader) visibleFunction(module, member string) *HostFunc {
	_, mod, ok := m.catalogModule(module)
	if !ok || mod == nil {
		return nil
	}
	return hostFunction(mod.Exports[member])
}

func findLockedPackageRoot(pkgCtx *modules.PackageContext, fileID, pkgRoot string) string {
	if pkgCtx == nil || len(pkgCtx.Packages) == 0 {
		return ""
	}
	lookup := func(candidate string) (string, bool) {
		if candidate == "" {
			return "", false
		}
		clean := modules.StripCanonicalVirtualURL(candidate)
		if clean == "" {
			return "", false
		}
		if inst := pkgCtx.Packages[clean]; inst != nil {
			if inst.Root != "" {
				return modules.StripCanonicalVirtualURL(inst.Root), true
			}
			return clean, true
		}
		for rootKey, inst := range pkgCtx.Packages {
			if inst == nil {
				continue
			}
			if modules.StripCanonicalVirtualURL(rootKey) == clean || (inst.Root != "" && modules.StripCanonicalVirtualURL(inst.Root) == clean) {
				if inst.Root != "" {
					return modules.StripCanonicalVirtualURL(inst.Root), true
				}
				return clean, true
			}
		}
		return "", false
	}
	if root, ok := lookup(pkgRoot); ok {
		return root
	}
	cleanFile := modules.StripCanonicalVirtualURL(fileID)
	for cur := path.Dir(cleanFile); cur != "" && cur != "." && cur != "/"; cur = path.Dir(cur) {
		if root, ok := lookup(cur); ok {
			return root
		}
	}
	return ""
}

func (m *moduleLoader) packageContextForKey(key resolveKey) *modules.PackageContext {
	var pkgCtx *modules.PackageContext
	if m.rt != nil {
		pkgCtx = m.rt.activePackageContext()
	}
	if key.fromID == "" && key.fromPkgRoot == "" {
		return pkgCtx
	}
	var lockedRoot string
	var lockedCtx *modules.PackageContext
	caller := key.discarded
	if caller == nil && key.fromID != "" {
		caller = m.cache[key.fromID]
	}
	if caller != nil && caller.lockedPkgCtx != nil {
		lockedRoot = caller.lockedRoot
		lockedCtx = caller.lockedPkgCtx
	} else if key.fromPkgRoot != "" && m.lockedCtxByRoot != nil {
		cleanRoot := modules.StripCanonicalVirtualURL(key.fromPkgRoot)
		if saved := m.lockedCtxByRoot[cleanRoot]; saved != nil {
			lockedRoot = cleanRoot
			lockedCtx = saved
		}
	}
	if lockedCtx != nil && findLockedPackageRoot(pkgCtx, key.fromID, lockedRoot) == "" {
		// The caller belonged to a locked PackageInstance that was dropped from
		// the latest PackageContext snapshot. Keep enforcing its original locked
		// dependency table so it can never fall back to window RootDependencies.
		return lockedCtx
	}
	return pkgCtx
}

func (m *moduleLoader) resolveForRequire(key resolveKey) (*modules.ResolvedModule, error) {
	spec := key.spec
	explicitNodeScheme := strings.HasPrefix(spec, "node:")
	pkgCtx := m.packageContextForKey(key)

	resolved, err := modules.ResolveUnified(m.reg, modules.ResolveRequest{
		Referrer:        key.fromID,
		ReferrerPkgRoot: key.fromPkgRoot,
		Specifier:       spec,
		Mode:            modules.ModeRequire,
		PackageContext:  pkgCtx,
	})
	if err != nil {
		return nil, err
	}

	if resolved.Format == modules.FormatBuiltin {
		if resolved.Kind == modules.KindJS {
			resolved.ID = "node:" + resolved.BuiltinName
			resolved.PackageRoot = "/"
			return resolved, nil
		}
		if resolved.BuiltinName == "buffer" {
			if resolved.Native != nil && (!explicitNodeScheme || resolved.Native.Name == "node:buffer") {
				resolved.Kind = modules.KindNative
				resolved.ID = "native:" + resolved.Native.Name
				resolved.Format = modules.FormatNative
				return resolved, nil
			}
			// Handled by runtime-provided node:buffer object. Clear any non-matching
			// bare native registration so require("node:buffer") never loads bare "buffer".
			resolved.Native = nil
			return resolved, nil
		}
		if explicitNodeScheme {
			if resolved.Native != nil && resolved.Native.Name == "node:"+resolved.BuiltinName {
				resolved.Kind = modules.KindNative
				resolved.ID = "native:" + resolved.Native.Name
				resolved.Format = modules.FormatNative
				return resolved, nil
			}
			return nil, fmt.Errorf("%w: Node.js built-in %q is not provided by host", modules.ErrModuleNotFound, spec)
		}
		if resolved.Native != nil {
			resolved.Kind = modules.KindNative
			resolved.ID = "native:" + resolved.Native.Name
			resolved.Format = modules.FormatNative
			return resolved, nil
		}
		// Bare built-in name not mounted as native: fall back to virtual npm polyfill packages.
		return modules.ResolveUnified(m.reg, modules.ResolveRequest{
			Referrer:        key.fromID,
			ReferrerPkgRoot: key.fromPkgRoot,
			Specifier:       spec,
			Mode:            modules.ModeRequire,
			PackageContext:  pkgCtx,
			Builtins:        []string{},
		})
	}
	return resolved, nil
}

func (m *moduleLoader) requireFrom(vm *moejs.Runtime, key resolveKey) (moejs.Value, error) {
	if cached := m.boundModule(key); cached != nil {
		return m.cachedExports(vm.Realm(), cached)
	}
	resolved, err := m.resolveForRequire(key)
	if err != nil {
		return moejs.Undefined(), &moejs.Exception{Value: objVal(m.wrapResolveError(vm, key.spec, err))}
	}
	if resolved.Format == modules.FormatBuiltin && resolved.Kind != modules.KindJS && resolved.BuiltinName == "buffer" && resolved.Native == nil {
		if m.rt != nil && m.rt.nodeBufferObj != nil {
			return objVal(m.rt.nodeBufferObj), nil
		}
		return moejs.Undefined(), &moejs.Exception{Value: objVal(m.wrapResolveError(vm, key.spec, fmt.Errorf("%w: node:buffer unavailable", modules.ErrModuleNotFound)))}
	}
	if resolved.Format == modules.FormatESM {
		if m.rt != nil && m.rt.esmLoader != nil {
			nsVal, err := m.rt.esmLoader.requireESM(vm, resolved)
			if err != nil {
				return moejs.Undefined(), err
			}
			esmCacheKey := "esm:" + resolved.ID
			entry := m.cache[esmCacheKey]
			if entry == nil || !entry.isESM {
				entry = &cjsModule{
					id:          esmCacheKey,
					packageRoot: resolved.PackageRoot,
					isESM:       true,
					esmValue:    nsVal,
					loaded:      true,
				}
				m.cache[esmCacheKey] = entry
			}
			m.bindRead(key, entry)
			return nsVal, nil
		}
		return moejs.Undefined(), &moejs.Exception{Value: objVal(m.wrapResolveError(vm, key.spec, fmt.Errorf("%w: ESM loader unavailable", modules.ErrUnsupportedFormat)))}
	}
	if cached := m.cache[resolved.ID]; cached != nil {
		exports, err := m.cachedExports(vm.Realm(), cached)
		if err != nil {
			return moejs.Undefined(), err
		}
		m.bindRead(key, cached)
		return exports, nil
	}
	return m.loadResolved(vm, key, resolved)
}

// requireResolvedCJS evaluates (or returns the cached exports of) a CJS module
// resolved by the ESM loader, sharing the exact same per-VM cache so loading a
// CJS module via both require() and import() initializes it strictly once.
// It publishes only the canonical instance cache entry without writing a
// top-level CommonJS require() specifier binding.
func (m *moduleLoader) requireResolvedCJS(vm *moejs.Runtime, resolved *modules.ResolvedModule) (moejs.Value, error) {
	if cached := m.cache[resolved.ID]; cached != nil {
		return m.cachedExports(vm.Realm(), cached)
	}
	return m.loadResolvedWithBinding(vm, resolveKey{spec: resolved.ID}, resolved, false)
}

// requireResolvedNative binds (or returns the cached exports of) a native
// module resolved by the ESM loader using its canonical ID and already-resolved
// NativeModule snapshot directly, sharing the per-VM cache with require(name)
// when canonicalID matches "native:"+name while allowing custom ESMResolvers to
// load unregistered or shadowed native modules independently.
// It publishes only the canonical instance cache entry without writing a
// top-level CommonJS require() specifier binding.
func (m *moduleLoader) requireResolvedNative(vm *moejs.Runtime, canonicalID string, native *modules.NativeModule) (moejs.Value, error) {
	if native == nil {
		return moejs.Undefined(), &moejs.Exception{Value: objVal(m.rt.newGoError(vm, fmt.Errorf("%w: missing native module %q", modules.ErrModuleNotFound, canonicalID)))}
	}
	if canonicalID == "" {
		canonicalID = "native:" + native.Name
	}
	if cached := m.cache[canonicalID]; cached != nil {
		return m.cachedExports(vm.Realm(), cached)
	}
	resolved := &modules.ResolvedModule{
		Kind:   modules.KindNative,
		ID:     canonicalID,
		Format: modules.FormatNative,
		Native: native,
	}
	return m.loadResolvedWithBinding(vm, resolveKey{spec: canonicalID}, resolved, false)
}

func (m *moduleLoader) cachedExports(rlm *moejs.Realm, entry *cjsModule) (moejs.Value, error) {
	if entry.isESM {
		return entry.esmValue, nil
	}
	if !entry.loaded && len(m.cycles) < maxRecordedCycles {
		chain := append(append([]string(nil), m.loading...), entry.id)
		m.cycles = append(m.cycles, chain)
	}
	return getProp(rlm, entry.moduleObj, "exports")
}

func (m *moduleLoader) loadResolved(vm *moejs.Runtime, key resolveKey, resolved *modules.ResolvedModule) (moejs.Value, error) {
	return m.loadResolvedWithBinding(vm, key, resolved, true)
}

func (m *moduleLoader) loadResolvedWithBinding(vm *moejs.Runtime, key resolveKey, resolved *modules.ResolvedModule, bindRead bool) (moejs.Value, error) {
	spec := key.spec
	// Enforce dependency depth, module count, and total loaded bytes limits before loading.
	if len(m.loading) >= m.limits.MaxDepth {
		chain := append(append([]string(nil), m.loading...), resolved.ID)
		return moejs.Undefined(), &moejs.Exception{Value: objVal(m.rt.newGoError(vm, fmt.Errorf(
			"%w: max dependency depth %d exceeded while requiring %q (%s)",
			modules.ErrModuleLimitExceeded, m.limits.MaxDepth, spec, strings.Join(chain, " -> "),
		)))}
	}
	if m.loadedCount >= m.limits.MaxModules {
		return moejs.Undefined(), &moejs.Exception{Value: objVal(m.rt.newGoError(vm, fmt.Errorf(
			"%w: max loaded modules %d exceeded while requiring %q (%s)",
			modules.ErrModuleLimitExceeded, m.limits.MaxModules, spec, resolved.ID,
		)))}
	}
	sourceBytes := len(resolved.Source)
	if sourceBytes > m.limits.MaxTotalBytes-m.totalBytes {
		return moejs.Undefined(), &moejs.Exception{Value: objVal(m.rt.newGoError(vm, fmt.Errorf(
			"%w: max total module bytes %d exceeded while requiring %q (%s, %d bytes)",
			modules.ErrModuleLimitExceeded, m.limits.MaxTotalBytes, spec, resolved.ID, sourceBytes,
		)))}
	}

	// Reserve before any loader can reenter JS. A caught dependency failure
	// releases just its own reservation, including during a replacement.
	m.loadedCount++
	m.totalBytes += sourceBytes
	succeeded := false
	defer func() {
		if !succeeded {
			// Constructing a GoError can reenter require before we publish
			// anything. Only the reservation is unconditionally ours.
			m.loadedCount--
			m.totalBytes -= sourceBytes
		}
	}()

	var (
		exports moejs.Value
		err     error
	)
	switch resolved.Kind {
	case modules.KindNative:
		exports, err = m.loadNative(vm, resolved)
	case modules.KindJSON:
		exports, err = m.loadJSON(vm, resolved)
	case modules.KindJS:
		exports, err = m.loadJS(vm, resolved)
	default:
		err = &moejs.Exception{Value: objVal(m.rt.newGoError(vm, fmt.Errorf("%w: unknown module kind for %q", modules.ErrUnsupportedFormat, spec)))}
	}
	if err != nil {
		return moejs.Undefined(), err
	}
	if resolved.Kind != modules.KindNative {
		m.recordPackageHelp(vm, resolved, exports)
	}
	if bindRead {
		m.bindRead(key, m.cache[resolved.ID])
	}
	succeeded = true
	return exports, nil
}

func (m *moduleLoader) wrapResolveError(vm *moejs.Runtime, spec string, err error) *moejs.Object {
	// Never expose a loader's error value or exported Unwrap method to JS.
	// Keep only the fixed diagnostic on the JS-facing error.
	message := "cannot load module (hint: " + discoverHint + ")"
	switch {
	case errors.Is(err, modules.ErrModuleNotFound):
		message = fmt.Sprintf("%s: %s (hint: %s)", ErrCapabilityNotFound, modules.ErrModuleNotFound, m.rt.requireHint(spec))
		err = errors.Join(ErrCapabilityNotFound, err)
	case errors.Is(err, modules.ErrModuleAccessDenied):
		message = fmt.Sprintf("%s (hint: check the mounted module read permissions, %s)", modules.ErrModuleAccessDenied, discoverHint)
	case errors.Is(err, modules.ErrInvalidSpecifier):
		message = fmt.Sprintf("%s: use a virtual CommonJS name (hint: %s)", modules.ErrInvalidSpecifier, discoverHint)
	case errors.Is(err, modules.ErrUnsupportedFormat):
		message = fmt.Sprintf("%s: CommonJS only (hint: %s)", modules.ErrUnsupportedFormat, discoverHint)
	case errors.Is(err, modules.ErrSubpathNotExported):
		message = fmt.Sprintf("%s (hint: %s)", modules.ErrSubpathNotExported, discoverHint)
	case errors.Is(err, modules.ErrPackageImportNotDefined):
		message = fmt.Sprintf("%s: %s (hint: %s)", modules.CodePackageImportNotDefined, modules.ErrPackageImportNotDefined, discoverHint)
	case errors.Is(err, modules.ErrInvalidPackageConfig):
		message = fmt.Sprintf("%s: %s (hint: %s)", modules.CodeInvalidPackageConfig, modules.ErrInvalidPackageConfig, discoverHint)
	}
	return m.rt.newGoError(vm, &moduleResolutionError{message: message, cause: err})
}

type moduleResolutionError struct {
	message string
	cause   error
}

func (e *moduleResolutionError) Error() string { return e.message }
func (e *moduleResolutionError) Unwrap() error { return e.cause }

func newCJSModule(vm *moejs.Runtime, resolved *modules.ResolvedModule, exports moejs.Value, loaded bool) *cjsModule {
	// Define own, mutable CommonJS metadata without invoking inherited setters.
	rlm := vm.Realm()
	obj := rlm.NewObject()
	define := func(name string, value moejs.Value) {
		_ = defineDataProp(rlm, obj, name, value, true, true, true)
	}
	id := strVal(resolved.ID)
	define("id", id)
	define("filename", id)
	define("exports", exports)
	define("loaded", moejs.Bool(loaded))
	return &cjsModule{
		id:          resolved.ID,
		packageRoot: resolved.PackageRoot,
		origin:      resolved.Origin,
		native:      resolved.Native,
		sourceBytes: len(resolved.Source),
		moduleObj:   obj,
		loaded:      loaded,
	}
}

func (m *moduleLoader) loadNative(vm *moejs.Runtime, resolved *modules.ResolvedModule) (moejs.Value, error) {
	// A custom registry may reuse both the returned struct and its export
	// map on the very next lookup. Bind and retain the same snapshot. Keep
	// Discover itself live, without snapshotting its operation list.
	// StaticRegistry.LookupNative already returns an owned copy.
	if _, static := m.reg.(*modules.StaticRegistry); !static {
		owned := *resolved.Native
		owned.Exports = maps.Clone(owned.Exports)
		resolved.Native = &owned
	}
	// Normalize value HostFunc entries to *HostFunc so BindNativeExports and
	// the catalog share one canonical pointer snapshot.
	for k, v := range resolved.Native.Exports {
		if hf, ok := v.(HostFunc); ok {
			copied := hf
			resolved.Native.Exports[k] = &copied
		}
	}
	expObj, err := m.rt.BindNativeExports(vm, resolved.Native.Name, resolved.Native.Exports)
	if err != nil {
		return moejs.Undefined(), &moejs.Exception{Value: objVal(m.rt.newGoError(vm, fmt.Errorf("failed to bind registered module %q: %w", resolved.Native.Name, err)))}
	}
	// Ensure top-level native HostFunc docs record their owning exports object
	// and member name without mutating JS objects.
	rlm := vm.Realm()
	for k, v := range resolved.Native.Exports {
		if hostFunction(v) != nil {
			if prop, ok := expObj.GetOwnDataValue(rlm.KeyFromGoString(k)); ok && prop.IsObject() {
				fnKey := weak.Make(prop.AsObject())
				if doc, exists := m.rt.nativeHostDocs[fnKey]; exists && doc.exports == nil {
					doc.exports, doc.member = expObj, k
					m.rt.nativeHostDocs[fnKey] = doc
				}
			}
		}
	}
	if provider, ok := m.reg.(interface{ HelpGlobalExport() (module, name string) }); ok {
		module, name := provider.HelpGlobalExport()
		if module == resolved.Native.Name && resolved.Native.Exports[name] != nil && (m.rt.redact == nil || m.rt.redact(name) == name) {
			if prop, ok := expObj.GetOwnDataValue(rlm.KeyFromGoString(name)); ok && prop.IsObject() {
				m.rt.recordModuleDoc(prop.AsObject(), moduleDoc{Name: name, Global: true})
			}
		}
	}
	m.rt.bindLazyHelp(vm, resolved.Native.Name, expObj)
	m.rt.recordModuleDoc(expObj, moduleDoc{Name: resolved.Native.Name})

	m.cache[resolved.ID] = newCJSModule(vm, resolved, objVal(expObj), true)
	return objVal(expObj), nil
}

func (m *moduleLoader) loadJSON(vm *moejs.Runtime, resolved *modules.ResolvedModule) (moejs.Value, error) {
	if m.rt.jsonParseFn == nil {
		return moejs.Undefined(), &moejs.Exception{Value: objVal(m.rt.newGoError(vm, fmt.Errorf("failed to parse JSON module %q: JSON.parse unavailable", resolved.ID)))}
	}
	val, err := callObj(vm.Realm(), m.rt.jsonParseFn, moejs.Undefined(), strVal(string(resolved.Source)))
	if err != nil {
		if _, isInt := err.(*moejs.InterruptedError); isInt {
			return moejs.Undefined(), err
		}
		return moejs.Undefined(), &moejs.Exception{Value: objVal(m.rt.newGoError(vm, fmt.Errorf("failed to parse JSON module %q: %w", resolved.ID, err)))}
	}

	m.cache[resolved.ID] = newCJSModule(vm, resolved, val, true)
	return val, nil
}

func (m *moduleLoader) loadJS(vm *moejs.Runtime, resolved *modules.ResolvedModule) (moejs.Value, error) {
	rlm := vm.Realm()
	source := string(resolved.Source)
	compiled, err := compileCJSModule(resolved.ID, source)
	if err != nil {
		return moejs.Undefined(), &moejs.Exception{Value: objVal(m.rt.newGoError(vm, err))}
	}

	// Execute via rlm.RunScript (not vm.RunScript) so loading a module inside a
	// Promise callback never drains unrelated microtasks mid-initialization.
	if compiled.ScriptOrModule && m.rt != nil && m.rt.esmLoader != nil {
		if ref := m.rt.esmLoader.cjsReferrer(resolved.ID, resolved.PackageRoot); ref != nil {
			_ = rlm.SetHostDefined(compiled, ref)
		}
	}
	fnVal, err := rlm.RunScript(compiled)
	if err != nil {
		if _, isInt := err.(*moejs.InterruptedError); isInt {
			return moejs.Undefined(), err
		}
		if _, isEx := err.(*moejs.Exception); isEx {
			return moejs.Undefined(), err
		}
		return moejs.Undefined(), &moejs.Exception{Value: objVal(m.rt.newGoError(vm, err))}
	}
	if !isCallable(fnVal) {
		return moejs.Undefined(), &moejs.Exception{Value: objVal(m.rt.newGoError(vm, fmt.Errorf("invalid module factory for %q", resolved.ID)))}
	}
	awaitGuard := m.rt.awaitGuard
	if awaitGuard.IsUndefined() {
		awaitGuard = m.rt.makeAwaitGuard(vm)
	}
	fnVal, err = callObj(rlm, fnVal.AsObject(), moejs.Undefined(), awaitGuard)
	if err != nil {
		return moejs.Undefined(), err
	}
	if !isCallable(fnVal) {
		return moejs.Undefined(), &moejs.Exception{Value: objVal(m.rt.newGoError(vm, fmt.Errorf("compiled module %q did not evaluate to function", resolved.ID)))}
	}

	exportsObj := rlm.NewObject()
	entry := newCJSModule(vm, resolved, objVal(exportsObj), false)
	if m.rt != nil {
		if activeCtx := m.rt.activePackageContext(); activeCtx != nil {
			if lockedRoot := findLockedPackageRoot(activeCtx, resolved.ID, resolved.PackageRoot); lockedRoot != "" {
				entry.lockedRoot = lockedRoot
				entry.lockedPkgCtx = activeCtx
				if m.lockedCtxByRoot == nil {
					m.lockedCtxByRoot = make(map[string]*modules.PackageContext)
				}
				m.lockedCtxByRoot[lockedRoot] = activeCtx
			}
		}
	}
	modObj := entry.moduleObj
	localRequire := m.makeRequireFunc(vm, entry)

	// Publish partial exports for cycles and clean up only this instance.
	if m.reload != nil {
		m.reload.candidateIDs = append(m.reload.candidateIDs, resolved.ID)
	}
	m.cache[resolved.ID] = entry
	m.loading = append(m.loading, resolved.ID)
	defer func() {
		m.loading = m.loading[:len(m.loading)-1]
		m.finishJS(entry)
	}()

	dir := path.Dir(resolved.ID)
	_, err = m.rt.loop.callWithDepthLimit(func() (moejs.Value, error) {
		return callObj(rlm, fnVal.AsObject(), objVal(exportsObj),
			objVal(exportsObj),
			localRequire,
			objVal(modObj),
			strVal(resolved.ID),
			strVal(dir),
		)
	})
	if err != nil {
		if _, isInt := err.(*moejs.InterruptedError); isInt {
			return moejs.Undefined(), err
		}
		if _, isEx := err.(*moejs.Exception); isEx {
			return moejs.Undefined(), err
		}
		return moejs.Undefined(), &moejs.Exception{Value: objVal(m.rt.newGoError(vm, err))}
	}

	// Both the exports read and the loaded write can run user code.
	// Keep the entry provisional until both succeed.
	exports, err := getProp(rlm, modObj, "exports")
	if err != nil {
		return moejs.Undefined(), err
	}
	if err := setProp(rlm, modObj, "loaded", moejs.Bool(true)); err != nil {
		return moejs.Undefined(), err
	}
	entry.loaded = true
	return exports, nil
}

const (
	maxCJSCacheEntries     = 256
	maxCJSCacheSourceBytes = 128 * 1024
)

type cjsCacheKey struct {
	filename string
	source   string
}

var (
	cjsCacheMu sync.RWMutex
	cjsCache   = make(map[cjsCacheKey]*bytecode.Function)
)

func compileCJSModule(filename, source string) (*bytecode.Function, error) {
	cacheable := len(source) <= maxCJSCacheSourceBytes
	var key cjsCacheKey
	if cacheable {
		key = cjsCacheKey{filename: filename, source: source}
		cjsCacheMu.RLock()
		if cached, ok := cjsCache[key]; ok {
			cjsCacheMu.RUnlock()
			return cached, nil
		}
		cjsCacheMu.RUnlock()
	}

	lineCount := countUserLines(source)
	wrapped := cjsWrapperHeader + source + cjsWrapperFooter

	parsed, err := syntax.ParseScript(filename, wrapped, syntax.Options{})
	if err != nil {
		ev := mapCJSSyntaxError(filename, lineCount, err)
		if looksLikeESM(source) {
			ev.Cause = fmt.Errorf("%w: %w", modules.ErrUnsupportedFormat, err)
			ev.Message += ` (hint: ESM import/export syntax is not supported. Use CommonJS require("...") and module.exports. To find modules, ` + discoverHint + ")"
		}
		return nil, ev
	}

	// Guard against unbalanced braces escaping the CommonJS module wrapper.
	if len(parsed.Body) != 1 {
		return nil, &EvalError{
			Kind:     ErrKindSyntax,
			Message:  "unexpected token (module wrapper boundary violation)",
			Filename: filename,
			Line:     1,
			Column:   1,
		}
	}
	exprStmt, ok := parsed.Body[0].(*syntax.ExprStmt)
	if !ok {
		return nil, &EvalError{
			Kind:     ErrKindSyntax,
			Message:  "unexpected module structure",
			Filename: filename,
			Line:     1,
			Column:   1,
		}
	}
	fnLit, ok := exprStmt.X.(*syntax.Function)
	if !ok || fnLit.IsAsync || fnLit.IsGenerator || fnLit.IsArrow || fnLit.Body == nil ||
		len(fnLit.Params) != 5 || fnLit.Rest != nil ||
		fnLit.Body.Pos != len(cjsWrapperHeader)-2 ||
		fnLit.Body.End != len(wrapped)-1 {
		return nil, &EvalError{
			Kind:     ErrKindSyntax,
			Message:  "unexpected token (module wrapper boundary mismatch)",
			Filename: filename,
			Line:     1,
			Column:   1,
		}
	}

	// Module callbacks can subscribe to the same promises as turn code.
	// Bind the gate outside the validated wrapper so the module still sees
	// exactly five CommonJS arguments, including in strict mode.
	wrapCommonJSWithAwaitGuard(parsed, exprStmt, fnLit, filename)

	compiled, err := compiler.CompileScript(parsed)
	if err != nil {
		return nil, mapCJSSyntaxError(filename, lineCount, err)
	}
	rebaseCommonJSBytecode(compiled, filename, source)

	if cacheable {
		cjsCacheMu.Lock()
		if len(cjsCache) >= maxCJSCacheEntries {
			clear(cjsCache)
		}
		cjsCache[key] = compiled
		cjsCacheMu.Unlock()
	}
	return compiled, nil
}

// looksLikeESM performs a lightweight lexical scan skipping comments, strings,
// templates, and regex literals while tracking ASI statement boundaries and member
// access (obj.import) to detect ECMAScript import/export statements, import.meta,
// or dynamic import().
func looksLikeESM(source string) bool {
	n := len(source)
	i := 0
	isIdentChar := func(b byte) bool {
		return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '$'
	}
	isWS := func(pos int) (int, bool) {
		if pos >= n {
			return 0, false
		}
		switch source[pos] {
		case ' ', '\t', '\v', '\f':
			return 1, true
		}
		if source[pos] < utf8.RuneSelf {
			return 0, false
		}
		r, sz := utf8.DecodeRuneInString(source[pos:])
		if r == '\u00A0' || r == '\uFEFF' || unicode.Is(unicode.Zs, r) {
			return sz, true
		}
		return 0, false
	}
	skipWSAndComments := func(pos int) int {
		for pos < n {
			if step, ok := isWS(pos); ok {
				pos += step
				continue
			}
			if step, ok := lineTerminatorAt(source, pos); ok {
				pos += step
				continue
			}
			c := source[pos]
			if c == '/' && pos+1 < n {
				if source[pos+1] == '/' {
					pos += 2
					for pos < n {
						if _, nl := lineTerminatorAt(source, pos); nl {
							break
						}
						pos++
					}
					continue
				}
				if source[pos+1] == '*' {
					pos += 2
					for pos+1 < n && (source[pos] != '*' || source[pos+1] != '/') {
						pos++
					}
					if pos+1 < n {
						pos += 2
					} else {
						pos = n
					}
					continue
				}
			}
			break
		}
		return pos
	}

	atStmtStart := true
	prevWasDot := false
	regexAllowed := true
	parenDepth := 0

	for i < n {
		c := source[i]
		// Line breaks act as ASI statement boundaries outside parenthesized expressions.
		if step, ok := lineTerminatorAt(source, i); ok {
			if parenDepth == 0 {
				atStmtStart = true
			}
			i += step
			continue
		}
		if step, ok := isWS(i); ok {
			i += step
			continue
		}
		// Comments or regex literal
		if c == '/' {
			if i+1 < n && source[i+1] == '/' {
				i += 2
				for i < n {
					if _, nl := lineTerminatorAt(source, i); nl {
						break
					}
					i++
				}
				continue
			}
			if i+1 < n && source[i+1] == '*' {
				i += 2
				for i+1 < n && (source[i] != '*' || source[i+1] != '/') {
					if step, nl := lineTerminatorAt(source, i); nl {
						if parenDepth == 0 {
							atStmtStart = true
						}
						i += step
						continue
					}
					i++
				}
				if i+1 < n {
					i += 2
				} else {
					i = n
				}
				continue
			}
			if regexAllowed {
				i++
				inClass := false
				for i < n {
					if _, nl := lineTerminatorAt(source, i); nl {
						break
					}
					ch := source[i]
					if ch == '\\' {
						i += 2
						continue
					}
					if ch == '[' {
						inClass = true
						i++
						continue
					}
					if ch == ']' && inClass {
						inClass = false
						i++
						continue
					}
					if ch == '/' && !inClass {
						i++
						for i < n && isIdentChar(source[i]) {
							i++
						}
						break
					}
					i++
				}
				atStmtStart = false
				prevWasDot = false
				regexAllowed = false
				continue
			}
			atStmtStart = false
			prevWasDot = false
			regexAllowed = true
			i++
			continue
		}
		// Skip string and template literals
		if c == '\'' || c == '"' || c == '`' {
			quote := c
			i++
			for i < n {
				if source[i] == '\\' {
					i += 2
					continue
				}
				if source[i] == quote {
					i++
					break
				}
				i++
			}
			atStmtStart = false
			prevWasDot = false
			regexAllowed = false
			continue
		}
		if c == ';' || c == '{' || c == '}' {
			atStmtStart = true
			prevWasDot = false
			regexAllowed = true
			i++
			continue
		}
		if c == '(' {
			parenDepth++
			atStmtStart = false
			prevWasDot = false
			regexAllowed = true
			i++
			continue
		}
		if c == ')' {
			if parenDepth > 0 {
				parenDepth--
			}
			atStmtStart = false
			prevWasDot = false
			regexAllowed = false
			i++
			continue
		}
		if c == '.' {
			// Spread/rest operator `...` is NOT member access (`...import("x")`).
			if i+2 < n && source[i+1] == '.' && source[i+2] == '.' {
				atStmtStart = false
				prevWasDot = false
				regexAllowed = true
				i += 3
				continue
			}
			atStmtStart = false
			prevWasDot = true
			regexAllowed = false
			i++
			continue
		}
		if isIdentChar(c) {
			start := i
			for i < n && isIdentChar(source[i]) {
				i++
			}
			word := source[start:i]
			next := skipWSAndComments(i)
			if !prevWasDot {
				if word == "import" && next < n {
					nc := source[next]
					// import(...) or import.meta anywhere (when not member access),
					// or import statement at statement start.
					if nc == '(' || nc == '.' {
						return true
					}
					if atStmtStart && (nc == '{' || nc == '*' || nc == '"' || nc == '\'' || isJSIdentStart(source, next)) {
						return true
					}
				}
				if word == "export" && atStmtStart && next < n {
					nc := source[next]
					if nc == '{' || nc == '*' || isJSIdentStart(source, next) {
						return true
					}
				}
			}
			atStmtStart = false
			prevWasDot = false
			switch word {
			case "return", "throw", "case", "in", "of", "typeof", "void", "delete", "new", "yield", "await", "else", "do":
				regexAllowed = true
			default:
				regexAllowed = false
			}
			continue
		}
		atStmtStart = false
		prevWasDot = false
		switch c {
		case ']', '+', '-':
			regexAllowed = (c != ']')
		case '[', ',', ':', '=', '!', '?', '&', '|', '^', '~', '*', '%', '<', '>':
			regexAllowed = true
		default:
			regexAllowed = false
		}
		i++
	}
	return false
}
