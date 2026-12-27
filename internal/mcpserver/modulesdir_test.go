package mcpserver

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/preset"
	"github.com/klarkxy/doro/mode"
)

func writeLocalModule(t *testing.T, root, name, source string) string {
	t.Helper()
	file := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestDirPackagesFollowCommonJSBeforeLimit(t *testing.T) {
	root := t.TempDir()
	for i := range maxScannedModuleNames {
		name := fmt.Sprintf("a%02d", i)
		writeLocalModule(t, root, name+".js", "protected")
		writeLocalModule(t, root, name+".cjs", "shadowed")
	}
	writeLocalModule(t, root, "broken/package.json", "{")
	writeLocalModule(t, root, "broken/index.js", "shadowed")
	writeLocalModule(t, root, "@scope/pkg/package.json", `{"exports":"./private.js"}`)
	writeLocalModule(t, root, "@scope/pkg/private.js", "protected")
	writeLocalModule(t, root, "@scope/pkg/index.js", "shadowed")
	writeLocalModule(t, root, "node_modules/main/package.json", `{"main":"./entry.cjs"}`)
	writeLocalModule(t, root, "node_modules/main/entry.cjs", "throw new Error()")
	writeLocalModule(t, root, "z.json", "{}")
	loader, err := NewGuardedDirSourceLoader(root, preset.PathGuardConfig{
		ProtectedPaths: []string{"a*.js", "private.js"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if names := loader.(mode.PackageLister).ListPackages(); !slices.Equal(names, []string{"main", "z"}) {
		t.Fatalf("unexpected package list: %v", names)
	}
}

func TestDirPackageLongNameFallsBackToIndex(t *testing.T) {
	root := t.TempDir()
	name := strings.Repeat("x", 255)
	if err := os.Mkdir(filepath.Join(root, name), 0o700); err != nil {
		t.Skipf("filesystem does not support 255-character names: %v", err)
	}
	writeLocalModule(t, root, name+"/index.js", "module.exports = 42")
	reg, err := NewDirModuleRegistry(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reg.LoadSource("/node_modules/" + name + ".js"); !errors.Is(err, mode.ErrModuleNotFound) {
		t.Fatalf("overlong extension probe: %v", err)
	}
	if names := reg.ListSourcePackages(); !slices.Equal(names, []string{name}) || !reg.CanResolvePackage(name) {
		t.Fatalf("index not discovered: %v", names)
	}
}

func TestDirSourceFollowsLinkComponentsInOrder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlink target semantics")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "real/child"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeLocalModule(t, root, "real/value.js", "correct")
	writeLocalModule(t, root, "value.js", "wrong")
	for name, target := range map[string]string{
		"jump":        "real/child",
		"entry.js":    "jump/../value.js",
		"absolute.js": root + "/jump/../value.js",
	} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	reg, err := NewDirModuleRegistry(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"entry.js", "absolute.js"} {
		src, origin, err := mode.LoadSourceWithOrigin(reg, "/node_modules/"+name)
		if err != nil || string(src) != "correct" || origin != name+"\x00real/value.js" {
			t.Errorf("%s: source=%q origin=%q err=%v", name, src, origin, err)
		}
	}
	if err := os.Symlink("real", filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("alias/value.js", filepath.Join(root, "via.js")); err != nil {
		t.Fatal(err)
	}
	for rule, entry := range map[string]string{
		"jump": "entry.js", "real/child": "entry.js", "real/value.js": "entry.js", "alias/value.js": "via.js",
	} {
		loader, err := NewGuardedDirSourceLoader(root, preset.PathGuardConfig{ProtectedPaths: []string{rule}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := loader.Load("/node_modules/" + entry); !errors.Is(err, mode.ErrInvalidSpecifier) {
			t.Errorf("ignored protection on %s: %v", rule, err)
		}
	}
}

func TestDirSourceRejectsLinkLeavingAndReenteringMount(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "mount")
	writeLocalModule(t, root, "ok.js", "ok")
	if err := os.Symlink(root, filepath.Join(parent, "back")); err != nil {
		t.Skipf("cannot create symlinks: %v", err)
	}
	if err := os.Symlink(filepath.Join(parent, "back", "ok.js"), filepath.Join(root, "outside.js")); err != nil {
		t.Fatal(err)
	}
	reg, err := NewDirModuleRegistry(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reg.LoadSource("/node_modules/outside.js"); !errors.Is(err, mode.ErrInvalidSpecifier) {
		t.Errorf("expected denial at intermediate link: %v", err)
	}
	if names := reg.ListSourcePackages(); !slices.Equal(names, []string{"ok"}) {
		t.Errorf("unexpected packages: %v", names)
	}
}

func TestDirPackageScanRejectsReplacedRoot(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "mount")
	writeLocalModule(t, dir, "old.js", "old")
	loader, err := NewDirSourceLoader(dir)
	if err != nil {
		t.Fatal(err)
	}
	l := loader.(*dirSourceLoader)
	root, err := l.openRoot()
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	// Replace the path deterministically between opening the scan and listing.
	if err := os.Rename(dir, filepath.Join(parent, "moved")); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("open directory cannot be renamed: %v", err)
		}
		t.Fatal(err)
	}
	writeLocalModule(t, dir, "node_modules/@scope/new/index.js", "new")
	if src, _, err := l.load(root, "/node_modules/old.js", false); err != nil || string(src) != "old" {
		t.Fatalf("scan handle lost original source: %q, %v", src, err)
	}
	if names := l.listPackages(root); len(names) != 0 {
		t.Fatalf("stale scan returned %v", names)
	}
	if names := l.ListPackages(); len(names) != 0 {
		t.Fatalf("new scan accepted replaced directory: %v", names)
	}
	if _, err := l.Load("/node_modules/@scope/new/index.js"); !errors.Is(err, mode.ErrInvalidSpecifier) {
		t.Fatalf("replaced directory accepted: %v", err)
	}
}

func TestModuleMountRejectsChangedLinkDuringInit(t *testing.T) {
	parent := t.TempDir()
	a, b := filepath.Join(parent, "a"), filepath.Join(parent, "b")
	for _, path := range []string{a, b} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(parent, "mount")
	if err := os.Symlink(a, link); err != nil {
		t.Skipf("cannot create symlinks: %v", err)
	}
	root, err := openModuleRoot(link)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(b, link); err != nil {
		t.Fatal(err)
	}
	if mount, err := pinModuleRoot(link, root); mount != nil || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("accepted inconsistent mount: %v, %v", mount, err)
	}
}

func TestModuleMountLoaderWhileUnavailable(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "modules")
	writeLocalModule(t, dir, "ok.js", "original")
	writeLocalModule(t, dir, "vendor/hidden/index.js", "protected")
	mount, err := NewModuleMount(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer mount.Close()
	moved := dir + "-old"
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	cfg := preset.PathGuardConfig{ProtectedPaths: []string{"vendor/hidden"}}
	if _, err := mount.Loader([]string{parent, dir}, cfg); err == nil {
		t.Fatal("missing explicit workspace must still fail validation")
	}
	loader, err := mount.Loader([]string{t.TempDir()}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	list := loader.(mode.PackageLister).ListPackages
	checkUnavailable := func() {
		t.Helper()
		if src, err := loader.Load("/node_modules/ok.js"); !errors.Is(err, mode.ErrInvalidSpecifier) || src != nil {
			t.Fatalf("unexpected module read: %q, %v", src, err)
		}
		if names := list(); len(names) != 0 {
			t.Fatalf("unexpected module names: %v", names)
		}
	}
	checkUnavailable()
	writeLocalModule(t, dir, "ok.js", "replacement")
	checkUnavailable()
	if err := os.Rename(dir, dir+"-replacement"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(moved, dir); err != nil {
		t.Fatal(err)
	}
	if src, err := loader.Load("/node_modules/ok.js"); err != nil || string(src) != "original" {
		t.Fatalf("restored module read: %q, %v", src, err)
	}
	if _, err := loader.Load("/node_modules/vendor/hidden/index.js"); !errors.Is(err, mode.ErrInvalidSpecifier) {
		t.Fatalf("lost mount-relative guard on recovery: %v", err)
	}
	if names := list(); !slices.Equal(names, []string{"ok"}) {
		t.Fatalf("restored module names: %v", names)
	}
}

func TestModuleMountNestedWorkspaceRules(t *testing.T) {
	outer := t.TempDir()
	inner := filepath.Join(outer, "nested")
	dir := filepath.Join(inner, "plugins")
	for _, name := range []string{"public", "inner", "outer", "shared", "conflict", "excepted"} {
		writeLocalModule(t, dir, name+"/index.js", "module.exports = '"+name+"'")
	}
	mount, err := NewModuleMount(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer mount.Close()

	cfg := preset.PathGuardConfig{
		ProtectedPaths: []string{"plugins/inner", "nested/plugins/outer", "shared", "conflict", "plugins/excepted"},
		AllowedPaths: []string{
			"plugins/shared", "nested/plugins/shared", // both workspaces allow the package
			"plugins/conflict", // outer workspace still denies descendants
			"plugins/excepted", // same workspace exception to its own protection
		},
	}
	for _, tc := range []struct {
		name  string
		roots []string
	}{
		{"outer first", []string{outer, inner}},
		{"inner first", []string{inner, outer}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loader, err := mount.Loader(tc.roots, cfg)
			if err != nil {
				t.Fatal(err)
			}
			reg := mode.NewStaticRegistry(loader)
			result, err := mode.Run(t.Context(), mode.Options{Modules: reg}, mode.Request{Code: `
				const listed = require.available();
				for (const name of ["public", "shared", "excepted"]) {
					if (!listed.includes(name) || require(name) !== name) throw new Error("missing " + name);
				}
				for (const name of ["inner", "outer", "conflict"]) {
					if (listed.includes(name)) throw new Error("listed " + name);
					let denied = false;
					try { require(name); } catch (e) { denied = e.message.includes("invalid module specifier"); }
					if (!denied) throw new Error("expected read denial for " + name);
				}
				true
			`})
			if err != nil || result.Value != true {
				t.Fatalf("nested module policy: %+v, %v", result, err)
			}
		})
	}
}

func TestModuleMountClose(t *testing.T) {
	dir := t.TempDir()
	writeLocalModule(t, dir, "ok.js", "ok")
	mount, err := NewModuleMount(dir)
	if err != nil {
		t.Fatal(err)
	}
	loader, err := mount.Loader(nil, preset.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if names := loader.(mode.PackageLister).ListPackages(); !slices.Equal(names, []string{"ok"}) {
		t.Fatalf("open mount: %v", names)
	}
	for range 2 {
		if err := mount.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if mount.pin != nil {
		if _, err := mount.pin.Stat("."); !errors.Is(err, os.ErrClosed) {
			t.Errorf("directory handle not closed: %v", err)
		}
	}
	if names := loader.(mode.PackageLister).ListPackages(); len(names) != 0 {
		t.Errorf("closed mount returned names: %v", names)
	}
	if _, err := loader.Load("/node_modules/ok.js"); !errors.Is(err, mode.ErrInvalidSpecifier) {
		t.Errorf("read from closed mount: %v", err)
	}
	if _, err := mount.Loader(nil, preset.PathGuardConfig{}); !errors.Is(err, os.ErrClosed) {
		t.Errorf("new loader for closed mount: %v", err)
	}
}

func TestDirSourceGuardIncludesConfiguredMountPath(t *testing.T) {
	parent := t.TempDir()
	dir, link := filepath.Join(parent, "real"), filepath.Join(parent, "mount")
	writeLocalModule(t, dir, "target.js", "protected")
	if err := os.Symlink(dir, link); err != nil {
		t.Skipf("cannot create symlinks: %v", err)
	}
	if err := os.Symlink("target.js", filepath.Join(dir, "private.js")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("private.js", filepath.Join(dir, "alias.js")); err != nil {
		t.Fatal(err)
	}
	loader, err := NewGuardedDirSourceLoader(link, preset.PathGuardConfig{
		ProtectedPaths: []string{filepath.Join(link, "private.js")},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer loader.(*dirSourceLoader).Close()
	for _, name := range []string{"private.js", "alias.js"} {
		if _, err := loader.Load("/node_modules/" + name); !errors.Is(err, mode.ErrInvalidSpecifier) {
			t.Errorf("guard missed %q: %v", name, err)
		}
	}
}

func TestModuleMountRejectsRecreatedDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "mount")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	loader, err := NewDirSourceLoader(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.(*dirSourceLoader).Close()
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeLocalModule(t, dir, "replacement.js", "new")
	if names := loader.(mode.PackageLister).ListPackages(); len(names) != 0 {
		t.Errorf("listed replacement directory: %v", names)
	}
	if src, err := loader.Load("/node_modules/replacement.js"); !errors.Is(err, mode.ErrInvalidSpecifier) || src != nil {
		t.Errorf("read replacement directory: %q, %v", src, err)
	}
}

func TestDirSourceRetargetedLink(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "mount")
	for _, name := range []string{"a.js", "b.js", "private.js"} {
		writeLocalModule(t, root, name, name)
	}
	writeLocalModule(t, parent, "outside.js", "outside")
	link := filepath.Join(root, "entry.js")
	if err := os.Symlink("a.js", link); err != nil {
		t.Skipf("cannot create symlinks: %v", err)
	}
	retarget := func(target string) {
		t.Helper()
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.FromSlash(target), link); err != nil {
			t.Fatal(err)
		}
	}
	loader, err := NewGuardedDirSourceLoader(root, preset.PathGuardConfig{ProtectedPaths: []string{"private.js"}})
	if err != nil {
		t.Fatal(err)
	}
	defer loader.(*dirSourceLoader).Close()
	reg := mode.NewStaticRegistry(loader)
	const path = "/node_modules/entry.js"
	first, a, err := mode.LoadSourceWithOrigin(reg, path)
	if err != nil || string(first) != "a.js" || a == "" {
		t.Fatalf("initial link: %q, %q, %v", first, a, err)
	}
	retarget("b.js")
	second, b, err := mode.LoadSourceWithOrigin(reg, path)
	if err != nil || string(second) != "b.js" || b == "" || b == a {
		t.Fatalf("retargeted link: %q, %q -> %q, %v", second, a, b, err)
	}
	for _, target := range []string{"private.js", "../outside.js"} {
		retarget(target)
		src, origin, err := mode.LoadSourceWithOrigin(reg, path)
		if !errors.Is(err, mode.ErrInvalidSpecifier) || src != nil || origin != "" || strings.Contains(err.Error(), parent) {
			t.Errorf("target %s: %q, %q, %v", target, src, origin, err)
		}
	}
}

func TestDirSourceOriginAndGuard(t *testing.T) {
	root := t.TempDir()
	writeLocalModule(t, root, "same.js", "direct")
	writeLocalModule(t, root, "hidden.js", "hidden")
	writeLocalModule(t, root, "blocked/index.js", "hidden")
	writeLocalModule(t, root, "node_modules/guarded.js", "protected")
	writeLocalModule(t, root, "guarded.js", "do not fall back")
	loader, err := NewGuardedDirSourceLoader(root, preset.PathGuardConfig{
		ProtectedPaths: []string{"hidden.js", "blocked/index.js", filepath.Join(root, "node_modules", "guarded.js")},
	})
	if err != nil {
		t.Fatal(err)
	}
	reg := mode.NewStaticRegistry(loader)
	if names := reg.ListSourcePackages(); !slices.Equal(names, []string{"same"}) {
		t.Fatalf("unexpected local packages: %v", names)
	}
	for _, name := range []string{"hidden.js", "blocked/index.js", "guarded.js", "../outside.js", "C:/abs.js", `..\\escape.js`} {
		if data, err := loader.Load("/node_modules/" + name); !errors.Is(err, mode.ErrInvalidSpecifier) || data != nil || strings.Contains(err.Error(), root) {
			t.Errorf("%q: data=%q err=%v", name, data, err)
		}
	}

	origin := func(want string) string {
		t.Helper()
		data, id, err := mode.LoadSourceWithOrigin(reg, "/node_modules/same.js")
		if err != nil || string(data) != want || id == "" {
			t.Fatalf("load %s: %q %q %v", want, data, id, err)
		}
		return id
	}
	first := origin("direct")
	writeLocalModule(t, root, "same.js", "updated")
	if origin("updated") != first {
		t.Fatal("editing the same file changed the origin")
	}
	writeLocalModule(t, root, "node_modules/same.js", "shadow")
	if origin("shadow") == first {
		t.Fatal("different layouts shared a reload identity")
	}
}
