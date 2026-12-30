package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/bytecode"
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
	dynamic     bool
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
	linked      bool
	billedESM   bool
	pendingMod  bool
}

type esmCompileTx struct {
	prevResolved map[esmResolveCacheKey]*moejs.Module
	added        []*esmRecord
}

type esmTLASub struct {
	origin  asyncScope
	promise *moejs.Object
}

// esmLoader owns per-VM native ESM compilation, linking, synthetic wrappers,
// import.meta population, and resource budgets. It is strictly scoped to one
// Runtime (never process-global) and accessed exclusively on the EventLoop goroutine.
type esmLoader struct {
	rt       *Runtime
	resolver ESMResolver
	importer *moejs.Importer

	compiled           map[string]*esmRecord
	byModule           map[*moejs.Module]*esmRecord
	resolvedCache      map[esmResolveCacheKey]*moejs.Module
	scriptRefs         map[*moejs.Script]esmReferrerInfo
	cjsRefCache        map[esmReferrerInfo]*moejs.Script
	pendingOrigins     map[any][]asyncScope
	verifiedNamespaces map[*moejs.Object]struct{}
	tlaMu              sync.RWMutex
	inFlightTLA        map[string][]*esmTLASub
	activeTx           []*esmCompileTx
	pendingModules     int
	pendingBytes       int
	failedRealmModules int
	turnRefScript      *moejs.Script
	bufferMod          *moejs.Module
	rawLink            func(r *moejsengine.Realm, module any) (*moejsengine.ModuleGraph, error)
	loadStatic         bool
	inDynamicLoad      bool
}

func newESMLoader(rt *Runtime, custom ESMResolver) *esmLoader {
	el := &esmLoader{
		rt:                 rt,
		resolver:           custom,
		compiled:           make(map[string]*esmRecord),
		byModule:           make(map[*moejs.Module]*esmRecord),
		resolvedCache:      make(map[esmResolveCacheKey]*moejs.Module),
		scriptRefs:         make(map[*moejs.Script]esmReferrerInfo),
		cjsRefCache:        make(map[esmReferrerInfo]*moejs.Script),
		pendingOrigins:     make(map[any][]asyncScope),
		verifiedNamespaces: make(map[*moejs.Object]struct{}),
		inFlightTLA:        make(map[string][]*esmTLASub),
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
	clear(e.verifiedNamespaces)
	e.tlaMu.Lock()
	clear(e.inFlightTLA)
	e.tlaMu.Unlock()
	e.activeTx = nil
	e.pendingModules = 0
	e.pendingBytes = 0
	e.failedRealmModules = 0
	e.turnRefScript = nil
	e.loadStatic = false
	e.inDynamicLoad = false
}

func (e *esmLoader) clearPendingOrigins() {
	if e == nil || len(e.pendingOrigins) == 0 {
		return
	}
	clear(e.pendingOrigins)
}

func (e *esmLoader) isVerifiedNamespace(obj *moejs.Object) bool {
	if e == nil || obj == nil {
		return false
	}
	_, ok := e.verifiedNamespaces[obj]
	return ok
}

func (e *esmLoader) beginCompileTx() *esmCompileTx {
	tx := &esmCompileTx{
		prevResolved: maps.Clone(e.resolvedCache),
	}
	e.activeTx = append(e.activeTx, tx)
	return tx
}

func (e *esmLoader) popCompileTx(tx *esmCompileTx) {
	for i := len(e.activeTx) - 1; i >= 0; i-- {
		if e.activeTx[i] == tx {
			e.activeTx = append(e.activeTx[:i], e.activeTx[i+1:]...)
			return
		}
	}
}

func (e *esmLoader) commitCompileTx(tx *esmCompileTx) {
	if e == nil || tx == nil {
		return
	}
	e.popCompileTx(tx)
}

func (e *esmLoader) rollbackCompileTx(tx *esmCompileTx, releaseModLoaderBudget bool) {
	if e == nil || tx == nil {
		return
	}
	e.popCompileTx(tx)
	for _, rec := range tx.added {
		e.evictRecord(rec, releaseModLoaderBudget)
	}
	if tx.prevResolved != nil {
		e.resolvedCache = tx.prevResolved
	}
}

func (e *esmLoader) recordCompiled(rec *esmRecord) {
	e.compiled[rec.canonicalID] = rec
	e.byModule[rec.mod] = rec
	for _, tx := range e.activeTx {
		tx.added = append(tx.added, rec)
	}
}

func (e *esmLoader) evictRecord(rec *esmRecord, releaseModLoaderBudget bool) {
	if e == nil || rec == nil {
		return
	}
	if e.compiled[rec.canonicalID] == rec {
		delete(e.compiled, rec.canonicalID)
	}
	if rec.mod != nil {
		if e.byModule[rec.mod] == rec {
			delete(e.byModule, rec.mod)
		}
		for k, v := range e.resolvedCache {
			if v == rec.mod {
				delete(e.resolvedCache, k)
			}
		}
	}
	if rec.billedESM {
		rec.billedESM = false
		if releaseModLoaderBudget && e.rt != nil && e.rt.modLoader != nil {
			e.rt.modLoader.loadedCount--
			e.rt.modLoader.totalBytes -= rec.sourceBytes
		}
	}
	if rec.pendingMod {
		rec.pendingMod = false
		e.pendingModules--
		e.pendingBytes -= rec.sourceBytes
	}
}

func (e *esmLoader) isOriginUsable(origin asyncScope) bool {
	if origin.id == 0 && origin.hosts == nil {
		return false
	}
	if e.rt == nil || e.rt.loop == nil {
		return false
	}
	if e.rt.loop.IsScopeCanceled(origin.id) {
		return false
	}
	if origin.reload != nil && origin.reload.aborted.Load() {
		return false
	}
	if origin.hosts != nil && origin.hosts.dispatchError(e.rt.baseCtx) != nil {
		return false
	}
	return true
}

func (e *esmLoader) isOriginForegroundLive(origin asyncScope) bool {
	if e.rt == nil || origin.id == 0 {
		return false
	}
	sc := e.rt.getScope(origin.id)
	return sc != nil && !sc.outcomeSent.Load() && !sc.aborted.Load()
}

func (e *esmLoader) registerInFlightTLA(rlm *moejsengine.Realm, g *moejsengine.ModuleGraph, origin asyncScope, evalPromise *moejs.Object) {
	if e == nil || g == nil || evalPromise == nil {
		return
	}
	recs := g.Records()
	names := make([]string, 0, len(recs))
	seen := make(map[string]struct{}, len(recs))
	for _, code := range recs {
		if code == nil || code.Source == nil || code.Source.Name == "" {
			continue
		}
		name := code.Source.Name
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	if len(names) == 0 {
		return
	}
	sub := &esmTLASub{
		origin:  origin,
		promise: evalPromise,
	}
	e.tlaMu.Lock()
	for _, name := range names {
		e.inFlightTLA[name] = append(e.inFlightTLA[name], sub)
	}
	e.tlaMu.Unlock()
	if e.rt != nil && e.rt.promiseThen != nil {
		cleanup := makeHostFunc(rlm, "clearInFlightTLA", 1, func(_ *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
			e.removeInFlightTLA(names, sub)
			return moejs.Undefined(), nil
		})
		l := e.rt.loop
		l.internalThenDepth++
		_, _ = rlm.CallObject(e.rt.promiseThen, objVal(evalPromise), []moejs.Value{objVal(cleanup), objVal(cleanup)})
		l.internalThenDepth--
	}
}

func (e *esmLoader) removeInFlightTLA(names []string, target *esmTLASub) {
	if e == nil || target == nil {
		return
	}
	e.tlaMu.Lock()
	defer e.tlaMu.Unlock()
	for _, name := range names {
		subs := e.inFlightTLA[name]
		if len(subs) == 0 {
			continue
		}
		n := 0
		for _, sub := range subs {
			if sub != target {
				subs[n] = sub
				n++
			}
		}
		if n == 0 {
			delete(e.inFlightTLA, name)
		} else {
			clear(subs[n:])
			e.inFlightTLA[name] = subs[:n]
		}
	}
}

// adoptSharedModuleOrigin finds an alternative usable subscriber awaiting the
// same in-flight TLA module graph when excludingScope is canceled. It may be
// called off the event loop (including while EventLoop.mu is held) and strictly
// never acquires EventLoop.mu (using the caller-supplied isCanceled callback).
func (e *esmLoader) adoptSharedModuleOrigin(modName string, excludingScope int64, isCanceled func(int64) bool) (asyncScope, bool) {
	if e == nil || modName == "" {
		return asyncScope{}, false
	}
	e.tlaMu.RLock()
	subs := e.inFlightTLA[modName]
	if len(subs) == 0 {
		e.tlaMu.RUnlock()
		return asyncScope{}, false
	}
	var (
		liveFG   asyncScope
		hasFG    bool
		fallback asyncScope
		hasFB    bool
	)
	for _, sub := range subs {
		if sub == nil || sub.origin.id == excludingScope {
			continue
		}
		if sub.origin.id == 0 && sub.origin.hosts == nil {
			continue
		}
		if isCanceled != nil && isCanceled(sub.origin.id) {
			continue
		}
		if sub.origin.reload != nil && sub.origin.reload.aborted.Load() {
			continue
		}
		if sub.origin.hosts != nil && sub.origin.hosts.dispatchError(e.rt.baseCtx) != nil {
			continue
		}
		if e.isOriginForegroundLive(sub.origin) {
			if !hasFG {
				liveFG = sub.origin
				hasFG = true
			}
		} else if !hasFB {
			fallback = sub.origin
			hasFB = true
		}
	}
	e.tlaMu.RUnlock()
	if hasFG {
		return liveFG, true
	}
	if hasFB {
		return fallback, true
	}
	return asyncScope{}, false
}

// activeModuleEvalOrigin verifies on the live JS call stack whether execution
// is currently inside an in-flight async ESM module top-level body (after TLA
// or async dependency resume). Unattributed indirect eval / new Function frames
// and non-module async callbacks are strictly rejected.
func (e *esmLoader) activeModuleEvalOrigin(rlm *moejsengine.Realm) (asyncScope, string, bool) {
	if e == nil || rlm == nil {
		return asyncScope{}, "", false
	}
	e.tlaMu.RLock()
	empty := len(e.inFlightTLA) == 0
	e.tlaMu.RUnlock()
	if empty {
		return asyncScope{}, "", false
	}
	errObj := rlm.NewError(moejsengine.KindError, "")
	ed := errObj.ErrorData()
	if ed == nil {
		return asyncScope{}, "", false
	}
	for _, f := range ed.Frames() {
		code := f.Code()
		if code == nil {
			continue
		}
		if code.Source == nil {
			return asyncScope{}, "", false
		}
		srcName := code.Source.Name
		if srcName == "" || srcName == "<eval>" || srcName == "<anonymous>" || srcName == "anonymous" {
			return asyncScope{}, "", false
		}
		if code.Kind != bytecode.KindModule {
			continue
		}
		e.tlaMu.RLock()
		subs := append([]*esmTLASub(nil), e.inFlightTLA[srcName]...)
		e.tlaMu.RUnlock()
		if len(subs) == 0 {
			return asyncScope{}, "", false
		}
		var (
			liveFG   asyncScope
			hasFG    bool
			fallback asyncScope
			hasFB    bool
			pruned   bool
			kept     []*esmTLASub
		)
		for _, sub := range subs {
			if sub == nil {
				pruned = true
				continue
			}
			if sub.promise != nil {
				if st, _, ok := sub.promise.PromiseResult(); ok && st != moejs.PromisePending {
					pruned = true
					continue
				}
			}
			kept = append(kept, sub)
			if e.isOriginUsable(sub.origin) {
				if e.isOriginForegroundLive(sub.origin) {
					if !hasFG {
						liveFG = sub.origin
						hasFG = true
					}
				} else if !hasFB {
					fallback = sub.origin
					hasFB = true
				}
			}
		}
		if pruned {
			e.tlaMu.Lock()
			if len(kept) == 0 {
				delete(e.inFlightTLA, srcName)
			} else {
				e.inFlightTLA[srcName] = kept
			}
			e.tlaMu.Unlock()
		}
		if hasFG {
			return liveFG, srcName, true
		}
		if hasFB {
			return fallback, srcName, true
		}
		return asyncScope{}, "", false
	}
	return asyncScope{}, "", false
}

// installScopeWrapper wraps the realm's ImportHooks.Load and Link callbacks
// (before moejs/node.Install chains Meta) so dynamic import() preserves the
// initiating turn's real execution scope (execScope + runningScope) during
// synchronous evaluation and tracks in-flight async module graphs across TLA
// resumptions, while exiting the slice frame synchronously before Link returns
// so unrelated native microtasks can never borrow the importing turn's scope.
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
		isStatic := e.loadStatic
		prevDyn := e.inDynamicLoad
		e.inDynamicLoad = !isStatic
		defer func() { e.inDynamicLoad = prevDyn }()

		origin := e.rt.loop.effectiveOrigin(r)
		if e.rt.loop.reloadAborted() || (origin.reload != nil && origin.reload.aborted.Load()) {
			return nil, r.TypeError("module reload was rolled back")
		}
		mod, err := prevLoad(r, referrer, specifier)
		if err == nil && mod != nil {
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
		if e.rt.loop.reloadAborted() || (origin.reload != nil && origin.reload.aborted.Load()) {
			if m, ok := module.(*moejs.Module); ok {
				if rec := e.byModule[m]; rec != nil && !rec.linked {
					e.evictRecord(rec, true)
				}
			}
			return nil, r.TypeError("module reload was rolled back")
		}

		// Pre-initialize direct CJS dynamic imports BEFORE prevLink / EvaluateGraph
		// so failing CJS modules never enter MoeJS's Importer.links or Realm.instances
		// (preventing unbounded accumulation outside MaxModules / MaxTotalBytes).
		if m, ok := module.(*moejs.Module); ok {
			if rec := e.byModule[m]; rec != nil && rec.format == ESMFormatCJS && e.rt.modLoader != nil && e.rt.modLoader.cache[rec.canonicalID] == nil {
				l := e.rt.loop
				if rec.pendingMod {
					rec.pendingMod = false
					e.pendingModules--
					e.pendingBytes -= rec.sourceBytes
				}
				cjsSrc := rec.cjsSource
				rec.cjsSource = nil
				var (
					initErr     error
					interrupted bool
				)
				runInit := func() {
					_, initErr = e.rt.modLoader.requireResolvedCJS(l.vm, &modules.ResolvedModule{
						Kind:        modules.KindJS,
						ID:          rec.canonicalID,
						PackageRoot: rec.pkgRoot,
						Source:      cjsSrc,
					})
					interrupted = r.Interrupted()
				}
				if origin.id != 0 || origin.hosts != nil {
					var frame asyncSliceFrame
					l.enterSliceFrame(&frame, origin)
					runInit()
					if interrupted && isSoftInterrupt(initErr) && l.consumeReactionInterrupt(origin.id) {
						interrupted = false
					}
					l.exitSliceFrame(&frame)
					if interrupted && initErr != nil {
						if intErr, ok := initErr.(*moejs.InterruptedError); ok {
							l.vm.Interrupt(intErr.Value)
						}
					}
				} else {
					runInit()
				}
				if initErr != nil {
					e.evictRecord(rec, true)
					return nil, initErr
				}
			}
		}

		prevDyn := e.inDynamicLoad
		e.inDynamicLoad = false
		linkTx := e.beginCompileTx()
		g, err := prevLink(r, module)
		e.inDynamicLoad = prevDyn
		if err != nil {
			e.rollbackCompileTx(linkTx, true)
			if m, ok := module.(*moejs.Module); ok {
				if rec := e.byModule[m]; rec != nil && !rec.linked {
					e.evictRecord(rec, true)
				}
			}
			return nil, e.enrichLinkError(r, module, err)
		}
		e.commitCompileTx(linkTx)
		if m, ok := module.(*moejs.Module); ok {
			if rec := e.byModule[m]; rec != nil {
				rec.linked = true
			}
		}
		for _, rec := range linkTx.added {
			if rec != nil {
				rec.linked = true
			}
		}

		// Evaluate the linked module graph inside a real slice frame so
		// top-level synchronous code (and the sync prefix of TLA modules) runs
		// with foreground execScope + runningScope, then synchronously exit
		// before returning to MoeJS's microtask drain.
		l := e.rt.loop
		var (
			evalPromise *moejs.Object
			evalErr     error
		)
		if origin.id != 0 || origin.hosts != nil {
			var frame asyncSliceFrame
			l.enterSliceFrame(&frame, origin)
			_, evalPromise, evalErr = r.EvaluateGraph(g)
			interrupted := r.Interrupted()
			if interrupted && isSoftInterrupt(evalErr) && l.consumeReactionInterrupt(origin.id) {
				interrupted = false
			}
			l.exitSliceFrame(&frame)
			if interrupted {
				if intErr, ok := evalErr.(*moejs.InterruptedError); ok {
					l.vm.Interrupt(intErr.Value)
				}
				return nil, evalErr
			}
		} else {
			_, evalPromise, evalErr = r.EvaluateGraph(g)
			if r.Interrupted() && evalErr != nil {
				return nil, evalErr
			}
		}
		if evalErr == nil {
			if ns, ok := r.GraphBinding(g, moejsengine.ModuleBinding{Module: 0, Slot: -1}); ok && ns.IsObject() {
				e.verifiedNamespaces[ns.AsObject()] = struct{}{}
			}
		}
		if evalPromise != nil && (origin.id != 0 || origin.hosts != nil) {
			e.registerInFlightTLA(r, g, origin, evalPromise)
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
	newlyCompiled := !ok || rec == nil
	if !newlyCompiled && !rec.linked && e.rt.modLoader != nil && e.rt.modLoader.reload != nil {
		return moejs.Undefined(), throwTypeError(vm.Realm(), "require.reload() cannot link pending ES module")
	}
	linkTx := e.beginCompileTx()
	srcBytes := len(esmRes.Source)
	if newlyCompiled {
		limits := e.rt.modLoader.limits
		nextDepth := len(e.rt.modLoader.loading) + 1
		if nextDepth > limits.MaxDepth {
			e.rollbackCompileTx(linkTx, true)
			return moejs.Undefined(), &moejs.Exception{Value: objVal(e.rt.newGoError(vm, fmt.Errorf(
				"%w: max dependency depth %d exceeded while requiring %q",
				modules.ErrModuleLimitExceeded, limits.MaxDepth, esmRes.CanonicalID,
			)))}
		}
		totalLoaded := e.rt.modLoader.loadedCount + e.pendingModules + e.failedRealmModules
		if totalLoaded >= limits.MaxModules {
			e.rollbackCompileTx(linkTx, true)
			return moejs.Undefined(), &moejs.Exception{Value: objVal(e.rt.newGoError(vm, fmt.Errorf(
				"%w: max loaded modules %d exceeded while requiring %q",
				modules.ErrModuleLimitExceeded, limits.MaxModules, esmRes.CanonicalID,
			)))}
		}
		totalBytes := e.rt.modLoader.totalBytes + e.pendingBytes
		if srcBytes > limits.MaxTotalBytes-totalBytes {
			e.rollbackCompileTx(linkTx, true)
			return moejs.Undefined(), &moejs.Exception{Value: objVal(e.rt.newGoError(vm, fmt.Errorf(
				"%w: max total module bytes %d exceeded while requiring %q (%d bytes)",
				modules.ErrModuleLimitExceeded, limits.MaxTotalBytes, esmRes.CanonicalID, srcBytes,
			)))}
		}
		var err error
		rec, err = e.compileResolved(vm, esmRes, nextDepth)
		if err != nil {
			e.rollbackCompileTx(linkTx, true)
			return moejs.Undefined(), err
		}
		e.rt.modLoader.loadedCount++
		e.rt.modLoader.totalBytes += srcBytes
		rec.billedESM = true
		e.recordCompiled(rec)
	}

	rlm := vm.Realm()
	if e.rawLink == nil {
		e.rollbackCompileTx(linkTx, true)
		return moejs.Undefined(), &moejs.Exception{Value: objVal(e.rt.newGoError(vm, fmt.Errorf("%w: ESM linker unavailable", modules.ErrUnsupportedFormat)))}
	}
	prevDyn := e.inDynamicLoad
	e.inDynamicLoad = false
	g, err := e.rawLink(rlm, rec.mod)
	e.inDynamicLoad = prevDyn
	if err != nil {
		e.rollbackCompileTx(linkTx, true)
		return moejs.Undefined(), e.enrichLinkError(rlm, rec.mod, err)
	}

	// Refuse top-level await anywhere in the transitive static ESM graph without
	// evaluating or blocking sync require(). When rec pre-existed (e.g. from a
	// pending dynamic import()), MoeJS's Importer.links now caches g pointing at
	// linkTx.added, so keep those dependency records & budgets intact instead of
	// evicting them out from under the pending dynamic import.
	for _, code := range g.Records() {
		if code != nil && code.Async {
			if newlyCompiled {
				e.rollbackCompileTx(linkTx, true)
			} else {
				e.commitCompileTx(linkTx)
				rec.linked = true
				for _, added := range linkTx.added {
					if added != nil {
						added.linked = true
					}
				}
			}
			return moejs.Undefined(), &moejs.Exception{Value: objVal(e.rt.newGoError(vm, &moduleResolutionError{
				message: "ERR_REQUIRE_ASYNC_MODULE: cannot require() ES module with top-level await; use await import(...) instead",
				cause:   errRequireAsyncModule,
			}))}
		}
	}
	e.commitCompileTx(linkTx)
	rec.linked = true
	for _, added := range linkTx.added {
		if added != nil {
			added.linked = true
		}
	}

	loop := e.rt.loop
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
				if ns.IsObject() {
					e.verifiedNamespaces[ns.AsObject()] = struct{}{}
				}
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
	if ns.IsObject() {
		e.verifiedNamespaces[ns.AsObject()] = struct{}{}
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

func (e *esmLoader) referrerInfo(ref moejs.Referrer) (fromID, fromPkgRoot string, parentDepth int) {
	if ref == nil {
		return "", "", 0
	}
	switch r := ref.(type) {
	case *moejs.Module:
		if rec, ok := e.byModule[r]; ok && rec != nil {
			return rec.canonicalID, rec.pkgRoot, rec.depth
		}
		return r.Name(), "", 0
	case *moejs.Script:
		if info, ok := e.scriptRefs[r]; ok {
			return info.id, info.pkgRoot, 0
		}
		return "", "", 0
	default:
		return "", "", 0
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
	fromID, fromPkgRoot, parentDepth := e.referrerInfo(referrer)
	isDynamic := e.inDynamicLoad
	spec := strings.TrimSpace(specifier)

	cacheKey := esmResolveCacheKey{
		fromID:      fromID,
		fromPkgRoot: fromPkgRoot,
		spec:        spec,
		dynamic:     isDynamic,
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

	if resolved.Format == ESMFormatNative {
		if resolved.Native == nil {
			return nil, &moejs.Exception{Value: objVal(e.rt.newGoError(vm, fmt.Errorf("%w: missing native module %q", modules.ErrModuleNotFound, req.Specifier)))}
		}
		if resolved.CanonicalID == "" {
			resolved.CanonicalID = "native:" + resolved.Native.Name
		}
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
	alreadyInModCache := (resolved.Format == ESMFormatCJS || resolved.Format == ESMFormatNative) &&
		e.rt.modLoader.cache[resolved.CanonicalID] != nil
	srcBytes := len(resolved.Source)
	if !alreadyInModCache {
		totalLoaded := e.rt.modLoader.loadedCount + e.pendingModules + e.failedRealmModules
		if totalLoaded >= limits.MaxModules {
			return nil, &moejs.Exception{Value: objVal(e.rt.newGoError(vm, fmt.Errorf(
				"%w: max loaded modules %d exceeded while importing %q (%s)",
				modules.ErrModuleLimitExceeded, limits.MaxModules, req.Specifier, resolved.CanonicalID,
			)))}
		}
		totalBytes := e.rt.modLoader.totalBytes + e.pendingBytes
		if srcBytes > limits.MaxTotalBytes-totalBytes {
			return nil, &moejs.Exception{Value: objVal(e.rt.newGoError(vm, fmt.Errorf(
				"%w: max total module bytes %d exceeded while importing %q (%s, %d bytes)",
				modules.ErrModuleLimitExceeded, limits.MaxTotalBytes, req.Specifier, resolved.CanonicalID, srcBytes,
			)))}
		}
	}

	rec, err := e.compileResolved(vm, resolved, nextDepth)
	if err != nil {
		return nil, err
	}

	// Charge module count & bytes for newly compiled ESM/TS/JSON modules.
	// CJS and Native modules charge their permanent budgets inside modLoader
	// when evaluated in populateMeta; reserve pending quota here until then so
	// un-evaluated or failed synthetic wrappers cannot bypass limits.
	switch resolved.Format {
	case ESMFormatESM, ESMFormatTS, ESMFormatJSON:
		e.rt.modLoader.loadedCount++
		e.rt.modLoader.totalBytes += srcBytes
		rec.billedESM = true
	case ESMFormatCJS, ESMFormatNative:
		if e.rt.modLoader.cache[rec.canonicalID] == nil {
			e.pendingModules++
			e.pendingBytes += srcBytes
			rec.pendingMod = true
		}
	}

	e.recordCompiled(rec)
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
		esmSrc := rewriteESMModuleSource(rec.canonicalID, string(res.Source), false, ctx)
		mod, err = moejs.CompileWith(rec.canonicalID, esmSrc, moejs.CompileOptions{
			TypeScript: false,
			Context:    ctx,
		})
	case ESMFormatTS:
		tsSrc := rewriteESMModuleSource(rec.canonicalID, string(res.Source), true, ctx)
		mod, err = moejs.CompileWith(rec.canonicalID, tsSrc, moejs.CompileOptions{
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
		// Snapshot both the NativeModule struct and its Exports map immediately
		// so a custom registry reusing scratch structs/maps across lookups in
		// the same module graph cannot alias earlier modules' exports.
		owned := *res.Native
		owned.Exports = maps.Clone(res.Native.Exports)
		rec.native = &owned
		if rec.canonicalID == "" {
			rec.canonicalID = "native:" + owned.Name
		}
		names := sortedExportableNames(owned.Exports)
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
			e.failedRealmModules++
			e.evictRecord(rec, true)
			return &moejs.Exception{Value: objVal(e.rt.newGoError(vm, fmt.Errorf("failed to parse JSON module %q: JSON.parse unavailable", rec.canonicalID)))}
		}
		jsonSrc := rec.jsonSource
		rec.jsonSource = nil
		val, err := callObj(rlm, e.rt.jsonParseFn, moejs.Undefined(), strVal(string(jsonSrc)))
		if err != nil {
			e.failedRealmModules++
			e.evictRecord(rec, true)
			return err
		}
		_ = defineDataProp(rlm, meta, "url", strVal(rec.url), true, true, true)
		_ = defineDataProp(rlm, meta, "binding", val, false, false, false)
		return nil

	case ESMFormatNative:
		if rec.pendingMod {
			rec.pendingMod = false
			e.pendingModules--
			e.pendingBytes -= rec.sourceBytes
		}
		val, err := e.rt.modLoader.requireResolvedNative(vm, rec.canonicalID, rec.native)
		if err != nil {
			e.failedRealmModules++
			e.evictRecord(rec, true)
			return err
		}
		_ = defineDataProp(rlm, meta, "url", strVal(rec.url), true, true, true)
		_ = defineDataProp(rlm, meta, "binding", val, false, false, false)
		return nil

	case ESMFormatCJS:
		if rec.pendingMod {
			rec.pendingMod = false
			e.pendingModules--
			e.pendingBytes -= rec.sourceBytes
		}
		cjsSrc := rec.cjsSource
		rec.cjsSource = nil
		val, err := e.rt.modLoader.requireResolvedCJS(vm, &modules.ResolvedModule{
			Kind:        modules.KindJS,
			ID:          rec.canonicalID,
			PackageRoot: rec.pkgRoot,
			Source:      cjsSrc,
		})
		if err != nil {
			// Because populateMeta runs after Realm.instantiateGraph recorded
			// this synthetic wrapper in Realm.instances, count it against
			// MaxModules while evicting our loader index & source bytes.
			e.failedRealmModules++
			e.evictRecord(rec, true)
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
		message = fmt.Sprintf("%s (hint: %s)", modules.ErrModuleLimitExceeded, discoverHint)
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

func (r *Runtime) activePackageContext() *modules.PackageContext {
	if r == nil {
		return nil
	}
	if r.pkgCtxProvider != nil {
		if ctx := r.pkgCtxProvider(); ctx != nil {
			return ctx
		}
	}
	return r.pkgCtx
}

func isAutoFetchCandidateSpecifier(spec string) bool {
	if spec == "" || spec == "buffer" {
		return false
	}
	if strings.HasPrefix(spec, ".") ||
		strings.HasPrefix(spec, "/") ||
		strings.HasPrefix(spec, "#") ||
		strings.HasPrefix(spec, "node:") ||
		strings.HasPrefix(spec, "file:") ||
		strings.HasPrefix(spec, "http:") ||
		strings.HasPrefix(spec, "https:") ||
		strings.HasPrefix(spec, "data:") ||
		strings.HasPrefix(spec, "doro:") {
		return false
	}
	return true
}

func (e *esmLoader) isLockedPackageCaller(referrerID, referrerPkgRoot string) bool {
	if strings.HasPrefix(referrerID, "/pkg/") || strings.HasPrefix(referrerPkgRoot, "/pkg/") {
		return true
	}
	pkgCtx := e.rt.activePackageContext()
	if pkgCtx == nil || len(pkgCtx.Packages) == 0 {
		return false
	}
	if referrerPkgRoot != "" {
		if _, ok := pkgCtx.Packages[referrerPkgRoot]; ok {
			return true
		}
	}
	if referrerID != "" {
		for root := range pkgCtx.Packages {
			if root == referrerID || (root != "/" && strings.HasPrefix(referrerID, root+"/")) {
				return true
			}
		}
	}
	return false
}

func (e *esmLoader) shouldPrepareDynamicImport(referrerID, spec string, isStatic bool) bool {
	if e == nil || e.rt == nil || e.rt.prepareDynamicImport == nil {
		return false
	}
	if e.rt.closed.Load() || e.rt.loop == nil || e.rt.loop.IsClosing() || e.rt.loop.reloadAborted() {
		return false
	}
	if e.rt.modLoader != nil && e.rt.modLoader.reload != nil {
		return false
	}
	if !isAutoFetchCandidateSpecifier(spec) || e.rt.isUnavailableCapability(spec) {
		return false
	}
	referrerPkgRoot := ""
	if referrerID != "" {
		if rec := e.compiled[referrerID]; rec != nil {
			referrerPkgRoot = rec.pkgRoot
		} else if e.rt.modLoader != nil {
			if entry := e.rt.modLoader.cache[referrerID]; entry != nil {
				referrerPkgRoot = entry.packageRoot
			}
		}
	}
	// Locked packages have sealed dependency tables in PackageContext; a missing
	// bare specifier from a locked package is an undeclared/phantom dependency
	// rejection, never an eligible host auto-fetch request.
	if e.isLockedPackageCaller(referrerID, referrerPkgRoot) {
		return false
	}
	_, err := e.resolveWithFallback(ESMResolveRequest{
		ReferrerID:      referrerID,
		ReferrerPkgRoot: referrerPkgRoot,
		Specifier:       spec,
		Dynamic:         !isStatic,
	})
	return err != nil && errors.Is(err, modules.ErrModuleNotFound) && !errors.Is(err, errUnmountedBuiltin)
}

func (e *esmLoader) wrapPrepareDynamicImportError(vm *moejs.Runtime, spec string, err error) *moejs.Object {
	if errors.Is(err, context.DeadlineExceeded) {
		return e.rt.newGoError(vm, &moduleResolutionError{
			message: "module preparation timed out",
			cause:   err,
		})
	}
	if errors.Is(err, context.Canceled) {
		return e.rt.newGoError(vm, &moduleResolutionError{
			message: "module preparation canceled",
			cause:   err,
		})
	}
	wrapped := e.wrapESMResolveError(vm, spec, err)
	if ex, ok := wrapped.(*moejs.Exception); ok && ex.Value.IsObject() {
		return ex.Value.AsObject()
	}
	return e.rt.newGoError(vm, &moduleResolutionError{
		message: "cannot import module (hint: " + discoverHint + ")",
		cause:   err,
	})
}

func (r *Runtime) makeDynamicImportFunc(vm *moejs.Runtime) *moejs.Object {
	rlm := vm.Realm()
	return makeHostFunc(rlm, "imp", 3, func(rm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		return r.handleDynamicImportCall(vm, rm, moejs.Arg(args, 0), moejs.Arg(args, 1), moejs.Arg(args, 2), false)
	})
}

// resolveDynamicImportCaller derives the true caller identity from the live JS
// stack instead of trusting attacker-controlled arguments to public `.imp`.
// It returns (referrerID, allowPrepare):
//   - Interactive turn frames (recorded in r.turnLines) allow PrepareDynamicImport
//     with referrerID == "" ONLY when claimed == "".
//   - Compiled ESM/CJS module frames allow PrepareDynamicImport ONLY when
//     claimed matches the actual live caller module's Source.Name.
//   - Unknown, spoofed, <eval>, or <anonymous> frames never trigger PrepareDynamicImport.
func (r *Runtime) resolveDynamicImportCaller(rm *moejs.Realm, claimed string, isStatic bool) (string, bool) {
	if rm == nil {
		return "", false
	}
	if isStatic {
		// Private impStatic is only reachable from generated top-level turn prologues.
		return "", true
	}
	errObj := rm.NewError(moejsengine.KindError, "")
	ed := errObj.ErrorData()
	if ed == nil {
		return "", false
	}
	for _, f := range ed.Frames() {
		code := f.Code()
		if code == nil {
			continue
		}
		if code.Source == nil {
			return "", false
		}
		srcName := code.Source.Name
		if srcName == "" || srcName == "<eval>" || srcName == "<anonymous>" || srcName == "anonymous" {
			return "", false
		}
		isKnownMod := strings.HasPrefix(srcName, "/")
		if !isKnownMod && r.esmLoader != nil {
			if _, ok := r.esmLoader.compiled[srcName]; ok {
				isKnownMod = true
			}
		}
		if !isKnownMod && r.modLoader != nil {
			if _, ok := r.modLoader.cache[srcName]; ok {
				isKnownMod = true
			}
		}
		if isKnownMod {
			// Package/module frame: must explicitly match claimed referrer (rejecting
			// spoofed empty "" or foreign referrerID calls via public globalThis.imp).
			if claimed == srcName {
				return srcName, true
			}
			return srcName, false
		}
		if _, isTurn := r.turnLines.Load(srcName); isTurn {
			if claimed == "" {
				return "", true
			}
			return "", false
		}
		return "", false
	}
	return "", false
}

func (r *Runtime) handleDynamicImportCall(vm *moejs.Runtime, rm *moejs.Realm, specVal, refVal, nativeImportVal moejs.Value, isStatic bool) (moejs.Value, error) {
	if !isCallable(nativeImportVal) {
		return moejs.Undefined(), throwTypeError(rm, "invalid dynamic import helper")
	}
	nativeImportFn := nativeImportVal.AsObject()

	invokeNative := func(arg moejs.Value) (moejs.Value, error) {
		if r.esmLoader != nil {
			prevStatic := r.esmLoader.loadStatic
			r.esmLoader.loadStatic = isStatic
			defer func() { r.esmLoader.loadStatic = prevStatic }()
		}
		return rm.CallObject(nativeImportFn, moejs.Undefined(), []moejs.Value{arg})
	}

	if r.prepareDynamicImport == nil || r.esmLoader == nil {
		return invokeNative(specVal)
	}

	specStrObj, err := rm.ToString(specVal)
	if err != nil {
		if ex, ok := err.(*moejs.Exception); ok {
			pVal, _, reject := vm.NewPromise()
			_ = reject(ex.Value)
			return pVal, nil
		}
		return moejs.Undefined(), err
	}
	rawSpec := specStrObj.GoString()
	trimmedSpec := strings.TrimSpace(rawSpec)
	claimedRef := ""
	if refVal.IsString() {
		claimedRef = refVal.AsString().GoString()
	}
	referrerID, allowPrepare := r.resolveDynamicImportCaller(rm, claimedRef, isStatic)
	if !allowPrepare || !r.esmLoader.shouldPrepareDynamicImport(referrerID, trimmedSpec, isStatic) {
		return invokeNative(strVal(rawSpec))
	}

	origin, sharedMod := r.resolveHostOrigin(vm, r.loop.execScope, nil)
	fromModuleEval := sharedMod != ""
	if origin.reload != nil && origin.reload.aborted.Load() {
		return r.loop.pendingPromise(), nil
	}
	if origin.id == 0 && origin.hosts == nil {
		return invokeNative(strVal(rawSpec))
	}

	callCtx, ownerScope, cleanup := r.deriveCallContext(nil, nil, origin, fromModuleEval)
	if !ownerScope.canSettleHostCall() {
		cleanup()
		return r.loop.pendingPromise(), nil
	}
	if authErr := r.checkHostAuthorization(origin, nil, callCtx); authErr != nil {
		cleanup()
		return invokeNative(strVal(rawSpec))
	}

	p := r.newHostPromise(vm)
	if !r.loop.beginHostCall(origin.id) {
		cleanup()
		return objVal(p.promise), nil
	}
	var finished atomic.Bool
	finishAbortedOnce := func() {
		if finished.CompareAndSwap(false, true) {
			r.loop.finishHostCall(origin.id, false)
		}
	}

	prepareFn := r.prepareDynamicImport
	go func() {
		defer cleanup()
		var prepErr error
		func() {
			defer func() {
				if rec := recover(); rec != nil {
					prepErr = errors.New("prepare dynamic import panicked")
				}
			}()
			prepErr = prepareFn(callCtx, trimmedSpec, referrerID)
		}()
		if (ownerScope != nil && ownerScope.aborted.Load()) ||
			(origin.reload != nil && origin.reload.aborted.Load()) ||
			r.closed.Load() || r.loop.IsClosing() {
			finishAbortedOnce()
			return
		}
		scheduled := r.loop.RunOnLoop(func(vm *moejs.Runtime) {
			rm := vm.Realm()
			rm.HoldJobs()
			var drainErr error
			r.loop.withAsyncScope(origin, func() {
				if r.closed.Load() || r.loop.IsClosing() ||
					!ownerScope.canSettleHostCall() ||
					r.loop.currentScopeCanceled() ||
					(origin.reload != nil && origin.reload.aborted.Load()) {
					finishAbortedOnce()
					return
				}
				if prepErr != nil {
					if !finished.CompareAndSwap(false, true) {
						return
					}
					jsErr := r.esmLoader.wrapPrepareDynamicImportError(vm, trimmedSpec, prepErr)
					r.settleHostPromise(vm, ownerScope, p, objVal(jsErr), true, nil)
					return
				}
				if dispatchErr := origin.hosts.dispatchError(r.baseCtx); dispatchErr != nil {
					// The originating turn completed normally (not canceled/aborted),
					// but its host deadline or borrowed frame expired before delivery.
					// Stop loading and explicitly reject the saved Promise so later
					// turns awaiting it never hang indefinitely.
					if !finished.CompareAndSwap(false, true) {
						return
					}
					jsErr := r.esmLoader.wrapPrepareDynamicImportError(vm, trimmedSpec, dispatchErr)
					r.settleHostPromise(vm, ownerScope, p, objVal(jsErr), true, nil)
					return
				}
				var innerVal moejs.Value
				var callErr error
				func() {
					if r.esmLoader != nil {
						prevStatic := r.esmLoader.loadStatic
						r.esmLoader.loadStatic = isStatic
						defer func() { r.esmLoader.loadStatic = prevStatic }()
					}
					innerVal, callErr = rm.CallObject(nativeImportFn, moejs.Undefined(), []moejs.Value{strVal(rawSpec)})
				}()
				if !finished.CompareAndSwap(false, true) {
					return
				}
				if callErr != nil {
					var rejVal moejs.Value
					if ex, ok := callErr.(*moejs.Exception); ok {
						rejVal = ex.Value
					} else {
						rejVal = objVal(r.esmLoader.wrapPrepareDynamicImportError(vm, trimmedSpec, callErr))
					}
					r.settleHostPromise(vm, ownerScope, p, rejVal, true, nil)
					return
				}
				innerObj := nativePromise(innerVal)
				if innerObj == nil {
					r.settleHostPromise(vm, ownerScope, p, innerVal, false, nil)
					return
				}
				// The off-loop PrepareDynamicImport host call has completed; release
				// beginHostCall immediately so a forever-pending TLA module or custom
				// non-settling Promise cannot leak PendingCalls, then forward
				// innerObj's settlement using the saved original Promise.prototype.then.
				r.loop.finishHostCall(origin.id, true)
				var settled atomic.Bool
				forward := func(val moejs.Value, rejected bool) {
					if !settled.CompareAndSwap(false, true) {
						return
					}
					if r.closed.Load() || r.loop.IsClosing() ||
						!ownerScope.canSettleHostCall() ||
						r.loop.IsScopeCanceled(origin.id) ||
						(origin.reload != nil && origin.reload.aborted.Load()) {
						return
					}
					_ = rm.SettlePromise(p.promise, val, rejected)
				}
				okCb := makeHostFunc(rm, "dynImportOk", 1, func(_ *moejs.Realm, _ moejs.Value, cbArgs []moejs.Value) (moejs.Value, error) {
					forward(moejs.Arg(cbArgs, 0), false)
					return moejs.Undefined(), nil
				})
				failCb := makeHostFunc(rm, "dynImportFail", 1, func(_ *moejs.Realm, _ moejs.Value, cbArgs []moejs.Value) (moejs.Value, error) {
					forward(moejs.Arg(cbArgs, 0), true)
					return moejs.Undefined(), nil
				})
				r.loop.internalThenDepth++
				_, thenErr := rm.CallObject(r.promiseThen, innerVal, []moejs.Value{objVal(okCb), objVal(failCb)})
				r.loop.internalThenDepth--
				if thenErr != nil {
					forward(objVal(r.esmLoader.wrapPrepareDynamicImportError(vm, trimmedSpec, thenErr)), true)
				}
			})
			drainErr = r.loop.releaseJobsIsolated(origin.id, nil)
			if drainErr != nil && !isSoftInterrupt(drainErr) {
				r.reportAsyncError(origin.id, drainErr)
			}
		})
		if !scheduled {
			finishAbortedOnce()
		}
	}()
	return objVal(p.promise), nil
}

// --- Unified #430 ESM resolver backed by modules.ResolveUnified ---

func (e *esmLoader) defaultResolve(req ESMResolveRequest) (*ESMResolvedModule, error) {
	reg := e.rt.modLoader.reg
	spec := req.Specifier
	explicitNodeScheme := strings.HasPrefix(spec, "node:")
	pkgCtx := e.rt.activePackageContext()

	resolved, err := modules.ResolveUnified(reg, modules.ResolveRequest{
		Referrer:        req.ReferrerID,
		ReferrerPkgRoot: req.ReferrerPkgRoot,
		Specifier:       spec,
		Mode:            modules.ModeImport,
		PackageContext:  pkgCtx,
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
			PackageContext:  pkgCtx,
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
