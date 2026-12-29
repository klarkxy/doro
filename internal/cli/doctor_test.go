package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func doctorFixture(t *testing.T) (*App, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	root := t.TempDir()
	for _, key := range []string{"HOME", "USERPROFILE", "XDG_CONFIG_HOME", "APPDATA"} {
		t.Setenv(key, root)
	}
	app, out, stderr := newTestApp("", mapEnv(map[string]string{"HOME": root, "USERPROFILE": root, "XDG_CONFIG_HOME": root}))
	app.WorkDir = root
	app.ForceSetupPrompt = true
	app.SetupSecretReader = func(string) (string, error) {
		t.Fatal("doctor must never start setup")
		return "", nil
	}
	return app, out, stderr
}

func requireDoctorOutput(t *testing.T, output string, checks ...string) {
	t.Helper()
	for _, check := range checks {
		if !strings.Contains(output, check) {
			t.Errorf("missing %q in report:\n%s", check, output)
		}
	}
}

func TestDoctorOfflineNoModel(t *testing.T) {
	app, out, stderr := doctorFixture(t)
	if code := app.Run([]string{"doctor"}); code != 0 || stderr.Len() != 0 {
		t.Fatalf("exit %d: %s %s", code, out, stderr)
	}
	requireDoctorOutput(t, out.String(), "PASS  version  doro v0.1.0-test", "PASS  config", "PASS  workdir",
		"PASS  storage  Not created", "PASS  trust", "SKIP  model", "PASS  javascript", "PASS  commonjs", "SKIP  external host")
	if entries, err := os.ReadDir(app.WorkDir); err != nil || len(entries) != 0 {
		t.Fatalf("unexpected writes to user directory: %v, %v", entries, err)
	}
}

func TestDoctorConfigAndStorageFailures(t *testing.T) {
	const secret = "private-marker-0419"
	for _, tc := range []struct {
		name, file, content string
		args                []string
		check               string
	}{
		{"bad JSON", ".doro.json", `{"model":"` + secret, nil, "FAIL  config"},
		{"workspace key", ".doro.json", `{"api_key":"` + secret + `"}`, nil, "FAIL  config  Move credentials"},
		{"MCP file", secret, `{"` + secret + `":"bad"}`, []string{"--mcp-config"}, "FAIL  mcp config"},
		{"archive is a file", secret, secret, []string{"--archive-dir"}, "FAIL  storage"},
		{"bad workspace", secret, secret, []string{"--workdir"}, "FAIL  workdir"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, out, stderr := doctorFixture(t)
			file := filepath.Join(app.WorkDir, tc.file)
			if err := os.WriteFile(file, []byte(tc.content), 0600); err != nil {
				t.Fatal(err)
			}
			args := []string{"doctor"}
			if len(tc.args) > 0 {
				args = append(args, tc.args[0], file)
			}
			if code := app.Run(args); code != 1 {
				t.Fatalf("exit %d, expected failed check", code)
			}
			report := out.String() + stderr.String()
			if strings.Contains(report, secret) || strings.Contains(report, app.WorkDir) || stderr.Len() != 0 {
				t.Fatal("leaked configuration, error text or user path")
			}
			requireDoctorOutput(t, report, tc.check, "PASS  commonjs")
			if tc.name == "bad JSON" {
				requireDoctorOutput(t, report, "SKIP  capabilities", "SKIP  summary")
				if strings.Contains(report, "PASS  capabilities") {
					t.Fatal("reported a fallback catalog for invalid workspace settings")
				}
			}
			if got, err := os.ReadFile(file); err != nil || string(got) != tc.content {
				t.Fatal("diagnosis modified fixture")
			}
		})
	}
}

func TestDoctorConfiguredModelAndRestrictedMCP(t *testing.T) {
	app, out, stderr := doctorFixture(t)
	config := filepath.Join(app.WorkDir, "mcp.json")
	if err := os.WriteFile(config, []byte(`{"archive":{"disabled":true},"trust_mode":false}`), 0600); err != nil {
		t.Fatal(err)
	}
	app.Getenv = mapEnv(map[string]string{
		"HOME": app.WorkDir, "DORO_API_KEY": "private-value", "DORO_MODEL": "private-model",
		"DORO_BASE_URL": "http://127.0.0.1:1/private-url",
	})
	if code := app.Run([]string{"doctor", "--mcp-config", config}); code != 0 || stderr.Len() != 0 || strings.Contains(out.String(), "private") {
		t.Fatal("configured doctor failed or exposed private values")
	}
	requireDoctorOutput(t, out.String(), "PASS  model  Configured locally", "PASS  trust  Disabled. doro mcp will refuse to start", "SKIP  storage")
}

func TestDoctorFlagsAndHelp(t *testing.T) {
	for _, arg := range []string{"--bad-private-flag", "private-script.js", "--trust-mode=private"} {
		app, out, stderr := doctorFixture(t)
		if code := app.Run([]string{"doctor", arg}); code != 2 || out.Len() != 0 || strings.Contains(stderr.String(), "private") {
			t.Errorf("invalid flag or positional argument was accepted or echoed")
		}
	}
	app, out, stderr := doctorFixture(t)
	if code := app.Run([]string{"doctor", "--config", "private", "--help"}); code != 0 || stderr.Len() != 0 || strings.Contains(out.String(), "private") {
		t.Fatal("help parsed or printed user configuration")
	}
	requireDoctorOutput(t, out.String(), "doro doctor", "Offline", "mcp-config")
}

func TestDoctorApprovalAndSecretEnvFlags(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want string
	}{
		{"yolo", "PASS  approval  Policy=yolo"},
		{"mutating", "PASS  approval  Policy=mutating"},
		{"all", "PASS  approval  Policy=all"},
		{"readonly", "PASS  approval  Policy=readonly"},
	} {
		t.Run("valid_"+tc.mode, func(t *testing.T) {
			app, out, stderr := doctorFixture(t)
			if code := app.Run([]string{"doctor", "--approval", tc.mode, "--secret-env", "PRIVATE_VAR_NAME", "--no-archive"}); code != 0 || stderr.Len() != 0 {
				t.Fatalf("exit=%d stderr=%q out=%q", code, stderr.String(), out.String())
			}
			if strings.Contains(out.String(), "PRIVATE_VAR_NAME") {
				t.Fatalf("doctor echoed secret-env name: %s", out.String())
			}
			requireDoctorOutput(t, out.String(), tc.want)
		})
	}
	for _, badArgs := range [][]string{
		{"doctor", "--approval", "private-invalid-mode"},
		{"doctor", "--secret-env", "KEY=private-leaked-secret"},
	} {
		app, out, stderr := doctorFixture(t)
		if code := app.Run(badArgs); code != 2 || out.Len() != 0 || strings.Contains(stderr.String(), "private") {
			t.Fatalf("args=%v: expected exit 2 with redacted stderr, got code=%d out=%q stderr=%q", badArgs, code, out.String(), stderr.String())
		}
	}
}
