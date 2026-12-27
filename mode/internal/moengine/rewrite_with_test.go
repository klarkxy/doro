package moengine

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestWithBodyDeclarationRemainsInvalid(t *testing.T) {
	for _, source := range []string{
		"(function () { with ({}) function bad() {} })()",
		"(async () => { with ({}) async function bad() { await 1 } })()",
		"(function () { with ({}) const bad = 1 })()",
		"(function () { with ({}) class Bad {} })()",
	} {
		_, turnErr := CompileTurn("with.js", source)
		_, moduleErr := rewriteCJSModule("with.js", source)
		for entry, err := range map[string]error{"turn": turnErr, "CommonJS": moduleErr} {
			var ev *EvalError
			if !errors.As(err, &ev) || ev.Kind != ErrKindSyntax || ev.Line != 1 {
				t.Errorf("%s compiled %q, want syntax error on line 1, got %v", entry, source, err)
			}
		}
	}
}

func TestWithProxyAwaitGuardPreservesProxyAndAwait(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	// Proxy that claims EVERY identifier via `has` trap (even synthetic names),
	// while delegating normal properties and method receivers faithfully.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := r.Eval(ctx, `
		const seen = [];
		const target = {
			p: Promise.resolve(10),
			items: [Promise.resolve(2), Promise.resolve(3)],
			x: 10,
			total: 0,
			getX() { return this === proxy ? this.x : -1; }
		};
		const proxy = new Proxy(target, {
			has(_t, prop) {
				seen.push(String(prop));
				return true;
			},
			get(t, prop, recv) {
				if (prop in t) return Reflect.get(t, prop, recv);
				return 999;
			}
		});
		with (proxy) {
			const a = await p;
			const b = getX();
			for await (const item of items) {
				total += item;
			}
			total += a + b;
		}
		({ total: target.total, sawAwaitGuard: seen.some(k => k.includes("__doro_")) })
	`, nil)
	if err != nil {
		t.Fatalf("with Proxy await failed: %v", err)
	}
	m, ok := res.Value.(map[string]any)
	if !ok {
		t.Fatalf("unexpected result: %+v", res)
	}
	if m["total"] != int64(25) {
		t.Fatalf("total = %#v, want 25 (10 + 10 + 2 + 3)", m["total"])
	}
	if m["sawAwaitGuard"] != false {
		t.Fatalf("with proxy intercepted internal await guard name: %+v", m)
	}
}

func TestWithNestedVarAndSingleStmtBody(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	// Single-statement `with` body with await and nested var.
	res := mustEval(t, r, `
		const box = { v: 7 };
		with (box) var captured = await Promise.resolve(v + 3);
		captured
	`, nil)
	if !res.HasResult || res.Value != int64(10) {
		t.Fatalf("got %+v, want 10", res)
	}
	if got := mustEval(t, r, `captured`, nil).Value; got != int64(10) {
		t.Fatalf("cross-turn captured = %#v, want 10", got)
	}
}
