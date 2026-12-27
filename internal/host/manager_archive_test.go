package host

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/klarkxy/doro/mode"
)

type panicArchiveStore struct{ *FileArchiveStore }

func (s panicArchiveStore) Save(ctx context.Context, snap PersistedSession, vm VM) (*ArchiveRecord, error) {
	if snap.VMGeneration == 2 && vm != nil {
		panic("save")
	}
	return s.FileArchiveStore.Save(ctx, snap, vm)
}

func expectLifecyclePanic(t *testing.T, want string, f func()) {
	t.Helper()
	defer func() {
		if got := recover(); got != want {
			t.Fatalf("panic=%v, want %q", got, want)
		}
	}()
	f()
}

func TestArchivePanicKeepsPreviousSave(t *testing.T) {
	for _, stage := range []string{"observer", "save"} {
		t.Run(stage, func(t *testing.T) {
			key := SessionKey{Name: "interrupted-archive"}
			disk, err := NewFileArchiveStore(FileArchiveStoreConfig{Dir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			cfg := Config{MaxHotVMs: 1, ArchiveStore: disk}
			if stage == "save" {
				cfg.ArchiveStore = panicArchiveStore{disk}
			} else {
				cfg.ArchiveObserver = ArchiveObserverFuncs{BeforeArchive: func(_ context.Context, snap PersistedSession, _ VM) *ArchiveRecord {
					if snap.VMGeneration == 2 {
						panic("observer")
					}
					return nil
				}}
			}
			m := newWindowTestManager(t, cfg)
			before := dirtyGeneration(t, m, disk, key)
			if _, err := m.Acquire(t.Context(), key, AcquireOptions{}); err != nil {
				t.Fatal(err)
			}
			expectLifecyclePanic(t, stage, func() { _, _ = m.Archive(t.Context(), key, ArchiveReasonManual) })
			if st := m.Stats(); st.HotVMs != 0 || st.ArchivedSessions != 1 {
				t.Fatalf("after panic: %+v", st)
			}
			if err := m.Close(); err != nil {
				t.Fatal(err)
			}
			checkDirtyGeneration(t, disk, before)
		})
	}
}

type failedShutdownSave struct{ *FileArchiveStore }

func (s failedShutdownSave) Save(ctx context.Context, snap PersistedSession, vm VM) (*ArchiveRecord, error) {
	if snap.VMGeneration == 2 && vm != nil {
		return nil, context.DeadlineExceeded
	}
	return s.FileArchiveStore.Save(ctx, snap, vm)
}

func TestShutdownFailedSaveAndLiveVMKeepDirtyGeneration(t *testing.T) {
	key := SessionKey{Name: "double-failure"}
	disk, err := NewFileArchiveStore(FileArchiveStoreConfig{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	vm := &retryShutdownVM{entered: make(chan struct{}), release: make(chan struct{})}
	close(vm.release)
	m := newWindowTestManager(t, Config{ArchiveStore: failedShutdownSave{disk}, VMFactory: func(ctx context.Context, spec VMSpec) (VM, error) {
		if spec.VMGeneration == 2 {
			return vm, nil
		}
		return ModeVMFactory(mode.Options{})(ctx, spec)
	}})
	before := dirtyGeneration(t, m, disk, key)
	if _, err := m.Acquire(t.Context(), key, AcquireOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); !errors.Is(err, errStillLive) || !errors.Is(err, context.DeadlineExceeded) || vm.attempts != 2 {
		t.Fatalf("missing failed save or close: attempts=%d err=%v", vm.attempts, err)
	}
	checkDirtyGeneration(t, disk, before)
}

func TestSavedGenerationSupersedesRetryBeforePhysicalClose(t *testing.T) {
	key := SessionKey{Name: "saved"}
	disk, err := NewFileArchiveStore(FileArchiveStoreConfig{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	vm := &retryShutdownVM{
		waitForShutdownVM: waitForShutdownVM{started: make(chan struct{})},
		entered:           make(chan struct{}),
		release:           make(chan struct{}),
	}
	close(vm.release)
	m := newWindowTestManager(t, Config{ArchiveStore: disk, VMFactory: func(ctx context.Context, spec VMSpec) (VM, error) {
		if spec.VMGeneration == 2 {
			return vm, nil
		}
		return ModeVMFactory(mode.Options{})(ctx, spec)
	}})
	dirtyGeneration(t, m, disk, key)
	if _, err := m.Acquire(t.Context(), key, AcquireOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Archive(t.Context(), key, ArchiveReasonManual); !errors.Is(err, errStillLive) {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := m.Submit(t.Context(), key, mode.Request{}, SubmitOptions{}); done <- err }()
	waitShutdown(t, vm.started)
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if err := waitShutdown(t, done); !errors.Is(err, ErrHostClosed) {
		t.Fatal(err)
	}
	saved, err := disk.Load(t.Context(), key)
	if err != nil || saved == nil || saved.VMGeneration != 2 || saved.Env["AFTER"] != "saved" {
		t.Fatalf("newer save overwritten: %+v %v", saved, err)
	}
}

func TestSweepPanicReleasesUnstartedVictims(t *testing.T) {
	now := time.Unix(1, 0)
	first := true
	m := newWindowTestManager(t, Config{
		Clock: func() time.Time { return now }, IdleTTL: time.Minute, DisableReaper: true,
		ArchiveObserver: ArchiveObserverFuncs{BeforeArchive: func(context.Context, PersistedSession, VM) *ArchiveRecord {
			if first {
				first = false
				panic("observer")
			}
			return nil
		}},
	})
	for _, name := range []string{"one", "two"} {
		if _, err := m.Acquire(t.Context(), SessionKey{Name: name}, AcquireOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(time.Minute)
	expectLifecyclePanic(t, "observer", func() { m.SweepIdle(t.Context()) })
	if n := m.SweepIdle(t.Context()); n != 1 || m.Stats().ArchivedSessions != 2 {
		t.Fatalf("stranded unstarted victim: swept=%d stats=%+v", n, m.Stats())
	}
}
