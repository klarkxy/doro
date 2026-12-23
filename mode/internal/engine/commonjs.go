package engine

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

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
	loaded      bool
}

type resolveKey struct {
	fromID      string
	fromPkgRoot string
	spec        string
}

// moduleLoader implements a per-Runtime (per-Session) controlled CommonJS loader
// and cache. It is accessed exclusively on the Runtime's single event loop goroutine.
type moduleLoader struct {
	rt              *Runtime
	reg             modules.Registry
	limits          modules.Limits
	cachedAvailable []modules.ModuleInfo
	cache           map[string]*cjsModule
	resolvedIDs     map[resolveKey]string
	loading         []string
	cycles          [][]string
	loadedCount     int
	totalBytes      int
}

func newModuleLoader(rt *Runtime, reg modules.Registry, limits modules.Limits, precomputedAvailable []modules.ModuleInfo) *moduleLoader {
	return &moduleLoader{
		rt:              rt,
		reg:             reg,
		limits:          limits.Normalize(),
		cachedAvailable: precomputedAvailable,
		cache:           make(map[string]*cjsModule),
		resolvedIDs:     make(map[resolveKey]string),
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
	reqVal := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) == 0 || !goja.IsString(call.Argument(0)) {
			panic(vm.NewTypeError("require() expects a non-empty module name string"))
		}
		rawSpec := call.Argument(0).String()
		spec := strings.TrimSpace(rawSpec)
		if spec == "" {
			panic(vm.NewTypeError("require() expects a non-empty module name string"))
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
			avail := m.listAvailableInfos()
			elems := make([]any, len(avail))
			for i, info := range avail {
				elems[i] = info.Name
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

func (m *moduleLoader) listAvailableInfos() []modules.ModuleInfo {
	if len(m.cachedAvailable) > 0 {
		out := make([]modules.ModuleInfo, len(m.cachedAvailable))
		copy(out, m.cachedAvailable)
		return out
	}
	return snapshotAvailableModules(m.reg)
}

func (m *moduleLoader) hasModule(name string) bool {
	if name == "" {
		return false
	}
	if entry, ok := m.cache["native:"+name]; ok && entry != nil && entry.loaded {
		return true
	}
	if entry, ok := m.cache[name]; ok && entry != nil && entry.loaded {
		return true
	}
	for _, info := range m.cachedAvailable {
		if info.Name == name {
			return true
		}
	}
	if m.reg != nil {
		if _, ok := m.reg.LookupNative(name); ok {
			return true
		}
	}
	return false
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
	m.resolvedIDs[key] = resolved.ID
	return exports
}

func (m *moduleLoader) wrapResolveError(vm *goja.Runtime, spec string, err error) *goja.Object {
	chainSuffix := ""
	if len(m.loading) > 0 {
		chainSuffix = fmt.Sprintf(" (required from %s)", strings.Join(m.loading, " -> "))
	}
	if errors.Is(err, modules.ErrModuleNotFound) {
		hint := m.rt.requireHint(spec)
		if hint != "" {
			return vm.NewGoError(fmt.Errorf("%w: %w: module %q is not registered by host%s (%s)",
				ErrCapabilityNotFound, err, spec, chainSuffix, hint))
		}
		return vm.NewGoError(fmt.Errorf("%w: %w: module %q is not registered by host%s",
			ErrCapabilityNotFound, err, spec, chainSuffix))
	}
	return vm.NewGoError(fmt.Errorf("cannot load module %q%s: %w", spec, chainSuffix, err))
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

	modObj := vm.NewObject()
	_ = modObj.Set("id", resolved.ID)
	_ = modObj.Set("filename", resolved.ID)
	_ = modObj.Set("exports", expObj)
	_ = modObj.Set("loaded", true)

	m.cache[resolved.ID] = &cjsModule{
		id:        resolved.ID,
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

func compileCJSModule(filename, source string) (*goja.Program, int, error) {
	lineCount := countUserLines(source)
	wrapped := cjsWrapperHeader + source + cjsWrapperFooter

	prg, err := parser.ParseFile(nil, filename, wrapped, 0, parser.WithDisableSourceMaps)
	if err != nil {
		ev := mapParseError(filename, lineCount, err)
		if looksLikeESM(source) {
			ev.Cause = fmt.Errorf("%w: %w", modules.ErrUnsupportedFormat, err)
			ev.Message = fmt.Sprintf("%s (ESM import/export syntax is not supported; CommonJS only)", ev.Message)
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
	return compiled, lineCount, nil
}

// looksLikeESM performs a lightweight lexical scan skipping comments and string/template
// literals to detect ECMAScript import/export statements or import.meta / dynamic import().
func looksLikeESM(source string) bool {
	n := len(source)
	i := 0
	isIdentChar := func(b byte) bool {
		return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '$'
	}
	skipWSAndComments := func(pos int) int {
		for pos < n {
			c := source[pos]
			if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
				pos++
				continue
			}
			if c == '/' && pos+1 < n {
				if source[pos+1] == '/' {
					pos += 2
					for pos < n && source[pos] != '\n' && source[pos] != '\r' {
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
	for i < n {
		c := source[i]
		// Skip whitespace
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			continue
		}
		// Skip comments
		if c == '/' && i+1 < n {
			if source[i+1] == '/' {
				i += 2
				for i < n && source[i] != '\n' && source[i] != '\r' {
					i++
				}
				continue
			}
			if source[i+1] == '*' {
				i += 2
				for i+1 < n && !(source[i] == '*' && source[i+1] == '/') {
					i++
				}
				if i+1 < n {
					i += 2
				} else {
					i = n
				}
				continue
			}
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
			continue
		}
		if c == ';' || c == '{' || c == '}' {
			atStmtStart = true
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
			if word == "import" && next < n {
				nc := source[next]
				// import(...) or import.meta anywhere, or import statement at statement start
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
			atStmtStart = false
			continue
		}
		atStmtStart = false
		i++
	}
	return false
}
