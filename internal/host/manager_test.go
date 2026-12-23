package host_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/mode"
)

// fakeClock provides a thread-safe injectable clock for deterministic TTL/LRU tests.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	return c.now
}

// memoryArchiveStore is a thread-safe in-memory ArchiveStore for testing #91 hooks.
type memoryArchiveStore struct {
	mu          sync.Mutex
	records     map[host.SessionKey]host.PersistedSession
	saveCalls   int
	loadCalls   int
	deleteCalls int
	onSave      func(ctx context.Context, snap host.PersistedSession, vm host.VM) (*host.ArchiveRecord, error)
}

func newMemoryArchiveStore() *memoryArchiveStore {
	return &memoryArchiveStore{
		records: make(map[host.SessionKey]host.PersistedSession),
	}
}

func (s *memoryArchiveStore) Save(ctx context.Context, snap host.PersistedSession, vm host.VM) (*host.ArchiveRecord, error) {
	s.mu.Lock()
	s.saveCalls++
	hook := s.onSave
	s.mu.Unlock()

	var enriched *host.ArchiveRecord
	if hook != nil {
		rec, err := hook(ctx, snap, vm)
		if err != nil {
			return nil, err
		}
		if rec != nil {
			snap.Archive = *rec
			enriched = rec
		}
	}

	s.mu.Lock()
	s.records[snap.Key] = snap
	s.mu.Unlock()
	return enriched, nil
}

func (s *memoryArchiveStore) Load(_ context.Context, key host.SessionKey) (*host.PersistedSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadCalls++
	rec, ok := s.records[key]
	if !ok {
		return nil, nil
	}
	cp := rec
	return &cp, nil
}

func (s *memoryArchiveStore) Delete(_ context.Context, key host.SessionKey) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteCalls++
	delete(s.records, key)
	return nil
}

func (s *memoryArchiveStore) counts() (saves, loads, deletes int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveCalls, s.loadCalls, s.deleteCalls
}

// trackingVM wraps a real or stub VM to verify Close() invariants and inspect VMSpec.
type trackingVM struct {
	inner  host.VM
	closed atomic.Bool
	spec   host.VMSpec
	onClose func()
}

func (t *trackingVM) ID() string { return t.inner.ID() }
func (t *trackingVM) Submit(ctx context.Context, req mode.Request) (mode.Result, error) {
	return t.inner.Submit(ctx, req)
}
func (t *trackingVM) Close() error {
	if t.closed.CompareAndSwap(false, true) && t.onClose != nil {
		t.onClose()
	}
	return t.inner.Close()
}
func (t *trackingVM) Closed() bool {
	return t.closed.Load() || t.inner.Closed()
}

func TestConfigValidationAndDefaults(t *testing.T) {
	def := host.DefaultConfig()
	if def.MaxHotVMs != 64 {
		t.Fatalf("DefaultConfig().MaxHotVMs = %d, want 64", def.MaxHotVMs)
	}
	if def.IdleTTL != 30*time.Minute {
		t.Fatalf("DefaultConfig().IdleTTL = %v, want 30m", def.IdleTTL)
	}

	badConfigs := []host.Config{
		{MaxHotVMs: -1},
		{IdleTTL: -time.Second},
		{ReapInterval: -time.Millisecond},
		{MaxHistoryEntries: -5},
	}
	for i, cfg := range badConfigs {
		if _, err := host.NewManager(cfg); err == nil {
			t.Fatalf("case %d: expected error for invalid config %+v", i, cfg)
		}
	}

	// Zero MaxHotVMs = unlimited, zero IdleTTL = disabled.
	mgr, err := host.NewManager(host.Config{})
	if err != nil {
		t.Fatalf("NewManager(zero): %v", err)
	}
	defer mgr.Close()

	st := mgr.Stats()
	if st.MaxHotVMs != 0 || st.IdleTTL != 0 {
		t.Fatalf("unexpected zero config stats: %+v", st)
	}

	if _, err := mgr.Submit(context.Background(), host.SessionKey{Name: "   "}, mode.Request{Code: "1"}, host.SubmitOptions{}); !errors.Is(err, host.ErrInvalidSessionName) {
		t.Fatalf("expected ErrInvalidSessionName, got %v", err)
	}
}

// Acceptance Criterion 1: 20+ concurrent named sessions alternating turns succeed without max_sessions_exceeded.
func TestManager_20PlusConcurrentNamedSessions(t *testing.T) {
	mgr, err := host.NewManager(host.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	const numSessions = 24
	const rounds = 3

	// Launch 24 concurrent workers, each alternating turns on its own named session.
	var wg sync.WaitGroup
	errs := make(chan error, numSessions)
	for i := range numSessions {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			key := host.SessionKey{
				Namespace: fmt.Sprintf("ns-%d", idx%3),
				Name:      fmt.Sprintf("worker-%d", idx),
			}
			res, err := mgr.Submit(context.Background(), key, mode.Request{
				Code: fmt.Sprintf("let count = %d; count", idx*10),
			}, host.SubmitOptions{Participant: "subagent"})
			if err != nil {
				errs <- fmt.Errorf("session %s init: %w", key, err)
				return
			}
			firstID := res.SessionID
			for r := 1; r <= rounds; r++ {
				res, err = mgr.Submit(context.Background(), key, mode.Request{
					Code: "count += 1; count",
				}, host.SubmitOptions{Participant: "subagent"})
				if err != nil {
					errs <- fmt.Errorf("session %s round %d: %w", key, r, err)
					return
				}
				if res.SessionID != firstID {
					errs <- fmt.Errorf("session %s changed ID: %q -> %q", key, firstID, res.SessionID)
					return
				}
				want := int64(idx*10 + r)
				if res.Result.Value != want {
					errs <- fmt.Errorf("session %s round %d value = %#v, want %d", key, r, res.Result.Value, want)
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// Verify namespace isolation: same name "main" in two namespaces keeps separate state.
	keyA := host.SessionKey{Namespace: "repo-a", Name: "main"}
	keyB := host.SessionKey{Namespace: "repo-b", Name: "main"}
	if _, err := mgr.Submit(context.Background(), keyA, mode.Request{Code: `const who = "A"; who`}, host.SubmitOptions{}); err != nil {
		t.Fatalf("submit repo-a/main: %v", err)
	}
	if _, err := mgr.Submit(context.Background(), keyB, mode.Request{Code: `const who = "B"; who`}, host.SubmitOptions{}); err != nil {
		t.Fatalf("submit repo-b/main: %v", err)
	}
	resA, err := mgr.Submit(context.Background(), keyA, mode.Request{Code: `who`}, host.SubmitOptions{})
	if err != nil || resA.Result.Value != "A" {
		t.Fatalf("repo-a/main leaked: res=%+v err=%v", resA, err)
	}
	resB, err := mgr.Submit(context.Background(), keyB, mode.Request{Code: `who`}, host.SubmitOptions{})
	if err != nil || resB.Result.Value != "B" {
		t.Fatalf("repo-b/main leaked: res=%+v err=%v", resB, err)
	}

	st := mgr.Stats()
	if st.LogicalSessions != numSessions+2 || st.HotVMs != numSessions+2 {
		t.Fatalf("unexpected stats: %+v", st)
	}
}

// Acceptance Criterion 1b: More logical sessions than MaxHotVMs alternate seamlessly via LRU demotion without cap errors.
func TestManager_UnlimitedLogicalSessionsOverSmallHotPool(t *testing.T) {
	cfg := host.DefaultConfig()
	cfg.MaxHotVMs = 6
	cfg.IdleTTL = 0
	mgr, err := host.NewManager(cfg)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	const totalSessions = 22
	ids := make(map[string]string, totalSessions)

	for round := range 2 {
		for i := range totalSessions {
			name := fmt.Sprintf("agent-%02d", i)
			key := host.SessionKey{Namespace: "swarm", Name: name}
			res, err := mgr.Submit(context.Background(), key, mode.Request{
				Code: fmt.Sprintf("(%d + %d)", i, round),
			}, host.SubmitOptions{
				WakePolicy: host.WakeDirect,
				CWD:        "/work/" + name,
				Env:        map[string]string{"AGENT": name},
			})
			if err != nil {
				t.Fatalf("round %d session %s failed: %v", round, name, err)
			}
			if round == 0 {
				ids[name] = res.SessionID
			} else {
				if res.SessionID != ids[name] {
					t.Fatalf("session %s lost logical SessionID across archive/wake: %q != %q", name, res.SessionID, ids[name])
				}
				if res.Turn != 2 {
					t.Fatalf("session %s turn = %d, want 2", name, res.Turn)
				}
			}
		}
	}

	st := mgr.Stats()
	if st.LogicalSessions != totalSessions {
		t.Fatalf("LogicalSessions = %d, want %d", st.LogicalSessions, totalSessions)
	}
	if st.HotVMs > cfg.MaxHotVMs {
		t.Fatalf("HotVMs = %d exceeded MaxHotVMs = %d", st.HotVMs, cfg.MaxHotVMs)
	}
	if st.ArchivedSessions != totalSessions-st.HotVMs {
		t.Fatalf("ArchivedSessions = %d, want %d", st.ArchivedSessions, totalSessions-st.HotVMs)
	}
	if st.TotalLRUDemotions == 0 {
		t.Fatalf("expected LRU demotions > 0, got 0")
	}
}

// Acceptance Criterion 2a: Deterministic IdleTTL sweep ignores background setInterval and read-only queries, and skips busy sessions.
func TestManager_IdleTTLDeterministicClockAndBusyProtection(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC))

	started := make(chan struct{})
	release := make(chan struct{})
	var bgTicks atomic.Int32

	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("probe", map[string]any{
		"tick": mode.NewSyncFunc("probe.tick", func(context.Context, []any) (any, error) {
			return bgTicks.Add(1), nil
		}),
		"block": mode.NewFunc("probe.block", func(ctx context.Context, _ []any) (any, error) {
			select {
			case <-started:
			default:
				close(started)
			}
			select {
			case <-release:
				return "done", nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	mgr, err := host.NewManager(host.Config{
		MaxHotVMs:     16,
		IdleTTL:       30 * time.Minute,
		DisableReaper: true,
		Clock:         clk.Now,
		ModeOptions:   mode.Options{Modules: reg},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	idleKey := host.SessionKey{Name: "idle-with-interval"}
	busyKey := host.SessionKey{Name: "long-running-busy"}

	if _, err := mgr.Submit(context.Background(), idleKey, mode.Request{
		Code: `const p = require("probe"); setInterval(() => p.tick(), 10); "armed"`,
	}, host.SubmitOptions{}); err != nil {
		t.Fatalf("arm interval: %v", err)
	}

	// Let setInterval tick multiple times in background.
	deadline := time.Now().Add(time.Second)
	for bgTicks.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if bgTicks.Load() < 3 {
		t.Fatalf("expected background setInterval ticks, got %d", bgTicks.Load())
	}

	// Start a foreground blocking turn on busyKey.
	busyDone := make(chan error, 1)
	go func() {
		_, err := mgr.Submit(context.Background(), busyKey, mode.Request{
			Code: `await require("probe").block()`,
		}, host.SubmitOptions{})
		busyDone <- err
	}()
	<-started

	// Advance 20m and inspect with Get/List/Stats: must NOT extend idle timer or demote yet.
	clk.Advance(20 * time.Minute)
	_, _ = mgr.Get(idleKey)
	_ = mgr.List()
	_ = mgr.Stats()
	if n := mgr.SweepIdle(context.Background()); n != 0 {
		t.Fatalf("SweepIdle at 20m demoted %d sessions, want 0", n)
	}

	// Advance another 15m (total 35m >= 30m IdleTTL).
	// idleKey MUST demote even though setInterval kept firing; busyKey MUST NOT demote!
	clk.Advance(15 * time.Minute)
	if n := mgr.SweepIdle(context.Background()); n != 1 {
		t.Fatalf("SweepIdle at 35m demoted %d sessions, want 1", n)
	}

	snapIdle, ok := mgr.Get(idleKey)
	if !ok || snapIdle.State != host.StateArchived || snapIdle.LastArchive == nil || snapIdle.LastArchive.Reason != host.ArchiveReasonIdleTTL {
		t.Fatalf("idleKey not archived as expected: ok=%v snap=%+v", ok, snapIdle)
	}
	// Verify lingering setInterval stopped after demotion.
	ticksAfterArchive := bgTicks.Load()
	time.Sleep(60 * time.Millisecond)
	if bgTicks.Load() != ticksAfterArchive {
		t.Fatalf("setInterval kept ticking after idle archive: before=%d after=%d", ticksAfterArchive, bgTicks.Load())
	}

	snapBusy, ok := mgr.Get(busyKey)
	if !ok || snapBusy.State != host.StateHot || !snapBusy.Busy {
		t.Fatalf("busyKey was disturbed by SweepIdle: ok=%v snap=%+v", ok, snapBusy)
	}

	// Finish busyKey at t=35m: its LastActiveAt must anchor to turn completion (t=35m),
	// so sweeping immediately at t=35m must NOT demote it!
	close(release)
	if err := <-busyDone; err != nil {
		t.Fatalf("busyKey submit error: %v", err)
	}
	if n := mgr.SweepIdle(context.Background()); n != 0 {
		t.Fatalf("busyKey demoted immediately after finishing turn: demoted=%d", n)
	}
	// Advance 30m past turn completion -> now busyKey demotes cleanly.
	clk.Advance(30 * time.Minute)
	if n := mgr.SweepIdle(context.Background()); n != 1 {
		t.Fatalf("busyKey not demoted 30m after finishing turn: demoted=%d", n)
	}
}

// Acceptance Criterion 2b: Real background reaper auto-demotes idle real *mode.Session with active setInterval and zero goroutine leaks.
func TestManager_BackgroundReaperAutoDemotesAndZeroGoroutineLeaks(t *testing.T) {
	runtime.GC()
	time.Sleep(25 * time.Millisecond)
	baseGoroutines := runtime.NumGoroutine()

	var ticks atomic.Int32
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("ticker", map[string]any{
		"ping": mode.NewSyncFunc("ticker.ping", func(context.Context, []any) (any, error) {
			return ticks.Add(1), nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	mgr, err := host.NewManager(host.Config{
		MaxHotVMs:    16,
		IdleTTL:      90 * time.Millisecond,
		ReapInterval: 20 * time.Millisecond,
		ModeOptions:  mode.Options{Modules: reg},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	const count = 4
	for i := range count {
		key := host.SessionKey{Name: fmt.Sprintf("reap-%d", i)}
		if _, err := mgr.Submit(context.Background(), key, mode.Request{
			Code: `const t = require("ticker"); setInterval(() => t.ping(), 10); "started"`,
		}, host.SubmitOptions{}); err != nil {
			t.Fatalf("submit %s: %v", key, err)
		}
	}

	// Wait until background reaper demotes all 4 sessions.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st := mgr.Stats()
		if st.HotVMs == 0 && st.ArchivedSessions == count {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	st := mgr.Stats()
	if st.HotVMs != 0 || st.ArchivedSessions != count || st.TotalIdleDemotions != count {
		t.Fatalf("reaper did not demote all idle sessions: %+v", st)
	}

	// Confirm zero post-demotion interval ticks.
	snapTicks := ticks.Load()
	time.Sleep(80 * time.Millisecond)
	if ticks.Load() != snapTicks {
		t.Fatalf("setInterval still firing after background reaper demotion: before=%d after=%d", snapTicks, ticks.Load())
	}

	if err := mgr.Close(); err != nil {
		t.Fatalf("Manager.Close: %v", err)
	}

	// Verify zero goroutine leaks (reaper + all 4 mode.Session event loops exited).
	leakDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(leakDeadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baseGoroutines+2 {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("goroutine leak detected after idle reap + Close: baseline=%d final=%d", baseGoroutines, runtime.NumGoroutine())
}

// Acceptance Criterion 3: Full-pool LRU demotes only idle sessions, never kills busy sessions, returns retryable ErrPoolBusy when all busy, and recovers once a turn finishes.
func TestManager_FullPoolLRUDemotionAndBusyPoolOverload(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 23, 14, 0, 0, 0, time.UTC))

	s1Started := make(chan struct{})
	s1Release := make(chan struct{})
	s3Started := make(chan struct{})
	s3Release := make(chan struct{})

	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("gate", map[string]any{
		"wait": mode.NewFunc("gate.wait", func(ctx context.Context, args []any) (any, error) {
			which, _ := args[0].(string)
			var started, release chan struct{}
			switch which {
			case "s1":
				started, release = s1Started, s1Release
			case "s3":
				started, release = s3Started, s3Release
			default:
				return nil, fmt.Errorf("unknown gate %q", which)
			}
			select {
			case <-started:
			default:
				close(started)
			}
			select {
			case <-release:
				return "released-" + which, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	var closedVMs sync.Map
	baseFactory := host.ModeVMFactory(mode.Options{Modules: reg})
	mgr, err := host.NewManager(host.Config{
		MaxHotVMs: 2,
		IdleTTL:   0,
		Clock:     clk.Now,
		VMFactory: func(ctx context.Context, spec host.VMSpec) (host.VM, error) {
			vm, err := baseFactory(ctx, spec)
			if err != nil {
				return nil, err
			}
			tvm := &trackingVM{inner: vm, spec: spec}
			tvm.onClose = func() { closedVMs.Store(spec.Key.Name, true) }
			return tvm, nil
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	k1 := host.SessionKey{Name: "s1"}
	k2 := host.SessionKey{Name: "s2"}
	k3 := host.SessionKey{Name: "s3"}
	k4 := host.SessionKey{Name: "s4"}

	// Create s1 at t=0, s2 at t=1s, then touch s1 at t=2s -> s2 is LRU!
	if _, err := mgr.Submit(context.Background(), k1, mode.Request{Code: `const x = 1; x`}, host.SubmitOptions{}); err != nil {
		t.Fatalf("submit s1: %v", err)
	}
	clk.Advance(time.Second)
	if _, err := mgr.Submit(context.Background(), k2, mode.Request{Code: `const y = 2; y`}, host.SubmitOptions{}); err != nil {
		t.Fatalf("submit s2: %v", err)
	}
	clk.Advance(time.Second)
	if _, err := mgr.Submit(context.Background(), k1, mode.Request{Code: `x + 10`}, host.SubmitOptions{}); err != nil {
		t.Fatalf("touch s1: %v", err)
	}
	clk.Advance(time.Second)

	// Submit s3 -> pool full (2/2), so LRU idle s2 MUST be demoted to Archived and its VM closed.
	if _, err := mgr.Submit(context.Background(), k3, mode.Request{Code: `const z = 3; z`}, host.SubmitOptions{}); err != nil {
		t.Fatalf("submit s3: %v", err)
	}

	snap2, ok := mgr.Get(k2)
	if !ok || snap2.State != host.StateArchived || snap2.LastArchive == nil || snap2.LastArchive.Reason != host.ArchiveReasonLRUEviction {
		t.Fatalf("expected s2 LRU-archived, got ok=%v snap=%+v", ok, snap2)
	}
	if _, wasClosed := closedVMs.Load("s2"); !wasClosed {
		t.Fatalf("expected s2 VM to be closed upon LRU demotion")
	}
	snap1, _ := mgr.Get(k1)
	if snap1.State != host.StateHot {
		t.Fatalf("expected s1 to remain Hot, got %+v", snap1)
	}

	// Make BOTH s1 and s3 simultaneously busy.
	type submitOut struct {
		res host.SubmitResult
		err error
	}
	s1Done := make(chan submitOut, 1)
	s3Done := make(chan submitOut, 1)
	go func() {
		r, e := mgr.Submit(context.Background(), k1, mode.Request{Code: `await require("gate").wait("s1")`}, host.SubmitOptions{})
		s1Done <- submitOut{r, e}
	}()
	go func() {
		r, e := mgr.Submit(context.Background(), k3, mode.Request{Code: `await require("gate").wait("s3")`}, host.SubmitOptions{})
		s3Done <- submitOut{r, e}
	}()
	<-s1Started
	<-s3Started

	// Verify concurrent Submit on busy s1 returns ErrSessionBusy.
	if _, err := mgr.Submit(context.Background(), k1, mode.Request{Code: `1`}, host.SubmitOptions{}); !errors.Is(err, host.ErrSessionBusy) {
		t.Fatalf("expected ErrSessionBusy on busy s1, got %v", err)
	}

	// Pool is 2/2 and ALL hot slots are busy: s4 MUST get structured retryable ErrPoolBusy!
	_, err = mgr.Submit(context.Background(), k4, mode.Request{Code: `42`}, host.SubmitOptions{})
	if !errors.Is(err, host.ErrPoolBusy) {
		t.Fatalf("expected ErrPoolBusy when all hot slots busy, got %v", err)
	}
	var pbe *host.PoolBusyError
	if !errors.As(err, &pbe) || !pbe.Retryable() || pbe.MaxHotVMs != 2 || pbe.BusyVMs != 2 {
		t.Fatalf("expected structured retryable *PoolBusyError(2/2), got %#v", err)
	}

	// Acquire on archived s2 also returns ErrPoolBusy without mutating s2 out of StateArchived.
	if _, err := mgr.Acquire(context.Background(), k2, host.AcquireOptions{}); !errors.Is(err, host.ErrPoolBusy) {
		t.Fatalf("expected ErrPoolBusy acquiring archived s2 while pool all busy, got %v", err)
	}
	// s4 must not have left a ghost entry in registry.
	if _, exists := mgr.Get(k4); exists {
		t.Fatalf("failed s4 left ghost session in registry")
	}

	// Release s1 -> s1 completes normally (was NEVER interrupted!).
	close(s1Release)
	out1 := <-s1Done
	if out1.err != nil || out1.res.Result.Value != "released-s1" {
		t.Fatalf("s1 did not complete cleanly: res=%+v err=%v", out1.res, out1.err)
	}

	// Retry s4 now that s1 is idle -> succeeds by LRU-demoting s1 while s3 is STILL busy!
	clk.Advance(time.Second)
	res4, err := mgr.Submit(context.Background(), k4, mode.Request{Code: `42`}, host.SubmitOptions{})
	if err != nil || res4.Result.Value != int64(42) {
		t.Fatalf("s4 retry after s1 finished failed: res=%+v err=%v", res4, err)
	}
	if snap1After, _ := mgr.Get(k1); snap1After.State != host.StateArchived {
		t.Fatalf("expected idle s1 to be demoted for s4, got %+v", snap1After)
	}

	// Release s3 -> s3 completes normally (was NEVER interrupted!).
	close(s3Release)
	out3 := <-s3Done
	if out3.err != nil || out3.res.Result.Value != "released-s3" {
		t.Fatalf("s3 did not complete cleanly: res=%+v err=%v", out3.res, out3.err)
	}

	st := mgr.Stats()
	if st.TotalPoolBusyErrors < 2 || st.TotalLRUDemotions != 2 {
		t.Fatalf("unexpected stats counters: %+v", st)
	}
}

// Acceptance Criterion 4: Ephemeral execution never enters named registry, never triggers archive hooks, closes VM immediately, and works even when named pool is 100% busy.
func TestManager_EphemeralExecution(t *testing.T) {
	var (
		archiveEvents atomic.Int32
		ephemeralClosed atomic.Bool
		seenSpec      host.VMSpec
	)
	store := newMemoryArchiveStore()

	started := make(chan struct{})
	release := make(chan struct{})
	reg := mode.NewStaticRegistry(nil)
	_ = reg.RegisterNative("gate", map[string]any{
		"wait": mode.NewFunc("gate.wait", func(ctx context.Context, _ []any) (any, error) {
			close(started)
			select {
			case <-release:
				return "ok", nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}),
	})

	baseFactory := host.ModeVMFactory(mode.Options{Modules: reg})
	mgr, err := host.NewManager(host.Config{
		MaxHotVMs:    1,
		IdleTTL:      0,
		ArchiveStore: store,
		ArchiveObserver: host.ArchiveObserverFuncs{
			BeforeArchive: func(context.Context, host.PersistedSession, host.VM) *host.ArchiveRecord {
				archiveEvents.Add(1)
				return nil
			},
			Archived: func(host.SessionSnapshot) {
				archiveEvents.Add(1)
			},
		},
		VMFactory: func(ctx context.Context, spec host.VMSpec) (host.VM, error) {
			vm, err := baseFactory(ctx, spec)
			if err != nil {
				return nil, err
			}
			tvm := &trackingVM{inner: vm, spec: spec}
			if spec.Ephemeral {
				seenSpec = spec
				tvm.onClose = func() { ephemeralClosed.Store(true) }
			}
			return tvm, nil
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	// Fill the single named hot slot and keep it busy.
	busyDone := make(chan error, 1)
	go func() {
		_, e := mgr.Submit(context.Background(), host.SessionKey{Name: "only-slot"}, mode.Request{
			Code: `await require("gate").wait()`,
		}, host.SubmitOptions{})
		busyDone <- e
	}()
	<-started

	// Snapshot archive store counts after the named session is running so we verify
	// RunEphemeral triggers zero Save/Load/Delete calls or observer callbacks.
	savesBefore, loadsBefore, deletesBefore := store.counts()

	// RunEphemeral must succeed even while all named hot slots are busy!
	res, err := mgr.RunEphemeral(context.Background(), mode.Request{
		Code:   `const tmp = inputs.n * 2; tmp`,
		Inputs: map[string]any{"n": 21},
	}, host.EphemeralOptions{
		CWD: "/tmp/ephemeral",
		Env: map[string]string{"MODE": "oneshot"},
	})
	if err != nil {
		t.Fatalf("RunEphemeral failed: %v", err)
	}
	if !res.Ephemeral || res.State != host.StateClosed || !res.CodeExecuted || !res.Result.SessionClosed || res.Result.Value != int64(42) {
		t.Fatalf("unexpected ephemeral result: %+v", res)
	}
	if !ephemeralClosed.Load() {
		t.Fatalf("ephemeral VM was not closed immediately")
	}
	if !seenSpec.Ephemeral || seenSpec.CWD != "/tmp/ephemeral" || seenSpec.Env["MODE"] != "oneshot" {
		t.Fatalf("unexpected ephemeral VMSpec: %+v", seenSpec)
	}

	// Verify zero registry pollution and zero archive hooks.
	if list := mgr.List(); len(list) != 1 || list[0].Key.Name != "only-slot" {
		t.Fatalf("ephemeral polluted named registry: %+v", list)
	}
	savesAfter, loadsAfter, deletesAfter := store.counts()
	if savesAfter != savesBefore || loadsAfter != loadsBefore || deletesAfter != deletesBefore || archiveEvents.Load() != 0 {
		t.Fatalf("ephemeral triggered archive hooks: saves=%d->%d loads=%d->%d deletes=%d->%d events=%d",
			savesBefore, savesAfter, loadsBefore, loadsAfter, deletesBefore, deletesAfter, archiveEvents.Load())
	}

	st := mgr.Stats()
	if st.TotalEphemeralRuns != 1 || st.ActiveEphemeral != 0 {
		t.Fatalf("unexpected ephemeral stats: %+v", st)
	}

	close(release)
	if err := <-busyDone; err != nil {
		t.Fatalf("busy named turn failed: %v", err)
	}
}

// Tests #91 extension points: WakeTwoBeat vs WakeDirect, ArchiveObserver, ArchiveStore cross-restart hydration,
// logical identity/CWD/Env/History preservation, VMGeneration increments, Reset, Archive, CloseSession, NewUniqueName.
func TestManager_TwoBeatWakeArchiveStoreResetAndLifecycle(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 23, 18, 0, 0, 0, time.UTC))
	store := newMemoryArchiveStore()
	store.onSave = func(_ context.Context, snap host.PersistedSession, vm host.VM) (*host.ArchiveRecord, error) {
		if vm == nil || vm.Closed() {
			return nil, errors.New("expected live VM in ArchiveStore.Save before Close")
		}
		rec := snap.Archive
		rec.Bindings = []host.BindingSummary{
			{Name: "report", IsConst: true, Type: "Array", Summary: "Array(3)", Restorable: true},
		}
		return &rec, nil
	}

	var (
		mu             sync.Mutex
		wokenCount     int
		archivedCount  int
		observedSpecs  []host.VMSpec
	)

	makeManager := func() *host.Manager {
		baseFactory := host.ModeVMFactory(mode.Options{})
		m, err := host.NewManager(host.Config{
			MaxHotVMs:    8,
			IdleTTL:      0,
			Clock:        clk.Now,
			DefaultCWD:   "/workspace/default",
			ArchiveStore: store,
			ArchiveObserver: host.ArchiveObserverFuncs{
				Archived: func(host.SessionSnapshot) {
					mu.Lock()
					archivedCount++
					mu.Unlock()
				},
				Woken: func(host.SessionSnapshot, *host.ArchiveRecord) {
					mu.Lock()
					wokenCount++
					mu.Unlock()
				},
			},
			VMFactory: func(ctx context.Context, spec host.VMSpec) (host.VM, error) {
				mu.Lock()
				observedSpecs = append(observedSpecs, spec)
				mu.Unlock()
				return baseFactory(ctx, spec)
			},
		})
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		return m
	}

	key := host.SessionKey{Namespace: "proj-alpha", Name: "pr-42"}

	// Phase 1: Create session, run turn 1, update CWD/Env, then explicitly Archive.
	mgr1 := makeManager()
	r1, err := mgr1.Submit(context.Background(), key, mode.Request{
		Code: `const report = [1, 2, 3]; report.length`,
	}, host.SubmitOptions{
		WakePolicy:  host.WakeTwoBeat,
		Participant: "mcp",
		CWD:         "/workspace/alpha",
		Env:         map[string]string{"FOO": "bar"},
	})
	if err != nil || r1.VMGeneration != 1 || r1.Turn != 1 || !r1.CodeExecuted || r1.WokeFromArchive {
		t.Fatalf("turn 1 unexpected: res=%+v err=%v", r1, err)
	}
	origSessionID := r1.SessionID

	newCWD := "/workspace/alpha/sub"
	if _, err := mgr1.UpdateEnvironment(key, &newCWD, map[string]string{"BAZ": "qux"}, nil); err != nil {
		t.Fatalf("UpdateEnvironment: %v", err)
	}

	archSnap, err := mgr1.Archive(context.Background(), key, host.ArchiveReasonManual)
	if err != nil || archSnap.State != host.StateArchived || len(archSnap.LastArchive.Bindings) != 1 {
		t.Fatalf("Archive unexpected: snap=%+v err=%v", archSnap, err)
	}
	// Repeated Archive is idempotent.
	if archSnap2, err := mgr1.Archive(context.Background(), key, host.ArchiveReasonManual); err != nil || archSnap2.State != host.StateArchived {
		t.Fatalf("idempotent Archive failed: snap=%+v err=%v", archSnap2, err)
	}

	// Phase 2: Two-beat wake-up on the archived session.
	// Beat 1: code MUST NOT execute, VMGeneration increments to 2, same SessionID, StatusSessionArchived.
	rWake, err := mgr1.Submit(context.Background(), key, mode.Request{
		Code: `throw new Error("must-not-run-on-beat-1")`,
	}, host.SubmitOptions{
		WakePolicy:  host.WakeTwoBeat,
		Participant: "mcp",
	})
	if err != nil {
		t.Fatalf("beat 1 returned error: %v", err)
	}
	if rWake.SessionID != origSessionID ||
		rWake.State != host.StateHot ||
		rWake.VMGeneration != 2 ||
		rWake.Turn != 1 ||
		!rWake.WokeFromArchive ||
		rWake.CodeExecuted ||
		rWake.Result.Status != host.StatusSessionArchived ||
		rWake.PreviousArchive == nil ||
		len(rWake.PreviousArchive.Bindings) != 1 ||
		!strings.Contains(rWake.Notice, "report") {
		t.Fatalf("beat 1 mismatch: %+v", rWake)
	}

	// Beat 2: executes immediately on VM generation 2 under the same logical SessionID, continuing Turn 2.
	r2, err := mgr1.Submit(context.Background(), key, mode.Request{
		Code: `typeof report === "undefined" ? "fresh-vm-gen2" : "stale"`,
	}, host.SubmitOptions{
		WakePolicy:  host.WakeTwoBeat,
		Participant: "mcp",
	})
	if err != nil || !r2.CodeExecuted || r2.WokeFromArchive || r2.SessionID != origSessionID || r2.VMGeneration != 2 || r2.Turn != 2 || r2.Result.Value != "fresh-vm-gen2" {
		t.Fatalf("beat 2 mismatch: res=%+v err=%v", r2, err)
	}

	// Verify CWD and Env were passed into VMFactory for generation 2.
	mu.Lock()
	gen2Spec := observedSpecs[len(observedSpecs)-1]
	mu.Unlock()
	if gen2Spec.CWD != "/workspace/alpha/sub" || !reflect.DeepEqual(gen2Spec.Env, map[string]string{"FOO": "bar", "BAZ": "qux"}) || gen2Spec.VMGeneration != 2 {
		t.Fatalf("gen 2 VMSpec lost logical env: %+v", gen2Spec)
	}

	// Gracefully shut down Manager 1 -> auto-archives live session to ArchiveStore.
	if err := mgr1.Close(); err != nil {
		t.Fatalf("mgr1.Close: %v", err)
	}

	// Phase 3: Simulate process restart with brand-new Manager 2 backed by the same ArchiveStore!
	mgr2 := makeManager()
	defer mgr2.Close()

	// Acquire (TUI attach path) hydrates from ArchiveStore, increments VMGeneration to 3, preserves SessionID/History/CWD/Env!
	acq, err := mgr2.Acquire(context.Background(), key, host.AcquireOptions{})
	if err != nil {
		t.Fatalf("mgr2.Acquire: %v", err)
	}
	if acq.Created || !acq.WokeFromArchive || acq.Session.SessionID != origSessionID || acq.Session.VMGeneration != 3 || acq.Session.TurnCount != 2 || len(acq.Session.History) != 2 {
		t.Fatalf("cross-restart Acquire mismatch: %+v", acq)
	}
	if acq.Session.CWD != "/workspace/alpha/sub" || acq.PreviousArchive == nil || acq.PreviousArchive.Reason != host.ArchiveReasonHostShutdown {
		t.Fatalf("cross-restart metadata mismatch: %+v", acq)
	}

	// Reset replaces VM in-place (VMGeneration 3 -> 4), clearing variables while preserving logical identity & history.
	if _, err := mgr2.Submit(context.Background(), key, mode.Request{Code: `const tempVar = 99; tempVar`}, host.SubmitOptions{}); err != nil {
		t.Fatalf("seed before reset: %v", err)
	}
	resetSnap, err := mgr2.Reset(context.Background(), key)
	if err != nil || resetSnap.SessionID != origSessionID || resetSnap.VMGeneration != 4 || resetSnap.State != host.StateHot || len(resetSnap.History) != 3 {
		t.Fatalf("Reset mismatch: snap=%+v err=%v", resetSnap, err)
	}
	afterReset, err := mgr2.Submit(context.Background(), key, mode.Request{Code: `typeof tempVar`}, host.SubmitOptions{})
	if err != nil || afterReset.Result.Value != "undefined" {
		t.Fatalf("Reset did not clear VM state: res=%+v err=%v", afterReset, err)
	}

	// CloseSession transitions to terminal StateClosed and purges ArchiveStore so next Submit creates a brand-new logical session.
	if err := mgr2.CloseSession(context.Background(), key); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	if _, exists := mgr2.Get(key); exists {
		t.Fatalf("closed session still present in Get")
	}
	rFresh, err := mgr2.Submit(context.Background(), key, mode.Request{Code: `123`}, host.SubmitOptions{})
	if err != nil || rFresh.SessionID == origSessionID || rFresh.VMGeneration != 1 || rFresh.WokeFromArchive {
		t.Fatalf("post-CloseSession submit reused old session: res=%+v err=%v", rFresh, err)
	}

	// Verify NewUniqueName generates collision-free names under concurrency.
	const nNames = 100
	names := make(chan string, nNames)
	var nameWG sync.WaitGroup
	for range nNames {
		nameWG.Add(1)
		go func() {
			defer nameWG.Done()
			names <- mgr2.NewUniqueName("swarm")
		}()
	}
	nameWG.Wait()
	close(names)
	seen := make(map[string]bool, nNames)
	for n := range names {
		if !strings.HasPrefix(n, "swarm-") || seen[n] {
			t.Fatalf("invalid or duplicate unique name: %q", n)
		}
		seen[n] = true
	}

	mu.Lock()
	if wokenCount < 2 || archivedCount < 2 {
		t.Fatalf("expected observer callbacks woken>=2 archived>=2, got woken=%d archived=%d", wokenCount, archivedCount)
	}
	mu.Unlock()
}

// Verify that if a physical VM closes itself during Submit (e.g. mode.Session timeout),
// Manager cleanly transitions the logical session to StateArchived, frees its hot slot,
// and attaches a fresh VM (VMGeneration+1) on the next turn.
func TestManager_VMTimeoutSelfCloseTransitionsToArchivedAndWakesCleanly(t *testing.T) {
	mgr, err := host.NewManager(host.Config{MaxHotVMs: 2})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	key := host.SessionKey{Name: "timeout-test"}
	r1, err := mgr.Submit(context.Background(), key, mode.Request{Code: `const kept = 1; kept`}, host.SubmitOptions{})
	if err != nil || r1.VMGeneration != 1 {
		t.Fatalf("turn 1 failed: res=%+v err=%v", r1, err)
	}

	// Trigger VM timeout -> mode.Session closes itself.
	rTO, err := mgr.Submit(context.Background(), key, mode.Request{
		Code:    `while (true) {}`,
		Timeout: 50 * time.Millisecond,
	}, host.SubmitOptions{})
	if !errors.Is(err, mode.ErrTimeout) || rTO.State != host.StateArchived {
		t.Fatalf("expected ErrTimeout + StateArchived, got res=%+v err=%v", rTO, err)
	}
	if st := mgr.Stats(); st.HotVMs != 0 || st.ArchivedSessions != 1 {
		t.Fatalf("hot slot leaked after VM self-close: %+v", st)
	}

	// Next turn wakes seamlessly with VMGeneration == 2 and same logical SessionID!
	rWake, err := mgr.Submit(context.Background(), key, mode.Request{Code: `typeof kept`}, host.SubmitOptions{WakePolicy: host.WakeDirect})
	if err != nil || !rWake.WokeFromArchive || rWake.SessionID != r1.SessionID || rWake.VMGeneration != 2 || rWake.Result.Value != "undefined" {
		t.Fatalf("wake after VM self-close failed: res=%+v err=%v", rWake, err)
	}
}

// Concurrency stress test for acquire / submit / archive / reset / close / sweep / ephemeral races.
func TestManager_ConcurrencyStress(t *testing.T) {
	mgr, err := host.NewManager(host.Config{
		MaxHotVMs:    4,
		IdleTTL:      40 * time.Millisecond,
		ReapInterval: 15 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	const (
		numWorkers  = 24
		numSessions = 10
		iterations  = 20
	)

	var wg sync.WaitGroup
	errs := make(chan error, numWorkers*iterations)

	for w := range numWorkers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			ctx := context.Background()
			for it := range iterations {
				key := host.SessionKey{
					Namespace: "stress",
					Name:      fmt.Sprintf("s-%d", (workerID+it)%numSessions),
				}
				switch (workerID + it) % 7 {
				case 0, 1, 2:
					policy := host.WakeDirect
					if it%2 == 0 {
						policy = host.WakeTwoBeat
					}
					_, err := mgr.Submit(ctx, key, mode.Request{Code: `1 + 2`}, host.SubmitOptions{WakePolicy: policy})
					if err != nil && !errors.Is(err, host.ErrSessionBusy) && !errors.Is(err, host.ErrPoolBusy) && !errors.Is(err, host.ErrHostClosed) && !errors.Is(err, mode.ErrClosed) && !errors.Is(err, host.ErrSessionNotFound) {
						errs <- fmt.Errorf("submit %s: %w", key, err)
					}
				case 3:
					_, err := mgr.Acquire(ctx, key, host.AcquireOptions{})
					if err != nil && !errors.Is(err, host.ErrPoolBusy) && !errors.Is(err, host.ErrHostClosed) && !errors.Is(err, host.ErrSessionNotFound) {
						errs <- fmt.Errorf("acquire %s: %w", key, err)
					}
				case 4:
					_, err := mgr.Archive(ctx, key, host.ArchiveReasonManual)
					if err != nil && !errors.Is(err, host.ErrSessionBusy) && !errors.Is(err, host.ErrSessionNotFound) && !errors.Is(err, host.ErrHostClosed) {
						errs <- fmt.Errorf("archive %s: %w", key, err)
					}
				case 5:
					if it%3 == 0 {
						err := mgr.CloseSession(ctx, key)
						if err != nil && !errors.Is(err, host.ErrSessionNotFound) && !errors.Is(err, host.ErrHostClosed) {
							errs <- fmt.Errorf("close %s: %w", key, err)
						}
					} else {
						_, err := mgr.Reset(ctx, key)
						if err != nil && !errors.Is(err, host.ErrSessionBusy) && !errors.Is(err, host.ErrPoolBusy) && !errors.Is(err, host.ErrSessionNotFound) && !errors.Is(err, host.ErrHostClosed) {
							errs <- fmt.Errorf("reset %s: %w", key, err)
						}
					}
				case 6:
					if it%2 == 0 {
						res, err := mgr.RunEphemeral(ctx, mode.Request{Code: `40 + 2`}, host.EphemeralOptions{})
						if err != nil && !errors.Is(err, host.ErrHostClosed) {
							errs <- fmt.Errorf("ephemeral: %w", err)
						} else if err == nil && res.Result.Value != int64(42) {
							errs <- fmt.Errorf("ephemeral value=%v, want 42", res.Result.Value)
						}
					} else {
						_ = mgr.List()
						st := mgr.Stats()
						if st.HotVMs > st.MaxHotVMs {
							errs <- fmt.Errorf("HotVMs %d exceeded MaxHotVMs %d", st.HotVMs, st.MaxHotVMs)
						}
						_ = mgr.SweepIdle(ctx)
					}
				}
			}
		}(w)
	}

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	if err := mgr.Close(); err != nil {
		t.Fatalf("Manager.Close: %v", err)
	}
	// Repeated Close is idempotent.
	if err := mgr.Close(); err != nil {
		t.Fatalf("second Manager.Close: %v", err)
	}
	if st := mgr.Stats(); !st.Closed || st.HotVMs != 0 {
		t.Fatalf("post-close stats mismatch: %+v", st)
	}
}

func TestManager_CloseBusySessionAndCloseManagerWhileBusy(t *testing.T) {
	entered := make(chan struct{})
	reg := mode.NewStaticRegistry(nil)
	_ = reg.RegisterNative("gate", map[string]any{
		"enter": mode.NewSyncFunc("gate.enter", func(context.Context, []any) (any, error) {
			select {
			case <-entered:
			default:
				close(entered)
			}
			return nil, nil
		}),
	})

	mgr, err := host.NewManager(host.Config{
		MaxHotVMs:   4,
		ModeOptions: mode.Options{Modules: reg},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	key := host.SessionKey{Name: "busy-close"}
	done := make(chan error, 1)
	go func() {
		_, e := mgr.Submit(context.Background(), key, mode.Request{
			Code: `require("gate").enter(); while (true) {}`,
		}, host.SubmitOptions{})
		done <- e
	}()
	<-entered

	// Archive and Reset must refuse while busy.
	if _, err := mgr.Archive(context.Background(), key, host.ArchiveReasonManual); !errors.Is(err, host.ErrSessionBusy) {
		t.Fatalf("Archive on busy session = %v, want ErrSessionBusy", err)
	}
	if _, err := mgr.Reset(context.Background(), key); !errors.Is(err, host.ErrSessionBusy) {
		t.Fatalf("Reset on busy session = %v, want ErrSessionBusy", err)
	}

	// CloseSession explicitly closes the busy VM and unblocks Submit.
	if err := mgr.CloseSession(context.Background(), key); err != nil {
		t.Fatalf("CloseSession on busy session: %v", err)
	}
	select {
	case sErr := <-done:
		if !errors.Is(sErr, mode.ErrClosed) {
			t.Fatalf("expected mode.ErrClosed after CloseSession, got %v", sErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("Submit hung after CloseSession")
	}

	// Manager.Close() must also unblock any busy session cleanly.
	entered2 := make(chan struct{})
	reg2 := mode.NewStaticRegistry(nil)
	_ = reg2.RegisterNative("gate", map[string]any{
		"enter": mode.NewSyncFunc("gate.enter", func(context.Context, []any) (any, error) {
			select {
			case <-entered2:
			default:
				close(entered2)
			}
			return nil, nil
		}),
	})
	mgr2, err := host.NewManager(host.Config{
		MaxHotVMs:   4,
		ModeOptions: mode.Options{Modules: reg2},
	})
	if err != nil {
		t.Fatalf("NewManager 2: %v", err)
	}
	done2 := make(chan error, 1)
	go func() {
		_, e := mgr2.Submit(context.Background(), host.SessionKey{Name: "busy-shutdown"}, mode.Request{
			Code: `require("gate").enter(); while (true) {}`,
		}, host.SubmitOptions{})
		done2 <- e
	}()
	<-entered2

	if err := mgr2.Close(); err != nil {
		t.Fatalf("mgr2.Close: %v", err)
	}
	select {
	case sErr := <-done2:
		if !errors.Is(sErr, mode.ErrClosed) {
			t.Fatalf("expected mode.ErrClosed after Manager.Close, got %v", sErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("Submit hung after Manager.Close")
	}
	if err := mgr.Close(); err != nil {
		t.Fatalf("mgr.Close: %v", err)
	}
}
