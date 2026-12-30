package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/MoeForge/moejs"
	moejsengine "github.com/MoeForge/moejs/engine"
	moejsnode "github.com/MoeForge/moejs/node"
	"github.com/MoeForge/moejs/syntax"
	"github.com/klarkxy/doro/mode/internal/modules"
)

// ESMFormat classifies a module resolved for native ESM static/dynamic import.
type ESMFormat uint8

const (
	ESMFormatUnknown ESMFormat = iota
	ESMFormatESM
	ESMFormatTS
	ESMFormatCJS
	ESMFormatJSON
	ESMFormatNative
	ESMFormatBuiltin
)

// ESMResolveRequest describes a module resolution triggered by import() or static import/export-from.
type ESMResolveRequest struct {
	// ReferrerID is the canonical virtual path of the importing module, or empty
	// when triggered from top-level interactive turn code.
	ReferrerID string
	// ReferrerPkgRoot is the virtual package root of the importing module, or empty.
	ReferrerPkgRoot string
	// Specifier is the raw module specifier passed to import() / import ... from.
	Specifier string
	// Dynamic is true for dynamic import(specifier), false for static import/export-from.
	Dynamic bool
}

// ESMResolvedModule holds the canonical identity and payload for an ESM import.
type ESMResolvedModule struct {
	CanonicalID string
	URL         string
	PackageRoot string
	Format      ESMFormat
	Source      []byte
	BuiltinName string
	Native      *modules.NativeModule
}

// ESMResolver resolves module specifiers for native ESM static imports and dynamic import().
// Wave 2 plugs the unified #430 package.json/exports/imports resolver directly into this interface.
type ESMResolver interface {
	ResolveESM(req ESMResolveRequest) (*ESMResolvedModule, error)
}

// ESMResolverFunc adapts a function to ESMResolver.
type ESMResolverFunc func(req ESMResolveRequest) (*ESMResolvedModule, error)

func (f ESMResolverFunc) ResolveESM(req ESMResolveRequest) (*ESMResolvedModule, error) {
	return f(req)
}

// errUnmountedBuiltin marks an unmounted node:* built-in module for distinct diagnostics.
var errUnmountedBuiltin = fmt.Errorf("%w: Node.js built-in module is not mounted", modules.ErrModuleNotFound)

// errRequireAsyncModule marks a synchronous require() call targeting an ES module
// whose static module graph contains top-level await.
var errRequireAsyncModule = fmt.Errorf("%w: ERR_REQUIRE_ASYNC_MODULE", modules.ErrUnsupportedFormat)

type esmReferrerInfo struct {
	id      string
	pkgRoot string
}

type esmResolveCacheKey struct {
	fromID      string
	fromPkgRoot string
	spec        string
}

type esmRecord struct {
	canonicalID string
	url         string
	pkgRoot     string
	format      ESMFormat
	mod         *moejs.Module
	sourceBytes int
	depth       int
	native      *modules.NativeModule
	cjsSource   []byte
	jsonSource  []byte
}

// esmLoader owns per-VM native ESM compilation, linking, synthetic wrappers,
// import.meta population, and resource budgets. It is strictly scoped to one
// Runtime (never process-global) and accessed exclusively on the EventLoop goroutine.
type esmLoader struct {
	rt       *Runtime
	resolver ESMResolver
	importer *moejs.Importer

	compiled       map[string]*esmRecord
	byModule       map[*moejs.Module]*esmRecord
	resolvedCache  map[esmResolveCacheKey]*moejs.Module
	scriptRefs     map[*moejs.Script]esmReferrerInfo
	cjsRefCache    map[esmReferrerInfo]*moejs.Script
	pendingOrigins map[any][]asyncScope
	turnRefScript  *moejs.Script
	bufferMod      *moejs.Module
	rawLink        func(r *moejsengine.Realm, module any) (*moejsengine.ModuleGraph, error)
	activeDynamic  bool
}

func newESMLoader(rt *Runtime, custom ESMResolver) *esmLoader {
	el := &esmLoader{
		rt:             rt,
		resolver:       custom,
		compiled:       make(map[string]*esmRecord),
		byModule:       make(map[*moejs.Module]*esmRecord),
		resolvedCache:  make(map[esmResolveCacheKey]*moejs.Module),
		scriptRefs:     make(map[*moejs.Script]esmReferrerInfo),
		cjsRefCache:    make(map[esmReferrerInfo]*moejs.Script),
		pendingOrigins: make(map[any][]asyncScope),
	}
	el.importer = &moejs.Importer{
		Resolve: el.resolve,
		Meta:    el.populateMeta,
	}
	return el
}

func (e *esmLoader) reset() {
	if e == nil {
		return
	}
	clear(e.compiled)
	clear(e.byModule)
	clear(e.resolvedCache)
	clear(e.scriptRefs)
	clear(e.cjsRefCache)
	clear(e.pendingOrigins)
	e.turnRefScript = nil
}

// installScopeWrapper wraps the realm's ImportHooks.Load and Link callbacks
// (before moejs/node.Install chains Meta) so dynamic import() preserves the
// initiating turn's execution scope across MoeJS's linkAndEvaluate microtask
// for top-level ESM module initialization (subject to normal cancellation and
// deadline checks in checkHostAuthorization).
func (e *esmLoader) installScopeWrapper(vm *moejs.Runtime) {
	if e == nil || vm == nil {
		return
	}
	rlm := vm.Realm()
	prev := rlm.ImportHooks()
	if prev == nil {
		return
	}
	prevLoad := prev.Load
	prevLink := prev.Link
	e.rawLink = prevLink
	wrapped := *prev
	wrapped.Load = func(r *moejsengine.Realm, referrer any, specifier string) (any, error) {
		origin := e.rt.loop.execScope
		if origin.id == 0 && origin.hosts == nil && e.rt.loop.inDrain && e.rt.loop.esmEvalScope.id != 0 {
			origin = e.rt.loop.esmEvalScope
		}
		mod, err := prevLoad(r, referrer, specifier)
		if err == nil && mod != nil && origin.id != 0 {
			e.pendingOrigins[mod] = append(e.pendingOrigins[mod], origin)
		}
		return mod, err
	}
	wrapped.Link = func(r *moejsengine.Realm, module any) (*moejsengine.ModuleGraph, error) {
		var origin asyncScope
		if q := e.pendingOrigins[module]; len(q) > 0 {
			origin = q[0]
			if len(q) == 1 {
				delete(e.pendingOrigins, module)
			} else {
				e.pendingOrigins[module] = q[1:]
			}
		}
		g, err := prevLink(r, module)
		if err != nil {
			return nil, e.enrichLinkError(r, module, err)
		}
		if origin.id != 0 {
			l := e.rt.loop
			l.esmEvalGen++
			gen := l.esmEvalGen
			l.esmEvalScope = origin
			if l.nativeQueueMicrotask != nil {
				clearFn := makeHostFunc(r, "clearESMEvalScope", 0, func(_ *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
					if l.esmEvalGen == gen {
						l.esmEvalScope = asyncScope{}
					}
					return moejs.Undefined(), nil
				})
				_, _ = callObj(r, l.nativeQueueMicrotask, moejs.Undefined(), objVal(clearFn))
			}
		}
		return g, nil
	}
	rlm.SetImportHooks(&wrapped)
}

// enrichLinkError augments MoeJS's missing-named-export SyntaxError with Node.js's
// default-import guidance whenever the target module is a CommonJS module.
func (e *esmLoader) enrichLinkError(r *moejsengine.Realm, module any, err error) error {
	if err == nil || e == nil {
		return err
	}
	fromID, fromPkgRoot := "", ""
	if m, ok := module.(*moejs.Module); ok {
		if rec := e.byModule[m]; rec != nil {
			fromID, fromPkgRoot = rec.canonicalID, rec.pkgRoot
		}
	}
	spec, exportName, ok := parseMissingExportMessage(err.Error())
	if !ok {
		return err
	}
	msg := e.formatMissingExportMessage(fromID, fromPkgRoot, spec, exportName)
	if !strings.Contains(msg, "CommonJS module") {
		return err
	}
	return r.SyntaxError("%s", msg)
}

func parseMissingExportMessage(s string) (spec, exportName string, ok bool) {
	const prefix = "The requested module '"
	const mid = "' does not provide an export named '"
	idx := strings.Index(s, prefix)
	if idx < 0 {
		return "", "", false
	}
	rest := s[idx+len(prefix):]
	midIdx := strings.Index(rest, mid)
	if midIdx < 0 {
		return "", "", false
	}
	spec = rest[:midIdx]
	after := rest[midIdx+len(mid):]
	endIdx := strings.IndexByte(after, '\'')
	if endIdx < 0 {
		return "", "", false
	}
	exportName = after[:endIdx]
	return spec, exportName, spec != "" && exportName != ""
}

func (e *esmLoader) formatMissingExportMessage(fromID, fromPkgRoot, spec, exportName string) string {
	base := fmt.Sprintf("The requested module '%s' does not provide an export named '%s'", spec, exportName)
	if e == nil || spec == "" {
		return base
	}
	isCJS := false
	if res, err := e.resolveWithFallback(ESMResolveRequest{
		ReferrerID:      fromID,
		ReferrerPkgRoot: fromPkgRoot,
		Specifier:       spec,
		Dynamic:         true,
	}); err == nil && res != nil && res.Format == ESMFormatCJS {
		isCJS = true
	} else {
		// Also check if spec is a canonical virtual path already compiled as CJS.
		if rec := e.compiled[spec]; rec != nil && rec.format == ESMFormatCJS {
			isCJS = true
		}
	}
	if !isCJS {
		return base
	}
	return fmt.Sprintf(
		"Named export '%s' not found. The requested module '%s' is a CommonJS module, which may not support all module.exports as named exports. CommonJS modules can always be imported via the default export, for example using: import pkg from '%s'; const { %s } = pkg;",
		exportName, spec, spec, exportName,
	)
}

// requireESM synchronously evaluates a non-TLA ES module for CommonJS require()
// and returns its live ESM Module Namespace Object (matching Node.js require(esm)).
// If the module or any static dependency in its graph contains top-level await,
// requireESM rejects immediately with ERR_REQUIRE_ASYNC_MODULE without evaluating
// or blocking the event loop.
func (e *esmLoader) requireESM(vm *moejs.Runtime, resolved *modules.ResolvedModule) (moejs.Value, error) {
	if e == nil || vm == nil || resolved == nil {
		return moejs.Undefined(), &moejs.Exception{Value: objVal(e.rt.newGoError(vm, modules.ErrUnsupportedFormat))}
	}
	esmRes := &ESMResolvedModule{
		CanonicalID: resolved.ID,
		URL:         resolved.CanonicalURL,
		PackageRoot: resolved.PackageRoot,
		Format:      ESMFormatESM,
		Source:      resolved.Source,
	}
	if esmRes.CanonicalID == "" {
		esmRes.CanonicalID = resolved.VirtualPath
	}
	if esmRes.URL == "" {
		esmRes.URL = modules.CanonicalVirtualURL(esmRes.CanonicalID)
	}

	rec, ok := e.compiled[esmRes.CanonicalID]
	newlyCompiled := false
	srcBytes := len(esmRes.Source)
	if !ok || rec == nil {
		limits := e.rt.modLoader.limits
		nextDepth := len(e.rt.modLoader.loading) + 1
		if nextDepth > limits.MaxDepth {
			return moejs.Undefined(), &moejs.Exception{Value: objVal(e.rt.newGoError(vm, fmt.Errorf(
				"%w: max dependency depth %d exceeded while requiring %q",
				modules.ErrModuleLimitExceeded, limits.MaxDepth, esmRes.CanonicalID,
			)))}
		}
		if e.rt.modLoader.loadedCount >= limits.MaxModules {
			return moejs.Undefined(), &moejs.Exception{Value: objVal(e.rt.newGoError(vm, fmt.Errorf(
				"%w: max loaded modules %d exceeded while requiring %q",
				modules.ErrModuleLimitExceeded, limits.MaxModules, esmRes.CanonicalID,
			)))}
		}
		if srcBytes > limits.MaxTotalBytes-e.rt.modLoader.totalBytes {
			return moejs.Undefined(), &moejs.Exception{Value: objVal(e.rt.newGoError(vm, fmt.Errorf(
				"%w: max total module bytes %d exceeded while requiring %q (%d bytes)",
				modules.ErrModuleLimitExceeded, limits.MaxTotalBytes, esmRes.CanonicalID, srcBytes,
			)))}
		}
		var err error
		rec, err = e.compileResolved(vm, esmRes, nextDepth)
		if err != nil {
			return moejs.Undefined(), err
		}
		e.rt.modLoader.loadedCount++
		e.rt.modLoader.totalBytes += srcBytes
		e.compiled[rec.canonicalID] = rec
		e.byModule[rec.mod] = rec
		newlyCompiled = true
	}

	rlm := vm.Realm()
	if e.rawLink == nil {
		if newlyCompiled {
			delete(e.compiled, rec.canonicalID)
			delete(e.byModule, rec.mod)
			e.rt.modLoader.loadedCount--
			e.rt.modLoader.totalBytes -= srcBytes
		}
		return moejs.Undefined(), &moejs.Exception{Value: objVal(e.rt.newGoError(vm, fmt.Errorf("%w: ESM linker unavailable", modules.ErrUnsupportedFormat)))}
	}
	g, err := e.rawLink(rlm, rec.mod)
	if err != nil {
		if newlyCompiled {
			delete(e.compiled, rec.canonicalID)
			delete(e.byModule, rec.mod)
			e.rt.modLoader.loadedCount--
			e.rt.modLoader.totalBytes -= srcBytes
		}
		return moejs.Undefined(), e.enrichLinkError(rlm, rec.mod, err)
	}

	// Refuse top-level await anywhere in the transitive static ESM graph without
	// evaluating or blocking sync require().
	for _, code := range g.Records() {
		if code != nil && code.Async {
			return moejs.Undefined(), &moejs.Exception{Value: objVal(e.rt.newGoError(vm, &moduleResolutionError{
				message: "ERR_REQUIRE_ASYNC_MODULE: cannot require() ES module with top-level await; use await import(...) instead",
				cause:   errRequireAsyncModule,
			}))}
		}
	}

	// Preserve execution scope during synchronous ESM evaluation so top-level
	// HostFunc calls in required ESM modules inherit turn attribution.
	loop := e.rt.loop
	prevEvalScope := loop.esmEvalScope
	if loop.execScope.id != 0 {
		loop.esmEvalScope = loop.execScope
	}
	defer func() {
		loop.esmEvalScope = prevEvalScope
	}()

	var evalPromise *moejs.Object
	_, evalErr := loop.callWithDepthLimit(func() (moejs.Value, error) {
		_, p, err := rlm.EvaluateGraph(g)
		evalPromise = p
		return moejs.Undefined(), err
	})
	if evalErr != nil {
		// Mixed ESM -> CJS -> require(ESM) cycle: the target ESM module is already
		// instantiated and currently evaluating on the call stack. Return its live
		// namespace object (with hoisted functions initialized and TDZ enforced
		// per ECMA-262) instead of failing the cycle.
		if strings.Contains(evalErr.Error(), "a module graph is evaluated while one of its modules evaluates") {
			if ns, ok := rlm.GraphBinding(g, moejsengine.ModuleBinding{Module: 0, Slot: -1}); ok {
				return ns, nil
			}
		}
		return moejs.Undefined(), evalErr
	}
	if evalPromise != nil {
		return moejs.Undefined(), &moejs.Exception{Value: objVal(e.rt.newGoError(vm, &moduleResolutionError{
			message: "ERR_REQUIRE_ASYNC_MODULE: cannot require() ES module with top-level await; use await import(...) instead",
			cause:   errRequireAsyncModule,
		}))}
	}

	ns, ok := rlm.GraphBinding(g, moejsengine.ModuleBinding{Module: 0, Slot: -1})
	if !ok {
		return moejs.Undefined(), &moejs.Exception{Value: objVal(e.rt.newGoError(vm, fmt.Errorf("failed to create module namespace for %q", rec.canonicalID)))}
	}
	return ns, nil
}

// turnReferrer returns a lightweight *moejs.Script referrer representing top-level
// interactive turn code so import() inside turns receives a valid moejs.Referrer.
func (e *esmLoader) turnReferrer(filename string) *moejs.Script {
	if e == nil {
		return nil
	}
	if e.turnRefScript != nil {
		return e.turnRefScript
	}
	name := filename
	if name == "" {
		name = "<turn>"
	}
	if s, err := moejs.CompileScript(name, ""); err == nil {
		e.turnRefScript = s
		e.scriptRefs[s] = esmReferrerInfo{}
		return s
	}
	return nil
}

// cjsReferrer returns a *moejs.Script referrer keyed to a CommonJS module's
// virtual path and package root so import("./rel.mjs") inside CJS resolves
// relative to that CJS module.
func (e *esmLoader) cjsReferrer(id, pkgRoot string) *moejs.Script {
	if e == nil || id == "" {
		return nil
	}
	key := esmReferrerInfo{id: id, pkgRoot: pkgRoot}
	if s, ok := e.cjsRefCache[key]; ok {
		return s
	}
	s, err := moejs.CompileScript(id, "")
	if err != nil {
		return nil
	}
	e.cjsRefCache[key] = s
	e.scriptRefs[s] = key
	return s
}

func (e *esmLoader) nodeBufferModule() (*moejs.Module, error) {
	if e.bufferMod != nil {
		return e.bufferMod, nil
	}
	mod, err := moejsnode.Resolver(nil)(nil, "node:buffer")
	if err != nil {
		return nil, err
	}
	e.bufferMod = mod
	return mod, nil
}

func (e *esmLoader) referrerInfo(ref moejs.Referrer) (fromID, fromPkgRoot string, parentDepth int, isDynamic bool) {
	if ref == nil {
		return "", "", 0, true
	}
	switch r := ref.(type) {
	case *moejs.Module:
		if rec, ok := e.byModule[r]; ok && rec != nil {
			return rec.canonicalID, rec.pkgRoot, rec.depth, false
		}
		return r.Name(), "", 0, false
	case *moejs.Script:
		if info, ok := e.scriptRefs[r]; ok {
			return info.id, info.pkgRoot, 0, true
		}
		return "", "", 0, true
	default:
		return "", "", 0, true
	}
}

func (e *esmLoader) activeCompileContext() context.Context {
	if e == nil || e.rt == nil {
		return context.Background()
	}
	if scopeID := e.rt.loop.CurrentExecScope(); scopeID > 0 {
		if sc := e.rt.getScope(scopeID); sc != nil && sc.ctx != nil {
			return sc.ctx
		}
	}
	if e.rt.baseCtx != nil {
		return e.rt.baseCtx
	}
	return context.Background()
}

func (e *esmLoader) resolve(referrer moejs.Referrer, specifier string) (*moejs.Module, error) {
	vm := e.rt.loop.vm
	fromID, fromPkgRoot, parentDepth, isDynamic := e.referrerInfo(referrer)
	spec := strings.TrimSpace(specifier)

	cacheKey := esmResolveCacheKey{
		fromID:      fromID,
		fromPkgRoot: fromPkgRoot,
		spec:        spec,
	}
	if cachedMod, ok := e.resolvedCache[cacheKey]; ok && cachedMod != nil {
		return cachedMod, nil
	}

	req := ESMResolveRequest{
		ReferrerID:      fromID,
		ReferrerPkgRoot: fromPkgRoot,
		Specifier:       spec,
		Dynamic:         isDynamic,
	}

	resolved, err := e.resolveWithFallback(req)
	if err != nil {
		return nil, e.wrapESMResolveError(vm, req.Specifier, err)
	}
	if resolved == nil {
		return nil, e.wrapESMResolveError(vm, req.Specifier, fmt.Errorf("%w: %q", modules.ErrModuleNotFound, req.Specifier))
	}

	// Built-in node:buffer delegates directly to moejs/node's compiled module so
	// node.Install's Meta hook fills import.meta.binding automatically.
	if resolved.Format == ESMFormatBuiltin && resolved.BuiltinName == "node:buffer" {
		mod, err := e.nodeBufferModule()
		if err == nil && mod != nil {
			e.resolvedCache[cacheKey] = mod
		}
		return mod, err
	}

	// Return already-compiled module for this canonical identity (preserves
	// single instantiation, circular dependencies, and turn-2 reuse with init==1).
	if rec, ok := e.compiled[resolved.CanonicalID]; ok && rec != nil {
		e.resolvedCache[cacheKey] = rec.mod
		return rec.mod, nil
	}

	// Enforce graph depth, module count, and total source byte budgets.
	limits := e.rt.modLoader.limits
	nextDepth := parentDepth + 1
	if nextDepth > limits.MaxDepth {
		return nil, &moejs.Exception{Value: objVal(e.rt.newGoError(vm, fmt.Errorf(
			"%w: max dependency depth %d exceeded while importing %q (%s)",
			modules.ErrModuleLimitExceeded, limits.MaxDepth, req.Specifier, resolved.CanonicalID,
		)))}
	}
	if e.rt.modLoader.loadedCount >= limits.MaxModules {
		return nil, &moejs.Exception{Value: objVal(e.rt.newGoError(vm, fmt.Errorf(
			"%w: max loaded modules %d exceeded while importing %q (%s)",
			modules.ErrModuleLimitExceeded, limits.MaxModules, req.Specifier, resolved.CanonicalID,
		)))}
	}
	srcBytes := len(resolved.Source)
	if srcBytes > limits.MaxTotalBytes-e.rt.modLoader.totalBytes {
		return nil, &moejs.Exception{Value: objVal(e.rt.newGoError(vm, fmt.Errorf(
			"%w: max total module bytes %d exceeded while importing %q (%s, %d bytes)",
			modules.ErrModuleLimitExceeded, limits.MaxTotalBytes, req.Specifier, resolved.CanonicalID, srcBytes,
		)))}
	}

	rec, err := e.compileResolved(vm, resolved, nextDepth)
	if err != nil {
		return nil, err
	}

	// Charge module count & bytes for newly compiled ESM/TS/JSON modules.
	// CJS and Native modules charge their own budgets inside modLoader when evaluated,
	// so only charge ESM/TS/JSON here to avoid double-counting.
	if resolved.Format == ESMFormatESM || resolved.Format == ESMFormatTS || resolved.Format == ESMFormatJSON {
		e.rt.modLoader.loadedCount++
		e.rt.modLoader.totalBytes += srcBytes
	}

	e.compiled[rec.canonicalID] = rec
	e.byModule[rec.mod] = rec
	e.resolvedCache[cacheKey] = rec.mod
	return rec.mod, nil
}

func (e *esmLoader) compileResolved(vm *moejs.Runtime, res *ESMResolvedModule, depth int) (*esmRecord, error) {
	ctx := e.activeCompileContext()
	rec := &esmRecord{
		canonicalID: res.CanonicalID,
		url:         res.URL,
		pkgRoot:     res.PackageRoot,
		format:      res.Format,
		sourceBytes: len(res.Source),
		depth:       depth,
		native:      res.Native,
	}
	if rec.url == "" {
		rec.url = virtualPathToURL(rec.canonicalID)
	}

	var (
		mod *moejs.Module
		err error
	)
	switch res.Format {
	case ESMFormatESM:
		esmSrc := rewriteESMModuleSource(rec.canonicalID, string(res.Source), ctx)
		mod, err = moejs.CompileWith(rec.canonicalID, esmSrc, moejs.CompileOptions{
			TypeScript: false,
			Context:    ctx,
		})
	case ESMFormatTS:
		mod, err = moejs.CompileWith(rec.canonicalID, string(res.Source), moejs.CompileOptions{
			TypeScript: true,
			Context:    ctx,
		})
	case ESMFormatJSON:
		if !json.Valid(res.Source) {
			return nil, &moejs.Exception{Value: objVal(e.rt.newGoError(vm, fmt.Errorf("failed to parse JSON module %q: invalid JSON", rec.canonicalID)))}
		}
		rec.jsonSource = bytes.Clone(res.Source)
		mod, err = moejs.Compile(rec.canonicalID, "const __json = import.meta.binding;\nexport default __json;\n")
	case ESMFormatNative:
		if res.Native == nil {
			return nil, &moejs.Exception{Value: objVal(e.rt.newGoError(vm, fmt.Errorf("%w: missing native module %q", modules.ErrModuleNotFound, rec.canonicalID)))}
		}
		names := sortedExportableNames(res.Native.Exports)
		mod, err = moejs.Compile(rec.canonicalID, buildSyntheticWrapperSource(names))
	case ESMFormatCJS:
		rec.cjsSource = bytes.Clone(res.Source)
		// Host-registered JS built-ins ("node:*") are trusted synchronous wrappers
		// whose exports may be assembled dynamically (e.g. Object.assign / helper
		// builders). Pre-initialize once into the shared CJS cache so ESM named
		// imports (`import { readFile } from "node:fs/promises"`) see 100% of live
		// own enumerable exports while still guaranteeing single initialization.
		if strings.HasPrefix(rec.canonicalID, "node:") && e.rt != nil && e.rt.modLoader != nil {
			if _, initErr := e.rt.modLoader.requireResolvedCJS(vm, &modules.ResolvedModule{
				Kind:        modules.KindJS,
				ID:          rec.canonicalID,
				PackageRoot: rec.pkgRoot,
				Source:      rec.cjsSource,
			}); initErr != nil {
				return nil, initErr
			}
		}
		names := e.detectCJSExportNames(vm, rec.canonicalID, res.Source)
		mod, err = moejs.Compile(rec.canonicalID, buildSyntheticWrapperSource(names))
	default:
		return nil, e.wrapESMResolveError(vm, res.CanonicalID, fmt.Errorf("%w: unsupported format for %q", modules.ErrUnsupportedFormat, res.CanonicalID))
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, &moejs.InterruptedError{Value: err}
		}
		return nil, err
	}
	rec.mod = mod
	return rec, nil
}

func (e *esmLoader) populateMeta(rlm *moejs.Realm, mod *moejs.Module, meta *moejs.Object) error {
	rec, ok := e.byModule[mod]
	if !ok || rec == nil {
		return nil
	}
	vm := e.rt.loop.vm

	switch rec.format {
	case ESMFormatESM, ESMFormatTS:
		_ = defineDataProp(rlm, meta, "url", strVal(rec.url), true, true, true)
		_ = defineDataProp(rlm, meta, "filename", strVal(rec.canonicalID), true, true, true)
		_ = defineDataProp(rlm, meta, "dirname", strVal(path.Dir(rec.canonicalID)), true, true, true)
		resolveFn := makeHostFunc(rlm, "resolve", 1, func(rm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
			arg := moejs.Arg(args, 0)
			if !arg.IsString() {
				return moejs.Undefined(), throwTypeError(rm, "import.meta.resolve(specifier) expects a string specifier")
			}
			spec := strings.TrimSpace(arg.AsString().GoString())
			res, err := e.resolveWithFallback(ESMResolveRequest{
				ReferrerID:      rec.canonicalID,
				ReferrerPkgRoot: rec.pkgRoot,
				Specifier:       spec,
				Dynamic:         true,
			})
			if err != nil {
				return moejs.Undefined(), e.wrapESMResolveError(vm, spec, err)
			}
			u := res.URL
			if u == "" {
				u = virtualPathToURL(res.CanonicalID)
			}
			return strVal(u), nil
		})
		_ = defineDataProp(rlm, meta, "resolve", objVal(resolveFn), true, true, true)
		return nil

	case ESMFormatJSON:
		if e.rt.jsonParseFn == nil {
			return &moejs.Exception{Value: objVal(e.rt.newGoError(vm, fmt.Errorf("failed to parse JSON module %q: JSON.parse unavailable", rec.canonicalID)))}
		}
		val, err := callObj(rlm, e.rt.jsonParseFn, moejs.Undefined(), strVal(string(rec.jsonSource)))
		if err != nil {
			return err
		}
		_ = defineDataProp(rlm, meta, "url", strVal(rec.url), true, true, true)
		_ = defineDataProp(rlm, meta, "binding", val, false, false, false)
		return nil

	case ESMFormatNative:
		val, err := e.rt.modLoader.requireFrom(vm, resolveKey{spec: rec.native.Name})
		if err != nil {
			return err
		}
		_ = defineDataProp(rlm, meta, "url", strVal(rec.url), true, true, true)
		_ = defineDataProp(rlm, meta, "binding", val, false, false, false)
		return nil

	case ESMFormatCJS:
		val, err := e.rt.modLoader.requireResolvedCJS(vm, &modules.ResolvedModule{
			Kind:        modules.KindJS,
			ID:          rec.canonicalID,
			PackageRoot: rec.pkgRoot,
			Source:      rec.cjsSource,
		})
		if err != nil {
			return err
		}
		_ = defineDataProp(rlm, meta, "url", strVal(rec.url), true, true, true)
		_ = defineDataProp(rlm, meta, "binding", val, false, false, false)
		return nil
	}
	return nil
}

func (e *esmLoader) resolveWithFallback(req ESMResolveRequest) (*ESMResolvedModule, error) {
	spec := req.Specifier
	if spec == "" {
		return nil, fmt.Errorf("%w: empty module specifier", modules.ErrInvalidSpecifier)
	}
	// Built-in node:buffer is always available in this runtime.
	if spec == "node:buffer" {
		return &ESMResolvedModule{
			CanonicalID: "node:buffer",
			URL:         "node:buffer",
			Format:      ESMFormatBuiltin,
			BuiltinName: "node:buffer",
		}, nil
	}
	if spec == "buffer" {
		if e.rt.modLoader == nil || e.rt.modLoader.reg == nil {
			return &ESMResolvedModule{
				CanonicalID: "node:buffer",
				URL:         "node:buffer",
				Format:      ESMFormatBuiltin,
				BuiltinName: "node:buffer",
			}, nil
		}
		if _, hasNative := e.rt.modLoader.reg.LookupNative("buffer"); !hasNative {
			return &ESMResolvedModule{
				CanonicalID: "node:buffer",
				URL:         "node:buffer",
				Format:      ESMFormatBuiltin,
				BuiltinName: "node:buffer",
			}, nil
		}
	}
	if e.resolver != nil {
		return e.resolver.ResolveESM(req)
	}
	return e.defaultResolve(req)
}

func (e *esmLoader) wrapESMResolveError(vm *moejs.Runtime, spec string, err error) error {
	// Keep JS-facing error messages sanitized and distinguish unmounted vs
	// uninstalled vs unsupported format while preserving sentinel causes.
	message := "cannot import module (hint: " + discoverHint + ")"
	switch {
	case errors.Is(err, modules.ErrModuleLimitExceeded):
		return &moejs.Exception{Value: objVal(e.rt.newGoError(vm, err))}
	case errors.Is(err, errUnmountedBuiltin):
		message = fmt.Sprintf("%s: Node.js built-in module is not mounted in this window (hint: %s)", ErrCapabilityNotFound, discoverHint)
		err = errors.Join(ErrCapabilityNotFound, err)
	case errors.Is(err, modules.ErrUnsupportedFormat):
		message = fmt.Sprintf("%s: module format is not supported (hint: %s)", modules.ErrUnsupportedFormat, discoverHint)
	case errors.Is(err, modules.ErrSubpathNotExported):
		message = fmt.Sprintf("%s (hint: %s)", modules.ErrSubpathNotExported, discoverHint)
	case errors.Is(err, modules.ErrPackageImportNotDefined):
		message = fmt.Sprintf("%s: %s (hint: %s)", modules.CodePackageImportNotDefined, modules.ErrPackageImportNotDefined, discoverHint)
	case errors.Is(err, modules.ErrUnsupportedDirImport):
		message = fmt.Sprintf("%s: %s (hint: %s)", modules.CodeUnsupportedDirImport, modules.ErrUnsupportedDirImport, discoverHint)
	case errors.Is(err, modules.ErrInvalidPackageConfig):
		message = fmt.Sprintf("%s: %s (hint: %s)", modules.CodeInvalidPackageConfig, modules.ErrInvalidPackageConfig, discoverHint)
	case errors.Is(err, modules.ErrModuleAccessDenied):
		message = fmt.Sprintf("%s (hint: check the mounted module read permissions, %s)", modules.ErrModuleAccessDenied, discoverHint)
	case errors.Is(err, modules.ErrInvalidSpecifier):
		message = fmt.Sprintf("%s (hint: %s)", modules.ErrInvalidSpecifier, discoverHint)
	case errors.Is(err, modules.ErrModuleNotFound):
		if e.rt.isUnavailableCapability(spec) {
			message = fmt.Sprintf("%s: capability is not mounted in this window (hint: %s)", ErrCapabilityNotFound, e.rt.requireHint(spec))
		} else {
			message = fmt.Sprintf("%s: %s (hint: %s)", ErrCapabilityNotFound, modules.ErrModuleNotFound, e.rt.requireHint(spec))
		}
		err = errors.Join(ErrCapabilityNotFound, err)
	}
	return &moejs.Exception{Value: objVal(e.rt.newGoError(vm, &moduleResolutionError{message: message, cause: err}))}
}

func (r *Runtime) isUnavailableCapability(spec string) bool {
	if r == nil || len(r.unavailableCaps) == 0 {
		return false
	}
	_, ok := r.unavailableCaps[spec]
	return ok
}

// --- Unified #430 ESM resolver backed by modules.ResolveUnified ---

func (e *esmLoader) defaultResolve(req ESMResolveRequest) (*ESMResolvedModule, error) {
	reg := e.rt.modLoader.reg
	spec := req.Specifier
	explicitNodeScheme := strings.HasPrefix(spec, "node:")

	resolved, err := modules.ResolveUnified(reg, modules.ResolveRequest{
		Referrer:        req.ReferrerID,
		ReferrerPkgRoot: req.ReferrerPkgRoot,
		Specifier:       spec,
		Mode:            modules.ModeImport,
		PackageContext:  e.rt.pkgCtx,
	})
	if err != nil {
		if explicitNodeScheme && errors.Is(err, modules.ErrModuleNotFound) {
			return nil, fmt.Errorf("%w: %q", errUnmountedBuiltin, spec)
		}
		return nil, err
	}

	// Normalize Node.js built-in matches against host-registered JS built-in sources,
	// mounted native modules, runtime-provided node:buffer, and optional npm polyfills.
	if resolved.Format == modules.FormatBuiltin {
		if len(resolved.Source) > 0 {
			canonical := "node:" + resolved.BuiltinName
			return &ESMResolvedModule{
				CanonicalID: canonical,
				URL:         canonical,
				PackageRoot: "/",
				Format:      ESMFormatCJS,
				Source:      resolved.Source,
			}, nil
		}
		if resolved.BuiltinName == "buffer" {
			// Native "node:buffer" or bare "buffer" takes precedence if explicitly mounted.
			if resolved.Native != nil && (!explicitNodeScheme || resolved.Native.Name == "node:buffer") {
				return &ESMResolvedModule{
					CanonicalID: "native:" + resolved.Native.Name,
					URL:         "doro:native/" + resolved.Native.Name,
					Format:      ESMFormatNative,
					Native:      resolved.Native,
				}, nil
			}
			return &ESMResolvedModule{
				CanonicalID: "node:buffer",
				URL:         "node:buffer",
				Format:      ESMFormatBuiltin,
				BuiltinName: "node:buffer",
			}, nil
		}
		if explicitNodeScheme {
			if resolved.Native != nil && resolved.Native.Name == "node:"+resolved.BuiltinName {
				return &ESMResolvedModule{
					CanonicalID: "native:" + resolved.Native.Name,
					URL:         "doro:native/" + resolved.Native.Name,
					Format:      ESMFormatNative,
					Native:      resolved.Native,
				}, nil
			}
			return nil, fmt.Errorf("%w: %q", errUnmountedBuiltin, spec)
		}
		// Bare built-in specifier (e.g. "fs", "path", "events"):
		// use mounted native module if present; otherwise allow virtual npm polyfill packages.
		if resolved.Native != nil {
			return &ESMResolvedModule{
				CanonicalID: "native:" + resolved.Native.Name,
				URL:         "doro:native/" + resolved.Native.Name,
				Format:      ESMFormatNative,
				Native:      resolved.Native,
			}, nil
		}
		resolved, err = modules.ResolveUnified(reg, modules.ResolveRequest{
			Referrer:        req.ReferrerID,
			ReferrerPkgRoot: req.ReferrerPkgRoot,
			Specifier:       spec,
			Mode:            modules.ModeImport,
			PackageContext:  e.rt.pkgCtx,
			Builtins:        []string{},
		})
		if err != nil {
			return nil, err
		}
	}

	switch resolved.Format {
	case modules.FormatNative:
		if resolved.Native == nil {
			return nil, fmt.Errorf("%w: %q", modules.ErrModuleNotFound, spec)
		}
		return &ESMResolvedModule{
			CanonicalID: "native:" + resolved.Native.Name,
			URL:         "doro:native/" + resolved.Native.Name,
			Format:      ESMFormatNative,
			Native:      resolved.Native,
		}, nil
	case modules.FormatESM:
		return &ESMResolvedModule{
			CanonicalID: resolved.VirtualPath,
			URL:         resolved.CanonicalURL,
			PackageRoot: resolved.PackageRoot,
			Format:      ESMFormatESM,
			Source:      resolved.Source,
		}, nil
	case modules.FormatTS:
		return &ESMResolvedModule{
			CanonicalID: resolved.VirtualPath,
			URL:         resolved.CanonicalURL,
			PackageRoot: resolved.PackageRoot,
			Format:      ESMFormatTS,
			Source:      resolved.Source,
		}, nil
	case modules.FormatCJS:
		return &ESMResolvedModule{
			CanonicalID: resolved.VirtualPath,
			URL:         resolved.CanonicalURL,
			PackageRoot: resolved.PackageRoot,
			Format:      ESMFormatCJS,
			Source:      resolved.Source,
		}, nil
	case modules.FormatJSON:
		return &ESMResolvedModule{
			CanonicalID: resolved.VirtualPath,
			URL:         resolved.CanonicalURL,
			PackageRoot: resolved.PackageRoot,
			Format:      ESMFormatJSON,
			Source:      resolved.Source,
		}, nil
	default:
		return nil, fmt.Errorf("%w: unsupported format %q for %q", modules.ErrUnsupportedFormat, resolved.Format, spec)
	}
}

func virtualPathToURL(vpath string) string {
	if strings.HasPrefix(vpath, "file://") || strings.HasPrefix(vpath, "node:") || strings.HasPrefix(vpath, "doro:") || strings.HasPrefix(vpath, modules.CanonicalVirtualURLScheme) {
		return vpath
	}
	return modules.CanonicalVirtualURL(vpath)
}

// --- Synthetic ESM wrapper generation & CJS static export detection ---

func buildSyntheticWrapperSource(namedExports []string) string {
	var b strings.Builder
	b.WriteString("const __m = import.meta.binding;\n")
	b.WriteString("const __obj = (__m !== null && (typeof __m === \"object\" || typeof __m === \"function\")) ? __m : undefined;\n")
	b.WriteString("export default __m;\n")
	for _, name := range namedExports {
		b.WriteString("export const ")
		b.WriteString(name)
		b.WriteString(" = __obj === undefined ? undefined : __obj[")
		b.WriteString(strconv.Quote(name))
		b.WriteString("];\n")
	}
	return b.String()
}

func sortedExportableNames(m map[string]any) []string {
	names := make([]string, 0, len(m))
	for k := range m {
		if isValidESMExportIdent(k) {
			names = append(names, k)
		}
	}
	slices.Sort(names)
	return names
}

// detectCJSExportNames returns sorted valid JS export identifiers detected
// statically from CJS source and (if already loaded in require cache) from its
// live own enumerable properties.
func (e *esmLoader) detectCJSExportNames(vm *moejs.Runtime, canonicalID string, source []byte) []string {
	seen := make(map[string]struct{})
	add := func(name string) {
		if isValidESMExportIdent(name) {
			seen[name] = struct{}{}
		}
	}

	// 1. If already loaded via require(), include all live own enumerable keys.
	if e.rt != nil && e.rt.modLoader != nil {
		if entry := e.rt.modLoader.cache[canonicalID]; entry != nil && entry.loaded && entry.moduleObj != nil {
			if expVal, err := getProp(vm.Realm(), entry.moduleObj, "exports"); err == nil && expVal.IsObject() {
				for _, k := range expVal.AsObject().OwnEnumerableStringKeys() {
					if name, ok := propKeyToString(k); ok {
						add(name)
					}
				}
			}
		}
	}

	// 2. Statically inspect parsed CJS AST for common exports.* / module.exports patterns.
	if parsed, err := syntax.ParseScript(canonicalID, cjsWrapperHeader+string(source)+cjsWrapperFooter, syntax.Options{}); err == nil {
		syntax.Inspect(parsed, func(n syntax.Node) bool {
			switch node := n.(type) {
			case *syntax.AssignExpr:
				// exports.foo = ... or module.exports.foo = ... or module.exports = { foo, bar }
				if mem, ok := node.Target.(*syntax.MemberExpr); ok && !mem.Computed {
					if isExportsIdent(mem.Object) || isModuleExportsExpr(mem.Object) {
						if name, ok := memberPropName(mem); ok {
							add(name)
						}
					}
					if isModuleExportsExpr(mem) {
						if obj, ok := node.Value.(*syntax.ObjectLit); ok {
							for _, p := range obj.Props {
								if p.Computed || p.Key == nil {
									continue
								}
								switch k := p.Key.(type) {
								case *syntax.Ident:
									add(k.Name)
								case *syntax.StringLit:
									add(k.Value)
								}
							}
						}
					}
				}
			case *syntax.CallExpr:
				// Object.defineProperty(exports, "foo", ...)
				if len(node.Args) >= 2 && isObjectMethod(node.Callee, "defineProperty") {
					if isExportsIdent(node.Args[0]) || isModuleExportsExpr(node.Args[0]) {
						if sl, ok := node.Args[1].(*syntax.StringLit); ok {
							add(sl.Value)
						}
					}
				}
				// Object.defineProperties(exports, { foo: ... }) or Object.assign(exports, { foo: ... })
				if len(node.Args) >= 2 && (isObjectMethod(node.Callee, "defineProperties") || isObjectMethod(node.Callee, "assign")) {
					if isExportsIdent(node.Args[0]) || isModuleExportsExpr(node.Args[0]) {
						for _, arg := range node.Args[1:] {
							if obj, ok := arg.(*syntax.ObjectLit); ok {
								for _, p := range obj.Props {
									if p.Computed || p.Key == nil {
										continue
									}
									switch k := p.Key.(type) {
									case *syntax.Ident:
										add(k.Name)
									case *syntax.StringLit:
										add(k.Value)
									}
								}
							}
						}
					}
				}
			}
			return true
		})
	}

	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

func memberPropName(mem *syntax.MemberExpr) (string, bool) {
	if mem == nil || mem.Computed {
		return "", false
	}
	switch p := mem.Prop.(type) {
	case *syntax.Ident:
		return p.Name, true
	case *syntax.StringLit:
		return p.Value, true
	default:
		return "", false
	}
}

func isExportsIdent(expr syntax.Expr) bool {
	id, ok := expr.(*syntax.Ident)
	return ok && id.Name == "exports"
}

func isModuleExportsExpr(expr syntax.Expr) bool {
	mem, ok := expr.(*syntax.MemberExpr)
	if !ok || mem.Computed {
		return false
	}
	id, ok := mem.Object.(*syntax.Ident)
	if !ok || id.Name != "module" {
		return false
	}
	name, ok := memberPropName(mem)
	return ok && name == "exports"
}

func isObjectMethod(expr syntax.Expr, method string) bool {
	mem, ok := expr.(*syntax.MemberExpr)
	if !ok || mem.Computed {
		return false
	}
	id, ok := mem.Object.(*syntax.Ident)
	if !ok || id.Name != "Object" {
		return false
	}
	name, ok := memberPropName(mem)
	return ok && name == method
}

var jsReservedExportWords = map[string]struct{}{
	"default": {}, "__esModule": {}, "break": {}, "case": {}, "catch": {}, "class": {},
	"const": {}, "continue": {}, "debugger": {}, "delete": {}, "do": {}, "else": {},
	"enum": {}, "export": {}, "extends": {}, "false": {}, "finally": {}, "for": {},
	"function": {}, "if": {}, "import": {}, "in": {}, "instanceof": {}, "new": {},
	"null": {}, "return": {}, "super": {}, "switch": {}, "this": {}, "throw": {},
	"true": {}, "try": {}, "typeof": {}, "var": {}, "void": {}, "while": {}, "with": {},
	"yield": {}, "let": {}, "static": {}, "implements": {}, "interface": {}, "package": {},
	"private": {}, "protected": {}, "public": {}, "await": {}, "arguments": {}, "eval": {},
}

func isValidESMExportIdent(s string) bool {
	if s == "" {
		return false
	}
	if _, reserved := jsReservedExportWords[s]; reserved {
		return false
	}
	for i, r := range s {
		if !utf8.ValidRune(r) {
			return false
		}
		if i == 0 {
			if r != '_' && r != '$' && !unicode.IsLetter(r) {
				return false
			}
		} else {
			if r != '_' && r != '$' && !unicode.IsLetter(r) && !unicode.IsDigit(r) {
				return false
			}
		}
	}
	return true
}
