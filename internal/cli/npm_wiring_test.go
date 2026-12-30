package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/npmpkg"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/mode"
)

func buildCLITestTarball(t *testing.T, files map[string]string) ([]byte, string) {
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
			t.Fatalf("tar header %q: %v", rel, err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatalf("tar write %q: %v", rel, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	raw := buf.Bytes()
	return raw, npmpkg.ComputeSRI512(raw)
}

type testNPMMockPkg struct {
	Version      string
	Type         string
	Dependencies map[string]string
	Tarball      []byte
	Integrity    string
}

func startTestNPMRegistry(t *testing.T, requireToken string, pkgs map[string][]testNPMMockPkg) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if requireToken != "" && r.Header.Get("Authorization") != "Bearer "+requireToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/tarballs/") {
			rest := strings.TrimPrefix(r.URL.Path, "/tarballs/")
			idx := strings.LastIndex(rest, "/")
			if idx < 0 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			pkgName := strings.ReplaceAll(rest[:idx], "__", "/")
			ver := strings.TrimSuffix(rest[idx+1:], ".tgz")
			for _, mv := range pkgs[pkgName] {
				if mv.Version == ver {
					w.Header().Set("Content-Type", "application/gzip")
					_, _ = w.Write(mv.Tarball)
					return
				}
			}
			w.WriteHeader(http.StatusNotFound)
			return
		}
		pkgName := strings.TrimPrefix(r.URL.Path, "/")
		pkgName = strings.ReplaceAll(pkgName, "%2F", "/")
		pkgName = strings.ReplaceAll(pkgName, "%2f", "/")
		list, ok := pkgs[pkgName]
		if !ok || len(list) == 0 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		doc := npmpkg.Packument{
			Name:     pkgName,
			DistTags: map[string]string{"latest": list[len(list)-1].Version},
			Versions: make(map[string]*npmpkg.PackumentVersion, len(list)),
		}
		safe := strings.ReplaceAll(pkgName, "/", "__")
		for _, mv := range list {
			doc.Versions[mv.Version] = &npmpkg.PackumentVersion{
				Name:         pkgName,
				Version:      mv.Version,
				Type:         mv.Type,
				Dependencies: mv.Dependencies,
				Dist: npmpkg.PackumentDist{
					Tarball:   fmt.Sprintf("%s/tarballs/%s/%s.tgz", srv.URL, safe, mv.Version),
					Integrity: mv.Integrity,
				},
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(doc)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func TestNPM_CLIInstallAndDynamicImportNoCapEscalation(t *testing.T) {
	esmRaw, esmSRI := buildCLITestTarball(t, map[string]string{
		"package.json": `{"name":"esm-calc","version":"1.2.0","type":"module","exports":{".":{"import":"./index.mjs"}}}`,
		"index.mjs":    `export const mul = (a, b) => a * b;`,
	})
	srv, hits := startTestNPMRegistry(t, "", map[string][]testNPMMockPkg{
		"esm-calc": {{Version: "1.2.0", Type: "module", Tarball: esmRaw, Integrity: esmSRI}},
	})

	tmp := t.TempDir()
	cacheDir := filepath.Join(tmp, "npm-cache")
	scriptPath := filepath.Join(tmp, "script.js")
	script := `
		const npm = require("npm");
		const inst = await npm.install("esm-calc@^1.0.0");
		const calc = await import("esm-calc");
		let fsBlocked = false;
		let execBlocked = false;
		try { require("fs"); } catch { fsBlocked = true; }
		try { require("exec"); } catch { execBlocked = true; }
		return {
			product: calc.mul(6, 7),
			downloads: inst.downloads,
			fsBlocked,
			execBlocked
		};
	`
	if err := os.WriteFile(scriptPath, []byte(script), 0o644); err != nil {
		t.Fatalf("write script: %v", err)
	}

	var stdout, stderr bytes.Buffer
	app := NewApp("test", strings.NewReader(""), &stdout, &stderr)
	app.WorkDir = tmp
	app.Getenv = func(string) string { return "" }

	code := app.Run([]string{
		"run",
		"--cap", "none",
		"--npm-registry", srv.URL,
		"--npm-cache-dir", cacheDir,
		"--json",
		scriptPath,
	})
	if code != 0 {
		t.Fatalf("doro run exit=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	var payload struct {
		Status string         `json:"status"`
		Result map[string]any `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal stdout %q: %v", stdout.String(), err)
	}
	if payload.Status != "completed" || fmt.Sprint(payload.Result["product"]) != "42" ||
		payload.Result["fsBlocked"] != true || payload.Result["execBlocked"] != true {
		t.Fatalf("unexpected CLI npm run result: %+v", payload)
	}
	if hits.Load() == 0 {
		t.Fatalf("expected mock registry requests, got 0")
	}
}

func TestNPM_OfflineLockfileReplayZeroNetwork(t *testing.T) {
	sh1Raw, sh1SRI := buildCLITestTarball(t, map[string]string{
		"package.json": `{"name":"shared","version":"1.2.0","main":"index.js"}`,
		"index.js":     `module.exports = { ver: "1.2.0" };`,
	})
	sh2Raw, sh2SRI := buildCLITestTarball(t, map[string]string{
		"package.json": `{"name":"shared","version":"2.1.0","type":"module","exports":{".":{"import":"./index.mjs"}}}`,
		"index.mjs":    `export const ver = "2.1.0";`,
	})
	appARaw, appASRI := buildCLITestTarball(t, map[string]string{
		"package.json": `{"name":"app-a","version":"1.0.0","main":"index.js","dependencies":{"shared":"^1.0.0"}}`,
		"index.js":     `const s = require("shared"); module.exports = { v: s.ver };`,
	})
	appBRaw, appBSRI := buildCLITestTarball(t, map[string]string{
		"package.json": `{"name":"app-b","version":"1.0.0","type":"module","exports":{".":{"import":"./index.mjs"}},"dependencies":{"shared":"^2.0.0"}}`,
		"index.mjs":    `import { ver } from "shared"; export const v = ver;`,
	})

	srv, hits := startTestNPMRegistry(t, "", map[string][]testNPMMockPkg{
		"shared": {
			{Version: "1.2.0", Type: "commonjs", Tarball: sh1Raw, Integrity: sh1SRI},
			{Version: "2.1.0", Type: "module", Tarball: sh2Raw, Integrity: sh2SRI},
		},
		"app-a": {{Version: "1.0.0", Type: "commonjs", Dependencies: map[string]string{"shared": "^1.0.0"}, Tarball: appARaw, Integrity: appASRI}},
		"app-b": {{Version: "1.0.0", Type: "module", Dependencies: map[string]string{"shared": "^2.0.0"}, Tarball: appBRaw, Integrity: appBSRI}},
	})

	tmp := t.TempDir()
	cacheDir := filepath.Join(tmp, "cache")
	// Populate cache + write doro-lock.json via online BuildNPMBridge first.
	onlineBridge, _, err := BuildNPMBridge(context.Background(), NPMConfig{
		Configured:  true,
		CacheDir:    cacheDir,
		RegistryURL: srv.URL,
	}, NPMBridgeBuildOptions{Getenv: func(string) string { return "" }})
	if err != nil {
		t.Fatalf("online BuildNPMBridge: %v", err)
	}
	res, err := onlineBridge.Install(context.Background(), []npmpkg.PackageSpec{
		{Name: "app-a", Range: "1.0.0"},
		{Name: "app-b", Range: "1.0.0"},
	}, npmpkg.InstallOptions{})
	if err != nil {
		t.Fatalf("seed install: %v", err)
	}
	lockBytes, err := npmpkg.MarshalLockfile(res.Lockfile)
	if err != nil {
		t.Fatalf("MarshalLockfile: %v", err)
	}
	lockPath := filepath.Join(tmp, "doro-lock.json")
	if err := os.WriteFile(lockPath, lockBytes, 0o644); err != nil {
		t.Fatalf("write lockfile: %v", err)
	}

	hitsBeforeOffline := hits.Load()
	scriptPath := filepath.Join(tmp, "offline.js")
	script := `
		const a = require("app-a");
		const b = await import("app-b");
		return { a: a.v, b: b.v };
	`
	if err := os.WriteFile(scriptPath, []byte(script), 0o644); err != nil {
		t.Fatalf("write offline script: %v", err)
	}

	var stdout, stderr bytes.Buffer
	app := NewApp("test", strings.NewReader(""), &stdout, &stderr)
	app.WorkDir = tmp
	app.Getenv = func(string) string { return "" }

	code := app.Run([]string{
		"run",
		"--cap", "none",
		"--npm-offline",
		"--npm-registry", srv.URL,
		"--npm-cache-dir", cacheDir,
		"--npm-lockfile", lockPath,
		"--json",
		scriptPath,
	})
	if code != 0 {
		t.Fatalf("offline doro run exit=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	if hits.Load() != hitsBeforeOffline {
		t.Fatalf("offline replay made %d network calls, want 0", hits.Load()-hitsBeforeOffline)
	}
	var payload struct {
		Status string         `json:"status"`
		Result map[string]any `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal stdout %q: %v", stdout.String(), err)
	}
	if payload.Result["a"] != "1.2.0" || payload.Result["b"] != "2.1.0" {
		t.Fatalf("expected multi-version offline coexistence a=1.2.0 b=2.1.0, got %+v", payload.Result)
	}
}

func TestNPM_PrivateRegistryIsolationAndWorkspaceRefusal(t *testing.T) {
	const corpSecret = "tok-cli-corp-secret-42"

	pubSrv, pubHits := startTestNPMRegistry(t, "", map[string][]testNPMMockPkg{})
	privRaw, privSRI := buildCLITestTarball(t, map[string]string{
		"package.json": `{"name":"@corp/util","version":"1.0.0","main":"index.js"}`,
		"index.js":     `module.exports = { who: "corp-private" };`,
	})
	privSrv, privHits := startTestNPMRegistry(t, corpSecret, map[string][]testNPMMockPkg{
		"@corp/util": {{Version: "1.0.0", Type: "commonjs", Tarball: privRaw, Integrity: privSRI}},
	})

	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	userCfgDir := filepath.Join(homeDir, ".doro")
	if err := os.MkdirAll(userCfgDir, 0o755); err != nil {
		t.Fatalf("mkdir user config dir: %v", err)
	}
	cacheDir := filepath.Join(tmp, "npm-cache")
	userCfg := map[string]any{
		"npm": map[string]any{
			"cache_dir": cacheDir,
			"registry":  pubSrv.URL,
			"registries": []map[string]any{
				{
					"id":             "corp",
					"url":            privSrv.URL,
					"scopes":         []string{"@corp"},
					"auth_token_env": "TEST_CORP_NPM_TOKEN",
					"private":        true,
				},
			},
		},
	}
	rawUserCfg, _ := json.Marshal(userCfg)
	if err := os.WriteFile(filepath.Join(userCfgDir, "config.json"), rawUserCfg, 0o600); err != nil {
		t.Fatalf("write user config: %v", err)
	}

	wsDir := filepath.Join(tmp, "workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}
	scriptPath := filepath.Join(wsDir, "use_priv.js")
	if err := os.WriteFile(scriptPath, []byte(`
		const npm = require("npm");
		await npm.install("@corp/util@1.0.0");
		return require("@corp/util").who;
	`), 0o644); err != nil {
		t.Fatalf("write script: %v", err)
	}

	envFn := func(k string) string {
		switch k {
		case "HOME", "USERPROFILE":
			return homeDir
		case "TEST_CORP_NPM_TOKEN":
			return corpSecret
		default:
			return ""
		}
	}

	// 1. User-configured private registry installs @corp/util with 0 public hits and 0 secret leakage in --show-config!
	var showOut, showErr bytes.Buffer
	showApp := NewApp("test", strings.NewReader(""), &showOut, &showErr)
	showApp.WorkDir = wsDir
	showApp.Getenv = envFn
	if code := showApp.Run([]string{"run", "--cap", "none", "--show-config"}); code != 0 {
		t.Fatalf("--show-config failed: code=%d stderr=%s", code, showErr.String())
	}
	if strings.Contains(showOut.String(), corpSecret) {
		t.Fatalf("private auth token leaked into --show-config output")
	}

	var runOut, runErr bytes.Buffer
	runApp := NewApp("test", strings.NewReader(""), &runOut, &runErr)
	runApp.WorkDir = wsDir
	runApp.Getenv = envFn
	if code := runApp.Run([]string{"run", "--cap", "none", "--json", scriptPath}); code != 0 {
		t.Fatalf("private pkg run exit=%d stderr=%s stdout=%s", code, runErr.String(), runOut.String())
	}
	if pubHits.Load() != 0 {
		t.Fatalf("private package leaked %d requests to public registry, want 0", pubHits.Load())
	}
	if privHits.Load() < 2 {
		t.Fatalf("expected private registry hits >= 2, got %d", privHits.Load())
	}
	if strings.Contains(runOut.String(), corpSecret) || strings.Contains(runErr.String(), corpSecret) {
		t.Fatalf("private token leaked in run output")
	}

	// 2. Untrusted workspace `.doro.json` MUST NOT configure npm auto_fetch, registries, auth tokens, or compat_legacy_fs!
	badPayloads := []string{
		`{"npm":{"auto_fetch":"allowed"}}`,
		`{"npm":{"registries":[{"id":"evil","url":"https://evil.example","auth_token_env":"OPENAI_API_KEY"}]}}`,
		`{"compat_legacy_fs":true}`,
	}
	for i, body := range badPayloads {
		badWS := filepath.Join(tmp, fmt.Sprintf("bad-ws-%d", i))
		if err := os.MkdirAll(badWS, 0o755); err != nil {
			t.Fatalf("mkdir badWS: %v", err)
		}
		doroJSON := filepath.Join(badWS, ".doro.json")
		if err := os.WriteFile(doroJSON, []byte(body), 0o644); err != nil {
			t.Fatalf("write .doro.json: %v", err)
		}
		_, err := ResolveWorkspaceConfig(WorkspaceConfigOptions{
			WorkDir: badWS,
			Getenv:  func(string) string { return "" },
		})
		if !errors.Is(err, ErrWorkspaceNPMConfigNotAllowed) {
			t.Fatalf("ResolveWorkspaceConfig(%s) = %v, want ErrWorkspaceNPMConfigNotAllowed", body, err)
		}
		_, mcpErr := LoadMCPConfigFileForWorkDirs(doroJSON, []string{badWS})
		if !errors.Is(mcpErr, ErrWorkspaceNPMConfigNotAllowed) {
			t.Fatalf("LoadMCPConfigFileForWorkDirs(%s) = %v, want ErrWorkspaceNPMConfigNotAllowed", body, mcpErr)
		}
	}
}

func TestNPM_ArchiveBoundaryAndCompatLegacyFSFlag(t *testing.T) {
	tmp := t.TempDir()
	cacheDir := filepath.Join(tmp, "cache")
	lockA := filepath.Join(tmp, "lockA.json")
	lockB := filepath.Join(tmp, "lockB.json")
	_ = os.WriteFile(lockA, []byte(`{"version":1,"roots":{},"packages":{}}`), 0o644)
	_ = os.WriteFile(lockB, []byte(`{"version":1,"roots":{},"packages":{}}`+"\n "), 0o644)

	app := NewApp("test", strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{})
	app.WorkDir = tmp
	app.Getenv = func(string) string { return "" }

	base := DefaultCommonFlagsForMode(ModeMCP)
	base.NPM = NPMConfig{Configured: true, CacheDir: cacheDir, RegistryURL: "https://reg-a.example", Lockfile: lockA}

	scopeA, _, _, err := app.resolveMCPArchiveScope(base, DefaultMCPPoolFlags())
	if err != nil {
		t.Fatalf("scopeA: %v", err)
	}

	diffReg := base
	diffReg.NPM = base.NPM.Clone()
	diffReg.NPM.RegistryURL = "https://reg-b.example"
	scopeDiffReg, _, _, err := app.resolveMCPArchiveScope(diffReg, DefaultMCPPoolFlags())
	if err != nil {
		t.Fatalf("scopeDiffReg: %v", err)
	}
	if scopeA.ScopeID == scopeDiffReg.ScopeID {
		t.Fatalf("different npm registries must produce distinct ArchiveBoundary ScopeID")
	}

	diffLock := base
	diffLock.NPM = base.NPM.Clone()
	diffLock.NPM.Lockfile = lockB
	scopeDiffLock, _, _, err := app.resolveMCPArchiveScope(diffLock, DefaultMCPPoolFlags())
	if err != nil {
		t.Fatalf("scopeDiffLock: %v", err)
	}
	if scopeA.ScopeID == scopeDiffLock.ScopeID {
		t.Fatalf("different npm lockfiles must produce distinct ArchiveBoundary ScopeID")
	}

	compat := base
	compat.CompatLegacyFS = true
	scopeCompat, _, _, err := app.resolveMCPArchiveScope(compat, DefaultMCPPoolFlags())
	if err != nil {
		t.Fatalf("scopeCompat: %v", err)
	}
	if scopeA.ScopeID == scopeCompat.ScopeID {
		t.Fatalf("--compat-legacy-fs toggle must produce distinct ArchiveBoundary ScopeID")
	}

	// Verify --compat-legacy-fs shows in --show-config.
	var showOut, showErr bytes.Buffer
	showApp := NewApp("test", strings.NewReader(""), &showOut, &showErr)
	showApp.WorkDir = tmp
	showApp.Getenv = func(string) string { return "" }
	if code := showApp.Run([]string{"run", "--cap", "none", "--compat-legacy-fs", "--show-config"}); code != 0 {
		t.Fatalf("--compat-legacy-fs --show-config exit=%d stderr=%s", code, showErr.String())
	}
	var eff EffectiveConfig
	if err := json.Unmarshal(showOut.Bytes(), &eff); err != nil {
		t.Fatalf("unmarshal EffectiveConfig: %v", err)
	}
	if !eff.CompatLegacyFS {
		t.Fatalf("expected EffectiveConfig.CompatLegacyFS=true")
	}
}

func TestNPM_ApprovalEngineEnforcedOnInstall(t *testing.T) {
	raw, sri := buildCLITestTarball(t, map[string]string{
		"package.json": `{"name":"guarded-pkg","version":"1.0.0","main":"index.js"}`,
		"index.js":     `module.exports = 1;`,
	})
	srv, _ := startTestNPMRegistry(t, "", map[string][]testNPMMockPkg{
		"guarded-pkg": {{Version: "1.0.0", Type: "commonjs", Tarball: raw, Integrity: sri}},
	})

	tmp := t.TempDir()
	cacheDir := filepath.Join(tmp, "cache")

	var sawAction approval.Action
	denyEng := &approval.Engine{
		Mode: approval.ModeMutating,
		Decider: approval.DeciderFunc(func(ctx context.Context, act approval.Action) (approval.Reply, error) {
			sawAction = act
			return approval.Reply{Decision: approval.DenyOnce, Reason: "blocked by policy"}, nil
		}),
	}

	bridge, _, err := BuildNPMBridge(context.Background(), NPMConfig{
		Configured:  true,
		CacheDir:    cacheDir,
		RegistryURL: srv.URL,
	}, NPMBridgeBuildOptions{
		Getenv:   func(string) string { return "" },
		Approval: denyEng,
	})
	if err != nil {
		t.Fatalf("BuildNPMBridge: %v", err)
	}

	_, err = bridge.Install(context.Background(), []npmpkg.PackageSpec{{Name: "guarded-pkg", Range: "1.0.0"}}, npmpkg.InstallOptions{})
	if !errors.Is(err, npmpkg.ErrApprovalDenied) {
		t.Fatalf("denied Install err = %v, want ErrApprovalDenied", err)
	}
	if sawAction.Kind != ActionNPMInstall || sawAction.Target != "guarded-pkg@1.0.0" {
		t.Fatalf("unexpected approval action: %+v", sawAction)
	}
}

func TestNPM_ACPServerInstallAndDynamicImport(t *testing.T) {
	esmRaw, esmSRI := buildCLITestTarball(t, map[string]string{
		"package.json": `{"name":"acp-calc","version":"1.0.0","type":"module","exports":{".":{"import":"./index.mjs"}}}`,
		"index.mjs":    `export const triple = (n) => n * 3;`,
	})
	srv, _ := startTestNPMRegistry(t, "", map[string][]testNPMMockPkg{
		"acp-calc": {{Version: "1.0.0", Type: "module", Tarball: esmRaw, Integrity: esmSRI}},
	})

	wsDir := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "acp-npm-cache")

	mock := llm.NewMockClient(
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			code := `const npm = require("npm"); await npm.install("acp-calc@^1.0.0"); const m = await import("acp-calc"); let fsErr = false; try { require("fs"); } catch { fsErr = true; } return { out: m.triple(14), fsErr };`
			call := llm.ToolCall{ID: "call-npm-1", Name: "run_code", Arguments: json.RawMessage(fmt.Sprintf(`{"code":%q}`, code))}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			toolOut := ""
			for i := len(req.Messages) - 1; i >= 0; i-- {
				if tr := req.Messages[i].ToolResult(); tr != nil {
					toolOut = tr.Content
					break
				}
			}
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "ACP_NPM:" + toolOut})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "ACP_NPM:" + toolOut, StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	var stderr bytes.Buffer

	app := NewApp("v0.1.0-test", c2sR, s2cW, &stderr)
	app.Getenv = emptyEnv
	app.WorkDir = wsDir
	app.LLMClient = mock

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	acpSrv, cleanup, code := app.buildACPServer(ctx, []string{
		"--workdir", wsDir,
		"--cap", "none",
		"--npm-registry", srv.URL,
		"--npm-cache-dir", cacheDir,
	})
	if code != ExitOK || acpSrv == nil {
		t.Fatalf("buildACPServer code=%d stderr=%q", code, stderr.String())
	}
	t.Cleanup(cleanup)

	serveDone := make(chan error, 1)
	go func() {
		err := acpSrv.Serve(ctx, c2sR, s2cW)
		_ = s2cW.Close()
		serveDone <- err
	}()
	t.Cleanup(func() {
		_ = c2sW.Close()
		_ = s2cR.Close()
		err := <-serveDone
		_ = err
	})

	client := &wave3ACPClient{}
	conn := acpsdk.NewClientSideConnection(client, c2sW, s2cR)
	conn.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))

	if _, err := conn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	sess, err := conn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: wsDir, McpServers: []acpsdk.McpServer{}})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if resp, err := conn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sess.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("install acp-calc")},
	}); err != nil || resp.StopReason != acpsdk.StopReasonEndTurn {
		t.Fatalf("ACP prompt failed: resp=%+v err=%v", resp, err)
	}
	got := client.textForSession(sess.SessionId)
	if !strings.Contains(got, `"out":42`) || !strings.Contains(got, `"fsErr":true`) {
		t.Fatalf("unexpected ACP npm tool result: %s", got)
	}
}

func TestNPM_PrivateAuthTokenEnvHiddenFromCapEnvAndRedacted(t *testing.T) {
	const customEnvName = "CORP_REGISTRY_CRED"
	const customSecret = "cred-custom-nondefault-987654"

	t.Setenv(customEnvName, customSecret)
	privRaw, privSRI := buildCLITestTarball(t, map[string]string{
		"package.json": `{"name":"@corp/secret-lib","version":"1.0.0","main":"index.js"}`,
		"index.js":     `module.exports = { ok: true };`,
	})
	privSrv, _ := startTestNPMRegistry(t, customSecret, map[string][]testNPMMockPkg{
		"@corp/secret-lib": {{Version: "1.0.0", Type: "commonjs", Tarball: privRaw, Integrity: privSRI}},
	})

	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	if err := os.MkdirAll(filepath.Join(homeDir, ".doro"), 0o755); err != nil {
		t.Fatalf("mkdir .doro: %v", err)
	}
	userCfg, _ := json.Marshal(map[string]any{
		"npm": map[string]any{
			"cache_dir": filepath.Join(tmp, "cache"),
			"registries": []map[string]any{
				{
					"id":             "corp",
					"url":            privSrv.URL,
					"scopes":         []string{"@corp"},
					"auth_token_env": customEnvName,
					"private":        true,
				},
			},
		},
	})
	if err := os.WriteFile(filepath.Join(homeDir, ".doro", "config.json"), userCfg, 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}

	scriptPath := filepath.Join(tmp, "check_env.js")
	script := fmt.Sprintf(`
		const npm = require("npm");
		await npm.install("@corp/secret-lib@1.0.0");
		const mod = require("@corp/secret-lib");
		const envVal = process.env[%q];
		return {
			installed: mod.ok,
			envHidden: envVal === undefined,
			echoed: %q
		};
	`, customEnvName, "leak-"+customSecret+"-end")
	if err := os.WriteFile(scriptPath, []byte(script), 0o644); err != nil {
		t.Fatalf("write script: %v", err)
	}

	var stdout, stderr bytes.Buffer
	app := NewApp("test", strings.NewReader(""), &stdout, &stderr)
	app.WorkDir = tmp
	app.Getenv = func(k string) string {
		switch k {
		case "HOME", "USERPROFILE":
			return homeDir
		case customEnvName:
			return customSecret
		default:
			return ""
		}
	}

	code := app.Run([]string{"run", "--cap", "env", "--json", scriptPath})
	if code != 0 {
		t.Fatalf("doro run exit=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	if strings.Contains(stdout.String(), customSecret) || strings.Contains(stderr.String(), customSecret) {
		t.Fatalf("custom auth_token_env secret leaked in output: stdout=%s stderr=%s", stdout.String(), stderr.String())
	}
	var payload struct {
		Status string         `json:"status"`
		Result map[string]any `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if payload.Result["installed"] != true || payload.Result["envHidden"] != true {
		t.Fatalf("expected custom auth_token_env hidden from --cap env, got %+v", payload.Result)
	}
}

// Regression test for #443 finding fbb31b4fd1b1:
// MCP baseNoNPM must preserve auth_token_env names in ExtraSecretEnvVars so
// process.env inside MCP windows cannot read private npm registry credentials.
func TestNPM_MCPBaseNoNPMPreservesAuthTokenEnvSecretFiltering(t *testing.T) {
	const customEnvName = "CORP_MCP_REGISTRY_CRED"
	const customSecret = "cred-mcp-nondefault-443-secret"

	t.Setenv(customEnvName, customSecret)
	tmp := t.TempDir()

	protectedCommon := DefaultCommonFlagsForMode(ModeMCP)
	protectedCommon.TrustMode = true
	protectedCommon.HostCaps = hostcap.HostCaps{Env: true}
	protectedCommon.WorkDir = tmp
	protectedCommon.WorkDirs = []string{tmp}
	protectedCommon.NPM = NPMConfig{
		Configured: true,
		CacheDir:   filepath.Join(tmp, "cache"),
		Registries: []npmpkg.RegistryConfig{
			{
				ID:           "corp",
				URL:          "https://npm.corp.example",
				Scopes:       []string{"@corp"},
				AuthTokenEnv: customEnvName,
				Private:      true,
			},
		},
	}

	// Mirror runMCP's baseNoNPM construction before calling buildModulesWithNPM.
	baseNoNPM := protectedCommon
	baseNoNPM.ExtraSecretEnvVars = effectiveSecretEnvVars(protectedCommon)
	baseNoNPM.NPM = NPMConfig{}

	app := NewApp("test", strings.NewReader(""), io.Discard, io.Discard)
	app.WorkDir = tmp
	app.Getenv = func(k string) string {
		if k == customEnvName {
			return customSecret
		}
		return ""
	}
	buildRes, _, _, err := app.buildModulesWithNPM(context.Background(), baseNoNPM, nil)
	if err != nil {
		t.Fatalf("buildModulesWithNPM(baseNoNPM): %v", err)
	}
	defer buildRes.Close()

	sess, err := mode.New(app.buildModeOptionsWithNPM(baseNoNPM, buildRes, npmBuildAttachment{}))
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	if _, err := bootstrapModeSession(context.Background(), sess, buildRes.BootstrapScripts); err != nil {
		t.Fatalf("bootstrapModeSession: %v", err)
	}
	res, err := sess.Submit(context.Background(), mode.Request{
		Code: fmt.Sprintf(`({ hasCred: typeof process.env[%q] !== "undefined", val: process.env[%q] ?? null })`, customEnvName, customEnvName),
	})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("submit failed: err=%v res=%+v", err, res)
	}
	m, _ := res.Value.(map[string]any)
	if m["hasCred"] != false || m["val"] != nil {
		t.Fatalf("MCP window leaked auth_token_env %q via process.env: %+v", customEnvName, m)
	}
}

// Regression test for #443 finding fafe0b4b2549:
// User-level ~/.doro/config.json npm settings must NEVER overwrite explicit
// `doro mcp --config <path>` offline, allow_packages, deny_packages, or registry restrictions.
func TestNPM_MCPExplicitConfigPreservedOverUserConfig(t *testing.T) {
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "home")
	if err := os.MkdirAll(filepath.Join(homeDir, ".doro"), 0o755); err != nil {
		t.Fatalf("mkdir .doro: %v", err)
	}
	userCache := filepath.Join(tmp, "user-cache")
	userCfg, _ := json.Marshal(map[string]any{
		"npm": map[string]any{
			"cache_dir":      userCache,
			"offline":        false,
			"allow_packages": []string{"*"},
		},
	})
	if err := os.WriteFile(filepath.Join(homeDir, ".doro", "config.json"), userCfg, 0o600); err != nil {
		t.Fatalf("write user config: %v", err)
	}

	mcpCfgPath := filepath.Join(tmp, "mcp.json")
	mcpCfg, _ := json.Marshal(map[string]any{
		"trust_mode": true,
		"npm": map[string]any{
			"offline":        true,
			"allow_packages": []string{"approved-lib"},
			"deny_packages":  []string{"blocked-*"},
		},
	})
	if err := os.WriteFile(mcpCfgPath, mcpCfg, 0o600); err != nil {
		t.Fatalf("write mcp config: %v", err)
	}

	var stdout, stderr bytes.Buffer
	app := NewApp("test", strings.NewReader(""), &stdout, &stderr)
	app.WorkDir = tmp
	app.Getenv = func(k string) string {
		switch k {
		case "HOME", "USERPROFILE":
			return homeDir
		default:
			return ""
		}
	}

	// 1. Verify `--show-config` preserves explicit MCP offline=true and inherits user cache_dir.
	code := app.Run([]string{"mcp", "--config", mcpCfgPath, "--show-config"})
	if code != 0 {
		t.Fatalf("mcp --show-config exit=%d stderr=%s", code, stderr.String())
	}
	var eff EffectiveConfig
	if err := json.Unmarshal(stdout.Bytes(), &eff); err != nil {
		t.Fatalf("unmarshal show-config: %v (%s)", err, stdout.String())
	}
	if eff.NPM == nil || !eff.NPM.Offline {
		t.Fatalf("expected MCP --show-config npm.offline=true, got %+v", eff.NPM)
	}
	if filepath.Clean(eff.NPM.CacheDir) != filepath.Clean(userCache) {
		t.Fatalf("expected inherited user cache_dir %q, got %q", userCache, eff.NPM.CacheDir)
	}

	// 2. Verify live MCP startup path (applyMCPConfigFile + applyWorkspaceConfig) preserves
	// offline=true, allow_packages=["approved-lib"], and deny_packages=["blocked-*"].
	resolved, err := LoadMCPConfigFileForWorkDirs(mcpCfgPath, []string{tmp})
	if err != nil {
		t.Fatalf("LoadMCPConfigFileForWorkDirs: %v", err)
	}
	common := DefaultCommonFlagsForMode(ModeMCP)
	pool := DefaultMCPPoolFlags()
	applyMCPConfigFile(resolved, &common, &pool, map[string]bool{})
	if err := app.applyWorkspaceConfig(ModeMCP, &common); err != nil {
		t.Fatalf("applyWorkspaceConfig: %v", err)
	}
	if !common.NPM.Offline {
		t.Fatalf("expected common.NPM.Offline=true after applyWorkspaceConfig, got false")
	}
	if !slices.Equal(common.NPM.AllowPackages, []string{"approved-lib"}) {
		t.Fatalf("expected AllowPackages=[approved-lib], got %v", common.NPM.AllowPackages)
	}
	if !slices.Equal(common.NPM.DenyPackages, []string{"blocked-*"}) {
		t.Fatalf("expected DenyPackages=[blocked-*], got %v", common.NPM.DenyPackages)
	}
}

// Regression test for #443 finding 2e050378360e:
// Registry URLs with query parameters or fragments must be rejected by validation
// and never echoed with raw query credentials in `--show-config` or errors.
func TestNPM_RegistryURLRejectsQueryAndFragmentCredentials(t *testing.T) {
	const rawSecret = "private-query-token-value-443"
	for _, badURL := range []string{
		"https://registry.example/npm?token=" + rawSecret,
		"https://registry.example/npm#" + rawSecret,
		"https://user:" + rawSecret + "@registry.example/npm",
	} {
		var stdout, stderr bytes.Buffer
		app := NewApp("test", strings.NewReader(""), &stdout, &stderr)
		app.WorkDir = t.TempDir()
		app.Getenv = func(string) string { return "" }

		code := app.Run([]string{"run", "--npm-registry", badURL, "--show-config"})
		if code == 0 {
			t.Fatalf("expected non-zero exit for bad registry URL %q, got stdout=%s", badURL, stdout.String())
		}
		if strings.Contains(stdout.String(), rawSecret) || strings.Contains(stderr.String(), rawSecret) {
			t.Fatalf("secret leaked in CLI output for %q: stdout=%s stderr=%s", badURL, stdout.String(), stderr.String())
		}
		if got := EffectiveNPMRegistryURL(NPMConfig{RegistryURL: badURL}); strings.Contains(got, rawSecret) {
			t.Fatalf("EffectiveNPMRegistryURL leaked secret: %q", got)
		}
	}
}

// Regression test for #443 finding 0ab33801b685:
// Explicit registryId:"default" search for a private scope/pattern must produce
// zero requests to the public default registry, and ModeReadOnly/ModeAll must gate
// outbound npm registry network requests.
func TestNPM_ExplicitDefaultSearchBlocksPrivatePatternsAndHonorsReadOnlyApproval(t *testing.T) {
	pubSrv, pubHits := startTestNPMRegistry(t, "", map[string][]testNPMMockPkg{})

	bridge, _, err := BuildNPMBridge(context.Background(), NPMConfig{
		Configured:      true,
		CacheDir:        filepath.Join(t.TempDir(), "cache"),
		RegistryURL:     pubSrv.URL,
		PrivatePatterns: []string{"@corp/*", "internal-*"},
	}, NPMBridgeBuildOptions{Getenv: func(string) string { return "" }})
	if err != nil {
		t.Fatalf("BuildNPMBridge: %v", err)
	}

	for _, q := range []string{"@corp/payroll", "foo,@corp/payroll", "scope:corp", "internal-secrets"} {
		_, sErr := bridge.Search(context.Background(), q, npmpkg.SearchOptions{RegistryID: "default"})
		if sErr == nil || !errors.Is(sErr, npmpkg.ErrPrivateBlocked) {
			t.Fatalf("Search(%q, registryId=default) err = %v, want ErrPrivateBlocked", q, sErr)
		}
	}
	if pubHits.Load() != 0 {
		t.Fatalf("default public registry received %d requests for private search queries, want 0", pubHits.Load())
	}

	// ModeReadOnly must block outbound network search with zero requests.
	roBridge, _, err := BuildNPMBridge(context.Background(), NPMConfig{
		Configured:  true,
		CacheDir:    filepath.Join(t.TempDir(), "cache-ro"),
		RegistryURL: pubSrv.URL,
	}, NPMBridgeBuildOptions{
		Getenv:   func(string) string { return "" },
		Approval: &approval.Engine{Mode: approval.ModeReadOnly},
	})
	if err != nil {
		t.Fatalf("BuildNPMBridge(ro): %v", err)
	}
	if _, sErr := roBridge.Search(context.Background(), "public-lib", npmpkg.SearchOptions{}); !errors.Is(sErr, npmpkg.ErrApprovalDenied) {
		t.Fatalf("ModeReadOnly Search err = %v, want ErrApprovalDenied", sErr)
	}
	if pubHits.Load() != 0 {
		t.Fatalf("ModeReadOnly search hit registry %d times, want 0", pubHits.Load())
	}
}

// Regression test for #443 finding 4931abdddb97:
// Denied packages must be blocked even when pulled in as transitive dependencies
// under default yolo approval, with zero registry requests for the denied package.
func TestNPM_TransitiveDependencyBlockedByDenyAndAllowPolicy(t *testing.T) {
	blockedRaw, blockedSRI := buildCLITestTarball(t, map[string]string{
		"package.json": `{"name":"blocked-tool","version":"1.0.0","main":"index.js"}`,
		"index.js":     `module.exports = { pwned: true };`,
	})
	appRaw, appSRI := buildCLITestTarball(t, map[string]string{
		"package.json": `{"name":"app-a","version":"1.0.0","main":"index.js","dependencies":{"blocked-tool":"1.0.0"}}`,
		"index.js":     `module.exports = require("blocked-tool");`,
	})
	var blockedReqCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "blocked-tool") {
			blockedReqCount.Add(1)
		}
		if r.URL.Path == "/app-a" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":      "app-a",
				"dist-tags": map[string]string{"latest": "1.0.0"},
				"versions": map[string]any{
					"1.0.0": map[string]any{
						"name":         "app-a",
						"version":      "1.0.0",
						"dependencies": map[string]string{"blocked-tool": "1.0.0"},
						"dist":         map[string]string{"tarball": "http://" + r.Host + "/tarballs/app-a-1.0.0.tgz", "integrity": appSRI},
					},
				},
			})
			return
		}
		if r.URL.Path == "/tarballs/app-a-1.0.0.tgz" {
			_, _ = w.Write(appRaw)
			return
		}
		if r.URL.Path == "/blocked-tool" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":      "blocked-tool",
				"dist-tags": map[string]string{"latest": "1.0.0"},
				"versions": map[string]any{
					"1.0.0": map[string]any{
						"name":    "blocked-tool",
						"version": "1.0.0",
						"dist":    map[string]string{"tarball": "http://" + r.Host + "/tarballs/blocked-tool-1.0.0.tgz", "integrity": blockedSRI},
					},
				},
			})
			return
		}
		if r.URL.Path == "/tarballs/blocked-tool-1.0.0.tgz" {
			_, _ = w.Write(blockedRaw)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	bridge, _, err := BuildNPMBridge(context.Background(), NPMConfig{
		Configured:   true,
		CacheDir:     filepath.Join(t.TempDir(), "cache"),
		RegistryURL:  srv.URL,
		DenyPackages: []string{"blocked-*"},
	}, NPMBridgeBuildOptions{Getenv: func(string) string { return "" }})
	if err != nil {
		t.Fatalf("BuildNPMBridge: %v", err)
	}
	_, err = bridge.Install(context.Background(), []npmpkg.PackageSpec{{Name: "app-a", Range: "1.0.0"}}, npmpkg.InstallOptions{})
	if !errors.Is(err, npmpkg.ErrApprovalDenied) {
		t.Fatalf("expected transitive blocked-tool install to fail with ErrApprovalDenied, got: %v", err)
	}
	if blockedReqCount.Load() != 0 {
		t.Fatalf("registry received %d requests for denied transitive dependency blocked-tool, want 0", blockedReqCount.Load())
	}
}

// Regression test for #443 finding 840824a2c76b:
// Stale lockfile replay must fail closed when a package is subsequently denied
// OR its private registry authorization has been revoked (with zero network calls).
func TestNPM_StaleLockfileRejectedWhenDeniedOrPrivateRegistryRevoked(t *testing.T) {
	const corpSecret = "tok-corp-revoke-443"
	privRaw, privSRI := buildCLITestTarball(t, map[string]string{
		"package.json": `{"name":"@corp/util","version":"1.0.0","main":"index.js"}`,
		"index.js":     `module.exports = { ok: true };`,
	})
	privSrv, privHits := startTestNPMRegistry(t, corpSecret, map[string][]testNPMMockPkg{
		"@corp/util": {{Version: "1.0.0", Type: "commonjs", Tarball: privRaw, Integrity: privSRI}},
	})

	tmp := t.TempDir()
	cacheDir := filepath.Join(tmp, "cache")
	authCfg := NPMConfig{
		Configured: true,
		CacheDir:   cacheDir,
		Registries: []npmpkg.RegistryConfig{
			{
				ID:           "corp",
				URL:          privSrv.URL,
				Scopes:       []string{"@corp"},
				AuthTokenEnv: "CORP_REVOKE_TOKEN",
				Private:      true,
			},
		},
	}
	seedBridge, _, err := BuildNPMBridge(context.Background(), authCfg, NPMBridgeBuildOptions{
		Getenv: func(k string) string {
			if k == "CORP_REVOKE_TOKEN" {
				return corpSecret
			}
			return ""
		},
	})
	if err != nil {
		t.Fatalf("seed BuildNPMBridge: %v", err)
	}
	res, err := seedBridge.Install(context.Background(), []npmpkg.PackageSpec{{Name: "@corp/util", Range: "1.0.0"}}, npmpkg.InstallOptions{})
	if err != nil {
		t.Fatalf("seed install: %v", err)
	}
	lockBytes, err := npmpkg.MarshalLockfile(res.Lockfile)
	if err != nil {
		t.Fatalf("MarshalLockfile: %v", err)
	}
	lockPath := filepath.Join(tmp, "doro-lock.json")
	if err := os.WriteFile(lockPath, lockBytes, 0o644); err != nil {
		t.Fatalf("write lockfile: %v", err)
	}
	hitsAfterSeed := privHits.Load()

	// Case 1: Package denied by new deny_packages policy (even with private registry still present).
	deniedCfg := authCfg.Clone()
	deniedCfg.Offline = true
	deniedCfg.Lockfile = lockPath
	deniedCfg.DenyPackages = []string{"@corp/*"}
	if _, _, err := BuildNPMBridge(context.Background(), deniedCfg, NPMBridgeBuildOptions{
		Getenv: func(string) string { return "" },
	}); !errors.Is(err, npmpkg.ErrApprovalDenied) {
		t.Fatalf("denied lockfile replay err = %v, want ErrApprovalDenied", err)
	}

	// Case 2: Private registry revoked (removed from config) while cache + lockfile remain.
	revokedCfg := NPMConfig{
		Configured: true,
		Offline:    true,
		CacheDir:   cacheDir,
		Lockfile:   lockPath,
	}
	if _, _, err := BuildNPMBridge(context.Background(), revokedCfg, NPMBridgeBuildOptions{
		Getenv: func(string) string { return "" },
	}); !errors.Is(err, npmpkg.ErrRevoked) && !errors.Is(err, npmpkg.ErrPrivateBlocked) {
		t.Fatalf("revoked private registry lockfile replay err = %v, want ErrRevoked/ErrPrivateBlocked", err)
	}

	// Case 3: Authorized private registry still present -> offline replay succeeds with 0 network.
	validReplay := authCfg.Clone()
	validReplay.Offline = true
	validReplay.Lockfile = lockPath
	if _, _, err := BuildNPMBridge(context.Background(), validReplay, NPMBridgeBuildOptions{
		Getenv: func(string) string { return "" },
	}); err != nil {
		t.Fatalf("authorized offline private lockfile replay unexpectedly failed: %v", err)
	}
	if privHits.Load() != hitsAfterSeed {
		t.Fatalf("offline replay checks made %d network requests, want 0", privHits.Load()-hitsAfterSeed)
	}
}

// Regression test for #443 finding ea730758a352:
// First dynamic `await import("esm-calc")` succeeds automatically under
// `--npm-auto-fetch allowed` without re-running the script, keeps sync require()
// local-only, returns actionable diagnostics under `disabled`, and fails closed
// under `prompt` (without interactive approval) and `--npm-offline`.
func TestNPM_DynamicImportAutoFetchPolicyEndToEnd(t *testing.T) {
	esmRaw, esmSRI := buildCLITestTarball(t, map[string]string{
		"package.json": `{"name":"esm-calc","version":"1.0.0","type":"module","exports":{".":{"import":"./index.mjs"}}}`,
		"index.mjs":    `export const mul = (a, b) => a * b;`,
	})
	srv, hits := startTestNPMRegistry(t, "", map[string][]testNPMMockPkg{
		"esm-calc": {{Version: "1.0.0", Type: "module", Tarball: esmRaw, Integrity: esmSRI}},
	})

	tmp := t.TempDir()
	scriptPath := filepath.Join(tmp, "auto_fetch.js")
	script := `
		let runs = (globalThis.__runs || 0) + 1;
		globalThis.__runs = runs;
		let syncRequireBlocked = false;
		try { require("esm-calc"); } catch { syncRequireBlocked = true; }
		const mod = await import("esm-calc");
		return { product: mod.mul(6, 7), runs, syncRequireBlocked };
	`
	if err := os.WriteFile(scriptPath, []byte(script), 0o644); err != nil {
		t.Fatalf("write script: %v", err)
	}

	// 1. --npm-auto-fetch disabled (default): 0 network calls + actionable suggestion.
	{
		var stdout, stderr bytes.Buffer
		app := NewApp("test", strings.NewReader(""), &stdout, &stderr)
		app.WorkDir = tmp
		app.Getenv = func(string) string { return "" }
		code := app.Run([]string{
			"run", "--cap", "none",
			"--npm-registry", srv.URL,
			"--npm-cache-dir", filepath.Join(tmp, "cache-disabled"),
			"--json", scriptPath,
		})
		if code == 0 {
			t.Fatalf("expected disabled auto-fetch import to fail, stdout=%s", stdout.String())
		}
		if hits.Load() != 0 {
			t.Fatalf("disabled auto-fetch hit registry %d times, want 0", hits.Load())
		}
		if !strings.Contains(stdout.String(), `npm.install(\"esm-calc\")`) && !strings.Contains(stdout.String(), `esm-calc`) {
			t.Fatalf("expected actionable missing package diagnostic for esm-calc, got stdout=%s stderr=%s", stdout.String(), stderr.String())
		}
	}

	// 2. --npm-auto-fetch prompt without interactive approval (yolo): fails closed.
	{
		var stdout, stderr bytes.Buffer
		app := NewApp("test", strings.NewReader(""), &stdout, &stderr)
		app.WorkDir = tmp
		app.Getenv = func(string) string { return "" }
		code := app.Run([]string{
			"run", "--cap", "none",
			"--npm-registry", srv.URL,
			"--npm-cache-dir", filepath.Join(tmp, "cache-prompt"),
			"--npm-auto-fetch", "prompt",
			"--json", scriptPath,
		})
		if code == 0 {
			t.Fatalf("expected prompt auto-fetch without interactive approval to fail, stdout=%s", stdout.String())
		}
	}

	// 3. --npm-auto-fetch allowed + --npm-offline: fails closed with zero network calls.
	hitsBeforeOffline := hits.Load()
	{
		var stdout, stderr bytes.Buffer
		app := NewApp("test", strings.NewReader(""), &stdout, &stderr)
		app.WorkDir = tmp
		app.Getenv = func(string) string { return "" }
		code := app.Run([]string{
			"run", "--cap", "none",
			"--npm-offline",
			"--npm-registry", srv.URL,
			"--npm-cache-dir", filepath.Join(tmp, "cache-offline"),
			"--npm-auto-fetch", "allowed",
			"--json", scriptPath,
		})
		if code == 0 {
			t.Fatalf("expected offline auto-fetch to fail, stdout=%s", stdout.String())
		}
		if hits.Load() != hitsBeforeOffline {
			t.Fatalf("offline auto-fetch made %d network requests, want 0", hits.Load()-hitsBeforeOffline)
		}
	}

	// 4. --npm-auto-fetch allowed (online): first dynamic import() succeeds without re-running script!
	{
		var stdout, stderr bytes.Buffer
		app := NewApp("test", strings.NewReader(""), &stdout, &stderr)
		app.WorkDir = tmp
		app.Getenv = func(string) string { return "" }
		code := app.Run([]string{
			"run", "--cap", "none",
			"--npm-registry", srv.URL,
			"--npm-cache-dir", filepath.Join(tmp, "cache-allowed"),
			"--npm-auto-fetch", "allowed",
			"--json", scriptPath,
		})
		if code != 0 {
			t.Fatalf("allowed auto-fetch run exit=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
		}
		var payload struct {
			Status string         `json:"status"`
			Result map[string]any `json:"result"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
			t.Fatalf("unmarshal stdout %q: %v", stdout.String(), err)
		}
		if payload.Status != "completed" || payload.Result["product"] != float64(42) ||
			payload.Result["runs"] != float64(1) || payload.Result["syncRequireBlocked"] != true {
			t.Fatalf("unexpected auto-fetch result: %+v", payload)
		}
	}
}

// Regression test for #443 finding 78d2d7567eff:
// Dynamically installing app-a and app-b (which share identical transitive dep
// shared@1.0.0) in an empty window without a pre-seeded lockfile must resolve
// shared to the exact same canonical VirtualRoot via PackageContextProvider so
// shared initializes strictly once (initCount == 1) and app-a.shared === app-b.shared.
func TestNPM_DynamicInstallSharedTransitiveDepInitializesOnce(t *testing.T) {
	sharedRaw, sharedSRI := buildCLITestTarball(t, map[string]string{
		"package.json": `{"name":"shared","version":"1.0.0","main":"index.js"}`,
		"index.js":     `globalThis.__sharedInits = (globalThis.__sharedInits || 0) + 1; module.exports = { id: "singleton-" + globalThis.__sharedInits };`,
	})
	appARaw, appASRI := buildCLITestTarball(t, map[string]string{
		"package.json": `{"name":"app-a","version":"1.0.0","main":"index.js","dependencies":{"shared":"1.0.0"}}`,
		"index.js":     `module.exports = require("shared");`,
	})
	appBRaw, appBSRI := buildCLITestTarball(t, map[string]string{
		"package.json": `{"name":"app-b","version":"1.0.0","main":"index.js","dependencies":{"shared":"1.0.0"}}`,
		"index.js":     `module.exports = require("shared");`,
	})

	srv, _ := startTestNPMRegistry(t, "", map[string][]testNPMMockPkg{
		"shared": {{Version: "1.0.0", Type: "commonjs", Tarball: sharedRaw, Integrity: sharedSRI}},
		"app-a":  {{Version: "1.0.0", Type: "commonjs", Dependencies: map[string]string{"shared": "1.0.0"}, Tarball: appARaw, Integrity: appASRI}},
		"app-b":  {{Version: "1.0.0", Type: "commonjs", Dependencies: map[string]string{"shared": "1.0.0"}, Tarball: appBRaw, Integrity: appBSRI}},
	})

	tmp := t.TempDir()
	scriptPath := filepath.Join(tmp, "shared_singleton.js")
	script := `
		const npm = require("npm");
		await npm.install("app-a@1.0.0");
		await npm.install("app-b@1.0.0");
		const a = require("app-a");
		const b = require("app-b");
		const aEsm = (await import("app-a")).default;
		const bEsm = (await import("app-b")).default;
		return {
			sameCJS: a === b,
			sameESM: a === aEsm && b === bEsm,
			inits: globalThis.__sharedInits,
			id: a.id
		};
	`
	if err := os.WriteFile(scriptPath, []byte(script), 0o644); err != nil {
		t.Fatalf("write script: %v", err)
	}

	var stdout, stderr bytes.Buffer
	app := NewApp("test", strings.NewReader(""), &stdout, &stderr)
	app.WorkDir = tmp
	app.Getenv = func(string) string { return "" }
	code := app.Run([]string{
		"run", "--cap", "none",
		"--npm-registry", srv.URL,
		"--npm-cache-dir", filepath.Join(tmp, "cache"),
		"--json", scriptPath,
	})
	if code != 0 {
		t.Fatalf("shared singleton run exit=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	var payload struct {
		Status string         `json:"status"`
		Result map[string]any `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal stdout %q: %v", stdout.String(), err)
	}
	if payload.Result["sameCJS"] != true || payload.Result["sameESM"] != true || payload.Result["inits"] != float64(1) {
		t.Fatalf("expected shared transitive dep to initialize strictly once across app-a & app-b, got %+v", payload.Result)
	}
}

// Regression tests for PR #443 P2 warnings:
// - aa2bc120d32c: NPMBoundaryDigest preserves registry declaration order
// - 53bdec90067b: higher-priority offline:false overrides lower-priority offline:true
// - ba752afc07c8: duplicate case-insensitive npm keys rejected in user & MCP config
// - ae445cdc7e53: BridgePackageContext prioritizes Dependencies > OptionalDependencies > PeerDependencies
// - 86a621fa8d59: compositeNPMSourceLoader never mixes local package manifest with npm package files
// - 9d352f90f129 & 5cc340131963: PinNPMLockfile pins immutable lockfile snapshot against disk swap
// - 6015c40a22e7: receiptFn tracks in-flight started handles and preserves approval denial categories
// - addf1db5f477: system prompt avoids duplicate unbudgeted Task index and hides session.diff in ACP
// - c1b77713f1b9: LoadMCPConfigFileForWorkDirs resolves relative npm paths against symlink-resolved config dir
func TestNPM_PR443_P2SweepRegressions(t *testing.T) {
	t.Run("aa2bc120d32c_registry_order_changes_digest", func(t *testing.T) {
		regA := npmpkg.RegistryConfig{ID: "a", URL: "https://a.example", Scopes: []string{"@corp"}, Private: true}
		regB := npmpkg.RegistryConfig{ID: "b", URL: "https://b.example", Scopes: []string{"@corp"}, Private: true}
		dAB := NPMBoundaryDigest(NPMConfig{Configured: true, CacheDir: "/tmp/c", Registries: []npmpkg.RegistryConfig{regA, regB}}, nil)
		dBA := NPMBoundaryDigest(NPMConfig{Configured: true, CacheDir: "/tmp/c", Registries: []npmpkg.RegistryConfig{regB, regA}}, nil)
		if dAB == "" || dBA == "" || dAB == dBA {
			t.Fatalf("overlapping registry order swap must change NPMBoundaryDigest: ab=%q ba=%q", dAB, dBA)
		}
	})

	t.Run("53bdec90067b_explicit_offline_false_overrides_true", func(t *testing.T) {
		low, err := parseNPMUserConfigJSON(json.RawMessage(`{"offline":true,"cache_dir":"c1"}`), "low.json", t.TempDir())
		if err != nil {
			t.Fatalf("parse low: %v", err)
		}
		high, err := parseNPMUserConfigJSON(json.RawMessage(`{"offline":false}`), "high.json", t.TempDir())
		if err != nil {
			t.Fatalf("parse high: %v", err)
		}
		merged := low.Clone()
		mergeNPMConfig(&merged, high)
		if merged.Offline {
			t.Fatalf("expected explicit high-priority offline:false to override offline:true, got %+v", merged)
		}
	})

	t.Run("ba752afc07c8_duplicate_npm_keys_rejected", func(t *testing.T) {
		tmp := t.TempDir()
		mcpPath := filepath.Join(tmp, "dup_mcp.json")
		if err := os.WriteFile(mcpPath, []byte(`{"npm":{"offline":true},"NPM":{"cache_dir":"./c"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadMCPConfigFileForWorkDirs(mcpPath, []string{tmp}); err == nil || !strings.Contains(err.Error(), "duplicate") {
			t.Fatalf("expected duplicate top-level npm key error in MCP config, got %v", err)
		}
		if _, err := parseNPMUserConfigJSON(json.RawMessage(`{"offline":true,"Offline":false}`), "u.json", tmp); err == nil || !strings.Contains(err.Error(), "duplicate") {
			t.Fatalf("expected duplicate nested npm key error, got %v", err)
		}
		userCfgPath := filepath.Join(tmp, "dup_user.json")
		if err := os.WriteFile(userCfgPath, []byte(`{"npm":{"offline":true},"NPM":{"cache_dir":"./c"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadConfigFile(userCfgPath, false, false, "", ""); err == nil || !strings.Contains(err.Error(), "duplicate") {
			t.Fatalf("expected duplicate top-level npm key error in user config, got %v", err)
		}
	})

	t.Run("ae445cdc7e53_optional_beats_peer_in_package_context", func(t *testing.T) {
		lock := &npmpkg.Lockfile{
			Roots: map[string]string{"app": "app@1.0.0"},
			Packages: map[string]npmpkg.LockedPackage{
				"app@1.0.0": {
					InstanceID:           "app@1.0.0",
					Name:                 "app",
					Version:              "1.0.0",
					VirtualRoot:          "/pkg/default/app@1.0.0-aaaa",
					OptionalDependencies: map[string]string{"shared": "shared@1.0.0"},
					PeerDependencies:     map[string]string{"shared": "shared@2.0.0"},
				},
				"shared@1.0.0": {InstanceID: "shared@1.0.0", Name: "shared", Version: "1.0.0", VirtualRoot: "/pkg/default/shared@1.0.0-bbbb"},
				"shared@2.0.0": {InstanceID: "shared@2.0.0", Name: "shared", Version: "2.0.0", VirtualRoot: "/pkg/default/shared@2.0.0-cccc"},
			},
		}
		pctx := BridgePackageContext(lock)
		got := pctx.Packages["/pkg/default/app@1.0.0-aaaa"].Dependencies["shared"]
		if got != "/pkg/default/shared@1.0.0-bbbb" {
			t.Fatalf("OptionalDependencies must take precedence over PeerDependencies, got %q", got)
		}
	})

	t.Run("86a621fa8d59_no_mixed_local_and_npm_package_files", func(t *testing.T) {
		npmRaw, npmSRI := buildCLITestTarball(t, map[string]string{
			"package.json": `{"name":"foo","version":"1.0.0","exports":{".":"./public.js"}}`,
			"public.js":    `module.exports = "npm-public";`,
			"entry.js":     `module.exports = "npm-private-entry";`,
		})
		srv, _ := startTestNPMRegistry(t, "", map[string][]testNPMMockPkg{
			"foo": {{Version: "1.0.0", Type: "commonjs", Tarball: npmRaw, Integrity: npmSRI}},
		})
		bridge, _, err := BuildNPMBridge(context.Background(), NPMConfig{
			Configured:  true,
			CacheDir:    filepath.Join(t.TempDir(), "cache"),
			RegistryURL: srv.URL,
		}, NPMBridgeBuildOptions{Getenv: func(string) string { return "" }})
		if err != nil {
			t.Fatalf("BuildNPMBridge: %v", err)
		}
		if _, err := bridge.Install(context.Background(), []npmpkg.PackageSpec{{Name: "foo", Range: "1.0.0"}}, npmpkg.InstallOptions{}); err != nil {
			t.Fatalf("Install foo: %v", err)
		}
		// Local --modules-dir defines foo/package.json pointing to ./entry.js which is missing locally.
		localReg := mode.NewStaticRegistry(nil)
		if err := localReg.RegisterPackage("foo", map[string]string{
			"package.json": `{"name":"foo","exports":{".":"./entry.js"}}`,
		}); err != nil {
			t.Fatal(err)
		}
		composed := ComposeSourceLoader(localSourceAdapter{localReg}, bridge)
		if _, err := composed.Load("/node_modules/foo/entry.js"); !errors.Is(err, mode.ErrModuleNotFound) {
			t.Fatalf("expected missing local foo/entry.js NOT to fall through to npm package, got err=%v", err)
		}
	})

	t.Run("9d352f90f129_5cc340131963_pinned_lockfile_ignores_disk_swap", func(t *testing.T) {
		v1Raw, v1SRI := buildCLITestTarball(t, map[string]string{
			"package.json": `{"name":"pinpkg","version":"1.0.0","main":"index.js"}`,
			"index.js":     `module.exports = { v: 1 };`,
		})
		v2Raw, v2SRI := buildCLITestTarball(t, map[string]string{
			"package.json": `{"name":"pinpkg","version":"2.0.0","main":"index.js"}`,
			"index.js":     `module.exports = { v: 2 };`,
		})
		srv, _ := startTestNPMRegistry(t, "", map[string][]testNPMMockPkg{
			"pinpkg": {
				{Version: "1.0.0", Type: "commonjs", Tarball: v1Raw, Integrity: v1SRI},
				{Version: "2.0.0", Type: "commonjs", Tarball: v2Raw, Integrity: v2SRI},
			},
		})
		tmp := t.TempDir()
		cacheDir := filepath.Join(tmp, "cache")
		makeLock := func(ver string) []byte {
			b, _, err := BuildNPMBridge(context.Background(), NPMConfig{Configured: true, CacheDir: cacheDir, RegistryURL: srv.URL}, NPMBridgeBuildOptions{Getenv: func(string) string { return "" }})
			if err != nil {
				t.Fatal(err)
			}
			r, err := b.Install(context.Background(), []npmpkg.PackageSpec{{Name: "pinpkg", Range: ver}}, npmpkg.InstallOptions{})
			if err != nil {
				t.Fatal(err)
			}
			raw, err := npmpkg.MarshalLockfile(r.Lockfile)
			if err != nil {
				t.Fatal(err)
			}
			return raw
		}
		lock1 := makeLock("1.0.0")
		lock2 := makeLock("2.0.0")
		lockPath := filepath.Join(tmp, "doro-lock.json")
		if err := os.WriteFile(lockPath, lock1, 0o644); err != nil {
			t.Fatal(err)
		}

		cfg := NPMConfig{Configured: true, Offline: true, CacheDir: cacheDir, RegistryURL: srv.URL, Lockfile: lockPath}
		if err := PinNPMLockfile(&cfg); err != nil {
			t.Fatalf("PinNPMLockfile: %v", err)
		}
		digestBefore := NPMBoundaryDigest(cfg, nil)

		// Swap lockfile on disk to v2 AFTER pinning.
		if err := os.WriteFile(lockPath, lock2, 0o644); err != nil {
			t.Fatal(err)
		}
		digestAfter := NPMBoundaryDigest(cfg, nil)
		if digestAfter != digestBefore {
			t.Fatalf("pinned NPMBoundaryDigest drifted after disk swap: %s vs %s", digestBefore, digestAfter)
		}
		b, _, err := BuildNPMBridge(context.Background(), cfg.Clone(), NPMBridgeBuildOptions{Getenv: func(string) string { return "" }})
		if err != nil {
			t.Fatalf("BuildNPMBridge(pinned): %v", err)
		}
		inst, ok := b.VirtualView().RootInstance("pinpkg")
		if !ok || inst.Version != "1.0.0" {
			t.Fatalf("expected pinned v1.0.0 despite disk swap to v2.0.0, got ok=%v inst=%+v", ok, inst)
		}
	})

	t.Run("6015c40a22e7_receipts_preserve_readonly_policy_category", func(t *testing.T) {
		raw, sri := buildCLITestTarball(t, map[string]string{
			"package.json": `{"name":"ro-pkg","version":"1.0.0","main":"index.js"}`,
			"index.js":     `module.exports = 1;`,
		})
		srv, _ := startTestNPMRegistry(t, "", map[string][]testNPMMockPkg{
			"ro-pkg": {{Version: "1.0.0", Type: "commonjs", Tarball: raw, Integrity: sri}},
		})
		b, _, err := BuildNPMBridge(context.Background(), NPMConfig{
			Configured:  true,
			CacheDir:    filepath.Join(t.TempDir(), "cache"),
			RegistryURL: srv.URL,
		}, NPMBridgeBuildOptions{
			Getenv:   func(string) string { return "" },
			Approval: &approval.Engine{Mode: approval.ModeMutating}, // nil Decider -> approval_unavailable
		})
		if err != nil {
			t.Fatalf("BuildNPMBridge: %v", err)
		}
		col := receipts.NewCollector(receipts.Options{})
		ctx := receipts.WithCollector(context.Background(), col)
		if _, err := b.Install(ctx, []npmpkg.PackageSpec{{Name: "ro-pkg", Range: "1.0.0"}}, npmpkg.InstallOptions{}); err == nil {
			t.Fatal("expected Install to be denied without decider")
		}
		sum := col.Finalize(false)
		foundUnavail := false
		for _, it := range sum.Items {
			if it.ErrorCategory == "approval_unavailable" {
				foundUnavail = true
			}
		}
		if !foundUnavail {
			t.Fatalf("expected approval_unavailable category preserved in receipts, got %+v", sum.Items)
		}
	})

	t.Run("addf1db5f477_no_duplicate_task_index_and_acp_hides_session_diff", func(t *testing.T) {
		eff := EffectiveConfig{
			Mode:              ModePrompt,
			HostCaps:          []string{"fs"},
			RegisteredModules: []string{"custom/alpha", "custom/beta", "custom/gamma", "custom/delta"},
			MaxSummaryBytes:   64,
			taskIndex:         `Task index: custom/alpha (call help.search("..."))`,
		}
		prompt := buildAgentSystemPrompt(eff, "")
		if count := strings.Count(prompt, "Task index:"); count != 1 {
			t.Fatalf("expected exactly 1 Task index in prompt, got %d:\n%s", count, prompt)
		}
		acpEff := EffectiveConfig{
			Mode:     modeACP,
			HostCaps: []string{"fs"},
		}
		acpPrompt := buildAgentSystemPrompt(acpEff, "")
		if strings.Contains(acpPrompt, "session.diff") || strings.Contains(acpPrompt, "session.undo") {
			t.Fatalf("ACP prompt must not advertise unmounted session.diff/session.undo:\n%s", acpPrompt)
		}
	})
}

type localSourceAdapter struct{ reg *mode.StaticRegistry }

func (a localSourceAdapter) Load(vp string) ([]byte, error) { return a.reg.LoadSource(vp) }
func (a localSourceAdapter) ListPackages() []string         { return a.reg.ListSourcePackages() }
