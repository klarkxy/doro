package cli

import (
	"errors"
	"os"
	"path/filepath"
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
		if code := app.Run([]string{"run", "--modules-dir", dir, "--preset", "readonly", "--trust-mode=false", "-"}); code != 0 {
			t.Fatalf("run exit %d: %s", code, stderr)
		}
		if got := stdout.String(); got != "7\n" {
			t.Fatalf("run stdout = %q, want 7\\n", got)
		}
	})

	t.Run("close_order_and_mount_teardown", func(t *testing.T) {
		app, _, _ := newTestApp("", emptyEnv)
		app.WorkDir = dir
		res, err := app.buildModules(t.Context(), CommonFlags{ModulesDir: dir, Presets: []string{"readonly"}})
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

	for _, step := range []string{"preset error", "discovery error"} {
		t.Run(step, func(t *testing.T) {
			app, _, _ := newTestApp("", emptyEnv)
			app.WorkDir = dir
			flags := CommonFlags{ModulesDir: dir}
			if step == "preset error" {
				flags.Presets = []string{"nonexistent"}
			} else {
				flags.Presets = []string{"coding"}
				flags.CLI = []CLIDeclaration{{Command: "invalid command"}}
			}
			res, err := app.buildModules(t.Context(), flags)
			if err == nil || res != nil {
				t.Fatalf("expected build failure, got %v, %v", res, err)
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
