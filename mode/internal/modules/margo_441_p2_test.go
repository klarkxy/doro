package modules

import (
	"errors"
	"math"
	"strings"
	"testing"
)

type nonComparableModOverlay struct {
	base Registry
	tags []string // makes struct non-comparable
}

func (o nonComparableModOverlay) LookupNative(name string) (*NativeModule, bool) {
	return o.base.LookupNative(name)
}
func (o nonComparableModOverlay) LoadSource(vp string) ([]byte, error) {
	return o.base.LoadSource(vp)
}
func (o nonComparableModOverlay) ListNative() []string          { return o.base.ListNative() }
func (o nonComparableModOverlay) UnwrapModuleSources() Registry { return o.base }

type cyclicPtrOverlay struct {
	next Registry
}

func (c *cyclicPtrOverlay) LookupNative(name string) (*NativeModule, bool) { return nil, false }
func (c *cyclicPtrOverlay) LoadSource(vp string) ([]byte, error)           { return nil, ErrModuleNotFound }
func (c *cyclicPtrOverlay) ListNative() []string                           { return nil }
func (c *cyclicPtrOverlay) UnwrapModuleSources() Registry                  { return c.next }

type nanSelfCycleOverlay struct {
	v float64
}

func (n nanSelfCycleOverlay) LookupNative(name string) (*NativeModule, bool) { return nil, false }
func (n nanSelfCycleOverlay) LoadSource(vp string) ([]byte, error)           { return nil, ErrModuleNotFound }
func (n nanSelfCycleOverlay) ListNative() []string                           { return nil }
func (n nanSelfCycleOverlay) UnwrapModuleSources() Registry                  { return n }

// Covers #1 (39ef999d304f): non-comparable overlays, 2-node pointer cycles, and NaN self-cycles.
func TestMargo441P2_01_SafeOverlayUnwrapNoPanicNoInfiniteLoop(t *testing.T) {
	base := NewStaticRegistry(nil)
	if err := base.RegisterBuiltinSource("path", []byte("module.exports = { sep: '/' };")); err != nil {
		t.Fatal(err)
	}
	if err := base.RegisterSourceWithHelp("/node_modules/path.js", []byte("module.exports = {};"), &PackageHelp{Summary: "path help"}); err != nil {
		t.Fatal(err)
	}

	// Two consecutive non-comparable value overlays of the same type must not panic.
	wrapped := nonComparableModOverlay{
		base: nonComparableModOverlay{base: base, tags: []string{"inner"}},
		tags: []string{"outer"},
	}
	src, ok := LookupBuiltinSource(wrapped, "node:path")
	if !ok || !strings.Contains(string(src), "sep") {
		t.Fatalf("LookupBuiltinSource(nonComparable x2) = (%q, %v), want path source", src, ok)
	}
	h, id, ok := LookupInMemorySourceHelp(wrapped, "node:path")
	if !ok || h == nil || h.Summary != "path help" || id != "/node_modules/path.js" {
		t.Fatalf("LookupInMemorySourceHelp(nonComparable x2) = (%+v, %q, %v)", h, id, ok)
	}
	if m, err := ResolveUnified(wrapped, ResolveRequest{Specifier: "node:path", Mode: ModeImport}); err != nil || m.Format != FormatBuiltin {
		t.Fatalf("ResolveUnified(nonComparable x2, node:path) = (%+v, %v)", m, err)
	}

	// Two-node pointer cycle must terminate cleanly.
	a := &cyclicPtrOverlay{}
	b := &cyclicPtrOverlay{next: a}
	a.next = b
	if _, ok := LookupBuiltinSource(a, "path"); ok {
		t.Fatal("expected false on cyclic pointer overlay")
	}
	if _, _, ok := LookupInMemorySourceHelp(a, "path"); ok {
		t.Fatal("expected false on cyclic help overlay")
	}
	_ = moduleSourceRegistry(a)

	// NaN self-cycle must terminate via step bound without infinite loop.
	nanCycle := nanSelfCycleOverlay{v: math.NaN()}
	if _, ok := LookupBuiltinSource(nanCycle, "path"); ok {
		t.Fatal("expected false on NaN self-cycle overlay")
	}
	if _, _, ok := LookupInMemorySourceHelp(nanCycle, "path"); ok {
		t.Fatal("expected false on NaN self-cycle help overlay")
	}
}

// Covers #2 (1efdda6f5f04): CanonicalVirtualURL escapes '#', '?', '%'; StripCanonicalVirtualURL decodes once safely.
func TestMargo441P2_02_CanonicalVirtualURLEscapingAndRoundTrip(t *testing.T) {
	reg := NewStaticRegistry(nil)
	if err := reg.RegisterPackage("p", map[string]string{
		"package.json":             `{"name":"p","type":"module","exports":{".":"./lib#v1/a?b%20c/index.mjs"}}`,
		"lib#v1/a?b%20c/index.mjs": `import "./dep.mjs"; export const ok = 1;`,
		"lib#v1/a?b%20c/dep.mjs":   `export const dep = 2;`,
	}); err != nil {
		t.Fatal(err)
	}

	m, err := ResolveUnified(reg, ResolveRequest{Specifier: "p", Mode: ModeImport})
	if err != nil {
		t.Fatalf("resolve p: %v", err)
	}
	wantURL := "doro-pkg:///node_modules/p/lib%23v1/a%3Fb%2520c/index.mjs"
	if m.CanonicalURL != wantURL {
		t.Fatalf("CanonicalURL = %q, want %q", m.CanonicalURL, wantURL)
	}
	if got := StripCanonicalVirtualURL(m.CanonicalURL); got != "/node_modules/p/lib#v1/a?b%20c/index.mjs" {
		t.Fatalf("StripCanonicalVirtualURL round-trip = %q", got)
	}
	// Using escaped CanonicalURL as Referrer resolves sibling relative import accurately.
	mDep, err := ResolveUnified(reg, ResolveRequest{Referrer: m.CanonicalURL, Specifier: "./dep.mjs", Mode: ModeImport})
	if err != nil || mDep.VirtualPath != "/node_modules/p/lib#v1/a?b%20c/dep.mjs" {
		t.Fatalf("relative import from escaped CanonicalURL = (%+v, %v)", mDep, err)
	}
	// Raw virtual path without scheme must NOT be URL-decoded.
	if got := StripCanonicalVirtualURL("/node_modules/p/lib%23v1/index.mjs"); got != "/node_modules/p/lib%23v1/index.mjs" {
		t.Fatalf("raw virtual path was decoded: %q", got)
	}
	// Crafted encoded separator or dot-segment traversal in URL must not forge traversal.
	if got := StripCanonicalVirtualURL("doro-pkg:///node_modules/p/%2e%2e/secret.js"); strings.HasPrefix(got, "/node_modules/secret") {
		t.Fatalf("encoded dot-segment forged traversal: %q", got)
	}
	if got := StripCanonicalVirtualURL("doro-pkg:///node_modules/p/a%2Fb.js"); got == "/node_modules/p/a/b.js" {
		t.Fatalf("encoded slash forged path separator: %q", got)
	}
}

// Covers #3 (ac49b9bdd455): nested subdirs under root "/" honor /package.json "type":"module" and "imports".
func TestMargo441P2_03_RootPackageScopeMultiLevelSubdir(t *testing.T) {
	reg := NewStaticRegistry(nil)
	if err := reg.RegisterSource("/package.json", []byte(`{"name":"root-app","type":"module","imports":{"#helper":"./src/helper.js"}}`)); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterSource("/src/lib/value.js", []byte(`export const value = 42;`)); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterSource("/src/helper.js", []byte(`export const h = 1;`)); err != nil {
		t.Fatal(err)
	}

	m, err := ResolveUnified(reg, ResolveRequest{Referrer: "/", Specifier: "./src/lib/value.js", Mode: ModeImport})
	if err != nil {
		t.Fatalf("resolve /src/lib/value.js: %v", err)
	}
	if m.Format != FormatESM {
		t.Fatalf("Format = %q, want %q (must walk up to /package.json)", m.Format, FormatESM)
	}

	// findEnclosingPackageJSON must also reach /package.json from /src/lib/value.js.
	mh, err := ResolveUnified(reg, ResolveRequest{Referrer: "/src/lib/value.js", ReferrerPkgRoot: "/", Specifier: "#helper", Mode: ModeImport})
	if err != nil || mh.VirtualPath != "/src/helper.js" || mh.Format != FormatESM {
		t.Fatalf("resolve #helper from /src/lib/value.js = (%+v, %v)", mh, err)
	}
}

// Covers #4 (78686a50cde5): missing exports target in nearest dep must not fall back to ancestor node_modules.
func TestMargo441P2_04_MissingExportsTargetDoesNotFallbackToAncestor(t *testing.T) {
	reg := NewStaticRegistry(nil)
	if err := reg.RegisterSource("/node_modules/app/index.mjs", []byte(`import "dep";`)); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterSource("/node_modules/app/node_modules/dep/package.json", []byte(`{"name":"dep","exports":"./missing.mjs"}`)); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("dep", map[string]string{
		"package.json": `{"name":"dep","main":"./index.js"}`,
		"index.js":     `module.exports = "ancestor";`,
	}); err != nil {
		t.Fatal(err)
	}

	m, err := ResolveUnified(reg, ResolveRequest{
		Referrer:  "/node_modules/app/index.mjs",
		Specifier: "dep",
		Mode:      ModeImport,
	})
	if err == nil || ResolveErrorCode(err) != CodeModuleNotFound {
		t.Fatalf("expected ERR_MODULE_NOT_FOUND without falling back to ancestor, got (%+v, %v)", m, err)
	}
}

// Covers #5 (8b0a31d7c838): trailing slash cannot bypass exact null exclusion via "./*" wildcard.
func TestMargo441P2_05_TrailingSlashCannotBypassNullExclusion(t *testing.T) {
	reg := NewStaticRegistry(nil)
	if err := reg.RegisterPackage("p", map[string]string{
		"package.json": `{"name":"p","type":"module","exports":{"./secret.js":null,"./*":"./*","./lib/":"./lib/"}}`,
		"secret.js":    `export const secret = "top-secret";`,
		"open.js":      `export const open = true;`,
		"lib/ok.js":    `export const ok = true;`,
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := ResolveUnified(reg, ResolveRequest{Specifier: "p/secret.js", Mode: ModeImport}); ResolveErrorCode(err) != CodePackagePathNotExported {
		t.Fatalf("p/secret.js err = %v", err)
	}
	for _, mode := range []ResolveMode{ModeImport, ModeRequire} {
		if m, err := ResolveUnified(reg, ResolveRequest{Specifier: "p/secret.js/", Mode: mode}); err == nil {
			t.Fatalf("SECURITY BYPASS (%s): p/secret.js/ resolved to %+v", mode, m)
		}
	}
	// Legitimate non-blocked exports and deprecated trailing-slash prefix with file suffix still work.
	if m, err := ResolveUnified(reg, ResolveRequest{Specifier: "p/open.js", Mode: ModeImport}); err != nil || m.VirtualPath != "/node_modules/p/open.js" {
		t.Fatalf("p/open.js = (%+v, %v)", m, err)
	}
	if m, err := ResolveUnified(reg, ResolveRequest{Specifier: "p/lib/ok.js", Mode: ModeImport}); err != nil || m.VirtualPath != "/node_modules/p/lib/ok.js" {
		t.Fatalf("p/lib/ok.js = (%+v, %v)", m, err)
	}
}

// Covers #6 (9edc208a0c6e): single-'*' pattern must capture >= 1 character (no empty match).
func TestMargo441P2_06_StarWildcardDisallowsEmptyMatch(t *testing.T) {
	reg := NewStaticRegistry(nil)
	if err := reg.RegisterPackage("pkg", map[string]string{
		"package.json": `{"name":"pkg","exports":{"./private*.js":"./public*.js","./*":null}}`,
		"public.js":    `module.exports = "should-not-match";`,
		"public1.js":   `module.exports = "matched-1";`,
	}); err != nil {
		t.Fatal(err)
	}

	if m, err := ResolveUnified(reg, ResolveRequest{Specifier: "pkg/private.js", Mode: ModeImport}); ResolveErrorCode(err) != CodePackagePathNotExported {
		t.Fatalf("empty '*' match should be blocked by './*': null, got (%+v, %v)", m, err)
	}
	if m, err := ResolveUnified(reg, ResolveRequest{Specifier: "pkg/private1.js", Mode: ModeImport}); err != nil || m.VirtualPath != "/node_modules/pkg/public1.js" {
		t.Fatalf("non-empty '*' match failed: (%+v, %v)", m, err)
	}
}

// Covers #7 (61f4dd5e1f78) & #8 (e89847ad6683): imports fallback validates non-relative targets; trailing null overrides prior invalid target error.
func TestMargo441P2_07_08_FallbackArrayValidationAndTrailingNull(t *testing.T) {
	reg := NewStaticRegistry(nil)
	if err := reg.RegisterPackage("imp-fb", map[string]string{
		"package.json": `{"name":"imp-fb","type":"module","imports":{"#util":["node:path","./util.js"]}}`,
		"main.js":      `import "#util";`,
		"util.js":      `export const u = 1;`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("null-last", map[string]string{
		"package.json": `{"name":"null-last","exports":["../outside.js",null]}`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("null-first", map[string]string{
		"package.json": `{"name":"null-first","exports":[null,"../outside.js"]}`,
	}); err != nil {
		t.Fatal(err)
	}

	// #7: invalid "node:path" inside imports fallback array skips to "./util.js".
	if m, err := ResolveUnified(reg, ResolveRequest{Referrer: "/node_modules/imp-fb/main.js", Specifier: "#util", Mode: ModeImport}); err != nil || m.VirtualPath != "/node_modules/imp-fb/util.js" {
		t.Fatalf("#7 imports fallback failed: (%+v, %v)", m, err)
	}
	// #8: ["../outside.js", null] -> ERR_PACKAGE_PATH_NOT_EXPORTED.
	if _, err := ResolveUnified(reg, ResolveRequest{Specifier: "null-last", Mode: ModeImport}); ResolveErrorCode(err) != CodePackagePathNotExported {
		t.Fatalf("#8 null-last err = %v (code=%q), want ERR_PACKAGE_PATH_NOT_EXPORTED", err, ResolveErrorCode(err))
	}
	// #8 reversed: [null, "../outside.js"] -> ERR_INVALID_PACKAGE_TARGET.
	if _, err := ResolveUnified(reg, ResolveRequest{Specifier: "null-first", Mode: ModeImport}); ResolveErrorCode(err) != CodeInvalidPackageTarget {
		t.Fatalf("#8 null-first err = %v (code=%q), want ERR_INVALID_PACKAGE_TARGET", err, ResolveErrorCode(err))
	}
}

// Covers #9 (3a67318e56b4): array-index condition keys rejected with ERR_INVALID_PACKAGE_CONFIG (including inside fallback arrays).
func TestMargo441P2_09_NumericConditionKeysRejected(t *testing.T) {
	reg := NewStaticRegistry(nil)
	if err := reg.RegisterPackage("num-cond", map[string]string{
		"package.json": `{"name":"num-cond","exports":{".":{"default":"./ok.js","0":"./other.js"}}}`,
		"ok.js":        `module.exports = 1;`,
		"other.js":     `module.exports = 2;`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("num-cond-fb", map[string]string{
		"package.json": `{"name":"num-cond-fb","exports":[{"default":"./ok.js","1":"./other.js"},"./ok.js"]}`,
		"ok.js":        `module.exports = 1;`,
	}); err != nil {
		t.Fatal(err)
	}

	for _, spec := range []string{"num-cond", "num-cond-fb"} {
		if m, err := ResolveUnified(reg, ResolveRequest{Specifier: spec, Mode: ModeImport}); ResolveErrorCode(err) != CodeInvalidPackageConfig || !errors.Is(err, ErrInvalidPackageConfig) {
			t.Fatalf("%s = (%+v, %v), want ERR_INVALID_PACKAGE_CONFIG", spec, m, err)
		}
	}
}

// Covers #10 (e8cc324be407): CJS .cjs precedes .json consistently across direct file, dir index, and relative/main probing.
func TestMargo441P2_10_CJSBeforeJSONProbingOrder(t *testing.T) {
	reg := NewStaticRegistry(nil)
	if err := reg.RegisterSource("/node_modules/tool.cjs", []byte(`module.exports = () => 42;`)); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterSource("/node_modules/tool.json", []byte(`{"version":1}`)); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("idxpkg", map[string]string{
		"index.cjs":    `module.exports = "cjs";`,
		"index.json":   `{"kind":"json"}`,
		"sub/mod.cjs":  `module.exports = "sub-cjs";`,
		"sub/mod.json": `{"kind":"sub-json"}`,
	}); err != nil {
		t.Fatal(err)
	}

	if m, err := ResolveUnified(reg, ResolveRequest{Specifier: "tool", Mode: ModeRequire}); err != nil || m.VirtualPath != "/node_modules/tool.cjs" {
		t.Fatalf("direct tool = (%+v, %v), want .cjs", m, err)
	}
	if m, err := ResolveUnified(reg, ResolveRequest{Specifier: "idxpkg", Mode: ModeRequire}); err != nil || m.VirtualPath != "/node_modules/idxpkg/index.cjs" {
		t.Fatalf("dir index idxpkg = (%+v, %v), want index.cjs", m, err)
	}
	if m, err := ResolveUnified(reg, ResolveRequest{Referrer: "/node_modules/idxpkg/index.cjs", Specifier: "./sub/mod", Mode: ModeRequire}); err != nil || m.VirtualPath != "/node_modules/idxpkg/sub/mod.cjs" {
		t.Fatalf("relative ./sub/mod = (%+v, %v), want .cjs", m, err)
	}
}

// Covers #11 (7029a2f8ebcf): require(".") inside a package must never probe sibling <pkgRoot>.js outside pkgRoot.
func TestMargo441P2_11_RequireDotNeverProbesOutsidePackageRoot(t *testing.T) {
	var probedOutside []string
	reg := NewStaticRegistry(SourceLoaderFunc(func(vp string) ([]byte, error) {
		if !strings.HasPrefix(vp, "/pkg/npm/a@1-abc/") {
			probedOutside = append(probedOutside, vp)
		}
		return nil, ErrModuleNotFound
	}))
	root, err := reg.RegisterVersionedPackage(PackageInstance{
		RegistryID: "npm", Name: "a", Version: "1", Integrity: "abc",
	}, map[string]string{
		"index.cjs": `module.exports = require(".");`,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Plant sibling file outside the locked package root.
	if err := reg.RegisterSource(root+".js", []byte(`module.exports = "ESCAPED";`)); err != nil {
		t.Fatal(err)
	}

	pkgCtx := &PackageContext{
		RootDependencies: map[string]string{"a": root},
		Packages: map[string]*PackageInstance{
			root: {Root: root, RegistryID: "npm", Name: "a", Version: "1"},
		},
	}
	m, err := ResolveUnified(reg, ResolveRequest{
		Referrer:       root + "/index.cjs",
		Specifier:      ".",
		Mode:           ModeRequire,
		PackageContext: pkgCtx,
	})
	if err != nil || m.VirtualPath != root+"/index.cjs" {
		t.Fatalf("require('.') inside locked pkg = (%+v, %v), want %q", m, err, root+"/index.cjs")
	}
	if len(probedOutside) > 0 {
		t.Fatalf("require('.') probed outside package root: %v", probedOutside)
	}
}

// Covers #12 (0dfb6c49ba01): CJS loads existing extensionless files before appending extensions (matching ESM).
func TestMargo441P2_12_CJSExtensionlessFileParity(t *testing.T) {
	reg := NewStaticRegistry(nil)
	if err := reg.RegisterPackage("tool-both", map[string]string{
		"package.json": `{"name":"tool-both","main":"./entry"}`,
		"entry":        `module.exports = 1;`,
		"entry.js":     `module.exports = 2;`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("tool-only", map[string]string{
		"package.json": `{"name":"tool-only","main":"./entry"}`,
		"entry":        `module.exports = 1;`,
	}); err != nil {
		t.Fatal(err)
	}

	mCJS, err := ResolveUnified(reg, ResolveRequest{Specifier: "tool-both", Mode: ModeRequire})
	mESM, err2 := ResolveUnified(reg, ResolveRequest{Specifier: "tool-both", Mode: ModeImport})
	if err != nil || err2 != nil || mCJS.VirtualPath != "/node_modules/tool-both/entry" || mCJS.VirtualPath != mESM.VirtualPath {
		t.Fatalf("tool-both parity mismatch: cjs=(%+v,%v) esm=(%+v,%v)", mCJS, err, mESM, err2)
	}
	mOnly, err := ResolveUnified(reg, ResolveRequest{Specifier: "tool-only", Mode: ModeRequire})
	if err != nil || mOnly.VirtualPath != "/node_modules/tool-only/entry" {
		t.Fatalf("tool-only CJS failed: (%+v, %v)", mOnly, err)
	}
}

// Covers #13 (b88ded2b4d05): dependency context keys with newlines/'=' never collide across distinct dependency maps.
func TestMargo441P2_13_CanonicalDepContextKeyNoDelimiterCollision(t *testing.T) {
	reg := NewStaticRegistry(nil)
	inst1 := PackageInstance{
		RegistryID: "npm", Name: "plug", Version: "1.0.0", Integrity: "sha512xyz",
		Dependencies: map[string]string{"a": "/pkg/x\nb=/pkg/y"},
	}
	inst2 := PackageInstance{
		RegistryID: "npm", Name: "plug", Version: "1.0.0", Integrity: "sha512xyz",
		Dependencies: map[string]string{"a": "/pkg/x", "b": "/pkg/y"},
	}

	r1, err := reg.RegisterVersionedPackage(inst1, map[string]string{"index.js": "module.exports = 1;"})
	if err != nil {
		t.Fatal(err)
	}
	r2, err := reg.RegisterVersionedPackage(inst2, map[string]string{"index.js": "module.exports = 2;"})
	if err != nil {
		t.Fatal(err)
	}
	if r1 == r2 {
		t.Fatalf("distinct dependency contexts collided on default root: %q", r1)
	}

	// Explicit root reuse across those two distinct dependency maps must be rejected.
	inst1.Root = "/pkg/custom/plug"
	inst2.Root = "/pkg/custom/plug"
	if _, err := reg.RegisterVersionedPackage(inst1, map[string]string{"index.js": "1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.RegisterVersionedPackage(inst2, map[string]string{"index.js": "2"}); err == nil {
		t.Fatal("expected explicit root conflict for distinct dependency maps with newline/'='")
	}
}

// Covers #14 (df6d1bc3110f): unlocked nested package.json "imports" targeting external bare dep checks nested node_modules first.
func TestMargo441P2_14_UnlockedNestedImportsChecksNearestNodeModules(t *testing.T) {
	reg := NewStaticRegistry(nil)
	if err := reg.RegisterSource("/node_modules/app/sub/package.json", []byte(`{"imports":{"#dep":"dep"}}`)); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterSource("/node_modules/app/sub/main.js", []byte(`require("#dep");`)); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterSource("/node_modules/app/sub/node_modules/dep/index.js", []byte(`module.exports = "v1-nested";`)); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterSource("/node_modules/app/node_modules/dep/index.js", []byte(`module.exports = "v2-outer";`)); err != nil {
		t.Fatal(err)
	}

	m, err := ResolveUnified(reg, ResolveRequest{
		Referrer:        "/node_modules/app/sub/main.js",
		ReferrerPkgRoot: "/node_modules/app",
		Specifier:       "#dep",
		Mode:            ModeRequire,
	})
	if err != nil || m.VirtualPath != "/node_modules/app/sub/node_modules/dep/index.js" {
		t.Fatalf("nested imports #dep = (%+v, %v), want nested v1", m, err)
	}
}

// Regression test (#548/#550): defer ErrModuleAccessDenied on extensionless
// probes in BOTH resolveDirectSingleFile and resolveCJSFileOrDir so protected
// directories with an explicitly allowed index.js still resolve, while denied
// directories without allowed entries still fail with ErrModuleAccessDenied AND
// genuine extensionless bare single-file packages still resolve cleanly.
func TestMargo441P2_15_BarePackageDoesNotProbeExtensionlessPackageDir(t *testing.T) {
	reg := NewStaticRegistry(SourceLoaderFunc(func(vp string) ([]byte, error) {
		switch vp {
		case "/node_modules/entry":
			return nil, ErrModuleAccessDenied
		case "/node_modules/entry/index.js":
			return []byte(`module.exports = "entry";`), nil
		case "/node_modules/blocked":
			return nil, ErrModuleAccessDenied
		case "/node_modules/plainbin":
			return []byte(`module.exports = "plainbin";`), nil
		case "/node_modules/pkg/protected":
			return nil, ErrModuleAccessDenied
		case "/node_modules/pkg/protected/index.js":
			return []byte(`module.exports = "protected-entry";`), nil
		case "/node_modules/pkg/blockedSub":
			return nil, ErrModuleAccessDenied
		default:
			return nil, ErrModuleNotFound
		}
	}))
	for _, mode := range []ResolveMode{ModeRequire, ModeImport} {
		m, err := ResolveUnified(reg, ResolveRequest{Specifier: "entry", Mode: mode})
		if err != nil || m.VirtualPath != "/node_modules/entry/index.js" {
			t.Fatalf("ResolveUnified(%s, entry) = (%+v, %v), want /node_modules/entry/index.js", mode, m, err)
		}
		if _, err := ResolveUnified(reg, ResolveRequest{Specifier: "blocked", Mode: mode}); !errors.Is(err, ErrModuleAccessDenied) {
			t.Fatalf("ResolveUnified(%s, blocked) err = %v, want ErrModuleAccessDenied", mode, err)
		}
		mp, err := ResolveUnified(reg, ResolveRequest{Specifier: "plainbin", Mode: mode})
		if err != nil || mp.VirtualPath != "/node_modules/plainbin" {
			t.Fatalf("ResolveUnified(%s, plainbin) = (%+v, %v), want /node_modules/plainbin", mode, mp, err)
		}
	}

	// Relative / subpath CJS probes through a protected directory with allowed index.js vs fully blocked dir.
	mSub, err := ResolveUnified(reg, ResolveRequest{
		Referrer:  "/node_modules/pkg/main.js",
		Specifier: "./protected",
		Mode:      ModeRequire,
	})
	if err != nil || mSub.VirtualPath != "/node_modules/pkg/protected/index.js" {
		t.Fatalf("require('./protected') = (%+v, %v), want /node_modules/pkg/protected/index.js", mSub, err)
	}
	if _, err := ResolveUnified(reg, ResolveRequest{
		Referrer:  "/node_modules/pkg/main.js",
		Specifier: "./blockedSub",
		Mode:      ModeRequire,
	}); !errors.Is(err, ErrModuleAccessDenied) {
		t.Fatalf("require('./blockedSub') err = %v, want ErrModuleAccessDenied", err)
	}
}
