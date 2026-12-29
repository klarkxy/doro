package pathguard

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestModuleReadGuardNestedTargetAndHops(t *testing.T) {
	outer, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	inner := filepath.Join(outer, "nested")
	if err := os.Mkdir(inner, 0o700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(inner, "plugins")
	cfg := PathGuardConfig{
		ProtectedPaths: []string{"plugins/private", "restricted"},
		AllowedPaths:   []string{"plugins/trusted/", "packages/restricted"},
	}
	guard, err := NewModuleReadGuard([]string{outer, inner}, root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	private := filepath.Join(root, "private", "index.js")
	trusted := filepath.Join(root, "trusted", "index.js")
	public := filepath.Join(root, "public.js")
	restricted := filepath.Join(root, "packages", "restricted", "index.js")
	for _, tc := range []struct {
		name, raw, target string
		hops              []string
	}{
		{"allowlisted alias", trusted, private, nil},
		{"allowlisted hop", public, private, []string{trusted}},
		{"protected hop", public, public, []string{private}},
		{"mount-relative exception inside workspace", restricted, restricted, nil},
	} {
		if err := guard.Check(tc.raw, tc.target, "module", tc.hops); !errors.Is(err, ErrPathGuardDenied) {
			t.Errorf("%s: want denial, got %v", tc.name, err)
		}
	}

	outside, err := NewModuleReadGuard([]string{t.TempDir()}, root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := outside.Check(restricted, restricted, "module", nil); err != nil {
		t.Fatalf("mount-relative exception outside all workspaces: %v", err)
	}
}

func TestModuleReadGuardRootValidation(t *testing.T) {
	wd := t.TempDir()
	t.Chdir(wd)
	workspace, err := filepath.EvalSymlinks(wd)
	if err != nil {
		t.Fatal(err)
	}
	mount := filepath.Join(workspace, "unavailable")
	cfg := PathGuardConfig{ProtectedPaths: []string{"vendor/blocked"}}
	if _, err := NewModuleReadGuard([]string{workspace, mount}, mount, cfg); err == nil {
		t.Fatal("explicit workspace equal to unavailable mount was not validated")
	}
	if _, err := NewModuleReadGuard(nil, "relative", cfg); err == nil {
		t.Fatal("relative mount accepted")
	}
	// A standalone mount has no implicit process workspace, even when
	// the process happens to be running in the mount's parent directory.
	guard, err := NewModuleReadGuard([]string{" "}, mount, cfg)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(mount, "vendor", "blocked", "index.js")
	if err := guard.Check(file, file, "index.js", nil); !errors.Is(err, ErrPathGuardDenied) {
		t.Fatalf("missing mount-relative protection: %v", err)
	}
	// The regular filesystem guard still defaults to the current directory
	// and requires every configured workspace to exist.
	regular, err := NewPathGuard(nil, true, cfg)
	if err != nil || canonicalPathKey(regular.PrimaryRoot()) != canonicalPathKey(workspace) {
		t.Fatalf("default workspace: %v, %v", regular, err)
	}
	if _, err := NewPathGuard([]string{mount}, false, cfg); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing filesystem root: %v", err)
	}
}
