package moengine

import "slices"

type resolveKey struct {
	fromID      string
	fromPkgRoot string
	spec        string
	discarded   *cjsModule // private bindings for an escaped local require
}

func (c *moduleCache) resolvedID(key resolveKey) string {
	if key.discarded != nil {
		return key.discarded.pins[key.spec]
	}
	return c.resolvedIDs[key]
}

// A discarded caller has no slot in the shared binding table. Keep its
// successful reads on the instance so a retry at the same ID starts fresh.
// Only new bindings reach this method, so rollback can drop them by key.
func (m *moduleLoader) commitRead(key resolveKey, id string) {
	if parent := key.discarded; parent != nil {
		if parent.pins == nil {
			parent.pins = make(map[string]string)
		}
		parent.pins[key.spec] = id
		if m.reload != nil {
			m.reload.privateReads = append(m.reload.privateReads, key)
		}
		return
	}
	m.resolvedIDs[key] = id
}

// A successful cyclic read pins the caller even before the target finishes.
// A later change to the package entry must not redirect a read or reload.
func (c *moduleCache) boundModule(key resolveKey) *cjsModule {
	if ids := c.pendingIDs[key]; len(ids) != 0 {
		return c.cache[ids[0]]
	}
	return c.cache[c.resolvedID(key)]
}

// A reentrant getter can complete several reads before the first target
// finishes. Keep later successes as fallbacks until the earlier ones settle.
func (m *moduleLoader) bindRead(key resolveKey, entry *cjsModule) {
	if m.resolvedID(key) != "" {
		return
	}
	ids := m.pendingIDs[key]
	if len(ids) == 0 && entry.loaded {
		m.commitRead(key, entry.id)
	} else if !slices.Contains(ids, entry.id) {
		// A reload shallow-clones the map. Never mutate a shared slice.
		m.pendingIDs[key] = append(slices.Clip(ids), entry.id)
	}
}

// Only JS publishes a partial module. A nested reload may have replaced
// the cache maps while sharing this initializing entry.
func (m *moduleLoader) finishJS(entry *cjsModule) {
	if m.cache[entry.id] != entry {
		return
	}
	if !entry.loaded {
		delete(m.cache, entry.id)
		// A completed dependency can already have promoted the failed
		// caller's cyclic read. A retry at the same ID starts unbound.
		for key := range m.resolvedIDs {
			if key.fromID == entry.id {
				delete(m.resolvedIDs, key)
			}
		}
	}
	for key, ids := range m.pendingIDs {
		if !entry.loaded && key.discarded == nil && key.fromID == entry.id {
			delete(m.pendingIDs, key)
			continue
		}
		i := slices.Index(ids, entry.id)
		if i < 0 {
			continue
		}
		if !entry.loaded {
			ids = slices.Concat(ids[:i], ids[i+1:])
		}
		if len(ids) > 0 {
			if !m.cache[ids[0]].loaded {
				m.pendingIDs[key] = ids
				continue
			}
			m.commitRead(key, ids[0])
		}
		delete(m.pendingIDs, key)
	}
}
