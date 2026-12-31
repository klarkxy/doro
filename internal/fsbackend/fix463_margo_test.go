package fsbackend

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/hostcap/capstate"
	"github.com/klarkxy/doro/internal/pathguard"
)

// TestFix463DeleteAndRenameParticipateInWriteGuardAndSetResolvedPath verifies Findings #5 and #9:
// - Unlink, Rm (single & recursive), and Rename check WriteGuard conflicts and record mutations.
// - Rm populates canonical ResolvedPath and ArgsHash on approval.Action.
func TestFix463DeleteAndRenameParticipateInWriteGuardAndSetResolvedPath(t *testing.T) {
	dir := t.TempDir()
	f1 := filepath.Join(dir, "one.txt")
	f2 := filepath.Join(dir, "two.txt")
	f3 := filepath.Join(dir, "three.txt")
	if err := os.WriteFile(f1, []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f2, []byte("2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f3, []byte("3"), 0o644); err != nil {
		t.Fatal(err)
	}

	var sawRmAction approval.Action
	eng := &approval.Engine{
		Mode: approval.ModeMutating,
		Decider: approval.DeciderFunc(func(_ context.Context, act approval.Action) (approval.Reply, error) {
			if act.Kind == approval.ActionFSDelete {
				sawRmAction = act
			}
			return approval.Reply{Decision: approval.AllowOnce}, nil
		}),
	}
	guard, err := pathguard.NewPathGuard([]string{dir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}
	b, err := New(Config{
		FSAccess: capstate.FSReadWrite,
		Guard:    guard,
		Approval: eng,
	})
	if err != nil {
		t.Fatalf("fsbackend.New: %v", err)
	}

	wg := approval.NewWriteGuard()
	ctxA := approval.WithWriteGuard(t.Context(), wg, "sub-A")

	// Hold an active lease as sub-B on f1 -> sub-A's Unlink MUST fail with conflict!
	leaseB, err := wg.BeginWrite("sub-B", f1, "one.txt", "")
	if err != nil {
		t.Fatalf("BeginWrite sub-B: %v", err)
	}
	if err := b.Unlink(ctxA, "one.txt"); err == nil {
		leaseB.Release()
		t.Fatal("expected Unlink to fail with write conflict while sub-B holds lease")
	}
	leaseB.Release()

	// After release, Unlink succeeds and records a "deleted" mutation in WriteGuard.
	if err := b.Unlink(ctxA, "one.txt"); err != nil {
		t.Fatalf("Unlink after release: %v", err)
	}

	// Rm populates ResolvedPath + ArgsHash and records a mutation.
	if err := b.Rm(ctxA, "two.txt", RmOptions{}); err != nil {
		t.Fatalf("Rm: %v", err)
	}
	if sawRmAction.ResolvedPath == "" || sawRmAction.ArgsHash == "" {
		t.Fatalf("expected Rm approval action to set ResolvedPath and ArgsHash, got %+v", sawRmAction)
	}

	// Rename records mutations in WriteGuard.
	if err := b.Rename(ctxA, "three.txt", "three-moved.txt"); err != nil {
		t.Fatalf("Rename: %v", err)
	}

	muts := wg.RecentMutations()
	if len(muts) < 4 {
		t.Fatalf("expected WriteGuard mutations for unlink + rm + rename (src+dst), got %d: %+v", len(muts), muts)
	}

	// R2 #2: Same-owner concurrent BeginWrite on the same path MUST fail with conflict.
	l1, err := wg.BeginWrite("same-owner", f1, "one.txt", "")
	if err != nil {
		t.Fatalf("first BeginWrite: %v", err)
	}
	if _, err := wg.BeginWrite("same-owner", f1, "one.txt", ""); err == nil {
		l1.Release()
		t.Fatal("expected same-owner concurrent BeginWrite to return *WriteConflictError")
	}
	l1.Release()
}
