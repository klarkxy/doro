package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/npmpkg"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/mode"
)

// Regression tests for PR #443 Round-2 P2 warnings in internal/cli:
// - 06d740b17cf0: explicit empty "auto_fetch": "" in high-priority config disables lower-priority auto_fetch
// - 6f8e5df9f09c: concurrent/policy-denied npm receipt handles keyed by (col, action, pkg) never misattribute
// - 877a70ef0566: local --modules-dir root package blocks nested /node_modules/<pkg>/node_modules/<dep> fallback to npm
// - a1f543f7f833: CLI/ACP discovery card honors eff.MaxSummaryBytes
// - e3c16301d29b: --show-config reports trust_required=true for online npm windows
func TestMargo443R2P2_CLIWarnings(t *testing.T) {
	// 1. 06d740b17cf0: explicit "auto_fetch": "" overrides lower-priority "allowed".
	t.Run("06d740b17cf0_explicit_empty_auto_fetch_overrides", func(t *testing.T) {
		low, err := parseNPMUserConfigJSON(json.RawMessage(`{"auto_fetch":"allowed"}`), "low.json", t.TempDir())
		if err != nil {
			t.Fatalf("parse low: %v", err)
		}
		high, err := parseNPMUserConfigJSON(json.RawMessage(`{"auto_fetch":""}`), "high.json", t.TempDir())
		if err != nil {
			t.Fatalf("parse high: %v", err)
		}
		if !high.AutoFetchSet {
			t.Fatalf("expected explicit empty auto_fetch to set AutoFetchSet=true")
		}
		merged := overlayNPMConfig(low, high)
		policy, _, err := ParseAutoFetchPolicy(merged.AutoFetch)
		if err != nil || policy != npmpkg.AutoFetchDisabled {
			t.Fatalf("merged auto_fetch = (%q, policy=%v, err=%v), want disabled", merged.AutoFetch, policy, err)
		}
	})

	// 2. 6f8e5df9f09c: denied npm.install without started event never pops another package's handle.
	t.Run("6f8e5df9f09c_receipt_handles_keyed_per_package", func(t *testing.T) {
		raw, sri := buildCLITestTarball(t, map[string]string{
			"package.json": `{"name":"ok-pkg","version":"1.0.0"}`,
			"index.js":     `module.exports = 1;`,
		})
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/ok-pkg":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"name":"ok-pkg","dist-tags":{"latest":"1.0.0"},"versions":{"1.0.0":{"name":"ok-pkg","version":"1.0.0","dist":{"tarball":"` + srv.URL + `/ok-pkg.tgz","integrity":"` + sri + `"}}}}`))
			case "/ok-pkg.tgz":
				_, _ = w.Write(raw)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		bridge, _, err := BuildNPMBridge(context.Background(), NPMConfig{
			Configured:   true,
			CacheDir:     filepath.Join(t.TempDir(), "cache"),
			RegistryURL:  srv.URL,
			DenyPackages: []string{"blocked-pkg"},
		}, NPMBridgeBuildOptions{Getenv: func(string) string { return "" }})
		if err != nil {
			t.Fatalf("BuildNPMBridge: %v", err)
		}

		col := receipts.NewCollector(receipts.Options{})
		ctx := receipts.WithCollector(context.Background(), col)
		if _, err := bridge.Install(ctx, []npmpkg.PackageSpec{{Name: "ok-pkg"}}, npmpkg.InstallOptions{}); err != nil {
			t.Fatalf("Install ok-pkg: %v", err)
		}
		if _, err := bridge.Install(ctx, []npmpkg.PackageSpec{{Name: "blocked-pkg"}}, npmpkg.InstallOptions{}); !errors.Is(err, npmpkg.ErrApprovalDenied) {
			t.Fatalf("Install blocked-pkg err = %v, want ErrApprovalDenied", err)
		}
		sum := col.Finalize(false)
		var sawOKCompleted, sawBlockedDenied bool
		for _, it := range sum.Items {
			if it.Target == "ok-pkg" && it.Status == receipts.StatusCompleted {
				sawOKCompleted = true
			}
			if it.Target == "blocked-pkg" && it.Status == receipts.StatusDenied {
				sawBlockedDenied = true
			}
		}
		if !sawOKCompleted || !sawBlockedDenied {
			t.Fatalf("unexpected receipts: %+v", sum.Items)
		}
	})

	// 3. 877a70ef0566: local root package must NOT resolve nested /node_modules/parent/node_modules/child via npm bridge.
	t.Run("877a70ef0566_local_root_blocks_nested_npm_fallback", func(t *testing.T) {
		childRaw, childSRI := buildCLITestTarball(t, map[string]string{
			"package.json": `{"name":"child","version":"1.0.0"}`,
			"index.js":     `module.exports = "from-npm-child";`,
		})
		parentRaw, parentSRI := buildCLITestTarball(t, map[string]string{
			"package.json": `{"name":"parent","version":"1.0.0","dependencies":{"child":"1.0.0"}}`,
			"index.js":     `module.exports = "from-npm-parent";`,
		})
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/parent":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"name":"parent","dist-tags":{"latest":"1.0.0"},"versions":{"1.0.0":{"name":"parent","version":"1.0.0","dependencies":{"child":"1.0.0"},"dist":{"tarball":"` + srv.URL + `/parent.tgz","integrity":"` + parentSRI + `"}}}}`))
			case "/child":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"name":"child","dist-tags":{"latest":"1.0.0"},"versions":{"1.0.0":{"name":"child","version":"1.0.0","dist":{"tarball":"` + srv.URL + `/child.tgz","integrity":"` + childSRI + `"}}}}`))
			case "/parent.tgz":
				_, _ = w.Write(parentRaw)
			case "/child.tgz":
				_, _ = w.Write(childRaw)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		bridge, _, err := BuildNPMBridge(context.Background(), NPMConfig{
			Configured:  true,
			CacheDir:    filepath.Join(t.TempDir(), "cache"),
			RegistryURL: srv.URL,
		}, NPMBridgeBuildOptions{Getenv: func(string) string { return "" }})
		if err != nil {
			t.Fatalf("BuildNPMBridge: %v", err)
		}
		if _, err := bridge.Install(context.Background(), []npmpkg.PackageSpec{{Name: "parent"}}, npmpkg.InstallOptions{}); err != nil {
			t.Fatalf("Install parent: %v", err)
		}

		local := &staticTestLoader{files: map[string]string{
			"/node_modules/parent/package.json": `{"name":"parent","version":"0.0.1-local"}`,
			"/node_modules/parent/index.js":     `module.exports = "from-local-parent";`,
		}}
		comp := ComposeSourceLoader(local, bridge)
		if _, err := comp.Load("/node_modules/parent/node_modules/child/index.js"); !errors.Is(err, mode.ErrModuleNotFound) {
			t.Fatalf("nested probe under local-owned parent = %v, want mode.ErrModuleNotFound", err)
		}
	})

	// 4. a1f543f7f833: CLI/ACP discovery card honors eff.MaxSummaryBytes.
	t.Run("a1f543f7f833_discovery_card_honors_max_summary_bytes", func(t *testing.T) {
		eff := EffectiveConfig{
			Mode:            ModeREPL,
			WorkDir:         t.TempDir(),
			ConfineWorkDir:  true,
			MaxSummaryBytes: 128,
		}
		card := buildDiscoveryCardForEffectiveConfig(eff, hostcap.FullLocal(), nil, nil, false)
		if len(card) > 128 {
			t.Fatalf("discovery card exceeded MaxSummaryBytes=128: len=%d card=%q", len(card), card)
		}
	})

	// 5. e3c16301d29b: --show-config reports TrustRequired=true for online npm windows.
	t.Run("e3c16301d29b_show_config_trust_required_for_online_npm", func(t *testing.T) {
		app := NewApp("test", strings.NewReader(""), &strings.Builder{}, &strings.Builder{})
		app.WorkDir = t.TempDir()
		app.Getenv = func(string) string { return "" }
		effOnline := app.assembleEffectiveConfig(ModeRun, CommonFlags{
			NPM: NPMConfig{Configured: true, RegistryURL: "https://registry.npmjs.org"},
		}, hostcap.HostCaps{}, nil)
		if !effOnline.TrustModeRequired {
			t.Fatalf("expected TrustModeRequired=true for online npm window, got %+v", effOnline)
		}
		effOffline := app.assembleEffectiveConfig(ModeRun, CommonFlags{
			NPM: NPMConfig{Configured: true, Offline: true, OfflineSet: true},
		}, hostcap.HostCaps{}, nil)
		if effOffline.TrustModeRequired {
			t.Fatalf("expected TrustModeRequired=false for offline zero-cap npm window, got %+v", effOffline)
		}
	})

	// 6. cbcc7f76b993: PackageContextFromLockfile parses pinned lockfile roots for MCP startup summary.
	t.Run("cbcc7f76b993_lockfile_package_context_for_mcp_startup", func(t *testing.T) {
		sri := npmpkg.ComputeSRI512([]byte("demo"))
		id := npmpkg.CanonicalInstanceID("default", "demo-lib", "1.2.3", sri, "")
		vroot := npmpkg.CanonicalVirtualRoot("default", "demo-lib", "1.2.3", sri)
		lf := npmpkg.NewLockfile()
		lf.Roots["demo-lib"] = id
		lf.Packages[id] = npmpkg.LockedPackage{
			InstanceID:  id,
			RegistryID:  "default",
			CacheDomain: "pub_default",
			Name:        "demo-lib",
			Version:     "1.2.3",
			Integrity:   sri,
			VirtualRoot: vroot,
		}
		raw, err := npmpkg.MarshalLockfile(lf)
		if err != nil {
			t.Fatal(err)
		}
		lfPath := filepath.Join(t.TempDir(), "doro-lock.json")
		if err := os.WriteFile(lfPath, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		parsed, err := npmpkg.ParseLockfile(raw)
		if err != nil {
			t.Fatal(err)
		}
		pctx := BridgePackageContext(parsed)
		if pctx == nil || pctx.RootDependencies["demo-lib"] != vroot {
			t.Fatalf("BridgePackageContext missing demo-lib root: %+v", pctx)
		}
	})
}

type staticTestLoader struct {
	files map[string]string
}

func (s *staticTestLoader) Load(p string) ([]byte, error) {
	if v, ok := s.files[p]; ok {
		return []byte(v), nil
	}
	return nil, mode.ErrModuleNotFound
}
