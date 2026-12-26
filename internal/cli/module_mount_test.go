package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/klarkxy/doro/internal/preset"
	"github.com/klarkxy/doro/mode"
)

func TestModuleBuildCleanup(t *testing.T) {
	const path = "/node_modules/helper.js"
	const source = "module.exports = 7"
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "helper.js"), []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, step := range []string{"run", "preset error", "discovery error"} {
		t.Run(step, func(t *testing.T) {
			app, _, stderr := newTestApp(`require("helper")`, emptyEnv)
			app.WorkDir = dir
			var captured *mode.StaticRegistry
			cleaned := 0
			if err := app.Presets.Register(preset.FuncPreset{
				PresetName: "probe",
				ApplyFunc: func(_ context.Context, opts preset.ApplyOptions, reg *mode.StaticRegistry) error {
					captured = reg
					opts.RegisterCleanup(func() error {
						cleaned++
						if src, err := reg.LoadSource(path); err != nil || string(src) != source {
							t.Errorf("mount closed before preset cleanup: %q, %v", src, err)
						}
						return nil
					})
					if step == "preset error" {
						return errors.New("preset failed")
					}
					return nil
				},
			}); err != nil {
				t.Fatal(err)
			}

			if step == "run" {
				if code := app.Run([]string{"run", "--modules-dir", dir, "--preset", "probe", "-"}); code != 0 {
					t.Fatalf("run exit %d: %s", code, stderr)
				}
			} else {
				flags := CommonFlags{ModulesDir: dir, Presets: []string{"probe"}}
				if step == "discovery error" {
					flags.CLI = []CLIDeclaration{{Command: "invalid command"}}
				}
				res, err := app.buildModules(t.Context(), flags)
				if err == nil || res != nil {
					t.Fatalf("expected build failure, got %v, %v", res, err)
				}
			}
			if captured == nil || cleaned != 1 {
				t.Fatalf("preset registry captured: %v, cleanups: %d", captured != nil, cleaned)
			}
			if _, err := captured.LoadSource(path); !errors.Is(err, mode.ErrInvalidSpecifier) {
				t.Fatalf("mount still readable after %s: %v", step, err)
			}
		})
	}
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
		var rules preset.PathGuardConfig
		if blocked {
			rules.ProtectedPaths = []string{"helper.js"}
		}
		loader, err := mount.Loader([]string{t.TempDir()}, rules)
		if err != nil {
			t.Fatal(err)
		}
		session, err := app.Presets.Build(t.Context(), nil, preset.ApplyOptions{}, loader)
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
	if _, err := mount.Loader(nil, preset.PathGuardConfig{}); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("startup build did not close the shared mount: %v", err)
	}
}
