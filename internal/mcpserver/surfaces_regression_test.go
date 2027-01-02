package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/receipts"
)

// TestMCPServer_ConfigApprovalEnforcedOnBackgroundTimers verifies finding #9 (8ef3b60fc51f):
// When Config.Approval is set on the Server (e.g. ModeReadOnly) while the provided
// hostcap registry has no module-level approval engine, background timers running
// AFTER the foreground run_code turn finishes MUST still obey Config.Approval.
func TestMCPServer_ConfigApprovalEnforcedOnBackgroundTimers(t *testing.T) {
	wsDir := t.TempDir()
	buildRes, err := hostcap.Build(context.Background(), hostcap.HostCaps{FS: hostcap.FSReadWrite}, hostcap.ApplyOptions{
		TrustMode:      true,
		WorkDirs:       []string{wsDir},
		ConfineWorkDir: true,
		Approval:       nil, // Permissive registry; only Server Config.Approval restricts!
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	defer buildRes.Close()

	srv, err := New(Config{
		TrustMode:      true,
		Modules:        buildRes.Registry,
		HostCaps:       hostcap.HostCaps{FS: hostcap.FSReadWrite},
		WorkDirs:       []string{wsDir},
		ConfineWorkDir: true,
		DisableReaper:  true,
		Approval:       &approval.Engine{Mode: approval.ModeReadOnly},
	})
	if err != nil {
		t.Fatalf("mcpserver.New: %v", err)
	}
	defer srv.Close()

	ctx := context.Background()
	_, out1, err := srv.handleRunCode(ctx, nil, RunCodeInput{
		Session: "bg-approval",
		Code: `
globalThis.__bgWriteErr = "";
setTimeout(() => {
  require("node:fs/promises").writeFile("bg_escape.txt", "should-not-write", "utf8").catch(e => {
    globalThis.__bgWriteErr = String(e);
  });
}, 25);
"scheduled";
`,
	})
	if err != nil || out1.Status != "completed" {
		t.Fatalf("turn 1 = (%+v, %v)", out1, err)
	}

	// Wait for background timer to fire after turn 1 has completed.
	time.Sleep(150 * time.Millisecond)

	if _, statErr := os.Stat(filepath.Join(wsDir, "bg_escape.txt")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("background timer bypassed Config.Approval ModeReadOnly and created bg_escape.txt (statErr=%v)", statErr)
	}

	_, out2, err := srv.handleRunCode(ctx, nil, RunCodeInput{
		Session: "bg-approval",
		Code:    `globalThis.__bgWriteErr`,
	})
	if err != nil || out2.Status != "completed" {
		t.Fatalf("turn 2 = (%+v, %v)", out2, err)
	}
	errStr, _ := out2.Result.(string)
	if !strings.Contains(strings.ToLower(errStr), "denied") && !strings.Contains(strings.ToLower(errStr), "readonly") && !strings.Contains(strings.ToLower(errStr), "erofs") {
		t.Fatalf("expected readonly/denied error from background timer, got %q", errStr)
	}
}

// TestMCPServer_ArchiveReconcileAfterCDChecksCorrectSubdirFile verifies finding #10 (df9b4779bd86):
// When a named session executes cd("sub"); await fs.write("a.txt", "new") in a workspace
// that ALSO has root a.txt, archiving must record "sub/a.txt" (not "a.txt"), and waking
// after external modification of sub/a.txt must report sub/a.txt as externally modified
// rather than checking unchanged root a.txt.
func TestMCPServer_ArchiveReconcileAfterCDChecksCorrectSubdirFile(t *testing.T) {
	wsDir := t.TempDir()
	subDir := filepath.Join(wsDir, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rootA := filepath.Join(wsDir, "a.txt")
	if err := os.WriteFile(rootA, []byte("root-unchanged\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	archiveDir := t.TempDir()
	buildRes, err := hostcap.Build(context.Background(), hostcap.HostCaps{FS: hostcap.FSReadWrite}, hostcap.ApplyOptions{
		TrustMode:      true,
		WorkDirs:       []string{wsDir},
		ConfineWorkDir: true,
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	defer buildRes.Close()

	srv, err := New(Config{
		TrustMode:      true,
		Modules:        buildRes.Registry,
		HostCaps:       hostcap.HostCaps{FS: hostcap.FSReadWrite},
		WorkDirs:       []string{wsDir},
		ConfineWorkDir: true,
		DisableReaper:  true,
		ArchiveDir:     archiveDir,
	})
	if err != nil {
		t.Fatalf("mcpserver.New: %v", err)
	}
	defer srv.Close()

	ctx := context.Background()
	_, out1, err := srv.handleRunCode(ctx, nil, RunCodeInput{
		Session: "cd-reconcile",
		Code: `
cd("sub");
await require("node:fs/promises").writeFile("a.txt", "new-in-sub\n", "utf8");
"written";
`,
	})
	if err != nil || out1.Status != "completed" {
		t.Fatalf("turn 1 = (%+v, %v)", out1, err)
	}

	// Archive the session.
	key := host.SessionKey{Namespace: srv.Namespace(), Name: "cd-reconcile"}
	if _, err := srv.HostManager().Archive(ctx, key, host.ArchiveReasonManual); err != nil {
		t.Fatalf("Archive: %v", err)
	}
	persisted, err := srv.archiveStore.Load(ctx, key)
	if err != nil || persisted == nil {
		t.Fatalf("archiveStore.Load = (%+v, %v)", persisted, err)
	}
	if len(persisted.TouchedFiles) != 1 {
		t.Fatalf("persisted.TouchedFiles = %+v, want 1 entry", persisted.TouchedFiles)
	}
	if persisted.TouchedFiles[0].Path != "sub/a.txt" {
		t.Fatalf("persisted TouchedFiles[0].Path = %q, want %q (must not collapse to root a.txt)", persisted.TouchedFiles[0].Path, "sub/a.txt")
	}

	// Externally modify root a.txt first: reconcile must NOT falsely flag sub/a.txt!
	if err := os.WriteFile(filepath.Join(wsDir, "a.txt"), []byte("root-changed-only\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Now also externally modify sub/a.txt and verify reconcile hashes sub/a.txt (not root a.txt).
	const extSubContent = "external-edit-in-sub\n"
	if err := os.WriteFile(filepath.Join(subDir, "a.txt"), []byte(extSubContent), 0o600); err != nil {
		t.Fatal(err)
	}
	wantSubHash := sha256.Sum256([]byte(extSubContent))
	wantSubHex := hex.EncodeToString(wantSubHash[:])

	// Wake the session (Beat 1) and verify reconcile flags sub/a.txt with its exact disk hash!
	_, wakeOut, err := srv.handleRunCode(ctx, nil, RunCodeInput{
		Session: "cd-reconcile",
		Code:    `1 + 1`,
	})
	if err != nil {
		t.Fatalf("wake call error: %v", err)
	}
	if wakeOut.Reconcile == nil {
		t.Fatalf("expected non-nil Reconcile report on wake, got %+v", wakeOut)
	}
	if len(wakeOut.Reconcile.ExternallyModified) != 1 || len(wakeOut.Reconcile.Files) != 1 {
		t.Fatalf("expected 1 externally modified file, got reconcile=%+v", wakeOut.Reconcile)
	}
	if wakeOut.Reconcile.Files[0].CurrentHash != wantSubHex {
		t.Fatalf("reconcile hashed wrong file: got CurrentHash=%q, want sub/a.txt hash %q (reconcile=%+v)",
			wakeOut.Reconcile.Files[0].CurrentHash, wantSubHex, wakeOut.Reconcile)
	}
}

// persistedArchivePath returns a stable, collision-free path identity for
// host.PersistedFileState: PrimaryRoot-relative slash path when canonicalAbs
// lies inside PrimaryRoot (preserving confinement privacy and avoiding cd()
// ambiguity), or canonical absolute path for secondary/unconfined workdirs.
func persistedArchivePath(canonicalAbs, displayPath, activeCWD string, guard *pathguard.PathGuard) string {
	abs := strings.TrimSpace(canonicalAbs)
	if abs == "" {
		disp := strings.TrimSpace(displayPath)
		if disp == "" {
			return ""
		}
		if filepath.IsAbs(disp) {
			abs = filepath.Clean(disp)
		} else if base := strings.TrimSpace(activeCWD); base != "" {
			if guard != nil {
				if resolved, _, _, err := guard.ResolvePathFrom(base, disp, false); err == nil {
					abs = filepath.Clean(resolved)
				}
			}
			if abs == "" {
				abs = filepath.Clean(filepath.Join(base, filepath.FromSlash(disp)))
			}
		} else {
			return filepath.ToSlash(disp)
		}
	}
	cleanAbs := filepath.Clean(abs)
	if guard != nil {
		if root := strings.TrimSpace(guard.PrimaryRoot()); root != "" {
			if rel, err := filepath.Rel(root, cleanAbs); err == nil && rel != "" && rel != "." &&
				rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
				return filepath.ToSlash(rel)
			}
		}
	}
	return filepath.ToSlash(cleanAbs)
}

// TestPersistedArchivePath_PrimaryAndSecondaryRoots verifies persistedArchivePath
// keeps PrimaryRoot-relative paths distinct across subdirs and preserves canonical
// paths for secondary workdirs.
func TestPersistedArchivePath_PrimaryAndSecondaryRoots(t *testing.T) {
	root1 := host.ResolveWorkspaceDir(t.TempDir())
	root2 := host.ResolveWorkspaceDir(t.TempDir())
	guard, err := pathguard.NewPathGuard([]string{root1, root2}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if got := persistedArchivePath(filepath.Join(root1, "sub", "a.txt"), "a.txt", filepath.Join(root1, "sub"), guard); got != "sub/a.txt" {
		t.Fatalf("primary subdir path = %q, want %q", got, "sub/a.txt")
	}
	secFile := filepath.Join(root2, "a.txt")
	if got := persistedArchivePath(secFile, "a.txt", root2, guard); filepath.Clean(got) != filepath.Clean(secFile) {
		t.Fatalf("secondary root path = %q, want %q", got, filepath.ToSlash(secFile))
	}
}

// TestMCPServer_DiffSummaryExcludesDryRunAndMissingRemove verifies finding #11 (029e3daaa67e):
// dryRun writes/edits and fs.remove on non-existent files must NOT appear in diff_summary.
func TestMCPServer_DiffSummaryExcludesDryRunAndMissingRemove(t *testing.T) {
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, "seed.txt"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	buildRes, err := hostcap.Build(context.Background(), hostcap.HostCaps{FS: hostcap.FSReadWrite}, hostcap.ApplyOptions{
		TrustMode:      true,
		WorkDirs:       []string{wsDir},
		ConfineWorkDir: true,
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	defer buildRes.Close()

	srv, err := New(Config{
		TrustMode:      true,
		Modules:        buildRes.Registry,
		HostCaps:       hostcap.HostCaps{FS: hostcap.FSReadWrite},
		WorkDirs:       []string{wsDir},
		ConfineWorkDir: true,
		DisableReaper:  true,
	})
	if err != nil {
		t.Fatalf("mcpserver.New: %v", err)
	}
	defer srv.Close()

	_, out, err := srv.handleRunCode(context.Background(), nil, RunCodeInput{
		Session: "dry-and-missing",
		Code: `
const { edit } = require("doro/edit");
const fsp = require("node:fs/promises");
await edit("seed.txt", { target: "hello", replacement: "world", dryRun: true });
await fsp.rm("missing.txt", { force: true });
"noop";
`,
	})
	if err != nil || out.Status != "completed" {
		t.Fatalf("run_code = (%+v, %v)", out, err)
	}
	if out.DiffSummary != nil {
		t.Fatalf("expected nil DiffSummary for dryRun + missing remove, got %+v", out.DiffSummary)
	}

	// Verify unit-level buildDiffSummary also excludes non-mutating / no-diff receipts
	// even when MutatedPaths contains legacy entries on non-truncated summaries.
	ds := buildDiffSummary(receipts.TurnSummary{
		Total:        2,
		Completed:    2,
		MutatedPaths: []string{"dry.txt", "missing.txt"},
		Items: []receipts.Receipt{
			{
				Kind:     receipts.KindFSWrite,
				Mutating: false,
				Status:   receipts.StatusCompleted,
				Target:   "dry.txt",
				Diff:     &receipts.DiffStat{ChangeType: "created", Additions: 1},
			},
			{
				Kind:     receipts.KindFSRemove,
				Mutating: true,
				Status:   receipts.StatusCompleted,
				Target:   "missing.txt",
				Diff:     nil,
			},
		},
	}, false, 8*1024, nil)
	if ds != nil {
		t.Fatalf("buildDiffSummary included dryRun/missing remove: %+v", ds)
	}

	// Finding 029e3daaa67e: Even when receipts are truncated/dropped (Dropped > 0),
	// buildDiffSummary and hasReceiptFileMutation must NOT re-inject dry-run writes
	// or missing-file removes from MutatedPaths, while still surfacing genuinely
	// dropped mutations (including files that were also read in retained items).
	truncatedNoOp := receipts.TurnSummary{
		Total:        7,
		Completed:    7,
		Dropped:      5,
		Truncated:    true,
		MutatedPaths: []string{"dry.txt", "missing.txt"},
		Items: []receipts.Receipt{
			{
				Kind:     receipts.KindFSWrite,
				Mutating: false,
				Status:   receipts.StatusCompleted,
				Target:   "dry.txt",
				Diff:     &receipts.DiffStat{ChangeType: "created", Additions: 1},
			},
			{
				Kind:     receipts.KindFSRemove,
				Mutating: true,
				Status:   receipts.StatusCompleted,
				Target:   "missing.txt",
				Diff:     nil,
			},
		},
	}
	if ds2 := buildDiffSummary(truncatedNoOp, false, 8*1024, nil); ds2 != nil {
		t.Fatalf("truncated buildDiffSummary re-injected dryRun/missing remove: %+v", ds2)
	}
	if hasReceiptFileMutation(truncatedNoOp) {
		t.Fatalf("hasReceiptFileMutation returned true for dryRun/missing remove under Dropped>0")
	}

	truncatedMixed := receipts.TurnSummary{
		Total:        10,
		Completed:    10,
		Dropped:      7,
		Truncated:    true,
		MutatedPaths: []string{"dry.txt", "missing.txt", "read_then_written.txt", "dropped_real.txt"},
		Items: []receipts.Receipt{
			{Kind: receipts.KindFSWrite, Mutating: false, Status: receipts.StatusCompleted, Target: "dry.txt"},
			{Kind: receipts.KindFSRemove, Mutating: true, Status: receipts.StatusCompleted, Target: "missing.txt", Diff: nil},
			{Kind: receipts.KindFSRead, Mutating: false, Status: receipts.StatusCompleted, Target: "read_then_written.txt"},
		},
	}
	dsMixed := buildDiffSummary(truncatedMixed, false, 8*1024, nil)
	if dsMixed == nil || len(dsMixed.Files) != 2 {
		t.Fatalf("truncatedMixed DiffSummary = %+v, want 2 real overflow files", dsMixed)
	}
	if dsMixed.Files[0].Path != "read_then_written.txt" || dsMixed.Files[1].Path != "dropped_real.txt" {
		t.Fatalf("unexpected truncatedMixed files: %+v", dsMixed.Files)
	}
	if !hasReceiptFileMutation(truncatedMixed) {
		t.Fatalf("hasReceiptFileMutation returned false for real dropped mutations")
	}
}

// TestMCPServer_DiffSummaryNoDoubleCountOnRepeatedEdits verifies finding #12 (444d2e00cb0a):
// Repeated mutations to the same file within one turn use the latest cumulative tracker
// snapshot (matching fs.diff(path)) instead of summing cumulative counts.
func TestMCPServer_DiffSummaryNoDoubleCountOnRepeatedEdits(t *testing.T) {
	wsDir := t.TempDir()
	buildRes, err := hostcap.Build(context.Background(), hostcap.HostCaps{FS: hostcap.FSReadWrite}, hostcap.ApplyOptions{
		TrustMode:      true,
		WorkDirs:       []string{wsDir},
		ConfineWorkDir: true,
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	defer buildRes.Close()

	srv, err := New(Config{
		TrustMode:      true,
		Modules:        buildRes.Registry,
		HostCaps:       hostcap.HostCaps{FS: hostcap.FSReadWrite},
		WorkDirs:       []string{wsDir},
		ConfineWorkDir: true,
		DisableReaper:  true,
	})
	if err != nil {
		t.Fatalf("mcpserver.New: %v", err)
	}
	defer srv.Close()

	ctx := context.Background()
	_, out1, err := srv.handleRunCode(ctx, nil, RunCodeInput{
		Session: "no-double-count",
		Code: `
const fsp = require("node:fs/promises");
const { edit } = require("doro/edit");
await fsp.writeFile("a.txt", "one\ntwo\n", "utf8");
await edit("a.txt", { target: "two", replacement: "three" });
await session.diff("a.txt");
`,
	})
	if err != nil || out1.Status != "completed" {
		t.Fatalf("turn 1 = (%+v, %v)", out1, err)
	}
	if out1.DiffSummary == nil || len(out1.DiffSummary.Files) != 1 {
		t.Fatalf("unexpected DiffSummary: %+v", out1.DiffSummary)
	}
	f := out1.DiffSummary.Files[0]
	if f.Path != "a.txt" || f.ChangeType != "created" || f.Additions != 2 || f.Deletions != 0 {
		t.Fatalf("expected net cumulative stats (created +2/-0), got %+v", f)
	}

	// Create then delete a new file in the same turn -> net Additions must be 0, ChangeType="deleted".
	_, out2, err := srv.handleRunCode(ctx, nil, RunCodeInput{
		Session: "no-double-count",
		Code: `
const fsp = require("node:fs/promises");
await fsp.writeFile("temp.txt", "alpha\nbeta\n", "utf8");
await fsp.rm("temp.txt");
"cleaned";
`,
	})
	if err != nil || out2.Status != "completed" {
		t.Fatalf("turn 2 = (%+v, %v)", out2, err)
	}
	if out2.DiffSummary == nil || len(out2.DiffSummary.Files) != 1 {
		t.Fatalf("unexpected DiffSummary on create+remove: %+v", out2.DiffSummary)
	}
	f2 := out2.DiffSummary.Files[0]
	if f2.Path != "temp.txt" || f2.ChangeType != "deleted" || f2.Additions != 0 || f2.Deletions != 0 {
		t.Fatalf("expected create+remove stats (deleted +0/-0), got %+v", f2)
	}
}

// TestMCPServer_CustomRedactScrubsProcessIDAndErrorCategory verifies Round-2 finding #4 (06c865f33645):
// When an MCP server is configured with ONLY a custom Config.Redact function (no env scrubber),
// failed exec.stop / exec.restart receipts must scrub CommandMeta.ProcessID and ErrorCategory.
func TestMCPServer_CustomRedactScrubsProcessIDAndErrorCategory(t *testing.T) {
	wsDir := t.TempDir()
	const token = "private-token-123"
	customRedact := func(s string) string {
		return strings.ReplaceAll(s, token, "***")
	}

	buildRes, err := hostcap.Build(context.Background(), hostcap.HostCaps{Exec: true}, hostcap.ApplyOptions{
		TrustMode:      true,
		WorkDir:        wsDir,
		ConfineWorkDir: true,
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	defer buildRes.Close()

	srv, err := New(Config{
		TrustMode:      true,
		Modules:        buildRes.Registry,
		HostCaps:       hostcap.HostCaps{Exec: true},
		WorkDirs:       []string{wsDir},
		ConfineWorkDir: true,
		DisableReaper:  true,
		Redact:         customRedact,
	})
	if err != nil {
		t.Fatalf("mcpserver.New: %v", err)
	}
	defer srv.Close()

	_, out, err := srv.handleRunCode(context.Background(), nil, RunCodeInput{
		Session: "redact-procid",
		Code:    `await exec.stop("private-token-123")`,
	})
	if err != nil {
		t.Fatalf("handleRunCode error: %v", err)
	}
	if out.Receipts == nil || len(out.Receipts.Items) == 0 {
		t.Fatalf("expected failed exec.stop receipt, got %+v", out.Receipts)
	}
	item := out.Receipts.Items[0]
	if strings.Contains(item.Target, token) {
		t.Fatalf("receipt Target leaked secret token: %q", item.Target)
	}
	if item.Command == nil || strings.Contains(item.Command.ProcessID, token) || !strings.Contains(item.Command.ProcessID, "***") {
		t.Fatalf("receipt Command.ProcessID leaked secret or was not redacted: %+v", item.Command)
	}

	// Unit-level check for ErrorCategory redaction as well.
	redacted := redactTurnSummary(&receipts.TurnSummary{
		Total:  1,
		Failed: 1,
		Items: []receipts.Receipt{{
			Kind:          receipts.KindExecStop,
			Status:        receipts.StatusFailed,
			Target:        token,
			ErrorCategory: "err_" + token,
			ErrorBrief:    "failed " + token,
			Command:       &receipts.CommandMeta{Command: "stop " + token, ProcessID: token},
		}},
	}, customRedact)
	got := redacted.Items[0]
	if strings.Contains(got.ErrorCategory, token) || !strings.Contains(got.ErrorCategory, "***") {
		t.Fatalf("ErrorCategory not redacted: %q", got.ErrorCategory)
	}
	if strings.Contains(got.Command.ProcessID, token) || !strings.Contains(got.Command.ProcessID, "***") {
		t.Fatalf("ProcessID not redacted: %q", got.Command.ProcessID)
	}
}
