package npmpkg

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/mode"
)

// Covers #1 (9d9bac109476): queued Install / SeedLockfile / PrepareForImport
// honor ctx cancellation while waiting on an in-progress install.
func TestP2_9d9bac109476_CancelableInstallSerialization(t *testing.T) {
	mr := newMockRegistry(t, "")
	mr.addVersion(t, "pkg-a", "1.0.0", &mockPkgVersion{
		Files: map[string]string{
			"package.json": `{"name":"pkg-a","version":"1.0.0"}`,
			"index.js":     `export const a = 1;`,
		},
	}, true)
	mr.addVersion(t, "pkg-b", "1.0.0", &mockPkgVersion{
		Files: map[string]string{
			"package.json": `{"name":"pkg-b","version":"1.0.0"}`,
			"index.js":     `export const b = 2;`,
		},
	}, true)

	approveEntered := make(chan struct{}, 1)
	releaseApprove := make(chan struct{})
	cache := NewCache(filepath.Join(t.TempDir(), "cache"), DefaultUnpackLimits())
	inst := &Installer{
		Registry: &RegistryClient{
			Router: &RegistryRouter{DefaultRegistry: &RegistryConfig{ID: "public", URL: mr.server.URL}},
		},
		Cache: cache,
		Approve: func(ctx context.Context, req InstallApprovalRequest) error {
			if req.Package == "pkg-a" {
				select {
				case approveEntered <- struct{}{}:
				default:
				}
				<-releaseApprove
			}
			return nil
		},
	}
	bridge, err := NewBridge(BridgeOptions{
		Installer: inst,
		AutoFetch: AutoFetchAllowed,
	})
	if err != nil {
		t.Fatalf("NewBridge: %v", err)
	}

	firstDone := make(chan error, 1)
	go func() {
		_, err := bridge.Install(context.Background(), []PackageSpec{{Name: "pkg-a"}}, InstallOptions{})
		firstDone <- err
	}()
	<-approveEntered

	// Queued PrepareForImport with short timeout must return promptly while first Install is blocked.
	ctxPrep, cancelPrep := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancelPrep()
	start := time.Now()
	_, prepErr := bridge.PrepareForImport(ctxPrep, "pkg-b", "/app/main.js")
	if !errors.Is(prepErr, context.DeadlineExceeded) {
		t.Fatalf("queued PrepareForImport err = %v, want context.DeadlineExceeded", prepErr)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("queued PrepareForImport blocked for %v instead of respecting timeout", elapsed)
	}

	// Queued SeedLockfile must also cancel promptly.
	ctxSeed, cancelSeed := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancelSeed()
	_, seedErr := bridge.SeedLockfile(ctxSeed, NewLockfile())
	if !errors.Is(seedErr, context.DeadlineExceeded) {
		t.Fatalf("queued SeedLockfile err = %v, want context.DeadlineExceeded", seedErr)
	}

	close(releaseApprove)
	if err := <-firstDone; err != nil {
		t.Fatalf("first Install failed: %v", err)
	}
}

// Covers #2 (b3ef85230505): OnGraphUpdated synchronously invoking Install/SeedLockfile
// must not deadlock on the install lock.
func TestP2_b3ef85230505_OnGraphUpdatedReentrantInstallNoDeadlock(t *testing.T) {
	mr := newMockRegistry(t, "")
	mr.addVersion(t, "app-a", "1.0.0", &mockPkgVersion{
		Files: map[string]string{
			"package.json": `{"name":"app-a","version":"1.0.0"}`,
			"index.js":     `export const a = 1;`,
		},
	}, true)
	mr.addVersion(t, "app-b", "1.0.0", &mockPkgVersion{
		Files: map[string]string{
			"package.json": `{"name":"app-b","version":"1.0.0"}`,
			"index.js":     `export const b = 2;`,
		},
	}, true)

	cache := NewCache(filepath.Join(t.TempDir(), "cache"), DefaultUnpackLimits())
	inst := &Installer{
		Registry: &RegistryClient{
			Router: &RegistryRouter{DefaultRegistry: &RegistryConfig{ID: "public", URL: mr.server.URL}},
		},
		Cache: cache,
	}

	var bridge *Bridge
	var triggered atomic.Bool
	var nestedErr error
	var err error
	bridge, err = NewBridge(BridgeOptions{
		Installer: inst,
		OnGraphUpdated: func(lock *Lockfile, graph *MountedGraph) {
			if _, hasA := lock.Roots["app-a"]; hasA && triggered.CompareAndSwap(false, true) {
				_, nestedErr = bridge.Install(context.Background(), []PackageSpec{{Name: "app-b"}}, InstallOptions{})
			}
		},
	})
	if err != nil {
		t.Fatalf("NewBridge: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := bridge.Install(context.Background(), []PackageSpec{{Name: "app-a"}}, InstallOptions{})
		done <- err
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("outer Install failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("re-entrant Install inside OnGraphUpdated deadlocked")
	}
	if nestedErr != nil {
		t.Fatalf("nested Install inside OnGraphUpdated failed: %v", nestedErr)
	}
	if _, ok := bridge.VirtualView().RootInstance("app-b"); !ok {
		t.Fatalf("expected app-b mounted after re-entrant Install")
	}
}

// Covers #3 (f3c400095a10): concurrent PrepareForImport re-checks mounted state
// under install lock and does not overwrite an explicit shared@1.2.0 with latest 2.1.0.
func TestP2_f3c400095a10_ConcurrentPrepareReusesMountedVersion(t *testing.T) {
	mr := newMockRegistry(t, "")
	mr.addVersion(t, "shared", "1.2.0", &mockPkgVersion{
		Files: map[string]string{
			"package.json": `{"name":"shared","version":"1.2.0"}`,
			"index.js":     `export const v = "1.2.0";`,
		},
	}, false)
	mr.addVersion(t, "shared", "2.1.0", &mockPkgVersion{
		Files: map[string]string{
			"package.json": `{"name":"shared","version":"2.1.0"}`,
			"index.js":     `export const v = "2.1.0";`,
		},
	}, true)

	approveEntered := make(chan struct{}, 1)
	releaseApprove := make(chan struct{})
	cache := NewCache(filepath.Join(t.TempDir(), "cache"), DefaultUnpackLimits())
	inst := &Installer{
		Registry: &RegistryClient{
			Router: &RegistryRouter{DefaultRegistry: &RegistryConfig{ID: "public", URL: mr.server.URL}},
		},
		Cache: cache,
		Approve: func(ctx context.Context, req InstallApprovalRequest) error {
			select {
			case approveEntered <- struct{}{}:
			default:
			}
			<-releaseApprove
			return nil
		},
	}
	bridge, err := NewBridge(BridgeOptions{
		Installer: inst,
		AutoFetch: AutoFetchAllowed,
	})
	if err != nil {
		t.Fatalf("NewBridge: %v", err)
	}

	var wg sync.WaitGroup
	var installErr, prepErr error
	var prepRes *PrepareResult
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, installErr = bridge.Install(context.Background(), []PackageSpec{{Name: "shared", Range: "1.2.0"}}, InstallOptions{})
	}()
	<-approveEntered
	hitsAfterFirstFetch := mr.packumentHit.Load()

	go func() {
		defer wg.Done()
		prepRes, prepErr = bridge.PrepareForImport(context.Background(), "shared", "/app/main.js")
	}()
	time.Sleep(40 * time.Millisecond)
	close(releaseApprove)
	wg.Wait()

	if installErr != nil {
		t.Fatalf("explicit Install(shared@1.2.0) failed: %v", installErr)
	}
	if prepErr != nil {
		t.Fatalf("concurrent PrepareForImport failed: %v", prepErr)
	}
	if !prepRes.AlreadyMounted || prepRes.Instance.Version != "1.2.0" {
		t.Fatalf("PrepareForImport = %+v, want AlreadyMounted=true Version=1.2.0", prepRes)
	}
	root, ok := bridge.VirtualView().RootInstance("shared")
	if !ok || root.Version != "1.2.0" {
		t.Fatalf("root shared = (%+v, %v), want 1.2.0 preserved (not overwritten by latest 2.1.0)", root, ok)
	}
	if got := mr.packumentHit.Load(); got != hitsAfterFirstFetch {
		t.Fatalf("PrepareForImport hit registry %d extra times, want 0", got-hitsAfterFirstFetch)
	}
}

// Covers #4 (804fccde66b8): probing a directory path (e.g. main: "lib") returns
// mode.ErrModuleNotFound in Bridge.Load while unverified regular files still return ErrLockCorrupt.
func TestP2_804fccde66b8_DirectoryProbeReturnsModuleNotFound(t *testing.T) {
	mr := newMockRegistry(t, "")
	mr.addVersion(t, "demo", "1.0.0", &mockPkgVersion{
		Files: map[string]string{
			"package.json": `{"name":"demo","version":"1.0.0","main":"lib"}`,
			"lib/index.js": `module.exports = "from-lib";`,
		},
	}, true)

	cacheDir := filepath.Join(t.TempDir(), "cache")
	cache := NewCache(cacheDir, DefaultUnpackLimits())
	inst := &Installer{
		Registry: &RegistryClient{
			Router: &RegistryRouter{DefaultRegistry: &RegistryConfig{ID: "public", URL: mr.server.URL}},
		},
		Cache: cache,
	}
	bridge, err := NewBridge(BridgeOptions{Installer: inst})
	if err != nil {
		t.Fatalf("NewBridge: %v", err)
	}
	res, err := bridge.Install(context.Background(), []PackageSpec{{Name: "demo", Range: "1.0.0"}}, InstallOptions{})
	if err != nil {
		t.Fatalf("Install demo: %v", err)
	}
	pkg, _ := res.Graph.RootInstance("demo")

	// Probing directory via /node_modules/demo/lib and canonical /pkg/.../lib must return mode.ErrModuleNotFound.
	if _, err := bridge.Load("/node_modules/demo/lib"); !errors.Is(err, mode.ErrModuleNotFound) {
		t.Fatalf("Load(/node_modules/demo/lib) = %v, want mode.ErrModuleNotFound", err)
	}
	if _, err := bridge.Load(pkg.VirtualRoot + "/lib"); !errors.Is(err, mode.ErrModuleNotFound) {
		t.Fatalf("Load(vroot/lib) = %v, want mode.ErrModuleNotFound", err)
	}
	// Probing lib/index.js succeeds.
	if data, err := bridge.Load("/node_modules/demo/lib/index.js"); err != nil || !strings.Contains(string(data), "from-lib") {
		t.Fatalf("Load(/node_modules/demo/lib/index.js) = (%q, %v)", string(data), err)
	}

	// Unverified regular file injected in the directory must STILL fail with ErrLockCorrupt.
	extra := filepath.Join(cache.entryDir(pkg.CacheDomain, pkg.Integrity), filesSubdirName, "lib", "rogue.js")
	if err := os.WriteFile(extra, []byte("rogue"), 0o644); err != nil {
		t.Fatalf("write rogue: %v", err)
	}
	if _, err := bridge.Load("/node_modules/demo/lib/rogue.js"); !errors.Is(err, ErrLockCorrupt) {
		t.Fatalf("Load(unverified rogue.js) = %v, want ErrLockCorrupt", err)
	}
}

// Covers #5 (1a16a4e08f7a) and #6 (66d30c06b0a0): flight leader preserves context
// values in PrePublish, and concurrent waiters receive isolated FileHashes copies.
func TestP2_1a16a4e08f7a_66d30c06b0a0_CacheFlightCtxValuesAndFileHashesClone(t *testing.T) {
	type ctxKey string
	const principalKey ctxKey = "principal"

	raw, sri := buildTestTarball(t, map[string]string{
		"package.json": `{"name":"ctx-pkg","version":"1.0.0"}`,
		"index.js":     `module.exports = 42;`,
	})
	cache := NewCache(filepath.Join(t.TempDir(), "cache"), DefaultUnpackLimits())

	fetchStarted := make(chan struct{}, 1)
	releaseFetch := make(chan struct{})
	var leaderSawVal, followerSawVal atomic.Bool

	var wg sync.WaitGroup
	var cp1, cp2 *CachedPackage
	var err1, err2 error
	wg.Add(2)

	// Leader with principal value in ctx.
	go func() {
		defer wg.Done()
		ctx := context.WithValue(context.Background(), principalKey, "win-leader")
		cp1, err1 = cache.Ensure(ctx, "pub_ctx", "public", "ctx-pkg", "1.0.0", sri,
			func(fCtx context.Context) (io.ReadCloser, error) {
				select {
				case fetchStarted <- struct{}{}:
				default:
				}
				<-releaseFetch
				return io.NopCloser(bytes.NewReader(raw)), nil
			},
			func(pCtx context.Context) error {
				if pCtx.Value(principalKey) != "win-leader" {
					return fmt.Errorf("missing leader principal: %v", pCtx.Value(principalKey))
				}
				leaderSawVal.Store(true)
				return nil
			},
		)
	}()
	<-fetchStarted

	// Follower with its own principal value in ctx.
	go func() {
		defer wg.Done()
		ctx := context.WithValue(context.Background(), principalKey, "win-follower")
		cp2, err2 = cache.Ensure(ctx, "pub_ctx", "public", "ctx-pkg", "1.0.0", sri,
			func(fCtx context.Context) (io.ReadCloser, error) {
				return nil, errors.New("follower must not fetch")
			},
			func(pCtx context.Context) error {
				if pCtx.Value(principalKey) != "win-follower" {
					return fmt.Errorf("missing follower principal: %v", pCtx.Value(principalKey))
				}
				followerSawVal.Store(true)
				return nil
			},
		)
	}()
	time.Sleep(40 * time.Millisecond)
	close(releaseFetch)
	wg.Wait()

	if err1 != nil || err2 != nil {
		t.Fatalf("Ensure failed: err1=%v err2=%v", err1, err2)
	}
	if !leaderSawVal.Load() || !followerSawVal.Load() {
		t.Fatalf("context values not preserved: leader=%v follower=%v", leaderSawVal.Load(), followerSawVal.Load())
	}

	// Mutating cp1.Meta.FileHashes must NOT affect cp2.Meta.FileHashes.
	delete(cp1.Meta.FileHashes, "index.js")
	if _, ok := cp2.Meta.FileHashes["index.js"]; !ok {
		t.Fatalf("mutating cp1.Meta.FileHashes corrupted cp2.Meta.FileHashes")
	}
}

// Covers #7 (568140f0d286): repairing a partially corrupted cache entry keeps
// existing healthy files readable for concurrent mounted graphs and atomically
// publishes a new immutable revision directory.
func TestP2_568140f0d286_CacheRepairPreservesExistingDirForReaders(t *testing.T) {
	raw, sri := buildTestTarball(t, map[string]string{
		"package.json": `{"name":"rep","version":"1.0.0"}`,
		"good.js":      `module.exports = "good";`,
		"bad.js":       `module.exports = "orig";`,
	})
	cache := NewCache(filepath.Join(t.TempDir(), "cache"), DefaultUnpackLimits())
	cp1, err := cache.Ensure(context.Background(), "pub_rep", "public", "rep", "1.0.0", sri,
		func(ctx context.Context) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(raw)), nil
		}, nil)
	if err != nil {
		t.Fatalf("initial Ensure: %v", err)
	}

	// Mount a graph pointing to cp1.FilesDir.
	lock := NewLockfile()
	id := CanonicalInstanceID("public", "rep", "1.0.0", sri, "")
	vroot := CanonicalVirtualRoot("public", "rep", "1.0.0", sri)
	lock.Roots["rep"] = id
	lock.Packages[id] = LockedPackage{
		InstanceID:     id,
		RegistryID:     "public",
		CacheDomain:    "pub_rep",
		Name:           "rep",
		Version:        "1.0.0",
		Integrity:      sri,
		VirtualRoot:    vroot,
		HasPackageJSON: true,
	}
	mg1, err := NewMountedGraph(lock, map[string]*CachedPackage{id: cp1})
	if err != nil {
		t.Fatalf("NewMountedGraph: %v", err)
	}

	// Corrupt ONLY bad.js so LookupVerified fails and triggers cache repair.
	if err := os.WriteFile(filepath.Join(cp1.FilesDir, "bad.js"), []byte("CORRUPTED"), 0o644); err != nil {
		t.Fatalf("corrupt bad.js: %v", err)
	}
	if _, err := cache.LookupVerified("pub_rep", sri); !errors.Is(err, ErrLockCorrupt) {
		t.Fatalf("corrupted LookupVerified = %v, want ErrLockCorrupt", err)
	}

	// Repair via Ensure.
	cp2, err := cache.Ensure(context.Background(), "pub_rep", "public", "rep", "1.0.0", sri,
		func(ctx context.Context) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(raw)), nil
		}, nil)
	if err != nil {
		t.Fatalf("repair Ensure failed: %v", err)
	}
	if cp2.FilesDir == cp1.FilesDir {
		t.Fatalf("expected repaired cache entry to publish a new immutable revision directory")
	}

	// Existing MountedGraph reading untouched good.js MUST still succeed (old dir was not deleted!).
	if data, err := mg1.ReadFile(vroot + "/good.js"); err != nil || !strings.Contains(string(data), "good") {
		t.Fatalf("existing MountedGraph ReadFile(good.js) after repair = (%q, %v)", string(data), err)
	}

	// New LookupVerified points to repaired revision and verifies cleanly.
	hit, err := cache.LookupVerified("pub_rep", sri)
	if err != nil {
		t.Fatalf("post-repair LookupVerified failed: %v", err)
	}
	if hit.FilesDir != cp2.FilesDir {
		t.Fatalf("post-repair FilesDir = %q, want %q", hit.FilesDir, cp2.FilesDir)
	}
}

// Covers #9 (5f1a1559691a) and #10 (06843ffd18bc): lockfile dependency name
// mismatch rejection + MountedGraph returned map mutation isolation.
func TestP2_5f1a1559691a_06843ffd18bc_LockfileDepValidationAndGraphImmutability(t *testing.T) {
	sriA := ComputeSRI512([]byte("pkg-a"))
	sriB := ComputeSRI512([]byte("pkg-b"))
	idA := CanonicalInstanceID("public", "app-a", "1.0.0", sriA, "")
	idB := CanonicalInstanceID("public", "app-b", "1.0.0", sriB, "")

	mkBaseLock := func() *Lockfile {
		l := NewLockfile()
		l.Roots["app-a"] = idA
		l.Packages[idA] = LockedPackage{
			InstanceID:   idA,
			RegistryID:   "public",
			CacheDomain:  "pub_default",
			Name:         "app-a",
			Version:      "1.0.0",
			Integrity:    sriA,
			VirtualRoot:  CanonicalVirtualRoot("public", "app-a", "1.0.0", sriA),
			Dependencies: map[string]string{"app-b": idB},
		}
		l.Packages[idB] = LockedPackage{
			InstanceID:  idB,
			RegistryID:  "public",
			CacheDomain: "pub_default",
			Name:        "app-b",
			Version:     "1.0.0",
			Integrity:   sriB,
			VirtualRoot: CanonicalVirtualRoot("public", "app-b", "1.0.0", sriB),
		}
		return l
	}

	// Valid baseline passes.
	if err := mkBaseLock().Validate(); err != nil {
		t.Fatalf("baseline Validate failed: %v", err)
	}

	// Mismatched dependency edge name must fail with ErrLockCorrupt.
	badDep := mkBaseLock()
	pkgA := badDep.Packages[idA]
	pkgA.Dependencies = map[string]string{"shared": idB}
	badDep.Packages[idA] = pkgA
	if err := badDep.Validate(); !errors.Is(err, ErrLockCorrupt) {
		t.Fatalf("mismatched Dependencies name = %v, want ErrLockCorrupt", err)
	}

	// Mismatched optional dependency name must fail with ErrLockCorrupt.
	badOpt := mkBaseLock()
	pkgA = badOpt.Packages[idA]
	pkgA.OptionalDependencies = map[string]string{"other": idB}
	badOpt.Packages[idA] = pkgA
	if err := badOpt.Validate(); !errors.Is(err, ErrLockCorrupt) {
		t.Fatalf("mismatched OptionalDependencies name = %v, want ErrLockCorrupt", err)
	}

	// Mismatched peer dependency name must fail with ErrLockCorrupt.
	badPeer := mkBaseLock()
	pkgA = badPeer.Packages[idA]
	pkgA.PeerDependencies = map[string]string{"other-peer": idB}
	badPeer.Packages[idA] = pkgA
	if err := badPeer.Validate(); !errors.Is(err, ErrLockCorrupt) {
		t.Fatalf("mismatched PeerDependencies name = %v, want ErrLockCorrupt", err)
	}

	// Invalid dependency name syntax must fail with ErrLockCorrupt.
	badName := mkBaseLock()
	pkgA = badName.Packages[idA]
	pkgA.Dependencies = map[string]string{"../escape": idB}
	badName.Packages[idA] = pkgA
	if err := badName.Validate(); !errors.Is(err, ErrLockCorrupt) {
		t.Fatalf("invalid dependency name = %v, want ErrLockCorrupt", err)
	}

	// MountedGraph immutability: mutating Dependencies on returned LockedPackage
	// must NOT mutate internal graph edges.
	dirA := t.TempDir()
	dirB := t.TempDir()
	mg, err := NewMountedGraph(mkBaseLock(), map[string]*CachedPackage{
		idA: {
			CacheDomain: "pub_default", Integrity: sriA, FilesDir: dirA,
			Meta: CacheEntryMetadata{Name: "app-a", Version: "1.0.0", RegistryID: "public", CacheDomain: "pub_default", Integrity: sriA},
		},
		idB: {
			CacheDomain: "pub_default", Integrity: sriB, FilesDir: dirB,
			Meta: CacheEntryMetadata{Name: "app-b", Version: "1.0.0", RegistryID: "public", CacheDomain: "pub_default", Integrity: sriB},
		},
	})
	if err != nil {
		t.Fatalf("NewMountedGraph: %v", err)
	}
	gotA, ok := mg.RootInstance("app-a")
	if !ok {
		t.Fatalf("missing root app-a")
	}
	delete(gotA.Dependencies, "app-b")
	if dep, ok := mg.ResolveDependency(gotA.InstanceID, "app-b"); !ok || dep.Name != "app-b" {
		t.Fatalf("mutating RootInstance result corrupted ResolveDependency: (%+v, %v)", dep, ok)
	}
	gotByID, _ := mg.PackageByID(idA)
	delete(gotByID.Dependencies, "app-b")
	gotByVR, _ := mg.PackageByVirtualRoot(gotA.VirtualRoot)
	delete(gotByVR.Dependencies, "app-b")
	list := mg.ListPackages()
	for i := range list {
		delete(list[i].Dependencies, "app-b")
	}
	if dep, ok := mg.ResolveDependency(idA, "app-b"); !ok || dep.Name != "app-b" {
		t.Fatalf("mutating PackageByID/VirtualRoot/ListPackages corrupted graph: (%+v, %v)", dep, ok)
	}
}

// Covers #11 (e14e289258f7): parseJSInt bounds checks prevent silent 32-bit wrap
// and reject out-of-range JS numbers.
func TestP2_e14e289258f7_ParseJSIntBounds(t *testing.T) {
	if _, err := parseJSIntWithBounds(int64(4294967296), "offset", math.MinInt32, math.MaxInt32); !errors.Is(err, mode.ErrInvalidArgument) {
		t.Fatalf("32-bit overflow int64 got %v, want mode.ErrInvalidArgument", err)
	}
	if _, err := parseJSIntWithBounds(float64(4294967296), "offset", math.MinInt32, math.MaxInt32); !errors.Is(err, mode.ErrInvalidArgument) {
		t.Fatalf("32-bit overflow float64 got %v, want mode.ErrInvalidArgument", err)
	}
	if _, err := parseJSInt(int64(1)<<53, "offset"); !errors.Is(err, mode.ErrInvalidArgument) {
		t.Fatalf("unsafe JS int64 got %v, want mode.ErrInvalidArgument", err)
	}
	if _, err := parseJSInt(float64(1e20), "offset"); !errors.Is(err, mode.ErrInvalidArgument) {
		t.Fatalf("out-of-range float64 got %v, want mode.ErrInvalidArgument", err)
	}
	if got, err := parseJSIntWithBounds(int64(100), "offset", math.MinInt32, math.MaxInt32); err != nil || got != 100 {
		t.Fatalf("valid int64 = (%d, %v), want (100, nil)", got, err)
	}
}

// Covers #12 (d369fa464a16): truncated HTTP body in Info/Search reports
// CodeRegistryHTTP (not ErrBudgetExceeded), and canceled read reports CodeCanceled.
func TestP2_d369fa464a16_TruncatedResponseNotBudgetExceeded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"name":"demo"`))
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
			}
		}
	}))
	defer srv.Close()

	client := &RegistryClient{
		Router: &RegistryRouter{DefaultRegistry: &RegistryConfig{ID: "public", URL: srv.URL}},
	}
	_, infoErr := client.Info(context.Background(), "demo")
	if infoErr == nil {
		t.Fatalf("expected error on truncated packument")
	}
	if errors.Is(infoErr, ErrBudgetExceeded) {
		t.Fatalf("truncated packument misclassified as ErrBudgetExceeded: %v", infoErr)
	}
	var pe *PackageError
	if !errors.As(infoErr, &pe) || pe.Code != CodeRegistryHTTP {
		t.Fatalf("truncated packument err = %v, want CodeRegistryHTTP", infoErr)
	}

	_, searchErr := client.Search(context.Background(), "demo", SearchOptions{})
	if searchErr == nil {
		t.Fatalf("expected error on truncated search")
	}
	if errors.Is(searchErr, ErrBudgetExceeded) {
		t.Fatalf("truncated search misclassified as ErrBudgetExceeded: %v", searchErr)
	}
	if !errors.As(searchErr, &pe) || pe.Code != CodeRegistryHTTP {
		t.Fatalf("truncated search err = %v, want CodeRegistryHTTP", searchErr)
	}
}

// Covers #13 (7cce1f007ac2): RegistryClient.Budgets.MaxTarballBytes is enforced
// even when Cache.Limits.MaxTarballBytes is much larger.
func TestP2_7cce1f007ac2_RegistryMaxTarballBytesEnforced(t *testing.T) {
	mr := newMockRegistry(t, "")
	mr.addVersion(t, "bigtar", "1.0.0", &mockPkgVersion{
		Files: map[string]string{
			"package.json": `{"name":"bigtar","version":"1.0.0"}`,
			"data.js":      `export const x = "` + strings.Repeat("abcdefghij0123456789", 200) + `";`,
		},
	}, true)

	regClient := &RegistryClient{
		Router:  &RegistryRouter{DefaultRegistry: &RegistryConfig{ID: "public", URL: mr.server.URL}},
		Budgets: RegistryBudgets{MaxTarballBytes: 128}, // much smaller than Cache's 32 MiB default
	}
	inst := &Installer{
		Registry: regClient,
		Cache:    NewCache(filepath.Join(t.TempDir(), "cache"), DefaultUnpackLimits()),
	}
	_, err := inst.Install(context.Background(), nil, []PackageSpec{{Name: "bigtar", Range: "1.0.0"}}, InstallOptions{})
	if !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("Install exceeding RegistryBudgets.MaxTarballBytes = %v, want ErrBudgetExceeded", err)
	}
}

// Covers #14 (02dfebe6e37e): explicit upgrade succeeds under MaxPackages=1 AND
// even when the soon-to-be-replaced version's cache directory was deleted.
func TestP2_02dfebe6e37e_ExplicitUpgradeNotBlockedByObsoleteRoot(t *testing.T) {
	mr := newMockRegistry(t, "")
	mr.addVersion(t, "pkg", "1.0.0", &mockPkgVersion{
		Files: map[string]string{
			"package.json": `{"name":"pkg","version":"1.0.0"}`,
			"index.js":     `export const v = 1;`,
		},
	}, false)
	mr.addVersion(t, "pkg", "2.0.0", &mockPkgVersion{
		Files: map[string]string{
			"package.json": `{"name":"pkg","version":"2.0.0"}`,
			"index.js":     `export const v = 2;`,
		},
	}, true)

	cache := NewCache(filepath.Join(t.TempDir(), "cache"), DefaultUnpackLimits())
	inst := &Installer{
		Registry: &RegistryClient{
			Router: &RegistryRouter{DefaultRegistry: &RegistryConfig{ID: "public", URL: mr.server.URL}},
		},
		Cache:       cache,
		MaxPackages: 1,
	}

	res1, err := inst.Install(context.Background(), nil, []PackageSpec{{Name: "pkg", Range: "1.0.0"}}, InstallOptions{})
	if err != nil {
		t.Fatalf("Install 1.0.0 failed: %v", err)
	}
	// Delete old 1.0.0 cache entry too — upgrade to 2.0.0 must STILL succeed under MaxPackages=1!
	oldPkg, _ := res1.Graph.RootInstance("pkg")
	if err := os.RemoveAll(cache.entryDir(oldPkg.CacheDomain, oldPkg.Integrity)); err != nil {
		t.Fatalf("remove old cache: %v", err)
	}
	res2, err := inst.Install(context.Background(), res1.Lockfile, []PackageSpec{{Name: "pkg", Range: "2.0.0"}}, InstallOptions{})
	if err != nil {
		t.Fatalf("upgrade to 2.0.0 under MaxPackages=1 with deleted old cache failed: %v", err)
	}
	newPkg, ok := res2.Graph.RootInstance("pkg")
	if !ok || newPkg.Version != "2.0.0" || len(res2.Lockfile.Packages) != 1 {
		t.Fatalf("upgraded graph = (%+v, ok=%v, count=%d), want 2.0.0 count=1", newPkg, ok, len(res2.Lockfile.Packages))
	}
}

// Covers #15 (2173178baa90): optionalDependencies overrides dependencies for the same name.
func TestP2_2173178baa90_OptionalOverridesRequiredDependency(t *testing.T) {
	mr := newMockRegistry(t, "")
	mr.addVersion(t, "helper", "1.0.0", &mockPkgVersion{
		Files: map[string]string{"package.json": `{"name":"helper","version":"1.0.0"}`},
	}, false)
	mr.addVersion(t, "helper", "2.0.0", &mockPkgVersion{
		Files: map[string]string{"package.json": `{"name":"helper","version":"2.0.0"}`},
	}, true)
	mr.addVersion(t, "app", "1.0.0", &mockPkgVersion{
		Dependencies:         map[string]string{"helper": "1.0.0"},
		OptionalDependencies: map[string]string{"helper": "2.0.0"},
		Files:                map[string]string{"package.json": `{"name":"app","version":"1.0.0"}`},
	}, true)

	inst := &Installer{
		Registry: &RegistryClient{
			Router: &RegistryRouter{DefaultRegistry: &RegistryConfig{ID: "public", URL: mr.server.URL}},
		},
		Cache: NewCache(filepath.Join(t.TempDir(), "cache"), DefaultUnpackLimits()),
	}

	// With IncludeOptional=false, helper must NOT be installed at all.
	resNoOpt, err := inst.Install(context.Background(), nil, []PackageSpec{{Name: "app", Range: "1.0.0"}}, InstallOptions{IncludeOptional: false})
	if err != nil {
		t.Fatalf("Install IncludeOptional=false failed: %v", err)
	}
	if len(resNoOpt.Lockfile.Packages) != 1 {
		t.Fatalf("expected only app when IncludeOptional=false, got %d packages", len(resNoOpt.Lockfile.Packages))
	}

	// With IncludeOptional=true, ONLY helper@2.0.0 is installed and resolved.
	resWithOpt, err := inst.Install(context.Background(), nil, []PackageSpec{{Name: "app", Range: "1.0.0"}}, InstallOptions{IncludeOptional: true})
	if err != nil {
		t.Fatalf("Install IncludeOptional=true failed: %v", err)
	}
	appInst, _ := resWithOpt.Graph.RootInstance("app")
	helperInst, ok := resWithOpt.Graph.ResolveDependency(appInst.InstanceID, "helper")
	if !ok || helperInst.Version != "2.0.0" {
		t.Fatalf("ResolveDependency(helper) = (%+v, %v), want 2.0.0", helperInst, ok)
	}
	if len(resWithOpt.Lockfile.Packages) != 2 {
		t.Fatalf("expected 2 packages (app + helper@2.0.0), got %d", len(resWithOpt.Lockfile.Packages))
	}
}

// Covers #16 (b113dd64ce74): failed optional branch rolls back added nodes/edges
// so budget is not leaked and no dangling cyclic references remain.
func TestP2_b113dd64ce74_FailedOptionalBranchRollback(t *testing.T) {
	mr := newMockRegistry(t, "")
	mr.addVersion(t, "a", "1.0.0", &mockPkgVersion{
		Files: map[string]string{"package.json": `{"name":"a","version":"1.0.0"}`},
	}, true)
	mr.addVersion(t, "opt", "1.0.0", &mockPkgVersion{
		Dependencies: map[string]string{"a": "1.0.0", "missing-z": "1.0.0"},
		Files:        map[string]string{"package.json": `{"name":"opt","version":"1.0.0"}`},
	}, true)
	mr.addVersion(t, "app", "1.0.0", &mockPkgVersion{
		OptionalDependencies: map[string]string{"opt": "1.0.0"},
		Files:                map[string]string{"package.json": `{"name":"app","version":"1.0.0"}`},
	}, true)
	mr.addVersion(t, "other", "1.0.0", &mockPkgVersion{
		Files: map[string]string{"package.json": `{"name":"other","version":"1.0.0"}`},
	}, true)
	mr.addVersion(t, "third", "1.0.0", &mockPkgVersion{
		Files: map[string]string{"package.json": `{"name":"third","version":"1.0.0"}`},
	}, true)

	inst := &Installer{
		Registry: &RegistryClient{
			Router: &RegistryRouter{DefaultRegistry: &RegistryConfig{ID: "public", URL: mr.server.URL}},
		},
		Cache:       NewCache(filepath.Join(t.TempDir(), "cache"), DefaultUnpackLimits()),
		MaxPackages: 3,
	}
	res, err := inst.Install(context.Background(), nil, []PackageSpec{
		{Name: "app", Range: "1.0.0"},
		{Name: "other", Range: "1.0.0"},
		{Name: "third", Range: "1.0.0"},
	}, InstallOptions{IncludeOptional: true})
	if err != nil {
		t.Fatalf("Install with failed optional branch under MaxPackages=3 failed: %v", err)
	}
	if len(res.Lockfile.Packages) != 3 {
		t.Fatalf("expected 3 roots in lockfile, got %d", len(res.Lockfile.Packages))
	}
}

// Covers #17 (fa075066625c), #18 (8f45ee86ea64), #19 (dafa70e256ce), #20 (7a6e910ff75c).
func TestP2_SemverOverflowTieBreakSortingAndValidation(t *testing.T) {
	// #17: overflow in range expansion must fail with ErrSemverInvalid (never wrap to negative).
	if _, _, err := MaxSatisfyingStrings([]string{"1.0.0", "2.0.0"}, ">9223372036854775807"); !errors.Is(err, ErrSemverInvalid) {
		t.Fatalf("MaxSatisfyingStrings(>MaxInt64) err = %v, want ErrSemverInvalid", err)
	}
	if _, err := ParseRange(fmt.Sprintf(">%d", math.MaxInt32)); !errors.Is(err, ErrSemverInvalid) {
		t.Fatalf("ParseRange(>MaxInt32) err = %v, want ErrSemverInvalid", err)
	}
	if _, err := ParseRange(fmt.Sprintf("^%d.0.0", math.MaxInt32)); !errors.Is(err, ErrSemverInvalid) {
		t.Fatalf("ParseRange(^MaxInt32.0.0) err = %v, want ErrSemverInvalid", err)
	}

	// #18: deterministic tie-breaking for equal-precedence build-metadata versions.
	b1, ok1, err1 := MaxSatisfyingStrings([]string{"1.2.3+build.1", "1.2.3+build.2"}, "^1.2.0")
	b2, ok2, err2 := MaxSatisfyingStrings([]string{"1.2.3+build.2", "1.2.3+build.1"}, "^1.2.0")
	if err1 != nil || err2 != nil || !ok1 || !ok2 || b1 != b2 {
		t.Fatalf("non-deterministic equal-precedence selection: (%q,%v,%v) vs (%q,%v,%v)", b1, ok1, err1, b2, ok2, err2)
	}

	// #19: valid versions strictly precede invalid versions, transitive ordering.
	mixed := []string{"invalid", "2.0.0", "15bad", "10.0.0", "1.2.3+build.2", "1.2.3+build.1"}
	SortVersionsDesc(mixed)
	want := []string{"10.0.0", "2.0.0", "1.2.3+build.1", "1.2.3+build.2", "15bad", "invalid"}
	if !slices.Equal(mixed, want) {
		t.Fatalf("SortVersionsDesc(mixed) = %v, want %v", mixed, want)
	}

	// #20: missing operands on operators & malformed build metadata rejected.
	for _, bad := range []string{"^", "~", "~>", ">=", "<=", ">", "<", "=", "v", "1.2.3+", "1.2.3+a..b", "1.2.3+bad_char", "+build"} {
		if _, err := ParseRange(bad); !errors.Is(err, ErrSemverInvalid) {
			t.Fatalf("ParseRange(%q) = %v, want ErrSemverInvalid", bad, err)
		}
	}
	if _, err := ParseRange("1.2.3+valid.1"); err != nil {
		t.Fatalf("ParseRange(1.2.3+valid.1) unexpected error: %v", err)
	}
}

// Covers #21 (d2277d70d25d), #22 (7bc731ff3b77), #23 (6a05d1855445), #24 (e96346271056).
func TestP2_TarballMultiSRIDecompBudgetEmptyAndCaseMasking(t *testing.T) {
	ctx := context.Background()

	// #21: multiple same-rank SHA-512 digests in SRI -> second digest matches.
	raw1, sri1 := buildTestTarball(t, map[string]string{"package.json": `{"name":"p","version":"1.0.0"}`, "a.js": "1"})
	raw2, sri2 := buildTestTarball(t, map[string]string{"package.json": `{"name":"p","version":"1.0.0"}`, "a.js": "2"})
	combinedSRI := sri1 + " " + sri2
	if err := VerifySRI(combinedSRI, raw2); err != nil {
		t.Fatalf("VerifySRI second equal-rank digest failed: %v", err)
	}
	if _, err := VerifyAndExtractTarball(ctx, bytes.NewReader(raw2), combinedSRI, "p", "1.0.0", filepath.Join(t.TempDir(), "sri2"), DefaultUnpackLimits()); err != nil {
		t.Fatalf("VerifyAndExtractTarball second equal-rank digest failed: %v", err)
	}
	if err := VerifySRI(combinedSRI, append(bytes.Clone(raw1), '!')); !errors.Is(err, ErrIntegrityMismatch) {
		t.Fatalf("VerifySRI mismatched bytes = %v, want ErrIntegrityMismatch", err)
	}

	// #22: single-segment padding regular file & decompressed stream budget enforcement.
	var bombBuf bytes.Buffer
	gzw := gzip.NewWriter(&bombBuf)
	tw := tar.NewWriter(gzw)
	padBody := bytes.Repeat([]byte("A"), 64*1024)
	if err := tw.WriteHeader(&tar.Header{Name: "padding", Mode: 0o644, Size: int64(len(padBody)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatalf("write padding hdr: %v", err)
	}
	if _, err := tw.Write(padBody); err != nil {
		t.Fatalf("write padding body: %v", err)
	}
	idxBody := []byte("export const ok = 1;")
	if err := tw.WriteHeader(&tar.Header{Name: "package/index.js", Mode: 0o644, Size: int64(len(idxBody)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatalf("write idx hdr: %v", err)
	}
	if _, err := tw.Write(idxBody); err != nil {
		t.Fatalf("write idx body: %v", err)
	}
	_ = tw.Close()
	_ = gzw.Close()
	bombRaw := bombBuf.Bytes()
	bombSRI := ComputeSRI512(bombRaw)
	if _, err := VerifyAndExtractTarball(ctx, bytes.NewReader(bombRaw), bombSRI, "pad", "1.0.0", filepath.Join(t.TempDir(), "pad"), UnpackLimits{
		MaxTotalBytes: 4096,
		MaxFiles:      3,
	}); !errors.Is(err, ErrTarballUnsafe) && !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("single-segment padding tarball err = %v, want ErrTarballUnsafe or ErrBudgetExceeded", err)
	}

	// #23: empty 0-byte root package.json must fail closed with ErrTarballUnsafe.
	emptyPkgRaw, emptyPkgSRI := buildTestTarball(t, map[string]string{
		"package.json": "",
		"index.js":     "export const x = 1;",
	})
	if _, err := VerifyAndExtractTarball(ctx, bytes.NewReader(emptyPkgRaw), emptyPkgSRI, "empty", "1.0.0", filepath.Join(t.TempDir(), "empty"), DefaultUnpackLimits()); !errors.Is(err, ErrTarballUnsafe) {
		t.Fatalf("empty root package.json err = %v, want ErrTarballUnsafe", err)
	}
	nullPkgRaw, nullPkgSRI := buildTestTarball(t, map[string]string{
		"package.json": "null",
	})
	if _, err := VerifyAndExtractTarball(ctx, bytes.NewReader(nullPkgRaw), nullPkgSRI, "nullpkg", "1.0.0", filepath.Join(t.TempDir(), "nullpkg"), DefaultUnpackLimits()); !errors.Is(err, ErrTarballUnsafe) {
		t.Fatalf("null root package.json err = %v, want ErrTarballUnsafe", err)
	}

	// #24: case-variant SCRIPTS / GYPFILE / HASINSTALLSCRIPT must never mask exact-case policy fields.
	maskScriptsRaw, maskScriptsSRI := buildTestTarball(t, map[string]string{
		"package.json": `{"name":"mask","version":"1.0.0","scripts":{"postinstall":"echo setup"},"SCRIPTS":null}`,
	})
	if _, err := VerifyAndExtractTarball(ctx, bytes.NewReader(maskScriptsRaw), maskScriptsSRI, "mask", "1.0.0", filepath.Join(t.TempDir(), "mask1"), DefaultUnpackLimits()); !errors.Is(err, ErrUnsupportedLifecycle) {
		t.Fatalf("SCRIPTS:null masking postinstall err = %v, want ErrUnsupportedLifecycle", err)
	}
	maskGypRaw, maskGypSRI := buildTestTarball(t, map[string]string{
		"package.json": `{"name":"mask","version":"1.0.0","gypfile":true,"GYPFILE":false}`,
	})
	if _, err := VerifyAndExtractTarball(ctx, bytes.NewReader(maskGypRaw), maskGypSRI, "mask", "1.0.0", filepath.Join(t.TempDir(), "mask2"), DefaultUnpackLimits()); !errors.Is(err, ErrUnsupportedNative) {
		t.Fatalf("GYPFILE:false masking gypfile err = %v, want ErrUnsupportedNative", err)
	}
}
