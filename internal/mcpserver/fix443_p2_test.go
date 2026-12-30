package mcpserver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/npmpkg"
	"github.com/klarkxy/doro/mode"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func newTestEmptyNPMBridge(t *testing.T) *npmpkg.Bridge {
	t.Helper()
	b, err := npmpkg.NewBridge(npmpkg.BridgeOptions{
		Installer: &npmpkg.Installer{
			Cache: npmpkg.NewCache(filepath.Join(t.TempDir(), "npm-cache"), npmpkg.DefaultUnpackLimits()),
		},
	})
	if err != nil {
		t.Fatalf("npmpkg.NewBridge: %v", err)
	}
	return b
}

func TestFix443P2_ArchiveBoundaryNPMAndCompatValidation(t *testing.T) {
	// 580d19ddbc33: Explicit ArchiveBoundary must reject stale NPMBoundaryDigest,
	// missing native:npm, mismatched compat:legacy-fs, and persistent NPMBridgeFactory
	// without stable npm identity.
	factory := func(_ context.Context, _ host.VMSpec) (*npmpkg.Bridge, *mode.PackageContext, error) {
		return newTestEmptyNPMBridge(t), nil, nil
	}
	archiveDir := t.TempDir()

	cfgA := Config{
		TrustMode:         true,
		ArchiveDir:        archiveDir,
		NPMBridgeFactory:  factory,
		NPMBoundaryDigest: "digest-a",
	}
	scopeA := cfgA.ResolveArchiveScope()

	// Swapping digest to digest-b while reusing digest-a boundary must be rejected.
	cfgB := cfgA
	cfgB.NPMBoundaryDigest = "digest-b"
	cfgB.ArchiveBoundary = &scopeA.Boundary
	if _, err := New(cfgB); err == nil || !strings.Contains(err.Error(), "npm digest") {
		t.Fatalf("expected explicit boundary rejection on stale NPMBoundaryDigest, got err=%v", err)
	}

	// Toggling CompatLegacyFS while reusing non-legacy boundary must be rejected.
	cfgLegacy := cfgA
	cfgLegacy.CompatLegacyFS = true
	cfgLegacy.ArchiveBoundary = &scopeA.Boundary
	if _, err := New(cfgLegacy); err == nil || !strings.Contains(err.Error(), "compat:legacy-fs") {
		t.Fatalf("expected explicit boundary rejection on CompatLegacyFS mismatch, got err=%v", err)
	}

	// Persistent archiving with NPMBridgeFactory and no NPMBoundaryDigest / npm:* tag must be rejected.
	if _, err := New(Config{
		TrustMode:        true,
		ArchiveDir:       archiveDir,
		NPMBridgeFactory: factory,
	}); err == nil || !strings.Contains(err.Error(), "NPMBoundaryDigest") {
		t.Fatalf("expected rejection for persistent NPMBridgeFactory without digest, got err=%v", err)
	}

	// 293d7c85eebe: Direct NPMBridge ResolveArchiveScope must match New(cfg)
	// so passing derived boundary back into New succeeds cleanly.
	directBridge := newTestEmptyNPMBridge(t)
	cfgDirect := Config{
		TrustMode:         true,
		DisableArchive:    true,
		NPMBridge:         directBridge,
		NPMBoundaryDigest: "digest-direct",
	}
	scopeDirect := cfgDirect.ResolveArchiveScope()
	cfgDirect.ArchiveBoundary = &scopeDirect.Boundary
	srvDirect, err := New(cfgDirect)
	if err != nil {
		t.Fatalf("New(cfgDirect) rejected its own ResolveArchiveScope boundary: %v", err)
	}
	_ = srvDirect.Close()

	// 04d650cff965: Prebuilt hostcap.Build registries with CompatLegacyFS=false vs true
	// must derive distinct archive namespaces even when Config.CompatLegacyFS is false.
	ws := t.TempDir()
	builtDefault, err := hostcap.Build(context.Background(), hostcap.FullLocal(), hostcap.ApplyOptions{
		WorkDir:        ws,
		ConfineWorkDir: true,
		TrustMode:      true,
		CompatLegacyFS: false,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer builtDefault.Close()
	builtLegacy, err := hostcap.Build(context.Background(), hostcap.FullLocal(), hostcap.ApplyOptions{
		WorkDir:        ws,
		ConfineWorkDir: true,
		TrustMode:      true,
		CompatLegacyFS: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer builtLegacy.Close()

	sDefault := (Config{TrustMode: true, Modules: builtDefault.Registry}).ResolveArchiveScope()
	sLegacy := (Config{TrustMode: true, Modules: builtLegacy.Registry}).ResolveArchiveScope()
	if sDefault.PhysicalNamespace == sLegacy.PhysicalNamespace {
		t.Fatalf("default and CompatLegacyFS prebuilt registries shared archive namespace %q", sDefault.PhysicalNamespace)
	}
	// Explicit Config.CompatLegacyFS=true contradicting non-legacy registry must fail.
	if _, err := New(Config{
		TrustMode:      true,
		DisableArchive: true,
		Modules:        builtDefault.Registry,
		CompatLegacyFS: true,
	}); err == nil {
		t.Fatal("expected error when Config.CompatLegacyFS=true contradicts non-legacy Modules registry")
	}
}

func TestFix443P2_PrebuiltModulesWithDirectNPMBridgeAndFactoryBootstrapsAndReadOnly(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "hello.txt"), []byte("hi\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// e7c8b201b2cd: Prebuilt hostcap Modules + direct NPMBridge mounts both hostcap FS and require("npm").
	built, err := hostcap.Build(context.Background(), hostcap.FullLocal(), hostcap.ApplyOptions{
		WorkDir:        ws,
		ConfineWorkDir: true,
		TrustMode:      true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer built.Close()

	srvDirect, err := New(Config{
		TrustMode:      true,
		DisableArchive: true,
		HostCaps:       hostcap.FullLocal(),
		Modules:        built.Registry,
		NPMBridge:      newTestEmptyNPMBridge(t),
		WorkDirs:       []string{ws},
		ConfineWorkDir: true,
	})
	if err != nil {
		t.Fatalf("New(Modules + NPMBridge): %v", err)
	}
	defer srvDirect.Close()

	_, outDirect, err := srvDirect.handleRunCode(context.Background(), nil, RunCodeInput{
		Session: "direct-npm",
		Code: `
			const npm = require("npm");
			const fsp = require("node:fs/promises");
			const text = await fsp.readFile("hello.txt", "utf8");
			({ hasInstall: typeof npm.install === "function", text, procType: typeof process, dollarType: typeof $ });
		`,
	})
	if err != nil || outDirect.Status != "completed" {
		t.Fatalf("direct Modules+NPMBridge run_code failed: out=%+v err=%v", outDirect, err)
	}
	mDirect, _ := outDirect.Result.(map[string]any)
	if mDirect["hasInstall"] != true || mDirect["text"] != "hi\n" || mDirect["procType"] != "object" || mDirect["dollarType"] != "function" {
		t.Fatalf("unexpected direct Modules+NPMBridge result: %#v", mDirect)
	}

	// bc7e041141e1: NPMBridgeFactory + omitted BootstrapScripts still auto-bootstraps `process` and `$`.
	srvFactoryBoot, err := New(Config{
		TrustMode:      true,
		DisableArchive: true,
		HostCaps:       hostcap.FullLocal(),
		Modules:        built.Registry,
		WorkDirs:       []string{ws},
		ConfineWorkDir: true,
		NPMBridgeFactory: func(_ context.Context, _ host.VMSpec) (*npmpkg.Bridge, *mode.PackageContext, error) {
			return newTestEmptyNPMBridge(t), nil, nil
		},
	})
	if err != nil {
		t.Fatalf("New(NPMBridgeFactory auto-bootstrap): %v", err)
	}
	defer srvFactoryBoot.Close()

	_, outBoot, err := srvFactoryBoot.handleRunCode(context.Background(), nil, RunCodeInput{
		Code: `({ procType: typeof process, dollarType: typeof $ })`,
	})
	if err != nil || outBoot.Status != "completed" {
		t.Fatalf("ephemeral NPMBridgeFactory auto-bootstrap failed: out=%+v err=%v", outBoot, err)
	}
	mBoot, _ := outBoot.Result.(map[string]any)
	if mBoot["procType"] != "object" || mBoot["dollarType"] != "function" {
		t.Fatalf("missing auto-bootstrapped globals with NPMBridgeFactory: %#v", mBoot)
	}

	// 8f14d05bdb9a: ModuleFactory returning ReadOnly registry + NPMBridgeFactory must report ["fs:read"]
	// and strictly hide session.undo.
	srvRO, err := New(Config{
		TrustMode:      true,
		DisableArchive: true,
		HostCaps:       hostcap.FullLocal(),
		WorkDirs:       []string{ws},
		ConfineWorkDir: true,
		ModuleFactory: func(ctx context.Context, _ host.VMSpec) (mode.ModuleRegistry, func() error, error) {
			ro, bErr := hostcap.Build(ctx, hostcap.ReadOnly(), hostcap.ApplyOptions{
				WorkDir:        ws,
				ConfineWorkDir: true,
			}, nil)
			if bErr != nil {
				return nil, nil, bErr
			}
			return ro.Registry, ro.Close, nil
		},
		NPMBridgeFactory: func(_ context.Context, _ host.VMSpec) (*npmpkg.Bridge, *mode.PackageContext, error) {
			return newTestEmptyNPMBridge(t), nil, nil
		},
	})
	if err != nil {
		t.Fatalf("New(RO ModuleFactory + NPMBridgeFactory): %v", err)
	}
	defer srvRO.Close()

	_, outRO, err := srvRO.handleRunCode(context.Background(), nil, RunCodeInput{
		Session: "ro-with-npm",
		Code:    `const st = await session.status(); ({ caps: st.host_caps, undoType: typeof session.undo });`,
	})
	if err != nil || outRO.Status != "completed" {
		t.Fatalf("RO+NPM run_code failed: out=%+v err=%v", outRO, err)
	}
	mRO, _ := outRO.Result.(map[string]any)
	capsSlice, _ := mRO["caps"].([]any)
	if len(capsSlice) != 1 || capsSlice[0] != "fs:read" || mRO["undoType"] != "undefined" {
		t.Fatalf("RO ModuleFactory + NPMBridgeFactory leaked write cap or session.undo: %#v", mRO)
	}
}

func TestFix443P2_StartupSummaryIncludesNPMAndLockedPackagesAndModulesDirReload(t *testing.T) {
	// cbcc7f76b993: Startup instructions & run_code description include `npm` and locked root
	// packages from NPMPackageContext even when --cap none + NPMBridgeFactory is used.
	pkgCtx := &mode.PackageContext{
		RootDependencies: map[string]string{
			"app-a": "/pkg/npm/app-a@1.0.0-abc12345",
		},
		Packages: map[string]*mode.PackageInstance{
			"/pkg/npm/app-a@1.0.0-abc12345": {
				Root:    "/pkg/npm/app-a@1.0.0-abc12345",
				Name:    "app-a",
				Version: "1.0.0",
			},
		},
	}
	srvSummary, err := New(Config{
		TrustMode:         true,
		DisableArchive:    true,
		NPMPackageContext: pkgCtx,
		NPMBridgeFactory: func(_ context.Context, _ host.VMSpec) (*npmpkg.Bridge, *mode.PackageContext, error) {
			return newTestEmptyNPMBridge(t), pkgCtx, nil
		},
	})
	if err != nil {
		t.Fatalf("New(startup summary): %v", err)
	}
	cs, _, stop := connectTestClient(t, srvSummary)
	defer stop()

	toolsRes, err := cs.ListTools(t.Context(), &mcp.ListToolsParams{})
	if err != nil || len(toolsRes.Tools) == 0 {
		t.Fatalf("ListTools: %v (%+v)", err, toolsRes)
	}
	desc := toolsRes.Tools[0].Description
	if !strings.Contains(desc, "npm") || !strings.Contains(desc, "app-a") {
		t.Fatalf("run_code startup description missing npm or locked package app-a:\n%s", desc)
	}

	// 89e809d8d584: ModulesDir + direct NPMBridge preserves local module origin for require.reload().
	modDir := t.TempDir()
	modFile := filepath.Join(modDir, "analyzer.js")
	if err := os.WriteFile(modFile, []byte(`module.exports = { ver: 1 };`), 0o600); err != nil {
		t.Fatal(err)
	}
	srvReload, err := New(Config{
		TrustMode:      true,
		DisableArchive: true,
		ModulesDir:     modDir,
		NPMBridge:      newTestEmptyNPMBridge(t),
	})
	if err != nil {
		t.Fatalf("New(ModulesDir + NPMBridge): %v", err)
	}
	defer srvReload.Close()

	_, out1, err := srvReload.handleRunCode(context.Background(), nil, RunCodeInput{
		Session: "reload-test",
		Code:    `require("analyzer").ver`,
	})
	if err != nil || out1.Status != "completed" || fmt.Sprint(out1.Result) != "1" {
		t.Fatalf("initial require(analyzer) = (%+v, %v)", out1, err)
	}
	if err := os.WriteFile(modFile, []byte(`module.exports = { ver: 2 };`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, out2, err := srvReload.handleRunCode(context.Background(), nil, RunCodeInput{
		Session: "reload-test",
		Code:    `require.reload("analyzer").ver`,
	})
	if err != nil || out2.Status != "completed" || fmt.Sprint(out2.Result) != "2" {
		t.Fatalf("require.reload(analyzer) with ModulesDir+NPMBridge failed: (%+v, %v)", out2, err)
	}
}
