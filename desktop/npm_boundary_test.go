package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/doro/internal/cli"
)

func TestDesktopFromCLIBoundary_NPMDigestAndCompatIsolation(t *testing.T) {
	dir := t.TempDir()
	base := cli.WindowBoundary{
		PrimaryWorkDir: dir,
		WorkDirs:       []string{dir},
		HostCaps:       []string{"fs", "exec", "env"},
		Capabilities:   []string{"exec", "fs", "npm", "workspace"},
		TrustMode:      true,
		NPMDigest:      "npm-digest-lock-a",
	}
	bA := fromCLIBoundary(base)

	diffNPM := base
	diffNPM.NPMDigest = "npm-digest-lock-b"
	bB := fromCLIBoundary(diffNPM)

	if bA.fingerprint() == bB.fingerprint() || bA.namespace() == bB.namespace() {
		t.Fatalf("different NPMDigest must isolate Desktop archive namespace (a=%s b=%s)", bA.namespace(), bB.namespace())
	}

	compat := base
	compat.CompatLegacyFS = true
	bCompat := fromCLIBoundary(compat)
	if bA.fingerprint() == bCompat.fingerprint() || bA.namespace() == bCompat.namespace() {
		t.Fatalf("CompatLegacyFS toggle must isolate Desktop archive namespace (a=%s compat=%s)", bA.namespace(), bCompat.namespace())
	}
}

// Regression test for #443 finding bfbccfb72793:
// Desktop production startup entry must parse and propagate CLI npm & --compat-legacy-fs
// flags through workspaceWithStartupArgs into boundary probing and live windows.
func TestDesktopStartupArgsPropagateNPMAndCompatLegacyFS(t *testing.T) {
	parsed := parseDesktopStartupCLIArgs([]string{
		"-psn_0_12345",
		"--npm-offline",
		"--npm-cache-dir", "/tmp/cache",
		"--npm-lockfile=/tmp/doro-lock.json",
		"--compat-legacy-fs",
		"--unknown-launcher-flag",
	})
	want := []string{
		"--npm-offline",
		"--npm-cache-dir", "/tmp/cache",
		"--npm-lockfile=/tmp/doro-lock.json",
		"--compat-legacy-fs",
	}
	if !slices.Equal(parsed, want) {
		t.Fatalf("parseDesktopStartupCLIArgs = %v, want %v", parsed, want)
	}

	root := t.TempDir()
	proj := filepath.Join(root, "proj")
	home := filepath.Join(root, "home")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	layoutPath := filepath.Join(root, "state", "layout.json")
	envSetup := func(app *cli.App) {
		app.Getenv = func(k string) string {
			switch k {
			case "HOME", "APPDATA", "USERPROFILE", "XDG_CONFIG_HOME":
				return home
			}
			return ""
		}
	}

	app, err := workspaceWithStartupArgs(proj, layoutPath, configured(envSetup), []string{
		"--npm-offline",
		"--npm-cache-dir", filepath.Join(root, "npm-cache"),
		"--compat-legacy-fs",
	})
	if err != nil {
		t.Fatalf("workspaceWithStartupArgs: %v", err)
	}
	defer app.close()

	tt := ui.NewTester(app.view, 1100, 720)
	defer tt.Close()
	tt.Advance(300 * time.Millisecond)

	w := app.active()
	if w == nil {
		t.Fatal("expected active window")
	}
	if w.boundary.MCPDigest == "" {
		t.Fatalf("expected active window boundary digest to include startup npm/compat flags, got %+v", w.boundary)
	}
	switchMode(t, tt, w, false)
	runLine(t, tt, w, `(typeof fs === "object" && typeof fs.read === "function" && typeof require("npm").install === "function") ? "startup-compat-npm-ok" : "missing"`)
	if !tt.HasText("startup-compat-npm-ok") {
		t.Fatalf("expected live Desktop window to honor --compat-legacy-fs and --npm-offline startup args, texts=%v", tt.Texts())
	}
}

// Regression test for #443 Round-2 warning 211e990c1f5c:
// When Desktop is launched with --config <path>, resolveUserConfigTarget must
// target the same custom config file instead of ~/.doro/config.json.
func TestDesktopStartupConfigFlagTargetsOnboardingWizard(t *testing.T) {
	root := t.TempDir()
	proj := filepath.Join(root, "proj")
	customCfg := filepath.Join(root, "custom-doro-config.json")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	w := &workspace{
		dir:          proj,
		extraCLIArgs: parseDesktopStartupCLIArgs([]string{"--config", customCfg}),
		configGetenv: func(k string) string { return "" },
	}
	got, explicit, unsafe := w.resolveUserConfigTarget()
	if got != customCfg || !explicit || unsafe != "" {
		t.Fatalf("resolveUserConfigTarget() = (%q, explicit=%v, unsafe=%q), want (%q, true, \"\")", got, explicit, unsafe, customCfg)
	}
	// Workspace-local --config must be flagged as unsafe rather than overwritten.
	wsCfg := filepath.Join(proj, ".doro.json")
	w.extraCLIArgs = parseDesktopStartupCLIArgs([]string{"--config=" + wsCfg})
	_, _, unsafeWS := w.resolveUserConfigTarget()
	if unsafeWS != wsCfg {
		t.Fatalf("expected workspace --config to be reported unsafe, got %q", unsafeWS)
	}
}
