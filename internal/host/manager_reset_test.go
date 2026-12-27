package host

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/klarkxy/doro/mode"
)

type rollbackVM struct {
	historyVM
	fail     string
	attempts int
	stopped  bool
}

func (v *rollbackVM) Close() error {
	v.attempts++
	if v.fail == "twice" && v.attempts <= 2 {
		return errStillLive
	}
	if v.attempts == 1 {
		switch v.fail {
		case "panic":
			panic("close")
		case "live":
			return errStillLive
		case "cleanup":
			v.stopped = true
			return errStillLive
		}
	}
	v.stopped = true
	return nil
}
func (v *rollbackVM) Closed() bool { return v.stopped }

func TestResetRollbackWithSpareCapacity(t *testing.T) {
	key := SessionKey{Name: "spare"}
	disk, err := NewFileArchiveStore(FileArchiveStoreConfig{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	leftover := &rollbackVM{fail: "panic"}
	m := newWindowTestManager(t, Config{MaxHotVMs: 2, ArchiveStore: failedDeleteStore{disk}, VMFactory: func(ctx context.Context, spec VMSpec) (VM, error) {
		if spec.VMGeneration == 2 {
			return leftover, nil
		}
		return ModeVMFactory(mode.Options{})(ctx, spec)
	}})
	dirtyGeneration(t, m, disk, key)
	expectLifecyclePanic(t, "close", func() { _, _ = m.Reset(t.Context(), key) })
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := m.Acquire(ctx, SessionKey{Name: "other"}, AcquireOptions{}); err != nil || leftover.attempts != 1 {
		t.Fatalf("unrelated admission retried despite spare capacity: attempts=%d err=%v", leftover.attempts, err)
	}
	if err := m.Close(); err != nil || !leftover.stopped || leftover.attempts != 2 {
		t.Fatalf("shutdown missed rollback: %+v err=%v", leftover, err)
	}
}

func TestResetRollbackReleasesOperation(t *testing.T) {
	for _, failure := range []string{"panic", "live", "twice", "cleanup", "clock"} {
		t.Run(failure, func(t *testing.T) {
			key := SessionKey{Name: "rollback"}
			disk, err := NewFileArchiveStore(FileArchiveStoreConfig{Dir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			replacement := &rollbackVM{fail: failure}
			var store ArchiveStore = failedDeleteStore{disk}
			if failure == "clock" {
				store = disk
			}
			var calls int
			var panicClock bool
			m := newWindowTestManager(t, Config{
				MaxHotVMs: 1, ArchiveStore: store,
				Clock: func() time.Time {
					if panicClock {
						panicClock = false
						panic("clock")
					}
					return time.Now()
				},
				VMFactory: func(ctx context.Context, spec VMSpec) (VM, error) {
					calls++
					if calls == 2 {
						panicClock = failure == "clock"
						return replacement, nil
					}
					if calls > 2 && !replacement.stopped {
						t.Error("factory exceeded MaxHotVMs with live rollback VM")
					}
					return ModeVMFactory(mode.Options{})(ctx, spec)
				},
			})
			before := dirtyGeneration(t, m, disk, key)
			if failure == "panic" || failure == "clock" {
				want := "close"
				if failure == "clock" {
					want = "clock"
				}
				expectLifecyclePanic(t, want, func() { _, _ = m.Reset(t.Context(), key) })
			} else {
				_, err = m.Reset(t.Context(), key)
				if !errors.Is(err, context.Canceled) || !errors.Is(err, errStillLive) {
					t.Fatalf("rollback errors: %v", err)
				}
			}
			snap, ok := m.Get(key)
			if !ok || snap.State != StateArchived || snap.VMGeneration != 1 || snap.VMID != "" || snap.LastArchive == nil || snap.SessionID != before.SessionID {
				t.Fatalf("unpublished VM leaked into session: %+v", snap)
			}
			if saved, err := disk.Load(t.Context(), key); err != nil || saved == nil {
				t.Fatalf("lost durable copy on rollback: %+v %v", saved, err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			wantAttempts := 2
			if failure == "twice" {
				if _, err := m.Acquire(ctx, key, AcquireOptions{}); !errors.Is(err, errStillLive) || calls != 2 {
					t.Fatalf("second failed physical close admitted a replacement: calls=%d err=%v", calls, err)
				}
				wantAttempts++
			}
			next, err := m.Acquire(ctx, key, AcquireOptions{})
			if err != nil || next.Session.VMGeneration != 2 || next.Session.VMID == replacement.ID() || next.Session.Env["AFTER"] != "saved" {
				t.Fatalf("failed to wake after rollback: %+v %v", next, err)
			}
			if failure == "cleanup" && replacement.attempts != 1 {
				t.Fatal("cleanup retried before shutdown")
			}
			if err := m.Close(); err != nil {
				t.Fatal(err)
			}
			if !replacement.stopped || (failure != "clock" && replacement.attempts != wantAttempts) {
				t.Fatalf("replacement leaked: %+v", replacement)
			}
		})
	}
}
