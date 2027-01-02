package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/doro/desktop/internal/filedialog"
	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/cli"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/window"
	"github.com/klarkxy/doro/mode"
)

func awaitCondition(t *testing.T, tt *ui.Tester, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() && time.Now().Before(deadline) {
		tt.Frame()
		time.Sleep(10 * time.Millisecond)
	}
	tt.Frame()
	if !cond() {
		t.Fatalf("timed out waiting for %s; texts=%.1200s", desc, strings.Join(tt.Texts(), " | "))
	}
}

func TestWave3_OnboardingFirstRunProbeSaveAndPreserveUnknownFields(t *testing.T) {
	const (
		badSecret  = "sk-onboarding-bad-111222"
		goodSecret = "sk-onboarding-good-333444"
		origSecret = "sk-onboarding-orig-000111"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		auth := r.Header.Get("Authorization")
		if auth != "Bearer "+goodSecret {
			http.Error(w, `{"error":"invalid api key"}`, http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"mock-alpha"},{"id":"mock-beta"}]}`))
	}))
	t.Cleanup(srv.Close)

	dir, home := t.TempDir(), t.TempDir()
	cfgPath := filepath.Join(home, ".doro", "config.json")

	open := configured(func(app *cli.App) {
		if _, statErr := os.Stat(cfgPath); statErr == nil {
			app.LLMClient = mockAgent()
		}
		app.Getenv = func(k string) string {
			switch k {
			case "HOME", "USERPROFILE", "APPDATA", "XDG_CONFIG_HOME":
				return home
			}
			return ""
		}
	}, "--workdir", dir, "--confine-workdir")

	a, err := workspaceWith(dir, "", open)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	a.autoOfferOnboarding = true
	a.probeHTTPClient = srv.Client()
	a.configPathFn = func() string { return cfgPath }

	tt := ui.NewTester(a.view, 1200, 820)
	t.Cleanup(tt.Close)
	tt.Advance(300 * time.Millisecond)

	// 1. Clean empty profile auto-offers welcoming onboarding dialog.
	awaitCondition(t, tt, 3*time.Second, "auto-offered onboarding dialog", func() bool {
		return a.onboardingOpen.Peek()
	})
	if !tt.HasText("模型与提供商配置") {
		t.Fatalf("expected onboarding dialog title, got %v", tt.Texts())
	}

	// 2. One-click "进入纯 JS 模式" dismisses onboarding and keeps pure JS working.
	if err := tt.Click("进入纯 JS 模式"); err != nil {
		t.Fatalf("click pure-js skip: %v", err)
	}
	tt.Advance(200 * time.Millisecond)
	if a.onboardingOpen.Peek() {
		t.Fatal("onboarding dialog remained open after clicking 进入纯 JS 模式")
	}
	p0 := a.active()
	runLine(t, tt, p0, "40 + 2")
	if !tt.HasExactText("42") {
		t.Fatalf("pure JS execution broken after skipping onboarding: %v", tt.Texts())
	}

	// 3. Seed an existing valid config.json with extra/unknown fields.
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	origPayload := map[string]any{
		"protocol":              "openai",
		"model":                 "original-model",
		"api_key":               origSecret,
		"base_url":              srv.URL + "/v1",
		"host_caps":             map[string]any{"interactive": []string{"fs", "exec"}},
		"extra_secret_env_vars": []string{"CUSTOM_DEPLOY_KEY"},
		"model_options":         map[string]any{"mock-alpha": map[string]any{"max_tokens": 2048}},
		"custom_user_note":      "keep-me-intact",
	}
	origRaw, _ := json.MarshalIndent(origPayload, "", "  ")
	if err := os.WriteFile(cfgPath, origRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	// 4. Failed connection test (401) MUST show actionable error, scrub key, and NEVER overwrite config.json.
	a.openOnboardingDialog()
	tt.Frame()
	a.onboarding.baseURL.Set(srv.URL + "/v1")
	a.onboarding.apiKey.Set(badSecret)
	tt.Frame()
	if err := tt.Click("测试连接"); err != nil {
		t.Fatalf("click test connection: %v", err)
	}
	awaitCondition(t, tt, 5*time.Second, "failed connection probe", func() bool {
		return !a.onboarding.testing.Peek() && a.onboarding.errText.Peek() != ""
	})
	if !strings.Contains(a.onboarding.errText.Peek(), "401") {
		t.Fatalf("expected actionable 401 diagnostic, got %q", a.onboarding.errText.Peek())
	}
	if tt.HasText(badSecret) || strings.Contains(a.onboarding.errText.Peek(), badSecret) {
		t.Fatalf("failed probe leaked bad API key literal")
	}
	afterFailRaw, _ := os.ReadFile(cfgPath)
	if string(afterFailRaw) != string(origRaw) {
		t.Fatalf("failed connection test mutated existing config.json!")
	}

	// 5. Corrupted config.json MUST NOT be silently overwritten without explicit backup action.
	if err := os.WriteFile(cfgPath, []byte(`{"api_key":"broken", bad_json}`), 0o600); err != nil {
		t.Fatal(err)
	}
	a.onboarding.modelID.Set("mock-beta")
	a.onboarding.apiKey.Set(goodSecret)
	if err := a.saveOnboardingConfig(false); err == nil {
		t.Fatal("expected saveOnboardingConfig(false) to refuse corrupt config.json")
	}
	if a.onboarding.corruptPath.Peek() == "" {
		t.Fatal("expected corruptPath to be populated for backup action")
	}
	if err := a.saveOnboardingConfig(true); err != nil {
		t.Fatalf("backup & rewrite corrupt config failed: %v", err)
	}
	matches, _ := filepath.Glob(cfgPath + ".corrupt-*.bak")
	if len(matches) == 0 {
		t.Fatalf("expected backup file for corrupted config.json")
	}

	// 6. Restore unknown-field config.json, run live probe -> select mock-beta -> save atomically preserving unknown fields!
	if err := os.WriteFile(cfgPath, origRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	a.openOnboardingDialog()
	tt.Frame()
	a.onboarding.baseURL.Set(srv.URL + "/v1")
	a.onboarding.apiKey.Set(goodSecret)
	a.onboarding.modelID.Set("")
	tt.Frame()
	if err := tt.Click("测试连接"); err != nil {
		t.Fatalf("click good test connection: %v", err)
	}
	awaitCondition(t, tt, 5*time.Second, "successful connection probe", func() bool {
		return !a.onboarding.testing.Peek() && a.onboarding.testOK.Peek()
	})
	if len(a.onboarding.fetchedModels.Peek()) != 2 {
		t.Fatalf("expected 2 fetched models, got %v", a.onboarding.fetchedModels.Peek())
	}
	a.onboarding.modelID.Set("mock-beta")
	tt.Frame()
	if err := tt.Click("保存并应用"); err != nil {
		t.Fatalf("click save onboarding: %v", err)
	}
	tt.Advance(400 * time.Millisecond)

	if a.onboarding.apiKey.Peek() != "" {
		t.Fatal("API key signal was not cleared from memory after save")
	}
	if tt.HasText(goodSecret) {
		t.Fatal("saved API key leaked into visible UI text")
	}
	savedRaw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read saved config: %v", err)
	}
	var saved map[string]any
	if err := json.Unmarshal(savedRaw, &saved); err != nil {
		t.Fatalf("saved config invalid JSON: %v", err)
	}
	if saved["model"] != "mock-beta" || saved["api_key"] != goodSecret {
		t.Fatalf("saved model/key mismatch: model=%v", saved["model"])
	}
	if saved["custom_user_note"] != "keep-me-intact" || saved["host_caps"] == nil || saved["extra_secret_env_vars"] == nil || saved["model_options"] == nil {
		t.Fatalf("saveOnboardingConfig dropped existing unknown/advanced fields: %s", string(savedRaw))
	}
	// Newly opened window should have model mock-beta ready while original p0 stays intact!
	if cur := a.active(); cur.id == p0.id || cur.model.Peek() != "mock-beta" {
		t.Fatalf("expected newly configured window with model mock-beta, got id=%q model=%q", cur.id, cur.model.Peek())
	}
}

func TestWave3_NativeFolderPickerHookCancelAndFallback(t *testing.T) {
	root := t.TempDir()
	projInit := filepath.Join(root, "proj-init")
	projPicked := filepath.Join(root, "proj-picked")
	projManual := filepath.Join(root, "proj-manual")
	for _, d := range []string{projInit, projPicked, projManual} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	var nextPath string
	var nextCancelled bool
	var nextErr error
	restoreHook := filedialog.SetPickFolderHook(func(_ context.Context, _ filedialog.Options) (string, bool, error) {
		return nextPath, nextCancelled, nextErr
	})
	t.Cleanup(restoreHook)

	a, err := newWorkspace(projInit, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	tt := ui.NewTester(a.view, 1180, 760)
	t.Cleanup(tt.Close)
	tt.Advance(250 * time.Millisecond)

	if err := tt.Click("添加项目"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(150 * time.Millisecond)

	if filedialog.Supported() {
		// 1. Pick folder succeeds -> populates input -> clicking 添加项目 authorizes it.
		nextPath, nextCancelled, nextErr = projPicked, false, nil
		if err := tt.Click("浏览文件夹…"); err != nil {
			t.Fatalf("click browse folder: %v", err)
		}
		awaitCondition(t, tt, 3*time.Second, "picked folder populated", func() bool {
			return !a.pickingFolder.Peek() && a.addProjectInput.Peek() == projPicked
		})
		if err := tt.Click("添加项目"); err != nil {
			t.Fatal(err)
		}
		tt.Advance(200 * time.Millisecond)
		if a.projectByID(projectIDForDir(projPicked)) == nil {
			t.Fatalf("picked project %s was not authorized", projPicked)
		}

		// 2. Cancelled dialog clears cleanly with zero error.
		if err := tt.Click("添加项目"); err != nil {
			t.Fatal(err)
		}
		tt.Advance(150 * time.Millisecond)
		nextPath, nextCancelled, nextErr = "", true, nil
		if err := tt.Click("浏览文件夹…"); err != nil {
			t.Fatal(err)
		}
		awaitCondition(t, tt, 3*time.Second, "cancelled folder picker settled", func() bool {
			return !a.pickingFolder.Peek()
		})
		if a.addProjectErr.Peek() != "" {
			t.Fatalf("cancelled folder picker produced error: %q", a.addProjectErr.Peek())
		}

		// 3. Unsupported dialog shows graceful message and preserves manual text input fallback.
		nextPath, nextCancelled, nextErr = "", false, filedialog.ErrUnsupported
		if err := tt.Click("浏览文件夹…"); err != nil {
			t.Fatal(err)
		}
		awaitCondition(t, tt, 3*time.Second, "unsupported folder picker message", func() bool {
			return !a.pickingFolder.Peek() && a.addProjectErr.Peek() != ""
		})
	}

	// Manual text path fallback always works cleanly.
	a.addProjectInput.Set(projManual)
	tt.Frame()
	if err := tt.Click("添加项目"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(200 * time.Millisecond)
	if a.projectByID(projectIDForDir(projManual)) == nil {
		t.Fatalf("manual fallback project %s was not added", projManual)
	}
}

func TestWave3_DiffViewerPerFileUndoAndConflictProtection(t *testing.T) {
	wsDir := t.TempDir()
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, "go.mod"), []byte("module example.com/demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "AGENTS.md"), []byte("Always keep tests fast.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fileA := filepath.Join(wsDir, "a.txt")
	fileB := filepath.Join(wsDir, "b.txt")
	if err := os.WriteFile(fileA, []byte("orig-a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fileB, []byte("orig-b\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	a, _ := configuredModelWorkspace(t, wsDir, home, nil, nil, "--cap", "fs,exec,env")
	tt := ui.NewTester(a.view, 1220, 820)
	t.Cleanup(tt.Close)
	tt.Advance(300 * time.Millisecond)

	p := a.active()
	// Header context strip must surface AGENTS.md rule status & effective HostCaps/approval.
	if !tt.HasText("AGENTS.md · 1 份规则") {
		t.Fatalf("header strip missing AGENTS.md status: %.900s", strings.Join(tt.Texts(), " | "))
	}

	// Execute two file edits via JS; approve each dispatch-time action confirmation card.
	p.draft.Set(`const fsp = require("node:fs/promises"); await fsp.writeFile("a.txt", "changed-a\n"); await fsp.writeFile("b.txt", "changed-b\n"); "done"`)
	tt.Frame()
	a.submit(p)

	var prevWait *interaction
	for i := 0; i < 2; i++ {
		awaitUI(t, tt, p, func() bool {
			cur := p.waiting.Peek()
			return cur != nil && cur != prevWait && cur.actionApproval != nil
		})
		prevWait = p.waiting.Peek()
		if err := tt.Click("允许本次"); err != nil {
			t.Fatalf("approve fs.write #%d: %v", i+1, err)
		}
		tt.Frame()
	}
	waitIdle(t, tt, p)
	tt.Advance(200 * time.Millisecond)

	// Receipt badge ("2 修改") & live fileDiffs (2 files) must be populated.
	if len(p.fileDiffs.Peek()) != 2 {
		t.Fatalf("expected 2 tracked file diffs, got %d", len(p.fileDiffs.Peek()))
	}
	if !tt.HasText("2 修改") {
		t.Fatalf("expected compact receipt badge '2 修改' in transcript: %.1000s", strings.Join(tt.Texts(), " | "))
	}

	// Preserve uncommitted user draft across opening diff panel and per-file undo!
	const keptDraft = "const userDraftUntouched = 123"
	p.draft.Set(keptDraft)
	tt.Frame()

	// Open "本次变更" panel and inspect diffs.
	a.openDiffPanel(p, "a.txt")
	tt.Advance(250 * time.Millisecond)
	if !tt.HasText("本次变更（2 个文件）") || !tt.HasText("+changed-a") {
		t.Fatalf("diff panel missing expected unified diff: %.1000s", strings.Join(tt.Texts(), " | "))
	}

	// Click per-file "撤销此文件更改" on a.txt -> approve session.undo -> a.txt reverts cleanly!
	if err := tt.Click("撤销此文件更改"); err != nil {
		t.Fatalf("click undo a.txt: %v", err)
	}
	awaitUI(t, tt, p, func() bool {
		return p.waiting.Peek() != nil && p.waiting.Peek().actionApproval != nil
	})
	if err := tt.Click("允许本次"); err != nil {
		t.Fatalf("approve undo a.txt: %v", err)
	}
	waitIdle(t, tt, p)
	tt.Advance(250 * time.Millisecond)

	if got, _ := os.ReadFile(fileA); string(got) != "orig-a\n" {
		t.Fatalf("a.txt after per-file undo = %q, want orig-a\\n", string(got))
	}
	if p.draft.String() != keptDraft {
		t.Fatalf("per-file undo clobbered user draft: got %q want %q", p.draft.String(), keptDraft)
	}
	if len(p.fileDiffs.Peek()) != 1 || p.fileDiffs.Peek()[0].Path != "b.txt" {
		t.Fatalf("expected only b.txt remaining in diffs, got %+v", p.fileDiffs.Peek())
	}

	// Externally edit b.txt on disk -> Undo MUST surface ErrUndoConflict and NEVER overwrite external edit!
	if err := os.WriteFile(fileB, []byte("external-user-edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := tt.Click("撤销此文件更改"); err != nil {
		t.Fatalf("click undo b.txt: %v", err)
	}
	awaitUI(t, tt, p, func() bool {
		return p.waiting.Peek() != nil && p.waiting.Peek().actionApproval != nil
	})
	if err := tt.Click("允许本次"); err != nil {
		t.Fatalf("approve undo b.txt: %v", err)
	}
	waitIdle(t, tt, p)
	tt.Advance(250 * time.Millisecond)

	if got, _ := os.ReadFile(fileB); string(got) != "external-user-edit\n" {
		t.Fatalf("conflict undo overwrote external user edit! got %q", string(got))
	}
	if !strings.Contains(p.diffUndoErr.Peek(), "外部冲突") || !tt.HasText("外部冲突") {
		t.Fatalf("expected conflict notice in diff panel, err=%q texts=%.800s", p.diffUndoErr.Peek(), strings.Join(tt.Texts(), " | "))
	}
	if p.draft.String() != keptDraft {
		t.Fatalf("conflict undo clobbered user draft: %q", p.draft.String())
	}
}

func TestWave3_DispatchTimePerActionApprovalDenyAndAllowOnce(t *testing.T) {
	wsDir, home := t.TempDir(), t.TempDir()
	a, _ := configuredModelWorkspace(t, wsDir, home, nil, nil, "--cap", "fs,exec,env")
	tt := ui.NewTester(a.view, 1180, 780)
	t.Cleanup(tt.Close)
	tt.Advance(250 * time.Millisecond)
	p := a.active()

	// 1. Deny fs.write -> 0 disk writes, single-use settlement, and 1 denied receipt!
	p.draft.Set(`let err = ""; try { await require("node:fs/promises").writeFile("blocked.txt", "nope"); } catch (e) { err = String(e.message || e); } err`)
	tt.Frame()
	a.submit(p)
	awaitUI(t, tt, p, func() bool {
		return p.waiting.Peek() != nil && p.waiting.Peek().actionApproval != nil
	})
	actWait := p.waiting.Peek()
	if !tt.HasText("确认本次宿主操作") || !tt.HasText("blocked.txt") {
		t.Fatalf("missing per-action approval card: %.800s", strings.Join(tt.Texts(), " | "))
	}
	if err := tt.Click("拒绝本次"); err != nil {
		t.Fatalf("click deny action: %v", err)
	}
	// Duplicate settlement attempt must be ignored.
	actWait.decideAction(true)
	waitIdle(t, tt, p)
	tt.Advance(200 * time.Millisecond)

	if _, err := os.Stat(filepath.Join(wsDir, "blocked.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("denied fs.write created blocked.txt on disk!")
	}
	if !tt.HasText("1 拒绝") {
		t.Fatalf("expected denied receipt chip '1 拒绝': %.800s", strings.Join(tt.Texts(), " | "))
	}

	// 2. Allow Once succeeds for one action, and next mutating action MUST prompt again!
	p.draft.Set(`await require("node:fs/promises").writeFile("allowed.txt", "ok"); "wrote"`)
	tt.Frame()
	a.submit(p)
	awaitUI(t, tt, p, func() bool {
		return p.waiting.Peek() != nil && p.waiting.Peek().actionApproval != nil
	})
	if err := tt.Click("允许本次"); err != nil {
		t.Fatalf("click allow action: %v", err)
	}
	waitIdle(t, tt, p)
	if got, err := os.ReadFile(filepath.Join(wsDir, "allowed.txt")); err != nil || string(got) != "ok" {
		t.Fatalf("allowed.txt = (%q, %v), want ok", string(got), err)
	}

	p.draft.Set(`try { await require("node:fs/promises").writeFile("second.txt", "two"); } catch (e) { "blocked-again" }`)
	tt.Frame()
	a.submit(p)
	awaitUI(t, tt, p, func() bool {
		return p.waiting.Peek() != nil && p.waiting.Peek().actionApproval != nil
	})
	if err := tt.Click("拒绝本次"); err != nil {
		t.Fatalf("click deny second action: %v", err)
	}
	waitIdle(t, tt, p)
	if _, err := os.Stat(filepath.Join(wsDir, "second.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Allow Once leaked to second mutating action!")
	}
}

func TestWave3_MaskedSecretPromptVaultZeroLeak(t *testing.T) {
	const secretVal = "sk-gui-vault-secret-777888"
	wsDir := t.TempDir()
	layoutPath := filepath.Join(t.TempDir(), "doro", "layout.json")

	openWithVault := func(a *workspace, p *sheet) error {
		if p.probeOnly {
			p.boundary = defaultBoundaryForDir(wsDir)
			return nil
		}
		key := p.sessionKey
		if key.Name == "" {
			key = host.SessionKey{Namespace: p.boundary.namespace(), Name: p.id}
		}
		ask := make(chan *window.Prompt)
		release := make(chan struct{})
		done := make(chan struct{})

		bridge := window.NewHostBridgeWithConfig(window.HostBridgeConfig{
			Key:        key,
			HumanActor: "user",
			BuildModeOptions: func(vmCtx context.Context, _ host.VMSpec) (mode.Options, func() error, error) {
				res, err := hostcap.Build(vmCtx, hostcap.FullLocal(), hostcap.ApplyOptions{
					WorkDir:        wsDir,
					ConfineWorkDir: true,
					TrustMode:      true,
				}, nil)
				if err != nil {
					return mode.Options{}, nil, err
				}
				return res.ApplyModeOptions(mode.Options{}), res.Close, nil
			},
		})
		mgr, err := host.NewManager(host.Config{
			DisableReaper: true,
			VMFactory:     bridge.VMFactory(),
			DefaultCWD:    wsDir,
		})
		if err != nil {
			return err
		}
		if _, err := mgr.Acquire(context.Background(), key, host.AcquireOptions{CWD: wsDir}); err != nil {
			_ = mgr.Close()
			return err
		}
		ctrl := mgr.SessionControl(key)
		w, err := window.New(window.Config{
			WorkDir:            wsDir,
			ConfineWorkDir:     true,
			HostCaps:           []string{"fs", "exec", "env"},
			UserAsker:          a.makeUserAsker(p, ask),
			SupportsSecretAsk:  true,
			SecretAsker:        func(ctx context.Context, req window.UserAskRequest) (string, error) { return a.askSecret(ctx, p, req) },
			HostBridge:         bridge,
			HostSessionControl: ctrl,
		})
		if err != nil {
			_ = mgr.Close()
			return err
		}
		p.win = w
		p.backend = w
		p.mgr = mgr
		p.ctrl = ctrl
		p.sessionKey = key
		go func() {
			defer close(done)
			for {
				select {
				case <-release:
					return
				case req := <-ask:
					a.ask(p, req)
				}
			}
		}()
		p.release = func() {
			close(release)
			_ = w.Close()
			_ = mgr.Close()
			<-done
		}
		return nil
	}

	a, err := workspaceWith(wsDir, layoutPath, openWithVault)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	tt := ui.NewTester(a.view, 1180, 780)
	t.Cleanup(tt.Close)
	tt.Advance(250 * time.Millisecond)

	p := a.active()
	// Submit JS as doro-like/nested secret ask? Note: human turn calling user.ask({secret:true})
	// via ExecuteAgentTool or submitting from doro avoids self-ask cycle; test direct ExecuteAgentTool
	// or run a helper submission via p.backend with Actor: "doro" so user.ask({secret:true}) triggers GUI card!
	code := `
		const exec = require("exec");
		const proc = require("process");
		const h = await user.ask("请输入部署令牌", { secret: true });
		const cmd = proc.platform === "windows"
			? ["cmd", "/c", "echo %DEPLOY_TOK%"]
			: ["sh", "-c", "printf %s \"$DEPLOY_TOK\""];
		const out = await exec.run(cmd[0], cmd.slice(1), { secretEnv: { DEPLOY_TOK: h } });
		({ tag: String(h), json: JSON.stringify(h), exitCode: out.exitCode, stdout: out.stdout })
	`
	// Trigger a live GUI run executing as Actor "doro" so user.ask({secret:true}) borrows user floor.
	doneRun := make(chan error, 1)
	e := &execution{cancel: func() {}, done: make(chan struct{}), stopping: ui.NewSignal(false), escalate: make(chan struct{}, 1)}
	p.run.Set(e)
	p.append("busy", "", "")
	tt.Frame()
	var execVal any
	go func() {
		defer close(e.done)
		res, subErr := p.win.ExecuteAgentTool(context.Background(), agent.ExecRequest{CallID: "secret-call", Code: code})
		execVal = res.Value
		doneRun <- subErr
	}()

	awaitCondition(t, tt, 5*time.Second, "masked secret prompt card", func() bool {
		return p.waiting.Peek() != nil && p.waiting.Peek().secretPrompt != nil
	})
	if !tt.HasText("受保护的密文输入") || !tt.HasText("仅内存 Vault") {
		t.Fatalf("missing masked secret prompt card: %.800s", strings.Join(tt.Texts(), " | "))
	}
	w := p.waiting.Peek()
	w.reply.Set(secretVal)
	tt.Frame()
	if err := tt.Click("提交密文"); err != nil {
		t.Fatalf("click submit secret: %v", err)
	}
	select {
	case subErr := <-doneRun:
		if subErr != nil {
			t.Fatalf("secret ask execution failed: %v", subErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for secret ask execution")
	}
	p.run.Set(nil)
	tt.Frame()
	a.persistState()

	if w.reply.Peek() != "" {
		t.Fatal("secret input signal was not cleared immediately after submit")
	}
	resMap, ok := execVal.(map[string]any)
	if !ok || resMap["tag"] != "[REDACTED_SECRET]" || resMap["exitCode"] != int64(0) {
		t.Fatalf("unexpected secret handle execution result: %#v", execVal)
	}
	stdoutStr, _ := resMap["stdout"].(string)
	if strings.Contains(stdoutStr, secretVal) || !strings.Contains(stdoutStr, "***") {
		t.Fatalf("expected scrubbed '***' stdout without plaintext secret, got %q", stdoutStr)
	}
	// ZERO plaintext secret in UI texts, PublicRecord, or workspace.json!
	if tt.HasText(secretVal) {
		t.Fatal("plaintext secret appeared in visible UI text")
	}
	if strings.Contains(p.win.Record().ExportJS(), secretVal) {
		t.Fatal("plaintext secret leaked into PublicRecord")
	}
	if wsBytes, err := os.ReadFile(a.statePath); err == nil && strings.Contains(string(wsBytes), secretVal) {
		t.Fatal("plaintext secret leaked into workspace.json")
	}
}

func TestWave3_ArchiveReopenReconcileNotice(t *testing.T) {
	wsDir := t.TempDir()
	home := t.TempDir()
	layoutPath := filepath.Join(t.TempDir(), "state", "layout.json")
	tracked := filepath.Join(wsDir, "tracked.txt")

	open := func() (*workspace, error) {
		return workspaceWith(wsDir, layoutPath, configured(func(app *cli.App) {
			app.Getenv = func(k string) string {
				switch k {
				case "HOME", "USERPROFILE", "APPDATA", "XDG_CONFIG_HOME":
					return home
				}
				return ""
			}
		}, "--cap", "fs", "--workdir", wsDir, "--confine-workdir"))
	}

	a, err := open()
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			a.close()
		}
	})
	tt := ui.NewTester(a.view, 1180, 780)
	t.Cleanup(tt.Close)
	tt.Advance(250 * time.Millisecond)

	p := a.active()
	wID := p.id
	p.draft.Set(`await require("node:fs/promises").writeFile("tracked.txt", "v1\n"); "saved"`)
	tt.Frame()
	a.submit(p)
	awaitUI(t, tt, p, func() bool {
		return p.waiting.Peek() != nil && p.waiting.Peek().actionApproval != nil
	})
	if err := tt.Click("允许本次"); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, tt, p)

	if err := a.archiveSheet(wID); err != nil {
		t.Fatalf("archiveSheet: %v", err)
	}
	a.close()
	closed = true

	// Externally modify tracked.txt while archived!
	if err := os.WriteFile(tracked, []byte("external-edit-while-archived\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	a2, err := open()
	if err != nil {
		t.Fatalf("reopen workspace: %v", err)
	}
	t.Cleanup(a2.close)
	tt2 := ui.NewTester(a2.view, 1180, 780)
	t.Cleanup(tt2.Close)
	tt2.Advance(250 * time.Millisecond)

	if err := a2.reopenArchivedSheet(wID, nil); err != nil {
		t.Fatalf("reopenArchivedSheet: %v", err)
	}
	tt2.Advance(300 * time.Millisecond)

	reopened := a2.sheetByID(wID)
	if reopened == nil || reopened.wokeReconcile == nil || len(reopened.wokeReconcile.ExternallyModified) == 0 {
		t.Fatalf("expected ReconcileReport with ExternallyModified tracked.txt, got %+v", reopened.wokeReconcile)
	}
	if !tt2.HasText("磁盘与会话状态对账提示") || !tt2.HasText("tracked.txt") || !tt2.HasText("绝不会自动重放历史写入或命令") {
		t.Fatalf("reconcile notice missing from reopen recovery banner: %.1000s", strings.Join(tt2.Texts(), " | "))
	}
	if got, _ := os.ReadFile(tracked); string(got) != "external-edit-while-archived\n" {
		t.Fatalf("archive reopen overwrote externally modified file! got %q", string(got))
	}
}

func TestWave3_StaleOnboardingProbeAndCloseCleanup(t *testing.T) {
	probe1Started := make(chan struct{})
	releaseProbe1 := make(chan struct{})
	probe1Once := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer sk-slow-probe-1" {
			if !probe1Once {
				probe1Once = true
				close(probe1Started)
			}
			select {
			case <-releaseProbe1:
			case <-r.Context().Done():
				return
			}
			http.Error(w, "late stale error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"fresh-model"}]}`))
	}))
	t.Cleanup(func() {
		select {
		case <-releaseProbe1:
		default:
			close(releaseProbe1)
		}
		srv.Close()
	})

	dir := t.TempDir()
	a, err := newWorkspace(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	a.probeHTTPClient = srv.Client()
	a.configPathFn = func() string { return filepath.Join(t.TempDir(), "config.json") }
	tt := ui.NewTester(a.view, 1180, 780)
	t.Cleanup(tt.Close)
	tt.Advance(200 * time.Millisecond)

	// 1. Start slow Probe #1, cancel via reopen, run fast Probe #2, then release Probe #1.
	a.openOnboardingDialog()
	a.onboarding.baseURL.Set(srv.URL + "/v1")
	a.onboarding.apiKey.Set("sk-slow-probe-1")
	a.testOnboardingConnection()
	select {
	case <-probe1Started:
	case <-time.After(3 * time.Second):
		t.Fatal("probe #1 did not start")
	}

	// Reopen onboarding (bumps probeSeq & cancels Probe #1) and run Probe #2.
	a.openOnboardingDialog()
	a.onboarding.baseURL.Set(srv.URL + "/v1")
	a.onboarding.apiKey.Set("sk-fast-probe-2")
	a.testOnboardingConnection()
	awaitCondition(t, tt, 3*time.Second, "probe #2 succeeded", func() bool {
		return !a.onboarding.testing.Peek() && a.onboarding.testOK.Peek()
	})
	close(releaseProbe1)
	tt.Advance(150 * time.Millisecond)
	if !a.onboarding.testOK.Peek() || a.onboarding.errText.Peek() != "" || len(a.onboarding.fetchedModels.Peek()) != 1 || a.onboarding.fetchedModels.Peek()[0] != "fresh-model" {
		t.Fatalf("stale probe #1 clobbered probe #2: testOK=%v err=%q models=%v", a.onboarding.testOK.Peek(), a.onboarding.errText.Peek(), a.onboarding.fetchedModels.Peek())
	}

	// 2. Verify workspace.close() wipes unsaved onboarding apiKey AND cancels active filedialog context.
	a.onboarding.apiKey.Set("sk-unsaved-on-close-999")
	pickerStarted := make(chan struct{})
	pickerCanceled := make(chan struct{})
	restoreHook := filedialog.SetPickFolderHook(func(ctx context.Context, _ filedialog.Options) (string, bool, error) {
		close(pickerStarted)
		<-ctx.Done()
		close(pickerCanceled)
		return "", false, ctx.Err()
	})
	t.Cleanup(restoreHook)

	if filedialog.Supported() {
		a.browseProjectFolder()
		select {
		case <-pickerStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("filedialog hook did not start")
		}
	}
	a.close()
	if a.onboarding.apiKey.Peek() != "" {
		t.Fatalf("workspace.close() did not wipe unsaved onboarding apiKey")
	}
	if filedialog.Supported() {
		select {
		case <-pickerCanceled:
		case <-time.After(3 * time.Second):
			t.Fatal("workspace.close() did not cancel active filedialog PickFolder context")
		}
	}
}

func TestWave3_UnicodeSupplementaryFilenameUndo(t *testing.T) {
	wsDir, home := t.TempDir(), t.TempDir()
	const emojiName = "emoji_🚀_note.txt"
	fullPath := filepath.Join(wsDir, emojiName)
	if err := os.WriteFile(fullPath, []byte("before\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	a, _ := configuredModelWorkspace(t, wsDir, home, nil, nil, "--cap", "fs")
	tt := ui.NewTester(a.view, 1200, 800)
	t.Cleanup(tt.Close)
	tt.Advance(250 * time.Millisecond)

	p := a.active()
	encoded, _ := json.Marshal(emojiName)
	p.draft.Set(`await require("node:fs/promises").writeFile(` + string(encoded) + `, "after\n"); "ok"`)
	tt.Frame()
	a.submit(p)
	awaitUI(t, tt, p, func() bool {
		return p.waiting.Peek() != nil && p.waiting.Peek().actionApproval != nil
	})
	if err := tt.Click("允许本次"); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, tt, p)

	a.openDiffPanel(p, emojiName)
	tt.Advance(200 * time.Millisecond)
	if err := tt.Click("撤销此文件更改"); err != nil {
		t.Fatalf("click undo for emoji filename: %v", err)
	}
	awaitUI(t, tt, p, func() bool {
		return p.waiting.Peek() != nil && p.waiting.Peek().actionApproval != nil
	})
	if err := tt.Click("允许本次"); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, tt, p)
	tt.Advance(200 * time.Millisecond)

	if p.diffUndoing.Peek() {
		t.Fatal("p.diffUndoing remained stuck true after undo")
	}
	if p.diffUndoErr.Peek() != "" {
		t.Fatalf("supplementary-plane Unicode filename undo failed: %q", p.diffUndoErr.Peek())
	}
	if got, _ := os.ReadFile(fullPath); string(got) != "before\n" {
		t.Fatalf("emoji filename not reverted: got %q", string(got))
	}
}

func TestWave3_SecretPromptCancelDismissClearsReplySignal(t *testing.T) {
	wsDir := t.TempDir()
	a, err := newWorkspace(wsDir, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	tt := ui.NewTester(a.view, 1180, 780)
	t.Cleanup(tt.Close)
	tt.Advance(200 * time.Millisecond)

	p := a.active()
	ctx, cancel := context.WithCancel(context.Background())
	e := &execution{cancel: cancel, done: make(chan struct{}), stopping: ui.NewSignal(false), escalate: make(chan struct{}, 1)}
	p.run.Set(e)
	p.append("busy", "", "")
	tt.Frame()

	askDone := make(chan error, 1)
	go func() {
		defer close(e.done)
		_, askErr := a.askSecret(ctx, p, window.UserAskRequest{
			FromActor: "doro",
			Question:  "请输入临时密钥",
			Secret:    true,
		})
		askDone <- askErr
	}()

	awaitCondition(t, tt, 3*time.Second, "secret prompt presented", func() bool {
		return p.waiting.Peek() != nil && p.waiting.Peek().secretPrompt != nil && p.waiting.Peek().reply != nil
	})
	w := p.waiting.Peek()
	w.reply.Set("sk-unsent-partial-secret-999")
	tt.Frame()

	// Cancel externally (simulating turn timeout / Ctrl+C outside the button).
	cancel()
	select {
	case err := <-askDone:
		if err == nil {
			t.Fatal("askSecret returned nil error on context cancel")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("askSecret did not return on context cancel")
	}
	awaitCondition(t, tt, 3*time.Second, "dismiss cleared unsent secret reply", func() bool {
		return p.waiting.Peek() == nil && w.reply.Peek() == ""
	})
	p.run.Set(nil)
}

func TestWave3_ConfiguredDesktopMaskedSecretPromptEndToEnd(t *testing.T) {
	const secretVal = "sk-configured-desktop-secret-555666"
	wsDir, home := t.TempDir(), t.TempDir()
	a, _ := configuredModelWorkspace(t, wsDir, home, nil, nil, "--cap", "fs,exec,env")
	tt := ui.NewTester(a.view, 1180, 780)
	t.Cleanup(tt.Close)
	tt.Advance(250 * time.Millisecond)

	p := a.active()
	code := `
		const exec = require("exec");
		const proc = require("process");
		const h = await user.ask("请输入配置窗口令牌", { secret: true });
		const cmd = proc.platform === "windows"
			? ["cmd", "/c", "echo %CFG_TOK%"]
			: ["sh", "-c", "printf %s \"$CFG_TOK\""];
		const out = await exec.run(cmd[0], cmd.slice(1), { secretEnv: { CFG_TOK: h } });
		({ tag: String(h), exitCode: out.exitCode, stdout: out.stdout })
	`

	doneRun := make(chan error, 1)
	e := &execution{cancel: func() {}, done: make(chan struct{}), stopping: ui.NewSignal(false), escalate: make(chan struct{}, 1)}
	p.run.Set(e)
	p.append("busy", "", "")
	tt.Frame()
	var execVal any
	go func() {
		defer close(e.done)
		res, subErr := p.win.ExecuteAgentTool(context.Background(), agent.ExecRequest{CallID: "cfg-secret-call", Code: code})
		execVal = res.Value
		doneRun <- subErr
	}()

	// 1. Masked secret prompt fires on configured(...) desktop window via WindowFrontend.SecretAsker.
	awaitCondition(t, tt, 5*time.Second, "configured secret prompt card", func() bool {
		return p.waiting.Peek() != nil && p.waiting.Peek().secretPrompt != nil
	})
	sw := p.waiting.Peek()
	sw.reply.Set(secretVal)
	tt.Frame()
	if err := tt.Click("提交密文"); err != nil {
		t.Fatalf("submit secret: %v", err)
	}

	// 2. Dispatch-time approval fires for exec.run with SecretEnvNames=["CFG_TOK"] (names ONLY, never value!).
	awaitCondition(t, tt, 5*time.Second, "exec.run action approval card", func() bool {
		return p.waiting.Peek() != nil && p.waiting.Peek().actionApproval != nil
	})
	if tt.HasText(secretVal) || !tt.HasText("CFG_TOK") {
		t.Fatalf("action approval leaked secret or missed SecretEnvNames: %.800s", strings.Join(tt.Texts(), " | "))
	}
	if err := tt.Click("允许本次"); err != nil {
		t.Fatalf("approve exec.run: %v", err)
	}

	select {
	case subErr := <-doneRun:
		if subErr != nil {
			t.Fatalf("configured secretEnv flow failed: %v", subErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for configured secretEnv flow")
	}
	p.run.Set(nil)
	tt.Frame()

	resMap, ok := execVal.(map[string]any)
	if !ok || resMap["tag"] != "[REDACTED_SECRET]" || resMap["exitCode"] != int64(0) {
		t.Fatalf("unexpected result: %#v", execVal)
	}
	stdoutStr, _ := resMap["stdout"].(string)
	if strings.Contains(stdoutStr, secretVal) || !strings.Contains(stdoutStr, "***") {
		t.Fatalf("expected scrubbed '***' stdout, got %q", stdoutStr)
	}
	if tt.HasText(secretVal) || strings.Contains(p.win.Record().ExportJS(), secretVal) {
		t.Fatal("secret leaked into UI or PublicRecord")
	}
}

func TestWave3_Onboarding_UTF8BOMPreservesUnknownFields(t *testing.T) {
	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.json")
	bom := []byte{0xEF, 0xBB, 0xBF}
	existing := append(append([]byte(nil), bom...), []byte(`{
		"protocol": "openai",
		"base_url": "http://127.0.0.1:3425/v1",
		"api_key": "sk-bom-existing-key",
		"model": "old-bom-model",
		"custom_keep": {"nested": true}
	}`)...)
	if err := os.WriteFile(cfgPath, existing, 0o600); err != nil {
		t.Fatal(err)
	}

	a, err := newWorkspace(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	a.configPathFn = func() string { return cfgPath }
	a.configGetenv = func(string) string { return "" }
	a.loadExistingOnboardingConfig(cfgPath)
	if a.onboarding.corruptPath.Peek() != "" || a.onboarding.errText.Peek() != "" {
		t.Fatalf("UTF-8 BOM config flagged corrupt/err: corrupt=%q err=%q", a.onboarding.corruptPath.Peek(), a.onboarding.errText.Peek())
	}
	if a.onboarding.modelID.Peek() != "old-bom-model" || !a.onboarding.existingHasKey.Peek() {
		t.Fatalf("unexpected loaded onboarding state: model=%q hasKey=%v", a.onboarding.modelID.Peek(), a.onboarding.existingHasKey.Peek())
	}
	if gotKey := a.readExistingAPIKey(cfgPath); gotKey != "sk-bom-existing-key" {
		t.Fatalf("readExistingAPIKey on BOM config = %q, want sk-bom-existing-key", gotKey)
	}

	// Update model without re-typing API key; save must preserve existing api_key + custom_keep and write clean BOM-free JSON.
	a.onboarding.modelID.Set("new-bom-model")
	if err := a.saveOnboardingConfig(false); err != nil {
		t.Fatalf("saveOnboardingConfig on BOM config failed: %v", err)
	}
	savedRaw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.HasPrefix(savedRaw, bom) {
		t.Fatalf("saved config.json unexpectedly retained UTF-8 BOM")
	}
	var saved map[string]any
	if err := json.Unmarshal(savedRaw, &saved); err != nil {
		t.Fatalf("saved config.json invalid JSON: %v", err)
	}
	if saved["model"] != "new-bom-model" || saved["api_key"] != "sk-bom-existing-key" {
		t.Fatalf("saved config lost model/api_key: %#v", saved)
	}
	if custom, ok := saved["custom_keep"].(map[string]any); !ok || custom["nested"] != true {
		t.Fatalf("saved config dropped unknown field custom_keep: %#v", saved["custom_keep"])
	}
}
