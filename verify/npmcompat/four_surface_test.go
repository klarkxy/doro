package npmcompat

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/klarkxy/doro/internal/cli"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/fsbackend"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/npmpkg"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/window"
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
		loadsAfterT1 := loader.SnapshotPackageFiles("zod")

		// Turn 2: cooperatively soft-interrupt mid-sleep using a turn timeout
		// (cannot pre-expire before Submit starts) and assert execution truly
		// entered JS before timing out cleanly without closing the session.
		r2, err2 := sess.Submit(ctx, mode.Request{
			Code:    `globalThis.turn2Entered = true; await sleep(5000); return "unreachable";`,
			Timeout: 120 * time.Millisecond,
		})
		if !errors.Is(err2, mode.ErrTimeout) {
			t.Fatalf("expected turn 2 mode.ErrTimeout, got err=%v res=%+v", err2, r2)
		}
		if r2.Status != mode.StatusTimeout || !r2.StatePartial || r2.SessionClosed {
			t.Fatalf("expected mid-execution soft-interrupt (StatusTimeout, StatePartial=true, SessionClosed=false), got %+v", r2)
		}

		// Turn 3: same window survives, confirms Turn 2 actually ran before timeout,
		// and reuses cached static import binding without reloading zod!
		r3, err := sess.Submit(ctx, mode.Request{
			Code: `return { entered: globalThis.turn2Entered === true, id: userSchema.parse({ id: 99 }).id };`,
		})
		if err != nil {
			t.Fatalf("turn 3 reuse after cancel failed: res=%+v err=%v", r3, err)
		}
		m3, ok := r3.Value.(map[string]any)
		if !ok || m3["entered"] != true || m3["id"] != int64(99) {
			t.Fatalf("turn 3 mismatch after soft-interrupt: %#v", r3.Value)
		}
		if loadsAfterT3 := loader.SnapshotPackageFiles("zod"); !maps.Equal(loadsAfterT3, loadsAfterT1) {
			t.Fatalf("zod reloaded after cooperative cancel: before=%v after=%v", loadsAfterT1, loadsAfterT3)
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

		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
								"tarball":   "http://" + r.Host + "/tarballs/offline-esm-pkg-1.0.0.tgz",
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
		srv.Start()
		defer srv.Close()
		srvURL := srv.URL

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
		if realDir, err := filepath.EvalSymlinks(dir); err == nil {
			dir = realDir
		}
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

	t.Run("production_four_surface_wiring_without_node", func(t *testing.T) {
		tgz := makeTestNPMPackageTarGz(t, map[string]string{
			"package/package.json": `{"name":"surface-pkg","version":"1.0.0","type":"module","exports":{".":"./index.js"}}`,
			"package/index.js":     `export function greet(surface) { return "hello," + surface; }`,
		})
		sum := sha512.Sum512(tgz)
		sri := "sha512-" + base64.StdEncoding.EncodeToString(sum[:])

		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/surface-pkg":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name":      "surface-pkg",
					"dist-tags": map[string]string{"latest": "1.0.0"},
					"versions": map[string]any{
						"1.0.0": map[string]any{
							"name":    "surface-pkg",
							"version": "1.0.0",
							"type":    "module",
							"exports": map[string]string{".": "./index.js"},
							"dist": map[string]any{
								"tarball":   "http://" + r.Host + "/tarballs/surface-pkg-1.0.0.tgz",
								"integrity": sri,
							},
						},
					},
				})
			case "/tarballs/surface-pkg-1.0.0.tgz":
				w.Header().Set("Content-Type", "application/gzip")
				_, _ = w.Write(tgz)
			default:
				http.NotFound(w, r)
			}
		}))
		srv.Start()
		defer srv.Close()
		srvURL := srv.URL

		isolatedEnv := func(key string) string {
			if key == "PATH" {
				return emptyPathDir
			}
			return ""
		}

		cacheDir := filepath.Join(t.TempDir(), "shared-npm-cache")

		// Surface 1: production CLI `doro run` (online install -> dynamic import -> node:fs/promises).
		runDir := t.TempDir()
		runScript := filepath.Join(runDir, "task.js")
		if err := os.WriteFile(runScript, []byte(`
			const npm = require("npm");
			const fsp = require("node:fs/promises");
			await npm.install("surface-pkg@1.0.0");
			const { greet } = await import("surface-pkg");
			const msg = greet("cli-run");
			await fsp.writeFile("run_out.txt", msg, "utf8");
			console.log(msg);
		`), 0o644); err != nil {
			t.Fatal(err)
		}
		var runOut, runErr bytes.Buffer
		appRun := cli.NewApp("v0.1.0-test", nil, &runOut, &runErr)
		appRun.Getenv = isolatedEnv
		if code := appRun.Run([]string{
			"run", "--cap", "fs", "--workdir", runDir, "--confine-workdir",
			"--npm-registry", srvURL, "--npm-cache-dir", cacheDir,
			runScript,
		}); code != 0 {
			t.Fatalf("doro run failed: exit=%d stdout=%q stderr=%q", code, runOut.String(), runErr.String())
		}
		if !strings.Contains(runOut.String(), "hello,cli-run") {
			t.Fatalf("doro run stdout missing greeting: %q", runOut.String())
		}
		if got, err := os.ReadFile(filepath.Join(runDir, "run_out.txt")); err != nil || string(got) != "hello,cli-run" {
			t.Fatalf("doro run disk output mismatch: got=%q err=%v", string(got), err)
		}

		// Surface 2: production MCP `doro mcp` subprocess over real OS stdin/stdout pipes + official MCP SDK client
		// (exercises real cli.App.Run("mcp", ...) -> runMCP -> NPMBridgeFactory -> mcpserver -> session.diff/undo).
		mcpDir := t.TempDir()
		mcpSample := filepath.Join(mcpDir, "sample.txt")
		if err := os.WriteFile(mcpSample, []byte("alpha\nbeta\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		mcpLockOut := filepath.Join(mcpDir, "exported-lock.json")
		selfExe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		mcpArgsJSON, _ := json.Marshal([]string{
			"mcp", "--cap", "fs", "--workdir", mcpDir, "--confine-workdir",
			"--npm-registry", srvURL, "--npm-cache-dir", cacheDir,
		})
		mcpCtx, mcpCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer mcpCancel()
		mcpCmd := exec.CommandContext(mcpCtx, selfExe, "-test.run=^TestHelperDoroMCPSubprocess$")
		mcpCmd.Env = []string{
			"PATH=" + emptyPathDir,
			"DORO_ACCEPT440_MCP_ARGS=" + string(mcpArgsJSON),
			"SYSTEMROOT=" + os.Getenv("SYSTEMROOT"),
			"TMP=" + t.TempDir(),
			"TEMP=" + t.TempDir(),
		}
		mcpStdin, err := mcpCmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		mcpStdout, err := mcpCmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		var mcpErr bytes.Buffer
		mcpCmd.Stderr = &mcpErr
		if err := mcpCmd.Start(); err != nil {
			t.Fatalf("start doro mcp subprocess: %v", err)
		}

		mcpClient := mcp.NewClient(&mcp.Implementation{Name: "accept-test", Version: "1.0"}, nil)
		mcpCS, err := mcpClient.Connect(mcpCtx, &mcp.IOTransport{Reader: mcpStdout, Writer: mcpStdin}, nil)
		if err != nil {
			_ = mcpCmd.Process.Kill()
			_ = mcpCmd.Wait()
			t.Fatalf("doro mcp client.Connect: %v (stderr=%q)", err, mcpErr.String())
		}
		res1, err := mcpCS.CallTool(mcpCtx, &mcp.CallToolParams{
			Name: "run_code",
			Arguments: map[string]any{
				"session": "mcp-win",
				"code": `
					const npm = require("npm");
					const { edit } = require("doro/edit");
					const fsp = require("node:fs/promises");
					await npm.install("surface-pkg@1.0.0");
					const { greet } = await import("surface-pkg");
					const lockJSON = JSON.stringify(await npm.lock());
					await fsp.writeFile("exported-lock.json", lockJSON, "utf8");
					await edit("sample.txt", { target: "beta", replacement: "BETA" });
					const d = await session.diff("sample.txt");
					return greet("mcp") + ":patch=" + String(d.unified || d).includes("+BETA");
				`,
			},
		})
		if err != nil || res1.IsError {
			_ = mcpCS.Close()
			_ = mcpCmd.Wait()
			t.Fatalf("doro mcp turn 1 failed: res=%+v err=%v stderr=%q", res1, err, mcpErr.String())
		}
		res1Raw, _ := json.Marshal(res1)
		if !strings.Contains(string(res1Raw), "hello,mcp:patch=true") {
			_ = mcpCS.Close()
			_ = mcpCmd.Wait()
			t.Fatalf("doro mcp turn 1 output mismatch: %s", string(res1Raw))
		}
		res2, err := mcpCS.CallTool(mcpCtx, &mcp.CallToolParams{
			Name: "run_code",
			Arguments: map[string]any{
				"session": "mcp-win",
				"code":    `await session.undo("sample.txt"); return "undone";`,
			},
		})
		if err != nil || res2.IsError {
			_ = mcpCS.Close()
			_ = mcpCmd.Wait()
			t.Fatalf("doro mcp turn 2 failed: res=%+v err=%v stderr=%q", res2, err, mcpErr.String())
		}
		_ = mcpCS.Close()
		_ = mcpStdin.Close()
		if err := mcpCmd.Wait(); err != nil {
			t.Fatalf("doro mcp subprocess exited with error: %v (stderr=%q)", err, mcpErr.String())
		}
		if got, err := os.ReadFile(mcpSample); err != nil || string(got) != "alpha\nbeta\n" {
			t.Fatalf("doro mcp session.undo did not restore disk: got=%q err=%v", string(got), err)
		}

		// Shut down mock registry — Surfaces 3 & 4 must replay strictly offline (0 network)!
		srv.Close()

		// Surface 3: production Interactive Window (`cli.App` + `WindowFrontend`, the shared TUI/Desktop path)
		// with offline lockfile replay + public JS `session.diff()` & `session.undo()`.
		winDir := t.TempDir()
		winSample := filepath.Join(winDir, "sample.txt")
		if err := os.WriteFile(winSample, []byte("alpha\nbeta\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var winOut, winErr bytes.Buffer
		appWin := cli.NewApp("v0.1.0-test", nil, &winOut, &winErr)
		appWin.Getenv = isolatedEnv
		var winSawGreet, winSawPatch, winSawDiffEvent bool
		appWin.Frontend = &cli.WindowFrontend{
			Run: func(ctx context.Context, _ *window.Window, backend console.WindowBackend) error {
				emit := func(ev console.WindowEvent) error {
					if ev.ToolResult != nil {
						if s, ok := ev.ToolResult.Result.(string); ok {
							if strings.Contains(s, "hello,window") {
								winSawGreet = true
							}
							if strings.Contains(s, "patch=true") {
								winSawPatch = true
							}
						}
					}
					for _, fd := range ev.FileDiffs {
						if strings.Contains(fd.Unified, "+BETA") {
							winSawDiffEvent = true
						}
					}
					return nil
				}
				if _, err := backend.Submit(ctx, console.SubmitRequest{
					Code: `
						import { greet } from "surface-pkg";
						import { edit } from "doro/edit";
						await edit("sample.txt", { target: "beta", replacement: "BETA" });
						const d = await session.diff("sample.txt");
						return greet("window") + ":patch=" + String(d.unified || d).includes("+BETA");
					`,
				}, emit); err != nil {
					return err
				}
				_, err := backend.Submit(ctx, console.SubmitRequest{
					Code: `await session.undo("sample.txt"); return "ok";`,
				}, nil)
				return err
			},
		}
		if code := appWin.Run([]string{
			"--cap", "fs", "--workdir", winDir, "--confine-workdir",
			"--npm-lockfile", mcpLockOut, "--npm-cache-dir", cacheDir,
			"--npm-registry", srvURL, "--npm-offline",
		}); code != 0 {
			t.Fatalf("interactive window frontend failed: exit=%d stderr=%q", code, winErr.String())
		}
		if !winSawGreet || !winSawPatch || !winSawDiffEvent {
			t.Fatalf("interactive window frontend mismatch: greet=%v patch=%v diffEvent=%v", winSawGreet, winSawPatch, winSawDiffEvent)
		}
		if got, err := os.ReadFile(winSample); err != nil || string(got) != "alpha\nbeta\n" {
			t.Fatalf("interactive window session.undo did not restore disk: got=%q err=%v", string(got), err)
		}

		// Surface 4: production ACP `doro acp` over real io.Pipe JSON-RPC 2.0 with offline lockfile replay.
		acpDir := t.TempDir()
		acpSample := filepath.Join(acpDir, "sample.txt")
		if err := os.WriteFile(acpSample, []byte("alpha\nbeta\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		c2sR, c2sW := io.Pipe()
		s2cR, s2cW := io.Pipe()
		var acpErr bytes.Buffer
		appACP := cli.NewApp("v0.1.0-test", c2sR, s2cW, &acpErr)
		appACP.Getenv = isolatedEnv
		var step int
		appACP.LLMClient = llm.ClientFunc(func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			step++
			if step == 1 {
				argsJSON, _ := json.Marshal(map[string]any{
					"code": `
						import { greet } from "surface-pkg";
						import { edit } from "doro/edit";
						import fsp from "node:fs/promises";
						await edit("sample.txt", { target: "beta", replacement: "BETA" });
						const updated = await fsp.readFile("sample.txt", "utf8");
						return greet("acp") + ":updated=" + updated.includes("BETA");
					`,
				})
				call := llm.ToolCall{ID: "call-acp-1", Name: "run_code", Arguments: json.RawMessage(argsJSON)}
				if emit != nil {
					_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
					_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
				}
				return llm.Response{
					Model:      "mock-model",
					ToolCalls:  []llm.ToolCall{call},
					StopReason: llm.StopReasonToolUse,
				}, nil
			}
			var toolOut string
			for _, msg := range req.Messages {
				for _, blk := range msg.Blocks {
					if blk.ToolResult != nil {
						toolOut = blk.ToolResult.Content
					}
				}
			}
			if emit != nil {
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: toolOut})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			}
			return llm.Response{
				Model:      "mock-model",
				Content:    toolOut,
				StopReason: llm.StopReasonEndTurn,
			}, nil
		})

		exitCh := make(chan int, 1)
		go func() {
			code := appACP.Run([]string{
				"acp", "--cap", "fs", "--workdir", acpDir, "--confine-workdir",
				"--npm-lockfile", mcpLockOut, "--npm-cache-dir", cacheDir,
				"--npm-registry", srvURL, "--npm-offline",
			})
			_ = s2cW.Close()
			exitCh <- code
		}()
		var acpStopped bool
		t.Cleanup(func() {
			_ = c2sW.Close()
			if !acpStopped {
				select {
				case <-exitCh:
				case <-time.After(5 * time.Second):
				}
			}
			_ = s2cR.Close()
		})

		client := &acceptACPClient{}
		conn := acpsdk.NewClientSideConnection(client, c2sW, s2cR)
		conn.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
		acpCtx, acpCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer acpCancel()

		if _, err := conn.Initialize(acpCtx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
			t.Fatalf("ACP Initialize: %v (stderr=%q)", err, acpErr.String())
		}
		acpSess, err := conn.NewSession(acpCtx, acpsdk.NewSessionRequest{Cwd: acpDir, McpServers: []acpsdk.McpServer{}})
		if err != nil {
			t.Fatalf("ACP NewSession: %v", err)
		}
		pResp, err := conn.Prompt(acpCtx, acpsdk.PromptRequest{
			SessionId: acpSess.SessionId,
			Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("run surface check")},
		})
		if err != nil || pResp.StopReason != acpsdk.StopReasonEndTurn {
			t.Fatalf("ACP Prompt: resp=%+v err=%v stderr=%q", pResp, err, acpErr.String())
		}
		// Close client->server writer first and wait for doro acp to finish
		// draining/exiting cleanly before closing server->client reader.
		_ = c2sW.Close()
		code := <-exitCh
		acpStopped = true
		_ = s2cR.Close()
		if code != 0 {
			t.Fatalf("doro acp exit=%d stderr=%q", code, acpErr.String())
		}
		if got := client.text(); !strings.Contains(got, "hello,acp:updated=true") || !strings.Contains(got, `"kind":"fs.edit"`) {
			t.Fatalf("doro acp output missing greeting or fs.edit receipt: %q", got)
		}
		if got, err := os.ReadFile(acpSample); err != nil || string(got) != "alpha\nBETA\n" {
			t.Fatalf("doro acp edit did not persist to disk: got=%q err=%v", string(got), err)
		}
	})
}

// TestHelperDoroMCPSubprocess re-executes the real production `cli.App.Run`
// MCP entrypoint on real OS stdin/stdout pipes when invoked by
// TestAcceptance440_NoNodeMultiWindowEndToEnd.
func TestHelperDoroMCPSubprocess(t *testing.T) {
	raw := os.Getenv("DORO_ACCEPT440_MCP_ARGS")
	if raw == "" {
		return
	}
	var args []string
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		os.Exit(2)
	}
	app := cli.NewApp("v0.1.0-test", os.Stdin, os.Stdout, os.Stderr)
	os.Exit(app.Run(args))
}

type acceptACPClient struct {
	mu      sync.Mutex
	updates []acpsdk.SessionNotification
}

var _ acpsdk.Client = (*acceptACPClient)(nil)

func (c *acceptACPClient) SessionUpdate(_ context.Context, params acpsdk.SessionNotification) error {
	c.mu.Lock()
	c.updates = append(c.updates, params)
	c.mu.Unlock()
	return nil
}
func (c *acceptACPClient) RequestPermission(context.Context, acpsdk.RequestPermissionRequest) (acpsdk.RequestPermissionResponse, error) {
	return acpsdk.RequestPermissionResponse{
		Outcome: acpsdk.RequestPermissionOutcome{
			Selected: &acpsdk.RequestPermissionOutcomeSelected{OptionId: "allow_once"},
		},
	}, nil
}
func (c *acceptACPClient) CreateElicitation(context.Context, acpsdk.CreateElicitationRequest) (acpsdk.CreateElicitationResponse, error) {
	return acpsdk.CreateElicitationResponse{Decline: &acpsdk.CreateElicitationDecline{Action: "decline"}}, nil
}
func (c *acceptACPClient) CompleteElicitation(context.Context, acpsdk.CompleteElicitationNotification) error {
	return nil
}
func (c *acceptACPClient) ReadTextFile(context.Context, acpsdk.ReadTextFileRequest) (acpsdk.ReadTextFileResponse, error) {
	return acpsdk.ReadTextFileResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodFsReadTextFile)
}
func (c *acceptACPClient) WriteTextFile(context.Context, acpsdk.WriteTextFileRequest) (acpsdk.WriteTextFileResponse, error) {
	return acpsdk.WriteTextFileResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodFsWriteTextFile)
}
func (c *acceptACPClient) CreateTerminal(context.Context, acpsdk.CreateTerminalRequest) (acpsdk.CreateTerminalResponse, error) {
	return acpsdk.CreateTerminalResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalCreate)
}
func (c *acceptACPClient) KillTerminal(context.Context, acpsdk.KillTerminalRequest) (acpsdk.KillTerminalResponse, error) {
	return acpsdk.KillTerminalResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalKill)
}
func (c *acceptACPClient) TerminalOutput(context.Context, acpsdk.TerminalOutputRequest) (acpsdk.TerminalOutputResponse, error) {
	return acpsdk.TerminalOutputResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalOutput)
}
func (c *acceptACPClient) ReleaseTerminal(context.Context, acpsdk.ReleaseTerminalRequest) (acpsdk.ReleaseTerminalResponse, error) {
	return acpsdk.ReleaseTerminalResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalRelease)
}
func (c *acceptACPClient) WaitForTerminalExit(context.Context, acpsdk.WaitForTerminalExitRequest) (acpsdk.WaitForTerminalExitResponse, error) {
	return acpsdk.WaitForTerminalExitResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalWaitForExit)
}
func (c *acceptACPClient) text() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var b strings.Builder
	for _, n := range c.updates {
		if n.Update.AgentMessageChunk != nil && n.Update.AgentMessageChunk.Content.Text != nil {
			b.WriteString(n.Update.AgentMessageChunk.Content.Text.Text)
		}
	}
	return b.String()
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
