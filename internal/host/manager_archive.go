package host

import (
	"context"
	"errors"
	"time"
)

type archiveWork struct {
	session         *logicalSession
	vm              *managedVM
	vmAlreadyClosed bool
	returnSnapshot  bool // explicit Archive caller needs the final session view
	idleSweep       bool
	slotTarget      *logicalSession // LRU replacement, admitted only after physical close
	persisted       PersistedSession
}

// opArchiving owns the VM exclusively. Keep the last committed state visible
// to readers until the VM has actually stopped, including during Save and Close.
func (m *Manager) beginArchiveLocked(s *logicalSession, reason ArchiveReason, now time.Time) archiveWork {
	s.startOpLocked(opArchiving)
	rec := ArchiveRecord{ArchivedAt: now, Reason: reason, VMGeneration: s.vmGen}
	return archiveWork{session: s, vm: s.vm, persisted: s.persistedLocked(rec)}
}

func (m *Manager) evictForReplacement(ctx context.Context, victim *archiveWork) error {
	if victim == nil {
		return nil
	}
	archCtx, cancel := m.deriveRunContext(ctx)
	defer cancel()
	_, retired, err := m.finishArchive(archCtx, *victim)
	if !retired {
		return err
	}
	// A failed save can be retried independently of reusing the slot.
	return nil
}

// finishArchive returns whether the physical VM was released. Save failures
// do not prevent closing it. OnArchived runs after publication, but before a
// waiter can wake the same session.
func (m *Manager) finishArchive(ctx context.Context, w archiveWork) (SessionSnapshot, bool, error) {
	defer m.withLock(w.session.finishOpLocked)
	var published *ArchiveRecord
	defer func() {
		// A panicking observer or store must not strand a VM or a waiter.
		if published == nil {
			m.closeAndPublishArchive(w, nil, nil)
		}
	}()

	var saveErr error
	published, saveErr = m.saveArchive(ctx, w)
	snap, retired, closeErr := m.closeAndPublishArchive(w, published, saveErr)
	if retired && m.observer != nil {
		m.observer.OnArchived(snap)
	}
	return snap, retired, errors.Join(saveErr, closeErr)
}

func (m *Manager) saveArchive(ctx context.Context, w archiveWork) (*ArchiveRecord, error) {
	persisted := w.persisted
	var saveErr error
	// Pass live VM to hooks ONLY when the VM is still open; when vmAlreadyClosed is true,
	// pass nil so hooks know no live VM state is available for inspection.
	var hookVM VM
	if w.vm != nil && !w.vmAlreadyClosed {
		hookVM = w.vm.raw
	}

	if m.observer != nil {
		if enriched := m.observer.OnBeforeArchive(ctx, persisted, hookVM); enriched != nil {
			persisted.Archive = mergeArchiveRecord(persisted.Archive, enriched)
		}
	}

	var published *ArchiveRecord
	if m.store != nil {
		savedRec, err := m.store.Save(ctx, persisted, hookVM)
		if err != nil {
			saveErr = err
		}
		if savedRec != nil {
			merged := mergeArchiveRecord(persisted.Archive, savedRec)
			published = &merged
		}
	}
	if published == nil {
		// A hook may keep references to its input, even if it returned nil.
		published = cloneArchiveRecord(&persisted.Archive)
	}
	return published, saveErr
}

func (m *Manager) closeAndPublishArchive(w archiveWork, published *ArchiveRecord, saveErr error) (SessionSnapshot, bool, error) {
	released := true
	var closeErr error
	if w.vm != nil && !w.vmAlreadyClosed {
		released, closeErr = m.closeForRelease(w.vm)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	s := w.session
	if published == nil {
		// A hook panicked before reporting a save. Publish only the
		// demotion metadata and leave any previous retry intact.
		published = cloneArchiveRecord(&w.persisted.Archive)
	} else if saveErr == nil {
		// A completed save supersedes the old retry even if Close fails.
		s.pendingPersist = nil
	}
	if !released {
		// Keep this VM and its slot for a later sweep or shutdown. A
		// replacement now would exceed MaxHotVMs.
		return SessionSnapshot{}, false, closeErr
	}
	s.vm = nil
	s.state = StateArchived
	s.lastArchive = published
	if saveErr != nil {
		s.queuePersistLocked()
	}
	m.releaseHotSlotLocked(s)
	if w.slotTarget != nil {
		m.claimHotSlotLocked(w.slotTarget)
		m.totalLRUDemotions++
	}
	if w.idleSweep {
		m.totalIdleDemotions++
	}
	var snap SessionSnapshot
	if w.returnSnapshot || m.observer != nil {
		snap = s.snapshotLocked()
	}
	return snap, true, closeErr
}
