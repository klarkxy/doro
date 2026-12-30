package npmpkg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestBridgeNPMModuleExplicitInstallAndRequire(t *testing.T) {
	mr := newMockRegistry(t, "")
	mr.addVersion(t, "tiny-add", "1.2.0", &mockPkgVersion{
		Type: "commonjs",
		Main: "index.js",
		Files: map[string]string{
			"package.json": `{"name":"tiny-add","version":"1.2.0","main":"index.js"}`,
			"index.js":     `module.exports = { add: (a, b) => a + b };`,
		},
	}, true)

	// Wrap search endpoint on a dedicated server proxying packuments/tarballs to mr.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/-/v1/search" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total": 1,
				"objects": []map[string]any{
					{"package": map[string]any{"name": "tiny-add", "version": "1.2.0", "description": "adds numbers"}},
				},
			})
			return
		}
		mr.serveHTTP(w, r)
	}))
	defer srv.Close()

	var approvalCalls atomic.Int32
	var receiptMu sync.Mutex
	var receipts []ReceiptEvent

	cache := NewCache(filepath.Join(t.TempDir(), "cache"), DefaultUnpackLimits())
	inst := &Installer{
		Registry: &RegistryClient{
			Router: &RegistryRouter{DefaultRegistry: &RegistryConfig{ID: "public", URL: srv.URL}},
		},
		Cache: cache,
		Approve: func(ctx context.Context, req InstallApprovalRequest) error {
			approvalCalls.Add(1)
			return nil
		},
	}
	bridge, err := NewBridge(BridgeOptions{
		Installer: inst,
		Receipts: func(ctx context.Context, ev ReceiptEvent) {
			receiptMu.Lock()
			receipts = append(receipts, ev)
			receiptMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewBridge failed: %v", err)
	}

	reg := mode.NewStaticRegistry(bridge)
	if err := RegisterNPMModule(reg, bridge); err != nil {
		t.Fatalf("RegisterNPMModule failed: %v", err)
	}

	sess, err := mode.New(mode.Options{Modules: reg})
	if err != nil {
		t.Fatalf("mode.New failed: %v", err)
	}
	defer sess.Close()

	// 1. Metadata-only discovery inside JS session: zero tarball downloads!
	resMeta, err := sess.Submit(context.Background(), mode.Request{
		Code: `
			const npm = require("npm");
			const s = await npm.search("tiny", { size: 5 });
			const info = await npm.info("tiny-add");
			const vers = await npm.versions("tiny-add", { limit: 10 });
			const rm = await npm.readme("tiny-add", { maxBytes: 128 });
			const beforeList = await npm.list();
			return {
				searchCount: s.items.length,
				latest: info.latestVersion,
				versions: vers.versions.length,
				readmeTrunc: rm.truncated,
				installedBefore: beforeList.packageCount
			};
		`,
	})
	if err != nil || resMeta.Status != mode.StatusCompleted {
		t.Fatalf("metadata turn failed: status=%v err=%v res=%+v", resMeta.Status, err, resMeta)
	}
	if mr.tarballHits.Load() != 0 {
		t.Fatalf("metadata calls downloaded %d tarballs, want 0", mr.tarballHits.Load())
	}
	if approvalCalls.Load() != 0 {
		t.Fatalf("metadata calls triggered %d install approvals, want 0", approvalCalls.Load())
	}

	// 2. Explicit `await npm.install("tiny-add@^1.0.0")` -> immediately loadable via require("tiny-add")!
	resInstall, err := sess.Submit(context.Background(), mode.Request{
		Code: `
			const npm = require("npm");
			const installed = await npm.install("tiny-add@^1.0.0");
			const mod = require("tiny-add");
			const sum = mod.add(19, 23);
			const list = await npm.list();
			const lock = await npm.lock();
			return {
				downloads: installed.downloads,
				sum,
				directCount: list.directCount,
				hasRoot: Boolean(lock.roots["tiny-add"])
			};
		`,
	})
	if err != nil || resInstall.Status != mode.StatusCompleted {
		t.Fatalf("install+require turn failed: status=%v err=%v res=%+v", resInstall.Status, err, resInstall)
	}
	m, ok := resInstall.Value.(map[string]any)
	if !ok {
		t.Fatalf("unexpected install result type: %T (%v)", resInstall.Value, resInstall.Value)
	}
	if fmt.Sprint(m["sum"]) != "42" || fmt.Sprint(m["directCount"]) != "1" || m["hasRoot"] != true {
		t.Fatalf("unexpected install+require result: %+v", m)
	}
	if approvalCalls.Load() != 1 || mr.tarballHits.Load() != 1 {
		t.Fatalf("expected 1 approval and 1 download, got approvals=%d downloads=%d", approvalCalls.Load(), mr.tarballHits.Load())
	}

	// 3. Approving npm.install NEVER grants host capabilities (fs/exec/env remain unmounted!).
	resCapCheck, err := sess.Submit(context.Background(), mode.Request{
		Code: `
			let fsErr = null;
			try { require("fs"); } catch (e) { fsErr = String(e); }
			let execErr = null;
			try { require("exec"); } catch (e) { execErr = String(e); }
			return { fsBlocked: fsErr !== null, execBlocked: execErr !== null };
		`,
	})
	if err != nil || resCapCheck.Status != mode.StatusCompleted {
		t.Fatalf("cap check turn failed: status=%v err=%v", resCapCheck.Status, err)
	}
	cm := resCapCheck.Value.(map[string]any)
	if cm["fsBlocked"] != true || cm["execBlocked"] != true {
		t.Fatalf("installing npm package leaked host caps: %+v", cm)
	}

	receiptMu.Lock()
	defer receiptMu.Unlock()
	if len(receipts) < 4 {
		t.Fatalf("expected receipts for metadata + install, got %d", len(receipts))
	}
}

func TestBridgePrepareForImportOnDemandAndSingleRunGuarantee(t *testing.T) {
	mr := newMockRegistry(t, "")
	mr.addVersion(t, "on-demand", "1.0.0", &mockPkgVersion{
		Type: "commonjs",
		Main: "index.js",
		Files: map[string]string{
			"package.json": `{"name":"on-demand","version":"1.0.0","main":"index.js"}`,
			"index.js":     `module.exports = { greet: (x) => "hi " + x };`,
		},
	}, true)

	cache := NewCache(filepath.Join(t.TempDir(), "cache"), DefaultUnpackLimits())
	regClient := &RegistryClient{
		Router: &RegistryRouter{DefaultRegistry: &RegistryConfig{ID: "public", URL: mr.server.URL}},
	}

	// 1. Default AutoFetchDisabled: returns actionable MissingPackageError naming pkg, referrer, and await npm.install(...)
	disabledBridge, err := NewBridge(BridgeOptions{
		Installer: &Installer{Registry: regClient, Cache: cache},
		AutoFetch: AutoFetchDisabled,
	})
	if err != nil {
		t.Fatalf("NewBridge disabled: %v", err)
	}
	_, err = disabledBridge.PrepareForImport(context.Background(), "on-demand/sub", "/app/main.js")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("disabled PrepareForImport err = %v, want ErrNotFound", err)
	}
	if !strings.Contains(err.Error(), "on-demand") || !strings.Contains(err.Error(), "/app/main.js") || !strings.Contains(err.Error(), `await npm.install("on-demand")`) {
		t.Fatalf("missing actionable diagnostic fields: %v", err)
	}
	if mr.tarballHits.Load() != 0 {
		t.Fatalf("disabled PrepareForImport downloaded %d tarballs, want 0", mr.tarballHits.Load())
	}

	// 2. Policy-gated AutoFetchPrompt: simulates pending async import() resumption without re-running turn script!
	var approvals atomic.Int32
	promptBridge, err := NewBridge(BridgeOptions{
		Installer: &Installer{
			Registry: regClient,
			Cache:    cache,
			Approve: func(ctx context.Context, req InstallApprovalRequest) error {
				approvals.Add(1)
				return nil
			},
		},
		AutoFetch: AutoFetchPrompt,
	})
	if err != nil {
		t.Fatalf("NewBridge prompt: %v", err)
	}

	reg := mode.NewStaticRegistry(promptBridge)
	if err := RegisterNPMModule(reg, promptBridge); err != nil {
		t.Fatalf("RegisterNPMModule: %v", err)
	}
	// Host async prepare bridge simulating an async dynamic import() hook resuming only the pending promise.
	if err := reg.RegisterNative("doro/test-import", map[string]any{
		"prepare": mode.NewHostFunc(mode.HostFuncOptions{Name: "prepare"}, func(ctx context.Context, args []any) (any, error) {
			spec := args[0].(string)
			ref := args[1].(string)
			pr, pErr := promptBridge.PrepareForImport(ctx, spec, ref)
			if pErr != nil {
				return nil, pErr
			}
			return map[string]any{
				"packageName":    pr.PackageName,
				"alreadyMounted": pr.AlreadyMounted,
				"mounted":        pr.Mounted,
			}, nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNative doro/test-import: %v", err)
	}

	sess, err := mode.New(mode.Options{Modules: reg})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()

	// Single turn: pre-import counter + pre-import side effect MUST run strictly ONCE!
	res, err := sess.Submit(context.Background(), mode.Request{
		Code: `
			let preImportCounter = 0;
			const sideEffects = [];
			preImportCounter++;
			sideEffects.push("before-import");
			const hook = require("doro/test-import");
			const prep1 = await hook.prepare("on-demand", "/turn/script.js");
			const mod = require("on-demand");
			const prep2 = await hook.prepare("on-demand", "/turn/script.js");
			return {
				preImportCounter,
				sideEffectCount: sideEffects.length,
				greeting: mod.greet("doro"),
				prep1Already: prep1.alreadyMounted,
				prep2Already: prep2.alreadyMounted
			};
		`,
	})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("on-demand prepare turn failed: status=%v err=%v", res.Status, err)
	}
	rm := res.Value.(map[string]any)
	if fmt.Sprint(rm["preImportCounter"]) != "1" || fmt.Sprint(rm["sideEffectCount"]) != "1" || rm["greeting"] != "hi doro" || rm["prep1Already"] != false || rm["prep2Already"] != true {
		t.Fatalf("unexpected on-demand result: %+v", rm)
	}
	if approvals.Load() != 1 || mr.tarballHits.Load() != 1 {
		t.Fatalf("expected 1 approval & 1 download, got approvals=%d downloads=%d", approvals.Load(), mr.tarballHits.Load())
	}
}

func TestBridgeMultiVersionCoexistenceAndOfflineReplay(t *testing.T) {
	mr := newMockRegistry(t, "")
	mr.addVersion(t, "shared", "1.2.0", &mockPkgVersion{
		Files: map[string]string{
			"package.json": `{"name":"shared","version":"1.2.0","main":"index.js"}`,
			"index.js":     `module.exports = "shared-1.2.0";`,
		},
	}, false)
	mr.addVersion(t, "shared", "2.1.0", &mockPkgVersion{
		Type: "module",
		Files: map[string]string{
			"package.json": `{"name":"shared","version":"2.1.0","type":"module","exports":{"import":"./index.mjs"}}`,
			"index.mjs":    `export default "shared-2.1.0";`,
		},
	}, true)
	dualPkgJSON := `{"name":"dual-entry","version":"1.0.0","exports":{".":{"import":"./esm.mjs","require":"./cjs.cjs"}}}`
	mr.addVersion(t, "dual-entry", "1.0.0", &mockPkgVersion{
		Files: map[string]string{
			"package.json": dualPkgJSON,
			"esm.mjs":      `export const kind = "esm";`,
			"cjs.cjs":      `module.exports = { kind: "cjs" };`,
		},
	}, true)
	mr.addVersion(t, "app-a", "1.0.0", &mockPkgVersion{
		Dependencies: map[string]string{"shared": "^1.0.0"},
		Files:        map[string]string{"package.json": `{"name":"app-a","version":"1.0.0"}`, "index.js": `module.exports = "a";`},
	}, true)
	mr.addVersion(t, "app-b", "1.0.0", &mockPkgVersion{
		Dependencies: map[string]string{"shared": "^2.0.0"},
		Files:        map[string]string{"package.json": `{"name":"app-b","version":"1.0.0"}`, "index.js": `module.exports = "b";`},
	}, true)

	cache := NewCache(filepath.Join(t.TempDir(), "cache"), DefaultUnpackLimits())
	bridge1, err := NewBridge(BridgeOptions{
		Installer: &Installer{
			Registry: &RegistryClient{
				Router: &RegistryRouter{DefaultRegistry: &RegistryConfig{ID: "public", URL: mr.server.URL}},
			},
			Cache: cache,
		},
	})
	if err != nil {
		t.Fatalf("NewBridge 1: %v", err)
	}
	res, err := bridge1.Install(context.Background(), []PackageSpec{
		{Name: "app-a", Range: "1.0.0"},
		{Name: "app-b", Range: "1.0.0"},
		{Name: "dual-entry", Range: "1.0.0"},
	}, InstallOptions{})
	if err != nil {
		t.Fatalf("bridge1.Install: %v", err)
	}

	// Verify both `/node_modules/...` root lookup AND canonical `/pkg/...` multi-version lookup via Bridge.Load.
	if bDual, err := bridge1.Load("/node_modules/dual-entry/package.json"); err != nil || string(bDual) != dualPkgJSON {
		t.Fatalf("Load(/node_modules/dual-entry/package.json) = (%q, %v)", string(bDual), err)
	}
	appA, _ := bridge1.VirtualView().RootInstance("app-a")
	appB, _ := bridge1.VirtualView().RootInstance("app-b")
	sh1, ok1 := bridge1.VirtualView().ResolveDependency(appA.InstanceID, "shared")
	sh2, ok2 := bridge1.VirtualView().ResolveDependency(appB.InstanceID, "shared")
	if !ok1 || !ok2 || sh1.Version != "1.2.0" || sh2.Version != "2.1.0" {
		t.Fatalf("expected multi-version shared 1.2.0 & 2.1.0, got (%+v, %v) and (%+v, %v)", sh1, ok1, sh2, ok2)
	}
	if b1, err := bridge1.Load(sh1.VirtualRoot + "/index.js"); err != nil || !strings.Contains(string(b1), "shared-1.2.0") {
		t.Fatalf("Load(sh1) = (%q, %v)", string(b1), err)
	}
	if b2, err := bridge1.Load(sh2.VirtualRoot + "/index.mjs"); err != nil || !strings.Contains(string(b2), "shared-2.1.0") {
		t.Fatalf("Load(sh2) = (%q, %v)", string(b2), err)
	}
	if _, err := bridge1.Load("/pkg/public/../escape"); !errors.Is(err, mode.ErrInvalidSpecifier) {
		t.Fatalf("traversal Load err = %v, want mode.ErrInvalidSpecifier", err)
	}

	// Offline replay in a fresh Bridge with Offline: true and ZERO HTTP requests!
	hitsBefore := mr.packumentHit.Load() + mr.tarballHits.Load()
	bridge2, err := NewBridge(BridgeOptions{
		Installer: &Installer{
			Registry: &RegistryClient{Offline: true},
			Cache:    cache,
		},
	})
	if err != nil {
		t.Fatalf("NewBridge 2: %v", err)
	}
	if _, err := bridge2.SeedLockfile(context.Background(), res.Lockfile); err != nil {
		t.Fatalf("SeedLockfile offline replay failed: %v", err)
	}
	if hitsAfter := mr.packumentHit.Load() + mr.tarballHits.Load(); hitsAfter != hitsBefore {
		t.Fatalf("SeedLockfile made %d network calls, want 0", hitsAfter-hitsBefore)
	}
	if len(bridge2.ListPackages()) != 3 {
		t.Fatalf("bridge2.ListPackages() = %v, want 3 roots", bridge2.ListPackages())
	}
	if b2, err := bridge2.Load(sh2.VirtualRoot + "/index.mjs"); err != nil || !strings.Contains(string(b2), "shared-2.1.0") {
		t.Fatalf("offline bridge2.Load(sh2) = (%q, %v)", string(b2), err)
	}
}

func TestBridgeFailureAtomicityAndSecretRedaction(t *testing.T) {
	const secret = "tok-bridge-secret-777"
	var publicHits atomic.Int32

	publicSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		publicHits.Add(1)
		if r.URL.Path == "/bad-sri" {
			_ = json.NewEncoder(w).Encode(Packument{
				Name:     "bad-sri",
				DistTags: map[string]string{"latest": "1.0.0"},
				Versions: map[string]*PackumentVersion{
					"1.0.0": {
						Name:    "bad-sri",
						Version: "1.0.0",
						Dist: PackumentDist{
							Tarball:   "http://" + r.Host + "/tarballs/bad-sri.tgz",
							Integrity: ComputeSRI512([]byte("expected-different-bytes")),
						},
					},
				},
			})
			return
		}
		if r.URL.Path == "/tarballs/bad-sri.tgz" {
			raw, _ := buildTestTarball(t, map[string]string{"package.json": `{"name":"bad-sri","version":"1.0.0"}`})
			_, _ = w.Write(raw)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer publicSrv.Close()

	cacheDir := filepath.Join(t.TempDir(), "cache")
	cache := NewCache(cacheDir, DefaultUnpackLimits())

	var receiptMsgs []string
	bridge, err := NewBridge(BridgeOptions{
		Installer: &Installer{
			Registry: &RegistryClient{
				Router: &RegistryRouter{
					DefaultRegistry: &RegistryConfig{ID: "public", URL: publicSrv.URL},
					PrivatePatterns: []string{"@corp/*"},
				},
			},
			Cache: cache,
			Approve: func(ctx context.Context, req InstallApprovalRequest) error {
				if req.Package == "denied-pkg" {
					return errors.New("denied with " + secret)
				}
				return nil
			},
		},
		DenyPackages: []string{"blocked-*"},
		Redact: func(s string) string {
			return strings.ReplaceAll(s, secret, "***")
		},
		Receipts: func(ctx context.Context, ev ReceiptEvent) {
			receiptMsgs = append(receiptMsgs, ev.Error+" "+ev.Detail)
		},
	})
	if err != nil {
		t.Fatalf("NewBridge: %v", err)
	}

	// 1. Private pattern fails closed with 0 public hits.
	if _, err := bridge.Install(context.Background(), []PackageSpec{{Name: "@corp/secret"}}, InstallOptions{}); !errors.Is(err, ErrPrivateBlocked) {
		t.Fatalf("private pattern err = %v, want ErrPrivateBlocked", err)
	}
	if publicHits.Load() != 0 {
		t.Fatalf("private package leaked %d public hits, want 0", publicHits.Load())
	}

	// 2. Deny policy blocks cleanly with 0 public hits.
	if _, err := bridge.Install(context.Background(), []PackageSpec{{Name: "blocked-tool"}}, InstallOptions{}); !errors.Is(err, ErrApprovalDenied) {
		t.Fatalf("deny policy err = %v, want ErrApprovalDenied", err)
	}
	if publicHits.Load() != 0 {
		t.Fatalf("deny-policy package leaked %d public hits, want 0", publicHits.Load())
	}

	// 3. SRI mismatch fails cleanly and leaves 0 cached artifacts & 0 mounted roots.
	if _, err := bridge.Install(context.Background(), []PackageSpec{{Name: "bad-sri"}}, InstallOptions{}); !errors.Is(err, ErrIntegrityMismatch) {
		t.Fatalf("bad-sri err = %v, want ErrIntegrityMismatch", err)
	}
	if len(bridge.ListPackages()) != 0 || len(bridge.Lockfile().Packages) != 0 {
		t.Fatalf("failed installs left half-mounted state: %+v", bridge.Lockfile())
	}
	_ = filepath.WalkDir(cacheDir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Name() == completeFileName || d.Name() == filesSubdirName || strings.HasPrefix(d.Name(), ".staging-") {
			t.Fatalf("SRI mismatch left cache artifact: %s", p)
		}
		return nil
	})

	// 4. Secret redaction in errors & receipts.
	_, err = bridge.Install(context.Background(), []PackageSpec{{Name: "bad-sri"}}, InstallOptions{})
	if err != nil && strings.Contains(err.Error(), secret) {
		t.Fatalf("secret leaked in error: %v", err)
	}
	// Trigger approval error containing secret via a valid mock package.
	mr := newMockRegistry(t, "")
	mr.addVersion(t, "denied-pkg", "1.0.0", &mockPkgVersion{
		Files: map[string]string{"package.json": `{"name":"denied-pkg","version":"1.0.0"}`},
	}, true)
	bridge.installer.Registry.Router.DefaultRegistry = &RegistryConfig{ID: "public", URL: mr.server.URL}
	_, err = bridge.Install(context.Background(), []PackageSpec{{Name: "denied-pkg"}}, InstallOptions{})
	if !errors.Is(err, ErrApprovalDenied) {
		t.Fatalf("denied-pkg err = %v, want ErrApprovalDenied", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("secret leaked in denied error: %v", err)
	}
	for _, msg := range receiptMsgs {
		if strings.Contains(msg, secret) {
			t.Fatalf("secret leaked in receipt: %q", msg)
		}
	}
}
