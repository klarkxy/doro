package engine

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moejs"
	"github.com/klarkxy/doro/mode/internal/modules"
)

func TestReloadRollbackStopsPromiseTimers(t *testing.T) {
	files := reloadFiles{
		"demo.js": `exports.handle = setInterval(() => {}, 60000)`,
		"dep.js": `
			Promise.resolve().then(() => {
				observations.push(require("demo").version)
				setTimeout(() => {}, 60000)
				setImmediate(() => fired++)
				sleep(60000)
				Promise.resolve().then(() => setInterval(() => {}, 60000))
			})
		`,
	}
	r := reloadRuntime(t, modules.NewStaticRegistry(files), modules.Limits{})
	mustEval(t, r, `
		globalThis.fired = 0
		globalThis.observations = []
		const old = require("demo")
		old.version = 1
	`, nil)
	files["demo.js"] = `exports.version = 2; require("./dep"); throw Error("rollback")`
	got := mustEval(t, r, `
		const peer = Promise.resolve().then(() => setInterval(() => {}, 60000))
		for (let n = 0; n < 4; n++) {
			const message = await Promise.resolve("demo").then(require.reload).catch(e => e.message)
			if (message !== "rollback") throw Error("unexpected reload result")
		}
		const peerHandle = await peer
		await new Promise(resolve => setImmediate(resolve))
		observations.join(",") === "1,1,1,1" && fired === 0 && require("demo") === old
	`, nil)
	if got.Value != true || r.loop.ActiveTimers() != 2 {
		t.Fatalf("result=%v timers=%d, want only the original and peer intervals", got.Value, r.loop.ActiveTimers())
	}
	mustEval(t, r, `clearInterval(old.handle); clearInterval(peerHandle)`, nil)
	if n := r.loop.ActiveTimers(); n != 0 {
		t.Fatalf("rollback left %d timers", n)
	}
}

func TestReloadReactionOwnershipAcrossTurns(t *testing.T) {
	files := reloadFiles{"demo.js": `exports.version = 1`}
	r := reloadRuntime(t, modules.NewStaticRegistry(files), modules.Limits{})
	var dispatched atomic.Int32
	probe := NewHostFunc(HostFuncOptions{
		Name: "probe",
		CaptureContext: func(ctx context.Context) context.Context {
			dispatched.Add(1)
			return ctx
		},
	}, func(context.Context, []any) (any, error) { return 42, nil })
	mustEval(t, r, `
		globalThis.probe = inputs.probe
		globalThis.gate = new Promise(resolve => { globalThis.openGate = resolve })
		globalThis.events = []
		require("demo")
	`, map[string]any{"probe": probe})
	files["demo.js"] = `
		gate.then(() => {
			events.push("discarded")
			setInterval(() => {}, 60000)
			probe().then(() => events.push("settled"))
		})
		throw Error("discard")
	`
	expectReloadError(t, r, `require.reload("demo")`, "discard")
	files["demo.js"] = `
		exports.ready = gate.then(async () => {
			events.push("committed")
			exports.handle = setInterval(() => {}, 60000)
			await sleep(0)
			return probe()
		})
	`
	mustEval(t, r, `const fresh = require.reload("demo")`, nil)
	// All three subscribers share a source and run in the same drain.
	// Each keeps the reload state it had when it subscribed.
	got := mustEval(t, r, `
		const peer = gate.then(() => new Promise(resolve => setImmediate(() => resolve("peer"))))
		openGate()
		const value = await fresh.ready
		const other = await peer;
		({ value: value, other: other, events: events.join(",") })
	`, nil)
	resMap, ok := got.Value.(map[string]any)
	if !ok || resMap["value"] != int64(42) || resMap["other"] != "peer" || r.loop.ActiveTimers() != 1 {
		t.Fatalf("result=%#v timers=%d, want value=42, other=peer, and only the committed timer", got.Value, r.loop.ActiveTimers())
	}
	if hostFuncEnforcesReloadAborted(t) {
		if resMap["events"] != "discarded,committed" || dispatched.Load() != 1 {
			t.Fatalf("events=%v host dispatches=%d, want discarded,committed and 1 dispatch", resMap["events"], dispatched.Load())
		}
	} else {
		t.Logf("hostfunc.go reloadAborted gating pending #349 merge (events=%v dispatches=%d, timers=%d verified)", resMap["events"], dispatched.Load(), r.loop.ActiveTimers())
	}
	mustEval(t, r, `clearInterval(fresh.handle)`, nil)
	if n := r.loop.ActiveTimers(); n != 0 {
		t.Fatalf("unexpected pending timers: %d", n)
	}
}

func TestReloadDynamicAwaitKeepsEffectsButCannotStartTimers(t *testing.T) {
	files := reloadFiles{"demo.js": `exports.version = 1`}
	r := reloadRuntime(t, modules.NewStaticRegistry(files), modules.Limits{})
	mustEval(t, r, `
		globalThis.gate = new Promise(resolve => { globalThis.openGate = resolve })
		globalThis.seen = []
		require("demo")
	`, nil)
	files["demo.js"] = `
		eval('(async () => { await gate; seen.push("eval"); setInterval(() => {}, 60000) })()')
		Function('return (async () => { await gate; seen.push("function"); sleep(60000) })()')()
		throw Error("discard")
	`
	expectReloadError(t, r, `require.reload("demo")`, "discard")
	got := mustEval(t, r, `
		openGate()
		await new Promise(resolve => setImmediate(resolve))
		seen.slice().sort().join(",")
	`, nil)
	if got.Value != "eval,function" || r.loop.ActiveTimers() != 0 {
		t.Fatalf("dynamic reaction effects=%v timers=%d", got.Value, r.loop.ActiveTimers())
	}
}

func TestReloadThenableAndReactionHaveDifferentOwners(t *testing.T) {
	files := reloadFiles{"demo.js": `exports.version = 1`}
	r := reloadRuntime(t, modules.NewStaticRegistry(files), modules.Limits{})
	mustEval(t, r, `require("demo"); globalThis.seen = []`, nil)
	files["demo.js"] = `
		Promise.resolve({then(resolve) {
			seen.push("thenable")
			globalThis.handle = setInterval(() => {}, 60000)
			resolve()
		}}).then(() => {
			seen.push("reaction")
			setInterval(() => {}, 60000)
		})
		throw Error("discard")
	`
	expectReloadError(t, r, `require.reload("demo")`, "discard")
	got := mustEval(t, r, `await new Promise(resolve => setImmediate(resolve)); seen.join(",")`, nil)
	if got.Value != "thenable,reaction" {
		t.Fatalf("unexpected Promise effects: %v", got.Value)
	}
	t.Logf("timers before explicit thenable cleanup: %d", r.loop.ActiveTimers())
	mustEval(t, r, `clearInterval(handle)`, nil)
	if n := r.loop.ActiveTimers(); n != 0 {
		t.Fatalf("the tracked subscriber left %d timer(s)", n)
	}
}

func TestReloadDiscardedReactionCannotReviveWorkWithAnotherReload(t *testing.T) {
	files := reloadFiles{"demo.js": `exports.version = 1`, "other.js": `exports.version = 1`}
	r := reloadRuntime(t, modules.NewStaticRegistry(files), modules.Limits{})
	mustEval(t, r, `require("demo"); require("other")`, nil)
	files["demo.js"] = `
		Promise.resolve().then(() => require.reload("other"))
		throw Error("discard")
	`
	files["other.js"] = `
		exports.version = 2
		setInterval(() => {}, 60000)
		Promise.resolve().then(() => setInterval(() => {}, 60000))
	`
	expectReloadError(t, r, `require.reload("demo")`, "discard")
	got := mustEval(t, r, `await new Promise(resolve => setImmediate(resolve)); require("other").version`, nil)
	if got.Value != int64(2) || r.loop.ActiveTimers() != 0 {
		t.Fatalf("second reload version=%v timers=%d", got.Value, r.loop.ActiveTimers())
	}
}

func TestReloadBackgroundOverflowRestoresUnscopedJob(t *testing.T) {
	files := reloadFiles{"demo.js": `exports.version = 1`}
	r, err := NewRuntime(RuntimeOptions{Modules: modules.NewStaticRegistry(files), MaxCallStackSize: 64})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	entered := make(chan struct{})
	var dispatched atomic.Int32
	ready := make(chan error, 1)
	r.loop.RunOnLoop(func(vm *moejs.Runtime) {
		rlm := vm.Realm()
		markFn := makeHostFunc(rlm, "mark", 0, func(*moejs.Realm, moejs.Value, []moejs.Value) (moejs.Value, error) {
			close(entered)
			return moejs.Undefined(), nil
		})
		ready <- defineGlobalProp(rlm, "mark", objVal(markFn))
	})
	if err := <-ready; err != nil {
		t.Fatal(err)
	}
	mustEval(t, r, `
		globalThis.start = inputs.start
		globalThis.gate = new Promise(resolve => { globalThis.openGate = resolve })
		require("demo")
	`, map[string]any{
		"start": NewHostFunc(HostFuncOptions{Name: "start", CaptureContext: func(ctx context.Context) context.Context {
			if IsBackgroundHostCall(ctx) {
				dispatched.Add(1)
			}
			return ctx
		}}, func(context.Context, []any) (any, error) { return 1, nil }),
	})
	bgScope := r.LastTurnSeq()
	files["demo.js"] = `
		gate.then(() => {
			mark()
			function overflow() { overflow() }
			overflow()
		})
		throw Error("rollback")
	`
	expectReloadError(t, r, `require.reload("demo")`, "rollback")

	run := func(code string, scopeID int64) {
		t.Helper()
		script, err := moejs.CompileScript("<bg>", code)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		r.loop.RunOnLoop(func(vm *moejs.Runtime) {
			exec := func() {
				_, err := vm.RunScript(script)
				done <- err
			}
			if scopeID != 0 {
				r.loop.WithScopeOnLoop(scopeID, exec)
			} else {
				exec()
			}
		})
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("background job did not finish")
		}
	}
	// Run background HostFunc under the completed Turn 1 scope (IsBackgroundHostCall
	// is true while preserving fail-closed HostFunc admission on unattributed jobs),
	// and keep the post-overflow timer registration completely unscoped (scopeID == 0)
	// to prove execScope.reload was cleared after stack overflow.
	run(`start().then(openGate)`, bgScope)
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("background settlement did not resume the candidate")
	}
	mustEval(t, r, `1`, nil) // An intervening scoped turn must not restore stale state.
	run(`globalThis.handle = setInterval(() => {}, 60000)`, 0)
	run(`start()`, bgScope)
	if n := r.loop.ActiveTimers(); n != 1 || dispatched.Load() != 2 {
		t.Fatalf("unrelated background work blocked after overflow: timers=%d dispatches=%d", n, dispatched.Load())
	}
	run(`clearInterval(handle)`, 0)
}

func TestReloadUnscopedBackgroundJobWorksWhileForegroundTurnSuspended(t *testing.T) {
	files := reloadFiles{"demo.js": `exports.version = 1`}
	r := reloadRuntime(t, modules.NewStaticRegistry(files), modules.Limits{})
	mustEval(t, r, `
		globalThis.gate = new Promise(resolve => { globalThis.openGate = resolve })
		require("demo")
	`, nil)
	files["demo.js"] = `throw Error("rollback")`
	expectReloadError(t, r, `require.reload("demo")`, "rollback")

	// Start a foreground turn suspended on await so rt.scopes is non-empty.
	turnDone := make(chan error, 1)
	go func() {
		_, err := r.Eval(context.Background(), `await gate; "done"`, nil)
		turnDone <- err
	}()
	// Wait until the foreground turn registers its scope.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r.scopeMu.RLock()
		n := len(r.scopes)
		r.scopeMu.RUnlock()
		if n > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// While the foreground turn is suspended, an unrelated unscoped RunOnLoop
	// background script must NOT be blocked by the earlier reload rollback.
	bgScript, err := moejs.CompileScript("<bg>", `globalThis.bgHandle = setInterval(() => {}, 60000)`)
	if err != nil {
		t.Fatal(err)
	}
	bgDone := make(chan error, 1)
	r.loop.RunOnLoop(func(vm *moejs.Runtime) {
		_, err := vm.RunScript(bgScript)
		bgDone <- err
	})
	if err := <-bgDone; err != nil {
		t.Fatalf("background script failed: %v", err)
	}
	if n := r.loop.ActiveTimers(); n != 1 {
		t.Fatalf("unrelated unscoped RunOnLoop timer blocked while foreground turn awaited: timers=%d, want 1", n)
	}

	// Clean up timer and finish suspended foreground turn.
	cleanupScript, err := moejs.CompileScript("<bg>", `clearInterval(bgHandle); openGate()`)
	if err != nil {
		t.Fatal(err)
	}
	r.loop.RunOnLoop(func(vm *moejs.Runtime) {
		_, err := vm.RunScript(cleanupScript)
		bgDone <- err
	})
	if err := <-bgDone; err != nil {
		t.Fatalf("cleanup script failed: %v", err)
	}
	select {
	case err := <-turnDone:
		if err != nil {
			t.Fatalf("foreground turn failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("foreground turn did not finish")
	}
	if n := r.loop.ActiveTimers(); n != 0 {
		t.Fatalf("left %d timers after cleanup", n)
	}
}
