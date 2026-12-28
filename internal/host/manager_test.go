package host_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/preset"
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
	inner   host.VM
	closed  atomic.Bool
	spec    host.VMSpec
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
	if snap2After, ok := mgr.Get(k2); !ok || snap2After.State != host.StateArchived || snap2After.VMID != "" {
		t.Fatalf("failed Acquire mutated archived s2: ok=%v snap=%+v", ok, snap2After)
	}
	if stMid := mgr.Stats(); stMid.HotVMs != 2 {
		t.Fatalf("failed Acquire altered HotVMs = %d, want 2", stMid.HotVMs)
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
		archiveEvents   atomic.Int32
		ephemeralClosed atomic.Bool
		seenSpec        host.VMSpec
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
		mu            sync.Mutex
		wokenCount    int
		archivedCount int
		observedSpecs []host.VMSpec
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
	gotWoken, gotArchived := wokenCount, archivedCount
	mu.Unlock()
	if gotWoken < 2 || gotArchived < 2 {
		t.Fatalf("expected observer callbacks woken>=2 archived>=2, got woken=%d archived=%d", gotWoken, gotArchived)
	}
}

// Verify both #74 soft-interrupt preservation (timeout keeps VM Hot and preserves variables)
// and physical VM self-closing recovery (transitions cleanly to StateArchived, passes vm=nil
// to ArchiveStore.Save, frees its hot slot, and wakes with VMGeneration+1).
func TestManager_SoftInterruptPreservesHotVMAndSelfCloseArchivesCleanly(t *testing.T) {
	// Part A: #74 soft interrupt keeps the physical VM Hot and preserves top-level variables.
	mgr, err := host.NewManager(host.Config{MaxHotVMs: 2})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	key := host.SessionKey{Name: "soft-timeout-test"}
	r1, err := mgr.Submit(context.Background(), key, mode.Request{Code: `const kept = 1; kept`}, host.SubmitOptions{})
	if err != nil || r1.VMGeneration != 1 {
		t.Fatalf("turn 1 failed: res=%+v err=%v", r1, err)
	}

	rTO, err := mgr.Submit(context.Background(), key, mode.Request{
		Code:    `while (true) {}`,
		Timeout: 50 * time.Millisecond,
	}, host.SubmitOptions{})
	if !errors.Is(err, mode.ErrTimeout) || rTO.State != host.StateHot || rTO.Result.SessionClosed {
		t.Fatalf("expected #74 soft-interrupt timeout keeping StateHot, got res=%+v err=%v", rTO, err)
	}
	rAfterSoft, err := mgr.Submit(context.Background(), key, mode.Request{Code: `kept`}, host.SubmitOptions{})
	if err != nil || rAfterSoft.VMGeneration != 1 || rAfterSoft.Result.Value != int64(1) {
		t.Fatalf("expected variable preserved after soft interrupt, got res=%+v err=%v", rAfterSoft, err)
	}

	// Part B: When a physical VM closes itself (e.g. hard destruction), Manager archives it
	// with vm=nil to ArchiveStore.Save, frees its hot slot, and wakes fresh at VMGeneration=2.
	var sawNilVMOnSelfClose atomic.Bool
	store := newMemoryArchiveStore()
	store.onSave = func(_ context.Context, snap host.PersistedSession, vm host.VM) (*host.ArchiveRecord, error) {
		if snap.Archive.Reason == host.ArchiveReasonVMClosed && vm == nil {
			sawNilVMOnSelfClose.Store(true)
		}
		return nil, nil
	}

	var gen atomic.Int32
	baseFactory := host.ModeVMFactory(mode.Options{})
	mgr2, err := host.NewManager(host.Config{
		MaxHotVMs:    2,
		ArchiveStore: store,
		VMFactory: func(ctx context.Context, spec host.VMSpec) (host.VM, error) {
			vm, err := baseFactory(ctx, spec)
			if err != nil {
				return nil, err
			}
			if gen.Add(1) == 1 {
				return &selfClosingVM{inner: vm}, nil
			}
			return vm, nil
		},
	})
	if err != nil {
		t.Fatalf("NewManager 2: %v", err)
	}
	defer mgr2.Close()

	key2 := host.SessionKey{Name: "hard-close-test"}
	rSeed, err := mgr2.Submit(context.Background(), key2, mode.Request{Code: `const legacy = 7; legacy`}, host.SubmitOptions{})
	if err != nil || rSeed.VMGeneration != 1 {
		t.Fatalf("seed turn failed: res=%+v err=%v", rSeed, err)
	}

	rClosed, err := mgr2.Submit(context.Background(), key2, mode.Request{Code: `TRIGGER_SELF_CLOSE`}, host.SubmitOptions{})
	if !errors.Is(err, mode.ErrClosed) || rClosed.State != host.StateArchived {
		t.Fatalf("expected ErrClosed + StateArchived on VM self-close, got res=%+v err=%v", rClosed, err)
	}
	if !sawNilVMOnSelfClose.Load() {
		t.Fatalf("expected ArchiveStore.Save to receive vm=nil when archiving an already-closed VM")
	}
	if st := mgr2.Stats(); st.HotVMs != 0 || st.ArchivedSessions != 1 {
		t.Fatalf("hot slot leaked after VM self-close: %+v", st)
	}

	rWake, err := mgr2.Submit(context.Background(), key2, mode.Request{Code: `typeof legacy`}, host.SubmitOptions{WakePolicy: host.WakeDirect})
	if err != nil || !rWake.WokeFromArchive || rWake.SessionID != rSeed.SessionID || rWake.VMGeneration != 2 || rWake.Result.Value != "undefined" {
		t.Fatalf("wake after VM self-close failed: res=%+v err=%v", rWake, err)
	}
}

type selfClosingVM struct {
	inner host.VM
}

func (v *selfClosingVM) ID() string   { return v.inner.ID() }
func (v *selfClosingVM) Close() error { return v.inner.Close() }
func (v *selfClosingVM) Closed() bool { return v.inner.Closed() }
func (v *selfClosingVM) Submit(ctx context.Context, req mode.Request) (mode.Result, error) {
	if req.Code == "TRIGGER_SELF_CLOSE" {
		_ = v.inner.Close()
		return mode.Result{
			SessionID:     v.inner.ID(),
			Status:        mode.StatusClosed,
			SessionClosed: true,
		}, mode.ErrClosed
	}
	return v.inner.Submit(ctx, req)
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
					if err != nil && !errors.Is(err, host.ErrSessionBusy) && !errors.Is(err, host.ErrPoolBusy) && !errors.Is(err, host.ErrHostClosed) && !errors.Is(err, host.ErrSessionClosed) && !errors.Is(err, mode.ErrClosed) && !errors.Is(err, host.ErrSessionNotFound) {
						errs <- fmt.Errorf("submit %s: %w", key, err)
					}
				case 3:
					_, err := mgr.Acquire(ctx, key, host.AcquireOptions{})
					if err != nil && !errors.Is(err, host.ErrPoolBusy) && !errors.Is(err, host.ErrHostClosed) && !errors.Is(err, host.ErrSessionClosed) && !errors.Is(err, host.ErrSessionNotFound) {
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
						if err != nil && !errors.Is(err, host.ErrSessionBusy) && !errors.Is(err, host.ErrPoolBusy) && !errors.Is(err, host.ErrSessionNotFound) && !errors.Is(err, host.ErrSessionClosed) && !errors.Is(err, host.ErrHostClosed) {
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

// ctxOnlyVM blocks in Submit strictly on ctx.Done() and does NOT interrupt Submit in Close(),
// verifying Manager.Close cancels Submit and RunEphemeral via closeCtx (P1 #1).
type ctxOnlyVM struct {
	id      string
	entered chan struct{}
	closed  atomic.Bool
	closeFn func() error
}

func (v *ctxOnlyVM) ID() string { return v.id }
func (v *ctxOnlyVM) Submit(ctx context.Context, _ mode.Request) (mode.Result, error) {
	select {
	case <-v.entered:
	default:
		close(v.entered)
	}
	<-ctx.Done()
	return mode.Result{SessionID: v.id, Status: mode.StatusCanceled}, ctx.Err()
}
func (v *ctxOnlyVM) Close() error {
	if v.closeFn != nil {
		if err := v.closeFn(); err != nil {
			return err
		}
	}
	v.closed.Store(true)
	return nil
}
func (v *ctxOnlyVM) Closed() bool { return v.closed.Load() }

func TestManager_CloseCancelsSubmitAndEphemeralViaContext(t *testing.T) {
	namedVM := &ctxOnlyVM{id: "ctx-named", entered: make(chan struct{})}
	ephVM := &ctxOnlyVM{id: "ctx-eph", entered: make(chan struct{})}

	mgr, err := host.NewManager(host.Config{
		MaxHotVMs: 4,
		VMFactory: func(_ context.Context, spec host.VMSpec) (host.VM, error) {
			if spec.Ephemeral {
				return ephVM, nil
			}
			return namedVM, nil
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	namedDone := make(chan error, 1)
	go func() {
		_, e := mgr.Submit(context.Background(), host.SessionKey{Name: "ctx-s"}, mode.Request{Code: "1"}, host.SubmitOptions{})
		namedDone <- e
	}()
	ephDone := make(chan error, 1)
	go func() {
		_, e := mgr.RunEphemeral(context.Background(), mode.Request{Code: "1"}, host.EphemeralOptions{})
		ephDone <- e
	}()

	<-namedVM.entered
	<-ephVM.entered

	closeDone := make(chan error, 1)
	go func() { closeDone <- mgr.Close() }()

	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Manager.Close returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("Manager.Close hung waiting for ctx-only VM Submit / RunEphemeral")
	}

	if err := <-namedDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("named Submit err = %v, want context.Canceled", err)
	}
	if err := <-ephDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("ephemeral Submit err = %v, want context.Canceled", err)
	}
}

// Verifies CloseSession tombstone prevents concurrent Submit from resurrecting a closed SessionID
// from ArchiveStore while Delete is in flight (P1 #2), and closing a disk-only archive returns nil (P3 #36).
func TestManager_CloseSessionTombstonePreventsResurrectionAndClosesDiskOnly(t *testing.T) {
	store := newMemoryArchiveStore()
	deleteEntered := make(chan struct{})
	deleteRelease := make(chan struct{})
	var interceptDelete atomic.Bool

	wrappedStore := &hookedArchiveStore{
		inner: store,
		onDelete: func(ctx context.Context, key host.SessionKey) error {
			if interceptDelete.CompareAndSwap(true, false) {
				close(deleteEntered)
				<-deleteRelease
			}
			return store.Delete(ctx, key)
		},
	}

	mgr, err := host.NewManager(host.Config{
		MaxHotVMs:    4,
		ArchiveStore: wrappedStore,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	key := host.SessionKey{Name: "tombstone"}
	r1, err := mgr.Submit(context.Background(), key, mode.Request{Code: `1`}, host.SubmitOptions{})
	if err != nil {
		t.Fatalf("submit 1: %v", err)
	}
	if _, err := mgr.Archive(context.Background(), key, host.ArchiveReasonManual); err != nil {
		t.Fatalf("archive: %v", err)
	}
	// Wake again so disk store still holds the old archive while session is Hot.
	if _, err := mgr.Acquire(context.Background(), key, host.AcquireOptions{}); err != nil {
		t.Fatalf("acquire: %v", err)
	}

	interceptDelete.Store(true)
	closeDone := make(chan error, 1)
	go func() { closeDone <- mgr.CloseSession(context.Background(), key) }()

	<-deleteEntered

	// Start concurrent Submit while Delete is blocked: must wait on tombstone and NOT resurrect r1.SessionID!
	resCh := make(chan host.SubmitResult, 1)
	errCh := make(chan error, 1)
	go func() {
		r, e := mgr.Submit(context.Background(), key, mode.Request{Code: `2`}, host.SubmitOptions{})
		resCh <- r
		errCh <- e
	}()

	time.Sleep(30 * time.Millisecond)
	close(deleteRelease)

	if err := <-closeDone; err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("concurrent Submit: %v", err)
	}
	r2 := <-resCh
	if r2.SessionID == r1.SessionID || r2.VMGeneration != 1 || r2.WokeFromArchive {
		t.Fatalf("closed session was resurrected from disk: r1=%+v r2=%+v", r1, r2)
	}

	// Disk-only CloseSession test: seed archive in store for a key not loaded in memory.
	diskKey := host.SessionKey{Name: "disk-only-session"}
	_, _ = store.Save(context.Background(), host.PersistedSession{
		SessionID:    "sess_disk_only",
		Key:          diskKey,
		VMGeneration: 2,
		Archive:      host.ArchiveRecord{Reason: host.ArchiveReasonHostShutdown, VMGeneration: 2},
	}, nil)
	if err := mgr.CloseSession(context.Background(), diskKey); err != nil {
		t.Fatalf("CloseSession(disk-only) = %v, want nil", err)
	}
	if err := mgr.CloseSession(context.Background(), diskKey); !errors.Is(err, host.ErrSessionNotFound) {
		t.Fatalf("second CloseSession(disk-only) = %v, want ErrSessionNotFound", err)
	}
}

type hookedArchiveStore struct {
	inner    *memoryArchiveStore
	onSave   func(ctx context.Context, snap host.PersistedSession, vm host.VM) (*host.ArchiveRecord, error)
	onDelete func(ctx context.Context, key host.SessionKey) error
}

func (h *hookedArchiveStore) Save(ctx context.Context, snap host.PersistedSession, vm host.VM) (*host.ArchiveRecord, error) {
	if h.onSave != nil {
		return h.onSave(ctx, snap, vm)
	}
	return h.inner.Save(ctx, snap, vm)
}
func (h *hookedArchiveStore) Load(ctx context.Context, key host.SessionKey) (*host.PersistedSession, error) {
	return h.inner.Load(ctx, key)
}
func (h *hookedArchiveStore) Delete(ctx context.Context, key host.SessionKey) error {
	if h.onDelete != nil {
		return h.onDelete(ctx, key)
	}
	return h.inner.Delete(ctx, key)
}

// Verifies Manager.Close cancels closeCtx BEFORE waiting for a reaper blocked inside ArchiveStore.Save (P1 #3 & #4),
// and bounds shutdown archive hooks via ShutdownArchiveTimeout.
func TestManager_CloseUnblocksBlockedReaperAndBoundsShutdownArchive(t *testing.T) {
	saveEntered := make(chan struct{})
	store := &hookedArchiveStore{
		inner: newMemoryArchiveStore(),
		onSave: func(ctx context.Context, snap host.PersistedSession, vm host.VM) (*host.ArchiveRecord, error) {
			select {
			case <-saveEntered:
			default:
				close(saveEntered)
			}
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}

	mgr, err := host.NewManager(host.Config{
		MaxHotVMs:              4,
		IdleTTL:                30 * time.Millisecond,
		ReapInterval:           10 * time.Millisecond,
		ShutdownArchiveTimeout: 80 * time.Millisecond,
		ArchiveStore:           store,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	if _, err := mgr.Submit(context.Background(), host.SessionKey{Name: "reap-stuck"}, mode.Request{Code: `1`}, host.SubmitOptions{}); err != nil {
		t.Fatalf("submit: %v", err)
	}

	// Wait until background reaper enters Save and blocks on ctx.Done().
	select {
	case <-saveEntered:
	case <-time.After(2 * time.Second):
		t.Fatalf("reaper never entered Save")
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- mgr.Close() }()

	select {
	case err := <-closeDone:
		_ = err
	case <-time.After(2 * time.Second):
		t.Fatalf("Manager.Close deadlocked with reaper blocked in ArchiveStore.Save")
	}

	// Also verify shutdown archival itself respects ShutdownArchiveTimeout when a Save hook blocks forever.
	mgr2, err := host.NewManager(host.Config{
		MaxHotVMs:              4,
		IdleTTL:                0,
		ShutdownArchiveTimeout: 80 * time.Millisecond,
		ArchiveStore: &hookedArchiveStore{
			inner: newMemoryArchiveStore(),
			onSave: func(ctx context.Context, _ host.PersistedSession, _ host.VM) (*host.ArchiveRecord, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			},
		},
	})
	if err != nil {
		t.Fatalf("NewManager 2: %v", err)
	}
	if _, err := mgr2.Submit(context.Background(), host.SessionKey{Name: "shutdown-stuck"}, mode.Request{Code: `1`}, host.SubmitOptions{}); err != nil {
		t.Fatalf("submit 2: %v", err)
	}

	start := time.Now()
	closeErr := mgr2.Close()
	elapsed := time.Since(start)
	if !errors.Is(closeErr, context.DeadlineExceeded) {
		t.Fatalf("Manager.Close err = %v, want context.DeadlineExceeded", closeErr)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("Manager.Close took %v, expected bounded ~80ms shutdown timeout", elapsed)
	}
}

// Verifies panic safety across VM.Submit, VM.Closed, VMFactory, and ArchiveObserver (P1 #5 & #6).
type panicVM struct {
	id           string
	panicSubmit  bool
	panicClosed  bool
	closedCalled atomic.Bool
}

func (p *panicVM) ID() string { return p.id }
func (p *panicVM) Submit(context.Context, mode.Request) (mode.Result, error) {
	if p.panicSubmit {
		panic("boom-submit")
	}
	return mode.Result{SessionID: p.id, Status: mode.StatusCompleted}, nil
}
func (p *panicVM) Close() error {
	p.closedCalled.Store(true)
	return nil
}
func (p *panicVM) Closed() bool {
	if p.panicClosed {
		panic("boom-closed")
	}
	return p.closedCalled.Load()
}

func TestManager_PanicSafetyLeavesNoDeadlockOrLeakedSlots(t *testing.T) {
	pvm := &panicVM{id: "pvm-1", panicSubmit: true}
	var panicObserver atomic.Bool

	mgr, err := host.NewManager(host.Config{
		MaxHotVMs: 1,
		VMFactory: func(_ context.Context, _ host.VMSpec) (host.VM, error) {
			return pvm, nil
		},
		ArchiveObserver: host.ArchiveObserverFuncs{
			BeforeArchive: func(context.Context, host.PersistedSession, host.VM) *host.ArchiveRecord {
				if panicObserver.Load() {
					panic("boom-observer")
				}
				return nil
			},
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	key := host.SessionKey{Name: "panic-sess"}
	func() {
		defer func() { _ = recover() }()
		_, _ = mgr.Submit(context.Background(), key, mode.Request{Code: "1"}, host.SubmitOptions{})
	}()

	// Manager must NOT be deadlocked and s.busy must be released!
	st := mgr.Stats()
	if st.BusyVMs != 0 || st.HotVMs != 1 {
		t.Fatalf("expected busy released after VM.Submit panic, got %+v", st)
	}

	// Panic in VM.Closed() on next Submit must not deadlock Manager.
	pvm.panicSubmit = false
	pvm.panicClosed = true
	func() {
		defer func() { _ = recover() }()
		_, _ = mgr.Submit(context.Background(), key, mode.Request{Code: "2"}, host.SubmitOptions{})
	}()
	pvm.panicClosed = false

	// Panic in OnBeforeArchive must STILL close the physical VM, release the hot slot, and unblock opDone!
	panicObserver.Store(true)
	func() {
		defer func() { _ = recover() }()
		_, _ = mgr.Archive(context.Background(), key, host.ArchiveReasonManual)
	}()
	panicObserver.Store(false)

	if !pvm.closedCalled.Load() {
		t.Fatalf("physical VM was not closed after OnBeforeArchive panic")
	}
	if st := mgr.Stats(); st.HotVMs != 0 || st.ArchivedSessions != 1 {
		t.Fatalf("hot slot or state corrupted after archive hook panic: %+v", st)
	}

	// Verify opDone is closed on the original key and the single hot slot (MaxHotVMs=1) is reusable.
	checkCtx, cancelCheck := context.WithTimeout(context.Background(), time.Second)
	defer cancelCheck()
	if _, err := mgr.Archive(checkCtx, key, host.ArchiveReasonManual); err != nil {
		t.Fatalf("idempotent Archive after panic failed/blocked: %v", err)
	}
	if _, err := mgr.Acquire(checkCtx, host.SessionKey{Name: "after-panic-slot"}, host.AcquireOptions{}); err != nil {
		t.Fatalf("Acquire new key after archive panic failed (hot slot leaked): %v", err)
	}
}

// Verifies PresetVMFactory materializes VMSpec.CWD and VMSpec.Env across creation, archive wake, and Reset (P1 #7).
func TestPresetVMFactory_MaterializesCWDAndEnvAcrossGenerations(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	if err := writeTestFile(dirA, "marker.txt", "from-dir-A"); err != nil {
		t.Fatalf("write dirA: %v", err)
	}
	if err := writeTestFile(dirB, "marker.txt", "from-dir-B"); err != nil {
		t.Fatalf("write dirB: %v", err)
	}

	presetReg := preset.NewRegistry()
	if err := presetReg.Register(preset.NewCodingPreset()); err != nil {
		t.Fatalf("register coding preset: %v", err)
	}

	mgr, err := host.NewManager(host.Config{
		MaxHotVMs:  4,
		DefaultCWD: dirA,
		VMFactory: host.PresetVMFactory(host.PresetVMConfig{
			Registry:  presetReg,
			Presets:   []string{preset.CodingPresetName},
			TrustMode: true,
		}),
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	key := host.SessionKey{Name: "preset-env"}
	readEnvJS := `const exec = require("exec"); const r = await exec.run(inputs.processEnvCmd.cmd, inputs.processEnvCmd.args); r.stdout`
	envCmd := map[string]any{"cmd": "sh", "args": []any{"-c", "printf '%s|%s' \"$DORO_TEST_TAG\" \"$DORO_NESTED\""}}
	if runtime.GOOS == "windows" {
		envCmd = map[string]any{"cmd": "cmd", "args": []any{"/c", "echo %DORO_TEST_TAG%^|%DORO_NESTED%"}}
	}

	r1, err := mgr.Submit(context.Background(), key, mode.Request{
		Code: `const fs = require("fs"); fs.read("marker.txt")`,
	}, host.SubmitOptions{
		CWD: dirA,
		Env: map[string]string{"DORO_TEST_TAG": "gen1"},
	})
	if err != nil {
		t.Fatalf("gen 1 fs.read: %v", err)
	}
	if !strings.Contains(fmt.Sprint(r1.Result.Value), "from-dir-A") {
		t.Fatalf("gen 1 expected content from dirA, got %#v", r1.Result.Value)
	}
	rEnv1, err := mgr.Submit(context.Background(), key, mode.Request{
		Code:   readEnvJS,
		Inputs: map[string]any{"processEnvCmd": envCmd},
	}, host.SubmitOptions{})
	if err != nil || !strings.Contains(fmt.Sprint(rEnv1.Result.Value), "gen1|1") {
		t.Fatalf("gen 1 env/nesting mismatch: res=%+v err=%v", rEnv1, err)
	}

	// Update logical CWD to dirB and Env to gen2, then Archive and wake.
	if _, err := mgr.UpdateEnvironment(key, &dirB, map[string]string{"DORO_TEST_TAG": "gen2"}, nil); err != nil {
		t.Fatalf("UpdateEnvironment: %v", err)
	}
	if _, err := mgr.Archive(context.Background(), key, host.ArchiveReasonManual); err != nil {
		t.Fatalf("Archive: %v", err)
	}

	r2, err := mgr.Submit(context.Background(), key, mode.Request{
		Code: `const fs = require("fs"); fs.read("marker.txt")`,
	}, host.SubmitOptions{WakePolicy: host.WakeDirect})
	if err != nil {
		t.Fatalf("gen 2 fs.read: %v", err)
	}
	if !strings.Contains(fmt.Sprint(r2.Result.Value), "from-dir-B") {
		t.Fatalf("gen 2 did not materialize updated CWD dirB: got %#v", r2.Result.Value)
	}
	rEnv2, err := mgr.Submit(context.Background(), key, mode.Request{
		Code:   readEnvJS,
		Inputs: map[string]any{"processEnvCmd": envCmd},
	}, host.SubmitOptions{})
	if err != nil || !strings.Contains(fmt.Sprint(rEnv2.Result.Value), "gen2|1") {
		t.Fatalf("gen 2 env/nesting mismatch: res=%+v err=%v", rEnv2, err)
	}

	// Verify Reset also materializes updated CWD back to dirA and Env to gen3.
	if _, err := mgr.UpdateEnvironment(key, &dirA, map[string]string{"DORO_TEST_TAG": "gen3"}, nil); err != nil {
		t.Fatalf("UpdateEnvironment dirA: %v", err)
	}
	if _, err := mgr.Reset(context.Background(), key); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	r3, err := mgr.Submit(context.Background(), key, mode.Request{
		Code: `const fs = require("fs"); fs.read("marker.txt")`,
	}, host.SubmitOptions{})
	if err != nil {
		t.Fatalf("gen 3 fs.read: %v", err)
	}
	if !strings.Contains(fmt.Sprint(r3.Result.Value), "from-dir-A") {
		t.Fatalf("gen 3 after Reset did not materialize dirA: got %#v", r3.Result.Value)
	}
	rEnv3, err := mgr.Submit(context.Background(), key, mode.Request{
		Code:   readEnvJS,
		Inputs: map[string]any{"processEnvCmd": envCmd},
	}, host.SubmitOptions{})
	if err != nil || !strings.Contains(fmt.Sprint(rEnv3.Result.Value), "gen3|1") {
		t.Fatalf("gen 3 env/nesting mismatch: res=%+v err=%v", rEnv3, err)
	}
}

func writeTestFile(dir, name, content string) error {
	return os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600)
}

// Verifies WakeTwoBeat does not loop if Beat 1's fresh VM is evicted by LRU before Beat 2 (P2 #10),
// Result.SessionID matches VMID on Beat 1 (P2 #12), Notice distinguishes restorable vs dropped bindings (P3 #39/#40),
// VMFactory (nil,nil) is rejected cleanly (P2 #21), and Extra deep-copy prevents aliasing (P2 #30).
func TestManager_TwoBeatLRUContinuityNilFactoryAndExtraIsolation(t *testing.T) {
	store := newMemoryArchiveStore()
	var alphaSaves atomic.Int32
	store.onSave = func(_ context.Context, snap host.PersistedSession, _ host.VM) (*host.ArchiveRecord, error) {
		// Only attach bindings/Extra on alpha's FIRST archive (NOT on subsequent empty-VM LRU eviction)
		// to prove Beat 2 preserves the original archive's bindings even after intermediate eviction.
		if snap.Key.Name == "alpha" && alphaSaves.Add(1) == 1 {
			rec := snap.Archive
			rec.Bindings = []host.BindingSummary{
				{Name: "data", Restorable: true, Type: "Array"},
				{Name: "watcher", Restorable: false, Type: "Function", DroppedReason: "closure"},
			}
			rec.Extra = map[string]any{
				"nested": map[string]any{"version": 1},
			}
			return &rec, nil
		}
		// Partial record from store (Note only) must preserve observer Bindings/Extra when merged.
		return &host.ArchiveRecord{Note: "store-saved"}, nil
	}

	mgr, err := host.NewManager(host.Config{
		MaxHotVMs:         1,
		MaxHistoryEntries: 2,
		ArchiveStore:      store,
		ArchiveObserver: host.ArchiveObserverFuncs{
			BeforeArchive: func(_ context.Context, snap host.PersistedSession, _ host.VM) *host.ArchiveRecord {
				if snap.Key.Name == "beta" {
					return &host.ArchiveRecord{
						Bindings: []host.BindingSummary{{Name: "obsVar", Restorable: true, Type: "Number"}},
						Extra:    map[string]any{"fromObserver": true},
					}
				}
				return nil
			},
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	kA := host.SessionKey{Name: "alpha"}
	kB := host.SessionKey{Name: "beta"}

	if _, err := mgr.Submit(context.Background(), kA, mode.Request{Code: `1`}, host.SubmitOptions{WakePolicy: host.WakeTwoBeat}); err != nil {
		t.Fatalf("alpha turn 1: %v", err)
	}
	// Evict alpha via beta (MaxHotVMs=1).
	if _, err := mgr.Submit(context.Background(), kB, mode.Request{Code: `2`}, host.SubmitOptions{WakePolicy: host.WakeTwoBeat}); err != nil {
		t.Fatalf("beta turn 1: %v", err)
	}

	// Beat 1 on alpha -> intercepted with StatusSessionArchived; Result.SessionID == VMID; rich Notice.
	beat1, err := mgr.Submit(context.Background(), kA, mode.Request{Code: `throw new Error("no")`}, host.SubmitOptions{WakePolicy: host.WakeTwoBeat})
	if err != nil {
		t.Fatalf("beat1: %v", err)
	}
	if beat1.CodeExecuted || beat1.Result.Status != host.StatusSessionArchived || beat1.Result.SessionID != beat1.VMID {
		t.Fatalf("beat1 mismatch: %+v", beat1)
	}
	if !strings.Contains(beat1.Notice, "Restorable previous bindings: data") || !strings.Contains(beat1.Notice, "watcher (closure)") {
		t.Fatalf("beat1 Notice missing restorable/dropped details: %q", beat1.Notice)
	}

	// Verify beta's archive merged BOTH observer Bindings/Extra AND store Note without clobbering.
	if snapB, ok := mgr.Get(kB); !ok || snapB.LastArchive == nil || len(snapB.LastArchive.Bindings) != 1 || snapB.LastArchive.Extra["fromObserver"] != true || snapB.LastArchive.Note != "store-saved" {
		t.Fatalf("observer+store ArchiveRecord merge clobbered fields: ok=%v snap=%+v", ok, snapB)
	}

	// Mutate nested Extra on beat1 snapshot -> must NOT mutate Manager internal state!
	beat1.PreviousArchive.Extra["nested"].(map[string]any)["version"] = 999
	snapA, _ := mgr.Get(kA)
	if snapA.LastArchive.Extra["nested"].(map[string]any)["version"] != 1 {
		t.Fatalf("Extra deep copy failed: internal state was mutated")
	}

	// Evict alpha AGAIN with beta before Beat 2 arrives!
	if _, err := mgr.Submit(context.Background(), kB, mode.Request{Code: `3`}, host.SubmitOptions{WakePolicy: host.WakeDirect}); err != nil {
		t.Fatalf("beta evicts alpha before beat2: %v", err)
	}

	// Beat 2 on alpha MUST execute directly AND preserve original PreviousArchive bindings (not empty-VM eviction)!
	beat2, err := mgr.Submit(context.Background(), kA, mode.Request{Code: `42`}, host.SubmitOptions{WakePolicy: host.WakeTwoBeat})
	if err != nil || !beat2.CodeExecuted || beat2.Result.Value != int64(42) {
		t.Fatalf("beat2 looped or failed after intermediate eviction: res=%+v err=%v", beat2, err)
	}
	if beat2.PreviousArchive == nil || len(beat2.PreviousArchive.Bindings) != 2 || !strings.Contains(beat2.Notice, "watcher (closure)") {
		t.Fatalf("beat2 lost original PreviousArchive context after intermediate eviction: %+v", beat2)
	}

	// Verify (nil, nil) from VMFactory returns an error cleanly and never panics in RunEphemeral or leaks slots.
	nilMgr, err := host.NewManager(host.Config{
		MaxHotVMs: 1,
		VMFactory: func(context.Context, host.VMSpec) (host.VM, error) {
			return nil, nil
		},
	})
	if err != nil {
		t.Fatalf("NewManager(nil factory): %v", err)
	}
	defer nilMgr.Close()

	if _, err := nilMgr.Acquire(context.Background(), host.SessionKey{Name: "x"}, host.AcquireOptions{}); err == nil {
		t.Fatalf("expected error from (nil,nil) VMFactory on Acquire")
	}
	if _, err := nilMgr.RunEphemeral(context.Background(), mode.Request{Code: "1"}, host.EphemeralOptions{}); err == nil {
		t.Fatalf("expected error from (nil,nil) VMFactory on RunEphemeral")
	}
	if st := nilMgr.Stats(); st.HotVMs != 0 || st.LogicalSessions != 0 {
		t.Fatalf("nil VMFactory leaked slot/session: %+v", st)
	}
}
