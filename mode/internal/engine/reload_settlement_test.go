package engine

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/doro/mode/internal/modules"
)

func TestReloadRollbackCoversReactionSettlement(t *testing.T) {
	for _, tc := range []struct{ name, subscribe string }{
		{"then getter", `gate.then(() => ({get then() { effect() }}))`},
		{"frozen source", `Object.freeze(gate).then(() => ({get then() { effect() }}))`},
		{"frozen subclass", `Object.freeze(custom).then(() => 42)`},
		{"constructor accessor", `
			Object.defineProperty(gate, "constructor", {configurable: true, get() { return custom.constructor }})
			gate.then(() => 42)
		`},
		{"own species", `
			Object.defineProperty(gate, "constructor", {value: { [Symbol.species]: custom.constructor[Symbol.species] }})
			gate.then(() => 42)
		`},
		{"species resolve", `custom.then(() => 42)`},
		{"species reject", `custom.then(() => { throw Error("bad") })`},
		{"species passthrough", `custom.then()`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := reloadFiles{"demo.js": `exports.version = 1`}
			r := reloadRuntime(t, modules.NewStaticRegistry(files), modules.Limits{})
			var dispatches atomic.Int32
			probe := NewHostFunc(HostFuncOptions{
				Name: "probe",
				CaptureContext: func(ctx context.Context) context.Context {
					dispatches.Add(1)
					return ctx
				},
			}, func(context.Context, []any) (any, error) { return 42, nil })
			mustEval(t, r, `
				globalThis.probe = inputs.probe
				globalThis.effects = 0
				globalThis.effect = () => {
					effects++
					setInterval(() => {}, 60000)
					sleep(60000)
					probe()
					Promise.resolve().then(() => setTimeout(() => {}, 60000))
				}
				class Custom extends Promise {
					static get [Symbol.species]() {
						return function(executor) { executor(effect, effect) }
					}
				}
				globalThis.gate = new Promise(resolve => { globalThis.openGate = resolve })
				globalThis.custom = new Custom(resolve => { globalThis.openCustom = resolve })
				require("demo")
			`, map[string]any{"probe": probe})
			files["demo.js"] = tc.subscribe + `; throw Error("rollback")`
			expectReloadError(t, r, `require.reload("demo")`, "rollback")
			got := mustEval(t, r, `
				openGate()
				openCustom()
				// The next job has no AsyncContextTracker.Resumed. A lingering
				// cancellation flag must not catch its legitimate work.
				Promise.resolve({then(resolve) {
					globalThis.peer = setInterval(() => {}, 60000)
					probe()
					resolve()
				}})
				const sibling = Promise.resolve().then(() => probe())
				const value = await sibling
				value === 42 && effects === 1
			`, nil)
			if got.Value != true || dispatches.Load() != 2 || r.loop.ActiveTimers() != 1 {
				t.Fatalf("result=%v host dispatches=%d timers=%d; want only unrelated work", got.Value, dispatches.Load(), r.loop.ActiveTimers())
			}
			mustEval(t, r, `clearInterval(peer)`, nil)
			if n := r.loop.ActiveTimers(); n != 0 {
				t.Fatalf("candidate left %d timers", n)
			}
		})
	}
}

func TestReloadSettlementPreservesSpecies(t *testing.T) {
	for _, tc := range []struct{ name, setup string }{
		{"subclass", `class Sub extends Promise { static get [Symbol.species]() { return species } }; globalThis.p = Sub.resolve(41)`},
		{"own constructor", `globalThis.p = Promise.resolve(41); p.constructor = { [Symbol.species]: species }`},
		{"read-only constructor", `globalThis.p = Promise.resolve(41); Object.defineProperty(p, "constructor", {value: { [Symbol.species]: species }})`},
		{"frozen constructor and species", `globalThis.p = Promise.resolve(41); Object.defineProperty(p, "constructor", {value: Object.freeze({ [Symbol.species]: species })})`},
		{"frozen promise", `globalThis.p = Object.freeze(Promise.resolve(41))`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := reloadFiles{"demo.js": `exports.version = 1`}
			r := reloadRuntime(t, modules.NewStaticRegistry(files), modules.Limits{})
			mustEval(t, r, `
				globalThis.created = 0
				globalThis.settled = []
				globalThis.species = function(executor) {
					if (p.constructor !== before || before[Symbol.species] !== species) throw Error("visible bridge")
					created++
					executor(value => settled.push(value), () => settled.push("rejected"))
				}
				require("demo")
			`+tc.setup+`
				globalThis.before = p.constructor
			`, nil)
			files["demo.js"] = `exports.result = p.then(n => n + 1)`
			got := mustEval(t, r, `
				const fresh = require.reload("demo")
				await Promise.resolve()
				p.constructor === before && (Object.isFrozen(p)
					? await fresh.result === 42
					: fresh.result instanceof species && created === 1 && settled.join(",") === "42")
			`, nil)
			if got.Value != true {
				t.Fatalf("unexpected construction or settlement: %v", mustEval(t, r, `[created, settled.join(","), p.constructor === before]`, nil).Value)
			}
		})
	}
}

func TestReloadSettlementRestoresAccessorBeforeReentry(t *testing.T) {
	files := reloadFiles{"demo.js": `exports.version = 1`}
	r := reloadRuntime(t, modules.NewStaticRegistry(files), modules.Limits{})
	mustEval(t, r, `
		globalThis.source = Promise.resolve(42)
		globalThis.lookups = 0
		const getCtor = () => {
			if (++lookups === 1) {
				source.then(() => { globalThis.reentered = true })
				throw Error("constructor lookup")
			}
			return Promise
		}
		const setCtor = () => { throw Error("setter called") }
		Object.defineProperty(source, "constructor", {get: getCtor, set: setCtor, enumerable: true, configurable: true})
		require("demo")
	`, nil)
	files["demo.js"] = `source.then(x => x)`
	expectReloadError(t, r, `require.reload("demo")`, "constructor lookup")
	got := mustEval(t, r, `
		const d = Object.getOwnPropertyDescriptor(source, "constructor")
		lookups === 2 && reentered && d.get === getCtor && d.set === setCtor &&
			d.enumerable && d.configurable && await source.then(n => n + 1) === 43
	`, nil)
	if got.Value != true {
		t.Fatal("constructor reentry or restoration failed")
	}
}

func TestReloadLockedSpeciesKeepsNativeSettlement(t *testing.T) {
	files := reloadFiles{"demo.js": `exports.version = 1`}
	r := reloadRuntime(t, modules.NewStaticRegistry(files), modules.Limits{})
	mustEval(t, r, `
		globalThis.calls = 0
		globalThis.locked = Promise.resolve(1)
		Object.defineProperty(locked, "constructor", {value: Object.freeze({
			[Symbol.species]: function(executor) {
				calls++
				executor(() => { globalThis.handle = setInterval(() => {}, 60000) }, () => {})
			}
		})})
		require("demo")
	`, nil)
	files["demo.js"] = `
		locked.then(() => setInterval(() => {}, 60000))
		throw Error("rollback")
	`
	expectReloadError(t, r, `require.reload("demo")`, "rollback")
	// The engine cannot interpose on two immutable descriptors. Preserve
	// native construction and prove the tracked handler is still isolated.
	t.Logf("locked species timers before cleanup: %d", r.loop.ActiveTimers())
	got := mustEval(t, r, `clearInterval(handle); calls`, nil)
	if got.Value != int64(1) || r.loop.ActiveTimers() != 0 {
		t.Fatalf("constructors=%v remaining timers=%d", got.Value, r.loop.ActiveTimers())
	}
}
