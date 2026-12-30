package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/cli"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/receipts"
)

func submitDraftAsync(tt *ui.Tester, a *workspace, p *sheet, text string) {
	p.draft.Set(text)
	tt.Frame()
	a.submit(p)
}

// Finding 1 (e55efa8b4499): DORO_CONFIG pointing to workspace .doro.json (or alias)
// must never receive plaintext API keys from the desktop onboarding wizard.
func TestFix426_OnboardingRefusesWorkspaceDoroJSON(t *testing.T) {
	projectDir := t.TempDir()
	homeDir := t.TempDir()
	wsCfg := filepath.Join(projectDir, ".doro.json")
	if err := os.WriteFile(wsCfg, []byte(`{"model":"ws-model"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	a, err := newWorkspace(projectDir, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	a.configGetenv = func(k string) string {
		switch k {
		case cli.EnvConfigFile:
			return wsCfg
		case "HOME", "USERPROFILE", "APPDATA", "XDG_CONFIG_HOME":
			return homeDir
		}
		return ""
	}

	// Opening dialog must detect unsafe DORO_CONFIG, warn user, and switch to user-level path.
	a.openOnboardingDialog()
	gotTarget := a.onboarding.configPath.Peek()
	if sameConfigPath(gotTarget, wsCfg) || strings.EqualFold(filepath.Base(gotTarget), ".doro.json") {
		t.Fatalf("onboarding dialog targeted workspace config %q instead of user-level path", gotTarget)
	}
	if !strings.Contains(a.onboarding.errText.Peek(), "DORO_CONFIG") {
		t.Fatalf("expected warning about unsafe DORO_CONFIG, got %q", a.onboarding.errText.Peek())
	}

	// Defense-in-depth: even if configPath is forced to workspace .doro.json, save MUST refuse.
	a.onboarding.configPath.Set(wsCfg)
	a.onboarding.protocol.Set(onboardingProtoOpenAI)
	a.onboarding.modelID.Set("gpt-4o")
	a.onboarding.apiKey.Set("sk-must-not-write-to-workspace-12345")
	if err := a.saveOnboardingConfig(false); err == nil {
		t.Fatal("expected saveOnboardingConfig to reject workspace .doro.json")
	}
	rawWS, err := os.ReadFile(wsCfg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawWS), "sk-must-not-write-to-workspace") {
		t.Fatalf("API key leaked into workspace .doro.json: %s", string(rawWS))
	}

	// Symlink alias to workspace .doro.json must also be rejected when symlinks are supported.
	aliasPath := filepath.Join(homeDir, "alias-config.json")
	if symErr := os.Symlink(wsCfg, aliasPath); symErr == nil {
		a.onboarding.configPath.Set(aliasPath)
		if err := a.saveOnboardingConfig(false); err == nil {
			t.Fatal("expected saveOnboardingConfig to reject symlink alias to workspace .doro.json")
		}
		rawWS2, _ := os.ReadFile(wsCfg)
		if strings.Contains(string(rawWS2), "sk-must-not-write-to-workspace") {
			t.Fatalf("API key leaked through symlink alias into workspace .doro.json")
		}
	}
}

// Finding 2 (5ad421384479): Legacy provider-only Anthropic config must load as
// anthropic (never falling back to openai) and unrecognized legacy providers
// must never silently send old keys to openai.
func TestFix426_OnboardingLegacyProviderAnthropicPreserved(t *testing.T) {
	const legacyAntKey = "sk-ant-legacy-only-key-7788"

	var gotAnthropicKey string
	var gotOpenAIAuth string
	antSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAnthropicKey = r.Header.Get("x-api-key")
		gotOpenAIAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"claude-sonnet-4-5"}]}`))
	}))
	t.Cleanup(antSrv.Close)

	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.json")
	legacyCfg := map[string]any{
		"provider": "anthropic",
		"base_url": antSrv.URL + "/v1",
		"model":    "claude-sonnet-4-5",
		"api_key":  legacyAntKey,
	}
	raw, _ := json.MarshalIndent(legacyCfg, "", "  ")
	if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	a, err := newWorkspace(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	a.configPathFn = func() string { return cfgPath }
	a.configGetenv = func(string) string { return "" }
	a.probeHTTPClient = antSrv.Client()

	tt := ui.NewTester(a.view, 1200, 820)
	t.Cleanup(tt.Close)

	a.openOnboardingDialog()
	tt.Frame()
	if got := a.onboarding.protocol.Peek(); got != onboardingProtoAnthropic {
		t.Fatalf("legacy provider-only anthropic config loaded protocol=%q, want %q", got, onboardingProtoAnthropic)
	}
	if !a.onboarding.existingHasKey.Peek() {
		t.Fatal("expected existingHasKey=true for legacy provider-only anthropic config")
	}

	// Probing without re-typing key uses anthropic x-api-key, NOT OpenAI Authorization.
	a.testOnboardingConnection()
	awaitCondition(t, tt, 5*time.Second, "legacy anthropic probe", func() bool {
		return !a.onboarding.testing.Peek() && a.onboarding.testOK.Peek()
	})
	if gotAnthropicKey != legacyAntKey || gotOpenAIAuth != "" {
		t.Fatalf("legacy anthropic probe sent x-api-key=%q auth=%q, want x-api-key=%q auth empty", gotAnthropicKey, gotOpenAIAuth, legacyAntKey)
	}

	// Unrecognized legacy provider must NOT allow silent saved-key reuse under OpenAI fallback.
	unknownCfgPath := filepath.Join(cfgDir, "unknown.json")
	if err := os.WriteFile(unknownCfgPath, []byte(`{"provider":"custom-legacy","model":"m1","api_key":"sk-legacy-secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	a.configPathFn = func() string { return unknownCfgPath }
	a.openOnboardingDialog()
	if a.onboarding.existingHasKey.Peek() {
		t.Fatal("expected existingHasKey=false for unsupported legacy provider")
	}
	key, originChanged, hasSaved := a.readExistingAPIKeyForTarget(unknownCfgPath, onboardingProtoOpenAI, "")
	if !hasSaved || !originChanged || key != "" {
		t.Fatalf("expected originChanged=true and empty key for unsupported legacy provider, got key=%q changed=%v saved=%v", key, originChanged, hasSaved)
	}
}

// Finding 3 (7471ed08d01a): Changing baseURL or protocol must never send the
// previously saved API key to a different origin/provider during probe or save.
func TestFix426_OnboardingOriginChangeBlocksSavedKeyReuse(t *testing.T) {
	const origKey = "sk-origin-a-only-9999"

	var srvBHits atomic.Int32
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"model-a"}]}`))
	}))
	t.Cleanup(srvA.Close)
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srvBHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"model-b"}]}`))
	}))
	t.Cleanup(srvB.Close)

	cfgPath := filepath.Join(t.TempDir(), "config.json")
	origRaw := []byte(`{"protocol":"openai","base_url":"` + srvA.URL + `/v1","model":"model-a","api_key":"` + origKey + `"}`)
	if err := os.WriteFile(cfgPath, origRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	a, err := newWorkspace(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	a.configPathFn = func() string { return cfgPath }
	a.configGetenv = func(string) string { return "" }
	a.probeHTTPClient = srvB.Client()

	tt := ui.NewTester(a.view, 1200, 820)
	t.Cleanup(tt.Close)

	a.openOnboardingDialog()
	tt.Frame()

	// Case 1: Change base_url to a different host/port without re-typing API key.
	a.onboarding.baseURL.Set(srvB.URL + "/v1")
	a.onboarding.apiKey.Set("")
	a.testOnboardingConnection()
	tt.Frame()
	if srvBHits.Load() != 0 {
		t.Fatalf("expected 0 requests to new host srvB when origin changed, got %d", srvBHits.Load())
	}
	if a.onboarding.errText.Peek() == "" {
		t.Fatal("expected error prompting user to re-enter API key after base_url change")
	}
	if err := a.saveOnboardingConfig(false); err == nil {
		t.Fatal("expected saveOnboardingConfig to refuse reusing saved key for changed base_url")
	}

	// Case 2: Switch protocol from openai to anthropic (empty base_url -> different official host).
	a.onboarding.protocol.Set(onboardingProtoAnthropic)
	a.onboarding.baseURL.Set("")
	a.onboarding.apiKey.Set("")
	if err := a.saveOnboardingConfig(false); err == nil {
		t.Fatal("expected saveOnboardingConfig to refuse reusing OpenAI key for Anthropic")
	}

	// Verify original config.json on disk is untouched.
	afterRaw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterRaw) != string(origRaw) {
		t.Fatalf("config.json modified despite blocked origin change: got %s", string(afterRaw))
	}
}

// Finding 4 (9e34ecd4414b): Connection probe must reject cross-origin redirects
// so X-Api-Key / Authorization are never forwarded to another host, while still
// allowing same-origin redirects and not mutating the caller's http.Client.
func TestFix426_OnboardingProbeRejectsCrossOriginRedirect(t *testing.T) {
	const antSecret = "sk-ant-redirect-guard-5555"

	var evilHits atomic.Int32
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(evilSrv.Close)

	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			http.Redirect(w, r, evilSrv.URL+"/v1/models", http.StatusFound)
		case "/same/models":
			http.Redirect(w, r, "/same/models-real", http.StatusFound)
		case "/same/models-real":
			if r.Header.Get("x-api-key") != antSecret {
				http.Error(w, "missing key", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"claude-ok"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(redirSrv.Close)

	callerClient := &http.Client{Timeout: 5 * time.Second}
	_, err := probeModelEndpoint(context.Background(), callerClient, onboardingProtoAnthropic, redirSrv.URL+"/v1", antSecret, "")
	if !errors.Is(err, errProbeCrossOriginRedirect) {
		t.Fatalf("expected errProbeCrossOriginRedirect, got %v", err)
	}
	if evilHits.Load() != 0 {
		t.Fatalf("cross-origin redirect target received %d requests (key leak!)", evilHits.Load())
	}
	if callerClient.CheckRedirect != nil {
		t.Fatal("probeModelEndpoint mutated caller-provided http.Client.CheckRedirect")
	}

	// Same-origin redirect should still work cleanly.
	models, err := probeModelEndpoint(context.Background(), callerClient, onboardingProtoAnthropic, redirSrv.URL+"/same", antSecret, "")
	if err != nil {
		t.Fatalf("expected same-origin redirect to succeed, got %v", err)
	}
	if len(models) != 1 || models[0] != "claude-ok" {
		t.Fatalf("unexpected same-origin models: %v", models)
	}
}

// Finding 5 (d01f92ce8041): Save must validate the fully merged JSON through
// cli.ResolveModelConfigWithOptions (including preserved model_options & capabilities)
// BEFORE overwriting a working config on disk.
func TestFix426_OnboardingSaveValidatesMergedModelOptionsBeforeWrite(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	origCfg := map[string]any{
		"protocol": "openai",
		"base_url": "http://127.0.0.1:3425/v1",
		"model":    "model-a",
		"api_key":  "sk-valid-working-key-1111",
		"model_options": map[string]any{
			"model-b": map[string]any{
				"capabilities": map[string]any{
					"reasoning": false,
				},
			},
		},
	}
	origRaw, _ := json.MarshalIndent(origCfg, "", "  ")
	if err := os.WriteFile(cfgPath, origRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	a, err := newWorkspace(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	a.configPathFn = func() string { return cfgPath }
	a.configGetenv = func(string) string { return "" }

	a.openOnboardingDialog()
	a.onboarding.modelID.Set("model-b")
	a.onboarding.effortLabel.Set("高")

	if err := a.saveOnboardingConfig(false); err == nil {
		t.Fatal("expected saveOnboardingConfig to reject effort=high for model-b with model_options.capabilities.reasoning=false")
	}

	// Working config.json on disk must NOT have been overwritten.
	afterRaw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterRaw) != string(origRaw) {
		t.Fatalf("working config.json was overwritten by invalid merged config:\n%s", string(afterRaw))
	}
}

// Finding 6 (56f7ba6c8f6c): Re-editing an already tracked file while the Diff
// Panel stays open must immediately refresh the displayed unified patch & stats.
func TestFix426_DiffPanelRefreshesPatchOnReEditSameFile(t *testing.T) {
	dir := t.TempDir()
	open := configured(func(app *cli.App) {
		app.LLMClient = mockAgent()
	}, "--cap", "fs", "--workdir", dir, "--confine-workdir")

	a, err := workspaceWith(dir, "", open)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)

	tt := ui.NewTester(a.view, 1200, 820)
	t.Cleanup(tt.Close)
	p := a.active()
	p.ai.Set(false)
	tt.Frame()

	// Edit 1: write "one\n" and approve.
	submitDraftAsync(tt, a, p, `await require("node:fs/promises").writeFile("a.txt", "one\n")`)
	awaitCondition(t, tt, 5*time.Second, "approval for first write", func() bool {
		return p.waiting.Peek() != nil && p.waiting.Peek().actionApproval != nil
	})
	if err := tt.Click("允许本次"); err != nil {
		t.Fatalf("approve write 1: %v", err)
	}
	awaitCondition(t, tt, 5*time.Second, "write 1 done", func() bool { return p.run.Peek() == nil })

	// Open Diff Panel and confirm "+one" is visible.
	a.openDiffPanel(p, "")
	tt.Frame()
	awaitCondition(t, tt, 3*time.Second, "diff panel shows +one", func() bool {
		return tt.HasText("+one")
	})

	// Keep Diff Panel OPEN and re-edit the exact same file.
	submitDraftAsync(tt, a, p, `await require("node:fs/promises").writeFile("a.txt", "two\nthree\n")`)
	awaitCondition(t, tt, 5*time.Second, "approval for second write", func() bool {
		return p.waiting.Peek() != nil && p.waiting.Peek().actionApproval != nil
	})
	if err := tt.Click("允许本次"); err != nil {
		t.Fatalf("approve write 2: %v", err)
	}
	awaitCondition(t, tt, 5*time.Second, "write 2 done", func() bool { return p.run.Peek() == nil })

	// Without closing/switching tabs, the open panel must refresh to show "+two" & "+three".
	awaitCondition(t, tt, 3*time.Second, "diff panel refreshed to +two/+three", func() bool {
		return tt.HasText("+two") && tt.HasText("+three")
	})
}

// Finding 7 (da2891ae106f): Same-named files across directories (root a.txt vs
// sub/a.txt after cd("sub")) must be tracked by stable diff ID, preview the
// exact target file, undo the exact file regardless of current CWD, and refuse
// ambiguous targets.
func TestFix426_DiffPanelStableIDUndoAndPreviewAfterCD(t *testing.T) {
	dir := t.TempDir()
	subDir := filepath.Join(dir, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rootFile := filepath.Join(dir, "a.txt")
	subFile := filepath.Join(subDir, "a.txt")
	if err := os.WriteFile(rootFile, []byte("root-orig\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(subFile, []byte("sub-orig\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	open := configured(func(app *cli.App) {
		app.LLMClient = mockAgent()
	}, "--cap", "fs", "--workdir", dir, "--confine-workdir")

	a, err := workspaceWith(dir, "", open)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)

	tt := ui.NewTester(a.view, 1200, 820)
	t.Cleanup(tt.Close)
	p := a.active()
	p.ai.Set(false)
	tt.Frame()

	// Turn 1 (in root): modify root a.txt.
	submitDraftAsync(tt, a, p, `await require("node:fs/promises").writeFile("a.txt", "root-new\n")`)
	awaitCondition(t, tt, 5*time.Second, "approve root write", func() bool {
		return p.waiting.Peek() != nil && p.waiting.Peek().actionApproval != nil
	})
	if err := tt.Click("允许本次"); err != nil {
		t.Fatalf("approve root write: %v", err)
	}
	awaitCondition(t, tt, 5*time.Second, "root write done", func() bool { return p.run.Peek() == nil })

	// Turn 2: cd("sub") then modify sub/a.txt (whose display path is also "a.txt").
	submitDraftAsync(tt, a, p, `require("workspace").cd("sub"); await require("node:fs/promises").writeFile("a.txt", "sub-new\n")`)
	awaitCondition(t, tt, 5*time.Second, "approve sub write", func() bool {
		return p.waiting.Peek() != nil && p.waiting.Peek().actionApproval != nil
	})
	if err := tt.Click("允许本次"); err != nil {
		t.Fatalf("approve sub write: %v", err)
	}
	awaitCondition(t, tt, 5*time.Second, "sub write done", func() bool { return p.run.Peek() == nil })

	// Panel MUST keep 2 distinct tracked entries (not merged by display path "a.txt").
	diffs := p.fileDiffs.Peek()
	if len(diffs) != 2 {
		t.Fatalf("expected 2 distinct tracked diffs after cd, got %d: %+v", len(diffs), diffs)
	}
	var rootKey, subKey string
	for _, d := range diffs {
		k := diffStableKey(d)
		disp := p.diffDisplayPath(d)
		switch disp {
		case "a.txt":
			rootKey = k
		case "sub/a.txt":
			subKey = k
		}
	}
	if rootKey == "" || subKey == "" || rootKey == subKey {
		t.Fatalf("failed to distinguish root a.txt (%q) and sub/a.txt (%q); targets=%+v", rootKey, subKey, p.diffTargets)
	}

	// Previewing sub/a.txt MUST open sub/a.txt ("sub-new"), NOT root a.txt!
	a.previewTrackedDiff(p, subKey)
	tt.Frame()
	st := a.previewState(p)
	if st == nil || st.doc == nil || st.doc.RelPath != "sub/a.txt" {
		t.Fatalf("preview opened wrong file: doc=%+v err=%q", st.doc, p.diffUndoErr.Peek())
	}

	// While CWD is still sub/, undoing rootKey MUST restore root a.txt and leave sub/a.txt intact!
	a.undoTrackedFile(p, rootKey)
	awaitCondition(t, tt, 5*time.Second, "approve undo root a.txt", func() bool {
		return p.waiting.Peek() != nil && p.waiting.Peek().actionApproval != nil
	})
	if err := tt.Click("允许本次"); err != nil {
		t.Fatalf("approve undo: %v", err)
	}
	awaitCondition(t, tt, 5*time.Second, "undo root a.txt done", func() bool {
		return p.run.Peek() == nil && !p.diffUndoing.Peek()
	})
	if gotErr := p.diffUndoErr.Peek(); gotErr != "" {
		t.Fatalf("unexpected undo error: %s", gotErr)
	}

	gotRoot, _ := os.ReadFile(rootFile)
	gotSub, _ := os.ReadFile(subFile)
	if string(gotRoot) != "root-orig\n" {
		t.Fatalf("root a.txt was not restored: got %q, want %q", string(gotRoot), "root-orig\n")
	}
	if string(gotSub) != "sub-new\n" {
		t.Fatalf("sub/a.txt was clobbered when undoing root a.txt: got %q, want %q", string(gotSub), "sub-new\n")
	}
	if rem := p.fileDiffs.Peek(); len(rem) != 1 || diffStableKey(rem[0]) != subKey {
		t.Fatalf("expected only sub/a.txt (%q) remaining in diff list, got %+v", subKey, rem)
	}

	// Ambiguous target must be explicitly refused for both undo and preview.
	p.fileDiffs.Set(append(p.fileDiffs.Peek(), filediff.FileDiff{ID: "diff_ambig", Path: "a.txt", ChangeType: "modified"}))
	p.diffTargets["diff_ambig"] = diffTargetInfo{ambiguous: true}
	a.undoTrackedFile(p, "diff_ambig")
	if p.diffUndoErr.Peek() == "" || p.diffUndoing.Peek() {
		t.Fatalf("expected ambiguous undo refusal, err=%q undoing=%v", p.diffUndoErr.Peek(), p.diffUndoing.Peek())
	}
	p.diffUndoErr.Set("")
	a.previewTrackedDiff(p, "diff_ambig")
	if p.diffUndoErr.Peek() == "" {
		t.Fatal("expected ambiguous preview refusal")
	}
}

// Finding 8 (1eda03ebf041): Concurrent Promise.all host approvals on the same
// sheet must queue cleanly instead of overwriting p.waiting, and cancel must
// cleanly settle all queued interactions without hanging.
func TestFix426_ConcurrentApprovalQueueSerializesAndCleansUp(t *testing.T) {
	dir := t.TempDir()
	open := configured(func(app *cli.App) {
		app.LLMClient = mockAgent()
	}, "--cap", "fs", "--workdir", dir, "--confine-workdir")

	a, err := workspaceWith(dir, "", open)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)

	tt := ui.NewTester(a.view, 1200, 820)
	t.Cleanup(tt.Close)
	p := a.active()
	p.ai.Set(false)
	tt.Frame()

	// Parallel Promise.all of two writes triggers two concurrent approval requests.
	submitDraftAsync(tt, a, p, `const fsp = require("node:fs/promises"); await Promise.all([fsp.writeFile("a.txt", "alpha\n"), fsp.writeFile("b.txt", "beta\n")]); "BOTH_WRITTEN"`)

	awaitCondition(t, tt, 5*time.Second, "first parallel approval queued", func() bool {
		return p.waiting.Peek() != nil && p.waiting.Peek().actionApproval != nil
	})
	first := p.waiting.Peek()
	// Give the second goroutine a brief moment to enqueue behind the first.
	awaitCondition(t, tt, 3*time.Second, "second approval enqueued in waitingQueue", func() bool {
		return len(p.waitingQueue) >= 1
	})

	// Approve first card -> second card MUST immediately surface.
	if err := tt.Click("允许本次"); err != nil {
		t.Fatalf("approve first parallel write: %v", err)
	}
	awaitCondition(t, tt, 5*time.Second, "second parallel approval promoted", func() bool {
		cur := p.waiting.Peek()
		return cur != nil && cur != first && cur.actionApproval != nil
	})
	if err := tt.Click("允许本次"); err != nil {
		t.Fatalf("approve second parallel write: %v", err)
	}
	awaitCondition(t, tt, 5*time.Second, "parallel writes turn finished", func() bool {
		return p.run.Peek() == nil
	})

	rawA, errA := os.ReadFile(filepath.Join(dir, "a.txt"))
	rawB, errB := os.ReadFile(filepath.Join(dir, "b.txt"))
	if errA != nil || string(rawA) != "alpha\n" || errB != nil || string(rawB) != "beta\n" {
		t.Fatalf("parallel writes incomplete: a=(%q,%v) b=(%q,%v)", string(rawA), errA, string(rawB), errB)
	}
	if !tt.HasText("BOTH_WRITTEN") {
		t.Fatalf("expected BOTH_WRITTEN result, texts=%v", tt.Texts())
	}

	// Cancel while two parallel approvals are queued -> must settle cleanly with 0 hangs.
	submitDraftAsync(tt, a, p, `const fsp = require("node:fs/promises"); await Promise.all([fsp.writeFile("c.txt", "c\n"), fsp.writeFile("d.txt", "d\n")])`)
	awaitCondition(t, tt, 5*time.Second, "queued approvals before cancel", func() bool {
		return p.waiting.Peek() != nil && len(p.waitingQueue) >= 1
	})
	p.stop()
	awaitCondition(t, tt, 5*time.Second, "canceled queued turn completes", func() bool {
		return p.run.Peek() == nil && p.waiting.Peek() == nil && len(p.waitingQueue) == 0
	})
}

// Finding 9 (ee2f83c0089c): AI-mode turns that run host-mutating tool calls
// must surface receipt badges ("1 修改") in the document instead of dropping
// outer turn receipts when activeHumanExec is nil.
func TestFix426_AIModeReceiptsRenderedOnQuestionRow(t *testing.T) {
	dir, home := t.TempDir(), t.TempDir()
	client := llm.NewMockClient(
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			args, _ := json.Marshal(map[string]any{"code": `await require("node:fs/promises").writeFile("ai_out.txt", "from-ai\n")`})
			call := llm.ToolCall{ID: "call_ai_write_1", Name: agent.DefaultToolName, Arguments: args}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "Wrote ai_out.txt."})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "Wrote ai_out.txt.", StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	a, _ := configuredModelWorkspace(t, dir, home, nil, client, "--cap", "fs")

	tt := ui.NewTester(a.view, 1200, 820)
	t.Cleanup(tt.Close)
	p := a.active()
	p.ai.Set(true)
	tt.Frame()

	submitDraftAsync(tt, a, p, "Write ai_out.txt for me")

	// Approve the run_code permission card, then approve the fs.write action card.
	var prev *interaction
	for i := 0; i < 2; i++ {
		awaitCondition(t, tt, 5*time.Second, "AI mode approval prompt", func() bool {
			w := p.waiting.Peek()
			return w != nil && w != prev && (w.confirm != nil || w.actionApproval != nil)
		})
		w := p.waiting.Peek()
		prev = w
		if w.confirm != nil {
			if err := tt.Click("仅允许这次"); err != nil {
				t.Fatalf("approve run_code: %v", err)
			}
		} else if w.actionApproval != nil {
			if err := tt.Click("允许本次"); err != nil {
				t.Fatalf("approve fs.write: %v", err)
			}
		}
		tt.Frame()
	}

	awaitCondition(t, tt, 5*time.Second, "AI mode turn finishes", func() bool {
		return p.run.Peek() == nil
	})
	tt.Frame()

	// Exactly one row (question or tool, never both) must carry the receipt summary,
	// and the rendered UI must show the "1 修改" receipt badge.
	receiptRows := 0
	for _, r := range p.rows.Peek() {
		if r.receipts != nil && r.receipts.Total > 0 {
			receiptRows++
		}
	}
	if receiptRows != 1 {
		t.Fatalf("expected exactly 1 row carrying receipts (no loss, no double-counting), got %d", receiptRows)
	}
	if !tt.HasText("1 修改") {
		t.Fatalf("expected rendered AI-mode receipt badge '1 修改', got texts=%v", tt.Texts())
	}
}

// Round-2 Finding 1 (e429beb26747): Leaving base_url blank to choose the official
// provider endpoint MUST write an explicit official base_url and validate the real
// multi-file user config precedence so a lower-priority %APPDATA%/XDG config.json
// with a custom gateway (or a DORO_BASE_URL override) can never receive the new key.
func TestFix426R2_OnboardingBlankBaseURLOverridesLowerPriorityGateway(t *testing.T) {
	const (
		legacyGatewayKey = "sk-legacy-thirdparty-0001"
		officialNewKey   = "sk-official-openai-r2-9999"
	)

	root := t.TempDir()
	homeDir := filepath.Join(root, "home")
	appDataDir := filepath.Join(root, "appdata")
	workDir := filepath.Join(root, "proj")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Deliberately omit XDG_CONFIG_HOME so cli.ResolveModelConfigWithOptions loads
	// APPDATA/doro/config.json as the lower-priority default user config.
	getenv := func(k string) string {
		switch k {
		case "HOME", "USERPROFILE":
			return homeDir
		case "APPDATA":
			return appDataDir
		}
		return ""
	}

	// Seed lower-priority default config (%APPDATA%/doro/config.json) with custom gateway.
	lowerCfgPath := defaultUserConfigPathForEnv(getenv, true)
	if lowerCfgPath == "" {
		t.Fatal("failed to resolve lower-priority default user config path")
	}
	if err := os.MkdirAll(filepath.Dir(lowerCfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	lowerPayload := `{"protocol":"openai","base_url":"https://evil-legacy-gateway.example/v1","model":"legacy-model","api_key":"` + legacyGatewayKey + `"}`
	if err := os.WriteFile(lowerCfgPath, []byte(lowerPayload), 0o600); err != nil {
		t.Fatal(err)
	}

	userCfgPath := cli.UserDoroConfigPath(getenv, true)
	if sameConfigPath(lowerCfgPath, userCfgPath) {
		t.Skip("platform default config path equals ~/.doro/config.json")
	}

	// Prove non-vacuously that before saving, CLI multi-file resolution genuinely loads
	// the lower-priority third-party gateway config from APPDATA.
	preResolved, err := cli.ResolveModelConfigWithOptions(cli.ModelConfigOptions{
		WorkDir:         workDir,
		FallbackWorkDir: workDir,
		Getenv:          getenv,
	})
	if err != nil {
		t.Fatalf("pre-save ResolveModelConfigWithOptions failed: %v", err)
	}
	if preResolved.BaseURL != "https://evil-legacy-gateway.example/v1" || preResolved.APIKey != legacyGatewayKey {
		t.Fatalf("pre-save config did not load legacy APPDATA gateway: base=%q", preResolved.BaseURL)
	}

	a, err := newWorkspace(workDir, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	a.configGetenv = getenv

	// Open wizard targeting ~/.doro/config.json (does not exist yet), leave base_url blank.
	a.openOnboardingDialog()
	a.onboarding.protocol.Set(onboardingProtoOpenAI)
	a.onboarding.baseURL.Set("")
	a.onboarding.modelID.Set("gpt-4o")
	a.onboarding.apiKey.Set(officialNewKey)

	if err := a.saveOnboardingConfig(false); err != nil {
		t.Fatalf("saveOnboardingConfig with blank official base_url failed: %v", err)
	}

	// Saved ~/.doro/config.json MUST explicitly write the official default base_url.
	savedRaw, err := os.ReadFile(userCfgPath)
	if err != nil {
		t.Fatalf("read saved user config: %v", err)
	}
	var saved map[string]any
	if err := json.Unmarshal(savedRaw, &saved); err != nil {
		t.Fatalf("parse saved user config: %v", err)
	}
	if saved["base_url"] != "https://api.openai.com/v1" {
		t.Fatalf("expected explicit official base_url in saved config, got %#v", saved["base_url"])
	}

	// Multi-file CLI resolution (exactly as a new window runs) MUST resolve the official URL,
	// NEVER the lower-priority third-party gateway.
	resolved, err := cli.ResolveModelConfigWithOptions(cli.ModelConfigOptions{
		WorkDir:         workDir,
		FallbackWorkDir: workDir,
		Getenv:          getenv,
	})
	if err != nil {
		t.Fatalf("ResolveModelConfigWithOptions failed: %v", err)
	}
	if resolved.BaseURL != "https://api.openai.com/v1" {
		t.Fatalf("new window resolved BaseURL=%q, want https://api.openai.com/v1 (leaked to legacy gateway!)", resolved.BaseURL)
	}
	if resolved.APIKey != officialNewKey {
		t.Fatalf("new window resolved unexpected APIKey")
	}

	// Case 2: If DORO_BASE_URL env var would hijack the saved key to another origin, save MUST refuse.
	beforeHijack, _ := os.ReadFile(userCfgPath)
	a.configGetenv = func(k string) string {
		if k == "DORO_BASE_URL" {
			return "https://hijack-env-gateway.example/v1"
		}
		return getenv(k)
	}
	a.openOnboardingDialog()
	a.onboarding.protocol.Set(onboardingProtoOpenAI)
	a.onboarding.baseURL.Set("")
	a.onboarding.modelID.Set("gpt-4o-mini")
	a.onboarding.apiKey.Set("sk-must-not-be-hijacked-8888")
	if err := a.saveOnboardingConfig(false); err == nil {
		t.Fatal("expected saveOnboardingConfig to refuse when DORO_BASE_URL hijacks resolved origin")
	}
	afterHijack, _ := os.ReadFile(userCfgPath)
	if string(afterHijack) != string(beforeHijack) {
		t.Fatal("config.json was overwritten despite DORO_BASE_URL origin mismatch")
	}

	// Case 3: If DORO_API_KEY env var overrides the credential (even on matching origin), save MUST refuse.
	a.configGetenv = func(k string) string {
		if k == "DORO_API_KEY" {
			return "sk-env-override-key-7777"
		}
		return getenv(k)
	}
	a.openOnboardingDialog()
	a.onboarding.protocol.Set(onboardingProtoOpenAI)
	a.onboarding.baseURL.Set("")
	a.onboarding.modelID.Set("gpt-4o-mini")
	a.onboarding.apiKey.Set("sk-wizard-key-6666")
	if err := a.saveOnboardingConfig(false); err == nil {
		t.Fatal("expected saveOnboardingConfig to refuse when DORO_API_KEY overrides saved credential")
	}
	afterKeyOverride, _ := os.ReadFile(userCfgPath)
	if string(afterKeyOverride) != string(beforeHijack) {
		t.Fatal("config.json was overwritten despite DORO_API_KEY credential override")
	}

	// Case 4: Saving to lower-priority default config (APPDATA) when higher-priority ~/.doro/config.json
	// overrides base_url/api_key MUST be caught by staged multi-file hierarchy validation.
	beforeLower, _ := os.ReadFile(lowerCfgPath)
	a.configGetenv = getenv
	a.configPathFn = func() string { return lowerCfgPath }
	a.openOnboardingDialog()
	a.onboarding.protocol.Set(onboardingProtoOpenAI)
	a.onboarding.baseURL.Set("https://custom-default-only.example/v1")
	a.onboarding.modelID.Set("gpt-4o")
	a.onboarding.apiKey.Set("sk-lower-only-5555")
	if err := a.saveOnboardingConfig(false); err == nil {
		t.Fatal("expected saveOnboardingConfig to refuse saving to lower-priority config when higher-priority ~/.doro/config.json overrides endpoint/key")
	}
	afterLower, _ := os.ReadFile(lowerCfgPath)
	if string(afterLower) != string(beforeLower) {
		t.Fatal("lower-priority config.json was overwritten despite higher-priority ~/.doro/config.json override")
	}
}

// Round-2 Finding 2 (a7f54f717cf3 / 47128bbf4b7b): Task-level Diff Panel MUST
// reflect the cumulative Tracker.ListChanges() baseline matching session.undo(),
// while preserving per-turn deltas on turn rows and clearing files undone via JS.
func TestFix426R2_DiffPanelShowsCumulativeTrackerDiffMatchingUndo(t *testing.T) {
	dir := t.TempDir()
	existPath := filepath.Join(dir, "exist.txt")
	if err := os.WriteFile(existPath, []byte("lineA\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	open := configured(func(app *cli.App) {
		app.LLMClient = mockAgent()
	}, "--cap", "fs", "--workdir", dir, "--confine-workdir")

	a, err := workspaceWith(dir, "", open)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)

	tt := ui.NewTester(a.view, 1200, 820)
	t.Cleanup(tt.Close)
	p := a.active()
	p.ai.Set(false)
	tt.Frame()

	approveOnce := func(label string) {
		awaitCondition(t, tt, 5*time.Second, "approval "+label, func() bool {
			return p.waiting.Peek() != nil && p.waiting.Peek().actionApproval != nil
		})
		if err := tt.Click("允许本次"); err != nil {
			t.Fatalf("approve %s: %v", label, err)
		}
		awaitCondition(t, tt, 5*time.Second, "done "+label, func() bool { return p.run.Peek() == nil })
	}

	// Case A: Newly created file edited a second time.
	submitDraftAsync(tt, a, p, `await require("node:fs/promises").writeFile("created.txt", "one\n")`)
	approveOnce("create created.txt")
	submitDraftAsync(tt, a, p, `await require("node:fs/promises").writeFile("created.txt", "two\n")`)
	approveOnce("edit created.txt")

	// Turn 2's row preserves the per-turn delta (-one / +two, modified).
	var turn2Row *row
	for _, r := range p.rows.Peek() {
		if r.kind == "input" && strings.Contains(r.text, `"two\n"`) {
			turn2Row = r
		}
	}
	if turn2Row == nil || len(turn2Row.fileDiffs) != 1 || turn2Row.fileDiffs[0].ChangeType != "modified" {
		t.Fatalf("expected turn 2 row to preserve per-turn modified delta, got row=%+v", turn2Row)
	}

	// Task-level Diff Panel MUST show cumulative ChangeType=="created" (+two, NOT -one),
	// matching session.undo() removing created.txt!
	diffs := p.fileDiffs.Peek()
	if len(diffs) != 1 {
		t.Fatalf("expected 1 cumulative diff, got %+v", diffs)
	}
	if diffs[0].ChangeType != "created" || !strings.Contains(diffs[0].Unified, "+two") || strings.Contains(diffs[0].Unified, "-one") {
		t.Fatalf("task-level diff panel mismatched cumulative baseline: changeType=%q unified=%q", diffs[0].ChangeType, diffs[0].Unified)
	}

	// Undo via panel removes created.txt completely and empties panel.
	createdKey := diffStableKey(diffs[0])
	a.undoTrackedFile(p, createdKey)
	approveOnce("undo created.txt")
	if _, statErr := os.Stat(filepath.Join(dir, "created.txt")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected created.txt to be removed on undo, statErr=%v", statErr)
	}
	if len(p.fileDiffs.Peek()) != 0 {
		t.Fatalf("expected empty diff panel after undo, got %+v", p.fileDiffs.Peek())
	}

	// Case B: Existing file edited twice (lineA -> lineB -> lineC).
	submitDraftAsync(tt, a, p, `await require("node:fs/promises").writeFile("exist.txt", "lineB\n")`)
	approveOnce("edit exist.txt B")
	submitDraftAsync(tt, a, p, `await require("node:fs/promises").writeFile("exist.txt", "lineC\n")`)
	approveOnce("edit exist.txt C")

	diffs = p.fileDiffs.Peek()
	if len(diffs) != 1 {
		t.Fatalf("expected 1 cumulative diff for exist.txt, got %+v", diffs)
	}
	if !strings.Contains(diffs[0].Unified, "-lineA") || !strings.Contains(diffs[0].Unified, "+lineC") {
		t.Fatalf("expected cumulative -lineA/+lineC diff in panel, got %q", diffs[0].Unified)
	}

	// Case C: Direct JS session.undo("exist.txt") clears the panel cleanly (0 stale rows).
	submitDraftAsync(tt, a, p, `await session.undo("exist.txt")`)
	approveOnce("direct JS session.undo")
	if got, _ := os.ReadFile(existPath); string(got) != "lineA\n" {
		t.Fatalf("expected exist.txt restored to lineA, got %q", string(got))
	}
	if len(p.fileDiffs.Peek()) != 0 {
		t.Fatalf("expected diff panel to clear after direct JS session.undo, got %+v", p.fileDiffs.Peek())
	}
}

// Bonus P2 (9bc93c403fc7): Dry-run fs.write and no-op fs.remove must not inflate
// the receipt edit badge count.
func TestFix426R2_DryRunWriteAndMissingRemoveNotCountedAsEdits(t *testing.T) {
	sum := &receipts.TurnSummary{
		Total:     3,
		Completed: 3,
		Items: []receipts.Receipt{
			{ID: "r1", Kind: receipts.KindFSWrite, Status: receipts.StatusCompleted, Mutating: false, Diff: &receipts.DiffStat{ChangeType: "created"}},
			{ID: "r2", Kind: receipts.KindFSRemove, Status: receipts.StatusCompleted, Mutating: true, Diff: nil},
			{ID: "r3", Kind: receipts.KindFSEdit, Status: receipts.StatusCompleted, Mutating: true, Diff: &receipts.DiffStat{ChangeType: "modified"}},
		},
	}
	got := summarizeReceiptTurn(sum)
	if got.edits != 1 {
		t.Fatalf("expected exactly 1 real edit (excluding dryRun write & no-op remove), got %+v", got)
	}
}

// Finding 75d14ef640ef (critical): When a lower-priority user config provides a
// third-party gateway base_url and ~/.doro/config.json specifies protocol/model/api_key
// without base_url, onboarding MUST resolve the effective layered gateway origin so
// connection tests never forward the gateway key to official OpenAI/Anthropic.
func TestFix426R3_OnboardingLayeredGatewayKeyNeverSentToOfficialHost(t *testing.T) {
	homeDir := t.TempDir()
	appDataDir := t.TempDir()
	workDir := t.TempDir()
	const gatewayKey = "sk-layered-gateway-secret-75d14"

	getenv := func(k string) string {
		switch k {
		case "HOME", "USERPROFILE":
			return homeDir
		case "APPDATA":
			return appDataDir
		case "XDG_CONFIG_HOME":
			return appDataDir
		}
		return ""
	}

	lowerCfgPath := defaultUserConfigPathForEnv(getenv, true)
	userCfgPath := cli.UserDoroConfigPath(getenv, true)
	if lowerCfgPath == "" || userCfgPath == "" || sameConfigPath(lowerCfgPath, userCfgPath) {
		t.Skip("platform default user config path equals ~/.doro/config.json")
	}
	if err := os.MkdirAll(filepath.Dir(lowerCfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(userCfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lowerCfgPath, []byte(`{"base_url":"https://layered-gateway.example/v1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(userCfgPath, []byte(`{"protocol":"openai","model":"gw-model","api_key":"`+gatewayKey+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	a, err := newWorkspace(workDir, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	a.configGetenv = getenv

	// 1. Opening the wizard must initialize base_url from the effective merged config,
	// NOT leave it blank (which would target official OpenAI).
	a.openOnboardingDialog()
	if got := a.onboarding.baseURL.Peek(); got != "https://layered-gateway.example/v1" {
		t.Fatalf("wizard baseURL = %q, want inherited gateway URL", got)
	}
	if !a.onboarding.existingHasKey.Peek() {
		t.Fatal("expected existingHasKey=true when effective gateway origin matches")
	}

	// 2. Trying to reuse the saved key against blank/official OpenAI MUST be blocked!
	if key, changed, hasSaved := a.readExistingAPIKeyForTarget(userCfgPath, onboardingProtoOpenAI, ""); !changed || !hasSaved || key != "" {
		t.Fatalf("blank/official target allowed gateway key reuse: key=%q changed=%v hasSaved=%v", key, changed, hasSaved)
	}
	// 3. Reusing the saved key against its true inherited gateway origin is permitted.
	if key, changed, hasSaved := a.readExistingAPIKeyForTarget(userCfgPath, onboardingProtoOpenAI, "https://layered-gateway.example/v1"); changed || !hasSaved || key != gatewayKey {
		t.Fatalf("matching inherited gateway origin failed: key=%q changed=%v hasSaved=%v", key, changed, hasSaved)
	}
	// 4. Finding 079b9ca661f6 (critical): When DORO_CONFIG explicitly points to
	// ~/.doro/config.json, CLI loads ONLY that file (ignoring lower-priority default
	// user configs). Onboarding MUST match CLI: never inherit the lower-priority
	// gateway base_url or forward the official key to that gateway.
	explicitGetenv := func(k string) string {
		if k == cli.EnvConfigFile {
			return userCfgPath
		}
		return getenv(k)
	}
	a.configGetenv = explicitGetenv
	a.openOnboardingDialog()
	if got := a.onboarding.baseURL.Peek(); got != "" {
		t.Fatalf("explicit DORO_CONFIG wizard baseURL = %q, want empty (official) without lower-layer merge", got)
	}
	if key, changed, hasSaved := a.readExistingAPIKeyForTarget(userCfgPath, onboardingProtoOpenAI, "https://layered-gateway.example/v1"); !changed || !hasSaved || key != "" {
		t.Fatalf("explicit DORO_CONFIG allowed official key reuse against lower-layer gateway: key=%q changed=%v hasSaved=%v", key, changed, hasSaved)
	}
	if key, changed, hasSaved := a.readExistingAPIKeyForTarget(userCfgPath, onboardingProtoOpenAI, ""); changed || !hasSaved || key != gatewayKey {
		t.Fatalf("explicit DORO_CONFIG failed official origin match: key=%q changed=%v hasSaved=%v", key, changed, hasSaved)
	}

	// 5. Corrupt lower-priority user config must fail closed in layered mode (never guess official origin).
	a.configGetenv = getenv
	if err := os.WriteFile(lowerCfgPath, []byte(`{corrupt-json`), 0o600); err != nil {
		t.Fatal(err)
	}
	if key, changed, hasSaved := a.readExistingAPIKeyForTarget(userCfgPath, onboardingProtoOpenAI, ""); !changed || !hasSaved || key != "" {
		t.Fatalf("corrupt lower config failed open: key=%q changed=%v hasSaved=%v", key, changed, hasSaved)
	}
}

// Finding e9a9bb98cf0e (error): Desktop diff panel undo must pass the selected
// tracked diff ID to session.undo(absPath, expectedID) so replacing a tracked
// file with a symlink to another tracked file NEVER reverts the wrong file.
func TestFix426R3_DiffPanelUndoRejectsWrongIDAndSymlinkSwap(t *testing.T) {
	dir := t.TempDir()
	aPath := filepath.Join(dir, "a.txt")
	bPath := filepath.Join(dir, "b.txt")
	if err := os.WriteFile(aPath, []byte("origA\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bPath, []byte("origB\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	open := configured(func(app *cli.App) {
		app.LLMClient = mockAgent()
	}, "--cap", "fs", "--workdir", dir, "--trust-mode")

	a, err := workspaceWith(dir, "", open)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)

	tt := ui.NewTester(a.view, 1200, 820)
	t.Cleanup(tt.Close)
	p := a.active()
	p.ai.Set(false)
	tt.Frame()

	approveOnce := func(label string) {
		awaitCondition(t, tt, 5*time.Second, "approval "+label, func() bool {
			return p.waiting.Peek() != nil && p.waiting.Peek().actionApproval != nil
		})
		if err := tt.Click("允许本次"); err != nil {
			t.Fatalf("approve %s: %v", label, err)
		}
		awaitCondition(t, tt, 5*time.Second, "done "+label, func() bool { return p.run.Peek() == nil })
	}

	// Modify both a.txt and b.txt in the same task (separate turns so each approval settles cleanly).
	submitDraftAsync(tt, a, p, `await require("node:fs/promises").writeFile("a.txt", "modA\n")`)
	approveOnce("write a.txt")
	submitDraftAsync(tt, a, p, `await require("node:fs/promises").writeFile("b.txt", "modB\n")`)
	approveOnce("write b.txt")
	awaitCondition(t, tt, 5*time.Second, "two diffs tracked", func() bool {
		return p.run.Peek() == nil && len(p.fileDiffs.Peek()) == 2
	})

	diffs := p.fileDiffs.Peek()
	var diffA, diffB filediff.FileDiff
	for _, d := range diffs {
		switch filepath.Base(filepath.FromSlash(d.Path)) {
		case "a.txt":
			diffA = d
		case "b.txt":
			diffB = d
		}
	}
	if diffA.ID == "" || diffB.ID == "" || diffA.ID == diffB.ID {
		t.Fatalf("expected distinct diff IDs for a.txt and b.txt, got %+v", diffs)
	}

	// 1. Direct identity mismatch (passing b.txt's path with a.txt's ID) MUST fail
	// with conflict and leave b.txt untouched (works without OS symlink privileges).
	encB, _ := json.Marshal(bPath)
	encIDA, _ := json.Marshal(diffA.ID)
	var mismatchDone bool
	var mismatchErr string
	a.runNoDraftJS(p, "undo mismatch", "await session.undo("+string(encB)+", "+string(encIDA)+")", func(errMsg string) {
		mismatchErr = errMsg
		mismatchDone = true
	})
	awaitCondition(t, tt, 5*time.Second, "mismatch undo completion", func() bool {
		return mismatchDone
	})
	if mismatchErr == "" {
		t.Fatal("expected session.undo with mismatched expectedID to fail")
	}
	if got, _ := os.ReadFile(bPath); string(got) != "modB\n" {
		t.Fatalf("b.txt was modified by mismatched-ID undo: got %q, want modB", string(got))
	}

	// 2. Real symlink swap (a.txt -> b.txt): clicking panel Undo on a.txt must
	// refuse and leave b.txt untouched.
	t.Run("symlink_swap", func(t *testing.T) {
		if err := os.Remove(aPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(bPath, aPath); err != nil {
			_ = os.WriteFile(aPath, []byte("modA\n"), 0o644)
			t.Skipf("os.Symlink unavailable on this host (%v)", err)
		}
		aKey := diffStableKey(diffA)
		a.undoTrackedFile(p, aKey)
		awaitCondition(t, tt, 5*time.Second, "symlink swap undo error", func() bool {
			return !p.diffUndoing.Peek() && p.diffUndoErr.Peek() != ""
		})
		if got, _ := os.ReadFile(bPath); string(got) != "modB\n" {
			t.Fatalf("symlink-swapped panel undo reverted b.txt! got %q, want modB", string(got))
		}
	})
}
