package host_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestReconcileArchive_ClassifiesAllStatesAndRejectsEscapes(t *testing.T) {
	wsDir := t.TempDir()
	outsideDir := t.TempDir()

	unchangedContent := []byte("package app\n// unchanged\n")
	modifiedOrig := []byte("package app\n// before archive\n")
	modifiedNow := []byte("package app\n// edited externally after archive\n")
	outsideContent := []byte("outside secret data")

	unchangedPath := filepath.Join(wsDir, "unchanged.go")
	modifiedPath := filepath.Join(wsDir, "modified.go")
	missingPath := filepath.Join(wsDir, "missing.go")
	recreatedPath := filepath.Join(wsDir, "recreated.go")
	outsidePath := filepath.Join(outsideDir, "escape.txt")
	if err := os.WriteFile(unchangedPath, unchangedContent, 0o600); err != nil {
		t.Fatalf("write unchanged.go: %v", err)
	}
	if err := os.WriteFile(modifiedPath, modifiedNow, 0o600); err != nil {
		t.Fatalf("write modified.go: %v", err)
	}
	if err := os.WriteFile(recreatedPath, []byte("recreated"), 0o600); err != nil {
		t.Fatalf("write recreated.go: %v", err)
	}
	if err := os.WriteFile(outsidePath, outsideContent, 0o600); err != nil {
		t.Fatalf("write outside escape.txt: %v", err)
	}

	// Optional symlink check (skipped on Windows without developer-mode symlink privilege).
	linkPath := filepath.Join(wsDir, "swapped_link.go")
	symlinkCreated := os.Symlink(outsidePath, linkPath) == nil

	guard, err := pathguard.NewPathGuard([]string{wsDir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatalf("pathguard.NewPathGuard: %v", err)
	}

	const synthSecret = "doro-synth-reconcile-secret-8899"
	scrubber := secrets.NewSecretScrubber(synthSecret)

	touched := []host.PersistedFileState{
		{Path: "unchanged.go", LastWrittenHash: sha256Hex(unchangedContent), ChangeType: "modified"},
		{Path: "modified.go", LastWrittenHash: sha256Hex(modifiedOrig), ChangeType: "modified"},
		{Path: missingPath, LastWrittenHash: sha256Hex([]byte("gone")), ChangeType: "created"},
		{Path: "deleted_still_gone.go", LastWrittenHash: "", ChangeType: "deleted"},
		{Path: "recreated.go", LastWrittenHash: "", ChangeType: "deleted"},
		{Path: outsidePath, LastWrittenHash: sha256Hex(outsideContent), ChangeType: "modified"},
	}
	if symlinkCreated {
		touched = append(touched, host.PersistedFileState{
			Path:            "swapped_link.go",
			LastWrittenHash: sha256Hex(outsideContent),
			ChangeType:      "modified",
		})
	}

	persisted := &host.PersistedSession{
		Key: host.SessionKey{Namespace: "ns", Name: "dev"},
		CWD: wsDir,
		Archive: host.ArchiveRecord{
			Bindings: []host.BindingSummary{
				{Name: "count", Type: "number", Restorable: true},
				{Name: "helperFn", Type: "function", Restorable: false, DroppedReason: "non-serializable " + synthSecret},
			},
		},
		TouchedFiles:       touched,
		HadRunningBGProcs:  2,
		HadUnknownReceipts: true,
	}

	rep := host.ReconcileArchiveWithRedactor(persisted, guard, scrubber)
	if !rep.HasIssues() {
		t.Fatal("expected ReconcileReport.HasIssues() == true")
	}
	if len(rep.Unchanged) != 2 {
		t.Fatalf("Unchanged = %v, want 2 (unchanged.go + deleted_still_gone.go)", rep.Unchanged)
	}
	if !slices.Contains(rep.ExternallyModified, "modified.go") || !slices.Contains(rep.ExternallyModified, "recreated.go") {
		t.Fatalf("ExternallyModified = %v, want modified.go and recreated.go", rep.ExternallyModified)
	}
	if len(rep.Missing) != 1 || !strings.HasSuffix(rep.Missing[0], "missing.go") {
		t.Fatalf("Missing = %v, want missing.go", rep.Missing)
	}
	wantOOB := 1
	if symlinkCreated {
		wantOOB = 2
	}
	if len(rep.OutOfBounds) != wantOOB {
		t.Fatalf("OutOfBounds = %v, want %d entries (outsidePath + optional symlink)", rep.OutOfBounds, wantOOB)
	}
	if rep.StoppedBGProcs != 2 || !rep.HadUnknownReceipts {
		t.Fatalf("unexpected runtime flags: StoppedBGProcs=%d HadUnknownReceipts=%v", rep.StoppedBGProcs, rep.HadUnknownReceipts)
	}
	if len(rep.UnrecoveredBindings) != 1 || strings.Contains(rep.UnrecoveredBindings[0], synthSecret) {
		t.Fatalf("unexpected/unredacted UnrecoveredBindings: %v", rep.UnrecoveredBindings)
	}

	notice := rep.Notice()
	for _, want := range []string{
		"externally modified",
		"modified.go",
		"Missing on disk",
		"2 background process(es) were terminated",
		"Unrecovered non-serializable bindings",
		"unknown-outcome host writes",
		"No previous writes or commands were automatically replayed",
	} {
		if !strings.Contains(notice, want) {
			t.Errorf("Notice() missing %q:\n%s", want, notice)
		}
	}
	if strings.Contains(notice, synthSecret) {
		t.Fatalf("Notice() leaked synthetic secret:\n%s", notice)
	}
}

func TestWakeTwoBeat_DiskReconciledResumeAndZeroCodeBeat1(t *testing.T) {
	wsDir := t.TempDir()
	archiveDir := t.TempDir()

	fileA := filepath.Join(wsDir, "a.go")
	fileB := filepath.Join(wsDir, "b.go")
	origA := []byte("package a // v1\n")
	origB := []byte("package b // v1\n")
	if err := os.WriteFile(fileA, origA, 0o600); err != nil {
		t.Fatalf("write a.go: %v", err)
	}
	if err := os.WriteFile(fileB, origB, 0o600); err != nil {
		t.Fatalf("write b.go: %v", err)
	}

	guard, err := pathguard.NewPathGuard([]string{wsDir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatalf("pathguard.NewPathGuard: %v", err)
	}

	store1, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{
		Dir:            archiveDir,
		SnapshotPolicy: host.DefaultSnapshotPolicy(),
	})
	if err != nil {
		t.Fatalf("NewFileArchiveStore 1: %v", err)
	}

	mgr1, err := host.NewManager(host.Config{
		ArchiveStore: store1,
		DefaultCWD:   wsDir,
		SnapshotMetadataProvider: func(_ context.Context, _ host.SessionKey, _ host.VM) host.ResumeMetadata {
			return host.ResumeMetadata{
				TouchedFiles: []host.PersistedFileState{
					{Path: "a.go", LastWrittenHash: sha256Hex(origA), ChangeType: "modified"},
					{Path: "b.go", LastWrittenHash: sha256Hex(origB), ChangeType: "created"},
				},
				HadRunningBGProcs:  1,
				HadUnknownReceipts: true,
			}
		},
		RestorePolicy: &host.RestorePolicy{
			PathGuard: guard,
		},
	})
	if err != nil {
		t.Fatalf("NewManager 1: %v", err)
	}

	key := host.SessionKey{Namespace: "dev-reconcile", Name: "main"}
	res1, err := mgr1.Submit(context.Background(), key, mode.Request{
		Code: `const keepNum = 42; const fn = () => 1; keepNum`,
	}, host.SubmitOptions{CWD: wsDir})
	if err != nil || res1.Result.Status != mode.StatusCompleted {
		t.Fatalf("initial Submit: res=%+v err=%v", res1, err)
	}

	// Shut down mgr1 cleanly so session archives to disk with ResumeMetadata + Bindings.
	if err := mgr1.Close(); err != nil {
		t.Fatalf("mgr1.Close: %v", err)
	}

	// Mutate disk externally while archived: modify a.go and delete b.go!
	if err := os.WriteFile(fileA, []byte("package a // user modified externally\n"), 0o600); err != nil {
		t.Fatalf("modify a.go externally: %v", err)
	}
	if err := os.Remove(fileB); err != nil {
		t.Fatalf("remove b.go externally: %v", err)
	}

	// Restart a brand-new Manager against the same FileArchiveStore.
	store2, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{
		Dir:            archiveDir,
		SnapshotPolicy: host.DefaultSnapshotPolicy(),
	})
	if err != nil {
		t.Fatalf("NewFileArchiveStore 2: %v", err)
	}
	mgr2, err := host.NewManager(host.Config{
		ArchiveStore: store2,
		DefaultCWD:   wsDir,
		RestorePolicy: &host.RestorePolicy{
			PathGuard: guard,
		},
	})
	if err != nil {
		t.Fatalf("NewManager 2: %v", err)
	}
	t.Cleanup(func() { _ = mgr2.Close() })

	// Beat 1 under WakeTwoBeat MUST execute ZERO code and report disk drift!
	beat1, err := mgr2.Submit(context.Background(), key, mode.Request{
		Code: `globalThis.shouldNotRunBeat1 = true; "executed"`,
	}, host.SubmitOptions{WakePolicy: host.WakeTwoBeat})
	if err != nil {
		t.Fatalf("Beat 1 Submit: %v", err)
	}
	if beat1.CodeExecuted || beat1.Result.Status != host.StatusSessionArchived || !beat1.WokeFromArchive {
		t.Fatalf("expected non-executing WakeTwoBeat Beat 1, got %+v", beat1)
	}
	if beat1.Reconcile == nil || !beat1.Reconcile.HasIssues() {
		t.Fatalf("expected populated ReconcileReport on Beat 1, got %+v", beat1.Reconcile)
	}
	if !slices.Contains(beat1.Reconcile.ExternallyModified, "a.go") {
		t.Fatalf("expected a.go in ExternallyModified, got %+v", beat1.Reconcile)
	}
	if !slices.Contains(beat1.Reconcile.Missing, "b.go") {
		t.Fatalf("expected b.go in Missing, got %+v", beat1.Reconcile)
	}
	if beat1.Reconcile.StoppedBGProcs != 1 || !beat1.Reconcile.HadUnknownReceipts {
		t.Fatalf("expected StoppedBGProcs=1 and HadUnknownReceipts=true, got %+v", beat1.Reconcile)
	}
	if !strings.Contains(beat1.Notice, "a.go") || !strings.Contains(beat1.Notice, "b.go") || !strings.Contains(beat1.Notice, "No previous writes or commands were automatically replayed") {
		t.Fatalf("Beat 1 notice missing reconciliation details:\n%s", beat1.Notice)
	}

	// SessionControl.Status() exposes LastReconcile right after Beat 1.
	st, err := mgr2.SessionControl(key).Status()
	if err != nil || st.LastReconcile == nil || !slices.Contains(st.LastReconcile.ExternallyModified, "a.go") {
		t.Fatalf("SessionControl.Status missing LastReconcile: st=%+v err=%v", st, err)
	}

	// Beat 2 executes normally and confirms Beat 1 code did NOT execute!
	beat2, err := mgr2.Submit(context.Background(), key, mode.Request{
		Code: `typeof globalThis.shouldNotRunBeat1`,
	}, host.SubmitOptions{WakePolicy: host.WakeTwoBeat})
	if err != nil {
		t.Fatalf("Beat 2 Submit: %v", err)
	}
	if !beat2.CodeExecuted || beat2.Result.Status != mode.StatusCompleted || beat2.Result.Value != "undefined" {
		t.Fatalf("Beat 2 expected shouldNotRunBeat1==='undefined', got %+v", beat2)
	}
}

func TestWindowLifecycle_ExplicitCloseDestroysStateAndExceptionsDoNotRollback(t *testing.T) {
	archiveDir := t.TempDir()
	store, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{
		Dir:            archiveDir,
		SnapshotPolicy: host.DefaultSnapshotPolicy(),
	})
	if err != nil {
		t.Fatalf("NewFileArchiveStore: %v", err)
	}
	mgr, err := host.NewManager(host.Config{ArchiveStore: store})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	key := host.SessionKey{Namespace: "lifecycle", Name: "dev"}

	// 1. Ordinary exception mid-turn preserves earlier partial JS mutations (no false rollback claim).
	resErr, _ := mgr.Submit(context.Background(), key, mode.Request{
		Code: `var partialState = "mutated_before_throw"; throw new Error("boom");`,
	}, host.SubmitOptions{})
	if resErr.Result.Status != mode.StatusRuntimeError {
		t.Fatalf("expected runtime_error, got %+v", resErr.Result)
	}
	if strings.Contains(strings.ToLower(resErr.Notice), "rolled back") {
		t.Fatalf("runtime error must never claim transactional rollback: %q", resErr.Notice)
	}
	resCheck, err := mgr.Submit(context.Background(), key, mode.Request{
		Code: `partialState`,
	}, host.SubmitOptions{})
	if err != nil || resCheck.Result.Value != "mutated_before_throw" {
		t.Fatalf("expected partialState to survive ordinary exception, got val=%v err=%v", resCheck.Result.Value, err)
	}

	// 2. Explicit CloseSession destroys JS variables and removes archive; recreating
	// the same name CANNOT read old objects.
	if err := mgr.CloseSession(context.Background(), key); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	recreated, err := mgr.Submit(context.Background(), key, mode.Request{
		Code: `typeof partialState`,
	}, host.SubmitOptions{WakePolicy: host.WakeTwoBeat})
	if err != nil {
		t.Fatalf("recreated Submit: %v", err)
	}
	if recreated.WokeFromArchive || !recreated.CodeExecuted || recreated.Result.Value != "undefined" {
		t.Fatalf("recreated session after explicit close must be brand new without old bindings: %+v", recreated)
	}
}

func TestFileArchiveStore_BackwardCompatibleWithV1ArchivesWithoutReconcileFields(t *testing.T) {
	archiveDir := t.TempDir()
	wsDir := t.TempDir()
	store, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{
		Dir:            archiveDir,
		SnapshotPolicy: host.DefaultSnapshotPolicy(),
	})
	if err != nil {
		t.Fatalf("NewFileArchiveStore: %v", err)
	}

	// Write a legacy v1 archive lacking touched_files / had_running_bg_procs / had_unknown_receipts.
	key := host.SessionKey{Namespace: "legacy_v1", Name: "alpha"}
	if _, err := store.Save(context.Background(), host.PersistedSession{
		SessionID:    "sess_legacy_1",
		Key:          key,
		VMGeneration: 1,
		TurnCount:    2,
		CWD:          wsDir,
		CreatedAt:    time.Now().Add(-time.Hour).UTC(),
		LastActiveAt: time.Now().Add(-time.Minute).UTC(),
		Archive: host.ArchiveRecord{
			ArchivedAt:   time.Now().UTC(),
			Reason:       host.ArchiveReasonHostShutdown,
			VMGeneration: 1,
		},
	}, nil); err != nil {
		t.Fatalf("seed archive: %v", err)
	}

	// Strip the new fields explicitly from the saved JSON on disk to prove exact v1 compatibility.
	var foundFile string
	_ = filepath.WalkDir(archiveDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr == nil && !d.IsDir() && strings.HasSuffix(d.Name(), ".json") {
			foundFile = path
		}
		return nil
	})
	if foundFile == "" {
		t.Fatal("expected persisted archive JSON file on disk")
	}
	rawBytes, err := os.ReadFile(foundFile)
	if err != nil {
		t.Fatalf("read archive JSON: %v", err)
	}
	var generic map[string]any
	if err := json.Unmarshal(rawBytes, &generic); err != nil {
		t.Fatalf("unmarshal generic archive: %v", err)
	}
	sessObj := generic["session"].(map[string]any)
	delete(sessObj, "touched_files")
	delete(sessObj, "had_running_bg_procs")
	delete(sessObj, "had_unknown_receipts")
	stripped, _ := json.Marshal(generic)
	if err := os.WriteFile(foundFile, stripped, 0o600); err != nil {
		t.Fatalf("rewrite legacy v1 JSON: %v", err)
	}

	mgr, err := host.NewManager(host.Config{ArchiveStore: store, DefaultCWD: wsDir})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	res, err := mgr.Submit(context.Background(), key, mode.Request{Code: "1 + 1"}, host.SubmitOptions{
		WakePolicy: host.WakeTwoBeat,
	})
	if err != nil {
		t.Fatalf("wake legacy v1 archive: %v", err)
	}
	if !res.WokeFromArchive || res.CodeExecuted || res.Result.Status != host.StatusSessionArchived {
		t.Fatalf("unexpected legacy v1 wake result: %+v", res)
	}
	if res.Reconcile != nil {
		t.Fatalf("expected nil Reconcile for empty legacy v1 archive, got %+v", res.Reconcile)
	}
	_ = runtime.GOOS
}

func TestReconcileArchive_ConfinedModeSanitizesOutOfBoundsHostPaths(t *testing.T) {
	wsDir := t.TempDir()
	outsideParent := t.TempDir()
	secretDir := filepath.Join(outsideParent, "host_secret_subdir_9981")
	if err := os.MkdirAll(secretDir, 0o700); err != nil {
		t.Fatalf("mkdir secretDir: %v", err)
	}
	outsideFile := filepath.Join(secretDir, "escape.txt")
	content := []byte("outside content")
	if err := os.WriteFile(outsideFile, content, 0o600); err != nil {
		t.Fatalf("write outsideFile: %v", err)
	}

	guard, err := pathguard.NewPathGuard([]string{wsDir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}

	persisted := &host.PersistedSession{
		Key: host.SessionKey{Namespace: "confined", Name: "sanitize"},
		CWD: wsDir,
		TouchedFiles: []host.PersistedFileState{
			{Path: outsideFile, LastWrittenHash: sha256Hex(content), ChangeType: "modified"},
		},
	}

	rep := host.ReconcileArchive(persisted, guard)
	if len(rep.OutOfBounds) != 1 || rep.OutOfBounds[0] != "escape.txt" {
		t.Fatalf("OutOfBounds = %v, want [escape.txt] (no raw host path)", rep.OutOfBounds)
	}
	if len(rep.Files) != 1 || rep.Files[0].Path != "escape.txt" || rep.Files[0].Status != host.FileOutOfBounds {
		t.Fatalf("Files = %+v, want sanitized basename escape.txt", rep.Files)
	}
	notice := rep.Notice()
	if strings.Contains(notice, "host_secret_subdir_9981") || strings.Contains(notice, outsideParent) {
		t.Fatalf("Notice() leaked raw host directory under confined mode:\n%s", notice)
	}

	// Verify end-to-end Manager WakeTwoBeat and SessionControl.Status().LastReconcile
	// never expose the host directory either.
	archiveDir := t.TempDir()
	store, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{
		Dir:            archiveDir,
		SnapshotPolicy: host.DefaultSnapshotPolicy(),
	})
	if err != nil {
		t.Fatalf("NewFileArchiveStore: %v", err)
	}
	mgr1, err := host.NewManager(host.Config{
		ArchiveStore: store,
		DefaultCWD:   wsDir,
		SnapshotMetadataProvider: func(_ context.Context, _ host.SessionKey, _ host.VM) host.ResumeMetadata {
			return host.ResumeMetadata{
				TouchedFiles: []host.PersistedFileState{
					{Path: outsideFile, LastWrittenHash: sha256Hex(content), ChangeType: "modified"},
				},
			}
		},
		RestorePolicy: &host.RestorePolicy{PathGuard: guard},
	})
	if err != nil {
		t.Fatalf("NewManager 1: %v", err)
	}
	key := host.SessionKey{Namespace: "confined", Name: "mgr"}
	if _, err := mgr1.Submit(context.Background(), key, mode.Request{Code: "1"}, host.SubmitOptions{CWD: wsDir}); err != nil {
		t.Fatalf("mgr1.Submit: %v", err)
	}
	if err := mgr1.Close(); err != nil {
		t.Fatalf("mgr1.Close: %v", err)
	}

	store2, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{
		Dir:            archiveDir,
		SnapshotPolicy: host.DefaultSnapshotPolicy(),
	})
	if err != nil {
		t.Fatalf("NewFileArchiveStore 2: %v", err)
	}
	mgr2, err := host.NewManager(host.Config{
		ArchiveStore:  store2,
		DefaultCWD:    wsDir,
		RestorePolicy: &host.RestorePolicy{PathGuard: guard},
	})
	if err != nil {
		t.Fatalf("NewManager 2: %v", err)
	}
	t.Cleanup(func() { _ = mgr2.Close() })

	beat1, err := mgr2.Submit(context.Background(), key, mode.Request{Code: "2"}, host.SubmitOptions{WakePolicy: host.WakeTwoBeat})
	if err != nil {
		t.Fatalf("Beat 1 Submit: %v", err)
	}
	if beat1.Reconcile == nil || !slices.Equal(beat1.Reconcile.OutOfBounds, []string{"escape.txt"}) {
		t.Fatalf("Beat 1 OutOfBounds = %+v, want [escape.txt]", beat1.Reconcile)
	}
	if strings.Contains(beat1.Notice, "host_secret_subdir_9981") || strings.Contains(beat1.Notice, outsideParent) {
		t.Fatalf("Beat 1 Notice leaked host path:\n%s", beat1.Notice)
	}
	st, err := mgr2.SessionControl(key).Status()
	if err != nil || st.LastReconcile == nil || !slices.Equal(st.LastReconcile.OutOfBounds, []string{"escape.txt"}) {
		t.Fatalf("Status().LastReconcile = %+v (err=%v), want sanitized [escape.txt]", st.LastReconcile, err)
	}
}

func TestReconcileArchive_WorkspaceRelativeTouchedFilesAfterSubdirCD(t *testing.T) {
	wsDir := t.TempDir()
	pkgDir := filepath.Join(wsDir, "pkg")
	subDir := filepath.Join(wsDir, "sub")
	if err := os.MkdirAll(pkgDir, 0o700); err != nil {
		t.Fatalf("mkdir pkg: %v", err)
	}
	if err := os.MkdirAll(subDir, 0o700); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}

	appBytes := []byte("package pkg\n")
	localBytes := []byte("package sub\n")
	if err := os.WriteFile(filepath.Join(pkgDir, "app.go"), appBytes, 0o600); err != nil {
		t.Fatalf("write pkg/app.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "local.go"), localBytes, 0o600); err != nil {
		t.Fatalf("write sub/local.go: %v", err)
	}

	guard, err := pathguard.NewPathGuard([]string{wsDir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}

	// Simulate session archived after cd("sub"), while filediff.Tracker recorded
	// workspace-root-relative "pkg/app.go" alongside CWD-relative "local.go".
	persisted := &host.PersistedSession{
		Key: host.SessionKey{Namespace: "rel", Name: "cdsub"},
		CWD: subDir,
		TouchedFiles: []host.PersistedFileState{
			{Path: "pkg/app.go", LastWrittenHash: sha256Hex(appBytes), ChangeType: "modified"},
			{Path: "local.go", LastWrittenHash: sha256Hex(localBytes), ChangeType: "created"},
		},
	}

	rep := host.ReconcileArchive(persisted, guard)
	if rep.HasIssues() {
		t.Fatalf("expected no reconciliation issues after subdir cd, got %+v", rep)
	}
	if len(rep.Unchanged) != 2 {
		t.Fatalf("Unchanged = %v, want both pkg/app.go and local.go", rep.Unchanged)
	}
}

func TestReconcileArchive_RejectsSymlinksAndNonRegularAcrossGuardModes(t *testing.T) {
	wsDir := t.TempDir()
	outsideDir := t.TempDir()

	realContent := []byte("real workspace file")
	outsideContent := []byte("outside file")
	realFile := filepath.Join(wsDir, "real.go")
	outsideFile := filepath.Join(outsideDir, "app.go")
	dirReplacement := filepath.Join(wsDir, "was_file_now_dir.go")
	if err := os.WriteFile(realFile, realContent, 0o600); err != nil {
		t.Fatalf("write real.go: %v", err)
	}
	if err := os.WriteFile(outsideFile, outsideContent, 0o600); err != nil {
		t.Fatalf("write outside app.go: %v", err)
	}
	if err := os.MkdirAll(dirReplacement, 0o700); err != nil {
		t.Fatalf("mkdir dirReplacement: %v", err)
	}

	// 1. Non-regular entry (directory replacing file) runs unconditionally on all OSes.
	unconfinedGuard, err := pathguard.NewPathGuard([]string{wsDir}, false, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard unconfined: %v", err)
	}
	confinedGuard, err := pathguard.NewPathGuard([]string{wsDir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard confined: %v", err)
	}

	t.Run("non_regular_dir", func(t *testing.T) {
		dirRep := host.ReconcileArchive(&host.PersistedSession{
			CWD: wsDir,
			TouchedFiles: []host.PersistedFileState{
				{Path: "was_file_now_dir.go", LastWrittenHash: sha256Hex(realContent), ChangeType: "modified"},
			},
		}, unconfinedGuard)
		if len(dirRep.ExternallyModified) != 1 {
			t.Fatalf("expected directory replacement to classify as ExternallyModified, got %+v", dirRep)
		}
	})

	// 2. On Windows, NTFS directory junctions (mklink /J) work without elevation
	// and directly exercise intermediate reparse-point rejection across all guard modes.
	if runtime.GOOS == "windows" {
		t.Run("windows_ntfs_junction_intermediate", func(t *testing.T) {
			junctionDir := filepath.Join(wsDir, "junction_sub")
			cmd := exec.Command("cmd", "/c", "mklink", "/J", junctionDir, outsideDir)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Skipf("mklink /J unavailable: %v (%s)", err, string(out))
			}
			t.Cleanup(func() { _ = os.Remove(junctionDir) })

			persisted := &host.PersistedSession{
				CWD: wsDir,
				TouchedFiles: []host.PersistedFileState{
					{Path: "real.go", LastWrittenHash: sha256Hex(realContent), ChangeType: "modified"},
					{Path: "junction_sub/app.go", LastWrittenHash: sha256Hex(outsideContent), ChangeType: "modified"},
				},
			}
			for _, tc := range []struct {
				name  string
				guard *pathguard.PathGuard
			}{
				{name: "confined_guard", guard: confinedGuard},
				{name: "unconfined_guard", guard: unconfinedGuard},
				{name: "nil_guard", guard: nil},
			} {
				t.Run(tc.name, func(t *testing.T) {
					rep := host.ReconcileArchive(persisted, tc.guard)
					if len(rep.Unchanged) != 1 {
						t.Fatalf("%s: Unchanged = %v, want [real.go]", tc.name, rep.Unchanged)
					}
					if len(rep.OutOfBounds) != 1 {
						t.Fatalf("%s: OutOfBounds = %v (files=%+v), want 1 rejected NTFS junction", tc.name, rep.OutOfBounds, rep.Files)
					}
				})
			}
		})
	}

	// 3. Symlink / intermediate-symlink checks across confined, unconfined, and nil guard.
	t.Run("symlinks", func(t *testing.T) {
		subLink := filepath.Join(wsDir, "sub_link")
		if err := os.Symlink(outsideDir, subLink); err != nil {
			t.Skipf("symlink creation unavailable in this environment: %v", err)
		}
		inWSLink := filepath.Join(wsDir, "in_ws_link.go")
		if err := os.Symlink(realFile, inWSLink); err != nil {
			t.Fatalf("create in-workspace symlink: %v", err)
		}
		danglingLink := filepath.Join(wsDir, "dangling_link.go")
		if err := os.Symlink(filepath.Join(wsDir, "does_not_exist.go"), danglingLink); err != nil {
			t.Fatalf("create dangling symlink: %v", err)
		}

		persisted := &host.PersistedSession{
			CWD: wsDir,
			TouchedFiles: []host.PersistedFileState{
				{Path: "real.go", LastWrittenHash: sha256Hex(realContent), ChangeType: "modified"},
				{Path: "sub_link/app.go", LastWrittenHash: sha256Hex(outsideContent), ChangeType: "modified"},
				{Path: "in_ws_link.go", LastWrittenHash: sha256Hex(realContent), ChangeType: "modified"},
				{Path: "dangling_link.go", LastWrittenHash: sha256Hex(realContent), ChangeType: "modified"},
			},
		}

		for _, tc := range []struct {
			name  string
			guard *pathguard.PathGuard
		}{
			{name: "confined_guard", guard: confinedGuard},
			{name: "unconfined_guard", guard: unconfinedGuard},
			{name: "nil_guard", guard: nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rep := host.ReconcileArchive(persisted, tc.guard)
				if len(rep.Unchanged) != 1 {
					t.Fatalf("%s: Unchanged = %v, want [real.go]", tc.name, rep.Unchanged)
				}
				if len(rep.OutOfBounds) != 3 {
					t.Fatalf("%s: OutOfBounds = %v (files=%+v), want 3 rejected symlinks (intermediate, direct in-ws, dangling)", tc.name, rep.OutOfBounds, rep.Files)
				}
			})
		}
	})
}

func TestArchiveResumeMetadata_PerGenerationResetDedupCapAndBeat1Preservation(t *testing.T) {
	wsDir := t.TempDir()
	archiveDir := t.TempDir()

	fileA := filepath.Join(wsDir, "a.go")
	fileB := filepath.Join(wsDir, "b.go")
	v1A := []byte("package a // gen1\n")
	v2A := []byte("package a // gen2\n")
	v1B := []byte("package b // gen2\n")
	if err := os.WriteFile(fileA, v1A, 0o600); err != nil {
		t.Fatalf("write a.go: %v", err)
	}
	if err := os.WriteFile(fileB, v1B, 0o600); err != nil {
		t.Fatalf("write b.go: %v", err)
	}

	guard, err := pathguard.NewPathGuard([]string{wsDir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}

	nextMeta := host.ResumeMetadata{
		TouchedFiles: []host.PersistedFileState{
			{Path: "a.go", LastWrittenHash: sha256Hex(v1A), ChangeType: "modified"},
		},
		HadRunningBGProcs:  2,
		HadUnknownReceipts: true,
	}

	newMgr := func() *host.Manager {
		store, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{
			Dir:            archiveDir,
			SnapshotPolicy: host.DefaultSnapshotPolicy(),
		})
		if err != nil {
			t.Fatalf("NewFileArchiveStore: %v", err)
		}
		mgr, err := host.NewManager(host.Config{
			ArchiveStore: store,
			DefaultCWD:   wsDir,
			SnapshotMetadataProvider: func(_ context.Context, _ host.SessionKey, _ host.VM) host.ResumeMetadata {
				return nextMeta
			},
			RestorePolicy: &host.RestorePolicy{PathGuard: guard},
		})
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		return mgr
	}

	key := host.SessionKey{Namespace: "multi-gen", Name: "main"}

	// Gen 1: run a turn and archive with HadRunningBGProcs=2, HadUnknownReceipts=true.
	mgr1 := newMgr()
	if _, err := mgr1.Submit(context.Background(), key, mode.Request{Code: "1"}, host.SubmitOptions{CWD: wsDir}); err != nil {
		t.Fatalf("Gen 1 Submit: %v", err)
	}
	if err := mgr1.Close(); err != nil {
		t.Fatalf("mgr1.Close: %v", err)
	}

	// Gen 2 Beat 1: wake under WakeTwoBeat, then immediately close WITHOUT executing
	// Beat 2. Prior unacknowledged runtime flags MUST be preserved!
	nextMeta = host.ResumeMetadata{}
	mgr2 := newMgr()
	beat1Gen2, err := mgr2.Submit(context.Background(), key, mode.Request{Code: "should_not_run"}, host.SubmitOptions{WakePolicy: host.WakeTwoBeat})
	if err != nil || beat1Gen2.CodeExecuted {
		t.Fatalf("Gen 2 Beat 1: res=%+v err=%v", beat1Gen2, err)
	}
	if beat1Gen2.Reconcile == nil || beat1Gen2.Reconcile.StoppedBGProcs != 2 || !beat1Gen2.Reconcile.HadUnknownReceipts {
		t.Fatalf("Gen 2 Beat 1 expected prior flags, got %+v", beat1Gen2.Reconcile)
	}
	if err := mgr2.Close(); err != nil {
		t.Fatalf("mgr2.Close: %v", err)
	}

	// Gen 3 Beat 1: flags from Gen 1 must still be intact because Gen 2 never executed.
	mgr3 := newMgr()
	beat1Gen3, err := mgr3.Submit(context.Background(), key, mode.Request{Code: "still_not_run"}, host.SubmitOptions{WakePolicy: host.WakeTwoBeat})
	if err != nil || beat1Gen3.CodeExecuted {
		t.Fatalf("Gen 3 Beat 1: res=%+v err=%v", beat1Gen3, err)
	}
	if beat1Gen3.Reconcile == nil || beat1Gen3.Reconcile.StoppedBGProcs != 2 || !beat1Gen3.Reconcile.HadUnknownReceipts {
		t.Fatalf("Gen 3 Beat 1 lost preserved flags after unexecuted Beat-1 re-archive: %+v", beat1Gen3.Reconcile)
	}

	// Gen 3 Beat 2: execute a clean turn (0 bg procs, no unknown receipts), update a.go -> v2
	// and add b.go -> v1, plus test dedup + cap above MaxPersistedTouchedFiles.
	if err := os.WriteFile(fileA, v2A, 0o600); err != nil {
		t.Fatalf("write a.go v2: %v", err)
	}
	nextMeta = host.ResumeMetadata{
		TouchedFiles: []host.PersistedFileState{
			{Path: "a.go", LastWrittenHash: sha256Hex(v2A), ChangeType: "modified"},
			{Path: "./a.go", LastWrittenHash: sha256Hex(v2A), ChangeType: "modified"},
			{Path: "b.go", LastWrittenHash: sha256Hex(v1B), ChangeType: "created"},
		},
		HadRunningBGProcs:  0,
		HadUnknownReceipts: false,
	}
	beat2Gen3, err := mgr3.Submit(context.Background(), key, mode.Request{Code: "40 + 2"}, host.SubmitOptions{WakePolicy: host.WakeTwoBeat})
	if err != nil || !beat2Gen3.CodeExecuted || beat2Gen3.Result.Status != mode.StatusCompleted {
		t.Fatalf("Gen 3 Beat 2: res=%+v err=%v", beat2Gen3, err)
	}
	if err := mgr3.Close(); err != nil {
		t.Fatalf("mgr3.Close: %v", err)
	}

	// Gen 4 Beat 1: stale Gen 1 flags MUST be cleared (0 / false), a.go MUST be
	// deduplicated to its latest v2 hash (unchanged, not duplicate), and b.go unchanged.
	mgr4 := newMgr()
	t.Cleanup(func() { _ = mgr4.Close() })
	beat1Gen4, err := mgr4.Submit(context.Background(), key, mode.Request{Code: "noop"}, host.SubmitOptions{WakePolicy: host.WakeTwoBeat})
	if err != nil || beat1Gen4.CodeExecuted {
		t.Fatalf("Gen 4 Beat 1: res=%+v err=%v", beat1Gen4, err)
	}
	if beat1Gen4.Reconcile == nil {
		t.Fatalf("Gen 4 Beat 1 expected Reconcile report for touched files")
	}
	if beat1Gen4.Reconcile.StoppedBGProcs != 0 || beat1Gen4.Reconcile.HadUnknownReceipts {
		t.Fatalf("Gen 4 Beat 1 leaked stale Gen 1 runtime flags: %+v", beat1Gen4.Reconcile)
	}
	if len(beat1Gen4.Reconcile.Files) != 2 || len(beat1Gen4.Reconcile.Unchanged) != 2 || beat1Gen4.Reconcile.HasIssues() {
		t.Fatalf("Gen 4 Beat 1 expected 2 deduplicated unchanged files, got %+v", beat1Gen4.Reconcile)
	}

	// Cap test: more than MaxPersistedTouchedFiles distinct paths are bounded cleanly.
	many := make([]host.PersistedFileState, 0, host.MaxPersistedTouchedFiles+100)
	for i := range host.MaxPersistedTouchedFiles + 100 {
		many = append(many, host.PersistedFileState{
			Path:            fmt.Sprintf("dir/file_%04d.go", i),
			LastWrittenHash: "deadbeef",
			ChangeType:      "modified",
		})
	}
	capRep := host.ReconcileArchive(&host.PersistedSession{
		CWD:          wsDir,
		TouchedFiles: many,
	}, guard)
	if len(capRep.Files) != host.MaxPersistedTouchedFiles {
		t.Fatalf("ReconcileArchive Files len = %d, want capped at %d", len(capRep.Files), host.MaxPersistedTouchedFiles)
	}
	if !strings.HasSuffix(capRep.Files[len(capRep.Files)-1].Path, fmt.Sprintf("file_%04d.go", host.MaxPersistedTouchedFiles+99)) {
		t.Fatalf("cap did not retain latest touched files: last=%+v", capRep.Files[len(capRep.Files)-1])
	}
}
