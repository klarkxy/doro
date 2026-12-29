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
	submitDraftAsync(tt, a, p, `await require("fs").write("a.txt", "one\n")`)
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
	submitDraftAsync(tt, a, p, `await require("fs").write("a.txt", "two\nthree\n")`)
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
	submitDraftAsync(tt, a, p, `await require("fs").write("a.txt", "root-new\n")`)
	awaitCondition(t, tt, 5*time.Second, "approve root write", func() bool {
		return p.waiting.Peek() != nil && p.waiting.Peek().actionApproval != nil
	})
	if err := tt.Click("允许本次"); err != nil {
		t.Fatalf("approve root write: %v", err)
	}
	awaitCondition(t, tt, 5*time.Second, "root write done", func() bool { return p.run.Peek() == nil })

	// Turn 2: cd("sub") then modify sub/a.txt (whose display path is also "a.txt").
	submitDraftAsync(tt, a, p, `require("workspace").cd("sub"); await require("fs").write("a.txt", "sub-new\n")`)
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
	submitDraftAsync(tt, a, p, `const fs = require("fs"); await Promise.all([fs.write("a.txt", "alpha\n"), fs.write("b.txt", "beta\n")]); "BOTH_WRITTEN"`)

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
	submitDraftAsync(tt, a, p, `const fs = require("fs"); await Promise.all([fs.write("c.txt", "c\n"), fs.write("d.txt", "d\n")])`)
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
			args, _ := json.Marshal(map[string]any{"code": `await require("fs").write("ai_out.txt", "from-ai\n")`})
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
