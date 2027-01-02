package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestFileArchiveIndexExternalModificationsAndInvalidation(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clk := func() time.Time { return now }
	dir := t.TempDir()
	store, err := NewFileArchiveStore(FileArchiveStoreConfig{
		Dir:       dir,
		Retention: 2 * time.Hour,
		Clock:     clk,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	const ns = "ext-mod"
	keyA := SessionKey{Namespace: ns, Name: "alpha"}
	keyB := SessionKey{Namespace: ns, Name: "beta"}
	keyC := SessionKey{Namespace: ns, Name: "gamma"}

	if _, err := store.Save(ctx, PersistedSession{
		SessionID: "id-alpha",
		Key:       keyA,
		Archive:   ArchiveRecord{ArchivedAt: now},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Save(ctx, PersistedSession{
		SessionID: "id-beta",
		Key:       keyB,
		Archive:   ArchiveRecord{ArchivedAt: now},
	}, nil); err != nil {
		t.Fatal(err)
	}

	scopePath, pathA := store.pathsForKey(keyA)
	_, pathB := store.pathsForKey(keyB)
	_, pathC := store.pathsForKey(keyC)

	// Age timestamps past archiveRacyWindow so the fast-path index is exercised.
	oldWall := time.Now().Add(-2 * time.Second)
	for _, p := range []string{pathA, pathB, scopePath, dir} {
		if err := os.Chtimes(p, oldWall, oldWall); err != nil {
			t.Fatal(err)
		}
	}

	// Prime index via LookupSessionID, List, and PruneExpired.
	if got, ok, err := store.LookupSessionID(ctx, ns, "id-alpha"); err != nil || !ok || got != keyA {
		t.Fatalf("primed lookup alpha = (%+v, %v, %v)", got, ok, err)
	}
	if got, ok, err := store.LookupSessionID(ctx, ns, "unseen-name"); err != nil || ok || got != (SessionKey{}) {
		t.Fatalf("primed lookup unseen = (%+v, %v, %v)", got, ok, err)
	}
	items, err := store.List(ctx, ns)
	if err != nil || len(items) != 2 {
		t.Fatalf("primed list = (%d, %v)", len(items), err)
	}
	if n, err := store.PruneExpired(ctx); err != nil || n != 0 {
		t.Fatalf("primed prune = (%d, %v)", n, err)
	}

	// 1. External file drop (simulating a second process writing keyC atomically).
	envC := diskArchiveEnvelope{
		Version:    ArchiveSchemaVersion,
		ArchivedAt: now,
		Session: PersistedSession{
			SessionID: "id-gamma-ext",
			Key:       keyC,
			Archive:   ArchiveRecord{ArchivedAt: now},
		},
	}
	rawC, err := json.Marshal(envC)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(scopePath, pathC, rawC); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := store.LookupSessionID(ctx, ns, "id-gamma-ext"); err != nil || !ok || got != keyC {
		t.Fatalf("external file drop not detected by LookupSessionID: (%+v, %v, %v)", got, ok, err)
	}
	if items, err := store.List(ctx, ns); err != nil || len(items) != 3 {
		t.Fatalf("external file drop not detected by List: len=%d err=%v", len(items), err)
	}

	// Age timestamps again to re-enter fast path.
	oldWall2 := time.Now().Add(-1500 * time.Millisecond)
	for _, p := range []string{pathA, pathB, pathC, scopePath, dir} {
		if err := os.Chtimes(p, oldWall2, oldWall2); err != nil {
			t.Fatal(err)
		}
	}
	// Warm fast path again.
	if got, ok, err := store.LookupSessionID(ctx, ns, "id-beta"); err != nil || !ok || got != keyB {
		t.Fatalf("re-warmed lookup beta = (%+v, %v, %v)", got, ok, err)
	}

	// 2. External in-place overwrite of an existing file (even when dir mtime is unchanged!).
	envB2 := diskArchiveEnvelope{
		Version:    ArchiveSchemaVersion,
		ArchivedAt: now,
		Session: PersistedSession{
			SessionID: "id-beta-modified-in-place",
			Key:       keyB,
			Archive:   ArchiveRecord{ArchivedAt: now},
		},
	}
	rawB2, err := json.Marshal(envB2)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pathB, rawB2, 0o600); err != nil {
		t.Fatal(err)
	}
	// Old ID hit MUST detect in-place overwrite via Lstat validation and NOT return stale keyB.
	if got, ok, err := store.LookupSessionID(ctx, ns, "id-beta"); err != nil || ok {
		t.Fatalf("in-place overwrite returned stale old ID: (%+v, %v, %v)", got, ok, err)
	}
	// New ID is now visible because the failed Lstat triggered a scope refresh.
	if got, ok, err := store.LookupSessionID(ctx, ns, "id-beta-modified-in-place"); err != nil || !ok || got != keyB {
		t.Fatalf("in-place overwrite new ID not found: (%+v, %v, %v)", got, ok, err)
	}
	// List also sees the updated SessionID.
	items, err = store.List(ctx, ns)
	if err != nil || len(items) != 3 {
		t.Fatalf("list after in-place overwrite: len=%d err=%v", len(items), err)
	}
	foundUpdated := false
	for _, it := range items {
		if it.Key == keyB && it.SessionID == "id-beta-modified-in-place" {
			foundUpdated = true
		}
	}
	if !foundUpdated {
		t.Fatalf("List returned stale session for keyB: %+v", items)
	}

	// 3. External deletion via os.Remove.
	if err := os.Remove(pathC); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := store.LookupSessionID(ctx, ns, "id-gamma-ext"); err != nil || ok {
		t.Fatalf("externally deleted archive still returned by LookupSessionID: (%+v, %v, %v)", got, ok, err)
	}
	if items, err := store.List(ctx, ns); err != nil || len(items) != 2 {
		t.Fatalf("externally deleted archive still returned by List: len=%d err=%v", len(items), err)
	}

	// 4. Advancing clock expires cached entries without any disk mutation.
	oldWall3 := time.Now().Add(-1 * time.Second)
	for _, p := range []string{pathA, pathB, scopePath, dir} {
		if err := os.Chtimes(p, oldWall3, oldWall3); err != nil {
			t.Fatal(err)
		}
	}
	// Prime fast path at non-expired time.
	if _, ok, err := store.LookupSessionID(ctx, ns, "id-alpha"); err != nil || !ok {
		t.Fatalf("expected alpha before expiry: ok=%v err=%v", ok, err)
	}
	// Advance clock past retention (2h).
	now = now.Add(3 * time.Hour)
	if got, ok, err := store.LookupSessionID(ctx, ns, "id-alpha"); err != nil || ok {
		t.Fatalf("LookupSessionID returned expired cached entry: (%+v, %v, %v)", got, ok, err)
	}
	pruned, err := store.PruneExpired(ctx)
	if err != nil || pruned != 2 {
		t.Fatalf("PruneExpired after clock advance = (%d, %v), want (2, nil)", pruned, err)
	}
	if _, err := os.Stat(scopePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected empty scope dir removed after pruning all entries, stat err=%v", err)
	}
}

func TestFileArchiveListCacheOwnsData(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	store, err := NewFileArchiveStore(FileArchiveStoreConfig{
		Dir:   dir,
		Clock: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	key := SessionKey{Namespace: "own", Name: "one"}
	_, err = store.Save(context.Background(), PersistedSession{
		SessionID: "id-own",
		Key:       key,
		Env:       map[string]string{"K": "v1"},
		UnsetEnv:  []string{"U1"},
		History:   []TurnRecord{{Turn: 1, Code: "orig"}},
		Archive: ArchiveRecord{
			ArchivedAt: now,
			Snapshots:  map[string]json.RawMessage{"s": json.RawMessage(`{"x":1}`)},
		},
		TouchedFiles: []PersistedFileState{{Path: "a.txt", LastWrittenHash: "h1"}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	scopePath, filePath := store.pathsForKey(key)
	oldWall := time.Now().Add(-2 * time.Second)
	_ = os.Chtimes(filePath, oldWall, oldWall)
	_ = os.Chtimes(scopePath, oldWall, oldWall)

	for i := range 3 {
		items, err := store.List(context.Background(), "own")
		if err != nil || len(items) != 1 {
			t.Fatalf("iter %d: List = (%d, %v)", i, len(items), err)
		}
		it := items[0]
		if it.Env["K"] != "v1" || it.UnsetEnv[0] != "U1" || it.History[0].Code != "orig" ||
			string(it.Archive.Snapshots["s"]) != `{"x":1}` || it.TouchedFiles[0].Path != "a.txt" {
			t.Fatalf("iter %d: cached List entry mutated: %+v", i, it)
		}
		// Mutate every returned slice/map/buffer aggressively.
		it.Env["K"] = "corrupted"
		it.UnsetEnv[0] = "corrupted"
		it.History[0].Code = "corrupted"
		it.Archive.Snapshots["s"][0] = '!'
		it.TouchedFiles[0].Path = "corrupted"
	}
}

func TestFileArchiveIndexConcurrentOperations(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileArchiveStore(FileArchiveStoreConfig{
		Dir:       dir,
		Retention: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	const ns = "conc"
	var wg sync.WaitGroup
	errs := make(chan error, 8)

	for i := range 4 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for j := range 10 {
				key := SessionKey{Namespace: ns, Name: fmt.Sprintf("w%d-k%d", worker, j%3)}
				id := fmt.Sprintf("sess-%d-%d", worker, j)
				if _, err := store.Save(ctx, PersistedSession{
					SessionID: id,
					Key:       key,
					Archive:   ArchiveRecord{ArchivedAt: time.Now()},
				}, nil); err != nil {
					errs <- err
					return
				}
				if _, _, err := store.LookupSessionID(ctx, ns, id); err != nil {
					errs <- err
					return
				}
				if _, err := store.List(ctx, ns); err != nil {
					errs <- err
					return
				}
				if _, err := store.PruneExpired(ctx); err != nil {
					errs <- err
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	// Verify root dir exists and is cleanable.
	if _, err := os.Stat(filepath.Join(dir, scopeDirName(ns))); err != nil {
		t.Fatalf("scope dir stat: %v", err)
	}
}

func TestFileArchiveIndexMargoRegressions(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	store, err := NewFileArchiveStore(FileArchiveStoreConfig{
		Dir:       dir,
		Retention: 2 * time.Hour,
		Clock:     func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	const ns = "margo-reg"
	keyA := SessionKey{Namespace: ns, Name: "a"}
	keyB := SessionKey{Namespace: ns, Name: "b"}
	keyExt := SessionKey{Namespace: ns, Name: "ext"}

	// Seed keyA directly on disk with a non-nil empty nested map in Archive.Extra (#6).
	scopePath, pathA := store.pathsForKey(keyA)
	if err := os.MkdirAll(scopePath, 0o700); err != nil {
		t.Fatal(err)
	}
	rawA, err := json.Marshal(diskArchiveEnvelope{
		Version:    ArchiveSchemaVersion,
		ArchivedAt: now,
		Session: PersistedSession{
			SessionID: "id-a",
			Key:       keyA,
			Archive: ArchiveRecord{
				ArchivedAt: now,
				Extra:      map[string]any{"nested": map[string]any{}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pathA, rawA, 0o600); err != nil {
		t.Fatal(err)
	}
	oldWall := time.Now().Add(-2 * time.Second)
	_ = os.Chtimes(pathA, oldWall, oldWall)
	_ = os.Chtimes(scopePath, oldWall, oldWall)
	_ = os.Chtimes(dir, oldWall, oldWall)

	// Warm both lookup and list caches.
	if items, err := store.List(ctx, ns); err != nil || len(items) != 1 {
		t.Fatalf("warm List = (%d, %v)", len(items), err)
	}
	// Second List hits cache: verify non-nil empty nested map preserved (#6).
	items, err := store.List(ctx, ns)
	if err != nil || len(items) != 1 {
		t.Fatalf("cached List = (%d, %v)", len(items), err)
	}
	nested, ok := items[0].Archive.Extra["nested"].(map[string]any)
	if !ok || nested == nil {
		t.Fatalf("cached List lost non-nil empty nested map in Archive.Extra: %#v", items[0].Archive.Extra)
	}

	// External file drop followed immediately by a local Save must NOT mask the external file (#5).
	_, pathExt := store.pathsForKey(keyExt)
	envExt := diskArchiveEnvelope{
		Version:    ArchiveSchemaVersion,
		ArchivedAt: now,
		Session: PersistedSession{
			SessionID: "id-ext-before-save",
			Key:       keyExt,
			Archive:   ArchiveRecord{ArchivedAt: now},
		},
	}
	rawExt, err := json.Marshal(envExt)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(scopePath, pathExt, rawExt); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Save(ctx, PersistedSession{
		SessionID: "id-b",
		Key:       keyB,
		Archive:   ArchiveRecord{ArchivedAt: now},
	}, nil); err != nil {
		t.Fatal(err)
	}
	// Age timestamps past racy window so LookupSessionID would trust a wrongly-stamped index.
	_, pathB := store.pathsForKey(keyB)
	oldWall2 := time.Now().Add(-1500 * time.Millisecond)
	for _, p := range []string{pathA, pathB, pathExt, scopePath, dir} {
		_ = os.Chtimes(p, oldWall2, oldWall2)
	}
	if got, found, err := store.LookupSessionID(ctx, ns, "id-ext-before-save"); err != nil || !found || got != keyExt {
		t.Fatalf("local Save masked externally dropped archive: (%+v, %v, %v)", got, found, err)
	}

	// Cross-namespace file dropped in scopeDir must not leak via LookupSessionID even after ListAll (#8).
	crossPath := filepath.Join(scopePath, sessionFileName("cross"))
	envCross := diskArchiveEnvelope{
		Version:    ArchiveSchemaVersion,
		ArchivedAt: now,
		Session: PersistedSession{
			SessionID: "id-cross-ns",
			Key:       SessionKey{Namespace: "other-ns", Name: "cross"},
			Archive:   ArchiveRecord{ArchivedAt: now},
		},
	}
	rawCross, err := json.Marshal(envCross)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(crossPath, rawCross, 0o600); err != nil {
		t.Fatal(err)
	}
	oldWall3 := time.Now().Add(-1 * time.Second)
	_ = os.Chtimes(crossPath, oldWall3, oldWall3)
	_ = os.Chtimes(scopePath, oldWall3, oldWall3)
	if _, err := store.ListAll(ctx); err != nil {
		t.Fatalf("ListAll: %v", err)
	}
	if got, found, err := store.LookupSessionID(ctx, ns, "id-cross-ns"); err != nil || found {
		t.Fatalf("LookupSessionID leaked cross-namespace archive after ListAll: (%+v, %v, %v)", got, found, err)
	}
}
