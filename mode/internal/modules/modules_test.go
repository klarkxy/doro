package modules

import (
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"
)

func TestResolveVirtualPath(t *testing.T) {
	cases := []struct {
		base   string
		target string
		want   string
	}{
		{"", "mod-a/index.js", "/mod-a/index.js"},
		{".", "./helper.js", "/helper.js"},
		{"/node_modules/mod-a", "./sub/util.js", "/node_modules/mod-a/sub/util.js"},
		{"/node_modules/mod-a", "../mod-b/index.js", "/node_modules/mod-b/index.js"},
		{"/node_modules/mod-a", "../../../../etc/passwd", "/etc/passwd"},
		{"/app", `\sub\file.js`, "/sub/file.js"},
		{"/app", "/abs/path/../file.js", "/abs/file.js"},
	}
	for _, tc := range cases {
		if got := ResolveVirtualPath(tc.base, tc.target); got != tc.want {
			t.Errorf("ResolveVirtualPath(%q, %q) = %q, want %q", tc.base, tc.target, got, tc.want)
		}
	}
}

func TestStaticRegistry(t *testing.T) {
	loader := SourceLoaderFunc(func(p string) ([]byte, error) {
		if p == "/node_modules/demo/index.js" {
			return []byte("exports.ok = true;"), nil
		}
		return nil, ErrModuleNotFound
	})

	reg := NewStaticRegistry(loader)
	if err := reg.RegisterNative("beta", map[string]any{"v": 2}); err != nil {
		t.Fatalf("RegisterNative(beta): %v", err)
	}
	if err := reg.RegisterNative("alpha", map[string]any{"v": 1}); err != nil {
		t.Fatalf("RegisterNative(alpha): %v", err)
	}
	if err := reg.RegisterNative("@scope/tool", map[string]any{"v": 3}); err != nil {
		t.Fatalf("RegisterNative(@scope/tool): %v", err)
	}
	for _, bad := range []string{"", "   ", "./rel", "/abs", `win\path`, "a/../b", "C:drive"} {
		if err := reg.RegisterNative(bad, nil); !errors.Is(err, ErrInvalidModuleName) {
			t.Errorf("RegisterNative(%q) err = %v, want ErrInvalidModuleName", bad, err)
		}
	}

	if got, want := reg.ListNative(), []string{"@scope/tool", "alpha", "beta"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("ListNative() = %v, want %v", got, want)
	}

	mod, ok := reg.LookupNative("alpha")
	if !ok || mod.Name != "alpha" || mod.Exports["v"] != 1 {
		t.Fatalf("LookupNative(alpha) = (%+v, %v)", mod, ok)
	}
	// Mutating returned map must not mutate registry state.
	mod.Exports["v"] = 999
	mod2, _ := reg.LookupNative("alpha")
	if mod2.Exports["v"] != 1 {
		t.Fatalf("LookupNative did not isolate exports map: got %v", mod2.Exports["v"])
	}

	src, err := reg.LoadSource("/node_modules/demo/index.js")
	if err != nil || string(src) != "exports.ok = true;" {
		t.Fatalf("LoadSource demo = (%q, %v)", string(src), err)
	}
	if _, err := reg.LoadSource("/missing.js"); !errors.Is(err, ErrModuleNotFound) {
		t.Fatalf("LoadSource missing err = %v, want ErrModuleNotFound", err)
	}

	// RegisterPackage & RegisterSource
	if err := reg.RegisterPackage("my-pkg", map[string]string{
		"index.js": "exports.hi = 1;",
	}); err != nil {
		t.Fatalf("RegisterPackage: %v", err)
	}
	if src, err := reg.LoadSource("/node_modules/my-pkg/index.js"); err != nil || string(src) != "exports.hi = 1;" {
		t.Fatalf("LoadSource registered package = (%q, %v)", string(src), err)
	}
	if err := reg.RegisterPackage("bad-pkg", map[string]string{"../escape.js": "x"}); !errors.Is(err, ErrInvalidSpecifier) {
		t.Fatalf("expected ErrInvalidSpecifier on escaping package file, got %v", err)
	}

	empty := NewStaticRegistry(nil)
	if _, err := empty.LoadSource("/node_modules/demo/index.js"); !errors.Is(err, ErrModuleNotFound) {
		t.Fatalf("empty registry LoadSource err = %v, want ErrModuleNotFound", err)
	}
}

func TestStaticRegistry_LoadSourceDoesNotHoldLockAcrossLoader(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	reg := NewStaticRegistry(SourceLoaderFunc(func(p string) ([]byte, error) {
		if p == "/node_modules/slow/index.js" {
			close(entered)
			<-release
			return []byte("exports.slow = true;"), nil
		}
		if p == "/node_modules/fast/index.js" {
			return []byte("exports.fast = true;"), nil
		}
		return nil, ErrModuleNotFound
	}))

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = reg.LoadSource("/node_modules/slow/index.js")
	}()

	<-entered
	start := time.Now()
	src, err := reg.LoadSource("/node_modules/fast/index.js")
	elapsed := time.Since(start)
	close(release)
	wg.Wait()

	if err != nil || string(src) != "exports.fast = true;" {
		t.Fatalf("fast LoadSource = (%q, %v)", string(src), err)
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("fast LoadSource was blocked by slow LoadSource: elapsed=%v", elapsed)
	}
}

func TestResolve_ForbiddenPathsAndPackageExports(t *testing.T) {
	reg := NewStaticRegistry(nil)
	if err := reg.RegisterPackage("exp-pkg", map[string]string{
		"package.json": `{
			"name": "exp-pkg",
			"exports": {
				".": { "import": "./esm.mjs", "require": "./cjs/index.cjs", "default": "./fallback.js" },
				"./sub": "./cjs/sub.js",
				"./wild/*": "./cjs/wild/*.js",
				"./blocked": null,
				"./esm-only": { "import": "./only.mjs" }
			}
		}`,
		"cjs/index.cjs":  "exports.entry = 'cjs';",
		"cjs/sub.js":     "exports.sub = true;",
		"cjs/wild/a.js":  "exports.w = 'a';",
		"cjs/private.js": "exports.secret = true;",
	}); err != nil {
		t.Fatalf("RegisterPackage exp-pkg: %v", err)
	}
	if err := reg.RegisterPackage("esm-pkg", map[string]string{
		"package.json": `{"name":"esm-pkg","type":"module","main":"./index.js"}`,
		"index.js":     "export const x = 1;",
		"compat.cjs":   "exports.ok = true;",
	}); err != nil {
		t.Fatalf("RegisterPackage esm-pkg: %v", err)
	}
	if err := reg.RegisterPackage("@acme/util", map[string]string{
		"package.json": `{"name":"@acme/util","main":"./lib/entry"}`,
		"lib/entry.js": "exports.ok = 1;",
		"data.json":    `{"version":2}`,
	}); err != nil {
		t.Fatalf("RegisterPackage @acme/util: %v", err)
	}

	// 1. Forbidden host paths and traversals must be rejected with ErrInvalidSpecifier.
	forbidden := []string{
		"/etc/passwd",
		`C:\Windows\win.ini`,
		"C:/Windows/win.ini",
		`\\server\share\mod.js`,
		"//server/share/mod.js",
		"../secret",
		"..",
		"file:///etc/passwd",
		"http://example.com/a.js",
		"mod\x00evil",
	}
	for _, spec := range forbidden {
		if _, err := Resolve(reg, "", "", spec); !errors.Is(err, ErrInvalidSpecifier) {
			t.Errorf("Resolve(%q) err = %v, want ErrInvalidSpecifier", spec, err)
		}
	}

	// Relative traversal escaping a package root must be rejected.
	if _, err := Resolve(reg, "/node_modules/exp-pkg/cjs/index.cjs", "/node_modules/exp-pkg", "../../@acme/util/lib/entry.js"); !errors.Is(err, ErrInvalidSpecifier) {
		t.Fatalf("package escape err = %v, want ErrInvalidSpecifier", err)
	}

	// 2. package.json "exports" resolution (conditional "require", subpath, wildcard, blocked, private, esm-only).
	if m, err := Resolve(reg, "", "", "exp-pkg"); err != nil || m.ID != "/node_modules/exp-pkg/cjs/index.cjs" {
		t.Fatalf("Resolve(exp-pkg) = (%+v, %v)", m, err)
	}
	if m, err := Resolve(reg, "", "", "exp-pkg/sub"); err != nil || m.ID != "/node_modules/exp-pkg/cjs/sub.js" {
		t.Fatalf("Resolve(exp-pkg/sub) = (%+v, %v)", m, err)
	}
	if m, err := Resolve(reg, "", "", "exp-pkg/wild/a"); err != nil || m.ID != "/node_modules/exp-pkg/cjs/wild/a.js" {
		t.Fatalf("Resolve(exp-pkg/wild/a) = (%+v, %v)", m, err)
	}
	for _, unexported := range []string{"exp-pkg/blocked", "exp-pkg/cjs/private", "exp-pkg/esm-only"} {
		if _, err := Resolve(reg, "", "", unexported); !errors.Is(err, ErrSubpathNotExported) {
			t.Errorf("Resolve(%q) err = %v, want ErrSubpathNotExported", unexported, err)
		}
	}

	// 3. "type": "module" rejects .js but allows .cjs.
	if _, err := Resolve(reg, "", "", "esm-pkg"); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("Resolve(esm-pkg) err = %v, want ErrUnsupportedFormat", err)
	}
	if m, err := Resolve(reg, "", "", "esm-pkg/compat.cjs"); err != nil || m.ID != "/node_modules/esm-pkg/compat.cjs" {
		t.Fatalf("Resolve(esm-pkg/compat.cjs) = (%+v, %v)", m, err)
	}

	// 4. Scoped package + main without extension + JSON module.
	if m, err := Resolve(reg, "", "", "@acme/util"); err != nil || m.ID != "/node_modules/@acme/util/lib/entry.js" {
		t.Fatalf("Resolve(@acme/util) = (%+v, %v)", m, err)
	}
	if m, err := Resolve(reg, "", "", "@acme/util/data"); err != nil || m.Kind != KindJSON || m.ID != "/node_modules/@acme/util/data.json" {
		t.Fatalf("Resolve(@acme/util/data) = (%+v, %v)", m, err)
	}

	// 5. Node built-in scheme rejected cleanly.
	if _, err := Resolve(reg, "", "", "node:fs"); !errors.Is(err, ErrModuleNotFound) {
		t.Fatalf("Resolve(node:fs) err = %v, want ErrModuleNotFound", err)
	}
}

func TestResolve_SelfReferentialAndCyclicSubdirMainNoStackOverflow(t *testing.T) {
	reg := NewStaticRegistry(nil)
	if err := reg.RegisterPackage("self-main", map[string]string{
		"package.json":     `{"name":"self-main","main":"."}`,
		"index.js":         `exports.root = true;`,
		"sub/package.json": `{"main":"./"}`,
		"sub/index.js":     `exports.sub = true;`,
		"a/package.json":   `{"main":"../b"}`,
		"b/package.json":   `{"main":"../a"}`,
	}); err != nil {
		t.Fatalf("RegisterPackage self-main: %v", err)
	}

	if m, err := Resolve(reg, "", "", "self-main"); err != nil || m.ID != "/node_modules/self-main/index.js" {
		t.Fatalf("Resolve(self-main) = (%+v, %v)", m, err)
	}
	if m, err := Resolve(reg, "", "", "self-main/sub"); err != nil || m.ID != "/node_modules/self-main/sub/index.js" {
		t.Fatalf("Resolve(self-main/sub) = (%+v, %v)", m, err)
	}
	if _, err := Resolve(reg, "", "", "self-main/a"); !errors.Is(err, ErrModuleNotFound) {
		t.Fatalf("Resolve(self-main/a cyclic main) err = %v, want ErrModuleNotFound", err)
	}
}
