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

	"github.com/dop251/goja"
	"github.com/klarkxy/doro/mode/internal/modules"
)

func mustEval(t *testing.T, r *Runtime, code string, inputs map[string]any) ExecResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := r.Eval(ctx, code, inputs)
	if err != nil {
		t.Fatalf("Eval(%q) unexpected error: %v", code, err)
	}
	return res
}

func TestRuntime_CrossTurnBindings(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	// README two-turn example
	inputs := map[string]any{
		"rows": []map[string]any{
			{"name": "parser", "ok": false},
			{"name": "queue", "ok": true},
		},
	}
	r1 := mustEval(t, r, "const failures = inputs.rows.filter(row => !row.ok)\nfailures.length", inputs)
	if !r1.HasResult || r1.Value != int64(1) {
		t.Fatalf("turn 1: got (%v, %#v), want (true, 1)", r1.HasResult, r1.Value)
	}
	r2 := mustEval(t, r, "failures.map(row => row.name)", nil)
	if !r2.HasResult || !reflect.DeepEqual(r2.Value, []any{"parser"}) {
		t.Fatalf("turn 2: got (%v, %#v), want (true, [\"parser\"])", r2.HasResult, r2.Value)
	}

	// Redeclare const to override
	r3 := mustEval(t, r, `const failures = [{name: "linter", ok: false}, {name: "vet", ok: false}]
failures.length`, nil)
	if !r3.HasResult || r3.Value != int64(2) {
		t.Fatalf("turn 3 redeclare: got (%v, %#v), want (true, 2)", r3.HasResult, r3.Value)
	}

	// Initializer throws -> preserves old binding
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = r.Eval(ctx, `const failures = (() => { throw new Error("boom") })()`, nil)
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected boom error, got: %v", err)
	}
	rAfterFail := mustEval(t, r, "failures.map(r => r.name)", nil)
	if !reflect.DeepEqual(rAfterFail.Value, []any{"linter", "vet"}) {
		t.Fatalf("old binding not preserved: got %#v", rAfterFail.Value)
	}

	// Failed first-time init does not pollute global
	if _, err := r.Eval(ctx, `const neverSet = (() => { throw new Error("init fail") })()`, nil); err == nil {
		t.Fatalf("expected error on first-time failed init")
	}
	if got := mustEval(t, r, `typeof neverSet`, nil).Value; got != "undefined" {
		t.Fatalf("failed first-time init polluted global: typeof=%v", got)
	}

	// Existing function reads latest global binding
	if got := mustEval(t, r, "const multiplier = 2\nfunction multiply(x) { return x * multiplier }\nmultiply(10)", nil).Value; got != int64(20) {
		t.Fatalf("multiply(10) = %#v, want 20", got)
	}
	if got := mustEval(t, r, "const multiplier = 3\nmultiply(10)", nil).Value; got != int64(30) {
		t.Fatalf("multiply(10) = %#v, want 30", got)
	}

	// Closure & saved object reference preserve old values
	mustEval(t, r, "const obj = { v: 1 }\nconst saved = obj\nfunction makeAdder(base) { return (x) => base + x }\nconst add5 = makeAdder(5)", nil)
	mustEval(t, r, `const obj = { v: 2 }`, nil)
	if got := mustEval(t, r, `[saved.v, obj.v, add5(10)]`, nil).Value; !reflect.DeepEqual(got, []any{int64(1), int64(2), int64(15)}) {
		t.Fatalf("closure/saved ref mismatch: got %#v", got)
	}

	// Destructuring (defaults, rest, cross-turn self-ref, atomic rollback)
	mustEval(t, r, `const { a, b: [c, d = 9], ...rest } = { a: 1, b: [2], x: 7, y: 8 }`, nil)
	if got := mustEval(t, r, `[a, c, d, rest.x, rest.y]`, nil).Value; !reflect.DeepEqual(got, []any{int64(1), int64(2), int64(9), int64(7), int64(8)}) {
		t.Fatalf("destructuring mismatch: got %#v", got)
	}
	mustEval(t, r, `const { a } = { a: a + 10 }`, nil)
	if got := mustEval(t, r, `a`, nil).Value; got != int64(11) {
		t.Fatalf("cross-turn self-ref destructuring: got %#v, want 11", got)
	}
	if _, err := r.Eval(ctx, `const { a, c } = null`, nil); err == nil {
		t.Fatalf("expected error destructuring null")
	}
	if got := mustEval(t, r, `[a, c]`, nil).Value; !reflect.DeepEqual(got, []any{int64(11), int64(2)}) {
		t.Fatalf("destructuring failure corrupted old bindings: got %#v", got)
	}

	// Function hoisting & redefinition
	if got := mustEval(t, r, "const res = greet('world')\nfunction greet(n) { return 'hi ' + n }\nres", nil).Value; got != "hi world" {
		t.Fatalf("function hoisting failed: got %#v", got)
	}
	mustEval(t, r, `function greet(n) { return "hello " + n }`, nil)
	if got := mustEval(t, r, `greet("world")`, nil).Value; got != "hello world" {
		t.Fatalf("function redefinition failed: got %#v", got)
	}

	// Class declaration & redefinition
	mustEval(t, r, "class Counter { constructor(v) { this.v = v } inc() { return ++this.v } }", nil)
	if got := mustEval(t, r, `new Counter(1).inc()`, nil).Value; got != int64(2) {
		t.Fatalf("class v1 failed: got %#v", got)
	}
	mustEval(t, r, "class Counter { constructor(v) { this.v = v } inc() { this.v += 10; return this.v } }", nil)
	if got := mustEval(t, r, `new Counter(1).inc()`, nil).Value; got != int64(11) {
		t.Fatalf("class v2 failed: got %#v", got)
	}

	// Block-nested var persists; cross-turn const protection & block shadowing & let override
	mustEval(t, r, `if (true) { var hoistedVar = 42 }`, nil)
	if got := mustEval(t, r, `hoistedVar`, nil).Value; got != int64(42) {
		t.Fatalf("nested var hoist failed: got %#v", got)
	}
	mustEval(t, r, `const locked = 100`, nil)
	if _, err := r.Eval(ctx, `locked = 200`, nil); err == nil || !strings.Contains(err.Error(), "constant") {
		t.Fatalf("expected TypeError on cross-turn const reassign, got: %v", err)
	}
	if got := mustEval(t, r, "{ let locked = 5; locked = 6 }\nlocked", nil).Value; got != int64(100) {
		t.Fatalf("block shadowing altered global const: got %#v", got)
	}
	mustEval(t, r, "let locked = 300\nlocked = 301", nil)
	if got := mustEval(t, r, `locked`, nil).Value; got != int64(301) {
		t.Fatalf("redeclaring const as let should allow mutation: got %#v", got)
	}
}

func TestRuntime_SingleTurnRulesAndZeroSideEffects(t *testing.T) {
	var sideEffects atomic.Int32
	reg := modules.NewStaticRegistry(nil)
	_ = reg.RegisterNative("side", map[string]any{
		"ping": NewSyncFunc("side.ping", func(context.Context, []any) (any, error) {
			return sideEffects.Add(1), nil
		}),
	})

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	ctx := context.Background()

	collisionCases := []string{
		`const a = 1; const a = 2`,
		`const x = 1; let x = 2`,
		`const x = 1; var x = 2`,
		`const x = 1; function x() {}`,
		`const x = 1; class x {}`,
		`let x = 1; let x = 2`,
		`const missingInit`,
	}
	for _, code := range collisionCases {
		_, err = r.Eval(ctx, `require("side").ping(); `+code, nil)
		var ev *EvalError
		if !errors.As(err, &ev) || ev.Kind != ErrKindSyntax {
			t.Fatalf("expected SyntaxError for %q, got %v", code, err)
		}
		if sideEffects.Load() != 0 {
			t.Fatalf("case %q executed before syntax check! sideEffects=%d", code, sideEffects.Load())
		}
	}

	// Same-turn const reassignment / compound assignment / ++
	for _, code := range []string{
		"const c = 1\nc = 2",
		"const d = 1\nd += 1",
		"const e = 1\ne++",
	} {
		if _, err := r.Eval(ctx, code, nil); err == nil || !strings.Contains(err.Error(), "constant") {
			t.Fatalf("expected constant assignment error for %q, got: %v", code, err)
		}
	}

	// Wrapper escape attempt -> SyntaxError, no execution
	if _, err := r.Eval(ctx, `}); globalThis.pwned = true; (async function(){`, nil); err == nil {
		t.Fatalf("expected syntax error on wrapper escape")
	}
	if got := mustEval(t, r, `typeof globalThis.pwned`, nil).Value; got != "undefined" {
		t.Fatalf("wrapper escape executed! pwned=%v", got)
	}
}

func TestRuntime_PerTurnInputsAndResultSemantics(t *testing.T) {
	var calls atomic.Int32
	reg := modules.NewStaticRegistry(nil)
	_ = reg.RegisterNative("counter", map[string]any{
		"ok": NewSyncFunc("counter.ok", func(context.Context, []any) (any, error) {
			return calls.Add(1), nil
		}),
		"fail": NewSyncFunc("counter.fail", func(context.Context, []any) (any, error) {
			calls.Add(1)
			return 0, errors.New("intentional fail")
		}),
	})

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	// Per-turn inputs captured by delayed callback
	rTimer := mustEval(t, r, `setTimeout(() => { console.log(inputs.name) }, 30)`, map[string]any{"name": "Alice"})
	if !rTimer.HasResult || rTimer.Value != int64(1) {
		t.Fatalf("setTimeout trailing expr: got (%v, %#v), want (true, 1)", rTimer.HasResult, rTimer.Value)
	}
	mustEval(t, r, `console.log(inputs.name)`, map[string]any{"name": "Bob"})

	deadline := time.Now().Add(2 * time.Second)
	for len(r.Logs()) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	logs := r.Logs()
	if len(logs) != 2 || logs[0].Message != "Bob" || logs[1].Message != "Alice" {
		t.Fatalf("per-turn inputs logs: got %+v", logs)
	}
	if got := mustEval(t, r, `Object.keys(inputs).length`, nil).Value; got != int64(0) {
		t.Fatalf("nil inputs should default to {}, got %v", got)
	}

	// Top-level await, early return, bare return, returning Promise
	if got := mustEval(t, r, "const v = await new Promise(res => setTimeout(() => res(41), 10))\nv + 1", nil); !got.HasResult || got.Value != int64(42) {
		t.Fatalf("top-level await: got %+v", got)
	}
	if got := mustEval(t, r, "if (true) return 'early'\n'late'", nil); !got.HasResult || got.Value != "early" {
		t.Fatalf("early return: got %+v", got)
	}
	if got := mustEval(t, r, "if (true) return;\n123", nil); got.HasResult {
		t.Fatalf("bare return should have HasResult=false, got %+v", got)
	}
	if got := mustEval(t, r, `return new Promise(res => setTimeout(() => res("resolved-ret"), 10))`, nil); !got.HasResult || got.Value != "resolved-ret" {
		t.Fatalf("return Promise: got %+v", got)
	}
	if got := mustEval(t, r, `new Promise(res => setTimeout(() => res("resolved-expr"), 10))`, nil); !got.HasResult || got.Value != "resolved-expr" {
		t.Fatalf("trailing Promise: got %+v", got)
	}

	// Declaration-only -> HasResult == false
	for _, code := range []string{"const d1 = 1", "let d2 = 2", "var d3 = 3", "function fnOnly(){}", "class ClsOnly {}", "", ";"} {
		if got := mustEval(t, r, code, nil); got.HasResult {
			t.Fatalf("code %q expected HasResult=false, got %+v", code, got)
		}
	}

	// Distinguish HasResult=true for undefined / null / 0 / false / "" / []
	if got := mustEval(t, r, `undefined`, nil); !got.HasResult || !got.IsUndef {
		t.Fatalf("undefined expr: got %+v", got)
	}
	if got := mustEval(t, r, `return undefined`, nil); !got.HasResult || !got.IsUndef {
		t.Fatalf("return undefined: got %+v", got)
	}
	if got := mustEval(t, r, `null`, nil); !got.HasResult || !got.IsNull {
		t.Fatalf("null expr: got %+v", got)
	}
	if got := mustEval(t, r, `0`, nil); !got.HasResult || got.Value != int64(0) {
		t.Fatalf("0 expr: got %+v", got)
	}
	if got := mustEval(t, r, `false`, nil); !got.HasResult || got.Value != false {
		t.Fatalf("false expr: got %+v", got)
	}
	if got := mustEval(t, r, `""`, nil); !got.HasResult || got.Value != "" {
		t.Fatalf("empty string expr: got %+v", got)
	}
	if got := mustEval(t, r, `[]`, nil); !got.HasResult || !reflect.DeepEqual(got.Value, []any{}) {
		t.Fatalf("empty array expr: got %+v", got)
	}

	// Trailing assignment suppressed; explicit return returns value
	mustEval(t, r, `let target = 0; const bag = {}`, nil)
	for _, code := range []string{`target = 123`, `bag.k = 456`, `target += 1`} {
		if got := mustEval(t, r, code, nil); got.HasResult {
			t.Fatalf("trailing assignment %q should suppress auto-result, got %+v", code, got)
		}
	}
	if got := mustEval(t, r, `return (target = 789)`, nil); !got.HasResult || got.Value != int64(789) {
		t.Fatalf("explicit return of assignment: got %+v", got)
	}

	// Single-evaluation guarantee
	if got := mustEval(t, r, `require("counter").ok()`, nil); got.Value != int64(1) || calls.Load() != 1 {
		t.Fatalf("ok() single-eval mismatch: res=%+v calls=%d", got, calls.Load())
	}
	if _, err := r.Eval(context.Background(), `require("counter").fail()`, nil); err == nil {
		t.Fatalf("expected fail() error")
	}
	if calls.Load() != 2 {
		t.Fatalf("fail() should run once without retry: calls=%d", calls.Load())
	}
	// Verify console formatting handles primitives, objects, Errors, and circular structures safely.
	r.ClearLogs()
	mustEval(t, r, `
		const cyc = { name: "loop" };
		cyc.self = cyc;
		console.log("hi", 123, { a: 1 }, new Error("boom"), cyc);
	`, nil)
	cLogs := r.Logs()
	if len(cLogs) != 1 || !strings.Contains(cLogs[0].Message, `{"a":1}`) || !strings.Contains(cLogs[0].Message, "Error: boom") {
		t.Fatalf("console formatting mismatch: %+v", cLogs)
	}
}

func TestRuntime_ErrorLocationMapping(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	ctx := context.Background()
	var ev *EvalError

	// Syntax error line/col
	_, err = r.Eval(ctx, "const x = 1\nconst y = ;", nil)
	if !errors.As(err, &ev) || ev.Kind != ErrKindSyntax || ev.Line != 2 || ev.Column != 11 {
		t.Fatalf("syntax error pos: got %+v (err=%v)", ev, err)
	}

	// Runtime sync error on rewritten const
	_, err = r.Eval(ctx, "const a = 1\nconst b = nope.prop\nb", nil)
	if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime || ev.Line != 2 || ev.Column != 11 {
		t.Fatalf("const-init runtime error pos: got %+v", ev)
	}

	// Runtime sync error on rewritten trailing expression
	_, err = r.Eval(ctx, "const u = null\nconst z = 1\n    u.missing()", nil)
	if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime || ev.Line != 3 || ev.Column != 5 {
		t.Fatalf("trailing-expr runtime error pos: got %+v", ev)
	}

	// Runtime async error after await
	_, err = r.Eval(ctx, "const wait = () => new Promise(res => setTimeout(res, 10))\nawait wait()\n  throw new Error('after-await')", nil)
	if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime || ev.Line != 3 || ev.Column != 9 {
		t.Fatalf("async throw error pos: got %+v", ev)
	}

	// Cross-turn stack trace
	mustEval(t, r, "function explode() {\n  throw new Error('cross-turn')\n}", nil)
	_, err = r.Eval(ctx, "const pad = 1\nexplode()", nil)
	if !errors.As(err, &ev) || len(ev.Stack) < 2 || ev.Stack[0].Line != 2 || ev.Stack[1].Line != 2 {
		t.Fatalf("cross-turn stack frames: got %+v", ev)
	}
}

func TestRuntime_UnhandledRejectionFiltering(t *testing.T) {
	var mu sync.Mutex
	var unhandled []PromiseRejectionEvent
	unhandledCh := make(chan PromiseRejectionEvent, 4)

	r, err := NewRuntime(RuntimeOptions{
		OnUnhandledRejection: func(evt PromiseRejectionEvent) {
			mu.Lock()
			unhandled = append(unhandled, evt)
			mu.Unlock()
			unhandledCh <- evt
		},
	})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	// Normal turn throw is caught by Eval's .then handler and must NOT emit an unhandled rejection.
	if _, err := r.Eval(context.Background(), `throw new Error("normal-turn-error")`, nil); err == nil {
		t.Fatalf("expected turn error")
	}
	// Rejected promise caught synchronously in the same turn must NOT emit an unhandled rejection.
	mustEval(t, r, `const p = Promise.reject("caught-sync"); p.catch(() => {}); 1`, nil)

	// Detached rejected promise MUST emit an unhandled rejection.
	mustEval(t, r, `Promise.reject(new Error("detached-bg-failure")); 42`, nil)

	select {
	case evt := <-unhandledCh:
		if !strings.Contains(evt.Reason, "detached-bg-failure") {
			t.Fatalf("unexpected unhandled rejection reason: %+v", evt)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for unhandled promise rejection")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(unhandled) != 1 {
		t.Fatalf("expected exactly 1 unhandled rejection, got %d: %+v", len(unhandled), unhandled)
	}
}

func TestRuntime_InterruptAndCloseWhileAwaiting(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	_, err = r.Eval(ctx, `while (true) {}`, nil)
	var ev *EvalError
	if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted {
		t.Fatalf("expected InterruptedError on while(true){}, got %v", err)
	}

	// Close while awaiting a never-resolving Promise must unblock Eval cleanly.
	errCh := make(chan error, 1)
	go func() {
		_, evalErr := r.Eval(context.Background(), `await new Promise(() => {})`, nil)
		errCh <- evalErr
	}()
	time.Sleep(30 * time.Millisecond)
	r.Close()

	select {
	case evalErr := <-errCh:
		if !errors.Is(evalErr, ErrRuntimeClosed) {
			t.Fatalf("expected ErrRuntimeClosed when closing during await, got: %v", evalErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("Eval hung after Runtime.Close()")
	}
}

func TestRuntime_OverriddenThenNoDeadlock(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	// Override Promise.prototype.then so it invokes onFulfilled synchronously and then throws.
	// Previously, a blocking send on doneCh after thenFn error would deadlock the loop goroutine.
	mustEval(t, r, `
		const origThen = Promise.prototype.then;
		Promise.prototype.then = function(onFulfilled, onRejected) {
			onFulfilled(777);
			throw new Error("then-boom-after-fulfill");
		};
	`, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	res, err := r.Eval(ctx, `1 + 1`, nil)
	if err != nil {
		t.Fatalf("Eval with overridden then failed: %v", err)
	}
	if !res.HasResult || res.Value != int64(777) {
		t.Fatalf("unexpected result from overridden then: %+v", res)
	}

	// Restore Promise.prototype.then and verify runtime + Close() remain clean.
	mustEval(t, r, `Promise.prototype.then = origThen;`, nil)
	if got := mustEval(t, r, `40 + 2`, nil).Value; got != int64(42) {
		t.Fatalf("post-override eval = %#v, want 42", got)
	}
}

func TestRuntime_NullProtoAndThrowingToStringSafety(t *testing.T) {
	timerErrCh := make(chan *EvalError, 2)
	unhandledCh := make(chan PromiseRejectionEvent, 2)

	r, err := NewRuntime(RuntimeOptions{
		OnTimerError: func(err *EvalError) {
			timerErrCh <- err
		},
		OnUnhandledRejection: func(evt PromiseRejectionEvent) {
			unhandledCh <- evt
		},
	})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// 1. throw Object.create(null) in a turn
	_, err = r.Eval(ctx, `throw Object.create(null)`, nil)
	var ev *EvalError
	if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime {
		t.Fatalf("throw Object.create(null): expected RuntimeError, got %v", err)
	}

	// 2. throw object with throwing toString() and throwing stack getter
	_, err = r.Eval(ctx, `throw { toString() { throw new Error("bad-toString") }, get stack() { throw new Error("bad-stack") } }`, nil)
	if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime {
		t.Fatalf("throw hostile object: expected RuntimeError, got %v", err)
	}

	// 3. setTimeout throwing Object.create(null) must invoke OnTimerError without crashing loop
	mustEval(t, r, `setTimeout(() => { throw Object.create(null) }, 5);`, nil)
	select {
	case terr := <-timerErrCh:
		if terr == nil || terr.Kind != ErrKindRuntime {
			t.Fatalf("unexpected timer error: %+v", terr)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for null-proto timer error")
	}

	// 4. Detached Promise.reject(Object.create(null)) must invoke OnUnhandledRejection without crashing loop
	mustEval(t, r, `Promise.reject(Object.create(null)); 42`, nil)
	select {
	case uevt := <-unhandledCh:
		if uevt.Reason == "" {
			t.Fatalf("expected non-empty fallback reason for null-proto rejection: %+v", uevt)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for null-proto unhandled rejection")
	}

	// Loop must still be completely healthy.
	if got := mustEval(t, r, `100 + 23`, nil).Value; got != int64(123) {
		t.Fatalf("runtime broken after null-proto throws: got %#v", got)
	}
}

func TestRuntime_DirectiveProloguePreserved(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	// "use strict" before hoisted function + var must keep strict mode active (this === undefined).
	res := mustEval(t, r, "\"use strict\"\nvar x = 1\nfunction f() { return this }\nf()", nil)
	if !res.HasResult || !res.IsUndef {
		t.Fatalf("strict mode directive prologue lost: got %+v, want (HasResult:true, IsUndef:true)", res)
	}

	// A lone string literal expression still auto-returns its value.
	resStr := mustEval(t, r, `"hello"`, nil)
	if !resStr.HasResult || resStr.Value != "hello" {
		t.Fatalf("lone string literal: got %+v, want hello", resStr)
	}

	// Directive prologue with an octal escape before a trailing "use strict"
	// must be rejected statically before the trailing literal is rewritten to return.
	if _, err := r.Eval(context.Background(), "'\\1'\n\"use strict\"", nil); err == nil {
		t.Fatalf("expected strict-mode octal escape before trailing \"use strict\" to fail static validation")
	}
}

func TestRuntime_OnConsoleSkipsInternalBuffer(t *testing.T) {
	var seen []ConsoleEntry
	r, err := NewRuntime(RuntimeOptions{
		OnConsole: func(entry ConsoleEntry) {
			seen = append(seen, entry)
		},
	})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	mustEval(t, r, `console.log("streamed")`, nil)
	if len(seen) != 1 || seen[0].Message != "streamed" {
		t.Fatalf("OnConsole did not receive entry: %+v", seen)
	}
	if len(r.Logs()) != 0 {
		t.Fatalf("expected internal Runtime.logs buffer to remain empty when OnConsole is set, got %+v", r.Logs())
	}
}

func TestRuntime_ThrowingGetterOnReturnedObject(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// 1. Async fulfilled return value with a throwing own enumerable getter returns bounded preview
	// without breaking the session (#35).
	resGetter, err := r.Eval(ctx, `({ get x() { throw new Error("getter-boom") } })`, nil)
	if err != nil {
		t.Fatalf("throwing getter on returned object returned error: %v", err)
	}
	if !resGetter.HasResult || !resGetter.Preview || !strings.Contains(fmt.Sprint(resGetter.Value), "getter-boom") {
		t.Fatalf("throwing getter preview mismatch: got %+v", resGetter)
	}

	// 2. Non-thenable fallback path with throwing then getter (safeGetProp catches panic, falls back cleanly).
	var ev *EvalError
	_, err = r.Eval(ctx, `
		const origThenDesc = Object.getOwnPropertyDescriptor(Promise.prototype, "then");
		Object.defineProperty(Promise.prototype, "then", {
			configurable: true,
			get() { throw new Error("then-getter-boom") }
		});
		1 + 1
	`, nil)
	if err != nil {
		if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime {
			t.Fatalf("throwing then getter: expected nil or RuntimeError, got %v", err)
		}
	}

	// 3. Direct buildResult on an object with a throwing getter produces a bounded preview without panicking.
	directResCh := make(chan ExecResult, 1)
	r.loop.RunOnLoop(func(vm *goja.Runtime) {
		_, _ = vm.RunString(`Object.defineProperty(Promise.prototype, "then", origThenDesc);`)
		objVal, _ := vm.RunString(`({ get boom() { throw new Error("direct-export-boom") } })`)
		directResCh <- r.buildResult(vm, objVal)
	})
	directRes := <-directResCh
	if !directRes.HasResult || !directRes.Preview || !strings.Contains(fmt.Sprint(directRes.Value), "direct-export-boom") {
		t.Fatalf("direct buildResult throwing getter mismatch: got %+v", directRes)
	}

	if got := mustEval(t, r, `20 + 22`, nil).Value; got != int64(42) {
		t.Fatalf("runtime unhealthy after throwing getter tests: got %#v", got)
	}
}

func TestRuntime_Issue3ComprehensiveEvalSemantics(t *testing.T) {
	var hostCalls atomic.Int32
	reg := modules.NewStaticRegistry(nil)
	_ = reg.RegisterNative("probe", map[string]any{
		"tick": NewSyncFunc("probe.tick", func(context.Context, []any) (any, error) {
			return hostCalls.Add(1), nil
		}),
	})

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	ctx := context.Background()

	// 1. Cross-turn self-reference const, async destructuring default, array hole, and failed async init preserving old binding.
	mustEval(t, r, `const seq = 10`, nil)
	mustEval(t, r, `const seq = seq + 5`, nil)
	if got := mustEval(t, r, `seq`, nil).Value; got != int64(15) {
		t.Fatalf("cross-turn self-ref const: got %#v, want 15", got)
	}
	mustEval(t, r, `const [first, , third = await Promise.resolve(30)] = [1, 2]`, nil)
	if got := mustEval(t, r, `[first, third]`, nil).Value; !reflect.DeepEqual(got, []any{int64(1), int64(30)}) {
		t.Fatalf("array hole + async destructuring default: got %#v", got)
	}
	if _, err := r.Eval(ctx, `const { first } = { first: await Promise.reject(new Error("async-init-fail")) }`, nil); err == nil {
		t.Fatalf("expected error on rejected async destructuring init")
	}
	if got := mustEval(t, r, `first`, nil).Value; got != int64(1) {
		t.Fatalf("old binding not preserved after async destructuring failure: got %#v", got)
	}
	// Atomic rollback when a later destructuring default throws: earlier binding in same pattern must NOT be updated.
	if _, err := r.Eval(ctx, `const { first, third = (() => { throw new Error("default-boom") })() } = { first: 999 }`, nil); err == nil {
		t.Fatalf("expected error from throwing destructuring default")
	}
	if got := mustEval(t, r, `[first, third]`, nil).Value; !reflect.DeepEqual(got, []any{int64(1), int64(30)}) {
		t.Fatalf("destructuring partial default throw mutated earlier binding: got %#v", got)
	}
	// Async function hoisting within a turn + cross-turn redefinition.
	if got := mustEval(t, r, "const av = await asyncHoist(21)\nasync function asyncHoist(n) { return await Promise.resolve(n * 2) }\nav", nil).Value; got != int64(42) {
		t.Fatalf("async function hoisting failed: got %#v, want 42", got)
	}

	// 2. Cross-turn var overriding previous const (both uninitialized and nested block var), plus for/for-in/for-of/try var hoisting.
	mustEval(t, r, `const prevConst = 42`, nil)
	if got := mustEval(t, r, "if (true) { var prevConst = 99 }\nprevConst", nil).Value; got != int64(99) {
		t.Fatalf("nested var overriding prior-turn const: got %#v, want 99", got)
	}
	mustEval(t, r, `const prevConst2 = 7`, nil)
	if got := mustEval(t, r, "var prevConst2;\nprevConst2 = prevConst2 + 1;\nprevConst2", nil).Value; got != int64(8) {
		t.Fatalf("uninitialized var overriding prior-turn const: got %#v, want 8", got)
	}
	mustEval(t, r, `
		for (var loopI = 0; loopI < 3; loopI++) {}
		for (var loopK in { a: 1, b: 2 }) {}
		for (var loopV of [10, 20, 30]) {}
		try { var tryVar = "ok-try" } catch (e) {}
	`, nil)
	if got := mustEval(t, r, `[loopI, loopK, loopV, tryVar]`, nil).Value; !reflect.DeepEqual(got, []any{int64(3), "b", int64(30), "ok-try"}) {
		t.Fatalf("control-flow hoisted vars mismatch: got %#v", got)
	}

	// 3. Single-parse object literal rule: bare { a: 1, b: 2 } -> SyntaxError; { a: 1 } -> labeled block (HasResult=false); ({ a: 1 }) & return { a: 1 } -> object.
	var ev *EvalError
	if _, err := r.Eval(ctx, `{ a: 1, b: 2 }`, nil); !errors.As(err, &ev) || ev.Kind != ErrKindSyntax {
		t.Fatalf("bare { a: 1, b: 2 } expected SyntaxError, got %v", err)
	}
	if res := mustEval(t, r, `{ a: 1 }`, nil); res.HasResult {
		t.Fatalf("bare { a: 1 } should be a labeled block (HasResult=false), got %+v", res)
	}
	wantObj := map[string]any{"a": int64(1)}
	if res := mustEval(t, r, `({ a: 1 })`, nil); !res.HasResult || !reflect.DeepEqual(res.Value, wantObj) {
		t.Fatalf("parenthesized object literal: got %+v", res)
	}
	if res := mustEval(t, r, `return { a: 1 }`, nil); !res.HasResult || !reflect.DeepEqual(res.Value, wantObj) {
		t.Fatalf("return object literal: got %+v", res)
	}

	// 4. Static early errors (illegal break/continue, await inside non-async nested function/arrow, same-turn const + nested var) -> SyntaxError with 0 side effects.
	staticBadCases := []string{
		`break;`,
		`continue;`,
		`function nonAsync() { await Promise.resolve(1) }`,
		`const nonAsyncArrow = () => { await Promise.resolve(1) }`,
		`const dup = 1; if (true) { var dup = 2 }`,
	}
	hostCalls.Store(0)
	for _, code := range staticBadCases {
		_, err := r.Eval(ctx, `require("probe").tick(); `+code, nil)
		if !errors.As(err, &ev) || ev.Kind != ErrKindSyntax {
			t.Fatalf("static early error %q: expected SyntaxError, got %v", code, err)
		}
		if hostCalls.Load() != 0 {
			t.Fatalf("static early error %q executed host hook! calls=%d", code, hostCalls.Load())
		}
	}

	// 5. Wrapper escape variants all rejected with SyntaxError and zero side effects.
	escapeCases := []string{
		`}); globalThis.escaped = 1; (async function(){`,
		`}) + (globalThis.escaped = 2) + (async function(){`,
		`}), (globalThis.escaped = 3), (async function(){`,
		`}) && (async function(){`,
		`return 1 })()`,
	}
	for _, code := range escapeCases {
		_, err := r.Eval(ctx, code, nil)
		if !errors.As(err, &ev) || ev.Kind != ErrKindSyntax {
			t.Fatalf("escape case %q: expected SyntaxError, got %v", code, err)
		}
	}
	if got := mustEval(t, r, `typeof globalThis.escaped`, nil).Value; got != "undefined" {
		t.Fatalf("wrapper escape set globalThis.escaped=%v", got)
	}

	// 6. UTF-8 (Chinese + 4-byte emoji), CRLF, and trailing single-line comment compile and map lines cleanly.
	resUTF8 := mustEval(t, r, "// 中文注释 🚀\r\nconst msg = \"你好世界🎉\"\r\nmsg // trailing comment", nil)
	if !resUTF8.HasResult || resUTF8.Value != "你好世界🎉" {
		t.Fatalf("UTF-8/CRLF/trailing-comment eval failed: %+v", resUTF8)
	}
	_, err = r.Eval(ctx, "// 第一行注释 🚀\r\nconst ok = 1\r\n  throw new Error('utf8-line3')", nil)
	if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime || ev.Line != 3 {
		t.Fatalf("UTF-8/CRLF error line mapping: got %+v, want line 3", ev)
	}

	// 7. No emit helper in v0.1; console.log does not become return value.
	r.ClearLogs()
	resLog := mustEval(t, r, `console.log("only-log"); const flag = typeof emit;`, nil)
	if resLog.HasResult {
		t.Fatalf("declaration after console.log should have HasResult=false, got %+v", resLog)
	}
	if got := mustEval(t, r, `flag`, nil).Value; got != "undefined" {
		t.Fatalf("emit should be undefined in v0.1, got %v", got)
	}
	if logs := r.Logs(); len(logs) != 1 || logs[0].Message != "only-log" {
		t.Fatalf("console.log mismatch: %+v", logs)
	}
}

func TestRuntime_MaxCallStackSizeRecoversCleanly(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	start := time.Now()
	_, err = r.Eval(ctx, `function inf(){ return inf() + 1 } inf()`, nil)
	elapsed := time.Since(start)

	var ev *EvalError
	if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime {
		t.Fatalf("infinite recursion: expected EvalError(ErrKindRuntime), got %v", err)
	}
	if !strings.Contains(ev.Message, "RangeError") && !strings.Contains(strings.ToLower(ev.Message), "stack") {
		t.Fatalf("infinite recursion message should mention RangeError/stack, got %q", ev.Message)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("infinite recursion took too long: %v (want <500ms)", elapsed)
	}
	if len(ev.Stack) != stackHeadFrameCount+1+stackTailFrameCount {
		t.Fatalf("infinite recursion stack len = %d, want %d (collapsed)", len(ev.Stack), stackHeadFrameCount+1+stackTailFrameCount)
	}
	if !strings.Contains(ev.Stack[stackHeadFrameCount].FuncName, "frames omitted") {
		t.Fatalf("missing omission marker at index %d: %+v", stackHeadFrameCount, ev.Stack[stackHeadFrameCount])
	}

	// Runtime must remain completely healthy for subsequent turns!
	if got := mustEval(t, r, `const ok = 40 + 2; ok`, nil).Value; got != int64(42) {
		t.Fatalf("runtime broken after stack overflow: got %#v", got)
	}

	// Custom MaxCallStackSize on RuntimeOptions is respected.
	rSmall, err := NewRuntime(RuntimeOptions{MaxCallStackSize: 16})
	if err != nil {
		t.Fatalf("NewRuntime small stack: %v", err)
	}
	defer rSmall.Close()

	_, err = rSmall.Eval(ctx, `function depth(n){ return n <= 0 ? 0 : depth(n - 1) + 1 } depth(30)`, nil)
	if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime {
		t.Fatalf("small stack overflow: expected ErrKindRuntime, got %v", err)
	}
	if got := mustEval(t, rSmall, `depth(5)`, nil).Value; got != int64(5) {
		t.Fatalf("small stack healthy call: got %#v, want 5", got)
	}

	// Infinite recursion inside a required CommonJS module also returns ErrKindRuntime quickly and keeps runtime healthy.
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterSource("/node_modules/rec.js", []byte(`function inf(){ return inf() + 1 } inf()`)); err != nil {
		t.Fatalf("RegisterSource rec.js: %v", err)
	}
	rMod, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatalf("NewRuntime rec mod: %v", err)
	}
	defer rMod.Close()

	modStart := time.Now()
	_, err = rMod.Eval(ctx, `require("rec")`, nil)
	if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime {
		t.Fatalf("module infinite recursion: expected ErrKindRuntime, got %v", err)
	}
	if time.Since(modStart) > 500*time.Millisecond {
		t.Fatalf("module infinite recursion took too long: %v", time.Since(modStart))
	}
	if got := mustEval(t, rMod, `2 + 3`, nil).Value; got != int64(5) {
		t.Fatalf("runtime broken after module stack overflow: got %#v", got)
	}
}
