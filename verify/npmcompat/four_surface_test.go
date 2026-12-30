package npmcompat

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/fsbackend"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/npmpkg"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/mode"
)

// buildNoNodeSession wires a standalone pure-Go doro mode.Session with
// governed node:fs/promises, doro/edit, doro/grep, and nodestdlib — zero
// external node binary required.
func buildNoNodeSession(
	t *testing.T,
	workDir string,
	caps hostcap.HostCaps,
	loader mode.SourceLoader,
	legacyFSCompat bool,
) (*mode.Session, *hostcap.WindowState, *fsbackend.Backend, func()) {
	t.Helper()
	ctx := context.Background()

	built, err := hostcap.Build(ctx, caps, hostcap.ApplyOptions{
		WorkDir:        workDir,
		ConfineWorkDir: true,
		TrustMode:      true,
		CompatLegacyFS: legacyFSCompat,
		InitialEnv:     []string{"NO_COLOR=1", "TERM=xterm-256color"},
	}, loader)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}

	ws := built.WindowState
	fsBack := built.FSBackend
	if fsBack == nil {
		guard, gErr := pathguard.NewPathGuard([]string{workDir}, true, pathguard.PathGuardConfig{})
		if gErr != nil {
			_ = built.Close()
			t.Fatalf("NewPathGuard: %v", gErr)
		}
		fsBack, err = fsbackend.New(fsbackend.Config{
			FSAccess:    caps.FS,
			Guard:       guard,
			WindowState: ws,
		})
		if err != nil {
			_ = built.Close()
			t.Fatalf("fsbackend.New: %v", err)
		}
	}

	mOpts := built.ApplyModeOptions(mode.Options{
		ModuleLimits: mode.ModuleLimits{
			MaxModules:    1024,
			MaxDepth:      128,
			MaxTotalBytes: 64 << 20,
		},
	})

	sess, err := mode.New(mOpts)
	if err != nil {
		_ = built.Close()
		t.Fatalf("mode.New: %v", err)
	}

	if err := hostcap.BootstrapSession(ctx, sess, built.BootstrapScripts); err != nil {
		_ = sess.Close()
		_ = built.Close()
		t.Fatalf("BootstrapSession: %v", err)
	}

	cleanup := func() {
		_ = sess.Close()
		_ = built.Close()
		if built.WindowState == nil {
			_ = ws.CloseResources()
		}
	}
	return sess, ws, fsBack, cleanup
}

// TestAcceptance440_NoNodeMultiWindowEndToEnd verifies the complete #440
// acceptance contract with `node`/`node.exe` stripped from PATH:
//   - unmodified globby@14.1.0, zod@3.25.76, unified+remark-parse, csv-parse
//   - multi-window isolation (#41)
//   - cooperative cancel-and-reuse (#432)
//   - offline lockfile replay with zero network (#41/#437)
//   - permission denial under HostCaps=none (#434/#435)
//   - external-modification drift conflict protection (#435)
//   - Node-first migration & legacy rollback drill (#436)
func TestAcceptance440_NoNodeMultiWindowEndToEnd(t *testing.T) {
	// Strip node / node.exe completely from PATH for the entire acceptance suite!
	emptyPathDir := t.TempDir()
	t.Setenv("PATH", emptyPathDir)
	if found, err := exec.LookPath("node"); err == nil {
		t.Fatalf("expected node absent from stripped PATH, but found %q", found)
	}

	td := testdataPath(t)
	manifest, err := LoadManifest(td)
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}

	t.Run("real_unmodified_packages_without_node", func(t *testing.T) {
		ctx := context.Background()
		golden, err := LoadGolden(td)
		if err != nil {
			t.Fatalf("LoadGolden: %v", err)
		}
		wantCases := map[string]bool{
			"globby_14_async_gitignore": true,
			"zod_v3_esm":                true,
			"unified_remark_parse":      true,
			"csv_parse_stream":          true,
		}
		for _, tc := range BaselineCases() {
			if !wantCases[tc.ID] {
				continue
			}
			spec := manifest.Fixtures[tc.FixtureID]
			workDir := t.TempDir()
			nmDir := filepath.Join(workDir, "node_modules")
			if err := ExtractFixture(td, spec, nmDir); err != nil {
				t.Fatalf("%s extract: %v", tc.ID, err)
			}
			if err := SetupWorkspace(workDir, tc.SetupFiles); err != nil {
				t.Fatalf("%s setup: %v", tc.ID, err)
			}
			out, err := RunDoroCase(ctx, tc, workDir, nmDir)
			if err != nil {
				t.Fatalf("%s RunDoroCase: %v", tc.ID, err)
			}
			rec := golden.Cases[tc.ID]
			if out.Error != "" || out.Turn1JSON != rec.Turn1JSON || out.Turn2JSON != rec.Turn2JSON || out.InitCount != 1 {
				t.Fatalf("%s mismatch without node:\n  got:  %+v\n  want: %+v", tc.ID, out, rec)
			}
		}
	})

	t.Run("multi_window_isolation", func(t *testing.T) {
		ctx := context.Background()
		spec := manifest.Fixtures["zod-v3"]
		dirA := t.TempDir()
		dirB := t.TempDir()
		nmA := filepath.Join(dirA, "node_modules")
		nmB := filepath.Join(dirB, "node_modules")
		if err := ExtractFixture(td, spec, nmA); err != nil {
			t.Fatal(err)
		}
		if err := ExtractFixture(td, spec, nmB); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dirA, "marker.txt"), []byte("window-A"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dirB, "marker.txt"), []byte("window-B"), 0o644); err != nil {
			t.Fatal(err)
		}

		sessA, _, _, cleanA := buildNoNodeSession(t, dirA, hostcap.HostCaps{FS: hostcap.FSReadWrite}, newDirSourceLoader(nmA), false)
		defer cleanA()
		sessB, _, _, cleanB := buildNoNodeSession(t, dirB, hostcap.HostCaps{FS: hostcap.FSRead}, newDirSourceLoader(nmB), false)
		defer cleanB()

		resA, err := sessA.Submit(ctx, mode.Request{
			Code: `
				import fs from "node:fs/promises";
				import { z } from "zod";
				globalThis.sharedTag = "A-only";
				await fs.writeFile("a_out.txt", z.string().parse("written-by-A"), "utf8");
				return await fs.readFile("marker.txt", "utf8");
			`,
		})
		if err != nil || resA.Value != "window-A" {
			t.Fatalf("window A failed: res=%+v err=%v", resA, err)
		}

		resB, err := sessB.Submit(ctx, mode.Request{
			Code: `
				import fs from "node:fs/promises";
				let writeCode = "";
				try { await fs.writeFile("b_out.txt", "no", "utf8"); } catch (e) { writeCode = e.code; }
				return {
					marker: await fs.readFile("marker.txt", "utf8"),
					leakedGlobal: typeof globalThis.sharedTag,
					writeCode,
				};
			`,
		})
		if err != nil {
			t.Fatalf("window B failed: %v", err)
		}
		m := resB.Value.(map[string]any)
		if m["marker"] != "window-B" || m["leakedGlobal"] != "undefined" || m["writeCode"] != "EROFS" {
			t.Fatalf("multi-window isolation failed: %#v", m)
		}
	})

	t.Run("cancel_and_reuse_432", func(t *testing.T) {
		ctx := context.Background()
		spec := manifest.Fixtures["zod-v3"]
		dir := t.TempDir()
		nm := filepath.Join(dir, "node_modules")
		if err := ExtractFixture(td, spec, nm); err != nil {
			t.Fatal(err)
		}
		loader := newDirSourceLoader(nm)
		sess, _, _, clean := buildNoNodeSession(t, dir, hostcap.HostCaps{FS: hostcap.FSRead}, loader, false)
		defer clean()

		// Turn 1: static import + state setup
		r1, err := sess.Submit(ctx, mode.Request{
			Code: `
				import { z } from "zod";
				const userSchema = z.object({ id: z.number() });
				return userSchema.parse({ id: 7 }).id;
			`,
		})
		if err != nil || r1.Value != int64(7) {
			t.Fatalf("turn 1 failed: res=%+v err=%v", r1, err)
		}
		loadsAfterT1 := loader.PackageFileLoads("zod")

		// Turn 2: cooperatively cancel mid-sleep
		cancelCtx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
		defer cancel()
		r2, _ := sess.Submit(cancelCtx, mode.Request{
			Code: `await sleep(5000); return "unreachable";`,
		})
		if r2.Status == mode.StatusCompleted {
			t.Fatalf("expected turn 2 canceled/interrupted, got completed")
		}

		// Turn 3: same window survives and reuses cached static import binding!
		r3, err := sess.Submit(ctx, mode.Request{
			Code: `return userSchema.parse({ id: 99 }).id;`,
		})
		if err != nil || r3.Value != int64(99) {
			t.Fatalf("turn 3 reuse after cancel failed: res=%+v err=%v", r3, err)
		}
		if loader.PackageFileLoads("zod") != loadsAfterT1 {
			t.Fatalf("zod reloaded after cooperative cancel: before=%d after=%d", loadsAfterT1, loader.PackageFileLoads("zod"))
		}
	})

	t.Run("offline_lockfile_replay_41_437", func(t *testing.T) {
		ctx := context.Background()
		tgz := makeTestNPMPackageTarGz(t, map[string]string{
			"package/package.json": `{"name":"offline-esm-pkg","version":"1.0.0","type":"module","exports":{".":"./index.js"}}`,
			"package/index.js":     `export function greet(who) { return "hello," + who; }`,
		})
		sum := sha512.Sum512(tgz)
		sri := "sha512-" + base64.StdEncoding.EncodeToString(sum[:])

		var srvURL string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/offline-esm-pkg":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name":      "offline-esm-pkg",
					"dist-tags": map[string]string{"latest": "1.0.0"},
					"versions": map[string]any{
						"1.0.0": map[string]any{
							"name":    "offline-esm-pkg",
							"version": "1.0.0",
							"type":    "module",
							"exports": map[string]string{".": "./index.js"},
							"dist": map[string]any{
								"tarball":   srvURL + "/tarballs/offline-esm-pkg-1.0.0.tgz",
								"integrity": sri,
							},
						},
					},
				})
			case "/tarballs/offline-esm-pkg-1.0.0.tgz":
				w.Header().Set("Content-Type", "application/gzip")
				_, _ = w.Write(tgz)
			default:
				http.NotFound(w, r)
			}
		}))
		srvURL = srv.URL

		cacheDir := filepath.Join(t.TempDir(), "npm-cache")
		cache := npmpkg.NewCache(cacheDir, npmpkg.DefaultUnpackLimits())
		inst1 := &npmpkg.Installer{
			Registry: &npmpkg.RegistryClient{
				Router: &npmpkg.RegistryRouter{DefaultRegistry: &npmpkg.RegistryConfig{ID: "public", URL: srvURL}},
			},
			Cache: cache,
		}
		bridge1, err := npmpkg.NewBridge(npmpkg.BridgeOptions{Installer: inst1})
		if err != nil {
			t.Fatalf("NewBridge: %v", err)
		}

		// Install online once from local httptest server, capture lockfile, then shut down server!
		if _, err := bridge1.Install(ctx, []npmpkg.PackageSpec{{Name: "offline-esm-pkg", Range: "1.0.0"}}, npmpkg.InstallOptions{}); err != nil {
			t.Fatalf("bridge1.Install: %v", err)
		}
		lockBytes, err := npmpkg.MarshalLockfile(bridge1.Lockfile())
		if err != nil {
			t.Fatalf("MarshalCanonical: %v", err)
		}
		srv.Close() // ZERO network from here on!

		// Replay strictly offline in a brand-new window!
		parsedLock, err := npmpkg.ParseLockfile(lockBytes)
		if err != nil {
			t.Fatalf("ParseLockfile: %v", err)
		}
		inst2 := &npmpkg.Installer{Cache: cache} // nil Registry guarantees 0 network
		bridge2, err := npmpkg.NewBridge(npmpkg.BridgeOptions{Installer: inst2})
		if err != nil {
			t.Fatalf("NewBridge offline: %v", err)
		}
		if _, err := bridge2.SeedLockfile(ctx, parsedLock); err != nil {
			t.Fatalf("SeedLockfile offline replay: %v", err)
		}

		reg := mode.NewStaticRegistry(bridge2)
		if err := npmpkg.RegisterNPMModule(reg, bridge2); err != nil {
			t.Fatalf("RegisterNPMModule: %v", err)
		}
		sess, err := mode.New(mode.Options{Modules: reg})
		if err != nil {
			t.Fatalf("mode.New offline: %v", err)
		}
		defer sess.Close()

		res, err := sess.Submit(ctx, mode.Request{
			Code: `
				import { greet } from "offline-esm-pkg";
				const listed = await require("npm").list();
				return { msg: greet("doro-offline"), count: listed.packageCount };
			`,
		})
		if err != nil {
			t.Fatalf("offline replay import failed: %v", err)
		}
		m := res.Value.(map[string]any)
		if m["msg"] != "hello,doro-offline" || m["count"] != int64(1) {
			t.Fatalf("unexpected offline replay result: %#v", m)
		}
	})

	t.Run("permission_denied_under_hostcaps_none", func(t *testing.T) {
		ctx := context.Background()
		spec := manifest.Fixtures["globby-14"]
		dir := t.TempDir()
		nm := filepath.Join(dir, "node_modules")
		if err := ExtractFixture(td, spec, nm); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "secret.txt"), []byte("top-secret"), 0o644); err != nil {
			t.Fatal(err)
		}

		sess, _, _, clean := buildNoNodeSession(t, dir, hostcap.None(), newDirSourceLoader(nm), false)
		defer clean()

		res, err := sess.Submit(ctx, mode.Request{
			Code: `
				import cp from "node:child_process";
				let globErr = "";
				try { await import("globby"); } catch (e) { globErr = String(e.message || e); }
				let cpCode = "";
				try { cp.execFileSync("echo", ["nope"]); } catch (e) { cpCode = e.code || String(e.message || e); }
				return { globErr, cpCode };
			`,
		})
		if err != nil {
			t.Fatalf("permission test threw unexpectedly: %v", err)
		}
		m := res.Value.(map[string]any)
		if !strings.Contains(strings.ToLower(m["globErr"].(string)), "not mounted") && !strings.Contains(strings.ToLower(m["globErr"].(string)), "capability") && m["globErr"] != "EACCES" {
			t.Fatalf("expected capability denial from globby under HostCaps=none, got %#v", m["globErr"])
		}
		if m["cpCode"] != "ERR_DORO_CAPABILITY_DENIED" {
			t.Fatalf("expected ERR_DORO_CAPABILITY_DENIED from child_process under HostCaps=none, got %#v", m["cpCode"])
		}
	})

	t.Run("external_drift_protection_435", func(t *testing.T) {
		ctx := context.Background()
		dir := t.TempDir()
		targetFile := filepath.Join(dir, "app.txt")
		if err := os.WriteFile(targetFile, []byte("v1-original\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		sess, _, _, clean := buildNoNodeSession(t, dir, hostcap.HostCaps{FS: hostcap.FSReadWrite}, nil, false)
		defer clean()

		// Turn 1: agent reads file (recording implicit version in filediff.Tracker)
		r1, err := sess.Submit(ctx, mode.Request{
			Code: `
				import fs from "node:fs/promises";
				return await fs.readFile("app.txt", "utf8");
			`,
		})
		if err != nil || r1.Value != "v1-original\n" {
			t.Fatalf("read failed: res=%+v err=%v", r1, err)
		}

		// Simulate human user editing file externally on disk!
		if err := os.WriteFile(targetFile, []byte("v2-human-edit\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Turn 2: both node:fs/promises writeFile AND doro/edit must fail with ERR_DORO_CONFLICT!
		r2, err := sess.Submit(ctx, mode.Request{
			Code: `
				import fs from "node:fs/promises";
				import { edit } from "doro/edit";
				let writeCode = "";
				try { await fs.writeFile("app.txt", "stale-agent-write\n", "utf8"); } catch (e) { writeCode = e.code; }
				let editCode = "";
				try { await edit("app.txt", { target: "v1-original", replacement: "stale" }); } catch (e) { editCode = e.code; }
				return { writeCode, editCode };
			`,
		})
		if err != nil {
			t.Fatalf("turn 2 failed: %v", err)
		}
		m := r2.Value.(map[string]any)
		if m["writeCode"] != "ERR_DORO_CONFLICT" || m["editCode"] != "ERR_DORO_CONFLICT" {
			t.Fatalf("expected ERR_DORO_CONFLICT on external drift, got %#v", m)
		}
		onDisk, _ := os.ReadFile(targetFile)
		if string(onDisk) != "v2-human-edit\n" {
			t.Fatalf("human edit was clobbered! disk=%q", string(onDisk))
		}
	})

	t.Run("migration_and_rollback_drill_436", func(t *testing.T) {
		ctx := context.Background()
		dir := t.TempDir()
		filePath := filepath.Join(dir, "sample.txt")
		if err := os.WriteFile(filePath, []byte("alpha\nbeta\ngamma\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// A. Node-first path: node:fs/promises + doro/grep + doro/edit + Tracker diff/undo + loud collision guard
		sessNew, wsNew, _, cleanNew := buildNoNodeSession(t, dir, hostcap.HostCaps{FS: hostcap.FSReadWrite}, nil, false)
		defer cleanNew()

		resNew, err := sessNew.Submit(ctx, mode.Request{
			Code: `
				import fs from "node:fs";
				import fsp from "node:fs/promises";
				import { grep } from "doro/grep";
				import { edit } from "doro/edit";

				let collisionCode = "";
				try { fs.read("sample.txt"); } catch (e) { collisionCode = e.code; }
				const hits = await grep("beta");
				await edit("sample.txt", { target: "beta", replacement: "BETA" });
				const after = await fsp.readFile("sample.txt", "utf8");
				return { collisionCode, matchCount: hits.matches.length, after };
			`,
		})
		if err != nil {
			t.Fatalf("Node-first drill failed: %v", err)
		}
		mn := resNew.Value.(map[string]any)
		if mn["collisionCode"] != "ERR_INVALID_ARG_TYPE" || mn["matchCount"] != int64(1) || mn["after"] != "alpha\nBETA\ngamma\n" {
			t.Fatalf("Node-first drill mismatch: %#v", mn)
		}
		// Verify session.diff() / session.undo() tracker state and undo cleanly back to original!
		diffRes, ok := wsNew.Tracker().GetDiff(filePath)
		if !ok || !strings.Contains(diffRes.Unified, "+BETA") {
			t.Fatalf("Tracker.GetDiff missing expected patch: ok=%v diff=%+v", ok, diffRes)
		}
		if _, err := wsNew.Tracker().Undo(ctx, filePath); err != nil {
			t.Fatalf("Tracker.Undo failed: %v", err)
		}
		reverted, _ := os.ReadFile(filePath)
		if string(reverted) != "alpha\nbeta\ngamma\n" {
			t.Fatalf("undo did not restore original content: %q", string(reverted))
		}

		// B. Legacy rollback path (--compat-legacy-fs): legacy global fs.read / fs.edit / fs.diff works cleanly!
		sessLegacy, _, _, cleanLegacy := buildNoNodeSession(t, dir, hostcap.HostCaps{FS: hostcap.FSReadWrite}, nil, true)
		defer cleanLegacy()

		resLegacy, err := sessLegacy.Submit(ctx, mode.Request{
			Code: `
				const before = await fs.read("sample.txt");
				await fs.edit("sample.txt", { edits: [{ target: "gamma", replacement: "GAMMA" }] });
				const diffOut = await fs.diff("sample.txt");
				return {
					beforeOk: before.content.includes("gamma"),
					diffHasGamma: String(diffOut.unified || diffOut.diff || "").includes("+GAMMA"),
				};
			`,
		})
		if err != nil {
			t.Fatalf("Legacy rollback drill failed: %v", err)
		}
		ml := resLegacy.Value.(map[string]any)
		if ml["beforeOk"] != true || ml["diffHasGamma"] != true {
			t.Fatalf("Legacy rollback drill mismatch: %#v", ml)
		}
	})
}

func makeTestNPMPackageTarGz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		hdr := &tar.Header{
			Name:     name,
			Mode:     0o644,
			Size:     int64(len(body)),
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
