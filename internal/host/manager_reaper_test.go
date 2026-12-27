package host_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/preset"
	"github.com/klarkxy/doro/mode"
)

type archiveGate struct {
	entered chan struct{}
	release func()
	block   func()
}

func newArchiveGate() archiveGate {
	entered, resume := make(chan struct{}), make(chan struct{})
	return archiveGate{
		entered: entered,
		release: sync.OnceFunc(func() { close(resume) }),
		block: func() {
			close(entered)
			<-resume
		},
	}
}

func awaitArchive[T any](t *testing.T, ch <-chan T, stage string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", stage)
		panic("unreachable")
	}
}

func checkLiveSession(t *testing.T, mgr *host.Manager, key host.SessionKey, id string) {
	t.Helper()
	st := mgr.Stats()
	if st.HotVMs != 1 || st.IdleVMs != 1 || st.BusyVMs != 0 || st.ArchivedSessions != 0 || st.TotalIdleDemotions != 0 || st.TotalLRUDemotions != 0 {
		t.Errorf("reported a demotion before VM.Close returned: %+v", st)
	}
	snap, ok := mgr.Get(key)
	list := mgr.List()
	status, err := mgr.SessionControl(key).Status()
	if !ok || snap.State != host.StateHot || snap.VMID != id || snap.LastArchive != nil ||
		len(list) != 1 || list[0].State != host.StateHot || list[0].VMID != id || list[0].LastArchive != nil ||
		err != nil || status.State != host.StateHot || status.VMID != id || status.HasArchive {
		t.Errorf("inconsistent live session: get=%+v list=%+v status=%+v err=%v", snap, list, status, err)
	}
}

func TestManager_ReaperPublishesAfterVMClose(t *testing.T) {
	clk := newFakeClock(time.Unix(1, 0))
	tick := make(chan struct{})
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("probe", map[string]any{
		"tick": mode.NewSyncFunc("probe.tick", func(context.Context, []any) (any, error) {
			select {
			case tick <- struct{}{}:
			default:
			}
			return nil, nil
		}),
	}); err != nil {
		t.Fatal(err)
	}

	saving, closing := newArchiveGate(), newArchiveGate()
	archived := make(chan host.SessionSnapshot, 1)
	factory := host.ModeVMFactory(mode.Options{Modules: reg})
	var raw host.VM
	mgr, err := host.NewManager(host.Config{
		Clock: clk.Now, IdleTTL: time.Minute, ReapInterval: 10 * time.Millisecond, MaxHotVMs: 1,
		VMFactory: func(ctx context.Context, spec host.VMSpec) (host.VM, error) {
			vm, err := factory(ctx, spec)
			if err != nil {
				return nil, err
			}
			raw = vm
			return &trackingVM{inner: vm, onClose: closing.block}, nil
		},
		ArchiveObserver: host.ArchiveObserverFuncs{
			BeforeArchive: func(context.Context, host.PersistedSession, host.VM) *host.ArchiveRecord {
				saving.block()
				return &host.ArchiveRecord{Note: "saved"}
			},
			Archived: func(s host.SessionSnapshot) { archived <- s },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	defer closing.release()
	defer saving.release()
	key := host.SessionKey{Name: "reap-timer"}
	res, err := mgr.Submit(t.Context(), key, mode.Request{
		Code: `const p = require("probe"); setInterval(() => p.tick(), 5); "armed"`,
	}, host.SubmitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	clk.Advance(time.Minute)
	awaitArchive(t, saving.entered, "BeforeArchive")
	checkLiveSession(t, mgr, key, res.VMID)
	awaitArchive(t, tick, "timer while saving")
	saving.release()
	awaitArchive(t, closing.entered, "VM.Close")
	checkLiveSession(t, mgr, key, res.VMID)
	awaitArchive(t, tick, "timer while closing")
	if n := mgr.SweepIdle(t.Context()); n != 0 {
		t.Fatalf("another sweep claimed %d in-flight VMs", n)
	}
	closing.release()
	snap := awaitArchive(t, archived, "OnArchived")
	if !raw.Closed() || snap.State != host.StateArchived || snap.VMID != "" || snap.LastArchive == nil ||
		snap.LastArchive.Reason != host.ArchiveReasonIdleTTL || snap.LastArchive.Note != "saved" {
		t.Fatalf("published archive before physical close or lost metadata: %+v", snap)
	}
	if st := mgr.Stats(); st.LogicalSessions != 1 || st.HotVMs != 0 || st.ArchivedSessions != 1 || st.TotalIdleDemotions != 1 {
		t.Fatalf("completed reaper stats: %+v", st)
	}
}

type turnActionVM struct {
	*ctxOnlyVM
	action func(context.Context) (host.SessionActionResult, error)
}

func (v *turnActionVM) Submit(ctx context.Context, _ mode.Request) (mode.Result, error) {
	r, err := v.action(ctx)
	if err == nil && !r.Scheduled {
		err = errors.New("session action not scheduled")
	}
	return mode.Result{Status: mode.StatusCompleted}, err
}

func TestManager_ScheduledResetFailureRestartsIdleTimer(t *testing.T) {
	clk := newFakeClock(time.Unix(1, 0))
	key := host.SessionKey{Name: "long-turn"}
	failure := errors.New("VM still live")
	first := true
	vm := &turnActionVM{ctxOnlyVM: &ctxOnlyVM{id: "old", closeFn: func() error {
		if first {
			first = false
			return failure
		}
		return nil
	}}}
	mgr, err := host.NewManager(host.Config{
		Clock: clk.Now, IdleTTL: time.Minute, DisableReaper: true,
		VMFactory: func(context.Context, host.VMSpec) (host.VM, error) { return vm, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	vm.action = func(ctx context.Context) (host.SessionActionResult, error) {
		clk.Advance(2 * time.Minute)
		return mgr.SessionControl(key).Reset(ctx)
	}
	res, err := mgr.Submit(t.Context(), key, mode.Request{}, host.SubmitOptions{})
	if !errors.Is(err, failure) || res.ResetAfterTurn || res.State != host.StateHot || res.VMGeneration != 1 {
		t.Fatalf("turn: %+v %v", res, err)
	}
	if s, _ := mgr.Get(key); !s.LastActiveAt.Equal(clk.Now()) || mgr.SweepIdle(t.Context()) != 0 {
		t.Fatalf("idle since %v, turn ended at %v", s.LastActiveAt, clk.Now())
	}
	clk.Advance(time.Minute)
	if n := mgr.SweepIdle(t.Context()); n != 1 {
		t.Fatalf("swept %d after TTL", n)
	}
}

func TestManager_ArchivePublicationAcrossPaths(t *testing.T) {
	for _, path := range []string{"manual", "lru", "shutdown", "reset", "turn-reset", "turn-close"} {
		t.Run(path, func(t *testing.T) {
			key := host.SessionKey{Name: "victim"}
			gate := newArchiveGate()
			created := make(chan struct{}, 1)
			var ctrl *host.SessionControl
			mgr, err := host.NewManager(host.Config{
				MaxHotVMs: 1,
				VMFactory: func(_ context.Context, spec host.VMSpec) (host.VM, error) {
					vm := &ctxOnlyVM{id: spec.Key.Name}
					if spec.Key == key && spec.VMGeneration == 1 {
						vm.closeFn = func() error { gate.block(); return nil }
						switch path {
						case "turn-reset":
							return &turnActionVM{vm, ctrl.Reset}, nil
						case "turn-close":
							return &turnActionVM{vm, ctrl.Close}, nil
						}
					} else {
						created <- struct{}{}
					}
					return vm, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer mgr.Close()
			defer gate.release()
			ctrl = mgr.SessionControl(key)
			if _, err := mgr.Acquire(t.Context(), key, host.AcquireOptions{}); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				var err error
				switch path {
				case "reset":
					_, err = mgr.Reset(t.Context(), key)
				case "turn-reset", "turn-close":
					_, err = mgr.Submit(t.Context(), key, mode.Request{Code: path}, host.SubmitOptions{})
				case "manual":
					_, err = mgr.Archive(t.Context(), key, host.ArchiveReasonManual)
				case "lru":
					_, err = mgr.Acquire(t.Context(), host.SessionKey{Name: "replacement"}, host.AcquireOptions{})
				case "shutdown":
					err = mgr.Close()
				}
				done <- err
			}()
			awaitArchive(t, gate.entered, "blocked close")
			checkLiveSession(t, mgr, key, key.Name)
			select {
			case <-created:
				t.Fatal("replacement created before the old VM was closed")
			case err := <-done:
				t.Fatalf("operation returned before VM.Close: %v", err)
			default:
			}
			gate.release()
			if err := awaitArchive(t, done, "archive completion"); err != nil {
				t.Fatal(err)
			}
			st := mgr.Stats()
			if path == "reset" || path == "turn-reset" {
				snap, ok := mgr.Get(key)
				if !ok || snap.VMGeneration != 2 || snap.State != host.StateHot || st.HotVMs != 1 || st.ArchivedSessions != 0 || len(created) != 1 {
					t.Fatalf("replacement not live after reset: %+v %+v", snap, st)
				}
				return
			}
			if path == "turn-close" {
				if st.LogicalSessions != 0 || st.HotVMs != 0 || len(created) != 0 {
					t.Fatalf("session not removed after close: %+v", st)
				}
				return
			}
			if st.ArchivedSessions != 1 || st.Closed != (path == "shutdown") {
				t.Fatalf("archive completion: %+v", st)
			}
			if path == "lru" {
				if st.HotVMs != 1 || st.TotalLRUDemotions != 1 || len(created) != 1 {
					t.Fatalf("replacement not published after close: %+v", st)
				}
			} else if st.HotVMs != 0 || st.TotalLRUDemotions != 0 {
				t.Fatalf("unexpected live VM or eviction: %+v", st)
			}
		})
	}
}

func TestManager_ReaperKeepsSlotOnFailedClose(t *testing.T) {
	clk := newFakeClock(time.Unix(1, 0))
	first := true
	failure := errors.New("VM is still live")
	key := host.SessionKey{Name: "live"}
	vm := &ctxOnlyVM{id: key.Name, closeFn: func() error {
		if first {
			first = false
			return failure
		}
		return nil
	}}
	mgr, err := host.NewManager(host.Config{
		Clock: clk.Now, IdleTTL: time.Minute, DisableReaper: true, MaxHotVMs: 1,
		VMFactory: func(context.Context, host.VMSpec) (host.VM, error) { return vm, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	if _, err := mgr.Acquire(t.Context(), key, host.AcquireOptions{}); err != nil {
		t.Fatal(err)
	}
	clk.Advance(time.Minute)
	if n := mgr.SweepIdle(t.Context()); n != 0 || vm.Closed() {
		t.Fatalf("failed close reported a demotion: sweep=%d closed=%v", n, vm.Closed())
	}
	checkLiveSession(t, mgr, key, vm.id)
	if n := mgr.SweepIdle(t.Context()); n != 1 || !vm.Closed() {
		t.Fatalf("retry did not close the VM: sweep=%d closed=%v", n, vm.Closed())
	}
	if st := mgr.Stats(); st.TotalIdleDemotions != 1 || st.HotVMs != 0 || st.ArchivedSessions != 1 {
		t.Fatalf("retry counted demotion incorrectly: %+v", st)
	}
}

func TestManager_SubmitReservesEvictionSlotDuringCallbacks(t *testing.T) {
	for _, stage := range []string{"observer", "save"} {
		for _, target := range []string{"new", "wake"} {
			t.Run(stage+"/"+target, func(t *testing.T) {
				old, next := host.SessionKey{Name: "old"}, host.SessionKey{Name: "next"}
				var mgr *host.Manager
				var calls int
				acquire := func(ctx context.Context, snap host.PersistedSession, _ host.VM) *host.ArchiveRecord {
					if snap.Key != old || snap.Archive.Reason != host.ArchiveReasonLRUEviction {
						return nil
					}
					calls++
					ctx, cancel := context.WithTimeout(ctx, time.Second)
					defer cancel()
					_, err := mgr.Acquire(ctx, host.SessionKey{Name: "third"}, host.AcquireOptions{})
					var busy *host.PoolBusyError
					if !errors.As(err, &busy) || !busy.Retryable() || busy.HotVMs != 1 || busy.BusyVMs != 1 {
						t.Errorf("callback waited for its own eviction: %v", err)
					}
					if st := mgr.Stats(); st.HotVMs != 1 || st.BusyVMs != 0 || st.TotalLRUDemotions != 0 {
						t.Errorf("premature slot transfer: %+v", st)
					}
					return nil
				}
				cfg := host.Config{MaxHotVMs: 1}
				if stage == "observer" {
					cfg.ArchiveObserver = host.ArchiveObserverFuncs{BeforeArchive: acquire}
				} else {
					store := newMemoryArchiveStore()
					store.onSave = func(ctx context.Context, snap host.PersistedSession, vm host.VM) (*host.ArchiveRecord, error) {
						return acquire(ctx, snap, vm), nil
					}
					cfg.ArchiveStore = store
				}
				var err error
				mgr, err = host.NewManager(cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer mgr.Close()
				if target == "wake" {
					if _, err := mgr.Acquire(t.Context(), next, host.AcquireOptions{}); err != nil {
						t.Fatal(err)
					}
					if _, err := mgr.Archive(t.Context(), next, host.ArchiveReasonManual); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := mgr.Acquire(t.Context(), old, host.AcquireOptions{}); err != nil {
					t.Fatal(err)
				}
				res, err := mgr.Submit(t.Context(), next, mode.Request{Code: "42"}, host.SubmitOptions{})
				if err != nil || !res.CodeExecuted || calls != 1 || mgr.Stats().TotalLRUDemotions != 1 {
					t.Fatalf("replacement failed: calls=%d res=%+v err=%v", calls, res, err)
				}
			})
		}
	}
}

func TestManager_ReaperFailedEvictionDoesNotAdmitReplacement(t *testing.T) {
	key := host.SessionKey{Name: "original"}
	next := host.SessionKey{Name: "next"}
	fail := true
	failure := errors.New("physical close failed")
	created := 0
	mgr, err := host.NewManager(host.Config{
		MaxHotVMs: 1,
		VMFactory: func(_ context.Context, spec host.VMSpec) (host.VM, error) {
			created++
			return &ctxOnlyVM{id: spec.Key.Name, closeFn: func() error {
				if fail {
					return failure
				}
				return nil
			}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	if _, err := mgr.Acquire(t.Context(), key, host.AcquireOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Acquire(t.Context(), next, host.AcquireOptions{}); !errors.Is(err, failure) || created != 1 {
		t.Fatalf("eviction ignored close failure: err=%v factories=%d", err, created)
	}
	checkLiveSession(t, mgr, key, key.Name)
	if _, err := mgr.Reset(t.Context(), key); !errors.Is(err, failure) || created != 1 {
		t.Fatalf("reset ignored close failure: err=%v factories=%d", err, created)
	}
	checkLiveSession(t, mgr, key, key.Name)
	fail = false
	if _, err := mgr.Acquire(t.Context(), next, host.AcquireOptions{}); err != nil || created != 2 {
		t.Fatalf("eviction retry: err=%v factories=%d", err, created)
	}
	if st := mgr.Stats(); st.HotVMs != 1 || st.ArchivedSessions != 1 || st.TotalLRUDemotions != 1 {
		t.Fatalf("eviction retry accounting: %+v", st)
	}
}

func TestManager_ArchivePublicationDuringShutdown(t *testing.T) {
	key := host.SessionKey{Name: "saving"}
	saving := make(chan struct{})
	canceled := newArchiveGate()
	vm := &ctxOnlyVM{id: key.Name}
	store := newMemoryArchiveStore()
	store.onSave = func(ctx context.Context, snap host.PersistedSession, live host.VM) (*host.ArchiveRecord, error) {
		if live == nil {
			return nil, nil // shutdown retry
		}
		close(saving)
		<-ctx.Done()
		canceled.block()
		return nil, ctx.Err()
	}
	mgr, err := host.NewManager(host.Config{
		ArchiveStore: store,
		VMFactory:    func(context.Context, host.VMSpec) (host.VM, error) { return vm, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	defer canceled.release()
	if _, err := mgr.Acquire(t.Context(), key, host.AcquireOptions{}); err != nil {
		t.Fatal(err)
	}
	archived := make(chan error, 1)
	go func() {
		_, err := mgr.Archive(t.Context(), key, host.ArchiveReasonManual)
		archived <- err
	}()
	awaitArchive(t, saving, "save")
	closed := make(chan error, 1)
	go func() { closed <- mgr.Close() }()
	awaitArchive(t, canceled.entered, "shutdown cancellation")
	checkLiveSession(t, mgr, key, vm.id)
	if vm.Closed() {
		t.Fatal("shutdown stole the VM from the in-flight save")
	}
	canceled.release()
	if err := awaitArchive(t, archived, "archive"); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted archive: %v", err)
	}
	if err := awaitArchive(t, closed, "shutdown"); err != nil {
		t.Fatal(err)
	}
	if saves, _, _ := store.counts(); saves != 2 || !vm.Closed() || mgr.Stats().HotVMs != 0 {
		t.Fatalf("shutdown did not drain and retry: saves=%d closed=%v stats=%+v", saves, vm.Closed(), mgr.Stats())
	}
}

func TestManager_BusyTurnRemainsVisibleUntilCloseReturns(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{
		{"CloseSession", host.ErrSessionClosed},
		{"Close", host.ErrHostClosed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate := newArchiveGate()
			vm := &ctxOnlyVM{id: "busy", entered: make(chan struct{}), closeFn: func() error {
				gate.block()
				return nil
			}}
			mgr, err := host.NewManager(host.Config{
				VMFactory: func(context.Context, host.VMSpec) (host.VM, error) { return vm, nil },
			})
			if err != nil {
				t.Fatal(err)
			}
			defer mgr.Close()
			defer gate.release()
			key := host.SessionKey{Name: vm.id}
			submitted := make(chan error, 1)
			go func() {
				_, err := mgr.Submit(t.Context(), key, mode.Request{Code: "1"}, host.SubmitOptions{})
				submitted <- err
			}()
			awaitArchive(t, vm.entered, "busy turn")
			closed := make(chan error, 1)
			go func() {
				if tc.want == host.ErrHostClosed {
					closed <- mgr.Close()
				} else {
					closed <- mgr.CloseSession(t.Context(), key)
				}
			}()
			awaitArchive(t, gate.entered, "physical close")
			if err := awaitArchive(t, submitted, "canceled turn"); !errors.Is(err, tc.want) || !errors.Is(err, mode.ErrClosed) || !errors.Is(err, context.Canceled) {
				t.Fatalf("wrong cancellation: %v", err)
			}
			checkLiveSession(t, mgr, key, vm.id)
			if st := mgr.Stats(); st.Closed != (tc.want == host.ErrHostClosed) {
				t.Fatalf("wrong admission state during drain: %+v", st)
			}
			gate.release()
			if err := awaitArchive(t, closed, "close completion"); err != nil {
				t.Fatal(err)
			}
			st := mgr.Stats()
			if !vm.Closed() || st.HotVMs != 0 || (tc.want == host.ErrHostClosed && st.ArchivedSessions != 1) ||
				(tc.want == host.ErrSessionClosed && st.LogicalSessions != 0) {
				t.Fatalf("wrong state after close: closed=%t stats=%+v", vm.Closed(), st)
			}
		})
	}
}

func TestManager_ReaperShutdownRetryKeepsVMVisible(t *testing.T) {
	gate := newArchiveGate()
	failure := errors.New("still alive")
	attempts := 0
	vm := &ctxOnlyVM{id: "retry", closeFn: func() error {
		attempts++
		if attempts == 1 {
			return failure
		}
		gate.block()
		return nil
	}}
	mgr, err := host.NewManager(host.Config{
		VMFactory: func(context.Context, host.VMSpec) (host.VM, error) { return vm, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	defer gate.release()
	key := host.SessionKey{Name: vm.id}
	if _, err := mgr.Acquire(t.Context(), key, host.AcquireOptions{}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- mgr.Close() }()
	awaitArchive(t, gate.entered, "shutdown close retry")
	checkLiveSession(t, mgr, key, vm.id)
	gate.release()
	if err := awaitArchive(t, done, "shutdown"); !errors.Is(err, failure) {
		t.Fatalf("lost original close error: %v", err)
	}
	if st := mgr.Stats(); st.ArchivedSessions != 1 || st.HotVMs != 0 || !vm.Closed() || attempts != 2 {
		t.Fatalf("failed to account for shutdown retry: attempts=%d stats=%+v", attempts, st)
	}
	snap, ok := mgr.Get(key)
	list := mgr.List()
	status, err := mgr.SessionControl(key).Status()
	if !ok || snap.State != host.StateArchived || snap.VMID != "" || snap.LastArchive == nil ||
		len(list) != 1 || list[0].State != host.StateArchived || list[0].VMID != "" ||
		err != nil || status.State != host.StateArchived || status.VMID != "" || !status.HasArchive {
		t.Fatalf("shutdown retry not published: get=%+v list=%+v status=%+v err=%v", snap, list, status, err)
	}
}

func TestManager_RetryBuilderCleanup(t *testing.T) {
	for _, path := range []string{"builder", "preset"} {
		t.Run(path, func(t *testing.T) {
			failure := errors.New("cleanup unavailable")
			var attempts, released int
			cleanup := func() error {
				attempts++
				if attempts == 1 {
					return failure
				}
				return nil
			}
			factory := host.ModeVMFactoryWithBuilder(func(context.Context, host.VMSpec) (mode.Options, func() error, error) {
				return mode.Options{}, cleanup, nil
			})
			if path == "preset" {
				reg := preset.NewRegistry()
				if err := reg.Register(preset.FuncPreset{
					PresetName: "probe",
					ApplyFunc: func(_ context.Context, opts preset.ApplyOptions, _ *mode.StaticRegistry) error {
						opts.RegisterCleanup(cleanup)
						opts.RegisterCleanup(func() error { released++; return nil })
						return nil
					},
				}); err != nil {
					t.Fatal(err)
				}
				factory = host.PresetVMFactory(host.PresetVMConfig{Registry: reg, Presets: []string{"probe"}})
			}
			var raw host.VM
			mgr, err := host.NewManager(host.Config{MaxHotVMs: 1, VMFactory: func(ctx context.Context, spec host.VMSpec) (host.VM, error) {
				vm, err := factory(ctx, spec)
				raw = vm
				return vm, err
			}})
			if err != nil {
				t.Fatal(err)
			}
			defer mgr.Close()
			key := host.SessionKey{Name: path}
			if _, err := mgr.Submit(t.Context(), key, mode.Request{Code: "1"}, host.SubmitOptions{}); err != nil {
				t.Fatal(err)
			}
			snap, err := mgr.Archive(t.Context(), key, host.ArchiveReasonManual)
			if !errors.Is(err, failure) || !raw.Closed() || snap.State != host.StateArchived || mgr.Stats().HotVMs != 0 || attempts != 1 {
				t.Fatalf("first close: snap=%+v err=%v attempts=%d", snap, err, attempts)
			}
			if err := mgr.Close(); err != nil || attempts != 2 {
				t.Fatalf("shutdown did not retry cleanup: err=%v attempts=%d", err, attempts)
			}
			if err := raw.Close(); err != nil || attempts != 2 || (path == "preset" && released != 1) {
				t.Fatalf("successful cleanup repeated: err=%v attempts=%d released=%d", err, attempts, released)
			}
		})
	}
}

func TestManager_ReaperRetriesCleanupAfterPhysicalClose(t *testing.T) {
	failure := errors.New("cleanup failed")
	calls := 0
	vm := &ctxOnlyVM{id: "cleanup"}
	vm.closeFn = func() error {
		calls++
		if calls == 1 {
			vm.closed.Store(true) // the runtime stopped, but its cleanup still needs a retry
			return failure
		}
		return nil
	}
	mgr, err := host.NewManager(host.Config{
		VMFactory: func(context.Context, host.VMSpec) (host.VM, error) { return vm, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	key := host.SessionKey{Name: vm.id}
	if _, err := mgr.Acquire(t.Context(), key, host.AcquireOptions{}); err != nil {
		t.Fatal(err)
	}
	snap, err := mgr.Archive(t.Context(), key, host.ArchiveReasonManual)
	if !errors.Is(err, failure) || snap.State != host.StateArchived || mgr.Stats().HotVMs != 0 {
		t.Fatalf("cleanup error lost or physical VM still counted: snap=%+v err=%v", snap, err)
	}
	if err := mgr.Close(); err != nil || calls != 2 {
		t.Fatalf("cleanup retry: attempts=%d err=%v", calls, err)
	}
}
