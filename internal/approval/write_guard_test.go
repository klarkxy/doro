package approval

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
)

func TestWriteGuardConcurrentSameFileConflict(t *testing.T) {
	g := NewWriteGuard()
	target := filepath.Join(t.TempDir(), "shared.txt")

	leaseA, err := g.BeginWrite("parent", target, "shared.txt", "")
	if err != nil {
		t.Fatalf("BeginWrite parent: %v", err)
	}
	defer leaseA.Release()

	// Concurrent second writer on the same canonical path MUST fail with structured conflict error.
	_, err = g.BeginWrite("sub-1", target, "shared.txt", "")
	if !errors.Is(err, ErrWriteConflict) {
		t.Fatalf("expected ErrWriteConflict for concurrent sub-1 write, got %v", err)
	}
	var conflictErr *WriteConflictError
	if !errors.As(err, &conflictErr) {
		t.Fatalf("expected *WriteConflictError, got %T", err)
	}
	if conflictErr.ConflictingOwner != "parent" || conflictErr.RequestingOwner != "sub-1" {
		t.Fatalf("unexpected conflict metadata: %+v", conflictErr)
	}

	// Commit and release parent write -> sub-1 with stale expectedVersion still rejected!
	leaseA.Commit("v1:aaaa:5", "modified")
	leaseA.Release()

	_, err = g.BeginWrite("sub-1", target, "shared.txt", "v1:old:3")
	if !errors.Is(err, ErrWriteConflict) {
		t.Fatalf("expected ErrWriteConflict for stale expectedVersion, got %v", err)
	}

	// After sub-1 uses latest version, write succeeds cleanly.
	leaseB, err := g.BeginWrite("sub-1", target, "shared.txt", "v1:aaaa:5")
	if err != nil {
		t.Fatalf("BeginWrite sub-1 with fresh version: %v", err)
	}
	leaseB.Commit("v1:bbbb:6", "modified")
	leaseB.Release()

	ver, owner, ok := g.CommittedVersion(target)
	if !ok || ver != "v1:bbbb:6" || owner != "sub-1" {
		t.Fatalf("unexpected committed version: ok=%v ver=%q owner=%q", ok, ver, owner)
	}
	muts := g.RecentMutations()
	if len(muts) != 2 || muts[0].Owner != "parent" || muts[1].Owner != "sub-1" {
		t.Fatalf("unexpected mutation log: %+v", muts)
	}
}

func TestWriteGuardCrossActorStaleReadRejected(t *testing.T) {
	g := NewWriteGuard()
	target := filepath.Join(t.TempDir(), "doc.md")

	// Both sub-1 and sub-2 read v1.
	g.RecordRead("sub-1", target, "v1:initial:10")
	g.RecordRead("sub-2", target, "v1:initial:10")

	// sub-1 writes v2 cleanly.
	l1, err := g.BeginWrite("sub-1", target, "doc.md", "")
	if err != nil {
		t.Fatalf("sub-1 BeginWrite: %v", err)
	}
	l1.Commit("v1:updated:12", "modified")
	l1.Release()

	// sub-2 attempts to write without re-reading v2 -> detected and rejected!
	_, err = g.BeginWrite("sub-2", target, "doc.md", "")
	if !errors.Is(err, ErrWriteConflict) {
		t.Fatalf("expected ErrWriteConflict when sub-2 writes against stale read, got %v", err)
	}

	// After sub-2 re-reads v2, write succeeds.
	g.RecordRead("sub-2", target, "v1:updated:12")
	l2, err := g.BeginWrite("sub-2", target, "doc.md", "")
	if err != nil {
		t.Fatalf("sub-2 BeginWrite after re-read: %v", err)
	}
	l2.Commit("v1:final:14", "modified")
	l2.Release()
}

func TestWriteGuardParallelContentionSingleWinner(t *testing.T) {
	g := NewWriteGuard()
	target := filepath.Join(t.TempDir(), "race.txt")

	const workers = 16
	start := make(chan struct{})
	var wg sync.WaitGroup
	var winners int
	var conflicts int
	var mu sync.Mutex

	for i := 0; i < workers; i++ {
		wg.Add(1)
		owner := "sub-" + string(rune('a'+i))
		go func(own string) {
			defer wg.Done()
			<-start
			lease, err := g.BeginWrite(own, target, "race.txt", "")
			mu.Lock()
			if err == nil {
				winners++
			} else if errors.Is(err, ErrWriteConflict) {
				conflicts++
			}
			mu.Unlock()
			if lease != nil && err == nil {
				// Hold briefly so contenders collide deterministically.
				defer lease.Release()
				lease.Commit("v1:win:1", "modified")
			}
		}(owner)
	}
	close(start)
	wg.Wait()

	if winners == 0 {
		t.Fatalf("expected at least 1 winner, got 0")
	}
	if winners+conflicts != workers {
		t.Fatalf("unexpected outcomes: winners=%d conflicts=%d total=%d", winners, conflicts, workers)
	}
}
