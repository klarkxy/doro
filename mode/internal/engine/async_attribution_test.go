package engine

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoeForge/moejs"
	"github.com/klarkxy/doro/mode/internal/modules"
)

type scopeTraceEntry struct {
	tag   string
	scope int64
	hasHL bool
	bg    bool
}

// installScopeProbe installs a native module "probe" with sync helpers:
//   - probe.record(tag): records current (execScope.id, execScope.hosts != nil, IsBackgroundExecution())
//   - probe.guarded(tag): rejects before running business logic when execScope is unattributed (id==0 && hosts==nil)
func installScopeProbe(t *testing.T, opts RuntimeOptions) (*Runtime, *[]scopeTraceEntry, *sync.Mutex, *atomic.Int32) {
	t.Helper()
	var mu sync.Mutex
	var trace []scopeTraceEntry
	var guardedCalls atomic.Int32
	var rt *Runtime

	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("probe", map[string]any{
		"record": NewSyncFunc("probe.record", func(_ context.Context, args []any) (any, error) {
			tag := ""
			if len(args) > 0 {
				tag = fmt.Sprint(args[0])
			}
			sc := rt.loop.CurrentExecScope()
			hasHL := rt.loop.execScope.hosts != nil
			bg := rt.loop.IsBackgroundExecution()
			mu.Lock()
			trace = append(trace, scopeTraceEntry{tag: tag, scope: sc, hasHL: hasHL, bg: bg})
			mu.Unlock()
			return sc, nil
		}),
		"guarded": NewSyncFunc("probe.guarded", func(_ context.Context, args []any) (any, error) {
			if rt.loop.execScope.id == 0 && rt.loop.execScope.hosts == nil {
				return nil, errors.New("unattributed host call rejected")
			}
			guardedCalls.Add(1)
			return rt.loop.CurrentExecScope(), nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}
	opts.Modules = reg
	var err error
	rt, err = NewRuntime(opts)
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	return rt, &trace, &mu, &guardedCalls
}

// TestCrossTurnAttribution_SharedRecordABC verifies the exact #345 acceptance scenario:
//   - Controllable `shared` Promise + shared reusable JS function `record`
//   - Turn A (turn 1) registers `shared.then(record)`
//   - Turn B (turn 2) calls the exact same `record` after `await shared`
//   - Turn C (turn 3) settles `shared`
//     -> Asserts attribution order `AB` and restoration to `C` on exit!
func TestCrossTurnAttribution_SharedRecordABC(t *testing.T) {
	r, trace, mu, _ := installScopeProbe(t, RuntimeOptions{})
	defer r.Close()

	// Turn 1 (A): define shared controllable Promise, reusable record function, and register shared.then(record).
	mustEval(t, r, `
		const probe = require("probe");
		const labels = { 1: "A", 2: "B", 3: "C" };
		const order = [];
		function record() {
			const sc = probe.record("record");
			order.push(labels[sc] || ("?" + sc));
			return sc;
		}
		let release;
		const shared = new Promise(res => { release = res; });
		const subA = shared.then(record);
	`, nil)

	// Turn 2 (B): reuse the exact same `record` function after `await shared`.
	mustEval(t, r, `
		var taskB;
		taskB = (async () => {
			await shared;
			record();
		})();
	`, nil)

	// Turn 3 (C): settle `shared`, wait for A & B to complete, and confirm execution
	// scope immediately after release and after awaiting taskB returns to C.
	res := mustEval(t, r, `
		release("ok");
		const syncAfterRelease = probe.record("sync-after-release");
		await Promise.all([subA, taskB]);
		const afterAwaitC = probe.record("after-await-C");
		({
			ab: order.join(""),
			syncAfterRelease,
			afterAwaitC,
		})
	`, nil)

	m := res.Value.(map[string]any)
	if m["ab"] != "AB" {
		t.Fatalf("cross-turn attribution order = %q, want %q", m["ab"], "AB")
	}
	if m["syncAfterRelease"] != int64(3) {
		t.Fatalf("scope synchronously after release = %v, want 3 (Turn C)", m["syncAfterRelease"])
	}
	if m["afterAwaitC"] != int64(3) {
		t.Fatalf("scope after settling and exiting callbacks = %v, want 3 (Turn C)", m["afterAwaitC"])
	}

	mu.Lock()
	defer mu.Unlock()
	// Verify Turn A and Turn B ran as background (their turns completed) with non-nil host lifetimes,
	// while Turn C stayed foreground (scope 3).
	var recordScopes []int64
	for _, e := range *trace {
		if e.tag == "record" {
			if !e.hasHL || !e.bg {
				t.Errorf("unexpected trace entry for record: %+v", e)
			}
			recordScopes = append(recordScopes, e.scope)
		}
		if e.tag == "sync-after-release" || e.tag == "after-await-C" {
			if e.scope != 3 || !e.hasHL || e.bg {
				t.Errorf("Turn C entry lost foreground attribution: %+v", e)
			}
		}
	}
	if len(recordScopes) != 2 || recordScopes[0] != 1 || recordScopes[1] != 2 {
		t.Fatalf("recordScopes = %v, want [1 2]", recordScopes)
	}
}

// TestCrossTurnAttribution_SameFunctionMultipleRegistrationsAndActiveCall verifies
// that attribution is captured per registration (never bound onto the JS function
// object itself), so the same function can be registered multiple times across
// turns and also actively called in a later turn with the caller's scope.
func TestCrossTurnAttribution_SameFunctionMultipleRegistrationsAndActiveCall(t *testing.T) {
	r, _, _, _ := installScopeProbe(t, RuntimeOptions{})
	defer r.Close()

	// Turn 1: define reusable `fn` and register it twice on shared.
	mustEval(t, r, `
		const probe = require("probe");
		const log = [];
		function fn(tag) {
			const sc = probe.record(tag || "fn");
			log.push((tag || "fn") + ":" + sc);
			return sc;
		}
		let release;
		const shared = new Promise(res => { release = res; });
		const p1 = shared.then(() => fn("A1"));
		const p2 = shared.then(fn);
	`, nil)

	// Turn 2: register the EXACT same `fn` again via .then, .finally, and await.
	mustEval(t, r, `
		const p3 = shared.then(fn);
		const p4 = shared.finally(fn);
		var p5;
		p5 = (async () => { await shared; fn("B-await"); })();
	`, nil)

	// Turn 3: register `fn` once more, settle `shared`, and actively invoke `fn` directly.
	res := mustEval(t, r, `
		const p6 = shared.then(fn);
		const activeBefore = fn("C-before");
		release("val");
		const activeRightAfter = fn("C-sync");
		await Promise.all([p1, p2, p3, p4, p5, p6]);
		const activeFinal = fn("C-final");
		({ activeBefore, activeRightAfter, activeFinal, log })
	`, nil)

	m := res.Value.(map[string]any)
	if m["activeBefore"] != int64(3) || m["activeRightAfter"] != int64(3) || m["activeFinal"] != int64(3) {
		t.Fatalf("active invocations in Turn 3 got wrong scope: %+v", m)
	}

	// Turn 4: invoke the saved `fn` directly in a brand-new turn -> must attribute to Turn 4!
	res4 := mustEval(t, r, `fn("D-active")`, nil)
	if res4.Value != int64(4) {
		t.Fatalf("active invocation in Turn 4 = %v, want 4", res4.Value)
	}

	gotLog := m["log"].([]any)
	// Confirm each registration saw its OWN registering turn (1, 1, 2, 2, 3, and 2 for B-await).
	counts := map[string]int{}
	for _, entry := range gotLog {
		counts[entry.(string)]++
	}
	if counts["A1:1"] != 1 || counts["val:1"] != 1 || counts["val:2"] != 1 || counts["fn:2"] != 1 || counts["B-await:2"] != 1 || counts["val:3"] != 1 {
		t.Fatalf("unexpected per-registration scopes: log=%v counts=%v", gotLog, counts)
	}
}

// TestCrossTurnAttribution_NestedExceptionsRestoreCallerScope verifies that throwing
// inside .then/.catch/.finally, Derived Promise reactions, queueMicrotask, timers,
// or nested JS exceptions ALWAYS restores caller scope without leaking into peers.
func TestCrossTurnAttribution_NestedExceptionsRestoreCallerScope(t *testing.T) {
	var timerErrs []string
	var errMu sync.Mutex
	r, _, _, _ := installScopeProbe(t, RuntimeOptions{
		OnTimerError: func(ev *EvalError) {
			errMu.Lock()
			timerErrs = append(timerErrs, ev.Message)
			errMu.Unlock()
		},
	})
	defer r.Close()

	// Turn 1: register throwing .then -> .catch -> .finally, plus throwing Derived reaction and timer.
	mustEval(t, r, `
		const probe = require("probe");
		const events = [];
		let release, releaseDerived;
		const shared = new Promise(res => { release = res; });
		class Derived extends Promise {}
		const derived = new Derived(res => { releaseDerived = res; });

		const c1 = shared
			.then(() => {
				events.push("A-then:" + probe.record("A-then"));
				throw new Error("A-boom");
			})
			.catch(e => {
				events.push("A-catch:" + probe.record("A-catch") + ":" + e.message);
				throw new Error("A-rethrow");
			})
			.finally(() => {
				events.push("A-finally:" + probe.record("A-finally"));
			})
			.catch(e => {
				events.push("A-catch2:" + probe.record("A-catch2") + ":" + e.message);
			});

		const d1 = derived
			.then(() => {
				events.push("A-dthen:" + probe.record("A-dthen"));
				throw new Error("D-boom");
			})
			.catch(e => {
				events.push("A-dcatch:" + probe.record("A-dcatch") + ":" + e.message);
			});

		setTimeout(() => {
			events.push("A-timer:" + probe.record("A-timer"));
			throw new Error("timer-boom");
		}, 5);
	`, nil)

	// Turn 2: register peer reactions that run alongside Turn 1's throwing reactions.
	mustEval(t, r, `
		const c2 = shared.then(() => {
			events.push("B-then:" + probe.record("B-then"));
		});
		const d2 = derived.then(() => {
			events.push("B-dthen:" + probe.record("B-dthen"));
		});
	`, nil)

	// Turn 3: settle both promises, trigger a nested caught throw, wait for timers and chains.
	res := mustEval(t, r, `
		try {
			release("ok");
			releaseDerived("ok");
			throw new Error("sync-nested");
		} catch (e) {
			events.push("C-nested-catch:" + probe.record("C-nested-catch") + ":" + e.message);
		}
		await Promise.all([c1, c2, d1, d2, sleep(20)]);
		events.push("C-end:" + probe.record("C-end"));
		events
	`, nil)

	rawEvents := res.Value.([]any)
	joined := make([]string, len(rawEvents))
	for i, v := range rawEvents {
		joined[i] = v.(string)
	}
	got := strings.Join(joined, "|")
	for _, want := range []string{
		"C-nested-catch:3:sync-nested",
		"A-then:1",
		"B-then:2",
		"A-catch:1:A-boom",
		"A-finally:1",
		"A-catch2:1:A-rethrow",
		"A-dthen:1",
		"B-dthen:2",
		"A-dcatch:1:D-boom",
		"A-timer:1",
		"C-end:3",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in events: %s", want, got)
		}
	}

	errMu.Lock()
	defer errMu.Unlock()
	if len(timerErrs) != 1 || !strings.Contains(timerErrs[0], "timer-boom") {
		t.Fatalf("timerErrs = %v, want 1 timer-boom error", timerErrs)
	}
}

// TestCrossTurnAttribution_ThenCatchFinallyAndDerivedSubclasses tests Promise
// subclassing, finally returning a thenable, Promise.withResolvers, and combinators.
func TestCrossTurnAttribution_ThenCatchFinallyAndDerivedSubclasses(t *testing.T) {
	r, _, _, _ := installScopeProbe(t, RuntimeOptions{})
	defer r.Close()

	// Turn 1: Derived compatibility + finally returning a thenable + withResolvers.
	mustEval(t, r, `
		const probe = require("probe");
		class Derived extends Promise {}
		const thrown = {}, order = [];
		const handler = new Proxy(v => { order.push(v + ":" + probe.record("d-handler")); throw thrown }, {});
		const chain = Derived.resolve("first").then(handler)
			.catch(e => { order.push("caught:" + probe.record("d-catch")); return e === thrown })
			.finally(() => {
				order.push("finally:" + probe.record("d-finally"));
				return { then(res) { order.push("finally-thenable:" + probe.record("d-fin-then")); res(); } };
			});
		const wr = Promise.withResolvers();
		const wrP = wr.promise;
		const wrResolve = wr.resolve;
		const wrChain = wrP.then(v => v + ":" + probe.record("wr-then"));
	`, nil)

	// Turn 2: settle wrResolve with a thenable (must attribute to Turn 2, the settling turn,
	// while wrChain's .then handler attributes to Turn 1, the registering turn!).
	res := mustEval(t, r, `
		let thenableScope = -1;
		wrResolve({
			then(res) {
				thenableScope = probe.record("wr-resolve-thenable");
				res("resolved");
			}
		});
		let identity, wrVal;
		identity = await chain;
		wrVal = await wrChain;
		({
			isDerived: chain instanceof Derived,
			identity,
			order: order.join("|"),
			thenableScope,
			wrVal,
			endScope: probe.record("turn2-end"),
		})
	`, nil)

	m := res.Value.(map[string]any)
	if m["isDerived"] != true || m["identity"] != true {
		t.Fatalf("Derived chain mismatch: %+v", m)
	}
	wantOrder := "first:1|caught:1|finally:1|finally-thenable:1"
	if m["order"] != wantOrder {
		t.Fatalf("Derived order = %q, want %q", m["order"], wantOrder)
	}
	if m["thenableScope"] != int64(2) {
		t.Fatalf("withResolvers resolve(thenable) scope = %v, want 2", m["thenableScope"])
	}
	if m["wrVal"] != "resolved:1" {
		t.Fatalf("wrChain value = %q, want %q", m["wrVal"], "resolved:1")
	}
	if m["endScope"] != int64(2) {
		t.Fatalf("Turn 2 end scope = %v, want 2", m["endScope"])
	}
}

// TestCrossTurnAttribution_MultiLevelNestedThenables verifies 3-level nested
// thenable adoption preserves the registering turn's scope across every level
// for both ordinary Promises and Promise subclasses without borrowing the
// settling turn's foreground scope.
func TestCrossTurnAttribution_MultiLevelNestedThenables(t *testing.T) {
	for _, kind := range []string{"Promise", "class extends Promise {}"} {
		t.Run(kind, func(t *testing.T) {
			r, _, _, _ := installScopeProbe(t, RuntimeOptions{})
			defer r.Close()

			// Turn 1: register a 3-level nested thenable reaction.
			mustEval(t, r, `
				const probe = require("probe");
				let release;
				const src = new (`+kind+`)(res => { release = res; });
				const levels = [];
				const nested = src.then(() => ({
					then(r1) {
						levels.push("L1:" + probe.record("L1"));
						r1({
							then(r2) {
								levels.push("L2:" + probe.record("L2"));
								r2({
									then(r3) {
										levels.push("L3:" + probe.record("L3"));
										r3("done");
									}
								});
							}
						});
					}
				}));
			`, nil)

			// Turn 2: settle src and verify all 3 levels ran with Turn 1's scope,
			// while Turn 2's own execution stays on Turn 2.
			res := mustEval(t, r, `
				release("go");
				let val;
				val = await nested;
				({
					val,
					levels: levels.join("|"),
					turn2Scope: probe.record("T2"),
				})
			`, nil)

			m := res.Value.(map[string]any)
			if m["val"] != "done" {
				t.Fatalf("nested val = %v, want done", m["val"])
			}
			if m["levels"] != "L1:1|L2:1|L3:1" {
				t.Fatalf("3-level thenable scopes = %q, want %q", m["levels"], "L1:1|L2:1|L3:1")
			}
			if m["turn2Scope"] != int64(2) {
				t.Fatalf("Turn 2 scope = %v, want 2", m["turn2Scope"])
			}
		})
	}
}

// TestCrossTurnAttribution_AwaitValuesAndExceptions verifies single constructor/then
// lookup semantics, mutated Promise[Symbol.species], and exception propagation on await.
func TestCrossTurnAttribution_AwaitValuesAndExceptions(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	// 1. Fulfilled Promise with constructor getter, plain object with then getter, throwing constructor getter.
	got := mustEval(t, r, `
		const fail = {}, bad = Promise.resolve();
		Object.defineProperty(bad, "constructor", { get() { throw fail } });
		const f = function() { "use strict"; return this };
		let reads = 0;
		const ready = Promise.resolve(42);
		Object.defineProperty(ready, "constructor", { get() { reads++; return Promise } });
		const plain = { get then() { reads++; return undefined } };
		const values = [];
		values.push(await ready);
		values.push((await plain) === plain);
		values.push(reads);
		values.push(await 0);
		values.push(await false);
		values.push((await null) === null);
		values.push((await undefined) === undefined);
		values.push((await f)() === undefined);
		try { await bad } catch (e) { values.push(e === fail) }
		try { await Promise.reject(fail) } catch (e) { values.push(e === fail) }
		values.join("|")
	`, nil)
	if got.Value != "42|true|2|0|false|true|true|true|true|true" {
		t.Fatalf("await values/exceptions = %v, want 42|true|2|0|false|true|true|true|true|true", got.Value)
	}

	// 2. Pending Promise with non-configurable own constructor getter must read constructor at most once.
	got2 := mustEval(t, r, `
		const p = sleep(5);
		let pReads = 0;
		Object.defineProperty(p, "constructor", {
			get() {
				if (++pReads !== 1) throw Error("extra constructor read");
				return Promise;
			}
		});
		let v;
		v = await p;
		[v === undefined, pReads].join("|")
	`, nil)
	if got2.Value != "true|1" {
		t.Fatalf("pending constructor getter = %v, want true|1", got2.Value)
	}

	// 3. Mutated Promise[Symbol.species] must not break awaiting subclass or plain pending promise
	// (suspend once first so the outer turn promise attaches its completion handler before species mutation).
	got3 := mustEval(t, r, `
		await sleep(1);
		class Sub extends Promise { then(resolve) { resolve("sub-ok") } }
		const x = Sub.resolve(1);
		const p = sleep(1);
		const origDesc = Object.getOwnPropertyDescriptor(Promise, Symbol.species);
		try {
			Object.defineProperty(Promise, Symbol.species, { get() { throw Error("extra species") } });
			let a, b;
			a = await x;
			b = await p;
			return a + "|" + (b === undefined);
		} finally {
			Object.defineProperty(Promise, Symbol.species, origDesc);
		}
	`, nil)
	if got3.Value != "sub-ok|true" {
		t.Fatalf("mutated species await = %v, want sub-ok|true", got3.Value)
	}
}

// installRawScopeRecorder installs a bare VM native helper `globalThis.__recordScope`
// (bypassing HostFunc admission checks) so unattributed dynamic eval/Function tests
// can inspect raw EventLoop execScope even when HostFunc rejects unattributed calls.
func installRawScopeRecorder(t *testing.T, rt *Runtime, trace *[]scopeTraceEntry, mu *sync.Mutex) {
	t.Helper()
	if err := rt.loop.RunSync(func(vm *moejs.Runtime) {
		rlm := vm.Realm()
		fn := makeHostFunc(rlm, "__recordScope", 1, func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
			tag := ""
			if len(args) > 0 && !args[0].IsUndefined() {
				tag = safeValueString(args[0])
			}
			sc := rt.loop.CurrentExecScope()
			hasHL := rt.loop.execScope.hosts != nil
			bg := rt.loop.IsBackgroundExecution()
			mu.Lock()
			*trace = append(*trace, scopeTraceEntry{tag: tag, scope: sc, hasHL: hasHL, bg: bg})
			mu.Unlock()
			return moejs.Int(sc), nil
		})
		_ = defineGlobalProp(rlm, "__recordScope", objVal(fn))
	}); err != nil {
		t.Fatalf("installRawScopeRecorder: %v", err)
	}
}

// TestCrossTurnAttribution_DynamicEvalUnattributedIsolation verifies both halves
// of the dynamic eval security invariant:
//   - Direct `eval(...)` is AST-rewritten at the call site to capture its own
//     registering turn (Turn 1, NEVER borrowing Turn 2!).
//   - Untracked native `await` continuations inside indirect `(0, eval)` and
//     `new Function` MUST run unattributed (id==0, hosts==nil) and NEVER borrow
//     the settling turn's authorization.
func TestCrossTurnAttribution_DynamicEvalUnattributedIsolation(t *testing.T) {
	r, trace, mu, guardedCalls := installScopeProbe(t, RuntimeOptions{})
	defer r.Close()
	installRawScopeRecorder(t, r, trace, mu)

	// Turn 1: create indirect (0, eval) and new Function untracked native awaits
	// alongside rewritten direct eval awaits and explicit .then inside eval.
	mustEval(t, r, `
		const probe = require("probe");
		let releaseShared, triggerCustom;
		const shared = new Promise(res => { releaseShared = res; });
		const customThenable = { then(res) { triggerCustom = res; } };
		const sleepP = sleep(10);
		const evalResults = {};

		// Untracked native await on shared Promise inside indirect (0, eval).
		const evalShared = (0, eval)("(async (p, probe, evalResults) => { await p; evalResults.sharedScope = __recordScope('eval-shared'); try { probe.guarded('eval-shared'); evalResults.sharedGuarded = 'allowed'; } catch (e) { evalResults.sharedGuarded = 'rejected'; } })")(shared, probe, evalResults);

		// Adversarial untracked native await on custom thenable inside indirect (0, eval).
		const evalCustom = (0, eval)("(async (t, probe, evalResults) => { await t; evalResults.customScope = __recordScope('eval-custom'); try { probe.guarded('eval-custom'); evalResults.customGuarded = 'allowed'; } catch (e) { evalResults.customGuarded = 'rejected'; } })")(customThenable, probe, evalResults);

		// Dynamic Function constructor untracked native await on shared Promise.
		const dynFn = new Function("p", "probe", "evalResults", "return (async () => { await p; evalResults.fnScope = __recordScope('fn-shared'); try { probe.guarded('fn-shared'); evalResults.fnGuarded = 'allowed'; } catch (e) { evalResults.fnGuarded = 'rejected'; } })()");
		const evalDynFn = dynFn(shared, probe, evalResults);

		// Untracked native await on sleep inside indirect (0, eval).
		const evalSleep = (0, eval)("(async (p, probe, evalResults) => { await p; evalResults.sleepScope = __recordScope('eval-sleep'); try { probe.guarded('eval-sleep'); evalResults.sleepGuarded = 'allowed'; } catch (e) { evalResults.sleepGuarded = 'rejected'; } })")(sleepP, probe, evalResults);

		// Direct eval await is AST-rewritten -> captures registering Turn 1 (never Turn 2)!
		const evalDirect = eval("(async () => { await shared; evalResults.directScope = __recordScope('eval-direct'); evalResults.directGuarded = probe.guarded('eval-direct'); })()");

		// Explicit .then inside dynamic eval goes through wrapped Promise.prototype.then -> Turn 1!
		const evalExplicitThen = eval("shared.then(() => { evalResults.thenScope = __recordScope('eval-then'); evalResults.thenGuarded = probe.guarded('eval-then'); })");
	`, nil)

	// Turn 2: settle shared & customThenable (also running a local `await 0` to verify
	// no scope bleeds across awaits), then await completion and check Turn 2's own scope.
	res := mustEval(t, r, `
		(async () => { await 0; })();
		releaseShared("ok");
		triggerCustom("pwn");
		await Promise.all([evalShared, evalCustom, evalDynFn, evalSleep, evalDirect, evalExplicitThen]);
		const turn2Guarded = probe.guarded("turn2-self");
		({
			sharedScope: evalResults.sharedScope,
			sharedGuarded: evalResults.sharedGuarded,
			customScope: evalResults.customScope,
			customGuarded: evalResults.customGuarded,
			fnScope: evalResults.fnScope,
			fnGuarded: evalResults.fnGuarded,
			sleepScope: evalResults.sleepScope,
			sleepGuarded: evalResults.sleepGuarded,
			directScope: evalResults.directScope,
			directGuarded: evalResults.directGuarded,
			thenScope: evalResults.thenScope,
			thenGuarded: evalResults.thenGuarded,
			turn2Guarded,
		})
	`, nil)

	m := res.Value.(map[string]any)
	// Untracked native awaits inside indirect (0, eval) / Function MUST be unattributed (scope 0) and rejected!
	if m["sharedScope"] != int64(0) || m["sharedGuarded"] != "rejected" {
		t.Fatalf("indirect eval native await on shared borrowed scope: %+v", m)
	}
	if m["customScope"] != int64(0) || m["customGuarded"] != "rejected" {
		t.Fatalf("indirect eval native await on custom thenable borrowed scope: %+v", m)
	}
	if m["fnScope"] != int64(0) || m["fnGuarded"] != "rejected" {
		t.Fatalf("new Function native await on shared borrowed scope: %+v", m)
	}
	if m["sleepScope"] != int64(0) || m["sleepGuarded"] != "rejected" {
		t.Fatalf("indirect eval native await on sleep borrowed scope: %+v", m)
	}
	// Direct eval and explicit .then capture registering Turn 1 (never Turn 2), and Turn 2 keeps Turn 2!
	if m["directScope"] != int64(1) || m["directGuarded"] != int64(1) {
		t.Fatalf("direct eval await should attribute to Turn 1: %+v", m)
	}
	if m["thenScope"] != int64(1) || m["thenGuarded"] != int64(1) {
		t.Fatalf("eval explicit .then should attribute to Turn 1: %+v", m)
	}
	if m["turn2Guarded"] != int64(2) {
		t.Fatalf("Turn 2 own call should attribute to Turn 2: %+v", m)
	}
	// Guarded host handler ran ONLY for eval-direct (Turn 1), eval-then (Turn 1), and turn2-self (Turn 2)!
	if got := guardedCalls.Load(); got != 3 {
		t.Fatalf("guardedCalls = %d, want 3 (0 for unattributed indirect eval / Function awaits)", got)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, e := range *trace {
		if (strings.HasPrefix(e.tag, "eval-") && e.tag != "eval-then" && e.tag != "eval-direct") || e.tag == "fn-shared" {
			if e.scope != 0 || e.hasHL || !e.bg {
				t.Errorf("untracked eval/Function trace leaked scope/hosts: %+v", e)
			}
		}
	}
}

// TestCrossTurnAttribution_QueueMicrotaskAndTimers verifies queueMicrotask,
// setTimeout, setInterval, setImmediate, and sleep attribution across turns
// and checks that activity counts return cleanly to zero.
func TestCrossTurnAttribution_QueueMicrotaskAndTimers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, _, _, _ := installScopeProbe(t, RuntimeOptions{})
		defer r.Close()

		// Turn 1 registers queueMicrotask, setImmediate, setTimeout, setInterval, and sleep.
		mustEval(t, r, `
			const probe = require("probe");
			const seen = [];
			queueMicrotask(() => { seen.push("qm1:" + probe.record("qm1")); });
			setImmediate(() => { seen.push("imm1:" + probe.record("imm1")); });
			setTimeout(() => { seen.push("to1:" + probe.record("to1")); }, 15);
			let ivCount = 0;
			const iv = setInterval(() => {
				ivCount++;
				seen.push("iv1-" + ivCount + ":" + probe.record("iv1"));
				if (ivCount >= 2) clearInterval(iv);
			}, 10);
			const s1 = sleep(20).then(() => { seen.push("sl1:" + probe.record("sl1")); });
		`, nil)

		// Turn 2 registers its own timers and microtask while Turn 1's timers are still active.
		mustEval(t, r, `
			queueMicrotask(() => { seen.push("qm2:" + probe.record("qm2")); });
			setImmediate(() => { seen.push("imm2:" + probe.record("imm2")); });
			setTimeout(() => { seen.push("to2:" + probe.record("to2")); }, 5);
		`, nil)

		// Background activity should currently report running timers.
		if act := r.Activity(); act.State != "running" || act.Timers == 0 {
			t.Fatalf("expected running background timers, got %+v", act)
		}

		// Advance virtual clock until all timers complete.
		time.Sleep(50 * time.Millisecond)
		synctest.Wait()

		// Wait for s1 and verify all attributions and zero activity.
		res := mustEval(t, r, `await s1; seen`, nil)
		items := res.Value.([]any)
		joined := make([]string, len(items))
		for i, v := range items {
			joined[i] = v.(string)
		}
		got := strings.Join(joined, "|")
		for _, want := range []string{
			"qm1:1", "imm1:1", "to1:1", "iv1-1:1", "iv1-2:1", "sl1:1",
			"qm2:2", "imm2:2", "to2:2",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("missing %q in timer/microtask trace: %s", want, got)
			}
		}

		if n := r.loop.ActiveTimers(); n != 0 {
			t.Fatalf("ActiveTimers() = %d, want 0", n)
		}
		if act := r.Activity(); act.State != "idle" || act.Timers != 0 || act.PendingCalls != 0 {
			t.Fatalf("expected idle activity after timers complete, got %+v", act)
		}
	})
}

// TestCrossTurnAttribution_RejectionsAndLateHandling verifies unhandled rejection
// reporting, late .catch suppression, and catch handler scope attribution.
func TestCrossTurnAttribution_RejectionsAndLateHandling(t *testing.T) {
	var rejMu sync.Mutex
	var unhandled []PromiseRejectionEvent
	r, _, _, _ := installScopeProbe(t, RuntimeOptions{
		OnUnhandledRejection: func(evt PromiseRejectionEvent) {
			rejMu.Lock()
			unhandled = append(unhandled, evt)
			rejMu.Unlock()
		},
	})
	defer r.Close()

	// Turn 1: create one unhandled rejection and one rejection handled in the same drain.
	mustEval(t, r, `
		const probe = require("probe");
		let rejectShared;
		const shared = new Promise((_, rej) => { rejectShared = rej; });
		const catchA = shared.catch(e => "A:" + probe.record("catchA") + ":" + e.message);
		const handledSameTurn = Promise.reject(new Error("handled-soon"));
		handledSameTurn.catch(() => {});
		Promise.reject(new Error("truly-unhandled"));
		0
	`, nil)

	// Turn 2: reject shared and verify Turn 1's catch handler runs with Turn 1's scope.
	res := mustEval(t, r, `
		rejectShared(new Error("shared-fail"));
		let fromA;
		fromA = await catchA;
		const selfScope = probe.record("turn2");
		({ fromA, selfScope })
	`, nil)

	m := res.Value.(map[string]any)
	if m["fromA"] != "A:1:shared-fail" || m["selfScope"] != int64(2) {
		t.Fatalf("rejection attribution mismatch: %+v", m)
	}

	rejMu.Lock()
	defer rejMu.Unlock()
	if len(unhandled) != 1 || !strings.Contains(unhandled[0].Reason, "truly-unhandled") {
		t.Fatalf("unhandled rejections = %+v, want exactly 1 truly-unhandled", unhandled)
	}
}

// TestCrossTurnAttribution_ScopedCancelAndDropJobsRecovery verifies the #346 hooks:
// per-turn cancellation skips canceled turn's pending reactions/timers/awaits while
// recoverDroppedReactions replays surviving peer turns' settled reactions in
// registration order without losing or replaying callbacks.
func TestCrossTurnAttribution_ScopedCancelAndDropJobsRecovery(t *testing.T) {
	r, _, _, _ := installScopeProbe(t, RuntimeOptions{})
	defer r.Close()

	// Turn 1: register peer chain, await continuation, and microtask-chaining reaction.
	mustEval(t, r, `
		const probe = require("probe");
		let release;
		const shared = new Promise(res => { release = res; });
		const seen = [];
		const chain1 = shared
			.then(v => { seen.push("p1:" + probe.record("p1")); return v + "1"; })
			.then(v => { seen.push("p2:" + probe.record("p2")); return v + "2"; });
		var awaited1;
		awaited1 = (async () => {
			let v;
			v = await shared;
			seen.push("aw1:" + probe.record("aw1"));
			return v + "A";
		})();
		const adopted1 = shared.then(v => ({
			then(res) {
				seen.push("ad1:" + probe.record("ad1"));
				res(v + "D");
			}
		}));
	`, nil)

	// Turn 2: settle `shared`, register a timer + reaction + await, then CPU-spin into a soft timeout!
	spinCtx, spinCancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer spinCancel()
	_, err := r.Eval(spinCtx, `
		setTimeout(() => { seen.push("canceled-timer"); }, 5);
		shared.then(() => { seen.push("canceled-then"); });
		(async () => { await shared; seen.push("canceled-await"); })();
		release("ok");
		while (true) {}
	`, nil)
	var ev *EvalError
	if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted || ev.Stuck {
		t.Fatalf("expected non-stuck soft interrupt on Turn 2, got %v", err)
	}

	// Turn 3: verify ALL of Turn 1's chains settled with Turn 1's attribution and
	// NONE of Turn 2's canceled callbacks ran.
	res := mustEval(t, r, `
		const race = p => Promise.race([p, sleep(100).then(() => "lost")]);
		const out = [await race(chain1), await race(awaited1), await race(adopted1)];
		await sleep(20);
		({ out: out.join("|"), seen: seen.join("|") })
	`, nil)

	m := res.Value.(map[string]any)
	if m["out"] != "ok12|okA|okD" {
		t.Fatalf("surviving peer results = %q, want %q (seen=%q)", m["out"], "ok12|okA|okD", m["seen"])
	}
	seenStr := m["seen"].(string)
	for _, forbidden := range []string{"canceled-timer", "canceled-then", "canceled-await"} {
		if strings.Contains(seenStr, forbidden) {
			t.Fatalf("canceled Turn 2 callback ran (%s): seen=%s", forbidden, seenStr)
		}
	}
	for _, required := range []string{"p1:1", "p2:1", "aw1:1", "ad1:1"} {
		if !strings.Contains(seenStr, required) {
			t.Fatalf("missing surviving Turn 1 attribution %q: seen=%s", required, seenStr)
		}
	}
}

// TestCrossTurnAttribution_CloseRacesAndActivityZero hammers concurrent Eval,
// timers, async host calls, Promise chains, CancelScope, and Close to verify
// race-freedom and that all activity counters return to zero.
func TestCrossTurnAttribution_CloseRacesAndActivityZero(t *testing.T) {
	for round := range 10 {
		r, err := NewRuntime(RuntimeOptions{})
		if err != nil {
			t.Fatalf("round %d NewRuntime: %v", round, err)
		}

		slow := NewFunc("slow", func(ctx context.Context, _ []any) (any, error) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Second):
				return "done", nil
			}
		})

		var wg sync.WaitGroup
		ctx1, cancel1 := context.WithTimeout(context.Background(), 300*time.Millisecond)
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = r.Eval(ctx1, `
				setTimeout(() => {}, 500);
				setInterval(() => {}, 5);
				setImmediate(() => {});
				queueMicrotask(() => {});
				await Promise.all([sleep(50), inputs.slow()]);
			`, map[string]any{"slow": slow})
		}()

		ctx2, cancel2 := context.WithTimeout(context.Background(), 300*time.Millisecond)
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = r.Eval(ctx2, `
				const p = new Promise(res => setTimeout(() => res(1), 5));
				await p.then(v => v + 1);
			`, nil)
		}()

		time.Sleep(10 * time.Millisecond)
		if round%2 == 0 {
			cancel1()
			if !r.CloseTimeout(2 * time.Second) {
				t.Fatalf("round %d CloseTimeout did not exit cleanly", round)
			}
		} else {
			if !r.CloseTimeout(2 * time.Second) {
				t.Fatalf("round %d CloseTimeout did not exit cleanly", round)
			}
			cancel1()
		}
		cancel2()
		wg.Wait()

		if n := r.loop.ActiveTimers(); n != 0 {
			t.Fatalf("round %d ActiveTimers() = %d, want 0", round, n)
		}
		act := r.Activity()
		if act.State != "stopped" || act.Timers != 0 || act.PendingCalls != 0 {
			t.Fatalf("round %d activity after close = %+v, want stopped with 0 timers and 0 pending calls", round, act)
		}
	}
}

// TestCrossTurnAttribution_SyncHostPanicDoesNotWedgeAsyncTurns verifies that a
// Go panic escaping a synchronous host callback restores MoeJS's Realm CallState
// and drops stranded jobs so subsequent async submissions never wedge.
func TestCrossTurnAttribution_SyncHostPanicDoesNotWedgeAsyncTurns(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	boom := NewSyncFunc("boom", func(context.Context, []any) (any, error) {
		panic("sync-host-boom")
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := r.Eval(ctx, `inputs.boom()`, map[string]any{"boom": boom}); err == nil {
		t.Fatalf("expected runtime error from panicking sync host func")
	}

	// Subsequent async turn must drain microtasks and complete immediately.
	got := mustEval(t, r, `await 0; 42`, nil)
	if got.Value != int64(42) {
		t.Fatalf("post-panic async turn = %#v, want 42", got.Value)
	}
}

// TestCrossTurnAttribution_DerivedSubclassSurvivesInterrupt verifies that
// Promise subclasses and custom constructors recover queued callbacks via
// pendingSubs when another turn interrupts and triggers MoeJS dropJobs.
func TestCrossTurnAttribution_DerivedSubclassSurvivesInterrupt(t *testing.T) {
	r, _, _, _ := installScopeProbe(t, RuntimeOptions{})
	defer r.Close()

	// Turn 1: create Derived subclass promise chain and custom-constructor promise.
	mustEval(t, r, `
		const probe = require("probe");
		class Derived extends Promise {}
		let releaseD, releaseC;
		const seen = [];
		const d = new Derived(res => { releaseD = res; });
		const dChain = d
			.then(v => { seen.push("d1:" + probe.record("d1")); return v + "1"; })
			.then(v => { seen.push("d2:" + probe.record("d2")); return v + "2"; });
		const custom = new Promise(res => { releaseC = res; });
		custom.constructor = { [Symbol.species]: Promise };
		const cChain = custom.then(v => { seen.push("c1:" + probe.record("c1")); return v + "C"; });
	`, nil)

	// Turn 2: settle both non-ordinary promises, then CPU-spin into a soft timeout.
	spinCtx, spinCancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer spinCancel()
	_, err := r.Eval(spinCtx, `
		releaseD("ok");
		releaseC("hi");
		while (true) {}
	`, nil)
	var ev *EvalError
	if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted || ev.Stuck {
		t.Fatalf("expected soft interrupt on Turn 2, got %v", err)
	}

	// Turn 3: both surviving chains must settle cleanly with Turn 1 attribution.
	res := mustEval(t, r, `
		const race = p => Promise.race([p, sleep(100).then(() => "lost")]);
		const out = [await race(dChain), await race(cChain)];
		({ out: out.join("|"), seen: seen.join("|") })
	`, nil)

	m := res.Value.(map[string]any)
	if m["out"] != "ok12|hiC" {
		t.Fatalf("surviving subclass/custom chains = %q, want %q (seen=%q)", m["out"], "ok12|hiC", m["seen"])
	}
	seenStr := m["seen"].(string)
	for _, want := range []string{"d1:1", "d2:1", "c1:1"} {
		if !strings.Contains(seenStr, want) {
			t.Fatalf("missing expected attribution %q in seen=%s", want, seenStr)
		}
	}
}

// TestCrossTurnAttribution_MemoryLimitAfterAwaitFailsImmediately verifies that
// hitting MoeJS's MemoryLimit after an await resumes fails the turn immediately
// with ErrMemoryLimit rather than hanging until external timeout.
func TestCrossTurnAttribution_MemoryLimitAfterAwaitFailsImmediately(t *testing.T) {
	const limit = 2 * 1024 * 1024
	r, err := NewRuntime(RuntimeOptions{MemoryLimit: limit})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	_, err = r.Eval(ctx, `
		const chunk = "A".repeat(512);
		await sleep(5);
		const retained = [];
		for (let i = 0; i < 10000; i++) {
			retained.push({ i, a: new Array(32).fill(i), s: "k" + i + chunk });
		}
		retained.length
	`, nil)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("expected MemoryLimit error after await")
	}
	if !errors.Is(err, moejs.ErrMemoryLimit) {
		t.Fatalf("expected moejs.ErrMemoryLimit, got %v (elapsed=%v)", err, elapsed)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("MemoryLimit after await took too long (%v), expected fast failure", elapsed)
	}
}

// TestCrossTurnAttribution_StringTimerArgsAndTinyStackLimit verifies string
// timer delay/ID coercion and small MaxCallStackSize (e.g. 2) without starvation.
func TestCrossTurnAttribution_StringTimerArgsAndTinyStackLimit(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{MaxCallStackSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	got := mustEval(t, r, `1 + 1`, nil)
	if got.Value != int64(2) {
		t.Fatalf("MaxCallStackSize=2 eval(1+1) = %#v, want 2", got.Value)
	}

	rTimers, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer rTimers.Close()
	res := mustEval(t, rTimers, `
		let ran = 0;
		const idCancel = setTimeout(() => { ran += 100; }, "5");
		clearTimeout(String(idCancel));
		await new Promise(res => setTimeout(() => { ran += 1; res(); }, "10"));
		await sleep(15);
		ran
	`, nil)
	if res.Value != int64(1) {
		t.Fatalf("string timer delay/id result = %#v, want 1", res.Value)
	}
}

// TestCrossTurnAttribution_AwaitGuardDoesNotLeakNativePromise verifies that
// `globalThis["<doro:await>"](1).constructor` (frozen NativePromise) is
// completely immutable (attempting to poison Symbol.species or resolve throws
// TypeError), and poisoning Promise[Symbol.species], Promise.prototype.then,
// Object.prototype.then, and globalThis.queueMicrotask cannot bypass awaitExit
// or let an untracked dynamic eval continuation borrow the resumed turn's scope.
func TestCrossTurnAttribution_AwaitGuardDoesNotLeakNativePromise(t *testing.T) {
	r, trace, mu, guardedCalls := installScopeProbe(t, RuntimeOptions{})
	defer r.Close()
	installRawScopeRecorder(t, r, trace, mu)

	// Turn 1: probe `<doro:await>(1)` constructor immutability and register an
	// untracked dynamic eval waiting on customThenable.
	mustEval(t, r, `
		const probe = require("probe");
		const g = globalThis["<doro:await>"](1);
		const gateCtor = g.constructor;
		const gateCtorFrozen = Object.isFrozen(gateCtor);
		let speciesPoisonBlocked = false;
		try {
			Object.defineProperty(gateCtor, Symbol.species, { get() { throw new Error("native-species-poison"); } });
		} catch (e) {
			speciesPoisonBlocked = (e instanceof TypeError);
		}
		let resolvePoisonBlocked = false;
		try {
			Object.defineProperty(gateCtor, "resolve", { value() { throw new Error("native-resolve-poison"); } });
		} catch (e) {
			resolvePoisonBlocked = (e instanceof TypeError);
		}
		let triggerCustom;
		const customThenable = { then(res) { triggerCustom = res; } };
		const exploit = {};
		const evalTask = (0, eval)("(async (t, probe, exploit) => { await t; exploit.scope = __recordScope('poison-eval'); try { probe.guarded('poison-eval'); exploit.guarded = 'allowed'; } catch (e) { exploit.guarded = 'rejected'; } })")(customThenable, probe, exploit);
	`, nil)

	// Turn 2: poison Promise[Symbol.species], Promise.prototype.then,
	// Object.prototype.then, and globalThis.queueMicrotask right before
	// `await p`, wake evalTask inside the resumed await, and verify
	// awaitExit still clears execScope before evalTask runs.
	res := mustEval(t, r, `
		await sleep(1);
		const origSpecies = Object.getOwnPropertyDescriptor(Promise, Symbol.species);
		const origThen = Promise.prototype.then;
		const origQM = globalThis.queueMicrotask;
		const p = sleep(5);
		Object.defineProperty(Promise, Symbol.species, { get() { throw new Error("poison-species"); } });
		Promise.prototype.then = function() { throw new Error("poison-then"); };
		Object.prototype.then = function() { throw new Error("poison-obj-then"); };
		globalThis.queueMicrotask = function() { throw new Error("poison-qm"); };
		try {
			await p;
			triggerCustom("wake");
		} finally {
			Object.defineProperty(Promise, Symbol.species, origSpecies);
			Promise.prototype.then = origThen;
			delete Object.prototype.then;
			globalThis.queueMicrotask = origQM;
		}
		await evalTask;
		const turn2Scope = probe.guarded("turn2");
		({
			gateCtorFrozen,
			speciesPoisonBlocked,
			resolvePoisonBlocked,
			evalScope: exploit.scope,
			evalGuarded: exploit.guarded,
			turn2Scope,
		})
	`, nil)

	m := res.Value.(map[string]any)
	if m["gateCtorFrozen"] != true || m["speciesPoisonBlocked"] != true || m["resolvePoisonBlocked"] != true {
		t.Fatalf("await gate constructor must be frozen & immutable: %+v", m)
	}
	if m["evalScope"] != int64(0) || m["evalGuarded"] != "rejected" {
		t.Fatalf("untracked eval borrowed scope after species/then/qm poison: %+v", m)
	}
	if m["turn2Scope"] != int64(2) || guardedCalls.Load() != 1 {
		t.Fatalf("unexpected turn2Scope/guardedCalls: %+v calls=%d", m, guardedCalls.Load())
	}
}

// TestCrossTurnAttribution_Sharp1AwaitSurvivesDropJobs reproduces SHARP_1:
// when Turn 1 runs `trigger.then(async () => { await target; })` at j.queue[0]
// and a peer callback at j.queue[1] triggers MoeJS dropJobs (wiping j.queue[2+]),
// Turn 1's `await target` must still have attached synchronously (never relying
// on a droppable PromiseResolveThenableJob) and resume cleanly once `target` settles.
func TestCrossTurnAttribution_Sharp1AwaitSurvivesDropJobs(t *testing.T) {
	r, _, _, _ := installScopeProbe(t, RuntimeOptions{})
	defer r.Close()

	// Install a bare native helper that requests an unconsumed global VM interrupt
	// and registers its EndInterrupt barrier so MoeJS drainJobs runs dropJobs
	// mid-drain while the next loop tick clears the interrupt cleanly before awaitJobs.
	if err := r.loop.RunSync(func(vm *moejs.Runtime) {
		rlm := vm.Realm()
		fn := makeHostFunc(rlm, "__triggerDropJobs", 0, func(_ *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
			tok := r.loop.BeginInterruptForScope(0, context.DeadlineExceeded)
			r.loop.EndInterrupt(tok, 0)
			return moejs.Undefined(), nil
		})
		_ = defineGlobalProp(rlm, "__triggerDropJobs", objVal(fn))
	}); err != nil {
		t.Fatalf("install __triggerDropJobs: %v", err)
	}

	// Turn 1: create trigger + target, register Turn 1's async waiter at j.queue[0]
	// and a peer trigger reaction at j.queue[1] that requests an unconsumed interrupt
	// (forcing MoeJS drainJobs -> dropJobs right after j.queue[0] enters `await target`).
	mustEval(t, r, `
		const probe = require("probe");
		let fireTrigger, fireTarget;
		const trigger = new Promise(res => { fireTrigger = res; });
		const target = new Promise(res => { fireTarget = res; });
		let enteredAwait = false;
		let rawSentinelRan = false;
		const sharp1Done = trigger.then(async () => {
			enteredAwait = true;
			// Enqueue an untracked raw PromiseResolveThenableJob at j.queue[2]
			// via indirect (0, eval) to prove dropJobs actually wiped trailing untracked jobs.
			(0, eval)("(async (mark) => { await { then(res) { mark(); res(); } }; })")(() => { rawSentinelRan = true; });
			let v;
			v = await globalThis["<doro:await>"](target, true);
			v = globalThis["<doro:await>"].resume(v)();
			return v + ":" + probe.record("sharp1");
		});
		trigger.then(() => {
			__triggerDropJobs();
			while (true) {}
		});
		0
	`, nil)

	// Turn 2: settle trigger and await a pending sleep so Turn 2's Eval observes the
	// drain interrupt directly (confirming dropJobs executed mid-drain).
	if _, err := r.Eval(context.Background(), `
		fireTrigger("go");
		await sleep(100);
	`, nil); err == nil {
		t.Fatalf("expected Turn 2 drain interrupt")
	}
	r.loop.ClearInterruptIfActive()

	// Turn 3: settle target and verify dropJobs ran (rawSentinelRan === false) while
	// Turn 1's synchronously attached await gate still resumed cleanly!
	res := mustEval(t, r, `
		fireTarget("target-ok");
		const out = await Promise.race([sharp1Done, sleep(200).then(() => "HUNG_FOREVER")]);
		({ enteredAwait, rawSentinelRan, out })
	`, nil)
	m := res.Value.(map[string]any)
	if m["enteredAwait"] != true || m["rawSentinelRan"] != false {
		t.Fatalf("expected dropJobs to fire after entering await: %+v", m)
	}
	if m["out"] != "target-ok:1" {
		t.Fatalf("SHARP_1 await result = %+v, want out=target-ok:1", m)
	}
}

// TestCrossTurnAttribution_Sharp2AwaitGateThenCannotBypassClearFn reproduces SHARP_2:
// manually calling `globalThis["<doro:await>"](Promise.resolve(1), true).then(evilRes, () => {})`
// where `evilRes` wakes an untracked dynamic eval continuation must NEVER execute
// the woken eval ahead of `awaitExit` (`clearFn`) or leak Turn 2's execScope.
func TestCrossTurnAttribution_Sharp2AwaitGateThenCannotBypassClearFn(t *testing.T) {
	r, trace, mu, guardedCalls := installScopeProbe(t, RuntimeOptions{})
	defer r.Close()
	installRawScopeRecorder(t, r, trace, mu)

	// Turn 1: install an untracked dynamic eval waiter on customThenable.
	mustEval(t, r, `
		const probe = require("probe");
		let triggerCustom;
		const customThenable = { then(res) { triggerCustom = res; } };
		const sharp2 = {};
		const evalTask = (0, eval)("(async (t, probe, sharp2) => { await t; sharp2.scope = __recordScope('sharp2-eval'); try { probe.guarded('sharp2-eval'); sharp2.guarded = 'allowed'; } catch (e) { sharp2.guarded = 'rejected'; } })")(customThenable, probe, sharp2);
	`, nil)

	// Turn 2: call `<doro:await>(Promise.resolve(1), true).then(...)` AND
	// `<doro:await>(pending, true).then(...)` — BOTH must return isolated gated
	// Promises (never a forgeable inline box) and prevent evilRes from leaking
	// Turn 2's execScope to evalTask ahead of awaitExit.
	res := mustEval(t, r, `
		let evilRan = false;
		let evilReadyRan = false;
		const readyGate = globalThis["<doro:await>"](Promise.resolve(1), true);
		const readyHasThen = (typeof readyGate?.then === "function");
		readyGate.then(() => {
			evilReadyRan = true;
			triggerCustom("wake-ready");
		}, () => {});
		let rel;
		const pending = new Promise(r => { rel = r; });
		const gate = globalThis["<doro:await>"](pending, true);
		gate.then(() => {
			evilRan = true;
			triggerCustom("wake");
		}, () => {});
		rel(1);
		await evalTask;
		const turn2Scope = probe.guarded("turn2-sharp2");
		({
			readyHasThen,
			evilReadyRan,
			evilRan,
			evalScope: sharp2.scope,
			evalGuarded: sharp2.guarded,
			turn2Scope,
		})
	`, nil)

	m := res.Value.(map[string]any)
	if m["readyHasThen"] != true {
		t.Fatalf("expected public globalThis[<doro:await>](Promise.resolve(1), true) to return an isolated Promise: %+v", m)
	}
	if m["evilReadyRan"] != true || m["evilRan"] != true {
		t.Fatalf("expected evilRes reactions to run: %+v", m)
	}
	if m["evalScope"] != int64(0) || m["evalGuarded"] != "rejected" {
		t.Fatalf("SHARP_2 bypass: untracked eval borrowed scope: %+v", m)
	}
	if m["turn2Scope"] != int64(2) || guardedCalls.Load() != 1 {
		t.Fatalf("unexpected turn2Scope/guardedCalls: %+v calls=%d", m, guardedCalls.Load())
	}
}

// TestCrossTurnAttribution_DirectObserverPinnedAcrossGC verifies that awaiting
// a pending Promise via registerDirectObserver (custom constructor accessor)
// keeps the source Promise strongly pinned until settled so GC cannot collect
// it and hang the awaiting turn.
func TestCrossTurnAttribution_DirectObserverPinnedAcrossGC(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	// Create a pending Promise with an own constructor getter, drop all JS refs
	// to the Promise after passing it into `await`, settle from a timer, and force GC.
	var evalRes ExecResult
	var evalErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		evalRes, evalErr = r.Eval(ctx, `
			let release;
			let reads = 0;
			function makeProm() {
				const p = new Promise(res => { release = res; });
				Object.defineProperty(p, "constructor", {
					get() { reads++; return Promise; }
				});
				return p;
			}
			setTimeout(() => {
				const r = release;
				release = null;
				r("pinned-ok");
			}, 15);
			let out;
			out = await makeProm();
			out + "|" + reads
		`, nil)
	}()

	// Aggressively trigger GC while the direct observer is pending and settling.
	for range 5 {
		runtime.GC()
		time.Sleep(5 * time.Millisecond)
	}
	<-done
	if evalErr != nil {
		t.Fatalf("direct observer await failed: %v", evalErr)
	}
	if evalRes.Value != "pinned-ok|1" {
		t.Fatalf("direct observer result = %#v, want pinned-ok|1", evalRes.Value)
	}
}

// TestCrossTurnAttribution_SubscribeTrackedWithBridgeRecovery verifies the
// subscribeTrackedWithBridge helper provided for reload_settlement.go preserves
// registration attribution and recovers settled callbacks after dropJobs.
func TestCrossTurnAttribution_SubscribeTrackedWithBridgeRecovery(t *testing.T) {
	r, _, _, _ := installScopeProbe(t, RuntimeOptions{})
	defer r.Close()

	// Register a bridged subscription on a shared Promise in Turn 1 (scope 1),
	// then settle & soft-interrupt Turn 2 to trigger dropJobs, and verify Turn 1's
	// bridged reaction still runs with scope 1 and resolves its derived Promise.
	mustEval(t, r, `
		const probe = require("probe");
		let release;
		const shared = new Promise(res => { release = res; });
	`, nil)

	if err := r.loop.RunSync(func(vm *moejs.Runtime) {
		rlm := vm.Realm()
		sharedVal := getGlobal(rlm, "shared")
		okFn, err := runLoopScript(vm, `(v => v + ":" + require("probe").record("bridge"))`)
		if err != nil {
			t.Fatalf("compile okFn: %v", err)
		}
		var derivedVal moejs.Value
		r.loop.WithScopeOnLoop(1, func() {
			var subErr error
			derivedVal, subErr = r.subscribeTrackedWithBridge(rlm, sharedVal, okFn, moejs.Undefined(),
				func(wrappedOk, wrappedBad moejs.Value) (moejs.Value, *moejs.Object, *moejs.Object, error) {
					d, resFn, rejFn := rlm.NewPromiseWithResolvers()
					bridgeOk := makeHostFunc(rlm, "bOk", 1, func(rm *moejs.Realm, _ moejs.Value, a []moejs.Value) (moejs.Value, error) {
						out, cErr := rm.CallObject(wrappedOk.AsObject(), moejs.Undefined(), a)
						if cErr != nil {
							if ex, ok := cErr.(*moejs.Exception); ok {
								return rm.CallObject(rejFn, moejs.Undefined(), []moejs.Value{ex.Value})
							}
							return moejs.Undefined(), cErr
						}
						return rm.CallObject(resFn, moejs.Undefined(), []moejs.Value{out})
					})
					if _, pErr := rlm.CallObject(r.promiseThen, sharedVal, []moejs.Value{objVal(bridgeOk), moejs.Undefined()}); pErr != nil {
						return moejs.Undefined(), nil, nil, pErr
					}
					return objVal(d), resFn, rejFn, nil
				})
			if subErr != nil {
				t.Fatalf("subscribeTrackedWithBridge: %v", subErr)
			}
		})
		_ = defineGlobalProp(rlm, "bridgedDerived", derivedVal)
	}); err != nil {
		t.Fatalf("RunSync: %v", err)
	}

	spinCtx, spinCancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer spinCancel()
	if _, err := r.Eval(spinCtx, `release("ok"); while (true) {}`, nil); err == nil {
		t.Fatalf("expected soft interrupt on Turn 2")
	}

	got := mustEval(t, r, `await Promise.race([bridgedDerived, sleep(100).then(() => "lost")])`, nil)
	if got.Value != "ok:1" {
		t.Fatalf("bridgedDerived = %#v, want ok:1", got.Value)
	}
}

// TestCrossTurnAttribution_AbortedReloadReactionsStillRunWhileTimersGated verifies
// P1 #3 and P1 #4: rolled-back reload reactions (.then, queueMicrotask, await)
// still run JS carrying origin.reload on execScope (so reload_settlement / hostfunc
// gates observe the rolled-back reload cleanly), while timers/setImmediate are
// suppressed via EventLoop.reloadAborted().
func TestCrossTurnAttribution_AbortedReloadReactionsStillRunWhileTimersGated(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	abortedScope := &evalScope{}
	abortedScope.aborted.Store(true)

	var (
		mu       sync.Mutex
		observed []string
	)
	if err := r.loop.RunSync(func(vm *moejs.Runtime) {
		rlm := vm.Realm()
		rec := makeHostFunc(rlm, "__recReload", 1, func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
			tag := safeValueString(moejs.Arg(args, 0))
			hasAborted := r.loop.execScope.reload == abortedScope
			mu.Lock()
			observed = append(observed, fmt.Sprintf("%s:%v", tag, hasAborted))
			mu.Unlock()
			return moejs.Undefined(), nil
		})
		_ = defineGlobalProp(rlm, "__recReload", objVal(rec))
	}); err != nil {
		t.Fatalf("install __recReload: %v", err)
	}

	mustEval(t, r, `
		let releaseReloadP;
		const reloadP = new Promise(res => { releaseReloadP = res; });
	`, nil)

	if err := r.loop.RunSync(func(vm *moejs.Runtime) {
		r.loop.withAsyncScope(asyncScope{id: 1, reload: abortedScope}, func() {
			if _, runErr := runLoopScript(vm, `
				reloadP.then(() => { __recReload("then"); });
				queueMicrotask(() => { __recReload("qm"); });
				setTimeout(() => { __recReload("timeout"); }, 1);
				setImmediate(() => { __recReload("immediate"); });
				(async () => {
					await globalThis["<doro:await>"](reloadP, false);
					__recReload("await");
				})();
			`); runErr != nil {
				t.Fatalf("register aborted-reload callbacks: %v", runErr)
			}
		})
	}); err != nil {
		t.Fatalf("RunSync register: %v", err)
	}

	// Settle reloadP and give any mistakenly scheduled timers time to fire.
	mustEval(t, r, `releaseReloadP("ok"); await sleep(30);`, nil)

	mu.Lock()
	got := append([]string(nil), observed...)
	mu.Unlock()

	want := map[string]bool{"then:true": true, "qm:true": true, "await:true": true}
	seen := make(map[string]bool)
	for _, entry := range got {
		seen[entry] = true
		if strings.HasPrefix(entry, "timeout:") || strings.HasPrefix(entry, "immediate:") {
			t.Fatalf("aborted reload timer should have been suppressed, got %v", got)
		}
	}
	for k := range want {
		if !seen[k] {
			t.Fatalf("missing expected rolled-back reload reaction %q in %v", k, got)
		}
	}
}
