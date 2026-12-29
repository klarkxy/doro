package cli

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/mode"
)

func TestModuleBuildCleanup(t *testing.T) {
	const path = "/node_modules/helper.js"
	const source = "module.exports = 7"
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "helper.js"), []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("run", func(t *testing.T) {
		app, stdout, stderr := newTestApp(`require("helper")`, emptyEnv)
		app.WorkDir = dir
		if code := app.Run([]string{"run", "--modules-dir", dir, "--cap", "fs:read", "--trust-mode=false", "-"}); code != 0 {
			t.Fatalf("run exit %d: %s", code, stderr)
		}
		if got := stdout.String(); got != "7\n" {
			t.Fatalf("run stdout = %q, want 7\\n", got)
		}
	})

	t.Run("close_order_and_mount_teardown", func(t *testing.T) {
		app, _, _ := newTestApp("", emptyEnv)
		app.WorkDir = dir
		res, err := app.buildModules(t.Context(), CommonFlags{ModulesDir: dir, HostCaps: hostcap.ReadOnly()})
		if err != nil {
			t.Fatalf("buildModules: %v", err)
		}
		if src, err := res.Registry.LoadSource(path); err != nil || string(src) != source {
			t.Fatalf("mount unreadable before Close: %q, %v", src, err)
		}
		if err := res.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if _, err := res.Registry.LoadSource(path); !errors.Is(err, mode.ErrInvalidSpecifier) {
			t.Fatalf("mount still readable after Close: %v", err)
		}
	})

	for _, step := range []string{"invalid cap error", "discovery error"} {
		t.Run(step, func(t *testing.T) {
			app, _, _ := newTestApp("", emptyEnv)
			modDir := filepath.Join(t.TempDir(), "mods")
			if err := os.Mkdir(modDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(modDir, "helper.js"), []byte(source), 0o600); err != nil {
				t.Fatal(err)
			}
			app.WorkDir = modDir
			flags := CommonFlags{ModulesDir: modDir, TrustMode: true}
			if step == "invalid cap error" {
				flags.HostCaps = hostcap.HostCaps{FS: hostcap.FSAccess(99)}
			} else {
				flags.HostCaps = hostcap.FullLocal()
				flags.CLI = []CLIDeclaration{{Command: "invalid command"}}
			}
			var reachedBuild bool
			res, mount, err := app.buildModulesAndMount(t.Context(), flags, func(_ *hostcap.ApplyOptions) {
				reachedBuild = true
			})
			if err == nil || res != nil || mount != nil {
				t.Fatalf("expected build failure, got res=%v, mount=%v, err=%v", res, mount, err)
			}
			if errors.Is(err, hostcap.ErrHostCapRequiresTrustMode) {
				t.Fatalf("unexpected trust-mode error: %v", err)
			}
			if step == "discovery error" {
				if !reachedBuild {
					t.Fatalf("expected discovery error subtest to open mount and reach hostcap.Build")
				}
				if !strings.Contains(err.Error(), "cli[0]") {
					t.Fatalf("expected CLI discovery error, got: %v", err)
				}
			}
			if err := os.RemoveAll(modDir); err != nil {
				t.Fatalf("modules dir remained pinned after build failure: %v", err)
			}
		})
	}
}

func TestExtraNativeModulesValidationAndReservedInternal(t *testing.T) {
	t.Run("reserved_internal_rejected_in_build_and_effective_config", func(t *testing.T) {
		modDir := filepath.Join(t.TempDir(), "mods")
		if err := os.Mkdir(modDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(modDir, "helper.js"), []byte("module.exports = 1"), 0o600); err != nil {
			t.Fatal(err)
		}

		app, _, stderr := newTestApp("", emptyEnv)
		app.WorkDir = t.TempDir()
		app.ExtraNativeModules = []mode.NativeModule{{
			Name:    "doro/internal/process",
			Exports: map[string]any{"shadow": true},
		}}

		var reachedBuild bool
		res, mount, err := app.buildModulesAndMount(t.Context(), CommonFlags{
			ModulesDir: modDir,
			HostCaps:   hostcap.FullLocal(),
			TrustMode:  true,
		}, func(_ *hostcap.ApplyOptions) {
			reachedBuild = true
		})
		if !errors.Is(err, mode.ErrInvalidModuleName) || res != nil || mount != nil {
			t.Fatalf("expected ErrInvalidModuleName, got res=%v mount=%v err=%v", res, mount, err)
		}
		if !reachedBuild {
			t.Fatalf("expected buildModulesAndMount to open mount and reach hostcap.Build")
		}
		if err := os.RemoveAll(modDir); err != nil {
			t.Fatalf("modules dir remained pinned after reserved module error: %v", err)
		}

		if _, err := app.EffectiveConfig(t.Context(), ModeRun, DefaultCommonFlagsForMode(ModeRun)); !errors.Is(err, mode.ErrInvalidModuleName) {
			t.Fatalf("EffectiveConfig expected ErrInvalidModuleName, got: %v", err)
		}
		if code := app.Run([]string{"run", "--show-config"}); code == 0 || !strings.Contains(stderr.String(), "doro/internal/process") {
			t.Fatalf("run --show-config expected non-zero with reserved module error, got code=%d stderr=%q", code, stderr.String())
		}
	})

	t.Run("invalid_extra_native_module_names_rejected_in_effective_config", func(t *testing.T) {
		for _, badName := range []string{"", "   ", "../escape", "foo\\bar", "foo:bar", "a//b"} {
			app, _, _ := newTestApp("", emptyEnv)
			app.WorkDir = t.TempDir()
			app.ExtraNativeModules = []mode.NativeModule{{Name: badName}}
			if _, err := app.EffectiveConfig(t.Context(), ModeRun, DefaultCommonFlagsForMode(ModeRun)); !errors.Is(err, mode.ErrInvalidModuleName) {
				t.Fatalf("EffectiveConfig(%q) = %v, want ErrInvalidModuleName", badName, err)
			}
		}
	})

	t.Run("valid_extra_native_module_trimmed_in_effective_config", func(t *testing.T) {
		app, _, _ := newTestApp("", emptyEnv)
		app.WorkDir = t.TempDir()
		app.ExtraNativeModules = []mode.NativeModule{{Name: "  custom/store  "}}
		eff, err := app.EffectiveConfig(t.Context(), ModeRun, DefaultCommonFlagsForMode(ModeRun))
		if err != nil {
			t.Fatalf("EffectiveConfig: %v", err)
		}
		if !slices.Contains(eff.RegisteredModules, "custom/store") {
			t.Fatalf("RegisteredModules = %v, want custom/store", eff.RegisteredModules)
		}
	})
}

func TestSharedModuleMountOutlivesSessionBuilds(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "helper.js"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	app, _, _ := newTestApp("", emptyEnv)
	build, mount, err := app.buildModulesAndMount(t.Context(), CommonFlags{ModulesDir: dir}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer build.Close()

	// As in ACP, each session borrows a loader with its own workspace guard.
	for _, blocked := range []bool{true, false} {
		var rules pathguard.PathGuardConfig
		if blocked {
			rules.ProtectedPaths = []string{"helper.js"}
		}
		loader, err := mount.Loader([]string{t.TempDir()}, rules)
		if err != nil {
			t.Fatal(err)
		}
		session, err := hostcap.Build(t.Context(), hostcap.None(), hostcap.ApplyOptions{}, loader)
		if err != nil {
			t.Fatal(err)
		}
		src, readErr := session.Registry.LoadSource("/node_modules/helper.js")
		if err := session.Close(); err != nil {
			t.Fatal(err)
		}
		if blocked {
			if !errors.Is(readErr, mode.ErrInvalidSpecifier) {
				t.Fatalf("protected session: %q, %v", src, readErr)
			}
		} else if readErr != nil || string(src) != "ok" {
			t.Fatalf("previous session closed shared mount: %q, %v", src, readErr)
		}
	}
	if err := build.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := mount.Loader(nil, pathguard.PathGuardConfig{}); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("startup build did not close the shared mount: %v", err)
	}
}
