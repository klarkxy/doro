package mcpserver

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/npmpkg"
	"github.com/klarkxy/doro/mode"
)

func buildMCPTestTarball(t *testing.T, files map[string]string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	_ = tw.WriteHeader(&tar.Header{Name: "package/", Mode: 0o755, Typeflag: tar.TypeDir})
	for rel, content := range files {
		body := []byte(content)
		if err := tw.WriteHeader(&tar.Header{
			Name:     "package/" + strings.TrimPrefix(rel, "/"),
			Mode:     0o644,
			Size:     int64(len(body)),
			Typeflag: tar.TypeReg,
		}); err != nil {
			t.Fatalf("tar header: %v", err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatalf("tar write: %v", err)
		}
	}
	_ = tw.Close()
	_ = gzw.Close()
	raw := buf.Bytes()
	return raw, npmpkg.ComputeSRI512(raw)
}

func TestNPM_MCPServerInstallDynamicImportOfflineAndBoundary(t *testing.T) {
	esmRaw, esmSRI := buildMCPTestTarball(t, map[string]string{
		"package.json": `{"name":"mcp-math","version":"1.0.0","type":"module","exports":{".":{"import":"./index.mjs"}}}`,
		"index.mjs":    `export const add = (a, b) => a + b;`,
	})

	var hits atomic.Int32
	var regSrv *httptest.Server
	regSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/mcp-math":
			_ = json.NewEncoder(w).Encode(npmpkg.Packument{
				Name:     "mcp-math",
				DistTags: map[string]string{"latest": "1.0.0"},
				Versions: map[string]*npmpkg.PackumentVersion{
					"1.0.0": {
						Name:    "mcp-math",
						Version: "1.0.0",
						Type:    "module",
						Dist: npmpkg.PackumentDist{
							Tarball:   regSrv.URL + "/tarballs/mcp-math-1.0.0.tgz",
							Integrity: esmSRI,
						},
					},
				},
			})
		case "/tarballs/mcp-math-1.0.0.tgz":
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(esmRaw)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer regSrv.Close()

	cache := npmpkg.NewCache(filepath.Join(t.TempDir(), "npm-cache"), npmpkg.DefaultUnpackLimits())
	bridge, err := npmpkg.NewBridge(npmpkg.BridgeOptions{
		Installer: &npmpkg.Installer{
			Registry: &npmpkg.RegistryClient{
				Router: &npmpkg.RegistryRouter{
					DefaultRegistry: &npmpkg.RegistryConfig{ID: "default", URL: regSrv.URL},
				},
			},
			Cache: cache,
		},
	})
	if err != nil {
		t.Fatalf("NewBridge: %v", err)
	}

	srv, err := New(Config{
		TrustMode:         true,
		NPMBridge:         bridge,
		NPMBoundaryDigest: "digest-a",
	})
	if err != nil {
		t.Fatalf("mcpserver.New: %v", err)
	}
	defer srv.Close()

	// 1. Explicit await npm.install(...) -> await import(...) inside MCP run_code without escalating HostCaps!
	_, out, err := srv.handleRunCode(context.Background(), nil, RunCodeInput{
		Session: "npm-s1",
		Code: `
			const npm = require("npm");
			await npm.install("mcp-math@^1.0.0");
			const m = await import("mcp-math");
			let fsBlocked = false;
			try { require("fs"); } catch { fsBlocked = true; }
			return { sum: m.add(20, 22), fsBlocked };
		`,
	})
	if err != nil || out.Status != "completed" {
		t.Fatalf("MCP run_code failed: err=%v out=%+v", err, out)
	}
	resMap, ok := out.Result.(map[string]any)
	if !ok || fmt.Sprint(resMap["sum"]) != "42" || resMap["fsBlocked"] != true {
		t.Fatalf("unexpected MCP npm result: %+v", out.Result)
	}

	// 2. ArchiveBoundary isolation: distinct NPMBoundaryDigest produces distinct ScopeID.
	srv2, err := New(Config{
		TrustMode:         true,
		NPMBridge:         bridge,
		NPMBoundaryDigest: "digest-b",
	})
	if err != nil {
		t.Fatalf("mcpserver.New 2: %v", err)
	}
	defer srv2.Close()
	if srv.scope.ScopeID == srv2.scope.ScopeID {
		t.Fatalf("distinct NPMBoundaryDigest values must not share ArchiveBoundary ScopeID")
	}

	// 3. Offline replay in a new MCP server using seeded lockfile makes 0 network hits.
	hitsBefore := hits.Load()
	offlineBridge, err := npmpkg.NewBridge(npmpkg.BridgeOptions{
		Installer: &npmpkg.Installer{
			Registry: &npmpkg.RegistryClient{Offline: true},
			Cache:    cache,
		},
	})
	if err != nil {
		t.Fatalf("offline NewBridge: %v", err)
	}
	if _, err := offlineBridge.SeedLockfile(context.Background(), bridge.Lockfile()); err != nil {
		t.Fatalf("SeedLockfile: %v", err)
	}
	offlineSrv, err := New(Config{
		TrustMode:         true,
		NPMBridge:         offlineBridge,
		NPMBoundaryDigest: "digest-offline",
	})
	if err != nil {
		t.Fatalf("offline mcpserver.New: %v", err)
	}
	defer offlineSrv.Close()

	_, outOff, err := offlineSrv.handleRunCode(context.Background(), nil, RunCodeInput{
		Code: `const m = await import("mcp-math"); return m.add(10, 5);`,
	})
	if err != nil || outOff.Status != "completed" || fmt.Sprint(outOff.Result) != "15" {
		t.Fatalf("offline MCP run_code failed: err=%v out=%+v", err, outOff)
	}
	if hits.Load() != hitsBefore {
		t.Fatalf("offline MCP replay made %d HTTP requests, want 0", hits.Load()-hitsBefore)
	}
}

func TestNPM_MCPServerPerVMIsolationAcrossSessionsAndReset(t *testing.T) {
	esmRaw, esmSRI := buildMCPTestTarball(t, map[string]string{
		"package.json": `{"name":"iso-pkg","version":"1.0.0","type":"module","exports":{".":{"import":"./index.mjs"}}}`,
		"index.mjs":    `export const v = "isolated-ok";`,
	})
	var regSrv *httptest.Server
	regSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/iso-pkg":
			_ = json.NewEncoder(w).Encode(npmpkg.Packument{
				Name:     "iso-pkg",
				DistTags: map[string]string{"latest": "1.0.0"},
				Versions: map[string]*npmpkg.PackumentVersion{
					"1.0.0": {
						Name:    "iso-pkg",
						Version: "1.0.0",
						Type:    "module",
						Dist: npmpkg.PackumentDist{
							Tarball:   regSrv.URL + "/tarballs/iso-pkg-1.0.0.tgz",
							Integrity: esmSRI,
						},
					},
				},
			})
		case "/tarballs/iso-pkg-1.0.0.tgz":
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(esmRaw)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer regSrv.Close()

	// Shared immutable disk cache; fresh Bridge per VM via NPMBridgeFactory.
	// Also register a trusted built-in source ("path") and documented subpath help
	// ("doro/edit", "doro/grep", "fs/promises") on the base registry to verify
	// mcpNPMOverlayRegistry preserves both LookupBuiltinSource and UnwrapInMemoryHelp.
	baseReg := mode.NewStaticRegistry(nil)
	if err := baseReg.RegisterBuiltinSource("path", []byte(`module.exports = { sep: "/", join: (...p) => p.join("/") };`)); err != nil {
		t.Fatalf("RegisterBuiltinSource: %v", err)
	}
	if err := baseReg.RegisterBuiltinSource("fs/promises", []byte(`module.exports = { readFile: async () => "" };`)); err != nil {
		t.Fatalf("RegisterBuiltinSource fs/promises: %v", err)
	}
	if err := baseReg.RegisterSourceWithHelp("/node_modules/fs/promises.js", []byte(`module.exports = { readFile: async () => "" };`), &mode.PackageHelp{
		Summary: "governed Node.js async filesystem API (node:fs/promises)",
		Detail:  "await fsp.readFile(path, 'utf8')",
	}); err != nil {
		t.Fatalf("RegisterSourceWithHelp fs/promises: %v", err)
	}
	if err := baseReg.RegisterSource("/node_modules/doro/package.json", []byte(`{"exports":{"./edit":"./edit.js","./grep":"./grep.js"}}`)); err != nil {
		t.Fatalf("RegisterSource doro/package.json: %v", err)
	}
	if err := baseReg.RegisterSourceWithHelp("/node_modules/doro/edit.js", []byte(`exports.edit = async () => ({});`), &mode.PackageHelp{
		Summary: "governed atomic multi-hunk file editor (doro/edit)",
		Detail:  "await edit(path, { target, replacement })",
	}); err != nil {
		t.Fatalf("RegisterSourceWithHelp doro/edit: %v", err)
	}
	if err := baseReg.RegisterSourceWithHelp("/node_modules/doro/grep.js", []byte(`exports.grep = async () => ({});`), &mode.PackageHelp{
		Summary: "governed .gitignore-aware streaming search (doro/grep)",
		Detail:  "await grep(pattern, opts?)",
	}); err != nil {
		t.Fatalf("RegisterSourceWithHelp doro/grep: %v", err)
	}
	sharedCache := npmpkg.NewCache(filepath.Join(t.TempDir(), "shared-cache"), npmpkg.DefaultUnpackLimits())
	srv, err := New(Config{
		TrustMode: true,
		Modules:   baseReg,
		NPMBridgeFactory: func(_ context.Context, _ host.VMSpec) (*npmpkg.Bridge, *mode.PackageContext, error) {
			b, bErr := npmpkg.NewBridge(npmpkg.BridgeOptions{
				Installer: &npmpkg.Installer{
					Registry: &npmpkg.RegistryClient{
						Router: &npmpkg.RegistryRouter{
							DefaultRegistry: &npmpkg.RegistryConfig{ID: "default", URL: regSrv.URL},
						},
					},
					Cache: sharedCache,
				},
			})
			return b, nil, bErr
		},
		NPMBoundaryDigest: "digest-per-vm",
	})
	if err != nil {
		t.Fatalf("mcpserver.New: %v", err)
	}
	defer srv.Close()

	// 1. session_a installs & imports iso-pkg, imports built-in node:path, AND queries subpath help() through mcpNPMOverlayRegistry.
	_, outA, err := srv.handleRunCode(context.Background(), nil, RunCodeInput{
		Session: "session_a",
		Code:    `const npm = require("npm"); await npm.install("iso-pkg@1.0.0"); const m = await import("iso-pkg"); const p = require("node:path"); const pEsm = await import("node:path"); return { v: m.v, sep: p.sep, joined: pEsm.join("a", "b"), helpEdit: help("doro/edit"), helpGrep: help("doro/grep"), helpFSP: help("node:fs/promises") };`,
	})
	if err != nil || outA.Status != "completed" {
		t.Fatalf("session_a install+import+builtin failed: err=%v out=%+v", err, outA)
	}
	rm, ok := outA.Result.(map[string]any)
	if !ok || rm["v"] != "isolated-ok" || rm["sep"] != "/" || rm["joined"] != "a/b" {
		t.Fatalf("unexpected session_a result: %+v", outA.Result)
	}
	if !strings.Contains(fmt.Sprint(rm["helpEdit"]), "await edit(path") ||
		!strings.Contains(fmt.Sprint(rm["helpGrep"]), "await grep(pattern") ||
		!strings.Contains(fmt.Sprint(rm["helpFSP"]), "fsp.readFile") {
		t.Fatalf("mcpNPMOverlayRegistry failed to unwrap in-memory subpath help: %+v", rm)
	}

	// 2. session_b MUST NOT see iso-pkg installed by session_a!
	_, outB, err := srv.handleRunCode(context.Background(), nil, RunCodeInput{
		Session: "session_b",
		Code:    `let blocked = false; try { await import("iso-pkg"); } catch { blocked = true; } return blocked;`,
	})
	if err != nil || outB.Status != "completed" || outB.Result != true {
		t.Fatalf("session_b leaked iso-pkg from session_a: err=%v out=%+v", err, outB)
	}

	// 3. After session_a resets, its pre-reset dynamic npm install MUST NOT survive into Gen 2!
	_, outReset, err := srv.handleRunCode(context.Background(), nil, RunCodeInput{
		Session: "session_a",
		Code:    `await session.reset(); return "reset-ok";`,
	})
	if err != nil || outReset.Status != "completed" {
		t.Fatalf("session_a reset failed: err=%v out=%+v", err, outReset)
	}
	_, outAfterReset, err := srv.handleRunCode(context.Background(), nil, RunCodeInput{
		Session: "session_a",
		Code:    `let blocked = false; try { await import("iso-pkg"); } catch { blocked = true; } return blocked;`,
	})
	if err != nil || outAfterReset.Status != "completed" || outAfterReset.Result != true {
		t.Fatalf("session_a leaked pre-reset iso-pkg after session.reset(): err=%v out=%+v", err, outAfterReset)
	}
}
