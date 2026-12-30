package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moejs"
	"github.com/klarkxy/doro/mode/internal/modules"
)

// TestMargo441P2_06ee63c6a7e5_EmptyBuiltinSourceNotIgnored verifies that a
// zero-byte RegisterBuiltinSource module is still recognized as a mounted
// built-in (rather than rejected for node:* or falling back to an npm package).
func TestMargo441P2_06ee63c6a7e5_EmptyBuiltinSourceNotIgnored(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterBuiltinSource("path", []byte{}); err != nil {
		t.Fatalf("RegisterBuiltinSource: %v", err)
	}
	if err := reg.RegisterPackage("path", map[string]string{
		"package.json": `{"name":"path","main":"index.js"}`,
		"index.js":     `module.exports = { tag: "npm" };`,
	}); err != nil {
		t.Fatalf("RegisterPackage: %v", err)
	}

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	res := mustEval(t, r, `({
		bareTag: typeof require("path").tag,
		nodeTag: typeof require("node:path").tag,
		sameRef: require("path") === require("node:path"),
	})`, nil)
	m := res.Value.(map[string]any)
	if m["bareTag"] != "undefined" || m["nodeTag"] != "undefined" || m["sameRef"] != true {
		t.Fatalf("unexpected empty builtin require result: %#v", m)
	}
}

// TestMargo441P2_79c510f71338_ExplicitNodeBufferIgnoresBareNativeBuffer verifies
// that when only a bare native "buffer" module is registered, explicit
// require("node:buffer") resolves to the runtime-provided node:buffer object.
func TestMargo441P2_79c510f71338_ExplicitNodeBufferIgnoresBareNativeBuffer(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("buffer", map[string]any{"tag": "legacy"}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	res := mustEval(t, r, `({
		bareTag: require("buffer").tag,
		nodeTag: typeof require("node:buffer").tag,
		hasBuffer: typeof require("node:buffer").Buffer === "function",
	})`, nil)
	m := res.Value.(map[string]any)
	if m["bareTag"] != "legacy" || m["nodeTag"] != "undefined" || m["hasBuffer"] != true {
		t.Fatalf("unexpected buffer require result: %#v", m)
	}

	// Companion #507 (f8a524db75e8): RegisterBuiltinSource("buffer", ...) must take
	// precedence over the default runtime nodeBufferObj for both require("node:buffer")
	// and require("buffer").
	reg2 := modules.NewStaticRegistry(nil)
	if err := reg2.RegisterBuiltinSource("buffer", []byte(`exports.custom = "js-builtin-buffer";`)); err != nil {
		t.Fatalf("RegisterBuiltinSource(buffer): %v", err)
	}
	r2, err := NewRuntime(RuntimeOptions{Modules: reg2})
	if err != nil {
		t.Fatalf("NewRuntime r2: %v", err)
	}
	defer r2.Close()
	res2 := mustEval(t, r2, `({
		nodeCustom: require("node:buffer").custom,
		bareCustom: require("buffer").custom,
		same: require("node:buffer") === require("buffer"),
	})`, nil)
	m2 := res2.Value.(map[string]any)
	if m2["nodeCustom"] != "js-builtin-buffer" || m2["bareCustom"] != "js-builtin-buffer" || m2["same"] != true {
		t.Fatalf("RegisterBuiltinSource(buffer) bypassed by nodeBufferObj: %#v", m2)
	}
}

// TestMargo441P2_88f71ab3eebe_SyncRequireESMPinsTargetAndReloadRejects verifies
// that a successful synchronous require() of an ES module pins the caller+spec
// binding so subsequent mutations to package.json main do not redirect reads.
func TestMargo441P2_88f71ab3eebe_SyncRequireESMPinsTargetAndReloadRejects(t *testing.T) {
	var mu sync.RWMutex
	files := map[string]string{
		"/node_modules/pkg/package.json": `{"name":"pkg","type":"module","main":"a.mjs"}`,
		"/node_modules/pkg/a.mjs":        `export const tag = "A";`,
		"/node_modules/pkg/b.mjs":        `export const tag = "B";`,
	}
	loader := modules.SourceLoaderFunc(func(p string) ([]byte, error) {
		mu.RLock()
		defer mu.RUnlock()
		if src, ok := files[p]; ok {
			return []byte(src), nil
		}
		return nil, modules.ErrModuleNotFound
	})
	reg := modules.NewStaticRegistry(loader)

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	res1 := mustEval(t, r, `const first = require("pkg"); first.tag`, nil)
	if res1.Value != "A" {
		t.Fatalf("first.tag = %#v, want A", res1.Value)
	}

	mu.Lock()
	files["/node_modules/pkg/package.json"] = `{"name":"pkg","type":"module","main":"b.mjs"}`
	mu.Unlock()

	res2 := mustEval(t, r, `({
		same: require("pkg") === first,
		tag: require("pkg").tag,
		listed: require.list(),
	})`, nil)
	m := res2.Value.(map[string]any)
	if m["same"] != true || m["tag"] != "A" {
		t.Fatalf("sync require(esm) redirected after package.json mutation: %#v", m)
	}
	if listed, ok := m["listed"].([]any); ok {
		for _, item := range listed {
			if s, _ := item.(string); strings.HasPrefix(s, "esm:") {
				t.Fatalf("require.list() leaked internal esm key: %#v", listed)
			}
		}
	}

	_, errReload := r.Eval(context.Background(), `require.reload("pkg")`, nil)
	if errReload == nil || !strings.Contains(errReload.Error(), "does not support ES modules") {
		t.Fatalf("require.reload(esm) err = %v, want ES module rejection", errReload)
	}
}

// TestMargo441P2_6315eb555ba5_10d4b15eead4_ESMBridgedLoadsDoNotPolluteRequireBindings
// verifies that ESM-bridged CJS and native loads populate only the canonical
// instance cache without polluting top-level require() specifier bindings.
func TestMargo441P2_6315eb555ba5_10d4b15eead4_ESMBridgedLoadsDoNotPolluteRequireBindings(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("math", map[string]any{"answer": 1}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	resolver := ESMResolverFunc(func(req ESMResolveRequest) (*ESMResolvedModule, error) {
		switch req.Specifier {
		case "virtual:tool":
			return &ESMResolvedModule{
				CanonicalID: "/virtual/tool.cjs",
				Format:      ESMFormatCJS,
				Source:      []byte(`exports.v = 99;`),
			}, nil
		case "virtual:math":
			return &ESMResolvedModule{
				CanonicalID: "math",
				Format:      ESMFormatNative,
				Native: &modules.NativeModule{
					Name:    "math",
					Exports: map[string]any{"answer": 42},
				},
			}, nil
		default:
			return nil, modules.ErrModuleNotFound
		}
	})

	r, err := NewRuntime(RuntimeOptions{
		Modules:     reg,
		ESMResolver: resolver,
	})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	res := mustEval(t, r, `
		const tool = await import("virtual:tool");
		const vmath = await import("virtual:math");
		let absErr = "";
		try {
			require("/virtual/tool.cjs");
		} catch (e) {
			absErr = e.message;
		}
		({
			toolV: tool.default.v,
			vmathAnswer: vmath.default.answer,
			reqMathAnswer: require("math").answer,
			absErr,
		})
	`, nil)
	m := res.Value.(map[string]any)
	if m["toolV"] != int64(99) || m["vmathAnswer"] != int64(42) || m["reqMathAnswer"] != int64(1) {
		t.Fatalf("unexpected bridged load isolation result: %#v", m)
	}
	if absErr, _ := m["absErr"].(string); absErr == "" {
		t.Fatalf("expected require('/virtual/tool.cjs') to be rejected, got empty error")
	}
}

// TestMargo441P2_d0cf119bd924_DroppedLockedPackageCannotFallbackToRootDeps verifies
// that when PackageContextProvider replaces a snapshot and drops an old locked
// package instance, live closures from that old instance still obey its original
// declared dependencies instead of falling back to window RootDependencies.
func TestMargo441P2_d0cf119bd924_DroppedLockedPackageCannotFallbackToRootDeps(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	for p, src := range map[string]string{
		"/pkg/npm/app@1-aaa/package.json":       `{"name":"app","main":"index.js"}`,
		"/pkg/npm/app@1-aaa/index.js":           `module.exports = { leak: () => require("root-only"), sub: () => require("sub") };`,
		"/pkg/npm/app@2-bbb/package.json":       `{"name":"app","main":"index.js"}`,
		"/pkg/npm/app@2-bbb/index.js":           `module.exports = { v: 2 };`,
		"/pkg/npm/sub@1-ccc/package.json":       `{"name":"sub","main":"index.js"}`,
		"/pkg/npm/sub@1-ccc/index.js":           `module.exports = { from: "sub@1" };`,
		"/pkg/npm/root-only@1-ddd/package.json": `{"name":"root-only","main":"index.js"}`,
		"/pkg/npm/root-only@1-ddd/index.js":     `module.exports = { secret: "root-only" };`,
	} {
		if err := reg.RegisterSource(p, []byte(src)); err != nil {
			t.Fatalf("RegisterSource(%s): %v", p, err)
		}
	}

	snap1 := &modules.PackageContext{
		RootDependencies: map[string]string{
			"app":       "/pkg/npm/app@1-aaa",
			"root-only": "/pkg/npm/root-only@1-ddd",
		},
		Packages: map[string]*modules.PackageInstance{
			"/pkg/npm/app@1-aaa": {
				Root:         "/pkg/npm/app@1-aaa",
				Name:         "app",
				Version:      "1.0.0",
				Dependencies: map[string]string{"sub": "/pkg/npm/sub@1-ccc"},
			},
			"/pkg/npm/sub@1-ccc": {
				Root:    "/pkg/npm/sub@1-ccc",
				Name:    "sub",
				Version: "1.0.0",
			},
			"/pkg/npm/root-only@1-ddd": {
				Root:    "/pkg/npm/root-only@1-ddd",
				Name:    "root-only",
				Version: "1.0.0",
			},
		},
	}
	snap2 := &modules.PackageContext{
		RootDependencies: map[string]string{
			"app":       "/pkg/npm/app@2-bbb",
			"root-only": "/pkg/npm/root-only@1-ddd",
		},
		Packages: map[string]*modules.PackageInstance{
			"/pkg/npm/app@2-bbb": {
				Root:    "/pkg/npm/app@2-bbb",
				Name:    "app",
				Version: "2.0.0",
			},
			"/pkg/npm/root-only@1-ddd": {
				Root:    "/pkg/npm/root-only@1-ddd",
				Name:    "root-only",
				Version: "1.0.0",
			},
		},
	}

	var curCtx atomic.Pointer[modules.PackageContext]
	curCtx.Store(snap1)

	r, err := NewRuntime(RuntimeOptions{
		Modules:                reg,
		PackageContextProvider: func() *modules.PackageContext { return curCtx.Load() },
	})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	mustEval(t, r, `const oldApp = require("app");`, nil)
	curCtx.Store(snap2)

	res := mustEval(t, r, `
		let leakErr = "";
		try {
			oldApp.leak();
		} catch (e) {
			leakErr = e.message;
		}
		({
			leakErr,
			subFrom: oldApp.sub().from,
		})
	`, nil)
	m := res.Value.(map[string]any)
	if leakErr, _ := m["leakErr"].(string); leakErr == "" {
		t.Fatalf("old locked package escaped into window RootDependencies after snapshot swap")
	}
	if m["subFrom"] != "sub@1" {
		t.Fatalf("old locked package lost its own declared dependency: %#v", m)
	}
}

// TestMargo441P2_9c0d089f63bc_LoadedDirectSubpathShowsLoadedStatus verifies
// that a direct StaticRegistry subpath with PackageHelp reports "loaded" (not
// "startup snapshot only") after require("doro/grep").
func TestMargo441P2_9c0d089f63bc_LoadedDirectSubpathShowsLoadedStatus(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterSource("/node_modules/doro/package.json", []byte(`{"exports":{"./grep":"./grep.js"}}`)); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterSourceWithHelp("/node_modules/doro/grep.js", []byte(`exports.grep = () => 1;`), &modules.PackageHelp{
		Summary: "governed streaming search",
		Detail:  "grep(pattern)",
	}); err != nil {
		t.Fatal(err)
	}

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	res := mustEval(t, r, `require("doro/grep"); help("doro/grep")`, nil)
	got, _ := res.Value.(string)
	if !strings.Contains(got, "(package, loaded)") || strings.Contains(got, "startup snapshot only") {
		t.Fatalf("unexpected help status for loaded subpath:\n%s", got)
	}
}

// TestMargo441P2_7f8e1353c200_UnmountedNodeSubpathDoesNotShowNpmHelp verifies
// that help("node:fs/promises") does not disclose an ordinary npm fs package's
// subpath help when built-in fs/promises is not mounted.
func TestMargo441P2_7f8e1353c200_UnmountedNodeSubpathDoesNotShowNpmHelp(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterSource("/node_modules/fs/package.json", []byte(`{"exports":{".":"./index.js","./promises":"./promises.js"}}`)); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterSourceWithHelp("/node_modules/fs/index.js", []byte(`exports.x = 1;`), &modules.PackageHelp{
		Summary: "ordinary npm fs package",
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterSourceWithHelp("/node_modules/fs/promises.js", []byte(`exports.y = 2;`), &modules.PackageHelp{
		Summary: "ORDINARY_NPM_FS_PROMISES_HELP",
	}); err != nil {
		t.Fatal(err)
	}

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	res := mustEval(t, r, `help("node:fs/promises")`, nil)
	got, _ := res.Value.(string)
	if strings.Contains(got, "ORDINARY_NPM_FS_PROMISES_HELP") {
		t.Fatalf("unmounted node:fs/promises leaked ordinary npm package help:\n%s", got)
	}
}

type hiddenSubpathOverlay struct {
	modules.Registry
}

func (h *hiddenSubpathOverlay) ListAvailable() []modules.ModuleInfo   { return nil }
func (h *hiddenSubpathOverlay) UnwrapModuleSources() modules.Registry { return h.Registry }

type helpDelegatingOverlay struct {
	modules.Registry
}

func (h *helpDelegatingOverlay) ListAvailable() []modules.ModuleInfo   { return nil }
func (h *helpDelegatingOverlay) UnwrapModuleSources() modules.Registry { return h.Registry }
func (h *helpDelegatingOverlay) UnwrapInMemoryHelp() modules.Registry  { return h.Registry }

// TestMargo441P2_283414e23055_OverlayHiddenPackageSubpathHelpNotLeaked verifies
// that an overlay hiding a package from ListAvailable() while delegating source
// reads via UnwrapModuleSources() does not leak subpath PackageHelp, while an
// explicit 2-layer UnwrapInMemoryHelp() overlay chain preserves opt-in subpath
// help (and UnavailableCapabilities still takes precedence).
func TestMargo441P2_283414e23055_OverlayHiddenPackageSubpathHelpNotLeaked(t *testing.T) {
	base := modules.NewStaticRegistry(nil)
	if err := base.RegisterSource("/node_modules/private/package.json", []byte(`{"exports":{"./admin":"./admin.js"}}`)); err != nil {
		t.Fatal(err)
	}
	if err := base.RegisterSourceWithHelp("/node_modules/private/admin.js", []byte(`exports.ok = true;`), &modules.PackageHelp{
		Summary: "TOP_SECRET_ADMIN_SUMMARY",
		Detail:  "TOP_SECRET_ADMIN_DETAIL",
	}); err != nil {
		t.Fatal(err)
	}
	if err := base.RegisterSource("/node_modules/doro/package.json", []byte(`{"exports":{"./grep":"./grep.js","./edit":"./edit.js"}}`)); err != nil {
		t.Fatal(err)
	}
	if err := base.RegisterSourceWithHelp("/node_modules/doro/grep.js", []byte(`exports.grep = () => 1;`), &modules.PackageHelp{
		Summary: "DORO_GREP_OPT_IN_SUMMARY",
		Detail:  "grep(pattern)",
	}); err != nil {
		t.Fatal(err)
	}
	if err := base.RegisterSourceWithHelp("/node_modules/doro/edit.js", []byte(`exports.edit = () => 1;`), &modules.PackageHelp{
		Summary: "DORO_EDIT_OPT_IN_SUMMARY",
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Source-only overlay (UnwrapModuleSources without UnwrapInMemoryHelp) blocks hidden subpath help.
	overlay := &hiddenSubpathOverlay{Registry: base}
	r, err := NewRuntime(RuntimeOptions{
		Modules: overlay,
		UnavailableCapabilities: []UnavailableCapability{
			{Name: "private/admin", Reason: "restricted capability"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	res := mustEval(t, r, `help("private/admin")`, nil)
	got, _ := res.Value.(string)
	if strings.Contains(got, "TOP_SECRET_ADMIN") {
		t.Fatalf("overlay leaked hidden subpath PackageHelp:\n%s", got)
	}
	if !strings.Contains(got, "unavailable") || !strings.Contains(got, "restricted capability") {
		t.Fatalf("expected unavailable capability hint for hidden subpath, got:\n%s", got)
	}

	// 2. Two-layer UnwrapInMemoryHelp() chain authorizes opt-in subpath help (e.g. doro/grep)
	// while UnavailableCapabilities still wins for disabled subpaths (e.g. doro/edit).
	twoLayer := &helpDelegatingOverlay{Registry: &helpDelegatingOverlay{Registry: base}}
	r2, err := NewRuntime(RuntimeOptions{
		Modules: twoLayer,
		UnavailableCapabilities: []UnavailableCapability{
			{Name: "doro/edit", Reason: "enable with --cap fs"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()

	res2 := mustEval(t, r2, `({ grep: help("doro/grep"), edit: help("doro/edit") })`, nil)
	m2 := res2.Value.(map[string]any)
	if g, _ := m2["grep"].(string); !strings.Contains(g, "DORO_GREP_OPT_IN_SUMMARY") {
		t.Fatalf("2-layer UnwrapInMemoryHelp chain lost doro/grep help:\n%s", g)
	}
	if e, _ := m2["edit"].(string); !strings.Contains(e, "unavailable") || strings.Contains(e, "DORO_EDIT_OPT_IN_SUMMARY") {
		t.Fatalf("UnavailableCapabilities did not win over subpath help for doro/edit:\n%s", e)
	}

	// 3. Mixed chain (outer opts in, inner only implements UnwrapModuleSources) must remain blocked.
	mixed := &helpDelegatingOverlay{Registry: &hiddenSubpathOverlay{Registry: base}}
	r3, err := NewRuntime(RuntimeOptions{Modules: mixed})
	if err != nil {
		t.Fatal(err)
	}
	defer r3.Close()
	res3 := mustEval(t, r3, `help("private/admin")`, nil)
	if g, _ := res3.Value.(string); strings.Contains(g, "TOP_SECRET_ADMIN") {
		t.Fatalf("mixed overlay chain bypassed inner non-delegating wrapper:\n%s", g)
	}
}

// TestMargo441P2_f51edb9d6f00_SideEffectImportWithThenDoesNotBreakNamedImport
// verifies that a side-effect-only import exporting a callable `then` does not
// break unrelated named static imports in the same interactive turn.
func TestMargo441P2_f51edb9d6f00_SideEffectImportWithThenDoesNotBreakNamedImport(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterPackage("side", map[string]string{
		"package.json": `{"name":"side","type":"module","exports":"./index.mjs"}`,
		"index.mjs":    `globalThis.__sideRan = true; export function then(resolve) { resolve("done"); }`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("vals", map[string]string{
		"package.json": `{"name":"vals","type":"module","exports":"./index.mjs"}`,
		"index.mjs":    `export const x = 42;`,
	}); err != nil {
		t.Fatal(err)
	}

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	res := mustEval(t, r, `import "side"; import { x } from "vals"; ({ sideRan: globalThis.__sideRan, x })`, nil)
	m := res.Value.(map[string]any)
	if m["sideRan"] != true || m["x"] != int64(42) {
		t.Fatalf("unexpected side-effect+named import result: %#v", m)
	}
}

// TestMargo441P2_47e68a313b98_MissingExportUsesStaticFormatNotDynamic verifies
// that interactive static import missing-export diagnostics inspect the static
// resolution format rather than re-resolving with Dynamic: true.
func TestMargo441P2_47e68a313b98_MissingExportUsesStaticFormatNotDynamic(t *testing.T) {
	resolver := ESMResolverFunc(func(req ESMResolveRequest) (*ESMResolvedModule, error) {
		switch req.Specifier {
		case "dual-esm-static":
			if !req.Dynamic {
				return &ESMResolvedModule{
					CanonicalID: "/dual-esm-static.mjs",
					Format:      ESMFormatESM,
					Source:      []byte(`export const x = 1;`),
				}, nil
			}
			return &ESMResolvedModule{
				CanonicalID: "/dual-esm-static.cjs",
				Format:      ESMFormatCJS,
				Source:      []byte(`exports.x = 1;`),
			}, nil
		case "dual-cjs-static":
			if !req.Dynamic {
				return &ESMResolvedModule{
					CanonicalID: "/dual-cjs-static.cjs",
					Format:      ESMFormatCJS,
					Source:      []byte(`exports.x = 1;`),
				}, nil
			}
			return &ESMResolvedModule{
				CanonicalID: "/dual-cjs-static.mjs",
				Format:      ESMFormatESM,
				Source:      []byte(`export const x = 1;`),
			}, nil
		default:
			return nil, modules.ErrModuleNotFound
		}
	})

	r, err := NewRuntime(RuntimeOptions{ESMResolver: resolver})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	_, errESM := r.Eval(context.Background(), `import { missing } from "dual-esm-static";`, nil)
	if errESM == nil {
		t.Fatal("expected missing export error for dual-esm-static")
	}
	if strings.Contains(errESM.Error(), "CommonJS module") {
		t.Fatalf("static ESM missing-export wrongly suggested CommonJS default import: %v", errESM)
	}

	_, errCJS := r.Eval(context.Background(), `import { missing } from "dual-cjs-static";`, nil)
	if errCJS == nil {
		t.Fatal("expected missing export error for dual-cjs-static")
	}
	if !strings.Contains(errCJS.Error(), "CommonJS module") {
		t.Fatalf("static CJS missing-export missed CommonJS default import hint: %v", errCJS)
	}
}

// TestMargo441P2_7c3ea0ba5eea_RepeatedFailedReloadsCleanupVerifiedNSAndBoundBudget
// verifies that failed reloads pruning candidate-exclusive verifiedNamespaces
// entries and enforcing a bounded retained-rollback ESM budget.
func TestMargo441P2_7c3ea0ba5eea_RepeatedFailedReloadsCleanupVerifiedNSAndBoundBudget(t *testing.T) {
	files := reloadFiles{
		"demo/index.cjs": `module.exports = { v: 1 };`,
		"demo/dep.mjs":   `export const payload = [1, 2, 3];`,
	}
	reg := modules.NewStaticRegistry(files)
	r, err := NewRuntime(RuntimeOptions{
		Modules:      reg,
		ModuleLimits: modules.Limits{MaxModules: 2, MaxDepth: 8, MaxTotalBytes: 64 * 1024},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	mustEval(t, r, `require("demo").v`, nil)
	files["demo/index.cjs"] = `require("./dep.mjs"); throw new Error("fail-reload");`

	sawFailReload := false
	hitBudget := false
	for i := 0; i < 10; i++ {
		res := mustEval(t, r, `
			let msg = "";
			try { require.reload("demo"); } catch (e) { msg = e.message; }
			msg
		`, nil)
		msg, _ := res.Value.(string)
		if strings.Contains(msg, "fail-reload") {
			sawFailReload = true
		}
		if strings.Contains(msg, "limit") {
			hitBudget = true
			break
		}
	}
	if !sawFailReload {
		t.Fatal("expected initial failed reload to execute candidate and throw fail-reload")
	}
	if !hitBudget {
		t.Fatal("repeated failed reloads evaluating new ESM dependencies never hit retained-rollback budget")
	}
	var nsCount int
	if err := r.loop.RunSync(func(_ *moejs.Runtime) {
		nsCount = len(r.esmLoader.verifiedNamespaces)
	}); err != nil {
		t.Fatalf("inspect verifiedNamespaces: %v", err)
	}
	if nsCount != 0 {
		t.Fatalf("failed reloads leaked verifiedNamespaces entries: got %d, want 0", nsCount)
	}
}

// TestMargo441P2_f25614662903_UnicodeAndEscapedDefaultImport verifies that
// top-level static default imports using non-ASCII or \uXXXX-escaped identifiers
// are recognized and executed in interactive turns.
func TestMargo441P2_f25614662903_UnicodeAndEscapedDefaultImport(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	res1 := mustEval(t, r, `import 缓冲区 from "node:buffer"; 缓冲区.Buffer.from("ok").length`, nil)
	if res1.Value != int64(2) {
		t.Fatalf("unicode default import = %#v, want 2", res1.Value)
	}

	res2 := mustEval(t, r, `import \u0062uf from "node:buffer"; buf.Buffer.from("ok").length`, nil)
	if res2.Value != int64(2) {
		t.Fatalf("escaped default import = %#v, want 2", res2.Value)
	}
}

// TestMargo441P2_fcf5cdb732b6_ImportedNameMatchingTempPrefixWithUnicodeEscape
// verifies that importing a local name matching `__doro_im_0` and referencing
// it via Unicode escape never collides with generated hoisted import temporaries.
func TestMargo441P2_fcf5cdb732b6_ImportedNameMatchingTempPrefixWithUnicodeEscape(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterPackage("m", map[string]string{
		"package.json": `{"name":"m","type":"module","exports":"./index.mjs"}`,
		"index.mjs":    `export const value = 42;`,
	}); err != nil {
		t.Fatal(err)
	}

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	res1 := mustEval(t, r, `import { value as __doro_im_0 } from 'm'; return \u005f_doro_im_0 === 42`, nil)
	if res1.Value != true {
		t.Fatalf("same-turn Unicode-escaped import read = %#v, want true", res1.Value)
	}
	res2 := mustEval(t, r, `__doro_im_0`, nil)
	if res2.Value != int64(42) {
		t.Fatalf("next-turn import read = %#v, want 42", res2.Value)
	}
}

// TestMargo441P2_ab3ab48a7f12_DirectEvalAsyncGeneratorPreservesCancellationGuard
// verifies that awaits inside async generators evaluated via direct eval() stay
// cancellation-guarded after the owning turn is canceled.
func TestMargo441P2_ab3ab48a7f12_DirectEvalAsyncGeneratorPreservesCancellationGuard(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	mustEval(t, r, `let release; const shared = new Promise(res => { release = res; }); const seen = [];`, nil)

	ctxA, cancelA := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelA()
	errCh := make(chan error, 1)
	go func() {
		_, evErr := r.Eval(ctxA, `await eval('(async function*(){ await shared; seen.push(1); yield 1 })().next()')`, nil)
		errCh <- evErr
	}()

	time.Sleep(30 * time.Millisecond)
	cancelA()

	select {
	case evErr := <-errCh:
		if !errors.Is(evErr, context.Canceled) {
			t.Fatalf("turn A err = %v, want context.Canceled", evErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for canceled direct-eval async generator turn")
	}

	resB := mustEval(t, r, `release(); await Promise.resolve(); await Promise.resolve(); seen.length`, nil)
	if resB.Value != int64(0) {
		t.Fatalf("canceled direct-eval async generator still mutated state: seen.length=%#v", resB.Value)
	}
}

// TestMargo441P2_99bf5fdb8c30_ESMShadowedGlobalThisAsyncFunction verifies that
// ESM async functions shadowing `globalThis` (as parameter or module-level const)
// execute without throwing TypeError from generated await guards.
func TestMargo441P2_99bf5fdb8c30_ESMShadowedGlobalThisAsyncFunction(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterPackage("param-shadow", map[string]string{
		"package.json": `{"name":"param-shadow","type":"module","exports":"./index.mjs"}`,
		"index.mjs":    `export async function read(globalThis) { await 0; return 42; }`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("top-shadow", map[string]string{
		"package.json": `{"name":"top-shadow","type":"module","exports":"./index.mjs"}`,
		"index.mjs":    `const globalThis = {}; export async function read() { await 0; return 99; }`,
	}); err != nil {
		t.Fatal(err)
	}

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	res := mustEval(t, r, `({
		a: await (await import("param-shadow")).read({}),
		b: await (await import("top-shadow")).read(),
	})`, nil)
	m := res.Value.(map[string]any)
	if m["a"] != int64(42) || m["b"] != int64(99) {
		t.Fatalf("unexpected shadowed globalThis ESM result: %#v", m)
	}
}

// TestMargo441P2_c8e154f1cf71_DirectEvalInsideModulePreservesReferrerForPrepareDynamicImport
// verifies that direct eval('import(...)') (and nested eval) inside both ESM and
// CJS modules forwards the enclosing module referrer to PrepareDynamicImport.
func TestMargo441P2_c8e154f1cf71_DirectEvalInsideModulePreservesReferrerForPrepareDynamicImport(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterPackage("esm-app", map[string]string{
		"package.json": `{"name":"esm-app","type":"module","exports":"./index.mjs"}`,
		"index.mjs": `
			export function load1() { return eval('import("lazy-sub-1")'); }
			export function load2() { return eval('eval(\'import("lazy-sub-2")\')'); }
		`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("cjs-app", map[string]string{
		"package.json": `{"name":"cjs-app","main":"index.js"}`,
		"index.js":     `exports.load = function() { return eval('import("lazy-sub-3")'); };`,
	}); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	seenRefs := make(map[string]string)
	r, err := NewRuntime(RuntimeOptions{
		Modules: reg,
		PrepareDynamicImport: func(_ context.Context, spec, referrer string) error {
			mu.Lock()
			seenRefs[spec] = referrer
			mu.Unlock()
			return reg.RegisterPackage(spec, map[string]string{
				"package.json": fmt.Sprintf(`{"name":%q,"type":"module","exports":"./index.mjs"}`, spec),
				"index.mjs":    fmt.Sprintf(`export const name = %q;`, spec),
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	res := mustEval(t, r, `
		const ea = await import("esm-app");
		const ca = require("cjs-app");
		const m1 = await ea.load1();
		const m2 = await ea.load2();
		const m3 = await ca.load();
		({ n1: m1.name, n2: m2.name, n3: m3.name })
	`, nil)
	m := res.Value.(map[string]any)
	if m["n1"] != "lazy-sub-1" || m["n2"] != "lazy-sub-2" || m["n3"] != "lazy-sub-3" {
		t.Fatalf("unexpected direct-eval dynamic import results: %#v", m)
	}
	mu.Lock()
	defer mu.Unlock()
	if seenRefs["lazy-sub-1"] != "/node_modules/esm-app/index.mjs" {
		t.Fatalf("esm direct eval referrer = %q, want /node_modules/esm-app/index.mjs", seenRefs["lazy-sub-1"])
	}
	if seenRefs["lazy-sub-2"] != "/node_modules/esm-app/index.mjs" {
		t.Fatalf("esm nested direct eval referrer = %q, want /node_modules/esm-app/index.mjs", seenRefs["lazy-sub-2"])
	}
	if seenRefs["lazy-sub-3"] != "/node_modules/cjs-app/index.js" {
		t.Fatalf("cjs direct eval referrer = %q, want /node_modules/cjs-app/index.js", seenRefs["lazy-sub-3"])
	}
}

// TestMargo441P2_5d391c081313_MultilineDynamicImportPreservesStackLineNumbers
// verifies that rewriting multiline import(\n  "..."\n) preserves line numbers
// for subsequent statements in ESM modules and direct eval().
func TestMargo441P2_5d391c081313_MultilineDynamicImportPreservesStackLineNumbers(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterPackage("ml-mod", map[string]string{
		"package.json": `{"name":"ml-mod","type":"module","exports":"./index.mjs"}`,
		"dep.mjs":      `export const ok = true;`,
		"index.mjs": strings.Join([]string{
			`export async function run() {`,
			`  await import(`,
			`    "./dep.mjs"`,
			`  );`,
			`  throw new Error("boom");`,
			`}`,
		}, "\n"),
	}); err != nil {
		t.Fatal(err)
	}

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	res := mustEval(t, r, `
		const m = await import("ml-mod");
		let stack = "";
		try {
			await m.run();
		} catch (e) {
			stack = String(e.stack || "");
		}
		stack
	`, nil)
	stack, _ := res.Value.(string)
	if !strings.Contains(stack, "/node_modules/ml-mod/index.mjs:5:") {
		t.Fatalf("multiline import() shifted stack line numbers:\n%s", stack)
	}
}

// TestMargo441P2_c59b888766f8_MultibyteImportOffsetMapping verifies that
// multibyte UTF-8 characters inside an interactive static import declaration do
// not break top-level validation of subsequent imports or conflict reporting.
func TestMargo441P2_c59b888766f8_MultibyteImportOffsetMapping(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	res := mustEval(t, r, "import { Buffer as 缓冲区 } from \"node:buffer\";\nimport { isUtf8 } from \"node:buffer\";\nisUtf8(缓冲区.from(\"ok\"))", nil)
	if res.Value != true {
		t.Fatalf("multibyte + second import = %#v, want true", res.Value)
	}

	_, errConflict := r.Eval(context.Background(), "import { Buffer as 缓冲区 } from \"node:buffer\";\nconst 缓冲区 = 1;", nil)
	var ev *EvalError
	if !errors.As(errConflict, &ev) || ev.Kind != ErrKindSyntax || ev.Line != 2 {
		t.Fatalf("expected syntax conflict on line 2 after multibyte import, got %#v (%v)", ev, errConflict)
	}
}

// TestMargo441P2_3034e9ea7e22_RejectReservedWrapperImportNames verifies that
// importing reserved interactive wrapper parameter or history names fails early
// with ErrKindSyntax instead of silently reading the wrapper parameter.
func TestMargo441P2_3034e9ea7e22_RejectReservedWrapperImportNames(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	for _, name := range []string{"inputs", "__doro_def", "_error", "_1"} {
		_, evErr := r.Eval(context.Background(), fmt.Sprintf(`import { Buffer as %s } from "node:buffer";`, name), nil)
		var ev *EvalError
		if !errors.As(evErr, &ev) || ev.Kind != ErrKindSyntax {
			t.Fatalf("expected ErrKindSyntax for reserved import name %q, got %v", name, evErr)
		}
	}
}

// TestMargo441P2_c6e8307b1493_ConcurrentInteractiveStaticImportsUnblockTLA
// verifies that multiple interactive static imports start concurrently so a
// later module can resolve a Promise awaited by an earlier module's TLA.
func TestMargo441P2_c6e8307b1493_ConcurrentInteractiveStaticImportsUnblockTLA(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterPackage("a", map[string]string{
		"package.json": `{"name":"a","type":"module","exports":"./index.mjs"}`,
		"index.mjs":    `await new Promise(resolve => { globalThis.__releaseA = resolve; }); export const a = 1;`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("b", map[string]string{
		"package.json": `{"name":"b","type":"module","exports":"./index.mjs"}`,
		"index.mjs":    `globalThis.__releaseA(); export const b = 2;`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("side-never", map[string]string{
		"package.json": `{"name":"side-never","type":"module","exports":"./index.mjs"}`,
		"index.mjs":    `globalThis.__neverRan = true;`,
	}); err != nil {
		t.Fatal(err)
	}

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	res, err := r.Eval(ctx, `import "a"; import "b"; 42`, nil)
	if err != nil {
		t.Fatalf("concurrent static imports deadlocked/failed: %v", err)
	}
	if res.Value != int64(42) {
		t.Fatalf("result = %#v, want 42", res.Value)
	}

	// Verify sync failure on first import short-circuits later imports.
	if _, err := r.Eval(context.Background(), `import "does-not-exist"; import "side-never";`, nil); err == nil {
		t.Fatal("expected missing import error")
	}
	check := mustEval(t, r, `typeof globalThis.__neverRan`, nil)
	if check.Value != "undefined" {
		t.Fatalf("later import executed despite earlier sync resolution failure: %#v", check.Value)
	}
}

// TestMargo441P2_3cb4233a0e55_ControlConditionFollowedByRegexBeforeImport
// verifies that a regex literal containing `{` after `if (...)` does not confuse
// brace depth scanning for subsequent top-level static imports.
func TestMargo441P2_3cb4233a0e55_ControlConditionFollowedByRegexBeforeImport(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	res := mustEval(t, r, "if (true) /[{]/.test(\"x\");\nimport { Buffer } from \"node:buffer\";\nBuffer.from(\"ok\").length", nil)
	if res.Value != int64(2) {
		t.Fatalf("control-cond regex + import = %#v, want 2", res.Value)
	}
}

// TestMargo441P2_16a02711c13d_RejectMissingSeparatorAfterStaticImport verifies
// that a missing semicolon/newline between a static import and a following
// statement on the same line is rejected with ErrKindSyntax before execution.
func TestMargo441P2_16a02711c13d_RejectMissingSeparatorAfterStaticImport(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	_, evErr := r.Eval(context.Background(), `import "node:buffer" globalThis.__ranInvalidImport = true;`, nil)
	var ev *EvalError
	if !errors.As(evErr, &ev) || ev.Kind != ErrKindSyntax {
		t.Fatalf("expected ErrKindSyntax for missing separator after static import, got %v", evErr)
	}
	check := mustEval(t, r, `typeof globalThis.__ranInvalidImport`, nil)
	if check.Value != "undefined" {
		t.Fatalf("code after malformed static import executed!")
	}
}

// TestMargo441P2_ce825fa3d9db_FailedReplaceOfNonConfigurableLiveImportPreservesBinding
// verifies that a failed let/var/restore replacement of a non-configurable live
// import leaves the existing live getter and binding intact.
func TestMargo441P2_ce825fa3d9db_FailedReplaceOfNonConfigurableLiveImportPreservesBinding(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	mustEval(t, r, `import { Buffer as B } from "node:buffer"; Object.defineProperty(globalThis, "B", { configurable: false });`, nil)

	if _, err := r.Eval(context.Background(), `let B = 1;`, nil); err == nil {
		t.Fatal("expected let B = 1 to fail on non-configurable live import")
	}
	if _, err := r.Eval(context.Background(), `var B;`, nil); err == nil {
		t.Fatal("expected var B to fail on non-configurable live import")
	}
	if err := r.RestoreBinding("B", []byte("99"), false); err == nil {
		t.Fatal("expected RestoreBinding to fail on non-configurable live import")
	}

	res := mustEval(t, r, `typeof B === "function" && B.from("ok").length === 2`, nil)
	if res.Value != true {
		t.Fatalf("non-configurable live import was corrupted after failed replacement: %#v", res.Value)
	}
}

// TestMargo441P2_c4186d4dd50e_VarRedeclarationWithoutInitPreservesLiveImportValue
// verifies that redeclaring a live import with uninitialized `var` in a later
// turn preserves its current value for both direct reads and existing closures.
func TestMargo441P2_c4186d4dd50e_VarRedeclarationWithoutInitPreservesLiveImportValue(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	mustEval(t, r, `import { Buffer as B } from "node:buffer"; const readB = () => B;`, nil)
	res := mustEval(t, r, `var B; ({ t1: typeof B, t2: typeof readB() })`, nil)
	m := res.Value.(map[string]any)
	if m["t1"] != "function" || m["t2"] != "function" {
		t.Fatalf("var redeclaration lost live import value: %#v", m)
	}
	res2 := mustEval(t, r, `B = 123; [B, readB()]`, nil)
	arr, _ := res2.Value.([]any)
	if len(arr) != 2 || arr[0] != int64(123) || arr[1] != int64(123) {
		t.Fatalf("converted var binding not writable/shared with closure: %#v", res2.Value)
	}
}

// TestMargo441P2_1a262980c741_ArrayPrototypeIndexSetterCannotBreakCommitLiveImports
// verifies that a setter on Array.prototype["0"] cannot intercept or abort
// internal snapshot collection inside commitLiveImports.
func TestMargo441P2_1a262980c741_ArrayPrototypeIndexSetterCannotBreakCommitLiveImports(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterPackage("p", map[string]string{
		"package.json": `{"name":"p","type":"module","exports":"./index.mjs"}`,
		"index.mjs":    `export const x = 777;`,
	}); err != nil {
		t.Fatal(err)
	}

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	mustEval(t, r, `
		Object.defineProperty(Array.prototype, "0", {
			configurable: true,
			set(v) {
				if (v && v.name === "x" && "hadSlot" in v) {
					throw new Error("snapshot intercepted");
				}
				Object.defineProperty(this, "0", { value: v, writable: true, configurable: true, enumerable: true });
			}
		});
	`, nil)

	res := mustEval(t, r, `import { x } from "p"; x`, nil)
	if res.Value != int64(777) {
		t.Fatalf("Array.prototype[0] setter broke static import: %#v", res.Value)
	}
}

// TestMargo441P2_e35759ed64eb_BatchLiveImportUsesWindowGlobalAndCleanRollback
// verifies that aliasing an import to `globalThis` does not break subsequent
// bindings in the same batch, and that mid-batch failure cleanly restores
// earlier mutable slots without corrupting their closures.
func TestMargo441P2_e35759ed64eb_BatchLiveImportUsesWindowGlobalAndCleanRollback(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterPackage("p", map[string]string{
		"package.json": `{"name":"p","type":"module","exports":"./index.mjs"}`,
		"index.mjs":    `export const a = 1; export const b = null; export const c = 3;`,
	}); err != nil {
		t.Fatal(err)
	}

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	mustEval(t, r, `let x = 7;`, nil)

	// 1. Batch shadowing globalThis with null must still install z on captured windowGlobal.
	res := mustEval(t, r, `import { a as x, b as globalThis, c as z } from "p"; ({ x, z })`, nil)
	m := res.Value.(map[string]any)
	if m["x"] != int64(1) || m["z"] != int64(3) {
		t.Fatalf("batch live import with globalThis alias failed: %#v", m)
	}

	// 2. Rollback check on fresh runtime: non-configurable `z` prevents batch commit
	// and leaves prior mutable `x = 7` intact and writable.
	r2, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()

	mustEval(t, r2, `let x = 7; Object.defineProperty(globalThis, "z", { value: 0, configurable: false });`, nil)
	if _, err := r2.Eval(context.Background(), `import { a as x, c as z } from "p";`, nil); err == nil {
		t.Fatal("expected batch import to fail on non-configurable z")
	}
	res2 := mustEval(t, r2, `const before = x; x = 8; ({ before, after: x })`, nil)
	m2 := res2.Value.(map[string]any)
	if m2["before"] != int64(7) || m2["after"] != int64(8) {
		t.Fatalf("rollback corrupted prior mutable slot x: %#v", m2)
	}
}

// TestMargo441P2_b478e2c176f2_InteractiveImportTurnsDoNotRetainTurnHostDefined
// verifies that interactive turns using import() do not register per-turn
// SetHostDefined entries on the Realm.
func TestMargo441P2_b478e2c176f2_InteractiveImportTurnsDoNotRetainTurnHostDefined(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	for i := 0; i < 15; i++ {
		code := fmt.Sprintf(`await import("node:buffer"); "turn-%d"`, i)
		if _, err := r.Eval(context.Background(), code, nil); err != nil {
			t.Fatalf("turn %d failed: %v", i, err)
		}
	}
	var turnRefNil bool
	if err := r.loop.RunSync(func(_ *moejs.Runtime) {
		turnRefNil = r.esmLoader.turnRefScript == nil
	}); err != nil {
		t.Fatalf("inspect turnRefScript: %v", err)
	}
	if !turnRefNil {
		t.Fatal("interactive import turns unexpectedly allocated per-turn SetHostDefined turnRefScript")
	}
}

// TestMargo441P2_92a15021b13a_ConcurrentCloseTimeoutNoRace verifies that
// concurrent CloseTimeout calls on the same Runtime safely run esmLoader.reset()
// at most once without data races.
func TestMargo441P2_92a15021b13a_ConcurrentCloseTimeoutNoRace(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterPackage("pkg", map[string]string{
		"package.json": `{"name":"pkg","type":"module","exports":"./index.mjs"}`,
		"index.mjs":    `export const ok = true;`,
	}); err != nil {
		t.Fatal(err)
	}

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	mustEval(t, r, `await import("pkg")`, nil)

	const workers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			<-start
			if !r.CloseTimeout(2 * time.Second) {
				t.Errorf("CloseTimeout returned false")
			}
		}()
	}
	close(start)
	wg.Wait()
}
