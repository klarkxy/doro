package engine

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dop251/goja"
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
		const other = await peer
		value === 42 && other === "peer" && events.join(",") === "discarded,committed"
	`, nil)
	if got.Value != true || dispatched.Load() != 1 || r.loop.ActiveTimers() != 1 {
		t.Fatalf("result=%v host dispatches=%d timers=%d, want only the committed work", got.Value, dispatched.Load(), r.loop.ActiveTimers())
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
	// goja compiles these functions itself. Native await reactions still
	// report their registration, but the tracker cannot undo JS writes.
	files["demo.js"] = `
		eval('(async () => { await gate; seen.push("eval"); setInterval(() => {}, 60000) })()')
		Function('return (async () => { await gate; seen.push("function"); sleep(60000) })()')()
		throw Error("discard")
	`
	expectReloadError(t, r, `require.reload("demo")`, "discard")
	got := mustEval(t, r, `
		openGate()
		await new Promise(resolve => setImmediate(resolve))
		seen.join(",")
	`, nil)
	if got.Value != "eval,function" || r.loop.ActiveTimers() != 0 {
		t.Fatalf("dynamic reaction effects=%v timers=%d", got.Value, r.loop.ActiveTimers())
	}
}

func TestReloadThenableAndReactionHaveDifferentOwners(t *testing.T) {
	files := reloadFiles{"demo.js": `exports.version = 1`}
	r := reloadRuntime(t, modules.NewStaticRegistry(files), modules.Limits{})
	mustEval(t, r, `require("demo"); globalThis.seen = []`, nil)
	// goja invokes the custom then method in a separate job without an
	// AsyncContextTracker registration. Its subscriber is tracked normally.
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
	// Do not require the untracked timer to survive a future goja upgrade.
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
	// The failed turn cannot dispatch another host function. Use a
	// loop-only test marker so the overflow is actually reached.
	ready := make(chan error, 1)
	r.loop.RunOnLoop(func(vm *goja.Runtime) {
		ready <- vm.Set("mark", func() { close(entered) })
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
	files["demo.js"] = `
		gate.then(() => {
			mark()
			function overflow() { overflow() }
			overflow()
		})
		throw Error("rollback")
	`
	expectReloadError(t, r, `require.reload("demo")`, "rollback")

	// A host call made after the foreground turn finishes settles via a
	// bare RunOnLoop job. An uncatchable overflow skips the tracker's Exited.
	run := func(code string) {
		t.Helper()
		done := make(chan error, 1)
		r.loop.RunOnLoop(func(vm *goja.Runtime) {
			_, err := vm.RunString(code)
			done <- err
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
	run(`start().then(openGate)`)
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("background settlement did not resume the candidate")
	}
	mustEval(t, r, `1`, nil) // An intervening scoped turn must not restore stale state.
	run(`globalThis.handle = setInterval(() => {}, 60000); start()`)
	if n := r.loop.ActiveTimers(); n != 1 || dispatched.Load() != 2 {
		t.Fatalf("unrelated background work blocked after overflow: timers=%d dispatches=%d", n, dispatched.Load())
	}
	run(`clearInterval(handle)`)
}
