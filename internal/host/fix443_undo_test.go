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
	"github.com/klarkxy/doro/mode"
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

func TestSessionUndoJS_RedactsReturnedPaths(t *testing.T) {
	wsDir := ResolveWorkspaceDir(t.TempDir())
	const secret = "TOP_SECRET_TOKEN_789"
	singleName := "single_" + secret + ".txt"
	batchName := "batch_" + secret + ".txt"
	singlePath := filepath.Join(wsDir, singleName)
	batchPath := filepath.Join(wsDir, batchName)

	if err := os.WriteFile(singlePath, []byte("s-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(batchPath, []byte("b-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	guard, err := pathguard.NewPathGuard([]string{wsDir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	tracker := filediff.NewTracker(guard, nil)
	tracker.CaptureBaselineOnce(singlePath, singleName, []byte("s-v1\n"), 0o600, true, filediff.GitStateNonGit)
	if err := os.WriteFile(singlePath, []byte("s-v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tracker.RecordMutation(singlePath, singleName, "modified", []byte("s-v1\n"), []byte("s-v2\n"), "")

	tracker.CaptureBaselineOnce(batchPath, batchName, []byte("b-v1\n"), 0o600, true, filediff.GitStateNonGit)
	if err := os.WriteFile(batchPath, []byte("b-v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tracker.RecordMutation(batchPath, batchName, "modified", []byte("b-v1\n"), []byte("b-v2\n"), "")

	ops := SessionFileOps{
		Tracker:      tracker,
		Guard:        guard,
		BaseDir:      wsDir,
		EffectiveCWD: wsDir,
		Redact: func(s string) string {
			return strings.ReplaceAll(s, secret, "[REDACTED]")
		},
	}

	singleRes, err := SessionUndoJS(context.Background(), ops, []any{singleName})
	if err != nil {
		t.Fatalf("single SessionUndoJS failed: %v", err)
	}
	singleMap, ok := singleRes.(map[string]any)
	if !ok {
		t.Fatalf("expected map result from single SessionUndoJS, got %#v", singleRes)
	}
	gotSinglePath, _ := singleMap["path"].(string)
	if strings.Contains(gotSinglePath, secret) || !strings.Contains(gotSinglePath, "[REDACTED]") {
		t.Fatalf("single SessionUndoJS returned unredacted path: %q", gotSinglePath)
	}

	batchRes, err := SessionUndoJS(context.Background(), ops, nil)
	if err != nil {
		t.Fatalf("batch SessionUndoJS failed: %v", err)
	}
	batchMap, ok := batchRes.(map[string]any)
	if !ok {
		t.Fatalf("expected map result from batch SessionUndoJS, got %#v", batchRes)
	}
	undone, _ := batchMap["undone"].([]any)
	if len(undone) != 1 {
		t.Fatalf("expected 1 undone entry in batch SessionUndoJS, got %#v", batchMap)
	}
	entry, _ := undone[0].(map[string]any)
	gotBatchPath, _ := entry["path"].(string)
	if strings.Contains(gotBatchPath, secret) || !strings.Contains(gotBatchPath, "[REDACTED]") {
		t.Fatalf("batch SessionUndoJS returned unredacted path: %q", gotBatchPath)
	}
}

func TestSessionDiffAndUndoJS_NilContextAndNilTracker(t *testing.T) {
	// Nil context should not panic on either shared entry point.
	var nilCtx context.Context
	batchDiff, err := SessionDiffJS(nilCtx, SessionFileOps{}, nil)
	if err != nil {
		t.Fatalf("SessionDiffJS(nil, nil) failed: %v", err)
	}
	if list, ok := batchDiff.([]any); !ok || len(list) != 0 {
		t.Fatalf("SessionDiffJS(nil, nil) = %#v, want empty []any", batchDiff)
	}
	singleDiff, err := SessionDiffJS(nilCtx, SessionFileOps{}, []any{"missing.txt"})
	if err != nil || singleDiff != nil {
		t.Fatalf("SessionDiffJS(nil, ['missing.txt']) = (%#v, %v), want (nil, nil)", singleDiff, err)
	}

	// Host shared core validates arguments before returning ErrUndoNotTracked on nil tracker.
	if _, err := SessionUndoJS(nilCtx, SessionFileOps{}, []any{nil}); !errors.Is(err, mode.ErrInvalidArgument) {
		t.Fatalf("SessionUndoJS(nil, [nil]) err = %v, want ErrInvalidArgument", err)
	}
	if _, err := SessionUndoJS(nilCtx, SessionFileOps{}, []any{"   "}); !errors.Is(err, mode.ErrInvalidArgument) {
		t.Fatalf("SessionUndoJS(nil, ['   ']) err = %v, want ErrInvalidArgument", err)
	}
	if _, err := SessionUndoJS(nilCtx, SessionFileOps{}, []any{"a.txt"}); !errors.Is(err, filediff.ErrUndoNotTracked) {
		t.Fatalf("SessionUndoJS(nil, ['a.txt']) err = %v, want ErrUndoNotTracked", err)
	}

	// Host shared core batch undo with nil tracker returns empty undone/conflicts.
	batchUndo, err := SessionUndoJS(nilCtx, SessionFileOps{}, nil)
	if err != nil {
		t.Fatalf("SessionUndoJS(nil, nil) failed: %v", err)
	}
	m, ok := batchUndo.(map[string]any)
	if !ok {
		t.Fatalf("expected map from batch SessionUndoJS, got %#v", batchUndo)
	}
	if undone, ok := m["undone"].([]any); !ok || len(undone) != 0 {
		t.Fatalf("expected empty undone slice, got %#v", m["undone"])
	}
	if conflicts, ok := m["conflicts"].([]any); !ok || len(conflicts) != 0 {
		t.Fatalf("expected empty conflicts slice, got %#v", m["conflicts"])
	}
}
