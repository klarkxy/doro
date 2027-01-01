package host

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/pathguard"
)

func TestFix443_CheckRawUndoSymlinkAndUndoReceiptDiffStat(t *testing.T) {
	wsDir := ResolveWorkspaceDir(t.TempDir())
	aPath := filepath.Join(wsDir, "a.txt")
	bPath := filepath.Join(wsDir, "b.txt")
	if err := os.WriteFile(aPath, []byte("a-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bPath, []byte("b-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	guard, err := pathguard.NewPathGuard([]string{wsDir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	tracker := filediff.NewTracker(guard, nil)
	tracker.CaptureBaselineOnce(aPath, "a.txt", []byte("a-v1\n"), 0o600, true, filediff.GitStateNonGit)
	if err := os.WriteFile(aPath, []byte("a-v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	diffA := tracker.RecordMutation(aPath, "a.txt", "modified", []byte("a-v1\n"), []byte("a-v2\n"), "")

	tracker.CaptureBaselineOnce(bPath, "b.txt", []byte("b-v1\n"), 0o600, true, filediff.GitStateNonGit)
	if err := os.WriteFile(bPath, []byte("b-v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = tracker.RecordMutation(bPath, "b.txt", "modified", []byte("b-v1\n"), []byte("b-v2\n"), "")

	// 1. Verify UndoReceiptDiffStat preserves DiffID and standard ChangeType with 0/0 stats.
	removedStat := UndoReceiptDiffStat(diffA.ID, filediff.UndoResult{Path: "temp.txt", Action: "removed_created_file"})
	if removedStat.DiffID != diffA.ID || removedStat.ChangeType != "deleted" || removedStat.Additions != 0 || removedStat.Deletions != 0 {
		t.Fatalf("unexpected removed_created_file DiffStat: %+v", removedStat)
	}
	restoredStat := UndoReceiptDiffStat(diffA.ID, filediff.UndoResult{Path: "a.txt", Action: "restored", NewVersion: "v1"})
	if restoredStat.DiffID != diffA.ID || restoredStat.ChangeType != "modified" || restoredStat.Additions != 0 || restoredStat.Deletions != 0 || restoredStat.Version != "v1" {
		t.Fatalf("unexpected restored DiffStat: %+v", restoredStat)
	}

	// 2. Verify UndoExpected refuses reverting b.txt when called with a.txt's DiffID.
	ctx := pathguard.WithCWD(context.Background(), wsDir)
	if _, err := tracker.UndoExpected(ctx, bPath, diffA.ID); !errors.Is(err, filediff.ErrUndoConflict) {
		t.Fatalf("expected ErrUndoConflict for mismatched DiffID, got %v", err)
	}
	if raw, err := os.ReadFile(bPath); err != nil || string(raw) != "b-v2\n" {
		t.Fatalf("b.txt was modified on mismatched UndoExpected: %q err=%v", string(raw), err)
	}

	// 3. Verify CheckRawUndoSymlink rejects a swapped file symlink (Unix/elevated Windows)
	// OR an unprivileged NTFS junction reparse point (Windows).
	if err := os.Remove(aPath); err != nil {
		t.Fatal(err)
	}
	if symErr := os.Symlink(bPath, aPath); symErr == nil {
		err := CheckRawUndoSymlink(ctx, tracker, guard, "a.txt", "", nil)
		if !errors.Is(err, filediff.ErrUndoConflict) || !strings.Contains(strings.ToLower(err.Error()), "symbolic link") {
			t.Fatalf("CheckRawUndoSymlink did not reject swapped file symlink: %v", err)
		}
	} else if runtime.GOOS == "windows" {
		// Unprivileged NTFS junction on Windows sets os.ModeIrregular on Lstat.
		targetDir := filepath.Join(wsDir, "target_dir")
		if err := os.MkdirAll(targetDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if out, jErr := exec.Command("cmd", "/c", "mklink", "/J", aPath, targetDir).CombinedOutput(); jErr != nil {
			t.Skipf("neither symlink (%v) nor NTFS junction (%v: %s) available", symErr, jErr, string(out))
		}
		err := CheckRawUndoSymlink(ctx, tracker, guard, "a.txt", "", nil)
		if !errors.Is(err, filediff.ErrUndoConflict) {
			t.Fatalf("CheckRawUndoSymlink did not reject NTFS junction swap at a.txt: %v", err)
		}
	}
}
