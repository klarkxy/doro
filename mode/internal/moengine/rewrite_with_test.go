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

func TestWithProxyBareReturnCannotBeHijacked(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	// 1a. Unconditional all-claiming Proxy: bare `return;` must produce HasResult=false
	// and NEVER consult proxy for __doro_nr or any trampoline identifier.
	resAll := mustEval(t, r, `
		const seenAll = [];
		const allProxy = new Proxy({}, {
			has(_t, prop) { seenAll.push(String(prop)); return true; },
			get(_t, prop) { return "HIJACKED:" + String(prop); }
		});
		with (allProxy) {
			return;
		}
		"unreachable-all"
	`, nil)
	if resAll.HasResult {
		t.Fatalf("bare return inside all-claiming with(proxy) leaked result: %+v", resAll)
	}
	if got := mustEval(t, r, `seenAll.length`, nil).Value; got != int64(0) {
		t.Fatalf("bare return inside with(proxy) queried proxy traps: seenAll.length=%#v", got)
	}

	// 1b. Bare `return;` inside with(proxy) with inner & outer try/finally blocks.
	res := mustEval(t, r, `
		const seen = [];
		const finOrder = [];
		const proxy = new Proxy({ finOrder }, {
			has(_t, prop) { seen.push(String(prop)); return true; },
			get(t, prop) { return prop in t ? t[prop] : "HIJACKED:" + String(prop); }
		});
		try {
			with (proxy) {
				try {
					return;
				} finally {
					finOrder.push("inner");
				}
			}
			finOrder.push("unreachable");
		} finally {
			finOrder.push("outer");
		}
		"unreachable-result"
	`, nil)
	if res.HasResult {
		t.Fatalf("bare return inside with(proxy) try/finally leaked result: %+v", res)
	}
	chk := mustEval(t, r, `({ fin: finOrder.join(","), leaked: seen.some(k => k.includes("__doro_")) })`, nil)
	m := chk.Value.(map[string]any)
	if m["fin"] != "inner,outer" || m["leaked"] != false {
		t.Fatalf("with(proxy) bare return check failed: %+v", m)
	}

	// 2. Normal exit (not taking bare return), nested with, loop break/continue,
	// and combined await + bare return inside with(proxy).
	resNormal := mustEval(t, r, `
		const p2 = new Proxy({ a: 1, p: Promise.resolve(5) }, {
			has(_t, prop) { return prop !== "log" && prop !== "i" ? true : false; },
			get(t, prop) { return prop in t ? t[prop] : "HIJACKED:" + String(prop); }
		});
		const log = [];
		for (let i = 0; i < 3; i++) {
			with (p2) {
				if (i === 0) continue;
				log.push(a + i);
				if (i === 2) break;
				if (false) return;
			}
		}
		log.join(",")
	`, nil)
	if !resNormal.HasResult || resNormal.Value != "2,3" {
		t.Fatalf("loop break/continue inside with(proxy) with bare return: got %+v, want 2,3", resNormal)
	}

	// 3. Combined nested with(proxy) + await + bare return -> HasResult=false.
	resNested := mustEval(t, r, `
		const p3 = new Proxy({ pv: Promise.resolve(7) }, {
			has() { return true; },
			get(t, prop) { return prop in t ? t[prop] : "HIJACKED:" + String(prop); }
		});
		with (p3) {
			with (p3) {
				const v = await pv;
				if (v === 7) return;
			}
		}
		"should-not-return"
	`, nil)
	if resNested.HasResult {
		t.Fatalf("nested with(proxy) await+bare return leaked result: %+v", resNested)
	}
}
