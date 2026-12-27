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
	"time"

	"github.com/MoeForge/moejs"
)

type interruptTimingCase struct {
	name           string
	syncSettlement bool
	// codeTemplate uses {{STOP}} which is substituted with either:
	//   - `inputs.stop()` (InterruptTop-style explicit cancellation), or
	//   - `spin()` (forced CPU busy-loop `while (true) {}` interrupted by timeout).
	codeTemplate string
}

var allSevenInterruptTimings = []interruptTimingCase{
	{
		name:         "1_top_level_await",
		codeTemplate: `start(); await shared; seen.push("entered"); {{STOP}}; seen.push("afterStop");`,
	},
	{
		name:         "2_async_subscriber",
		codeTemplate: `start(); await shared.then(async () => { await 1; seen.push("entered"); {{STOP}}; seen.push("afterStop"); });`,
	},
	{
		name:         "3_nested_async_iife",
		codeTemplate: `start(); await (async () => { await shared; seen.push("entered"); {{STOP}}; seen.push("afterStop"); })();`,
	},
	{
		name:         "4_class_async_method",
		codeTemplate: `class Reader { async read() { await shared; seen.push("entered"); {{STOP}}; seen.push("afterStop"); } }; start(); await new Reader().read();`,
	},
	{
		name:         "5_shadowed_doro_await",
		codeTemplate: `start(); await (async (__doro_await) => { await shared; seen.push("entered"); {{STOP}}; seen.push("afterStop"); })(0);`,
	},
	{
		name:         "6_chained_then",
		codeTemplate: `start(); await shared.then(() => 1).then(() => { seen.push("entered"); {{STOP}}; seen.push("afterStop"); });`,
	},
	{
		name:           "7_sync_settlement_waiter",
		syncSettlement: true,
		codeTemplate:   `const task = (async () => { await shared; seen.push("entered"); {{STOP}}; seen.push("afterStop"); })(); start(); await task;`,
	},
}

func sharedChainSetupJS(syncSettlement bool, anonymousIntermediates bool) string {
	var sharedDecl string
	if syncSettlement {
		sharedDecl = `
			let start;
			const shared = new Promise(r => { start = () => r("ok"); });
		`
	} else {
		sharedDecl = `
			let start;
			const trigger = new Promise(r => { start = r; });
			const shared = new Promise(r => trigger.then(() => setTimeout(() => r("ok"), 0)));
		`
	}
	var chainDecl string
	if anonymousIntermediates {
		chainDecl = `
			const tail = shared
				.then(v => { seen.push(1); return v + "1"; })
				.then(v => { seen.push(2); return v + "2"; })
				.then(v => { seen.push(3); return v + "3"; });
		`
	} else {
		chainDecl = `
			const first = shared.then(v => { seen.push(1); return v + "1"; });
			const second = first.then(v => { seen.push(2); return v + "2"; });
			const tail = second.then(v => { seen.push(3); return v + "3"; });
		`
	}
	return `
		const runtimeToken = {};
		const seen = [];
	` + sharedDecl + chainDecl
}

func assertChainExecutionOrderAndCounts(t *testing.T, seenRaw []any, expectEntered bool) {
	t.Helper()
	var chainSteps []int64
	counts := map[int64]int{}
	enteredCount := 0
	for _, item := range seenRaw {
		switch v := item.(type) {
		case int64:
			chainSteps = append(chainSteps, v)
			counts[v]++
		case float64:
			n := int64(v)
			chainSteps = append(chainSteps, n)
			counts[n]++
		case string:
			switch v {
			case "entered":
				enteredCount++
			case "afterStop":
				t.Fatalf("interrupted turn continued past stop(): seen=%v", seenRaw)
			}
		}
	}
	if len(chainSteps) != 3 || chainSteps[0] != 1 || chainSteps[1] != 2 || chainSteps[2] != 3 {
		t.Fatalf("chain step order = %v, want [1 2 3] (full seen=%v)", chainSteps, seenRaw)
	}
	for _, step := range []int64{1, 2, 3} {
		if counts[step] != 1 {
			t.Fatalf("chain step %d executed %d times, want strictly 1 (full seen=%v)", step, counts[step], seenRaw)
		}
	}
	if expectEntered && enteredCount != 1 {
		t.Fatalf("entered count = %d, want strictly 1 (full seen=%v)", enteredCount, seenRaw)
	}
	if !expectEntered && enteredCount != 0 {
		t.Fatalf("entered count = %d, want 0 (full seen=%v)", enteredCount, seenRaw)
	}
}

// TestSoftInterrupt_NoInterruptControl verifies the baseline no-interrupt control:
// shared Promise chain settles ok123 with exact order [1,2,3], single execution
// counts, and independent new subscription resolves to ok!.
func TestSoftInterrupt_NoInterruptControl(t *testing.T) {
	for _, syncSettlement := range []bool{false, true} {
		name := "async_settlement"
		if syncSettlement {
			name = "sync_settlement"
		}
		t.Run(name, func(t *testing.T) {
			r, err := NewRuntime(RuntimeOptions{})
			if err != nil {
				t.Fatalf("NewRuntime: %v", err)
			}
			defer r.Close()

			mustEval(t, r, sharedChainSetupJS(syncSettlement, false), nil)
			res := mustEval(t, r, `
				start();
				const tailVal = await Promise.race([tail, sleep(200).then(() => "pending")]);
				const sharedVal = await shared;
				const freshSub = await shared.then(v => v + "!");
				({ tailVal, sharedVal, freshSub, seen })
			`, nil)
			m := res.Value.(map[string]any)
			if m["tailVal"] != "ok123" || m["sharedVal"] != "ok" || m["freshSub"] != "ok!" {
				t.Fatalf("no-interrupt control mismatch: %+v", m)
			}
			assertChainExecutionOrderAndCounts(t, m["seen"].([]any), false)
		})
	}
}

// TestSoftInterrupt_BareMoeJSControl_DropsQueuedReactions is the raw/bare MoeJS
// control (NO Doro EventLoop, NO promiseReactionJS, NO recoverDroppedReactions).
// It runs all 7 interrupt timings x 6 runs = 42 runs and verifies that raw MoeJS
// rt.Interrupt drops queued reactions via dropJobs -> 0/42 tail completions,
// even though ClearInterrupt leaves the runtime usable and new subscriptions on
// shared still resolve to "ok!".
func TestSoftInterrupt_BareMoeJSControl_DropsQueuedReactions(t *testing.T) {
	const runsPerTiming = 6
	totalRuns := 0
	tailCompleted := 0
	freshSubCompleted := 0

	for _, tc := range allSevenInterruptTimings {
		for run := range runsPerTiming {
			totalRuns++
			rt := moejs.NewRuntime(moejs.Options{MutableIntrinsics: true})

			// Use direct rt.Interrupt on even runs and CPU busy-loop timeout interrupt on odd runs.
			useCPUSpin := run%2 == 1
			var stopFn moejs.NativeFunc
			if !useCPUSpin {
				stopFn = func(rlm *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
					rt.Interrupt(context.Canceled)
					return moejs.Undefined(), rlm.CheckInterrupt()
				}
			} else {
				entered := make(chan struct{})
				stopFn = func(_ *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
					close(entered)
					return moejs.Undefined(), nil
				}
				go func() {
					<-entered
					time.Sleep(2 * time.Millisecond)
					rt.Interrupt(context.DeadlineExceeded)
				}()
			}

			if err := rt.SetGlobal("__bareStop", rt.Function("__bareStop", 0, stopFn)); err != nil {
				t.Fatalf("%s run %d SetGlobal: %v", tc.name, run, err)
			}

			setupSrc := `
				var seen = [];
				var start;
				var shared = new Promise(r => { start = () => r("ok"); });
				var first = shared.then(v => { seen.push(1); return v + "1"; });
				var second = first.then(v => { seen.push(2); return v + "2"; });
				var tail = second.then(v => { seen.push(3); return v + "3"; });
				function spin() {
					__bareStop();
					while (true) {}
				}
			`
			setupScript, err := moejs.CompileScript("setup.js", setupSrc)
			if err != nil {
				t.Fatalf("%s run %d compile setup: %v", tc.name, run, err)
			}
			if _, err := rt.RunScript(setupScript); err != nil {
				t.Fatalf("%s run %d run setup: %v", tc.name, run, err)
			}

			stopExpr := "__bareStop()"
			if useCPUSpin {
				stopExpr = "spin()"
			}
			var turnBBody string
			if tc.syncSettlement {
				turnBBody = strings.ReplaceAll(tc.codeTemplate, "{{STOP}}", stopExpr)
			} else {
				// On bare MoeJS without setTimeout, subscribe Turn B before settling shared
				// synchronously so Turn B runs in the exact same microtask drain as A1/A2/A3.
				withoutStart := strings.TrimPrefix(tc.codeTemplate, "start(); ")
				turnBBody = "(async () => { " + strings.ReplaceAll(withoutStart, "{{STOP}}", stopExpr) + " })(); start();"
			}
			turnBSrc := "(async () => { " + turnBBody + " })();"
			turnBScript, err := moejs.CompileScript("turnB.js", turnBSrc)
			if err != nil {
				t.Fatalf("%s run %d compile turnB: %v", tc.name, run, err)
			}
			_, runErr := rt.RunScript(turnBScript)
			var intErr *moejs.InterruptedError
			if !errors.As(runErr, &intErr) {
				t.Fatalf("%s run %d: bare MoeJS expected *moejs.InterruptedError, got %v", tc.name, run, runErr)
			}

			// ClearInterrupt makes the runtime usable again, but does NOT restore dropped jobs.
			rt.ClearInterrupt()

			// Run a follow-up drain and subscribe a fresh listener to shared.
			checkScript, err := moejs.CompileScript("check.js", `
				var freshOut = null;
				var freshP = shared.then(v => { freshOut = v + "!"; return freshOut; });
				tail;
			`)
			if err != nil {
				t.Fatalf("%s run %d compile check: %v", tc.name, run, err)
			}
			tailVal, err := rt.RunScript(checkScript)
			if err != nil {
				t.Fatalf("%s run %d check script failed after ClearInterrupt: %v", tc.name, run, err)
			}

			tailState, tailRes, ok := moejs.PromiseResult(tailVal)
			if !ok {
				t.Fatalf("%s run %d: tail is not a Promise", tc.name, run)
			}
			if tailState == moejs.PromiseFulfilled && tailRes.IsString() && tailRes.AsString().GoString() == "ok123" {
				tailCompleted++
			}
			if tailState != moejs.PromisePending {
				t.Fatalf("%s run %d: bare MoeJS expected dropped tail to remain PromisePending, got state=%v res=%v", tc.name, run, tailState, tailRes)
			}

			freshScript, _ := moejs.CompileScript("fresh.js", `freshOut`)
			freshVal, err := rt.RunScript(freshScript)
			if err != nil || !freshVal.IsString() || freshVal.AsString().GoString() != "ok!" {
				t.Fatalf("%s run %d: bare MoeJS fresh subscription failed after ClearInterrupt: val=%v err=%v", tc.name, run, freshVal, err)
			}
			freshSubCompleted++
		}
	}

	if totalRuns != 42 || tailCompleted != 0 || freshSubCompleted != 42 {
		t.Fatalf("bare MoeJS control: tailCompleted=%d/%d (want 0/42), freshSubCompleted=%d/%d (want 42/42)",
			tailCompleted, totalRuns, freshSubCompleted, totalRuns)
	}
	t.Logf("Bare MoeJS control confirmed: %d/%d tail completed (dropJobs dropped all 42), %d/%d fresh subscriptions ok!",
		tailCompleted, totalRuns, freshSubCompleted, totalRuns)
}

// TestSoftInterrupt_SharedChainMatrix_42of42 executes the critical #346 gate:
// all 7 interrupt timings x 6 runs = 42/42 on Doro's MoeJS host adapter.
// Each timing's 6 runs cover:
//   - 3 runs with InterruptTop-style explicit cancellation (sync stop hook canceling turn ctx)
//   - 3 runs with genuine forced CPU busy-loop (`while (true) {}`) timeout interruption
//   - alternating named vs anonymous intermediate Promise chains (testing GC pinning)
//
// Every single run asserts:
//   - same Runtime object identity preserved across Turn 1 -> Turn 2 -> Turn 3 (no VM recreate!)
//   - Turn 2 fails with ErrKindInterrupted, Started=true, Stuck=false
//   - Turn 1's shared chain tail settles cleanly to "ok123"
//   - exact chain execution order [1, 2, 3] with strictly single execution count each
//   - Turn 2 actually entered stop/spin ("entered" == 1) and never executed past it ("afterStop" == 0)
//   - independent new subscription `shared.then(v => v + "!")` settles to "ok!"
func TestSoftInterrupt_SharedChainMatrix_42of42(t *testing.T) {
	const runsPerTiming = 6
	totalRuns := 0
	passedRuns := 0

	for _, tc := range allSevenInterruptTimings {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			for run := range runsPerTiming {
				totalRuns++
				useCPUSpin := run%2 == 1
				anonymousChain := run >= 3

				r, err := NewRuntime(RuntimeOptions{
					InterruptGrace: 500 * time.Millisecond,
				})
				if err != nil {
					t.Fatalf("run %d NewRuntime: %v", run, err)
				}

				// Turn 1: create shared Promise and 3-stage chain A1 -> A2 -> tail.
				mustEval(t, r, sharedChainSetupJS(tc.syncSettlement, anonymousChain), nil)

				// Turn 2: subscribe via timing tc and trigger either InterruptTop or forced CPU spin.
				turnBCtx, turnBCancel := context.WithCancelCause(context.Background())
				var inputs map[string]any
				var stopExpr string
				if !useCPUSpin {
					// InterruptTop-style explicit cancellation inside sync host call.
					stopExpr = "inputs.stop()"
					inputs = map[string]any{
						"stop": NewSyncFunc("stop", func(ctx context.Context, _ []any) (any, error) {
							if anonymousChain {
								runtime.GC()
							}
							turnBCancel(context.Canceled)
							<-ctx.Done()
							return nil, ctx.Err()
						}),
					}
				} else {
					// Forced CPU busy-loop: arm timeout once spin is entered so while(true){}
					// is guaranteed executing on MoeJS bytecode before rt.Interrupt fires.
					enteredSpin := make(chan struct{})
					var closeOnce sync.Once
					stopExpr = "inputs.armSpin(); while (true) {}"
					inputs = map[string]any{
						"armSpin": NewSyncFunc("armSpin", func(_ context.Context, _ []any) (any, error) {
							closeOnce.Do(func() { close(enteredSpin) })
							return nil, nil
						}),
					}
					go func() {
						select {
						case <-enteredSpin:
							if anonymousChain {
								runtime.GC()
							}
							time.Sleep(2 * time.Millisecond)
							turnBCancel(context.DeadlineExceeded)
						case <-turnBCtx.Done():
						}
					}()
				}

				turnBCode := strings.ReplaceAll(tc.codeTemplate, "{{STOP}}", stopExpr)
				_, evalErr := r.Eval(turnBCtx, turnBCode, inputs)
				turnBCancel(nil)

				var ev *EvalError
				if !errors.As(evalErr, &ev) || ev.Kind != ErrKindInterrupted || !ev.Started || ev.Stuck {
					r.Close()
					t.Fatalf("timing=%s run=%d (cpuSpin=%t anon=%t): want non-stuck Started=true ErrKindInterrupted, got %+v",
						tc.name, run, useCPUSpin, anonymousChain, evalErr)
				}

				if useCPUSpin {
					st, stErr := r.Stats()
					if stErr != nil || st.Interrupts == 0 {
						r.Close()
						t.Fatalf("timing=%s run=%d: expected forced CPU interrupt count > 0, got stats=%+v err=%v",
							tc.name, run, st, stErr)
					}
				}

				// Turn 3: verify same Runtime instance (runtimeToken intact), tail === "ok123",
				// exact [1,2,3] order & single counts, and independent fresh subscription === "ok!".
				res3 := mustEval(t, r, `
					const tailVal = await Promise.race([tail, sleep(250).then(() => "pending")]);
					const sharedVal = await shared;
					const freshSub = await shared.then(v => v + "!");
					const sameVM = typeof runtimeToken === "object" && runtimeToken !== null;
					({ tailVal, sharedVal, freshSub, sameVM, seen })
				`, nil)
				r.Close()

				m, ok := res3.Value.(map[string]any)
				if !ok {
					t.Fatalf("timing=%s run=%d: unexpected res3=%+v (type %T)", tc.name, run, res3, res3.Value)
				}
				if m["sameVM"] != true {
					t.Fatalf("timing=%s run=%d: runtime state was lost/recreated", tc.name, run)
				}
				if m["tailVal"] != "ok123" || m["sharedVal"] != "ok" || m["freshSub"] != "ok!" {
					t.Fatalf("timing=%s run=%d (cpuSpin=%t anon=%t): got tail=%v shared=%v fresh=%v seen=%v",
						tc.name, run, useCPUSpin, anonymousChain, m["tailVal"], m["sharedVal"], m["freshSub"], m["seen"])
				}
				assertChainExecutionOrderAndCounts(t, m["seen"].([]any), true)
				passedRuns++
			}
		})
	}

	if totalRuns != 42 || passedRuns != 42 {
		t.Fatalf("Doro MoeJS adapter matrix: %d/%d passed, want 42/42", passedRuns, totalRuns)
	}
	t.Logf("Doro MoeJS adapter matrix: %d/%d passed (all 7 timings x 6 runs = 42/42)", passedRuns, totalRuns)
}

// TestSoftInterrupt_DynamicEvalSharedChainPreservation verifies that even untracked
// native `await` inside direct/indirect `eval` (including synchronous settlement by
// waiter) interrupts cleanly on CPU spin and preserves Turn 1's shared Promise chain.
func TestSoftInterrupt_DynamicEvalSharedChainPreservation(t *testing.T) {
	cases := []struct {
		name           string
		syncSettlement bool
		code           string
	}{
		{
			name: "direct_eval_async_iife",
			code: `start(); await eval("(async () => { await shared; seen.push('entered'); inputs.armSpin(); while (true) {} })()");`,
		},
		{
			name: "indirect_eval_async_fn",
			code: `start(); await (0, eval)("(async (p, seen, arm) => { await p; seen.push('entered'); arm(); while (true) {} })")(shared, seen, inputs.armSpin);`,
		},
		{
			name:           "sync_settlement_direct_eval",
			syncSettlement: true,
			code:           `const task = eval("(async () => { await shared; seen.push('entered'); inputs.armSpin(); while (true) {} })()"); start(); await task;`,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			r, err := NewRuntime(RuntimeOptions{InterruptGrace: 500 * time.Millisecond})
			if err != nil {
				t.Fatalf("NewRuntime: %v", err)
			}
			defer r.Close()

			mustEval(t, r, sharedChainSetupJS(tc.syncSettlement, true), nil)

			entered := make(chan struct{})
			var once sync.Once
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)

			armSpin := NewSyncFunc("armSpin", func(_ context.Context, _ []any) (any, error) {
				once.Do(func() { close(entered) })
				return nil, nil
			})
			go func() {
				select {
				case <-entered:
					runtime.GC()
					time.Sleep(2 * time.Millisecond)
					cancel(context.DeadlineExceeded)
				case <-ctx.Done():
				}
			}()

			_, err = r.Eval(ctx, tc.code, map[string]any{"armSpin": armSpin})
			var ev *EvalError
			if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted || !ev.Started || ev.Stuck {
				t.Fatalf("%s: expected non-stuck ErrKindInterrupted, got %+v", tc.name, err)
			}

			res := mustEval(t, r, `
				const tailVal = await Promise.race([tail, sleep(250).then(() => "pending")]);
				const freshSub = await shared.then(v => v + "!");
				({ tailVal, freshSub, seen })
			`, nil)
			m := res.Value.(map[string]any)
			if m["tailVal"] != "ok123" || m["freshSub"] != "ok!" {
				t.Fatalf("%s: tail=%v fresh=%v seen=%v", tc.name, m["tailVal"], m["freshSub"], m["seen"])
			}
			// Direct eval is AST-rewritten to the isolated await guard (so Turn A's
			// shared chain runs 1,2,3 before spin enters), whereas indirect (0, eval)
			// runs unrewritten mid-drain (1,2,entered,3) and relies on
			// recoverDroppedReactions to replay stage 3 cleanly.
			gotSeen := formatSeen(m["seen"].([]any))
			if tc.name == "indirect_eval_async_fn" {
				if gotSeen != "1,2,entered,3" && gotSeen != "1,entered,2,3" {
					t.Fatalf("%s: seen = %q, want 1,2,entered,3 or 1,entered,2,3", tc.name, gotSeen)
				}
			} else if gotSeen != "1,2,3,entered" && gotSeen != "1,2,entered,3" && gotSeen != "1,entered,2,3" {
				t.Fatalf("%s: seen = %q, want 1,2,3,entered (or mid-drain recovery)", tc.name, gotSeen)
			}
			assertChainExecutionOrderAndCounts(t, m["seen"].([]any), true)
		})
	}
}

func formatSeen(items []any) string {
	parts := make([]string, len(items))
	for i, it := range items {
		parts[i] = fmt.Sprint(it)
	}
	return strings.Join(parts, ",")
}

// TestSoftInterrupt_ExplicitA1QueuedA2TailSequencing explicitly guarantees that:
//  1. A1 has ALREADY executed (`first` is fulfilled with "ok1") and A2 is STILL
//     QUEUED in MoeJS's native microtask queue when Turn B interrupts;
//  2. Immediately after MoeJS's dropJobs + ClearInterrupt() (before recovery drains),
//     moejs.PromiseResult proves `first` is Fulfilled("ok1") and `tail` is STILL
//     PromisePending (proving dropJobs actually happened and nothing fabricated tail);
//  3. After recoverDroppedReactions() replays A2, moejs.PromiseResult(tail) becomes
//     Fulfilled("ok123"), `seen` is strictly "1,entered,2,3", and a new subscription
//     on `shared` gets "ok!".
func TestSoftInterrupt_ExplicitA1QueuedA2TailSequencing(t *testing.T) {
	t.Run("direct_PromiseResult_before_and_after_recovery", func(t *testing.T) {
		r, err := NewRuntime(RuntimeOptions{InterruptGrace: 500 * time.Millisecond})
		if err != nil {
			t.Fatalf("NewRuntime: %v", err)
		}
		defer r.Close()

		// Turn 1: install controllable shared Promise and 3-stage chain A1 -> A2 -> tail.
		mustEval(t, r, `
			const seen = [];
			let resolveShared;
			const shared = new Promise(res => { resolveShared = res; });
			const first = shared.then(v => { seen.push(1); return v + "1"; });
			const second = first.then(v => { seen.push(2); return v + "2"; });
			const tail = second.then(v => { seen.push(3); return v + "3"; });
		`, nil)

		// Verify directly on the loop goroutine using raw native r.promiseThen on
		// `shared` so the native microtask queue when resolveShared("ok") runs is:
		//   Job 1: A1 (sets first = "ok1", queues Job 3: A2)
		//   Job 2: Turn 2 raw native subscriber (triggers rt.Interrupt -> dropJobs drops Job 3: A2!)
		// Both A2 (on `first`) and tail (on `second`) are still unfired and tracked!
		var (
			firstStateBefore  moejs.PromiseState
			firstValBefore    string
			secondStateBefore moejs.PromiseState
			tailStateBefore   moejs.PromiseState
			pendingCount      int
		)

		err = r.loop.RunSync(func(vm *moejs.Runtime) {
			rlm := vm.Realm()
			interruptCb := makeHostFunc(rlm, "triggerDropJobs", 1, func(rm *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
				_, _ = runLoopScript(vm, `seen.push("entered");`)
				vm.Interrupt(context.Canceled)
				return moejs.Undefined(), rm.CheckInterrupt()
			})
			sharedObj := getGlobal(rlm, "shared")
			if _, thenErr := rlm.CallObject(r.promiseThen, sharedObj, []moejs.Value{objVal(interruptCb), moejs.Undefined()}); thenErr != nil {
				t.Errorf("attach raw native reaction failed: %v", thenErr)
				return
			}

			rlm.HoldJobs()
			_, execErr := runLoopScript(vm, `resolveShared("ok");`)
			if execErr != nil {
				t.Errorf("resolveShared failed: %v", execErr)
			}
			r.loop.clearExecScopeForDrainOwner(2)
			drainErr := rlm.ReleaseJobs(nil)
			var ie *moejs.InterruptedError
			if !errors.As(drainErr, &ie) {
				t.Errorf("expected *moejs.InterruptedError from ReleaseJobs, got %v", drainErr)
			}
			// ClearInterrupt right after callback unwinds (BEFORE runJobSafe runs recoverDroppedReactions).
			vm.ClearInterrupt()

			// Inspect `first`, `second`, and `tail` directly via moejs.PromiseResult!
			var fv moejs.Value
			var ok bool
			firstStateBefore, fv, ok = moejs.PromiseResult(getGlobal(rlm, "first"))
			if !ok {
				t.Errorf("first is not a Promise")
			} else if fv.IsString() {
				firstValBefore = fv.AsString().GoString()
			}
			secondStateBefore, _, ok = moejs.PromiseResult(getGlobal(rlm, "second"))
			if !ok {
				t.Errorf("second is not a Promise")
			}
			tailStateBefore, _, ok = moejs.PromiseResult(getGlobal(rlm, "tail"))
			if !ok {
				t.Errorf("tail is not a Promise")
			}
			pendingCount = len(r.loop.pendingSubs)
		})
		if err != nil {
			t.Fatalf("RunSync sequencing check: %v", err)
		}

		// Prove A1 already ran, A2 was still queued & dropped by MoeJS, and second/tail were NOT fabricated!
		if firstStateBefore != moejs.PromiseFulfilled || firstValBefore != "ok1" {
			t.Fatalf("before recovery: first = (%v, %q), want (Fulfilled, %q)", firstStateBefore, firstValBefore, "ok1")
		}
		if secondStateBefore != moejs.PromisePending {
			t.Fatalf("before recovery: second = %v, want PromisePending (A2 must still be queued when Turn B interrupts)", secondStateBefore)
		}
		if tailStateBefore != moejs.PromisePending {
			t.Fatalf("before recovery: tail = %v, want PromisePending (dropped A2/tail must not be fabricated)", tailStateBefore)
		}
		if pendingCount < 2 {
			t.Fatalf("before recovery: pendingSubs count = %d, want >= 2 (A2 and tail tracked for recovery)", pendingCount)
		}

		// After RunSync exited runJobSafe, recoverDroppedReactions() queued A2 -> tail onto awaitJobs.
		// Inspect tail via moejs.PromiseResult AND verify new subscription via Eval!
		var (
			tailStateAfter moejs.PromiseState
			tailValAfter   string
		)
		res := mustEval(t, r, `
			const tailVal = await Promise.race([tail, sleep(200).then(() => "pending")]);
			const freshSub = await shared.then(v => v + "!");
			({ tailVal, freshSub, seen })
		`, nil)
		if err := r.loop.RunSync(func(vm *moejs.Runtime) {
			st, v, ok := moejs.PromiseResult(getGlobal(vm.Realm(), "tail"))
			if !ok {
				t.Errorf("tail not a Promise after recovery")
				return
			}
			tailStateAfter = st
			if v.IsString() {
				tailValAfter = v.AsString().GoString()
			}
		}); err != nil {
			t.Fatalf("RunSync post-recovery check: %v", err)
		}

		if tailStateAfter != moejs.PromiseFulfilled || tailValAfter != "ok123" {
			t.Fatalf("after recovery: PromiseResult(tail) = (%v, %q), want (Fulfilled, %q)", tailStateAfter, tailValAfter, "ok123")
		}
		m := res.Value.(map[string]any)
		if m["tailVal"] != "ok123" || m["freshSub"] != "ok!" {
			t.Fatalf("post-recovery eval mismatch: %+v", m)
		}
		if gotSeen := formatSeen(m["seen"].([]any)); gotSeen != "1,entered,2,3" {
			t.Fatalf("seen = %q, want %q", gotSeen, "1,entered,2,3")
		}
	})

	t.Run("anonymous_chain_survives_GC_during_spin", func(t *testing.T) {
		r, err := NewRuntime(RuntimeOptions{InterruptGrace: 500 * time.Millisecond})
		if err != nil {
			t.Fatalf("NewRuntime: %v", err)
		}
		defer r.Close()

		// Anonymous intermediate Promises (no `first` or `second` global variables!).
		mustEval(t, r, sharedChainSetupJS(true, true), nil)

		entered := make(chan struct{})
		var once sync.Once
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)

		arm := NewSyncFunc("arm", func(_ context.Context, _ []any) (any, error) {
			once.Do(func() { close(entered) })
			return nil, nil
		})
		go func() {
			select {
			case <-entered:
				// Force multiple Go GC cycles while Turn 2 is spinning AFTER A1 resolved
				// the anonymous intermediate Promise p1 and BEFORE dropJobs/recovery!
				for range 5 {
					runtime.GC()
				}
				cancel(context.DeadlineExceeded)
			case <-ctx.Done():
			}
		}()

		_, err = r.Eval(ctx, `
			const task = (0, eval)("(async (p, seen, arm) => { await p; seen.push('entered'); arm(); while (true) {} })")(shared, seen, inputs.arm);
			start();
			await task;
		`, map[string]any{"arm": arm})
		var ev *EvalError
		if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted || ev.Stuck {
			t.Fatalf("expected non-stuck ErrKindInterrupted, got %+v", err)
		}

		res := mustEval(t, r, `
			const tailVal = await Promise.race([tail, sleep(200).then(() => "pending")]);
			const freshSub = await shared.then(v => v + "!");
			({ tailVal, freshSub, seen })
		`, nil)
		m := res.Value.(map[string]any)
		if m["tailVal"] != "ok123" || m["freshSub"] != "ok!" {
			t.Fatalf("anonymous chain lost under GC pressure: %+v", m)
		}
		assertChainExecutionOrderAndCounts(t, m["seen"].([]any), true)
		if gotSeen := formatSeen(m["seen"].([]any)); gotSeen != "1,2,entered,3" && gotSeen != "1,entered,2,3" {
			t.Fatalf("anonymous chain seen = %q, want 1,2,entered,3 or 1,entered,2,3", gotSeen)
		}
	})

	t.Run("tracked_shared_batch_preserves_FIFO_order", func(t *testing.T) {
		r, err := NewRuntime(RuntimeOptions{InterruptGrace: 500 * time.Millisecond})
		if err != nil {
			t.Fatalf("NewRuntime: %v", err)
		}
		defer r.Close()

		// Turn 1 registers `first` -> `chain`, and registers `last` via Turn 1's own
		// timer so `last` belongs to Turn 1 (after Turn 2 subscribes, before settlement!).
		mustEval(t, r, `
			let startTimer;
			const gate = new Promise(res => { startTimer = res; });
			let release;
			const shared = new Promise(res => { release = res; });
			const events = [];
			const first = shared.then(v => { events.push("first"); return v; })
				.then(v => { events.push("chain"); return v + "1"; });
			const last = gate.then(() => {
				const p = shared.then(v => { events.push("last"); return v + "2"; });
				setTimeout(() => release("ok"), 0);
				return p;
			});
		`, nil)

		entered := make(chan struct{})
		var once sync.Once
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)

		arm := NewSyncFunc("arm", func(_ context.Context, _ []any) (any, error) {
			once.Do(func() { close(entered) })
			return nil, nil
		})
		go func() {
			select {
			case <-entered:
				time.Sleep(2 * time.Millisecond)
				cancel(context.DeadlineExceeded)
			case <-ctx.Done():
			}
		}()

		// Turn 2 subscribes BEFORE `last`, then triggers `startTimer()` so Turn 1 attaches
		// `last` on `shared` and settles `shared` on the next timer tick.
		// FIFO order must be: first -> entered (interrupts!) -> last -> chain!
		_, err = r.Eval(ctx, `
			const sub2 = shared.then(() => {
				events.push("entered");
				try {
					inputs.arm();
					while (true) {}
				} catch {
					events.push("caught");
				} finally {
					events.push("finally");
				}
			}).catch(() => events.push("resumed"));
			startTimer();
			await sub2;
		`, map[string]any{"arm": arm})
		var ev *EvalError
		if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted || ev.Stuck {
			t.Fatalf("expected non-stuck ErrKindInterrupted, got %+v", err)
		}

		res := mustEval(t, r, `[await first, await last, await shared, ...events].join("|")`, nil)
		if res.Value != "ok1|ok2|ok|first|entered|last|chain" {
			t.Fatalf("shared batch FIFO order = %v, want %q", res.Value, "ok1|ok2|ok|first|entered|last|chain")
		}
	})
}

// TestSoftInterrupt_WaitingStateCancelBeforeSettlement verifies cooperative
// cancellation while waiting BEFORE settlement across rewritten await, explicit
// .then, eval explicit .then, direct eval native await, and indirect eval native
// await:
//   - Canceled turn triggers STRICTLY 0 real host operations (sync & async stubs)
//   - Pure-JS `late` writes are recorded and verified separately
//   - Shared chain completes ok123 and window remains fully usable for Turn C.
func TestSoftInterrupt_WaitingStateCancelBeforeSettlement(t *testing.T) {
	cases := []struct {
		name             string
		code             string
		expectPureJSLate bool // untracked eval native await bypasses AST rewrite -> pure JS late write may occur, but 0 host ops!
	}{
		{
			name:             "top_level_await",
			code:             `await shared; lateWrites.push("late"); inputs.syncOp(); await inputs.asyncOp();`,
			expectPureJSLate: false,
		},
		{
			name:             "explicit_then",
			code:             `await shared.then(() => { lateWrites.push("late"); inputs.syncOp(); return inputs.asyncOp(); });`,
			expectPureJSLate: false,
		},
		{
			name:             "eval_explicit_then",
			code:             `await eval("shared.then(() => { lateWrites.push('late'); inputs.syncOp(); return inputs.asyncOp(); })");`,
			expectPureJSLate: false,
		},
		{
			name:             "direct_eval_native_await",
			code:             `await eval("(async () => { await shared; lateWrites.push('late'); try { inputs.syncOp(); } catch {} try { await inputs.asyncOp(); } catch {} })()");`,
			expectPureJSLate: false,
		},
		{
			name:             "indirect_eval_native_await",
			code:             `await (0, eval)("(async (p, late, sOp, aOp) => { await p; late.push('late'); try { sOp(); } catch {} try { await aOp(); } catch {} })")(shared, lateWrites, inputs.syncOp, inputs.asyncOp);`,
			expectPureJSLate: true,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			r, err := NewRuntime(RuntimeOptions{InterruptGrace: 500 * time.Millisecond})
			if err != nil {
				t.Fatalf("NewRuntime: %v", err)
			}
			defer r.Close()

			// Turn 1: create unsettled shared Promise and chain.
			mustEval(t, r, `
				const seen = [];
				const lateWrites = [];
				let release;
				const shared = new Promise(res => { release = res; });
				const tail = shared
					.then(v => { seen.push(1); return v + "1"; })
					.then(v => { seen.push(2); return v + "2"; })
					.then(v => { seen.push(3); return v + "3"; });
			`, nil)

			var turnBSyncCalls atomic.Int32
			var turnBAsyncCalls atomic.Int32
			syncStub := NewSyncFunc("syncOp", func(_ context.Context, _ []any) (any, error) {
				turnBSyncCalls.Add(1)
				return "bad-sync", nil
			})
			asyncStub := NewFunc("asyncOp", func(_ context.Context, _ []any) (any, error) {
				turnBAsyncCalls.Add(1)
				return "bad-async", nil
			})

			// Turn 2: wait on unsettled shared Promise and time out cooperatively BEFORE settlement.
			turnBCtx, turnBCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer turnBCancel()
			_, err = r.Eval(turnBCtx, tc.code, map[string]any{
				"syncOp":  syncStub,
				"asyncOp": asyncStub,
			})
			var ev *EvalError
			if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted || ev.Stuck {
				t.Fatalf("%s: Turn B expected cooperative soft timeout, got %+v", tc.name, err)
			}

			// Verify cooperative waiting-state cancel did NOT force a VM interrupt!
			stAfterB, err := r.Stats()
			if err != nil {
				t.Fatalf("%s: Stats after Turn B: %v", tc.name, err)
			}
			if stAfterB.Interrupts != 0 {
				t.Fatalf("%s: cooperative waiting cancel should not call rt.Interrupt, got Interrupts=%d", tc.name, stAfterB.Interrupts)
			}

			// Turn C: settle shared, verify Turn 1's chain completes, verify Turn B performed
			// 0 real host ops, record pure-JS late writes separately, and verify Turn C works!
			var turnCSyncCalls atomic.Int32
			var turnCAsyncCalls atomic.Int32
			resC := mustEval(t, r, `
				release("ok");
				const tailVal = await Promise.race([tail, sleep(200).then(() => "pending")]);
				await sleep(15);
				const freshSub = await shared.then(v => v + "!");
				const c1 = inputs.cSync();
				const c2 = await inputs.cAsync();
				({ tailVal, freshSub, seen, lateCount: lateWrites.length, c1, c2 })
			`, map[string]any{
				"cSync": NewSyncFunc("cSync", func(_ context.Context, _ []any) (any, error) {
					turnCSyncCalls.Add(1)
					return "turnC-sync-ok", nil
				}),
				"cAsync": NewFunc("cAsync", func(_ context.Context, _ []any) (any, error) {
					turnCAsyncCalls.Add(1)
					return "turnC-async-ok", nil
				}),
			})

			if turnBSyncCalls.Load() != 0 || turnBAsyncCalls.Load() != 0 {
				t.Fatalf("%s: canceled Turn B triggered real host ops: sync=%d async=%d (want 0, 0)",
					tc.name, turnBSyncCalls.Load(), turnBAsyncCalls.Load())
			}
			m := resC.Value.(map[string]any)
			if m["tailVal"] != "ok123" || m["freshSub"] != "ok!" || m["c1"] != "turnC-sync-ok" || m["c2"] != "turnC-async-ok" {
				t.Fatalf("%s: Turn C mismatch: %+v", tc.name, m)
			}
			if turnCSyncCalls.Load() != 1 || turnCAsyncCalls.Load() != 1 {
				t.Fatalf("%s: Turn C host calls = (%d, %d), want (1, 1)", tc.name, turnCSyncCalls.Load(), turnCAsyncCalls.Load())
			}
			assertChainExecutionOrderAndCounts(t, m["seen"].([]any), false)

			lateCount := m["lateCount"].(int64)
			if !tc.expectPureJSLate && lateCount != 0 {
				t.Fatalf("%s: expected 0 pure-JS late writes, got %d", tc.name, lateCount)
			}
			t.Logf("%s: hostOps=(sync:%d,async:%d) pureJSLate=%d tail=%v turnC=ok",
				tc.name, turnBSyncCalls.Load(), turnBAsyncCalls.Load(), lateCount, m["tailVal"])
		})
	}
}

// TestSoftInterrupt_EdgeCases covers critical edge cases:
//  1. Canceled derived Promise (ordinary & subclass) awaited by another turn stays pending
//  2. Repeated CancelScope / BeginInterrupt / EndInterrupt on the same turn is idempotent
//  3. Concurrent cancel vs settlement race never drops Turn 1's chain or hangs
//  4. Forced CPU infinite loop (`while (true) {}`) + late timeout/interrupt callback racing
//     against Turn C submission never poisons Turn C
//  5. Deferred escalation when Turn 1's A1 runs during Turn 2's BeginInterrupt before eval spins
//  6. Normal Close() during active spin, timers, and pending chains exits cleanly with 0 leaks.
func TestSoftInterrupt_EdgeCases(t *testing.T) {
	t.Run("canceled_derived_promise_awaited_by_another_turn", func(t *testing.T) {
		r, err := NewRuntime(RuntimeOptions{InterruptGrace: 500 * time.Millisecond})
		if err != nil {
			t.Fatalf("NewRuntime: %v", err)
		}
		defer r.Close()

		// Turn 1: create shared ordinary Promise and shared Derived subclass Promise.
		mustEval(t, r, `
			class Derived extends Promise {}
			let relOrd, relSub;
			const sharedOrd = new Promise(res => { relOrd = res; });
			const sharedSub = new Derived(res => { relSub = res; });
			const ran = [];
			const keepOrd = sharedOrd.then(v => v + "1");
			const keepSub = sharedSub.then(v => v + "1");
		`, nil)

		// Turn 2: derive promises from both and cancel cooperatively BEFORE settlement.
		ctx2, cancel2 := context.WithTimeout(context.Background(), 15*time.Millisecond)
		defer cancel2()
		_, err = r.Eval(ctx2, `
			var canceledOrd, canceledSub;
			canceledOrd = sharedOrd.then(v => { ran.push("ord"); return v + "2"; });
			canceledSub = sharedSub.then(v => { ran.push("sub"); return v + "2"; });
			await canceledOrd;
		`, nil)
		var ev *EvalError
		if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted || ev.Stuck {
			t.Fatalf("Turn 2 expected soft timeout, got %+v", err)
		}

		// Turn 3: settle sources and await Turn 2's canceled derived promises -> both MUST
		// stay pending (never fabricated or spuriously rejected), while Turn 1's chains complete.
		res3 := mustEval(t, r, `
			relOrd("ok");
			relSub("ok");
			const ordRace = await Promise.race([canceledOrd, sleep(40).then(() => "pending")]);
			const subRace = await Promise.race([canceledSub, sleep(40).then(() => "pending")]);
			const k1 = await keepOrd;
			const k2 = await keepSub;
			const freshOrd = await sharedOrd.then(v => v + "!");
			const freshSub = await sharedSub.then(v => v + "!");
			({ ordRace, subRace, k1, k2, freshOrd, freshSub, ran })
		`, nil)
		m := res3.Value.(map[string]any)
		if m["ordRace"] != "pending" || m["subRace"] != "pending" {
			t.Fatalf("canceled derived promises did not stay pending: %+v", m)
		}
		if m["k1"] != "ok1" || m["k2"] != "ok1" || m["freshOrd"] != "ok!" || m["freshSub"] != "ok!" {
			t.Fatalf("shared sources damaged after canceled derived promise: %+v", m)
		}
		if len(m["ran"].([]any)) != 0 {
			t.Fatalf("canceled Turn 2 callbacks executed: %v", m["ran"])
		}
	})

	t.Run("repeated_cancel_on_same_turn_is_idempotent", func(t *testing.T) {
		r, err := NewRuntime(RuntimeOptions{InterruptGrace: 500 * time.Millisecond})
		if err != nil {
			t.Fatalf("NewRuntime: %v", err)
		}
		defer r.Close()

		mustEval(t, r, `const shared = new Promise(() => {});`, nil)

		ready := make(chan struct{})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var evalErr error
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, evalErr = r.Eval(ctx, `
				setTimeout(() => {}, 10000);
				shared.then(() => {});
				inputs.ready();
				await shared;
			`, map[string]any{
				"ready": NewSyncFunc("ready", func(_ context.Context, _ []any) (any, error) {
					close(ready)
					return nil, nil
				}),
			})
		}()

		<-ready
		// Hammer repeated cancels, CancelScope, and Begin/EndInterrupt concurrently on scope 2.
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				cancel()
				r.loop.CancelScope(2)
				tok := r.loop.BeginInterruptForScope(2, context.Canceled)
				r.loop.EndInterrupt(tok, 200*time.Millisecond)
			}()
		}
		wg.Wait()
		<-done

		var ev *EvalError
		if !errors.As(evalErr, &ev) || ev.Kind != ErrKindInterrupted || ev.Stuck {
			t.Fatalf("expected non-stuck ErrKindInterrupted, got %+v", evalErr)
		}

		// Verify counters are clean (no underflow, no lingering timers) and next turn succeeds.
		if timers := r.loop.ActiveTimers(); timers != 0 {
			t.Fatalf("ActiveTimers = %d, want 0", timers)
		}
		r.loop.mu.Lock()
		pendingReacts := r.loop.pendingReactions
		r.loop.mu.Unlock()
		if pendingReacts != 0 {
			t.Fatalf("pendingReactions = %d, want 0", pendingReacts)
		}
		if got := mustEval(t, r, `21 * 2`, nil); got.Value != int64(42) {
			t.Fatalf("post-repeated-cancel turn = %+v, want 42", got)
		}
	})

	t.Run("cancel_vs_settlement_race", func(t *testing.T) {
		for iter := range 30 {
			r, err := NewRuntime(RuntimeOptions{InterruptGrace: 500 * time.Millisecond})
			if err != nil {
				t.Fatalf("iter %d NewRuntime: %v", iter, err)
			}

			mustEval(t, r, `
				const seen = [];
				let release;
				const shared = new Promise(res => { release = res; });
				const tail = shared
					.then(v => { seen.push(1); return v + "1"; })
					.then(v => { seen.push(2); return v + "2"; })
					.then(v => { seen.push(3); return v + "3"; });
			`, nil)

			var canceled atomic.Bool
			var hostAfterCancel atomic.Int32
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			// Race settlement from loop goroutine directly against Turn 2 cancellation.
			subscribed := make(chan struct{})
			markSub := NewSyncFunc("markSub", func(_ context.Context, _ []any) (any, error) {
				close(subscribed)
				return nil, nil
			})
			probeOp := NewSyncFunc("probeOp", func(_ context.Context, _ []any) (any, error) {
				if canceled.Load() {
					hostAfterCancel.Add(1)
				}
				return "ok", nil
			})

			evalDone := make(chan error, 1)
			go func() {
				_, e := r.Eval(ctx, `
					const p = shared.then(() => { inputs.probeOp(); });
					inputs.markSub();
					await p;
				`, map[string]any{"markSub": markSub, "probeOp": probeOp})
				evalDone <- e
			}()

			<-subscribed
			// Fire settlement and cancellation concurrently!
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				r.loop.RunOnLoop(func(vm *moejs.Runtime) {
					_, _ = runLoopScript(vm, `release("ok");`)
				})
			}()
			go func() {
				defer wg.Done()
				if iter%2 == 1 {
					runtime.Gosched()
				}
				canceled.Store(true)
				cancel()
			}()
			wg.Wait()

			turnBErr := <-evalDone
			if turnBErr != nil {
				var ev *EvalError
				if !errors.As(turnBErr, &ev) || ev.Kind != ErrKindInterrupted || ev.Stuck {
					r.Close()
					t.Fatalf("iter %d: unexpected Turn B error: %+v", iter, turnBErr)
				}
			}

			// Regardless of race outcome, Turn 1's tail MUST settle to "ok123" cleanly!
			res3 := mustEval(t, r, `
				const tailVal = await Promise.race([tail, sleep(200).then(() => "pending")]);
				const freshSub = await shared.then(v => v + "!");
				({ tailVal, freshSub, seen })
			`, nil)
			r.Close()

			m, ok := res3.Value.(map[string]any)
			if !ok {
				t.Fatalf("iter %d: unexpected res3=%+v (type %T)", iter, res3, res3.Value)
			}
			if m["tailVal"] != "ok123" || m["freshSub"] != "ok!" {
				t.Fatalf("iter %d: race broke shared chain: %+v", iter, m)
			}
			assertChainExecutionOrderAndCounts(t, m["seen"].([]any), false)
		}
	})

	t.Run("cpu_infinite_loop_and_late_interrupt_never_poisons_turn_c", func(t *testing.T) {
		r, err := NewRuntime(RuntimeOptions{InterruptGrace: 500 * time.Millisecond})
		if err != nil {
			t.Fatalf("NewRuntime: %v", err)
		}
		defer r.Close()

		mustEval(t, r, `let counter = 0;`, nil)

		for round := range 8 {
			// Real wall-clock context.WithTimeout on an unconditional CPU infinite loop.
			spinCtx, spinCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			var spinScope int64
			_, err := r.EvalWithOptions(spinCtx, `while (true) {}`, nil, EvalOptions{
				OnLogScopeStart: func(scopeID int64) { spinScope = scopeID },
			})
			spinCancel()

			var ev *EvalError
			if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted || ev.Stuck {
				t.Fatalf("round %d: expected non-stuck forced CPU interrupt, got %+v", round, err)
			}

			// Race a LATE timeout/interrupt callback for finished Turn B (`spinScope`)
			// right against Turn C's active JS execution AND microtask/eval drain!
			turnCRunning := make(chan struct{})
			lateDone := make(chan struct{})
			go func(staleScope int64) {
				defer close(lateDone)
				<-turnCRunning
				r.loop.CancelScope(staleScope)
				tok := r.loop.BeginInterruptForScope(staleScope, context.DeadlineExceeded)
				r.loop.EndInterrupt(tok, 100*time.Millisecond)
			}(spinScope)

			resC := mustEval(t, r, `
				inputs.notifyRunning();
				let sum = 0;
				for (let i = 0; i < 5000; i++) { sum += i; }
				const evalVal = await eval("(async () => { await Promise.resolve(); return 7; })()");
				counter += 1;
				({ sum, evalVal, counter })
			`, map[string]any{
				"notifyRunning": NewSyncFunc("notifyRunning", func(_ context.Context, _ []any) (any, error) {
					close(turnCRunning)
					return nil, nil
				}),
			})
			<-lateDone

			m := resC.Value.(map[string]any)
			if m["sum"] != int64(12497500) || m["evalVal"] != int64(7) || m["counter"] != int64(round+1) {
				t.Fatalf("round %d: Turn C poisoned by late interrupt: %+v", round, m)
			}
		}

		st, err := r.Stats()
		if err != nil || st.Interrupts < 8 {
			t.Fatalf("expected >= 8 forced CPU interrupts recorded, got stats=%+v err=%v", st, err)
		}
	})

	t.Run("deferred_escalation_when_A1_active_during_BeginInterrupt_then_eval_spins", func(t *testing.T) {
		r, err := NewRuntime(RuntimeOptions{InterruptGrace: 500 * time.Millisecond})
		if err != nil {
			t.Fatalf("NewRuntime: %v", err)
		}
		defer r.Close()

		// Turn 1: A1 triggers Turn 2's cancellation WHILE A1 (scope 1) is actively executing!
		// Then A1 finishes and Turn 2's untracked eval immediately enters `while (true) {}`.
		// EndInterrupt's bounded escalation must interrupt Turn 2's spin without harming A1,
		// then recoverDroppedReactions must complete A2 -> tail = "ok123".
		var cancelTurn2 context.CancelCauseFunc
		var cancelMu sync.Mutex
		mustEval(t, r, `
			const seen = [];
			let start;
			const shared = new Promise(res => { start = () => res("ok"); });
			const first = shared.then(v => {
				seen.push(1);
				inputs.fireTurn2CancelDuringA1();
				return v + "1";
			});
			const tail = first
				.then(v => { seen.push(2); return v + "2"; })
				.then(v => { seen.push(3); return v + "3"; });
		`, map[string]any{
			"fireTurn2CancelDuringA1": NewSyncFunc("fireTurn2CancelDuringA1", func(_ context.Context, _ []any) (any, error) {
				cancelMu.Lock()
				fn := cancelTurn2
				cancelMu.Unlock()
				if fn != nil {
					fn(context.DeadlineExceeded)
					// Give watcher goroutine a beat to run BeginInterruptForScope(2) while runningScope == 1!
					time.Sleep(5 * time.Millisecond)
				}
				return nil, nil
			}),
		})

		ctx2, c2 := context.WithCancelCause(context.Background())
		defer c2(nil)
		cancelMu.Lock()
		cancelTurn2 = c2
		cancelMu.Unlock()

		_, err = r.Eval(ctx2, `
			const task = (0, eval)("(async (p, seen) => { await p; seen.push('entered'); while (true) {} })")(shared, seen);
			start();
			await task;
		`, nil)
		var ev *EvalError
		if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted || ev.Stuck {
			t.Fatalf("expected non-stuck ErrKindInterrupted via bounded escalation, got %+v", err)
		}

		res3 := mustEval(t, r, `
			const tailVal = await Promise.race([tail, sleep(250).then(() => "pending")]);
			const freshSub = await shared.then(v => v + "!");
			({ tailVal, freshSub, seen })
		`, nil)
		m := res3.Value.(map[string]any)
		if m["tailVal"] != "ok123" || m["freshSub"] != "ok!" {
			t.Fatalf("deferred escalation broke shared chain: %+v", m)
		}
		assertChainExecutionOrderAndCounts(t, m["seen"].([]any), true)
		if gotSeen := formatSeen(m["seen"].([]any)); gotSeen != "1,2,entered,3" && gotSeen != "1,entered,2,3" {
			t.Fatalf("deferred escalation seen = %q, want 1,2,entered,3 or 1,entered,2,3", gotSeen)
		}
	})

	t.Run("interrupt_inside_then_does_not_leak_internalThenDepth_or_nativeThenWrap", func(t *testing.T) {
		r, err := NewRuntime(RuntimeOptions{InterruptGrace: 500 * time.Millisecond})
		if err != nil {
			t.Fatalf("NewRuntime: %v", err)
		}
		defer r.Close()

		// Interrupt inside a custom Symbol.species getter during non-ordinary
		// Promise.prototype.then (which skips JS finally) AND inside ordinary .then.
		entered := make(chan struct{})
		var once sync.Once
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		arm := NewSyncFunc("arm", func(_ context.Context, _ []any) (any, error) {
			once.Do(func() { close(entered) })
			return nil, nil
		})
		go func() {
			select {
			case <-entered:
				time.Sleep(2 * time.Millisecond)
				cancel(context.DeadlineExceeded)
			case <-ctx.Done():
			}
		}()

		_, err = r.Eval(ctx, `
			class SpinSub extends Promise {
				static get [Symbol.species]() {
					inputs.arm();
					while (true) {}
				}
			}
			SpinSub.resolve(1).then(() => 2);
		`, map[string]any{"arm": arm})
		var ev *EvalError
		if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted || ev.Stuck {
			t.Fatalf("expected non-stuck ErrKindInterrupted in Symbol.species getter, got %+v", err)
		}

		// Subsequent turn's new Promise / Promise.race must behave completely normally
		// (must NOT return resolvedZero/undefined or attach stale nativeThenWrap).
		res := mustEval(t, r, `
			const p = new Promise(res => setTimeout(() => res("fresh-ok"), 5));
			const raced = await Promise.race([p, sleep(200).then(() => "timeout")]);
			const chained = await p.then(v => v + "!");
			({ raced, chained })
		`, nil)
		m := res.Value.(map[string]any)
		if m["raced"] != "fresh-ok" || m["chained"] != "fresh-ok!" {
			t.Fatalf("post-interrupt Promise construction corrupted: %+v", m)
		}
	})

	t.Run("normal_close_with_active_spin_timers_and_pending_chains", func(t *testing.T) {
		runtime.GC()
		baseline := runtime.NumGoroutine()

		r, err := NewRuntime(RuntimeOptions{InterruptGrace: 300 * time.Millisecond})
		if err != nil {
			t.Fatalf("NewRuntime: %v", err)
		}

		mustEval(t, r, `
			const shared = new Promise(() => {});
			const pendingChain = shared.then(v => { return v + "1"; }).then(v => { return v + "2"; });
			setTimeout(() => {}, 60000);
			setInterval(() => {}, 10);
		`, nil)

		spinStarted := make(chan struct{})
		hostStarted := make(chan struct{})
		hostCanceled := make(chan struct{})
		evalCtx, evalCancel := context.WithCancel(context.Background())
		defer evalCancel()
		evalDone := make(chan error, 1)
		go func() {
			_, e := r.Eval(evalCtx, `
				const p = inputs.slow();
				inputs.started();
				while (true) {}
			`, map[string]any{
				"started": NewSyncFunc("started", func(_ context.Context, _ []any) (any, error) {
					close(spinStarted)
					return nil, nil
				}),
				"slow": NewFunc("slow", func(ctx context.Context, _ []any) (any, error) {
					close(hostStarted)
					<-ctx.Done()
					close(hostCanceled)
					return nil, ctx.Err()
				}),
			})
			evalDone <- e
		}()

		<-hostStarted
		<-spinStarted
		if exited := r.CloseTimeout(2 * time.Second); !exited {
			t.Fatalf("CloseTimeout returned false while spin + timers + pending chains active")
		}
		evalCancel()
		// Idempotent second Close.
		r.Close()

		select {
		case e := <-evalDone:
			if !errors.Is(e, ErrRuntimeClosed) {
				t.Fatalf("Eval during Close returned %v, want ErrRuntimeClosed", e)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("Eval did not return after Close")
		}
		select {
		case <-hostCanceled:
		case <-time.After(2 * time.Second):
			t.Fatalf("async host call did not observe cancellation on Close")
		}
		if r.loop.ActiveTimers() != 0 {
			t.Fatalf("ActiveTimers after Close = %d, want 0", r.loop.ActiveTimers())
		}
		if act := r.Activity(); act.State != "stopped" || act.Timers != 0 || act.PendingCalls != 0 {
			t.Fatalf("Activity after Close = %+v, want stopped with 0 timers/calls", act)
		}
		if _, err := r.Eval(context.Background(), `1 + 1`, nil); !errors.Is(err, ErrRuntimeClosed) {
			t.Fatalf("Eval after Close = %v, want ErrRuntimeClosed", err)
		}
		waitForGoroutines(t, baseline, 4)
	})
}
