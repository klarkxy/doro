package modules

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestUnified_ConditionDeclarationOrder(t *testing.T) {
	reg := NewStaticRegistry(nil)
	// Same two active conditions ("node" and "require") declared in opposite orders.
	// Node.js MUST select whichever active condition appears FIRST in package.json.
	if err := reg.RegisterPackage("order-node-first", map[string]string{
		"package.json": `{
			"name": "order-node-first",
			"exports": {
				".": {
					"node": "./from-node.js",
					"require": "./from-require.js",
					"default": "./from-default.js"
				}
			}
		}`,
		"from-node.js":    `exports.pick = "node";`,
		"from-require.js": `exports.pick = "require";`,
		"from-default.js": `exports.pick = "default";`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("order-require-first", map[string]string{
		"package.json": `{
			"name": "order-require-first",
			"exports": {
				".": {
					"require": "./from-require.js",
					"node": "./from-node.js",
					"default": "./from-default.js"
				}
			}
		}`,
		"from-node.js":    `exports.pick = "node";`,
		"from-require.js": `exports.pick = "require";`,
		"from-default.js": `exports.pick = "default";`,
	}); err != nil {
		t.Fatal(err)
	}
	// Duplicate key: first position retained, last value wins (matches V8 JSON.parse).
	if err := reg.RegisterPackage("dup-key", map[string]string{
		"package.json": `{
			"name": "dup-key",
			"exports": {
				".": {
					"node": "./first.js",
					"require": "./req.js",
					"node": "./second.js"
				}
			}
		}`,
		"first.js":  `exports.v = 1;`,
		"second.js": `exports.v = 2;`,
		"req.js":    `exports.v = 3;`,
	}); err != nil {
		t.Fatal(err)
	}

	// Repeat 50 times to ensure zero map-iteration nondeterminism.
	for i := 0; i < 50; i++ {
		m1, err := ResolveUnified(reg, ResolveRequest{Specifier: "order-node-first", Mode: ModeRequire})
		if err != nil || m1.VirtualPath != "/node_modules/order-node-first/from-node.js" {
			t.Fatalf("iter %d order-node-first = (%+v, %v), want from-node.js", i, m1, err)
		}
		m2, err := ResolveUnified(reg, ResolveRequest{Specifier: "order-require-first", Mode: ModeRequire})
		if err != nil || m2.VirtualPath != "/node_modules/order-require-first/from-require.js" {
			t.Fatalf("iter %d order-require-first = (%+v, %v), want from-require.js", i, m2, err)
		}
		m3, err := ResolveUnified(reg, ResolveRequest{Specifier: "dup-key", Mode: ModeRequire})
		if err != nil || m3.VirtualPath != "/node_modules/dup-key/second.js" {
			t.Fatalf("iter %d dup-key = (%+v, %v), want second.js", i, m3, err)
		}
	}
}

func TestUnified_RealWorldPackagePatterns(t *testing.T) {
	reg := NewStaticRegistry(nil)

	// 1. zod@3.25.76 pattern: no "default", explicit "@zod/source"/"types"/"import"/"require", wildcard "./v4/locales/*".
	if err := reg.RegisterPackage("zod", map[string]string{
		"package.json": `{
			"name": "zod",
			"version": "3.25.76",
			"type": "module",
			"exports": {
				".": {
					"@zod/source": "./src/index.ts",
					"types": "./index.d.ts",
					"import": "./index.js",
					"require": "./index.cjs"
				},
				"./v4/locales/*": {
					"types": "./v4/locales/*.d.ts",
					"import": "./v4/locales/*.js",
					"require": "./v4/locales/*.cjs"
				}
			}
		}`,
		"index.js":           `export const z = "esm";`,
		"index.cjs":          `exports.z = "cjs";`,
		"v4/locales/en.js":   `export default { locale: "en-esm" };`,
		"v4/locales/en.cjs":  `module.exports = { locale: "en-cjs" };`,
		"internal/secret.js": `export const hidden = true;`,
	}); err != nil {
		t.Fatal(err)
	}

	// 2. micromark@4.0.3 pattern: {"development": "./dev/...", "default": "./..."}.
	if err := reg.RegisterPackage("micromark", map[string]string{
		"package.json": `{
			"name": "micromark",
			"version": "4.0.3",
			"type": "module",
			"exports": {
				"development": "./dev/index.js",
				"default": "./index.js"
			}
		}`,
		"dev/index.js": `export const mode = "dev";`,
		"index.js":     `export const mode = "prod";`,
	}); err != nil {
		t.Fatal(err)
	}

	// 3. vfile@6.0.3 pattern: package.json "imports" (#minpath/#minproc/#minurl relative + bare built-in + wildcard + null block).
	if err := reg.RegisterPackage("vfile", map[string]string{
		"package.json": `{
			"name": "vfile",
			"version": "6.0.3",
			"type": "module",
			"exports": "./index.js",
			"imports": {
				"#minpath": {
					"node": "./lib/minpath.js",
					"default": "./lib/minpath.browser.js"
				},
				"#barepath": {
					"node": "path",
					"default": "./lib/minpath.browser.js"
				},
				"#bareproc": {
					"node": "process",
					"default": "./lib/minproc.browser.js"
				},
				"#bareurl": {
					"node": "url",
					"default": "./lib/minurl.browser.js"
				},
				"#schemebad": "node:path",
				"#internal/*": "./lib/internal/*.js",
				"#blocked": null
			}
		}`,
		"index.js":               `import path from "#minpath"; export { path };`,
		"lib/minpath.js":         `export { default } from "node:path";`,
		"lib/minpath.browser.js": `export default {};`,
		"lib/minproc.browser.js": `export default {};`,
		"lib/minurl.browser.js":  `export default {};`,
		"lib/internal/util.js":   `export const ok = true;`,
	}); err != nil {
		t.Fatal(err)
	}

	// 4. yaml@2.9.1 pattern: "type": "commonjs", "node" -> CJS, "default" -> ESM browser.
	if err := reg.RegisterPackage("yaml", map[string]string{
		"package.json": `{
			"name": "yaml",
			"version": "2.9.1",
			"type": "commonjs",
			"browser": "./browser/index.js",
			"module": "./browser/index.js",
			"exports": {
				".": {
					"types": "./dist/index.d.ts",
					"node": "./dist/index.js",
					"default": "./browser/index.js"
				}
			}
		}`,
		"dist/index.js":        `exports.parse = () => {};`,
		"browser/package.json": `{"type":"module"}`,
		"browser/index.js":     `export const parse = () => {};`,
	}); err != nil {
		t.Fatal(err)
	}

	// 5. diff@10.0.1 pattern: wildcard "./lib/*.js" + deprecated trailing-slash "./lib/" + longer-prefix precedence.
	if err := reg.RegisterPackage("diff", map[string]string{
		"package.json": `{
			"name": "diff",
			"version": "10.0.1",
			"type": "module",
			"exports": {
				".": {
					"import": "./libesm/index.js",
					"require": "./libcjs/index.js"
				},
				"./lib/special/*": "./lib/special-override/*.js",
				"./lib/*.js": "./lib/*.js",
				"./lib/": "./lib/"
			}
		}`,
		"libesm/index.js":              `export const createPatch = () => {};`,
		"libcjs/package.json":          `{"type":"commonjs"}`,
		"libcjs/index.js":              `exports.createPatch = () => {};`,
		"lib/patch/create.js":          `export const p = 1;`,
		"lib/patch/create.cjs":         `exports.p = 2;`,
		"lib/special-override/fast.js": `export const fast = true;`,
	}); err != nil {
		t.Fatal(err)
	}

	// 6. globby@14.1.0 + fast-glob (ESM -> CJS main without exports, CJS extensionless & dir probing).
	if err := reg.RegisterPackage("globby", map[string]string{
		"package.json": `{"name":"globby","version":"14.1.0","type":"module","exports":"./index.js"}`,
		"index.js":     `import fastGlob from "fast-glob"; export default fastGlob;`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("fast-glob", map[string]string{
		"package.json":          `{"name":"fast-glob","version":"3.3.3","main":"out/index.js","browser":"./ignored-browser.js","module":"./ignored-esm.js"}`,
		"out/index.js":          `const t = require("./managers/tasks"); const u = require("./utils"); module.exports = { t, u };`,
		"out/managers/tasks.js": `exports.generate = () => [];`,
		"out/utils/index.js":    `exports.path = require("path");`,
	}); err != nil {
		t.Fatal(err)
	}

	// --- Assertions ---
	// zod: ESM vs CJS + wildcard + unexported rejection
	m, err := ResolveUnified(reg, ResolveRequest{Specifier: "zod", Mode: ModeImport})
	if err != nil || m.VirtualPath != "/node_modules/zod/index.js" || m.Format != FormatESM || m.PackageVersion != "3.25.76" {
		t.Fatalf("zod ESM = (%+v, %v)", m, err)
	}
	m, err = ResolveUnified(reg, ResolveRequest{Specifier: "zod", Mode: ModeRequire})
	if err != nil || m.VirtualPath != "/node_modules/zod/index.cjs" || m.Format != FormatCJS {
		t.Fatalf("zod CJS = (%+v, %v)", m, err)
	}
	m, err = ResolveUnified(reg, ResolveRequest{Specifier: "zod/v4/locales/en", Mode: ModeImport})
	if err != nil || m.VirtualPath != "/node_modules/zod/v4/locales/en.js" || m.Format != FormatESM {
		t.Fatalf("zod wildcard ESM = (%+v, %v)", m, err)
	}
	m, err = ResolveUnified(reg, ResolveRequest{Specifier: "zod/v4/locales/en", Mode: ModeRequire})
	if err != nil || m.VirtualPath != "/node_modules/zod/v4/locales/en.cjs" || m.Format != FormatCJS {
		t.Fatalf("zod wildcard CJS = (%+v, %v)", m, err)
	}
	if _, err := ResolveUnified(reg, ResolveRequest{Referrer: "/app/main.mjs", Specifier: "zod/internal/secret.js", Mode: ModeImport}); ResolveErrorCode(err) != CodePackagePathNotExported || !errors.Is(err, ErrSubpathNotExported) {
		t.Fatalf("zod unexported err = %v (code=%q), want ERR_PACKAGE_PATH_NOT_EXPORTED", err, ResolveErrorCode(err))
	} else if !strings.Contains(err.Error(), "/app/main.mjs") || !strings.Contains(err.Error(), "zod/internal/secret.js") {
		t.Fatalf("error should mention referrer and specifier: %v", err)
	}

	// micromark: production excludes "development"; explicit conditions include it.
	m, err = ResolveUnified(reg, ResolveRequest{Specifier: "micromark", Mode: ModeImport})
	if err != nil || m.VirtualPath != "/node_modules/micromark/index.js" {
		t.Fatalf("micromark prod = (%+v, %v)", m, err)
	}
	m, err = ResolveUnified(reg, ResolveRequest{
		Specifier:  "micromark",
		Mode:       ModeImport,
		Conditions: []string{"node", "import", "development", "default"},
	})
	if err != nil || m.VirtualPath != "/node_modules/micromark/dev/index.js" {
		t.Fatalf("micromark dev = (%+v, %v)", m, err)
	}

	// vfile: #imports -> relative ./lib/minpath.js, bare built-ins path/process/url, wildcard, browser fallback, scheme rejection, and blocked
	vfileRef := "/node_modules/vfile/index.js"
	m, err = ResolveUnified(reg, ResolveRequest{Referrer: vfileRef, Specifier: "#minpath", Mode: ModeImport})
	if err != nil || m.VirtualPath != "/node_modules/vfile/lib/minpath.js" || m.Format != FormatESM {
		t.Fatalf("vfile #minpath = (%+v, %v)", m, err)
	}
	for spec, wantBuiltin := range map[string]string{
		"#barepath": "path",
		"#bareproc": "process",
		"#bareurl":  "url",
	} {
		m, err = ResolveUnified(reg, ResolveRequest{Referrer: vfileRef, Specifier: spec, Mode: ModeImport})
		if err != nil || m.Format != FormatBuiltin || m.BuiltinName != wantBuiltin || m.CanonicalURL != "node:"+wantBuiltin {
			t.Fatalf("vfile %s = (%+v, %v), want builtin %s", spec, m, err, wantBuiltin)
		}
	}
	if _, err := ResolveUnified(reg, ResolveRequest{Referrer: vfileRef, Specifier: "#schemebad", Mode: ModeImport}); ResolveErrorCode(err) != CodeInvalidPackageTarget {
		t.Fatalf("vfile #schemebad err = %v (code=%q), want ERR_INVALID_PACKAGE_TARGET", err, ResolveErrorCode(err))
	}
	m, err = ResolveUnified(reg, ResolveRequest{Referrer: vfileRef, Specifier: "#minpath", Mode: ModeImport, Conditions: []string{"default"}})
	if err != nil || m.VirtualPath != "/node_modules/vfile/lib/minpath.browser.js" {
		t.Fatalf("vfile #minpath default-only = (%+v, %v)", m, err)
	}
	m, err = ResolveUnified(reg, ResolveRequest{Referrer: vfileRef, Specifier: "#internal/util", Mode: ModeImport})
	if err != nil || m.VirtualPath != "/node_modules/vfile/lib/internal/util.js" || m.Format != FormatESM {
		t.Fatalf("vfile #internal/util = (%+v, %v)", m, err)
	}
	for _, badImp := range []string{"#blocked", "#missing"} {
		if _, err := ResolveUnified(reg, ResolveRequest{Referrer: vfileRef, Specifier: badImp, Mode: ModeImport}); ResolveErrorCode(err) != CodePackageImportNotDefined || !errors.Is(err, ErrPackageImportNotDefined) {
			t.Fatalf("vfile %s err = %v (code=%q), want ERR_PACKAGE_IMPORT_NOT_DEFINED", badImp, err, ResolveErrorCode(err))
		}
	}
	for _, invalidImp := range []string{"#", "#/bad"} {
		if _, err := ResolveUnified(reg, ResolveRequest{Referrer: vfileRef, Specifier: invalidImp, Mode: ModeImport}); ResolveErrorCode(err) != CodeInvalidModuleSpecifier {
			t.Fatalf("vfile %s err = %v (code=%q), want ERR_INVALID_MODULE_SPECIFIER", invalidImp, err, ResolveErrorCode(err))
		}
	}

	// yaml: node -> CJS for both ESM & CJS; browser/module ignored.
	for _, mode := range []ResolveMode{ModeImport, ModeRequire} {
		m, err = ResolveUnified(reg, ResolveRequest{Specifier: "yaml", Mode: mode})
		if err != nil || m.VirtualPath != "/node_modules/yaml/dist/index.js" || m.Format != FormatCJS {
			t.Fatalf("yaml (%s) = (%+v, %v), want dist/index.js (commonjs)", mode, m, err)
		}
	}

	// diff: nested package.json "type":"commonjs" override + wildcard + trailing slash + PATTERN_KEY_COMPARE.
	m, err = ResolveUnified(reg, ResolveRequest{Specifier: "diff", Mode: ModeImport})
	if err != nil || m.VirtualPath != "/node_modules/diff/libesm/index.js" || m.Format != FormatESM {
		t.Fatalf("diff ESM = (%+v, %v)", m, err)
	}
	m, err = ResolveUnified(reg, ResolveRequest{Specifier: "diff", Mode: ModeRequire})
	if err != nil || m.VirtualPath != "/node_modules/diff/libcjs/index.js" || m.Format != FormatCJS {
		t.Fatalf("diff CJS = (%+v, %v), want libcjs/index.js (commonjs via nested package.json)", m, err)
	}
	m, err = ResolveUnified(reg, ResolveRequest{Specifier: "diff/lib/patch/create.js", Mode: ModeImport})
	if err != nil || m.VirtualPath != "/node_modules/diff/lib/patch/create.js" || m.Format != FormatESM {
		t.Fatalf("diff wildcard .js = (%+v, %v)", m, err)
	}
	m, err = ResolveUnified(reg, ResolveRequest{Specifier: "diff/lib/patch/create.cjs", Mode: ModeImport})
	if err != nil || m.VirtualPath != "/node_modules/diff/lib/patch/create.cjs" || m.Format != FormatCJS {
		t.Fatalf("diff trailing-slash .cjs = (%+v, %v)", m, err)
	}
	m, err = ResolveUnified(reg, ResolveRequest{Specifier: "diff/lib/special/fast", Mode: ModeImport})
	if err != nil || m.VirtualPath != "/node_modules/diff/lib/special-override/fast.js" {
		t.Fatalf("diff PATTERN_KEY_COMPARE longer prefix = (%+v, %v)", m, err)
	}

	// globby -> fast-glob (ESM LEGACY_MAIN_RESOLVE) -> CJS extensionless & directory index.
	m, err = ResolveUnified(reg, ResolveRequest{Referrer: "/node_modules/globby/index.js", Specifier: "fast-glob", Mode: ModeImport})
	if err != nil || m.VirtualPath != "/node_modules/fast-glob/out/index.js" || m.Format != FormatCJS {
		t.Fatalf("globby->fast-glob = (%+v, %v)", m, err)
	}
	m, err = ResolveUnified(reg, ResolveRequest{Referrer: "/node_modules/fast-glob/out/index.js", Specifier: "./managers/tasks", Mode: ModeRequire})
	if err != nil || m.VirtualPath != "/node_modules/fast-glob/out/managers/tasks.js" {
		t.Fatalf("fast-glob CJS extensionless = (%+v, %v)", m, err)
	}
	m, err = ResolveUnified(reg, ResolveRequest{Referrer: "/node_modules/fast-glob/out/index.js", Specifier: "./utils", Mode: ModeRequire})
	if err != nil || m.VirtualPath != "/node_modules/fast-glob/out/utils/index.js" {
		t.Fatalf("fast-glob CJS dir index = (%+v, %v)", m, err)
	}
}

func TestUnified_SelfRefNullBlockingFallbacksAndESMExactPaths(t *testing.T) {
	reg := NewStaticRegistry(nil)

	if err := reg.RegisterPackage("self-pkg", map[string]string{
		"package.json": `{
			"name": "self-pkg",
			"type": "module",
			"exports": {
				".": "./src/main.js",
				"./util": "./src/util.js",
				"./internal/*": null,
				"./*": "./src/*.js",
				"./fallback": ["invalid-no-dot", {"browser": "./browser.js"}, "./src/fallback.js"]
			}
		}`,
		"src/main.js":         `import { u } from "self-pkg/util"; export { u };`,
		"src/util.js":         `export const u = 1;`,
		"src/internal/sec.js": `export const s = 2;`,
		"src/open.js":         `export const o = 3;`,
		"src/fallback.js":     `export const fb = true;`,
		"src/dir/index.js":    `export const dir = true;`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("no-exports-self", map[string]string{
		"package.json": `{"name":"no-exports-self","main":"./index.js"}`,
		"index.js":     `exports.x = 1;`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("mixed-exp", map[string]string{
		"package.json": `{"name":"mixed-exp","exports":{".":"./a.js","default":"./b.js"}}`,
		"a.js":         `exports.a = 1;`,
	}); err != nil {
		t.Fatal(err)
	}

	// Self-referencing inside self-pkg resolves via its own exports.
	m, err := ResolveUnified(reg, ResolveRequest{Referrer: "/node_modules/self-pkg/src/main.js", Specifier: "self-pkg/util", Mode: ModeImport})
	if err != nil || m.VirtualPath != "/node_modules/self-pkg/src/util.js" {
		t.Fatalf("self-ref = (%+v, %v)", m, err)
	}
	// Canonical identity matches across equivalent references.
	mRel, err := ResolveUnified(reg, ResolveRequest{Referrer: "/node_modules/self-pkg/src/main.js", Specifier: "./util.js", Mode: ModeImport})
	if err != nil || mRel.CanonicalURL != m.CanonicalURL || mRel.VirtualPath != m.VirtualPath {
		t.Fatalf("canonical identity mismatch: self-ref=%q vs rel=%q", m.CanonicalURL, mRel.CanonicalURL)
	}

	// Null wildcard exclusion blocks "./internal/sec" even though "./*" exists.
	if _, err := ResolveUnified(reg, ResolveRequest{Specifier: "self-pkg/internal/sec", Mode: ModeImport}); ResolveErrorCode(err) != CodePackagePathNotExported {
		t.Fatalf("null wildcard block err = %v (code=%q), want ERR_PACKAGE_PATH_NOT_EXPORTED", err, ResolveErrorCode(err))
	}
	// Non-excluded wildcard matches "./open".
	m, err = ResolveUnified(reg, ResolveRequest{Specifier: "self-pkg/open", Mode: ModeImport})
	if err != nil || m.VirtualPath != "/node_modules/self-pkg/src/open.js" {
		t.Fatalf("wildcard open = (%+v, %v)", m, err)
	}

	// Fallback array skips invalid target and unmatched condition, picks ./src/fallback.js.
	m, err = ResolveUnified(reg, ResolveRequest{Specifier: "self-pkg/fallback", Mode: ModeImport})
	if err != nil || m.VirtualPath != "/node_modules/self-pkg/src/fallback.js" {
		t.Fatalf("fallback array = (%+v, %v)", m, err)
	}

	// Mixed subpath & condition keys in exports -> ERR_INVALID_PACKAGE_CONFIG.
	if _, err := ResolveUnified(reg, ResolveRequest{Specifier: "mixed-exp", Mode: ModeImport}); ResolveErrorCode(err) != CodeInvalidPackageConfig || !errors.Is(err, ErrInvalidPackageConfig) {
		t.Fatalf("mixed exports err = %v (code=%q), want ERR_INVALID_PACKAGE_CONFIG", err, ResolveErrorCode(err))
	}

	// ESM exact path rules: missing extension -> ERR_MODULE_NOT_FOUND; directory -> ERR_UNSUPPORTED_DIR_IMPORT.
	if _, err := ResolveUnified(reg, ResolveRequest{Referrer: "/node_modules/self-pkg/src/main.js", Specifier: "./util", Mode: ModeImport}); ResolveErrorCode(err) != CodeModuleNotFound {
		t.Fatalf("ESM extensionless err = %v (code=%q), want ERR_MODULE_NOT_FOUND", err, ResolveErrorCode(err))
	}
	for _, dirSpec := range []string{"./dir", "./dir/"} {
		if _, err := ResolveUnified(reg, ResolveRequest{Referrer: "/node_modules/self-pkg/src/main.js", Specifier: dirSpec, Mode: ModeImport}); ResolveErrorCode(err) != CodeUnsupportedDirImport || !errors.Is(err, ErrUnsupportedDirImport) {
			t.Fatalf("ESM dir import %q err = %v (code=%q), want ERR_UNSUPPORTED_DIR_IMPORT", dirSpec, err, ResolveErrorCode(err))
		}
	}
	// CJS resolves both extensionless and directory index cleanly.
	if m, err := ResolveUnified(reg, ResolveRequest{Referrer: "/node_modules/self-pkg/src/main.js", Specifier: "./dir", Mode: ModeRequire}); err != nil || m.VirtualPath != "/node_modules/self-pkg/src/dir/index.js" {
		t.Fatalf("CJS dir import = (%+v, %v)", m, err)
	}
}

func TestUnified_MultiVersionPackageContextAndBuiltins(t *testing.T) {
	reg := NewStaticRegistry(nil)

	// Register a native "fs" module to verify builtin attaches registered Native while keeping canonical "node:fs".
	if err := reg.RegisterNative("fs", map[string]any{"tag": "host-fs"}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterNative("session", map[string]any{"tag": "host-session"}); err != nil {
		t.Fatal(err)
	}

	rootA, err := reg.RegisterVersionedPackage(PackageInstance{
		RegistryID: "npm", Name: "pkg-a", Version: "1.0.0", Integrity: "sha512aaa",
	}, map[string]string{
		"package.json": `{"name":"pkg-a","version":"1.0.0","type":"module","exports":"./index.js"}`,
		"index.js":     `import s from "@acme/shared"; export default s;`,
	})
	if err != nil {
		t.Fatal(err)
	}
	rootB, err := reg.RegisterVersionedPackage(PackageInstance{
		RegistryID: "npm", Name: "pkg-b", Version: "1.0.0", Integrity: "sha512bbb",
	}, map[string]string{
		"package.json": `{"name":"pkg-b","version":"1.0.0","type":"module","exports":"./index.js"}`,
		"index.js":     `import s from "@acme/shared"; export default s;`,
	})
	if err != nil {
		t.Fatal(err)
	}
	rootShared1, err := reg.RegisterVersionedPackage(PackageInstance{
		RegistryID: "npm", Name: "@acme/shared", Version: "1.0.0", Integrity: "sha512v1",
	}, map[string]string{
		"package.json": `{"name":"@acme/shared","version":"1.0.0","exports":{".":{"import":"./esm.mjs","require":"./cjs.cjs"}}}`,
		"esm.mjs":      `export default "v1-esm";`,
		"cjs.cjs":      `module.exports = "v1-cjs";`,
	})
	if err != nil {
		t.Fatal(err)
	}
	rootShared2, err := reg.RegisterVersionedPackage(PackageInstance{
		RegistryID: "npm", Name: "@acme/shared", Version: "2.0.0", Integrity: "sha512v2",
	}, map[string]string{
		"package.json": `{"name":"@acme/shared","version":"2.0.0","exports":{".":{"import":"./esm.mjs","require":"./cjs.cjs"}}}`,
		"esm.mjs":      `export default "v2-esm";`,
		"cjs.cjs":      `module.exports = "v2-cjs";`,
	})
	if err != nil {
		t.Fatal(err)
	}

	pkgCtx := &PackageContext{
		RootDependencies: map[string]string{
			"pkg-a": rootA,
			"pkg-b": rootB,
		},
		Packages: map[string]*PackageInstance{
			rootA: {
				Root: rootA, RegistryID: "npm", Name: "pkg-a", Version: "1.0.0",
				Dependencies: map[string]string{"@acme/shared": rootShared1},
			},
			rootB: {
				Root: rootB, RegistryID: "npm", Name: "pkg-b", Version: "1.0.0",
				Dependencies: map[string]string{"@acme/shared": rootShared2},
			},
			rootShared1: {Root: rootShared1, RegistryID: "npm", Name: "@acme/shared", Version: "1.0.0"},
			rootShared2: {Root: rootShared2, RegistryID: "npm", Name: "@acme/shared", Version: "2.0.0"},
		},
	}

	// Root imports pkg-a and pkg-b.
	mA, err := ResolveUnified(reg, ResolveRequest{Specifier: "pkg-a", Mode: ModeImport, PackageContext: pkgCtx})
	if err != nil || mA.PackageRoot != rootA || mA.CanonicalURL != CanonicalVirtualURL(rootA+"/index.js") {
		t.Fatalf("pkg-a = (%+v, %v)", mA, err)
	}
	mB, err := ResolveUnified(reg, ResolveRequest{Specifier: "pkg-b", Mode: ModeImport, PackageContext: pkgCtx})
	if err != nil || mB.PackageRoot != rootB {
		t.Fatalf("pkg-b = (%+v, %v)", mB, err)
	}

	// pkg-a -> @acme/shared@1.0.0; pkg-b -> @acme/shared@2.0.0 (coexisting, distinct canonical URLs).
	// Also test passing CanonicalURL as Referrer!
	mS1, err := ResolveUnified(reg, ResolveRequest{Referrer: mA.CanonicalURL, Specifier: "@acme/shared", Mode: ModeImport, PackageContext: pkgCtx})
	if err != nil || mS1.PackageVersion != "1.0.0" || mS1.VirtualPath != rootShared1+"/esm.mjs" {
		t.Fatalf("pkg-a -> @acme/shared = (%+v, %v)", mS1, err)
	}
	mS2, err := ResolveUnified(reg, ResolveRequest{Referrer: mB.CanonicalURL, Specifier: "@acme/shared", Mode: ModeImport, PackageContext: pkgCtx})
	if err != nil || mS2.PackageVersion != "2.0.0" || mS2.VirtualPath != rootShared2+"/esm.mjs" {
		t.Fatalf("pkg-b -> @acme/shared = (%+v, %v)", mS2, err)
	}
	if mS1.CanonicalURL == mS2.CanonicalURL {
		t.Fatalf("multi-version packages collided on CanonicalURL: %q", mS1.CanonicalURL)
	}

	// Phantom dependency isolation: pkg-a does NOT declare pkg-b -> ERR_MODULE_NOT_FOUND.
	if _, err := ResolveUnified(reg, ResolveRequest{Referrer: mA.CanonicalURL, Specifier: "pkg-b", Mode: ModeImport, PackageContext: pkgCtx}); ResolveErrorCode(err) != CodeModuleNotFound {
		t.Fatalf("phantom dependency err = %v (code=%q), want ERR_MODULE_NOT_FOUND", err, ResolveErrorCode(err))
	}

	// Built-in normalization: "node:fs" and bare "fs" share canonical "node:fs" + BuiltinName "fs" + Native hook.
	mFSNode, err := ResolveUnified(reg, ResolveRequest{Specifier: "node:fs", Mode: ModeImport})
	mFSBare, err2 := ResolveUnified(reg, ResolveRequest{Specifier: "fs", Mode: ModeRequire})
	if err != nil || err2 != nil || mFSNode.CanonicalURL != "node:fs" || mFSBare.CanonicalURL != "node:fs" ||
		mFSNode.Format != FormatBuiltin || mFSBare.Format != FormatBuiltin ||
		mFSNode.BuiltinName != "fs" || mFSBare.BuiltinName != "fs" ||
		mFSNode.Native == nil || mFSBare.Native == nil {
		t.Fatalf("builtin fs mismatch: node=%+v (%v) bare=%+v (%v)", mFSNode, err, mFSBare, err2)
	}
	// node:-only built-in "node:test" matches with scheme, NOT bare "test".
	if mTest, err := ResolveUnified(reg, ResolveRequest{Specifier: "node:test", Mode: ModeImport}); err != nil || mTest.BuiltinName != "test" {
		t.Fatalf("node:test = (%+v, %v)", mTest, err)
	}
	if _, err := ResolveUnified(reg, ResolveRequest{Specifier: "test", Mode: ModeImport}); ResolveErrorCode(err) != CodeModuleNotFound {
		t.Fatalf("bare test err = %v, want ERR_MODULE_NOT_FOUND", err)
	}
	// Non-builtin host native module ("session") resolves as FormatNative.
	if mSess, err := ResolveUnified(reg, ResolveRequest{Specifier: "session", Mode: ModeImport}); err != nil || mSess.Format != FormatNative || mSess.CanonicalURL != "native:session" {
		t.Fatalf("native session = (%+v, %v)", mSess, err)
	}
	// Unknown node: builtin fails closed.
	if _, err := ResolveUnified(reg, ResolveRequest{Specifier: "node:does_not_exist", Mode: ModeImport}); ResolveErrorCode(err) != CodeModuleNotFound {
		t.Fatalf("unknown node: builtin err = %v, want ERR_MODULE_NOT_FOUND", err)
	}
}

func TestUnified_SecurityTraversalRejectionAndZeroProbing(t *testing.T) {
	var loaderCalls atomic.Int64
	reg := NewStaticRegistry(SourceLoaderFunc(func(virtualPath string) ([]byte, error) {
		loaderCalls.Add(1)
		return nil, ErrModuleNotFound
	}))

	// Malicious exports targets attempting escapes or node_modules traversal.
	if err := reg.RegisterPackage("evil-exp", map[string]string{
		"package.json": `{
			"name": "evil-exp",
			"exports": {
				"./escape": "./../secret.js",
				"./encoded": "./a%2fb.js",
				"./nm": "./sub/node_modules/x/index.js",
				"./nodot": "src/index.js",
				"./native": "./addon.node"
			}
		}`,
		"addon.node": "binary",
	}); err != nil {
		t.Fatal(err)
	}

	// Forbidden specifiers must fail BEFORE ever touching the SourceLoader.
	forbidden := []string{
		"",
		"   ",
		"/etc/passwd",
		`C:\Windows\win.ini`,
		"C:/Windows/win.ini",
		`\\server\share\a.js`,
		"//server/share/a.js",
		"file:///etc/passwd",
		"https://evil.example/pkg.js",
		"NODE:fs",
		"mod\x00evil",
		"../../outside.js",
		"pkg/../other",
	}
	for _, spec := range forbidden {
		if _, err := ResolveUnified(reg, ResolveRequest{Referrer: "/app/index.mjs", Specifier: spec, Mode: ModeImport}); ResolveErrorCode(err) != CodeInvalidModuleSpecifier || !errors.Is(err, ErrInvalidSpecifier) {
			t.Errorf("forbidden %q err = %v (code=%q), want ERR_INVALID_MODULE_SPECIFIER", spec, err, ResolveErrorCode(err))
		}
	}
	if calls := loaderCalls.Load(); calls != 0 {
		t.Fatalf("forbidden specifiers invoked SourceLoader %d times, want 0", calls)
	}

	// Malicious exports targets fail with ERR_INVALID_PACKAGE_TARGET / ERR_UNSUPPORTED_FORMAT.
	for _, sub := range []string{"evil-exp/escape", "evil-exp/encoded", "evil-exp/nm", "evil-exp/nodot"} {
		if _, err := ResolveUnified(reg, ResolveRequest{Specifier: sub, Mode: ModeImport}); ResolveErrorCode(err) != CodeInvalidPackageTarget || !errors.Is(err, ErrInvalidSpecifier) {
			t.Errorf("malicious export %q err = %v (code=%q), want ERR_INVALID_PACKAGE_TARGET", sub, err, ResolveErrorCode(err))
		}
	}
	if _, err := ResolveUnified(reg, ResolveRequest{Specifier: "evil-exp/native", Mode: ModeImport}); ResolveErrorCode(err) != CodeUnsupportedFormat || !errors.Is(err, ErrUnsupportedFormat) {
		t.Errorf(".node addon err = %v (code=%q), want ERR_UNSUPPORTED_FORMAT", err, ResolveErrorCode(err))
	}

	// FormatMultiVersionPackageRoot rejects traversal / bad names.
	for _, tc := range [][4]string{
		{"../evil", "foo", "1.0.0", "abc"},
		{"npm", "../foo", "1.0.0", "abc"},
		{"npm", "foo", "1.0.0/../../x", "abc"},
		{"npm", "foo", "1.0.0", ""},
	} {
		if _, err := FormatMultiVersionPackageRoot(tc[0], tc[1], tc[2], tc[3]); err == nil {
			t.Errorf("FormatMultiVersionPackageRoot(%q) expected error, got nil", tc)
		}
	}
}

func TestUnified_DifferentialParityWithNode(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not found in PATH; skipping live Node.js differential check")
	}

	// Build identical virtual + temp-disk package fixtures and compare ResolveUnified
	// line-for-line against real Node.js ESM (import.meta.resolve) and CJS (require.resolve).
	fixtures := map[string]map[string]string{
		"order-node": {
			"package.json": `{"name":"order-node","exports":{".":{"node":"./n.cjs","require":"./r.cjs","default":"./d.cjs"}}}`,
			"n.cjs":        `module.exports = "n";`,
			"r.cjs":        `module.exports = "r";`,
			"d.cjs":        `module.exports = "d";`,
		},
		"order-req": {
			"package.json": `{"name":"order-req","exports":{".":{"require":"./r.cjs","node":"./n.cjs","default":"./d.cjs"}}}`,
			"n.cjs":        `module.exports = "n";`,
			"r.cjs":        `module.exports = "r";`,
			"d.cjs":        `module.exports = "d";`,
		},
		"zod-like": {
			"package.json":      `{"name":"zod-like","type":"module","exports":{".":{"types":"./index.d.ts","import":"./index.js","require":"./index.cjs"},"./locales/*":{"import":"./locales/*.js","require":"./locales/*.cjs"}}}`,
			"index.js":          `export const z = 1;`,
			"index.cjs":         `exports.z = 1;`,
			"locales/en.js":     `export default "en";`,
			"locales/en.cjs":    `module.exports = "en";`,
			"private/secret.js": `export const s = 1;`,
		},
		"micromark-like": {
			"package.json": `{"name":"micromark-like","type":"module","exports":{"development":"./dev.js","default":"./prod.js"}}`,
			"dev.js":       `export const m = "dev";`,
			"prod.js":      `export const m = "prod";`,
		},
		"yaml-like": {
			"package.json":     `{"name":"yaml-like","type":"commonjs","exports":{".":{"types":"./dist/index.d.ts","node":"./dist/index.js","default":"./browser/index.js"}}}`,
			"dist/index.js":    `exports.y = 1;`,
			"browser/index.js": `export const y = 2;`,
		},
		"diff-like": {
			"package.json": `{"name":"diff-like","type":"module","exports":{".":{"import":"./esm.js","require":"./cjs.cjs"},"./lib/*.js":"./lib/*.js","./lib/":"./lib/"}}`,
			"esm.js":       `export const d = 1;`,
			"cjs.cjs":      `exports.d = 1;`,
			"lib/a.js":     `export const a = 1;`,
			"lib/a.cjs":    `exports.a = 1;`,
		},
		"vfile-like": {
			"package.json":   `{"name":"vfile-like","type":"module","exports":"./index.js","imports":{"#minpath":{"node":"./lib/minpath.js","default":"./browser.js"},"#barepath":{"node":"path","default":"./browser.js"},"#dep":"zod-like","#schemebad":"node:path","#local/*":"./lib/*.js","#blocked":null}}`,
			"index.js":       `export const v = 1;`,
			"lib/minpath.js": `export { default } from "node:path";`,
			"browser.js":     `export default {};`,
			"lib/h.js":       `export const h = 1;`,
		},
		"self-like": {
			"package.json":  `{"name":"self-like","type":"module","exports":{".":"./a.js","./sub":"./sub.js","./internal/*":null,"./*":"./*.js"}}`,
			"a.js":          `export const a = 1;`,
			"sub.js":        `export const s = 1;`,
			"internal/x.js": `export const x = 1;`,
			"open.js":       `export const o = 1;`,
		},
	}

	reg := NewStaticRegistry(nil)
	tmp := t.TempDir()
	for pkgName, files := range fixtures {
		if err := reg.RegisterPackage(pkgName, files); err != nil {
			t.Fatalf("RegisterPackage(%s): %v", pkgName, err)
		}
		for rel, content := range files {
			full := filepath.Join(tmp, "node_modules", filepath.FromSlash(pkgName), filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}

	type probeCase struct {
		Name     string `json:"name"`
		Mode     string `json:"mode"` // "import" or "require"
		Referrer string `json:"referrer"`
		Spec     string `json:"spec"`
	}
	cases := []probeCase{
		{Name: "order-node-cjs", Mode: "require", Referrer: "/app.cjs", Spec: "order-node"},
		{Name: "order-req-cjs", Mode: "require", Referrer: "/app.cjs", Spec: "order-req"},
		{Name: "zod-esm", Mode: "import", Referrer: "/app.mjs", Spec: "zod-like"},
		{Name: "zod-cjs", Mode: "require", Referrer: "/app.cjs", Spec: "zod-like"},
		{Name: "zod-wild-esm", Mode: "import", Referrer: "/app.mjs", Spec: "zod-like/locales/en"},
		{Name: "zod-wild-cjs", Mode: "require", Referrer: "/app.cjs", Spec: "zod-like/locales/en"},
		{Name: "zod-unexported", Mode: "import", Referrer: "/app.mjs", Spec: "zod-like/private/secret.js"},
		{Name: "micromark-prod", Mode: "import", Referrer: "/app.mjs", Spec: "micromark-like"},
		{Name: "yaml-esm", Mode: "import", Referrer: "/app.mjs", Spec: "yaml-like"},
		{Name: "yaml-cjs", Mode: "require", Referrer: "/app.cjs", Spec: "yaml-like"},
		{Name: "diff-esm", Mode: "import", Referrer: "/app.mjs", Spec: "diff-like"},
		{Name: "diff-cjs", Mode: "require", Referrer: "/app.cjs", Spec: "diff-like"},
		{Name: "diff-wild-js", Mode: "import", Referrer: "/app.mjs", Spec: "diff-like/lib/a.js"},
		{Name: "vfile-minpath", Mode: "import", Referrer: "/node_modules/vfile-like/index.js", Spec: "#minpath"},
		{Name: "vfile-barepath", Mode: "import", Referrer: "/node_modules/vfile-like/index.js", Spec: "#barepath"},
		{Name: "vfile-dep", Mode: "import", Referrer: "/node_modules/vfile-like/index.js", Spec: "#dep"},
		{Name: "vfile-schemebad", Mode: "import", Referrer: "/node_modules/vfile-like/index.js", Spec: "#schemebad"},
		{Name: "vfile-local", Mode: "import", Referrer: "/node_modules/vfile-like/index.js", Spec: "#local/h"},
		{Name: "vfile-blocked", Mode: "import", Referrer: "/node_modules/vfile-like/index.js", Spec: "#blocked"},
		{Name: "self-ref", Mode: "import", Referrer: "/node_modules/self-like/a.js", Spec: "self-like/sub"},
		{Name: "self-null-wild", Mode: "import", Referrer: "/node_modules/self-like/a.js", Spec: "self-like/internal/x"},
		{Name: "self-open-wild", Mode: "import", Referrer: "/node_modules/self-like/a.js", Spec: "self-like/open"},
	}

	casesJSON, err := json.Marshal(cases)
	if err != nil {
		t.Fatal(err)
	}

	probeScript := `
import { createRequire } from 'node:module';
import path from 'node:path';
import { pathToFileURL, fileURLToPath } from 'node:url';

const root = process.env.PROBE_ROOT;
const cases = JSON.parse(process.env.PROBE_CASES);
const out = {};

for (const tc of cases) {
  const refDisk = path.join(root, tc.referrer.replace(/^\//, ''));
  try {
    let resolved;
    if (tc.mode === 'require') {
      const req = createRequire(refDisk);
      resolved = req.resolve(tc.spec);
      if (resolved.startsWith('node:') || !path.isAbsolute(resolved)) {
        out[tc.name] = { ok: true, target: resolved.startsWith('node:') ? resolved : 'node:' + resolved };
      } else {
        const rel = '/' + path.relative(root, resolved).replace(/\\/g, '/');
        out[tc.name] = { ok: true, target: rel };
      }
    } else {
      const u = import.meta.resolve(tc.spec, pathToFileURL(refDisk).href);
      if (u.startsWith('node:')) {
        out[tc.name] = { ok: true, target: u };
      } else {
        const rel = '/' + path.relative(root, fileURLToPath(u)).replace(/\\/g, '/');
        out[tc.name] = { ok: true, target: rel };
      }
    }
  } catch (e) {
    out[tc.name] = { ok: false, code: e.code || String(e) };
  }
}
process.stdout.write(JSON.stringify(out));
`
	probePath := filepath.Join(tmp, "probe.mjs")
	if err := os.WriteFile(probePath, []byte(probeScript), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(nodePath, "--experimental-import-meta-resolve", probePath)
	cmd.Env = append(os.Environ(), "PROBE_ROOT="+tmp, "PROBE_CASES="+string(casesJSON))
	rawOut, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node differential probe failed: %v\n%s", err, string(rawOut))
	}

	type nodeRes struct {
		OK     bool   `json:"ok"`
		Target string `json:"target"`
		Code   string `json:"code"`
	}
	var nodeResults map[string]nodeRes
	if err := json.Unmarshal(rawOut, &nodeResults); err != nil {
		t.Fatalf("decode node probe JSON: %v\nraw=%s", err, string(rawOut))
	}

	for _, tc := range cases {
		want, ok := nodeResults[tc.Name]
		if !ok {
			t.Fatalf("missing node result for %s", tc.Name)
		}
		mode := ModeRequire
		if tc.Mode == "import" {
			mode = ModeImport
		}
		got, err := ResolveUnified(reg, ResolveRequest{
			Referrer:  tc.Referrer,
			Specifier: tc.Spec,
			Mode:      mode,
		})
		if want.OK {
			if err != nil {
				t.Errorf("%s: ResolveUnified failed (%v), but Node resolved to %q", tc.Name, err, want.Target)
				continue
			}
			gotTarget := got.VirtualPath
			if got.Format == FormatBuiltin {
				gotTarget = got.CanonicalURL
			}
			if gotTarget != want.Target {
				t.Errorf("%s: ResolveUnified = %q, Node = %q", tc.Name, gotTarget, want.Target)
			}
		} else {
			if err == nil {
				t.Errorf("%s: ResolveUnified succeeded (%q), but Node failed with %q", tc.Name, got.CanonicalURL, want.Code)
				continue
			}
			if gotCode := ResolveErrorCode(err); gotCode != want.Code {
				t.Errorf("%s: ResolveUnified error code = %q (%v), Node = %q", tc.Name, gotCode, err, want.Code)
			}
		}
	}
}

func TestRegisterVersionedPackage_DistinctDepContextRootsAndConflictGuard(t *testing.T) {
	reg := NewStaticRegistry(nil)

	rootHost1, err := reg.RegisterVersionedPackage(PackageInstance{
		RegistryID: "npm", Name: "host", Version: "1.0.0", Integrity: "h1111",
	}, map[string]string{
		"package.json": `{"name":"host","version":"1.0.0","main":"./index.cjs"}`,
		"index.cjs":    `module.exports = "host-v1";`,
	})
	if err != nil {
		t.Fatalf("register host@1: %v", err)
	}
	rootHost2, err := reg.RegisterVersionedPackage(PackageInstance{
		RegistryID: "npm", Name: "host", Version: "2.0.0", Integrity: "h2222",
	}, map[string]string{
		"package.json": `{"name":"host","version":"2.0.0","main":"./index.cjs"}`,
		"index.cjs":    `module.exports = "host-v2";`,
	})
	if err != nil {
		t.Fatalf("register host@2: %v", err)
	}

	pluginFiles := map[string]string{
		"package.json": `{"name":"plugin","version":"1.0.0","main":"./index.cjs"}`,
		"index.cjs":    `module.exports = require("host");`,
	}

	// Same (RegistryID, Name, Version, Integrity) with different Dependencies and omitted Root
	// MUST receive distinct canonical roots so PackageContext and runtime caches never collide.
	rootPlugin1, err := reg.RegisterVersionedPackage(PackageInstance{
		RegistryID:   "npm",
		Name:         "plugin",
		Version:      "1.0.0",
		Integrity:    "abc123",
		Dependencies: map[string]string{"host": rootHost1},
	}, pluginFiles)
	if err != nil {
		t.Fatalf("register plugin instance 1: %v", err)
	}
	rootPlugin2, err := reg.RegisterVersionedPackage(PackageInstance{
		RegistryID:   "npm",
		Name:         "plugin",
		Version:      "1.0.0",
		Integrity:    "abc123",
		Dependencies: map[string]string{"host": rootHost2},
	}, pluginFiles)
	if err != nil {
		t.Fatalf("register plugin instance 2: %v", err)
	}
	if rootPlugin1 == rootPlugin2 {
		t.Fatalf("expected distinct default roots for different dependency contexts, both got %q", rootPlugin1)
	}

	// Re-registering with the exact same Dependencies is deterministic and idempotent.
	rootPlugin1Again, err := reg.RegisterVersionedPackage(PackageInstance{
		RegistryID:   "npm",
		Name:         "plugin",
		Version:      "1.0.0",
		Integrity:    "abc123",
		Dependencies: map[string]string{"host": rootHost1},
	}, pluginFiles)
	if err != nil {
		t.Fatalf("re-register identical plugin instance 1: %v", err)
	}
	if rootPlugin1Again != rootPlugin1 {
		t.Fatalf("non-deterministic default root: got %q, want %q", rootPlugin1Again, rootPlugin1)
	}

	// Explicitly reusing the same Root for a DIFFERENT dependency context must be rejected.
	if _, err := reg.RegisterVersionedPackage(PackageInstance{
		Root:         rootPlugin1,
		RegistryID:   "npm",
		Name:         "plugin",
		Version:      "1.0.0",
		Integrity:    "abc123",
		Dependencies: map[string]string{"host": rootHost2},
	}, pluginFiles); !errors.Is(err, ErrInvalidSpecifier) {
		t.Fatalf("expected ErrInvalidSpecifier when reusing explicit Root with different Dependencies, got %v", err)
	}

	pkgCtx := &PackageContext{
		RootDependencies: map[string]string{
			"plugin-a": rootPlugin1,
			"plugin-b": rootPlugin2,
		},
		Packages: map[string]*PackageInstance{
			rootPlugin1: {Root: rootPlugin1, RegistryID: "npm", Name: "plugin", Version: "1.0.0", Dependencies: map[string]string{"host": rootHost1}},
			rootPlugin2: {Root: rootPlugin2, RegistryID: "npm", Name: "plugin", Version: "1.0.0", Dependencies: map[string]string{"host": rootHost2}},
			rootHost1:   {Root: rootHost1, RegistryID: "npm", Name: "host", Version: "1.0.0"},
			rootHost2:   {Root: rootHost2, RegistryID: "npm", Name: "host", Version: "2.0.0"},
		},
	}

	mP1, err := ResolveUnified(reg, ResolveRequest{Specifier: "plugin-a", Mode: ModeRequire, PackageContext: pkgCtx})
	if err != nil {
		t.Fatalf("resolve plugin-a: %v", err)
	}
	mP2, err := ResolveUnified(reg, ResolveRequest{Specifier: "plugin-b", Mode: ModeRequire, PackageContext: pkgCtx})
	if err != nil {
		t.Fatalf("resolve plugin-b: %v", err)
	}
	if mP1.CanonicalURL == mP2.CanonicalURL {
		t.Fatalf("plugin instances collided on CanonicalURL: %q", mP1.CanonicalURL)
	}

	mH1, err := ResolveUnified(reg, ResolveRequest{Referrer: mP1.VirtualPath, ReferrerPkgRoot: mP1.PackageRoot, Specifier: "host", Mode: ModeRequire, PackageContext: pkgCtx})
	if err != nil || mH1.PackageVersion != "1.0.0" {
		t.Fatalf("plugin-a -> host = (%+v, %v), want 1.0.0", mH1, err)
	}
	mH2, err := ResolveUnified(reg, ResolveRequest{Referrer: mP2.VirtualPath, ReferrerPkgRoot: mP2.PackageRoot, Specifier: "host", Mode: ModeRequire, PackageContext: pkgCtx})
	if err != nil || mH2.PackageVersion != "2.0.0" {
		t.Fatalf("plugin-b -> host = (%+v, %v), want 2.0.0", mH2, err)
	}
}

func TestResolveUnified_LockedPackageNestedManifestAndRelativeAliasIsolation(t *testing.T) {
	reg := NewStaticRegistry(nil)

	rootShared1, err := reg.RegisterVersionedPackage(PackageInstance{
		RegistryID: "npm", Name: "shared", Version: "1.0.0", Integrity: "s1111",
	}, map[string]string{
		"package.json": `{"name":"shared","version":"1.0.0","main":"./index.cjs"}`,
		"index.cjs":    `module.exports = "shared-v1";`,
	})
	if err != nil {
		t.Fatal(err)
	}
	rootShared2, err := reg.RegisterVersionedPackage(PackageInstance{
		RegistryID: "npm", Name: "shared", Version: "2.0.0", Integrity: "s2222",
	}, map[string]string{
		"package.json": `{"name":"shared","version":"2.0.0","main":"./index.cjs"}`,
		"index.cjs":    `module.exports = "shared-v2";`,
	})
	if err != nil {
		t.Fatal(err)
	}

	rootApp, err := reg.RegisterVersionedPackage(PackageInstance{
		RegistryID:   "npm",
		Name:         "app",
		Version:      "1.0.0",
		Integrity:    "a1111",
		Dependencies: map[string]string{"shared": rootShared1},
	}, map[string]string{
		"package.json":     `{"name":"app","version":"1.0.0","type":"module","main":"./sub/index.cjs"}`,
		"sub/package.json": `{"name":"app-sub","type":"commonjs","imports":{"#shared":"shared","#helper":"./helper.cjs","#phantom":"root-only"},"exports":{".":"./entry.cjs"}}`,
		"sub/index.cjs":    `module.exports = require("#shared");`,
		"sub/helper.cjs":   `module.exports = require("shared");`,
		"sub/entry.cjs":    `module.exports = require("shared");`,
	})
	if err != nil {
		t.Fatal(err)
	}

	pkgCtx := &PackageContext{
		RootDependencies: map[string]string{
			"app":       rootApp,
			"shared":    rootShared2,
			"root-only": rootShared2,
		},
		Packages: map[string]*PackageInstance{
			rootApp:     {Root: rootApp, RegistryID: "npm", Name: "app", Version: "1.0.0", Dependencies: map[string]string{"shared": rootShared1}},
			rootShared1: {Root: rootShared1, RegistryID: "npm", Name: "shared", Version: "1.0.0"},
			rootShared2: {Root: rootShared2, RegistryID: "npm", Name: "shared", Version: "2.0.0"},
		},
	}

	appEntry := rootApp + "/sub/index.cjs"

	// 1. Nested sub/package.json #imports external dependency must resolve app's shared@1 (NOT root's shared@2).
	mShared, err := ResolveUnified(reg, ResolveRequest{
		Referrer:        appEntry,
		ReferrerPkgRoot: rootApp,
		Specifier:       "#shared",
		Mode:            ModeRequire,
		PackageContext:  pkgCtx,
	})
	if err != nil || mShared.PackageVersion != "1.0.0" || mShared.PackageRoot != rootShared1 {
		t.Fatalf("nested #shared = (%+v, %v), want shared@1.0.0", mShared, err)
	}

	// 2. Nested sub/package.json #imports undeclared dependency must fail closed (NEVER leak root-only).
	if mPhantom, err := ResolveUnified(reg, ResolveRequest{
		Referrer:        appEntry,
		ReferrerPkgRoot: rootApp,
		Specifier:       "#phantom",
		Mode:            ModeRequire,
		PackageContext:  pkgCtx,
	}); ResolveErrorCode(err) != CodeModuleNotFound {
		t.Fatalf("nested #phantom = (%+v, %v), want ERR_MODULE_NOT_FOUND", mPhantom, err)
	}

	// 3. Nested sub/package.json #imports relative target must retain locked instance root (rootApp, NOT rootApp+"/sub").
	mHelper, err := ResolveUnified(reg, ResolveRequest{
		Referrer:        appEntry,
		ReferrerPkgRoot: rootApp,
		Specifier:       "#helper",
		Mode:            ModeRequire,
		PackageContext:  pkgCtx,
	})
	if err != nil || mHelper.PackageRoot != rootApp {
		t.Fatalf("nested #helper = (%+v, %v), want PackageRoot=%q", mHelper, err, rootApp)
	}
	// Follow-up resolution from #helper target stays pinned to shared@1 and blocks root-only.
	if mDep, err := ResolveUnified(reg, ResolveRequest{
		Referrer:        mHelper.VirtualPath,
		ReferrerPkgRoot: mHelper.PackageRoot,
		Specifier:       "shared",
		Mode:            ModeRequire,
		PackageContext:  pkgCtx,
	}); err != nil || mDep.PackageVersion != "1.0.0" {
		t.Fatalf("#helper -> shared = (%+v, %v), want 1.0.0", mDep, err)
	}

	// 4. Nested sub/package.json self-reference must also preserve locked instance root (rootApp).
	mSelf, err := ResolveUnified(reg, ResolveRequest{
		Referrer:        appEntry,
		ReferrerPkgRoot: rootApp,
		Specifier:       "app-sub",
		Mode:            ModeRequire,
		PackageContext:  pkgCtx,
	})
	if err != nil || mSelf.PackageRoot != rootApp {
		t.Fatalf("nested self-ref app-sub = (%+v, %v), want PackageRoot=%q", mSelf, err, rootApp)
	}
	if mDep, err := ResolveUnified(reg, ResolveRequest{
		Referrer:        mSelf.VirtualPath,
		ReferrerPkgRoot: mSelf.PackageRoot,
		Specifier:       "root-only",
		Mode:            ModeRequire,
		PackageContext:  pkgCtx,
	}); ResolveErrorCode(err) != CodeModuleNotFound {
		t.Fatalf("nested self-ref -> root-only = (%+v, %v), want ERR_MODULE_NOT_FOUND", mDep, err)
	}

	// 5. Window-root relative path alias into locked package must pin PackageRoot to rootApp (NOT "/").
	relSpec := "." + appEntry
	mRel, err := ResolveUnified(reg, ResolveRequest{
		Referrer:        "",
		ReferrerPkgRoot: "/",
		Specifier:       relSpec,
		Mode:            ModeRequire,
		PackageContext:  pkgCtx,
	})
	if err != nil || mRel.PackageRoot != rootApp || mRel.Format != FormatCJS {
		t.Fatalf("relative alias into locked pkg = (%+v, %v), want PackageRoot=%q Format=commonjs", mRel, err, rootApp)
	}

	// Even when a caller passes stale ReferrerPkgRoot="/" or nested subdir alongside a locked file path,
	// locked dependency routing must still enforce app's Dependencies and block root-only.
	for _, staleRoot := range []string{"/", rootApp + "/sub"} {
		if mDep, err := ResolveUnified(reg, ResolveRequest{
			Referrer:        appEntry,
			ReferrerPkgRoot: staleRoot,
			Specifier:       "shared",
			Mode:            ModeRequire,
			PackageContext:  pkgCtx,
		}); err != nil || mDep.PackageVersion != "1.0.0" {
			t.Fatalf("stale ReferrerPkgRoot=%q -> shared = (%+v, %v), want 1.0.0", staleRoot, mDep, err)
		}
		if mLeak, err := ResolveUnified(reg, ResolveRequest{
			Referrer:        appEntry,
			ReferrerPkgRoot: staleRoot,
			Specifier:       "root-only",
			Mode:            ModeRequire,
			PackageContext:  pkgCtx,
		}); ResolveErrorCode(err) != CodeModuleNotFound {
			t.Fatalf("stale ReferrerPkgRoot=%q -> root-only = (%+v, %v), want ERR_MODULE_NOT_FOUND", staleRoot, mLeak, err)
		}
	}
}

func TestResolveUnified_BuiltinsHandling(t *testing.T) {
	reg := NewStaticRegistry(nil)

	t.Run("default nil builtins", func(t *testing.T) {
		for _, spec := range []string{"fs", "path", "stream/promises"} {
			m, err := ResolveUnified(reg, ResolveRequest{Specifier: spec, Mode: ModeRequire})
			if err != nil || m.Format != FormatBuiltin || m.BuiltinName != spec || m.CanonicalURL != "node:"+spec {
				t.Fatalf("bare builtin %q = (%+v, %v)", spec, m, err)
			}
			mNode, err := ResolveUnified(reg, ResolveRequest{Specifier: "node:" + spec, Mode: ModeImport})
			if err != nil || mNode.Format != FormatBuiltin || mNode.BuiltinName != spec || mNode.CanonicalURL != "node:"+spec {
				t.Fatalf("node: builtin %q = (%+v, %v)", spec, mNode, err)
			}
		}

		for _, schemeOnly := range []string{"sea", "sqlite", "test"} {
			mNode, err := ResolveUnified(reg, ResolveRequest{Specifier: "node:" + schemeOnly, Mode: ModeImport})
			if err != nil || mNode.Format != FormatBuiltin || mNode.BuiltinName != schemeOnly || mNode.CanonicalURL != "node:"+schemeOnly {
				t.Fatalf("scheme-only node:%s = (%+v, %v)", schemeOnly, mNode, err)
			}
			if mBare, err := ResolveUnified(reg, ResolveRequest{Specifier: schemeOnly, Mode: ModeImport}); ResolveErrorCode(err) != CodeModuleNotFound {
				t.Fatalf("bare scheme-only %q = (%+v, %v), want ERR_MODULE_NOT_FOUND", schemeOnly, mBare, err)
			}
		}
	})

	t.Run("explicit empty builtins disables all matching", func(t *testing.T) {
		empty := []string{}
		for _, spec := range []string{"fs", "node:fs", "node:test", "path"} {
			if m, err := ResolveUnified(reg, ResolveRequest{
				Specifier: spec,
				Mode:      ModeImport,
				Builtins:  empty,
			}); ResolveErrorCode(err) != CodeModuleNotFound {
				t.Fatalf("empty builtins %q = (%+v, %v), want ERR_MODULE_NOT_FOUND", spec, m, err)
			}
		}
	})

	t.Run("custom builtins normalization", func(t *testing.T) {
		custom := []string{"  node:custom_mod  ", "  ", "node:", "my_builtin"}
		for _, tc := range []struct {
			spec string
			want string
		}{
			{spec: "custom_mod", want: "custom_mod"},
			{spec: "node:custom_mod", want: "custom_mod"},
			{spec: "my_builtin", want: "my_builtin"},
			{spec: "node:my_builtin", want: "my_builtin"},
		} {
			m, err := ResolveUnified(reg, ResolveRequest{
				Specifier: tc.spec,
				Mode:      ModeImport,
				Builtins:  custom,
			})
			if err != nil || m.Format != FormatBuiltin || m.BuiltinName != tc.want || m.CanonicalURL != "node:"+tc.want {
				t.Fatalf("custom builtin %q = (%+v, %v), want %q", tc.spec, m, err, tc.want)
			}
		}
		// Unlisted default built-ins must not match when custom list is supplied.
		for _, spec := range []string{"fs", "node:fs", "node:test"} {
			if m, err := ResolveUnified(reg, ResolveRequest{
				Specifier: spec,
				Mode:      ModeImport,
				Builtins:  custom,
			}); ResolveErrorCode(err) != CodeModuleNotFound {
				t.Fatalf("unlisted builtin %q with custom list = (%+v, %v), want ERR_MODULE_NOT_FOUND", spec, m, err)
			}
		}
	})
}

func TestResolveUnified_ConcurrentDefaultBuiltins(t *testing.T) {
	reg := NewStaticRegistry(nil)
	if err := reg.RegisterPackage("concurrent-pkg", map[string]string{
		"package.json": `{"name":"concurrent-pkg","main":"./index.js"}`,
		"index.js":     `module.exports = 1;`,
	}); err != nil {
		t.Fatal(err)
	}

	const goroutines = 16
	const iterations = 100

	var wg sync.WaitGroup
	errCh := make(chan error, goroutines)
	for g := range goroutines {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range iterations {
				switch (id + i) % 4 {
				case 0:
					m, err := ResolveUnified(reg, ResolveRequest{Specifier: "fs", Mode: ModeRequire})
					if err != nil || m.BuiltinName != "fs" {
						errCh <- errors.New("bare fs resolution failed")
						return
					}
				case 1:
					m, err := ResolveUnified(reg, ResolveRequest{Specifier: "node:test", Mode: ModeImport})
					if err != nil || m.BuiltinName != "test" {
						errCh <- errors.New("node:test resolution failed")
						return
					}
				case 2:
					if _, err := ResolveUnified(reg, ResolveRequest{Specifier: "fs", Mode: ModeRequire, Builtins: []string{}}); ResolveErrorCode(err) != CodeModuleNotFound {
						errCh <- errors.New("empty builtins should not match fs")
						return
					}
				case 3:
					m, err := ResolveUnified(reg, ResolveRequest{Specifier: "concurrent-pkg", Mode: ModeRequire})
					if err != nil || m.VirtualPath != "/node_modules/concurrent-pkg/index.js" {
						errCh <- errors.New("concurrent-pkg resolution failed")
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestResolveUnified_DefaultBuiltinsNoMapRebuildAllocs(t *testing.T) {
	reg := NewStaticRegistry(nil)
	if err := reg.RegisterPackage("alloc-pkg", map[string]string{
		"package.json": `{"name":"alloc-pkg","exports":"./index.js"}`,
		"index.js":     `export const ok = true;`,
	}); err != nil {
		t.Fatal(err)
	}

	reqDefault := ResolveRequest{
		Specifier: "alloc-pkg",
		Mode:      ModeImport,
	}
	reqEmpty := ResolveRequest{
		Specifier: "alloc-pkg",
		Mode:      ModeImport,
		Builtins:  []string{},
	}

	defaultAllocs := testing.AllocsPerRun(100, func() {
		m, err := ResolveUnified(reg, reqDefault)
		if err != nil || m == nil {
			t.Fatalf("ResolveUnified default failed: %v", err)
		}
	})
	emptyAllocs := testing.AllocsPerRun(100, func() {
		m, err := ResolveUnified(reg, reqEmpty)
		if err != nil || m == nil {
			t.Fatalf("ResolveUnified empty failed: %v", err)
		}
	})

	if defaultAllocs > emptyAllocs {
		t.Fatalf("default Builtins allocated %.1f allocs/op vs %.1f for empty Builtins; default built-in maps must be precomputed and reused", defaultAllocs, emptyAllocs)
	}
}

func BenchmarkResolveUnified(b *testing.B) {
	reg := NewStaticRegistry(nil)
	if err := reg.RegisterPackage("bench-pkg", map[string]string{
		"package.json": `{"name":"bench-pkg","type":"module","exports":{".":{"import":"./index.js","require":"./index.cjs"}}}`,
		"index.js":     `export const x = 1;`,
		"index.cjs":    `exports.x = 1;`,
	}); err != nil {
		b.Fatal(err)
	}

	cases := []struct {
		name string
		req  ResolveRequest
	}{
		{
			name: "DefaultBuiltinBare",
			req:  ResolveRequest{Specifier: "fs", Mode: ModeRequire},
		},
		{
			name: "DefaultBuiltinNodeScheme",
			req:  ResolveRequest{Specifier: "node:test", Mode: ModeImport},
		},
		{
			name: "DefaultPackageESM",
			req:  ResolveRequest{Specifier: "bench-pkg", Mode: ModeImport},
		},
		{
			name: "EmptyBuiltinsPackageESM",
			req:  ResolveRequest{Specifier: "bench-pkg", Mode: ModeImport, Builtins: []string{}},
		},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				m, err := ResolveUnified(reg, tc.req)
				if err != nil || m == nil {
					b.Fatalf("ResolveUnified(%s) failed: %v", tc.name, err)
				}
			}
		})
	}
}
