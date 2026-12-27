package engine

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moejs"
	"github.com/klarkxy/doro/mode/internal/modules"
)

// TestSecurityCutover_P0_1_ReadyPromiseIsNotBearerCapability reproduces the
// P0 #1 exploit using unrewritten indirect (0, eval) (and also verifies direct
// eval): a canceled turn's unattributed continuation calling .then() or await
// on a live turn's Promise.resolve(primitive) MUST NOT steal the live turn's
// scope, invoke module HostFuncs, invoke its own canceled inputs.*, or kill
// the live turn via exit().
func TestSecurityCutover_P0_1_ReadyPromiseIsNotBearerCapability(t *testing.T) {
	for _, tc := range []struct {
		name     string
		evalExpr string
	}{
		{
			name:     "indirect eval then on live turn Promise.resolve(primitive)",
			evalExpr: `(0, eval)("(async (shared, probe, mark) => { await shared; globalThis.turn2Ready.then(() => { try { probe.guarded('stolen'); } catch {} try { mark(); } catch {} exit(77); }); })")(shared, probe, inputs.mark)`,
		},
		{
			name:     "indirect eval await on live turn Promise.resolve(primitive)",
			evalExpr: `(0, eval)("(async (shared, probe, mark) => { await shared; await globalThis.turn2Ready; try { probe.guarded('stolen'); } catch {} try { mark(); } catch {} exit(77); })")(shared, probe, inputs.mark)`,
		},
		{
			name:     "direct eval then on live turn Promise.resolve(primitive)",
			evalExpr: `eval("(async () => { await shared; globalThis.turn2Ready.then(() => { try { probe.guarded('stolen'); } catch {} try { inputs.mark(); } catch {} exit(77); }); })()")`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _, _, guardedCalls := installScopeProbe(t, RuntimeOptions{})
			defer r.Close()

			var markCalls atomic.Int32
			mark := NewSyncFunc("mark", func(context.Context, []any) (any, error) {
				markCalls.Add(1)
				return "marked", nil
			})

			// Turn 1: canceled via timeout while waiting on shared.
			t1Ctx, t1Cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
			defer t1Cancel()
			_, err := r.Eval(t1Ctx, `
				globalThis.probe = require("probe");
				globalThis.relShared = null;
				globalThis.shared = new Promise(r => { globalThis.relShared = r; });
				await `+tc.evalExpr+`;
			`, map[string]any{"mark": mark})
			var ev *EvalError
			if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted {
				t.Fatalf("expected Turn 1 soft timeout, got %v", err)
			}

			// Turn 2: publishes Promise.resolve(1) and wakes canceled Turn 1's continuation.
			res, err := r.Eval(context.Background(), `
				globalThis.turn2Ready = Promise.resolve(1);
				relShared("go");
				await sleep(30);
				"turn2-alive"
			`, nil)
			if err != nil {
				t.Fatalf("Turn 2 failed unexpectedly: %v", err)
			}
			if res.ExitRequested {
				t.Fatalf("Turn 2 was killed by canceled Turn 1 exit(%d)", res.ExitCode)
			}
			if res.Value != "turn2-alive" {
				t.Fatalf("Turn 2 value = %#v, want turn2-alive", res.Value)
			}
			if guardedCalls.Load() != 0 {
				t.Fatalf("probe.guarded called %d times, want 0", guardedCalls.Load())
			}
			if markCalls.Load() != 0 {
				t.Fatalf("canceled Turn 1 inputs.mark called %d times, want 0", markCalls.Load())
			}
		})
	}
}

// TestSecurityCutover_P0_2_InlineAwaitCannotLeakScopeOrForgeBox reproduces all
// three P0 #2 exploits using unrewritten indirect (0, eval) probes:
//   - Repro A: cross-turn completed/errored Turn 1 indirect eval queued ahead
//     of tail microtasks when Turn 2 awaits ready primitives, settled
//     rejections, or for-await after an inline await.
//   - Repro B: same-turn untracked indirect eval queued alongside inline async await.
//   - Repro C: forging/replaying boxes from globalThis["<doro:await>"] or
//     arguments[4] from a canceled turn.
func TestSecurityCutover_P0_2_InlineAwaitCannotLeakScopeOrForgeBox(t *testing.T) {
	t.Run("ReproA_cross_turn_completed_and_errored_eval", func(t *testing.T) {
		for _, turn1Mode := range []string{"completed", "errored"} {
			for _, turn2Case := range []struct {
				name string
				code string
			}{
				{
					name: "await primitive chain",
					code: `const f = (async () => { await 1; await 2; })(); relShared("go"); await f; await sleep(10)`,
				},
				{
					name: "await settled rejection",
					code: `const rej = Promise.reject("err"); const f = (async () => { try { await rej; } catch {} })(); relShared("go"); await f; await sleep(10)`,
				},
				{
					name: "inline await followed by for-await",
					code: `const f = (async () => { await 1; for await (const x of [1, 2]) {} })(); relShared("go"); await f; await sleep(10)`,
				},
			} {
				t.Run(turn1Mode+"/"+turn2Case.name, func(t *testing.T) {
					r, _, _, guardedCalls := installScopeProbe(t, RuntimeOptions{})
					defer r.Close()

					t1Code := `
						globalThis.probe = require("probe");
						globalThis.relShared = null;
						globalThis.shared = new Promise(r => { globalThis.relShared = r; });
						globalThis.evalDone = (0, eval)("(async (shared, probe) => { await shared; try { probe.guarded('stolen'); } catch {} })")(shared, probe);
					`
					if turn1Mode == "errored" {
						t1Code += `throw new Error("turn1-fail");`
					}
					_, err := r.Eval(context.Background(), t1Code, nil)
					if turn1Mode == "completed" && err != nil {
						t.Fatalf("Turn 1 failed: %v", err)
					}
					if turn1Mode == "errored" && err == nil {
						t.Fatalf("Turn 1 expected error")
					}

					res := mustEval(t, r, turn2Case.code+`; await evalDone; "ok"`, nil)
					if res.Value != "ok" {
						t.Fatalf("Turn 2 value = %#v, want ok", res.Value)
					}
					if guardedCalls.Load() != 0 {
						t.Fatalf("cross-turn indirect eval stole Turn 2 scope: probe.guarded calls=%d, want 0", guardedCalls.Load())
					}
				})
			}
		}
	})

	t.Run("ReproB_same_turn_indirect_eval", func(t *testing.T) {
		r, _, _, guardedCalls := installScopeProbe(t, RuntimeOptions{})
		defer r.Close()

		res := mustEval(t, r, `
			const probe = require("probe");
			const f = (async () => { await 1; })();
			const e = (0, eval)("(async (probe) => { await 1; try { probe.guarded('same-turn-eval'); return 'allowed'; } catch { return 'rejected'; } })")(probe);
			await f;
			await e
		`, nil)
		if res.Value != "rejected" {
			t.Fatalf("same-turn indirect eval result = %#v, want rejected", res.Value)
		}
		if guardedCalls.Load() != 0 {
			t.Fatalf("same-turn indirect eval stole scope: probe.guarded calls=%d, want 0", guardedCalls.Load())
		}
	})

	t.Run("ReproC_forged_box_from_global_and_arguments", func(t *testing.T) {
		r, _, _, guardedCalls := installScopeProbe(t, RuntimeOptions{})
		defer r.Close()

		// Turn 1: verify public guard omits enter/exit and save boxes from both
		// globalThis["<doro:await>"] and arguments[4].
		meta := mustEval(t, r, `
			globalThis.probe = require("probe");
			const pub = globalThis["<doro:await>"];
			const arg4 = arguments[4];
			globalThis.forgedGlobal = pub(1, true);
			globalThis.forgedArg4 = arg4(1, true);
			globalThis.relShared = null;
			globalThis.shared = new Promise(r => { globalThis.relShared = r; });
			[typeof pub.enter, typeof pub.exit, typeof arg4.enter, typeof arg4.exit].join("|")
		`, nil)
		if meta.Value != "undefined|undefined|undefined|undefined" {
			t.Fatalf("public await guards must not expose enter/exit: %#v", meta.Value)
		}

		// Turn 2 (explicitly canceled): tries to replay forged boxes via .resume() from unattributed indirect eval.
		t2Ctx, t2Cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer t2Cancel()
		_, err := r.Eval(t2Ctx, `
			await (0, eval)("(async (shared, probe) => { await shared; try { globalThis['<doro:await>'].resume(globalThis.forgedGlobal); } catch {} try { probe.guarded('forged-global'); } catch {} try { globalThis['<doro:await>'].resume(globalThis.forgedArg4); } catch {} try { probe.guarded('forged-arg4'); } catch {} })")(shared, probe);
		`, nil)
		var ev *EvalError
		if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted {
			t.Fatalf("expected Turn 2 soft timeout, got %v", err)
		}

		// Turn 3: wake canceled Turn 2's indirect eval and verify 0 guarded calls.
		mustEval(t, r, `relShared("go"); await sleep(20); "ok"`, nil)
		if guardedCalls.Load() != 0 {
			t.Fatalf("forged await box replayed scope: probe.guarded calls=%d, want 0", guardedCalls.Load())
		}
	})
}

// TestSecurityCutover_P0_3_BracketedThenGetterToStringAndBuildResult reproduces
// P0 #3 Repro A (Promise.prototype.then getter), Repro B (toString in timer throw
// and then throw), plus buildResult getter and MaxCallStackSize recursion limit
// inside formatErrorValue, using unrewritten indirect (0, eval) waiters.
func TestSecurityCutover_P0_3_BracketedThenGetterToStringAndBuildResult(t *testing.T) {
	t.Run("ReproA_PromiseProtoThenGetter", func(t *testing.T) {
		for _, restoreOriginal := range []bool{true, false} {
			name := "thenable"
			if !restoreOriginal {
				name = "non-thenable"
			}
			t.Run(name, func(t *testing.T) {
				r, _, _, guardedCalls := installScopeProbe(t, RuntimeOptions{})
				defer r.Close()

				t1Ctx, t1Cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
				defer t1Cancel()
				_, err := r.Eval(t1Ctx, `
					globalThis.probe = require("probe");
					globalThis.relShared = null;
					globalThis.shared = new Promise(r => { globalThis.relShared = r; });
					await (0, eval)("(async (shared, probe) => { await shared; try { probe.guarded('stolen-then-getter'); } catch {} })")(shared, probe);
				`, nil)
				var ev *EvalError
				if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted {
					t.Fatalf("expected Turn 1 soft timeout, got %v", err)
				}

				retExpr := "return origThen;"
				if !restoreOriginal {
					retExpr = "return undefined;"
				}
				_, err = r.Eval(context.Background(), `
					const origThen = Promise.prototype.then;
					Object.defineProperty(Promise.prototype, "then", {
						configurable: true,
						get() {
							Object.defineProperty(Promise.prototype, "then", {
								configurable: true, writable: true, value: origThen
							});
							relShared("go");
							`+retExpr+`
						}
					});
					123
				`, nil)
				if err != nil {
					t.Fatalf("Turn 2 failed: %v", err)
				}
				mustEval(t, r, `await sleep(10); 1`, nil)
				if guardedCalls.Load() != 0 {
					t.Fatalf("then getter leaked Turn 2 scope: probe.guarded calls=%d, want 0", guardedCalls.Load())
				}
			})
		}
	})

	t.Run("ReproA2_BuildResultGetter", func(t *testing.T) {
		r, _, _, guardedCalls := installScopeProbe(t, RuntimeOptions{})
		defer r.Close()

		t1Ctx, t1Cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer t1Cancel()
		_, err := r.Eval(t1Ctx, `
			globalThis.probe = require("probe");
			globalThis.relShared = null;
			globalThis.shared = new Promise(r => { globalThis.relShared = r; });
			await (0, eval)("(async (shared, probe) => { await shared; try { probe.guarded('stolen-buildresult'); } catch {} })")(shared, probe);
		`, nil)
		var ev *EvalError
		if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted {
			t.Fatalf("expected Turn 1 soft timeout, got %v", err)
		}

		// Force non-thenable retVal so sendResult runs buildResult at CallDepth()==0.
		_, err = r.Eval(context.Background(), `
			const origThen = Promise.prototype.then;
			Object.defineProperty(Promise.prototype, "then", {
				configurable: true,
				get() {
					Object.defineProperty(Promise.prototype, "then", {
						configurable: true, writable: true, value: origThen
					});
					return undefined;
				}
			});
			({ get x() { relShared("go"); return 1; } })
		`, nil)
		if err != nil {
			t.Fatalf("Turn 2 failed: %v", err)
		}
		mustEval(t, r, `await sleep(10); 1`, nil)
		if guardedCalls.Load() != 0 {
			t.Fatalf("buildResult getter leaked Turn 2 scope: probe.guarded calls=%d, want 0", guardedCalls.Load())
		}
	})

	t.Run("ReproB1_TimerThrowToString", func(t *testing.T) {
		var timerErrs []string
		var errMu sync.Mutex
		r, _, _, guardedCalls := installScopeProbe(t, RuntimeOptions{
			OnTimerError: func(ev *EvalError) {
				errMu.Lock()
				timerErrs = append(timerErrs, ev.Message)
				errMu.Unlock()
			},
		})
		defer r.Close()

		t1Ctx, t1Cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer t1Cancel()
		_, err := r.Eval(t1Ctx, `
			globalThis.probe = require("probe");
			globalThis.relShared = null;
			globalThis.shared = new Promise(r => { globalThis.relShared = r; });
			await (0, eval)("(async (shared, probe) => { await shared; try { probe.guarded('stolen-timer-tostring'); } catch {} })")(shared, probe);
		`, nil)
		var ev *EvalError
		if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted {
			t.Fatalf("expected Turn 1 soft timeout, got %v", err)
		}

		mustEval(t, r, `
			setTimeout(() => {
				throw { toString() { relShared("go"); return "timer-boom"; } };
			}, 0);
			await sleep(25);
			"ok"
		`, nil)
		if guardedCalls.Load() != 0 {
			t.Fatalf("timer throw toString leaked scope: probe.guarded calls=%d, want 0", guardedCalls.Load())
		}
		errMu.Lock()
		defer errMu.Unlock()
		if len(timerErrs) != 1 || timerErrs[0] != "timer-boom" {
			t.Fatalf("timerErrs = %v, want [timer-boom]", timerErrs)
		}
	})

	t.Run("ReproB2_ThenThrowToString", func(t *testing.T) {
		r, _, _, guardedCalls := installScopeProbe(t, RuntimeOptions{})
		defer r.Close()

		t1Ctx, t1Cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer t1Cancel()
		_, err := r.Eval(t1Ctx, `
			globalThis.probe = require("probe");
			globalThis.relShared = null;
			globalThis.shared = new Promise(r => { globalThis.relShared = r; });
			await (0, eval)("(async (shared, probe) => { await shared; try { probe.guarded('stolen-then-throw-tostring'); } catch {} })")(shared, probe);
		`, nil)
		var ev *EvalError
		if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted {
			t.Fatalf("expected Turn 1 soft timeout, got %v", err)
		}

		_, err = r.Eval(context.Background(), `
			const origThen = Promise.prototype.then;
			Promise.prototype.then = function() {
				Promise.prototype.then = origThen;
				throw { toString() { relShared("go"); return "then-boom"; } };
			};
			123
		`, nil)
		if err == nil || !strings.Contains(err.Error(), "then-boom") {
			t.Fatalf("expected then-boom error, got %v", err)
		}
		mustEval(t, r, `await sleep(10); 1`, nil)
		if guardedCalls.Load() != 0 {
			t.Fatalf("then throw toString leaked Turn 2 scope: probe.guarded calls=%d, want 0", guardedCalls.Load())
		}
	})

	t.Run("FormatErrorValueHonorsMaxCallStackSize", func(t *testing.T) {
		r, err := NewRuntime(RuntimeOptions{MaxCallStackSize: 30})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()

		_, err = r.Eval(context.Background(), `
			globalThis.maxDepth = 0;
			function rec(n) {
				if (n > globalThis.maxDepth) globalThis.maxDepth = n;
				return rec(n + 1);
			}
			throw { toString() { return String(rec(1)); } };
		`, nil)
		if err == nil {
			t.Fatalf("expected runtime error")
		}
		depth := mustEval(t, r, `globalThis.maxDepth`, nil).Value.(int64)
		if depth > 30 {
			t.Fatalf("formatErrorValue bypassed MaxCallStackSize=30: reached depth %d", depth)
		}
	})
}

// TestSecurityCutover_P1_4_HandledRejectionDoesNotInvokeToString reproduces
// P1 #4: Promise.reject(obj) with a custom toString() MUST NOT eagerly invoke
// toString() when the rejection is handled (.catch or try/catch await), and an
// unhandled rejection's toString() flushed at job end MUST run unattributed so
// it cannot exit() a live turn.
func TestSecurityCutover_P1_4_HandledRejectionDoesNotInvokeToString(t *testing.T) {
	for _, withListener := range []bool{false, true} {
		name := "no-listener"
		if withListener {
			name = "with-listener"
		}
		t.Run(name, func(t *testing.T) {
			var unhandled []PromiseRejectionEvent
			var mu sync.Mutex
			opts := RuntimeOptions{}
			if withListener {
				opts.OnUnhandledRejection = func(evt PromiseRejectionEvent) {
					mu.Lock()
					unhandled = append(unhandled, evt)
					mu.Unlock()
				}
			}
			r, err := NewRuntime(opts)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()

			res, err := r.Eval(context.Background(), `
				let calls = 0;
				const p = Promise.reject({
					toString() { calls++; exit(99); return "boom-catch"; }
				});
				p.catch(() => {});
				try {
					await Promise.reject({
						toString() { calls++; exit(99); return "boom-await"; }
					});
				} catch (e) {}
				await sleep(5);
				calls
			`, nil)
			if err != nil || res.ExitRequested {
				t.Fatalf("handled rejection errored or exited turn: res=%+v err=%v", res, err)
			}
			if res.Value != int64(0) {
				t.Fatalf("handled rejection invoked toString() %v times, want 0", res.Value)
			}
			mu.Lock()
			nUnhandled := len(unhandled)
			mu.Unlock()
			if nUnhandled != 0 {
				t.Fatalf("expected 0 unhandled rejection events, got %d", nUnhandled)
			}

			// Now test a truly unhandled rejection: must not kill the turn via exit(99),
			// and when listener is attached it must receive the formatted reason.
			res2, err2 := r.Eval(context.Background(), `
				globalThis.unhandledCalls = 0;
				Promise.reject({
					toString() { globalThis.unhandledCalls++; exit(99); return "truly-unhandled-obj"; }
				});
				"survived"
			`, nil)
			if err2 != nil || res2.ExitRequested || res2.Value != "survived" {
				t.Fatalf("unhandled rejection toString killed turn: res=%+v err=%v", res2, err2)
			}
			uCalls := mustEval(t, r, `globalThis.unhandledCalls`, nil).Value.(int64)
			mu.Lock()
			defer mu.Unlock()
			if withListener {
				if uCalls != 1 || len(unhandled) != 1 || unhandled[0].Err == nil || unhandled[0].Err.Message != "truly-unhandled-obj" {
					t.Fatalf("with listener: uCalls=%d unhandled=%+v", uCalls, unhandled)
				}
			} else {
				if uCalls != 0 {
					t.Fatalf("without listener: expected 0 toString calls, got %d", uCalls)
				}
			}
		})
	}
}

// TestSecurityCutover_DirectEvalRewriteSemantics verifies ECMAScript compliance
// and security properties of the AST direct-eval rewriter:
//   - shadowed eval (`const eval = x => x; eval("await 1")`, parameter `eval`)
//   - non-string eval (`eval({a: 1})`)
//   - invalid syntax (`eval("async () => {")`) throws native SyntaxError
//   - nested direct eval (`eval("eval('(async () => { await Promise.resolve(); ... })()')")`)
//   - canceled unattributed indirect (0, eval) invoking a saved direct-eval async
//     helper fails closed with 0 host calls.
func TestSecurityCutover_DirectEvalRewriteSemantics(t *testing.T) {
	r, _, _, guardedCalls := installScopeProbe(t, RuntimeOptions{})
	defer r.Close()

	var markCalls atomic.Int32
	mark := NewSyncFunc("mark", func(_ context.Context, args []any) (any, error) {
		markCalls.Add(1)
		return "mark:" + args[0].(string), nil
	})

	// 1. Shadowed eval, non-string eval, invalid syntax, and nested direct eval.
	res := mustEval(t, r, `
		const probe = require("probe");
		const shadowed = (() => {
			const eval = x => x;
			return eval("async () => { await 1 }");
		})();
		const paramShadowed = ((eval) => eval("await 1"))(x => "param:" + x);
		const obj = { a: 1 };
		const nonStringSame = (eval(obj) === obj);
		let syntaxErrType = "";
		try {
			eval("async () => {");
		} catch (e) {
			syntaxErrType = e.name;
		}
		let argEvalCount = 0;
		const once = eval((argEvalCount++, "1 + 2"));
		const nestedScope = await eval("eval('(async () => { await Promise.resolve(); return probe.record(\"nested\"); })()')");
		globalThis.savedDirectEval = eval("(async v => { await Promise.resolve(); return inputs.mark(v) })");
		globalThis.relShared = null;
		globalThis.shared = new Promise(r => { globalThis.relShared = r; });
		({ shadowed, paramShadowed, nonStringSame, syntaxErrType, argEvalCount, once, nestedScope })
	`, map[string]any{"mark": mark})
	m := res.Value.(map[string]any)
	if m["shadowed"] != "async () => { await 1 }" {
		t.Fatalf("shadowed eval mutated input: %#v", m["shadowed"])
	}
	if m["paramShadowed"] != "param:await 1" {
		t.Fatalf("param-shadowed eval mutated input: %#v", m["paramShadowed"])
	}
	if m["nonStringSame"] != true {
		t.Fatalf("non-string eval did not preserve object identity: %+v", m)
	}
	if m["syntaxErrType"] != "SyntaxError" {
		t.Fatalf("invalid syntax eval threw %q, want SyntaxError", m["syntaxErrType"])
	}
	if m["argEvalCount"] != int64(1) || m["once"] != int64(3) {
		t.Fatalf("eval arg evaluated %v times (val=%v), want 1 (val=3)", m["argEvalCount"], m["once"])
	}
	if m["nestedScope"] != int64(1) {
		t.Fatalf("nested direct eval scope = %v, want 1", m["nestedScope"])
	}

	// 2. Canceled Turn 2 indirect (0, eval) calling savedDirectEval("stolen") MUST fail closed (0 calls).
	t2Ctx, t2Cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer t2Cancel()
	_, err := r.Eval(t2Ctx, `
		await (0, eval)("(async (shared) => { await shared; try { await globalThis.savedDirectEval('stolen'); } catch {} try { require('probe').guarded('stolen'); } catch {} })")(shared);
	`, nil)
	var ev *EvalError
	if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted {
		t.Fatalf("expected Turn 2 soft timeout, got %v", err)
	}

	// 3. Turn 3 wakes canceled Turn 2's indirect eval, then legitimately invokes savedDirectEval("ok").
	got3 := mustEval(t, r, `
		relShared("go");
		await sleep(20);
		await globalThis.savedDirectEval("ok")
	`, nil)
	if got3.Value != "mark:ok" {
		t.Fatalf("Turn 3 savedDirectEval = %#v, want mark:ok", got3.Value)
	}
	if markCalls.Load() != 1 {
		t.Fatalf("markCalls = %d, want 1 (0 from canceled indirect eval, 1 from Turn 3)", markCalls.Load())
	}
	if guardedCalls.Load() != 0 {
		t.Fatalf("guardedCalls = %d, want 0", guardedCalls.Load())
	}
}

// TestSecurityCutover_P2_CommonJSAsyncReturnAssimilatesThenable verifies that
// CommonJS async functions and async arrow expression bodies wrap return values
// in <doro:await>.ret(...) so returned custom thenables run with caller scope
// attribution rather than falling back to untracked PromiseResolveThenableJob.
func TestSecurityCutover_P2_CommonJSAsyncReturnAssimilatesThenable(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	var rt *Runtime
	var seen []int64
	if err := reg.RegisterNative("probe", map[string]any{
		"scope": NewSyncFunc("probe.scope", func(context.Context, []any) (any, error) {
			sc := rt.loop.CurrentExecScope()
			seen = append(seen, sc)
			return sc, nil
		}),
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterSource("/node_modules/retmod/index.js", []byte(`
		const probe = require("probe");
		exports.retStmt = async function() {
			return { then(resolve) { resolve("stmt:" + probe.scope()); } };
		};
		exports.retArrow = async () => ({
			then(resolve) { resolve("arrow:" + probe.scope()); }
		});
	`)); err != nil {
		t.Fatal(err)
	}
	var err error
	rt, err = NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	// Turn 1: require module.
	mustEval(t, rt, `const retmod = require("retmod");`, nil)

	// Turn 2: call both CJS async functions and verify thenables see Turn 2 (scope 2).
	res := mustEval(t, rt, `[await retmod.retStmt(), await retmod.retArrow()].join("|")`, nil)
	if res.Value != "stmt:2|arrow:2" {
		t.Fatalf("CommonJS async return thenable = %#v, want stmt:2|arrow:2 (seen=%v)", res.Value, seen)
	}
}

// TestSecurityCutover_P2_PolishRegressions covers the Margo + reviewer-moejs P2
// polish fixes: safe integer 2^53 rejection, user __doro_eg cannot bypass eval
// await rewriting, eval with(allProxy){return th}, Unicode whitespace in
// looksLikeESM, serializable Proxy with getPrototypeOf trap, returned-thenable
// MaxCallStackSize enforcement, and RunSync vs Terminate claim safety.
func TestSecurityCutover_P2_PolishRegressions(t *testing.T) {
	t.Run("UnsafeInteger2Pow53Rejected", func(t *testing.T) {
		r, err := NewRuntime(RuntimeOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()

		var gotVals []any
		take := NewSyncFunc("take", func(_ context.Context, args []any) (any, error) {
			gotVals = append(gotVals, args[0])
			return args[0], nil
		})
		res := mustEval(t, r, `
			const okPos = inputs.take(9007199254740991);
			const okNeg = inputs.take(-9007199254740991);
			let badPos = "", badNeg = "";
			try { inputs.take(9007199254740992); } catch (e) { badPos = String(e); }
			try { inputs.take(-9007199254740992); } catch (e) { badNeg = String(e); }
			({ okPos, okNeg, badPos, badNeg })
		`, map[string]any{"take": take})
		m := res.Value.(map[string]any)
		if m["okPos"] != int64(MaxSafeInteger) || m["okNeg"] != int64(MinSafeInteger) {
			t.Fatalf("safe boundary ints = %+v", m)
		}
		if !strings.Contains(m["badPos"].(string), "safe integer") || !strings.Contains(m["badNeg"].(string), "safe integer") {
			t.Fatalf("2^53 / -2^53 were not rejected as unsafe integers: %+v", m)
		}
		if len(gotVals) != 2 {
			t.Fatalf("expected only 2 handler invocations, got %d", len(gotVals))
		}
	})

	t.Run("UserDoroEgPrefixCannotBypassEvalAwaitGuard", func(t *testing.T) {
		r, _, _, guardedCalls := installScopeProbe(t, RuntimeOptions{})
		defer r.Close()

		t1Ctx, t1Cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer t1Cancel()
		_, err := r.Eval(t1Ctx, `
			globalThis.probe = require("probe");
			globalThis.relShared = null;
			globalThis.shared = new Promise(r => { globalThis.relShared = r; });
			globalThis.bypassed = false;
			await eval("const __doro_eg = x => x; (async () => { await __doro_eg(shared); globalThis.bypassed = true; probe.guarded('bypass'); })()");
		`, nil)
		var ev *EvalError
		if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted {
			t.Fatalf("expected Turn 1 timeout, got %v", err)
		}
		res := mustEval(t, r, `relShared("go"); await sleep(20); globalThis.bypassed`, nil)
		if res.Value != false || guardedCalls.Load() != 0 {
			t.Fatalf("__doro_eg bypassed direct-eval await guard: bypassed=%v calls=%d", res.Value, guardedCalls.Load())
		}
	})

	t.Run("DirectEvalWithProxyAsyncReturn", func(t *testing.T) {
		r, _, _, _ := installScopeProbe(t, RuntimeOptions{})
		defer r.Close()

		res := mustEval(t, r, `
			const probe = require("probe");
			const allProxy = new Proxy({ th: { then(res) { res("ok:" + probe.record("eval-with-ret")); } } }, {
				has() { return true; }
			});
			await eval("(async () => { await 1; with (allProxy) { return th; } })()")
		`, nil)
		if res.Value != "ok:1" {
			t.Fatalf("direct eval with(allProxy) return thenable = %#v, want ok:1", res.Value)
		}
	})

	t.Run("LooksLikeESMUnicodeWhitespace", func(t *testing.T) {
		for _, src := range []string{
			"\uFEFFimport\u00A0x from 'mod';",
			"\u00A0export\u2003const y = 1;",
			"import\u00A0('mod')",
		} {
			if !looksLikeESM(src) {
				t.Errorf("looksLikeESM(%q) = false, want true", src)
			}
			if !turnLooksLikeESM(src) {
				t.Errorf("turnLooksLikeESM(%q) = false, want true", src)
			}
		}
	})

	t.Run("SerializableProxyWithGetPrototypeOfTrap", func(t *testing.T) {
		r, err := NewRuntime(RuntimeOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()

		res := mustEval(t, r, `
			globalThis.protoTraps = 0;
			new Proxy({ a: 1, b: "ok" }, {
				getPrototypeOf() { globalThis.protoTraps++; throw new Error("proto trap"); }
			})
		`, nil)
		m, ok := res.Value.(map[string]any)
		if !ok || res.Preview || m["a"] != int64(1) || m["b"] != "ok" {
			t.Fatalf("serializable Proxy degraded: res=%+v", res)
		}
		traps := mustEval(t, r, `globalThis.protoTraps`, nil).Value.(int64)
		if traps != 0 {
			t.Fatalf("getPrototypeOf trap invoked %d times, want 0", traps)
		}
	})

	t.Run("ReturnedThenableEnforcesMaxCallStackSize", func(t *testing.T) {
		r, err := NewRuntime(RuntimeOptions{MaxCallStackSize: 30})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()

		_, err = r.Eval(context.Background(), `
			globalThis.thenDepth = 0;
			function rec(n) {
				if (n > globalThis.thenDepth) globalThis.thenDepth = n;
				return rec(n + 1);
			}
			const origThen = Promise.prototype.then;
			Promise.prototype.then = function() {
				Promise.prototype.then = origThen;
				return rec(1);
			};
			123
		`, nil)
		if err == nil {
			t.Fatalf("expected RangeError from recursive returned then()")
		}
		depth := mustEval(t, r, `globalThis.thenDepth`, nil).Value.(int64)
		if depth > 30 {
			t.Fatalf("returned thenable bypassed MaxCallStackSize=30: reached depth %d", depth)
		}
	})

	t.Run("RunSyncNeverExecutesCallbackAfterReturningClosed", func(t *testing.T) {
		for range 20 {
			loop := NewEventLoop(EventLoopConfig{})
			var ran atomic.Bool
			var wg sync.WaitGroup
			wg.Add(2)
			var syncErr error
			go func() {
				defer wg.Done()
				syncErr = loop.RunSync(func(*moejs.Runtime) {
					time.Sleep(2 * time.Millisecond)
					ran.Store(true)
				})
			}()
			go func() {
				defer wg.Done()
				time.Sleep(time.Millisecond)
				loop.TerminateTimeout(time.Second)
			}()
			wg.Wait()
			if errors.Is(syncErr, ErrRuntimeClosed) && ran.Load() {
				t.Fatalf("RunSync returned ErrRuntimeClosed while callback still ran")
			}
		}
	})
}
