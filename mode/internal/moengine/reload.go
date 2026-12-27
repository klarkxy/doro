package moengine

import (
	"maps"
	"runtime"
	"slices"
	"strings"
	"sync"
	"weak"

	"github.com/MoeForge/moejs"
	"github.com/klarkxy/doro/mode/internal/modules"
)

// discardedReloadLoops maps EventLoops that have rolled back a module reload
// to a weak pointer to their owning Runtime (cleaned up on GC), so
// reloadAborted never acquires l.mu (which scheduleTimer / jsSetImmediate /
// scheduleCallback already hold) and never retains closed Runtimes/EventLoops.
var discardedReloadLoops sync.Map // map[weak.Pointer[EventLoop]]weak.Pointer[Runtime]

func markReloadDiscarded(l *EventLoop, rt *Runtime) {
	if l == nil || rt == nil {
		return
	}
	wp := weak.Make(l)
	if _, loaded := discardedReloadLoops.LoadOrStore(wp, weak.Make(rt)); !loaded {
		runtime.AddCleanup(l, func(key weak.Pointer[EventLoop]) {
			discardedReloadLoops.Delete(key)
		}, wp)
	}
}

func discardedReloadRuntime(l *EventLoop) *Runtime {
	if l == nil {
		return nil
	}
	v, ok := discardedReloadLoops.Load(weak.Make(l))
	if !ok {
		return nil
	}
	return v.(weak.Pointer[Runtime]).Value()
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
}

// Called on the loop only (possibly with l.mu already held). Reactions can still
// run JS and read the published cache. Gate new timers and async host calls at
// registration.
func (l *EventLoop) reloadAborted() bool {
	owner := l.execScope.reload
	if owner != nil && owner.aborted.Load() {
		return true
	}
	// Untracked native continuations (such as dynamic eval/Function native
	// await) run during ReleaseJobs after clearExecScopeForDrain() with an
	// unattributed execScope while a foreground turn is live in rt.scopes.
	// Using rt.scopeMu (leaf lock, never held across l.mu) distinguishes
	// ReleaseJobs during an active turn from unscoped RunOnLoop background jobs.
	if l.execScope == (asyncScope{}) {
		if rt := discardedReloadRuntime(l); rt != nil {
			rt.scopeMu.RLock()
			hasLive := len(rt.scopes) > 0
			rt.scopeMu.RUnlock()
			if hasLive {
				return true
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
	resolved, err := modules.Resolve(m.reg, key.fromID, key.fromPkgRoot, key.spec)
	if err != nil {
		return moejs.Undefined(), &moejs.Exception{Value: objVal(m.wrapResolveError(vm, key.spec, err))}
	}
	if resolved.Kind == modules.KindNative {
		return moejs.Undefined(), throwTypeError(rlm, "require.reload() does not support native modules")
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
	committed := false
	defer func() {
		m.reload = nil
		loop.execScope.reload = previous
		if !committed {
			markReloadDiscarded(loop, m.rt)
			attempt.owner.aborted.Store(true)
			attempt.owner.cancelHostCalls()
			loop.abandonReloadCalls(attempt.pending)
			loop.cancelTimersAfter(timers)
			for _, pk := range attempt.privateReads {
				delete(pk.discarded.pins, pk.spec)
			}
			m.moduleCache = before
			m.rt.nativeHostDocs, m.rt.modDocs = hostDocs, modDocs
		}
	}()

	exports, err := m.loadResolved(vm, key, resolved)
	if err != nil {
		return moejs.Undefined(), err
	}
	committed = true
	return exports, nil
}
