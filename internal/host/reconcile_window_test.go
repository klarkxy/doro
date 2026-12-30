package host_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/mode"
)

func TestFix425_DefaultModeVMArchivePopulatesResumeMetadata(t *testing.T) {
	wsDir := t.TempDir()
	subDir := filepath.Join(wsDir, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	rootGo := filepath.Join(wsDir, "a.go")
	subGo := filepath.Join(subDir, "a.go")
	if err := os.WriteFile(rootGo, []byte("package root\n"), 0o600); err != nil {
		t.Fatalf("write root a.go: %v", err)
	}
	if err := os.WriteFile(subGo, []byte("package sub\n"), 0o600); err != nil {
		t.Fatalf("write sub a.go: %v", err)
	}

	store, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{
		Dir:            t.TempDir(),
		SnapshotPolicy: host.DefaultSnapshotPolicy(),
	})
	if err != nil {
		t.Fatalf("NewFileArchiveStore: %v", err)
	}

	built, err := hostcap.Build(context.Background(), hostcap.HostCaps{FS: hostcap.FSReadWrite, Exec: true}, hostcap.ApplyOptions{
		WorkDirs:       []string{wsDir},
		ConfineWorkDir: true,
		TrustMode:      true,
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	defer built.Close()

	guard, err := pathguard.NewPathGuard([]string{wsDir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}

	key := host.SessionKey{Namespace: "fix425-default-vm", Name: "acp-or-mcp"}
	// Deliberately use default ModeVMFactory WITHOUT SnapshotMetadataProvider (MCP/ACP path).
	mgr, err := host.NewManager(host.Config{
		ArchiveStore:  store,
		DefaultCWD:    wsDir,
		DisableReaper: true,
		ModeOptions:   mode.Options{Modules: built.Registry},
		RestorePolicy: &host.RestorePolicy{
			ExpectedNamespace: key.Namespace,
			PathGuard:         guard,
			FallbackCWD:       wsDir,
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	startCall := `await ex.start("sh", ["-c", "sleep 30"], { name: "bg-srv" });`
	if runtime.GOOS == "windows" {
		startCall = `await ex.start("cmd", ["/c", "ping -n 30 127.0.0.1 >nul"], { name: "bg-srv" });`
	}

	// Turn 1: cd("sub"), write sub/a.go, start a background process.
	subRes, err := mgr.Submit(context.Background(), key, mode.Request{
		Code: `
			const ws = require("workspace");
			const fsp = require("node:fs/promises");
			const ex = require("exec");
			ws.cd("sub");
			await fsp.writeFile("a.go", "package sub\n// session write\n");
			` + startCall + `
			"started"
		`,
	}, host.SubmitOptions{WakePolicy: host.WakeTwoBeat})
	if err != nil || subRes.Result.Status != mode.StatusCompleted {
		t.Fatalf("turn 1 failed: err=%v res=%+v", err, subRes.Result)
	}

	// Mark unknown receipt via Manager API (as MCP/ACP does on interrupted mutating turn).
	mgr.MarkUnknownReceipt(key)

	// Archive session; VM teardown reaps bgproc while archive records pre-close metadata.
	if _, err := mgr.Archive(context.Background(), key, host.ArchiveReasonManual); err != nil {
		t.Fatalf("Archive: %v", err)
	}

	// Externally modify sub/a.go while archived.
	if err := os.WriteFile(subGo, []byte("package sub\n// external overwrite\n"), 0o600); err != nil {
		t.Fatalf("external edit sub/a.go: %v", err)
	}

	// Beat-1 wake must populate ReconcileReport with externally modified file, stopped bgproc, and unknown receipts!
	wakeRes, err := mgr.Submit(context.Background(), key, mode.Request{Code: `1 + 1`}, host.SubmitOptions{
		WakePolicy: host.WakeTwoBeat,
	})
	if err != nil {
		t.Fatalf("Beat-1 wake err: %v", err)
	}
	if !wakeRes.WokeFromArchive || wakeRes.CodeExecuted {
		t.Fatalf("expected Beat-1 wake without executing code, got %+v", wakeRes)
	}
	if wakeRes.Reconcile == nil {
		t.Fatalf("expected non-nil ReconcileReport on Beat-1 wake")
	}
	if len(wakeRes.Reconcile.ExternallyModified) != 1 {
		t.Fatalf("expected 1 ExternallyModified file (sub/a.go), got %+v", wakeRes.Reconcile.ExternallyModified)
	}
	if wakeRes.Reconcile.StoppedBGProcs < 1 {
		t.Fatalf("expected StoppedBGProcs >= 1, got %+v", wakeRes.Reconcile)
	}
	if !wakeRes.Reconcile.HadUnknownReceipts {
		t.Fatalf("expected HadUnknownReceipts == true, got %+v", wakeRes.Reconcile)
	}
}

func TestFix425_BindWindowCleanupReapsBGProcAndUsesVMGeneration(t *testing.T) {
	wsDir := t.TempDir()
	built, err := hostcap.Build(context.Background(), hostcap.HostCaps{FS: hostcap.FSReadWrite, Exec: true}, hostcap.ApplyOptions{
		WorkDirs:       []string{wsDir},
		ConfineWorkDir: true,
		TrustMode:      true,
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	defer built.Close()

	factory := host.ModeVMFactory(mode.Options{Modules: built.Registry})
	vm, err := factory(context.Background(), host.VMSpec{
		SessionID:    "sess-gen-7",
		VMGeneration: 7,
		CWD:          wsDir,
		InitialCWD:   wsDir,
	})
	if err != nil {
		t.Fatalf("ModeVMFactory: %v", err)
	}

	startCall := `const p = await require("exec").start("sh", ["-c", "sleep 30"], { name: "srv" }); p.id`
	if runtime.GOOS == "windows" {
		startCall = `const p = await require("exec").start("cmd", ["/c", "ping -n 30 127.0.0.1 >nul"], { name: "srv" }); p.id`
	}
	res, err := vm.Submit(context.Background(), mode.Request{Code: startCall})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("exec.start failed: err=%v res=%+v", err, res)
	}
	procID, _ := res.Value.(string)
	if !strings.HasPrefix(procID, "bg_7_") {
		t.Fatalf("expected bgproc id to carry VMGeneration=7 (bg_7_*), got %q", procID)
	}

	// Grab the bound WindowState before Close so we can assert its bgproc manager
	// reaped the child immediately on vm.Close() (while built.Registry stays alive).
	mvm, ok := vm.(*host.ModeVM)
	if !ok {
		t.Fatalf("expected *host.ModeVM, got %T", vm)
	}
	preMeta := mvm.ResumeMetadata(context.Background())
	if preMeta.HadRunningBGProcs != 1 {
		t.Fatalf("expected 1 running bgproc before vm.Close(), got %+v", preMeta)
	}

	if err := vm.Close(); err != nil {
		t.Fatalf("vm.Close(): %v", err)
	}

	postMeta := mvm.ResumeMetadata(context.Background())
	if postMeta.HadRunningBGProcs != 0 {
		t.Fatalf("expected 0 running bgprocs immediately after vm.Close() (before built.Close()), got %+v", postMeta)
	}
}

// Regression for 6575ec909773: archiving an already-closed (hard-interrupted /
// externally killed) physical VM must retain vmWindow and still capture
// host-side tracked files and HadUnknownReceipts into the persisted archive.
func TestArchiveAlreadyClosedVM_PreservesTrackedFilesAndUnknownReceipt(t *testing.T) {
	wsDir := t.TempDir()
	archDir := t.TempDir()
	aPath := filepath.Join(wsDir, "a.go")
	if err := os.WriteFile(aPath, []byte("package p\nconst v = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	built, err := hostcap.Build(context.Background(), hostcap.HostCaps{FS: hostcap.FSReadWrite}, hostcap.ApplyOptions{
		WorkDirs:       []string{wsDir},
		ConfineWorkDir: true,
		TrustMode:      true,
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	defer built.Close()

	store, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{Dir: archDir})
	if err != nil {
		t.Fatal(err)
	}
	guard, err := pathguard.NewPathGuard([]string{wsDir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	key := host.SessionKey{Namespace: "ns-dead-vm", Name: "s1"}

	var lastVM host.VM
	baseFactory := host.ModeVMFactory(mode.Options{Modules: built.Registry})
	mgr, err := host.NewManager(host.Config{
		MaxHotVMs:     2,
		DisableReaper: true,
		ArchiveStore:  store,
		DefaultCWD:    wsDir,
		VMFactory: func(ctx context.Context, spec host.VMSpec) (host.VM, error) {
			vm, vErr := baseFactory(ctx, spec)
			if vErr == nil {
				lastVM = vm
			}
			return vm, vErr
		},
		RestorePolicy: &host.RestorePolicy{
			ExpectedNamespace: key.Namespace,
			PathGuard:         guard,
			FallbackCWD:       wsDir,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	if _, err := mgr.Acquire(context.Background(), key, host.AcquireOptions{CWD: wsDir}); err != nil {
		t.Fatal(err)
	}
	// Write a.go and record an unknown receipt on the hot generation.
	res, err := mgr.Submit(context.Background(), key, mode.Request{
		Code: `await require("node:fs/promises").writeFile("a.go", "package p\nconst v = 2\n"); "ok"`,
	}, host.SubmitOptions{})
	if err != nil || res.Result.Status != mode.StatusCompleted {
		t.Fatalf("write a.go failed: err=%v res=%+v", err, res)
	}
	mgr.MarkUnknownReceipt(key)

	// Destroy the physical VM externally (simulating hard interrupt / crash before next turn).
	if lastVM == nil {
		t.Fatalf("expected lastVM to be recorded")
	}
	if err := lastVM.Close(); err != nil {
		t.Fatalf("lastVM.Close(): %v", err)
	}

	// Modify a.go externally on disk after VM death.
	if err := os.WriteFile(aPath, []byte("package p\nconst v = 999\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Trigger deadArchive via Submit (which detects closed VM, archives with vmAlreadyClosed=true,
	// then wakes a fresh VM) OR check the persisted archive directly via a fresh WakeTwoBeat.
	if _, err := mgr.Submit(context.Background(), key, mode.Request{Code: `"after-death"`}, host.SubmitOptions{}); err != nil {
		t.Fatalf("submit after dead VM: %v", err)
	}
	persisted, err := store.Load(context.Background(), key)
	if err != nil || persisted == nil {
		t.Fatalf("store.Load(%+v) = (%+v, %v)", key, persisted, err)
	}
	if !persisted.HadUnknownReceipts {
		t.Fatalf("dead-VM archive dropped HadUnknownReceipts: %+v", persisted)
	}
	foundA := false
	for _, tf := range persisted.TouchedFiles {
		if tf.Path == "a.go" || tf.DisplayPath == "a.go" {
			foundA = true
			break
		}
	}
	if !foundA {
		t.Fatalf("dead-VM archive dropped TouchedFiles a.go: %+v", persisted.TouchedFiles)
	}

	// Reconciling the persisted archive against disk must flag a.go as externally modified
	// and preserve HadUnknownReceipts.
	rec := host.ReconcileArchive(persisted, guard)
	if !rec.HadUnknownReceipts {
		t.Fatalf("ReconcileArchive lost HadUnknownReceipts: %+v", rec)
	}
	if len(rec.ExternallyModified) != 1 || rec.ExternallyModified[0] != "a.go" {
		t.Fatalf("ReconcileArchive ExternallyModified = %+v, want [a.go]", rec.ExternallyModified)
	}
}
