package host

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/doro/mode"
)

// Capture a real binding on disk and leave an environment change queued on
// the cold generation. A later VM must never supply the payload for this save.
func dirtyGeneration(t *testing.T, m *Manager, disk *FileArchiveStore, key SessionKey) *PersistedSession {
	t.Helper()
	if _, err := m.Submit(t.Context(), key, mode.Request{Code: "const savedBinding = 42"}, SubmitOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Archive(t.Context(), key, ArchiveReasonManual); err != nil {
		t.Fatal(err)
	}
	before, err := disk.Load(t.Context(), key)
	if err != nil || before == nil || len(before.Archive.Bindings) == 0 {
		t.Fatalf("initial archive: %+v %v", before, err)
	}
	if _, err := m.UpdateEnvironment(key, nil, map[string]string{"AFTER": "saved"}, nil); err != nil {
		t.Fatal(err)
	}
	return before
}

func checkDirtyGeneration(t *testing.T, disk *FileArchiveStore, before *PersistedSession) {
	t.Helper()
	after, err := disk.Load(t.Context(), before.Key)
	if err != nil || after == nil || after.Env["AFTER"] != "saved" || before.SessionID != after.SessionID ||
		before.VMGeneration != after.VMGeneration || !reflect.DeepEqual(before.Archive, after.Archive) ||
		before.TurnCount != after.TurnCount || !reflect.DeepEqual(before.History, after.History) {
		t.Fatalf("lost or replaced dirty generation: before=%+v after=%+v err=%v", before, after, err)
	}
}

type retryShutdownVM struct {
	waitForShutdownVM
	entered  chan struct{}
	release  chan struct{}
	attempts int
}

var errStillLive = errors.New("close failed with live VM")

func (v *retryShutdownVM) Close() error {
	v.attempts++
	if v.attempts == 1 {
		close(v.entered)
		<-v.release
		return errStillLive
	}
	return nil
}

func waitShutdown[T any](t *testing.T, done <-chan T) T {
	t.Helper()
	select {
	case v := <-done:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown operation blocked")
		panic("unreachable")
	}
}

func TestShutdownDuringFailedClose(t *testing.T) {
	for _, op := range []string{"busy-close", "reset"} {
		for _, order := range []string{"before-scan", "after-scan"} {
			t.Run(op+"/"+order, func(t *testing.T) {
				key := SessionKey{Name: "dirty"}
				barrier := SessionKey{Name: "barrier"}
				disk, err := NewFileArchiveStore(FileArchiveStoreConfig{Dir: t.TempDir()})
				if err != nil {
					t.Fatal(err)
				}
				vm := &retryShutdownVM{
					waitForShutdownVM: waitForShutdownVM{started: make(chan struct{})},
					entered:           make(chan struct{}),
					release:           make(chan struct{}),
				}
				release := sync.OnceFunc(func() { close(vm.release) })
				defer release()
				m := newWindowTestManager(t, Config{
					ArchiveStore: disk,
					VMFactory: func(ctx context.Context, spec VMSpec) (VM, error) {
						if spec.Key == key && spec.VMGeneration == 2 {
							return vm, nil
						}
						return ModeVMFactory(mode.Options{})(ctx, spec)
					},
					ArchiveObserver: ArchiveObserverFuncs{BeforeArchive: func(_ context.Context, snap PersistedSession, _ VM) *ArchiveRecord {
						// Shutdown has classified all VMs before saving its idle ones.
						if snap.Key == barrier && order == "after-scan" {
							release()
						}
						return nil
					}},
				})
				before := dirtyGeneration(t, m, disk, key)
				if _, err := m.Acquire(t.Context(), barrier, AcquireOptions{}); err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				if op == "busy-close" {
					turn := make(chan error, 1)
					go func() {
						_, err := m.Submit(t.Context(), key, mode.Request{Code: "interrupted"}, SubmitOptions{})
						turn <- err
					}()
					waitShutdown(t, vm.started)
					go func() { done <- m.CloseSession(t.Context(), key) }()
					if err := waitShutdown(t, turn); !errors.Is(err, ErrSessionClosed) {
						t.Fatal(err)
					}
				} else {
					if _, err := m.Acquire(t.Context(), key, AcquireOptions{}); err != nil {
						t.Fatal(err)
					}
					go func() { _, err := m.Reset(t.Context(), key); done <- err }()
				}
				waitShutdown(t, vm.entered)
				if order == "before-scan" {
					// Drain the first close between shutdown admission and classification.
					cancel := m.closeCancel
					m.closeCancel = func() {
						cancel()
						release()
						done <- waitShutdown(t, done)
					}
				}
				if err := m.Close(); err != nil {
					t.Fatal(err)
				}
				if err := waitShutdown(t, done); !errors.Is(err, errStillLive) {
					t.Fatalf("lost first close error: %v", err)
				}
				if vm.attempts != 2 || m.Stats().HotVMs != 0 {
					t.Fatalf("attempts=%d stats=%+v", vm.attempts, m.Stats())
				}
				checkDirtyGeneration(t, disk, before)
			})
		}
	}
}

type failedDeleteStore struct {
	*FileArchiveStore
}

func (s failedDeleteStore) Delete(context.Context, SessionKey) error {
	return context.Canceled
}

func TestShutdownNeverSavesDeleteTombstone(t *testing.T) {
	disk, err := NewFileArchiveStore(FileArchiveStoreConfig{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	m := newWindowTestManager(t, Config{ArchiveStore: failedDeleteStore{disk}})
	key := SessionKey{Name: "deleted"}
	dirtyGeneration(t, m, disk, key)
	// The store may have removed the file even though Delete returns an error.
	if err := disk.Delete(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	if err := m.CloseSession(t.Context(), key); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := m.Acquire(t.Context(), key, AcquireOptions{}); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("tombstone lost: %v", err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if saved, err := disk.Load(t.Context(), key); err != nil || saved != nil {
		t.Fatalf("shutdown resurrected tombstone: %+v %v", saved, err)
	}
}
