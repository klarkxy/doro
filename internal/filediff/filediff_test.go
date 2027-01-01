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

func canonicalTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		return resolved
	}
	return dir
}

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
	base := canonicalTempDir(t)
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

// TestUndoExpectedRejectsParentDirectorySymlinkOrJunctionSwap verifies finding
// 2fff2bd492bb: swapping a tracked file's parent directory to a symlink/junction
// pointing to another in-workspace directory containing a file with identical
// content MUST be rejected with ErrUndoConflict without deleting or mutating
// the other directory's file.
func TestUndoExpectedRejectsParentDirectorySymlinkOrJunctionSwap(t *testing.T) {
	ws := canonicalTempDir(t)
	otherDir := filepath.Join(ws, "other")
	buildDir := filepath.Join(ws, "build")
	if err := os.MkdirAll(otherDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(buildDir, 0o755); err != nil {
		t.Fatal(err)
	}

	content := []byte("ok\n")
	otherFile := filepath.Join(otherDir, "result.txt")
	if err := os.WriteFile(otherFile, content, 0o644); err != nil {
		t.Fatal(err)
	}
	buildFile := filepath.Join(buildDir, "result.txt")
	if err := os.WriteFile(buildFile, content, 0o644); err != nil {
		t.Fatal(err)
	}

	guard, err := pathguard.NewPathGuard([]string{ws}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}
	tr := NewTracker(guard, nil)
	tr.CaptureBaselineOnce(buildFile, "build/result.txt", nil, 0o644, false, GitStateUntracked)
	diff := tr.RecordMutation(buildFile, "build/result.txt", "created", nil, content, VersionOf(content))
	if diff.ID == "" {
		t.Fatal("expected non-empty tracked diff ID")
	}

	// Simulate swapping `build` -> symlink/junction to `other` during approval.
	backupDir := filepath.Join(ws, "build_backup")
	if err := os.Rename(buildDir, backupDir); err != nil {
		t.Fatalf("rename build dir: %v", err)
	}
	if err := os.Symlink(otherDir, buildDir); err != nil {
		if runtime.GOOS == "windows" {
			cmd := exec.Command("cmd", "/c", "mklink", "/J", buildDir, otherDir)
			if out, jerr := cmd.CombinedOutput(); jerr != nil {
				t.Fatalf("mklink /J failed: %v (%s)", jerr, string(out))
			}
		} else {
			t.Fatalf("os.Symlink failed: %v", err)
		}
	}

	if d, ok := tr.GetDiff(buildFile); !ok || !d.ExternalDrift || d.CanUndo {
		t.Fatalf("parent-dir redirect should flag ExternalDrift=true CanUndo=false, got %+v", d)
	}
	if _, err := tr.UndoExpected(context.Background(), buildFile, diff.ID); !errors.Is(err, ErrUndoConflict) {
		t.Fatalf("expected ErrUndoConflict for parent-dir symlink/junction swap, got %v", err)
	}
	gotOther, err := os.ReadFile(otherFile)
	if err != nil || !bytes.Equal(gotOther, content) {
		t.Fatalf("other/result.txt was deleted or modified: raw=%q err=%v", string(gotOther), err)
	}
}

func TestComputeUnifiedDiffRedactsMultilineSecrets(t *testing.T) {
	const line1 = "SECRET-MULTILINE-PART-ONE"
	const line2 = "SECRET-MULTILINE-PART-TWO"
	sc := secrets.NewSecretScrubber()
	sc.RegisterValue(line1 + "\r\n" + line2)

	oldRaw := []byte("header\r\n" + line1 + "\r\n" + line2 + "\r\nfooter\r\n")
	newRaw := []byte("header\nplain-replacement\nfooter\n")
	res := ComputeUnifiedDiff("config.env", oldRaw, newRaw, DiffOptions{Redactor: sc})
	if res.Deletions != 2 || res.Additions != 1 {
		t.Fatalf("diff stats = (+%d -%d), want (+1 -2)", res.Additions, res.Deletions)
	}
	if strings.Contains(res.Unified, line1) || strings.Contains(res.Unified, line2) {
		t.Fatalf("unified diff leaked multiline secret:\n%s", res.Unified)
	}
	if !strings.Contains(res.Unified, "-***\n-***") {
		t.Fatalf("expected both multiline secret lines masked as -***:\n%s", res.Unified)
	}
}

func TestCheckPreconditionVersionAndHasKnownVersion(t *testing.T) {
	tr := NewTracker(nil, nil)
	target := filepath.Join(t.TempDir(), "data.txt")
	if tr.HasKnownVersion(target) {
		t.Fatal("expected HasKnownVersion=false before read/write")
	}

	orig := []byte("small-v1\n")
	origVer := VersionOf(orig)
	tr.RecordRead(target, "data.txt", origVer)
	if !tr.HasKnownVersion(target) {
		t.Fatal("expected HasKnownVersion=true after RecordRead")
	}

	// Implicit precondition against a streamed version token must reject external changes.
	otherVer := VersionOf([]byte("externally-replaced-oversized-content"))
	if err := tr.CheckPreconditionVersion(target, "", otherVer); !errors.Is(err, ErrConcurrentModification) {
		t.Fatalf("implicit CheckPreconditionVersion mismatch = %v, want ErrConcurrentModification", err)
	}
	if err := tr.CheckPreconditionVersion(target, "", origVer); err != nil {
		t.Fatalf("implicit CheckPreconditionVersion match = %v, want nil", err)
	}
	if err := tr.CheckPreconditionVersion(target, otherVer, otherVer); err != nil {
		t.Fatalf("explicit CheckPreconditionVersion match = %v, want nil", err)
	}
	if err := tr.CheckPreconditionVersion(target, origVer, otherVer); !errors.Is(err, ErrConcurrentModification) {
		t.Fatalf("explicit CheckPreconditionVersion mismatch = %v, want ErrConcurrentModification", err)
	}
}

func TestGitSafeEnvStripsExtraSecretNamesAndScrubberValues(t *testing.T) {
	sc := secrets.NewSecretScrubber()
	const tzSecret = "plain-tz-secret-value-99"
	sc.RegisterValue(tzSecret)

	base := []string{
		"PATH=/usr/bin",
		"USER=plain-user-secret",
		"TZ=" + tzSecret,
		"LANG=en_US.UTF-8",
		"OPENAI_API_KEY=sk-proj-abc1234567890",
	}
	got := gitSafeEnv(base, sc, []string{"USER"})
	joined := strings.Join(got, "\n")
	if strings.Contains(joined, "USER=") || strings.Contains(joined, "plain-user-secret") {
		t.Fatalf("gitSafeEnv leaked --secret-env USER: %v", got)
	}
	if strings.Contains(joined, "TZ=") || strings.Contains(joined, tzSecret) {
		t.Fatalf("gitSafeEnv leaked scrubber-registered TZ secret: %v", got)
	}
	if strings.Contains(joined, "OPENAI_API_KEY") {
		t.Fatalf("gitSafeEnv leaked OPENAI_API_KEY: %v", got)
	}
	if !strings.Contains(joined, "LANG=en_US.UTF-8") {
		t.Fatalf("gitSafeEnv dropped benign allowlisted LANG: %v", got)
	}
}

func TestTrackerFailedFirstWriteDoesNotDeleteUserCreatedFileOnUndo(t *testing.T) {
	ws := t.TempDir()
	target := filepath.Join(ws, "a.txt")
	tr := NewTracker(nil, nil)

	// 1. First write attempt captures staged baseline (existed=false), then write FAILS (RecordMutation not called).
	tr.CaptureBaselineOnce(target, "a.txt", nil, 0o644, false, GitStateUntracked)
	if changes := tr.ListChanges(); len(changes) != 0 {
		t.Fatalf("failed first write published tracked change: %+v", changes)
	}
	if _, ok := tr.GetDiff(target); ok {
		t.Fatalf("failed first write exposed diff via GetDiff")
	}

	// 2. User creates a.txt independently.
	userOrig := []byte("user-created-important-content\n")
	if err := os.WriteFile(target, userOrig, 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. Agent reads and edits a.txt successfully.
	tr.RecordRead(target, "a.txt", VersionOf(userOrig))
	tr.CaptureBaselineOnce(target, "a.txt", userOrig, 0o644, true, GitStateUntracked)
	agentEdit := []byte("agent-edited-content\n")
	if err := os.WriteFile(target, agentEdit, 0o644); err != nil {
		t.Fatal(err)
	}
	fd := tr.RecordMutation(target, "a.txt", "modified", userOrig, agentEdit, VersionOf(agentEdit))
	if fd.ChangeType != "modified" || !fd.CanUndo {
		t.Fatalf("unexpected FileDiff after user creation + edit: %+v", fd)
	}

	// 4. Undo MUST restore userOrig instead of deleting a.txt!
	ur, err := tr.Undo(context.Background(), target)
	if err != nil || ur.Action != "restored" {
		t.Fatalf("Undo = (%+v, %v), want action=restored", ur, err)
	}
	got, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(got, userOrig) {
		t.Fatalf("after Undo disk = (%q, %v), want %q", string(got), err, string(userOrig))
	}
}

func TestTrackerReReadAfterExternalDriftBlocksUndoToPreserveUserEdits(t *testing.T) {
	ws := t.TempDir()
	target := filepath.Join(ws, "calc.txt")
	initRaw := []byte("a=1\nb=1\n")
	if err := os.WriteFile(target, initRaw, 0o644); err != nil {
		t.Fatal(err)
	}

	tr := NewTracker(nil, nil)
	tr.CaptureBaselineOnce(target, "calc.txt", initRaw, 0o644, true, GitStateClean)
	edit1 := []byte("a=2\nb=1\n")
	if err := os.WriteFile(target, edit1, 0o644); err != nil {
		t.Fatal(err)
	}
	tr.RecordMutation(target, "calc.txt", "modified", initRaw, edit1, VersionOf(edit1))

	// User modifies b=2 externally between agent edits.
	userEdit := []byte("a=2\nb=2\n")
	if err := os.WriteFile(target, userEdit, 0o644); err != nil {
		t.Fatal(err)
	}

	// Agent re-reads and applies a second edit (a=3 while preserving b=2).
	tr.RecordRead(target, "calc.txt", VersionOf(userEdit))
	edit2 := []byte("a=3\nb=2\n")
	if err := os.WriteFile(target, edit2, 0o644); err != nil {
		t.Fatal(err)
	}
	fd := tr.RecordMutation(target, "calc.txt", "modified", userEdit, edit2, VersionOf(edit2))
	if !fd.ExternalDrift || fd.CanUndo {
		t.Fatalf("second edit after external drift cleared drift flag: %+v", fd)
	}
	if live, ok := tr.GetDiff(target); !ok || !live.ExternalDrift || live.CanUndo {
		t.Fatalf("GetDiff after mid-task drift = (%+v, %v), want ExternalDrift=true CanUndo=false", live, ok)
	}
	if _, err := tr.Undo(context.Background(), target); !errors.Is(err, ErrUndoConflict) {
		t.Fatalf("Undo after mid-task external drift err = %v, want ErrUndoConflict", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(got, edit2) {
		t.Fatalf("Undo overwrote user's mid-task edit: got=%q err=%v", string(got), err)
	}
	// RedactedTextsByID must report complete=false after drift.
	if _, _, complete := tr.RedactedTextsByID(fd.ID, DefaultMaxDiffBytes); complete {
		t.Fatalf("RedactedTextsByID returned complete=true despite ExternalDrift")
	}
}

func TestGitSafeEnvStripsModelKeysDevSecretsAndCustomEnvVars(t *testing.T) {
	sc := secrets.NewSecretScrubber("explicit-scrubber-secret-1234")
	env := []string{
		"PATH=/usr/bin",
		"HOME=/home/dev",
		"OPENAI_API_KEY=sk-model-secret-12345678",
		"GITHUB_TOKEN=ghp_devsecret12345678",
		"CUSTOM_CRED=custom-value-12345678",
		"GIT_ASKPASS=/evil/askpass",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"UNRELATED_SECRET_HOLDER=explicit-scrubber-secret-1234",
	}
	safe := gitSafeEnv(env, sc, []string{"CUSTOM_CRED"})
	joined := strings.Join(safe, "\n")
	for _, forbidden := range []string{"OPENAI_API_KEY", "GITHUB_TOKEN", "CUSTOM_CRED", "GIT_ASKPASS", "UNRELATED_SECRET_HOLDER"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("gitSafeEnv leaked %q:\n%s", forbidden, joined)
		}
	}
	for _, want := range []string{"PATH=/usr/bin", "HOME=/home/dev", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_LITERAL_PATHSPECS=1", "GIT_TERMINAL_PROMPT=0"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("gitSafeEnv dropped required entry %q:\n%s", want, joined)
		}
	}
}

func TestTrackerLookupAndRedactedTextsByID(t *testing.T) {
	ws := t.TempDir()
	target := filepath.Join(ws, "app.go")
	sc := secrets.NewSecretScrubber("super-secret-value-12345")
	orig := []byte("const k = \"super-secret-value-12345\"\n")
	updated := []byte("const k = \"super-secret-value-12345\"\nconst ok = true\n")
	if err := os.WriteFile(target, updated, 0o644); err != nil {
		t.Fatal(err)
	}
	tr := NewTracker(nil, sc)
	tr.CaptureBaselineOnce(target, "app.go", orig, 0o644, true, GitStateClean)
	fd := tr.RecordMutation(target, "app.go", "modified", orig, updated, VersionOf(updated))

	if abs, ok := tr.AbsPathByID(fd.ID); !ok || abs != target {
		t.Fatalf("AbsPathByID = (%q, %v), want (%q, true)", abs, ok, target)
	}
	if h, del, ok := tr.LastWrittenHashByID(fd.ID); !ok || del || h != HashOf(updated) {
		t.Fatalf("LastWrittenHashByID = (%q, %v, %v), want (%q, false, true)", h, del, ok, HashOf(updated))
	}
	oldTxt, newTxt, complete := tr.RedactedTextsByID(fd.ID, DefaultMaxDiffBytes)
	if !complete {
		t.Fatalf("RedactedTextsByID returned complete=false for small clean text diff")
	}
	if strings.Contains(oldTxt, "super-secret-value-12345") || strings.Contains(newTxt, "super-secret-value-12345") {
		t.Fatalf("RedactedTextsByID leaked secret: old=%q new=%q", oldTxt, newTxt)
	}
	if !strings.HasSuffix(oldTxt, "\n") || !strings.HasSuffix(newTxt, "\n") {
		t.Fatalf("RedactedTextsByID dropped trailing newline: old=%q new=%q", oldTxt, newTxt)
	}
	if _, _, smallOK := tr.RedactedTextsByID(fd.ID, 4); smallOK {
		t.Fatalf("RedactedTextsByID returned complete=true despite exceeding maxBytes=4")
	}
}

func TestMargo442_f065ee32cf97_SingleFileDeleteNeverRecreatesMovedParent(t *testing.T) {
	ws := canonicalTempDir(t)
	oldDir := filepath.Join(ws, "project", "old")
	newDir := filepath.Join(ws, "project", "new")
	if err := os.MkdirAll(oldDir, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(oldDir, "a.txt")
	orig := []byte("original-data\n")
	if err := os.WriteFile(target, orig, 0o644); err != nil {
		t.Fatal(err)
	}

	guard, err := pathguard.NewPathGuard([]string{ws}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	tr := NewTracker(guard, nil)
	tr.CaptureBaselineOnce(target, "project/old/a.txt", orig, 0o644, true, GitStateNonGit)
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	// Single-file delete: RecordRemovedDir is NOT called for project/old.
	tr.RecordMutation(target, "project/old/a.txt", "deleted", orig, nil, "")

	// User externally renames project/old -> project/new.
	if err := os.Rename(oldDir, newDir); err != nil {
		t.Fatal(err)
	}

	if d, ok := tr.GetDiff(target); !ok || d.CanUndo || !d.ExternalDrift {
		t.Fatalf("expected CanUndo=false ExternalDrift=true after external parent rename, got %+v", d)
	}
	if _, err := tr.Undo(context.Background(), target); !errors.Is(err, ErrUndoConflict) {
		t.Fatalf("expected ErrUndoConflict for externally moved parent, got %v", err)
	}
	if _, statErr := os.Stat(oldDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("Undo recreated externally moved directory %q (statErr=%v)", oldDir, statErr)
	}
}

func TestMargo442_f672c624877f_RecursiveDeleteUndoPreservesDirPerm(t *testing.T) {
	ws := canonicalTempDir(t)
	privDir := filepath.Join(ws, "private")
	if err := os.MkdirAll(privDir, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(privDir, 0o700)
	target := filepath.Join(privDir, "data.txt")
	orig := []byte("confidential\n")
	if err := os.WriteFile(target, orig, 0o644); err != nil {
		t.Fatal(err)
	}

	guard, err := pathguard.NewPathGuard([]string{ws}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	tr := NewTracker(guard, nil)
	tr.CaptureBaselineOnce(target, "private/data.txt", orig, 0o644, true, GitStateNonGit)
	if err := os.RemoveAll(privDir); err != nil {
		t.Fatal(err)
	}
	tr.RecordMutation(target, "private/data.txt", "deleted", orig, nil, "")
	tr.RecordRemovedDir(privDir, 0o700)

	if _, err := tr.Undo(context.Background(), target); err != nil {
		t.Fatalf("Undo after recorded recursive dir removal failed: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != string(orig) {
		t.Fatalf("restored file = %q (err=%v), want %q", string(got), err, string(orig))
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(privDir)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o700 {
			t.Fatalf("recreated private dir perm = %#o, want 0700", info.Mode().Perm())
		}
	}
}

func TestMargo442_8d0d6ff45f0f_AnchoredUndoRejectsNonDirOrSymlinkSegment(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()

	// Case 1: Concurrent regular file placed where missing directory segment "tree" was expected.
	if err := os.WriteFile(filepath.Join(ws, "tree"), []byte("blocker"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := writeFileAnchoredAtomic(context.Background(), ws, []string{"tree", "sub"}, []os.FileMode{0o700, 0o700}, "a.txt", []byte("hi"), 0o644)
	if !errors.Is(err, ErrUndoConflict) {
		t.Fatalf("expected ErrUndoConflict for non-directory segment, got %v", err)
	}

	// Case 2: Concurrent symlink/junction pointing outside workspace at "linktree".
	linkPath := filepath.Join(ws, "linktree")
	if err := os.Symlink(outside, linkPath); err != nil {
		t.Skipf("symlink creation unavailable in this environment: %v", err)
	}
	err = writeFileAnchoredAtomic(context.Background(), ws, []string{"linktree"}, []os.FileMode{0o700}, "escape.txt", []byte("pwned"), 0o644)
	if !errors.Is(err, ErrUndoConflict) {
		t.Fatalf("expected ErrUndoConflict for concurrent symlink segment, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(outside, "escape.txt")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("writeFileAnchoredAtomic wrote through concurrent symlink into outside dir!")
	}
}
