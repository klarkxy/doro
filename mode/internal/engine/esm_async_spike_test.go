package engine

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/mode/internal/modules"
)

func TestESM_PureGraphLiveBindingsCyclesTLAAndReuse(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterPackage("esm-suite", map[string]string{
		"package.json": `{"name":"esm-suite","type":"module","exports":{".":{"import":"./index.mjs","default":"./index.mjs"},"./ts":"./typed.ts","./data":"./data.json"}}`,
		"counter.mjs": `
			globalThis.__esmInitCount = (globalThis.__esmInitCount || 0) + 1;
			export let count = 10;
			export function inc(by = 1) { count += by; return count; }
			export const sharedBox = { value: "initial" };
		`,
		"reexport.mjs": `
			export { count, inc } from "./counter.mjs";
			export * as counterNS from "./counter.mjs";
			export const metaInfo = {
				url: import.meta.url,
				filename: import.meta.filename,
				dirname: import.meta.dirname,
				resolved: import.meta.resolve("./counter.mjs"),
			};
		`,
		"cycle_a.mjs": `
			import { bVal, getA } from "./cycle_b.mjs";
			export function aName() { return "from-a"; }
			export const aSummary = bVal + ":" + getA();
		`,
		"cycle_b.mjs": `
			import { aName } from "./cycle_a.mjs";
			export const bVal = "from-b";
			export function getA() { return aName(); }
		`,
		"tla.mjs": `
			import { inc } from "./counter.mjs";
			await new Promise(r => setTimeout(r, 10));
			export const tlaValue = inc(5);
		`,
		"index.mjs": `
			import { count, inc, counterNS, metaInfo } from "./reexport.mjs";
			import { aSummary } from "./cycle_a.mjs";
			import { tlaValue } from "./tla.mjs";
			export { count, inc, counterNS, metaInfo, aSummary, tlaValue };
		`,
		"typed.ts": `
			export interface Pair<T> { left: T; right: T; }
			export type NumPair = Pair<number>;
			export function addPair(p: NumPair): number {
				return (p.left as number) + p.right;
			}
		`,
		"data.json": `{"name":"doro","version":1,"nested":{"ok":true}}`,
	}); err != nil {
		t.Fatalf("RegisterPackage: %v", err)
	}

	r1, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatalf("NewRuntime r1: %v", err)
	}
	defer r1.Close()

	// Turn 1: dynamic import() of ESM graph with live bindings, re-exports, cycles, TLA, import.meta, TS, JSON.
	res1 := mustEval(t, r1, `
		const m = await import("esm-suite");
		const before = m.count;
		m.inc(7);
		const after = m.count; // live binding updated!
		const nsAfter = m.counterNS.count;
		m.counterNS.sharedBox.value = "mutated-in-r1";

		const tsMod = await import("esm-suite/ts");
		const sum = tsMod.addPair({ left: 19, right: 23 });

		const jsonMod = await import("esm-suite/data");
		({
			initCount: globalThis.__esmInitCount,
			before,
			after,
			nsAfter,
			tlaValue: m.tlaValue,
			aSummary: m.aSummary,
			metaUrl: m.metaInfo.url,
			metaFilename: m.metaInfo.filename,
			metaDirname: m.metaInfo.dirname,
			metaResolved: m.metaInfo.resolved,
			tsSum: sum,
			jsonName: jsonMod.default.name,
			jsonNestedOk: jsonMod.default.nested.ok,
		})
	`, nil)
	m1 := res1.Value.(map[string]any)
	if m1["initCount"] != int64(1) {
		t.Fatalf("initCount = %v, want 1", m1["initCount"])
	}
	if m1["before"] != int64(15) || m1["after"] != int64(22) || m1["nsAfter"] != int64(22) || m1["tlaValue"] != int64(15) {
		t.Fatalf("live binding / TLA mismatch: %#v", m1)
	}
	if m1["aSummary"] != "from-b:from-a" {
		t.Fatalf("circular dep mismatch: %#v", m1["aSummary"])
	}
	if m1["metaUrl"] != "doro-pkg:///node_modules/esm-suite/reexport.mjs" ||
		m1["metaFilename"] != "/node_modules/esm-suite/reexport.mjs" ||
		m1["metaDirname"] != "/node_modules/esm-suite" ||
		m1["metaResolved"] != "doro-pkg:///node_modules/esm-suite/counter.mjs" {
		t.Fatalf("import.meta mismatch: %#v", m1)
	}
	if m1["tsSum"] != int64(42) || m1["jsonName"] != "doro" || m1["jsonNestedOk"] != true {
		t.Fatalf("TS/JSON import mismatch: %#v", m1)
	}

	// Turn 2: re-importing reuses the exact same ESM module instance (initCount stays 1).
	res2 := mustEval(t, r1, `
		const m2 = await import("esm-suite");
		({ initCount: globalThis.__esmInitCount, count: m2.count })
	`, nil)
	m2 := res2.Value.(map[string]any)
	if m2["initCount"] != int64(1) || m2["count"] != int64(22) {
		t.Fatalf("turn-2 reuse failed: %#v", m2)
	}

	// Separate Runtime r2 has strictly isolated per-VM module instances (zero mutable export leak).
	r2, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatalf("NewRuntime r2: %v", err)
	}
	defer r2.Close()
	resR2 := mustEval(t, r2, `
		const m = await import("esm-suite");
		({ initCount: globalThis.__esmInitCount, count: m.count, box: m.counterNS.sharedBox.value })
	`, nil)
	mr2 := resR2.Value.(map[string]any)
	if mr2["initCount"] != int64(1) || mr2["count"] != int64(15) || mr2["box"] != "initial" {
		t.Fatalf("cross-window ESM state leaked: %#v", mr2)
	}
}

func TestESM_SyntheticNativeAndCJSInteropSingleInit(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("hostmath", map[string]any{
		"PI": 3.14,
		"double": NewSyncFunc("hostmath.double", func(_ context.Context, args []any) (any, error) {
			n, _ := args[0].(int64)
			return n * 2, nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	if err := reg.RegisterPackage("cjs-first-import", map[string]string{
		"package.json": `{"name":"cjs-first-import","main":"index.cjs"}`,
		"index.cjs": `
			globalThis.__cjs1Inits = (globalThis.__cjs1Inits || 0) + 1;
			exports.add = (a, b) => a + b;
			exports.tag = "cjs1";
			exports.loadESM = () => import("./helper.mjs");
		`,
		"helper.mjs": `export const helperVal = "from-esm-via-cjs";`,
	}); err != nil {
		t.Fatalf("RegisterPackage cjs1: %v", err)
	}

	if err := reg.RegisterPackage("cjs-first-require", map[string]string{
		"package.json": `{"name":"cjs-first-require","main":"index.cjs"}`,
		"index.cjs": `
			globalThis.__cjs2Inits = (globalThis.__cjs2Inits || 0) + 1;
			const dynKey = "dynamic" + "Prop";
			module.exports = { staticProp: 7 };
			module.exports[dynKey] = 99;
		`,
	}); err != nil {
		t.Fatalf("RegisterPackage cjs2: %v", err)
	}

	if err := reg.RegisterPackage("esm-uses-cjs", map[string]string{
		"package.json": `{"name":"esm-uses-cjs","type":"module","main":"index.mjs"}`,
		"index.mjs": `
			import cjsDefault, { add, tag } from "cjs-first-import";
			import hostDefault, { double as hostDouble, PI } from "hostmath";
			export const sum = add(3, 4);
			export const tagVal = tag;
			export const sameDefault = cjsDefault.add === add;
			export const hostOut = hostDouble(21);
			export const piVal = PI;
			export const hostSame = hostDefault.double === hostDouble;
		`,
	}); err != nil {
		t.Fatalf("RegisterPackage esm-uses-cjs: %v", err)
	}

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	res := mustEval(t, r, `
		// 1. ESM imports CJS + Native before require() -> single init when require() follows.
		const esm = await import("esm-uses-cjs");
		const cjsReq = require("cjs-first-import");
		const cjsImp = await import("cjs-first-import");
		const hostReq = require("hostmath");
		const hostImp = await import("hostmath");

		// 2. CJS calls dynamic import("./helper.mjs") relative to its own package path.
		const relHelper = await cjsReq.loadESM();

		// 3. require() runs BEFORE import() -> single init + dynamic own enumerable exports exposed.
		const cjs2Req = require("cjs-first-require");
		const cjs2Imp = await import("cjs-first-require");

		({
			sum: esm.sum,
			tagVal: esm.tagVal,
			sameDefault: esm.sameDefault,
			hostOut: esm.hostOut,
			piVal: esm.piVal,
			hostSame: esm.hostSame,
			cjs1Inits: globalThis.__cjs1Inits,
			cjs1SameObj: cjsReq === cjsImp.default,
			hostSameObj: hostReq === hostImp.default,
			relHelperVal: relHelper.helperVal,
			cjs2Inits: globalThis.__cjs2Inits,
			cjs2SameObj: cjs2Req === cjs2Imp.default,
			cjs2Static: cjs2Imp.staticProp,
			cjs2Dynamic: cjs2Imp.dynamicProp,
		})
	`, nil)
	m := res.Value.(map[string]any)
	if m["sum"] != int64(7) || m["tagVal"] != "cjs1" || m["sameDefault"] != true ||
		m["hostOut"] != int64(42) || m["piVal"] != float64(3.14) || m["hostSame"] != true {
		t.Fatalf("ESM->CJS/Native static interop mismatch: %#v", m)
	}
	if m["cjs1Inits"] != int64(1) || m["cjs1SameObj"] != true || m["hostSameObj"] != true {
		t.Fatalf("single-init identity mismatch (import-first): %#v", m)
	}
	if m["relHelperVal"] != "from-esm-via-cjs" {
		t.Fatalf("CJS relative import() failed: %#v", m["relHelperVal"])
	}
	if m["cjs2Inits"] != int64(1) || m["cjs2SameObj"] != true || m["cjs2Static"] != int64(7) || m["cjs2Dynamic"] != int64(99) {
		t.Fatalf("single-init identity mismatch (require-first): %#v", m)
	}
}

func TestESM_PluggableResolverDiagnosticsAndLimits(t *testing.T) {
	// 1. Pluggable ESMResolver hook (Wave 2 #430 integration surface).
	customRes := ESMResolverFunc(func(req ESMResolveRequest) (*ESMResolvedModule, error) {
		switch req.Specifier {
		case "virtual:hello":
			return &ESMResolvedModule{
				CanonicalID: "/virtual/hello.mjs",
				URL:         "file:///virtual/hello.mjs",
				PackageRoot: "/virtual",
				Format:      ESMFormatESM,
				Source:      []byte(`import { suffix } from "./suffix.mjs"; export const msg = "hi" + suffix;`),
			}, nil
		case "./suffix.mjs":
			if req.ReferrerID == "/virtual/hello.mjs" {
				return &ESMResolvedModule{
					CanonicalID: "/virtual/suffix.mjs",
					URL:         "file:///virtual/suffix.mjs",
					PackageRoot: "/virtual",
					Format:      ESMFormatESM,
					Source:      []byte(`export const suffix = "-plugged";`),
				}, nil
			}
		}
		return nil, modules.ErrModuleNotFound
	})
	rCustom, err := NewRuntime(RuntimeOptions{ESMResolver: customRes})
	if err != nil {
		t.Fatalf("NewRuntime custom: %v", err)
	}
	defer rCustom.Close()
	if got := mustEval(t, rCustom, `(await import("virtual:hello")).msg`, nil).Value; got != "hi-plugged" {
		t.Fatalf("custom ESMResolver got %v, want hi-plugged", got)
	}

	// 2. Distinct diagnostics: unmounted builtin vs unmounted cap vs uninstalled vs unsupported format.
	reg := modules.NewStaticRegistry(nil)
	_ = reg.RegisterSource("/node_modules/native-addon/index.node", []byte("ELF"))
	_ = reg.RegisterSource("/node_modules/native-addon/package.json", []byte(`{"name":"native-addon","main":"index.node"}`))
	rDiag, err := NewRuntime(RuntimeOptions{
		Modules: reg,
		UnavailableCapabilities: []UnavailableCapability{
			{Name: "exec", Reason: "enable with --cap exec"},
		},
	})
	if err != nil {
		t.Fatalf("NewRuntime diag: %v", err)
	}
	defer rDiag.Close()

	_, errBuiltin := rDiag.Eval(t.Context(), `await import("node:fs")`, nil)
	if !errors.Is(errBuiltin, modules.ErrModuleNotFound) || !strings.Contains(errBuiltin.Error(), "not mounted") {
		t.Fatalf("unmounted node:fs err = %v, want not mounted + ErrModuleNotFound", errBuiltin)
	}
	_, errUnmountedCap := rDiag.Eval(t.Context(), `await import("exec")`, nil)
	if !errors.Is(errUnmountedCap, modules.ErrModuleNotFound) || !strings.Contains(errUnmountedCap.Error(), "not mounted") {
		t.Fatalf("unmounted cap exec err = %v, want not mounted + ErrModuleNotFound", errUnmountedCap)
	}
	_, errUninstalled := rDiag.Eval(t.Context(), `await import("nonexistent-pkg-xyz")`, nil)
	if !errors.Is(errUninstalled, modules.ErrModuleNotFound) || strings.Contains(errUninstalled.Error(), "nonexistent-pkg-xyz") {
		t.Fatalf("uninstalled pkg err = %v, want sanitized ErrModuleNotFound", errUninstalled)
	}
	_, errAddon := rDiag.Eval(t.Context(), `await import("native-addon")`, nil)
	if !errors.Is(errAddon, modules.ErrUnsupportedFormat) {
		t.Fatalf(".node addon err = %v, want ErrUnsupportedFormat", errAddon)
	}

	// 3. Budgets: MaxDepth, MaxModules, MaxTotalBytes.
	regLim := modules.NewStaticRegistry(nil)
	_ = regLim.RegisterPackage("deep", map[string]string{
		"package.json": `{"name":"deep","type":"module","main":"m1.mjs"}`,
		"m1.mjs":       `import { v as v2 } from "./m2.mjs"; export const out = v2 + 1;`,
		"m2.mjs":       `import { v as v3 } from "./m3.mjs"; export const v = v3 + 1;`,
		"m3.mjs":       `export const v = 1;`,
	})
	rDepth, err := NewRuntime(RuntimeOptions{
		Modules:      regLim,
		ModuleLimits: modules.Limits{MaxDepth: 2},
	})
	if err != nil {
		t.Fatalf("NewRuntime depth: %v", err)
	}
	defer rDepth.Close()
	if _, err := rDepth.Eval(t.Context(), `await import("deep")`, nil); !errors.Is(err, modules.ErrModuleLimitExceeded) {
		t.Fatalf("MaxDepth err = %v, want ErrModuleLimitExceeded", err)
	}

	rCount, err := NewRuntime(RuntimeOptions{
		Modules:      regLim,
		ModuleLimits: modules.Limits{MaxModules: 2},
	})
	if err != nil {
		t.Fatalf("NewRuntime count: %v", err)
	}
	defer rCount.Close()
	if _, err := rCount.Eval(t.Context(), `await import("deep")`, nil); !errors.Is(err, modules.ErrModuleLimitExceeded) {
		t.Fatalf("MaxModules err = %v, want ErrModuleLimitExceeded", err)
	}

	rBytes, err := NewRuntime(RuntimeOptions{
		Modules:      regLim,
		ModuleLimits: modules.Limits{MaxTotalBytes: 20},
	})
	if err != nil {
		t.Fatalf("NewRuntime bytes: %v", err)
	}
	defer rBytes.Close()
	if _, err := rBytes.Eval(t.Context(), `await import("deep")`, nil); !errors.Is(err, modules.ErrModuleLimitExceeded) {
		t.Fatalf("MaxTotalBytes err = %v, want ErrModuleLimitExceeded", err)
	}
}

func TestNodeBufferAndNodeGlobals(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	_ = reg.RegisterPackage("buf-consumer", map[string]string{
		"package.json": `{"name":"buf-consumer","type":"module","main":"index.mjs"}`,
		"index.mjs": `
			import { Buffer as NamedBuf, isUtf8 } from "node:buffer";
			import DefaultBufMod from "buffer";
			export function encode(s) {
				const b = NamedBuf.from(s, "utf8");
				return {
					hex: b.toString("hex"),
					b64: b.toString("base64"),
					isBuf: NamedBuf.isBuffer(b),
					isU8: b instanceof Uint8Array,
					sameGlobal: NamedBuf === globalThis.Buffer,
					sameDefault: DefaultBufMod.Buffer === NamedBuf,
					utf8Ok: isUtf8(b),
				};
			}
		`,
	})

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	res := mustEval(t, r, `
		const reqNodeBuf = require("node:buffer");
		const reqBareBuf = require("buffer");
		const impNodeBuf = await import("node:buffer");
		const impBareBuf = await import("buffer");
		const consumer = await import("buf-consumer");
		const enc = consumer.encode("doro");
		({
			globalEq: global === globalThis,
			globalEnum: Object.keys(globalThis).includes("global"),
			windowType: typeof window,
			selfType: typeof self,
			bufType: typeof Buffer,
			reqImpSameDefault: reqNodeBuf === impNodeBuf.default && reqBareBuf === impBareBuf.default && reqNodeBuf === reqBareBuf,
			allBufCtorSame: reqNodeBuf.Buffer === impNodeBuf.Buffer && impNodeBuf.Buffer === Buffer,
			concatStr: Buffer.concat([Buffer.from("hi "), Buffer.from("doro")]).toString("utf8"),
			enc,
		})
	`, nil)
	m := res.Value.(map[string]any)
	if m["globalEq"] != true || m["globalEnum"] != false || m["windowType"] != "undefined" || m["selfType"] != "undefined" {
		t.Fatalf("global/window/self contract mismatch: %#v", m)
	}
	if m["bufType"] != "function" || m["reqImpSameDefault"] != true || m["allBufCtorSame"] != true || m["concatStr"] != "hi doro" {
		t.Fatalf("Buffer identity/API mismatch: %#v", m)
	}
	enc := m["enc"].(map[string]any)
	if enc["hex"] != "646f726f" || enc["b64"] != "ZG9ybw==" || enc["isBuf"] != true || enc["isU8"] != true ||
		enc["sameGlobal"] != true || enc["sameDefault"] != true || enc["utf8Ok"] != true {
		t.Fatalf("ESM node:buffer mismatch: %#v", enc)
	}
}

// #432 First Joint Experiment (part b):
// Two subscribers in one window + stateful ESM counter + suspended TLA + delayed host write.
// Cooperative cancel of Turn A must:
//   - abort Turn A cleanly and prevent new host writes after cancel,
//   - leave Turn B's subscriber, existing window variables, stateful counter, and other modules usable.
func TestSpike432_CooperativeCancelSuspendedTLAAndDelayedHostWrite(t *testing.T) {
	var writesMu sync.Mutex
	var writes []string
	writeStarted := make(chan struct{}, 2)

	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("sink", map[string]any{
		"delayedWrite": NewFunc("sink.delayedWrite", func(ctx context.Context, args []any) (any, error) {
			tag, _ := args[0].(string)
			select {
			case writeStarted <- struct{}{}:
			default:
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(120 * time.Millisecond):
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				writesMu.Lock()
				writes = append(writes, tag)
				writesMu.Unlock()
				return "wrote:" + tag, nil
			}
		}),
	}); err != nil {
		t.Fatalf("RegisterNative sink: %v", err)
	}

	if err := reg.RegisterPackage("spike-esm", map[string]string{
		"package.json": `{"name":"spike-esm","type":"module","exports":{".":"./counter.mjs","./tla":"./tla.mjs","./other":"./other.mjs"}}`,
		"counter.mjs": `
			import { delayedWrite } from "sink";
			export let count = 0;
			export function inc() { return ++count; }
			export async function writeAfterDelay(tag) {
				return await delayedWrite(tag);
			}
		`,
		"tla.mjs": `
			import { inc } from "./counter.mjs";
			export const beforeGate = inc();
			await globalThis.__tlaGate;
			export const afterGate = inc();
		`,
		"other.mjs": `export const ok = "other-still-loads";`,
	}); err != nil {
		t.Fatalf("RegisterPackage spike-esm: %v", err)
	}

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	// Setup window var, shared Promise with two subscribers, and TLA gate.
	mustEval(t, r, `
		let winState = "preserved";
		let resolveShared, resolveGate;
		globalThis.__shared = new Promise(r => { resolveShared = r; });
		globalThis.__resolveShared = resolveShared;
		globalThis.__tlaGate = new Promise(r => { resolveGate = r; });
		globalThis.__resolveGate = resolveGate;
		const c = await import("spike-esm");
		c.inc(); // count = 1
	`, nil)

	// Launch Turn B (surviving subscriber awaiting __shared) and Turn A (awaiting suspended TLA + delayed host write).
	// Start Turn A awaiting suspended TLA and cancel Turn A cooperatively while Turn B stays subscribed.
	ctxA1, cancelA1 := context.WithCancel(t.Context())
	errA1Ch := make(chan error, 1)
	go func() {
		_, err := r.Eval(ctxA1, `
			const tla = await import("spike-esm/tla");
			return tla.afterGate;
		`, nil)
		errA1Ch <- err
	}()

	// Wait briefly for Turn A to enter suspended TLA wait, then cooperatively cancel Turn A.
	time.Sleep(30 * time.Millisecond)
	cancelA1()
	if errA1 := <-errA1Ch; errA1 == nil || !errors.Is(errA1, context.Canceled) {
		t.Fatalf("Turn A1 cooperative cancel during suspended TLA = %v, want context.Canceled", errA1)
	}

	// Next, start Turn A2 calling the ESM module's delayed host write AND Turn B subscribed to __shared.
	ctxA2, cancelA2 := context.WithCancel(t.Context())
	errA2Ch := make(chan error, 1)
	go func() {
		_, err := r.Eval(ctxA2, `
			const c = await import("spike-esm");
			await c.writeAfterDelay("from-canceled-A2");
		`, nil)
		errA2Ch <- err
	}()

	resBCh := make(chan ExecResult, 1)
	errBCh := make(chan error, 1)
	go func() {
		res, err := r.Eval(t.Context(), `
			const v = await globalThis.__shared;
			const c = await import("spike-esm");
			const other = await import("spike-esm/other");
			({ shared: v, count: c.inc(), winState, other: other.ok })
		`, nil)
		resBCh <- res
		errBCh <- err
	}()

	// Wait until Turn A2's delayedWrite has started, then cancel Turn A2 BEFORE the 120ms write completes.
	select {
	case <-writeStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Turn A2 delayedWrite to start")
	}
	cancelA2()
	if errA2 := <-errA2Ch; errA2 == nil || !errors.Is(errA2, context.Canceled) {
		t.Fatalf("Turn A2 cancel during delayedWrite = %v, want context.Canceled", errA2)
	}

	// Settle both __shared (for Turn B) and __tlaGate (so suspended TLA settles cleanly).
	mustEval(t, r, `
		globalThis.__resolveShared("ok-B");
		globalThis.__resolveGate();
	`, nil)

	if errB := <-errBCh; errB != nil {
		t.Fatalf("Turn B failed after Turn A cancel: %v", errB)
	}
	mB := (<-resBCh).Value.(map[string]any)
	if mB["shared"] != "ok-B" || mB["winState"] != "preserved" || mB["other"] != "other-still-loads" {
		t.Fatalf("Turn B unexpected result: %#v", mB)
	}

	// Verify TLA settled cleanly (NOT poisoned by cooperative cancel!) and NO write occurred from canceled A2.
	time.Sleep(160 * time.Millisecond)
	writesMu.Lock()
	gotWrites := append([]string(nil), writes...)
	writesMu.Unlock()
	if len(gotWrites) != 0 {
		t.Fatalf("canceled Turn A2 performed host write after cancel: %v", gotWrites)
	}
	tlaCheck := mustEval(t, r, `
		const tla = await import("spike-esm/tla");
		({ before: tla.beforeGate, after: tla.afterGate, winState })
	`, nil).Value.(map[string]any)
	if tlaCheck["winState"] != "preserved" || tlaCheck["before"].(int64) < 2 || tlaCheck["after"].(int64) <= tlaCheck["before"].(int64) {
		t.Fatalf("suspended TLA did not settle cleanly after cooperative cancel: %#v", tlaCheck)
	}
}

// #432 First Joint Experiment (part c):
// Hard interrupt (timeout during CPU spin after TLA suspension) stops the module via
// MoeJS's asyncModuleStopped, leaves the VM alive for existing vars & other modules,
// and subsequent import() of that interrupted module surfaces a clear VM-reset diagnostic.
func TestSpike432_HardInterruptAsyncModuleStoppedRecovery(t *testing.T) {
	entered := make(chan struct{}, 1)
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("probe", map[string]any{
		"entered": NewSyncFunc("probe.entered", func(_ context.Context, _ []any) (any, error) {
			select {
			case entered <- struct{}{}:
			default:
			}
			return true, nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNative probe: %v", err)
	}
	if err := reg.RegisterPackage("hard-tla", map[string]string{
		"package.json": `{"name":"hard-tla","type":"module","exports":{".":"./spin.mjs","./healthy":"./healthy.mjs"}}`,
		"spin.mjs": `
			import probe from "probe";
			await new Promise(r => setTimeout(r, 5));
			probe.entered();
			while (true) {}
			export const unreachable = 1;
		`,
		"healthy.mjs": `export const ok = "still-healthy";`,
	}); err != nil {
		t.Fatalf("RegisterPackage hard-tla: %v", err)
	}

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	mustEval(t, r, `let survivor = 123;`, nil)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		_, evalErr := r.Eval(ctx, `await import("hard-tla")`, nil)
		errCh <- evalErr
	}()

	select {
	case <-entered:
		cancel()
	case evalErr := <-errCh:
		t.Fatalf("hard-tla finished before entering spin loop: %v", evalErr)
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("timed out waiting for hard-tla to resume after TLA and enter spin loop")
	}

	var errSpin error
	select {
	case errSpin = <-errCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for hard-interrupted eval to unwind")
	}
	if errSpin == nil || !errors.Is(errSpin, context.Canceled) {
		t.Fatalf("hard-interrupt TLA spin err = %v, want context.Canceled", errSpin)
	}

	// Existing window state and other ESM modules remain healthy on the same VM.
	resHealthy := mustEval(t, r, `
		const h = await import("hard-tla/healthy");
		({ survivor, ok: h.ok })
	`, nil)
	mh := resHealthy.Value.(map[string]any)
	if mh["survivor"] != int64(123) || mh["ok"] != "still-healthy" {
		t.Fatalf("VM unhealthy after hard-interrupted TLA: %#v", mh)
	}

	// Re-importing the hard-interrupted module reflects MoeJS's honest asyncModuleStopped
	// contract with an actionable VM-reset hint (and without leaking host interrupt internals).
	retryCtx, retryCancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer retryCancel()
	_, errRetry := r.Eval(retryCtx, `await import("hard-tla")`, nil)
	if errRetry == nil {
		t.Fatal("expected error when re-importing hard-interrupted TLA module")
	}
	if !strings.Contains(errRetry.Error(), "its evaluation was interrupted") || !strings.Contains(errRetry.Error(), "reset the window/VM") {
		t.Fatalf("unexpected retry diagnostic for interrupted TLA module: %v", errRetry)
	}
}

// #432 part d: Existing interactive REPL semantics (top-level return, await,
// trailing expr, _/_n history, persistent let/const/class, and require()) remain 100% intact.
func TestESM_PreservesInteractiveREPLContract(t *testing.T) {
	var cjsInits atomic.Int64
	reg := modules.NewStaticRegistry(nil)
	_ = reg.RegisterNative("probe", map[string]any{
		"mark": NewSyncFunc("probe.mark", func(_ context.Context, _ []any) (any, error) {
			return cjsInits.Add(1), nil
		}),
	})
	_ = reg.RegisterPackage("legacy-cjs", map[string]string{
		"package.json": `{"name":"legacy-cjs","main":"index.js"}`,
		"index.js":     `exports.n = require("probe").mark();`,
	})
	_ = reg.RegisterPackage("modern-esm", map[string]string{
		"package.json": `{"name":"modern-esm","type":"module","main":"index.mjs"}`,
		"index.mjs":    `export const factor = 10;`,
	})

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	r1 := mustEval(t, r, `
		const cjs = require("legacy-cjs");
		const esm = await import("modern-esm");
		let acc = cjs.n * esm.factor;
		class Box { constructor(v) { this.v = v; } }
		acc
	`, nil)
	if r1.Value != int64(10) || r1.ResultRef != "_1" {
		t.Fatalf("turn 1 unexpected: %+v", r1)
	}

	r2 := mustEval(t, r, `
		acc += await Promise.resolve(5);
		return new Box(_1 + acc).v;
	`, nil)
	if r2.Value != int64(25) || r2.ResultRef != "_2" {
		t.Fatalf("turn 2 unexpected: %+v", r2)
	}

	r3 := mustEval(t, r, `_ + _2`, nil)
	if r3.Value != int64(50) {
		t.Fatalf("turn 3 history mismatch: %+v", r3)
	}
}
