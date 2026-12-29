package filediff

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/secrets"
)

func TestWriteFileAtomicPreservesOriginalOnCancelAndCleansTemp(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "config.txt")
	original := []byte("original-content-must-survive\n")
	if err := os.WriteFile(target, original, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	// Canceled context must not truncate or alter original file and must leave no temp files.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := WriteFileAtomic(ctx, target, []byte("new-content"), 0o644); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(got, original) {
		t.Fatalf("original file damaged on cancel: got=%q err=%v", got, err)
	}

	// Successful atomic replace updates content cleanly and leaves no temp artifacts.
	updated := []byte("atomically-updated\n")
	if err := WriteFileAtomic(context.Background(), target, updated, 0o644); err != nil {
		t.Fatalf("WriteFileAtomic: %v", err)
	}
	got2, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(got2, updated) {
		t.Fatalf("atomic write mismatch: got=%q err=%v", got2, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "config.txt" {
		t.Fatalf("leftover temp files in dir: %+v", entries)
	}
}

func TestEncodingBOMCRLFPreservationAndBinaryGuard(t *testing.T) {
	rawCRLFWithBOM := append([]byte{0xEF, 0xBB, 0xBF}, []byte("line1\r\nline2\r\nline3\r\n")...)
	if IsBinary(rawCRLFWithBOM) {
		t.Fatal("UTF-8 BOM CRLF text falsely flagged as binary")
	}

	lfText, meta := NormalizeToLF(rawCRLFWithBOM)
	if !meta.HasBOM || meta.LineEnding != "\r\n" {
		t.Fatalf("unexpected TextMeta: %+v", meta)
	}
	if strings.Contains(lfText, "\r\n") {
		t.Fatalf("NormalizeToLF left CRLF in text: %q", lfText)
	}

	editedLF := strings.Replace(lfText, "line2", "line2-edited", 1)
	restored := RestoreLineEndings(editedLF, meta)
	want := append([]byte{0xEF, 0xBB, 0xBF}, []byte("line1\r\nline2-edited\r\nline3\r\n")...)
	if !bytes.Equal(restored, want) {
		t.Fatalf("RestoreLineEndings mismatch:\ngot:  %q\nwant: %q", restored, want)
	}

	if !IsBinary([]byte{0x89, 0x50, 0x4E, 0x47, 0x00, 0x01}) {
		t.Fatal("binary NUL payload was not detected")
	}
}

func TestComputeUnifiedDiffBoundedAndRedacted(t *testing.T) {
	synthSecret := "doro-synth-diff-secret-112233"
	scrubber := secrets.NewSecretScrubber(synthSecret)

	oldText := "a\nb\nold_secret=" + synthSecret + "\nd\ne\n"
	newText := "a\nb\nnew_secret=" + synthSecret + "\nd\ne\nf\n"

	res := ComputeUnifiedDiff("cfg.env.example", []byte(oldText), []byte(newText), DiffOptions{
		Redactor: scrubber,
	})
	if res.Additions != 2 || res.Deletions != 1 {
		t.Fatalf("unexpected diff stats: +%d/-%d\n%s", res.Additions, res.Deletions, res.Unified)
	}
	if strings.Contains(res.Unified, synthSecret) {
		t.Fatalf("secret leaked in unified diff:\n%s", res.Unified)
	}
	if !strings.Contains(res.Unified, "--- a/cfg.env.example") || !strings.Contains(res.Unified, "+++ b/cfg.env.example") {
		t.Fatalf("missing unified headers:\n%s", res.Unified)
	}

	// Verify byte/line truncation bounds on large diffs.
	var bigOld, bigNew strings.Builder
	for i := 0; i < 400; i++ {
		bigOld.WriteString("old-line-value\n")
		bigNew.WriteString("new-line-value\n")
	}
	bigRes := ComputeUnifiedDiff("big.txt", []byte(bigOld.String()), []byte(bigNew.String()), DiffOptions{
		MaxLines: 40,
		MaxBytes: 1024,
	})
	if !bigRes.Truncated || len(bigRes.Unified) > 1024 {
		t.Fatalf("expected truncated diff <= 1024 bytes, truncated=%v len=%d", bigRes.Truncated, len(bigRes.Unified))
	}
	if bigRes.Additions != 400 || bigRes.Deletions != 400 {
		t.Fatalf("truncation should preserve exact full counts: +%d/-%d", bigRes.Additions, bigRes.Deletions)
	}

	// Binary diff must never emit raw binary bytes.
	binRes := ComputeUnifiedDiff("img.bin", []byte{0x00, 0x01}, []byte{0x00, 0x02}, DiffOptions{})
	if !binRes.Binary || !strings.Contains(binRes.Unified, "Binary files") {
		t.Fatalf("unexpected binary diff result: %+v", binRes)
	}
}

func TestTrackerPreconditionUndoAndExternalDriftRefusal(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "app.go")
	orig := []byte("package app\n\nfunc Value() int { return 1 }\n")
	if err := os.WriteFile(target, orig, 0o644); err != nil {
		t.Fatal(err)
	}

	tr := NewTracker(nil, nil)
	origVer := VersionOf(orig)
	tr.RecordRead(target, "app.go", origVer)

	// Simulate an external edit before doro writes -> CheckPrecondition must fail!
	external := []byte("package app\n\nfunc Value() int { return 99 }\n")
	if err := tr.CheckPrecondition(target, "", external, true); !errors.Is(err, ErrConcurrentModification) {
		t.Fatalf("expected ErrConcurrentModification on external edit, got %v", err)
	}
	// Matching version passes cleanly.
	if err := tr.CheckPrecondition(target, origVer, orig, true); err != nil {
		t.Fatalf("expected clean precondition, got %v", err)
	}

	// Capture baseline and record doro edit.
	tr.CaptureBaselineOnce(target, "app.go", orig, 0o644, true, GitStateUnstaged)
	edited := []byte("package app\n\nfunc Value() int { return 2 }\n")
	if err := WriteFileAtomic(context.Background(), target, edited, 0o644); err != nil {
		t.Fatal(err)
	}
	diff := tr.RecordMutation(target, "app.go", "modified", orig, edited, VersionOf(edited))
	if diff.PreTaskGit != GitStateUnstaged || diff.Additions != 1 || diff.Deletions != 1 || !diff.CanUndo {
		t.Fatalf("unexpected FileDiff: %+v", diff)
	}

	// 1) Simulate subsequent user edit on disk -> ListChanges must flag ExternalDrift and Undo MUST REFUSE!
	userEdit := []byte("package app\n\nfunc Value() int { return 777 }\n")
	if err := os.WriteFile(target, userEdit, 0o644); err != nil {
		t.Fatal(err)
	}
	changes := tr.ListChanges()
	if len(changes) != 1 || !changes[0].ExternalDrift || changes[0].CanUndo {
		t.Fatalf("expected ExternalDrift=true and CanUndo=false, got %+v", changes)
	}
	if _, err := tr.Undo(context.Background(), target); !errors.Is(err, ErrUndoConflict) {
		t.Fatalf("expected ErrUndoConflict, got %v", err)
	}
	// Verify user's edit was preserved untouched on disk.
	stillUser, _ := os.ReadFile(target)
	if !bytes.Equal(stillUser, userEdit) {
		t.Fatalf("Undo conflict overwrote user file: %q", stillUser)
	}

	// 2) Restore doro's written version so disk matches -> Undo succeeds and restores pre-task baseline!
	if err := os.WriteFile(target, edited, 0o644); err != nil {
		t.Fatal(err)
	}
	undoRes, err := tr.Undo(context.Background(), target)
	if err != nil || undoRes.Action != "restored" || undoRes.NewVersion != origVer {
		t.Fatalf("clean Undo failed: res=%+v err=%v", undoRes, err)
	}
	restored, _ := os.ReadFile(target)
	if !bytes.Equal(restored, orig) {
		t.Fatalf("Undo did not restore exact baseline: %q", restored)
	}
	if len(tr.ListChanges()) != 0 {
		t.Fatalf("expected 0 remaining tracked changes after Undo")
	}
}

func TestTrackerUndoCreatedFileAndSnapshotTooLarge(t *testing.T) {
	dir := t.TempDir()
	created := filepath.Join(dir, "new_file.txt")
	content := []byte("brand new file\n")

	tr := NewTrackerWithOptions(nil, nil, TrackerOptions{MaxSnapshotBytes: 32})
	tr.CaptureBaselineOnce(created, "new_file.txt", nil, 0o644, false, GitStateNonGit)
	if err := WriteFileAtomic(context.Background(), created, content, 0o644); err != nil {
		t.Fatal(err)
	}
	d := tr.RecordMutation(created, "new_file.txt", "created", nil, content, VersionOf(content))
	if d.ChangeType != "created" || !d.CanUndo {
		t.Fatalf("unexpected created diff: %+v", d)
	}
	undoRes, err := tr.Undo(context.Background(), created)
	if err != nil || undoRes.Action != "removed_created_file" {
		t.Fatalf("undo created file failed: res=%+v err=%v", undoRes, err)
	}
	if _, statErr := os.Stat(created); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("created file still exists after Undo: %v", statErr)
	}

	// Oversized file exceeds MaxSnapshotBytes=32 -> Undo refused with ErrUndoSnapshotTooLarge.
	huge := filepath.Join(dir, "huge.txt")
	bigOrig := bytes.Repeat([]byte("a"), 64)
	bigNew := bytes.Repeat([]byte("b"), 64)
	_ = os.WriteFile(huge, bigOrig, 0o644)
	tr.CaptureBaselineOnce(huge, "huge.txt", bigOrig, 0o644, true, GitStateNonGit)
	_ = WriteFileAtomic(context.Background(), huge, bigNew, 0o644)
	hd := tr.RecordMutation(huge, "huge.txt", "modified", bigOrig, bigNew, VersionOf(bigNew))
	if hd.CanUndo {
		t.Fatalf("oversized snapshot should report CanUndo=false: %+v", hd)
	}
	if _, err := tr.Undo(context.Background(), huge); !errors.Is(err, ErrUndoSnapshotTooLarge) {
		t.Fatalf("expected ErrUndoSnapshotTooLarge, got %v", err)
	}
}

func TestDetectGitStateStagedUnstagedUntrackedAndNonGit(t *testing.T) {
	nonGitDir := t.TempDir()
	nonGitFile := filepath.Join(nonGitDir, "plain.txt")
	_ = os.WriteFile(nonGitFile, []byte("plain\n"), 0o644)
	if got := DetectGitState(context.Background(), nonGitFile); got != GitStateNonGit {
		t.Fatalf("non-git file state = %q, want non_git", got)
	}

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
	}

	runGit("init")
	stagedF := filepath.Join(repo, "staged.txt")
	unstagedF := filepath.Join(repo, "unstaged.txt")
	bothF := filepath.Join(repo, "both.txt")
	cleanF := filepath.Join(repo, "clean.txt")
	untrackedF := filepath.Join(repo, "untracked.txt")

	for _, f := range []string{stagedF, unstagedF, bothF, cleanF} {
		_ = os.WriteFile(f, []byte("v1\n"), 0o644)
	}
	runGit("add", ".")
	runGit("commit", "-m", "init")

	_ = os.WriteFile(stagedF, []byte("v2\n"), 0o644)
	runGit("add", "staged.txt")

	_ = os.WriteFile(unstagedF, []byte("v2\n"), 0o644)

	_ = os.WriteFile(bothF, []byte("v2\n"), 0o644)
	runGit("add", "both.txt")
	_ = os.WriteFile(bothF, []byte("v3\n"), 0o644)

	_ = os.WriteFile(untrackedF, []byte("new\n"), 0o644)

	checks := map[string]GitState{
		cleanF:     GitStateClean,
		stagedF:    GitStateStaged,
		unstagedF:  GitStateUnstaged,
		bothF:      GitStateBoth,
		untrackedF: GitStateUntracked,
	}
	for path, want := range checks {
		if got := DetectGitState(context.Background(), path); got != want {
			t.Fatalf("DetectGitState(%s) = %q, want %q", filepath.Base(path), got, want)
		}
	}

	// Regression P2-2: DetectGitStateWithGuard must NOT walk above a confined
	// workspace root into a parent Git repository, and canceled/failed git
	// must report GitStateUnknown rather than false GitStateClean.
	innerWS := filepath.Join(repo, "isolated_ws")
	if err := os.MkdirAll(innerWS, 0o755); err != nil {
		t.Fatal(err)
	}
	innerFile := filepath.Join(innerWS, "note.txt")
	if err := os.WriteFile(innerFile, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	guard, err := pathguard.NewPathGuard([]string{innerWS}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}
	if got := DetectGitStateWithGuard(context.Background(), innerFile, guard); got != GitStateNonGit {
		t.Fatalf("confined inner workspace file got %q, want non_git", got)
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := DetectGitState(canceledCtx, cleanF); got != GitStateUnknown {
		t.Fatalf("canceled git status got %q, want unknown", got)
	}
}

func TestUndoEnforcesPathGuardAndRejectsSwappedSymlinkOrDirectory(t *testing.T) {
	base := t.TempDir()
	ws := filepath.Join(base, "ws")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. PathGuard protected-write rule blocks Undo even on a tracked file.
	guard, err := pathguard.NewPathGuard([]string{ws}, true, pathguard.PathGuardConfig{
		ProtectedWritePaths: []string{"locked.txt"},
	})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}
	locked := filepath.Join(ws, "locked.txt")
	orig := []byte("v1\n")
	edited := []byte("v2\n")
	if err := os.WriteFile(locked, edited, 0o644); err != nil {
		t.Fatal(err)
	}
	tr := NewTracker(guard, nil)
	tr.CaptureBaselineOnce(locked, "locked.txt", orig, 0o644, true, GitStateClean)
	tr.RecordMutation(locked, "locked.txt", "modified", orig, edited, VersionOf(edited))

	if d, ok := tr.GetDiff(locked); !ok || d.CanUndo {
		t.Fatalf("expected PathGuard-protected file to report CanUndo=false, got %+v ok=%v", d, ok)
	}
	if _, err := tr.Undo(context.Background(), locked); err == nil {
		t.Fatal("expected Undo on PathGuard-protected file to fail")
	}

	// 2. Swapping a tracked file with a directory or symlink/junction MUST be
	// refused without touching the outside target.
	outsideTarget := filepath.Join(outside, "victim.txt")
	if err := os.WriteFile(outsideTarget, edited, 0o644); err != nil {
		t.Fatal(err)
	}
	swapped := filepath.Join(ws, "swapped.txt")
	if err := os.WriteFile(swapped, edited, 0o644); err != nil {
		t.Fatal(err)
	}
	guardOpen, err := pathguard.NewPathGuard([]string{ws}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}
	tr2 := NewTracker(guardOpen, nil)
	tr2.CaptureBaselineOnce(swapped, "swapped.txt", orig, 0o644, true, GitStateClean)
	tr2.RecordMutation(swapped, "swapped.txt", "modified", orig, edited, VersionOf(edited))

	// Replace swapped.txt with a symlink (or Windows NTFS junction when symlink lacks privileges).
	if err := os.Remove(swapped); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideTarget, swapped); err != nil {
		if runtime.GOOS == "windows" {
			cmd := exec.Command("cmd", "/c", "mklink", "/J", swapped, outside)
			if out, jerr := cmd.CombinedOutput(); jerr != nil {
				t.Fatalf("mklink /J failed: %v (%s)", jerr, string(out))
			}
		} else {
			t.Fatalf("os.Symlink failed: %v", err)
		}
	}

	if d, ok := tr2.GetDiff(swapped); !ok || !d.ExternalDrift || d.CanUndo {
		t.Fatalf("swapped link should flag ExternalDrift=true CanUndo=false, got %+v", d)
	}
	if _, err := tr2.Undo(context.Background(), swapped); !errors.Is(err, ErrUndoConflict) {
		t.Fatalf("expected ErrUndoConflict for swapped symlink/junction, got %v", err)
	}
	// Verify outside victim file was completely untouched.
	gotVictim, err := os.ReadFile(outsideTarget)
	if err != nil || !bytes.Equal(gotVictim, edited) {
		t.Fatalf("outside victim file was unexpectedly modified: %q err=%v", string(gotVictim), err)
	}
}
