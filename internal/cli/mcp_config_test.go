package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/pathguard"
)

func TestLoadMCPConfigFile_ValidMultiWorkDirPoolAndArchive(t *testing.T) {
	dir := t.TempDir()
	ws1 := filepath.Join(dir, "repo-a")
	ws2 := filepath.Join(dir, "repo-b")
	modsDir := filepath.Join(dir, "mods")
	archDir := filepath.Join(dir, "archives")
	for _, d := range []string{ws1, ws2, modsDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	cfgPath := filepath.Join(dir, "doro.mcp.json")
	cfgJSON := map[string]any{
		"host_caps":        []string{"fs", "exec"},
		"workdirs":         []string{ws1, ws2},
		"confine_workdir":  true,
		"guardrails":       map[string]any{"protected_paths": []string{"secrets/**"}, "protected_write_paths": []string{"prod/**"}},
		"modules_dir":      modsDir,
		"mcp_servers":      []string{"docs=https://example.com/mcp"},
		"timeout":          "180s",
		"max_result_bytes": 131072,
		"max_log_bytes":    65536,
		"max_hot_vms":      32,
		"idle_ttl":         "45m",
		"namespace":        "team-alpha",
		"archive": map[string]any{
			"dir":       archDir,
			"retention": "72h",
		},
	}
	raw, _ := json.MarshalIndent(cfgJSON, "", "  ")
	if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	resolved, err := LoadMCPConfigFile(cfgPath)
	if err != nil {
		t.Fatalf("LoadMCPConfigFile: %v", err)
	}
	if !resolved.HostCapsSet || !resolved.HostCaps.Equal(hostcap.FullLocal()) ||
		!reflect.DeepEqual(resolved.WorkDirs, []string{ws1, ws2}) ||
		resolved.ConfineWorkDir == nil || !*resolved.ConfineWorkDir ||
		resolved.ModulesDir != modsDir ||
		resolved.Namespace != "team-alpha" ||
		resolved.ArchiveDir != archDir ||
		resolved.Timeout == nil || *resolved.Timeout != 180*time.Second ||
		resolved.MaxHotVMs == nil || *resolved.MaxHotVMs != 32 ||
		resolved.IdleTTL == nil || *resolved.IdleTTL != 45*time.Minute ||
		resolved.ArchiveRetention == nil || *resolved.ArchiveRetention != 72*time.Hour {
		t.Fatalf("unexpected resolved MCP config: %+v", resolved)
	}

	// Verify `doro mcp --config <path> --show-config` reflects config and CLI overrides win.
	app, stdout, stderr := newTestApp(dir, emptyEnv)
	if code := app.Run([]string{"mcp", "--config", cfgPath, "--timeout", "0", "--show-config"}); code != 0 {
		t.Fatalf("mcp --config --show-config failed: code=%d stderr=%q", code, stderr.String())
	}
	var eff EffectiveConfig
	if err := json.Unmarshal(stdout.Bytes(), &eff); err != nil {
		t.Fatalf("decode EffectiveConfig: %v", err)
	}
	if !reflect.DeepEqual(eff.HostCaps, []string{"fs", "exec", "env"}) ||
		!reflect.DeepEqual(eff.WorkDirs, []string{ws1, ws2}) ||
		!eff.ConfineWorkDir ||
		eff.MaxSessions != 32 ||
		eff.TimeoutMS != 0 ||
		eff.ModelConfigUsed {
		t.Fatalf("unexpected MCP EffectiveConfig: %+v", eff)
	}
}

func TestLoadMCPConfigFile_RejectsUnknownFieldsConflictsAndRedactsSecrets(t *testing.T) {
	dir := t.TempDir()

	writeCfg := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// 1. Unknown field rejected strictly.
	pUnknown := writeCfg("unknown.json", `{"host_caps":["fs","exec"],"bogus_field":123}`)
	if _, err := LoadMCPConfigFile(pUnknown); err == nil || !strings.Contains(err.Error(), "bogus_field") {
		t.Fatalf("expected unknown field error mentioning bogus_field, got %v", err)
	}

	// 2. Conflicting workdir + workdirs rejected.
	pWorkdirConflict := writeCfg("wd-conflict.json", `{"workdir":"/a","workdirs":["/b"]}`)
	if _, err := LoadMCPConfigFile(pWorkdirConflict); err == nil || !strings.Contains(err.Error(), "conflicting") {
		t.Fatalf("expected workdir/workdirs conflict error, got %v", err)
	}

	// 3. Conflicting max_hot_vms + max_sessions rejected.
	pPoolConflict := writeCfg("pool-conflict.json", `{"max_hot_vms":32,"max_sessions":16}`)
	if _, err := LoadMCPConfigFile(pPoolConflict); err == nil || !strings.Contains(err.Error(), "conflicting") {
		t.Fatalf("expected max_hot_vms/max_sessions conflict error, got %v", err)
	}

	// 4. Conflicting archive.disabled=true + archive.dir rejected.
	pArchConflict := writeCfg("arch-conflict.json", `{"archive":{"disabled":true,"dir":"/tmp/x"}}`)
	if _, err := LoadMCPConfigFile(pArchConflict); err == nil || !strings.Contains(err.Error(), "conflicting") {
		t.Fatalf("expected archive conflict error, got %v", err)
	}

	// 5. Invalid duration reports exact field path.
	pBadTTL := writeCfg("bad-ttl.json", `{"idle_ttl":"not-a-duration"}`)
	if _, err := LoadMCPConfigFile(pBadTTL); err == nil || !strings.Contains(err.Error(), `field "idle_ttl"`) {
		t.Fatalf("expected locatable idle_ttl error, got %v", err)
	}

	// 6. Secret tokens in invalid mcp_servers spec (including uppercase URL scheme and quoted flags/headers) MUST be redacted!
	pSecret := writeCfg("secret-err.json", `{"mcp_servers":["bad_spec_without_equals HTTPS://sk_user_secret:top_secret_pw@mcp.example.com/sse?api_key=ghp_super_secret_token --api-key \"sk_quoted_flag_secret\" --github-api-key \"sk_compound_secret\" Authorization: Bearer \"sk_quoted_bearer_secret\""]}`)
	_, err := LoadMCPConfigFile(pSecret)
	if err == nil {
		t.Fatalf("expected validation error for malformed mcp_servers spec")
	}
	for _, leaked := range []string{"sk_user_secret", "top_secret_pw", "ghp_super_secret_token", "sk_quoted_flag_secret", "sk_compound_secret", "sk_quoted_bearer_secret"} {
		if strings.Contains(err.Error(), leaked) {
			t.Fatalf("config error leaked secret %q: %v", leaked, err)
		}
	}

	// 6b. JSON max_sessions <= 0 rejected (must use max_hot_vms: 0 for unlimited).
	pZeroMaxSess := writeCfg("zero-max-sessions.json", `{"max_sessions":0}`)
	if _, err := LoadMCPConfigFile(pZeroMaxSess); err == nil || !strings.Contains(err.Error(), "max_hot_vms") {
		t.Fatalf("expected max_sessions <= 0 error pointing to max_hot_vms, got %v", err)
	}

	// 7. Conflicting CLI flags (--no-archive + --archive-dir, --max-hot-vms + --max-sessions).
	app, _, stderr := newTestApp(dir, emptyEnv)
	if code := app.Run([]string{"mcp", "--no-archive", "--archive-dir", dir}); code != 2 || !strings.Contains(stderr.String(), "conflicting") {
		t.Fatalf("expected exit 2 conflict for --no-archive + --archive-dir, got code=%d stderr=%q", code, stderr.String())
	}
	app, _, stderr = newTestApp(dir, emptyEnv)
	if code := app.Run([]string{"mcp", "--max-hot-vms", "32", "--max-sessions", "16"}); code != 2 || !strings.Contains(stderr.String(), "conflicting") {
		t.Fatalf("expected exit 2 conflict for --max-hot-vms + --max-sessions, got code=%d stderr=%q", code, stderr.String())
	}
}

func TestLoadMCPConfigFile_RelativePathsAndWorkspaceTrustBoundary(t *testing.T) {
	root := host.ResolveWorkspaceDir(t.TempDir())
	cfgDir := filepath.Join(root, "configs")
	wsDir := filepath.Join(root, "workspace")
	for _, d := range []string{cfgDir, wsDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Relative paths in config must resolve relative to config file directory, not process CWD.
	cfgPath := filepath.Join(cfgDir, "doro.mcp.json")
	cfgContent := `{
		"workdir": "../workspace",
		"modules_dir": "./mods",
		"archive": { "dir": "./archives" }
	}`
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o600); err != nil {
		t.Fatal(err)
	}

	resolved, err := LoadMCPConfigFileForWorkDir(cfgPath, root)
	if err != nil {
		t.Fatalf("LoadMCPConfigFileForWorkDir: %v", err)
	}
	if len(resolved.WorkDirs) != 1 || resolved.WorkDirs[0] != wsDir {
		t.Fatalf("relative workdir resolved to %v, want [%s]", resolved.WorkDirs, wsDir)
	}
	if resolved.ModulesDir != filepath.Join(cfgDir, "mods") {
		t.Fatalf("relative modules_dir resolved to %q, want %q", resolved.ModulesDir, filepath.Join(cfgDir, "mods"))
	}
	if resolved.ArchiveDir != filepath.Join(cfgDir, "archives") {
		t.Fatalf("relative archive.dir resolved to %q, want %q", resolved.ArchiveDir, filepath.Join(cfgDir, "archives"))
	}

	// Workspace .doro.json passed to --config must NOT allow allowed_paths, workdirs, or confine_workdir.
	wsCfg := filepath.Join(wsDir, ".doro.json")
	if err := os.WriteFile(wsCfg, []byte(`{"guardrails":{"allowed_paths":[".env"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadMCPConfigFileForWorkDir(wsCfg, wsDir); !errors.Is(err, ErrWorkspaceAllowlistNotAllowed) {
		t.Fatalf("expected ErrWorkspaceAllowlistNotAllowed for workspace .doro.json, got %v", err)
	}

	if err := os.WriteFile(wsCfg, []byte(`{"confine_workdir":false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadMCPConfigFileForWorkDir(wsCfg, wsDir); !errors.Is(err, ErrWorkspaceConfinementNotAllowed) {
		t.Fatalf("expected ErrWorkspaceConfinementNotAllowed for workspace .doro.json confine_workdir, got %v", err)
	}

	// Secondary workdir .doro.json MUST also be caught by LoadMCPConfigFileForWorkDirs.
	if _, err := LoadMCPConfigFileForWorkDirs(wsCfg, []string{cfgDir, wsDir}); !errors.Is(err, ErrWorkspaceConfinementNotAllowed) {
		t.Fatalf("expected ErrWorkspaceConfinementNotAllowed for secondary workdir .doro.json, got %v", err)
	}
	// .doro.json declaring workdir pointing to its own directory MUST also be caught even if caller passed a different workdir.
	if err := os.WriteFile(wsCfg, []byte(`{"workdir":".","guardrails":{"allowed_paths":[".env"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadMCPConfigFileForWorkDirs(wsCfg, []string{cfgDir}); !errors.Is(err, ErrWorkspaceAllowlistNotAllowed) {
		t.Fatalf("expected ErrWorkspaceAllowlistNotAllowed for self-targeting .doro.json, got %v", err)
	}
}

func TestApplyMCPConfigFile_NoArchiveFalsePreservesConfigArchiveDir(t *testing.T) {
	cfg := ResolvedMCPConfig{
		ArchiveDir: "/custom/archives",
	}
	common := DefaultCommonFlagsForMode(ModeMCP)
	pool := DefaultMCPPoolFlags()
	pool.NoArchive = false
	pool.NoArchiveSet = true
	visited := map[string]bool{"no-archive": true}

	applyMCPConfigFile(cfg, &common, &pool, visited)
	if pool.NoArchive {
		t.Fatalf("expected NoArchive=false")
	}
	if pool.ArchiveDir != "/custom/archives" {
		t.Fatalf("explicit --no-archive=false wiped config archive.dir: got %q, want /custom/archives", pool.ArchiveDir)
	}
}

func TestMCPProtectedPathsBlockArchiveAndConfigRead(t *testing.T) {
	ws := t.TempDir()
	archDir := filepath.Join(ws, "state", "cold-archives")
	if err := os.MkdirAll(archDir, 0o700); err != nil {
		t.Fatal(err)
	}
	archFile := filepath.Join(archDir, "sess.json")
	if err := os.WriteFile(archFile, []byte(`{"secret":"state"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgFile := filepath.Join(ws, "config", "doro.mcp.json")
	if err := os.MkdirAll(filepath.Dir(cfgFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgFile, []byte(`{"mcp_servers":["x=https://tok@example.com"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	siblingFile := filepath.Join(ws, "other", "doro.mcp.json")
	if err := os.MkdirAll(filepath.Dir(siblingFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(siblingFile, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}

	var protected []string
	protected = append(protected, protectedPathVariants(archDir, ws)...)
	protected = append(protected, protectedPathVariants(cfgFile, ws)...)

	guard, err := pathguard.NewPathGuard([]string{ws}, true, pathguard.PathGuardConfig{
		ProtectedPaths: protected,
	})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}
	for _, target := range []string{archFile, cfgFile} {
		abs, disp, rErr := guard.ResolvePath(target, false)
		if rErr != nil {
			t.Fatalf("ResolvePath(%q): %v", target, rErr)
		}
		err := guard.CheckOperation(pathguard.PathOpRead, disp, abs, disp)
		if !errors.Is(err, pathguard.ErrPathGuardDenied) {
			t.Fatalf("expected PathGuard to deny reading protected path %q, got %v", target, err)
		}
		if strings.Contains(err.Error(), ws) {
			t.Fatalf("confined guardrail error leaked host workspace root %q: %v", ws, err)
		}
	}
	// Sibling file with same basename in another directory must NOT be falsely blocked.
	absSib, dispSib, rErr := guard.ResolvePath(siblingFile, false)
	if rErr != nil {
		t.Fatalf("ResolvePath(%q): %v", siblingFile, rErr)
	}
	if err := guard.CheckOperation(pathguard.PathOpRead, dispSib, absSib, dispSib); err != nil {
		t.Fatalf("sibling file %q was falsely blocked by protected pattern: %v", siblingFile, err)
	}
}

func TestLoadMCPConfigFileRedactsSecretsInHostCapsErrors(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name   string
		body   string
		secret string
	}{
		{"key_value_secret", `{"host_caps":["api_key=secret-tok-12345"]}`, "secret-tok-12345"},
		{"raw_bearer_token", `{"host_caps":["sk-ant-api03-very-secret-999"]}`, "sk-ant-api03-very-secret-999"},
		{"url_credentials", `{"host_caps":["https://user:superpass99@example.com/mcp"]}`, "superpass99"},
		{"comma_secret", `{"host_caps":["fs,secret-comma-tok"]}`, "secret-comma-tok"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfgPath := filepath.Join(dir, tc.name+".json")
			if err := os.WriteFile(cfgPath, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := LoadMCPConfigFile(cfgPath)
			if err == nil {
				t.Fatalf("expected error for %s", tc.body)
			}
			if strings.Contains(err.Error(), tc.secret) {
				t.Fatalf("host_caps error leaked secret %q: %v", tc.secret, err)
			}
		})
	}
}

func TestLoadMCPConfigFile_Wave3DuplicateMCPApprovalAndEscalationRedaction(t *testing.T) {
	dir := t.TempDir()
	writeCfg := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// 1. Duplicate MCP server names rejected directly in LoadMCPConfigFile with field index.
	pDup := writeCfg("dup-mcp.json", `{"mcp_servers":["docs=https://a.example.com/mcp","docs=https://b.example.com/mcp"]}`)
	if _, err := LoadMCPConfigFile(pDup); err == nil || !strings.Contains(err.Error(), `field "mcp_servers[1]"`) || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("expected field-level duplicate mcp_servers error, got %v", err)
	}

	// 2. Valid approval and extra_secret_env_vars parse and apply cleanly; CLI --approval overrides file.
	pAppr := writeCfg("approval.json", `{"host_caps":["fs","exec"],"approval":"mutating","extra_secret_env_vars":["CORP_TOKEN","DEPLOY_KEY"]}`)
	resolved, err := LoadMCPConfigFile(pAppr)
	if err != nil {
		t.Fatalf("LoadMCPConfigFile valid approval: %v", err)
	}
	if !resolved.ApprovalSet || resolved.Approval != approval.ModeMutating || !reflect.DeepEqual(resolved.ExtraSecretEnvVars, []string{"CORP_TOKEN", "DEPLOY_KEY"}) {
		t.Fatalf("unexpected resolved approval/secret env: %+v", resolved)
	}
	common := DefaultCommonFlagsForMode(ModeMCP)
	pool := DefaultMCPPoolFlags()
	applyMCPConfigFile(resolved, &common, &pool, map[string]bool{})
	if common.ApprovalMode != approval.ModeMutating || !reflect.DeepEqual(common.ExtraSecretEnvVars, []string{"CORP_TOKEN", "DEPLOY_KEY"}) {
		t.Fatalf("applyMCPConfigFile did not apply approval/extra_secret_env_vars: %+v", common)
	}
	commonCLI := DefaultCommonFlagsForMode(ModeMCP)
	commonCLI.ApprovalMode = approval.ModeReadOnly
	applyMCPConfigFile(resolved, &commonCLI, &pool, map[string]bool{"approval": true})
	if commonCLI.ApprovalMode != approval.ModeReadOnly {
		t.Fatalf("CLI --approval must override config approval, got %q", commonCLI.ApprovalMode)
	}

	// 3. Invalid / null approval and invalid extra_secret_env_vars redact embedded secrets.
	for _, tc := range []struct {
		name   string
		body   string
		field  string
		secret string
	}{
		{"null_approval", `{"approval":null}`, `field "approval"`, "none"},
		{"bad_approval_secret", `{"approval":"sk-secret-approval-999999"}`, `field "approval"`, "sk-secret-approval-999999"},
		{"bad_secret_env_eq", `{"extra_secret_env_vars":["CORP_TOKEN=sk-leaked-env-val-8888"]}`, `field "extra_secret_env_vars[0]"`, "sk-leaked-env-val-8888"},
		{"unknown_field_secret_token", `{"sk-ant-api03-unknownfieldsecret99":1}`, "decode JSON", "sk-ant-api03-unknownfieldsecret99"},
		{"dsn_in_mcp_server_err", `{"mcp_servers":["bad postgres://dbuser:superdbpass99@127.0.0.1:5432/app"]}`, `field "mcp_servers[0]"`, "superdbpass99"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := writeCfg(tc.name+".json", tc.body)
			_, err := LoadMCPConfigFile(p)
			if err == nil {
				t.Fatalf("expected error for %s", tc.body)
			}
			if !strings.Contains(err.Error(), tc.field) {
				t.Fatalf("expected error mentioning %q, got %v", tc.field, err)
			}
			if tc.secret != "none" && strings.Contains(err.Error(), tc.secret) {
				t.Fatalf("config error leaked secret %q: %v", tc.secret, err)
			}
		})
	}

	// 4. Workspace .doro.json privilege escalation rejected even when passed from outside workDirs.
	otherDir := filepath.Join(dir, "other")
	if err := os.MkdirAll(otherDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wsCfg := filepath.Join(otherDir, ".doro.json")
	for _, tc := range []struct {
		name string
		body string
		want error
	}{
		{"approval", `{"approval":"yolo"}`, ErrWorkspaceApprovalNotAllowed},
		{"extra_secret_env_vars", `{"extra_secret_env_vars":["FOO"]}`, ErrWorkspaceSecretEnvNotAllowed},
		{"allowed_paths", `{"guardrails":{"allowed_paths":[".env"]}}`, ErrWorkspaceAllowlistNotAllowed},
		{"confine_workdir", `{"confine_workdir":false}`, ErrWorkspaceConfinementNotAllowed},
		{"host_caps", `{"host_caps":["fs","exec"]}`, ErrWorkspaceHostCapsNotAllowed},
		{"legacy_presets", `{"presets":["coding"]}`, ErrLegacyPresetsConfig},
		{"trust_mode", `{"trust_mode":true}`, ErrWorkspaceTrustEscalationNotAllowed},
		{"mcp_servers", `{"mcp_servers":["x=https://example.com/mcp"]}`, ErrWorkspaceExternalServiceNotAllowed},
	} {
		t.Run("ws_"+tc.name, func(t *testing.T) {
			if err := os.WriteFile(wsCfg, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := LoadMCPConfigFileForWorkDirs(wsCfg, []string{dir})
			if !errors.Is(err, tc.want) {
				t.Fatalf("expected %v for workspace .doro.json %s, got %v", tc.want, tc.body, err)
			}
		})
	}
}

func TestShowConfigAndDoctorStaticParityWithoutSpawningCommands(t *testing.T) {
	app, out, stderr := doctorFixture(t)
	if err := os.WriteFile(filepath.Join(app.WorkDir, "go.mod"), []byte("module example.com/parity\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(app.WorkDir, "AGENTS.md"), []byte("# Parity rule\nUse go test.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(exe))
	marker := filepath.Join(app.WorkDir, "private-marker")
	t.Setenv("DOCTOR_TEST_MARKER", marker)

	cfgPath := filepath.Join(app.WorkDir, "mcp-parity.json")
	cfgJSON := map[string]any{
		"host_caps":             []string{"fs", "exec"},
		"approval":              "mutating",
		"extra_secret_env_vars": []string{"CORP_SECRET_TOK"},
		"confine_workdir":       true,
		"mcp_servers":           []string{"svc=stdio:" + filepath.Base(exe) + " doctor-downstream"},
		"cli":                   []map[string]any{{"command": filepath.Base(exe), "description": "test tool"}},
		"archive":               map[string]any{"disabled": true},
	}
	raw, _ := json.Marshal(cfgJSON)
	if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Run `doro mcp --config <cfg> --show-config`
	showApp, showOut, showErr := newTestApp(app.WorkDir, app.Getenv)
	if code := showApp.Run([]string{"mcp", "--config", cfgPath, "--show-config"}); code != 0 {
		t.Fatalf("show-config exit=%d stderr=%q", code, showErr.String())
	}
	var eff EffectiveConfig
	if err := json.Unmarshal(showOut.Bytes(), &eff); err != nil {
		t.Fatalf("decode EffectiveConfig: %v", err)
	}
	if !reflect.DeepEqual(eff.HostCaps, []string{"fs", "exec", "env"}) ||
		eff.ApprovalMode != "mutating" ||
		!eff.ConfineWorkDir ||
		eff.ArchiveScope == nil || eff.ArchiveScope.ScopeID == "" || eff.ArchiveScope.BoundaryID == "" ||
		eff.ModelConfigUsed {
		t.Fatalf("unexpected show-config output: %+v", eff)
	}
	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("--show-config spawned an unauthorized external command!")
	}

	// 2. Run `doro doctor --mcp-config <cfg>` and verify 1:1 parity + zero leaks + zero command spawns.
	if code := app.Run([]string{"doctor", "--mcp-config", cfgPath}); code != 0 || stderr.Len() != 0 {
		t.Fatalf("doctor exit=%d stderr=%q out=%q", code, stderr.String(), out.String())
	}
	report := out.String()
	if strings.Contains(report, "CORP_SECRET_TOK") || strings.Contains(report, app.WorkDir) {
		t.Fatalf("doctor leaked private config/path: %s", report)
	}
	requireDoctorOutput(t, report,
		"PASS  approval  Policy=mutating",
		"approval_required",
		"PASS  project context  git=false, languages=go, instructions=1",
		"PASS  capabilities",
		"host_caps=3, downstream=1",
		"SKIP  downstream  Unverified",
	)
	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("doro doctor spawned an unauthorized external command!")
	}
}

func TestLoadMCPConfig_UTF8BOMToleranceAndStrictValidation(t *testing.T) {
	bom := []byte{0xEF, 0xBB, 0xBF}
	wsDir := t.TempDir()
	cfgDir := t.TempDir()

	// 1. Valid MCP config with leading UTF-8 BOM parses cleanly.
	goodPath := filepath.Join(cfgDir, "mcp.bom.json")
	goodJSON := append(append([]byte(nil), bom...), []byte(`{"host_caps":["fs:read"],"approval":"readonly","confine_workdir":true}`)...)
	if err := os.WriteFile(goodPath, goodJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := LoadMCPConfigFileForWorkDirs(goodPath, []string{wsDir})
	if err != nil {
		t.Fatalf("LoadMCPConfigFileForWorkDirs with UTF-8 BOM failed: %v", err)
	}
	if !res.HostCapsSet || res.Approval != "readonly" || res.ConfineWorkDir == nil || !*res.ConfineWorkDir {
		t.Fatalf("unexpected BOM-parsed MCP config: %+v", res)
	}

	// 2. Unknown fields in BOM MCP config are still rejected.
	badUnknown := filepath.Join(cfgDir, "mcp.unknown.bom.json")
	unknownJSON := append(append([]byte(nil), bom...), []byte(`{"host_caps":["fs:read"],"bogus_field":true}`)...)
	if err := os.WriteFile(badUnknown, unknownJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadMCPConfigFileForWorkDirs(badUnknown, []string{wsDir}); err == nil {
		t.Fatal("expected unknown field in BOM MCP config to be rejected")
	}

	// 3. Workspace .doro.json with leading UTF-8 BOM is still blocked from setting host_caps / approval.
	wsCfg := filepath.Join(wsDir, ".doro.json")
	wsJSON := append(append([]byte(nil), bom...), []byte(`{"host_caps":["fs","exec"],"approval":"yolo"}`)...)
	if err := os.WriteFile(wsCfg, wsJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadMCPConfigFileForWorkDirs(wsCfg, []string{wsDir}); !errors.Is(err, ErrWorkspaceHostCapsNotAllowed) {
		t.Fatalf("BOM workspace .doro.json in MCP loader err=%v, want %v", err, ErrWorkspaceHostCapsNotAllowed)
	}
}
