package engine

import (
	"maps"
	"slices"
	"strings"

	"github.com/dop251/goja"
	"github.com/klarkxy/doro/mode/internal/modules"
)

type reloadAttempt struct {
	published moduleCache
	// Register async calls for cancellation in addition to their owning turn.
	// A separate pointer keeps successful callbacks from retaining the old cache.
	calls *evalScope
	// Settlement is queued on the same loop, so none of these calls can
	// settle before the synchronous initializer commits or rolls back.
	pending      map[int64]int
	privateReads []resolveKey
}

// Called on the loop only. Reactions can still run JS and read the
// published cache. Gate new timers and async host calls at registration.
func (l *EventLoop) reloadAborted() bool {
	owner := l.execScope.reload
	return owner != nil && owner.aborted.Load()
}

// Resolve through the same parent and package rules as require. An old binding
// pins both the virtual ID and the backing file. A new alias may address an
// already loaded module, but reload never performs a first initialization.
func (m *moduleLoader) reloadFrom(vm *goja.Runtime, key resolveKey) goja.Value {
	if m.reload != nil {
		panic(vm.NewTypeError("require.reload() cannot be nested during reload"))
	}
	old := m.boundModule(key)
	if old != nil {
		checkReloadable(vm, old)
	}
	resolved, err := modules.Resolve(m.reg, key.fromID, key.fromPkgRoot, key.spec)
	if err != nil {
		panic(m.wrapResolveError(vm, key.spec, err))
	}
	if resolved.Kind == modules.KindNative {
		panic(vm.NewTypeError("require.reload() does not support native modules"))
	}
	if old == nil {
		old = m.cache[resolved.ID]
		if old == nil {
			panic(vm.NewTypeError("require.reload() needs an already loaded module: call require(name) first"))
		}
		checkReloadable(vm, old)
	}
	if old.id != resolved.ID || old.packageRoot != resolved.PackageRoot || old.origin != resolved.Origin {
		panic(vm.NewTypeError("require.reload(): module source changed"))
	}
	return m.replaceModule(vm, key, resolved, old)
}

func checkReloadable(vm *goja.Runtime, entry *cjsModule) {
	switch {
	case !entry.loaded:
		panic(vm.NewTypeError("require.reload(): module is still initializing"))
	case strings.HasPrefix(entry.id, "native:"):
		panic(vm.NewTypeError("require.reload() does not support native modules"))
	case entry.origin == "":
		panic(vm.NewTypeError("require.reload(): source does not support reload (local modules only)"))
	}
}

// Initialization is synchronous on one event loop. Keep the published view
// intact while ordinary require calls use candidate maps for cycles and new
// dependencies. Shared JS objects and external effects are not transactional.
func (m *moduleLoader) replaceModule(vm *goja.Runtime, key resolveKey, resolved *modules.ResolvedModule, old *cjsModule) goja.Value {
	before := m.moduleCache
	attempt := &reloadAttempt{
		published: before,
		calls:     &evalScope{hosts: &hostLifetime{}},
		pending:   make(map[int64]int),
	}
	m.reload = attempt
	loop := m.rt.loop
	// Keep the caller's turn. If a discarded reaction starts another
	// reload, it cannot regain the ability to schedule background work.
	previous := loop.execScope.reload
	if !loop.reloadAborted() {
		loop.execScope.reload = attempt.calls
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
			attempt.calls.aborted.Store(true)
			attempt.calls.cancelHostCalls()
			loop.abandonReloadCalls(attempt.pending)
			loop.cancelTimersAfter(timers)
			for _, key := range attempt.privateReads {
				delete(key.discarded.pins, key.spec)
			}
			m.moduleCache = before
			m.rt.nativeHostDocs, m.rt.modDocs = hostDocs, modDocs
		}
	}()

	exports := m.loadResolved(vm, key, resolved)
	committed = true
	return exports
}
