package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moejs"
	"github.com/klarkxy/doro/mode/internal/modules"
)

// TestMargo441_01_UnattributedEvalCannotBorrowESMScope covers finding 1c21e03b8c0e (P0):
// an unattributed native async callback (indirect eval / new Function) running in the
// same microtask drain as a dynamic import (sync or TLA) must NEVER borrow the
// importing turn's execution scope or enter mounted HostFuncs.
func TestMargo441_01_UnattributedEvalCannotBorrowESMScope(t *testing.T) {
	var leakedCalls atomic.Int32
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("probe", map[string]any{
		"mark": NewSyncFunc("mark", func(ctx context.Context, args []any) (any, error) {
			if len(args) > 0 && args[0] == "leak" {
				leakedCalls.Add(1)
			}
			return "ok", nil
		}),
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("app", map[string]string{
		"package.json": `{"name":"app","type":"module","exports":"./index.mjs"}`,
		"index.mjs": `
			import { mark } from "probe";
			export const v = mark("legit");
		`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("tla", map[string]string{
		"package.json": `{"name":"tla","type":"module","exports":"./index.mjs"}`,
		"index.mjs": `
			import { mark } from "probe";
			await 0;
			export const v = mark("legit-tla");
		`,
	}); err != nil {
		t.Fatal(err)
	}

	rt, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	// Test 1: indirect eval & new Function async callbacks racing with sync ESM import in same drain.
	res, err := rt.Eval(context.Background(), `
		const probe = require("probe");
		let release;
		const gate = new Promise(r => { release = r; });
		const evil = (0, eval)("(async () => { await gate; try { return probe.mark('leak'); } catch (e) { return 'blocked:' + e.message; } })")();
		const evilFn = new Function("gate", "probe", "return (async () => { await gate; try { return probe.mark('leak'); } catch (e) { return 'blocked:' + e.message; } })()")(gate, probe);
		const imp = import("app");
		release();
		const [m, r1, r2] = await Promise.all([imp, evil, evilFn]);
		({ v: m.v, r1, r2 })
	`, nil)
	if err != nil {
		t.Fatalf("sync race eval failed: %v", err)
	}
	out := res.Value.(map[string]any)
	if out["v"] != "ok" {
		t.Fatalf("legit sync import failed: %#v", out)
	}
	if leakedCalls.Load() != 0 {
		t.Fatalf("unattributed indirect eval/new Function borrowed ESM scope during sync import: calls=%d out=%#v", leakedCalls.Load(), out)
	}
	if s, _ := out["r1"].(string); s == "ok" {
		t.Fatalf("indirect eval succeeded instead of rejecting: %#v", out)
	}
	if s, _ := out["r2"].(string); s == "ok" {
		t.Fatalf("new Function succeeded instead of rejecting: %#v", out)
	}

	// Test 2: indirect eval racing with TLA ESM import in same drain.
	res2, err := rt.Eval(context.Background(), `
		const probe = require("probe");
		let release;
		const gate = new Promise(r => { release = r; });
		const evil = (0, eval)("(async () => { await gate; try { return probe.mark('leak'); } catch (e) { return 'blocked:' + e.message; } })")();
		const imp = import("tla");
		release();
		const [m, r1] = await Promise.all([imp, evil]);
		({ v: m.v, r1 })
	`, nil)
	if err != nil {
		t.Fatalf("tla race eval failed: %v", err)
	}
	out2 := res2.Value.(map[string]any)
	if out2["v"] != "ok" {
		t.Fatalf("legit TLA import failed: %#v", out2)
	}
	if leakedCalls.Load() != 0 {
		t.Fatalf("unattributed indirect eval borrowed ESM scope during TLA import: calls=%d out=%#v", leakedCalls.Load(), out2)
	}
}

// TestMargo441_02_ForegroundESMTopLevelHostContext covers finding bf744e655764 (P1):
// top-level host calls inside foreground-imported ESM modules (both pre-TLA and
// post-TLA) must execute as foreground calls inheriting the turn's HostBaseCtx
// (never flagged as background).
func TestMargo441_02_ForegroundESMTopLevelHostContext(t *testing.T) {
	type fgCtxKey struct{}

	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("probe", map[string]any{
		"checkSync": NewSyncFunc("checkSync", func(ctx context.Context, _ []any) (any, error) {
			v, _ := ctx.Value(fgCtxKey{}).(string)
			return map[string]any{
				"bg":  IsBackgroundHostCall(ctx),
				"tag": v,
			}, nil
		}),
		"checkAsync": NewFunc("checkAsync", func(ctx context.Context, _ []any) (any, error) {
			v, _ := ctx.Value(fgCtxKey{}).(string)
			return map[string]any{
				"bg":  IsBackgroundHostCall(ctx),
				"tag": v,
			}, nil
		}),
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("sync-fg", map[string]string{
		"package.json": `{"name":"sync-fg","type":"module","exports":"./index.mjs"}`,
		"index.mjs": `
			import { checkSync } from "probe";
			export const info = checkSync();
		`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("tla-fg", map[string]string{
		"package.json": `{"name":"tla-fg","type":"module","exports":"./index.mjs"}`,
		"index.mjs": `
			import { checkSync, checkAsync } from "probe";
			export const before = checkSync();
			await 0;
			export const afterSync = checkSync();
			export const afterAsync = await checkAsync();
		`,
	}); err != nil {
		t.Fatal(err)
	}

	rt, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	fgCtx := context.WithValue(context.Background(), fgCtxKey{}, "turn-fg-token")
	res, err := rt.EvalWithOptions(context.Background(), `
		const a = await import("sync-fg");
		const b = await import("tla-fg");
		({ syncInfo: a.info, before: b.before, afterSync: b.afterSync, afterAsync: b.afterAsync })
	`, nil, EvalOptions{HostBaseCtx: fgCtx})
	if err != nil {
		t.Fatalf("foreground import failed: %v", err)
	}
	out := res.Value.(map[string]any)
	for _, field := range []string{"syncInfo", "before", "afterSync", "afterAsync"} {
		info := out[field].(map[string]any)
		if info["bg"] != false || info["tag"] != "turn-fg-token" {
			t.Fatalf("%s lost foreground context: %#v", field, info)
		}
	}
}

// TestMargo441_03_RolledBackReloadDynamicImportAndDroppedOrigins covers finding
// ad840343c71c (P1):
//  1. A rolled-back require.reload candidate calling import("./late.mjs") must not
//     link/evaluate late.mjs or register its timers/async host ops.
//  2. An interrupted turn dropping import microtasks must not leave stale pendingOrigins
//     that poison a later turn importing the same module.
func TestMargo441_03_RolledBackReloadDynamicImportAndDroppedOrigins(t *testing.T) {
	var lateAsyncCalls atomic.Int32
	var lateEvaluated atomic.Int32

	files := reloadFiles{
		"demo/index.cjs": `module.exports = { v: 1 };`,
		"demo/late.mjs": `
			import { markEval, asyncOp } from "probe";
			markEval();
			setInterval(() => {}, 60000);
			asyncOp();
			export const ok = true;
		`,
	}
	reg := modules.NewStaticRegistry(files)
	if err := reg.RegisterNative("probe", map[string]any{
		"markEval": NewSyncFunc("markEval", func(ctx context.Context, _ []any) (any, error) {
			lateEvaluated.Add(1)
			return true, nil
		}),
		"asyncOp": NewFunc("asyncOp", func(ctx context.Context, _ []any) (any, error) {
			lateAsyncCalls.Add(1)
			return "ran", nil
		}),
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("shared-esm", map[string]string{
		"package.json": `{"name":"shared-esm","type":"module","exports":"./index.mjs"}`,
		"index.mjs": `
			import { markEval } from "probe";
			export const ok = markEval();
		`,
	}); err != nil {
		t.Fatal(err)
	}

	rt, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	// Load v1, then attempt reload v2 which fires dynamic import("./late.mjs") and throws.
	if _, err := rt.Eval(context.Background(), `require("demo").v`, nil); err != nil {
		t.Fatalf("load v1 failed: %v", err)
	}
	files["demo/index.cjs"] = `import("./late.mjs").catch(() => {}); throw new Error("rollback");`
	res, err := rt.Eval(context.Background(), `
		let caught = "";
		try { require.reload("demo"); } catch (e) { caught = e.message; }
		await Promise.resolve();
		await Promise.resolve();
		caught
	`, nil)
	if err != nil {
		t.Fatalf("reload turn failed: %v", err)
	}
	if res.Value != "rollback" {
		t.Fatalf("expected rollback error, got %#v", res.Value)
	}
	if lateEvaluated.Load() != 0 || lateAsyncCalls.Load() != 0 {
		t.Fatalf("rolled-back reload dynamic import executed late.mjs: eval=%d async=%d", lateEvaluated.Load(), lateAsyncCalls.Load())
	}
	if n := rt.Loop().ActiveTimers(); n != 0 {
		t.Fatalf("rolled-back reload dynamic import leaked %d timers", n)
	}

	// Part 2: interrupt a turn right after queuing import("shared-esm") so MoeJS drops jobs,
	// then verify a subsequent turn importing "shared-esm" succeeds cleanly (no stale pendingOrigins).
	ctxCancel, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	_, err = rt.Eval(ctxCancel, `
		import("shared-esm");
		while (true) {}
	`, nil)
	if err == nil {
		t.Fatalf("expected timeout interrupt on turn-3")
	}

	res4, err := rt.Eval(context.Background(), `
		const m = await import("shared-esm");
		m.ok
	`, nil)
	if err != nil {
		t.Fatalf("subsequent import after dropped jobs failed (stale pendingOrigins?): %v", err)
	}
	if res4.Value != true {
		t.Fatalf("expected true from shared-esm, got %#v", res4.Value)
	}
}

// TestMargo441_04_05_TLAForAwaitAndAsyncDepHostCalls covers findings cac92c70c84c (P1)
// and 57d7a633eefe (P1): mounted host functions must remain callable after top-level
// await, inside top-level for-await, and inside modules waiting on an async TLA dep.
func TestMargo441_04_05_TLAForAwaitAndAsyncDepHostCalls(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("probe", map[string]any{
		"mark": NewSyncFunc("mark", func(ctx context.Context, args []any) (any, error) {
			if len(args) > 0 {
				return args[0], nil
			}
			return int64(7), nil
		}),
		"asyncMark": NewFunc("asyncMark", func(ctx context.Context, _ []any) (any, error) {
			return int64(11), nil
		}),
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("tla-suite", map[string]string{
		"package.json": `{"name":"tla-suite","type":"module","exports":{"./host":"./tla-host.mjs","./for-await":"./for-await.mjs","./consumer":"./tla-consumer.mjs"}}`,
		"tla-host.mjs": `
			import { mark, asyncMark } from "probe";
			await 0;
			const a = mark();
			const b = await asyncMark();
			export const value = a + b;
		`,
		"for-await.mjs": `
			import { mark } from "probe";
			async function* gen() { yield 10; yield 20; yield 30; }
			let sum = 0;
			for await (const x of gen()) {
				sum += mark(x);
			}
			export { sum };
		`,
		"tla-dep.mjs": `
			await 0;
			export const base = 100;
		`,
		"tla-consumer.mjs": `
			import { base } from "./tla-dep.mjs";
			import { mark } from "probe";
			export const total = base + mark();
		`,
	}); err != nil {
		t.Fatal(err)
	}

	rt, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	res, err := rt.Eval(context.Background(), `
		const a = await import("tla-suite/host");
		const b = await import("tla-suite/for-await");
		const c = await import("tla-suite/consumer");
		({ tla: a.value, forAwait: b.sum, consumer: c.total })
	`, nil)
	if err != nil {
		t.Fatalf("TLA/for-await/async-dep eval failed: %v", err)
	}
	out := res.Value.(map[string]any)
	if out["tla"] != int64(18) || out["forAwait"] != int64(60) || out["consumer"] != int64(107) {
		t.Fatalf("unexpected TLA/for-await/consumer results: %#v", out)
	}
}

// TestMargo441_06_TypeScriptAsyncExportPreservesTurnScope covers finding 845f5333edf4 (P1):
// TypeScript modules (.ts/.mts) exporting async functions / arrows must preserve
// turn attribution across awaits when invoked in later turns.
func TestMargo441_06_TypeScriptAsyncExportPreservesTurnScope(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("probe", map[string]any{
		"mark": NewSyncFunc("mark", func(ctx context.Context, args []any) (any, error) {
			if len(args) > 0 {
				return args[0], nil
			}
			return int64(42), nil
		}),
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("ts-worker", map[string]string{
		"package.json": `{"name":"ts-worker","type":"module","exports":"./worker.ts"}`,
		"worker.ts": `
			import { mark } from "probe";
			export async function run(n: number): Promise<number> {
				await 0;
				const v: number = mark(n) as number;
				return v + (mark() as number);
			}
			export const arrowRun = async (x: number): Promise<number> => {
				await Promise.resolve();
				return mark(x) as number;
			};
		`,
	}); err != nil {
		t.Fatal(err)
	}

	rt, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	if _, err := rt.Eval(context.Background(), `const worker = await import("ts-worker");`, nil); err != nil {
		t.Fatalf("import ts-worker failed: %v", err)
	}
	res, err := rt.Eval(context.Background(), `
		const a = await worker.run(8);
		const b = await worker.arrowRun(99);
		({ a, b })
	`, nil)
	if err != nil {
		t.Fatalf("turn-2 ts-worker async calls failed: %v", err)
	}
	out := res.Value.(map[string]any)
	if out["a"] != int64(50) || out["b"] != int64(99) {
		t.Fatalf("unexpected TS async results: %#v", out)
	}
}

// TestMargo441_07_InteractiveImportsAtomicOnNonConfigurableAndNonExtensible covers
// finding a6f27ae6d631 (P1): failing to define any binding (non-configurable global
// or non-extensible globalThis) must leave ZERO partially committed bindings.
func TestMargo441_07_InteractiveImportsAtomicOnNonConfigurableAndNonExtensible(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterPackage("vals", map[string]string{
		"package.json": `{"name":"vals","type":"module","exports":"./index.mjs"}`,
		"index.mjs": `
			export const first = 111;
			export const second = 222;
		`,
	}); err != nil {
		t.Fatal(err)
	}

	// Subtest A: non-configurable second target must not commit first target.
	rtA, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer rtA.Close()

	if _, err := rtA.Eval(context.Background(), `
		Object.defineProperty(globalThis, "locked", { value: 999, configurable: false, writable: false });
	`, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := rtA.Eval(context.Background(), `
		import { first, second as locked } from "vals";
	`, nil); err == nil {
		t.Fatalf("expected TypeError when redefining non-configurable global")
	}
	resA, err := rtA.Eval(context.Background(), `
		({ hasFirst: Object.prototype.hasOwnProperty.call(globalThis, "first"), locked: globalThis.locked })
	`, nil)
	if err != nil {
		t.Fatal(err)
	}
	outA := resA.Value.(map[string]any)
	if outA["hasFirst"] != false || outA["locked"] != int64(999) {
		t.Fatalf("non-configurable import leaked partial binding: %#v", outA)
	}

	// Subtest B: non-extensible globalThis with configurable first + missing second must restore first.
	rtB, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer rtB.Close()

	if _, err := rtB.Eval(context.Background(), `
		globalThis.first = "original";
		Object.preventExtensions(globalThis);
	`, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := rtB.Eval(context.Background(), `
		import { first, second } from "vals";
	`, nil); err == nil {
		t.Fatalf("expected TypeError when defining new binding on non-extensible globalThis")
	}
	resB, err := rtB.Eval(context.Background(), `
		({ first: globalThis.first, hasSecond: Object.prototype.hasOwnProperty.call(globalThis, "second") })
	`, nil)
	if err != nil {
		t.Fatal(err)
	}
	outB := resB.Value.(map[string]any)
	if outB["first"] != "original" || outB["hasSecond"] != false {
		t.Fatalf("non-extensible globalThis import leaked partial binding: %#v", outB)
	}
}

// TestMargo441_08_DefLiveNotExposedToUserJS covers finding 6751ae17e692 (P1 security):
// user scripts must never be able to call arguments[1].live(...) or inject a getter/Proxy
// into live slots inspected by InspectBindings / InspectLive / help().
func TestMargo441_08_DefLiveNotExposedToUserJS(t *testing.T) {
	rt, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	res, err := rt.Eval(context.Background(), `
		({
			hasLive: typeof arguments[1].live,
			hasCheck: typeof arguments[1].checkExport,
		})
	`, nil)
	if err != nil {
		t.Fatalf("inspect arguments[1] failed: %v", err)
	}
	out := res.Value.(map[string]any)
	if out["hasLive"] != "undefined" || out["hasCheck"] != "undefined" {
		t.Fatalf("def helper still exposes live/checkExport to user JS: %#v", out)
	}

	// Verify globalThis["<doro:await>"] also does NOT expose beginStaticImport/commitLiveImports.
	res2, err := rt.Eval(context.Background(), `
		const g = globalThis["<doro:await>"];
		({
			beginStatic: typeof g.beginStaticImport,
			commitLive: typeof g.commitLiveImports,
		})
	`, nil)
	if err != nil {
		t.Fatal(err)
	}
	out2 := res2.Value.(map[string]any)
	if out2["beginStatic"] != "undefined" || out2["commitLive"] != "undefined" {
		t.Fatalf("public await guard exposes live import helpers: %#v", out2)
	}
}

// TestMargo441_09_FailedReloadRollsBackNewESMDeps covers finding 644b6b070a36 (P1):
// a failed CJS require.reload() that synchronously required a new ESM dep must roll
// back the ESM compiled cache and quota so later loads do not reuse rolled-back state
// or bypass MaxModules / MaxTotalBytes.
func TestMargo441_09_FailedReloadRollsBackNewESMDeps(t *testing.T) {
	files := reloadFiles{
		"demo/index.cjs": `module.exports = { v: 1 };`,
		"demo/dep.mjs": `
			globalThis.__depInits = (globalThis.__depInits || 0) + 1;
			export const seq = globalThis.__depInits;
		`,
	}
	reg := modules.NewStaticRegistry(files)
	if err := reg.RegisterPackage("third", map[string]string{
		"package.json": `{"name":"third","type":"module","exports":"./index.mjs"}`,
		"index.mjs":    `export const x = 3;`,
	}); err != nil {
		t.Fatal(err)
	}

	rt, err := NewRuntime(RuntimeOptions{
		Modules:      reg,
		ModuleLimits: modules.Limits{MaxModules: 2, MaxDepth: 8, MaxTotalBytes: 64 * 1024},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	// Load demo (1/2 modules).
	if _, err := rt.Eval(context.Background(), `require("demo").v`, nil); err != nil {
		t.Fatal(err)
	}
	// Reload demo v2 -> requires ./dep.mjs -> throws -> rolls back!
	files["demo/index.cjs"] = `const dep = require("./dep.mjs"); globalThis.__seenInFailedReload = dep.seq; throw new Error("fail-reload");`
	if _, err := rt.Eval(context.Background(), `
		let msg = "";
		try { require.reload("demo"); } catch (e) { msg = e.message; }
		msg
	`, nil); err != nil {
		t.Fatal(err)
	}

	// Verify ./dep.mjs was evicted from esmLoader and quota returned to 1/2:
	// loading "third" (2/2) should succeed, and then "demo/dep.mjs" MUST hit MaxModules (2)!
	res, err := rt.Eval(context.Background(), `
		const t = await import("third");
		let limitErr = "";
		try {
			await import("demo/dep.mjs");
		} catch (e) {
			limitErr = e.message;
		}
		({ third: t.x, seenInFailed: globalThis.__seenInFailedReload, limitErr })
	`, nil)
	if err != nil {
		t.Fatalf("post-rollback quota verification failed: %v", err)
	}
	out := res.Value.(map[string]any)
	if out["third"] != int64(3) || out["seenInFailed"] != int64(1) {
		t.Fatalf("unexpected post-rollback state: %#v", out)
	}
	if msg, _ := out["limitErr"].(string); !strings.Contains(msg, "limit") {
		t.Fatalf("expected MaxModules error for demo/dep.mjs after reload rollback, got %q (reused unbilled ESM cache!)", msg)
	}
}

// TestMargo441_10_DynamicFlagAndMidLinkRollback covers finding b508fe3cda64 (P1):
//  1. Dynamic import() inside an ES module must pass Dynamic: true to custom ESMResolver
//     and never collide with static import's resolvedCache entry.
//  2. A failed deep-chain static link must roll back all mid-link compiled modules and quota.
func TestMargo441_10_DynamicFlagAndMidLinkRollback(t *testing.T) {
	var seen []ESMResolveRequest
	resolver := ESMResolverFunc(func(req ESMResolveRequest) (*ESMResolvedModule, error) {
		seen = append(seen, req)
		switch req.Specifier {
		case "entry":
			return &ESMResolvedModule{
				CanonicalID: "/entry.mjs",
				Format:      ESMFormatESM,
				Source: []byte(`
					import { kind as staticKind } from "./dual";
					export const s = staticKind;
					export async function loadDyn() {
						const m = await import("./dual");
						return m.kind;
					}
				`),
			}, nil
		case "./dual":
			if req.Dynamic {
				return &ESMResolvedModule{
					CanonicalID: "/dual-dynamic.mjs",
					Format:      ESMFormatESM,
					Source:      []byte(`export const kind = "dynamic";`),
				}, nil
			}
			return &ESMResolvedModule{
				CanonicalID: "/dual-static.mjs",
				Format:      ESMFormatESM,
				Source:      []byte(`export const kind = "static";`),
			}, nil
		case "broken-a":
			return &ESMResolvedModule{
				CanonicalID: "/broken-a.mjs",
				Format:      ESMFormatESM,
				Source:      []byte(`import "./broken-b"; export const a = 1;`),
			}, nil
		case "./broken-b":
			return &ESMResolvedModule{
				CanonicalID: "/broken-b.mjs",
				Format:      ESMFormatESM,
				Source:      []byte(`import "./missing-leaf"; export const b = 2;`),
			}, nil
		case "good-after":
			return &ESMResolvedModule{
				CanonicalID: "/good-after.mjs",
				Format:      ESMFormatESM,
				Source:      []byte(`export const ok = 99;`),
			}, nil
		default:
			return nil, fmt.Errorf("%w: %s", modules.ErrModuleNotFound, req.Specifier)
		}
	})

	rt, err := NewRuntime(RuntimeOptions{
		ESMResolver:  resolver,
		ModuleLimits: modules.Limits{MaxModules: 4, MaxDepth: 8, MaxTotalBytes: 64 * 1024},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	// Part 1: static vs dynamic resolution from same ESM referrer.
	res, err := rt.Eval(context.Background(), `
		import { s, loadDyn } from "entry";
		const d = await loadDyn();
		({ s, d })
	`, nil)
	if err != nil {
		t.Fatalf("static/dynamic dual import failed: %v", err)
	}
	out := res.Value.(map[string]any)
	if out["s"] != "static" || out["d"] != "dynamic" {
		t.Fatalf("expected static/dynamic separation, got %#v (requests=%+v)", out, seen)
	}
	var sawEntryStatic, sawDualStatic, sawDualDynamic bool
	for _, r := range seen {
		if r.Specifier == "entry" && !r.Dynamic {
			sawEntryStatic = true
		}
		if r.Specifier == "./dual" && r.ReferrerID == "/entry.mjs" && !r.Dynamic {
			sawDualStatic = true
		}
		if r.Specifier == "./dual" && r.ReferrerID == "/entry.mjs" && r.Dynamic {
			sawDualDynamic = true
		}
	}
	if !sawEntryStatic || !sawDualStatic || !sawDualDynamic {
		t.Fatalf("unexpected Dynamic flags: entryStatic=%v dualStatic=%v dualDynamic=%v seen=%+v",
			sawEntryStatic, sawDualStatic, sawDualDynamic, seen)
	}

	// Part 2: failed deep-chain link (broken-a -> broken-b -> missing-leaf) must NOT consume quota
	// (3/4 modules loaded: entry, dual-static, dual-dynamic; broken-a + broken-b would
	// exhaust MaxModules=4 if leaked, blocking good-after!).
	res2, err := rt.Eval(context.Background(), `
		let errMsg = "";
		try { await import("broken-a"); } catch (e) { errMsg = e.message; }
		const g = await import("good-after");
		({ errMsg, ok: g.ok })
	`, nil)
	if err != nil {
		t.Fatalf("mid-link rollback test failed: %v", err)
	}
	out2 := res2.Value.(map[string]any)
	if out2["errMsg"] == "" || out2["ok"] != int64(99) {
		t.Fatalf("failed deep link leaked quota or failed rollback: %#v", out2)
	}
}

// TestMargo441_11_RepeatedFailedCJSImportsRespectQuotaAndEvict covers finding
// 9d97539268eb (P1): repeated failed CJS imports must evict compiled wrappers and
// cjsSource copies so they never accumulate in esmLoader.compiled outside quota.
func TestMargo441_11_RepeatedFailedCJSImportsRespectQuotaAndEvict(t *testing.T) {
	resolver := ESMResolverFunc(func(req ESMResolveRequest) (*ESMResolvedModule, error) {
		if req.Specifier == "good.cjs" {
			return &ESMResolvedModule{
				CanonicalID: "/good.cjs",
				Format:      ESMFormatCJS,
				Source:      []byte(`module.exports = { ok: 1 };`),
			}, nil
		}
		if req.Specifier == "too-big.cjs" {
			return &ESMResolvedModule{
				CanonicalID: "/too-big.cjs",
				Format:      ESMFormatCJS,
				Source:      make([]byte, 4096),
			}, nil
		}
		return &ESMResolvedModule{
			CanonicalID: "/" + req.Specifier,
			Format:      ESMFormatCJS,
			Source:      []byte(`throw new Error("boom");`),
		}, nil
	})

	rt, err := NewRuntime(RuntimeOptions{
		ESMResolver:  resolver,
		ModuleLimits: modules.Limits{MaxModules: 2, MaxDepth: 8, MaxTotalBytes: 2048},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	res, err := rt.Eval(context.Background(), `
		let failed = 0;
		for (let i = 0; i < 15; i++) {
			try {
				await import("bad-" + i + ".cjs");
			} catch (e) {
				failed++;
			}
		}
		let bigErr = "";
		try {
			await import("too-big.cjs");
		} catch (e) {
			bigErr = e.message;
		}
		const good = await import("good.cjs");
		({ failed, bigErr, ok: good.default.ok })
	`, nil)
	if err != nil {
		t.Fatalf("failed CJS loop error: %v", err)
	}
	out := res.Value.(map[string]any)
	if out["failed"] != int64(15) || out["ok"] != int64(1) {
		t.Fatalf("unexpected failed CJS results: %#v", out)
	}
	if msg, _ := out["bigErr"].(string); msg == "" {
		t.Fatalf("expected oversized CJS module to fail MaxTotalBytes")
	}

	// Inspect internal esmLoader state on the loop goroutine to confirm zero leaked records
	// (only good.cjs remains compiled; all 15 failed bad-*.cjs and too-big.cjs were evicted).
	ch := make(chan [3]int, 1)
	if !rt.Loop().RunOnLoop(func(_ *moejs.Runtime) {
		ch <- [3]int{
			len(rt.esmLoader.compiled),
			rt.esmLoader.pendingModules,
			rt.esmLoader.pendingBytes,
		}
	}) {
		t.Fatal("failed to inspect esmLoader on loop")
	}
	stats := <-ch
	if stats[0] != 1 || stats[1] != 0 || stats[2] != 0 {
		t.Fatalf("failed CJS imports leaked esmLoader state: compiled=%d pendingModules=%d pendingBytes=%d", stats[0], stats[1], stats[2])
	}
}

// TestMargo441_12_ReusedScratchNativeModuleSnapshot covers finding 25fb32c315ea (P1):
// a custom registry reusing a single NativeModule struct and Exports map across lookups
// must not cause two native imports in the same graph to alias the last lookup.
func TestMargo441_12_ReusedScratchNativeModuleSnapshot(t *testing.T) {
	scratch := &modules.NativeModule{Exports: map[string]any{}}
	reg := &scratchNativeRegistry{
		scratch: scratch,
		files: map[string]string{
			"/node_modules/app/package.json": `{"name":"app","type":"module","exports":"./index.mjs"}`,
			"/node_modules/app/index.mjs": `
				import { a } from "alpha";
				import { b } from "beta";
				export const out = [a, b];
			`,
		},
	}

	rt, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	res, err := rt.Eval(context.Background(), `
		const m = await import("app");
		m.out
	`, nil)
	if err != nil {
		t.Fatalf("scratch native registry import failed: %v", err)
	}
	arr, ok := res.Value.([]any)
	if !ok || len(arr) != 2 || arr[0] != "from-alpha" || arr[1] != "from-beta" {
		t.Fatalf("reused scratch NativeModule aliased exports: got %#v", res.Value)
	}
}

type scratchNativeRegistry struct {
	scratch *modules.NativeModule
	files   map[string]string
}

func (r *scratchNativeRegistry) LookupNative(name string) (*modules.NativeModule, bool) {
	clear(r.scratch.Exports)
	switch name {
	case "alpha":
		r.scratch.Name = "alpha"
		r.scratch.Exports["a"] = "from-alpha"
		return r.scratch, true
	case "beta":
		r.scratch.Name = "beta"
		r.scratch.Exports["b"] = "from-beta"
		return r.scratch, true
	default:
		return nil, false
	}
}

func (r *scratchNativeRegistry) LoadSource(virtualPath string) ([]byte, error) {
	src, ok := r.files[virtualPath]
	if !ok {
		return nil, modules.ErrModuleNotFound
	}
	return []byte(src), nil
}

func (r *scratchNativeRegistry) ListNative() []string { return []string{"alpha", "beta"} }

// TestMargo441_13_CustomResolverNativeModuleIndependentAndUnshadowed covers finding
// 7803ac7980b5 (P1): custom ESMResolver returning ESMFormatNative must load directly
// without requiring registration in Options.Modules and must not be shadowed by a
// same-named registered module.
func TestMargo441_13_CustomResolverNativeModuleIndependentAndUnshadowed(t *testing.T) {
	// Case A: ONLY Options.ESMResolver (no Options.Modules).
	rtA, err := NewRuntime(RuntimeOptions{
		ESMResolver: ESMResolverFunc(func(req ESMResolveRequest) (*ESMResolvedModule, error) {
			if req.Specifier == "virtual:math" {
				return &ESMResolvedModule{
					CanonicalID: "native:math",
					Format:      ESMFormatNative,
					Native: &modules.NativeModule{
						Name:    "math",
						Exports: map[string]any{"answer": int64(42)},
					},
				}, nil
			}
			return nil, fmt.Errorf("%w: %s", modules.ErrModuleNotFound, req.Specifier)
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rtA.Close()

	resA, err := rtA.Eval(context.Background(), `
		const m = await import("virtual:math");
		({ named: m.answer, def: m.default.answer })
	`, nil)
	if err != nil {
		t.Fatalf("standalone custom ESMFormatNative failed: %v", err)
	}
	outA := resA.Value.(map[string]any)
	if outA["named"] != int64(42) || outA["def"] != int64(42) {
		t.Fatalf("unexpected standalone native result: %#v", outA)
	}

	// Case B: Registered native "math" (answer: 1) MUST NOT shadow custom ESMResolver's "virtual:math" (answer: 42).
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("math", map[string]any{"answer": int64(1)}); err != nil {
		t.Fatal(err)
	}
	rtB, err := NewRuntime(RuntimeOptions{
		Modules: reg,
		ESMResolver: ESMResolverFunc(func(req ESMResolveRequest) (*ESMResolvedModule, error) {
			if req.Specifier == "virtual:math" {
				return &ESMResolvedModule{
					CanonicalID: "custom:math",
					Format:      ESMFormatNative,
					Native: &modules.NativeModule{
						Name:    "math",
						Exports: map[string]any{"answer": int64(42)},
					},
				}, nil
			}
			return nil, fmt.Errorf("%w: %s", modules.ErrModuleNotFound, req.Specifier)
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rtB.Close()

	resB, err := rtB.Eval(context.Background(), `
		const regMath = require("math");
		const customMath = await import("virtual:math");
		({ regAnswer: regMath.answer, customAnswer: customMath.answer })
	`, nil)
	if err != nil {
		t.Fatalf("unshadowed custom ESMFormatNative failed: %v", err)
	}
	outB := resB.Value.(map[string]any)
	if outB["regAnswer"] != int64(1) || outB["customAnswer"] != int64(42) {
		t.Fatalf("registered module shadowed custom ESMFormatNative or vice versa: %#v", outB)
	}
}

// TestMargo441_14_SanitizedQuotaErrorFromCustomResolver covers finding dd8625004b59 (P1 security):
// a custom ESMResolver returning a wrapped ErrModuleLimitExceeded must NOT leak raw
// private host diagnostics to JavaScript while still preserving errors.Is on the Go side.
func TestMargo441_14_SanitizedQuotaErrorFromCustomResolver(t *testing.T) {
	rt, err := NewRuntime(RuntimeOptions{
		ESMResolver: ESMResolverFunc(func(req ESMResolveRequest) (*ESMResolvedModule, error) {
			return nil, fmt.Errorf("private loader diagnostic /secret/host/path: %w", modules.ErrModuleLimitExceeded)
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	// Caught in JS: message must NOT leak private diagnostic.
	res, err := rt.Eval(context.Background(), `
		await import("pkg").catch(e => e.message)
	`, nil)
	if err != nil {
		t.Fatalf("caught import failed: %v", err)
	}
	msg, _ := res.Value.(string)
	if msg == "" {
		t.Fatalf("expected non-empty error message")
	}
	if strings.Contains(msg, "private loader diagnostic") || strings.Contains(msg, "/secret/host/path") {
		t.Fatalf("JS error leaked private host diagnostic: %q", msg)
	}

	// Uncaught: Go error must preserve errors.Is(..., modules.ErrModuleLimitExceeded).
	_, err = rt.Eval(context.Background(), `await import("pkg")`, nil)
	if err == nil {
		t.Fatalf("expected uncaught import error")
	}
	if !errors.Is(err, modules.ErrModuleLimitExceeded) {
		t.Fatalf("Go error lost ErrModuleLimitExceeded sentinel: %v", err)
	}
}

// TestMargo441_15_PrepareDynamicImportOffLoopAndCancelable covers #472 hook #1:
// PrepareDynamicImport runs off the JS event loop when async import() misses a bare
// package, updates the registry, and resolves the exact pending import() Promise
// (for both dynamic import() and interactive top-level import) without re-running
// the turn, while never running for sync require(), relative paths, or node:* built-ins,
// and canceling cleanly on turn cancellation.
func TestMargo441_15_PrepareDynamicImportOffLoopAndCancelable(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	var prepareCalls atomic.Int32
	var lastReferrer atomic.Value
	blockCh := make(chan struct{})
	startedCh := make(chan struct{}, 1)
	canceledCh := make(chan struct{}, 1)

	if err := reg.RegisterPackage("esm-caller", map[string]string{
		"package.json": `{"name":"esm-caller","type":"module","exports":"./index.mjs"}`,
		"index.mjs": `
			export async function loadLazy() {
				const m = await import("lazy-sub");
				return m.val;
			}
		`,
	}); err != nil {
		t.Fatal(err)
	}

	rt, err := NewRuntime(RuntimeOptions{
		Modules: reg,
		PrepareDynamicImport: func(ctx context.Context, specifier, referrer string) error {
			prepareCalls.Add(1)
			lastReferrer.Store(referrer)
			switch specifier {
			case "lazy-pkg":
				return reg.RegisterPackage("lazy-pkg", map[string]string{
					"package.json": `{"name":"lazy-pkg","type":"module","exports":"./index.mjs"}`,
					"index.mjs":    `export const answer = 123;`,
				})
			case "lazy-sub":
				return reg.RegisterPackage("lazy-sub", map[string]string{
					"package.json": `{"name":"lazy-sub","type":"module","exports":"./index.mjs"}`,
					"index.mjs":    `export const val = "from-esm-caller";`,
				})
			case "slow-pkg":
				select {
				case startedCh <- struct{}{}:
				default:
				}
				select {
				case <-ctx.Done():
					select {
					case canceledCh <- struct{}{}:
					default:
					}
					return ctx.Err()
				case <-blockCh:
					return nil
				}
			case "hang-tla-pkg":
				return reg.RegisterPackage("hang-tla-pkg", map[string]string{
					"package.json": `{"name":"hang-tla-pkg","type":"module","exports":"./index.mjs"}`,
					"index.mjs":    `await new Promise(() => {}); export const never = 1;`,
				})
			case "spoofed-pkg":
				return reg.RegisterPackage("spoofed-pkg", map[string]string{
					"package.json": `{"name":"spoofed-pkg","type":"module","exports":"./index.mjs"}`,
					"index.mjs":    `export const ok = true;`,
				})
			default:
				return fmt.Errorf("%w: %s", modules.ErrModuleNotFound, specifier)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	defer close(blockCh)

	// 1. First-turn interactive static import triggers PrepareDynamicImport once without re-running turn.
	res, err := rt.Eval(context.Background(), `
		import { answer } from "lazy-pkg";
		globalThis.__turnCount = (globalThis.__turnCount || 0) + 1;
		({ answer, turnCount: globalThis.__turnCount })
	`, nil)
	if err != nil {
		t.Fatalf("first-turn auto-prepared import failed: %v", err)
	}
	out := res.Value.(map[string]any)
	if out["answer"] != int64(123) || out["turnCount"] != int64(1) {
		t.Fatalf("unexpected auto-prepare result: %#v", out)
	}

	// 2. Dynamic import() inside an ES module passes module referrer and resolves.
	res2, err := rt.Eval(context.Background(), `
		const caller = await import("esm-caller");
		await caller.loadLazy()
	`, nil)
	if err != nil {
		t.Fatalf("ESM dynamic import auto-prepare failed: %v", err)
	}
	if res2.Value != "from-esm-caller" {
		t.Fatalf("unexpected lazy-sub value: %#v", res2.Value)
	}
	if ref, _ := lastReferrer.Load().(string); !strings.Contains(ref, "esm-caller") {
		t.Fatalf("expected esm-caller referrer, got %q", ref)
	}

	// 3. Forged referrer via public globalThis["<doro:await>"].imp must NOT invoke PrepareDynamicImport.
	beforeSpoof := prepareCalls.Load()
	resSpoof, err := rt.Eval(context.Background(), `
		const g = globalThis["<doro:await>"];
		await g.imp("spoofed-pkg", "/pkg/npm/locked@1.0.0/index.mjs", () => Promise.resolve("no-prepare"))
	`, nil)
	if err != nil {
		t.Fatalf("spoofed referrer test failed: %v", err)
	}
	if resSpoof.Value != "no-prepare" {
		t.Fatalf("expected direct fallback without PrepareDynamicImport, got %#v", resSpoof.Value)
	}
	if prepareCalls.Load() != beforeSpoof {
		t.Fatalf("forged referrerID triggered PrepareDynamicImport (%d -> %d)", beforeSpoof, prepareCalls.Load())
	}

	// 4. Non-settling inner Promise / forever-pending TLA must NOT leak PendingHostCalls.
	if _, err := rt.Eval(context.Background(), `
		const g = globalThis["<doro:await>"];
		// Fire-and-forget forever-pending TLA package + fake non-settling Promise via public .imp.
		void import("hang-tla-pkg");
		void g.imp("never-settled-fake", "", () => new Promise(() => {}));
		await new Promise(r => setTimeout(r, 30));
		true
	`, nil); err != nil {
		t.Fatalf("non-settling innerVal test failed: %v", err)
	}
	if act := rt.Loop().BackgroundActivity(); act.PendingCalls != 0 {
		t.Fatalf("non-settling dynamic import leaked PendingCalls: %+v", act)
	}

	// 5. Sync require(), relative path, and node:* built-in must NEVER invoke PrepareDynamicImport.
	beforeCalls := prepareCalls.Load()
	_, err = rt.Eval(context.Background(), `
		let reqErr = false, relErr = false, nodeErr = false;
		try { require("uninstalled-sync"); } catch (_) { reqErr = true; }
		try { await import("./missing-rel.mjs"); } catch (_) { relErr = true; }
		try { await import("node:definitely_unmounted"); } catch (_) { nodeErr = true; }
		if (!reqErr || !relErr || !nodeErr) throw new Error("expected all 3 to fail");
	`, nil)
	if err != nil {
		t.Fatalf("negative filter check failed: %v", err)
	}
	if prepareCalls.Load() != beforeCalls {
		t.Fatalf("PrepareDynamicImport was invoked for sync require / relative / node:* (%d -> %d)", beforeCalls, prepareCalls.Load())
	}

	// 4. Turn cancellation cancels PrepareDynamicImport ctx off-loop promptly.
	ctxCancel, cancel := context.WithCancel(context.Background())
	go func() {
		<-startedCh
		cancel()
	}()
	_, err = rt.Eval(ctxCancel, `await import("slow-pkg")`, nil)
	if err == nil {
		t.Fatalf("expected canceled error for slow-pkg")
	}
	select {
	case <-canceledCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("PrepareDynamicImport ctx was not canceled on turn cancellation")
	}
}

// TestMargo441_16_PackageContextProviderLiveGraphAndSingleInit covers #472 hook #2:
// PackageContextProvider supplies thread-safe immutable PackageContext snapshots on
// every resolution so dynamically installed packages share a single canonical
// /pkg/... VirtualRoot for shared transitive dependencies (initCount === 1).
func TestMargo441_16_PackageContextProviderLiveGraphAndSingleInit(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	var ctxPtr atomic.Pointer[modules.PackageContext]

	// Initial empty graph.
	ctxPtr.Store(&modules.PackageContext{
		RootDependencies: map[string]string{},
		Packages:         map[string]*modules.PackageInstance{},
	})

	sharedRoot, err := modules.FormatMultiVersionPackageRoot("npm", "shared-dep", "1.0.0", "1111aaaa")
	if err != nil {
		t.Fatal(err)
	}
	pkgARoot, err := modules.FormatMultiVersionPackageRoot("npm", "pkg-a", "1.0.0", "2222bbbb")
	if err != nil {
		t.Fatal(err)
	}
	pkgBRoot, err := modules.FormatMultiVersionPackageRoot("npm", "pkg-b", "1.0.0", "3333cccc")
	if err != nil {
		t.Fatal(err)
	}

	rt, err := NewRuntime(RuntimeOptions{
		Modules:                reg,
		PackageContextProvider: func() *modules.PackageContext { return ctxPtr.Load() },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	// Dynamically register shared-dep + pkg-a + pkg-b AFTER NewRuntime, then swap snapshot atomically.
	if _, err := reg.RegisterVersionedPackage(modules.PackageInstance{
		Root:    sharedRoot,
		Name:    "shared-dep",
		Version: "1.0.0",
	}, map[string]string{
		"package.json": `{"name":"shared-dep","version":"1.0.0","type":"module","exports":"./index.mjs"}`,
		"index.mjs": `
			globalThis.__sharedInitCount = (globalThis.__sharedInitCount || 0) + 1;
			export const token = { id: globalThis.__sharedInitCount };
		`,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.RegisterVersionedPackage(modules.PackageInstance{
		Root:         pkgARoot,
		Name:         "pkg-a",
		Version:      "1.0.0",
		Dependencies: map[string]string{"shared-dep": sharedRoot},
	}, map[string]string{
		"package.json": `{"name":"pkg-a","version":"1.0.0","type":"module","exports":"./index.mjs"}`,
		"index.mjs":    `import { token } from "shared-dep"; export const aToken = token;`,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.RegisterVersionedPackage(modules.PackageInstance{
		Root:         pkgBRoot,
		Name:         "pkg-b",
		Version:      "1.0.0",
		Dependencies: map[string]string{"shared-dep": sharedRoot},
	}, map[string]string{
		"package.json": `{"name":"pkg-b","version":"1.0.0","type":"module","exports":"./index.mjs"}`,
		"index.mjs":    `import { token } from "shared-dep"; export const bToken = token;`,
	}); err != nil {
		t.Fatal(err)
	}

	ctxPtr.Store(&modules.PackageContext{
		RootDependencies: map[string]string{
			"pkg-a": pkgARoot,
			"pkg-b": pkgBRoot,
		},
		Packages: map[string]*modules.PackageInstance{
			sharedRoot: {Root: sharedRoot, Name: "shared-dep", Version: "1.0.0"},
			pkgARoot:   {Root: pkgARoot, Name: "pkg-a", Version: "1.0.0", Dependencies: map[string]string{"shared-dep": sharedRoot}},
			pkgBRoot:   {Root: pkgBRoot, Name: "pkg-b", Version: "1.0.0", Dependencies: map[string]string{"shared-dep": sharedRoot}},
		},
	})

	res, err := rt.Eval(context.Background(), `
		const a = await import("pkg-a");
		const b = await import("pkg-b");
		({
			sameInstance: a.aToken === b.bToken,
			initCount: globalThis.__sharedInitCount,
		})
	`, nil)
	if err != nil {
		t.Fatalf("PackageContextProvider eval failed: %v", err)
	}
	out := res.Value.(map[string]any)
	if out["sameInstance"] != true || out["initCount"] != int64(1) {
		t.Fatalf("shared transitive dep re-initialized or mismatched: %#v", out)
	}
}

// TestMargo441_R2_01_FailedCJSImportsBoundedInRealm covers Round-2 recheck 9d97539268eb:
//  1. Direct failed CJS imports fail before prevLink / EvaluateGraph (never entering Realm.instances).
//  2. Indirect failed CJS deps inside ESM graphs count toward MaxModules (failedRealmModules) so
//     Realm.instances can never grow unboundedly outside ModuleLimits.
func TestMargo441_R2_01_FailedCJSImportsBoundedInRealm(t *testing.T) {
	resolver := ESMResolverFunc(func(req ESMResolveRequest) (*ESMResolvedModule, error) {
		if strings.HasPrefix(req.Specifier, "parent-") {
			return &ESMResolvedModule{
				CanonicalID: "/" + req.Specifier + ".mjs",
				Format:      ESMFormatESM,
				Source:      []byte(`import c from "./dep-` + req.Specifier + `.cjs"; export default c;`),
			}, nil
		}
		if strings.HasPrefix(req.Specifier, "./dep-") {
			return &ESMResolvedModule{
				CanonicalID: "/" + strings.TrimPrefix(req.Specifier, "./"),
				Format:      ESMFormatCJS,
				Source:      []byte(`throw new Error("dep-boom");`),
			}, nil
		}
		return &ESMResolvedModule{
			CanonicalID: "/" + req.Specifier,
			Format:      ESMFormatCJS,
			Source:      []byte(`throw new Error("direct-boom");`),
		}, nil
	})

	rt, err := NewRuntime(RuntimeOptions{
		ESMResolver:  resolver,
		ModuleLimits: modules.Limits{MaxModules: 4, MaxDepth: 8, MaxTotalBytes: 16 * 1024},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	// Part 1: 20 direct failed CJS imports never enter Importer.links / Realm.instances.
	res, err := rt.Eval(context.Background(), `
		let directFailed = 0;
		for (let i = 0; i < 20; i++) {
			try { await import("direct-" + i + ".cjs"); } catch (_) { directFailed++; }
		}
		// Part 2: indirect ESM parents importing failing CJS deps must hit MaxModules=4 quickly.
		let limitHit = false;
		for (let i = 0; i < 10; i++) {
			try {
				await import("parent-" + i);
			} catch (e) {
				if (String(e.message).includes("limit")) {
					limitHit = true;
					break;
				}
			}
		}
		({ directFailed, limitHit })
	`, nil)
	if err != nil {
		t.Fatalf("failed CJS bounded test error: %v", err)
	}
	out := res.Value.(map[string]any)
	if out["directFailed"] != int64(20) || out["limitHit"] != true {
		t.Fatalf("unexpected failed CJS bounds result: %#v", out)
	}
}

// TestMargo441_R2_02_UnicodeEscapeCannotAccessPrivateImportGuard covers Round-2 finding bf3f4de44546:
// user code using Unicode escapes (e.g. __doro_\u0069g) must NEVER bind to the private
// outer `<doro:await>` guard, retrieve commitLiveImports/impStatic, or spoof Dynamic: false.
func TestMargo441_R2_02_UnicodeEscapeCannotAccessPrivateImportGuard(t *testing.T) {
	var seenDualDynamic []bool
	resolver := ESMResolverFunc(func(req ESMResolveRequest) (*ESMResolvedModule, error) {
		switch req.Specifier {
		case "entry":
			return &ESMResolvedModule{
				CanonicalID: "/entry.mjs",
				Format:      ESMFormatESM,
				Source:      []byte(`export const ok = 1;`),
			}, nil
		case "dual":
			seenDualDynamic = append(seenDualDynamic, req.Dynamic)
			return &ESMResolvedModule{
				CanonicalID: fmt.Sprintf("/dual-%v.mjs", req.Dynamic),
				Format:      ESMFormatESM,
				Source:      []byte(fmt.Sprintf(`export const dyn = %v;`, req.Dynamic)),
			}, nil
		default:
			return nil, fmt.Errorf("%w: %s", modules.ErrModuleNotFound, req.Specifier)
		}
	})

	rt, err := NewRuntime(RuntimeOptions{ESMResolver: resolver})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	res, err := rt.Eval(context.Background(), `
		import "entry";
		let escapedErr = "";
		try {
			const g = __doro_\u0069g;
			escapedErr = "LEAKED:" + typeof g + ":" + typeof g.commitLiveImports;
		} catch (e) {
			escapedErr = e.name;
		}
		const m = await import("dual");
		({ escapedErr, dyn: m.dyn })
	`, nil)
	if err != nil {
		t.Fatalf("unicode escape guard test failed: %v", err)
	}
	out := res.Value.(map[string]any)
	if out["escapedErr"] != "ReferenceError" || out["dyn"] != true {
		t.Fatalf("Unicode escape retrieved private import guard or spoofed Dynamic: %#v (seen=%v)", out, seenDualDynamic)
	}
}

// TestMargo441_R2_03_SyncRequireOnPendingAsyncImportPreservesDeps covers Round-2 finding 1385b1c762af:
// calling sync require('app') while dynamic import('app') is queued must not evict
// synthetic dependencies referenced by MoeJS's cached link graph.
func TestMargo441_R2_03_SyncRequireOnPendingAsyncImportPreservesDeps(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterPackage("app", map[string]string{
		"package.json": `{"name":"app","type":"module","exports":"./index.mjs"}`,
		"index.mjs":    `import dep from "./dep.cjs"; await 0; export const value = dep;`,
		"dep.cjs":      `module.exports = 42;`,
	}); err != nil {
		t.Fatal(err)
	}

	rt, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	res, err := rt.Eval(context.Background(), `
		const p = import("app");
		let reqErr = "";
		try { require("app"); } catch (e) { reqErr = e.message; }
		const m = await p;
		({ reqErr, value: m.value })
	`, nil)
	if err != nil {
		t.Fatalf("pending import + sync require test failed: %v", err)
	}
	out := res.Value.(map[string]any)
	if out["value"] != int64(42) || !strings.Contains(fmt.Sprint(out["reqErr"]), "ERR_REQUIRE_ASYNC_MODULE") {
		t.Fatalf("sync require corrupted pending async import graph: %#v", out)
	}
}

// TestMargo441_R2_04_LockedPackageUndeclaredDepNeverTriggersPrepare covers Round-2 finding af4f21b72bb2:
// a locked package in PackageContext importing an undeclared dependency (even if installed
// in RootDependencies) must NEVER invoke PrepareDynamicImport.
func TestMargo441_R2_04_LockedPackageUndeclaredDepNeverTriggersPrepare(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	var prepareCalls atomic.Int32

	rootA, err := modules.FormatMultiVersionPackageRoot("npm", "pkg-a", "1.0.0", "aaaa1111")
	if err != nil {
		t.Fatal(err)
	}
	rootB, err := modules.FormatMultiVersionPackageRoot("npm", "pkg-b", "1.0.0", "bbbb2222")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reg.RegisterVersionedPackage(modules.PackageInstance{
		Root:    rootA,
		Name:    "pkg-a",
		Version: "1.0.0",
	}, map[string]string{
		"package.json": `{"name":"pkg-a","version":"1.0.0","type":"module","exports":"./index.mjs"}`,
		"index.mjs":    `export async function tryPhantom() { return await import("pkg-b"); }`,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.RegisterVersionedPackage(modules.PackageInstance{
		Root:    rootB,
		Name:    "pkg-b",
		Version: "1.0.0",
	}, map[string]string{
		"package.json": `{"name":"pkg-b","version":"1.0.0","type":"module","exports":"./index.mjs"}`,
		"index.mjs":    `export const secret = 1;`,
	}); err != nil {
		t.Fatal(err)
	}

	pkgCtx := &modules.PackageContext{
		RootDependencies: map[string]string{"pkg-a": rootA, "pkg-b": rootB},
		Packages: map[string]*modules.PackageInstance{
			rootA: {Root: rootA, Name: "pkg-a", Version: "1.0.0"},
			rootB: {Root: rootB, Name: "pkg-b", Version: "1.0.0"},
		},
	}

	rt, err := NewRuntime(RuntimeOptions{
		Modules:        reg,
		PackageContext: pkgCtx,
		PrepareDynamicImport: func(ctx context.Context, specifier, referrer string) error {
			prepareCalls.Add(1)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	res, err := rt.Eval(context.Background(), `
		const a = await import("pkg-a");
		let msg = "";
		try { await a.tryPhantom(); } catch (e) { msg = e.message; }
		msg
	`, nil)
	if err != nil {
		t.Fatalf("locked phantom test failed: %v", err)
	}
	if res.Value == "" {
		t.Fatalf("expected phantom import to fail")
	}
	if prepareCalls.Load() != 0 {
		t.Fatalf("locked package undeclared dep triggered PrepareDynamicImport %d times", prepareCalls.Load())
	}
}

// TestMargo441_R2_05_PackageCannotSpoofWindowRootViaPublicImp covers Round-2 finding 8dce61552adf:
// a package script calling globalThis["<doro:await>"].imp("missing-pkg", "", fn) must NOT
// spoof window-root identity or trigger PrepareDynamicImport.
func TestMargo441_R2_05_PackageCannotSpoofWindowRootViaPublicImp(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	var prepareCalls atomic.Int32
	if err := reg.RegisterPackage("worker", map[string]string{
		"package.json": `{"name":"worker","type":"module","exports":"./index.mjs"}`,
		"index.mjs": `
			export function spoof() {
				return globalThis["<doro:await>"].imp("missing-pkg", "", () => "direct-fn");
			}
		`,
	}); err != nil {
		t.Fatal(err)
	}

	rt, err := NewRuntime(RuntimeOptions{
		Modules: reg,
		PrepareDynamicImport: func(ctx context.Context, specifier, referrer string) error {
			prepareCalls.Add(1)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	res, err := rt.Eval(context.Background(), `
		const w = await import("worker");
		w.spoof()
	`, nil)
	if err != nil {
		t.Fatalf("worker spoof test failed: %v", err)
	}
	if res.Value != "direct-fn" {
		t.Fatalf("expected direct-fn without PrepareDynamicImport, got %#v", res.Value)
	}
	if prepareCalls.Load() != 0 {
		t.Fatalf("package script spoofed window-root PrepareDynamicImport (%d calls)", prepareCalls.Load())
	}
}

// TestMargo441_R2_06_ExpiredHostDeadlineRejectsSavedPreparePromise covers Round-2 finding 68503da0f0c3:
// when a turn with a short deadline returns normally while PrepareDynamicImport is in flight
// and the original deadline expires, the saved import Promise must reject cleanly in a later
// turn instead of hanging forever.
func TestMargo441_R2_06_ExpiredHostDeadlineRejectsSavedPreparePromise(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	rt, err := NewRuntime(RuntimeOptions{
		Modules: reg,
		PrepareDynamicImport: func(ctx context.Context, specifier, referrer string) error {
			<-ctx.Done()
			return ctx.Err()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	ctx1, cancel1 := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel1()
	if _, err := rt.Eval(ctx1, `const saved = import("slow-pkg"); true`, nil); err != nil {
		t.Fatalf("turn-1 failed: %v", err)
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	res, err := rt.Eval(ctx2, `await saved.catch(e => e.message)`, nil)
	if err != nil {
		t.Fatalf("turn-2 awaiting saved promise failed/hung: %v", err)
	}
	msg, _ := res.Value.(string)
	if msg == "" {
		t.Fatalf("expected non-empty rejection message for expired PrepareDynamicImport")
	}
	if act := rt.Loop().BackgroundActivity(); act.PendingCalls != 0 {
		t.Fatalf("expired PrepareDynamicImport leaked PendingCalls: %+v", act)
	}
}

// TestMargo441_R2_07_PrepareFailureAndPanicSanitized covers Round-2 finding ff7685810e33:
// PrepareDynamicImport errors and panics must NOT leak private host diagnostics or raw panic
// details to JavaScript while preserving Go-side errors.Is on uncaught rejections.
func TestMargo441_R2_07_PrepareFailureAndPanicSanitized(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	rt, err := NewRuntime(RuntimeOptions{
		Modules: reg,
		PrepareDynamicImport: func(ctx context.Context, specifier, referrer string) error {
			if specifier == "panic-pkg" {
				panic("secret panic token /internal/cred/xyz")
			}
			return fmt.Errorf("private registry /secret/host/path: %w", modules.ErrModuleAccessDenied)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	res, err := rt.Eval(context.Background(), `
		const m1 = await import("denied-pkg").catch(e => e.message);
		const m2 = await import("panic-pkg").catch(e => e.message);
		({ m1, m2 })
	`, nil)
	if err != nil {
		t.Fatalf("prepare error sanitization test failed: %v", err)
	}
	out := res.Value.(map[string]any)
	m1, _ := out["m1"].(string)
	m2, _ := out["m2"].(string)
	if strings.Contains(m1, "private registry") || strings.Contains(m1, "/secret/host/path") {
		t.Fatalf("PrepareDynamicImport error leaked private host details to JS: %q", m1)
	}
	if strings.Contains(m2, "secret panic token") || strings.Contains(m2, "/internal/cred/xyz") {
		t.Fatalf("PrepareDynamicImport panic leaked raw panic details to JS: %q", m2)
	}

	// Uncaught: Go-side errors.Is must still match modules.ErrModuleAccessDenied.
	_, err = rt.Eval(context.Background(), `await import("denied-pkg")`, nil)
	if err == nil || !errors.Is(err, modules.ErrModuleAccessDenied) {
		t.Fatalf("Go error lost ErrModuleAccessDenied sentinel: %v", err)
	}
}

// TestMargo441_R2_08_SharedTLATimerSurvivesFirstSubscriberCancel covers Round-2 finding f574570ac9f0:
// canceling Turn A while Turn B is also awaiting a shared TLA module whose post-TLA
// setTimeout completes initialization must NOT cancel the shared timer or hang Turn B.
func TestMargo441_R2_08_SharedTLATimerSurvivesFirstSubscriberCancel(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	timerArmed := make(chan struct{}, 1)
	if err := reg.RegisterNative("sig", map[string]any{
		"armed": NewSyncFunc("armed", func(ctx context.Context, _ []any) (any, error) {
			select {
			case timerArmed <- struct{}{}:
			default:
			}
			return true, nil
		}),
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("slow-timer", map[string]string{
		"package.json": `{"name":"slow-timer","type":"module","exports":"./index.mjs"}`,
		"index.mjs": `
			import { armed } from "sig";
			await 0;
			await new Promise(resolve => {
				setTimeout(resolve, 120);
				armed();
			});
			export const ok = true;
		`,
	}); err != nil {
		t.Fatal(err)
	}

	rt, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	ctxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()
	doneA := make(chan error, 1)
	go func() {
		_, e := rt.Eval(ctxA, `const m = await import("slow-timer"); m.ok`, nil)
		doneA <- e
	}()

	<-timerArmed

	// Start Turn B subscribing to the same in-flight TLA module, then cancel Turn A before timer fires.
	doneB := make(chan ExecResult, 1)
	errB := make(chan error, 1)
	go func() {
		ctxB, cancelB := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancelB()
		r, e := rt.Eval(ctxB, `const m = await import("slow-timer"); m.ok`, nil)
		if e != nil {
			errB <- e
			return
		}
		doneB <- r
	}()

	time.Sleep(25 * time.Millisecond)
	cancelA()
	<-doneA

	select {
	case e := <-errB:
		t.Fatalf("Turn B failed after Turn A canceled: %v", e)
	case r := <-doneB:
		if r.Value != true {
			t.Fatalf("Turn B got unexpected result: %#v", r.Value)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("Turn B hung waiting for shared TLA timer after Turn A canceled")
	}
}

// TestMargo441_R2_09_SharedTLAHostCallAndPostTLARequestExit covers Round-2 finding a162f9429ce7:
//  1. Canceling Turn A while Turn B is also awaiting a shared TLA module blocked on an
//     async HostFunc must settle the shared module cleanly for Turn B (never hanging,
//     never replaying the HostFunc).
//  2. A synchronous HostFunc returning RequestExit(ctx, code) after TLA resume must
//     terminate the foreground turn with ExitRequested == true and ExitCode == code.
func TestMargo441_R2_09_SharedTLAHostCallAndPostTLARequestExit(t *testing.T) {
	var hostCalls atomic.Int32
	entered := make(chan struct{}, 1)

	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("probe", map[string]any{
		"slowHost": NewFunc("slowHost", func(ctx context.Context, _ []any) (any, error) {
			hostCalls.Add(1)
			select {
			case entered <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}),
		"exitNow": NewSyncFunc("exitNow", func(ctx context.Context, _ []any) (any, error) {
			return nil, RequestExit(ctx, 7)
		}),
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("slow-host", map[string]string{
		"package.json": `{"name":"slow-host","type":"module","exports":"./index.mjs"}`,
		"index.mjs": `
			import { slowHost } from "probe";
			await 0;
			export const value = await slowHost();
		`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("exit-tla", map[string]string{
		"package.json": `{"name":"exit-tla","type":"module","exports":"./index.mjs"}`,
		"index.mjs": `
			import { exitNow } from "probe";
			await 0;
			exitNow();
			export const unreachable = true;
		`,
	}); err != nil {
		t.Fatal(err)
	}

	rt, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	// Part 1: Turn A and Turn B both await slow-host; cancel Turn A -> Turn B must get clean rejection (not hang) and slowHost runs once.
	ctxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()
	doneA := make(chan error, 1)
	go func() {
		_, e := rt.Eval(ctxA, `await import("slow-host")`, nil)
		doneA <- e
	}()

	<-entered

	doneB := make(chan error, 1)
	go func() {
		ctxB, cancelB := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancelB()
		_, e := rt.Eval(ctxB, `await import("slow-host")`, nil)
		doneB <- e
	}()

	time.Sleep(25 * time.Millisecond)
	cancelA()
	<-doneA

	select {
	case e := <-doneB:
		if e == nil {
			t.Fatalf("expected Turn B to receive rejection after shared host call canceled")
		}
		if errors.Is(e, context.DeadlineExceeded) {
			t.Fatalf("Turn B hung until its own timeout instead of settling promptly: %v", e)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("Turn B hung waiting for shared TLA host call after Turn A canceled")
	}
	if n := hostCalls.Load(); n != 1 {
		t.Fatalf("shared TLA host call was replayed (%d calls, want 1)", n)
	}

	// Part 2: RequestExit from a sync HostFunc called after TLA resume must exit the foreground turn.
	resExit, err := rt.Eval(context.Background(), `await import("exit-tla"); "unreachable"`, nil)
	if err != nil {
		t.Fatalf("post-TLA RequestExit returned error instead of clean exit: %v", err)
	}
	if !resExit.ExitRequested || resExit.ExitCode != 7 {
		t.Fatalf("post-TLA RequestExit did not trigger foreground exit: %+v", resExit)
	}
}
