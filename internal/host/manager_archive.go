package host

import (
	"context"
	"errors"
	"reflect"
	"time"

	"github.com/klarkxy/doro/internal/pathguard"
)

type archiveWork struct {
	session                   *logicalSession
	vm                        *managedVM
	window                    *vmWindow
	vmAlreadyClosed           bool
	returnSnapshot            bool // explicit Archive caller needs the final session view
	idleSweep                 bool
	preservePriorRuntimeFlags bool // true only when re-archiving an unexecuted Beat-1 wake VM
	persisted                 PersistedSession
}

// opArchiving owns the VM exclusively. Keep the last committed state visible
// to readers until the VM has actually stopped, including during Save and Close.
func (m *Manager) beginArchiveLocked(s *logicalSession, reason ArchiveReason, now time.Time) archiveWork {
	s.startOpLocked(opArchiving)
	rec := ArchiveRecord{ArchivedAt: now, Reason: reason, VMGeneration: s.vmGen}
	preserveFlags := s.twoBeatPending && s.turnCount == s.twoBeatTurn
	return archiveWork{
		session:                   s,
		vm:                        s.vm,
		window:                    s.window,
		preservePriorRuntimeFlags: preserveFlags,
		persisted:                 s.persistedLocked(rec),
	}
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
	var resumeMeta ResumeMetadata
	var hasResumeMeta bool
	defer func() {
		// A panicking observer or store must not strand a VM or a waiter.
		if published == nil {
			_, _, _ = m.closeAndPublishArchive(w, nil, ResumeMetadata{}, false, nil)
		}
	}()

	var saveErr error
	published, resumeMeta, saveErr = m.saveArchive(ctx, w)
	hasResumeMeta = true
	snap, retired, closeErr := m.closeAndPublishArchive(w, published, resumeMeta, hasResumeMeta, saveErr)
	if retired && m.observer != nil {
		m.observer.OnArchived(snap)
	}
	return snap, retired, errors.Join(saveErr, closeErr)
}

func extractVMResumeMetadata(ctx context.Context, vm VM) ResumeMetadata {
	cur := vm
	for range 16 {
		if cur == nil {
			break
		}
		if rv := reflect.ValueOf(cur); rv.Kind() == reflect.Pointer && rv.IsNil() {
			break
		}
		if prov, ok := cur.(ResumeMetadataProvider); ok {
			return cloneResumeMetadata(prov.ResumeMetadata(ctx))
		}
		if unwrap, ok := cur.(vmUnwrapper); ok {
			cur = unwrap.UnwrapVM()
			continue
		}
		break
	}
	return ResumeMetadata{}
}

func (m *Manager) saveArchive(ctx context.Context, w archiveWork) (*ArchiveRecord, ResumeMetadata, error) {
	persisted := w.persisted
	var saveErr error
	// Pass live VM to hooks ONLY when the VM is still open; when vmAlreadyClosed is true,
	// pass nil so hooks know no live VM state is available for inspection.
	var hookVM VM
	if w.vm != nil && !w.vmAlreadyClosed {
		hookVM = w.vm.raw
	}

	// TouchedFiles carries forward across generations (deduplicated & capped).
	// HadRunningBGProcs and HadUnknownReceipts are per-generation runtime facts
	// of the VM currently being archived: start fresh at 0/false unless we are
	// re-archiving a never-executed Beat-1 wake VM (preservePriorRuntimeFlags).
	meta := ResumeMetadata{
		TouchedFiles: dedupPersistedFiles(persisted.TouchedFiles),
	}
	if w.preservePriorRuntimeFlags {
		meta.HadRunningBGProcs = max(0, persisted.HadRunningBGProcs)
		meta.HadUnknownReceipts = persisted.HadUnknownReceipts
	}
	var policyGuard *pathguard.PathGuard
	if m.restorePolicy != nil {
		policyGuard = m.restorePolicy.PathGuard
	}
	if w.window != nil {
		meta = mergeResumeMetadata(meta, extractWindowResumeMetadata(ctx, w.window, policyGuard))
	}
	if hookVM != nil {
		meta = mergeResumeMetadata(meta, extractVMResumeMetadata(ctx, hookVM))
	}
	if m.snapshotMetaProvider != nil {
		meta = mergeResumeMetadata(meta, m.snapshotMetaProvider(ctx, persisted.Key, hookVM))
	}
	meta = cloneResumeMetadata(meta)
	persisted.TouchedFiles = meta.TouchedFiles
	persisted.HadRunningBGProcs = meta.HadRunningBGProcs
	persisted.HadUnknownReceipts = meta.HadUnknownReceipts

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
	return published, meta, saveErr
}

func (m *Manager) closeAndPublishArchive(w archiveWork, published *ArchiveRecord, resumeMeta ResumeMetadata, hasResumeMeta bool, saveErr error) (SessionSnapshot, bool, error) {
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
	if hasResumeMeta {
		s.lastResumeMeta = cloneResumeMetadata(resumeMeta)
	}
	if saveErr != nil {
		s.queuePersistLocked()
	}
	m.releaseHotSlotLocked(s)
	if s.slotTarget != nil {
		m.claimHotSlotLocked(s.slotTarget)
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
