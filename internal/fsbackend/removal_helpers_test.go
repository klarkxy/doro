package fsbackend

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/hostcap/capstate"
	"github.com/klarkxy/doro/internal/receipts"
)

func TestUnlinkPostApprovalCheckUnlinkTarget(t *testing.T) {
	ws := canonicalTempDir(t)
	outside := canonicalTempDir(t)
	outsideFile := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Probe symlink support before running the TOCTOU swap test (Windows CI may lack SeCreateSymbolicLinkPrivilege).
	probeLink := filepath.Join(ws, "probe_link")
	if err := os.Symlink(outsideFile, probeLink); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlinks unavailable on Windows: %v", err)
		}
		t.Fatalf("symlink probe failed: %v", err)
	}
	if err := os.Remove(probeLink); err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(ws, "swap_target.txt")
	if err := os.WriteFile(target, []byte("regular"), 0o600); err != nil {
		t.Fatal(err)
	}

	eng := &approval.Engine{
		Mode: approval.ModeMutating,
		Decider: approval.DeciderFunc(func(_ context.Context, _ approval.Action) (approval.Reply, error) {
			// Replace the approved regular file with an escaping symlink during approval.
			// ResolveLeafPathWithHopsCtx still resolves the leaf to target (same path), so
			// only post-approval CheckUnlinkTarget catches the workspace escape.
			if err := os.Remove(target); err != nil {
				return approval.Reply{}, err
			}
			if err := os.Symlink(outsideFile, target); err != nil {
				return approval.Reply{}, err
			}
			return approval.Reply{Decision: approval.AllowOnce}, nil
		}),
	}

	b, _ := newTestBackend(t, []string{ws}, true, capstate.FSReadWrite, eng, nil)
	ctx, col := receipts.Start(context.Background(), receipts.Options{})
	err := b.Unlink(ctx, "swap_target.txt")
	assertFSErrorCode(t, err, CodeEACCES)

	// The swapped symlink must not have been removed.
	info, lstatErr := os.Lstat(target)
	if lstatErr != nil {
		t.Fatalf("expected swapped symlink to remain after PathGuard refusal, got lstat err=%v", lstatErr)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected swap_target.txt to remain a symlink, mode=%v", info.Mode())
	}

	sum := col.Finalize(false)
	if len(sum.Items) != 1 {
		t.Fatalf("expected 1 receipt, got %d (%+v)", len(sum.Items), sum.Items)
	}
	if sum.Items[0].ErrorCategory != "path_guard" {
		t.Fatalf("expected path_guard receipt category, got %q", sum.Items[0].ErrorCategory)
	}
}

func TestRemovalErrorCodesAcrossUnlinkRmRmdir(t *testing.T) {
	ws := canonicalTempDir(t)
	regFile := filepath.Join(ws, "file.txt")
	if err := os.WriteFile(regFile, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	emptyDir := filepath.Join(ws, "empty_dir")
	if err := os.Mkdir(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	nonEmptyDir := filepath.Join(ws, "non_empty_dir")
	if err := os.Mkdir(nonEmptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nonEmptyDir, "child.txt"), []byte("child"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".env"), []byte("SECRET=1"), 0o600); err != nil {
		t.Fatal(err)
	}

	b, _ := newTestBackend(t, []string{ws}, true, capstate.FSReadWrite, nil, nil)
	ctx := context.Background()

	// Unlink error contracts.
	assertFSErrorCode(t, b.Unlink(ctx, "empty_dir"), CodeEISDIR)
	assertFSErrorCode(t, b.Unlink(ctx, "missing.txt"), CodeENOENT)
	assertFSErrorCode(t, b.Unlink(ctx, ".env"), CodeEACCES)

	// Rm error contracts.
	assertFSErrorCode(t, b.Rm(ctx, "empty_dir", RmOptions{}), CodeEISDIR)
	assertFSErrorCode(t, b.Rm(ctx, "missing.txt", RmOptions{}), CodeENOENT)
	if err := b.Rm(ctx, "missing.txt", RmOptions{Force: true}); err != nil {
		t.Fatalf("Rm missing with Force=true expected nil, got %v", err)
	}
	assertFSErrorCode(t, b.Rm(ctx, ".env", RmOptions{}), CodeEACCES)

	// Rmdir error contracts.
	assertFSErrorCode(t, b.Rmdir(ctx, "file.txt", RmdirOptions{}), CodeENOTDIR)
	assertFSErrorCode(t, b.Rmdir(ctx, "file.txt", RmdirOptions{Recursive: true}), CodeENOTDIR)
	assertFSErrorCode(t, b.Rmdir(ctx, "non_empty_dir", RmdirOptions{}), CodeENOTEMPTY)
	assertFSErrorCode(t, b.Rmdir(ctx, "missing_dir", RmdirOptions{}), CodeENOENT)
	assertFSErrorCode(t, b.Rmdir(ctx, ".env", RmdirOptions{}), CodeEACCES)

	// Verify receipt category consistency for PathGuard denials on Rm and Rmdir.
	for _, tc := range []struct {
		name string
		call func(context.Context) error
	}{
		{name: "unlink", call: func(c context.Context) error { return b.Unlink(c, ".env") }},
		{name: "rm", call: func(c context.Context) error { return b.Rm(c, ".env", RmOptions{}) }},
		{name: "rmdir", call: func(c context.Context) error { return b.Rmdir(c, ".env", RmdirOptions{}) }},
	} {
		t.Run("receipt_category_"+tc.name, func(t *testing.T) {
			rctx, col := receipts.Start(ctx, receipts.Options{})
			assertFSErrorCode(t, tc.call(rctx), CodeEACCES)
			sum := col.Finalize(false)
			if len(sum.Items) != 1 || sum.Items[0].ErrorCategory != "path_guard" {
				t.Fatalf("%s: expected 1 path_guard receipt, got %+v", tc.name, sum.Items)
			}
		})
	}
}

func TestRemovalPostApprovalPathSwapConflictMessages(t *testing.T) {
	ws := canonicalTempDir(t)
	dirA := filepath.Join(ws, "dir_a")
	dirB := filepath.Join(ws, "dir_b")
	if err := os.MkdirAll(dirA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dirB, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirA, "item.txt"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirB, "item.txt"), []byte("b"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dirA, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dirB, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}

	parentLink := filepath.Join(ws, "parent_link")
	if err := os.Symlink(dirA, parentLink); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlinks unavailable on Windows: %v", err)
		}
		t.Fatalf("symlink failed: %v", err)
	}

	cases := []struct {
		name       string
		relPath    string
		wantSubstr string
		invoke     func(*Backend, context.Context, string) error
	}{
		{
			name:       "unlink",
			relPath:    filepath.Join("parent_link", "item.txt"),
			wantSubstr: "target path changed during unlink",
			invoke:     func(b *Backend, ctx context.Context, p string) error { return b.Unlink(ctx, p) },
		},
		{
			name:       "rm",
			relPath:    filepath.Join("parent_link", "item.txt"),
			wantSubstr: "target path changed during rm",
			invoke:     func(b *Backend, ctx context.Context, p string) error { return b.Rm(ctx, p, RmOptions{}) },
		},
		{
			name:       "rmdir",
			relPath:    filepath.Join("parent_link", "sub"),
			wantSubstr: "target directory changed during rmdir",
			invoke:     func(b *Backend, ctx context.Context, p string) error { return b.Rmdir(ctx, p, RmdirOptions{}) },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove(parentLink)
			if err := os.Symlink(dirA, parentLink); err != nil {
				t.Fatal(err)
			}
			eng := &approval.Engine{
				Mode: approval.ModeMutating,
				Decider: approval.DeciderFunc(func(_ context.Context, _ approval.Action) (approval.Reply, error) {
					if err := os.Remove(parentLink); err != nil {
						return approval.Reply{}, err
					}
					if err := os.Symlink(dirB, parentLink); err != nil {
						return approval.Reply{}, err
					}
					return approval.Reply{Decision: approval.AllowOnce}, nil
				}),
			}
			b, _ := newTestBackend(t, []string{ws}, true, capstate.FSReadWrite, eng, nil)
			err := tc.invoke(b, context.Background(), tc.relPath)
			assertFSErrorCode(t, err, CodeConflict)
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("expected conflict error containing %q, got %q", tc.wantSubstr, err.Error())
			}
		})
	}
}
