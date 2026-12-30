package host_test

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
)

// slotTestVM wraps a real *mode.Session and implements SlotInspector + SlotRestorer
// to test #91 end-to-end (mirroring the #76 mode.Session slot hook contract).
type slotTestVM struct {
	inner    *mode.Session
	mu       sync.Mutex
	slots    []host.SlotEntry
	restored map[string]json.RawMessage
}

func (v *slotTestVM) ID() string   { return v.inner.ID() }
func (v *slotTestVM) Close() error { return v.inner.Close() }
func (v *slotTestVM) Closed() bool { return v.inner.Closed() }
func (v *slotTestVM) Submit(ctx context.Context, req mode.Request) (mode.Result, error) {
	return v.inner.Submit(ctx, req)
}

func (v *slotTestVM) InspectSlots(ctx context.Context) ([]host.SlotEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]host.SlotEntry(nil), v.slots...), nil
}

func (v *slotTestVM) RestoreSlots(ctx context.Context, values map[string]json.RawMessage) (host.RestoreReport, error) {
	if err := ctx.Err(); err != nil {
		return host.RestoreReport{}, err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.restored == nil {
		v.restored = make(map[string]json.RawMessage, len(values))
	}
	var restored []string
	for k, raw := range values {
		cp := make(json.RawMessage, len(raw))
		copy(cp, raw)
		v.restored[k] = cp
		restored = append(restored, k)
	}
	return host.RestoreReport{Restored: restored}, nil
}

func (v *slotTestVM) restoredKeys() map[string]string {
	v.mu.Lock()
	defer v.mu.Unlock()
	out := make(map[string]string, len(v.restored))
	for k, raw := range v.restored {
		out[k] = string(raw)
	}
	return out
}

func TestFileArchiveStore_PersistenceScopeIsolationSecretFilterAndDisabled(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC))

	// NamespaceForWorkspaces must be deterministic, deduplicated, and order-independent.
	wsA1 := host.NamespaceForWorkspaces("/projects/alpha", "/projects/shared")
	wsA2 := host.NamespaceForWorkspaces("/projects/shared", "/projects/alpha", "/projects/alpha")
	wsB := host.NamespaceForWorkspaces("/projects/beta")
	if wsA1 == "" || wsA1 != wsA2 {
		t.Fatalf("NamespaceForWorkspaces not deterministic: %q vs %q", wsA1, wsA2)
	}
	if wsA1 == wsB {
		t.Fatalf("distinct workspaces collided on namespace %q", wsA1)
	}

	cfg := host.DefaultFileArchiveStoreConfig()
	cfg.Dir = dir
	cfg.Clock = clk.Now
	cfg.ExtraSecretKeys = []string{"CORP_CUSTOM_SIGNING"}
	store, err := host.NewFileArchiveStore(cfg)
	if err != nil {
		t.Fatalf("NewFileArchiveStore: %v", err)
	}

	keyA := host.SessionKey{Namespace: wsA1, Name: "main"}
	keyB := host.SessionKey{Namespace: wsB, Name: "main"}
	weirdKey := host.SessionKey{Namespace: "../../etc", Name: "CON:../escape*?"}

	snapA := host.PersistedSession{
		SessionID:    "sess_alpha_1",
		Key:          keyA,
		VMGeneration: 2,
		TurnCount:    3,
		CWD:          "/projects/alpha",
		Env: map[string]string{
			"APP_ENV":                "staging",
			"GIT_AUTHOR_NAME":        "A U Thor",
			"TOKENIZERS_PARALLELISM": "false",
			"DORO_API_KEY":           "sk-doro-super-secret",
			"ANTHROPIC_API_KEY":      "sk-ant-secret",
			"OPENAI_API_KEY":         "sk-openai-secret",
			"GITHUB_TOKEN":           "ghp_secret_token",
			"DATABASE_URL":           "postgres://u:pass@db/app",
			"CORP_CUSTOM_SIGNING":    "corp-secret-value",
		},
		Archive: host.ArchiveRecord{
			ArchivedAt:   clk.Now(),
			Reason:       host.ArchiveReasonHostShutdown,
			VMGeneration: 2,
		},
	}
	snapB := host.PersistedSession{
		SessionID:    "sess_beta_1",
		Key:          keyB,
		VMGeneration: 1,
		TurnCount:    1,
		CWD:          "/projects/beta",
		Env:          map[string]string{"APP_ENV": "prod"},
		Archive: host.ArchiveRecord{
			ArchivedAt:   clk.Now(),
			Reason:       host.ArchiveReasonIdleTTL,
			VMGeneration: 1,
		},
	}
	snapWeird := host.PersistedSession{
		SessionID:    "sess_weird_1",
		Key:          weirdKey,
		VMGeneration: 1,
		Archive: host.ArchiveRecord{
			ArchivedAt:   clk.Now(),
			Reason:       host.ArchiveReasonManual,
			VMGeneration: 1,
		},
	}

	recA, err := store.Save(context.Background(), snapA, nil)
	if err != nil {
		t.Fatalf("Save keyA: %v", err)
	}
	if _, err := store.Save(context.Background(), snapB, nil); err != nil {
		t.Fatalf("Save keyB: %v", err)
	}
	if _, err := store.Save(context.Background(), snapWeird, nil); err != nil {
		t.Fatalf("Save weirdKey: %v", err)
	}

	// Verify all secret keys were stripped and recorded only by name (while GIT_AUTHOR_NAME / TOKENIZERS_PARALLELISM are preserved).
	wantFiltered := []string{"ANTHROPIC_API_KEY", "CORP_CUSTOM_SIGNING", "DATABASE_URL", "DORO_API_KEY", "GITHUB_TOKEN", "OPENAI_API_KEY"}
	if !reflect.DeepEqual(recA.FilteredEnvKeys, wantFiltered) {
		t.Fatalf("FilteredEnvKeys = %v, want %v", recA.FilteredEnvKeys, wantFiltered)
	}

	// Walk all files on disk under dir and ensure zero secret values were written and no path escaped dir.
	var fileCount int
	err = filepath.WalkDir(dir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		fileCount++
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		text := string(raw)
		for _, secret := range []string{"sk-doro-super-secret", "sk-ant-secret", "sk-openai-secret", "ghp_secret_token", "corp-secret-value"} {
			if strings.Contains(text, secret) {
				t.Errorf("secret %q leaked into archive file %s", secret, path)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir: %v", err)
	}
	if fileCount != 3 {
		t.Fatalf("expected 3 archive files on disk, found %d", fileCount)
	}

	// Verify scope isolation on Load and preservation of non-secret GIT_AUTHOR_NAME / TOKENIZERS_PARALLELISM.
	loadedA, err := store.Load(context.Background(), keyA)
	if err != nil || loadedA == nil || loadedA.SessionID != "sess_alpha_1" ||
		loadedA.Env["APP_ENV"] != "staging" ||
		loadedA.Env["GIT_AUTHOR_NAME"] != "A U Thor" ||
		loadedA.Env["TOKENIZERS_PARALLELISM"] != "false" ||
		len(loadedA.Env) != 3 {
		t.Fatalf("Load keyA mismatch: loaded=%+v err=%v", loadedA, err)
	}
	loadedB, err := store.Load(context.Background(), keyB)
	if err != nil || loadedB == nil || loadedB.SessionID != "sess_beta_1" || loadedB.Env["APP_ENV"] != "prod" {
		t.Fatalf("Load keyB mismatch: loaded=%+v err=%v", loadedB, err)
	}
	loadedWeird, err := store.Load(context.Background(), weirdKey)
	if err != nil || loadedWeird == nil || loadedWeird.SessionID != "sess_weird_1" {
		t.Fatalf("Load weirdKey mismatch: loaded=%+v err=%v", loadedWeird, err)
	}

	// List scoped vs ListAll.
	listA, err := store.List(context.Background(), wsA1)
	if err != nil || len(listA) != 1 || listA[0].SessionID != "sess_alpha_1" {
		t.Fatalf("List(wsA1) mismatch: %+v err=%v", listA, err)
	}
	all, err := store.ListAll(context.Background())
	if err != nil || len(all) != 3 {
		t.Fatalf("ListAll mismatch: len=%d err=%v", len(all), err)
	}

	// Disabled store creates zero files and returns nil on Load.
	disabledDir := filepath.Join(t.TempDir(), "should-not-exist")
	disabledStore, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{
		Dir:      disabledDir,
		Disabled: true,
	})
	if err != nil {
		t.Fatalf("NewFileArchiveStore(disabled): %v", err)
	}
	if _, err := disabledStore.Save(context.Background(), snapA, nil); err != nil {
		t.Fatalf("disabled Save: %v", err)
	}
	if _, statErr := os.Stat(disabledDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("disabled store created directory on disk: statErr=%v", statErr)
	}
	if got, err := disabledStore.Load(context.Background(), keyA); err != nil || got != nil {
		t.Fatalf("disabled Load = (%+v, %v), want (nil, nil)", got, err)
	}
}

func TestFileArchiveStore_RetentionExpirationAndPrune(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))

	cfg := host.DefaultFileArchiveStoreConfig()
	cfg.Dir = dir
	cfg.Retention = 7 * 24 * time.Hour
	cfg.AutoPruneInterval = 0 // test explicit PruneExpired and lazy Load expiration deterministically
	cfg.Clock = clk.Now

	store, err := host.NewFileArchiveStore(cfg)
	if err != nil {
		t.Fatalf("NewFileArchiveStore: %v", err)
	}

	kOld1 := host.SessionKey{Namespace: "ns1", Name: "old-1"}
	kOld2 := host.SessionKey{Namespace: "ns2", Name: "old-2"}
	kFresh := host.SessionKey{Namespace: "ns1", Name: "fresh"}

	for _, k := range []host.SessionKey{kOld1, kOld2} {
		if _, err := store.Save(context.Background(), host.PersistedSession{
			SessionID: "id_" + k.Name,
			Key:       k,
			Archive:   host.ArchiveRecord{ArchivedAt: clk.Now(), Reason: host.ArchiveReasonIdleTTL, VMGeneration: 1},
		}, nil); err != nil {
			t.Fatalf("Save %s: %v", k, err)
		}
	}

	// Advance 5 days and save kFresh.
	clk.Advance(5 * 24 * time.Hour)
	if _, err := store.Save(context.Background(), host.PersistedSession{
		SessionID: "id_fresh",
		Key:       kFresh,
		Archive:   host.ArchiveRecord{ArchivedAt: clk.Now(), Reason: host.ArchiveReasonIdleTTL, VMGeneration: 1},
	}, nil); err != nil {
		t.Fatalf("Save fresh: %v", err)
	}

	// At day 6 (< 7d), all 3 archives are valid.
	clk.Advance(24 * time.Hour)
	if n, err := store.PruneExpired(context.Background()); err != nil || n != 0 {
		t.Fatalf("PruneExpired at day 6 = (%d, %v), want (0, nil)", n, err)
	}

	// Advance past day 7 (day 7 + 1m): kOld1 & kOld2 expired, kFresh (age 2d) still valid!
	clk.Advance(24*time.Hour + time.Minute)

	// Lazy expiration on Load removes kOld1 and returns (nil, nil).
	if got, err := store.Load(context.Background(), kOld1); err != nil || got != nil {
		t.Fatalf("Load expired kOld1 = (%+v, %v), want (nil, nil)", got, err)
	}

	// Explicit PruneExpired removes remaining expired kOld2 and keeps kFresh.
	pruned, err := store.PruneExpired(context.Background())
	if err != nil || pruned != 1 {
		t.Fatalf("PruneExpired = (%d, %v), want (1, nil)", pruned, err)
	}

	gotFresh, err := store.Load(context.Background(), kFresh)
	if err != nil || gotFresh == nil || gotFresh.SessionID != "id_fresh" {
		t.Fatalf("kFresh unexpectedly pruned: got=%+v err=%v", gotFresh, err)
	}
}

func TestSnapshotExtraction_ThresholdsAndUnarchivedReasons(t *testing.T) {
	def := host.DefaultSnapshotPolicy()
	if def.MaxVarBytes != 1<<20 || def.MaxSessionBytes != 8<<20 {
		t.Fatalf("unexpected default snapshot policy: %+v", def)
	}

	policy := host.SnapshotPolicy{
		MaxVarBytes:     32,
		MaxSessionBytes: 48,
	}

	entries := []host.SlotEntry{
		{Name: "a_ok", IsConst: true, Type: "Array", Serializable: true, ValueJSON: json.RawMessage(`[1,2,3,4,5]`)},
		{Name: "b_ok", Type: "Object", Serializable: true, ValueJSON: json.RawMessage(`{"k":"v","n":1234567890}`)},
		{Name: "c_session_over", Type: "String", Serializable: true, ValueJSON: json.RawMessage(`"fits-var-exceeds-session"`)},
		{Name: "d_var_over", Type: "String", Serializable: true, ValueJSON: json.RawMessage(`"` + strings.Repeat("x", 40) + `"`)},
		{Name: "e_closure", Type: "Function", Serializable: false, DroppedReason: "closure captures lexical scope"},
		{Name: "f_promise", Type: "Promise", Serializable: false, DroppedReason: "pending promise"},
	}

	bindings, snaps := host.ExtractBindingsAndSnapshots(entries, policy)
	if len(bindings) != len(entries) {
		t.Fatalf("bindings len = %d, want %d", len(bindings), len(entries))
	}
	if len(snaps) != 2 || string(snaps["a_ok"]) != `[1,2,3,4,5]` || string(snaps["b_ok"]) != `{"k":"v","n":1234567890}` {
		t.Fatalf("unexpected snapshots: %v", snaps)
	}

	byName := make(map[string]host.BindingSummary, len(bindings))
	for _, b := range bindings {
		byName[b.Name] = b
	}
	if !byName["a_ok"].Restorable || !byName["a_ok"].IsConst || !byName["b_ok"].Restorable {
		t.Fatalf("expected a_ok and b_ok restorable: %+v", byName)
	}
	if byName["c_session_over"].Restorable || !strings.Contains(byName["c_session_over"].DroppedReason, "per-session") {
		t.Fatalf("expected c_session_over dropped for session limit: %+v", byName["c_session_over"])
	}
	if byName["d_var_over"].Restorable || !strings.Contains(byName["d_var_over"].DroppedReason, "per-variable") {
		t.Fatalf("expected d_var_over dropped for var limit: %+v", byName["d_var_over"])
	}
	if byName["e_closure"].Restorable || byName["e_closure"].DroppedReason != "closure captures lexical scope" {
		t.Fatalf("expected e_closure reason preserved: %+v", byName["e_closure"])
	}
	if byName["f_promise"].Restorable || byName["f_promise"].DroppedReason != "pending promise" {
		t.Fatalf("expected f_promise reason preserved: %+v", byName["f_promise"])
	}
}

// End-to-end #91 acceptance test:
// - Disk FileArchiveStore + graceful Manager.Close() + fresh Manager restart
// - Scope isolation across workspaces
// - MCP two-beat wake-up (Beat 1 returns session_archived without executing code; Beat 2 runs seamlessly under same session_id)
// - TUI direct wake-up (executes first line immediately with archive banner info)
// - In-window session.archive(), session.restore(names?), session.history(), session.status(), session.reset(), session.close()
// - Unique session ID allocation via ResolveSessionKey("new")
func TestColdArchive_TwoBeatWakeCrossRestartAndInWindowSessionControl(t *testing.T) {
	archiveDir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 23, 20, 0, 0, 0, time.UTC))

	wsRepoA := host.NamespaceForWorkspaces("/repos/project-a")
	wsRepoB := host.NamespaceForWorkspaces("/repos/project-b")
	keyA := host.SessionKey{Namespace: wsRepoA, Name: "work"}
	keyB := host.SessionKey{Namespace: wsRepoB, Name: "work"}

	var (
		vmMu      sync.Mutex
		latestVMs = make(map[host.SessionKey]*slotTestVM)
	)

	buildManager := func(seedSlots bool) (*host.Manager, *host.FileArchiveStore) {
		storeCfg := host.DefaultFileArchiveStoreConfig()
		storeCfg.Dir = archiveDir
		storeCfg.Clock = clk.Now
		storeCfg.SnapshotPolicy = host.SnapshotPolicy{
			MaxVarBytes:     128,
			MaxSessionBytes: 512,
		}
		store, err := host.NewFileArchiveStore(storeCfg)
		if err != nil {
			t.Fatalf("NewFileArchiveStore: %v", err)
		}

		var mgr *host.Manager
		mgr, err = host.NewManager(host.Config{
			MaxHotVMs:    16,
			IdleTTL:      0,
			Clock:        clk.Now,
			ArchiveStore: store,
			VMFactory: func(_ context.Context, spec host.VMSpec) (host.VM, error) {
				reg := mode.NewStaticRegistry(nil)
				if !spec.Ephemeral {
					if err := reg.RegisterNative("session", host.SessionModuleExports(mgr, spec.Key)); err != nil {
						return nil, err
					}
				}
				inner, err := mode.New(mode.Options{Modules: reg})
				if err != nil {
					return nil, err
				}
				svm := &slotTestVM{inner: inner}
				if seedSlots {
					svm.slots = []host.SlotEntry{
						{Name: "report", IsConst: true, Type: "Array", Summary: "Array(3)", Serializable: true, ValueJSON: json.RawMessage(`[10,20,30]`)},
						{Name: "count", Type: "number", Summary: "42", Serializable: true, ValueJSON: json.RawMessage(`42`)},
						{Name: "watcher", Type: "Function", Summary: "[Function]", Serializable: false, DroppedReason: "closure"},
						{Name: "hugeBuf", Type: "String", Summary: "String(200)", Serializable: true, ValueJSON: json.RawMessage(`"` + strings.Repeat("a", 200) + `"`)},
					}
				}
				vmMu.Lock()
				latestVMs[spec.Key] = svm
				vmMu.Unlock()
				return svm, nil
			},
		})
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		return mgr, store
	}

	// --- Process 1: create sessions in Repo A and Repo B, execute turns, then graceful shutdown ---
	mgr1, _ := buildManager(true)

	r1, err := mgr1.Submit(context.Background(), keyA, mode.Request{Code: `const x = 1; x`}, host.SubmitOptions{
		WakePolicy:  host.WakeTwoBeat,
		Participant: "mcp",
		CWD:         "/repos/project-a/pkg",
		Env: map[string]string{
			"STAGE":        "dev",
			"DORO_API_KEY": "secret-must-not-persist",
		},
	})
	if err != nil || r1.VMGeneration != 1 || r1.Turn != 1 {
		t.Fatalf("mgr1 turn 1: res=%+v err=%v", r1, err)
	}
	origID := r1.SessionID

	r2, err := mgr1.Submit(context.Background(), keyA, mode.Request{Code: `x + 41`}, host.SubmitOptions{
		WakePolicy:  host.WakeTwoBeat,
		Participant: "mcp",
	})
	if err != nil || r2.Turn != 2 || r2.Result.Value != int64(42) {
		t.Fatalf("mgr1 turn 2: res=%+v err=%v", r2, err)
	}

	// Graceful process shutdown auto-archives live session to disk!
	if err := mgr1.Close(); err != nil {
		t.Fatalf("mgr1.Close: %v", err)
	}

	// --- Process 2: brand-new Manager pointing to the same FileArchiveStore ---
	clk.Advance(12 * time.Hour)
	mgr2, _ := buildManager(false)
	defer mgr2.Close()

	// Repo B's "work" session MUST be completely isolated from Repo A's archive,
	// and empty session.history() on Turn 1 must return [] (not null).
	rB, err := mgr2.Submit(context.Background(), keyB, mode.Request{
		Code: `const h = await require("session").history(); ({ isArr: Array.isArray(h), len: h.length })`,
	}, host.SubmitOptions{
		WakePolicy: host.WakeTwoBeat,
	})
	if err != nil || rB.WokeFromArchive || rB.SessionID == origID || rB.VMGeneration != 1 || !rB.CodeExecuted {
		t.Fatalf("repo-b collided with repo-a archive: res=%+v err=%v", rB, err)
	}
	if rBMap, ok := rB.Result.Value.(map[string]any); !ok || rBMap["isArr"] != true || rBMap["len"] != int64(0) {
		t.Fatalf("expected empty session.history() to return [], got %#v", rB.Result.Value)
	}

	// Beat 1 (MCP two-beat wake-up on Repo A's "work"):
	// MUST NOT execute code, attaches fresh VM (gen 2) under SAME SessionID, returns status "session_archived".
	beat1, err := mgr2.Submit(context.Background(), keyA, mode.Request{
		Code: `throw new Error("must-not-execute-on-beat-1")`,
	}, host.SubmitOptions{
		WakePolicy:  host.WakeTwoBeat,
		Participant: "mcp",
	})
	if err != nil {
		t.Fatalf("beat 1 err: %v", err)
	}
	if beat1.CodeExecuted ||
		!beat1.WokeFromArchive ||
		beat1.Result.Status != host.StatusSessionArchived ||
		beat1.SessionID != origID ||
		beat1.VMGeneration != 2 ||
		beat1.Turn != 2 ||
		!strings.Contains(beat1.Notice, "report") ||
		!strings.Contains(beat1.Notice, "watcher (closure)") {
		t.Fatalf("beat 1 mismatch: %+v", beat1)
	}

	// Verify CWD & non-secret Env survived restart while secret DORO_API_KEY was stripped,
	// and lightweight SessionSnapshot omits raw Snapshots bytes (avoiding lock-held multi-MiB clones).
	snapA, ok := mgr2.Get(keyA)
	if !ok || snapA.CWD != "/repos/project-a/pkg" || snapA.Env["STAGE"] != "dev" || snapA.Env["DORO_API_KEY"] != "" {
		t.Fatalf("cross-restart env mismatch: ok=%v snap=%+v", ok, snapA)
	}
	if snapA.LastArchive == nil || len(snapA.LastArchive.Snapshots) != 0 {
		t.Fatalf("expected lightweight SessionSnapshot.LastArchive.Snapshots to be omitted, got %v", snapA.LastArchive)
	}

	// Beat 2 (zero extra params): executes directly on gen 2 VM under same SessionID,
	// exercising in-window session.archive(), session.restore("report"), session.restore(), session.history(), session.status()!
	beat2, err := mgr2.Submit(context.Background(), keyA, mode.Request{
		Code: `
			const sess = require("session");
			const arch = await sess.archive();
			const partial = await sess.restore("report");
			const full = await sess.restore();
			const hist = await sess.history();
			const st = await sess.status();
			({ arch, partial, full, histLen: hist.length, histFirst: hist[0], st })
		`,
	}, host.SubmitOptions{
		WakePolicy:  host.WakeTwoBeat,
		Participant: "mcp",
	})
	if err != nil || !beat2.CodeExecuted || beat2.SessionID != origID || beat2.VMGeneration != 2 || beat2.Turn != 3 {
		t.Fatalf("beat 2 failed: res=%+v err=%v", beat2, err)
	}

	outMap, ok := beat2.Result.Value.(map[string]any)
	if !ok {
		t.Fatalf("expected map result from beat 2, got %#v", beat2.Result.Value)
	}
	archMap := outMap["arch"].(map[string]any)
	if archMap["has_archive"] != true || archMap["session_id"] != origID {
		t.Fatalf("session.archive() mismatch: %+v", archMap)
	}
	partialMap := outMap["partial"].(map[string]any)
	if !reflect.DeepEqual(partialMap["restored"], []any{"report"}) {
		t.Fatalf("session.restore('report') mismatch: %+v", partialMap)
	}
	fullMap := outMap["full"].(map[string]any)
	if !reflect.DeepEqual(fullMap["restored"], []any{"count", "report"}) {
		t.Fatalf("session.restore() restored mismatch: %+v", fullMap)
	}
	skippedList, _ := fullMap["skipped"].([]any)
	if len(skippedList) != 2 {
		t.Fatalf("session.restore() expected 2 skipped items (hugeBuf, watcher), got %+v", skippedList)
	}
	if outMap["histLen"] != int64(2) {
		t.Fatalf("session.history() length during turn 3 = %#v, want 2 prior turns", outMap["histLen"])
	}
	histFirst, ok := outMap["histFirst"].(map[string]any)
	if !ok {
		t.Fatalf("session.history()[0] unexpected type: %#v", outMap["histFirst"])
	}
	if histFirst["turn_seq"] != int64(1) && histFirst["turn_seq"] != float64(1) {
		t.Fatalf("session.history()[0].turn_seq = %#v, want 1", histFirst["turn_seq"])
	}
	if histFirst["turn"] != int64(1) && histFirst["turn"] != float64(1) {
		t.Fatalf("session.history()[0].turn = %#v, want 1", histFirst["turn"])
	}
	if histFirst["actor"] != "mcp" || histFirst["participant"] != "mcp" {
		t.Fatalf("session.history()[0] actor/participant mismatch: %+v", histFirst)
	}

	// Confirm SlotRestorer received restored JSON values on the live gen-2 VM.
	vmMu.Lock()
	gen2VM := latestVMs[keyA]
	vmMu.Unlock()
	restoredMap := gen2VM.restoredKeys()
	if restoredMap["report"] != `[10,20,30]` || restoredMap["count"] != `42` {
		t.Fatalf("SlotRestorer did not receive expected snapshots: %+v", restoredMap)
	}

	// In-window session.reset(): schedules post-turn reset so the turn finishes cleanly and VMGeneration advances 2 -> 3!
	rReset, err := mgr2.Submit(context.Background(), keyA, mode.Request{
		Code: `const keepCheck = 123; await require("session").reset()`,
	}, host.SubmitOptions{})
	if err != nil || rReset.State != host.StateHot || rReset.VMGeneration != 3 || rReset.SessionID != origID {
		t.Fatalf("in-window session.reset() failed: res=%+v err=%v", rReset, err)
	}
	rResetMap := rReset.Result.Value.(map[string]any)
	if rResetMap["scheduled"] != true || rResetMap["action"] != "reset" {
		t.Fatalf("expected scheduled reset response, got %+v", rResetMap)
	}
	// Verify JS heap was actually cleared by the reset.
	rPostReset, err := mgr2.Submit(context.Background(), keyA, mode.Request{Code: `typeof keepCheck`}, host.SubmitOptions{})
	if err != nil || rPostReset.Result.Value != "undefined" || rPostReset.VMGeneration != 3 {
		t.Fatalf("in-window reset did not replace VM: res=%+v err=%v", rPostReset, err)
	}

	// In-window session.close(): schedules post-turn close so the turn completes cleanly, closes VM, and deletes disk archive!
	rClose, err := mgr2.Submit(context.Background(), keyA, mode.Request{
		Code: `await require("session").close()`,
	}, host.SubmitOptions{})
	if err != nil || rClose.State != host.StateClosed || !rClose.Result.SessionClosed {
		t.Fatalf("in-window session.close() failed: res=%+v err=%v", rClose, err)
	}
	if _, exists := mgr2.Get(keyA); exists {
		t.Fatalf("session still present after in-window session.close()")
	}

	// Process 3: verify keyA does NOT resurrect from disk after in-window session.close(),
	// and verify TUI WakeDirect executes first input directly on keyB after mgr2.Close().
	if err := mgr2.Close(); err != nil {
		t.Fatalf("mgr2.Close: %v", err)
	}

	mgr3, _ := buildManager(false)
	defer mgr3.Close()

	rA3, err := mgr3.Submit(context.Background(), keyA, mode.Request{Code: `"brand-new"`}, host.SubmitOptions{WakePolicy: host.WakeTwoBeat})
	if err != nil || rA3.WokeFromArchive || rA3.SessionID == origID || rA3.VMGeneration != 1 {
		t.Fatalf("closed keyA resurrected across restart: res=%+v err=%v", rA3, err)
	}

	// TUI WakeDirect on archived keyB executes code immediately without blocking first input.
	rBDirect, err := mgr3.Submit(context.Background(), keyB, mode.Request{Code: `21 * 2`}, host.SubmitOptions{WakePolicy: host.WakeDirect})
	if err != nil || !rBDirect.WokeFromArchive || !rBDirect.CodeExecuted || rBDirect.Result.Value != int64(42) || rBDirect.Notice == "" {
		t.Fatalf("TUI WakeDirect failed: res=%+v err=%v", rBDirect, err)
	}
}

func TestManager_ResolveSessionKeyUniqueAllocation(t *testing.T) {
	mgr, err := host.NewManager(host.DefaultConfig())
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	if _, _, err := mgr.ResolveSessionKey("ns", "   "); !errors.Is(err, host.ErrInvalidSessionName) {
		t.Fatalf("expected ErrInvalidSessionName, got %v", err)
	}

	fixed, allocated, err := mgr.ResolveSessionKey("ns-1", "my-session")
	if err != nil || allocated || fixed.Namespace != "ns-1" || fixed.Name != "my-session" {
		t.Fatalf("fixed ResolveSessionKey mismatch: key=%+v alloc=%v err=%v", fixed, allocated, err)
	}

	const n = 50
	keys := make(chan host.SessionKey, n)
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			k, alloc, err := mgr.ResolveSessionKey("swarm-ws", host.SessionNameNew)
			if err != nil || !alloc {
				t.Errorf("ResolveSessionKey(new) failed: k=%+v alloc=%v err=%v", k, alloc, err)
				return
			}
			keys <- k
		}()
	}
	wg.Wait()
	close(keys)

	seen := make(map[string]bool, n)
	for k := range keys {
		if k.Namespace != "swarm-ws" || k.Name == "" || k.Name == host.SessionNameNew || seen[k.Name] {
			t.Fatalf("invalid or duplicate allocated key: %+v", k)
		}
		seen[k.Name] = true
	}
}

func TestFileArchiveStore_CorruptArchiveSelfHealsAndUnrelatedDirUntouched(t *testing.T) {
	dir := t.TempDir()
	// Place an unrelated directory + json file inside dir to ensure PruneExpired/ListAll never touch it.
	unrelatedDir := filepath.Join(dir, "other_app")
	if err := os.MkdirAll(unrelatedDir, 0o700); err != nil {
		t.Fatalf("mkdir unrelated: %v", err)
	}
	unrelatedFile := filepath.Join(unrelatedDir, "keep.json")
	if err := os.WriteFile(unrelatedFile, []byte(`{"version":1,"session":{"archive":{"archived_at":"2020-01-01T00:00:00Z"}}}`), 0o600); err != nil {
		t.Fatalf("write unrelated: %v", err)
	}

	cfg := host.DefaultFileArchiveStoreConfig()
	cfg.Dir = dir
	store, err := host.NewFileArchiveStore(cfg)
	if err != nil {
		t.Fatalf("NewFileArchiveStore: %v", err)
	}

	// PruneExpired and ListAll must ignore non-ns_ directories.
	if pruned, err := store.PruneExpired(context.Background()); err != nil || pruned != 0 {
		t.Fatalf("PruneExpired touched unrelated dir: pruned=%d err=%v", pruned, err)
	}
	if _, err := os.Stat(unrelatedFile); err != nil {
		t.Fatalf("unrelated file was deleted: %v", err)
	}

	// Save a valid archive, then corrupt it on disk; Load must self-heal and return (nil, nil) instead of bricking the key.
	key := host.SessionKey{Namespace: "corrupt-ns", Name: "broken"}
	if _, err := store.Save(context.Background(), host.PersistedSession{
		SessionID: "sess_corrupt",
		Key:       key,
		Archive:   host.ArchiveRecord{ArchivedAt: time.Now(), Reason: host.ArchiveReasonManual, VMGeneration: 1},
	}, nil); err != nil {
		t.Fatalf("Save: %v", err)
	}
	var archiveFile string
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && path != unrelatedFile {
			archiveFile = path
		}
		return nil
	})
	if archiveFile == "" {
		t.Fatalf("expected archive file on disk")
	}
	if err := os.WriteFile(archiveFile, []byte("{corrupt-json"), 0o600); err != nil {
		t.Fatalf("corrupt file: %v", err)
	}

	if got, err := store.Load(context.Background(), key); err != nil || got != nil {
		t.Fatalf("Load corrupt archive = (%+v, %v), want (nil, nil)", got, err)
	}
	if _, err := os.Stat(archiveFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("corrupt archive file was not cleaned up: %v", err)
	}
}

func TestNativeModeSessionArchiveAndRestorePreservesConst(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	newMgr := func(t *testing.T) *host.Manager {
		t.Helper()
		store, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{
			Dir:            dir,
			SnapshotPolicy: host.DefaultSnapshotPolicy(),
		})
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

	key := host.SessionKey{Namespace: "native-slots-e2e", Name: "main"}

	// --- Manager 1: declare const, let, and non-serializable function, then shut down ---
	mgr1 := newMgr(t)
	res1, err := mgr1.Submit(ctx, key, mode.Request{
		Code: `
			const a = { k: 1 };
			let b = 42;
			const fn = () => 1;
			({ a, b })
		`,
	}, host.SubmitOptions{Participant: "test"})
	if err != nil || res1.Result.Status != mode.StatusCompleted {
		t.Fatalf("mgr1 Submit failed: res=%+v err=%v", res1, err)
	}
	if err := mgr1.Close(); err != nil {
		t.Fatalf("mgr1 Close: %v", err)
	}

	// --- Manager 2: restart pointing at same FileArchiveStore ---
	mgr2 := newMgr(t)
	defer func() { _ = mgr2.Close() }()

	// Beat 1: WakeTwoBeat intercepts with StatusSessionArchived and binding manifest.
	beat1, err := mgr2.Submit(ctx, key, mode.Request{
		Code: `throw new Error("must-not-run-on-beat-1")`,
	}, host.SubmitOptions{WakePolicy: host.WakeTwoBeat, Participant: "test"})
	if err != nil {
		t.Fatalf("mgr2 beat1 error: %v", err)
	}
	if !beat1.WokeFromArchive || beat1.CodeExecuted || beat1.Result.Status != host.StatusSessionArchived {
		t.Fatalf("unexpected beat1 result: %+v", beat1)
	}
	if beat1.SessionID != res1.SessionID || beat1.VMGeneration != 2 {
		t.Fatalf("beat1 identity mismatch: got (%s, gen=%d), want (%s, gen=2)", beat1.SessionID, beat1.VMGeneration, res1.SessionID)
	}
	if !strings.Contains(beat1.Notice, "a") || !strings.Contains(beat1.Notice, "b") || !strings.Contains(beat1.Notice, "fn") {
		t.Fatalf("beat1 notice missing binding manifest entries: %q", beat1.Notice)
	}

	// Beat 2: session.restore() restores `a` (preserving const!) and `b` (let) while reporting `fn` unarchived.
	beat2, err := mgr2.Submit(ctx, key, mode.Request{
		Code: `
			const arch = await require("session").archive();
			const rep = await require("session").restore();
			let aConstProtected = false;
			try {
				a = { k: 999 };
			} catch (e) {
				aConstProtected = e instanceof TypeError;
			}
			b = 100;
			const fnMeta = arch.bindings.find(x => x.name === "fn");
			({
				restored: rep.restored,
				aK: a.k,
				bVal: b,
				aConstProtected,
				fnRestorable: fnMeta ? fnMeta.restorable : null,
				fnReason: fnMeta ? fnMeta.unarchived_reason : ""
			})
		`,
	}, host.SubmitOptions{WakePolicy: host.WakeTwoBeat, Participant: "test"})
	if err != nil || beat2.Result.Status != mode.StatusCompleted {
		t.Fatalf("mgr2 beat2 failed: res=%+v err=%v", beat2, err)
	}
	m, ok := beat2.Result.Value.(map[string]any)
	if !ok {
		t.Fatalf("unexpected beat2 value: %#v", beat2.Result.Value)
	}
	if m["aK"] != int64(1) && m["aK"] != float64(1) {
		t.Fatalf("restored a.k = %v, want 1", m["aK"])
	}
	if m["bVal"] != int64(100) && m["bVal"] != float64(100) {
		t.Fatalf("mutated let b = %v, want 100", m["bVal"])
	}
	if m["aConstProtected"] != true {
		t.Fatalf("const binding `a` became mutable after restore! %+v", m)
	}
	if m["fnRestorable"] != false || m["fnReason"] == "" {
		t.Fatalf("expected fn marked unarchived with reason, got %+v", m)
	}

	// Verify ModeVM.RestoreSlots skips reserved runtime globals (require/session/help/globalThis/__doro_*).
	sess, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer func() { _ = sess.Close() }()
	mvm := host.NewModeVM(sess)
	rep, err := mvm.RestoreSlots(ctx, map[string]json.RawMessage{
		"require":    json.RawMessage(`123`),
		"session":    json.RawMessage(`456`),
		"help":       json.RawMessage(`789`),
		"__doro_x":   json.RawMessage(`1`),
		"safeCustom": json.RawMessage(`"ok"`),
	})
	if err != nil {
		t.Fatalf("RestoreSlots: %v", err)
	}
	if len(rep.Restored) != 1 || rep.Restored[0] != "safeCustom" || len(rep.Skipped) != 4 {
		t.Fatalf("expected only safeCustom restored and 4 reserved skipped, got %+v", rep)
	}
}

func TestFileArchiveStore_ConcurrentLoadDuringPruningSave(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))

	cfg := host.DefaultFileArchiveStoreConfig()
	cfg.Dir = dir
	cfg.Retention = 7 * 24 * time.Hour
	cfg.AutoPruneInterval = time.Hour
	cfg.Clock = clk.Now

	store, err := host.NewFileArchiveStore(cfg)
	if err != nil {
		t.Fatalf("NewFileArchiveStore: %v", err)
	}

	const (
		expiredCount = 20
		freshCount   = 20
	)
	blob := json.RawMessage(`"` + strings.Repeat("x", 512<<10) + `"`) // 512 KiB

	for i := range expiredCount {
		if _, err := store.Save(context.Background(), host.PersistedSession{
			SessionID: fmt.Sprintf("exp_%d", i),
			Key:       host.SessionKey{Namespace: "ns-exp", Name: fmt.Sprintf("e-%02d", i)},
			Archive: host.ArchiveRecord{
				ArchivedAt:   clk.Now(),
				Reason:       host.ArchiveReasonIdleTTL,
				VMGeneration: 1,
				Snapshots:    map[string]json.RawMessage{"blob": blob},
			},
		}, nil); err != nil {
			t.Fatalf("Save expired %d: %v", i, err)
		}
	}

	// Advance to day 6 (before the 7-day retention expires the first batch) to save fresh archives
	// and hotKey, then advance another 2 days to day 8 so the first batch is expired while fresh saves remain valid.
	clk.Advance(6 * 24 * time.Hour)
	for i := range freshCount {
		if _, err := store.Save(context.Background(), host.PersistedSession{
			SessionID: fmt.Sprintf("fresh_%d", i),
			Key:       host.SessionKey{Namespace: "ns-fresh", Name: fmt.Sprintf("f-%02d", i)},
			Archive: host.ArchiveRecord{
				ArchivedAt:   clk.Now(),
				Reason:       host.ArchiveReasonIdleTTL,
				VMGeneration: 1,
				Snapshots:    map[string]json.RawMessage{"blob": blob},
			},
		}, nil); err != nil {
			t.Fatalf("Save fresh %d: %v", i, err)
		}
	}

	hotKey := host.SessionKey{Namespace: "ns-hot", Name: "hot"}
	if _, err := store.Save(context.Background(), host.PersistedSession{
		SessionID: "sess_hot",
		Key:       hotKey,
		Archive: host.ArchiveRecord{
			ArchivedAt:   clk.Now(),
			Reason:       host.ArchiveReasonManual,
			VMGeneration: 1,
		},
	}, nil); err != nil {
		t.Fatalf("Save hotKey: %v", err)
	}

	// Advance to day 8 (expiredCount are >7d old, freshCount + hotKey are 2d old, auto-prune interval elapsed).
	clk.Advance(2 * 24 * time.Hour)

	var (
		saveDone   atomic.Bool
		maxLoadDur atomic.Int64
		loadCount  atomic.Int64
		wg         sync.WaitGroup
	)

	// Start concurrent readers exercising Load while the pruning Save runs.
	const readers = 4
	errCh := make(chan error, readers+1)
	for range readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !saveDone.Load() || loadCount.Load() < 8 {
				start := time.Now()
				got, err := store.Load(context.Background(), hotKey)
				dur := time.Since(start)
				if err != nil {
					errCh <- fmt.Errorf("concurrent Load: %w", err)
					return
				}
				if got == nil || got.SessionID != "sess_hot" {
					errCh <- fmt.Errorf("concurrent Load mismatch: %+v", got)
					return
				}
				loadCount.Add(1)
				for {
					prev := maxLoadDur.Load()
					if int64(dur) <= prev || maxLoadDur.CompareAndSwap(prev, int64(dur)) {
						break
					}
				}
			}
		}()
	}

	// Trigger pruning Save.
	triggerKey := host.SessionKey{Namespace: "ns-hot", Name: "trigger"}
	if _, err := store.Save(context.Background(), host.PersistedSession{
		SessionID: "sess_trigger",
		Key:       triggerKey,
		Archive: host.ArchiveRecord{
			ArchivedAt:   clk.Now(),
			Reason:       host.ArchiveReasonManual,
			VMGeneration: 1,
		},
	}, nil); err != nil {
		t.Fatalf("pruning Save: %v", err)
	}
	saveDone.Store(true)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatal(err)
	}

	// Verify expired archives were pruned while fresh + hot + trigger remain.
	all, err := store.ListAll(context.Background())
	if err != nil {
		t.Fatalf("ListAll: %v", err)
	}
	wantRemaining := freshCount + 2
	if len(all) != wantRemaining {
		t.Fatalf("ListAll len = %d, want %d (expired archives should be pruned)", len(all), wantRemaining)
	}
	t.Logf("concurrent loads=%d max_load_latency=%s", loadCount.Load(), time.Duration(maxLoadDur.Load()))
}

func TestFileArchiveStore_PruneDoesNotDeleteConcurrentOverwrite(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))

	cfg := host.DefaultFileArchiveStoreConfig()
	cfg.Dir = dir
	cfg.Retention = 7 * 24 * time.Hour
	cfg.AutoPruneInterval = time.Hour
	cfg.Clock = clk.Now

	store, err := host.NewFileArchiveStore(cfg)
	if err != nil {
		t.Fatalf("NewFileArchiveStore: %v", err)
	}

	// Run multiple rounds to maximize the chance of overlapping PruneExpired with Save overwriting an expired key.
	for round := range 10 {
		baseTime := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(round*20) * 24 * time.Hour)
		// Advance clock to baseTime if needed.
		if delta := baseTime.Sub(clk.Now()); delta > 0 {
			clk.Advance(delta)
		}

		targetKey := host.SessionKey{Namespace: fmt.Sprintf("ns-race-%d", round), Name: "target"}
		// Seed expired archives in the same namespace alongside targetKey.
		for i := range 10 {
			k := host.SessionKey{Namespace: targetKey.Namespace, Name: fmt.Sprintf("old-%02d", i)}
			if _, err := store.Save(context.Background(), host.PersistedSession{
				SessionID: fmt.Sprintf("old_%d_%d", round, i),
				Key:       k,
				Archive:   host.ArchiveRecord{ArchivedAt: clk.Now(), Reason: host.ArchiveReasonIdleTTL, VMGeneration: 1},
			}, nil); err != nil {
				t.Fatalf("Save old: %v", err)
			}
		}
		if _, err := store.Save(context.Background(), host.PersistedSession{
			SessionID: fmt.Sprintf("expired_target_%d", round),
			Key:       targetKey,
			Archive:   host.ArchiveRecord{ArchivedAt: clk.Now(), Reason: host.ArchiveReasonIdleTTL, VMGeneration: 1},
		}, nil); err != nil {
			t.Fatalf("Save target: %v", err)
		}

		// Advance past retention so all files in this namespace are expired.
		clk.Advance(8 * 24 * time.Hour)
		freshID := fmt.Sprintf("fresh_target_%d", round)

		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			_, _ = store.PruneExpired(context.Background())
		}()
		go func() {
			defer wg.Done()
			// Overwrite the expired targetKey with a fresh archive.
			_, err := store.Save(context.Background(), host.PersistedSession{
				SessionID: freshID,
				Key:       targetKey,
				Archive:   host.ArchiveRecord{ArchivedAt: clk.Now(), Reason: host.ArchiveReasonManual, VMGeneration: 2},
			}, nil)
			if err != nil {
				t.Errorf("concurrent overwrite Save failed: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			// Overlapping Save exercising pruneMu.TryLock().
			otherKey := host.SessionKey{Namespace: targetKey.Namespace, Name: "other"}
			_, _ = store.Save(context.Background(), host.PersistedSession{
				SessionID: "other",
				Key:       otherKey,
				Archive:   host.ArchiveRecord{ArchivedAt: clk.Now(), Reason: host.ArchiveReasonManual, VMGeneration: 1},
			}, nil)
			_, _ = store.List(context.Background(), targetKey.Namespace)
			_ = store.Delete(context.Background(), otherKey)
		}()
		wg.Wait()

		// Regardless of goroutine scheduling, the freshly overwritten targetKey MUST survive.
		got, err := store.Load(context.Background(), targetKey)
		if err != nil || got == nil || got.SessionID != freshID {
			t.Fatalf("round %d: overwritten targetKey lost or stale: got=%+v err=%v", round, got, err)
		}
	}
}

func TestFileArchiveStore_PruneLegacyV1WithoutTopLevelArchivedAt(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))

	cfg := host.DefaultFileArchiveStoreConfig()
	cfg.Dir = dir
	cfg.Retention = 7 * 24 * time.Hour
	cfg.AutoPruneInterval = 0
	cfg.Clock = clk.Now

	store, err := host.NewFileArchiveStore(cfg)
	if err != nil {
		t.Fatalf("NewFileArchiveStore: %v", err)
	}

	kExpired := host.SessionKey{Namespace: "legacy-ns", Name: "expired"}
	kFresh := host.SessionKey{Namespace: "legacy-ns", Name: "fresh"}
	bigBlob := json.RawMessage(`"` + strings.Repeat("z", 256<<10) + `"`)

	// Save expired archive at day 0.
	if _, err := store.Save(context.Background(), host.PersistedSession{
		SessionID: "legacy_expired",
		Key:       kExpired,
		Archive: host.ArchiveRecord{
			ArchivedAt:   clk.Now(),
			Reason:       host.ArchiveReasonIdleTTL,
			VMGeneration: 1,
			Snapshots:    map[string]json.RawMessage{"blob": bigBlob},
		},
	}, nil); err != nil {
		t.Fatalf("Save kExpired: %v", err)
	}

	// Save fresh archive at day 5.
	clk.Advance(5 * 24 * time.Hour)
	if _, err := store.Save(context.Background(), host.PersistedSession{
		SessionID: "legacy_fresh",
		Key:       kFresh,
		Archive: host.ArchiveRecord{
			ArchivedAt:   clk.Now(),
			Reason:       host.ArchiveReasonIdleTTL,
			VMGeneration: 1,
			Snapshots:    map[string]json.RawMessage{"blob": bigBlob},
		},
	}, nil); err != nil {
		t.Fatalf("Save kFresh: %v", err)
	}

	// Strip top-level "archived_at" from both on-disk files to simulate legacy v1 files.
	var scopeDir string
	strippedCount := 0
	if err := filepath.WalkDir(dir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".json") {
			return walkErr
		}
		scopeDir = filepath.Dir(path)
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var doc map[string]json.RawMessage
		if err := json.Unmarshal(raw, &doc); err != nil {
			return err
		}
		if _, hasTopLevel := doc["archived_at"]; !hasTopLevel {
			t.Fatalf("expected Save to write top-level archived_at in %s", path)
		}
		// Rewrite in exact v1 format: {"version":1,"session":{...}} with no top-level archived_at.
		legacy := fmt.Sprintf("{\n  \"version\": %s,\n  \"session\": %s\n}\n", string(doc["version"]), string(doc["session"]))
		if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
			return err
		}
		strippedCount++
		return nil
	}); err != nil {
		t.Fatalf("WalkDir: %v", err)
	}
	if strippedCount != 2 || scopeDir == "" {
		t.Fatalf("expected 2 stripped files, got %d (scopeDir=%q)", strippedCount, scopeDir)
	}

	// Also add a legacy v1 file where "version" appears AFTER "session" (reordered keys),
	// a wrong-version file (version: 2), and a corrupt JSON file.
	reorderedPath := filepath.Join(scopeDir, "reordered_expired.json")
	if err := os.WriteFile(reorderedPath, []byte(`{"session":{"archive":{"archived_at":"2026-12-01T00:00:00Z","snapshots":{"big":"`+strings.Repeat("y", 4096)+`"}}},"version":1}`), 0o600); err != nil {
		t.Fatalf("write reordered: %v", err)
	}
	wrongVerPath := filepath.Join(scopeDir, "wrong_version.json")
	if err := os.WriteFile(wrongVerPath, []byte(`{"version":2,"archived_at":"2020-01-01T00:00:00Z","session":{}}`), 0o600); err != nil {
		t.Fatalf("write wrong_version: %v", err)
	}
	corruptPath := filepath.Join(scopeDir, "corrupt.json")
	if err := os.WriteFile(corruptPath, []byte(`{corrupt-json`), 0o600); err != nil {
		t.Fatalf("write corrupt: %v", err)
	}

	// Advance to day 8: kExpired and reorderedPath are expired, kFresh is 3d old (valid).
	clk.Advance(3 * 24 * time.Hour)

	pruned, err := store.PruneExpired(context.Background())
	if err != nil {
		t.Fatalf("PruneExpired: %v", err)
	}
	if pruned != 2 {
		t.Fatalf("PruneExpired = %d, want 2 (kExpired + reordered_expired)", pruned)
	}

	if got, err := store.Load(context.Background(), kExpired); err != nil || got != nil {
		t.Fatalf("expired legacy v1 archive still present: got=%+v err=%v", got, err)
	}
	if _, err := os.Stat(reorderedPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reordered expired legacy v1 archive was not pruned: err=%v", err)
	}
	gotFresh, err := store.Load(context.Background(), kFresh)
	if err != nil || gotFresh == nil || gotFresh.SessionID != "legacy_fresh" {
		t.Fatalf("fresh legacy v1 archive lost: got=%+v err=%v", gotFresh, err)
	}
	if _, err := os.Stat(wrongVerPath); err != nil {
		t.Fatalf("wrong-version file should not be pruned: err=%v", err)
	}
	if _, err := os.Stat(corruptPath); err != nil {
		t.Fatalf("corrupt file should not be pruned by PruneExpired: err=%v", err)
	}
}

func TestFileArchiveStore_PruneHonorsContextCancellation(t *testing.T) {
	dir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))

	cfg := host.DefaultFileArchiveStoreConfig()
	cfg.Dir = dir
	cfg.Retention = 24 * time.Hour
	cfg.AutoPruneInterval = time.Hour
	cfg.Clock = clk.Now

	store, err := host.NewFileArchiveStore(cfg)
	if err != nil {
		t.Fatalf("NewFileArchiveStore: %v", err)
	}

	k := host.SessionKey{Namespace: "ctx-ns", Name: "expired"}
	if _, err := store.Save(context.Background(), host.PersistedSession{
		SessionID: "sess_ctx",
		Key:       k,
		Archive:   host.ArchiveRecord{ArchivedAt: clk.Now(), Reason: host.ArchiveReasonManual, VMGeneration: 1},
	}, nil); err != nil {
		t.Fatalf("Save: %v", err)
	}

	clk.Advance(48 * time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	pruned, err := store.PruneExpired(ctx)
	if !errors.Is(err, context.Canceled) || pruned != 0 {
		t.Fatalf("PruneExpired(canceled) = (%d, %v), want (0, context.Canceled)", pruned, err)
	}

	// Because the canceled prune did not advance lastPrune, a subsequent Save within the
	// auto-prune window should still trigger lazy pruning and remove the expired archive.
	otherKey := host.SessionKey{Namespace: "ctx-ns", Name: "fresh"}
	if _, err := store.Save(context.Background(), host.PersistedSession{
		SessionID: "sess_fresh",
		Key:       otherKey,
		Archive:   host.ArchiveRecord{ArchivedAt: clk.Now(), Reason: host.ArchiveReasonManual, VMGeneration: 1},
	}, nil); err != nil {
		t.Fatalf("Save fresh: %v", err)
	}
	if got, err := store.Load(context.Background(), k); err != nil || got != nil {
		t.Fatalf("expired archive was not pruned on subsequent Save after canceled PruneExpired: got=%+v err=%v", got, err)
	}
}

func BenchmarkFileArchiveStore_PruneAndConcurrentLoad(b *testing.B) {
	const (
		numArchives = 150
		payloadSize = 1 << 20 // 1 MiB
	)

	bigBlob := json.RawMessage(`"` + strings.Repeat("a", payloadSize) + `"`)

	b.Run("PruneScan150x1MiB", func(b *testing.B) {
		dir := b.TempDir()
		clk := newFakeClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
		cfg := host.DefaultFileArchiveStoreConfig()
		cfg.Dir = dir
		cfg.Retention = 7 * 24 * time.Hour
		cfg.AutoPruneInterval = 0
		cfg.Clock = clk.Now

		store, err := host.NewFileArchiveStore(cfg)
		if err != nil {
			b.Fatalf("NewFileArchiveStore: %v", err)
		}
		for i := range numArchives {
			_, err := store.Save(context.Background(), host.PersistedSession{
				SessionID: fmt.Sprintf("sess_%d", i),
				Key:       host.SessionKey{Namespace: "bench-ns", Name: fmt.Sprintf("s-%03d", i)},
				Archive: host.ArchiveRecord{
					ArchivedAt:   clk.Now(),
					Reason:       host.ArchiveReasonIdleTTL,
					VMGeneration: 1,
					Snapshots:    map[string]json.RawMessage{"blob": bigBlob},
				},
			}, nil)
			if err != nil {
				b.Fatalf("Save %d: %v", i, err)
			}
		}

		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			n, err := store.PruneExpired(context.Background())
			if err != nil || n != 0 {
				b.Fatalf("PruneExpired = (%d, %v), want (0, nil)", n, err)
			}
		}
	})

	b.Run("PruningSaveAndConcurrentLoad150x1MiB", func(b *testing.B) {
		dir := b.TempDir()
		clk := newFakeClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
		cfg := host.DefaultFileArchiveStoreConfig()
		cfg.Dir = dir
		cfg.Retention = 365 * 24 * time.Hour
		cfg.AutoPruneInterval = time.Hour
		cfg.Clock = clk.Now

		store, err := host.NewFileArchiveStore(cfg)
		if err != nil {
			b.Fatalf("NewFileArchiveStore: %v", err)
		}

		// Seed 150 fresh 1 MiB archives (non-expired so each b.N iteration scans all 150).
		for i := range numArchives {
			_, err := store.Save(context.Background(), host.PersistedSession{
				SessionID: fmt.Sprintf("sess_%d", i),
				Key:       host.SessionKey{Namespace: "bench-ns", Name: fmt.Sprintf("s-%03d", i)},
				Archive: host.ArchiveRecord{
					ArchivedAt:   clk.Now(),
					Reason:       host.ArchiveReasonIdleTTL,
					VMGeneration: 1,
					Snapshots:    map[string]json.RawMessage{"blob": bigBlob},
				},
			}, nil)
			if err != nil {
				b.Fatalf("Save %d: %v", i, err)
			}
		}

		// Save a small hot key to Load concurrently during pruning Saves.
		hotKey := host.SessionKey{Namespace: "bench-hot", Name: "small"}
		if _, err := store.Save(context.Background(), host.PersistedSession{
			SessionID: "sess_hot",
			Key:       hotKey,
			Archive: host.ArchiveRecord{
				ArchivedAt:   clk.Now(),
				Reason:       host.ArchiveReasonManual,
				VMGeneration: 1,
			},
		}, nil); err != nil {
			b.Fatalf("Save hotKey: %v", err)
		}

		triggerKey := host.SessionKey{Namespace: "bench-hot", Name: "trigger"}
		var totalSaveDur, totalLoadDur time.Duration

		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			clk.Advance(2 * time.Hour)
			saveStart := time.Now()
			saveDone := make(chan error, 1)
			go func() {
				_, err := store.Save(context.Background(), host.PersistedSession{
					SessionID: "sess_trigger",
					Key:       triggerKey,
					Archive: host.ArchiveRecord{
						ArchivedAt:   clk.Now(),
						Reason:       host.ArchiveReasonManual,
						VMGeneration: 1,
					},
				}, nil)
				saveDone <- err
			}()

			// Give the pruning Save a brief moment to enter the prune scan, then run Load.
			time.Sleep(500 * time.Microsecond)
			loadStart := time.Now()
			loaded, err := store.Load(context.Background(), hotKey)
			loadDur := time.Since(loadStart)
			if err != nil || loaded == nil {
				b.Fatalf("concurrent Load failed: loaded=%v err=%v", loaded, err)
			}
			if err := <-saveDone; err != nil {
				b.Fatalf("pruning Save failed: %v", err)
			}
			totalSaveDur += time.Since(saveStart)
			totalLoadDur += loadDur
		}
		b.StopTimer()
		if b.N > 0 {
			b.ReportMetric(float64(totalSaveDur.Microseconds())/float64(b.N)/1000.0, "save_ms/op")
			b.ReportMetric(float64(totalLoadDur.Microseconds())/float64(b.N), "load_us/op")
		}
	})
}
