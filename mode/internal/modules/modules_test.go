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

type originTestLoader struct{ SourceLoader }

func (l originTestLoader) LoadSourceWithOrigin(p string) ([]byte, string, error) {
	source, err := l.Load(p)
	return source, "local:demo.js", err
}

func TestResolveOriginOnlyForOptedInFiles(t *testing.T) {
	load := SourceLoaderFunc(func(p string) ([]byte, error) {
		if p == "/node_modules/demo.js" {
			return []byte("exports.ok = true"), nil
		}
		return nil, ErrModuleNotFound
	})
	check := func(reg Registry, want string) {
		t.Helper()
		mod, err := resolveRequireCJS(reg, "", "", "demo")
		if err != nil || mod.Origin != want {
			t.Fatalf("resolveRequireCJS(demo) = %+v, %v, want origin %q", mod, err, want)
		}
	}
	check(NewStaticRegistry(load), "")
	reg := NewStaticRegistry(originTestLoader{load})
	check(reg, "local:demo.js")
	if err := reg.RegisterSource("/node_modules/demo.js", []byte("exports.memory = true")); err != nil {
		t.Fatal(err)
	}
	check(reg, "")
	if err := reg.RegisterNative("demo", nil); err != nil {
		t.Fatal(err)
	}
	check(reg, "")
}

type legacyRegistry struct{ *StaticRegistry }

func (r legacyRegistry) LoadSource(p string) ([]byte, error) {
	if p == "/node_modules/demo.js" {
		return []byte("legacy"), nil
	}
	return r.StaticRegistry.LoadSource(p)
}

func TestResolveHonorsEmbeddedRegistryOverride(t *testing.T) {
	base := NewStaticRegistry(originTestLoader{SourceLoaderFunc(func(p string) ([]byte, error) {
		if p == "/node_modules/demo.js" {
			return []byte("base"), nil
		}
		return nil, ErrModuleNotFound
	})})
	mod, err := resolveRequireCJS(legacyRegistry{base}, "", "", "demo")
	if err != nil || string(mod.Source) != "legacy" || mod.Origin != "" {
		t.Fatalf("embedded LoadSource override lost: %+v, %v", mod, err)
	}
}

func TestListAvailableRejectsPaddedPackageNames(t *testing.T) {
	reg := NewStaticRegistry(nil)
	if err := reg.RegisterNative("demo", nil); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{" demo", "demo "} {
		if err := reg.RegisterSource("/node_modules/"+name+"/index.js", []byte("exports.x = 1")); err != nil {
			t.Fatal(err)
		}
		if reg.CanResolvePackage(name) {
			t.Fatalf("unexpected resolution of %q", name)
		}
	}
	if got := reg.ListAvailable(); len(got) != 1 || got[0].Name != "demo" || got[0].Kind != "native" {
		t.Fatalf("unexpected available modules: %+v", got)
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

func TestCheckBareSpecifierTypedNilStaticRegistry(t *testing.T) {
	var reg *StaticRegistry
	for _, name := range []string{"fs", "pkg/subpath", "@scope/pkg"} {
		if err := reg.CheckBareSpecifier(name); !errors.Is(err, ErrModuleNotFound) {
			t.Errorf("CheckBareSpecifier(%q) = %v, want ErrModuleNotFound", name, err)
		}
	}
	for _, name := range []string{"", "./missing", "pkg/../other", " pkg "} {
		if err := reg.CheckBareSpecifier(name); !errors.Is(err, ErrInvalidSpecifier) {
			t.Errorf("CheckBareSpecifier(%q) = %v, want ErrInvalidSpecifier", name, err)
		}
	}
}

func TestResolveTypedNilStaticRegistry(t *testing.T) {
	// A host with no presets can pass a nil *StaticRegistry through Registry.
	var reg *StaticRegistry
	for _, spec := range []string{"fs", "pkg/subpath", "./missing"} {
		if got, err := resolveRequireCJS(reg, "", "", spec); got != nil || !errors.Is(err, ErrModuleNotFound) {
			t.Errorf("resolveRequireCJS(%q) = (%v, %v), want (nil, ErrModuleNotFound)", spec, got, err)
		}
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
		if _, err := resolveRequireCJS(reg, "", "", spec); !errors.Is(err, ErrInvalidSpecifier) {
			t.Errorf("resolveRequireCJS(%q) err = %v, want ErrInvalidSpecifier", spec, err)
		}
	}

	// Relative traversal escaping a package root must be rejected.
	if _, err := resolveRequireCJS(reg, "/node_modules/exp-pkg/cjs/index.cjs", "/node_modules/exp-pkg", "../../@acme/util/lib/entry.js"); !errors.Is(err, ErrInvalidSpecifier) {
		t.Fatalf("package escape err = %v, want ErrInvalidSpecifier", err)
	}

	// 2. package.json "exports" resolution (conditional "require", subpath, wildcard, blocked, private, esm-only).
	if m, err := resolveRequireCJS(reg, "", "", "exp-pkg"); err != nil || m.ID != "/node_modules/exp-pkg/cjs/index.cjs" {
		t.Fatalf("resolveRequireCJS(exp-pkg) = (%+v, %v)", m, err)
	}
	if m, err := resolveRequireCJS(reg, "", "", "exp-pkg/sub"); err != nil || m.ID != "/node_modules/exp-pkg/cjs/sub.js" {
		t.Fatalf("resolveRequireCJS(exp-pkg/sub) = (%+v, %v)", m, err)
	}
	if m, err := resolveRequireCJS(reg, "", "", "exp-pkg/wild/a"); err != nil || m.ID != "/node_modules/exp-pkg/cjs/wild/a.js" {
		t.Fatalf("resolveRequireCJS(exp-pkg/wild/a) = (%+v, %v)", m, err)
	}
	for _, unexported := range []string{"exp-pkg/blocked", "exp-pkg/cjs/private", "exp-pkg/esm-only"} {
		if _, err := resolveRequireCJS(reg, "", "", unexported); !errors.Is(err, ErrSubpathNotExported) {
			t.Errorf("resolveRequireCJS(%q) err = %v, want ErrSubpathNotExported", unexported, err)
		}
	}

	// 3. "type": "module" rejects .js but allows .cjs.
	if _, err := resolveRequireCJS(reg, "", "", "esm-pkg"); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("resolveRequireCJS(esm-pkg) err = %v, want ErrUnsupportedFormat", err)
	}
	if m, err := resolveRequireCJS(reg, "", "", "esm-pkg/compat.cjs"); err != nil || m.ID != "/node_modules/esm-pkg/compat.cjs" {
		t.Fatalf("resolveRequireCJS(esm-pkg/compat.cjs) = (%+v, %v)", m, err)
	}

	// 4. Scoped package + main without extension + JSON module.
	if m, err := resolveRequireCJS(reg, "", "", "@acme/util"); err != nil || m.ID != "/node_modules/@acme/util/lib/entry.js" {
		t.Fatalf("resolveRequireCJS(@acme/util) = (%+v, %v)", m, err)
	}
	if m, err := resolveRequireCJS(reg, "", "", "@acme/util/data"); err != nil || m.Kind != KindJSON || m.ID != "/node_modules/@acme/util/data.json" {
		t.Fatalf("resolveRequireCJS(@acme/util/data) = (%+v, %v)", m, err)
	}

	// 5. Node built-in scheme rejected cleanly.
	if _, err := resolveRequireCJS(reg, "", "", "node:fs"); !errors.Is(err, ErrModuleNotFound) {
		t.Fatalf("resolveRequireCJS(node:fs) err = %v, want ErrModuleNotFound", err)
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

	if m, err := resolveRequireCJS(reg, "", "", "self-main"); err != nil || m.ID != "/node_modules/self-main/index.js" {
		t.Fatalf("resolveRequireCJS(self-main) = (%+v, %v)", m, err)
	}
	if m, err := resolveRequireCJS(reg, "", "", "self-main/sub"); err != nil || m.ID != "/node_modules/self-main/sub/index.js" {
		t.Fatalf("resolveRequireCJS(self-main/sub) = (%+v, %v)", m, err)
	}
	if _, err := resolveRequireCJS(reg, "", "", "self-main/a"); !errors.Is(err, ErrModuleNotFound) {
		t.Fatalf("resolveRequireCJS(self-main/a cyclic main) err = %v, want ErrModuleNotFound", err)
	}
}

func TestResolve_FlatSingleFileModulesAndRootPackageJSON(t *testing.T) {
	reg := NewStaticRegistry(nil)
	// Flat single-file modules at "/" and under "/node_modules/" and "/node_modules/@scope/".
	files := map[string]string{
		"/cyc_a.js":                  `exports.a = 1;`,
		"/cyc_b.js":                  `exports.b = 2;`,
		"/outside.js":                `exports.secret = true;`,
		"/node_modules/cyc_a.js":     `exports.a = 1;`,
		"/node_modules/cyc_b.js":     `exports.b = 2;`,
		"/node_modules/@scope/a.js":  `exports.a = 1;`,
		"/node_modules/@scope/b.js":  `exports.b = 2;`,
		"/node_modules/dir/index.js": `exports.dir = true;`,
	}
	for p, src := range files {
		if err := reg.RegisterSource(p, []byte(src)); err != nil {
			t.Fatalf("RegisterSource(%q): %v", p, err)
		}
	}

	// 1. Root-level relative require("./cyc_a") -> PackageRoot == "/", sibling require("./cyc_b") works
	//    without failing loadPackageJSON("/") on "//package.json", and "../outside" is rejected.
	mRootA, err := resolveRequireCJS(reg, "", "", "./cyc_a")
	if err != nil || mRootA.ID != "/cyc_a.js" || mRootA.PackageRoot != "/" {
		t.Fatalf("resolveRequireCJS(./cyc_a) = (%+v, %v)", mRootA, err)
	}
	mRootB, err := resolveRequireCJS(reg, mRootA.ID, mRootA.PackageRoot, "./cyc_b")
	if err != nil || mRootB.ID != "/cyc_b.js" || mRootB.PackageRoot != "/" {
		t.Fatalf("resolveRequireCJS(./cyc_b from /cyc_a.js) = (%+v, %v)", mRootB, err)
	}
	if _, err := resolveRequireCJS(reg, mRootA.ID, mRootA.PackageRoot, "../outside"); !errors.Is(err, ErrInvalidSpecifier) {
		t.Fatalf("resolveRequireCJS(../outside from /cyc_a.js) err = %v, want ErrInvalidSpecifier", err)
	}

	// 2. Flat single-file module under /node_modules/ via bare require("cyc_a") sets PackageRoot = "/node_modules".
	mFlatA, err := resolveRequireCJS(reg, "", "", "cyc_a")
	if err != nil || mFlatA.ID != "/node_modules/cyc_a.js" || mFlatA.PackageRoot != "/node_modules" {
		t.Fatalf("resolveRequireCJS(cyc_a) = (%+v, %v)", mFlatA, err)
	}
	mFlatB, err := resolveRequireCJS(reg, mFlatA.ID, mFlatA.PackageRoot, "./cyc_b")
	if err != nil || mFlatB.ID != "/node_modules/cyc_b.js" || mFlatB.PackageRoot != "/node_modules" {
		t.Fatalf("resolveRequireCJS(./cyc_b from /node_modules/cyc_a.js) = (%+v, %v)", mFlatB, err)
	}
	// Escaping /node_modules via "../outside" must still be rejected!
	if _, err := resolveRequireCJS(reg, mFlatA.ID, mFlatA.PackageRoot, "../outside"); !errors.Is(err, ErrInvalidSpecifier) {
		t.Fatalf("resolveRequireCJS(../outside from /node_modules/cyc_a.js) err = %v, want ErrInvalidSpecifier", err)
	}

	// 3. Scoped flat single-file module under /node_modules/@scope/ confines to "/node_modules/@scope".
	mScopedA, err := resolveRequireCJS(reg, "", "", "@scope/a")
	if err != nil || mScopedA.ID != "/node_modules/@scope/a.js" || mScopedA.PackageRoot != "/node_modules/@scope" {
		t.Fatalf("resolveRequireCJS(@scope/a) = (%+v, %v)", mScopedA, err)
	}
	mScopedB, err := resolveRequireCJS(reg, mScopedA.ID, mScopedA.PackageRoot, "./b")
	if err != nil || mScopedB.ID != "/node_modules/@scope/b.js" || mScopedB.PackageRoot != "/node_modules/@scope" {
		t.Fatalf("resolveRequireCJS(./b from @scope/a.js) = (%+v, %v)", mScopedB, err)
	}
	if _, err := resolveRequireCJS(reg, mScopedA.ID, mScopedA.PackageRoot, "../cyc_a"); !errors.Is(err, ErrInvalidSpecifier) {
		t.Fatalf("resolveRequireCJS(../cyc_a from @scope/a.js) err = %v, want ErrInvalidSpecifier", err)
	}

	// 4. Directory package /node_modules/dir/index.js keeps PackageRoot = "/node_modules/dir" and blocks "../cyc_a".
	mDir, err := resolveRequireCJS(reg, "", "", "dir")
	if err != nil || mDir.ID != "/node_modules/dir/index.js" || mDir.PackageRoot != "/node_modules/dir" {
		t.Fatalf("resolveRequireCJS(dir) = (%+v, %v)", mDir, err)
	}
	if _, err := resolveRequireCJS(reg, mDir.ID, mDir.PackageRoot, "../cyc_a"); !errors.Is(err, ErrInvalidSpecifier) {
		t.Fatalf("resolveRequireCJS(../cyc_a from /node_modules/dir/index.js) err = %v, want ErrInvalidSpecifier", err)
	}

	// 5. Root "." resolution resolves /index.js cleanly without "//index.js" error.
	if err := reg.RegisterSource("/index.js", []byte(`exports.root = true;`)); err != nil {
		t.Fatalf("RegisterSource(/index.js): %v", err)
	}
	if mIdx, err := resolveRequireCJS(reg, "", "", "."); err != nil || mIdx.ID != "/index.js" || mIdx.PackageRoot != "/" {
		t.Fatalf("resolveRequireCJS(.) = (%+v, %v)", mIdx, err)
	}
}

func TestResolve_PackageExportsNodeCondition(t *testing.T) {
	reg := NewStaticRegistry(nil)

	// Exact uuid@8 exports map: "node" contains nested "require" and "import", with browser ESM as "default".
	if err := reg.RegisterPackage("uuid", map[string]string{
		"package.json": `{
			"name": "uuid",
			"exports": {
				".": {
					"node": {
						"import": "./wrapper.mjs",
						"require": "./dist/index.js"
					},
					"default": "./dist/esm-browser/index.js"
				},
				"./package.json": "./package.json"
			}
		}`,
		"dist/index.js":             `exports.v4 = () => "node-cjs-uuid";`,
		"dist/esm-browser/index.js": `export const v4 = () => "browser-esm-uuid";`,
		"wrapper.mjs":               `export const v4 = () => "node-esm-uuid";`,
	}); err != nil {
		t.Fatalf("RegisterPackage uuid: %v", err)
	}

	// Condition precedence and edge cases: "require" > "node" > "default".
	if err := reg.RegisterPackage("cond-order", map[string]string{
		"package.json": `{
			"name": "cond-order",
			"exports": {
				".": {
					"require": "./req.js",
					"node": "./node.js",
					"default": "./def.js"
				},
				"./node-direct": {
					"import": "./esm.mjs",
					"node": "./node.js",
					"default": "./def.js"
				},
				"./node-nested-default": {
					"node": {
						"import": "./esm.mjs",
						"module": "./mod.js",
						"default": "./node-def.js"
					},
					"default": "./def.js"
				},
				"./node-esm-fallback": {
					"node": {
						"import": "./esm.mjs",
						"module": "./mod.js"
					},
					"default": "./def.js"
				},
				"./node-esm-only": {
					"node": {
						"import": "./esm.mjs",
						"module": "./mod.js"
					}
				},
				"./node-blocked": {
					"node": null,
					"default": "./def.js"
				}
			}
		}`,
		"req.js":      `exports.pick = "req";`,
		"node.js":     `exports.pick = "node";`,
		"node-def.js": `exports.pick = "node-def";`,
		"def.js":      `exports.pick = "def";`,
	}); err != nil {
		t.Fatalf("RegisterPackage cond-order: %v", err)
	}

	// uuid@8 must pick ./dist/index.js, NOT ./dist/esm-browser/index.js.
	mUUID, err := resolveRequireCJS(reg, "", "", "uuid")
	if err != nil || mUUID.ID != "/node_modules/uuid/dist/index.js" {
		t.Fatalf("resolveRequireCJS(uuid) = (%+v, %v), want /node_modules/uuid/dist/index.js", mUUID, err)
	}

	cases := []struct {
		spec   string
		wantID string
	}{
		{"cond-order", "/node_modules/cond-order/req.js"},
		{"cond-order/node-direct", "/node_modules/cond-order/node.js"},
		{"cond-order/node-nested-default", "/node_modules/cond-order/node-def.js"},
		{"cond-order/node-esm-fallback", "/node_modules/cond-order/def.js"},
	}
	for _, tc := range cases {
		m, err := resolveRequireCJS(reg, "", "", tc.spec)
		if err != nil || m.ID != tc.wantID {
			t.Errorf("resolveRequireCJS(%q) = (%+v, %v), want ID %q", tc.spec, m, err, tc.wantID)
		}
	}

	for _, blocked := range []string{"cond-order/node-esm-only", "cond-order/node-blocked"} {
		if _, err := resolveRequireCJS(reg, "", "", blocked); !errors.Is(err, ErrSubpathNotExported) {
			t.Errorf("resolveRequireCJS(%q) err = %v, want ErrSubpathNotExported", blocked, err)
		}
	}
}

type dynamicPackageLoader struct {
	mu   sync.Mutex
	pkgs []string
}

func (l *dynamicPackageLoader) Load(string) ([]byte, error) {
	return nil, ErrModuleNotFound
}

func (l *dynamicPackageLoader) ListPackages() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, len(l.pkgs))
	copy(out, l.pkgs)
	return out
}

func (l *dynamicPackageLoader) setPackages(pkgs ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pkgs = append([]string(nil), pkgs...)
}

func TestStaticRegistryListAvailableCache(t *testing.T) {
	reg := NewStaticRegistry(nil)
	if err := reg.RegisterSourceWithHelp("/node_modules/alpha/index.js", []byte("exports.a = 1;"), &PackageHelp{
		Summary: "Alpha helper",
		Detail:  "Alpha detail",
		Members: map[string]string{"a": "member a"},
	}); err != nil {
		t.Fatalf("RegisterSourceWithHelp: %v", err)
	}

	// First call populates availableCache and returns detached metadata.
	first := reg.ListAvailable()
	if len(first) != 1 || first[0].Name != "alpha" || first[0].Help == nil || first[0].Help.Members["a"] != "member a" {
		t.Fatalf("unexpected first ListAvailable: %+v", first)
	}
	if reg.availableCache == nil {
		t.Fatalf("expected availableCache to be populated on nil-loader StaticRegistry")
	}

	// Mutating the first returned slice and Help.Members must not corrupt the cache.
	first[0].Help.Members["a"] = "corrupted-1"
	first[0].Help.Members["extra"] = "leaked-1"
	first[0].Name = "corrupted-name"

	// Second call hits cache and must also return detached metadata.
	second := reg.ListAvailable()
	if len(second) != 1 || second[0].Name != "alpha" || second[0].Help == nil {
		t.Fatalf("cache was corrupted by first caller: %+v", second)
	}
	if second[0].Help.Members["a"] != "member a" || second[0].Help.Members["extra"] != "" {
		t.Fatalf("cached Help.Members corrupted by first caller: %+v", second[0].Help.Members)
	}
	second[0].Help.Members["a"] = "corrupted-2"

	third := reg.ListAvailable()
	if third[0].Help.Members["a"] != "member a" {
		t.Fatalf("cached Help.Members corrupted by second caller: %+v", third[0].Help.Members)
	}

	// Invalidation on RegisterModule.
	if err := reg.RegisterModule(NativeModule{Name: "beta-native", Description: "native mod"}); err != nil {
		t.Fatalf("RegisterModule: %v", err)
	}
	if reg.availableCache != nil {
		t.Fatalf("expected RegisterModule to clear availableCache")
	}
	afterNative := reg.ListAvailable()
	if len(afterNative) != 2 || afterNative[1].Name != "beta-native" || afterNative[1].Kind != "native" {
		t.Fatalf("unexpected listing after RegisterModule: %+v", afterNative)
	}

	// Invalidation on RegisterPackage.
	if err := reg.RegisterPackage("gamma-pkg", map[string]string{
		"package.json": `{"name":"gamma-pkg","main":"./index.js"}`,
		"index.js":     `exports.g = 3;`,
	}); err != nil {
		t.Fatalf("RegisterPackage: %v", err)
	}
	if reg.availableCache != nil {
		t.Fatalf("expected RegisterPackage to clear availableCache")
	}
	afterPkg := reg.ListAvailable()
	if len(afterPkg) != 3 || afterPkg[2].Name != "gamma-pkg" || afterPkg[2].Kind != "package" {
		t.Fatalf("unexpected listing after RegisterPackage: %+v", afterPkg)
	}

	// Invalidation on RegisterSourceWithHelp update.
	if err := reg.RegisterSourceWithHelp("/node_modules/alpha/index.js", []byte("exports.a = 2;"), &PackageHelp{
		Summary: "Alpha v2",
		Members: map[string]string{"a": "member a v2"},
	}); err != nil {
		t.Fatalf("RegisterSourceWithHelp update: %v", err)
	}
	if reg.availableCache != nil {
		t.Fatalf("expected RegisterSourceWithHelp to clear availableCache")
	}
	afterHelpUpdate := reg.ListAvailable()
	if afterHelpUpdate[0].Help == nil || afterHelpUpdate[0].Help.Members["a"] != "member a v2" {
		t.Fatalf("unexpected listing after RegisterSourceWithHelp update: %+v", afterHelpUpdate[0])
	}

	// Invalidation on RegisterVersionedPackage.
	if _, err := reg.RegisterVersionedPackage(PackageInstance{
		RegistryID: "npm",
		Name:       "ver-pkg",
		Version:    "1.0.0",
		Integrity:  "sha512-abc123",
	}, map[string]string{
		"index.js": `exports.v = 1;`,
	}); err != nil {
		t.Fatalf("RegisterVersionedPackage: %v", err)
	}
	if reg.availableCache != nil {
		t.Fatalf("expected RegisterVersionedPackage to clear availableCache")
	}
}

func TestStaticRegistryListAvailableBypassesCacheWithLoader(t *testing.T) {
	loader := &dynamicPackageLoader{pkgs: []string{"disk-a"}}
	reg := NewStaticRegistry(loader)
	if err := reg.RegisterPackage("mem-pkg", map[string]string{
		"package.json": `{"name":"mem-pkg","main":"./index.js"}`,
		"index.js":     `exports.m = true;`,
	}); err != nil {
		t.Fatalf("RegisterPackage: %v", err)
	}

	got1 := reg.ListAvailable()
	if reg.availableCache != nil {
		t.Fatalf("expected availableCache to stay nil when loader != nil")
	}
	if len(got1) != 2 || got1[0].Name != "disk-a" || got1[1].Name != "mem-pkg" {
		t.Fatalf("unexpected initial loader listing: %+v", got1)
	}

	loader.setPackages("disk-a", "disk-b")
	got2 := reg.ListAvailable()
	if len(got2) != 3 || got2[0].Name != "disk-a" || got2[1].Name != "disk-b" || got2[2].Name != "mem-pkg" {
		t.Fatalf("expected dynamic loader update to be visible immediately, got %+v", got2)
	}
}

func TestStaticRegistryListAvailableConcurrentRace(t *testing.T) {
	reg := NewStaticRegistry(nil)
	if err := reg.RegisterPackage("base-pkg", map[string]string{
		"package.json": `{"name":"base-pkg","main":"./index.js"}`,
		"index.js":     `exports.base = true;`,
	}); err != nil {
		t.Fatalf("RegisterPackage: %v", err)
	}

	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 30 {
				list := reg.ListAvailable()
				for _, info := range list {
					if info.Help != nil && info.Help.Members != nil {
						info.Help.Members["mut"] = "x"
					}
				}
				if i%3 == 0 {
					_ = reg.RegisterNative("nat-"+string(rune('a'+id)), map[string]any{"i": i})
				}
				if i%5 == 0 {
					_ = reg.RegisterSourceWithHelp("/node_modules/pkg-"+string(rune('a'+id))+"/index.js", []byte("exports.v = 1;"), &PackageHelp{
						Summary: "concurrent",
						Members: map[string]string{"v": "value"},
					})
				}
			}
		}(g)
	}
	wg.Wait()

	final := reg.ListAvailable()
	if len(final) < 1 {
		t.Fatalf("expected non-empty final listing, got %+v", final)
	}
	for _, info := range final {
		if info.Help != nil && info.Help.Members["mut"] != "" {
			t.Fatalf("concurrent caller mutation leaked into cached Help.Members: %+v", info.Help.Members)
		}
	}
}
