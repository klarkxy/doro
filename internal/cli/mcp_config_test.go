package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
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
		"presets":          []string{"coding"},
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
	if !reflect.DeepEqual(resolved.Presets, []string{"coding"}) ||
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
	if !reflect.DeepEqual(eff.Presets, []string{"coding"}) ||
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
	pUnknown := writeCfg("unknown.json", `{"presets":["coding"],"bogus_field":123}`)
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

	// 6. Secret tokens in invalid mcp_servers spec MUST be redacted in error messages!
	pSecret := writeCfg("secret-err.json", `{"mcp_servers":["bad name=https://alice:top_secret_pw@mcp.example.com/sse?token=ghp_super_secret_token"]}`)
	_, err := LoadMCPConfigFile(pSecret)
	if err == nil {
		t.Fatalf("expected validation error for invalid mcp_servers name")
	}
	for _, leaked := range []string{"top_secret_pw", "ghp_super_secret_token"} {
		if strings.Contains(err.Error(), leaked) {
			t.Fatalf("config error leaked secret %q: %v", leaked, err)
		}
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
