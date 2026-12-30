package engine

import (
	"errors"
	"fmt"
	"maps"
	"path"
	"runtime"
	"slices"
	"strings"
	"sync"
	"weak"

	"github.com/MoeForge/moejs"
	moejsengine "github.com/MoeForge/moejs/engine"
	"github.com/klarkxy/doro/mode/internal/modules"
)

// discardedReloadState tracks virtual module IDs whose reload attempt rolled
// back on a given EventLoop (weak-keyed with GC cleanup so closed loops are
// never retained and reloadAborted never acquires l.mu).
type discardedReloadState struct {
	mu      sync.RWMutex
	modules map[string]struct{}
}

func (s *discardedReloadState) add(id string) {
	if id == "" {
		return
	}
	s.mu.Lock()
	if s.modules == nil {
		s.modules = make(map[string]struct{})
	}
	s.modules[id] = struct{}{}
	s.mu.Unlock()
}

func (s *discardedReloadState) has(id string) bool {
	if s == nil || id == "" {
		return false
	}
	s.mu.RLock()
	_, ok := s.modules[id]
	s.mu.RUnlock()
	return ok
}

var discardedReloadLoops sync.Map // map[weak.Pointer[EventLoop]]*discardedReloadState

func markReloadDiscarded(l *EventLoop, moduleIDs ...string) {
	if l == nil {
		return
	}
	wp := weak.Make(l)
	val, loaded := discardedReloadLoops.LoadOrStore(wp, &discardedReloadState{})
	if !loaded {
		runtime.AddCleanup(l, func(key weak.Pointer[EventLoop]) {
			discardedReloadLoops.Delete(key)
		}, wp)
	}
	st := val.(*discardedReloadState)
	for _, id := range moduleIDs {
		st.add(id)
	}
}

func getDiscardedReloadState(l *EventLoop) *discardedReloadState {
	if l == nil {
		return nil
	}
	v, ok := discardedReloadLoops.Load(weak.Make(l))
	if !ok {
		return nil
	}
	return v.(*discardedReloadState)
}

type reloadAttempt struct {
	published moduleCache
	// Register async calls for cancellation in addition to their owning turn.
	// Named owner to match Wave 1 / #349 hostfunc.go integration; a separate
	// pointer keeps successful callbacks from retaining the old cache.
	owner *evalScope
	// Settlement is queued on the same loop, so none of these calls can
	// settle before the synchronous initializer commits or rolls back.
	pending      map[int64]int
	privateReads []resolveKey
	candidateIDs []string
}

// trackPendingCall records an async HostFunc call started during an active
// reload so rollback can transfer its pending count via abandonReloadCalls.
func (a *reloadAttempt) trackPendingCall(scopeID int64) {
	if a == nil {
		return
	}
	if a.pending == nil {
		a.pending = make(map[int64]int)
	}
	a.pending[scopeID]++
}

// Called on the loop only (possibly with l.mu already held). Reactions can still
// run JS and read the published cache. Gate new timers and async host calls at
// registration.
func (l *EventLoop) reloadAborted() bool {
	owner := l.execScope.reload
	if owner != nil && owner.aborted.Load() {
		return true
	}
	// Untracked native continuations created via dynamic eval/Function inside a
	// rolled-back reload candidate resume during ReleaseJobs with an unattributed
	// execScope. Inspect the live interpreter stack (pure Go, getter-free via
	// NewError/ErrorData) to gate only unattributed async frames whose source
	// matches a rolled-back candidate module, without ever blocking unrelated
	// unscoped RunOnLoop background jobs (even while a foreground turn awaits).
	if l.execScope == (asyncScope{}) && l.realm != nil {
		if st := getDiscardedReloadState(l); st != nil {
			errObj := l.realm.NewError(moejsengine.KindError, "")
			if ed := errObj.ErrorData(); ed != nil {
				for _, f := range ed.Frames() {
					code := f.Code()
					if code != nil && code.Async && code.Source != nil && st.has(code.Source.Name) {
						return true
					}
				}
			}
		}
	}
	return false
}

// Resolve through the same parent and package rules as require. An old binding
// pins both the virtual ID and the backing file. A new alias may address an
// already loaded module, but reload never performs a first initialization.
func (m *moduleLoader) reloadFrom(vm *moejs.Runtime, key resolveKey) (moejs.Value, error) {
	rlm := vm.Realm()
	if m.reload != nil {
		return moejs.Undefined(), throwTypeError(rlm, "require.reload() cannot be nested during reload")
	}
	old := m.boundModule(key)
	if old != nil {
		if err := checkReloadable(rlm, old); err != nil {
			return moejs.Undefined(), err
		}
	}
	resolved, err := m.resolveForRequire(key)
	if err != nil {
		if strings.EqualFold(path.Ext(key.spec), ".mjs") && errors.Is(err, modules.ErrModuleNotFound) {
			err = modules.ErrUnsupportedFormat
		}
		return moejs.Undefined(), &moejs.Exception{Value: objVal(m.wrapResolveError(vm, key.spec, err))}
	}
	if resolved.Kind == modules.KindNative || resolved.Format == modules.FormatBuiltin {
		return moejs.Undefined(), throwTypeError(rlm, "require.reload() does not support native modules")
	}
	if resolved.Format == modules.FormatESM {
		return moejs.Undefined(), throwTypeError(rlm, "require.reload() does not support ES modules")
	}
	if old == nil {
		old = m.cache[resolved.ID]
		if old == nil {
			return moejs.Undefined(), throwTypeError(rlm, "require.reload() needs an already loaded module: call require(name) first")
		}
		if err := checkReloadable(rlm, old); err != nil {
			return moejs.Undefined(), err
		}
	}
	if old.id != resolved.ID || old.packageRoot != resolved.PackageRoot || old.origin != resolved.Origin {
		return moejs.Undefined(), throwTypeError(rlm, "require.reload(): module source changed")
	}
	return m.replaceModule(vm, key, resolved, old)
}

func checkReloadable(rlm *moejs.Realm, entry *cjsModule) error {
	switch {
	case entry.isESM:
		return throwTypeError(rlm, "require.reload() does not support ES modules")
	case !entry.loaded:
		return throwTypeError(rlm, "require.reload(): module is still initializing")
	case strings.HasPrefix(entry.id, "native:"):
		return throwTypeError(rlm, "require.reload() does not support native modules")
	case entry.origin == "":
		return throwTypeError(rlm, "require.reload(): source does not support reload (local modules only)")
	default:
		return nil
	}
}

// Initialization is synchronous on one event loop. Keep the published view
// intact while ordinary require calls use candidate maps for cycles and new
// dependencies. Shared JS objects and external effects are not transactional.
func (m *moduleLoader) replaceModule(vm *moejs.Runtime, key resolveKey, resolved *modules.ResolvedModule, old *cjsModule) (moejs.Value, error) {
	// Bound cumulative MoeJS Realm module instances retained from earlier
	// failed reloads that evaluated new ESM dependencies before rolling back.
	maxRetainedMods := max(m.limits.MaxModules*2, 4)
	maxRetainedBytes := max(m.limits.MaxTotalBytes*2, 64*1024)
	if m.retainedRolledBackESMMods >= maxRetainedMods || m.retainedRolledBackESMBytes >= maxRetainedBytes {
		return moejs.Undefined(), &moejs.Exception{Value: objVal(m.rt.newGoError(vm, fmt.Errorf(
			"%w: max retained rolled-back ESM reload budget exceeded while reloading %q (%d modules, %d bytes)",
			modules.ErrModuleLimitExceeded, key.spec, m.retainedRolledBackESMMods, m.retainedRolledBackESMBytes,
		)))}
	}
	before := m.moduleCache
	attempt := &reloadAttempt{
		published: before,
		owner:     &evalScope{hosts: &hostLifetime{}},
		pending:   make(map[int64]int),
	}
	m.reload = attempt
	loop := m.rt.loop
	// Keep the caller's turn. If a discarded reaction starts another
	// reload, it cannot regain the ability to schedule background work.
	previous := loop.execScope.reload
	if !loop.reloadAborted() {
		loop.execScope.reload = attempt.owner
	}
	timers := loop.timerCheckpoint()
	m.moduleCache = moduleCache{
		cache:       maps.Clone(before.cache),
		resolvedIDs: maps.Clone(before.resolvedIDs),
		pendingIDs:  maps.Clone(before.pendingIDs),
		cycles:      slices.Clone(before.cycles),
		loadedCount: before.loadedCount - 1,
		totalBytes:  before.totalBytes - old.sourceBytes,
	}
	// Discard newly bound native exports' help alongside a failed candidate.
	hostDocs, modDocs := m.rt.nativeHostDocs, m.rt.modDocs
	m.rt.nativeHostDocs = maps.Clone(hostDocs)
	m.rt.modDocs = maps.Clone(modDocs)
	var esmTx *esmCompileTx
	var verifiedBefore map[*moejs.Object]struct{}
	if m.rt != nil && m.rt.esmLoader != nil {
		esmTx = m.rt.esmLoader.beginCompileTx()
		verifiedBefore = maps.Clone(m.rt.esmLoader.verifiedNamespaces)
	}
	committed := false
	defer func() {
		m.reload = nil
		loop.execScope.reload = previous
		if !committed {
			markReloadDiscarded(loop, append(attempt.candidateIDs, resolved.ID)...)
			attempt.owner.aborted.Store(true)
			attempt.owner.cancelHostCalls()
			loop.abandonReloadCalls(attempt.pending)
			loop.cancelTimersAfter(timers)
			for _, pk := range attempt.privateReads {
				delete(pk.discarded.pins, pk.spec)
			}
			m.moduleCache = before
			if esmTx != nil {
				for _, rec := range esmTx.added {
					if rec != nil && rec.linked {
						m.retainedRolledBackESMMods++
						m.retainedRolledBackESMBytes += rec.sourceBytes
					}
				}
				// m.moduleCache = before already restored loadedCount and totalBytes;
				// roll back newly compiled ESM records and resolvedCache without
				// double-decrementing modLoader counters.
				m.rt.esmLoader.rollbackCompileTx(esmTx, false)
				for ns := range m.rt.esmLoader.verifiedNamespaces {
					if _, existed := verifiedBefore[ns]; !existed {
						delete(m.rt.esmLoader.verifiedNamespaces, ns)
					}
				}
			}
			m.rt.nativeHostDocs, m.rt.modDocs = hostDocs, modDocs
		} else if esmTx != nil {
			m.rt.esmLoader.commitCompileTx(esmTx)
		}
	}()

	exports, err := m.loadResolved(vm, key, resolved)
	if err != nil {
		return moejs.Undefined(), err
	}
	committed = true
	return exports, nil
}
