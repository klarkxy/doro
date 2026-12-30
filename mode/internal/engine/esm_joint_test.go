package engine

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/doro/mode/internal/modules"
)

// TestUnified430_WiredIntoESMAndCJS verifies #430 ResolveUnified wired into BOTH
// ESM (import / import()) and CJS (require):
//   - package.json#imports (#... with conditions, wildcards, and null blocking)
//   - package.json#exports "*" wildcards & PATTERN_KEY_COMPARE specificity
//   - deprecated trailing-slash "./lib/" exports
//   - multi-version /pkg/... PackageContext isolation & phantom dependency blocking
//   - node:<name> / bare built-in normalization & npm polyfill fallback
func TestUnified430_WiredIntoESMAndCJS(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)

	// 1. Package with #imports (conditional, wildcard, null-blocked) + exports wildcards + legacy ./lib/
	if err := reg.RegisterPackage("u-pkg", map[string]string{
		"package.json": `{
			"name": "u-pkg",
			"version": "1.0.0",
			"type": "module",
			"exports": {
				".": {
					"import": "./esm/index.mjs",
					"require": "./cjs/index.cjs"
				},
				"./feat/*.js": "./feat/*.mjs",
				"./feat/special/*.js": "./feat/special/*.mjs",
				"./lib/": "./legacy-lib/",
				"./internal/*": null
			},
			"imports": {
				"#helper": {
					"import": "./internal/helper-esm.mjs",
					"require": "./internal/helper-cjs.cjs",
					"default": "./internal/helper-default.cjs"
				},
				"#sub/*": "./internal/sub/*.mjs",
				"#blocked": null
			}
		}`,
		"esm/index.mjs": `
			import { kind } from "#helper";
			import { tag } from "#sub/alpha";
			import { Buffer } from "node:buffer";
			export const info = kind + ":" + tag + ":" + Buffer.from("ok").toString("utf8");
			export const metaUrl = import.meta.url;
		`,
		"cjs/index.cjs": `
			const h = require("#helper");
			const { Buffer } = require("buffer");
			exports.info = h.kind + ":" + Buffer.from("cjs").toString("utf8");
		`,
		"internal/helper-esm.mjs":     `export const kind = "esm-import-hash";`,
		"internal/helper-cjs.cjs":     `exports.kind = "cjs-require-hash";`,
		"internal/helper-default.cjs": `exports.kind = "default-hash";`,
		"internal/sub/alpha.mjs":      `export const tag = "sub-alpha";`,
		"feat/basic.mjs":              `export const which = "generic-star";`,
		"feat/special/deep.mjs":       `export const which = "specific-star";`,
		"legacy-lib/util.cjs":         `exports.legacy = "trailing-slash-ok";`,
		"internal/secret.mjs":         `export const secret = "nope";`,
	}); err != nil {
		t.Fatalf("RegisterPackage u-pkg: %v", err)
	}

	// 2. Multi-version PackageContext: app-a -> @acme/shared@1.0.0, app-b -> @acme/shared@2.0.0
	rootA, err := modules.FormatMultiVersionPackageRoot("npm", "app-a", "1.0.0", "aaaa1111")
	if err != nil {
		t.Fatal(err)
	}
	rootB, err := modules.FormatMultiVersionPackageRoot("npm", "app-b", "1.0.0", "bbbb2222")
	if err != nil {
		t.Fatal(err)
	}
	rootS1, err := modules.FormatMultiVersionPackageRoot("npm", "@acme/shared", "1.0.0", "1111aaaa")
	if err != nil {
		t.Fatal(err)
	}
	rootS2, err := modules.FormatMultiVersionPackageRoot("npm", "@acme/shared", "2.0.0", "2222bbbb")
	if err != nil {
		t.Fatal(err)
	}
	rootPhantom, err := modules.FormatMultiVersionPackageRoot("npm", "phantom-only", "1.0.0", "9999ffff")
	if err != nil {
		t.Fatal(err)
	}
	rootBadCJS, err := modules.FormatMultiVersionPackageRoot("npm", "bad-cjs", "1.0.0", "cccc3333")
	if err != nil {
		t.Fatal(err)
	}

	instA := modules.PackageInstance{Root: rootA, RegistryID: "npm", Name: "app-a", Version: "1.0.0", Dependencies: map[string]string{"@acme/shared": rootS1}}
	instB := modules.PackageInstance{Root: rootB, RegistryID: "npm", Name: "app-b", Version: "1.0.0", Dependencies: map[string]string{"@acme/shared": rootS2}}
	instS1 := modules.PackageInstance{Root: rootS1, RegistryID: "npm", Name: "@acme/shared", Version: "1.0.0"}
	instS2 := modules.PackageInstance{Root: rootS2, RegistryID: "npm", Name: "@acme/shared", Version: "2.0.0"}
	instPhantom := modules.PackageInstance{Root: rootPhantom, RegistryID: "npm", Name: "phantom-only", Version: "1.0.0"}
	instBadCJS := modules.PackageInstance{Root: rootBadCJS, RegistryID: "npm", Name: "bad-cjs", Version: "1.0.0"}

	if _, err := reg.RegisterVersionedPackage(instA, map[string]string{
		"package.json": `{"name":"app-a","version":"1.0.0","type":"module","exports":"./index.mjs"}`,
		"index.mjs":    `import { ver, bump } from "@acme/shared"; export const v = ver; export { bump };`,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.RegisterVersionedPackage(instB, map[string]string{
		"package.json": `{"name":"app-b","version":"1.0.0","type":"module","exports":"./index.mjs"}`,
		"index.mjs":    `import { ver, bump } from "@acme/shared"; export const v = ver; export { bump };`,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.RegisterVersionedPackage(instS1, map[string]string{
		"package.json": `{"name":"@acme/shared","version":"1.0.0","type":"module","exports":"./index.mjs"}`,
		"index.mjs":    `let n = 100; export const ver = "1.0.0"; export function bump() { n += 1; return n; }`,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.RegisterVersionedPackage(instS2, map[string]string{
		"package.json": `{"name":"@acme/shared","version":"2.0.0","type":"module","exports":"./index.mjs"}`,
		"index.mjs":    `let n = 200; export const ver = "2.0.0"; export function bump() { n += 10; return n; }`,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.RegisterVersionedPackage(instPhantom, map[string]string{
		"package.json": `{"name":"phantom-only","version":"1.0.0","type":"module","exports":"./index.mjs"}`,
		"index.mjs":    `export const hidden = true;`,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.RegisterVersionedPackage(instBadCJS, map[string]string{
		"package.json": `{"name":"bad-cjs","version":"1.0.0","main":"./index.cjs"}`,
		"index.cjs":    `exports.p = require("phantom-only");`,
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Built-in normalization: mounted "node:path" (via Registry overlay, matching #434 nodestdlib),
	//    Doro-only "fs", and npm polyfill "events".
	if err := reg.RegisterNative("fs", map[string]any{
		"doroOnly": true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("events", map[string]string{
		"package.json": `{"name":"events","main":"./index.cjs"}`,
		"index.cjs":    `exports.fromPolyfill = true;`,
	}); err != nil {
		t.Fatal(err)
	}
	wrappedReg := &nodeBuiltinOverlay{
		Registry: reg,
		builtins: map[string]*modules.NativeModule{
			"node:path": {
				Name:    "node:path",
				Exports: map[string]any{"sep": "/"},
			},
		},
	}

	pkgCtx := &modules.PackageContext{
		RootDependencies: map[string]string{
			"app-a":        rootA,
			"app-b":        rootB,
			"phantom-only": rootPhantom,
			"bad-cjs":      rootBadCJS,
		},
		Packages: map[string]*modules.PackageInstance{
			rootA:       &instA,
			rootB:       &instB,
			rootS1:      &instS1,
			rootS2:      &instS2,
			rootPhantom: &instPhantom,
			rootBadCJS:  &instBadCJS,
		},
	}

	r, err := NewRuntime(RuntimeOptions{
		Modules:        wrappedReg,
		PackageContext: pkgCtx,
	})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	res := mustEval(t, r, `
		const uESM = await import("u-pkg");
		const uCJS = require("u-pkg");
		const starGeneric = await import("u-pkg/feat/basic.js");
		const starSpecific = await import("u-pkg/feat/special/deep.js");
		const legacyESM = await import("u-pkg/lib/util.cjs");
		const legacyCJS = require("u-pkg/lib/util.cjs");

		const a = await import("app-a");
		const b = await import("app-b");

		const pathBareESM = await import("path");
		const pathNodeESM = await import("node:path");
		const pathBareCJS = require("path");
		const pathNodeCJS = require("node:path");
		const doroFS = require("fs");
		const eventsPolyfillCJS = require("events");
		const eventsPolyfillESM = await import("events");

		({
			uESMInfo: uESM.info,
			uESMMeta: uESM.metaUrl,
			uCJSInfo: uCJS.info,
			starGeneric: starGeneric.which,
			starSpecific: starSpecific.which,
			legacyESM: legacyESM.legacy,
			legacyCJS: legacyCJS.legacy,
			aVer: a.v,
			bVer: b.v,
			aBump1: a.bump(),
			bBump1: b.bump(),
			aBump2: a.bump(),
			pathSame: pathBareESM.sep === "/" && pathNodeESM.sep === "/" && pathBareCJS === pathNodeCJS,
			doroFS: doroFS.doroOnly,
			eventsPoly: eventsPolyfillCJS.fromPolyfill === true && eventsPolyfillESM.fromPolyfill === true,
		})
	`, nil)
	m := res.Value.(map[string]any)
	if m["uESMInfo"] != "esm-import-hash:sub-alpha:ok" {
		t.Fatalf("uESMInfo = %v", m["uESMInfo"])
	}
	if m["uESMMeta"] != "doro-pkg:///node_modules/u-pkg/esm/index.mjs" {
		t.Fatalf("uESMMeta = %v", m["uESMMeta"])
	}
	if m["uCJSInfo"] != "cjs-require-hash:cjs" {
		t.Fatalf("uCJSInfo = %v", m["uCJSInfo"])
	}
	if m["starGeneric"] != "generic-star" || m["starSpecific"] != "specific-star" {
		t.Fatalf("wildcard mismatch: %#v", m)
	}
	if m["legacyESM"] != "trailing-slash-ok" || m["legacyCJS"] != "trailing-slash-ok" {
		t.Fatalf("legacy trailing-slash mismatch: %#v", m)
	}
	if m["aVer"] != "1.0.0" || m["bVer"] != "2.0.0" || m["aBump1"] != int64(101) || m["bBump1"] != int64(210) || m["aBump2"] != int64(102) {
		t.Fatalf("multi-version PackageContext mismatch: %#v", m)
	}
	if m["pathSame"] != true || m["doroFS"] != true || m["eventsPoly"] != true {
		t.Fatalf("builtin normalization / polyfill mismatch: %#v", m)
	}

	// Null-blocked export subpath fails with ErrSubpathNotExported.
	if _, err := r.Eval(t.Context(), `await import("u-pkg/internal/secret.mjs")`, nil); !errors.Is(err, modules.ErrSubpathNotExported) {
		t.Fatalf("null-blocked export err = %v, want ErrSubpathNotExported", err)
	}

	// Phantom dependency from locked PackageContext package fails closed.
	if _, err := r.Eval(t.Context(), `require("bad-cjs")`, nil); !errors.Is(err, modules.ErrModuleNotFound) {
		t.Fatalf("phantom dependency err = %v, want ErrModuleNotFound", err)
	}

	// Explicit "node:fs" fails even though Doro's "fs" is mounted; explicit "node:events" fails even though npm polyfill "events" exists.
	if _, err := r.Eval(t.Context(), `await import("node:fs")`, nil); !errors.Is(err, ErrCapabilityNotFound) {
		t.Fatalf("unmounted node:fs err = %v, want ErrCapabilityNotFound", err)
	}
	if _, err := r.Eval(t.Context(), `await import("node:events")`, nil); !errors.Is(err, ErrCapabilityNotFound) {
		t.Fatalf("unmounted node:events err = %v, want ErrCapabilityNotFound", err)
	}
}

// TestInterop433_SingleInitDualEntryCyclesTLAGuardAndLifecycle verifies #433:
//   - CJS single-init across require() -> import() AND import() -> require()
//   - Dual-entry package (separate ESM/CJS files) instantiates separately and isolates across windows
//   - Stateful counters, dynamic module.exports, re-exports, and mixed ESM<->CJS cycles
//   - Missing CJS named export suggests default-import usage without faking live bindings
//   - Sync require(esm) works for sync ESM (returning === namespace) and rejects TLA ESM
//     (direct & transitive) with ERR_REQUIRE_ASYNC_MODULE without blocking
//   - Init failure, require.reload, and window reset lifecycle
func TestInterop433_SingleInitDualEntryCyclesTLAGuardAndLifecycle(t *testing.T) {
	var reloadVer atomic.Int32
	reloadVer.Store(1)

	var flakyCJSAttempts atomic.Int32

	reg := modules.NewStaticRegistry(nil)

	// 1. CJS-only package loaded via require() first then import()
	_ = reg.RegisterPackage("cjs-req-first", map[string]string{
		"package.json": `{"name":"cjs-req-first","main":"./index.cjs"}`,
		"index.cjs": `
			globalThis.__reqFirstInits = (globalThis.__reqFirstInits || 0) + 1;
			let count = 0;
			exports.inc = function() { count += 1; exports.count = count; return count; };
			exports.get = function() { return count; };
			exports.count = count;
		`,
	})

	// 2. CJS-only package loaded via import() first then require()
	_ = reg.RegisterPackage("cjs-imp-first", map[string]string{
		"package.json": `{"name":"cjs-imp-first","main":"./index.cjs"}`,
		"index.cjs": `
			globalThis.__impFirstInits = (globalThis.__impFirstInits || 0) + 1;
			let count = 10;
			module.exports = {
				inc() { count += 1; this.count = count; return count; },
				get() { return count; },
				count
			};
		`,
	})

	// 3. Dynamic CJS exports (computed key not statically detectable + function module.exports)
	_ = reg.RegisterPackage("cjs-dynamic", map[string]string{
		"package.json": `{"name":"cjs-dynamic","main":"./index.cjs"}`,
		"index.cjs": `
			function fn(x) { return x * 3; }
			const dynKey = "computed" + "Export";
			fn[dynKey] = 777;
			fn.staticProp = "yes";
			module.exports = fn;
		`,
	})
	_ = reg.RegisterPackage("esm-bad-cjs-named", map[string]string{
		"package.json": `{"name":"esm-bad-cjs-named","type":"module","main":"./index.mjs"}`,
		"index.mjs":    `import { computedExport } from "cjs-dynamic"; export const v = computedExport;`,
	})

	// 4. Dual-entry package: distinct ESM & CJS entry points
	_ = reg.RegisterPackage("dual-pkg", map[string]string{
		"package.json": `{"name":"dual-pkg","exports":{".":{"import":"./esm.mjs","require":"./cjs.cjs"}}}`,
		"esm.mjs":      `let n = 0; export const format = "esm"; export function hit() { n += 1; return n; }`,
		"cjs.cjs":      `let n = 0; exports.format = "cjs"; exports.hit = () => { n += 1; return n; };`,
	})

	// 5. Sync ESM + re-export chain (for sync require(esm) === await import(esm))
	_ = reg.RegisterPackage("sync-esm", map[string]string{
		"package.json": `{"name":"sync-esm","type":"module","exports":"./index.mjs"}`,
		"state.mjs":    `export let count = 0; export function inc() { count += 1; return count; }`,
		"index.mjs":    `export { count, inc } from "./state.mjs"; export default "sync-default";`,
	})

	// 6. TLA ESM (direct & transitive) — MUST NEVER block sync require()
	_ = reg.RegisterPackage("tla-direct", map[string]string{
		"package.json": `{"name":"tla-direct","type":"module","exports":"./index.mjs"}`,
		"index.mjs":    `globalThis.__tlaDirectRan = true; export const v = await Promise.resolve(99);`,
	})
	_ = reg.RegisterPackage("tla-transitive", map[string]string{
		"package.json": `{"name":"tla-transitive","type":"module","exports":"./index.mjs"}`,
		"index.mjs":    `import { v } from "tla-direct"; export const doubled = v * 2;`,
	})

	// 7. Mixed cycles:
	//    (a) CJS-A -> require(ESM-B) -> import(CJS-A)
	_ = reg.RegisterPackage("mix-cjs-a", map[string]string{
		"package.json": `{"name":"mix-cjs-a","main":"./index.cjs"}`,
		"index.cjs": `
			exports.stage = "partial";
			const b = require("mix-esm-b");
			exports.fromB = b.sawFromA;
			exports.stage = "done";
		`,
	})
	_ = reg.RegisterPackage("mix-esm-b", map[string]string{
		"package.json": `{"name":"mix-esm-b","type":"module","exports":"./index.mjs"}`,
		"index.mjs": `
			import a from "mix-cjs-a";
			export const sawFromA = a.stage;
			export function readFinalA() { return a.stage; }
		`,
	})

	//    (b) ESM-X -> import(CJS-Y) -> require(ESM-X)
	_ = reg.RegisterPackage("mix-esm-x", map[string]string{
		"package.json": `{"name":"mix-esm-x","type":"module","exports":"./index.mjs"}`,
		"index.mjs": `
			import y from "mix-cjs-y";
			export function hoisted() { return "hoisted-ok"; }
			export let initialized = "yes";
			export const fromY = y.hoistedResult;
		`,
	})
	_ = reg.RegisterPackage("mix-cjs-y", map[string]string{
		"package.json": `{"name":"mix-cjs-y","main":"./index.cjs"}`,
		"index.cjs": `
			const x = require("mix-esm-x");
			exports.hoistedResult = x.hoisted();
			exports.readXInit = () => x.initialized;
		`,
	})

	// 8. Flaky CJS init failure & failing ESM init
	_ = reg.RegisterNative("test-hooks", map[string]any{
		"flakyAttempt": NewSyncFunc("test-hooks.flakyAttempt", func(context.Context, []any) (any, error) {
			return int(flakyCJSAttempts.Add(1)), nil
		}),
	})
	_ = reg.RegisterPackage("flaky-cjs", map[string]string{
		"package.json": `{"name":"flaky-cjs","main":"./index.cjs"}`,
		"index.cjs": `
			const n = require("test-hooks").flakyAttempt();
			if (n === 1) throw new Error("flaky-first-fail");
			exports.attempt = n;
		`,
	})
	_ = reg.RegisterPackage("bad-esm", map[string]string{
		"package.json": `{"name":"bad-esm","type":"module","exports":"./index.mjs"}`,
		"index.mjs":    `globalThis.__badEsmRuns = (globalThis.__badEsmRuns || 0) + 1; throw new Error("esm-init-boom");`,
	})

	// Overlay with OriginLoader for reloadable CJS module
	reloadReg := &originOverlayRegistry{
		StaticRegistry: reg,
		loadWithOrigin: func(vpath string) ([]byte, string, error) {
			if vpath == "/node_modules/reloadable/index.js" {
				v := reloadVer.Load()
				return []byte("exports.ver = " + string(rune('0'+v)) + ";"), "origin:reloadable", nil
			}
			return nil, "", modules.ErrModuleNotFound
		},
	}

	r1, err := NewRuntime(RuntimeOptions{Modules: reloadReg})
	if err != nil {
		t.Fatalf("NewRuntime r1: %v", err)
	}
	defer r1.Close()

	// A. Single-init CJS across require() <-> import() in both directions + snapshot honesty
	resA := mustEval(t, r1, `
		const c1 = require("cjs-req-first");
		c1.inc();
		const m1 = await import("cjs-req-first");
		// Snapshot named export reflects value at import-wrapper eval (1), while live default object reflects subsequent mutations!
		const snapBefore = m1.count;
		c1.inc();
		const snapAfter = m1.count;
		const liveAfter = m1.default.count;

		const m2 = await import("cjs-imp-first");
		const c2 = require("cjs-imp-first");
		m2.default.inc();
		const c2Get = c2.get();

		const dynDefault = (await import("cjs-dynamic")).default;
		({
			reqFirstInits: globalThis.__reqFirstInits,
			sameObj1: m1.default === c1,
			snapBefore,
			snapAfter,
			liveAfter,
			impFirstInits: globalThis.__impFirstInits,
			sameObj2: m2.default === c2,
			c2Get,
			dynCall: dynDefault(4),
			dynComputed: dynDefault.computedExport,
		})
	`, nil)
	ma := resA.Value.(map[string]any)
	if ma["reqFirstInits"] != int64(1) || ma["sameObj1"] != true || ma["snapBefore"] != int64(1) || ma["snapAfter"] != int64(1) || ma["liveAfter"] != int64(2) {
		t.Fatalf("CJS require->import interop mismatch: %#v", ma)
	}
	if ma["impFirstInits"] != int64(1) || ma["sameObj2"] != true || ma["c2Get"] != int64(11) {
		t.Fatalf("CJS import->require interop mismatch: %#v", ma)
	}
	if ma["dynCall"] != int64(12) || ma["dynComputed"] != int64(777) {
		t.Fatalf("dynamic CJS module.exports mismatch: %#v", ma)
	}

	// B. Missing named export on CJS imported from ESM suggests default-import usage
	_, errMissingCJS := r1.Eval(t.Context(), `await import("esm-bad-cjs-named")`, nil)
	if errMissingCJS == nil || !strings.Contains(errMissingCJS.Error(), "CommonJS module") || !strings.Contains(errMissingCJS.Error(), "import pkg from 'cjs-dynamic'") {
		t.Fatalf("missing CJS named export err = %v, want CommonJS default-import hint", errMissingCJS)
	}

	// C. Dual-entry package instantiates separately per spec and isolates across windows
	resDual1 := mustEval(t, r1, `
		const dESM = await import("dual-pkg");
		const dCJS = require("dual-pkg");
		({
			esmFmt: dESM.format,
			cjsFmt: dCJS.format,
			esm1: dESM.hit(),
			esm2: dESM.hit(),
			cjs1: dCJS.hit(),
		})
	`, nil)
	md1 := resDual1.Value.(map[string]any)
	if md1["esmFmt"] != "esm" || md1["cjsFmt"] != "cjs" || md1["esm1"] != int64(1) || md1["esm2"] != int64(2) || md1["cjs1"] != int64(1) {
		t.Fatalf("dual-entry window 1 mismatch: %#v", md1)
	}

	r2, err := NewRuntime(RuntimeOptions{Modules: reloadReg})
	if err != nil {
		t.Fatalf("NewRuntime r2: %v", err)
	}
	defer r2.Close()
	resDual2 := mustEval(t, r2, `
		const dESM = await import("dual-pkg");
		const dCJS = require("dual-pkg");
		({ esm1: dESM.hit(), cjs1: dCJS.hit() })
	`, nil)
	md2 := resDual2.Value.(map[string]any)
	if md2["esm1"] != int64(1) || md2["cjs1"] != int64(1) {
		t.Fatalf("dual-entry cross-window isolation failed: %#v", md2)
	}

	// D. Sync require(esm) returns identical live namespace as await import(esm)
	resSyncESM := mustEval(t, r1, `
		const reqNS = require("sync-esm");
		const impNS = await import("sync-esm");
		const c0 = reqNS.count;
		reqNS.inc();
		({
			sameNS: reqNS === impNS,
			def: reqNS.default,
			c0,
			c1Req: reqNS.count,
			c1Imp: impNS.count,
		})
	`, nil)
	ms := resSyncESM.Value.(map[string]any)
	if ms["sameNS"] != true || ms["def"] != "sync-default" || ms["c0"] != int64(0) || ms["c1Req"] != int64(1) || ms["c1Imp"] != int64(1) {
		t.Fatalf("sync require(esm) mismatch: %#v", ms)
	}

	// E. TLA ESM (direct & transitive) MUST NEVER block sync require() -> ERR_REQUIRE_ASYNC_MODULE
	for _, spec := range []string{"tla-direct", "tla-transitive"} {
		_, errTLA := r1.Eval(t.Context(), `require("`+spec+`")`, nil)
		if !errors.Is(errTLA, modules.ErrUnsupportedFormat) || !strings.Contains(errTLA.Error(), "ERR_REQUIRE_ASYNC_MODULE") || !strings.Contains(errTLA.Error(), "await import(") {
			t.Fatalf("require(%q) err = %v, want ERR_REQUIRE_ASYNC_MODULE suggesting await import(...)", spec, errTLA)
		}
	}
	// Verify TLA module body did NOT run during rejected sync require(), and STILL works via await import()!
	resTLAAfter := mustEval(t, r1, `
		const ranBefore = !!globalThis.__tlaDirectRan;
		const m = await import("tla-transitive");
		({ ranBefore, doubled: m.doubled })
	`, nil)
	mt := resTLAAfter.Value.(map[string]any)
	if mt["ranBefore"] != false || mt["doubled"] != int64(198) {
		t.Fatalf("TLA post-reject await import mismatch: %#v", mt)
	}

	// F. Mixed ESM <-> CJS cycles in BOTH directions
	resCycles := mustEval(t, r1, `
		const a = require("mix-cjs-a");
		const b = await import("mix-esm-b");
		const x = await import("mix-esm-x");
		const y = require("mix-cjs-y");
		({
			aFromB: a.fromB,
			aFinal: b.readFinalA(),
			xFromY: x.fromY,
			yReadX: y.readXInit(),
		})
	`, nil)
	mc := resCycles.Value.(map[string]any)
	if mc["aFromB"] != "partial" || mc["aFinal"] != "done" || mc["xFromY"] != "hoisted-ok" || mc["yReadX"] != "yes" {
		t.Fatalf("mixed ESM<->CJS cycles mismatch: %#v", mc)
	}

	// G. Init failure, require.reload, and window reset lifecycle
	if _, err := r1.Eval(t.Context(), `require("flaky-cjs")`, nil); err == nil || !strings.Contains(err.Error(), "flaky-first-fail") {
		t.Fatalf("flaky-cjs first require err = %v, want flaky-first-fail", err)
	}
	// Retry succeeds and shares single instance with import()
	resFlaky := mustEval(t, r1, `
		const c = require("flaky-cjs");
		const m = await import("flaky-cjs");
		({ attempt: c.attempt, same: m.default === c })
	`, nil)
	mf := resFlaky.Value.(map[string]any)
	if mf["attempt"] != int64(2) || mf["same"] != true {
		t.Fatalf("flaky-cjs retry mismatch: %#v", mf)
	}

	// Failing ESM caches its evaluation error within the same window
	if _, err := r1.Eval(t.Context(), `await import("bad-esm")`, nil); err == nil || !strings.Contains(err.Error(), "esm-init-boom") {
		t.Fatalf("bad-esm first import err = %v", err)
	}
	if _, err := r1.Eval(t.Context(), `await import("bad-esm")`, nil); err == nil || !strings.Contains(err.Error(), "esm-init-boom") {
		t.Fatalf("bad-esm second import err = %v", err)
	}
	if got := mustEval(t, r1, `globalThis.__badEsmRuns`, nil).Value; got != int64(1) {
		t.Fatalf("bad-esm re-ran after cached evaluation error: runs = %v", got)
	}

	// require.reload works for reloadable CJS and rejects ESM cleanly
	if got := mustEval(t, r1, `require("reloadable").ver`, nil).Value; got != int64(1) {
		t.Fatalf("reloadable v1 = %v", got)
	}
	reloadVer.Store(2)
	if got := mustEval(t, r1, `require.reload("reloadable").ver`, nil).Value; got != int64(2) {
		t.Fatalf("reloadable v2 = %v", got)
	}
	if _, err := r1.Eval(t.Context(), `require.reload("sync-esm")`, nil); err == nil || !strings.Contains(err.Error(), "ES modules") {
		t.Fatalf("require.reload(sync-esm) err = %v, want ES modules TypeError", err)
	}

	// Window reset (closing runtime and starting a fresh window) clears BOTH CJS
	// and ESM transitive module caches and re-initializes modules cleanly.
	r1.Close()
	rReset, err := NewRuntime(RuntimeOptions{Modules: reloadReg})
	if err != nil {
		t.Fatalf("NewRuntime rReset: %v", err)
	}
	defer rReset.Close()
	resReset := mustEval(t, rReset, `
		const s = await import("sync-esm");
		const c = require("cjs-req-first");
		const rld = require("reloadable");
		({ syncCount: s.count, cjsCount: c.get(), reloadVer: rld.ver })
	`, nil)
	mReset := resReset.Value.(map[string]any)
	if mReset["syncCount"] != int64(0) || mReset["cjsCount"] != int64(0) || mReset["reloadVer"] != int64(2) {
		t.Fatalf("post-reset fresh cache mismatch: %#v", mReset)
	}
}

type nodeBuiltinOverlay struct {
	modules.Registry
	builtins map[string]*modules.NativeModule
}

func (o *nodeBuiltinOverlay) LookupNative(name string) (*modules.NativeModule, bool) {
	if mod, ok := o.builtins[name]; ok {
		return mod, true
	}
	return o.Registry.LookupNative(name)
}

type originOverlayRegistry struct {
	*modules.StaticRegistry
	loadWithOrigin func(vpath string) ([]byte, string, error)
}

func (o *originOverlayRegistry) LoadSource(vpath string) ([]byte, error) {
	if src, _, err := o.loadWithOrigin(vpath); err == nil {
		return src, nil
	}
	return o.StaticRegistry.LoadSource(vpath)
}

func (o *originOverlayRegistry) LoadSourceWithOrigin(vpath string) ([]byte, string, error) {
	if src, origin, err := o.loadWithOrigin(vpath); err == nil {
		return src, origin, nil
	}
	return modules.LoadSourceWithOrigin(o.StaticRegistry, vpath)
}

// TestInteractiveImports438_LiveReadOnlyBindingsAndSemantics verifies #438:
//   - All top-level static import forms: default, named + alias + string-literal,
//     default + named, namespace (* as ns), default + namespace, side-effect
//   - TRUE live read-only bindings (stateful counter updates visible in SAME turn
//     AND subsequent turns; reassignment throws TypeError)
//   - Preserves top-level return, await, trailing expressions, _ / _n, "use strict",
//     and accurate runtime stack line/col
//   - Duplicate bindings in same turn rejected with SyntaxError BEFORE execution
//   - Later-turn re-import cleanly updates the live binding; later-turn const/let/var
//     cleanly replaces a prior live binding
//   - Failed import (missing module or missing export) commits ZERO partial bindings
//   - Non-top-level import and top-level export rejected with SyntaxError
//   - InspectBindings handles live import bindings safely without crashing
func TestInteractiveImports438_LiveReadOnlyBindingsAndSemantics(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	_ = reg.RegisterPackage("counter-a", map[string]string{
		"package.json": `{"name":"counter-a","type":"module","exports":"./index.mjs"}`,
		"index.mjs": `
			export let count = 0;
			export function inc(by = 1) { count += by; return count; }
			export default "default-a";
			const kebab = "kebab-val";
			export { kebab as "kebab-key" };
		`,
	})
	_ = reg.RegisterPackage("counter-b", map[string]string{
		"package.json": `{"name":"counter-b","type":"module","exports":"./index.mjs"}`,
		"index.mjs": `
			export let count = 100;
			export function inc() { count += 10; return count; }
			export default "default-b";
		`,
	})
	_ = reg.RegisterPackage("side-fx", map[string]string{
		"package.json": `{"name":"side-fx","type":"module","exports":"./index.mjs"}`,
		"index.mjs":    `globalThis.__sideFxRan = (globalThis.__sideFxRan || 0) + 1;`,
	})
	_ = reg.RegisterPackage("cjs-mod", map[string]string{
		"package.json": `{"name":"cjs-mod","main":"./index.cjs"}`,
		"index.cjs":    `exports.known = 42; exports["dyn" + "Only"] = 99;`,
	})

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	// 1. All import forms + live binding update in SAME turn + trailing expression + _ / _1
	res1 := mustEval(t, r, `
		import defA, { count, inc as bump, "kebab-key" as kebabVal } from "counter-a";
		import * as nsA from "counter-a";
		import "side-fx";
		const before = count;
		const nsBefore = nsA.count;
		bump(3);
		({
			defA,
			kebabVal,
			before,
			after: count,
			nsBefore,
			nsAfter: nsA.count,
			sideFx: globalThis.__sideFxRan,
		})
	`, nil)
	m1 := res1.Value.(map[string]any)
	if m1["defA"] != "default-a" || m1["kebabVal"] != "kebab-val" || m1["before"] != int64(0) ||
		m1["after"] != int64(3) || m1["nsBefore"] != int64(0) || m1["nsAfter"] != int64(3) || m1["sideFx"] != int64(1) {
		t.Fatalf("turn 1 live bindings mismatch: %#v", m1)
	}

	// 2. Subsequent turn sees live updates & _ history preserved!
	res2 := mustEval(t, r, `
		bump(4);
		({ count, nsCount: nsA.count, prevAfter: _.after, histAfter: _1.after })
	`, nil)
	m2 := res2.Value.(map[string]any)
	if m2["count"] != int64(7) || m2["nsCount"] != int64(7) || m2["prevAfter"] != int64(3) || m2["histAfter"] != int64(3) {
		t.Fatalf("turn 2 live cross-turn mismatch: %#v", m2)
	}

	// 3. Reassignment to live binding throws TypeError and preserves value
	_, errAssign := r.Eval(t.Context(), `count = 99;`, nil)
	if errAssign == nil || !strings.Contains(errAssign.Error(), "TypeError") || !strings.Contains(errAssign.Error(), "constant variable") {
		t.Fatalf("assigning to live binding err = %v, want TypeError", errAssign)
	}
	if got := mustEval(t, r, `count`, nil).Value; got != int64(7) {
		t.Fatalf("count mutated after failed assignment: %v", got)
	}
	// Namespace binding is also read-only
	if _, err := r.Eval(t.Context(), `nsA = {};`, nil); err == nil || !strings.Contains(err.Error(), "TypeError") {
		t.Fatalf("assigning to namespace binding err = %v, want TypeError", err)
	}

	// 4. Import-only turn has HasResult == false; top-level return + await + default+* as ns work
	resImportOnly := mustEval(t, r, `import defOnly from "counter-a";`, nil)
	if resImportOnly.HasResult {
		t.Fatalf("import-only turn should have HasResult=false, got %+v", resImportOnly)
	}
	resRet := mustEval(t, r, `
		"use strict";
		import defB, * as nsB from "counter-b";
		const extra = await Promise.resolve(5);
		return defB + ":" + (nsB.count + extra);
	`, nil)
	if !resRet.HasResult || resRet.Value != "default-b:105" {
		t.Fatalf("top-level return + await + import mismatch: %+v", resRet)
	}

	// 5. Line & column preservation when body throws after multi-line import
	_, errLine := r.Eval(t.Context(), "import {\n  count as cLine\n} from \"counter-a\";\nthrow new Error(\"line4-boom\")", nil)
	var ev *EvalError
	if !errors.As(errLine, &ev) || ev.Kind != ErrKindRuntime || ev.Line != 4 {
		t.Fatalf("line mapping after multi-line import: got %+v (err=%v), want line 4", ev, errLine)
	}

	// 6. Re-importing in a LATER interactive turn cleanly updates the live binding!
	resReimport := mustEval(t, r, `
		import { count, inc as bump } from "counter-b";
		const b0 = count;
		bump();
		({ b0, b1: count })
	`, nil)
	mr := resReimport.Value.(map[string]any)
	if mr["b0"] != int64(100) || mr["b1"] != int64(110) {
		t.Fatalf("later-turn re-import live binding mismatch: %#v", mr)
	}

	// 7. InspectBindings handles live import bindings safely without crashing or faking restorability
	snaps, err := r.InspectBindings(SnapshotOptions{})
	if err != nil {
		t.Fatalf("InspectBindings with live imports failed: %v", err)
	}
	foundCount := false
	for _, s := range snaps {
		if s.Name == "count" {
			foundCount = true
			if s.Restorable || s.UnarchivedReason != "live_import_binding" || s.TypeSummary != "number" {
				t.Fatalf("unexpected live binding snapshot: %+v", s)
			}
		}
	}
	if !foundCount {
		t.Fatalf("live binding 'count' missing from InspectBindings: %+v", snaps)
	}

	// 8. Later-turn `let` cleanly replaces a prior live binding with a mutable slot
	if got := mustEval(t, r, `let count = 500; count += 1; count`, nil).Value; got != int64(501) {
		t.Fatalf("replacing live binding with let failed: %v", got)
	}

	// 9. Duplicate bindings within the SAME turn -> SyntaxError BEFORE any execution!
	dupCases := []string{
		`globalThis.__dupRan = true; import { count as dupX } from "counter-a"; import { count as dupX } from "counter-b";`,
		`import dupY, { count as dupY } from "counter-a";`,
		`import { count as dupZ } from "counter-a"; const dupZ = 1;`,
		`import { count as dupW } from "counter-a"; var dupW = 1;`,
		`import { count as dupF } from "counter-a"; function dupF() {}`,
		`import { count as dupC } from "counter-a"; class dupC {}`,
	}
	for _, code := range dupCases {
		_, err := r.Eval(t.Context(), code, nil)
		if !errors.As(err, &ev) || ev.Kind != ErrKindSyntax {
			t.Fatalf("duplicate binding %q: got %v, want SyntaxError", code, err)
		}
	}
	if got := mustEval(t, r, `typeof globalThis.__dupRan`, nil).Value; got != "undefined" {
		t.Fatalf("duplicate binding turn executed body! __dupRan=%v", got)
	}

	// 10. Failed import commits ZERO partial bindings (missing module AND missing export)!
	if _, err := r.Eval(t.Context(), `
		var shouldNotCommit = 1;
		import { count as partialA } from "counter-a";
		import { nope } from "does-not-exist";
	`, nil); !errors.Is(err, modules.ErrModuleNotFound) {
		t.Fatalf("missing module err = %v, want ErrModuleNotFound", err)
	}
	if _, err := r.Eval(t.Context(), `
		import { count as partialB } from "counter-a";
		import { missingExport } from "counter-b";
	`, nil); err == nil || !strings.Contains(err.Error(), "SyntaxError") {
		t.Fatalf("missing ESM export err = %v, want SyntaxError", err)
	}
	// Missing CJS dynamic export at top-level import gives CommonJS default-import hint!
	if _, err := r.Eval(t.Context(), `
		import { count as partialC } from "counter-a";
		import { dynOnly } from "cjs-mod";
	`, nil); err == nil || !strings.Contains(err.Error(), "CommonJS module") || !strings.Contains(err.Error(), "import pkg from 'cjs-mod'") {
		t.Fatalf("missing CJS export err = %v, want CommonJS default-import hint", err)
	}
	resZeroPartial := mustEval(t, r, `({
		a: typeof partialA,
		b: typeof partialB,
		c: typeof partialC,
		v: typeof shouldNotCommit,
	})`, nil)
	mz := resZeroPartial.Value.(map[string]any)
	if mz["a"] != "undefined" || mz["b"] != "undefined" || mz["c"] != "undefined" || mz["v"] != "undefined" {
		t.Fatalf("failed import leaked partial bindings: %#v", mz)
	}

	// 11. Non-top-level imports and top-level exports rejected with SyntaxError
	badSyntax := []string{
		`{ import { count as blk } from "counter-a"; }`,
		`if (true) import { count as ifc } from "counter-a";`,
		"if (true)\nimport { count as ifnl } from \"counter-a\";\nconst afterIf = 1;",
		`lbl: import { count as lb } from "counter-a";`,
		`function f() { import { count as fn } from "counter-a"; }`,
		`export const nope = 1;`,
		`import { count as ok } from "counter-a"; export default ok;`,
	}
	for _, code := range badSyntax {
		_, err := r.Eval(t.Context(), code, nil)
		if !errors.As(err, &ev) || ev.Kind != ErrKindSyntax {
			t.Fatalf("invalid syntax %q: got %v, want SyntaxError", code, err)
		}
	}
}

// TestBuiltinSourceRegistration_SingleInitAndAntiHijack verifies #370's
// RegisterBuiltinSource hook:
//   - Both "node:<name>" and bare "<name>" across ESM import and CJS require
//     resolve to ONE canonical single-init instance with full named ESM exports.
//   - An untrusted "/node_modules/<name>" package can NEVER hijack "node:<name>".
func TestBuiltinSourceRegistration_SingleInitAndAntiHijack(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterBuiltinSource("node:path", []byte(`
		globalThis.__pathBuiltinInits = (globalThis.__pathBuiltinInits || 0) + 1;
		const api = {};
		Object.assign(api, {
			sep: "/",
			join(...parts) { return parts.join("/"); },
		});
		module.exports = api;
	`)); err != nil {
		t.Fatalf("RegisterBuiltinSource(node:path): %v", err)
	}
	// Attempt to shadow "path" via untrusted /node_modules/path:
	if err := reg.RegisterPackage("path", map[string]string{
		"package.json": `{"name":"path","main":"./index.js"}`,
		"index.js":     `module.exports = { sep: "HIJACKED", join() { return "HIJACKED"; } };`,
	}); err != nil {
		t.Fatalf("RegisterPackage(path): %v", err)
	}
	// Attempt to hijack unmounted "node:events" via /node_modules/events:
	if err := reg.RegisterPackage("events", map[string]string{
		"package.json": `{"name":"events","main":"./index.js"}`,
		"index.js":     `module.exports = { hijacked: true };`,
	}); err != nil {
		t.Fatalf("RegisterPackage(events): %v", err)
	}

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	res := mustEval(t, r, `
		import pathDef, { join, sep } from "node:path";
		import barePathDef, { join as bareJoin } from "path";
		const reqNode = require("node:path");
		const reqBare = require("path");
		({
			inits: globalThis.__pathBuiltinInits,
			sep,
			joined: join("a", "b"),
			bareJoined: bareJoin("c", "d"),
			allSame: pathDef === barePathDef && pathDef === reqNode && reqNode === reqBare,
		})
	`, nil)
	m := res.Value.(map[string]any)
	if m["inits"] != int64(1) || m["sep"] != "/" || m["joined"] != "a/b" || m["bareJoined"] != "c/d" || m["allSame"] != true {
		t.Fatalf("RegisterBuiltinSource mismatch: %#v", m)
	}

	// Untrusted /node_modules/events must NOT hijack explicit "node:events"
	if _, err := r.Eval(t.Context(), `await import("node:events")`, nil); !errors.Is(err, ErrCapabilityNotFound) {
		t.Fatalf("unmounted node:events err = %v, want ErrCapabilityNotFound", err)
	}
}
