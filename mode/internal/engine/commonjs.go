package engine

import (
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/dop251/goja"
	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/parser"
	"github.com/klarkxy/doro/mode/internal/modules"
)

const (
	// Keep real filenames and lines even in Error.stack read directly by JS.
	cjsWrapperHeader  = "(function(exports, require, module, __filename, __dirname) { "
	cjsWrapperFooter  = "\n})"
	maxRecordedCycles = 32
)

type cjsModule struct {
	id          string
	packageRoot string
	moduleObj   *goja.Object
	native      *modules.NativeModule // registration bound to this instance
	loaded      bool
	origin      string
	sourceBytes int
	packageHelp *modules.PackageHelp
	pins        map[string]string // used only after this instance is discarded
}

// moduleLoader implements a per-Runtime (per-Session) controlled CommonJS loader
// and cache. It is accessed exclusively on the Runtime's single event loop goroutine.
type moduleLoader struct {
	rt                 *Runtime
	reg                modules.Registry
	limits             modules.Limits
	cachedAvailable    []modules.ModuleInfo
	cachedNativeCount  int
	catalogClipped     bool
	cachedPackages     []modules.ModuleInfo
	hasCachedAvailable bool
	discoveryHints     catalogHints
	loading            []string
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
	if _, listed := reg.(modules.AvailableLister); !listed {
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

func (m *moduleLoader) makeRequireFunc(vm *goja.Runtime, parent *cjsModule) goja.Value {
	builtin := func(name, description string, fn any) *goja.Object {
		obj := vm.ToValue(fn).ToObject(vm)
		doc := hostDoc{Name: name, Description: description, Sync: true, Builtin: true}
		if parent == nil {
			m.rt.recordHostDoc(obj, doc)
		} else if _, err := m.rt.setRequireDoc(goja.Undefined(), obj, vm.ToValue(doc)); err != nil {
			panic(err)
		}
		return obj
	}
	var candidate *evalScope
	if m.reload != nil {
		candidate = m.reload.calls
	}
	key := func(call goja.FunctionCall, name string) resolveKey {
		arg := call.Argument(0)
		var k resolveKey
		if goja.IsString(arg) {
			k.spec = strings.TrimSpace(arg.String())
		}
		if k.spec == "" {
			panic(vm.NewTypeError(name + "() expects a non-empty module name string (hint: " + discoverHint + ")"))
		}
		if parent != nil {
			k.fromID, k.fromPkgRoot = parent.id, parent.packageRoot
			// A dependency can finish before the enclosing reload rolls back.
			if (!parent.loaded && m.cache[parent.id] != parent) || (candidate != nil && candidate.aborted.Load()) {
				k.discarded = parent
			}
		}
		return k
	}
	nativeRequire := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		return m.requireFrom(vm, key(call, "require"))
	})
	nativeReload := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		return m.reloadFrom(vm, key(call, "require.reload"))
	})
	wrapped, err := m.rt.wrapRequire(goja.Undefined(), nativeRequire, nativeReload)
	if err != nil {
		panic(err)
	}
	methods := wrapped.ToObject(vm)
	req := builtin("require(name)", "Load a registered module in this window. See require.available(), require.resolve(name) for a help ID, require.list() and require.reload(name)", methods.Get("require"))
	list := builtin("require.list()", "Return sorted loaded IDs (public native names and virtual CommonJS paths). Use require.resolve(name) for a help ID.",
		func(goja.FunctionCall) goja.Value {
			loaded := m.listLoaded()
			elems := make([]any, len(loaded))
			for i, id := range loaded {
				elems[i] = id
			}
			return vm.NewArray(elems...)
		})
	available := builtin("require.available()", "List visible module names without loading them. Packages reflect the VM startup snapshot.",
		func(goja.FunctionCall) goja.Value {
			var elems []any
			for info := range m.visibleModules {
				elems = append(elems, info.Name)
			}
			return vm.NewArray(elems...)
		})
	reload := builtin("require.reload(name)", "Reinitialize one loaded local module in this window. Old references and cached dependencies stay unchanged. Failure keeps the cache without retrying. External effects cannot be undone.", methods.Get("reload"))
	_ = req.DefineDataProperty("list", list, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE)
	_ = req.DefineDataProperty("available", available, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE)
	_ = req.DefineDataProperty("reload", reload, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE)
	m.installResolve(vm, req, parent != nil)
	return req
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
		if entry == nil || !entry.loaded {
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
	return entry, entry != nil && entry.loaded && entry.native == nil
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

func (m *moduleLoader) requireFrom(vm *goja.Runtime, key resolveKey) goja.Value {
	if cached := m.boundModule(key); cached != nil {
		return m.cachedExports(cached)
	}
	resolved, err := modules.Resolve(m.reg, key.fromID, key.fromPkgRoot, key.spec)
	if err != nil {
		panic(m.wrapResolveError(vm, key.spec, err))
	}
	if cached := m.cache[resolved.ID]; cached != nil {
		exports := m.cachedExports(cached)
		m.bindRead(key, cached)
		return exports
	}
	return m.loadResolved(vm, key, resolved)
}

func (m *moduleLoader) cachedExports(entry *cjsModule) goja.Value {
	if !entry.loaded && len(m.cycles) < maxRecordedCycles {
		chain := append(append([]string(nil), m.loading...), entry.id)
		m.cycles = append(m.cycles, chain)
	}
	return entry.moduleObj.Get("exports")
}

func (m *moduleLoader) loadResolved(vm *goja.Runtime, key resolveKey, resolved *modules.ResolvedModule) goja.Value {
	spec := key.spec
	// Enforce dependency depth, module count, and total loaded bytes limits before loading.
	if len(m.loading) >= m.limits.MaxDepth {
		chain := append(append([]string(nil), m.loading...), resolved.ID)
		panic(m.rt.newGoError(vm, fmt.Errorf(
			"%w: max dependency depth %d exceeded while requiring %q (%s)",
			modules.ErrModuleLimitExceeded, m.limits.MaxDepth, spec, strings.Join(chain, " -> "),
		)))
	}
	if m.loadedCount >= m.limits.MaxModules {
		panic(m.rt.newGoError(vm, fmt.Errorf(
			"%w: max loaded modules %d exceeded while requiring %q (%s)",
			modules.ErrModuleLimitExceeded, m.limits.MaxModules, spec, resolved.ID,
		)))
	}
	sourceBytes := len(resolved.Source)
	if sourceBytes > m.limits.MaxTotalBytes-m.totalBytes {
		panic(m.rt.newGoError(vm, fmt.Errorf(
			"%w: max total module bytes %d exceeded while requiring %q (%s, %d bytes)",
			modules.ErrModuleLimitExceeded, m.limits.MaxTotalBytes, spec, resolved.ID, sourceBytes,
		)))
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

	var exports goja.Value
	switch resolved.Kind {
	case modules.KindNative:
		exports = m.loadNative(vm, resolved)
	case modules.KindJSON:
		exports = m.loadJSON(vm, resolved)
	case modules.KindJS:
		exports = m.loadJS(vm, resolved)
	default:
		panic(m.rt.newGoError(vm, fmt.Errorf("%w: unknown module kind for %q", modules.ErrUnsupportedFormat, spec)))
	}
	if resolved.Kind != modules.KindNative {
		m.recordPackageHelp(vm, resolved, exports)
	}
	m.bindRead(key, m.cache[resolved.ID])
	succeeded = true
	return exports
}

func (m *moduleLoader) wrapResolveError(vm *goja.Runtime, spec string, err error) *goja.Object {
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
	}
	return m.rt.newGoError(vm, &moduleResolutionError{message: message, cause: err})
}

type moduleResolutionError struct {
	message string
	cause   error
}

func (e *moduleResolutionError) Error() string { return e.message }

// Only a Go-side diagnostic can traverse the original error chain.
type moduleResolutionCause struct{ *moduleResolutionError }

func (e *moduleResolutionCause) Unwrap() error { return e.cause }

func newCJSModule(vm *goja.Runtime, resolved *modules.ResolvedModule, exports goja.Value, loaded bool) *cjsModule {
	// Define own, mutable CommonJS metadata without invoking inherited setters.
	obj := vm.NewObject()
	define := func(name string, value goja.Value) {
		_ = obj.DefineDataProperty(name, value, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE)
	}
	id := vm.ToValue(resolved.ID)
	define("id", id)
	define("filename", id)
	define("exports", exports)
	define("loaded", vm.ToValue(loaded))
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

func (m *moduleLoader) loadNative(vm *goja.Runtime, resolved *modules.ResolvedModule) goja.Value {
	// A custom registry may reuse both the returned struct and its export
	// map on the very next lookup. Bind and retain the same snapshot. Keep
	// Discover itself live, without snapshotting its operation list.
	// StaticRegistry.LookupNative already returns an owned copy.
	if _, static := m.reg.(*modules.StaticRegistry); !static {
		owned := *resolved.Native
		owned.Exports = maps.Clone(owned.Exports)
		resolved.Native = &owned
	}
	expObj, err := m.rt.BindNativeExports(vm, resolved.Native.Name, resolved.Native.Exports)
	if err != nil {
		panic(m.rt.newGoError(vm, fmt.Errorf("failed to bind registered module %q: %w", resolved.Native.Name, err)))
	}
	m.rt.bindLazyHelp(vm, resolved.Native.Name, expObj)
	m.rt.recordModuleDoc(expObj, moduleDoc{Name: resolved.Native.Name})

	m.cache[resolved.ID] = newCJSModule(vm, resolved, expObj, true)
	return expObj
}

func (m *moduleLoader) loadJSON(vm *goja.Runtime, resolved *modules.ResolvedModule) goja.Value {
	if m.rt.jsonParseFn == nil {
		panic(m.rt.newGoError(vm, fmt.Errorf("failed to parse JSON module %q: JSON.parse unavailable", resolved.ID)))
	}
	val, err := m.rt.jsonParseFn(goja.Undefined(), vm.ToValue(string(resolved.Source)))
	if err != nil {
		panic(m.rt.newGoError(vm, fmt.Errorf("failed to parse JSON module %q: %w", resolved.ID, err)))
	}

	m.cache[resolved.ID] = newCJSModule(vm, resolved, val, true)
	return val
}

func (m *moduleLoader) loadJS(vm *goja.Runtime, resolved *modules.ResolvedModule) goja.Value {
	source := string(resolved.Source)
	compiled, err := compileCJSModule(resolved.ID, source)
	if err != nil {
		panic(m.rt.newGoError(vm, err))
	}

	fnVal, err := vm.RunProgram(compiled)
	if err != nil {
		var intErr *goja.InterruptedError
		if errors.As(err, &intErr) {
			panic(intErr)
		}
		var stackErr *goja.StackOverflowError
		if errors.As(err, &stackErr) {
			panic(stackErr)
		}
		var ex *goja.Exception
		if errors.As(err, &ex) {
			panic(ex)
		}
		panic(m.rt.newGoError(vm, err))
	}
	factory, ok := goja.AssertFunction(fnVal)
	if !ok {
		panic(m.rt.newGoError(vm, fmt.Errorf("invalid module factory for %q", resolved.ID)))
	}
	fnVal, err = factory(goja.Undefined(), m.rt.makeAwaitGuard(vm))
	if err != nil {
		panic(err)
	}
	fn, ok := goja.AssertFunction(fnVal)
	if !ok {
		panic(m.rt.newGoError(vm, fmt.Errorf("compiled module %q did not evaluate to function", resolved.ID)))
	}

	exportsObj := vm.NewObject()
	entry := newCJSModule(vm, resolved, exportsObj, false)
	modObj := entry.moduleObj
	localRequire := m.makeRequireFunc(vm, entry)

	// Publish partial exports for cycles and clean up only this instance.
	m.cache[resolved.ID] = entry
	m.loading = append(m.loading, resolved.ID)
	defer func() {
		m.loading = m.loading[:len(m.loading)-1]
		m.finishJS(entry)
	}()

	dir := path.Dir(resolved.ID)
	_, err = fn(
		exportsObj,
		exportsObj,
		localRequire,
		modObj,
		vm.ToValue(resolved.ID),
		vm.ToValue(dir),
	)
	if err != nil {
		var intErr *goja.InterruptedError
		if errors.As(err, &intErr) {
			panic(intErr)
		}
		var stackErr *goja.StackOverflowError
		if errors.As(err, &stackErr) {
			panic(stackErr)
		}
		var ex *goja.Exception
		if errors.As(err, &ex) {
			panic(ex)
		}
		panic(m.rt.newGoError(vm, err))
	}

	// Both the exports read and the loaded write can run user code.
	// Keep the entry provisional until both succeed.
	exports := modObj.Get("exports")
	if err := modObj.Set("loaded", true); err != nil {
		panic(err)
	}
	entry.loaded = true
	return exports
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
	cjsCache   = make(map[cjsCacheKey]*goja.Program)
)

func compileCJSModule(filename, source string) (*goja.Program, error) {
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

	prg, err := parser.ParseFile(nil, filename, wrapped, 0, parser.WithDisableSourceMaps)
	if err != nil {
		ev := mapParseError(filename, lineCount, len(cjsWrapperHeader), err)
		if looksLikeESM(source) {
			ev.Cause = fmt.Errorf("%w: %w", modules.ErrUnsupportedFormat, err)
			ev.Message += ` (hint: ESM import/export syntax is not supported. Use CommonJS require("...") and module.exports. To find modules, ` + discoverHint + ")"
		}
		return nil, ev
	}

	// Guard against unbalanced braces escaping the CommonJS module wrapper.
	if len(prg.Body) != 1 {
		return nil, &EvalError{
			Kind:     ErrKindSyntax,
			Message:  "unexpected token (module wrapper boundary violation)",
			Filename: filename,
			Line:     1,
			Column:   1,
		}
	}
	exprStmt, ok := prg.Body[0].(*ast.ExpressionStatement)
	if !ok {
		return nil, &EvalError{
			Kind:     ErrKindSyntax,
			Message:  "unexpected module structure",
			Filename: filename,
			Line:     1,
			Column:   1,
		}
	}
	fnLit, ok := exprStmt.Expression.(*ast.FunctionLiteral)
	if !ok || fnLit.Async || fnLit.Body == nil ||
		fnLit.ParameterList == nil || len(fnLit.ParameterList.List) != 5 ||
		int(fnLit.Body.LeftBrace) != len(cjsWrapperHeader)-1 ||
		int(fnLit.Body.RightBrace) != len(wrapped)-1 {
		return nil, &EvalError{
			Kind:     ErrKindSyntax,
			Message:  "unexpected token (module wrapper boundary mismatch)",
			Filename: filename,
			Line:     1,
			Column:   1,
		}
	}

	rebaseCommonJS(prg, fnLit, source)
	// Module callbacks can subscribe to the same promises as turn code.
	// Bind the gate outside the validated wrapper so the module still sees
	// exactly five CommonJS arguments, including in strict mode.
	rewriteStmtAwaits(fnLit.Body)
	pos := fnLit.Idx0()
	exprStmt.Expression = &ast.ArrowFunctionLiteral{
		Start: pos,
		ParameterList: &ast.ParameterList{
			Opening: pos,
			List: []*ast.Binding{
				{Target: &ast.Identifier{Name: awaitGuardName, Idx: pos}},
			},
			Closing: pos,
		},
		Body: &ast.ExpressionBody{Expression: fnLit},
		End:  fnLit.Idx1(),
	}
	compiled, err := goja.CompileAST(prg, false)
	if err != nil {
		return nil, mapCompileError(filename, 0, err)
	}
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
	isLineSep := func(pos int) (int, bool) {
		if pos >= n {
			return 0, false
		}
		if source[pos] == '\n' || source[pos] == '\r' {
			return 1, true
		}
		// UTF-8 for U+2028 (E2 80 A8) and U+2029 (E2 80 A9)
		if pos+2 < n && source[pos] == 0xE2 && source[pos+1] == 0x80 && (source[pos+2] == 0xA8 || source[pos+2] == 0xA9) {
			return 3, true
		}
		return 0, false
	}
	skipWSAndComments := func(pos int) int {
		for pos < n {
			c := source[pos]
			if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
				pos++
				continue
			}
			if step, ok := isLineSep(pos); ok {
				pos += step
				continue
			}
			if c == '/' && pos+1 < n {
				if source[pos+1] == '/' {
					pos += 2
					for pos < n {
						if _, nl := isLineSep(pos); nl {
							break
						}
						pos++
					}
					continue
				}
				if source[pos+1] == '*' {
					pos += 2
					for pos+1 < n && !(source[pos] == '*' && source[pos+1] == '/') {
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
		if step, ok := isLineSep(i); ok {
			if parenDepth == 0 {
				atStmtStart = true
			}
			i += step
			continue
		}
		if c == ' ' || c == '\t' {
			i++
			continue
		}
		// Comments or regex literal
		if c == '/' {
			if i+1 < n && source[i+1] == '/' {
				i += 2
				for i < n {
					if _, nl := isLineSep(i); nl {
						break
					}
					i++
				}
				continue
			}
			if i+1 < n && source[i+1] == '*' {
				i += 2
				for i+1 < n && !(source[i] == '*' && source[i+1] == '/') {
					if step, nl := isLineSep(i); nl {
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
					if _, nl := isLineSep(i); nl {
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
					if atStmtStart && (nc == '{' || nc == '*' || nc == '"' || nc == '\'' || isIdentChar(nc)) {
						return true
					}
				}
				if word == "export" && atStmtStart && next < n {
					nc := source[next]
					if nc == '{' || nc == '*' || isIdentChar(nc) {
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
