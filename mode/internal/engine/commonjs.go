package engine

import (
	"errors"
	"fmt"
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
	loaded      bool
	origin      string
	sourceBytes int
}

type resolveKey struct {
	fromID      string
	fromPkgRoot string
	spec        string
	discarded   bool // an escaped require from a failed caller cannot pin its successor
}

// moduleLoader implements a per-Runtime (per-Session) controlled CommonJS loader
// and cache. It is accessed exclusively on the Runtime's single event loop goroutine.
type moduleLoader struct {
	rt                 *Runtime
	reg                modules.Registry
	limits             modules.Limits
	cachedAvailable    []modules.ModuleInfo
	cachedPackages     []modules.ModuleInfo
	hasCachedAvailable bool
	loading            []string
	moduleCache
	reload *reloadAttempt
}

type moduleCache struct {
	cache          map[string]*cjsModule
	loadedPackages map[string]string
	resolvedIDs    map[resolveKey]string
	pendingIDs     map[resolveKey]string // cyclic reads awaiting successful target initialization
	cycles         [][]string
	loadedCount    int
	totalBytes     int
}

func newModuleLoader(rt *Runtime, reg modules.Registry, limits modules.Limits, precomputedAvailable []modules.ModuleInfo) *moduleLoader {
	var pkgs []modules.ModuleInfo
	for _, info := range precomputedAvailable {
		if info.Kind != "native" {
			pkgs = append(pkgs, info)
		}
	}
	return &moduleLoader{
		rt:                 rt,
		reg:                reg,
		limits:             limits.Normalize(),
		cachedAvailable:    precomputedAvailable,
		cachedPackages:     pkgs,
		hasCachedAvailable: true,
		moduleCache: moduleCache{
			cache:          make(map[string]*cjsModule),
			loadedPackages: make(map[string]string),
			resolvedIDs:    make(map[resolveKey]string),
			pendingIDs:     make(map[resolveKey]string),
		},
	}
}

func snapshotAvailableModules(reg modules.Registry) []modules.ModuleInfo {
	if reg == nil {
		return nil
	}
	if al, ok := reg.(modules.AvailableLister); ok {
		return al.ListAvailable()
	}
	native := reg.ListNative()
	out := make([]modules.ModuleInfo, 0, len(native))
	for _, name := range native {
		desc := ""
		if nm, ok := reg.LookupNative(name); ok && nm != nil {
			desc = nm.Description
		}
		out = append(out, modules.ModuleInfo{
			Name:        name,
			Kind:        "native",
			Description: desc,
		})
	}
	return out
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
			k.discarded = (!parent.loaded && m.cache[parent.id] != parent) ||
				(candidate != nil && candidate.aborted.Load())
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
	req := builtin("require(name)", "Load a registered module in this window. See require.available(), require.list() and require.reload(name)", methods.Get("require"))
	list := builtin("require.list()", "Return sorted IDs of modules currently loaded in this window",
		func(goja.FunctionCall) goja.Value {
			loaded := m.listLoaded()
			elems := make([]any, len(loaded))
			for i, id := range loaded {
				elems[i] = id
			}
			return vm.NewArray(elems...)
		})
	available := builtin("require.available()", "Return sorted names of modules available to require() in this window",
		func(goja.FunctionCall) goja.Value {
			avail := m.listAvailableInfos()
			elems := make([]any, len(avail))
			for i, info := range avail {
				elems[i] = info.Name
			}
			return vm.NewArray(elems...)
		})
	reload := builtin("require.reload(name)", "Reinitialize one loaded local module in this window. Old references and cached dependencies stay unchanged. Failure keeps the cache without retrying. External effects cannot be undone.", methods.Get("reload"))
	_ = req.DefineDataProperty("list", list, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE)
	_ = req.DefineDataProperty("available", available, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE)
	_ = req.DefineDataProperty("reload", reload, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE)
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
		if entry != nil && entry.loaded {
			ids = append(ids, strings.TrimPrefix(id, "native:"))
		}
	}
	slices.Sort(ids)
	return ids
}

func (m *moduleLoader) lookupLoadedPackage(name string) (*cjsModule, bool) {
	visible := m.visibleCache()
	// A package's internal helper can finish loading before its entry point.
	// Prefer the binding the window actually obtained with require(name).
	id, ok := visible.resolvedIDs[resolveKey{spec: name}]
	if !ok {
		id = visible.loadedPackages[name]
	}
	entry, ok := visible.cache[id]
	if !ok || entry == nil || !entry.loaded {
		return nil, false
	}
	return entry, true
}

func (m *moduleLoader) isAvailableLoaded(info modules.ModuleInfo) bool {
	if info.Kind == "native" {
		if entry, ok := m.visibleCache().cache["native:"+info.Name]; ok && entry != nil && entry.loaded {
			return true
		}
		return false
	}
	if _, ok := m.lookupLoadedPackage(info.Name); ok {
		return true
	}
	if entry, ok := m.visibleCache().cache[info.Name]; ok && entry != nil && entry.loaded {
		return true
	}
	return false
}

func (m *moduleLoader) listAvailableInfos() []modules.ModuleInfo {
	// For in-memory *modules.StaticRegistry, combine live in-memory native registrations
	// (no external I/O) with the off-loop precomputed virtual package list so post-New
	// RegisterNative* calls stay consistent across require(), help(), and require.available().
	if sr, ok := m.reg.(*modules.StaticRegistry); ok && sr != nil {
		seen := make(map[string]modules.ModuleInfo, len(m.cachedPackages)+8)
		for _, pkg := range m.cachedPackages {
			seen[pkg.Name] = pkg
		}
		for _, name := range sr.ListNative() {
			desc := ""
			if nm, ok := sr.LookupNative(name); ok && nm != nil {
				desc = nm.Description
			}
			seen[name] = modules.ModuleInfo{
				Name:        name,
				Kind:        "native",
				Description: desc,
			}
		}
		out := make([]modules.ModuleInfo, 0, len(seen))
		for _, info := range seen {
			out = append(out, info)
		}
		slices.SortFunc(out, func(a, b modules.ModuleInfo) int {
			return strings.Compare(a.Name, b.Name)
		})
		return out
	}
	if m.hasCachedAvailable {
		out := make([]modules.ModuleInfo, len(m.cachedAvailable))
		copy(out, m.cachedAvailable)
		return out
	}
	return snapshotAvailableModules(m.reg)
}

// Hints follow the same visible list as help.search. A loaded module or
// private overlay may be resolvable without being advertised by the host.
func (m *moduleLoader) visibleKind(name string) string {
	if m != nil && modules.ValidCatalogName(name) {
		for _, info := range m.listAvailableInfos() {
			if info.Name == name {
				return info.Kind
			}
		}
	}
	return ""
}

func (m *moduleLoader) visibleFunction(module, member string) *HostFunc {
	if m.visibleKind(module) != "native" {
		return nil
	}
	mod, ok := m.reg.LookupNative(module)
	if !ok || mod == nil {
		return nil
	}
	switch fn := mod.Exports[member].(type) {
	case *HostFunc:
		return fn
	case HostFunc:
		return &fn
	}
	return nil
}

func extractPackageNameFromPath(id, pkgRoot string) string {
	const marker = "/node_modules/"
	// When pkgRoot is known (directory package), preserve exact directory name
	// without stripping .js/.json/.cjs (a package directory may legally be named "foo.js").
	if pkgRoot != "" {
		if idx := strings.LastIndex(pkgRoot, marker); idx >= 0 {
			rest := strings.TrimSuffix(pkgRoot[idx+len(marker):], "/")
			if rest != "" {
				if strings.HasPrefix(rest, "@") {
					parts := strings.SplitN(rest, "/", 3)
					if len(parts) >= 2 {
						return parts[0] + "/" + parts[1]
					}
				} else {
					parts := strings.SplitN(rest, "/", 2)
					if len(parts) >= 1 && parts[0] != "" {
						return parts[0]
					}
				}
			}
		}
	}
	// Single-file package directly under /node_modules/<pkg>.(js|cjs|json).
	if id != "" {
		if idx := strings.LastIndex(id, marker); idx >= 0 {
			rest := id[idx+len(marker):]
			if rest != "" {
				stripSingleFileExt := func(name string) string {
					for _, ext := range []string{".js", ".cjs", ".json"} {
						if strings.HasSuffix(name, ext) {
							return strings.TrimSuffix(name, ext)
						}
					}
					return name
				}
				if strings.HasPrefix(rest, "@") {
					parts := strings.SplitN(rest, "/", 3)
					if len(parts) == 2 {
						return parts[0] + "/" + stripSingleFileExt(parts[1])
					}
					if len(parts) >= 3 {
						return parts[0] + "/" + parts[1]
					}
				} else {
					parts := strings.SplitN(rest, "/", 2)
					if len(parts) == 1 {
						return stripSingleFileExt(parts[0])
					}
					if len(parts) >= 2 && parts[0] != "" {
						return parts[0]
					}
				}
			}
		}
	}
	return ""
}

// A successful cyclic read pins the caller even before the target finishes.
// A later change to the package entry must not redirect a read or reload.
func (c *moduleCache) boundModule(key resolveKey) *cjsModule {
	if entry := c.cache[c.resolvedIDs[key]]; entry != nil {
		return entry
	}
	return c.cache[c.pendingIDs[key]]
}

// An exports getter can reenter the same caller and complete a different
// read first. Keep that binding, even if its target is still initializing.
func (c *moduleCache) bindRead(key resolveKey, entry *cjsModule) {
	if key.discarded || c.resolvedIDs[key] != "" || c.pendingIDs[key] != "" {
		return
	}
	if entry.loaded {
		c.resolvedIDs[key] = entry.id
	} else {
		c.pendingIDs[key] = entry.id
	}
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
		panic(vm.NewGoError(fmt.Errorf(
			"%w: max dependency depth %d exceeded while requiring %q (%s)",
			modules.ErrModuleLimitExceeded, m.limits.MaxDepth, spec, strings.Join(chain, " -> "),
		)))
	}
	if m.loadedCount >= m.limits.MaxModules {
		panic(vm.NewGoError(fmt.Errorf(
			"%w: max loaded modules %d exceeded while requiring %q (%s)",
			modules.ErrModuleLimitExceeded, m.limits.MaxModules, spec, resolved.ID,
		)))
	}
	sourceBytes := len(resolved.Source)
	if sourceBytes > m.limits.MaxTotalBytes-m.totalBytes {
		panic(vm.NewGoError(fmt.Errorf(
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
		panic(vm.NewGoError(fmt.Errorf("%w: unknown module kind for %q", modules.ErrUnsupportedFormat, spec)))
	}
	if resolved.Kind != modules.KindNative {
		if pkgName := extractPackageNameFromPath(resolved.ID, resolved.PackageRoot); pkgName != "" {
			if _, exists := m.loadedPackages[pkgName]; !exists {
				m.loadedPackages[pkgName] = resolved.ID
			}
		}
	}
	m.bindRead(key, m.cache[resolved.ID])
	succeeded = true
	return exports
}

// Only JS publishes a partial module. A nested reload may have replaced
// the cache maps while sharing this initializing entry.
func (c *moduleCache) finishJS(entry *cjsModule) {
	if c.cache[entry.id] != entry {
		return
	}
	if !entry.loaded {
		delete(c.cache, entry.id)
		// A completed dependency can already have promoted the failed
		// caller's cyclic read. A retry at the same ID starts unbound.
		for key := range c.resolvedIDs {
			if key.fromID == entry.id {
				delete(c.resolvedIDs, key)
			}
		}
	}
	for key, target := range c.pendingIDs {
		if !entry.loaded && key.fromID == entry.id {
			delete(c.pendingIDs, key)
			continue
		}
		if target != entry.id {
			continue
		}
		if entry.loaded {
			c.resolvedIDs[key] = entry.id
		}
		delete(c.pendingIDs, key)
	}
}

func (m *moduleLoader) wrapResolveError(vm *goja.Runtime, spec string, err error) *goja.Object {
	// Never expose a loader's error value or exported Unwrap method to JS.
	// Keep only the fixed diagnostic on the JS-facing error.
	message := "cannot load module (hint: " + discoverHint + ")"
	switch {
	case errors.Is(err, modules.ErrModuleNotFound):
		message = fmt.Sprintf("%s: %s (hint: %s)", ErrCapabilityNotFound, modules.ErrModuleNotFound, m.rt.requireHint(spec))
		err = errors.Join(ErrCapabilityNotFound, err)
	case errors.Is(err, modules.ErrInvalidSpecifier):
		message = fmt.Sprintf("%s: use a virtual CommonJS name (hint: %s)", modules.ErrInvalidSpecifier, discoverHint)
	case errors.Is(err, modules.ErrUnsupportedFormat):
		message = fmt.Sprintf("%s: CommonJS only (hint: %s)", modules.ErrUnsupportedFormat, discoverHint)
	case errors.Is(err, modules.ErrSubpathNotExported):
		message = fmt.Sprintf("%s (hint: %s)", modules.ErrSubpathNotExported, discoverHint)
	}
	return vm.NewGoError(&moduleResolutionError{message: message, cause: err})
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
		sourceBytes: len(resolved.Source),
		moduleObj:   obj,
		loaded:      loaded,
	}
}

func (m *moduleLoader) loadNative(vm *goja.Runtime, resolved *modules.ResolvedModule) goja.Value {
	expObj, err := m.rt.BindNativeExports(vm, resolved.Native.Name, resolved.Native.Exports)
	if err != nil {
		panic(vm.NewGoError(fmt.Errorf("failed to bind registered module %q: %w", resolved.Native.Name, err)))
	}
	m.rt.recordModuleDoc(expObj, moduleDoc{
		Name:        resolved.Native.Name,
		Description: resolved.Native.Description,
	})

	m.cache[resolved.ID] = newCJSModule(vm, resolved, expObj, true)
	return expObj
}

func (m *moduleLoader) loadJSON(vm *goja.Runtime, resolved *modules.ResolvedModule) goja.Value {
	if m.rt.jsonParseFn == nil {
		panic(vm.NewGoError(fmt.Errorf("failed to parse JSON module %q: JSON.parse unavailable", resolved.ID)))
	}
	val, err := m.rt.jsonParseFn(goja.Undefined(), vm.ToValue(string(resolved.Source)))
	if err != nil {
		panic(vm.NewGoError(fmt.Errorf("failed to parse JSON module %q: %w", resolved.ID, err)))
	}

	m.cache[resolved.ID] = newCJSModule(vm, resolved, val, true)
	return val
}

func (m *moduleLoader) loadJS(vm *goja.Runtime, resolved *modules.ResolvedModule) goja.Value {
	source := string(resolved.Source)
	compiled, err := compileCJSModule(resolved.ID, source)
	if err != nil {
		panic(vm.NewGoError(err))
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
		panic(vm.NewGoError(err))
	}
	fn, ok := goja.AssertFunction(fnVal)
	if !ok {
		panic(vm.NewGoError(fmt.Errorf("compiled module %q did not evaluate to function", resolved.ID)))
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
		panic(vm.NewGoError(err))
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

	compiled, err := goja.CompileAST(prg, false)
	if err != nil {
		return nil, mapCompileError(filename, lineCount, len(cjsWrapperHeader), err)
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
