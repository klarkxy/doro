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
	cjsWrapperHeader  = "(function(exports, require, module, __filename, __dirname) {\n"
	cjsWrapperFooter  = "\n})"
	maxRecordedCycles = 32
)

type cjsModule struct {
	id          string
	packageRoot string
	moduleObj   *goja.Object
	native      *modules.NativeModule // registration bound to this instance
	loaded      bool
	packageHelp *modules.PackageHelp
}

type resolveKey struct {
	fromID      string
	fromPkgRoot string
	spec        string
}

// moduleLoader implements a per-Runtime (per-Session) controlled CommonJS loader
// and cache. It is accessed exclusively on the Runtime's single event loop goroutine.
type moduleLoader struct {
	rt                 *Runtime
	reg                modules.Registry
	limits             modules.Limits
	cachedAvailable    []modules.ModuleInfo
	cachedNativeCount  int
	cachedPackages     []modules.ModuleInfo
	hasCachedAvailable bool
	cache              map[string]*cjsModule
	discoveryHint      discoveryRange
	loadedPackages     map[string]string
	resolvedIDs        map[resolveKey]string
	loading            []string
	cycles             [][]string
	loadedCount        int
	totalBytes         int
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
		cachedNativeCount:  len(precomputedAvailable) - len(pkgs),
		cachedPackages:     pkgs,
		hasCachedAvailable: true,
		cache:              make(map[string]*cjsModule),
		loadedPackages:     make(map[string]string),
		resolvedIDs:        make(map[resolveKey]string),
	}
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
	reqVal := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		var spec string
		if goja.IsString(call.Argument(0)) {
			spec = strings.TrimSpace(call.Argument(0).String())
		}
		if spec == "" {
			panic(vm.NewTypeError("require() expects a non-empty module name string (hint: " + discoverHint + ")"))
		}
		return m.requireFrom(vm, parent, spec)
	})

	if reqObj, ok := reqVal.(*goja.Object); ok {
		m.rt.recordHostDoc(reqObj, hostDoc{
			Name:        "require(name)",
			Description: "Load a registered native or virtual CommonJS module; see require.available() and require.list()",
			Sync:        true,
			Builtin:     true,
		})
		listFn := vm.ToValue(func(goja.FunctionCall) goja.Value {
			loaded := m.listLoaded()
			elems := make([]any, len(loaded))
			for i, id := range loaded {
				elems[i] = id
			}
			return vm.NewArray(elems...)
		})
		if listObj, ok := listFn.(*goja.Object); ok {
			m.rt.recordHostDoc(listObj, hostDoc{
				Name:        "require.list()",
				Description: "Return sorted IDs of modules currently loaded in this window",
				Sync:        true,
				Builtin:     true,
			})
		}
		availFn := vm.ToValue(func(goja.FunctionCall) goja.Value {
			var elems []any
			for info := range m.visibleModules {
				elems = append(elems, info.Name)
			}
			return vm.NewArray(elems...)
		})
		if availObj, ok := availFn.(*goja.Object); ok {
			m.rt.recordHostDoc(availObj, hostDoc{
				Name:        "require.available()",
				Description: "Return sorted names of modules available to require() in this window",
				Sync:        true,
				Builtin:     true,
			})
		}
		_ = reqObj.DefineDataProperty("list", listFn, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE)
		_ = reqObj.DefineDataProperty("available", availFn, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE)
	}
	return reqVal
}

func (m *moduleLoader) listLoaded() []string {
	ids := make([]string, 0, len(m.cache))
	for id, entry := range m.cache {
		if entry != nil && entry.loaded {
			ids = append(ids, strings.TrimPrefix(id, "native:"))
		}
	}
	slices.Sort(ids)
	return ids
}

func (m *moduleLoader) lookupLoadedPackage(name string) (*cjsModule, bool) {
	id, ok := m.loadedPackages[name]
	if !ok {
		return nil, false
	}
	entry, ok := m.cache[id]
	if !ok || entry == nil || !entry.loaded {
		return nil, false
	}
	return entry, true
}

func (m *moduleLoader) availableStatus(info modules.ModuleInfo) string {
	id := info.Name
	if info.Kind == "native" {
		id = "native:" + info.Name
	} else if info.Help != nil {
		// A nested dependency or another file in this package may have
		// populated loadedPackages first. Only trust the documented entry.
		id = modules.HelpEntryID(info.Help)
		actual := m.resolvedIDs[resolveKey{spec: info.Name}]
		if id == "" || (actual != "" && actual != id) {
			return "startup snapshot only"
		}
		if entry := m.cache[id]; entry != nil && entry.loaded && !modules.SameHelpEntry(entry.packageHelp, info.Help) {
			return "startup snapshot only"
		}
	} else if _, ok := m.lookupLoadedPackage(info.Name); ok {
		return "loaded"
	}
	if entry := m.cache[id]; entry != nil && entry.loaded {
		return "loaded"
	}
	return ""
}

// Consume each borrowed registration before the next registry lookup.
func (m *moduleLoader) visibleModules(yield func(modules.ModuleInfo, *modules.NativeModule) bool) {
	scope := m.rt.getScope(m.rt.loop.CurrentExecScope())
	infos := m.availableInfos(scope)
	for i, candidate := range infos {
		if scope.catalogCanceled() {
			return
		}
		if !modules.ValidCatalogName(candidate.Name) {
			continue
		}
		if info, mod := resolveCatalogCandidate(infos, i, m.reg, m.catalogNative); info.Kind != "" && !yield(info, mod) {
			return
		}
	}
}

func (m *moduleLoader) availableInfos(scope *evalScope) []modules.ModuleInfo {
	if scope.catalogCanceled() {
		return nil
	}
	// Only a direct StaticRegistry advertises live native registrations.
	// Package visibility remains the off-loop startup snapshot.
	if sr, ok := m.reg.(*modules.StaticRegistry); ok && sr != nil {
		seen := modules.NativeCatalogInfo(sr, scope.catalogCanceled)
		for _, pkg := range m.cachedPackages {
			if scope.catalogCanceled() {
				return nil
			}
			if _, native := seen[pkg.Name]; !native || m.resolvedPackage(pkg.Name) {
				seen[pkg.Name] = pkg
			}
		}
		out := make([]modules.ModuleInfo, 0, len(seen))
		for _, info := range seen {
			if scope.catalogCanceled() {
				return nil
			}
			if entry := m.cache["native:"+info.Name]; info.Kind == "native" && entry != nil && entry.native != nil {
				info.Description = entry.native.Description
			}
			out = append(out, info)
		}
		if scope.catalogCanceled() {
			return nil
		}
		return sortedModuleInfos(out)
	}
	if m.hasCachedAvailable {
		return m.cachedAvailable
	}
	return snapshotAvailableModules(m.reg)
}

// Hints follow the same visible list as help.search. A loaded module or
// private overlay may be resolvable without being advertised by the host.
func (m *moduleLoader) visibleModule(name string) (modules.ModuleInfo, *modules.NativeModule) {
	if m == nil || !modules.ValidCatalogName(name) {
		return modules.ModuleInfo{}, nil
	}
	scope := m.rt.getScope(m.rt.loop.CurrentExecScope())
	if scope.catalogCanceled() {
		return modules.ModuleInfo{}, nil
	}
	// A direct static registry publishes every native. Look up just this
	// registration, then fall back to the sorted startup package snapshot.
	infos := m.cachedAvailable
	_, static := m.reg.(*modules.StaticRegistry)
	if static {
		if mod, ok := m.catalogNative(name); ok && mod != nil {
			return modules.ModuleInfo{Name: name, Kind: "native", Description: mod.Description}, mod
		}
		infos = m.cachedPackages
	}
	i, found := slices.BinarySearchFunc(infos, name, func(info modules.ModuleInfo, key string) int {
		return strings.Compare(info.Name, key)
	})
	if !found {
		return modules.ModuleInfo{}, nil
	}
	if static {
		return infos[i], nil
	}
	return resolveCatalogCandidate(infos, i, m.reg, m.catalogNative)
}

func (m *moduleLoader) visibleKind(name string) string {
	info, _ := m.visibleModule(name)
	return info.Kind
}

func (m *moduleLoader) visibleFunction(module, member string) *HostFunc {
	_, mod := m.visibleModule(module)
	if mod == nil {
		return nil
	}
	return hostFunction(mod.Exports[member])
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

func (m *moduleLoader) requireFrom(vm *goja.Runtime, parent *cjsModule, spec string) goja.Value {
	fromID := ""
	fromPkgRoot := ""
	if parent != nil {
		fromID = parent.id
		fromPkgRoot = parent.packageRoot
	}

	key := resolveKey{fromID: fromID, fromPkgRoot: fromPkgRoot, spec: spec}
	if cachedID, ok := m.resolvedIDs[key]; ok {
		if cached, exists := m.cache[cachedID]; exists {
			if !cached.loaded && len(m.cycles) < maxRecordedCycles {
				chain := make([]string, 0, len(m.loading)+1)
				chain = append(chain, m.loading...)
				chain = append(chain, cachedID)
				m.cycles = append(m.cycles, chain)
			}
			return cached.moduleObj.Get("exports")
		}
		delete(m.resolvedIDs, key)
	}

	resolved, err := modules.Resolve(m.reg, fromID, fromPkgRoot, spec)
	if err != nil {
		panic(m.wrapResolveError(vm, spec, err))
	}

	// Return cached module (or partial module.exports on circular dependency).
	if cached, ok := m.cache[resolved.ID]; ok {
		if !cached.loaded && len(m.cycles) < maxRecordedCycles {
			chain := make([]string, 0, len(m.loading)+1)
			chain = append(chain, m.loading...)
			chain = append(chain, resolved.ID)
			m.cycles = append(m.cycles, chain)
		}
		if cached.loaded {
			m.resolvedIDs[key] = resolved.ID
		}
		return cached.moduleObj.Get("exports")
	}

	// Enforce dependency depth, module count, and total loaded bytes limits before loading.
	if len(m.loading) >= m.limits.MaxDepth {
		chain := append(append([]string(nil), m.loading...), resolved.ID)
		panic(vm.NewGoError(fmt.Errorf(
			"%w: max dependency depth %d exceeded while requiring %q (%s)",
			modules.ErrModuleLimitExceeded, m.limits.MaxDepth, spec, strings.Join(chain, " -> "),
		)))
	}
	if m.loadedCount+1 > m.limits.MaxModules {
		panic(vm.NewGoError(fmt.Errorf(
			"%w: max loaded modules %d exceeded while requiring %q (%s)",
			modules.ErrModuleLimitExceeded, m.limits.MaxModules, spec, resolved.ID,
		)))
	}
	sourceBytes := len(resolved.Source)
	if m.totalBytes+sourceBytes > m.limits.MaxTotalBytes {
		panic(vm.NewGoError(fmt.Errorf(
			"%w: max total module bytes %d exceeded while requiring %q (%s, %d bytes)",
			modules.ErrModuleLimitExceeded, m.limits.MaxTotalBytes, spec, resolved.ID, sourceBytes,
		)))
	}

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
		m.recordPackageHelp(vm, resolved, exports)
		if pkgName := extractPackageNameFromPath(resolved.ID, resolved.PackageRoot); pkgName != "" {
			if _, exists := m.loadedPackages[pkgName]; !exists {
				m.loadedPackages[pkgName] = resolved.ID
			}
		}
	}
	m.resolvedIDs[key] = resolved.ID
	return exports
}

func (m *moduleLoader) wrapResolveError(vm *goja.Runtime, spec string, err error) *goja.Object {
	// Specifiers and resolver diagnostics can include private paths or input
	// values. Preserve the public error categories without repeating either.
	switch {
	case errors.Is(err, modules.ErrModuleNotFound):
		return vm.NewGoError(fmt.Errorf("%w: %w (hint: %s)", ErrCapabilityNotFound, modules.ErrModuleNotFound, m.rt.requireHint(spec)))
	case errors.Is(err, modules.ErrInvalidSpecifier):
		return vm.NewGoError(fmt.Errorf("%w: use a virtual CommonJS name (hint: %s)", modules.ErrInvalidSpecifier, discoverHint))
	case errors.Is(err, modules.ErrUnsupportedFormat):
		return vm.NewGoError(fmt.Errorf("%w: CommonJS only (hint: %s)", modules.ErrUnsupportedFormat, discoverHint))
	}
	chainSuffix := ""
	if len(m.loading) > 0 {
		chainSuffix = fmt.Sprintf(" (required from %s)", strings.Join(m.loading, " -> "))
	}
	return vm.NewGoError(fmt.Errorf("cannot load module %q%s: %w", spec, chainSuffix, err))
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
		panic(vm.NewGoError(fmt.Errorf("failed to bind registered module %q: %w", resolved.Native.Name, err)))
	}
	m.rt.recordModuleDoc(expObj, moduleDoc{
		Name:        resolved.Native.Name,
		Description: resolved.Native.Description,
	})

	modObj := vm.NewObject()
	_ = modObj.Set("id", resolved.ID)
	_ = modObj.Set("filename", resolved.ID)
	_ = modObj.Set("exports", expObj)
	_ = modObj.Set("loaded", true)

	m.cache[resolved.ID] = &cjsModule{
		id:        resolved.ID,
		native:    resolved.Native,
		moduleObj: modObj,
		loaded:    true,
	}
	m.loadedCount++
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

	modObj := vm.NewObject()
	_ = modObj.Set("id", resolved.ID)
	_ = modObj.Set("filename", resolved.ID)
	_ = modObj.Set("exports", val)
	_ = modObj.Set("loaded", true)

	m.cache[resolved.ID] = &cjsModule{
		id:          resolved.ID,
		packageRoot: resolved.PackageRoot,
		moduleObj:   modObj,
		loaded:      true,
	}
	m.loadedCount++
	m.totalBytes += len(resolved.Source)
	return val
}

func (m *moduleLoader) loadJS(vm *goja.Runtime, resolved *modules.ResolvedModule) goja.Value {
	source := string(resolved.Source)
	compiled, lineCount, err := compileCJSModule(resolved.ID, source)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	m.rt.turnLines.Store(resolved.ID, lineCount)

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
	modObj := vm.NewObject()
	_ = modObj.Set("id", resolved.ID)
	_ = modObj.Set("filename", resolved.ID)
	_ = modObj.Set("exports", exportsObj)
	_ = modObj.Set("loaded", false)

	entry := &cjsModule{
		id:          resolved.ID,
		packageRoot: resolved.PackageRoot,
		moduleObj:   modObj,
		loaded:      false,
	}
	localRequire := m.makeRequireFunc(vm, entry)

	// Register in cache BEFORE running body to support CommonJS circular dependencies,
	// and evict on any initialization failure so failed modules never pollute the cache.
	m.cache[resolved.ID] = entry
	m.loading = append(m.loading, resolved.ID)
	m.loadedCount++
	m.totalBytes += len(resolved.Source)

	succeeded := false
	defer func() {
		if len(m.loading) > 0 {
			m.loading = m.loading[:len(m.loading)-1]
		}
		if !succeeded {
			delete(m.cache, resolved.ID)
			m.loadedCount--
			m.totalBytes -= len(resolved.Source)
		}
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

	// Read module.exports before marking succeeded so a throwing getter still evicts cache.
	exports := modObj.Get("exports")
	succeeded = true
	entry.loaded = true
	_ = modObj.Set("loaded", true)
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

type cjsCacheEntry struct {
	prog      *goja.Program
	lineCount int
}

var (
	cjsCacheMu sync.RWMutex
	cjsCache   = make(map[cjsCacheKey]cjsCacheEntry)
)

func compileCJSModule(filename, source string) (*goja.Program, int, error) {
	cacheable := len(source) <= maxCJSCacheSourceBytes
	var key cjsCacheKey
	if cacheable {
		key = cjsCacheKey{filename: filename, source: source}
		cjsCacheMu.RLock()
		if cached, ok := cjsCache[key]; ok {
			cjsCacheMu.RUnlock()
			return cached.prog, cached.lineCount, nil
		}
		cjsCacheMu.RUnlock()
	}

	lineCount := countUserLines(source)
	wrapped := cjsWrapperHeader + source + cjsWrapperFooter

	prg, err := parser.ParseFile(nil, filename, wrapped, 0, parser.WithDisableSourceMaps)
	if err != nil {
		ev := mapParseError(filename, lineCount, err)
		if looksLikeESM(source) {
			ev.Cause = fmt.Errorf("%w: %w", modules.ErrUnsupportedFormat, err)
			ev.Message += ` (hint: ESM import/export syntax is not supported. Use CommonJS require("...") and module.exports. To find modules, ` + discoverHint + ")"
		}
		return nil, 0, ev
	}

	// Guard against unbalanced braces escaping the CommonJS module wrapper.
	if len(prg.Body) != 1 {
		return nil, 0, &EvalError{
			Kind:     ErrKindSyntax,
			Message:  "unexpected token (module wrapper boundary violation)",
			Filename: filename,
			Line:     1,
			Column:   1,
		}
	}
	exprStmt, ok := prg.Body[0].(*ast.ExpressionStatement)
	if !ok {
		return nil, 0, &EvalError{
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
		return nil, 0, &EvalError{
			Kind:     ErrKindSyntax,
			Message:  "unexpected token (module wrapper boundary mismatch)",
			Filename: filename,
			Line:     1,
			Column:   1,
		}
	}

	compiled, err := goja.CompileAST(prg, false)
	if err != nil {
		return nil, 0, mapCompileError(filename, lineCount, err)
	}
	if cacheable {
		cjsCacheMu.Lock()
		if len(cjsCache) >= maxCJSCacheEntries {
			clear(cjsCache)
		}
		cjsCache[key] = cjsCacheEntry{prog: compiled, lineCount: lineCount}
		cjsCacheMu.Unlock()
	}
	return compiled, lineCount, nil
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
