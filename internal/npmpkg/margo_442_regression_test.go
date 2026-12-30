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
	"sync/atomic"
	"testing"

	"github.com/klarkxy/doro/mode"
)

// TestMargo442SecretRedactionInErrorsAndMetadata covers:
//   - 4253f84f5387 (PackageError fields & early returns redacted, sentinel preserved)
//   - 563c53366a1b (README/Search/Info redact BEFORE truncate + enforce maxBytes after redaction)
//   - dd952bd09db4 (FormatMissingPackageError redacts Package & sanitizes Suggestion)
//   - 03ca4aeb149f (npm.install spec parse error redacted before reaching JS)
//   - 624cf6f15ae5 (NormalizedURL & DownloadTarball never echo raw URLs/credentials)
func TestMargo442SecretRedactionInErrorsAndMetadata(t *testing.T) {
	const secret = "private-token-123"
	redact := func(s string) string {
		return strings.ReplaceAll(s, secret, "***")
	}

	// 1. 624cf6f15ae5: NormalizedURL & DownloadTarball never leak query/credentials.
	badCfg := RegistryConfig{ID: "bad", URL: "ftp://registry.example.com/?token=" + secret}
	if _, err := badCfg.NormalizedURL(); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("NormalizedURL leaked secret or succeeded: %v", err)
	}
	client := &RegistryClient{}
	reg := &RegistryConfig{ID: "pub", URL: "https://registry.example.com"}
	if _, err := client.DownloadTarball(context.Background(), reg, "demo", "1.0.0", "ftp://registry.example.com/a.tgz?signature="+secret); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("DownloadTarball invalid scheme leaked secret or succeeded: %v", err)
	}
	if _, err := client.DownloadTarball(context.Background(), reg, "demo", "1.0.0", "https://user:"+secret+"@registry.example.com/a.tgz"); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("DownloadTarball embedded credentials leaked secret or succeeded: %v", err)
	}

	// 2. Mock server returning README + descriptions starting with the secret.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/-/v1/search" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total": 1,
				"objects": []map[string]any{
					{"package": map[string]any{
						"name":        "demo",
						"version":     "1.0.0",
						"description": strings.Repeat("x", 232) + secret + " tail",
					}},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(Packument{
			Name:        "demo",
			Description: strings.Repeat("y", 504) + secret + " tail",
			DistTags:    map[string]string{"latest": "1.0.0"},
			Readme:      secret + " rest of readme body",
			Versions: map[string]*PackumentVersion{
				"1.0.0": {Name: "demo", Version: "1.0.0"},
			},
		})
	}))
	defer srv.Close()

	cache := NewCache(filepath.Join(t.TempDir(), "cache"), DefaultUnpackLimits())
	bridge, err := NewBridge(BridgeOptions{
		Installer: &Installer{
			Registry: &RegistryClient{
				Router: &RegistryRouter{DefaultRegistry: &RegistryConfig{ID: "public", URL: srv.URL}},
			},
			Cache: cache,
		},
		AutoFetch: AutoFetchDisabled,
		Redact:    redact,
	})
	if err != nil {
		t.Fatalf("NewBridge failed: %v", err)
	}

	// 3. 4253f84f5387: Bridge.Info with secret inside invalid package name.
	_, err = bridge.Info(context.Background(), "pkg?token="+secret)
	if !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec, got: %v", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("Bridge.Info leaked secret in error: %v", err)
	}

	// Also verify early-return path when Registry is nil redacts pkgName.
	nilRegBridge, err := NewBridge(BridgeOptions{
		Installer: &Installer{Cache: cache},
		Redact:    redact,
	})
	if err != nil {
		t.Fatalf("NewBridge(nil reg) failed: %v", err)
	}
	_, err = nilRegBridge.Info(context.Background(), secret)
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("nil-registry Bridge.Info leaked secret: %v", err)
	}

	// 4. 563c53366a1b: README truncated mid-secret MUST NOT leak prefix; also test expanding replacement.
	rm, err := bridge.Readme(context.Background(), "demo", 13)
	if err != nil {
		t.Fatalf("Bridge.Readme failed: %v", err)
	}
	if strings.Contains(rm.Content, "private-token") || strings.Contains(rm.Content, secret) {
		t.Fatalf("Bridge.Readme leaked secret prefix: %q", rm.Content)
	}
	if len(rm.Content) > 13 {
		t.Fatalf("Bridge.Readme exceeded maxBytes=13: len=%d (%q)", len(rm.Content), rm.Content)
	}

	expandingBridge, err := NewBridge(BridgeOptions{
		Installer: &Installer{
			Registry: &RegistryClient{
				Router: &RegistryRouter{DefaultRegistry: &RegistryConfig{ID: "public", URL: srv.URL}},
			},
			Cache: cache,
		},
		Redact: func(s string) string {
			return strings.ReplaceAll(s, secret, "[REDACTED-LONG-REPLACEMENT-STRING]")
		},
	})
	if err != nil {
		t.Fatalf("NewBridge(expanding) failed: %v", err)
	}
	rmExp, err := expandingBridge.Readme(context.Background(), "demo", 16)
	if err != nil {
		t.Fatalf("expanding Bridge.Readme failed: %v", err)
	}
	if len(rmExp.Content) > 16 || !rmExp.Truncated {
		t.Fatalf("expanding Bridge.Readme violated byte cap: len=%d truncated=%v content=%q", len(rmExp.Content), rmExp.Truncated, rmExp.Content)
	}

	// Verify Search & Info descriptions also redact before 240/512 truncation.
	sr, err := bridge.Search(context.Background(), "demo", SearchOptions{Size: 5})
	if err != nil {
		t.Fatalf("Bridge.Search failed: %v", err)
	}
	if len(sr.Items) != 1 || strings.Contains(sr.Items[0].Description, "private-") {
		t.Fatalf("Bridge.Search description leaked secret prefix: %+v", sr.Items)
	}
	info, err := bridge.Info(context.Background(), "demo")
	if err != nil {
		t.Fatalf("Bridge.Info failed: %v", err)
	}
	if strings.Contains(info.Description, "private-") {
		t.Fatalf("Bridge.Info description leaked secret prefix: %q", info.Description)
	}

	// 5. dd952bd09db4: MissingPackageError must redact pkgName & not echo secret in Suggestion.
	_, err = bridge.PrepareForImport(context.Background(), secret, "/app/main.js")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got: %v", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("PrepareForImport MissingPackageError leaked secret: %v", err)
	}
	var mpe *MissingPackageError
	if !errors.As(err, &mpe) || strings.Contains(mpe.Suggestion, secret) || mpe.Suggestion != `await npm.install("<package>")` {
		t.Fatalf("unexpected MissingPackageError: %+v", mpe)
	}

	// 6. 03ca4aeb149f: JS npm.install with secret in invalid spec must not leak secret.
	regMod := mode.NewStaticRegistry(bridge)
	if err := RegisterNPMModule(regMod, bridge); err != nil {
		t.Fatalf("RegisterNPMModule failed: %v", err)
	}
	sess, err := mode.New(mode.Options{Modules: regMod})
	if err != nil {
		t.Fatalf("mode.New failed: %v", err)
	}
	defer sess.Close()
	res, err := sess.Submit(context.Background(), mode.Request{
		Code: fmt.Sprintf(`const npm = require("npm"); await npm.install(%q);`, "pkg?token="+secret),
	})
	if res.Status == mode.StatusCompleted {
		t.Fatalf("expected npm.install invalid spec to fail")
	}
	if err != nil && strings.Contains(err.Error(), secret) {
		t.Fatalf("JS npm.install returned error leaked secret: %v", err)
	}
	if res.Error == nil || strings.Contains(res.Error.Error(), secret) {
		t.Fatalf("JS npm.install res.Error missing or leaked secret: %v", res.Error)
	}
}

// TestMargo442RegistryIsolationAndSearchGuards covers:
//   - 16eb8cd82ebf (scope-only registry is private; blocks cross-origin redirect/tarball)
//   - b24de1aa8a07 (glob PrivatePatterns like @corp-*/* and invalid glob fail closed)
//   - 3e9339dfd7c0 (punctuation-delimited search queries like parser,@corp/widget fail closed)
//   - 5f3b3390019b (explicit RegistryID:"public" still rejects private/cross-registry queries)
//   - bacb7fd37dbb (public registry cross-origin tarball URL blocked unless in AllowedTarballOrigins)
func TestMargo442RegistryIsolationAndSearchGuards(t *testing.T) {
	var foreignHits atomic.Int32
	var foreignSawAuth atomic.Bool
	foreignSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		foreignHits.Add(1)
		if r.Header.Get("Authorization") != "" {
			foreignSawAuth.Store(true)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("tarball-bytes"))
	}))
	defer foreignSrv.Close()

	var publicHits atomic.Int32
	publicSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		publicHits.Add(1)
		if r.URL.Path == "/-/v1/search" {
			_ = json.NewEncoder(w).Encode(map[string]any{"total": 0, "objects": []any{}})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer publicSrv.Close()

	var corpSearchHits atomic.Int32
	corpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/-/v1/search" {
			corpSearchHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"total": 0, "objects": []any{}})
			return
		}
		http.Redirect(w, r, foreignSrv.URL+"/redirected.tgz", http.StatusFound)
	}))
	defer corpSrv.Close()

	// 1. 16eb8cd82ebf: scope-only registry (no Private:true, no AuthTokenEnv) MUST be IsPrivate()==true.
	scopeOnlyReg := RegistryConfig{
		ID:     "corp",
		URL:    corpSrv.URL,
		Scopes: []string{"@corp"},
	}
	if !scopeOnlyReg.IsPrivate() {
		t.Fatalf("scope-only registry must report IsPrivate()==true")
	}

	router := &RegistryRouter{
		DefaultRegistry: &RegistryConfig{ID: "public", URL: publicSrv.URL},
		Registries:      []RegistryConfig{scopeOnlyReg},
		PrivatePatterns: []string{"@corp-*/*", "@secret/*", "internal-*"},
	}
	client := &RegistryClient{Router: router}

	// Cross-origin tarball & redirect on scope-only registry must be blocked with 0 foreign hits.
	if _, err := client.DownloadTarball(context.Background(), &scopeOnlyReg, "@corp/pkg", "1.0.0", foreignSrv.URL+"/pkg.tgz"); !errors.Is(err, ErrPrivateBlocked) {
		t.Fatalf("expected ErrPrivateBlocked for scope-only cross-origin tarball, got: %v", err)
	}
	if _, err := client.DownloadTarball(context.Background(), &scopeOnlyReg, "@corp/pkg", "1.0.0", corpSrv.URL+"/redirect"); err == nil {
		t.Fatalf("expected cross-origin redirect on scope-only registry to fail")
	}
	if foreignHits.Load() != 0 {
		t.Fatalf("foreign server received %d hits from scope-only registry, want 0", foreignHits.Load())
	}

	// 2. b24de1aa8a07: glob pattern @corp-*/* must NOT leak to public; invalid glob fails closed.
	if _, err := router.Route("@corp-team/widget"); !errors.Is(err, ErrPrivateBlocked) {
		t.Fatalf("expected ErrPrivateBlocked for @corp-team/widget, got: %v", err)
	}
	badGlobRouter := &RegistryRouter{
		DefaultRegistry: &RegistryConfig{ID: "public", URL: publicSrv.URL},
		PrivatePatterns: []string{"[invalid-glob"},
	}
	if _, err := badGlobRouter.Route("ordinary-pkg"); !errors.Is(err, ErrPrivateBlocked) {
		t.Fatalf("expected invalid glob pattern to fail closed with ErrPrivateBlocked, got: %v", err)
	}

	// 3. 3e9339dfd7c0: punctuation-delimited & key:value search queries fail closed.
	for _, q := range []string{"parser,@corp/widget", "a;internal-utils", "foo(@secret/bar)", "scope:corp"} {
		if _, err := client.Search(context.Background(), q, SearchOptions{}); !errors.Is(err, ErrPrivateBlocked) {
			t.Fatalf("Search(%q) expected ErrPrivateBlocked, got: %v", q, err)
		}
	}

	// 4. 5f3b3390019b: explicit RegistryID:"public" still rejects private/cross-registry queries.
	for _, q := range []string{"@secret/vault", "@corp/widget", "internal-utils"} {
		if _, err := client.Search(context.Background(), q, SearchOptions{RegistryID: "public"}); !errors.Is(err, ErrPrivateBlocked) {
			t.Fatalf("Search(%q, public) expected ErrPrivateBlocked, got: %v", q, err)
		}
	}
	if publicHits.Load() != 0 {
		t.Fatalf("public registry received %d leaked search hits, want 0", publicHits.Load())
	}
	// Searching @corp/widget explicitly against owning "corp" registry MUST succeed.
	if _, err := client.Search(context.Background(), "@corp/widget", SearchOptions{RegistryID: "corp"}); err != nil {
		t.Fatalf("Search(@corp/widget, corp) unexpectedly failed: %v", err)
	}
	if corpSearchHits.Load() != 1 {
		t.Fatalf("expected 1 search hit on corp registry, got %d", corpSearchHits.Load())
	}

	// 5. bacb7fd37dbb: public registry rejects foreign tarball URL by default, allows when whitelisted (stripping Auth).
	pubReg := &RegistryConfig{ID: "public", URL: publicSrv.URL}
	if _, err := client.DownloadTarball(context.Background(), pubReg, "demo", "1.0.0", foreignSrv.URL+"/demo.tgz"); !errors.Is(err, ErrPrivateBlocked) {
		t.Fatalf("expected ErrPrivateBlocked for foreign tarball on public registry, got: %v", err)
	}
	if foreignHits.Load() != 0 {
		t.Fatalf("foreign server hit %d times before allowlist, want 0", foreignHits.Load())
	}

	pubRegAllowed := &RegistryConfig{
		ID:                    "public",
		URL:                   publicSrv.URL,
		AllowedTarballOrigins: []string{foreignSrv.URL},
	}
	rc, err := client.DownloadTarball(context.Background(), pubRegAllowed, "demo", "1.0.0", foreignSrv.URL+"/demo.tgz")
	if err != nil {
		t.Fatalf("expected whitelisted foreign tarball origin to succeed, got: %v", err)
	}
	body, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(body) != "tarball-bytes" || foreignHits.Load() != 1 || foreignSawAuth.Load() {
		t.Fatalf("unexpected whitelisted download result: body=%q hits=%d sawAuth=%v", string(body), foreignHits.Load(), foreignSawAuth.Load())
	}
}

// TestMargo442LockfileIntegrityAndPostMountVerification covers:
//   - 9e958cbb986e (forged lockfile binding cached private package to allowed name rejected)
//   - a80b1e190e07 (post-mount overwrite/deletion of cached file rejected with ErrLockCorrupt)
//   - 375180689447 (duplicate/non-canonical VirtualRoot & bad InstanceID rejected)
//   - dbf0b1a3cd9e (ReplayOffline enforces router origin & PrePublish revocation)
func TestMargo442LockfileIntegrityAndPostMountVerification(t *testing.T) {
	privMR := newMockRegistry(t, "secret-token")
	privMR.addVersion(t, "@corp/private-lib", "1.0.0", &mockPkgVersion{
		Main: "index.js",
		Files: map[string]string{
			"package.json": `{"name":"@corp/private-lib","version":"1.0.0","main":"index.js"}`,
			"index.js":     `module.exports = "PRIVATE_PAYLOAD";`,
		},
	}, true)

	pubMR := newMockRegistry(t, "")
	pubMR.addVersion(t, "drift", "1.0.0", &mockPkgVersion{
		Main: "index.js",
		Files: map[string]string{
			"package.json": `{"name":"drift","version":"1.0.0","main":"index.js"}`,
			"index.js":     `module.exports = "CLEAN_V1";`,
		},
	}, true)

	cache := NewCache(filepath.Join(t.TempDir(), "cache"), DefaultUnpackLimits())
	router := &RegistryRouter{
		DefaultRegistry: &RegistryConfig{ID: "public", URL: pubMR.server.URL},
		Registries: []RegistryConfig{
			{ID: "corp", URL: privMR.server.URL, Private: true, AuthTokenEnv: "CORP_TOK", Scopes: []string{"@corp"}},
		},
	}
	regClient := &RegistryClient{
		Router: router,
		Getenv: func(k string) string {
			if k == "CORP_TOK" {
				return "secret-token"
			}
			return ""
		},
	}
	inst := &Installer{Registry: regClient, Cache: cache}

	privRes, err := inst.Install(context.Background(), nil, []PackageSpec{{Name: "@corp/private-lib", Range: "1.0.0"}}, InstallOptions{})
	if err != nil {
		t.Fatalf("private install failed: %v", err)
	}
	privID := privRes.Lockfile.Roots["@corp/private-lib"]
	privPkg := privRes.Lockfile.Packages[privID]

	// 1. 9e958cbb986e: Forge lockfile claiming "allowed-lib@1.0.0" from "public"
	// while reusing the cached @corp/private-lib CacheDomain + Integrity.
	forgedID := CanonicalInstanceID("public", "allowed-lib", "1.0.0", privPkg.Integrity, "")
	forgedLock := NewLockfile()
	forgedLock.Roots["allowed-lib"] = forgedID
	forgedLock.Packages[forgedID] = LockedPackage{
		InstanceID:  forgedID,
		Name:        "allowed-lib",
		Version:     "1.0.0",
		RegistryID:  "public",
		CacheDomain: privPkg.CacheDomain,
		Integrity:   privPkg.Integrity,
		VirtualRoot: CanonicalVirtualRoot("public", "allowed-lib", "1.0.0", privPkg.Integrity),
	}
	// ReplayOffline WITHOUT router (tests cache metadata identity verification directly).
	noRouterInst := &Installer{Cache: cache}
	if _, err := noRouterInst.ReplayOffline(context.Background(), forgedLock); !errors.Is(err, ErrLockCorrupt) {
		t.Fatalf("expected ErrLockCorrupt for forged identity lockfile in ReplayOffline, got: %v", err)
	}
	cp, err := cache.LookupVerified(privPkg.CacheDomain, privPkg.Integrity)
	if err != nil {
		t.Fatalf("LookupVerified failed: %v", err)
	}
	if _, err := NewMountedGraph(forgedLock, map[string]*CachedPackage{forgedID: cp}); !errors.Is(err, ErrLockCorrupt) {
		t.Fatalf("expected ErrLockCorrupt for forged identity in NewMountedGraph, got: %v", err)
	}

	// 2. 375180689447: Non-canonical VirtualRoot & duplicate VirtualRoot rejected.
	pubRes, err := inst.Install(context.Background(), nil, []PackageSpec{{Name: "drift", Range: "1.0.0"}}, InstallOptions{})
	if err != nil {
		t.Fatalf("public install failed: %v", err)
	}
	badVR := pubRes.Lockfile.Clone()
	driftID := badVR.Roots["drift"]
	dp := badVR.Packages[driftID]
	dp.VirtualRoot = "/pkg/hijacked"
	badVR.Packages[driftID] = dp
	if err := badVR.Validate(); !errors.Is(err, ErrLockCorrupt) {
		t.Fatalf("expected ErrLockCorrupt for non-canonical VirtualRoot, got: %v", err)
	}

	badRootName := pubRes.Lockfile.Clone()
	badRootName.Roots["wrong-name"] = driftID
	if err := badRootName.Validate(); !errors.Is(err, ErrLockCorrupt) {
		t.Fatalf("expected ErrLockCorrupt for mismatched root name, got: %v", err)
	}

	// 3. dbf0b1a3cd9e: ReplayOffline checks router origin AND PrePublish revocation.
	wrongRouter := &RegistryRouter{
		DefaultRegistry: &RegistryConfig{ID: "other-public", URL: pubMR.server.URL},
	}
	mismatchInst := &Installer{
		Registry: &RegistryClient{Router: wrongRouter, Offline: true},
		Cache:    cache,
	}
	if _, err := mismatchInst.ReplayOffline(context.Background(), pubRes.Lockfile); !errors.Is(err, ErrLockCorrupt) {
		t.Fatalf("expected ErrLockCorrupt for router origin mismatch in ReplayOffline, got: %v", err)
	}
	revokedInst := &Installer{
		Registry: &RegistryClient{Router: router, Offline: true},
		Cache:    cache,
		PrePublish: func(ctx context.Context, pkg, ver, regID string) error {
			return errors.New("revoked by policy")
		},
	}
	if _, err := revokedInst.ReplayOffline(context.Background(), pubRes.Lockfile); !errors.Is(err, ErrRevoked) {
		t.Fatalf("expected ErrRevoked from ReplayOffline PrePublish, got: %v", err)
	}

	// 4. a80b1e190e07: Post-mount tampering/deletion of cached file MUST fail with ErrLockCorrupt.
	bridge, err := NewBridge(BridgeOptions{Installer: inst})
	if err != nil {
		t.Fatalf("NewBridge failed: %v", err)
	}
	if _, err := bridge.SeedLockfile(context.Background(), pubRes.Lockfile); err != nil {
		t.Fatalf("SeedLockfile failed: %v", err)
	}
	src, err := bridge.Load("/node_modules/drift/index.js")
	if err != nil || !strings.Contains(string(src), "CLEAN_V1") {
		t.Fatalf("initial Load failed: src=%q err=%v", string(src), err)
	}

	driftPkg := pubRes.Lockfile.Packages[driftID]
	driftCP, err := cache.LookupVerified(driftPkg.CacheDomain, driftPkg.Integrity)
	if err != nil {
		t.Fatalf("LookupVerified(drift) failed: %v", err)
	}
	cachedIndexPath := filepath.Join(driftCP.FilesDir, "index.js")
	if err := os.WriteFile(cachedIndexPath, []byte(`module.exports = "TAMPERED";`), 0o600); err != nil {
		t.Fatalf("overwrite cached index.js failed: %v", err)
	}
	if tampered, err := bridge.Load("/node_modules/drift/index.js"); !errors.Is(err, ErrLockCorrupt) {
		t.Fatalf("expected ErrLockCorrupt after post-mount overwrite, got err=%v src=%q", err, string(tampered))
	}

	if err := os.Remove(cachedIndexPath); err != nil {
		t.Fatalf("remove cached index.js failed: %v", err)
	}
	if _, err := bridge.VirtualView().ReadFile(driftPkg.VirtualRoot + "/index.js"); !errors.Is(err, ErrLockCorrupt) {
		t.Fatalf("expected ErrLockCorrupt after post-mount delete on ReadFile, got: %v", err)
	}
	if _, err := bridge.VirtualView().Stat(driftPkg.VirtualRoot + "/index.js"); !errors.Is(err, ErrLockCorrupt) {
		t.Fatalf("expected ErrLockCorrupt after post-mount delete on Stat, got: %v", err)
	}
}

// TestMargo442PolicyAutoFetchAndNodeModulesReferrer covers:
//   - 9aa329ff2373 (DenyPackages blocks transitive deps BEFORE packument fetch)
//   - 2b139c0995f0 (SeedLockfile enforces DenyPackages/AllowPackages)
//   - 29aaf67f9c86 (AutoFetchPrompt requires Approve; unknown AutoFetchPolicy fails closed)
//   - a015cde60020 (/node_modules/<pkg>/... referrer resolves locked dep edge, not root version)
func TestMargo442PolicyAutoFetchAndNodeModulesReferrer(t *testing.T) {
	var blockedPackumentHits atomic.Int32
	mr := newMockRegistry(t, "")
	mr.addVersion(t, "app", "1.0.0", &mockPkgVersion{
		Main:         "index.js",
		Dependencies: map[string]string{"blocked-tool": "1.0.0"},
		Files: map[string]string{
			"package.json": `{"name":"app","version":"1.0.0","main":"index.js","dependencies":{"blocked-tool":"1.0.0"}}`,
			"index.js":     `module.exports = require("blocked-tool");`,
		},
	}, true)
	mr.addVersion(t, "blocked-tool", "1.0.0", &mockPkgVersion{
		Main: "index.js",
		Files: map[string]string{
			"package.json": `{"name":"blocked-tool","version":"1.0.0","main":"index.js"}`,
			"index.js":     `module.exports = "blocked";`,
		},
	}, true)

	// Wrap mr to count packument requests specifically for blocked-tool.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/blocked-tool" {
			blockedPackumentHits.Add(1)
		}
		mr.serveHTTP(w, r)
	}))
	defer srv.Close()

	cache := NewCache(filepath.Join(t.TempDir(), "cache"), DefaultUnpackLimits())
	baseInst := &Installer{
		Registry: &RegistryClient{
			Router: &RegistryRouter{DefaultRegistry: &RegistryConfig{ID: "public", URL: srv.URL}},
		},
		Cache: cache,
	}

	// 1. 29aaf67f9c86: AutoFetchPrompt without Approve & unknown policy enum must fail closed.
	if _, err := NewBridge(BridgeOptions{Installer: baseInst, AutoFetch: AutoFetchPrompt}); !errors.Is(err, ErrApprovalDenied) {
		t.Fatalf("expected ErrApprovalDenied for AutoFetchPrompt with nil Approve, got: %v", err)
	}
	if _, err := NewBridge(BridgeOptions{Installer: baseInst, AutoFetch: AutoFetchPolicy(99)}); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec for unknown AutoFetchPolicy, got: %v", err)
	}

	// 2. 9aa329ff2373: DenyPackages blocks transitive dependency BEFORE packument fetch.
	deniedBridge, err := NewBridge(BridgeOptions{
		Installer:    baseInst,
		DenyPackages: []string{"blocked-*"},
	})
	if err != nil {
		t.Fatalf("NewBridge(denied) failed: %v", err)
	}
	if _, err := deniedBridge.Install(context.Background(), []PackageSpec{{Name: "app", Range: "1.0.0"}}, InstallOptions{}); !errors.Is(err, ErrApprovalDenied) {
		t.Fatalf("expected ErrApprovalDenied for denied transitive dep, got: %v", err)
	}
	if blockedPackumentHits.Load() != 0 {
		t.Fatalf("blocked-tool packument was fetched %d times, want 0", blockedPackumentHits.Load())
	}

	// 3. 2b139c0995f0: SeedLockfile also enforces DenyPackages.
	unrestrictedRes, err := baseInst.Install(context.Background(), nil, []PackageSpec{{Name: "app", Range: "1.0.0"}}, InstallOptions{})
	if err != nil {
		t.Fatalf("unrestricted install failed: %v", err)
	}
	if _, err := deniedBridge.SeedLockfile(context.Background(), unrestrictedRes.Lockfile); !errors.Is(err, ErrApprovalDenied) {
		t.Fatalf("expected ErrApprovalDenied from SeedLockfile with denied transitive dep, got: %v", err)
	}

	// 4. a015cde60020: /node_modules/app-a/index.js referrer resolves app-a's locked shared@1.2.0, NOT root shared@2.1.0.
	mr.addVersion(t, "shared", "1.2.0", &mockPkgVersion{
		Main: "index.js",
		Files: map[string]string{
			"package.json": `{"name":"shared","version":"1.2.0","main":"index.js"}`,
			"index.js":     `module.exports = "1.2.0";`,
		},
	}, false)
	mr.addVersion(t, "shared", "2.1.0", &mockPkgVersion{
		Main: "index.js",
		Files: map[string]string{
			"package.json": `{"name":"shared","version":"2.1.0","main":"index.js"}`,
			"index.js":     `module.exports = "2.1.0";`,
		},
	}, true)
	mr.addVersion(t, "app-a", "1.0.0", &mockPkgVersion{
		Main:         "index.js",
		Dependencies: map[string]string{"shared": "^1.0.0"},
		Files: map[string]string{
			"package.json": `{"name":"app-a","version":"1.0.0","main":"index.js","dependencies":{"shared":"^1.0.0"}}`,
			"index.js":     `module.exports = require("shared");`,
		},
	}, true)

	refBridge, err := NewBridge(BridgeOptions{Installer: baseInst})
	if err != nil {
		t.Fatalf("NewBridge(ref) failed: %v", err)
	}
	if _, err := refBridge.Install(context.Background(), []PackageSpec{
		{Name: "app-a", Range: "1.0.0"},
		{Name: "shared", Range: "2.1.0"},
	}, InstallOptions{}); err != nil {
		t.Fatalf("install app-a + shared@2.1.0 failed: %v", err)
	}
	for _, referrer := range []string{"/node_modules/app-a/index.js", "/workspace/node_modules/app-a/index.js"} {
		prep, err := refBridge.PrepareForImport(context.Background(), "shared/sub", referrer)
		if err != nil {
			t.Fatalf("PrepareForImport(%s) failed: %v", referrer, err)
		}
		if !prep.AlreadyMounted || prep.Instance.Version != "1.2.0" {
			t.Fatalf("PrepareForImport(%s) resolved %+v, want already-mounted shared@1.2.0", referrer, prep.Instance)
		}
	}
	// Top-level app referrer must still resolve root shared@2.1.0.
	topPrep, err := refBridge.PrepareForImport(context.Background(), "shared/sub", "/workspace/main.js")
	if err != nil || !topPrep.AlreadyMounted || topPrep.Instance.Version != "2.1.0" {
		t.Fatalf("top-level PrepareForImport resolved %+v (err=%v), want shared@2.1.0", topPrep, err)
	}
}

// TestMargo442IncrementalLockReuseAndApprovalPromotion covers:
//   - 9aabbe26623f (reuse locked version for semver range & unspecified version offline; explicit latest updates; IncludeOptional & MaxDepth honored)
//   - 83cd5f18c018 (promoting transitive dep to direct root triggers Direct:true approval; foreign existingLock re-approved by current window)
func TestMargo442IncrementalLockReuseAndApprovalPromotion(t *testing.T) {
	mr := newMockRegistry(t, "")
	mr.addVersion(t, "opt-helper", "1.0.0", &mockPkgVersion{
		Main: "index.js",
		Files: map[string]string{
			"package.json": `{"name":"opt-helper","version":"1.0.0","main":"index.js"}`,
			"index.js":     `module.exports = "opt";`,
		},
	}, true)
	mr.addVersion(t, "pkg", "1.1.0", &mockPkgVersion{
		Main:                 "index.js",
		OptionalDependencies: map[string]string{"opt-helper": "1.0.0"},
		Files: map[string]string{
			"package.json": `{"name":"pkg","version":"1.1.0","main":"index.js","optionalDependencies":{"opt-helper":"1.0.0"}}`,
			"index.js":     `module.exports = "1.1.0";`,
		},
	}, true)

	cache := NewCache(filepath.Join(t.TempDir(), "cache"), DefaultUnpackLimits())
	regClient := &RegistryClient{
		Router: &RegistryRouter{DefaultRegistry: &RegistryConfig{ID: "public", URL: mr.server.URL}},
	}
	inst := &Installer{Registry: regClient, Cache: cache}

	// 1. Install pkg@^1.0.0 -> locks 1.1.0.
	first, err := inst.Install(context.Background(), nil, []PackageSpec{{Name: "pkg", Range: "^1.0.0"}}, InstallOptions{})
	if err != nil {
		t.Fatalf("first install failed: %v", err)
	}
	if got := first.Lockfile.Packages[first.Lockfile.Roots["pkg"]].Version; got != "1.1.0" {
		t.Fatalf("first install got %s, want 1.1.0", got)
	}

	// Publish 1.2.0 upstream and reset packument hit counter.
	mr.addVersion(t, "pkg", "1.2.0", &mockPkgVersion{
		Main: "index.js",
		Files: map[string]string{
			"package.json": `{"name":"pkg","version":"1.2.0","main":"index.js"}`,
			"index.js":     `module.exports = "1.2.0";`,
		},
	}, true)
	beforeHits := mr.packumentHit.Load()

	// Re-installing pkg@^1.0.0 with existing lock MUST keep 1.1.0 with 0 network hits.
	second, err := inst.Install(context.Background(), first.Lockfile, []PackageSpec{{Name: "pkg", Range: "^1.0.0"}}, InstallOptions{})
	if err != nil {
		t.Fatalf("second install failed: %v", err)
	}
	if got := second.Lockfile.Packages[second.Lockfile.Roots["pkg"]].Version; got != "1.1.0" {
		t.Fatalf("incremental install drifted to %s, want 1.1.0", got)
	}
	if mr.packumentHit.Load() != beforeHits {
		t.Fatalf("incremental range install hit registry %d times, want 0", mr.packumentHit.Load()-beforeHits)
	}

	// Offline incremental install for BOTH concrete range and unspecified version ("") MUST succeed.
	offlineInst := &Installer{
		Registry: &RegistryClient{Router: regClient.Router, Offline: true},
		Cache:    cache,
	}
	for _, spec := range []PackageSpec{{Name: "pkg", Range: "^1.0.0"}, {Name: "pkg", Range: ""}} {
		offRes, err := offlineInst.Install(context.Background(), first.Lockfile, []PackageSpec{spec}, InstallOptions{})
		if err != nil {
			t.Fatalf("offline incremental install %+v failed: %v", spec, err)
		}
		if got := offRes.Lockfile.Packages[offRes.Lockfile.Roots["pkg"]].Version; got != "1.1.0" {
			t.Fatalf("offline incremental install %+v got %s, want 1.1.0", spec, got)
		}
	}

	// Explicit "latest" dist-tag MUST query registry and upgrade to 1.2.0.
	latestRes, err := inst.Install(context.Background(), first.Lockfile, []PackageSpec{{Name: "pkg", Range: "latest"}}, InstallOptions{})
	if err != nil {
		t.Fatalf("explicit latest install failed: %v", err)
	}
	if got := latestRes.Lockfile.Packages[latestRes.Lockfile.Roots["pkg"]].Version; got != "1.2.0" {
		t.Fatalf("explicit latest install got %s, want 1.2.0", got)
	}

	// IncludeOptional: true on already-locked pkg@1.1.0 MUST resolve opt-helper.
	withOpt, err := inst.Install(context.Background(), first.Lockfile, []PackageSpec{{Name: "pkg", Range: "1.1.0"}}, InstallOptions{IncludeOptional: true})
	if err != nil {
		t.Fatalf("IncludeOptional install failed: %v", err)
	}
	pkgWithOpt := withOpt.Lockfile.Packages[withOpt.Lockfile.Roots["pkg"]]
	if pkgWithOpt.OptionalDependencies["opt-helper"] == "" {
		t.Fatalf("expected opt-helper optional dependency to be resolved, got: %+v", pkgWithOpt.OptionalDependencies)
	}

	// 2. 83cd5f18c018: Transitive-to-direct promotion MUST trigger Approve with Direct:true,
	// and passing another window's existingLock MUST re-approve preserved packages.
	mr.addVersion(t, "shared", "1.0.0", &mockPkgVersion{
		Main: "index.js",
		Files: map[string]string{
			"package.json": `{"name":"shared","version":"1.0.0","main":"index.js"}`,
			"index.js":     `module.exports = "shared";`,
		},
	}, true)
	mr.addVersion(t, "consumer", "1.0.0", &mockPkgVersion{
		Main:         "index.js",
		Dependencies: map[string]string{"shared": "1.0.0"},
		Files: map[string]string{
			"package.json": `{"name":"consumer","version":"1.0.0","main":"index.js","dependencies":{"shared":"1.0.0"}}`,
			"index.js":     `module.exports = require("shared");`,
		},
	}, true)

	var sawDirectShared atomic.Bool
	promoInst := &Installer{
		Registry: regClient,
		Cache:    cache,
		Approve: func(ctx context.Context, req InstallApprovalRequest) error {
			if req.Package == "shared" && req.Direct {
				sawDirectShared.Store(true)
				return errors.New("direct install of shared denied")
			}
			return nil
		},
	}
	resConsumer, err := promoInst.Install(context.Background(), nil, []PackageSpec{{Name: "consumer", Range: "1.0.0"}}, InstallOptions{})
	if err != nil {
		t.Fatalf("installing consumer (shared transitive) failed: %v", err)
	}
	if _, err := promoInst.Install(context.Background(), resConsumer.Lockfile, []PackageSpec{{Name: "shared", Range: "1.0.0"}}, InstallOptions{}); !errors.Is(err, ErrApprovalDenied) {
		t.Fatalf("expected ErrApprovalDenied when promoting transitive shared to direct root, got: %v", err)
	}
	if !sawDirectShared.Load() {
		t.Fatalf("Approve was never invoked with Direct:true for shared promotion")
	}

	// Foreign existingLock passed into a stricter window MUST re-verify preserved packages.
	strictWindowInst := &Installer{
		Registry: regClient,
		Cache:    cache,
		Approve: func(ctx context.Context, req InstallApprovalRequest) error {
			if req.Package == "consumer" {
				return errors.New("consumer denied in strict window")
			}
			return nil
		},
	}
	if _, err := strictWindowInst.Install(context.Background(), resConsumer.Lockfile, []PackageSpec{{Name: "pkg", Range: "1.2.0"}}, InstallOptions{}); !errors.Is(err, ErrApprovalDenied) {
		t.Fatalf("expected ErrApprovalDenied for preserved foreign lock package, got: %v", err)
	}

	// Reused subgraph MUST still respect tighter MaxDepth on incremental install.
	mr.addVersion(t, "top", "1.0.0", &mockPkgVersion{
		Main:         "index.js",
		Dependencies: map[string]string{"consumer": "1.0.0"},
		Files: map[string]string{
			"package.json": `{"name":"top","version":"1.0.0","main":"index.js","dependencies":{"consumer":"1.0.0"}}`,
			"index.js":     `module.exports = require("consumer");`,
		},
	}, true)
	shallowInst := &Installer{
		Registry: regClient,
		Cache:    cache,
		MaxDepth: 1,
	}
	if _, err := shallowInst.Install(context.Background(), resConsumer.Lockfile, []PackageSpec{{Name: "top", Range: "1.0.0"}}, InstallOptions{}); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("expected ErrBudgetExceeded for reused subgraph exceeding MaxDepth=1, got: %v", err)
	}
}
