package engine

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moejs"
)

// TestREPL_Issue347AcceptanceScenario verifies the exact cross-turn live binding
// and top-level await acceptance contract defined in #347:
//   - Turn 1: asynchronously produces [1, 2, 3], saves `offset = 0` and closure
//     `sum` referencing both live bindings, returns length `3`.
//   - Turn 2: awaits then updates `offset = 10`; `sum()` returns `16`.
//   - Turn 3: explicitly rejects.
//   - Turn 4: `sum()` still returns `16` with live closure & object identity intact.
func TestREPL_Issue347AcceptanceScenario(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Turn 1: async produce [1, 2, 3], save offset=0 and sum closure, return length 3.
	t1 := mustEval(t, r, `
		const items = await new Promise(res => setTimeout(() => res([1, 2, 3]), 5));
		let offset = 0;
		const sum = () => items.reduce((acc, n) => acc + n, offset);
		items.length
	`, nil)
	if !t1.HasResult || t1.Value != int64(3) {
		t.Fatalf("turn 1: got %+v, want (HasResult:true, Value:3)", t1)
	}

	// Turn 2: await then update offset = 10, call sum() -> 16.
	t2 := mustEval(t, r, `
		await sleep(5);
		offset = 10;
		sum()
	`, nil)
	if !t2.HasResult || t2.Value != int64(16) {
		t.Fatalf("turn 2: got %+v, want (HasResult:true, Value:16)", t2)
	}

	// Turn 3: explicit rejection.
	_, err = r.Eval(ctx, `await Promise.reject(new Error("turn-3-explicit-reject"))`, nil)
	var ev *EvalError
	if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime || !strings.Contains(ev.Message, "turn-3-explicit-reject") {
		t.Fatalf("turn 3: expected RuntimeError(turn-3-explicit-reject), got %v", err)
	}

	// Turn 4: sum() still returns 16 and original array object identity is intact.
	t4 := mustEval(t, r, `
		const before = sum();
		items.push(4);
		({ before, afterPush: sum(), sameRef: Array.isArray(items) && items.length === 4 })
	`, nil)
	m, ok := t4.Value.(map[string]any)
	if !ok {
		t.Fatalf("turn 4: unexpected result %+v", t4)
	}
	if m["before"] != int64(16) || m["afterPush"] != int64(20) || m["sameRef"] != true {
		t.Fatalf("turn 4: got %+v, want before=16 afterPush=20 sameRef=true", m)
	}
}

// TestREPL_AwaitGuardIsNotMappedToArguments ports mode/async_binding_test.go to
// verify sloppy and strict arguments[4] mutation never clobbers the await guard
// or for-await iterator guard, and preserves arguments.length === 5.
func TestREPL_AwaitGuardIsNotMappedToArguments(t *testing.T) {
	for _, directive := range []string{"", `"use strict";`} {
		r, err := NewRuntime(RuntimeOptions{})
		if err != nil {
			t.Fatalf("NewRuntime(%q): %v", directive, err)
		}
		got := mustEval(t, r, directive+`
			const run = async value => { await 0; return value };
			arguments[4] = null;
			const out = [await run(42), arguments[4] === null, arguments.length];
			for await (const v of [Promise.resolve(1)]) out.push(v);
			out.join("|")`, nil)
		if !got.HasResult || got.Value != "42|true|5|1" {
			r.Close()
			t.Fatalf("%q: got %+v, want 42|true|5|1", directive, got)
		}
		got2 := mustEval(t, r, `await run(43)`, nil)
		r.Close()
		if !got2.HasResult || got2.Value != int64(43) {
			t.Fatalf("%q saved function: got %+v, want 43", directive, got2)
		}
	}

	// Mutating arguments[1..4] in sloppy mode must not break __doro_def, __doro_var,
	// __doro_no_result, or __doro_await.
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()
	resDecl := mustEval(t, r, `
		arguments[1] = null;
		arguments[2] = null;
		arguments[3] = null;
		arguments[4] = null;
		const survived = await Promise.resolve(99);
	`, nil)
	if resDecl.HasResult {
		t.Fatalf("declaration after clobbering arguments[1..4] should have HasResult=false, got %+v", resDecl)
	}
	if got := mustEval(t, r, `survived`, nil).Value; got != int64(99) {
		t.Fatalf("survived = %#v, want 99", got)
	}
}

// TestREPL_AwaitGuardNotShadowedByUserParameter verifies that user parameters
// named __doro_await or fresh-prefix names never shadow the internal await guard,
// and that ASI after a line without a semicolon before `await` stays intact.
func TestREPL_AwaitGuardNotShadowedAndASISafe(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	res := mustEval(t, r, `
		const shadow = async (__doro_await) => {
			const x = await Promise.resolve(20)
			await Promise.resolve(1)
			return x + __doro_await
		}
		const asi = async () => {
			let v = 10
			await Promise.resolve(2)
			const fn = () => 12
			await Promise.resolve(3)
			return v + fn()
		}
		const nested = await await Promise.resolve(Promise.resolve(5))
		const seq = await (1, Promise.resolve(7))
		const f = function() { "use strict"; return this };
		const recvUndef = (await f)() === undefined;
		[await shadow(22), await asi(), nested, seq, recvUndef]
	`, nil)
	want := []any{int64(42), int64(22), int64(5), int64(7), true}
	if !res.HasResult || !reflect.DeepEqual(res.Value, want) {
		t.Fatalf("got %+v, want %#v", res, want)
	}
}

// TestREPL_CrossTurnObjectIdentityAndHoistedRedefinition verifies live object
// identity (Maps, Sets, class instances, symbols, closures) and confirms that
// hoisted function declarations do not shadow globalThis across turns.
func TestREPL_CrossTurnObjectIdentityAndHoistedRedefinition(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	// Live Map, Set, Symbol, class instance identity across turns.
	mustEval(t, r, `
		const sym = Symbol("id");
		const map = new Map([["a", 1]]);
		const set = new Set([10]);
		class Node {
			constructor(name) { this.name = name; this[sym] = 1; }
		}
		const node = new Node("root");
		function helper() { return 1; }
		function caller() { return helper(); }
	`, nil)

	// Mutate live objects and redefine helper() in Turn 2.
	mustEval(t, r, `
		map.set("b", 2);
		set.add(20);
		node[sym] += 41;
		function helper() { return 2; }
	`, nil)

	// Verify identity and caller() observing Turn 2's redefined helper().
	res := mustEval(t, r, `
		({
			mapSize: map.size,
			mapB: map.get("b"),
			setHas20: set.has(20),
			symVal: node[sym],
			isNode: node instanceof Node,
			callerVal: caller(),
			helperSrcHasReturn2: helper.toString().includes("return 2")
		})
	`, nil)
	m := res.Value.(map[string]any)
	if m["mapSize"] != int64(2) || m["mapB"] != int64(2) || m["setHas20"] != true ||
		m["symVal"] != int64(42) || m["isNode"] != true || m["callerVal"] != int64(2) ||
		m["helperSrcHasReturn2"] != true {
		t.Fatalf("live identity / redefinition mismatch: %+v", m)
	}
}

// TestREPL_MultiLineLineColAndHoistedFuncStack verifies exact line and column
// preservation for multi-line inputs, leading comments, hoisted functions,
// class methods, destructuring errors, and syntax errors with ESM hints.
func TestREPL_MultiLineLineColAndHoistedFuncStack(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	ctx := context.Background()
	var ev *EvalError

	// Hoisted function defined after earlier lines must preserve its exact line in Error.stack.
	_, err = r.Eval(ctx, "const first = runLate()\nconst pad = 1\nfunction runLate() {\n  throw new Error('late-boom')\n}", nil)
	if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime || ev.Line != 4 || ev.Column != 9 {
		t.Fatalf("hoisted multi-line func error pos: got %+v, want line 4 col 9", ev)
	}

	// Leading comment before const initializer must preserve exact line and column.
	_, err = r.Eval(ctx, "// comment line 1\nconst bad = missingVar.x\nbad", nil)
	if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime || ev.Line != 2 || ev.Column != 13 {
		t.Fatalf("comment + const error pos: got %+v, want line 2 col 13", ev)
	}

	// Class method runtime error line mapping.
	mustEval(t, r, "class Boom {\n  run() {\n    throw new Error('class-line-3')\n  }\n}", nil)
	_, err = r.Eval(ctx, "const b = new Boom()\nb.run()", nil)
	if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime || len(ev.Stack) < 2 || ev.Stack[0].Line != 3 || ev.Stack[1].Line != 2 {
		t.Fatalf("class cross-turn stack: got %+v, want frame0 line 3 and frame1 line 2", ev)
	}

	// Unsupported ESM export syntax receives helpful CommonJS hint and maps to line 1.
	_, err = r.Eval(ctx, `export default 123`, nil)
	if !errors.As(err, &ev) || ev.Kind != ErrKindSyntax || ev.Line != 1 || !strings.Contains(ev.Message, "CommonJS") {
		t.Fatalf("ESM syntax error: got %+v, want SyntaxError line 1 with CommonJS hint", ev)
	}

	// Non-ESM member access `.import` must NOT attach ESM hint on an unrelated syntax error.
	_, err = r.Eval(ctx, `obj.import = ;`, nil)
	if !errors.As(err, &ev) || ev.Kind != ErrKindSyntax || strings.Contains(ev.Message, "ESM import/export") {
		t.Fatalf("member .import syntax error should not trigger ESM hint: got %+v", ev)
	}
}

// TestREPL_DestructuringAndTurnCache verifies sloppy var destructuring
// duplicates, fresh rhs identifier immunity, parenthesized expressions,
// and turnCache reuse across identical turn-1.js compilations.
func TestREPL_DestructuringAndTurnCache(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	// Sloppy var destructuring with duplicate targets + identifier named __doro_rhs.
	res := mustEval(t, r, `
		var { dup, dup } = { dup: 7 };
		const { __doro_rhs } = { __doro_rhs: 35 };
		const paren = (1 + 2) * (3 + 4);
		const seqVal = (10, 20);
		({ dup, rhs: __doro_rhs, paren, seqVal })
	`, nil)
	m := res.Value.(map[string]any)
	if m["dup"] != int64(7) || m["rhs"] != int64(35) || m["paren"] != int64(21) || m["seqVal"] != int64(20) {
		t.Fatalf("destructuring/paren mismatch: %+v", m)
	}

	// Nested for-await with var hoisting and destructuring.
	resForAwait := mustEval(t, r, `
		let acc = 0;
		for await (var { n } of [Promise.resolve({ n: 4 }), Promise.resolve({ n: 5 })]) {
			acc += n;
		}
		[acc, n]
	`, nil)
	if !reflect.DeepEqual(resForAwait.Value, []any{int64(9), int64(5)}) {
		t.Fatalf("for-await var destructuring mismatch: %+v", resForAwait)
	}
	if got := mustEval(t, r, `n`, nil).Value; got != int64(5) {
		t.Fatalf("for-await hoisted var n = %#v, want 5", got)
	}

	// turnCache returns identical *RewrittenProgram pointer for cacheable filenames.
	p1, err := CompileTurn("turn-1.js", "const cachedX = 1\ncachedX + 1")
	if err != nil {
		t.Fatalf("CompileTurn #1: %v", err)
	}
	p2, err := CompileTurn("turn-1.js", "const cachedX = 1\ncachedX + 1")
	if err != nil {
		t.Fatalf("CompileTurn #2: %v", err)
	}
	if p1 != p2 || p1.Code != p2.Code {
		t.Fatalf("expected turnCache hit returning same *RewrittenProgram")
	}

	// Non-cacheable filename compiles cleanly without poisoning cache.
	p3, err := CompileTurn("turn-99.js", "const cachedX = 1\ncachedX + 1")
	if err != nil {
		t.Fatalf("CompileTurn #3: %v", err)
	}
	if p3 == p1 {
		t.Fatalf("turn-99.js should not share cache entry with turn-1.js")
	}
}

// TestREPL_ControlFlowBareReturnsAndLineSeparators verifies bare return inside
// switch/try/finally/labeled/with blocks, nested function returns staying intact,
// and Unicode line separators (U+2028 / U+2029) preserving line counts.
func TestREPL_ControlFlowBareReturnsAndLineSeparators(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	// Bare return inside switch, try/finally, labeled block -> HasResult == false.
	for _, code := range []string{
		`switch (1) { case 1: return; } 123`,
		`try { return; } finally { globalThis.finRan = true } 123`,
		`lbl: { return; } 123`,
		`if (true) return` + "\n" + `+ 1`,
	} {
		res := mustEval(t, r, code, nil)
		if res.HasResult {
			t.Fatalf("bare return %q expected HasResult=false, got %+v", code, res)
		}
	}
	if got := mustEval(t, r, `globalThis.finRan`, nil).Value; got != true {
		t.Fatalf("finally block did not run on bare return: got %#v", got)
	}

	// Bare return inside a nested function MUST still return undefined (NOT __doro_no_result).
	if got := mustEval(t, r, `function nested() { return; } nested() === undefined`, nil).Value; got != true {
		t.Fatalf("nested bare return did not return undefined: got %#v", got)
	}

	// Multi-declarator const/let and uninitialized let across turns.
	mustEval(t, r, `let u1, u2 = 2; const c1 = 10, c2 = c1 + 5;`, nil)
	if got := mustEval(t, r, `[u1 === undefined, u2, c1, c2]`, nil).Value; !reflect.DeepEqual(got, []any{true, int64(2), int64(10), int64(15)}) {
		t.Fatalf("multi-declarator mismatch: got %#v", got)
	}

	// U+2028 line separator maps runtime error line accurately.
	var ev *EvalError
	_, err = r.Eval(context.Background(), "const uLine1 = 1\u2028throw new Error('line2-u2028')", nil)
	if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime || ev.Line != 2 {
		t.Fatalf("U+2028 error line mapping: got %+v, want line 2", ev)
	}

	// Control-flow nested var in if/else without braces, Annex B for-in init,
	// and async class heritage / computed keys / static blocks.
	resExtra := mustEval(t, r, `
		if (false) var ifA = 1
		else var ifB = 2
		for (var fi = 10 in {}) {}
		class Base { val() { return 40; } }
		const keyName = "compute";
		class Sub extends (await Promise.resolve(Base)) {
			static { var staticLocal = 999; }
			async [await Promise.resolve(keyName)]() { return this.val() + (await Promise.resolve(2)); }
		}
		[ifA === undefined, ifB, fi, typeof staticLocal, await new Sub().compute()]
	`, nil)
	wantExtra := []any{true, int64(2), int64(10), "undefined", int64(42)}
	if !reflect.DeepEqual(resExtra.Value, wantExtra) {
		t.Fatalf("control-flow/class async mismatch: got %+v, want %#v", resExtra, wantExtra)
	}
}

// TestREPL_RewriteCJSModuleContract verifies the CommonJS rewrite helper keeps
// exact 5-argument CommonJS wrapper semantics, wraps static awaits, rejects
// wrapper escapes, and maps line-1 column offsets accurately.
func TestREPL_RewriteCJSModuleContract(t *testing.T) {
	// Syntax error column mapping on line 1 & line 2.
	for _, tc := range []struct {
		source    string
		line, col int
	}{
		{`const x = ;`, 1, 11},
		{`const x = 1; const x = 2`, 1, 20},
		{"const x = 1;\r\nconst x = 2", 2, 7},
	} {
		_, err := compileCJSModule("/demo.js", tc.source)
		var ev *EvalError
		if !errors.As(err, &ev) || ev.Kind != ErrKindSyntax || ev.Filename != "/demo.js" ||
			ev.Line != tc.line || ev.Column != tc.col {
			t.Errorf("compileCJSModule(%q): got %v, want %d:%d", tc.source, err, tc.line, tc.col)
		}
	}

	// Wrapper escape rejected.
	if _, err := compileCJSModule("/bad.js", `}); evil(); (function(){`); err == nil {
		t.Fatalf("expected wrapper escape syntax error for CommonJS module")
	}

	// Valid CommonJS module with strict mode, arguments.length === 5, this === exports, and async await.
	src := `"use strict";
if (arguments.length !== 5 || this !== exports) throw new Error("invalid wrapper");
module.exports = async (v) => { return (await Promise.resolve(v)) + 1; };`
	script, err := compileCJSModule("/ok.js", src)
	if err != nil {
		t.Fatalf("compileCJSModule valid: %v", err)
	}

	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	// Execute compiled CJS factory on the Runtime's EventLoop.
	done := make(chan any, 1)
	errCh := make(chan error, 1)
	r.loop.RunOnLoop(func(vm *moejs.Runtime) {
		rlm := vm.Realm()
		factoryVal, err := rlm.RunScript(script)
		if err != nil {
			errCh <- err
			return
		}
		fnVal, err := rlm.CallObject(factoryVal.AsObject(), moejs.Undefined(), []moejs.Value{r.makeAwaitGuard(vm)})
		if err != nil {
			errCh <- err
			return
		}
		exportsObj := rlm.NewObject()
		modObj := rlm.NewObject()
		_ = defineDataProp(rlm, modObj, "exports", objVal(exportsObj), true, true, true)
		_, err = rlm.CallObject(fnVal.AsObject(), objVal(exportsObj), []moejs.Value{
			objVal(exportsObj), moejs.Undefined(), objVal(modObj), strVal("/ok.js"), strVal("/"),
		})
		if err != nil {
			errCh <- err
			return
		}
		exported, err := getProp(rlm, modObj, "exports")
		if err != nil {
			errCh <- err
			return
		}
		_ = defineGlobalProp(rlm, "__cjsTestFn", exported)
		done <- true
	})
	select {
	case err := <-errCh:
		t.Fatalf("CJS module execution failed: %v", err)
	case <-done:
	}

	res := mustEval(t, r, `await __cjsTestFn(41)`, nil)
	if !res.HasResult || res.Value != int64(42) {
		t.Fatalf("CJS exported async fn: got %+v, want 42", res)
	}
}

// TestREPL_MargoAuditEdgeCases verifies every REPL compiler edge case flagged
// in the #348 foundation audit: expression-body arrows, calling functions before
// declaration (including cross-turn override), mixed destructuring declarations,
// inline "use strict" with var, already-fulfilled objects not double-reading
// `then` across await, cross-turn canceled await scope retention, trailing `//`
// comment not polluting history slots, and standalone CR syntax line mapping.
func TestREPL_MargoAuditEdgeCases(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	// 1. Expression-body arrows (sync and async) in non-trailing statements & control flow.
	resArrow := mustEval(t, r, `
		const values = [];
		[1, 2].forEach(x => values.push(x));
		const asyncDouble = async x => await Promise.resolve(x * 2);
		if (true) { [3].map(n => values.push(n)); }
		[values.length, await asyncDouble(21)]
	`, nil)
	if !reflect.DeepEqual(resArrow.Value, []any{int64(3), int64(42)}) {
		t.Fatalf("expression-body arrows: got %+v, want [3 42]", resArrow)
	}

	// 2. Calling hoisted function before declaration (new binding and overriding prior turn).
	resHoist1 := mustEval(t, r, `const answer = twice(21); function twice(x) { return x * 2 } answer`, nil)
	if !resHoist1.HasResult || resHoist1.Value != int64(42) {
		t.Fatalf("hoist new binding: got %+v, want 42", resHoist1)
	}
	resHoist2 := mustEval(t, r, `const answer2 = twice(21); function twice(x) { return x * 3 } answer2`, nil)
	if !resHoist2.HasResult || resHoist2.Value != int64(63) {
		t.Fatalf("hoist override prior turn: got %+v, want 63", resHoist2)
	}

	// 3. Mixed destructuring + simple declarator preserves side-effect order and cross-turn bindings.
	resMixed := mustEval(t, r, `let hits = 0; const [mx] = (++hits, [7]), my = 2; hits`, nil)
	if !resMixed.HasResult || resMixed.Value != int64(1) {
		t.Fatalf("mixed destructuring hits: got %+v, want 1", resMixed)
	}
	if got := mustEval(t, r, `[mx, my]`, nil).Value; !reflect.DeepEqual(got, []any{int64(7), int64(2)}) {
		t.Fatalf("mixed destructuring cross-turn bindings: got %#v, want [7 2]", got)
	}

	// 4. Inline "use strict" with var preserves strict mode.
	resStrict := mustEval(t, r, `"use strict"; var strictX = 1; function strictF() { return this } strictF() === undefined`, nil)
	if !resStrict.HasResult || resStrict.Value != true {
		t.Fatalf("inline use strict with var: got %+v, want true", resStrict)
	}

	// 5. Already-fulfilled object must NOT double-read `then` across await.
	resThen := mustEval(t, r, `
		const obj = {};
		const p = Promise.resolve(obj);
		Object.defineProperty(obj, "then", { get() { throw new Error("read again") } });
		let result;
		try { result = await p } catch { result = null }
		result === obj
	`, nil)
	if !resThen.HasResult || resThen.Value != true {
		t.Fatalf("already-fulfilled object double-read then: got %+v, want true", resThen)
	}

	// 6. Cross-turn canceled await on shared Promise does not resume after timeout.
	mustEval(t, r, `
		const events = [];
		const sharedSource = sleep(40);
		async function later(p) {
			try { await p; events.push("resumed"); }
			catch { events.push("caught"); }
			finally { events.push("finally"); }
		}
	`, nil)
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer shortCancel()
	_, err = r.Eval(shortCtx, `await later(sharedSource)`, nil)
	var ev *EvalError
	if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted {
		t.Fatalf("expected interrupted error for short await, got %v", err)
	}
	resEvents := mustEval(t, r, `await sharedSource; await sleep(10); events.join("|")`, nil)
	if !resEvents.HasResult || resEvents.Value != "" {
		t.Fatalf("canceled cross-turn await resumed: got %+v, want empty string", resEvents)
	}

	// 7. Trailing single-line comment on declaration-only turn must NOT record a history slot.
	rFresh, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime fresh: %v", err)
	}
	defer rFresh.Close()
	resComment := mustEval(t, rFresh, `const onlyDecl = 1; // trailing comment without newline`, nil)
	if resComment.HasResult || resComment.ResultRef != "" {
		t.Fatalf("trailing comment declaration recorded result: %+v", resComment)
	}
	if got := mustEval(t, rFresh, `typeof _1`, nil).Value; got != "undefined" {
		t.Fatalf("trailing comment declaration created _1: typeof=%v", got)
	}

	// 8. Standalone CR line separator maps subsequent syntax error to line 2.
	_, err = rFresh.Eval(context.Background(), "const a = 1;\rconst b = ;", nil)
	if !errors.As(err, &ev) || ev.Kind != ErrKindSyntax || ev.Line != 2 || ev.Column != 11 {
		t.Fatalf("standalone CR syntax error pos: got %+v, want line 2 col 11", ev)
	}

	// 9. Synchronous top-level destructuring (no direct await in pattern) must NOT
	// suspend or invert sync microtask ordering, even after a semicolon-less line
	// or with an async nested arrow default.
	resSyncOrder := mustEval(t, rFresh, `
		const order = [];
		Promise.resolve().then(() => order.push("microtask"));
		const noop = () => {}
		noop()
		const { sa, sfn = async () => await Promise.resolve(9) } = { sa: 1 }
		order.push("sync:" + sa);
		await sleep(0);
		[order.join(","), await sfn()]
	`, nil)
	if !reflect.DeepEqual(resSyncOrder.Value, []any{"sync:1,microtask", int64(9)}) {
		t.Fatalf("sync destructuring microtask order: got %+v, want [sync:1,microtask 9]", resSyncOrder)
	}
}
