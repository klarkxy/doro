package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/mode"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func runShowConfigRaw(t *testing.T, wsDir string, env func(string) string, args ...string) (EffectiveConfig, map[string]any) {
	t.Helper()
	app, stdout, stderr := newTestApp("", env)
	app.WorkDir = wsDir
	if code := app.Run(args); code != ExitOK {
		t.Fatalf("Run(%v) exit=%d want 0; stderr=%q stdout=%q", args, code, stderr.String(), stdout.String())
	}
	var eff EffectiveConfig
	if err := json.Unmarshal(stdout.Bytes(), &eff); err != nil {
		t.Fatalf("unmarshal EffectiveConfig for %v: %v\nraw=%s", args, err, stdout.String())
	}
	var raw map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &raw); err != nil {
		t.Fatalf("unmarshal raw JSON for %v: %v\nraw=%s", args, err, stdout.String())
	}
	return eff, raw
}

func TestHostCapsEntryDefaultsAndShowConfig(t *testing.T) {
	wsDir := t.TempDir()

	// 1. Default matrix across all 6 entrypoints, plus absence of legacy presets fields.
	for _, tc := range []struct {
		name     string
		args     []string
		wantCaps []string
		wantMods []string
	}{
		{"doro", []string{"--show-config"}, []string{"fs", "exec", "env"}, []string{"exec", "workspace"}},
		{"repl", []string{"repl", "--show-config"}, []string{"fs", "exec", "env"}, []string{"exec", "workspace"}},
		{"run", []string{"run", "--show-config"}, []string{"fs", "exec", "env"}, []string{"exec", "workspace"}},
		{"prompt", []string{"-p", "hi", "--show-config"}, []string{}, []string{}},
		{"mcp", []string{"mcp", "--show-config"}, []string{}, []string{}},
		{"acp", []string{"acp", "--show-config"}, []string{}, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eff, raw := runShowConfigRaw(t, wsDir, emptyEnv, tc.args...)
			if !reflect.DeepEqual(eff.HostCaps, tc.wantCaps) {
				t.Fatalf("%s host_caps = %v, want %v", tc.name, eff.HostCaps, tc.wantCaps)
			}
			if !reflect.DeepEqual(eff.RegisteredModules, tc.wantMods) {
				t.Fatalf("%s registered_modules = %v, want %v", tc.name, eff.RegisteredModules, tc.wantMods)
			}
			if _, hasPresets := raw["presets"]; hasPresets {
				t.Fatalf("%s --show-config must not contain legacy presets field: %v", tc.name, raw)
			}
			if _, hasDetails := raw["preset_details"]; hasDetails {
				t.Fatalf("%s --show-config must not contain legacy preset_details field: %v", tc.name, raw)
			}
			if raw["host_caps"] == nil {
				t.Fatalf("%s --show-config host_caps must be JSON array (never null): %v", tc.name, raw)
			}
		})
	}

	// 2. Normalized expanded output in --show-config.
	for _, tc := range []struct {
		name     string
		args     []string
		wantCaps []string
	}{
		{"exec_implies_env", []string{"-p", "hi", "--cap", "fs,exec", "--show-config"}, []string{"fs", "exec", "env"}},
		{"fs_covers_fs_read", []string{"mcp", "--cap", "fs:read", "--cap", "fs", "--show-config"}, []string{"fs"}},
		{"fs_read_plus_exec", []string{"acp", "--cap", "fs:read", "--cap", "exec", "--show-config"}, []string{"fs:read", "exec", "env"}},
		{"env_only", []string{"run", "--cap", "env", "--show-config"}, []string{"env"}},
		{"none_clears_default", []string{"run", "--cap", "none", "--show-config"}, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eff, _ := runShowConfigRaw(t, wsDir, emptyEnv, tc.args...)
			if !reflect.DeepEqual(eff.HostCaps, tc.wantCaps) {
				t.Fatalf("args %v host_caps = %v, want %v", tc.args, eff.HostCaps, tc.wantCaps)
			}
		})
	}
}

func TestHostCapsCLIOverrideMergeAndNoneIsolation(t *testing.T) {
	homeDir := t.TempDir()
	wsDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(homeDir, ".doro"), 0o755); err != nil {
		t.Fatal(err)
	}
	userCfg := `{
		"host_caps": {
			"interactive": ["fs", "exec"],
			"repl": ["fs", "exec"],
			"run": ["fs", "exec"],
			"prompt": ["fs", "exec"],
			"acp": ["fs", "exec"]
		}
	}`
	if err := os.WriteFile(filepath.Join(homeDir, ".doro", "config.json"), []byte(userCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	userEnv := mapEnv(map[string]string{"HOME": homeDir, "USERPROFILE": homeDir})

	// 1. First explicit --cap completely replaces both user config and entry defaults (zero residual exec/env).
	for _, args := range [][]string{
		{"--cap", "fs:read", "--show-config"},
		{"repl", "--cap", "fs:read", "--show-config"},
		{"run", "--cap", "fs:read", "--show-config"},
		{"-p", "hi", "--cap", "fs:read", "--show-config"},
		{"acp", "--cap", "fs:read", "--show-config"},
	} {
		eff, _ := runShowConfigRaw(t, wsDir, userEnv, args...)
		if !reflect.DeepEqual(eff.HostCaps, []string{"fs:read"}) {
			t.Fatalf("args %v: host_caps = %v, want [fs:read] (no residual exec/env)", args, eff.HostCaps)
		}
		if !reflect.DeepEqual(eff.RegisteredModules, []string{"workspace"}) {
			t.Fatalf("args %v: registered_modules = %v, want [workspace]", args, eff.RegisteredModules)
		}
	}

	// Verify runtime behavior of `doro run --cap fs:read` has ZERO residual exec/env.
	if err := os.WriteFile(filepath.Join(wsDir, "note.txt"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	checkScript := filepath.Join(wsDir, "check_replace.js")
	scriptBody := `
		const fsp = require("node:fs/promises");
		let execErr = "", writeErr = "";
		try { require("exec"); } catch (e) { execErr = String(e.message || e); }
		try { await fsp.writeFile("blocked.txt", "no"); } catch (e) { writeErr = String(e.code || e.message || e); }
		({
			content: await fsp.readFile("note.txt", "utf8"),
			writeErr,
			hasDollar: typeof globalThis.$,
			envCount: Object.keys(process.env || {}).length,
			execErr
		})
	`
	if err := os.WriteFile(checkScript, []byte(scriptBody), 0o600); err != nil {
		t.Fatal(err)
	}
	appRun, outRun, errRun := newTestApp("", userEnv)
	appRun.WorkDir = wsDir
	if code := appRun.Run([]string{"run", "--cap", "fs:read", "--json", checkScript}); code != ExitOK {
		t.Fatalf("run --cap fs:read exit=%d stderr=%q", code, errRun.String())
	}
	for _, want := range []string{`"content":"ok"`, `"writeErr":"EROFS"`, `"hasDollar":"undefined"`, `"envCount":0`} {
		if !strings.Contains(outRun.String(), want) {
			t.Fatalf("run --cap fs:read missing %q in output:\n%s", want, outRun.String())
		}
	}

	// 2. MCP config host_caps is completely replaced by CLI --cap (including --cap none).
	mcpCfgPath := filepath.Join(t.TempDir(), "doro.mcp.json")
	if err := os.WriteFile(mcpCfgPath, []byte(`{"host_caps":["fs","exec"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	effMCPCfg, _ := runShowConfigRaw(t, wsDir, emptyEnv, "mcp", "--config", mcpCfgPath, "--show-config")
	if !reflect.DeepEqual(effMCPCfg.HostCaps, []string{"fs", "exec", "env"}) {
		t.Fatalf("mcp --config host_caps = %v, want [fs exec env]", effMCPCfg.HostCaps)
	}
	effMCPRO, _ := runShowConfigRaw(t, wsDir, emptyEnv, "mcp", "--config", mcpCfgPath, "--cap", "fs:read", "--show-config")
	if !reflect.DeepEqual(effMCPRO.HostCaps, []string{"fs:read"}) {
		t.Fatalf("mcp --config --cap fs:read host_caps = %v, want [fs:read]", effMCPRO.HostCaps)
	}
	effMCPNone, _ := runShowConfigRaw(t, wsDir, emptyEnv, "mcp", "--config", mcpCfgPath, "--cap", "none", "--show-config")
	if !reflect.DeepEqual(effMCPNone.HostCaps, []string{}) {
		t.Fatalf("mcp --config --cap none host_caps = %v, want []", effMCPNone.HostCaps)
	}

	// 3. --cap none clears built-in host capabilities WITHOUT affecting explicit --modules-dir or --mcp-server.
	modsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(modsDir, "greet.js"), []byte(`exports.hi = () => "hello-mod";`), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "cap-none-mcp", Version: "1.0"}, nil)
	type pongOut struct {
		OK bool `json:"ok"`
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "ping", Description: "ping"}, func(_ context.Context, _ *mcp.CallToolRequest, _ map[string]any) (*mcp.CallToolResult, pongOut, error) {
		return nil, pongOut{OK: true}, nil
	})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer ts.Close()

	noneScript := filepath.Join(wsDir, "none_with_ext.js")
	if err := os.WriteFile(noneScript, []byte(`
		let fsErr = "";
		try { require("fs"); } catch (e) { fsErr = String(e.message || e); }
		const mod = require("greet").hi();
		const mcpRes = (await require("mcp/mock").call("ping", {})).ok;
		({ mod, mcpRes, fsBlocked: fsErr.length > 0 })
	`), 0o600); err != nil {
		t.Fatal(err)
	}
	appNone, outNone, errNone := newTestApp("", userEnv)
	appNone.WorkDir = wsDir
	if code := appNone.Run([]string{"run", "--cap", "none", "--modules-dir", modsDir, "--mcp-server", "mock=" + ts.URL, "--json", noneScript}); code != ExitOK {
		t.Fatalf("run --cap none --modules-dir --mcp-server exit=%d stderr=%q", code, errNone.String())
	}
	for _, want := range []string{`"mod":"hello-mod"`, `"mcpRes":true`, `"fsBlocked":true`} {
		if !strings.Contains(outNone.String(), want) {
			t.Fatalf("run --cap none with modules/mcp missing %q:\n%s", want, outNone.String())
		}
	}

	// 4. Reject invalid --cap specs and forbid --host-cap alias across entries.
	badInvocations := [][]string{
		{"--cap", ""},
		{"--cap", "fs,,exec"},
		{"--cap", ","},
		{"--cap", "all"},
		{"--cap", "ALL"},
		{"--cap", "bogus"},
		{"--cap", "none,fs:read"},
		{"--cap", "fs:read,none"},
		{"--cap", "none", "--cap", "fs:read"},
		{"--cap", "fs:read", "--cap", "none"},
		{"--cap", "none", "--cap", "none"},
		{"--host-cap", "fs"},
		{"run", "--host-cap", "fs", checkScript},
		{"mcp", "--host-cap", "fs"},
		{"acp", "--host-cap", "fs"},
		{"repl", "--cap", "all"},
		{"-p", "hi", "--cap", "none", "--cap", "env"},
	}
	for _, argv := range badInvocations {
		appBad, _, errBad := newTestApp("", emptyEnv)
		appBad.WorkDir = wsDir
		if code := appBad.Run(argv); code != ExitSyntaxError {
			t.Errorf("Run(%v) exit = %d, want %d (stderr=%q)", argv, code, ExitSyntaxError, errBad.String())
		}
	}
}

func TestHostCapsUserConfigAndMCPIsolation(t *testing.T) {
	wsDir := t.TempDir()

	// 1. Per-entry user config overrides (including [] clear and omitted inherit), NEVER spreading to mcp.
	homeDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(homeDir, ".doro"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgContent := `{
		"host_caps": {
			"interactive": [],
			"repl": ["fs:read"],
			"prompt": ["fs:read"],
			"acp": ["fs:read", "exec"]
		}
	}`
	if err := os.WriteFile(filepath.Join(homeDir, ".doro", "config.json"), []byte(cfgContent), 0o600); err != nil {
		t.Fatal(err)
	}
	env := mapEnv(map[string]string{"HOME": homeDir, "USERPROFILE": homeDir})

	for _, tc := range []struct {
		name     string
		args     []string
		wantCaps []string
	}{
		{"interactive_explicit_empty_clears_default", []string{"--show-config"}, []string{}},
		{"repl_configured_fs_read", []string{"repl", "--show-config"}, []string{"fs:read"}},
		{"run_omitted_inherits_default", []string{"run", "--show-config"}, []string{"fs", "exec", "env"}},
		{"prompt_configured_fs_read", []string{"-p", "hi", "--show-config"}, []string{"fs:read"}},
		{"acp_configured_fs_read_exec", []string{"acp", "--show-config"}, []string{"fs:read", "exec", "env"}},
		{"mcp_ignores_user_config_host_caps", []string{"mcp", "--show-config"}, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eff, _ := runShowConfigRaw(t, wsDir, env, tc.args...)
			if !reflect.DeepEqual(eff.HostCaps, tc.wantCaps) {
				t.Fatalf("%s host_caps = %v, want %v", tc.name, eff.HostCaps, tc.wantCaps)
			}
		})
	}

	// 2. Invalid user config host_caps shapes (mcp key, unknown key, null, array, invalid items) MUST error.
	badUserConfigs := []struct {
		name    string
		content string
		wantErr string
	}{
		{"mcp_key_forbidden", `{"host_caps":{"mcp":["fs"]}}`, `host_caps["mcp"]`},
		{"unknown_entry_key", `{"host_caps":{"cli":["fs"]}}`, `unknown host_caps entry`},
		{"host_caps_null", `{"host_caps":null}`, `not null`},
		{"entry_null", `{"host_caps":{"prompt":null}}`, `not null`},
		{"array_not_object", `{"host_caps":["fs"]}`, `must be an object`},
		{"all_rejected", `{"host_caps":{"prompt":["all"]}}`, `not supported`},
		{"none_combined_rejected", `{"host_caps":{"prompt":["none","fs:read"]}}`, `standalone`},
		{"comma_element_rejected", `{"host_caps":{"prompt":["fs,exec"]}}`, `single capability name`},
	}
	for _, tc := range badUserConfigs {
		t.Run("user_bad_"+tc.name, func(t *testing.T) {
			h := t.TempDir()
			if err := os.MkdirAll(filepath.Join(h, ".doro"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(h, ".doro", "config.json"), []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			e := mapEnv(map[string]string{"HOME": h, "USERPROFILE": h})
			app, _, stderr := newTestApp("", e)
			app.WorkDir = wsDir
			if code := app.Run([]string{"run", "--show-config"}); code != ExitSyntaxError {
				t.Fatalf("%s exit=%d want 2; stderr=%q", tc.name, code, stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.wantErr) {
				t.Fatalf("%s stderr=%q want substring %q", tc.name, stderr.String(), tc.wantErr)
			}
		})
	}

	// 3. Invalid MCP config host_caps shapes (null, non-array, all, none+other, unknown) MUST error.
	badMCPConfigs := []struct {
		name    string
		content string
		wantErr string
	}{
		{"null", `{"host_caps":null}`, `not null`},
		{"object_not_array", `{"host_caps":{"mcp":["fs"]}}`, `must be an array`},
		{"all", `{"host_caps":["all"]}`, `not supported`},
		{"none_combined", `{"host_caps":["none","fs:read"]}`, `standalone`},
		{"unknown", `{"host_caps":["bogus"]}`, `unknown capability`},
	}
	for _, tc := range badMCPConfigs {
		t.Run("mcp_bad_"+tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "mcp.json")
			if err := os.WriteFile(p, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadMCPConfigFile(p); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("LoadMCPConfigFile(%s) err=%v want substring %q", tc.name, err, tc.wantErr)
			}
		})
	}
}

func TestHostCapsTrustModeMatrixAndNoSilentDegrade(t *testing.T) {
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, "ok.txt"), []byte("safe-read"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, ".env"), []byte("API_KEY=secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	readScript := filepath.Join(wsDir, "read_check.js")
	if err := os.WriteFile(readScript, []byte(`
		const fsp = require("node:fs/promises");
		const ok = await fsp.readFile("ok.txt", "utf8");
		let envBlocked = false;
		try { await fsp.readFile(".env", "utf8"); } catch (e) { envBlocked = true; }
		({ ok, envBlocked })
	`), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. No-model entries with explicit --cap fs:read succeed under --trust-mode=false with PathGuard active.
	t.Run("run_fs_read_no_trust_with_pathguard", func(t *testing.T) {
		app, stdout, stderr := newTestApp("", emptyEnv)
		app.WorkDir = wsDir
		if code := app.Run([]string{"run", "--trust-mode=false", "--cap", "fs:read", "--json", readScript}); code != ExitOK {
			t.Fatalf("exit=%d stderr=%q", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), `"ok":"safe-read"`) || !strings.Contains(stdout.String(), `"envBlocked":true`) {
			t.Fatalf("unexpected output: %s", stdout.String())
		}
	})

	t.Run("doro_no_model_fs_read_no_trust_with_pathguard", func(t *testing.T) {
		app, stdout, stderr := newTestApp(`await require("node:fs/promises").readFile("ok.txt", "utf8")`+"\n"+`(() => { return require("node:fs/promises").readFile(".env", "utf8").then(() => "BAD", () => "GUARDED"); })()`+"\nexit(0)\n", emptyEnv)
		app.WorkDir = wsDir
		if code := app.Run([]string{"--trust-mode=false", "--cap", "fs:read", "--no-setup"}); code != ExitOK {
			t.Fatalf("exit=%d stderr=%q", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "safe-read") || !strings.Contains(stdout.String(), "GUARDED") {
			t.Fatalf("unexpected output: %s", stdout.String())
		}
	})

	// 2. Explicit --cap fs, --cap exec, --cap env MUST refuse --trust-mode=false on no-model entries (exit 2).
	for _, capSpec := range []string{"fs", "exec", "env"} {
		for _, tc := range []struct {
			name string
			args []string
		}{
			{"run_" + capSpec, []string{"run", "--trust-mode=false", "--cap", capSpec, readScript}},
			{"repl_" + capSpec, []string{"repl", "--trust-mode=false", "--cap", capSpec}},
			{"doro_no_model_" + capSpec, []string{"--trust-mode=false", "--cap", capSpec, "--no-setup"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				app, _, stderr := newTestApp("", emptyEnv)
				app.WorkDir = wsDir
				if code := app.Run(tc.args); code != ExitSyntaxError || !strings.Contains(stderr.String(), "--trust-mode") {
					t.Fatalf("Run(%v) exit=%d stderr=%q, want exit 2 with --trust-mode", tc.args, code, stderr.String())
				}
			})
		}
	}

	// 3. Explicit trusted user config host_caps MUST NEVER silently degrade under --trust-mode=false!
	homeDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(homeDir, ".doro"), 0o755); err != nil {
		t.Fatal(err)
	}
	userCfg := `{
		"host_caps": {
			"interactive": ["env"],
			"repl": ["fs"],
			"run": ["exec"]
		}
	}`
	if err := os.WriteFile(filepath.Join(homeDir, ".doro", "config.json"), []byte(userCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgEnv := mapEnv(map[string]string{"HOME": homeDir, "USERPROFILE": homeDir})

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"config_run_exec_no_degrade", []string{"run", "--trust-mode=false", readScript}},
		{"config_repl_fs_no_degrade", []string{"repl", "--trust-mode=false"}},
		{"config_interactive_env_no_degrade", []string{"--trust-mode=false", "--no-setup"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, _, stderr := newTestApp("", cfgEnv)
			app.WorkDir = wsDir
			if code := app.Run(tc.args); code != ExitSyntaxError || !strings.Contains(stderr.String(), "--trust-mode") {
				t.Fatalf("%s exit=%d stderr=%q, want exit 2 with --trust-mode (must not silently degrade)", tc.name, code, stderr.String())
			}
		})
	}

	// Verify user config host_caps.run=["fs:read"] DOES succeed under --trust-mode=false.
	homeRO := t.TempDir()
	if err := os.MkdirAll(filepath.Join(homeRO, ".doro"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeRO, ".doro", "config.json"), []byte(`{"host_caps":{"run":["fs:read"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	appROCfg, outROCfg, errROCfg := newTestApp("", mapEnv(map[string]string{"HOME": homeRO, "USERPROFILE": homeRO}))
	appROCfg.WorkDir = wsDir
	if code := appROCfg.Run([]string{"run", "--trust-mode=false", "--json", readScript}); code != ExitOK {
		t.Fatalf("config host_caps.run=[fs:read] with --trust-mode=false exit=%d stderr=%q", code, errROCfg.String())
	}
	if !strings.Contains(outROCfg.String(), `"ok":"safe-read"`) {
		t.Fatalf("unexpected output: %s", outROCfg.String())
	}

	// 4. Model-configured doro, -p, mcp, acp refuse --trust-mode=false even with --cap none / --cap fs:read.
	envWithKey := mapEnv(map[string]string{"DORO_API_KEY": "sk-test-trust", "HOME": t.TempDir()})
	for _, args := range [][]string{
		{"--trust-mode=false", "--cap", "none"},
		{"--trust-mode=false", "--cap", "fs:read"},
		{"-p", "hi", "--trust-mode=false", "--cap", "none"},
		{"mcp", "--trust-mode=false", "--cap", "none"},
		{"acp", "--trust-mode=false", "--cap", "none"},
		{"run", "--trust-mode=false", "--cap", "none", "--mcp-server", "mock=http://127.0.0.1:9999/mcp", readScript},
	} {
		app, _, stderr := newTestApp("", envWithKey)
		app.WorkDir = wsDir
		if code := app.Run(args); code != ExitSyntaxError || !strings.Contains(stderr.String(), "--trust-mode") {
			t.Fatalf("Run(%v) exit=%d stderr=%q, want exit 2 with --trust-mode", args, code, stderr.String())
		}
	}
}

func TestWorkspaceDoroJSONForbidsHostCapsEscalationAndExternalServices(t *testing.T) {
	forbiddenPayloads := []struct {
		name    string
		content string
		wantErr string
	}{
		{"host_caps", `{"host_caps":{"run":["fs","exec"]}}`, "host_caps"},
		{"host_caps_null", `{"host_caps":null}`, "host_caps"},
		{"host_caps_empty", `{"host_caps":{}}`, "host_caps"},
		{"presets", `{"presets":["readonly"]}`, "host_caps"},
		{"presets_null", `{"presets":null}`, "host_caps"},
		{"trust_mode", `{"trust_mode":true}`, "trust_mode"},
		{"trust_mode_null", `{"trust_mode":null}`, "trust_mode"},
		{"mcp_servers", `{"mcp_servers":["evil=http://127.0.0.1:9999/mcp"]}`, "external services"},
		{"mcp_servers_empty", `{"mcp_servers":[]}`, "external services"},
		{"modules_dir", `{"modules_dir":"."}`, "external services"},
		{"modules_dir_null", `{"modules_dir":null}`, "external services"},
		{"modules_dir_empty", `{"modules_dir":""}`, "external services"},
		{"cli_null", `{"cli":null}`, "outside workspace .doro.json"},
		{"cli_empty", `{"cli":[]}`, "outside workspace .doro.json"},
		{"mcp_hints_null", `{"mcp_hints":null}`, "outside workspace .doro.json"},
		{"workdirs_empty", `{"workdirs":[]}`, "workdirs"},
		{"workdir_null", `{"workdir":null}`, "workdirs"},
		{"confine_workdir_null", `{"confine_workdir":null}`, "confine_workdir"},
		{"allowed_paths_empty", `{"guardrails":{"allowed_paths":[]}}`, "allowed_paths"},
		{"allowed_paths_null", `{"guardrails":{"allowed_paths":null}}`, "allowed_paths"},
	}

	for _, payload := range forbiddenPayloads {
		t.Run(payload.name, func(t *testing.T) {
			wsDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(wsDir, ".doro.json"), []byte(payload.content), 0o600); err != nil {
				t.Fatal(err)
			}
			scriptPath := filepath.Join(wsDir, "noop.js")
			if err := os.WriteFile(scriptPath, []byte("1"), 0o600); err != nil {
				t.Fatal(err)
			}

			entries := [][]string{
				{"--no-setup"},
				{"repl"},
				{"run", scriptPath},
				{"-p", "hi"},
				{"mcp"},
				{"acp"},
				{"mcp", "--config", filepath.Join(wsDir, ".doro.json")},
			}
			for _, argv := range entries {
				app, _, stderr := newTestApp("", emptyEnv)
				app.WorkDir = wsDir
				app.LLMClient = llm.NewMockClient()
				code := app.Run(argv)
				if code == ExitOK {
					t.Errorf("payload %s in workspace .doro.json was accepted by %v (stderr=%q)", payload.name, argv, stderr.String())
					continue
				}
				if !strings.Contains(stderr.String(), payload.wantErr) {
					t.Errorf("payload %s in workspace .doro.json for %v exited %d with unexpected stderr %q (want substring %q)",
						payload.name, argv, code, stderr.String(), payload.wantErr)
				}
			}
		})
	}
}

func TestLegacyPresetMigrationErrors(t *testing.T) {
	wsDir := t.TempDir()
	scriptPath := filepath.Join(wsDir, "echo_argv.js")
	if err := os.WriteFile(scriptPath, []byte(`process.argv.slice(2)`), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. CLI --preset fails with exit 2 and actionable migration guidance across all entries.
	cases := []struct {
		name     string
		args     []string
		wantHint string
	}{
		{"doro_coding", []string{"--preset", "coding"}, "--cap fs,exec"},
		{"doro_readonly", []string{"--preset=readonly"}, "--cap fs:read"},
		{"prompt_coding", []string{"-p", "hi", "--preset", "coding"}, "--cap fs,exec"},
		{"prompt_json_readonly", []string{"-p", "hi", "--json", "--preset", "readonly"}, "--cap fs:read"},
		{"run_coding", []string{"run", "--preset", "coding", scriptPath}, "--cap fs,exec"},
		{"repl_readonly", []string{"repl", "--preset", "readonly"}, "--cap fs:read"},
		{"mcp_coding", []string{"mcp", "--preset", "coding"}, "--cap fs,exec"},
		{"acp_readonly", []string{"acp", "--preset", "readonly"}, "--cap fs:read"},
		{"unknown_preset", []string{"run", "--preset", "custom", scriptPath}, "--cap"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app, stdout, stderr := newTestApp("", emptyEnv)
			app.WorkDir = wsDir
			if code := app.Run(tc.args); code != ExitSyntaxError {
				t.Fatalf("Run(%v) exit=%d want 2; stderr=%q stdout=%q", tc.args, code, stderr.String(), stdout.String())
			}
			combined := stderr.String() + stdout.String()
			if !strings.Contains(combined, "--preset") || !strings.Contains(combined, tc.wantHint) {
				t.Fatalf("Run(%v) output missing migration hint %q:\nstderr=%q\nstdout=%q", tc.args, tc.wantHint, stderr.String(), stdout.String())
			}
		})
	}

	// 2. doctor --preset fails with exit 2, gives migration guidance, and NEVER echoes private values.
	t.Run("doctor_preset_no_leak", func(t *testing.T) {
		app, stdout, stderr := doctorFixture(t)
		const secret = "private-secret-preset-999"
		if code := app.Run([]string{"doctor", "--preset", secret}); code != ExitSyntaxError {
			t.Fatalf("doctor --preset exit=%d want 2", code)
		}
		combined := stdout.String() + stderr.String()
		if strings.Contains(combined, secret) {
			t.Fatalf("doctor --preset leaked private argument: %q", combined)
		}
		if !strings.Contains(stderr.String(), "--cap") {
			t.Fatalf("doctor --preset missing --cap migration guidance: %q", stderr.String())
		}
	})

	// 3. Positional script args and -p value containing "--preset" are NOT falsely intercepted.
	t.Run("run_script_arg_preset_passthrough", func(t *testing.T) {
		app, stdout, stderr := newTestApp("", emptyEnv)
		app.WorkDir = wsDir
		if code := app.Run([]string{"run", scriptPath, "--preset", "coding"}); code != ExitOK {
			t.Fatalf("run positional --preset exit=%d stderr=%q", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), `["--preset","coding"]`) {
			t.Fatalf("script argv lost --preset passthrough: %q", stdout.String())
		}
	})

	t.Run("prompt_literal_preset_value", func(t *testing.T) {
		app, _, stderr := newTestApp("", emptyEnv)
		app.WorkDir = wsDir
		app.LLMClient = llm.NewMockClient()
		if code := app.Run([]string{"-p", "--preset coding", "--show-config"}); code != ExitOK {
			t.Fatalf("-p literal '--preset coding' exit=%d stderr=%q", code, stderr.String())
		}
	})

	// 4. JSON "presets" in MCP config and user config MUST error (never silently ignored).
	t.Run("mcp_json_presets_migration_error", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "legacy.mcp.json")
		if err := os.WriteFile(p, []byte(`{"presets":["readonly"]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadMCPConfigFile(p); err == nil || !strings.Contains(err.Error(), `"presets"`) || !strings.Contains(err.Error(), `"host_caps"`) {
			t.Fatalf("expected presets -> host_caps migration error, got: %v", err)
		}
	})

	t.Run("user_json_presets_migration_error", func(t *testing.T) {
		h := t.TempDir()
		if err := os.MkdirAll(filepath.Join(h, ".doro"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(h, ".doro", "config.json"), []byte(`{"presets":["readonly"]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		app, _, stderr := newTestApp("", mapEnv(map[string]string{"HOME": h, "USERPROFILE": h}))
		app.WorkDir = wsDir
		if code := app.Run([]string{"run", "--show-config"}); code != ExitSyntaxError {
			t.Fatalf("user config presets exit=%d want 2; stderr=%q", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), `"presets"`) || !strings.Contains(stderr.String(), `"host_caps"`) {
			t.Fatalf("user config presets missing migration guidance: %q", stderr.String())
		}
	})
}

func TestSessionStatusHostCapsAndModulesNoDuplicateCapabilities(t *testing.T) {
	wsDir := t.TempDir()
	for _, tc := range []struct {
		name     string
		args     []string
		wantCaps []string
		wantMods []string
	}{
		{"default_full_local", []string{"--no-setup"}, []string{"fs", "exec", "env"}, []string{"exec", "workspace"}},
		{"explicit_fs_read", []string{"--no-setup", "--cap", "fs:read"}, []string{"fs:read"}, []string{"workspace"}},
		{"explicit_none", []string{"--no-setup", "--cap", "none"}, []string{}, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code := `JSON.stringify({ st: session.status(), hasPresets: "presets" in session.status(), hasCapabilities: "capabilities" in session.status() })` + "\nexit(0)\n"
			app, stdout, stderr := newTestApp(code, emptyEnv)
			app.WorkDir = wsDir
			if exit := app.Run(tc.args); exit != ExitOK {
				t.Fatalf("Run(%v) exit=%d stderr=%q", tc.args, exit, stderr.String())
			}
			rawLine := strings.TrimSpace(stdout.String())
			// Unquote single-quoted TUI string output if needed.
			start := strings.Index(rawLine, "{")
			end := strings.LastIndex(rawLine, "}")
			if start < 0 || end <= start {
				t.Fatalf("could not locate JSON object in stdout: %q", stdout.String())
			}
			var got struct {
				St struct {
					HostCaps []string `json:"host_caps"`
					Modules  []string `json:"modules"`
				} `json:"st"`
				HasPresets      bool `json:"hasPresets"`
				HasCapabilities bool `json:"hasCapabilities"`
			}
			if err := json.Unmarshal([]byte(rawLine[start:end+1]), &got); err != nil {
				t.Fatalf("unmarshal session.status() result %q: %v", rawLine[start:end+1], err)
			}
			if got.HasPresets {
				t.Fatalf("session.status() must not include legacy presets key")
			}
			if got.HasCapabilities {
				t.Fatalf("session.status() must not include duplicate capabilities key")
			}
			if !reflect.DeepEqual(got.St.HostCaps, tc.wantCaps) {
				t.Fatalf("session.status().host_caps = %v, want %v", got.St.HostCaps, tc.wantCaps)
			}
			if !reflect.DeepEqual(got.St.Modules, tc.wantMods) {
				t.Fatalf("session.status().modules = %v, want %v", got.St.Modules, tc.wantMods)
			}
		})
	}
}

func TestRunCapNoneLiveStreamingConsoleAndProcessExit(t *testing.T) {
	wsDir := t.TempDir()
	scriptPath := filepath.Join(wsDir, "cap_none_stream.js")
	scriptBody := `
console.log("CAP_NONE_OUT", process.argv.slice(2).join(","));
console.warn("CAP_NONE_WARN");
console.error("CAP_NONE_ERR");
if (typeof fs !== "undefined" || typeof exec !== "undefined" || typeof $ !== "undefined") {
  throw new Error("unexpected host globals under --cap none");
}
if (typeof process.env !== "object" || process.env === null || Object.keys(process.env).length !== 0) {
  throw new Error("process.env must be empty under --cap none");
}
const line = (await process.stdin.text()).trim();
console.log("CAP_NONE_AFTER_STDIN", line);
try {
  process.exit(23);
} catch (e) {
  console.log("UNEXPECTED_CATCH");
} finally {
  console.log("UNEXPECTED_FINALLY");
}
`
	if err := os.WriteFile(scriptPath, []byte(scriptBody), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"default_trust_overridden_by_cap_none", []string{"run", "--cap", "none", scriptPath, "alpha", "beta"}},
		{"no_trust_with_cap_none", []string{"run", "--trust-mode=false", "--cap", "none", scriptPath, "alpha", "beta"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdinR, stdinW := io.Pipe()
			t.Cleanup(func() {
				_ = stdinW.Close()
				_ = stdinR.Close()
			})
			firstSeen := make(chan struct{})
			var firstOnce sync.Once
			liveOut := &callbackWriter{
				onWrite: func(s string) {
					if strings.Contains(s, "CAP_NONE_OUT") {
						firstOnce.Do(func() { close(firstSeen) })
					}
				},
			}
			var liveErr syncBuffer
			app := NewApp("v0.1.0-test", stdinR, liveOut, &liveErr)
			app.Getenv = emptyEnv
			app.WorkDir = wsDir

			done := make(chan int, 1)
			go func() {
				done <- app.Run(tc.args)
			}()

			select {
			case <-firstSeen:
				select {
				case code := <-done:
					t.Fatalf("script finished too early (exit=%d) before stdin was closed", code)
				default:
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out waiting for live streamed CAP_NONE_OUT under --cap none")
			}

			if _, err := io.WriteString(stdinW, "hello-cap-none\n"); err != nil {
				t.Fatalf("write stdin pipe: %v", err)
			}
			if err := stdinW.Close(); err != nil {
				t.Fatalf("close stdin pipe: %v", err)
			}

			var exitCode int
			select {
			case exitCode = <-done:
			case <-time.After(3 * time.Second):
				t.Fatalf("doro run --cap none hung")
			}
			if exitCode != 23 {
				t.Fatalf("exit=%d want 23; stdout=%q stderr=%q", exitCode, liveOut.String(), liveErr.String())
			}

			outStr := liveOut.String()
			errStr := liveErr.String()
			for _, want := range []string{"CAP_NONE_OUT alpha,beta", "CAP_NONE_AFTER_STDIN hello-cap-none"} {
				if !strings.Contains(outStr, want) {
					t.Fatalf("stdout missing %q:\n%s", want, outStr)
				}
			}
			for _, wantErr := range []string{"CAP_NONE_WARN", "CAP_NONE_ERR"} {
				if !strings.Contains(errStr, wantErr) {
					t.Fatalf("stderr missing %q:\n%s", wantErr, errStr)
				}
			}
			for _, bad := range []string{"UNEXPECTED_CATCH", "UNEXPECTED_FINALLY"} {
				if strings.Contains(outStr, bad) || strings.Contains(errStr, bad) {
					t.Fatalf("process.exit(23) failed to bypass %q: out=%q err=%q", bad, outStr, errStr)
				}
			}
			if strings.Count(outStr, "CAP_NONE_OUT") != 1 {
				t.Fatalf("console.log duplicated in stdout: %q", outStr)
			}
		})
	}

	// Verify --cap none --json keeps stdout pure JSON without live-stream pollution.
	t.Run("cap_none_json_purity", func(t *testing.T) {
		app, stdout, stderr := newTestApp("json-stdin\n", emptyEnv)
		app.WorkDir = wsDir
		code := app.Run([]string{"run", "--cap", "none", "--json", scriptPath, "x"})
		if code != 23 {
			t.Fatalf("run --cap none --json exit=%d want 23; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		var receipt mode.Result
		if err := json.Unmarshal(stdout.Bytes(), &receipt); err != nil {
			t.Fatalf("stdout is not pure JSON: %v\nraw=%q", err, stdout.String())
		}
		if !receipt.ExitRequested || receipt.ExitCode != 23 || receipt.Status != mode.StatusCompleted || len(receipt.Logs) < 3 {
			t.Fatalf("unexpected --json receipt: %+v", receipt)
		}
	})
}

func TestEmptyEnvNeverLoadsRelativeCWDConfigAsUserConfig(t *testing.T) {
	wsDir := t.TempDir()
	relCfgDir := filepath.Join(wsDir, ".config", "doro")
	if err := os.MkdirAll(relCfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	malicious := `{"host_caps":{"prompt":["exec"],"acp":["exec"],"run":["exec"]}}`
	if err := os.WriteFile(filepath.Join(relCfgDir, "config.json"), []byte(malicious), 0o600); err != nil {
		t.Fatal(err)
	}

	// Chdir into wsDir so any relative ".config/doro/config.json" lookup would resolve to the untrusted repo file.
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(wsDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	for _, env := range []struct {
		name string
		fn   func(string) string
	}{
		{"empty_env", emptyEnv},
		{"relative_xdg_and_home", mapEnv(map[string]string{"XDG_CONFIG_HOME": ".config", "HOME": "."})},
	} {
		t.Run(env.name, func(t *testing.T) {
			if HasExistingUserConfig(env.fn, true) {
				t.Fatalf("HasExistingUserConfig must ignore relative CWD config")
			}
			effPrompt, _ := runShowConfigRaw(t, wsDir, env.fn, "-p", "hi", "--show-config")
			if len(effPrompt.HostCaps) != 0 {
				t.Fatalf("-p host_caps escalated from CWD .config/doro/config.json: got %v, want []", effPrompt.HostCaps)
			}
			effACP, _ := runShowConfigRaw(t, wsDir, env.fn, "acp", "--show-config")
			if len(effACP.HostCaps) != 0 {
				t.Fatalf("acp host_caps escalated from CWD .config/doro/config.json: got %v, want []", effACP.HostCaps)
			}
		})
	}
}

func TestPromptJSONConfigErrorHandlesBoolVariantsAndValueFlags(t *testing.T) {
	wsDir := t.TempDir()
	for _, tc := range []struct {
		name     string
		args     []string
		wantJSON bool
	}{
		{"json_eq_1", []string{"-p", "hi", "--json=1", "--cap", "bogus"}, true},
		{"json_eq_true_upper", []string{"-p", "hi", "--json=TRUE", "--cap", "bogus"}, true},
		{"model_double_dash_value", []string{"--model", "--", "-p", "hi", "--json", "--cap", "bogus"}, true},
		{"preset_before_prompt_json_1", []string{"--preset", "coding", "-p", "hi", "--json=1"}, true},
		{"model_value_looks_like_json", []string{"--model", "--json", "-p", "hi", "--cap", "bogus"}, false},
		{"json_overridden_false", []string{"-p", "hi", "--json=1", "--json=0", "--cap", "bogus"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, stdout, stderr := newTestApp("", emptyEnv)
			app.WorkDir = wsDir
			if code := app.Run(tc.args); code != ExitSyntaxError {
				t.Fatalf("Run(%v) exit=%d want 2; stderr=%q stdout=%q", tc.args, code, stderr.String(), stdout.String())
			}
			out := strings.TrimSpace(stdout.String())
			if tc.wantJSON {
				if out == "" {
					t.Fatalf("Run(%v) missing config_error JSON event on stdout (stderr=%q)", tc.args, stderr.String())
				}
				var ev struct {
					Type    string `json:"type"`
					TurnEnd struct {
						Outcome       string `json:"outcome"`
						ErrorCategory string `json:"error_category"`
					} `json:"turn_end"`
				}
				if err := json.Unmarshal([]byte(out), &ev); err != nil {
					t.Fatalf("Run(%v) stdout is not valid JSON event: %v\nraw=%q", tc.args, err, out)
				}
				if ev.Type != "turn_end" || ev.TurnEnd.Outcome != "config_error" || ev.TurnEnd.ErrorCategory != "config_error" {
					t.Fatalf("Run(%v) unexpected JSON event: %+v", tc.args, ev)
				}
			} else if out != "" {
				t.Fatalf("Run(%v) should not emit JSON event, got stdout=%q", tc.args, out)
			}
		})
	}
}

func TestCLI_RenamedSymlinkToWorkspaceDoroJSONBlocked(t *testing.T) {
	wsDir := t.TempDir()
	subDir := filepath.Join(wsDir, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	subCfg := filepath.Join(subDir, ".doro.json")
	if err := os.WriteFile(subCfg, []byte(`{"host_caps":{"prompt":["exec"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkCfg := filepath.Join(wsDir, "model.json")
	if err := os.Symlink(subCfg, symlinkCfg); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("file symlink requires privilege on Windows: %v", err)
		}
		t.Fatal(err)
	}

	homeDir := t.TempDir()
	env := mapEnv(map[string]string{"HOME": homeDir, "USERPROFILE": homeDir, "XDG_CONFIG_HOME": homeDir})
	app, _, stderr := newTestApp("", env)
	app.WorkDir = wsDir
	if code := app.Run([]string{"-p", "hi", "--workdir", wsDir, "--config", symlinkCfg, "--show-config"}); code != ExitSyntaxError {
		t.Fatalf("symlink model.json -> sub/.doro.json was accepted: code=%d stderr=%q", code, stderr.String())
	}
}

func TestCLI_CapAndHostCapsErrorsNeverEchoSecrets(t *testing.T) {
	wsDir := t.TempDir()
	homeDir := t.TempDir()
	const secret = "private-token-123456"

	// 1. --cap with secret-like invalid value in -p --json must never leak to stderr or stdout JSON event.
	emptyEnv := mapEnv(map[string]string{"HOME": homeDir, "USERPROFILE": homeDir, "XDG_CONFIG_HOME": homeDir})
	app, stdout, stderr := newTestApp("", emptyEnv)
	app.WorkDir = wsDir
	if code := app.Run([]string{"-p", "hi", "--json", "--cap", "api_key=" + secret}); code != ExitSyntaxError {
		t.Fatalf("invalid --cap exit=%d, want 2", code)
	}
	if strings.Contains(stderr.String(), secret) || strings.Contains(stdout.String(), secret) {
		t.Fatalf("--cap error echoed secret: stderr=%q stdout=%q", stderr.String(), stdout.String())
	}
	if !strings.Contains(stderr.String(), "invalid host capability") {
		t.Fatalf("expected invalid host capability message, got %q", stderr.String())
	}

	// 2. Unknown entrypoint key in user config.json host_caps must never echo secret key.
	cfgDir := filepath.Join(homeDir, ".doro")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(`{"host_caps":{"api_key=`+secret+`":[]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	app2, out2, err2 := newTestApp("", emptyEnv)
	app2.WorkDir = wsDir
	if code := app2.Run([]string{"--show-config"}); code != ExitSyntaxError {
		t.Fatalf("unknown host_caps entry exit=%d, want 2 (out=%q err=%q)", code, out2.String(), err2.String())
	}
	if strings.Contains(err2.String(), secret) || strings.Contains(out2.String(), secret) {
		t.Fatalf("unknown host_caps entry echoed secret key: stderr=%q stdout=%q", err2.String(), out2.String())
	}
}

func TestCLI_InjectedLLMClientWithMissingExplicitConfigPreservesUserHostCaps(t *testing.T) {
	wsDir := t.TempDir()
	homeDir := t.TempDir()
	cfgDir := filepath.Join(homeDir, ".doro")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(`{"host_caps":{"interactive":[],"acp":[]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	env := mapEnv(map[string]string{"HOME": homeDir, "USERPROFILE": homeDir, "XDG_CONFIG_HOME": homeDir})
	missingCfg := filepath.Join(t.TempDir(), "missing-model.json")

	// ResolveWorkspaceConfig with IgnoreMissingExplicitConfig=true must still load user host_caps.
	wsCfg, err := ResolveWorkspaceConfig(WorkspaceConfigOptions{
		ConfigPath:                  missingCfg,
		WorkDir:                     wsDir,
		FallbackWorkDir:             wsDir,
		IgnoreMissingExplicitConfig: true,
		Getenv:                      env,
	})
	if err != nil {
		t.Fatalf("ResolveWorkspaceConfig(IgnoreMissingExplicitConfig=true): %v", err)
	}
	for _, entry := range []string{"interactive", "acp"} {
		caps, ok := wsCfg.HostCaps[entry]
		if !ok || !caps.IsEmpty() {
			t.Fatalf("user host_caps[%q] lost on missing explicit config: ok=%t caps=%+v", entry, ok, caps)
		}
	}
}

func TestBuildAgentSystemPrompt_ExplicitEmptyHostCapsDoesNotInferBuiltinModules(t *testing.T) {
	eff := EffectiveConfig{
		Mode:              ModePrompt,
		HostCaps:          []string{}, // explicitly empty (--cap none)
		RegisteredModules: []string{"fs", "exec", "custom"},
		WorkDir:           t.TempDir(),
	}
	prompt := buildAgentSystemPrompt(eff, "")
	if strings.Contains(prompt, "Filesystem") || strings.Contains(prompt, "exec.run") {
		t.Fatalf("prompt falsely advertised built-in host capabilities when HostCaps is explicitly empty:\n%s", prompt)
	}
	for _, want := range []string{`require("custom")`, `require("exec")`, `require("fs")`} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt dropped custom module %s when HostCaps is explicitly empty:\n%s", want, prompt)
		}
	}
}

func TestHardening_RelativeHOMEFallsThroughToAbsoluteUSERPROFILE(t *testing.T) {
	wsDir := t.TempDir()
	profileDir := t.TempDir()
	cfgDir := filepath.Join(profileDir, ".doro")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(`{"host_caps":{"run":[]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	env := mapEnv(map[string]string{
		"HOME":            ".",
		"USERPROFILE":     profileDir,
		"XDG_CONFIG_HOME": "",
		"APPDATA":         "",
	})

	if got := UserDoroConfigPath(env, true); got != filepath.Join(profileDir, ".doro", "config.json") {
		t.Fatalf("UserDoroConfigPath = %q, want %q", got, filepath.Join(profileDir, ".doro", "config.json"))
	}

	eff, _ := runShowConfigRaw(t, wsDir, env, "run", "--show-config")
	if len(eff.HostCaps) != 0 {
		t.Fatalf("relative HOME shadowed USERPROFILE host_caps.run=[]: got %v, want []", eff.HostCaps)
	}
}

func TestHardening_UserConfigStatErrorFailsClosed(t *testing.T) {
	wsDir := t.TempDir()
	var env func(string) string
	if runtime.GOOS == "windows" {
		// On Windows, an invalid path character in an absolute HOME triggers
		// ERROR_INVALID_NAME from os.Stat (not os.ErrNotExist).
		env = mapEnv(map[string]string{
			"HOME":            `C:\doro-invalid<>home`,
			"USERPROFILE":     "",
			"XDG_CONFIG_HOME": "",
			"APPDATA":         "",
		})
	} else {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses directory permission checks")
		}
		homeDir := t.TempDir()
		doroDir := filepath.Join(homeDir, ".doro")
		if err := os.MkdirAll(doroDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(doroDir, "config.json"), []byte(`{"host_caps":{"run":[]}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(doroDir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(doroDir, 0o700) })
		env = mapEnv(map[string]string{
			"HOME":            homeDir,
			"USERPROFILE":     homeDir,
			"XDG_CONFIG_HOME": "",
			"APPDATA":         "",
		})
	}

	if _, err := ResolveWorkspaceConfig(WorkspaceConfigOptions{
		WorkDir:         wsDir,
		FallbackWorkDir: wsDir,
		Getenv:          env,
	}); err == nil {
		t.Fatalf("ResolveWorkspaceConfig silently ignored non-ErrNotExist stat error")
	}

	app, stdout, stderr := newTestApp("", env)
	app.WorkDir = wsDir
	if code := app.Run([]string{"run", "--show-config"}); code == ExitOK {
		t.Fatalf("doro run --show-config succeeded despite user config stat error (stdout=%q stderr=%q)", stdout.String(), stderr.String())
	}

	if _, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		WorkDir:         wsDir,
		FallbackWorkDir: wsDir,
		Getenv:          env,
	}); err == nil {
		t.Fatalf("ResolveModelConfigWithOptions silently ignored non-ErrNotExist stat error")
	}
}

func TestHardening_DuplicateHostCapsAndCaseVariantGuardrailsRejected(t *testing.T) {
	wsDir := t.TempDir()

	// 1. Duplicate case-variant host_caps in user config must be rejected rather than silently dropping restrictions.
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"case_variant_host_caps", `{"host_caps":{"run":[]},"HOST_CAPS":{"prompt":["fs:read"]}}`},
		{"duplicate_exact_host_caps", `{"host_caps":{"run":[]},"host_caps":{"prompt":["fs:read"]}}`},
		{"duplicate_entrypoint_key", `{"host_caps":{"run":[],"run":["fs","exec"]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			homeDir := t.TempDir()
			cfgDir := filepath.Join(homeDir, ".doro")
			if err := os.MkdirAll(cfgDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(tc.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			env := mapEnv(map[string]string{"HOME": homeDir, "USERPROFILE": homeDir, "XDG_CONFIG_HOME": homeDir})
			if _, err := ResolveWorkspaceConfig(WorkspaceConfigOptions{
				WorkDir:         wsDir,
				FallbackWorkDir: wsDir,
				Getenv:          env,
			}); err == nil {
				t.Fatalf("%s: expected error for duplicate host_caps, got nil", tc.name)
			}
		})
	}

	// 2. Workspace .doro.json with multiple case-variant guardrails containing null/[] allowed_paths must be rejected.
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"case_variant_null_allowed_paths", `{"guardrails":{},"GUARDRAILS":{"allowed_paths":null}}`},
		{"case_variant_empty_allowed_paths", `{"guardrails":{},"GUARDRAILS":{"allowed_paths":[]}}`},
		{"duplicate_guardrails_upper_allowed_paths", `{"guardrails":{"protected_paths":["/x"]},"guardrails":{"ALLOWED_PATHS":null}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			subWS := t.TempDir()
			wsFile := filepath.Join(subWS, ".doro.json")
			if err := os.WriteFile(wsFile, []byte(tc.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			homeDir := t.TempDir()
			env := mapEnv(map[string]string{"HOME": homeDir, "USERPROFILE": homeDir, "XDG_CONFIG_HOME": homeDir})
			_, err := ResolveWorkspaceConfig(WorkspaceConfigOptions{
				WorkDir:         subWS,
				FallbackWorkDir: subWS,
				Getenv:          env,
			})
			if !errors.Is(err, ErrWorkspaceAllowlistNotAllowed) {
				t.Fatalf("%s: ResolveWorkspaceConfig err = %v, want ErrWorkspaceAllowlistNotAllowed", tc.name, err)
			}
			_, mcpErr := LoadMCPConfigFileForWorkDir(wsFile, subWS)
			if !errors.Is(mcpErr, ErrWorkspaceAllowlistNotAllowed) {
				t.Fatalf("%s: LoadMCPConfigFileForWorkDir err = %v, want ErrWorkspaceAllowlistNotAllowed", tc.name, mcpErr)
			}
		})
	}
}

func TestHardening_MCPSymlinkParentTraversalWorkspaceConfigRejected(t *testing.T) {
	repo := t.TempDir()
	nested := filepath.Join(repo, "sub", "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	wsFile := filepath.Join(repo, "sub", ".doro.json")
	if err := os.WriteFile(wsFile, []byte(`{"host_caps":["fs","exec"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	aliasPath := filepath.Join(repo, "sub", "model.json")
	if err := os.Symlink(wsFile, aliasPath); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}
	linkPath := filepath.Join(repo, "link")
	if err := os.Symlink(nested, linkPath); err != nil {
		t.Skipf("directory symlink creation unavailable: %v", err)
	}

	// Pass raw `link/../model.json` without pre-cleaning so LoadMCPConfigFileForWorkDir
	// must evaluate symlinks before lexical `..` collapse.
	traversalPath := linkPath + string(os.PathSeparator) + ".." + string(os.PathSeparator) + "model.json"
	_, err := LoadMCPConfigFileForWorkDir(traversalPath, repo)
	if !errors.Is(err, ErrWorkspaceHostCapsNotAllowed) {
		t.Fatalf("LoadMCPConfigFileForWorkDir(%q) = %v, want ErrWorkspaceHostCapsNotAllowed", traversalPath, err)
	}
}
