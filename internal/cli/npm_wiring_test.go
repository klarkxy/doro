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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/npmpkg"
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
		<-serveDone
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
