package engine

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/mode/internal/modules"
)

func TestCommonJS_TwoLevelDepsCacheReuseAndExports(t *testing.T) {
	var modBInits atomic.Int32

	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("probe", map[string]any{
		"onBInit": NewSyncFunc("probe.onBInit", func(context.Context, []any) (any, error) {
			return modBInits.Add(1), nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}
	if err := reg.RegisterPackage("mod-a", map[string]string{
		"package.json": `{"name":"mod-a","main":"./lib/entry.js"}`,
		"lib/entry.js": `
			const helper = require("./helper");
			const modB = require("mod-b");
			let count = 0;
			module.exports = {
				inc() { count++; return count; },
				fromB() { return modB.value(); },
				meta() { return { file: __filename, dir: __dirname, h: helper.tag }; },
			};
		`,
		"lib/helper.cjs": `exports.tag = "cjs-helper";`,
	}); err != nil {
		t.Fatalf("RegisterPackage mod-a: %v", err)
	}
	if err := reg.RegisterPackage("mod-b", map[string]string{
		"index.js": `
			require("probe").onBInit();
			const cfg = require("./config.json");
			let val = cfg.initial;
			exports.set = function(v) { val = v; };
			exports.value = function() { return val; };
		`,
		"config.json": `{"initial":"b-initial"}`,
	}); err != nil {
		t.Fatalf("RegisterPackage mod-b: %v", err)
	}

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	// Turn 1: entry -> mod-a -> mod-b AND entry -> mod-b; mod-b initializes ONCE.
	res1 := mustEval(t, r, `
		const a = require("mod-a");
		const b = require("mod-b");
		b.set("b-updated");
		({
			c1: a.inc(),
			fromB: a.fromB(),
			meta: a.meta(),
			noExtraProps: {
				resolve: typeof require.resolve,
				cache: typeof require.cache,
				reload: typeof require.reload,
				list: typeof require.list,
				available: typeof require.available,
			},
		})
	`, nil)
	if modBInits.Load() != 1 {
		t.Fatalf("mod-b initialized %d times, want 1", modBInits.Load())
	}
	m1 := res1.Value.(map[string]any)
	if m1["c1"] != int64(1) || m1["fromB"] != "b-updated" {
		t.Fatalf("turn 1 result mismatch: %#v", m1)
	}
	meta := m1["meta"].(map[string]any)
	if meta["file"] != "/node_modules/mod-a/lib/entry.js" || meta["dir"] != "/node_modules/mod-a/lib" || meta["h"] != "cjs-helper" {
		t.Fatalf("module __filename/__dirname/helper mismatch: %#v", meta)
	}
	extra := m1["noExtraProps"].(map[string]any)
	for k, v := range extra {
		if k == "list" || k == "available" {
			if v != "function" {
				t.Errorf("require.%s should be function (#76/#87), got %v", k, v)
			}
			continue
		}
		if v != "undefined" {
			t.Errorf("require.%s should be undefined in v0.1, got %v", k, v)
		}
	}

	// Turn 2: same session reuses cached module instances without re-initializing mod-b.
	res2 := mustEval(t, r, `[require("mod-a").inc(), require("mod-a").fromB()]`, nil)
	if modBInits.Load() != 1 {
		t.Fatalf("mod-b re-initialized on turn 2: count=%d", modBInits.Load())
	}
	if !reflect.DeepEqual(res2.Value, []any{int64(2), "b-updated"}) {
		t.Fatalf("turn 2 cache reuse mismatch: %#v", res2.Value)
	}
}

func TestCommonJS_ResolutionMemoizedOnCacheHit(t *testing.T) {
	var loaderCalls atomic.Int32
	reg := modules.NewStaticRegistry(modules.SourceLoaderFunc(func(p string) ([]byte, error) {
		loaderCalls.Add(1)
		if p == "/node_modules/memo/index.js" {
			return []byte(`exports.v = 1;`), nil
		}
		return nil, modules.ErrModuleNotFound
	}))

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	mustEval(t, r, `require("memo").v`, nil)
	afterFirst := loaderCalls.Load()
	if afterFirst == 0 {
		t.Fatalf("expected SourceLoader to be called on first require")
	}

	// Repeated requires must hit memoized resolution + module cache with 0 additional loader calls.
	mustEval(t, r, `for (let i = 0; i < 10; i++) { require("memo").v }`, nil)
	if got := loaderCalls.Load(); got != afterFirst {
		t.Fatalf("repeated cached require triggered %d extra loader calls (total=%d, first=%d)", got-afterFirst, got, afterFirst)
	}
}

func TestCommonJS_PackageExportsAndScopedPackages(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterPackage("@acme/kit", map[string]string{
		"package.json": `{
			"name": "@acme/kit",
			"exports": {
				".": { "import": "./esm.mjs", "require": "./dist/cjs.cjs", "default": "./dist/default.js" },
				"./math": "./dist/math.js",
				"./internal": null
			}
		}`,
		"dist/cjs.cjs":   `exports.kind = "cjs-export";`,
		"dist/math.js":   `exports.add = (a, b) => a + b;`,
		"dist/secret.js": `exports.secret = true;`,
	}); err != nil {
		t.Fatalf("RegisterPackage @acme/kit: %v", err)
	}

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	res := mustEval(t, r, `
		const kit = require("@acme/kit");
		const math = require("@acme/kit/math");
		({ kind: kit.kind, sum: math.add(20, 22) })
	`, nil)
	if !reflect.DeepEqual(res.Value, map[string]any{"kind": "cjs-export", "sum": int64(42)}) {
		t.Fatalf("package exports result mismatch: %#v", res.Value)
	}

	// Unexported / null-blocked subpaths fail with ErrSubpathNotExported.
	for _, spec := range []string{"@acme/kit/internal", "@acme/kit/dist/secret"} {
		_, err := r.Eval(context.Background(), fmt.Sprintf(`require(%q)`, spec), nil)
		if !errors.Is(err, modules.ErrSubpathNotExported) {
			t.Fatalf("require(%q) err = %v, want ErrSubpathNotExported", spec, err)
		}
	}
}

func TestCommonJS_CircularDepsAndFailureCacheEviction(t *testing.T) {
	var flakyAttempts atomic.Int32

	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("state", map[string]any{
		"attempt": NewSyncFunc("state.attempt", func(context.Context, []any) (any, error) {
			return flakyAttempts.Add(1), nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}
	if err := reg.RegisterPackage("cyc", map[string]string{
		"a.js": `
			exports.step = "a-before";
			const b = require("./b");
			exports.fromB = b.seenA;
			exports.step = "a-after";
		`,
		"b.js": `
			const a = require("./a");
			exports.seenA = a.step;
		`,
		"bad-a.js": `
			exports.ready = false;
			require("./bad-b");
		`,
		"bad-b.js": `
			const a = require("./bad-a");
			a.notYetDefined();
		`,
	}); err != nil {
		t.Fatalf("RegisterPackage cyc: %v", err)
	}
	if err := reg.RegisterPackage("flaky", map[string]string{
		"index.js": `
			const n = require("state").attempt();
			if (n === 1) {
				throw new Error("init-fail-once");
			}
			exports.ok = n;
		`,
	}); err != nil {
		t.Fatalf("RegisterPackage flaky: %v", err)
	}
	if err := reg.RegisterPackage("broken-syntax", map[string]string{
		"index.js": "const a = 1;\nconst b = ;\n",
	}); err != nil {
		t.Fatalf("RegisterPackage broken-syntax: %v", err)
	}
	if err := reg.RegisterPackage("esm-mod", map[string]string{
		"index.js": "export const x = 1;\n",
	}); err != nil {
		t.Fatalf("RegisterPackage esm-mod: %v", err)
	}
	if err := reg.RegisterPackage("escape-mod", map[string]string{
		"index.js": "}); globalThis.modPwned = true; (function(){",
	}); err != nil {
		t.Fatalf("RegisterPackage escape-mod: %v", err)
	}
	if err := reg.RegisterPackage("bad-json", map[string]string{
		"data.json": `{invalid json`,
	}); err != nil {
		t.Fatalf("RegisterPackage bad-json: %v", err)
	}

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	// 1. Valid CommonJS circular dependency returns partial exports AND records locatable cycle chain.
	resCyc := mustEval(t, r, `
		const a = require("cyc/a");
		({ step: a.step, fromB: a.fromB })
	`, nil)
	if !reflect.DeepEqual(resCyc.Value, map[string]any{"step": "a-after", "fromB": "a-before"}) {
		t.Fatalf("circular dep partial exports mismatch: %#v", resCyc.Value)
	}
	if len(r.modLoader.cycles) == 0 {
		t.Fatalf("expected circular dependency chain to be recorded")
	}
	gotCycle := strings.Join(r.modLoader.cycles[0], " -> ")
	if !strings.Contains(gotCycle, "/node_modules/cyc/a.js -> /node_modules/cyc/b.js -> /node_modules/cyc/a.js") {
		t.Fatalf("unexpected cycle diagnostic: %q", gotCycle)
	}

	// 2. Failing circular dependency is locatable via virtual module stack frames and does NOT pollute cache.
	_, err = r.Eval(context.Background(), `require("cyc/bad-a")`, nil)
	var ev *EvalError
	if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime {
		t.Fatalf("failing circular dep: got %v, want RuntimeError", err)
	}
	if ev.Filename != "/node_modules/cyc/bad-b.js" || ev.Line != 3 {
		t.Fatalf("failing circular dep location = %s:%d, want /node_modules/cyc/bad-b.js:3 (stack=%+v)", ev.Filename, ev.Line, ev.Stack)
	}

	// 3. Init failure evicts module from cache: second require() re-runs init and succeeds!
	_, err = r.Eval(context.Background(), `require("flaky")`, nil)
	if !errors.As(err, &ev) || !strings.Contains(ev.Message, "init-fail-once") || ev.Filename != "/node_modules/flaky/index.js" || ev.Line != 4 {
		t.Fatalf("flaky first require err = %+v (err=%v)", ev, err)
	}
	resFlaky := mustEval(t, r, `require("flaky").ok`, nil)
	if resFlaky.Value != int64(2) || flakyAttempts.Load() != 2 {
		t.Fatalf("failed module polluted cache: res=%+v attempts=%d", resFlaky, flakyAttempts.Load())
	}

	// 4. Syntax error in module maps to virtual module file + exact line/col and does not pollute cache.
	_, err = r.Eval(context.Background(), `require("broken-syntax")`, nil)
	if err == nil || !strings.Contains(err.Error(), "/node_modules/broken-syntax/index.js:2:11") {
		t.Fatalf("broken-syntax error did not map virtual path/line/col: %v", err)
	}

	// 5. ESM import/export syntax rejected cleanly with ErrUnsupportedFormat.
	_, err = r.Eval(context.Background(), `require("esm-mod")`, nil)
	if !errors.Is(err, modules.ErrUnsupportedFormat) {
		t.Fatalf("esm-mod err = %v, want ErrUnsupportedFormat", err)
	}

	// 6. Malicious CJS module cannot escape module wrapper.
	_, err = r.Eval(context.Background(), `require("escape-mod")`, nil)
	if err == nil {
		t.Fatalf("expected error for module wrapper escape")
	}
	if got := mustEval(t, r, `typeof globalThis.modPwned`, nil).Value; got != "undefined" {
		t.Fatalf("module wrapper escape executed! modPwned=%v", got)
	}

	// 7. Invalid JSON module reports virtual module path and does not pollute cache.
	_, err = r.Eval(context.Background(), `require("bad-json/data.json")`, nil)
	if err == nil || !strings.Contains(err.Error(), "/node_modules/bad-json/data.json") {
		t.Fatalf("bad-json error missing virtual path: %v", err)
	}
}

func TestCommonJS_LimitsDepthCountAndBytes(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	_ = reg.RegisterPackage("chain", map[string]string{
		"m1.js":  `exports.v = require("./m2").v + 1;`,
		"m2.js":  `exports.v = require("./m3").v + 1;`,
		"m3.js":  `exports.v = 1;`,
		"m4.js":  `exports.v = 4;`,
		"big.js": fmt.Sprintf("exports.s = %q;", strings.Repeat("x", 300)),
	})

	// 1. MaxDepth = 2 rejects m1 -> m2 -> m3 (depth 3) and does not pollute cache.
	rDepth, err := NewRuntime(RuntimeOptions{
		Modules:      reg,
		ModuleLimits: modules.Limits{MaxDepth: 2},
	})
	if err != nil {
		t.Fatalf("NewRuntime depth: %v", err)
	}
	defer rDepth.Close()

	_, err = rDepth.Eval(context.Background(), `require("chain/m1")`, nil)
	if !errors.Is(err, modules.ErrModuleLimitExceeded) || !strings.Contains(err.Error(), "depth") {
		t.Fatalf("expected depth limit error, got %v", err)
	}
	// Because m1 and m2 failed, cache was evicted so requiring m2 -> m3 (depth 2) still works!
	if got := mustEval(t, rDepth, `require("chain/m2").v`, nil).Value; got != int64(2) {
		t.Fatalf("post-depth-limit m2 load failed (cache polluted?): got %#v", got)
	}

	// 2. MaxModules = 2 allows 2 modules and rejects the 3rd.
	rCount, err := NewRuntime(RuntimeOptions{
		Modules:      reg,
		ModuleLimits: modules.Limits{MaxModules: 2},
	})
	if err != nil {
		t.Fatalf("NewRuntime count: %v", err)
	}
	defer rCount.Close()

	mustEval(t, rCount, `require("chain/m3"); require("chain/m4");`, nil)
	_, err = rCount.Eval(context.Background(), `require("chain/m2")`, nil)
	if !errors.Is(err, modules.ErrModuleLimitExceeded) || !strings.Contains(err.Error(), "max loaded modules") {
		t.Fatalf("expected max modules error, got %v", err)
	}

	// 3. MaxTotalBytes = 100 rejects oversized module.
	rBytes, err := NewRuntime(RuntimeOptions{
		Modules:      reg,
		ModuleLimits: modules.Limits{MaxTotalBytes: 100},
	})
	if err != nil {
		t.Fatalf("NewRuntime bytes: %v", err)
	}
	defer rBytes.Close()

	_, err = rBytes.Eval(context.Background(), `require("chain/big")`, nil)
	if !errors.Is(err, modules.ErrModuleLimitExceeded) || !strings.Contains(err.Error(), "bytes") {
		t.Fatalf("expected max bytes error, got %v", err)
	}
}

func TestCommonJS_ForbiddenOSPathsNeverTouchDisk(t *testing.T) {
	var loaderHits atomic.Int32
	reg := modules.NewStaticRegistry(modules.SourceLoaderFunc(func(p string) ([]byte, error) {
		loaderHits.Add(1)
		if p == "/node_modules/pkg-a/index.js" {
			return []byte(`require("../../etc/passwd")`), nil
		}
		return nil, modules.ErrModuleNotFound
	}))

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	for _, bad := range []string{`/etc/passwd`, `C:\Windows\win.ini`, `C:/Windows/win.ini`, `../secret`, `\\server\share\a.js`} {
		_, err := r.Eval(context.Background(), fmt.Sprintf(`require(%q)`, bad), nil)
		if !errors.Is(err, modules.ErrInvalidSpecifier) {
			t.Fatalf("require(%q) err = %v, want ErrInvalidSpecifier", bad, err)
		}
	}
	if loaderHits.Load() != 0 {
		t.Fatalf("forbidden OS paths should be rejected before touching SourceLoader, got %d hits", loaderHits.Load())
	}

	// Package-escaping relative require from inside pkg-a must fail with ErrInvalidSpecifier.
	_, err = r.Eval(context.Background(), `require("pkg-a")`, nil)
	if !errors.Is(err, modules.ErrInvalidSpecifier) {
		t.Fatalf("package-escaping relative require err = %v, want ErrInvalidSpecifier", err)
	}
}

func TestCommonJS_NonBlockingLoaderAndSessionIsolation(t *testing.T) {
	slowEntered := make(chan struct{})
	slowRelease := make(chan struct{})

	// Shared StaticRegistry across Session A and Session B!
	sharedReg := modules.NewStaticRegistry(modules.SourceLoaderFunc(func(p string) ([]byte, error) {
		switch p {
		case "/node_modules/slow-mod/index.js":
			select {
			case <-slowEntered:
			default:
				close(slowEntered)
			}
			<-slowRelease
			return []byte(`exports.ready = true;`), nil
		case "/node_modules/fast-mod/index.js":
			return []byte(`let n = 0; exports.inc = () => ++n;`), nil
		default:
			return nil, modules.ErrModuleNotFound
		}
	}))

	rA, err := NewRuntime(RuntimeOptions{Modules: sharedReg})
	if err != nil {
		t.Fatalf("NewRuntime A: %v", err)
	}
	defer rA.Close()

	rB, err := NewRuntime(RuntimeOptions{Modules: sharedReg})
	if err != nil {
		t.Fatalf("NewRuntime B: %v", err)
	}
	defer rB.Close()

	var wg sync.WaitGroup
	var aErr, bErr error
	var bVal any
	var bElapsed time.Duration

	wg.Add(2)
	go func() {
		defer wg.Done()
		_, aErr = rA.Eval(context.Background(), `require("slow-mod").ready`, nil)
	}()
	go func() {
		defer wg.Done()
		<-slowEntered
		start := time.Now()
		res, err := rB.Eval(context.Background(), `const f = require("fast-mod"); [f.inc(), f.inc()]`, nil)
		bElapsed = time.Since(start)
		bErr = err
		bVal = res.Value
		close(slowRelease)
	}()
	wg.Wait()

	if aErr != nil || bErr != nil {
		t.Fatalf("errors: aErr=%v bErr=%v", aErr, bErr)
	}
	if !reflect.DeepEqual(bVal, []any{int64(1), int64(2)}) {
		t.Fatalf("Session B result = %#v, want [1 2]", bVal)
	}
	if bElapsed > 500*time.Millisecond {
		t.Fatalf("Session B was blocked by Session A's slow loader! bElapsed=%v", bElapsed)
	}

	// Verify complete state isolation: Session A's fast-mod starts fresh at 1 (never sees Session B's counter=2).
	resA := mustEval(t, rA, `require("fast-mod").inc()`, nil)
	if resA.Value != int64(1) {
		t.Fatalf("module state leaked from Session B to Session A: got %#v, want 1", resA.Value)
	}
}

func TestCommonJS_NativeHostFuncModuleIntegration(t *testing.T) {
	var calls atomic.Int32
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("host-api", map[string]any{
		"fetch": NewHostFunc(HostFuncOptions{
			Name:    "host-api.fetch",
			MinArgs: 1,
			MaxArgs: 1,
			ValidateArgs: func(args []any) error {
				if _, ok := args[0].(string); !ok {
					return errors.New("key must be a string")
				}
				return nil
			},
		}, func(_ context.Context, args []any) (any, error) {
			calls.Add(1)
			key := args[0].(string)
			if key == "fail" {
				return nil, errors.New("remote-fetch-error")
			}
			time.Sleep(10 * time.Millisecond)
			return "val:" + key, nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}
	// JS wrapper package depending on native HostFunc module.
	if err := reg.RegisterPackage("client", map[string]string{
		"index.js": `
			const api = require("host-api");
			exports.fetchMany = (keys) => Promise.all(keys.map(k => api.fetch(k)));
			exports.fetchRaw = (x) => api.fetch(x);
		`,
	}); err != nil {
		t.Fatalf("RegisterPackage client: %v", err)
	}

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	res := mustEval(t, r, `
		const client = require("client");
		const vals = await client.fetchMany(["a", "b", "c"]);

		let argErr = "";
		try { await client.fetchRaw(123); } catch (e) { argErr = e.message; }

		let goErr = "";
		try { await client.fetchRaw("fail"); } catch (e) { goErr = e.message; }

		({ vals, argErr, goErr })
	`, nil)
	m := res.Value.(map[string]any)
	if !reflect.DeepEqual(m["vals"], []any{"val:a", "val:b", "val:c"}) {
		t.Fatalf("Promise.all via CJS->native HostFunc failed: %#v", m["vals"])
	}
	if !strings.Contains(fmt.Sprint(m["argErr"]), "key must be a string") {
		t.Fatalf("validation error not caught: %v", m["argErr"])
	}
	if !strings.Contains(fmt.Sprint(m["goErr"]), "remote-fetch-error") {
		t.Fatalf("Go error not caught: %v", m["goErr"])
	}
	// 3 valid + 1 "fail" = 4; invalid int arg (123) must NOT invoke handler.
	if calls.Load() != 4 {
		t.Fatalf("handler calls = %d, want 4", calls.Load())
	}
}

func TestCommonJS_FlatSingleFileCircularSiblingsAndUUIDExports(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)

	cycASrc := []byte(`
		exports.phase = "a-start";
		const b = require("./cyc_b");
		exports.fromB = b.seenA;
		exports.phase = "a-done";
		exports.tryEscape = () => require("../outside");
	`)
	cycBSrc := []byte(`
		const a = require("./cyc_a");
		exports.seenA = a.phase;
	`)

	// Register flat sibling files at BOTH "/" (for require("./cyc_a")) and "/node_modules/" (for require("cyc_a")).
	for p, src := range map[string][]byte{
		"/cyc_a.js":              cycASrc,
		"/cyc_b.js":              cycBSrc,
		"/outside.js":            []byte(`exports.secret = "nope";`),
		"/node_modules/cyc_a.js": cycASrc,
		"/node_modules/cyc_b.js": cycBSrc,
	} {
		if err := reg.RegisterSource(p, src); err != nil {
			t.Fatalf("RegisterSource(%q): %v", p, err)
		}
	}

	// Register uuid@8-style package with nested "node": { "require", "import" } exports.
	if err := reg.RegisterPackage("uuid", map[string]string{
		"package.json": `{
			"name": "uuid",
			"exports": {
				".": {
					"node": {
						"require": "./dist/index.js",
						"import": "./wrapper.mjs"
					},
					"default": "./dist/esm-browser/index.js"
				}
			}
		}`,
		"dist/index.js":             `exports.v4 = () => "00000000-0000-4000-8000-000000000000";`,
		"dist/esm-browser/index.js": `export const v4 = () => "browser-esm";`,
		"wrapper.mjs":               `export const v4 = () => "node-esm";`,
	}); err != nil {
		t.Fatalf("RegisterPackage uuid: %v", err)
	}

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	// 1. Flat circular siblings via require("./cyc_a") at "/".
	resRel := mustEval(t, r, `
		const a = require("./cyc_a");
		({ phase: a.phase, fromB: a.fromB })
	`, nil)
	wantCyc := map[string]any{"phase": "a-done", "fromB": "a-start"}
	if !reflect.DeepEqual(resRel.Value, wantCyc) {
		t.Fatalf("require('./cyc_a') circular mismatch: got %#v, want %#v", resRel.Value, wantCyc)
	}
	if _, err := r.Eval(context.Background(), `require("./cyc_a").tryEscape()`, nil); !errors.Is(err, modules.ErrInvalidSpecifier) {
		t.Fatalf("require('./cyc_a') ../outside escape err = %v, want ErrInvalidSpecifier", err)
	}

	// 2. Flat circular siblings via require("cyc_a") under "/node_modules/".
	resBare := mustEval(t, r, `
		const a = require("cyc_a");
		({ phase: a.phase, fromB: a.fromB })
	`, nil)
	if !reflect.DeepEqual(resBare.Value, wantCyc) {
		t.Fatalf("require('cyc_a') circular mismatch: got %#v, want %#v", resBare.Value, wantCyc)
	}
	if _, err := r.Eval(context.Background(), `require("cyc_a").tryEscape()`, nil); !errors.Is(err, modules.ErrInvalidSpecifier) {
		t.Fatalf("require('cyc_a') ../outside escape err = %v, want ErrInvalidSpecifier", err)
	}

	// 3. uuid@8 "node" -> "require" exports condition resolves CJS entry instead of browser ESM.
	resUUID := mustEval(t, r, `require("uuid").v4()`, nil)
	if resUUID.Value != "00000000-0000-4000-8000-000000000000" {
		t.Fatalf("require('uuid').v4() = %#v, want CJS uuid", resUUID.Value)
	}
}

func BenchmarkCatalogNameLookup(b *testing.B) {
	for _, count := range []int{1, 10000} {
		b.Run(fmt.Sprintf("modules=%d", count), func(b *testing.B) {
			reg := modules.NewStaticRegistry(nil)
			for i := range count {
				if err := reg.RegisterNative(fmt.Sprintf("m%d", i), nil); err != nil {
					b.Fatal(err)
				}
			}
			r := &Runtime{loop: &EventLoop{}}
			m := newModuleLoader(r, reg, modules.Limits{}, reg.ListAvailable())
			b.ReportAllocs()
			for b.Loop() {
				if m.visibleKind("m0") != "native" {
					b.Fatal("missing target")
				}
			}
		})
	}
}

func TestCommonJS_CanceledScopeStopsNamedHelp(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("target", nil); err != nil {
		t.Fatal(err)
	}
	scope := &evalScope{scopeID: 1, ctx: t.Context()}
	r := &Runtime{loop: &EventLoop{execScope: 1}, scopes: map[int64]*evalScope{1: scope}}
	m := newModuleLoader(r, reg, modules.Limits{}, reg.ListAvailable())
	if m.visibleKind("target") != "native" {
		t.Fatal("missing active module")
	}
	scope.aborted.Store(true)
	if m.visibleKind("target") != "" {
		t.Fatal("continued named lookup after cancellation")
	}
}
