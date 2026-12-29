package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/host"
)

func TestDoctorExplicitConfigWithoutKey(t *testing.T) {
	for _, fromEnv := range []bool{false, true} {
		app, out, _ := doctorFixture(t)
		path := filepath.Join(app.WorkDir, "test-config.json")
		if err := os.WriteFile(path, []byte(`{"model":"test"}`), 0600); err != nil {
			t.Fatal(err)
		}
		args := []string{"doctor", "--no-archive", "--archive-dir", "  ", "--mcp-config", "  "}
		if fromEnv {
			app.Getenv = mapEnv(map[string]string{EnvConfigFile: path, "HOME": app.WorkDir, "USERPROFILE": app.WorkDir})
		} else {
			args = append(args, "--config", path)
		}
		if code := app.Run(args); code != 1 {
			t.Fatalf("env=%t got %d %s", fromEnv, code, out)
		}
		requireDoctorOutput(t, out.String(), "FAIL  model", "PASS  mcp config", "SKIP  storage")
	}
}

type doctorBrokenOutput struct {
	calls int
	short bool
}

func (w *doctorBrokenOutput) Write(p []byte) (int, error) {
	w.calls++
	if w.calls == 1 {
		return len(p), nil
	}
	if w.short {
		return len(p) - 1, nil
	}
	return 0, errors.New("no space on private-volume")
}

func TestDoctorReportWriteFailure(t *testing.T) {
	for _, args := range [][]string{{"doctor"}, {"doctor", "--help"}} {
		for _, short := range []bool{false, true} {
			app, _, stderr := doctorFixture(t)
			out := &doctorBrokenOutput{short: short}
			app.Stdout = out
			if code := app.Run(args); code != 1 || out.calls != 2 {
				t.Fatalf("write failure: exit %d, attempts %d", code, out.calls)
			}
			if strings.Contains(stderr.String(), "private") || strings.Count(stderr.String(), "cannot write report") != 1 {
				t.Fatal("expected one sanitized output error")
			}
		}
	}
}

func TestDoctorModelValidation(t *testing.T) {
	for _, tc := range []struct {
		name, model, protocol, url string
		exit                       int
	}{
		{"missing name", "", "openai", "", 1},
		{"unsupported protocol", "private-model", "private-protocol", "https://example.invalid", 1},
		{"invalid endpoint", "private-model", "openai", "http://private-user:PASSWORD@example.invalid", 1},
		{"provider default endpoint", "private-model", "openai", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, out, stderr := doctorFixture(t)
			app.Getenv = mapEnv(map[string]string{
				"HOME": app.WorkDir, "DORO_API_KEY": "private-key", "DORO_MODEL": tc.model,
				"DORO_PROTOCOL": tc.protocol, "DORO_BASE_URL": tc.url,
			})
			if code := app.Run([]string{"doctor"}); code != tc.exit || stderr.Len() != 0 || strings.Contains(out.String(), "private") {
				t.Fatalf("wrong exit %d or exposed settings", code)
			}
			if tc.exit == 1 {
				requireDoctorOutput(t, out.String(), "FAIL  model")
			} else {
				requireDoctorOutput(t, out.String(), "PASS  model")
			}
		})
	}
}

func TestDoctorOfflineMCPValidation(t *testing.T) {
	for _, tc := range []struct {
		name, config string
		exit         int
	}{
		{"legacy presets", `{"presets":["coding"]}`, 1},
		{"none combined", `{"host_caps":["none","fs:read"]}`, 1},
		{"unknown", `{"host_caps":["private-missing"]}`, 1},
		{"null host_caps", `{"host_caps":null}`, 1},
		{"duplicate", `{"mcp_servers":["same=stdio:private-a","same=stdio:private-b"]}`, 1},
		{"missing directory", `{"modules_dir":"private-missing"}`, 1},
		{"regular file", `{"modules_dir":"private.json"}`, 1},
		{"unlimited", `{"max_hot_vms":0,"host_caps":["fs:read"],"mcp_servers":["test=stdio:private-command"],"modules_dir":"."}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, out, stderr := doctorFixture(t)
			file := filepath.Join(app.WorkDir, "private.json")
			if err := os.WriteFile(file, []byte(tc.config), 0600); err != nil {
				t.Fatal(err)
			}
			if code := app.Run([]string{"doctor", "--mcp-config", file}); code != tc.exit || stderr.Len() != 0 || strings.Contains(out.String(), "private") {
				t.Fatalf("unexpected exit %d or private configuration in output", code)
			}
			if tc.exit == 1 {
				requireDoctorOutput(t, out.String(), "FAIL  mcp config")
			} else {
				requireDoctorOutput(t, out.String(), "PASS  mcp config")
			}
		})
	}
}

func TestDoctorArchiveNamespace(t *testing.T) {
	for _, tc := range []struct {
		name, namespace string
		dangling        bool
	}{
		{"derived from all workdirs", "", false},
		{"explicit", "private-namespace", false},
		{"dangling link", "private-link", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, out, stderr := doctorFixture(t)
			dirs := []string{t.TempDir(), t.TempDir()}
			root := t.TempDir()
			cfg, err := json.Marshal(MCPConfigFile{Namespace: tc.namespace, WorkDirs: dirs, Archive: &MCPArchiveJSON{Dir: root}})
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(app.WorkDir, "mcp.json")
			if err := os.WriteFile(file, cfg, 0600); err != nil {
				t.Fatal(err)
			}
			common := DefaultCommonFlagsForMode(ModeMCP)
			pool := DefaultMCPPoolFlags()
			pool.ConfigPath = file
			resolvedCfg, err := LoadMCPConfigFileForWorkDirs(file, common.EffectiveWorkDirs(app.workDir()))
			if err != nil {
				t.Fatal(err)
			}
			applyMCPConfigFile(resolvedCfg, &common, &pool, map[string]bool{})
			common.finalizeHostCaps(ModeMCP)
			archiveScope, archiveDir, _, err := app.resolveMCPArchiveScope(common, pool)
			if err != nil {
				t.Fatalf("resolveMCPArchiveScope: %v", err)
			}
			scope := host.ArchiveScopeDir(archiveDir, archiveScope.PhysicalNamespace)
			if tc.dangling {
				if err := os.Symlink(filepath.Join(root, "missing"), scope); err != nil {
					t.Skipf("cannot create test symlink: %v", err)
				}
			} else if err := os.WriteFile(scope, []byte("private"), 0600); err != nil {
				t.Fatal(err)
			}
			if code := app.Run([]string{"doctor", "--mcp-config", file}); code != 1 || stderr.Len() != 0 || strings.Contains(out.String(), root) || strings.Contains(out.String(), "private") {
				t.Fatal("invalid scope accepted or private path exposed")
			}
			requireDoctorOutput(t, out.String(), "PASS  mcp workdir  2", "FAIL  storage")
		})
	}
}

func doctorTestScope() host.ArchiveScope {
	return host.DeriveArchiveScope("test", host.ArchiveBoundary{})
}

func checkDoctorStorage(t *testing.T, root string, want int) {
	t.Helper()
	var out bytes.Buffer
	r := &doctorReport{out: &out}
	r.storage(MCPPoolFlags{ArchiveDir: root, Namespace: "test"}, root, doctorTestScope())
	if r.exit != want || strings.Contains(out.String(), root) {
		t.Fatalf("storage exit %d, want %d", r.exit, want)
	}
}

func TestDoctorLegacyPresetsEmitsHostCapsMigrationHint(t *testing.T) {
	t.Run("mcp_config_legacy_presets", func(t *testing.T) {
		app, out, stderr := doctorFixture(t)
		file := filepath.Join(app.WorkDir, "private-legacy.json")
		if err := os.WriteFile(file, []byte(`{"presets":["private-secret-name"]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if code := app.Run([]string{"doctor", "--mcp-config", file}); code != 1 || stderr.Len() != 0 {
			t.Fatalf("exit=%d want 1; stderr=%q out=%q", code, stderr.String(), out.String())
		}
		if strings.Contains(out.String(), "private") {
			t.Fatalf("doctor leaked private filename or value: %q", out.String())
		}
		requireDoctorOutput(t, out.String(), "FAIL  mcp config", `"presets"`, `"host_caps"`)
	})

	t.Run("user_config_legacy_presets", func(t *testing.T) {
		app, out, stderr := doctorFixture(t)
		home := t.TempDir()
		if err := os.MkdirAll(filepath.Join(home, ".doro"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, ".doro", "config.json"), []byte(`{"presets":["private-secret-name"]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		app.Getenv = mapEnv(map[string]string{"HOME": home, "USERPROFILE": home})
		if code := app.Run([]string{"doctor"}); code != 1 || stderr.Len() != 0 {
			t.Fatalf("exit=%d want 1; stderr=%q out=%q", code, stderr.String(), out.String())
		}
		if strings.Contains(out.String(), "private") || strings.Contains(out.String(), home) {
			t.Fatalf("doctor leaked private home or value: %q", out.String())
		}
		requireDoctorOutput(t, out.String(), "FAIL  config", `"presets"`, `"host_caps"`)
	})
}
