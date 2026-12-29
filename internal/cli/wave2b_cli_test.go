package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

func TestWave2B_ApprovalFlagAndSecretEnvConfig(t *testing.T) {
	wsDir := t.TempDir()
	userCfgDir := t.TempDir()
	doroCfgDir := filepath.Join(userCfgDir, "doro")
	if err := os.MkdirAll(doroCfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(doroCfgDir, "config.json"), []byte(`{
		"extra_secret_env_vars": ["CORP_DEPLOY_KEY", "CUSTOM_DSN"]
	}`), 0o600); err != nil {
		t.Fatal(err)
	}

	getenv := func(k string) string {
		switch k {
		case "XDG_CONFIG_HOME", "APPDATA":
			return userCfgDir
		case "HOME", "USERPROFILE":
			return t.TempDir()
		default:
			return ""
		}
	}

	// 1. Default --show-config uses approval_mode="yolo" and merges user-level extra_secret_env_vars + CLI --secret-env.
	var out, errBuf bytes.Buffer
	app := NewApp("test", strings.NewReader(""), &out, &errBuf)
	app.WorkDir = wsDir
	app.Getenv = getenv
	code := app.Run([]string{"--show-config", "--secret-env", "CLI_EXTRA_SECRET"})
	if code != 0 {
		t.Fatalf("--show-config exit=%d stderr=%q", code, errBuf.String())
	}
	var eff EffectiveConfig
	if err := json.Unmarshal(out.Bytes(), &eff); err != nil {
		t.Fatalf("unmarshal EffectiveConfig: %v\n%s", err, out.String())
	}
	if eff.ApprovalMode != string(approval.ModeYOLO) {
		t.Fatalf("default ApprovalMode = %q, want yolo", eff.ApprovalMode)
	}
	for _, want := range []string{"CORP_DEPLOY_KEY", "CUSTOM_DSN", "CLI_EXTRA_SECRET"} {
		if !slices.Contains(eff.ExtraSecretEnvVars, want) {
			t.Fatalf("ExtraSecretEnvVars = %v, missing %q", eff.ExtraSecretEnvVars, want)
		}
	}

	// 2. Valid --approval modes parse cleanly; invalid mode exits 2.
	for _, m := range []string{"yolo", "mutating", "all", "readonly"} {
		out.Reset()
		errBuf.Reset()
		if c := app.Run([]string{"--approval", m, "--show-config"}); c != 0 {
			t.Fatalf("--approval %s exit=%d stderr=%q", m, c, errBuf.String())
		}
		var got EffectiveConfig
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal --approval %s: %v", m, err)
		}
		if got.ApprovalMode != m {
			t.Fatalf("ApprovalMode = %q, want %q", got.ApprovalMode, m)
		}
	}
	out.Reset()
	errBuf.Reset()
	if c := app.Run([]string{"--approval", "bogus", "--show-config"}); c != 2 {
		t.Fatalf("invalid --approval exit=%d, want 2 (stderr=%q)", c, errBuf.String())
	}

	// 3. Workspace .doro.json MUST NOT configure extra_secret_env_vars.
	wsForbidden := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsForbidden, ".doro.json"), []byte(`{"extra_secret_env_vars":["FOO"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	appWS := NewApp("test", strings.NewReader(""), &out, &errBuf)
	appWS.WorkDir = wsForbidden
	appWS.Getenv = getenv
	out.Reset()
	errBuf.Reset()
	if c := appWS.Run([]string{"--show-config"}); c != 2 || !strings.Contains(errBuf.String(), "extra_secret_env_vars") {
		t.Fatalf("workspace extra_secret_env_vars should exit 2, got code=%d stderr=%q", c, errBuf.String())
	}
}

func TestWave2B_ApprovalEnforcementAndProjectContextPrompt(t *testing.T) {
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, "go.mod"), []byte("module example.com/demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "AGENTS.md"), []byte("Always run go test ./... before finishing."), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. buildAgentSystemPrompt injects projectctx + #57 coding guidance when --cap fs,exec,
	//    and omits both when --cap none.
	var capturedSystem string
	mock := llm.NewMockClient(
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			capturedSystem = req.System
			tc := llm.ToolCall{
				ID:        "tc-write",
				Name:      "run_code",
				Arguments: json.RawMessage(`{"code":"let msg = ''; try { await fs.write('blocked.txt', 'nope'); } catch (e) { msg = String(e.message || e); } msg"}`),
			}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "done"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "done", StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	var (
		out, errBuf bytes.Buffer
		sawAction   bool
	)
	app := NewApp("test", strings.NewReader(""), &out, &errBuf)
	app.WorkDir = wsDir
	app.Getenv = func(string) string { return "" }
	app.LLMClient = mock
	app.ActionDecider = approval.DeciderFunc(func(_ context.Context, act approval.Action) (approval.Reply, error) {
		if act.Kind == approval.ActionFSWrite && act.Target == "blocked.txt" {
			sawAction = true
			return approval.Reply{Decision: approval.DenyOnce, Reason: "blocked by CLI decider"}, nil
		}
		return approval.Reply{Decision: approval.AllowOnce}, nil
	})

	code := app.Run([]string{"-p", "try write", "--cap", "fs,exec", "--approval", "mutating"})
	if code != 0 {
		t.Fatalf("-p --approval mutating exit=%d stderr=%q", code, errBuf.String())
	}
	if !sawAction {
		t.Fatalf("App.ActionDecider was not invoked for fs.write under --approval mutating")
	}
	if _, statErr := os.Stat(filepath.Join(wsDir, "blocked.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("denied fs.write created blocked.txt on disk!")
	}
	if !strings.Contains(capturedSystem, "Always run go test") || !strings.Contains(capturedSystem, "advisory coding conventions") {
		t.Fatalf("system prompt missing projectctx AGENTS.md with advisory framing:\n%s", capturedSystem)
	}
	if !strings.Contains(capturedSystem, "Coding workflow:") || !strings.Contains(capturedSystem, "fs.diff()") {
		t.Fatalf("system prompt missing #57 coding workflow guidance:\n%s", capturedSystem)
	}

	// Zero-cap prompt must NOT inject projectctx or Coding workflow.
	nonePrompt := buildAgentSystemPrompt(EffectiveConfig{
		Mode:     ModePrompt,
		WorkDir:  wsDir,
		HostCaps: []string{},
	}, "")
	if strings.Contains(nonePrompt, "Always run go test") || strings.Contains(nonePrompt, "Coding workflow:") {
		t.Fatalf("zero-cap prompt unexpectedly injected projectctx or coding workflow:\n%s", nonePrompt)
	}
}

func TestWave2B_SecretEnvErrorRedaction(t *testing.T) {
	const leak = "sk-real-secret-999888"

	// 1. CLI --secret-env NAME=VALUE must NOT echo secret value to stderr.
	var stdout, stderr bytes.Buffer
	app := NewApp("test", strings.NewReader(""), &stdout, &stderr)
	app.WorkDir = t.TempDir()
	code := app.Run([]string{"run", "--secret-env", "API_TOK=" + leak, "--show-config"})
	if code == ExitOK {
		t.Fatalf("expected non-zero exit for --secret-env with '='")
	}
	if strings.Contains(stderr.String(), leak) || strings.Contains(stdout.String(), leak) {
		t.Fatalf("--secret-env error leaked secret literal! stderr=%q", stderr.String())
	}
	if !strings.Contains(stderr.String(), "API_TOK=<redacted>") {
		t.Fatalf("expected redacted hint in stderr, got %q", stderr.String())
	}

	// 2. CommonFlags.Validate with '=' must NOT echo secret value.
	f := CommonFlags{ExtraSecretEnvVars: []string{"API_TOK=" + leak}, MaxResultBytes: 1024, MaxLogBytes: 1024, MaxSummaryBytes: 2048}
	if err := f.Validate(ModeRun); err == nil || strings.Contains(err.Error(), leak) {
		t.Fatalf("Validate error leaked secret or succeeded: %v", err)
	}

	// 3. config.json extra_secret_env_vars with '=' must NOT echo secret value.
	cfgDir := t.TempDir()
	cfgFile := filepath.Join(cfgDir, "config.json")
	if err := os.WriteFile(cfgFile, []byte(`{"extra_secret_env_vars":["API_TOK=`+leak+`"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var out2, err2 bytes.Buffer
	app2 := NewApp("test", strings.NewReader(""), &out2, &err2)
	app2.WorkDir = t.TempDir()
	code2 := app2.Run([]string{"--config", cfgFile, "--show-config"})
	if code2 == ExitOK {
		t.Fatalf("expected non-zero exit for invalid extra_secret_env_vars in config.json")
	}
	if strings.Contains(err2.String(), leak) {
		t.Fatalf("config.json extra_secret_env_vars error leaked secret literal! stderr=%q", err2.String())
	}
}

func TestModelConfig_UTF8BOMToleranceAndWorkspaceEnforcement(t *testing.T) {
	bom := []byte{0xEF, 0xBB, 0xBF}
	emptyEnv := func(string) string { return "" }

	// 1. Explicit --config user config.json with leading UTF-8 BOM (e.g. PowerShell 5.1 Set-Content -Encoding UTF8) parses cleanly.
	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.json")
	userJSON := append(append([]byte(nil), bom...), []byte(`{"protocol":"openai","model":"bom-model","api_key":"sk-bom-test-123","base_url":"http://127.0.0.1:3425/v1"}`)...)
	if err := os.WriteFile(cfgPath, userJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	mc, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		ConfigPath: cfgPath,
		WorkDir:    t.TempDir(),
		Getenv:     emptyEnv,
	})
	if err != nil {
		t.Fatalf("ResolveModelConfigWithOptions with UTF-8 BOM failed: %v", err)
	}
	if mc.Model != "bom-model" || mc.Protocol != "openai" || mc.APIKey != "sk-bom-test-123" {
		t.Fatalf("unexpected BOM-parsed ModelConfig: %+v", mc)
	}

	// 2. Default user config + workspace .doro.json BOTH with leading UTF-8 BOM merge cleanly.
	userCfgRoot := t.TempDir()
	userDoroDir := filepath.Join(userCfgRoot, "doro")
	if err := os.MkdirAll(userDoroDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userDoroDir, "config.json"), userJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	userEnv := func(k string) string {
		switch k {
		case "XDG_CONFIG_HOME", "APPDATA":
			return userCfgRoot
		case "HOME", "USERPROFILE":
			return t.TempDir()
		default:
			return ""
		}
	}
	wsOK := t.TempDir()
	wsOKJSON := append(append([]byte(nil), bom...), []byte(`{"model":"ws-bom-model"}`)...)
	if err := os.WriteFile(filepath.Join(wsOK, ".doro.json"), wsOKJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	mc2, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		WorkDir: wsOK,
		Getenv:  userEnv,
	})
	if err != nil {
		t.Fatalf("ResolveModelConfigWithOptions with valid BOM .doro.json failed: %v", err)
	}
	if mc2.Model != "ws-bom-model" || mc2.APIKey != "sk-bom-test-123" {
		t.Fatalf("expected ws-bom-model override from BOM .doro.json, got %+v", mc2)
	}

	// 3. Workspace .doro.json with leading UTF-8 BOM MUST STILL reject forbidden security keys (api_key / host_caps / extra_secret_env_vars).
	for _, tc := range []struct {
		name string
		body string
		want error
	}{
		{"api_key", `{"api_key":"sk-forbidden"}`, ErrWorkspaceAPIKeyNotAllowed},
		{"host_caps", `{"host_caps":{"interactive":["fs"]}}`, ErrWorkspaceHostCapsNotAllowed},
		{"extra_secret_env_vars", `{"extra_secret_env_vars":["MY_SECRET"]}`, ErrWorkspaceSecretEnvNotAllowed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wsBad := t.TempDir()
			raw := append(append([]byte(nil), bom...), []byte(tc.body)...)
			if err := os.WriteFile(filepath.Join(wsBad, ".doro.json"), raw, 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := ResolveModelConfigWithOptions(ModelConfigOptions{
				ConfigPath: cfgPath,
				WorkDir:    wsBad,
				Getenv:     emptyEnv,
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("BOM workspace .doro.json (%s) err=%v, want %v", tc.name, err, tc.want)
			}
		})
	}
}

func TestCLI_SecretEnvRedactsConsoleAndJSOutputAndMCPBridgeEnv(t *testing.T) {
	wsDir := t.TempDir()
	const customCred = "synthetic-custom-cred-987654"
	const deployCred = "synthetic-deploy-cred-456789"
	t.Setenv("CUSTOM_CRED", customCred)
	t.Setenv("DEPLOY_CRED", deployCred)

	homeDir := t.TempDir()
	env := mapEnv(map[string]string{
		"HOME":            homeDir,
		"USERPROFILE":     homeDir,
		"XDG_CONFIG_HOME": homeDir,
	})

	script := `console.log("log:" + "` + customCred + `"); "val:" + "` + customCred + `"`

	// 1. Live streaming mode (`doro run --secret-env CUSTOM_CRED -`): console.log must be redacted.
	appLive, outLive, errLive := newTestApp(script, env)
	appLive.WorkDir = wsDir
	if code := appLive.Run([]string{"run", "--trust-mode=false", "--secret-env", "CUSTOM_CRED", "-"}); code != ExitOK {
		t.Fatalf("run live exit=%d out=%q err=%q", code, outLive.String(), errLive.String())
	}
	if strings.Contains(outLive.String(), customCred) {
		t.Fatalf("run live stdout leaked --secret-env CUSTOM_CRED: %q", outLive.String())
	}
	if !strings.Contains(outLive.String(), "***") {
		t.Fatalf("run live stdout missing redaction mask: %q", outLive.String())
	}

	// 2. JSON mode (`doro run --json --secret-env CUSTOM_CRED -`): both Result.Logs and Result.Value redacted.
	appJSON, outJSON, errJSON := newTestApp(script, env)
	appJSON.WorkDir = wsDir
	if code := appJSON.Run([]string{"run", "--trust-mode=false", "--json", "--secret-env", "CUSTOM_CRED", "-"}); code != ExitOK {
		t.Fatalf("run json exit=%d out=%q err=%q", code, outJSON.String(), errJSON.String())
	}
	if strings.Contains(outJSON.String(), customCred) {
		t.Fatalf("run json leaked --secret-env CUSTOM_CRED: %q", outJSON.String())
	}
	var receipt mode.Result
	if err := json.Unmarshal(outJSON.Bytes(), &receipt); err != nil {
		t.Fatalf("unmarshal receipt: %v", err)
	}
	if len(receipt.Logs) != 1 || receipt.Logs[0].Message != "log:***" || receipt.Value != "val:***" {
		t.Fatalf("unexpected redacted receipt: logs=%+v value=%#v", receipt.Logs, receipt.Value)
	}

	// 3. Dynamic Vault.Put secrets registered on buildRes.WindowState must be visible to buildModeOptions.Redact.
	common := DefaultCommonFlagsForMode(ModeRun)
	common.TrustMode = true
	common.HostCaps = common.finalizeHostCaps(ModeRun)
	common.ExtraSecretEnvVars = []string{"CUSTOM_CRED", "DEPLOY_CRED"}
	buildRes, err := appLive.buildModules(context.Background(), common)
	if err != nil {
		t.Fatalf("buildModules: %v", err)
	}
	defer buildRes.Close()
	mOpts := appLive.buildModeOptions(common, buildRes)
	const dynamicSec = "dynamic-vault-put-secret-5555"
	buildRes.WindowState.Vault().Put("DYN_TOKEN", dynamicSec)
	if got := mOpts.Redact("prefix " + dynamicSec + " " + customCred); strings.Contains(got, dynamicSec) || strings.Contains(got, customCred) {
		t.Fatalf("buildModeOptions.Redact missed dynamic or --secret-env secret: %q", got)
	}

	// 4. 615cc131cc45: stdio MCP bridge scrubber & ChildEnv strip DEPLOY_CRED and redact its literal.
	bridgeScrubber := appLive.buildSecretScrubberForFlags(common)
	if !bridgeScrubber.MatchesValue(deployCred) {
		t.Fatalf("buildSecretScrubberForFlags did not register --secret-env DEPLOY_CRED")
	}
	filteredMCP := ChildEnv(secrets.CleanSubprocessEnv(os.Environ(), bridgeScrubber, common.ExtraSecretEnvVars))
	for _, entry := range filteredMCP {
		if strings.HasPrefix(entry, "DEPLOY_CRED=") || strings.Contains(entry, deployCred) {
			t.Fatalf("filtered MCP bridge env leaked DEPLOY_CRED: %q", entry)
		}
	}
}

func TestCLI_InteractiveActionDeciderPromptsAndFailsClosedNonInteractive(t *testing.T) {
	const secVal = "approval-prompt-secret-12345"
	sc := secrets.NewSecretScrubber(secVal)

	// 1. Non-interactive (forcePrompt=false, pipe stdin) fails closed with ErrNoChannel.
	var errOut bytes.Buffer
	appNonInt := &App{
		Stdin:  strings.NewReader("y\n"),
		Stderr: &errOut,
	}
	decNonInt := appNonInt.interactiveActionDecider(false, sc)
	if _, err := decNonInt.DecideAction(context.Background(), approval.Action{
		Kind:   approval.ActionFSWrite,
		Target: "notes.txt",
	}); !errors.Is(err, approval.ErrNoChannel) {
		t.Fatalf("non-interactive DecideAction err = %v, want ErrNoChannel", err)
	}

	// 2. Interactive (forcePrompt=true): "y\n" allows once, "n\n" denies once, and prompt redacts secrets.
	var promptOut bytes.Buffer
	appInt := &App{
		Stdin:  strings.NewReader("y\nn\n"),
		Stderr: &promptOut,
	}
	decInt := appInt.interactiveActionDecider(true, sc)
	r1, err := decInt.DecideAction(context.Background(), approval.Action{
		Kind:           approval.ActionExecRun,
		Target:         "deploy " + secVal,
		Detail:         "token=" + secVal,
		SecretEnvNames: []string{"DEPLOY_KEY"},
	})
	if err != nil || r1.Decision != approval.AllowOnce {
		t.Fatalf("first DecideAction = (%+v, %v), want AllowOnce", r1, err)
	}
	if strings.Contains(promptOut.String(), secVal) {
		t.Fatalf("approval prompt leaked secret: %q", promptOut.String())
	}
	if !strings.Contains(promptOut.String(), "secretEnv: DEPLOY_KEY") {
		t.Fatalf("approval prompt missing secretEnv names: %q", promptOut.String())
	}
	r2, err := decInt.DecideAction(context.Background(), approval.Action{
		Kind:   approval.ActionFSWrite,
		Target: "notes.txt",
	})
	if err != nil || r2.Decision != approval.DenyOnce {
		t.Fatalf("second DecideAction = (%+v, %v), want DenyOnce", r2, err)
	}
}
