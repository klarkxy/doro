package npmpkg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type mockPkgVersion struct {
	Files                map[string]string
	Dependencies         map[string]string
	OptionalDependencies map[string]string
	Type                 string
	Main                 string
	Exports              json.RawMessage
	Tarball              []byte
	Integrity            string
}

type mockRegistry struct {
	mu           sync.Mutex
	pkgs         map[string]*mockPkgData
	tarballHits  atomic.Int32
	packumentHit atomic.Int32
	requireAuth  string
	tarballDelay func(pkg, ver string)
	server       *httptest.Server
}

type mockPkgData struct {
	DistTags map[string]string
	Versions map[string]*mockPkgVersion
}

func newMockRegistry(t *testing.T, requireAuth string) *mockRegistry {
	t.Helper()
	mr := &mockRegistry{
		pkgs:        make(map[string]*mockPkgData),
		requireAuth: requireAuth,
	}
	mr.server = httptest.NewServer(http.HandlerFunc(mr.serveHTTP))
	t.Cleanup(mr.server.Close)
	return mr
}

func (mr *mockRegistry) addVersion(t *testing.T, name, ver string, mv *mockPkgVersion, setLatest bool) {
	t.Helper()
	raw, sri := buildTestTarball(t, mv.Files)
	mv.Tarball = raw
	mv.Integrity = sri

	mr.mu.Lock()
	defer mr.mu.Unlock()
	pd, ok := mr.pkgs[name]
	if !ok {
		pd = &mockPkgData{
			DistTags: make(map[string]string),
			Versions: make(map[string]*mockPkgVersion),
		}
		mr.pkgs[name] = pd
	}
	pd.Versions[ver] = mv
	if setLatest {
		pd.DistTags["latest"] = ver
	}
}

func (mr *mockRegistry) setDistTag(name, tag, ver string) {
	mr.mu.Lock()
	defer mr.mu.Unlock()
	if pd, ok := mr.pkgs[name]; ok {
		pd.DistTags[tag] = ver
	}
}

func (mr *mockRegistry) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if mr.requireAuth != "" && r.Header.Get("Authorization") != "Bearer "+mr.requireAuth {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/tarballs/") {
		// /tarballs/<pkg>/<ver>.tgz (where scoped @scope/name is encoded as @scope__name)
		rest := strings.TrimPrefix(r.URL.Path, "/tarballs/")
		idx := strings.LastIndex(rest, "/")
		if idx < 0 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		pkgName := strings.ReplaceAll(rest[:idx], "__", "/")
		ver := strings.TrimSuffix(rest[idx+1:], ".tgz")

		mr.mu.Lock()
		delayFn := mr.tarballDelay
		var data []byte
		if pd := mr.pkgs[pkgName]; pd != nil {
			if mv := pd.Versions[ver]; mv != nil {
				data = mv.Tarball
			}
		}
		mr.mu.Unlock()

		if data == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if delayFn != nil {
			delayFn(pkgName, ver)
		}
		mr.tarballHits.Add(1)
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write(data)
		return
	}

	pkgName := strings.TrimPrefix(r.URL.Path, "/")
	pkgName = strings.ReplaceAll(pkgName, "%2F", "/")
	pkgName = strings.ReplaceAll(pkgName, "%2f", "/")

	mr.mu.Lock()
	pd := mr.pkgs[pkgName]
	if pd == nil {
		mr.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		return
	}
	doc := Packument{
		Name:     pkgName,
		DistTags: cloneStringMap(pd.DistTags),
		Versions: make(map[string]*PackumentVersion, len(pd.Versions)),
	}
	baseURL := mr.server.URL
	if r.Host != "" {
		baseURL = "http://" + r.Host
	}
	safePathName := strings.ReplaceAll(pkgName, "/", "__")
	for ver, mv := range pd.Versions {
		doc.Versions[ver] = &PackumentVersion{
			Name:                 pkgName,
			Version:              ver,
			Type:                 mv.Type,
			Main:                 mv.Main,
			Exports:              mv.Exports,
			Dependencies:         cloneStringMap(mv.Dependencies),
			OptionalDependencies: cloneStringMap(mv.OptionalDependencies),
			Dist: PackumentDist{
				Tarball:   fmt.Sprintf("%s/tarballs/%s/%s.tgz", baseURL, safePathName, ver),
				Integrity: mv.Integrity,
			},
		}
	}
	mr.mu.Unlock()

	mr.packumentHit.Add(1)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(doc)
}

func TestInstallerCJSESMDualAndMultiVersionCoexistence(t *testing.T) {
	mr := newMockRegistry(t, "")

	// Conflicting versions of `shared`: 1.2.0 (CJS) and 2.1.0 (ESM).
	mr.addVersion(t, "shared", "1.2.0", &mockPkgVersion{
		Type: "commonjs",
		Main: "index.js",
		Files: map[string]string{
			"package.json": `{"name":"shared","version":"1.2.0","main":"index.js"}`,
			"index.js":     `module.exports = { ver: "1.2.0" };`,
		},
	}, false)
	mr.addVersion(t, "shared", "2.1.0", &mockPkgVersion{
		Type: "module",
		Files: map[string]string{
			"package.json": `{"name":"shared","version":"2.1.0","type":"module","exports":{"import":"./index.mjs"}}`,
			"index.mjs":    `export const ver = "2.1.0";`,
		},
	}, true)

	// Dual-entry package preserving full package.json exports verbatim for #430.
	dualPkgJSON := `{"name":"dual-lib","version":"1.0.0","exports":{".":{"import":"./esm/index.mjs","require":"./cjs/index.cjs"}}}`
	mr.addVersion(t, "dual-lib", "1.0.0", &mockPkgVersion{
		Exports: json.RawMessage(`{".":{"import":"./esm/index.mjs","require":"./cjs/index.cjs"}}`),
		Files: map[string]string{
			"package.json":  dualPkgJSON,
			"esm/index.mjs": `export const mode = "esm";`,
			"cjs/index.cjs": `module.exports = { mode: "cjs" };`,
		},
	}, true)

	// Two direct roots pulling incompatible versions of `shared`.
	mr.addVersion(t, "app-a", "1.0.0", &mockPkgVersion{
		Dependencies: map[string]string{"shared": "^1.0.0"},
		Files: map[string]string{
			"package.json": `{"name":"app-a","version":"1.0.0","dependencies":{"shared":"^1.0.0"}}`,
			"index.js":     `module.exports = require("shared");`,
		},
	}, true)
	mr.addVersion(t, "app-b", "1.0.0", &mockPkgVersion{
		Dependencies: map[string]string{"shared": "^2.0.0"},
		Files: map[string]string{
			"package.json": `{"name":"app-b","version":"1.0.0","type":"module","dependencies":{"shared":"^2.0.0"}}`,
			"index.js":     `import { ver } from "shared"; export { ver };`,
		},
	}, true)

	cache := NewCache(filepath.Join(t.TempDir(), "cache"), DefaultUnpackLimits())
	inst := &Installer{
		Registry: &RegistryClient{
			Router: &RegistryRouter{DefaultRegistry: &RegistryConfig{ID: "public", URL: mr.server.URL}},
		},
		Cache: cache,
	}

	res, err := inst.Install(context.Background(), nil, []PackageSpec{
		{Name: "app-a", Range: "^1.0.0"},
		{Name: "app-b", Range: "^1.0.0"},
		{Name: "dual-lib", Range: "1.0.0"},
	}, InstallOptions{})
	if err != nil {
		t.Fatalf("Install failed: %v", err)
	}

	// Expect 5 distinct canonical package instances: app-a, app-b, dual-lib, shared@1.2.0, shared@2.1.0.
	if res.Stats.ResolvedPackages != 5 || len(res.Lockfile.Packages) != 5 {
		t.Fatalf("expected 5 locked packages (multi-version coexistence), got %d", len(res.Lockfile.Packages))
	}

	var vfs VirtualFSView = res.Graph
	appA, ok := vfs.RootInstance("app-a")
	if !ok {
		t.Fatalf("missing root app-a")
	}
	appB, ok := vfs.RootInstance("app-b")
	if !ok {
		t.Fatalf("missing root app-b")
	}
	sharedV1, ok := vfs.ResolveDependency(appA.InstanceID, "shared")
	if !ok || sharedV1.Version != "1.2.0" {
		t.Fatalf("app-a -> shared = (%+v, %v), want 1.2.0", sharedV1, ok)
	}
	sharedV2, ok := vfs.ResolveDependency(appB.InstanceID, "shared")
	if !ok || sharedV2.Version != "2.1.0" {
		t.Fatalf("app-b -> shared = (%+v, %v), want 2.1.0", sharedV2, ok)
	}
	if sharedV1.InstanceID == sharedV2.InstanceID || sharedV1.VirtualRoot == sharedV2.VirtualRoot {
		t.Fatalf("conflicting shared versions must have distinct InstanceID and VirtualRoot")
	}

	// Verify VirtualFSView reads distinct bytes from each virtual root + preserves dual-lib package.json verbatim.
	b1, err := vfs.ReadFile(sharedV1.VirtualRoot + "/index.js")
	if err != nil || !strings.Contains(string(b1), "1.2.0") {
		t.Fatalf("ReadFile(sharedV1) = (%q, %v)", string(b1), err)
	}
	b2, err := vfs.ReadFile(sharedV2.VirtualRoot + "/index.mjs")
	if err != nil || !strings.Contains(string(b2), "2.1.0") {
		t.Fatalf("ReadFile(sharedV2) = (%q, %v)", string(b2), err)
	}
	dualPkg, ok := vfs.RootInstance("dual-lib")
	if !ok {
		t.Fatalf("missing root dual-lib")
	}
	rawPkgJSON, err := vfs.ReadFile(dualPkg.VirtualRoot + "/package.json")
	if err != nil || string(rawPkgJSON) != dualPkgJSON {
		t.Fatalf("dual-lib package.json not preserved verbatim: got %q, err=%v", string(rawPkgJSON), err)
	}
	if fi, err := vfs.Stat(dualPkg.VirtualRoot + "/esm"); err != nil || !fi.IsDir {
		t.Fatalf("Stat(esm dir) = (%+v, %v)", fi, err)
	}
	if _, err := vfs.ReadFile(dualPkg.VirtualRoot + "/../escape"); !errors.Is(err, ErrTarballUnsafe) {
		t.Fatalf("expected traversal in VirtualFSView.ReadFile to fail with ErrTarballUnsafe, got %v", err)
	}

	// Lockfile round-trip & deterministic summary.
	lockBytes, err := MarshalLockfile(res.Lockfile)
	if err != nil {
		t.Fatalf("MarshalLockfile failed: %v", err)
	}
	parsed, err := ParseLockfile(lockBytes)
	if err != nil {
		t.Fatalf("ParseLockfile failed: %v", err)
	}
	summary := parsed.Summary()
	if summary.DirectCount != 3 || summary.PackageCount != 5 {
		t.Fatalf("unexpected LockfileSummary: %+v", summary)
	}
}

func TestInstallerDependencyCycleAndBudgets(t *testing.T) {
	mr := newMockRegistry(t, "")
	mr.addVersion(t, "cyc-a", "1.0.0", &mockPkgVersion{
		Dependencies: map[string]string{"cyc-b": "^1.0.0"},
		Files:        map[string]string{"package.json": `{"name":"cyc-a","version":"1.0.0"}`},
	}, true)
	mr.addVersion(t, "cyc-b", "1.0.0", &mockPkgVersion{
		Dependencies: map[string]string{"cyc-a": "^1.0.0"},
		Files:        map[string]string{"package.json": `{"name":"cyc-b","version":"1.0.0"}`},
	}, true)

	cache := NewCache(filepath.Join(t.TempDir(), "cache"), DefaultUnpackLimits())
	inst := &Installer{
		Registry: &RegistryClient{
			Router: &RegistryRouter{DefaultRegistry: &RegistryConfig{ID: "public", URL: mr.server.URL}},
		},
		Cache: cache,
	}

	res, err := inst.Install(context.Background(), nil, []PackageSpec{{Name: "cyc-a", Range: "latest"}}, InstallOptions{})
	if err != nil {
		t.Fatalf("cyclic install failed: %v", err)
	}
	if len(res.Lockfile.Packages) != 2 {
		t.Fatalf("expected 2 packages in cycle, got %d", len(res.Lockfile.Packages))
	}

	// Budget enforcement: MaxPackages = 1 must reject 2-package graph.
	instSmall := &Installer{
		Registry:    inst.Registry,
		Cache:       NewCache(filepath.Join(t.TempDir(), "cache2"), DefaultUnpackLimits()),
		MaxPackages: 1,
	}
	if _, err := instSmall.Install(context.Background(), nil, []PackageSpec{{Name: "cyc-a", Range: "latest"}}, InstallOptions{}); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("MaxPackages=1 got %v, want ErrBudgetExceeded", err)
	}
}

func TestInstallerOfflineReplayTagDriftAndTamperDetection(t *testing.T) {
	mr := newMockRegistry(t, "")
	mr.addVersion(t, "drift", "1.0.0", &mockPkgVersion{
		Files: map[string]string{
			"package.json": `{"name":"drift","version":"1.0.0"}`,
			"index.js":     `module.exports = "v1";`,
		},
	}, true)

	cacheDir := filepath.Join(t.TempDir(), "cache")
	cache := NewCache(cacheDir, DefaultUnpackLimits())
	regClient := &RegistryClient{
		Router: &RegistryRouter{DefaultRegistry: &RegistryConfig{ID: "public", URL: mr.server.URL}},
	}
	inst := &Installer{Registry: regClient, Cache: cache}

	// Initial install with latest=1.0.0.
	resV1, err := inst.Install(context.Background(), nil, []PackageSpec{{Name: "drift"}}, InstallOptions{})
	if err != nil {
		t.Fatalf("Install v1 failed: %v", err)
	}
	lockV1Bytes, err := MarshalLockfile(resV1.Lockfile)
	if err != nil {
		t.Fatalf("MarshalLockfile v1 failed: %v", err)
	}

	// Upstream drifts latest -> 2.0.0.
	mr.addVersion(t, "drift", "2.0.0", &mockPkgVersion{
		Files: map[string]string{
			"package.json": `{"name":"drift","version":"2.0.0"}`,
			"index.js":     `module.exports = "v2";`,
		},
	}, true)
	resV2, err := inst.Install(context.Background(), nil, []PackageSpec{{Name: "drift"}}, InstallOptions{})
	if err != nil {
		t.Fatalf("Install v2 failed: %v", err)
	}
	r2, _ := resV2.Graph.RootInstance("drift")
	if r2.Version != "2.0.0" {
		t.Fatalf("expected drifted install to resolve 2.0.0, got %s", r2.Version)
	}

	// Rollback via strict offline replay of lockV1 with ZERO network hits.
	hitsBefore := mr.packumentHit.Load() + mr.tarballHits.Load()
	offlineInst := &Installer{
		Registry: &RegistryClient{Offline: true},
		Cache:    cache,
	}
	lockV1, err := ParseLockfile(lockV1Bytes)
	if err != nil {
		t.Fatalf("ParseLockfile v1 failed: %v", err)
	}
	replayed, err := offlineInst.ReplayOffline(context.Background(), lockV1)
	if err != nil {
		t.Fatalf("ReplayOffline v1 failed: %v", err)
	}
	if hitsAfter := mr.packumentHit.Load() + mr.tarballHits.Load(); hitsAfter != hitsBefore {
		t.Fatalf("ReplayOffline made %d network requests, want 0", hitsAfter-hitsBefore)
	}
	r1, ok := replayed.RootInstance("drift")
	if !ok || r1.Version != "1.0.0" {
		t.Fatalf("replayed drift = (%+v, %v), want 1.0.0", r1, ok)
	}
	code, err := replayed.ReadFile(r1.VirtualRoot + "/index.js")
	if err != nil || string(code) != `module.exports = "v1";` {
		t.Fatalf("replayed index.js = (%q, %v), want v1", string(code), err)
	}

	// Tampering cached file MUST fail with ErrLockCorrupt (never silently accept or upgrade).
	entryDir := cache.entryDir(r1.CacheDomain, r1.Integrity)
	// First test extra unrecorded file injection inside filesDir -> caught by BOTH ReplayOffline AND MountedGraph.ReadFile/Stat!
	extraDisk := filepath.Join(entryDir, filesSubdirName, "injected.js")
	if err := os.WriteFile(extraDisk, []byte(`module.exports = "INJECTED";`), 0o644); err != nil {
		t.Fatalf("inject write: %v", err)
	}
	if _, err := offlineInst.ReplayOffline(context.Background(), lockV1); !errors.Is(err, ErrLockCorrupt) {
		t.Fatalf("extra unrecorded file ReplayOffline = %v, want ErrLockCorrupt", err)
	}
	if _, err := replayed.ReadFile(r1.VirtualRoot + "/injected.js"); !errors.Is(err, ErrLockCorrupt) {
		t.Fatalf("extra unrecorded file MountedGraph.ReadFile = %v, want ErrLockCorrupt", err)
	}
	if _, err := replayed.Stat(r1.VirtualRoot + "/injected.js"); !errors.Is(err, ErrLockCorrupt) {
		t.Fatalf("extra unrecorded file MountedGraph.Stat = %v, want ErrLockCorrupt", err)
	}
	_ = os.Remove(extraDisk)

	idxDisk := filepath.Join(entryDir, filesSubdirName, "index.js")
	if err := os.WriteFile(idxDisk, []byte(`module.exports = "TAMPERED";`), 0o644); err != nil {
		t.Fatalf("tamper write: %v", err)
	}
	if _, err := offlineInst.ReplayOffline(context.Background(), lockV1); !errors.Is(err, ErrLockCorrupt) {
		t.Fatalf("tampered ReplayOffline = %v, want ErrLockCorrupt", err)
	}

	// Missing cache entry MUST fail with ErrCacheMissing (never silently upgrade).
	if err := os.RemoveAll(entryDir); err != nil {
		t.Fatalf("remove cache entry: %v", err)
	}
	if _, err := offlineInst.ReplayOffline(context.Background(), lockV1); !errors.Is(err, ErrCacheMissing) {
		t.Fatalf("missing cache ReplayOffline = %v, want ErrCacheMissing", err)
	}
}

func TestCacheSingleflightCancelRevocationAndCrossWindowSharing(t *testing.T) {
	mr := newMockRegistry(t, "")
	mr.addVersion(t, "solo", "1.0.0", &mockPkgVersion{
		Files: map[string]string{
			"package.json": `{"name":"solo","version":"1.0.0"}`,
			"index.js":     `module.exports = "ok";`,
		},
	}, true)

	// Gate tarball delivery so 4 concurrent callers coalesce into 1 download.
	releaseGate := make(chan struct{})
	downloadStarted := make(chan struct{}, 1)
	mr.tarballDelay = func(pkg, ver string) {
		select {
		case downloadStarted <- struct{}{}:
		default:
		}
		<-releaseGate
	}

	cacheDir := filepath.Join(t.TempDir(), "cache")
	cache := NewCache(cacheDir, DefaultUnpackLimits())
	regClient := &RegistryClient{
		Router: &RegistryRouter{DefaultRegistry: &RegistryConfig{ID: "public", URL: mr.server.URL}},
	}

	// 1. Singleflight deduplication + partial waiter cancellation isolation:
	// 3 active waiters + 1 waiter that cancels mid-flight => exactly 1 tarball download, 3 succeed, 1 gets ErrCanceled.
	const totalCallers = 4
	var wg sync.WaitGroup
	errs := make([]error, totalCallers)
	ctxCancel, cancelOne := context.WithCancel(context.Background())

	for i := 0; i < totalCallers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			c := context.Background()
			if idx == 0 {
				c = ctxCancel
			}
			inst := &Installer{Registry: regClient, Cache: cache}
			_, errs[idx] = inst.Install(c, nil, []PackageSpec{{Name: "solo", Range: "1.0.0"}}, InstallOptions{})
		}(i)
	}

	<-downloadStarted
	time.Sleep(40 * time.Millisecond) // allow all waiters to attach to the singleflight
	cancelOne()
	time.Sleep(20 * time.Millisecond)
	close(releaseGate)
	wg.Wait()

	if !errors.Is(errs[0], context.Canceled) {
		t.Fatalf("canceled waiter err = %v, want context.Canceled", errs[0])
	}
	for i := 1; i < totalCallers; i++ {
		if errs[i] != nil {
			t.Fatalf("active waiter %d failed after peer canceled: %v", i, errs[i])
		}
	}
	if got := mr.tarballHits.Load(); got != 1 {
		t.Fatalf("singleflight tarballHits = %d, want 1", got)
	}

	// 2. Cross-window cache sharing + independent per-window approval enforcement.
	var win2SawCacheHit atomic.Bool
	win2Approved := &Installer{
		Registry: regClient,
		Cache:    cache,
		Approve: func(ctx context.Context, req InstallApprovalRequest) error {
			if req.CacheHit {
				win2SawCacheHit.Store(true)
			}
			return nil
		},
	}
	resW2, err := win2Approved.Install(context.Background(), nil, []PackageSpec{{Name: "solo", Range: "1.0.0"}}, InstallOptions{})
	if err != nil {
		t.Fatalf("window 2 cache-hit install failed: %v", err)
	}
	if resW2.Stats.Downloads != 0 || resW2.Stats.CacheHits != 1 || !win2SawCacheHit.Load() {
		t.Fatalf("expected window 2 cache hit with 0 downloads, got stats=%+v sawCacheHit=%v", resW2.Stats, win2SawCacheHit.Load())
	}

	// Window 3 denies approval even though bytes are already cached -> MUST reject on BOTH Install and ReplayOffline!
	win3Denied := &Installer{
		Registry: regClient,
		Cache:    cache,
		Approve: func(ctx context.Context, req InstallApprovalRequest) error {
			return errors.New("window 3 policy denied")
		},
	}
	if _, err := win3Denied.Install(context.Background(), nil, []PackageSpec{{Name: "solo", Range: "1.0.0"}}, InstallOptions{}); !errors.Is(err, ErrApprovalDenied) {
		t.Fatalf("window 3 Install = %v, want ErrApprovalDenied", err)
	}
	if _, err := win3Denied.ReplayOffline(context.Background(), resW2.Lockfile); !errors.Is(err, ErrApprovalDenied) {
		t.Fatalf("window 3 ReplayOffline = %v, want ErrApprovalDenied", err)
	}

	// Cache-hit fast path in Ensure MUST still invoke caller's prePublish revocation check!
	soloInst, _ := resW2.Graph.RootInstance("solo")
	if _, err := cache.Ensure(
		context.Background(),
		soloInst.CacheDomain, soloInst.RegistryID, soloInst.Name, soloInst.Version, soloInst.Integrity,
		nil,
		func(ctx context.Context) error { return errors.New("revoked on cache hit") },
	); !errors.Is(err, ErrRevoked) {
		t.Fatalf("cache-hit Ensure with failing prePublish = %v, want ErrRevoked", err)
	}

	// 3. PrePublish revocation leaves ZERO partial or published artifacts on disk.
	mr.tarballDelay = nil
	mr.addVersion(t, "revoked-pkg", "1.0.0", &mockPkgVersion{
		Files: map[string]string{
			"package.json": `{"name":"revoked-pkg","version":"1.0.0"}`,
			"index.js":     `module.exports = 1;`,
		},
	}, true)
	revCacheDir := filepath.Join(t.TempDir(), "rev-cache")
	revCache := NewCache(revCacheDir, DefaultUnpackLimits())
	revInst := &Installer{
		Registry: regClient,
		Cache:    revCache,
		PrePublish: func(ctx context.Context, pkg, ver, regID string) error {
			return errors.New("approval revoked mid-download")
		},
	}
	if _, err := revInst.Install(context.Background(), nil, []PackageSpec{{Name: "revoked-pkg", Range: "1.0.0"}}, InstallOptions{}); !errors.Is(err, ErrRevoked) {
		t.Fatalf("revoked install = %v, want ErrRevoked", err)
	}
	// Verify zero extracted package directories or staging dirs remain.
	_ = filepath.WalkDir(revCacheDir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Name() == completeFileName || d.Name() == filesSubdirName || strings.HasPrefix(d.Name(), ".staging-") {
			t.Fatalf("revoked download left artifact on disk: %s", p)
		}
		return nil
	})

	// 3b. Two-waiter singleflight where leader succeeds and follower's PrePublish revokes mid-flight:
	// leader gets cached package, revoked follower fails with ErrRevoked, and HTTP tarball downloads == 1!
	mr.addVersion(t, "follower-revoke", "1.0.0", &mockPkgVersion{
		Files: map[string]string{
			"package.json": `{"name":"follower-revoke","version":"1.0.0"}`,
			"index.js":     `module.exports = "ok";`,
		},
	}, true)
	sfGate := make(chan struct{})
	sfStarted := make(chan struct{}, 1)
	mr.tarballDelay = func(pkg, ver string) {
		if pkg == "follower-revoke" {
			select {
			case sfStarted <- struct{}{}:
			default:
			}
			<-sfGate
		}
	}
	hitsBeforeSF := mr.tarballHits.Load()
	sfCache := NewCache(filepath.Join(t.TempDir(), "sf-follower-cache"), DefaultUnpackLimits())
	var sfWG sync.WaitGroup
	var leaderErr, followerErr error
	sfWG.Add(2)
	go func() {
		defer sfWG.Done()
		inst := &Installer{
			Registry: regClient,
			Cache:    sfCache,
			PrePublish: func(ctx context.Context, pkg, ver, regID string) error {
				return nil
			},
		}
		_, leaderErr = inst.Install(context.Background(), nil, []PackageSpec{{Name: "follower-revoke", Range: "1.0.0"}}, InstallOptions{})
	}()
	<-sfStarted
	go func() {
		defer sfWG.Done()
		inst := &Installer{
			Registry: regClient,
			Cache:    sfCache,
			PrePublish: func(ctx context.Context, pkg, ver, regID string) error {
				return errors.New("follower window revoked mid-flight")
			},
		}
		_, followerErr = inst.Install(context.Background(), nil, []PackageSpec{{Name: "follower-revoke", Range: "1.0.0"}}, InstallOptions{})
	}()
	time.Sleep(40 * time.Millisecond)
	close(sfGate)
	sfWG.Wait()
	mr.tarballDelay = nil
	if leaderErr != nil {
		t.Fatalf("singleflight leader failed: %v", leaderErr)
	}
	if !errors.Is(followerErr, ErrRevoked) {
		t.Fatalf("revoked singleflight follower err = %v, want ErrRevoked", followerErr)
	}
	if delta := mr.tarballHits.Load() - hitsBeforeSF; delta != 1 {
		t.Fatalf("singleflight follower-revoke downloads = %d, want 1", delta)
	}

	// 4. All-waiters cancel mid-download cleans up staging and leaves zero artifacts.
	cancelCacheDir := filepath.Join(t.TempDir(), "cancel-cache")
	cancelCache := NewCache(cancelCacheDir, DefaultUnpackLimits())
	ctxAllCancel, cancelAll := context.WithCancel(context.Background())
	_, err = cancelCache.Ensure(
		ctxAllCancel,
		"pub_test", "public", "slow-pkg", "1.0.0",
		ComputeSRI512([]byte("dummy")),
		func(fCtx context.Context) (io.ReadCloser, error) {
			cancelAll()
			<-fCtx.Done()
			return nil, fCtx.Err()
		},
		nil,
	)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("all-waiter cancel err = %v, want context.Canceled", err)
	}
	// Verify subsequent caller can still succeed (not stuck on a canceled flight!).
	goodRaw, goodSRI := buildTestTarball(t, map[string]string{"package.json": `{"name":"slow-pkg","version":"1.0.0"}`})
	if cp, err := cancelCache.Ensure(
		context.Background(),
		"pub_test", "public", "slow-pkg", "1.0.0", goodSRI,
		func(fCtx context.Context) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader(string(goodRaw))), nil
		},
		nil,
	); err != nil || cp == nil {
		t.Fatalf("fresh Ensure after canceled flight failed: (%+v, %v)", cp, err)
	}

	// 5. Private vs public cache domain isolation + zero secret persistence.
	const privSecret = "tok-never-persist-xyz"
	privMR := newMockRegistry(t, privSecret)
	privMR.addVersion(t, "@corp/lib", "1.0.0", &mockPkgVersion{
		Files: map[string]string{
			"package.json": `{"name":"@corp/lib","version":"1.0.0"}`,
			"index.js":     `module.exports = "corp";`,
		},
	}, true)
	pubReg := &RegistryConfig{ID: "public", URL: mr.server.URL}
	privReg := &RegistryConfig{
		ID:           "corp",
		URL:          privMR.server.URL,
		Scopes:       []string{"@corp"},
		AuthTokenEnv: "TEST_CORP_TOKEN",
		Private:      true,
	}
	if CacheDomainKey(pubReg) == CacheDomainKey(privReg) {
		t.Fatalf("private and public registries must not share cache domain")
	}
	isoCacheDir := filepath.Join(t.TempDir(), "iso-cache")
	isoCache := NewCache(isoCacheDir, DefaultUnpackLimits())
	isoInst := &Installer{
		Registry: &RegistryClient{
			Router: &RegistryRouter{
				DefaultRegistry: pubReg,
				Registries:      []RegistryConfig{*privReg},
			},
			Getenv: func(k string) string {
				if k == "TEST_CORP_TOKEN" {
					return privSecret
				}
				return ""
			},
		},
		Cache: isoCache,
	}
	privRes, err := isoInst.Install(context.Background(), nil, []PackageSpec{{Name: "@corp/lib", Range: "1.0.0"}}, InstallOptions{})
	if err != nil {
		t.Fatalf("private install failed: %v", err)
	}
	privLockBytes, err := MarshalLockfile(privRes.Lockfile)
	if err != nil {
		t.Fatalf("MarshalLockfile private failed: %v", err)
	}
	if strings.Contains(string(privLockBytes), privSecret) {
		t.Fatalf("secret token persisted in lockfile")
	}
	// Verify zero tokens persisted anywhere inside cache files.
	_ = filepath.WalkDir(isoCacheDir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		data, rErr := os.ReadFile(p)
		if rErr == nil && strings.Contains(string(data), privSecret) {
			t.Fatalf("secret token persisted in cache file %s", p)
		}
		return nil
	})
}

func TestFileLockExclusionAndCancellation(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "entry.lock")
	fl1, err := acquireFileLock(context.Background(), lockPath)
	if err != nil {
		t.Fatalf("first acquireFileLock failed: %v", err)
	}

	// Second acquisition with short timeout must fail with DeadlineExceeded while first holds lock.
	ctxTimeout, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	if _, err := acquireFileLock(ctxTimeout, lockPath); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("contended acquireFileLock = %v, want context.DeadlineExceeded", err)
	}

	// Release first lock; subsequent acquisition must succeed.
	if err := fl1.Release(); err != nil {
		t.Fatalf("Release failed: %v", err)
	}
	fl2, err := acquireFileLock(context.Background(), lockPath)
	if err != nil {
		t.Fatalf("post-release acquireFileLock failed: %v", err)
	}
	if err := fl2.Release(); err != nil {
		t.Fatalf("second Release failed: %v", err)
	}
}
