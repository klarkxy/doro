package fsbackend

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/hostcap/capstate"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/receipts"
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

func newTestBackend(t *testing.T, dirs []string, confine bool, access capstate.FSAccess, eng *approval.Engine, scrubber *secrets.SecretScrubber) (*Backend, *filediff.Tracker) {
	t.Helper()
	var guard *pathguard.PathGuard
	if access != capstate.FSNone {
		var err error
		guard, err = pathguard.NewPathGuard(dirs, confine, pathguard.PathGuardConfig{})
		if err != nil {
			t.Fatalf("NewPathGuard: %v", err)
		}
	}
	tr := filediff.NewTracker(guard, scrubber)
	b, err := New(Config{
		FSAccess: access,
		Guard:    guard,
		Tracker:  tr,
		Approval: eng,
		Secrets:  scrubber,
	})
	if err != nil {
		t.Fatalf("fsbackend.New: %v", err)
	}
	return b, tr
}

func assertFSErrorCode(t *testing.T, err error, wantCode string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected FSError %q, got nil", wantCode)
	}
	var fsErr *FSError
	if !errors.As(err, &fsErr) {
		t.Fatalf("expected *FSError %q, got %T (%v)", wantCode, err, err)
	}
	if fsErr.Code != wantCode {
		t.Fatalf("expected FSError code %q, got %q (msg=%q)", wantCode, fsErr.Code, fsErr.Message)
	}
}

func TestBackend_HostCapsMatrix(t *testing.T) {
	ws := t.TempDir()
	seed := filepath.Join(ws, "hello.txt")
	if err := os.WriteFile(seed, []byte("hello world"), 0o600); err != nil {
		t.Fatalf("write seed: %v", err)
	}

	// 1. FSNone blocks everything with EACCES and zero disk writes.
	bNone, _ := newTestBackend(t, []string{ws}, true, capstate.FSNone, nil, nil)
	_, err := bNone.ReadFile(context.Background(), "hello.txt", ReadFileOptions{})
	assertFSErrorCode(t, err, CodeEACCES)
	err = bNone.WriteFile(context.Background(), "blocked.txt", []byte("x"), WriteFileOptions{})
	assertFSErrorCode(t, err, CodeEACCES)
	if _, statErr := os.Stat(filepath.Join(ws, "blocked.txt")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("FSNone wrote file to disk!")
	}

	// 2. FSRead allows reads/stat/readdir/glob/access(R_OK), blocks writes & access(W_OK) with EROFS.
	bRO, _ := newTestBackend(t, []string{ws}, true, capstate.FSRead, nil, nil)
	got, err := bRO.ReadFile(context.Background(), "hello.txt", ReadFileOptions{})
	if err != nil || string(got) != "hello world" {
		t.Fatalf("FSRead ReadFile: got=%q err=%v", string(got), err)
	}
	if err := bRO.Access(context.Background(), "hello.txt", R_OK); err != nil {
		t.Fatalf("FSRead Access(R_OK): %v", err)
	}
	assertFSErrorCode(t, bRO.Access(context.Background(), "hello.txt", W_OK), CodeEROFS)
	assertFSErrorCode(t, bRO.WriteFile(context.Background(), "ro.txt", []byte("x"), WriteFileOptions{}), CodeEROFS)
	assertFSErrorCode(t, bRO.AppendFile(context.Background(), "hello.txt", []byte("!"), AppendFileOptions{}), CodeEROFS)
	assertFSErrorCode(t, bRO.Unlink(context.Background(), "hello.txt"), CodeEROFS)
	assertFSErrorCode(t, bRO.Rm(context.Background(), "hello.txt", RmOptions{}), CodeEROFS)
	_, mkdirErr := bRO.Mkdir(context.Background(), "sub", MkdirOptions{})
	assertFSErrorCode(t, mkdirErr, CodeEROFS)
	assertFSErrorCode(t, bRO.Rename(context.Background(), "hello.txt", "moved.txt"), CodeEROFS)
	assertFSErrorCode(t, bRO.CopyFile(context.Background(), "hello.txt", "copy.txt", 0), CodeEROFS)
	if _, statErr := os.Stat(filepath.Join(ws, "ro.txt")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("FSRead created ro.txt on disk!")
	}

	// 3. FSReadWrite allows full read & write.
	bRW, _ := newTestBackend(t, []string{ws}, true, capstate.FSReadWrite, nil, nil)
	if err := bRW.WriteFile(context.Background(), "rw.txt", []byte("ok"), WriteFileOptions{IsText: true}); err != nil {
		t.Fatalf("FSReadWrite WriteFile: %v", err)
	}
}

func TestBackend_SensitivePathsMultiRootAndSymlinkEscapes(t *testing.T) {
	wsA := t.TempDir()
	wsB := t.TempDir()
	outside := t.TempDir()

	if err := os.WriteFile(filepath.Join(wsA, ".env"), []byte("API_SECRET=1234567890"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wsA, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsA, ".git", "config"), []byte("[core]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsA, "server.key"), []byte("-----BEGIN PRIVATE KEY-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsA, "a.txt"), []byte("from-A"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsB, "b.txt"), []byte("from-B"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("outside-secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	b, _ := newTestBackend(t, []string{wsA, wsB}, true, capstate.FSReadWrite, nil, nil)

	// Multi-root access succeeds for both wsA and wsB.
	if raw, err := b.ReadFile(context.Background(), filepath.Join(wsB, "b.txt"), ReadFileOptions{}); err != nil || string(raw) != "from-B" {
		t.Fatalf("multi-root wsB read failed: raw=%q err=%v", string(raw), err)
	}

	// Sensitive paths (.env, server.key blocked on read+write; .git/config blocked on write).
	assertFSErrorCode(t, func() error { _, e := b.ReadFile(context.Background(), ".env", ReadFileOptions{}); return e }(), CodeEACCES)
	assertFSErrorCode(t, b.WriteFile(context.Background(), ".env", []byte("x"), WriteFileOptions{}), CodeEACCES)
	assertFSErrorCode(t, func() error { _, e := b.ReadFile(context.Background(), "server.key", ReadFileOptions{}); return e }(), CodeEACCES)
	assertFSErrorCode(t, b.WriteFile(context.Background(), ".git/config", []byte("x"), WriteFileOptions{}), CodeEACCES)

	// Traversal / outside confined workspace blocked.
	assertFSErrorCode(t, func() error { _, e := b.ReadFile(context.Background(), outsideFile, ReadFileOptions{}); return e }(), CodeEACCES)
	assertFSErrorCode(t, b.WriteFile(context.Background(), outsideFile, []byte("x"), WriteFileOptions{}), CodeEACCES)

	// Readdir skips read-protected sensitive entries (.env, server.key) automatically.
	entries, err := b.Readdir(context.Background(), ".", ReaddirOptions{WithFileTypes: true})
	if err != nil {
		t.Fatalf("Readdir: %v", err)
	}
	for _, ent := range entries {
		if ent.Name == ".env" || ent.Name == "server.key" {
			t.Fatalf("Readdir leaked sensitive entry %q", ent.Name)
		}
	}

	// Symlink escape (if host OS permits creating symlinks).
	escapeLink := filepath.Join(wsA, "escape_link.txt")
	if os.Symlink(outsideFile, escapeLink) == nil {
		assertFSErrorCode(t, func() error { _, e := b.ReadFile(context.Background(), "escape_link.txt", ReadFileOptions{}); return e }(), CodeEACCES)
		assertFSErrorCode(t, func() error { _, e := b.Realpath(context.Background(), "escape_link.txt"); return e }(), CodeEACCES)
		assertFSErrorCode(t, func() error { _, e := b.Readlink(context.Background(), "escape_link.txt"); return e }(), CodeEACCES)
		assertFSErrorCode(t, b.WriteFile(context.Background(), "escape_link.txt", []byte("pwn"), WriteFileOptions{}), CodeEACCES)
		if raw, _ := os.ReadFile(outsideFile); string(raw) != "outside-secret" {
			t.Fatalf("symlink write modified outside file!")
		}
	}
}

func TestBackend_SyncApprovalFailClosedNeverDeadlocks(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "in.txt"), []byte("inside"), 0o600); err != nil {
		t.Fatal(err)
	}
	outFile := filepath.Join(outside, "out.txt")
	if err := os.WriteFile(outFile, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Decider that would PANIC/FAIL if ever invoked from a *Sync call!
	var deciderCalls atomic.Int32
	blockingDecider := approval.DeciderFunc(func(_ context.Context, _ approval.Action) (approval.Reply, error) {
		deciderCalls.Add(1)
		t.Errorf("Decider was illegally invoked from a *Sync operation!")
		return approval.Reply{Decision: approval.DenyOnce}, nil
	})

	// 1. ModeMutating (unconfined so we can test out-of-workspace read too):
	engMut := &approval.Engine{Mode: approval.ModeMutating, Decider: blockingDecider}
	bMut, _ := newTestBackend(t, []string{ws}, false, capstate.FSReadWrite, engMut, nil)

	// Safe in-workspace sync read succeeds inline WITHOUT touching Decider.
	if raw, err := bMut.ReadFileSync(context.Background(), "in.txt", ReadFileOptions{}); err != nil || string(raw) != "inside" {
		t.Fatalf("in-workspace ReadFileSync under ModeMutating failed: raw=%q err=%v", string(raw), err)
	}
	// Mutating writeFileSync fails closed IMMEDIATELY with CodeSyncApprovalRequired & 0 disk writes!
	ctxMut, col := receipts.Start(context.Background(), receipts.Options{})
	err := bMut.WriteFileSync(ctxMut, "sync_blocked.txt", []byte("nope"), WriteFileOptions{})
	assertFSErrorCode(t, err, CodeSyncApprovalRequired)
	if !errors.Is(err, ErrSyncApprovalRequired) {
		t.Fatalf("expected ErrSyncApprovalRequired unwrap, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(ws, "sync_blocked.txt")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("writeFileSync wrote to disk despite sync approval refusal!")
	}
	sum := col.Finalize(false)
	if sum.Denied != 1 {
		t.Fatalf("expected 1 denied receipt for blocked writeFileSync, got %+v", sum)
	}

	// Out-of-workspace readFileSync under ModeMutating requires interactive approval -> fail closed immediately!
	_, err = bMut.ReadFileSync(context.Background(), outFile, ReadFileOptions{})
	assertFSErrorCode(t, err, CodeSyncApprovalRequired)

	// 2. ModeAll: even in-workspace readFileSync fails closed immediately!
	engAll := &approval.Engine{Mode: approval.ModeAll, Decider: blockingDecider}
	bAll, _ := newTestBackend(t, []string{ws}, true, capstate.FSReadWrite, engAll, nil)
	_, err = bAll.ReadFileSync(context.Background(), "in.txt", ReadFileOptions{})
	assertFSErrorCode(t, err, CodeSyncApprovalRequired)

	// 3. ModeReadOnly: writeFileSync fails with CodeEROFS!
	engRO := &approval.Engine{Mode: approval.ModeReadOnly, Decider: blockingDecider}
	bRO, _ := newTestBackend(t, []string{ws}, true, capstate.FSReadWrite, engRO, nil)
	assertFSErrorCode(t, bRO.WriteFileSync(context.Background(), "ro_sync.txt", []byte("x"), WriteFileOptions{}), CodeEROFS)

	// 4. ModeYOLO: writeFileSync succeeds inline!
	engYOLO := &approval.Engine{Mode: approval.ModeYOLO, Decider: blockingDecider}
	bYOLO, _ := newTestBackend(t, []string{ws}, true, capstate.FSReadWrite, engYOLO, nil)
	if err := bYOLO.WriteFileSync(context.Background(), "yolo_sync.txt", []byte("ok"), WriteFileOptions{}); err != nil {
		t.Fatalf("ModeYOLO WriteFileSync failed: %v", err)
	}

	if deciderCalls.Load() != 0 {
		t.Fatalf("Decider was called %d times during *Sync tests (expected 0)", deciderCalls.Load())
	}
}

func TestBackend_AsyncApprovalDenialAndAllow(t *testing.T) {
	ws := t.TempDir()
	var allow atomic.Bool
	eng := &approval.Engine{
		Mode: approval.ModeMutating,
		Decider: approval.DeciderFunc(func(_ context.Context, _ approval.Action) (approval.Reply, error) {
			if allow.Load() {
				return approval.Reply{Decision: approval.AllowOnce}, nil
			}
			return approval.Reply{Decision: approval.DenyOnce, Reason: "no"}, nil
		}),
	}
	b, _ := newTestBackend(t, []string{ws}, true, capstate.FSReadWrite, eng, nil)

	ctx1, col1 := receipts.Start(context.Background(), receipts.Options{})
	assertFSErrorCode(t, b.WriteFile(ctx1, "denied.txt", []byte("nope"), WriteFileOptions{}), CodeEACCES)
	if _, statErr := os.Stat(filepath.Join(ws, "denied.txt")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("denied WriteFile created file on disk!")
	}
	if sum := col1.Finalize(false); sum.Denied != 1 {
		t.Fatalf("expected 1 denied receipt, got %+v", sum)
	}

	allow.Store(true)
	ctx2, col2 := receipts.Start(context.Background(), receipts.Options{})
	if err := b.WriteFile(ctx2, "allowed.txt", []byte("yes"), WriteFileOptions{}); err != nil {
		t.Fatalf("allowed WriteFile failed: %v", err)
	}
	if sum := col2.Finalize(false); sum.Completed != 1 || len(sum.MutatedPaths) != 1 {
		t.Fatalf("expected 1 completed mutated receipt, got %+v", sum)
	}
}

func TestBackend_ImplicitExternalDriftRejectionAndGitUndoPreservation(t *testing.T) {
	ws := canonicalTempDir(t)

	// Initialize a git repo with pre-task staged, unstaged, and untracked files (skip git setup if git absent).
	hasGit := exec.Command("git", "--version").Run() == nil
	stagedFile := filepath.Join(ws, "staged.txt")
	unstagedFile := filepath.Join(ws, "unstaged.txt")
	untrackedFile := filepath.Join(ws, "untracked.txt")

	if err := os.WriteFile(stagedFile, []byte("base-staged\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unstagedFile, []byte("base-unstaged\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if hasGit {
		runGit := func(args ...string) {
			cmd := exec.Command("git", args...)
			cmd.Dir = ws
			cmd.Env = append(os.Environ(),
				"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
				"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
			)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
			}
		}
		runGit("init")
		runGit("add", "staged.txt", "unstaged.txt")
		runGit("commit", "-m", "init")
		// Create pre-task staged edit on staged.txt and pre-task unstaged edit on unstaged.txt.
		if err := os.WriteFile(stagedFile, []byte("pre-task-staged\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit("add", "staged.txt")
		if err := os.WriteFile(unstagedFile, []byte("pre-task-unstaged\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(untrackedFile, []byte("pre-task-untracked\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	b, tr := newTestBackend(t, []string{ws}, true, capstate.FSReadWrite, nil, nil)

	// 1. Read staged.txt -> external edit -> WriteFile WITHOUT expectedVersion MUST reject with CodeConflict!
	if _, err := b.ReadFile(context.Background(), "staged.txt", ReadFileOptions{}); err != nil {
		t.Fatalf("ReadFile staged.txt: %v", err)
	}
	if err := os.WriteFile(stagedFile, []byte("external-drift!\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertFSErrorCode(t, b.WriteFile(context.Background(), "staged.txt", []byte("overwrite-attempt\n"), WriteFileOptions{IsText: true}), CodeConflict)
	assertFSErrorCode(t, b.AppendFile(context.Background(), "staged.txt", []byte("append-attempt\n"), AppendFileOptions{}), CodeConflict)
	assertFSErrorCode(t, b.Unlink(context.Background(), "staged.txt"), CodeConflict)
	if raw, _ := os.ReadFile(stagedFile); string(raw) != "external-drift!\n" {
		t.Fatalf("external drift was overwritten! got %q", string(raw))
	}

	// Restore staged.txt to pre-task state and verify undo preserves pre-task staged, unstaged, and untracked files!
	if err := os.WriteFile(stagedFile, []byte("pre-task-staged\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Re-read after restoring so precondition reflects current disk.
	if _, err := b.ReadFile(context.Background(), "staged.txt", ReadFileOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"staged.txt", "unstaged.txt", "untracked.txt"} {
		if err := b.WriteFile(context.Background(), name, []byte("task-edit-"+name+"\n"), WriteFileOptions{IsText: true}); err != nil {
			t.Fatalf("WriteFile %s: %v", name, err)
		}
	}
	if hasGit {
		dStaged, ok := tr.GetDiff(stagedFile)
		if !ok || dStaged.PreTaskGit != filediff.GitStateStaged {
			t.Fatalf("expected staged.txt PreTaskGit=staged, got %+v (ok=%v)", dStaged, ok)
		}
		dUnstaged, ok := tr.GetDiff(unstagedFile)
		if !ok || dUnstaged.PreTaskGit != filediff.GitStateUnstaged {
			t.Fatalf("expected unstaged.txt PreTaskGit=unstaged, got %+v (ok=%v)", dUnstaged, ok)
		}
		dUntracked, ok := tr.GetDiff(untrackedFile)
		if !ok || dUntracked.PreTaskGit != filediff.GitStateUntracked {
			t.Fatalf("expected untracked.txt PreTaskGit=untracked, got %+v (ok=%v)", dUntracked, ok)
		}
	}
	// Undo all 3 and confirm exact pre-task contents are restored!
	for _, tc := range []struct {
		abs  string
		want string
	}{
		{stagedFile, "pre-task-staged\n"},
		{unstagedFile, "pre-task-unstaged\n"},
		{untrackedFile, "pre-task-untracked\n"},
	} {
		if _, err := tr.Undo(context.Background(), tc.abs); err != nil {
			t.Fatalf("Undo %s: %v", tc.abs, err)
		}
		if raw, _ := os.ReadFile(tc.abs); string(raw) != tc.want {
			t.Fatalf("Undo %s restored %q, want %q", tc.abs, string(raw), tc.want)
		}
	}
}

func TestBackend_FailClosedSizeAndEntryLimits(t *testing.T) {
	ws := t.TempDir()
	guard, err := pathguard.NewPathGuard([]string{ws}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := New(Config{
		FSAccess:      capstate.FSReadWrite,
		Guard:         guard,
		MaxFileBytes:  1024, // 1 KiB cap for fast deterministic test
		MaxDirEntries: 3,
	})
	if err != nil {
		t.Fatal(err)
	}

	bigPath := filepath.Join(ws, "big.bin")
	if err := os.WriteFile(bigPath, bytes.Repeat([]byte("A"), 2048), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = b.ReadFile(context.Background(), "big.bin", ReadFileOptions{})
	assertFSErrorCode(t, err, CodeEFBIG)
	if !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("expected ErrFileTooLarge unwrap, got %v", err)
	}
	// WriteFile exceeding cap also fails closed with EFBIG.
	assertFSErrorCode(t, b.WriteFile(context.Background(), "too_big.bin", bytes.Repeat([]byte("B"), 2048), WriteFileOptions{}), CodeEFBIG)

	// Directory exceeding MaxDirEntries fails closed with CodeTooManyEntries.
	for i := 0; i < 4; i++ {
		if err := os.WriteFile(filepath.Join(ws, "f"+string(rune('0'+i))+".txt"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_, err = b.Readdir(context.Background(), ".", ReaddirOptions{})
	assertFSErrorCode(t, err, CodeTooManyEntries)
}

func TestBackend_AllOperationsPOSIXCodesTextBOMCRLFAndBinary(t *testing.T) {
	ws := canonicalTempDir(t)
	b, tr := newTestBackend(t, []string{ws}, true, capstate.FSReadWrite, nil, nil)

	// ENOENT on missing file & missing parent dir on WriteFile.
	_, err := b.ReadFile(context.Background(), "missing.txt", ReadFileOptions{})
	assertFSErrorCode(t, err, CodeENOENT)
	_, _, err = b.Stat(context.Background(), "missing.txt", StatOptions{})
	assertFSErrorCode(t, err, CodeENOENT)
	assertFSErrorCode(t, b.WriteFile(context.Background(), "no_such_dir/a.txt", []byte("x"), WriteFileOptions{}), CodeENOENT)

	// Mkdir recursive returns first created dir; non-recursive on existing throws EEXIST.
	first, err := b.Mkdir(context.Background(), "a/b/c", MkdirOptions{Recursive: true})
	if err != nil || !strings.HasSuffix(filepath.ToSlash(first), "/a") {
		t.Fatalf("Mkdir recursive: first=%q err=%v", first, err)
	}
	assertFSErrorCode(t, func() error { _, e := b.Mkdir(context.Background(), "a", MkdirOptions{}); return e }(), CodeEEXIST)

	// WriteFile with UTF-8 BOM + CRLF preservation for IsText=true, untouched for IsText=false (binary).
	crlfFile := filepath.Join(ws, "win.txt")
	if err := os.WriteFile(crlfFile, []byte("\xef\xbb\xbfline1\r\nline2\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.WriteFile(context.Background(), "win.txt", []byte("line1\nline3\n"), WriteFileOptions{IsText: true}); err != nil {
		t.Fatalf("WriteFile text: %v", err)
	}
	if raw, _ := os.ReadFile(crlfFile); !bytes.Equal(raw, []byte("\xef\xbb\xbfline1\r\nline3\r\n")) {
		t.Fatalf("expected BOM+CRLF preserved, got %q", string(raw))
	}

	binPayload := []byte{0x00, 0x01, 0x0a, 0xff}
	if err := b.WriteFile(context.Background(), "data.bin", binPayload, WriteFileOptions{IsText: false}); err != nil {
		t.Fatalf("WriteFile binary: %v", err)
	}
	if raw, _ := os.ReadFile(filepath.Join(ws, "data.bin")); !bytes.Equal(raw, binPayload) {
		t.Fatalf("binary payload mutated: got %x want %x", raw, binPayload)
	}

	// Exclusive write ("wx") rejects existing with EEXIST.
	assertFSErrorCode(t, b.WriteFile(context.Background(), "data.bin", []byte("x"), WriteFileOptions{Flag: "wx"}), CodeEEXIST)

	// AppendFile is atomic, diffable, and undoable!
	if err := b.WriteFile(context.Background(), "log.txt", []byte("one\n"), WriteFileOptions{IsText: true}); err != nil {
		t.Fatal(err)
	}
	if err := b.AppendFile(context.Background(), "log.txt", []byte("two\n"), AppendFileOptions{}); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(filepath.Join(ws, "log.txt")); string(raw) != "one\ntwo\n" {
		t.Fatalf("AppendFile result=%q", string(raw))
	}

	// CopyFile with COPYFILE_EXCL rejects existing dest with EEXIST.
	if err := b.CopyFile(context.Background(), "log.txt", "log_copy.txt", COPYFILE_EXCL); err != nil {
		t.Fatalf("CopyFile: %v", err)
	}
	assertFSErrorCode(t, b.CopyFile(context.Background(), "log.txt", "log_copy.txt", COPYFILE_EXCL), CodeEEXIST)

	// Rename tracks both endpoints and can be inspected via tracker.
	if err := b.Rename(context.Background(), "log_copy.txt", "log_moved.txt"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if _, ok := tr.GetDiff(filepath.Join(ws, "log_moved.txt")); !ok {
		t.Fatalf("expected renamed destination to be tracked in filediff.Tracker")
	}

	// Stat & Lstat predicates + EISDIR on ReadFile(dir) + ENOTDIR on Readdir(file).
	stDir, ok, err := b.Stat(context.Background(), "a", StatOptions{})
	if err != nil || !ok || !stDir.IsDirectory() || stDir.IsFile() || stDir.IsSymbolicLink() {
		t.Fatalf("Stat dir unexpected: %+v ok=%v err=%v", stDir, ok, err)
	}
	_, err = b.ReadFile(context.Background(), "a", ReadFileOptions{})
	assertFSErrorCode(t, err, CodeEISDIR)
	_, err = b.Readdir(context.Background(), "log.txt", ReaddirOptions{})
	assertFSErrorCode(t, err, CodeENOTDIR)

	// Rmdir fails with ENOTEMPTY on non-empty dir; Rm recursive removes it cleanly.
	assertFSErrorCode(t, b.Rmdir(context.Background(), "a", RmdirOptions{}), CodeENOTEMPTY)
	assertFSErrorCode(t, b.Rm(context.Background(), "a", RmOptions{Recursive: false}), CodeEISDIR)
	if err := b.Rm(context.Background(), "a", RmOptions{Recursive: true}); err != nil {
		t.Fatalf("Rm recursive: %v", err)
	}
	if exists, err := b.Exists(context.Background(), "a"); err != nil || exists {
		t.Fatalf("expected dir a removed, exists=%v err=%v", exists, err)
	}

	// Cp recursive copies directory tree cleanly.
	if _, err := b.Mkdir(context.Background(), "src/sub", MkdirOptions{Recursive: true}); err != nil {
		t.Fatal(err)
	}
	if err := b.WriteFile(context.Background(), "src/sub/item.txt", []byte("cp-val"), WriteFileOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := b.Cp(context.Background(), "src", "dst", CpOptions{Recursive: true}); err != nil {
		t.Fatalf("Cp recursive: %v", err)
	}
	if raw, err := b.ReadFile(context.Background(), "dst/sub/item.txt", ReadFileOptions{}); err != nil || string(raw) != "cp-val" {
		t.Fatalf("Cp copied file mismatch: raw=%q err=%v", string(raw), err)
	}

	// Glob matches brace & ** patterns and respects Exclude.
	matches, err := b.Glob(context.Background(), []string{"**/*.{txt,bin}"}, GlobOptions{Exclude: []string{"dst/**"}})
	if err != nil {
		t.Fatalf("Glob: %v", err)
	}
	if !slices.Contains(matches, "src/sub/item.txt") || !slices.Contains(matches, "data.bin") || slices.Contains(matches, "dst/sub/item.txt") {
		t.Fatalf("unexpected Glob matches: %v", matches)
	}
}

func TestBackend_Audit356_OversizedBaselineUndoNeverTruncates(t *testing.T) {
	ws := canonicalTempDir(t)
	bigContent := bytes.Repeat([]byte("A"), 2048)
	bigPath := filepath.Join(ws, "big.txt")
	bigDelPath := filepath.Join(ws, "big_del.txt")
	if err := os.WriteFile(bigPath, bigContent, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bigDelPath, bigContent, 0o600); err != nil {
		t.Fatal(err)
	}

	guard, err := pathguard.NewPathGuard([]string{ws}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	tr := filediff.NewTracker(guard, nil)
	b, err := New(Config{
		FSAccess:     capstate.FSReadWrite,
		Guard:        guard,
		Tracker:      tr,
		MaxFileBytes: 1024, // smaller than 2048-byte files on disk
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Overwrite oversized file -> tracker marks CanUndo=false; Undo refuses with ErrUndoSnapshotTooLarge (no 0-byte truncation!).
	if err := b.WriteFile(context.Background(), "big.txt", []byte("replacement"), WriteFileOptions{IsText: true}); err != nil {
		t.Fatalf("WriteFile over oversized file: %v", err)
	}
	fd, ok := tr.GetDiff(bigPath)
	if !ok {
		t.Fatalf("expected diff record for overwritten oversized file")
	}
	if fd.CanUndo {
		t.Fatalf("expected CanUndo=false for oversized baseline, got true")
	}
	if _, err := tr.Undo(context.Background(), bigPath); !errors.Is(err, filediff.ErrUndoSnapshotTooLarge) {
		t.Fatalf("expected ErrUndoSnapshotTooLarge on Undo, got %v", err)
	}
	if raw, _ := os.ReadFile(bigPath); string(raw) != "replacement" {
		t.Fatalf("Undo unexpectedly mutated big.txt to %q", string(raw))
	}

	// 2. Unlink oversized file -> tracker marks CanUndo=false; Undo refuses (no 0-byte recreation!).
	if err := b.Unlink(context.Background(), "big_del.txt"); err != nil {
		t.Fatalf("Unlink oversized file: %v", err)
	}
	fdDel, ok := tr.GetDiff(bigDelPath)
	if !ok || fdDel.CanUndo {
		t.Fatalf("expected CanUndo=false diff for unlinked oversized file, got ok=%v fd=%+v", ok, fdDel)
	}
	if _, err := tr.Undo(context.Background(), bigDelPath); !errors.Is(err, filediff.ErrUndoSnapshotTooLarge) {
		t.Fatalf("expected ErrUndoSnapshotTooLarge on Undo of deleted oversized file, got %v", err)
	}
	if _, statErr := os.Stat(bigDelPath); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("Undo unexpectedly recreated 0-byte big_del.txt!")
	}
}

func TestBackend_Audit356_GlobFiltersSensitivePaths(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for rel, body := range map[string]string{
		".env":           "SECRET=1",
		"server.key":     "KEY=1",
		"sub/.env.local": "SECRET=2",
		"visible.txt":    "ok",
	} {
		if err := os.WriteFile(filepath.Join(ws, rel), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	b, _ := newTestBackend(t, []string{ws}, true, capstate.FSRead, nil, nil)
	// Explicit static sensitive paths are denied with EACCES by PathGuard.
	_, err := b.Glob(context.Background(), []string{".env"}, GlobOptions{})
	assertFSErrorCode(t, err, CodeEACCES)
	_, err = b.Glob(context.Background(), []string{"server.key"}, GlobOptions{})
	assertFSErrorCode(t, err, CodeEACCES)

	// Wildcard walks skip sensitive entries without leaking their paths.
	matches, err := b.Glob(context.Background(), []string{"**/*", ".env*", "*.key", "sub/.*"}, GlobOptions{})
	if err != nil {
		t.Fatalf("Glob: %v", err)
	}
	for _, m := range matches {
		if strings.Contains(m, ".env") || strings.Contains(m, "server.key") {
			t.Fatalf("Glob leaked sensitive path %q in %v", m, matches)
		}
	}
	if !slices.Contains(matches, "visible.txt") {
		t.Fatalf("expected visible.txt in matches, got %v", matches)
	}
}

func TestBackend_Audit356_RenameDirGuardAndOversizedTracking(t *testing.T) {
	ws := canonicalTempDir(t)
	if err := os.MkdirAll(filepath.Join(ws, "protected_dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "protected_dir", ".env"), []byte("TOKEN=secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	bigPath := filepath.Join(ws, "big_src.txt")
	if err := os.WriteFile(bigPath, bytes.Repeat([]byte("B"), 2048), 0o600); err != nil {
		t.Fatal(err)
	}

	var prompts atomic.Int32
	eng := &approval.Engine{
		Mode: approval.ModeMutating,
		Decider: approval.DeciderFunc(func(_ context.Context, _ approval.Action) (approval.Reply, error) {
			prompts.Add(1)
			return approval.Reply{Decision: approval.AllowOnce}, nil
		}),
	}
	guard, err := pathguard.NewPathGuard([]string{ws}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	tr := filediff.NewTracker(guard, nil)
	b, err := New(Config{
		FSAccess:     capstate.FSReadWrite,
		Guard:        guard,
		Tracker:      tr,
		Approval:     eng,
		MaxFileBytes: 1024,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Renaming a directory containing .env must fail with EACCES BEFORE approval prompt!
	assertFSErrorCode(t, b.Rename(context.Background(), "protected_dir", "moved_dir"), CodeEACCES)
	if prompts.Load() != 0 {
		t.Fatalf("expected 0 approval prompts for PathGuard-forbidden dir rename, got %d", prompts.Load())
	}

	// 2. Renaming an oversized regular file tracks both endpoints with CanUndo=false
	// and enforces streamed version conflict detection on subsequent renames.
	if err := b.Rename(context.Background(), "big_src.txt", "big_dst.txt"); err != nil {
		t.Fatalf("Rename oversized file: %v", err)
	}
	dstAbs := filepath.Join(ws, "big_dst.txt")
	fdSrc, okSrc := tr.GetDiff(bigPath)
	fdDst, okDst := tr.GetDiff(dstAbs)
	if !okSrc || fdSrc.CanUndo || !okDst || fdDst.CanUndo {
		t.Fatalf("expected oversized rename endpoints tracked with CanUndo=false: src=(%v,%+v) dst=(%v,%+v)", okSrc, fdSrc, okDst, fdDst)
	}
	// Mutate big_dst.txt externally -> next rename must fail with CodeConflict!
	if err := os.WriteFile(dstAbs, bytes.Repeat([]byte("C"), 2048), 0o600); err != nil {
		t.Fatal(err)
	}
	assertFSErrorCode(t, b.Rename(context.Background(), "big_dst.txt", "big_dst2.txt"), CodeConflict)
}

func TestBackend_Audit356_RmGuardBeforeEISDIRAndOverflowTracking(t *testing.T) {
	ws := canonicalTempDir(t)
	if err := os.WriteFile(filepath.Join(ws, ".env"), []byte("SECRET=1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "dir_ro"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "batch_dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"f1.txt", "f2.txt", "f3.txt"} {
		if err := os.WriteFile(filepath.Join(ws, "batch_dir", name), []byte("data-"+name), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Rm on .env fails with PathGuard EACCES, and Rm on dir under ModeReadOnly fails with EROFS (NOT EISDIR!).
	engRO := &approval.Engine{Mode: approval.ModeReadOnly}
	bRO, _ := newTestBackend(t, []string{ws}, true, capstate.FSReadWrite, engRO, nil)
	assertFSErrorCode(t, bRO.Rm(context.Background(), ".env", RmOptions{Recursive: false}), CodeEACCES)
	assertFSErrorCode(t, bRO.Rm(context.Background(), "dir_ro", RmOptions{Recursive: false}), CodeEROFS)

	// 1b. Rm on nonexistent target: recursive+force succeeds (nil); recursive+!force returns ENOENT (NOT EACCES!).
	bRW, _ := newTestBackend(t, []string{ws}, true, capstate.FSReadWrite, nil, nil)
	if err := bRW.Rm(context.Background(), "missing_tree", RmOptions{Recursive: true, Force: true}); err != nil {
		t.Fatalf("Rm nonexistent with recursive+force expected nil, got %v", err)
	}
	assertFSErrorCode(t, bRW.Rm(context.Background(), "missing_tree", RmOptions{Recursive: true, Force: false}), CodeENOENT)
	if err := bRW.Rm(context.Background(), "missing_file.txt", RmOptions{Recursive: false, Force: true}); err != nil {
		t.Fatalf("Rm nonexistent file with force expected nil, got %v", err)
	}
	assertFSErrorCode(t, bRW.Rm(context.Background(), "missing_file.txt", RmOptions{Recursive: false, Force: false}), CodeENOENT)

	// 2. Recursive Rm exceeding MaxBatchFiles still records overflow files on tracker with CanUndo=false!
	guard, err := pathguard.NewPathGuard([]string{ws}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	tr := filediff.NewTracker(guard, nil)
	bBatch, err := New(Config{
		FSAccess:      capstate.FSReadWrite,
		Guard:         guard,
		Tracker:       tr,
		MaxBatchFiles: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := bBatch.Rm(context.Background(), "batch_dir", RmOptions{Recursive: true}); err != nil {
		t.Fatalf("Rm recursive with overflow: %v", err)
	}
	f1Abs := filepath.Join(ws, "batch_dir", "f1.txt")
	f2Abs := filepath.Join(ws, "batch_dir", "f2.txt")
	f3Abs := filepath.Join(ws, "batch_dir", "f3.txt")
	if fd1, ok := tr.GetDiff(f1Abs); !ok || !fd1.CanUndo {
		t.Fatalf("expected f1.txt to be snapshot-undoable, got ok=%v fd=%+v", ok, fd1)
	}
	for _, over := range []string{f2Abs, f3Abs} {
		fd, ok := tr.GetDiff(over)
		if !ok || fd.CanUndo {
			t.Fatalf("expected overflow file %s tracked with CanUndo=false, got ok=%v fd=%+v", over, ok, fd)
		}
		if _, err := tr.Undo(context.Background(), over); !errors.Is(err, filediff.ErrUndoSnapshotTooLarge) {
			t.Fatalf("expected ErrUndoSnapshotTooLarge for overflow file %s, got %v", over, err)
		}
	}
}

func TestBackend_Audit356_CpGuardsSelfCopyAndBatchCaps(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "src.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "existing.txt"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".env"), []byte("SECRET=1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "tree"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		if err := os.WriteFile(filepath.Join(ws, "tree", name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Single-file !force Cp enforces PathGuard & Approval BEFORE checking dest existence!
	noForce := false
	engRO := &approval.Engine{Mode: approval.ModeReadOnly}
	bRO, _ := newTestBackend(t, []string{ws}, true, capstate.FSReadWrite, engRO, nil)
	assertFSErrorCode(t, bRO.Cp(context.Background(), "src.txt", ".env", CpOptions{Force: &noForce}), CodeEACCES)
	assertFSErrorCode(t, bRO.Cp(context.Background(), "src.txt", "existing.txt", CpOptions{Force: &noForce}), CodeEROFS)

	// 2. Self-copy guard (dir -> dir and dir -> dir/nested) returns EINVAL; MaxBatchFiles fails closed!
	guard, err := pathguard.NewPathGuard([]string{ws}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	bCap, err := New(Config{
		FSAccess:      capstate.FSReadWrite,
		Guard:         guard,
		MaxBatchFiles: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	assertFSErrorCode(t, bCap.Cp(context.Background(), "tree", "tree", CpOptions{Recursive: true}), CodeEINVAL)
	assertFSErrorCode(t, bCap.Cp(context.Background(), "tree", "tree/nested", CpOptions{Recursive: true}), CodeEINVAL)
	assertFSErrorCode(t, bCap.Cp(context.Background(), "tree", "tree_copy", CpOptions{Recursive: true}), CodeTooManyEntries)
}

func TestBackend_Audit356_RmdirPostApprovalTOCTOU(t *testing.T) {
	ws := t.TempDir()
	dirA := filepath.Join(ws, "target_dir")
	if err := os.MkdirAll(dirA, 0o755); err != nil {
		t.Fatal(err)
	}
	eng := &approval.Engine{
		Mode: approval.ModeMutating,
		Decider: approval.DeciderFunc(func(_ context.Context, _ approval.Action) (approval.Reply, error) {
			// Replace target_dir with a regular file during approval to simulate TOCTOU mutation.
			_ = os.Remove(dirA)
			_ = os.WriteFile(dirA, []byte("not-a-dir"), 0o600)
			return approval.Reply{Decision: approval.AllowOnce}, nil
		}),
	}
	b, _ := newTestBackend(t, []string{ws}, true, capstate.FSReadWrite, eng, nil)
	assertFSErrorCode(t, b.Rmdir(context.Background(), "target_dir", RmdirOptions{}), CodeENOTDIR)
	if raw, err := os.ReadFile(dirA); err != nil || string(raw) != "not-a-dir" {
		t.Fatalf("Rmdir deleted swapped non-directory file! raw=%q err=%v", string(raw), err)
	}
}
