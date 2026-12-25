package verify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/mode"
	"github.com/klarkxy/doro/verify/evidence"
)

type hFakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newHFakeClock(start time.Time) *hFakeClock {
	return &hFakeClock{now: start}
}

func (c *hFakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *hFakeClock) Advance(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	return c.now
}

func hRecordEvidence(t *testing.T, id, expected string, actualFn func() string, sessionIDFn func() string, vmGenFn func() int, sideEffectsFn func() []string) {
	t.Helper()
	t.Cleanup(func() {
		st := evidence.StatusPass
		if t.Failed() {
			st = evidence.StatusFail
		}
		var sid string
		if sessionIDFn != nil {
			sid = sessionIDFn()
		}
		var vmGen int
		if vmGenFn != nil {
			vmGen = vmGenFn()
		}
		var sideEffects []string
		if sideEffectsFn != nil {
			sideEffects = sideEffectsFn()
		}
		evidence.Default().Record(evidence.Record{
			ID:           id,
			Layer:        evidence.LayerL0,
			Status:       st,
			Env:          evidence.EnvSnapshot{Entry: "host"},
			SessionID:    sid,
			VMGeneration: vmGen,
			SideEffects:  sideEffects,
			Expected:     expected,
			Actual:       actualFn(),
			ReproCommand: fmt.Sprintf("go test -race -count=1 ./verify -run '^TestVerify_%s$'", id),
		})
	})
}

func hWaitCh(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}

// TestVerify_H01 verifies 24 concurrent named sessions running in parallel with zero pool/name errors.
func TestVerify_H01(t *testing.T) {
	var actual string
	hRecordEvidence(t, "H01",
		"24 concurrent named sessions run in parallel with stable SessionIDs, isolated state, and zero pool/name errors",
		func() string { return actual }, nil, nil, nil,
	)

	mgr, err := host.NewManager(host.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	const numSessions = 24
	const rounds = 3
	var wg sync.WaitGroup
	errs := make(chan error, numSessions)

	for i := range numSessions {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			key := host.SessionKey{
				Namespace: fmt.Sprintf("ns-%d", idx%3),
				Name:      fmt.Sprintf("worker-%02d", idx),
			}
			r0, err := mgr.Submit(context.Background(), key, mode.Request{
				Code: fmt.Sprintf("let count = %d; count", idx*10),
			}, host.SubmitOptions{Participant: "verify"})
			if err != nil {
				errs <- fmt.Errorf("%s init: %w", key, err)
				return
			}
			origID := r0.SessionID
			for r := 1; r <= rounds; r++ {
				res, err := mgr.Submit(context.Background(), key, mode.Request{
					Code: `count += 1; count`,
				}, host.SubmitOptions{Participant: "verify"})
				if err != nil {
					errs <- fmt.Errorf("%s round %d: %w", key, r, err)
					return
				}
				if res.SessionID != origID {
					errs <- fmt.Errorf("%s session ID changed: %q -> %q", key, origID, res.SessionID)
					return
				}
				want := int64(idx*10 + r)
				if res.Result.Value != want {
					errs <- fmt.Errorf("%s round %d value=%#v, want %d", key, r, res.Result.Value, want)
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		actual = err.Error()
		t.Fatal(err)
	}

	st := mgr.Stats()
	if st.LogicalSessions != numSessions || st.HotVMs != numSessions || st.TotalPoolBusyErrors != 0 {
		actual = fmt.Sprintf("unexpected stats: %+v", st)
		t.Fatalf("stats mismatch: %+v", st)
	}
	actual = fmt.Sprintf("24 concurrent sessions x %d rounds completed; LogicalSessions=%d HotVMs=%d PoolBusyErrors=0", rounds, st.LogicalSessions, st.HotVMs)
}

// TestVerify_H02 verifies 22 logical sessions over MaxHotVMs=6 hot pool with LRU demotion
// preserving logical identity & history.
func TestVerify_H02(t *testing.T) {
	var actual string
	hRecordEvidence(t, "H02",
		"22 logical sessions share MaxHotVMs=6 via LRU demotion while preserving logical SessionID and turn history",
		func() string { return actual }, nil, nil, nil,
	)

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
			key := host.SessionKey{Namespace: "lru-pool", Name: name}
			res, err := mgr.Submit(context.Background(), key, mode.Request{
				Code: fmt.Sprintf("(%d + %d)", i, round),
			}, host.SubmitOptions{
				WakePolicy: host.WakeDirect,
				CWD:        "/work/" + name,
			})
			if err != nil {
				actual = fmt.Sprintf("round %d %s error: %v", round, name, err)
				t.Fatalf("round %d %s: %v", round, name, err)
			}
			if round == 0 {
				ids[name] = res.SessionID
			} else {
				if res.SessionID != ids[name] || res.Turn != 2 {
					actual = fmt.Sprintf("%s identity/turn mismatch: id=%q vs %q turn=%d", name, res.SessionID, ids[name], res.Turn)
					t.Fatalf("%s mismatch: res=%+v wantID=%q", name, res, ids[name])
				}
				snap, ok := mgr.Get(key)
				if !ok || len(snap.History) != 2 {
					actual = fmt.Sprintf("%s history len=%d, want 2", name, len(snap.History))
					t.Fatalf("%s history mismatch: ok=%v len=%d", name, ok, len(snap.History))
				}
			}
		}
	}

	st := mgr.Stats()
	if st.LogicalSessions != totalSessions || st.HotVMs > 6 || st.ArchivedSessions != totalSessions-st.HotVMs || st.TotalLRUDemotions == 0 {
		actual = fmt.Sprintf("pool stats mismatch: %+v", st)
		t.Fatalf("pool stats mismatch: %+v", st)
	}

	actual = fmt.Sprintf("LogicalSessions=%d HotVMs=%d(<=6) Archived=%d LRUDemotions=%d; all 22 IDs & 2-turn histories preserved",
		st.LogicalSessions, st.HotVMs, st.ArchivedSessions, st.TotalLRUDemotions)
}

// TestVerify_H03 verifies same session name in different namespaces/workspaces is strictly isolated
// in memory and on disk.
func TestVerify_H03(t *testing.T) {
	var actual string
	hRecordEvidence(t, "H03",
		"Same session name in different workspace namespaces is isolated in memory and on disk across restarts",
		func() string { return actual }, nil, nil, nil,
	)

	archiveDir := t.TempDir()
	wsA := filepath.Join(t.TempDir(), "alpha")
	wsB := filepath.Join(t.TempDir(), "beta")
	nsA1 := host.NamespaceForWorkspaces(wsA, "/shared/common")
	nsA2 := host.NamespaceForWorkspaces("/shared/common", wsA, wsA)
	nsB := host.NamespaceForWorkspaces(wsB)
	if nsA1 == "" || nsA1 != nsA2 || nsA1 == nsB {
		t.Fatalf("NamespaceForWorkspaces invalid: nsA1=%q nsA2=%q nsB=%q", nsA1, nsA2, nsB)
	}

	keyA := host.SessionKey{Namespace: nsA1, Name: "main"}
	keyB := host.SessionKey{Namespace: nsB, Name: "main"}

	newMgr := func() *host.Manager {
		cfg := host.DefaultFileArchiveStoreConfig()
		cfg.Dir = archiveDir
		store, err := host.NewFileArchiveStore(cfg)
		if err != nil {
			t.Fatalf("NewFileArchiveStore: %v", err)
		}
		mgr, err := host.NewManager(host.Config{
			MaxHotVMs:     8,
			DisableReaper: true,
			ArchiveStore:  store,
		})
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		return mgr
	}

	ctx := context.Background()
	mgr1 := newMgr()
	rA1, err := mgr1.Submit(ctx, keyA, mode.Request{Code: `const who = "ALPHA"; who`}, host.SubmitOptions{
		CWD: "/repo/alpha",
		Env: map[string]string{"TAG": "A"},
	})
	if err != nil {
		t.Fatalf("submit A: %v", err)
	}
	rB1, err := mgr1.Submit(ctx, keyB, mode.Request{Code: `const who = "BETA"; who`}, host.SubmitOptions{
		CWD: "/repo/beta",
		Env: map[string]string{"TAG": "B"},
	})
	if err != nil {
		t.Fatalf("submit B: %v", err)
	}
	if rA1.SessionID == rB1.SessionID {
		t.Fatalf("distinct namespaces collided on SessionID %q", rA1.SessionID)
	}

	// Verify in-memory isolation.
	rA2, err := mgr1.Submit(ctx, keyA, mode.Request{Code: `who`}, host.SubmitOptions{})
	if err != nil || rA2.Result.Value != "ALPHA" {
		t.Fatalf("in-memory leak on A: res=%+v err=%v", rA2, err)
	}
	rB2, err := mgr1.Submit(ctx, keyB, mode.Request{Code: `who`}, host.SubmitOptions{})
	if err != nil || rB2.Result.Value != "BETA" {
		t.Fatalf("in-memory leak on B: res=%+v err=%v", rB2, err)
	}

	if err := mgr1.Close(); err != nil {
		t.Fatalf("mgr1.Close: %v", err)
	}

	// Verify 2 separate archive files on disk under distinct namespace dirs.
	var files []string
	_ = filepath.WalkDir(archiveDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr == nil && !d.IsDir() {
			files = append(files, path)
		}
		return nil
	})
	if len(files) != 2 {
		actual = fmt.Sprintf("expected 2 distinct archive files, got %d", len(files))
		t.Fatalf("archive file count = %d, want 2", len(files))
	}

	// Restart fresh manager and verify disk isolation.
	mgr2 := newMgr()
	defer mgr2.Close()

	wA, err := mgr2.Acquire(ctx, keyA, host.AcquireOptions{})
	if err != nil || wA.Session.SessionID != rA1.SessionID || wA.Session.CWD != "/repo/alpha" || wA.Session.Env["TAG"] != "A" {
		t.Fatalf("restarted A mismatch: %+v err=%v", wA, err)
	}
	wB, err := mgr2.Acquire(ctx, keyB, host.AcquireOptions{})
	if err != nil || wB.Session.SessionID != rB1.SessionID || wB.Session.CWD != "/repo/beta" || wB.Session.Env["TAG"] != "B" {
		t.Fatalf("restarted B mismatch: %+v err=%v", wB, err)
	}

	actual = fmt.Sprintf("memory & disk isolated across %q vs %q (2 distinct archive files, distinct SessionIDs/CWD/Env)", nsA1, nsB)
}

// TestVerify_H04 verifies deterministic controllable clock IdleTTL demotes idle session,
// residual setInterval does NOT extend TTL, and busy session is NEVER evicted.
func TestVerify_H04(t *testing.T) {
	var actual string
	hRecordEvidence(t, "H04",
		"IdleTTL with fake clock demotes idle session despite active setInterval; busy session is never evicted and anchors LastActiveAt to completion",
		func() string { return actual }, nil, nil, nil,
	)

	clk := newHFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
	ticksReached := make(chan struct{})
	var ticksOnce sync.Once
	var bgTicks atomic.Int32

	busyStarted := make(chan struct{})
	busyRelease := make(chan struct{})

	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("probe", map[string]any{
		"tick": mode.NewSyncFunc("probe.tick", func(context.Context, []any) (any, error) {
			n := bgTicks.Add(1)
			if n >= 3 {
				ticksOnce.Do(func() { close(ticksReached) })
			}
			return n, nil
		}),
		"block": mode.NewFunc("probe.block", func(ctx context.Context, _ []any) (any, error) {
			close(busyStarted)
			select {
			case <-busyRelease:
				return "busy-done", nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	mgr, err := host.NewManager(host.Config{
		MaxHotVMs:     8,
		IdleTTL:       30 * time.Minute,
		DisableReaper: true,
		Clock:         clk.Now,
		ModeOptions:   mode.Options{Modules: reg},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	idleKey := host.SessionKey{Name: "idle-interval"}
	busyKey := host.SessionKey{Name: "busy-foreground"}
	ctx := context.Background()

	if _, err := mgr.Submit(ctx, idleKey, mode.Request{
		Code: `const p = require("probe"); setInterval(() => p.tick(), 10); "armed"`,
	}, host.SubmitOptions{}); err != nil {
		t.Fatalf("arm interval: %v", err)
	}
	hWaitCh(t, ticksReached, "3 background setInterval ticks")

	busyDone := make(chan error, 1)
	go func() {
		_, e := mgr.Submit(ctx, busyKey, mode.Request{Code: `await require("probe").block()`}, host.SubmitOptions{})
		busyDone <- e
	}()
	hWaitCh(t, busyStarted, "busyKey foreground turn")

	// Advance 20m (< 30m): read-only queries + active setInterval -> 0 demotions.
	clk.Advance(20 * time.Minute)
	_, _ = mgr.Get(idleKey)
	_ = mgr.List()
	_ = mgr.Stats()
	if n := mgr.SweepIdle(ctx); n != 0 {
		t.Fatalf("SweepIdle at 20m demoted %d, want 0", n)
	}

	// Advance +15m (35m >= 30m): idleKey demotes despite setInterval; busyKey MUST stay Hot & Busy.
	clk.Advance(15 * time.Minute)
	if n := mgr.SweepIdle(ctx); n != 1 {
		t.Fatalf("SweepIdle at 35m demoted %d, want 1", n)
	}
	snapIdle, ok := mgr.Get(idleKey)
	if !ok || snapIdle.State != host.StateArchived || snapIdle.LastArchive == nil || snapIdle.LastArchive.Reason != host.ArchiveReasonIdleTTL {
		t.Fatalf("idleKey not archived via idle_ttl: ok=%v snap=%+v", ok, snapIdle)
	}
	snapBusy, ok := mgr.Get(busyKey)
	if !ok || snapBusy.State != host.StateHot || !snapBusy.Busy {
		t.Fatalf("busyKey disturbed by SweepIdle: ok=%v snap=%+v", ok, snapBusy)
	}

	// Finish busyKey at t=35m: LastActiveAt anchors to t=35m -> immediate sweep demotes 0; +30m demotes 1.
	close(busyRelease)
	if err := <-busyDone; err != nil {
		t.Fatalf("busyKey submit: %v", err)
	}
	if n := mgr.SweepIdle(ctx); n != 0 {
		t.Fatalf("busyKey demoted immediately after finish: %d", n)
	}
	clk.Advance(30 * time.Minute)
	if n := mgr.SweepIdle(ctx); n != 1 {
		t.Fatalf("busyKey not demoted 30m after completion: %d", n)
	}

	actual = fmt.Sprintf("idleKey demoted at 35m despite %d setInterval ticks; busyKey protected while busy, anchored to completion, demoted at +30m", bgTicks.Load())
}

// TestVerify_H05 verifies all MaxHotVMs slots busy returns retryable ErrPoolBusy
// without killing running VMs, and recovers once a slot finishes.
func TestVerify_H05(t *testing.T) {
	var actual string
	hRecordEvidence(t, "H05",
		"When all MaxHotVMs slots are busy, new submit returns retryable ErrPoolBusy without killing active VMs and succeeds on retry after one completes",
		func() string { return actual }, nil, nil, nil,
	)

	s1Started, s1Release := make(chan struct{}), make(chan struct{})
	s2Started, s2Release := make(chan struct{}), make(chan struct{})
	reg := mode.NewStaticRegistry(nil)
	_ = reg.RegisterNative("gate", map[string]any{
		"wait": mode.NewFunc("gate.wait", func(ctx context.Context, args []any) (any, error) {
			switch args[0] {
			case "s1":
				close(s1Started)
				select {
				case <-s1Release:
					return "s1-ok", nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			case "s2":
				close(s2Started)
				select {
				case <-s2Release:
					return "s2-ok", nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			default:
				return nil, fmt.Errorf("unknown gate %v", args[0])
			}
		}),
	})

	mgr, err := host.NewManager(host.Config{
		MaxHotVMs:     2,
		IdleTTL:       0,
		DisableReaper: true,
		ModeOptions:   mode.Options{Modules: reg},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	k1, k2, k3 := host.SessionKey{Name: "s1"}, host.SessionKey{Name: "s2"}, host.SessionKey{Name: "s3"}
	type out struct {
		res host.SubmitResult
		err error
	}
	s1Done, s2Done := make(chan out, 1), make(chan out, 1)
	go func() {
		r, e := mgr.Submit(context.Background(), k1, mode.Request{Code: `await require("gate").wait("s1")`}, host.SubmitOptions{})
		s1Done <- out{r, e}
	}()
	go func() {
		r, e := mgr.Submit(context.Background(), k2, mode.Request{Code: `await require("gate").wait("s2")`}, host.SubmitOptions{})
		s2Done <- out{r, e}
	}()
	hWaitCh(t, s1Started, "s1 started")
	hWaitCh(t, s2Started, "s2 started")

	// Pool 2/2 busy -> s3 returns structured retryable ErrPoolBusy and creates no ghost session.
	_, err = mgr.Submit(context.Background(), k3, mode.Request{Code: `42`}, host.SubmitOptions{})
	var pbe *host.PoolBusyError
	if !errors.Is(err, host.ErrPoolBusy) || !errors.As(err, &pbe) || !pbe.Retryable() || pbe.MaxHotVMs != 2 || pbe.BusyVMs != 2 {
		actual = fmt.Sprintf("expected retryable PoolBusyError(2/2), got %v", err)
		t.Fatalf("expected retryable PoolBusyError(2/2), got %#v", err)
	}
	if _, exists := mgr.Get(k3); exists {
		t.Fatalf("failed s3 left ghost session in registry")
	}

	// Release s1 -> completes cleanly; retry s3 succeeds while s2 is still busy.
	close(s1Release)
	o1 := <-s1Done
	if o1.err != nil || o1.res.Result.Value != "s1-ok" {
		t.Fatalf("s1 failed: %+v", o1)
	}
	r3, err := mgr.Submit(context.Background(), k3, mode.Request{Code: `42`}, host.SubmitOptions{})
	if err != nil || r3.Result.Value != int64(42) {
		t.Fatalf("s3 retry failed: res=%+v err=%v", r3, err)
	}

	// Release s2 -> completes cleanly (was never killed!).
	close(s2Release)
	o2 := <-s2Done
	if o2.err != nil || o2.res.Result.Value != "s2-ok" {
		t.Fatalf("s2 failed: %+v", o2)
	}

	actual = "ErrPoolBusy(2/2, retryable=true) returned without ghost entry; s1 and s2 completed intact; s3 succeeded on retry"
}

// TestVerify_H06 verifies cold archive manifest, metadata, cwd/env with synthetic sensitive keys stripped,
// binding summaries, snapshots & per-variable / per-session thresholds.
func TestVerify_H06(t *testing.T) {
	var (
		actual      string
		sid         string
		sideEffects []string
	)
	hRecordEvidence(t, "H06",
		"Cold archive persists manifest/metadata/cwd/safe-env, strips synthetic sensitive env keys, and extracts binding summaries & bounded snapshots",
		func() string { return actual },
		func() string { return sid },
		nil,
		func() []string { return sideEffects },
	)

	archiveDir := t.TempDir()
	clk := newHFakeClock(time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC))

	storeCfg := host.DefaultFileArchiveStoreConfig()
	storeCfg.Dir = archiveDir
	storeCfg.Clock = clk.Now
	storeCfg.ExtraSecretKeys = []string{"CORP_CUSTOM_SIGNING"}
	storeCfg.SnapshotPolicy = host.SnapshotPolicy{
		MaxVarBytes:     64,
		MaxSessionBytes: 128,
	}
	store, err := host.NewFileArchiveStore(storeCfg)
	if err != nil {
		t.Fatalf("NewFileArchiveStore: %v", err)
	}

	mgr, err := host.NewManager(host.Config{
		MaxHotVMs:     4,
		DisableReaper: true,
		Clock:         clk.Now,
		ArchiveStore:  store,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	// Synthetic fake values ONLY (never real credentials).
	synthSecrets := []string{
		"doro-synth-secret-api-01",
		"doro-synth-secret-gh-02",
		"doro-synth-secret-db-03",
		"doro-synth-secret-corp-04",
	}
	key := host.SessionKey{Namespace: "manifest-ns", Name: "audit"}
	ctx := context.Background()

	r1, err := mgr.Submit(ctx, key, mode.Request{
		Code: `
			const smallConst = { ok: true };
			let smallNum = 42;
			const oversizedStr = "X".repeat(120);
			const fnClosure = () => smallNum;
			const pendingProm = new Promise(() => {});
			smallNum
		`,
	}, host.SubmitOptions{
		Participant: "verify",
		CWD:         "/workspace/manifest",
		Env: map[string]string{
			"APP_ENV":                "staging",
			"GIT_AUTHOR_NAME":        "Test Author",
			"TOKENIZERS_PARALLELISM": "false",
			"DORO_API_KEY":           synthSecrets[0],
			"GITHUB_TOKEN":           synthSecrets[1],
			"DATABASE_URL":           "postgres://u:" + synthSecrets[2] + "@localhost/db",
			"CORP_CUSTOM_SIGNING":    synthSecrets[3],
		},
	})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	sid = r1.SessionID

	archSnap, err := mgr.Archive(ctx, key, host.ArchiveReasonManual)
	if err != nil || archSnap.LastArchive == nil {
		t.Fatalf("Archive: snap=%+v err=%v", archSnap, err)
	}

	wantFiltered := []string{"CORP_CUSTOM_SIGNING", "DATABASE_URL", "DORO_API_KEY", "GITHUB_TOKEN"}
	if !reflect.DeepEqual(archSnap.LastArchive.FilteredEnvKeys, wantFiltered) {
		t.Fatalf("FilteredEnvKeys = %v, want %v", archSnap.LastArchive.FilteredEnvKeys, wantFiltered)
	}

	// Inspect actual JSON file on disk: verify metadata & ZERO leaked synthetic secret values.
	var fileCount int
	err = filepath.WalkDir(archiveDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		fileCount++
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		text := string(raw)
		for _, sec := range synthSecrets {
			if strings.Contains(text, sec) {
				t.Errorf("synthetic secret %q leaked into archive file!", sec)
			}
		}
		var envCheck map[string]any
		if err := json.Unmarshal(raw, &envCheck); err != nil {
			t.Errorf("archive file is not valid JSON: %v", err)
		}
		return nil
	})
	if err != nil || fileCount != 1 {
		t.Fatalf("archive walk: count=%d err=%v", fileCount, err)
	}
	sideEffects = append(sideEffects, "wrote 1 sanitized cold archive JSON file to temp dir")

	// Load back and inspect persisted bindings & snapshots & non-secret env.
	loaded, err := store.Load(ctx, key)
	if err != nil || loaded == nil {
		t.Fatalf("store.Load: %+v err=%v", loaded, err)
	}
	if loaded.CWD != "/workspace/manifest" || loaded.Env["APP_ENV"] != "staging" ||
		loaded.Env["GIT_AUTHOR_NAME"] != "Test Author" || loaded.Env["TOKENIZERS_PARALLELISM"] != "false" || len(loaded.Env) != 3 {
		t.Fatalf("persisted CWD/Env mismatch: cwd=%q env=%+v", loaded.CWD, loaded.Env)
	}
	byName := make(map[string]host.BindingSummary, len(loaded.Archive.Bindings))
	for _, b := range loaded.Archive.Bindings {
		byName[b.Name] = b
	}
	if !byName["smallConst"].Restorable || !byName["smallConst"].IsConst || !byName["smallNum"].Restorable {
		t.Fatalf("expected smallConst/smallNum restorable: %+v", byName)
	}
	if byName["oversizedStr"].Restorable || byName["fnClosure"].Restorable || byName["pendingProm"].Restorable {
		t.Fatalf("expected oversized/closure/promise non-restorable: %+v", byName)
	}

	// Verify per-session threshold directly via ExtractBindingsAndSnapshots.
	_, snaps := host.ExtractBindingsAndSnapshots([]host.SlotEntry{
		{Name: "s1", Type: "String", Serializable: true, ValueJSON: json.RawMessage(`"` + strings.Repeat("a", 20) + `"`)},
		{Name: "s2", Type: "String", Serializable: true, ValueJSON: json.RawMessage(`"` + strings.Repeat("b", 20) + `"`)},
	}, host.SnapshotPolicy{MaxVarBytes: 32, MaxSessionBytes: 30})
	if len(snaps) != 1 {
		t.Fatalf("per-session threshold not enforced: snaps=%v", snaps)
	}

	actual = fmt.Sprintf("1 archive file written; 4 synthetic sensitive keys stripped with 0 leaks; 3 safe env keys kept; %d bindings classified; var & session thresholds enforced",
		len(loaded.Archive.Bindings))
}

// TestVerify_H07 verifies two-beat wake Beat 1 on archived session returns session_archived
// with ZERO code execution / zero side effects (proven via external Go atomic counter + file ledger).
func TestVerify_H07(t *testing.T) {
	var (
		actual      string
		sid         string
		vmGen       int
		sideEffects []string
	)
	hRecordEvidence(t, "H07",
		"WakeTwoBeat Beat 1 on archived session returns StatusSessionArchived with CodeExecuted=false and ZERO external side effects (atomic counter & file ledger unchanged)",
		func() string { return actual },
		func() string { return sid },
		func() int { return vmGen },
		func() []string { return sideEffects },
	)

	ledgerPath := filepath.Join(t.TempDir(), "external_ledger.log")
	var externalCounter atomic.Int32

	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("ledger", map[string]any{
		"append": mode.NewSyncFunc("ledger.append", func(_ context.Context, args []any) (any, error) {
			n := externalCounter.Add(1)
			f, err := os.OpenFile(ledgerPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				return nil, err
			}
			_, werr := fmt.Fprintf(f, "%d:%s\n", n, fmt.Sprint(args[0]))
			cerr := f.Close()
			if werr != nil {
				return nil, werr
			}
			return n, cerr
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	mgr, err := host.NewManager(host.Config{
		MaxHotVMs:     4,
		DisableReaper: true,
		ModeOptions:   mode.Options{Modules: reg},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	key := host.SessionKey{Namespace: "twobeat", Name: "strict"}
	ctx := context.Background()

	// Turn 1: writes entry #1 to external ledger.
	r1, err := mgr.Submit(ctx, key, mode.Request{
		Code: `const x = 1; require("ledger").append("turn1")`,
	}, host.SubmitOptions{WakePolicy: host.WakeTwoBeat, Participant: "mcp"})
	if err != nil || r1.Result.Value != int64(1) || externalCounter.Load() != 1 {
		t.Fatalf("turn 1: res=%+v err=%v counter=%d", r1, err, externalCounter.Load())
	}
	sid = r1.SessionID

	if _, err := mgr.Archive(ctx, key, host.ArchiveReasonManual); err != nil {
		t.Fatalf("Archive: %v", err)
	}

	// Beat 1: attempts to mutate external atomic counter + file ledger AND throw.
	beat1, err := mgr.Submit(ctx, key, mode.Request{
		Code: `require("ledger").append("BEAT1_MUST_NOT_RUN"); throw new Error("must-not-run")`,
	}, host.SubmitOptions{WakePolicy: host.WakeTwoBeat, Participant: "mcp"})
	if err != nil {
		t.Fatalf("beat1 returned error: %v", err)
	}
	vmGen = beat1.VMGeneration

	if beat1.CodeExecuted ||
		!beat1.WokeFromArchive ||
		beat1.Result.Status != host.StatusSessionArchived ||
		beat1.SessionID != sid ||
		beat1.VMGeneration != 2 ||
		beat1.Turn != 1 {
		actual = fmt.Sprintf("beat1 contract mismatch: %+v", beat1)
		t.Fatalf("beat1 mismatch: %+v", beat1)
	}

	// External proof outside VM: counter is STILL 1, file ledger has ONLY turn1!
	if externalCounter.Load() != 1 {
		actual = fmt.Sprintf("Beat 1 executed side effects! counter=%d", externalCounter.Load())
		t.Fatalf("Beat 1 executed side effects! counter=%d", externalCounter.Load())
	}
	ledgerData, err := os.ReadFile(ledgerPath)
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	if strings.TrimSpace(string(ledgerData)) != "1:turn1" {
		actual = fmt.Sprintf("external file ledger mutated during Beat 1: %q", string(ledgerData))
		t.Fatalf("external ledger mutated: %q", string(ledgerData))
	}

	sideEffects = append(sideEffects, "externalCounter remained 1; file ledger stayed '1:turn1' across Beat 1")
	actual = fmt.Sprintf("status=%s, CodeExecuted=false, WokeFromArchive=true, vm_generation=%d, externalCounter=1, fileLedger='1:turn1'",
		beat1.Result.Status, beat1.VMGeneration)
}

// TestVerify_H08 verifies Beat 2 executes on same session_id with vm_generation+1, continuing turn index &
// session.history(); session.archive() is read-only; session.restore() restores serializable bindings &
// reports non-restorable items (closures/promises/oversized).
func TestVerify_H08(t *testing.T) {
	var (
		actual string
		sid    string
		vmGen  int
	)
	hRecordEvidence(t, "H08",
		"Beat 2 runs on same session_id with vm_generation+1 continuing turn/history; session.archive() is read-only; session.restore() restores serializable bindings (preserving const) and reports skipped closures/promises/oversized",
		func() string { return actual },
		func() string { return sid },
		func() int { return vmGen },
		nil,
	)

	archiveDir := t.TempDir()
	storeCfg := host.DefaultFileArchiveStoreConfig()
	storeCfg.Dir = archiveDir
	storeCfg.SnapshotPolicy = host.SnapshotPolicy{
		MaxVarBytes:     64,
		MaxSessionBytes: 256,
	}
	store, err := host.NewFileArchiveStore(storeCfg)
	if err != nil {
		t.Fatalf("NewFileArchiveStore: %v", err)
	}

	var mgr *host.Manager
	mgr, err = host.NewManager(host.Config{
		MaxHotVMs:     4,
		DisableReaper: true,
		ArchiveStore:  store,
		VMFactory: host.ModeVMFactoryWithBuilder(func(_ context.Context, spec host.VMSpec) (mode.Options, func() error, error) {
			reg := mode.NewStaticRegistry(nil)
			if !spec.Ephemeral && mgr != nil {
				if err := reg.RegisterNative("session", host.SessionModuleExports(mgr, spec.Key)); err != nil {
					return mode.Options{}, nil, err
				}
			}
			return mode.Options{Modules: reg}, nil, nil
		}),
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	key := host.SessionKey{Namespace: "beat2-ns", Name: "work"}
	ctx := context.Background()

	// Turn 1 & Turn 2.
	r1, err := mgr.Submit(ctx, key, mode.Request{
		Code: `
			const cfg = { env: "prod" };
			let count = 7;
			const fnClosure = () => count;
			const pendingP = new Promise(() => {});
			const hugeStr = "Z".repeat(120);
			count
		`,
	}, host.SubmitOptions{WakePolicy: host.WakeTwoBeat, Participant: "mcp"})
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	sid = r1.SessionID
	if _, err := mgr.Submit(ctx, key, mode.Request{Code: `count + 1`}, host.SubmitOptions{WakePolicy: host.WakeTwoBeat, Participant: "mcp"}); err != nil {
		t.Fatalf("turn 2: %v", err)
	}

	if _, err := mgr.Archive(ctx, key, host.ArchiveReasonManual); err != nil {
		t.Fatalf("Archive: %v", err)
	}

	// Beat 1 intercepts.
	b1, err := mgr.Submit(ctx, key, mode.Request{Code: `1`}, host.SubmitOptions{WakePolicy: host.WakeTwoBeat, Participant: "mcp"})
	if err != nil || b1.CodeExecuted || b1.Result.Status != host.StatusSessionArchived || b1.VMGeneration != 2 {
		t.Fatalf("beat1: res=%+v err=%v", b1, err)
	}

	// Beat 2: verify session.archive() is read-only (does NOT auto-restore cfg/count), then session.restore() restores cfg (const) & count (let) and skips fnClosure/pendingP/hugeStr.
	b2, err := mgr.Submit(ctx, key, mode.Request{
		Code: `
			const sess = require("session");
			const arch = await sess.archive();
			const cfgTypeBeforeRestore = typeof cfg;
			const countTypeBeforeRestore = typeof count;
			const rep = await sess.restore();
			let cfgConstProtected = false;
			try { cfg = { env: "mutated" }; } catch (e) { cfgConstProtected = e instanceof TypeError; }
			count = 99;
			const hist = await sess.history();
			({
				hasArchive: arch.has_archive,
				cfgTypeBeforeRestore,
				countTypeBeforeRestore,
				restored: rep.restored,
				skipped: rep.skipped,
				cfgEnv: cfg.env,
				cfgConstProtected,
				count,
				histLen: hist.length
			})
		`,
	}, host.SubmitOptions{WakePolicy: host.WakeTwoBeat, Participant: "mcp"})
	if err != nil || !b2.CodeExecuted || b2.SessionID != sid || b2.VMGeneration != 2 || b2.Turn != 3 {
		t.Fatalf("beat2 failed: res=%+v err=%v", b2, err)
	}
	vmGen = b2.VMGeneration

	m := b2.Result.Value.(map[string]any)
	if m["hasArchive"] != true || m["cfgTypeBeforeRestore"] != "undefined" || m["countTypeBeforeRestore"] != "undefined" {
		actual = fmt.Sprintf("session.archive() was not read-only: %#v", m)
		t.Fatalf("session.archive() mutated VM state: %#v", m)
	}
	if m["cfgEnv"] != "prod" || m["cfgConstProtected"] != true || m["count"] != int64(99) || m["histLen"] != int64(2) {
		actual = fmt.Sprintf("restore/history mismatch: %#v", m)
		t.Fatalf("restore/history mismatch: %#v", m)
	}
	skippedNames := make(map[string]string)
	for _, raw := range m["skipped"].([]any) {
		sm := raw.(map[string]any)
		skippedNames[fmt.Sprint(sm["name"])] = fmt.Sprint(sm["reason"])
	}
	for _, wantSkip := range []string{"fnClosure", "pendingP", "hugeStr"} {
		if skippedNames[wantSkip] == "" {
			actual = fmt.Sprintf("expected %q in skipped with reason, got %#v", wantSkip, skippedNames)
			t.Fatalf("missing skipped item %q: %#v", wantSkip, skippedNames)
		}
	}

	actual = fmt.Sprintf("Beat2 Turn=3 vm_gen=2 histLen=2; archive() read-only; restored cfg(const=true)&count; skipped=%v", skippedNames)
}

// TestVerify_H09 verifies real manager shutdown + fresh manager restart reading cold archive
// from disk and resuming the same logical session.
func TestVerify_H09(t *testing.T) {
	var (
		actual string
		sid    string
		vmGen  int
	)
	hRecordEvidence(t, "H09",
		"Manager.Close auto-archives live session to disk; brand-new Manager hydrates from disk archive and resumes same SessionID with preserved CWD/Env/history/snapshots",
		func() string { return actual },
		func() string { return sid },
		func() int { return vmGen },
		nil,
	)

	archiveDir := t.TempDir()
	key := host.SessionKey{Namespace: "restart-ns", Name: "persistent"}
	ctx := context.Background()

	buildMgr := func() *host.Manager {
		cfg := host.DefaultFileArchiveStoreConfig()
		cfg.Dir = archiveDir
		store, err := host.NewFileArchiveStore(cfg)
		if err != nil {
			t.Fatalf("NewFileArchiveStore: %v", err)
		}
		var mgr *host.Manager
		mgr, err = host.NewManager(host.Config{
			MaxHotVMs:     4,
			DisableReaper: true,
			ArchiveStore:  store,
			VMFactory: host.ModeVMFactoryWithBuilder(func(_ context.Context, spec host.VMSpec) (mode.Options, func() error, error) {
				reg := mode.NewStaticRegistry(nil)
				if !spec.Ephemeral && mgr != nil {
					if err := reg.RegisterNative("session", host.SessionModuleExports(mgr, spec.Key)); err != nil {
						return mode.Options{}, nil, err
					}
				}
				return mode.Options{Modules: reg}, nil, nil
			}),
		})
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		return mgr
	}

	// Process 1: execute 2 turns and shut down gracefully.
	mgr1 := buildMgr()
	r1, err := mgr1.Submit(ctx, key, mode.Request{Code: `const items = [10, 20]; items.length`}, host.SubmitOptions{
		WakePolicy:  host.WakeTwoBeat,
		Participant: "mcp",
		CWD:         "/workspace/restart",
		Env:         map[string]string{"MODE": "prod"},
	})
	if err != nil {
		t.Fatalf("mgr1 turn 1: %v", err)
	}
	sid = r1.SessionID
	if _, err := mgr1.Submit(ctx, key, mode.Request{Code: `items[0] + items[1]`}, host.SubmitOptions{WakePolicy: host.WakeTwoBeat, Participant: "mcp"}); err != nil {
		t.Fatalf("mgr1 turn 2: %v", err)
	}
	if err := mgr1.Close(); err != nil {
		t.Fatalf("mgr1.Close: %v", err)
	}

	// Process 2: brand-new Manager hydrates from disk archive.
	mgr2 := buildMgr()
	defer mgr2.Close()

	b1, err := mgr2.Submit(ctx, key, mode.Request{Code: `throw new Error("no")`}, host.SubmitOptions{WakePolicy: host.WakeTwoBeat, Participant: "mcp"})
	if err != nil || !b1.WokeFromArchive || b1.CodeExecuted || b1.SessionID != sid || b1.VMGeneration != 2 || b1.PreviousArchive == nil || b1.PreviousArchive.Reason != host.ArchiveReasonHostShutdown {
		actual = fmt.Sprintf("post-restart beat1 mismatch: res=%+v err=%v", b1, err)
		t.Fatalf("post-restart beat1: res=%+v err=%v", b1, err)
	}

	snap, ok := mgr2.Get(key)
	if !ok || snap.CWD != "/workspace/restart" || snap.Env["MODE"] != "prod" {
		t.Fatalf("post-restart CWD/Env lost: ok=%v snap=%+v", ok, snap)
	}

	b2, err := mgr2.Submit(ctx, key, mode.Request{
		Code: `const s = require("session"); await s.restore(); const h = await s.history(); ({ sum: items[0] + items[1], histLen: h.length })`,
	}, host.SubmitOptions{WakePolicy: host.WakeTwoBeat, Participant: "mcp"})
	if err != nil || b2.SessionID != sid || b2.VMGeneration != 2 || b2.Turn != 3 {
		t.Fatalf("post-restart beat2: res=%+v err=%v", b2, err)
	}
	vmGen = b2.VMGeneration
	if !reflect.DeepEqual(b2.Result.Value, map[string]any{"sum": int64(30), "histLen": int64(2)}) {
		actual = fmt.Sprintf("post-restart restored value mismatch: %#v", b2.Result.Value)
		t.Fatalf("post-restart beat2 value: %#v", b2.Result.Value)
	}

	actual = fmt.Sprintf("mgr1.Close -> disk archive (reason=host_shutdown) -> mgr2 resumed same SessionID vm_gen=2 Turn=3 sum=30 histLen=2")
}

// TestVerify_H10 verifies CloseSession tombstone on hot and archived sessions
// (closing archived does NOT allocate VM; subsequent same-name submit creates fresh session and does not resurrect old archive).
func TestVerify_H10(t *testing.T) {
	var actual string
	hRecordEvidence(t, "H10",
		"CloseSession removes hot/archived sessions, never allocates a VM to close an archived session, and tombstone prevents resurrecting old archive on concurrent or subsequent submit",
		func() string { return actual }, nil, nil, nil,
	)

	archiveDir := t.TempDir()
	storeCfg := host.DefaultFileArchiveStoreConfig()
	storeCfg.Dir = archiveDir
	baseStore, err := host.NewFileArchiveStore(storeCfg)
	if err != nil {
		t.Fatalf("NewFileArchiveStore: %v", err)
	}

	deleteEntered := make(chan struct{})
	deleteRelease := make(chan struct{})
	var deleteReleaseOnce sync.Once
	releaseDelete := func() { deleteReleaseOnce.Do(func() { close(deleteRelease) }) }
	var interceptDelete atomic.Bool

	wrappedStore := &hHookedArchiveStore{
		inner: baseStore,
		onDelete: func(ctx context.Context, key host.SessionKey) error {
			if interceptDelete.CompareAndSwap(true, false) {
				close(deleteEntered)
				select {
				case <-deleteRelease:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return baseStore.Delete(ctx, key)
		},
	}

	var vmFactoryCalls atomic.Int32
	baseFactory := host.ModeVMFactory(mode.Options{})
	mgr1, err := host.NewManager(host.Config{
		MaxHotVMs:     4,
		DisableReaper: true,
		ArchiveStore:  wrappedStore,
		VMFactory: func(ctx context.Context, spec host.VMSpec) (host.VM, error) {
			vmFactoryCalls.Add(1)
			return baseFactory(ctx, spec)
		},
	})
	if err != nil {
		t.Fatalf("NewManager 1: %v", err)
	}
	defer mgr1.Close()
	t.Cleanup(releaseDelete)

	ctx := context.Background()

	// Part A: Hot session + concurrent tombstone during CloseSession Delete.
	hotKey := host.SessionKey{Namespace: "close-ns", Name: "hot-tomb"}
	rHot1, err := mgr1.Submit(ctx, hotKey, mode.Request{Code: `1`}, host.SubmitOptions{})
	if err != nil {
		t.Fatalf("hot submit 1: %v", err)
	}
	if _, err := mgr1.Archive(ctx, hotKey, host.ArchiveReasonManual); err != nil {
		t.Fatalf("hot archive: %v", err)
	}
	if _, err := mgr1.Acquire(ctx, hotKey, host.AcquireOptions{}); err != nil {
		t.Fatalf("hot acquire: %v", err)
	}

	interceptDelete.Store(true)
	closeDone := make(chan error, 1)
	go func() { closeDone <- mgr1.CloseSession(ctx, hotKey) }()
	hWaitCh(t, deleteEntered, "Delete entered")

	concResCh := make(chan host.SubmitResult, 1)
	concErrCh := make(chan error, 1)
	go func() {
		r, e := mgr1.Submit(ctx, hotKey, mode.Request{Code: `2`}, host.SubmitOptions{})
		concResCh <- r
		concErrCh <- e
	}()
	// Release delete after a brief scheduling turn; tombstone holds concurrent submit until deletion completes.
	runtimeYield()
	releaseDelete()
	if err := <-closeDone; err != nil {
		t.Fatalf("CloseSession hot: %v", err)
	}
	if err := <-concErrCh; err != nil {
		t.Fatalf("concurrent submit: %v", err)
	}
	rHot2 := <-concResCh
	if rHot2.SessionID == rHot1.SessionID || rHot2.VMGeneration != 1 || rHot2.WokeFromArchive {
		t.Fatalf("hot tombstone failed, old session resurrected: r1=%+v r2=%+v", rHot1, rHot2)
	}

	// Part B: Closing an in-memory archived session MUST NOT allocate a VM!
	archKey := host.SessionKey{Namespace: "close-ns", Name: "archived-mem"}
	rArch1, err := mgr1.Submit(ctx, archKey, mode.Request{Code: `10`}, host.SubmitOptions{})
	if err != nil {
		t.Fatalf("arch submit: %v", err)
	}
	if _, err := mgr1.Archive(ctx, archKey, host.ArchiveReasonManual); err != nil {
		t.Fatalf("arch archive: %v", err)
	}
	callsBeforeClose := vmFactoryCalls.Load()
	if err := mgr1.CloseSession(ctx, archKey); err != nil {
		t.Fatalf("CloseSession archived: %v", err)
	}
	if vmFactoryCalls.Load() != callsBeforeClose {
		actual = fmt.Sprintf("CloseSession(archived) allocated VM: calls %d -> %d", callsBeforeClose, vmFactoryCalls.Load())
		t.Fatalf("CloseSession(archived) allocated a VM!")
	}
	rArch2, err := mgr1.Submit(ctx, archKey, mode.Request{Code: `20`}, host.SubmitOptions{})
	if err != nil || rArch2.SessionID == rArch1.SessionID || rArch2.WokeFromArchive || rArch2.VMGeneration != 1 {
		t.Fatalf("archived session resurrected after CloseSession: r1=%+v r2=%+v", rArch1, rArch2)
	}

	// Part C: Disk-only archived session on fresh Manager 2: CloseSession does NOT allocate VM and purges disk.
	diskKey := host.SessionKey{Namespace: "close-ns", Name: "disk-only"}
	rDisk1, err := mgr1.Submit(ctx, diskKey, mode.Request{Code: `30`}, host.SubmitOptions{})
	if err != nil {
		t.Fatalf("disk submit: %v", err)
	}
	if err := mgr1.Close(); err != nil {
		t.Fatalf("mgr1.Close: %v", err)
	}

	var mgr2VMCalls atomic.Int32
	mgr2, err := host.NewManager(host.Config{
		MaxHotVMs:     4,
		DisableReaper: true,
		ArchiveStore:  baseStore,
		VMFactory: func(ctx context.Context, spec host.VMSpec) (host.VM, error) {
			mgr2VMCalls.Add(1)
			return baseFactory(ctx, spec)
		},
	})
	if err != nil {
		t.Fatalf("NewManager 2: %v", err)
	}
	defer mgr2.Close()

	if err := mgr2.CloseSession(ctx, diskKey); err != nil {
		t.Fatalf("mgr2.CloseSession(disk-only): %v", err)
	}
	if mgr2VMCalls.Load() != 0 {
		t.Fatalf("CloseSession(disk-only) allocated %d VMs, want 0", mgr2VMCalls.Load())
	}
	if err := mgr2.CloseSession(ctx, diskKey); !errors.Is(err, host.ErrSessionNotFound) {
		t.Fatalf("second CloseSession(disk-only) = %v, want ErrSessionNotFound", err)
	}
	rDisk2, err := mgr2.Submit(ctx, diskKey, mode.Request{Code: `40`}, host.SubmitOptions{})
	if err != nil || rDisk2.SessionID == rDisk1.SessionID || rDisk2.WokeFromArchive || rDisk2.VMGeneration != 1 {
		t.Fatalf("disk-only session resurrected after CloseSession: r1=%+v r2=%+v", rDisk1, rDisk2)
	}

	actual = "hot tombstone prevented concurrent resurrection; CloseSession on memory-archived & disk-only archived allocated 0 VMs and purged archives"
}

func runtimeYield() {
	time.Sleep(15 * time.Millisecond)
}

type hHookedArchiveStore struct {
	inner    host.ArchiveStore
	onDelete func(ctx context.Context, key host.SessionKey) error
}

func (h *hHookedArchiveStore) Save(ctx context.Context, snap host.PersistedSession, vm host.VM) (*host.ArchiveRecord, error) {
	return h.inner.Save(ctx, snap, vm)
}
func (h *hHookedArchiveStore) Load(ctx context.Context, key host.SessionKey) (*host.PersistedSession, error) {
	return h.inner.Load(ctx, key)
}
func (h *hHookedArchiveStore) Delete(ctx context.Context, key host.SessionKey) error {
	if h.onDelete != nil {
		return h.onDelete(ctx, key)
	}
	return h.inner.Delete(ctx, key)
}

// TestVerify_H11 verifies corrupt archive file & expired retention archive self-heal/prune
// without harming healthy sibling sessions or unrelated files.
func TestVerify_H11(t *testing.T) {
	var actual string
	hRecordEvidence(t, "H11",
		"Corrupt archive self-heals on Load and expired archives prune cleanly without affecting healthy sibling sessions or unrelated files",
		func() string { return actual }, nil, nil, nil,
	)

	dir := t.TempDir()
	clk := newHFakeClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))

	// Plant an unrelated directory + JSON file that MUST remain untouched.
	unrelatedDir := filepath.Join(dir, "unrelated_app")
	if err := os.MkdirAll(unrelatedDir, 0o700); err != nil {
		t.Fatalf("mkdir unrelated: %v", err)
	}
	unrelatedFile := filepath.Join(unrelatedDir, "keep.json")
	if err := os.WriteFile(unrelatedFile, []byte(`{"version":1,"session":{"archive":{"archived_at":"2020-01-01T00:00:00Z"}}}`), 0o600); err != nil {
		t.Fatalf("write unrelated: %v", err)
	}

	cfg := host.DefaultFileArchiveStoreConfig()
	cfg.Dir = dir
	cfg.Retention = 7 * 24 * time.Hour
	cfg.AutoPruneInterval = 0
	cfg.Clock = clk.Now
	store, err := host.NewFileArchiveStore(cfg)
	if err != nil {
		t.Fatalf("NewFileArchiveStore: %v", err)
	}

	ctx := context.Background()
	kExpired := host.SessionKey{Namespace: "heal-ns", Name: "expired"}
	kCorrupt := host.SessionKey{Namespace: "heal-ns", Name: "corrupt"}
	kHealthy := host.SessionKey{Namespace: "heal-ns", Name: "healthy"}

	if _, err := store.Save(ctx, host.PersistedSession{
		SessionID: "sess_expired",
		Key:       kExpired,
		Archive:   host.ArchiveRecord{ArchivedAt: clk.Now(), Reason: host.ArchiveReasonIdleTTL, VMGeneration: 1},
	}, nil); err != nil {
		t.Fatalf("save expired: %v", err)
	}
	if _, err := store.Save(ctx, host.PersistedSession{
		SessionID: "sess_corrupt",
		Key:       kCorrupt,
		Archive:   host.ArchiveRecord{ArchivedAt: clk.Now(), Reason: host.ArchiveReasonManual, VMGeneration: 1},
	}, nil); err != nil {
		t.Fatalf("save corrupt: %v", err)
	}

	// Corrupt kCorrupt's file on disk.
	var corruptFile string
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || path == unrelatedFile {
			return nil
		}
		if raw, err := os.ReadFile(path); err == nil && strings.Contains(string(raw), "sess_corrupt") {
			corruptFile = path
		}
		return nil
	})
	if corruptFile == "" {
		t.Fatalf("could not locate corrupt archive file on disk")
	}
	if err := os.WriteFile(corruptFile, []byte("{corrupt-json"), 0o600); err != nil {
		t.Fatalf("corrupt file: %v", err)
	}

	// Day 5: save healthy sibling session.
	clk.Advance(5 * 24 * time.Hour)
	if _, err := store.Save(ctx, host.PersistedSession{
		SessionID: "sess_healthy",
		Key:       kHealthy,
		Archive:   host.ArchiveRecord{ArchivedAt: clk.Now(), Reason: host.ArchiveReasonIdleTTL, VMGeneration: 1},
	}, nil); err != nil {
		t.Fatalf("save healthy: %v", err)
	}

	// Day 8: kExpired is expired (>7d), kHealthy is 3d old (valid!).
	clk.Advance(3 * 24 * time.Hour)

	// 1. Corrupt archive self-heals on Load: returns (nil, nil) and removes corrupt file.
	if got, err := store.Load(ctx, kCorrupt); err != nil || got != nil {
		t.Fatalf("Load(corrupt) = (%+v, %v), want (nil, nil)", got, err)
	}
	if _, err := os.Stat(corruptFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("corrupt archive file not cleaned up: %v", err)
	}

	// 2. PruneExpired removes kExpired while keeping kHealthy and unrelated file.
	pruned, err := store.PruneExpired(ctx)
	if err != nil || pruned != 1 {
		t.Fatalf("PruneExpired = (%d, %v), want (1, nil)", pruned, err)
	}
	if got, err := store.Load(ctx, kExpired); err != nil || got != nil {
		t.Fatalf("expired archive still present: %+v err=%v", got, err)
	}
	gotHealthy, err := store.Load(ctx, kHealthy)
	if err != nil || gotHealthy == nil || gotHealthy.SessionID != "sess_healthy" {
		t.Fatalf("healthy sibling harmed: got=%+v err=%v", gotHealthy, err)
	}
	if _, err := os.Stat(unrelatedFile); err != nil {
		t.Fatalf("unrelated file harmed: %v", err)
	}

	actual = "corrupt archive self-healed & deleted; 1 expired archive pruned; healthy sibling & unrelated file untouched"
}

// TestVerify_H12 verifies session.reset() preserves logical session_id & public history while
// clearing heap and incrementing vm_generation; ALSO explicitly contrasts human WakeDirect vs model WakeTwoBeat.
func TestVerify_H12(t *testing.T) {
	var (
		actual string
		sid    string
		vmGen  int
	)
	hRecordEvidence(t, "H12",
		"session.reset() preserves SessionID & history, clears heap, increments vm_generation; WakeDirect executes immediately on archive wake while WakeTwoBeat intercepts with StatusSessionArchived",
		func() string { return actual },
		func() string { return sid },
		func() int { return vmGen },
		nil,
	)

	var mgr *host.Manager
	var err error
	mgr, err = host.NewManager(host.Config{
		MaxHotVMs:     8,
		DisableReaper: true,
		VMFactory: host.ModeVMFactoryWithBuilder(func(_ context.Context, spec host.VMSpec) (mode.Options, func() error, error) {
			reg := mode.NewStaticRegistry(nil)
			if !spec.Ephemeral && mgr != nil {
				if err := reg.RegisterNative("session", host.SessionModuleExports(mgr, spec.Key)); err != nil {
					return mode.Options{}, nil, err
				}
			}
			return mode.Options{Modules: reg}, nil, nil
		}),
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	ctx := context.Background()

	// Part A: session.reset() preserves SessionID & public history while clearing heap & incrementing VMGeneration.
	resetKey := host.SessionKey{Namespace: "h12", Name: "reset-me"}
	r1, err := mgr.Submit(ctx, resetKey, mode.Request{Code: `const tempSecret = 99; tempSecret`}, host.SubmitOptions{Participant: "user"})
	if err != nil || r1.VMGeneration != 1 {
		t.Fatalf("reset turn 1: res=%+v err=%v", r1, err)
	}
	sid = r1.SessionID

	rReset, err := mgr.Submit(ctx, resetKey, mode.Request{Code: `await require("session").reset()`}, host.SubmitOptions{Participant: "user"})
	if err != nil || rReset.SessionID != sid || rReset.VMGeneration != 2 || rReset.State != host.StateHot {
		t.Fatalf("in-window session.reset(): res=%+v err=%v", rReset, err)
	}
	vmGen = rReset.VMGeneration

	rPost, err := mgr.Submit(ctx, resetKey, mode.Request{
		Code: `const h = await require("session").history(); ({ tempType: typeof tempSecret, histLen: h.length })`,
	}, host.SubmitOptions{Participant: "user"})
	if err != nil || rPost.SessionID != sid || rPost.VMGeneration != 2 {
		t.Fatalf("post-reset turn: res=%+v err=%v", rPost, err)
	}
	if !reflect.DeepEqual(rPost.Result.Value, map[string]any{"tempType": "undefined", "histLen": int64(2)}) {
		actual = fmt.Sprintf("post-reset state mismatch: %#v", rPost.Result.Value)
		t.Fatalf("post-reset state: %#v", rPost.Result.Value)
	}

	// Part B: Explicit contrast between human WakeDirect and model WakeTwoBeat on identical archived sessions.
	humanKey := host.SessionKey{Namespace: "h12", Name: "human-tui"}
	modelKey := host.SessionKey{Namespace: "h12", Name: "model-mcp"}

	if _, err := mgr.Submit(ctx, humanKey, mode.Request{Code: `const a = 1; a`}, host.SubmitOptions{Participant: "user"}); err != nil {
		t.Fatalf("human seed: %v", err)
	}
	if _, err := mgr.Submit(ctx, modelKey, mode.Request{Code: `const a = 1; a`}, host.SubmitOptions{Participant: "mcp"}); err != nil {
		t.Fatalf("model seed: %v", err)
	}
	if _, err := mgr.Archive(ctx, humanKey, host.ArchiveReasonManual); err != nil {
		t.Fatalf("archive human: %v", err)
	}
	if _, err := mgr.Archive(ctx, modelKey, host.ArchiveReasonManual); err != nil {
		t.Fatalf("archive model: %v", err)
	}

	// Human WakeDirect: executes immediately on wake, provides archive notice, increments Turn & VMGeneration.
	rHumanWake, err := mgr.Submit(ctx, humanKey, mode.Request{Code: `21 * 2`}, host.SubmitOptions{
		WakePolicy:  host.WakeDirect,
		Participant: "user",
	})
	if err != nil || !rHumanWake.WokeFromArchive || !rHumanWake.CodeExecuted ||
		rHumanWake.Result.Status != mode.StatusCompleted || rHumanWake.Result.Value != int64(42) ||
		rHumanWake.Notice == "" || rHumanWake.VMGeneration != 2 || rHumanWake.Turn != 2 {
		actual = fmt.Sprintf("WakeDirect mismatch: res=%+v err=%v", rHumanWake, err)
		t.Fatalf("WakeDirect mismatch: res=%+v err=%v", rHumanWake, err)
	}

	// Model WakeTwoBeat: intercepts without executing code, returns StatusSessionArchived, VMGeneration=2, Turn stays 1.
	rModelWake, err := mgr.Submit(ctx, modelKey, mode.Request{Code: `21 * 2`}, host.SubmitOptions{
		WakePolicy:  host.WakeTwoBeat,
		Participant: "mcp",
	})
	if err != nil || !rModelWake.WokeFromArchive || rModelWake.CodeExecuted ||
		rModelWake.Result.Status != host.StatusSessionArchived ||
		rModelWake.Notice == "" || rModelWake.VMGeneration != 2 || rModelWake.Turn != 1 {
		actual = fmt.Sprintf("WakeTwoBeat mismatch: res=%+v err=%v", rModelWake, err)
		t.Fatalf("WakeTwoBeat mismatch: res=%+v err=%v", rModelWake, err)
	}

	actual = "session.reset() kept SessionID & histLen=2, cleared heap, bumped vm_gen=2; WakeDirect executed immediately (val=42, turn=2) vs WakeTwoBeat intercepted (status=session_archived, CodeExecuted=false, turn=1)"
}
