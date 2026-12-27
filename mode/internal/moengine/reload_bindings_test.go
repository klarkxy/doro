package moengine

import (
	"testing"

	"github.com/klarkxy/doro/mode/internal/modules"
)

func TestReloadCycleGetterKeepsFirstPendingBinding(t *testing.T) {
	files := reloadFiles{
		"caller.js": `
			exports.read = () => require("pkg")
			exports.refresh = () => require.reload("pkg")
		`,
		"pkg/index.js": `
			const caller = require("caller")
			Object.defineProperty(module, "exports", {get() {
				if (!exports.inner) {
					changeEntry()
					exports.inner = caller.read()
				}
				return exports
			}})
			exports.next = require("./next")
		`,
		"pkg/next.js": `
			const caller = require("caller")
			exports.outer = caller.read()
			exports.again = caller.read()
		`,
	}
	r := reloadRuntime(t, modules.NewStaticRegistry(files), modules.Limits{})
	// Both package entries are still initializing. The inner read finishes
	// first, even though the outer getter ultimately returns index.js.
	got := mustEval(t, r, `
		globalThis.changeEntry = inputs.change
		const first = require("pkg")
		const caller = require("caller")
		first.next.outer === first && first.inner === first.next &&
			first.next.again === first.next && caller.read() === first.next
	`, map[string]any{"change": changePackageEntry(files)})
	if got.Value != true || len(r.modLoader.pendingIDs) != 0 {
		t.Errorf("getter overwrote the first successful cyclic read: %v, pending=%v", got.Value, r.modLoader.pendingIDs)
	}
	files["pkg/next.js"] = `exports.version = 3`
	if mustEval(t, r, `caller.refresh().version === 3 && caller.read() === require("pkg/next")`, nil).Value != true {
		t.Fatal("reload did not follow the inner binding")
	}
}

func TestReloadCycleDiscardsFailedCallerBindings(t *testing.T) {
	for _, load := range []string{`require("pkg")`, `require.reload("pkg")`} {
		t.Run(load, func(t *testing.T) {
			files := reloadFiles{
				"pkg/index.js": `exports.version = 0`,
				"pkg/next.js":  `exports.version = 2`,
				"caller.js":    `require("pkg"); throw Error("bad caller")`,
				"survivor.js":  `require("pkg"); exports.read = () => require("pkg")`,
			}
			r := reloadRuntime(t, modules.NewStaticRegistry(files), modules.Limits{})
			if load == `require.reload("pkg")` {
				mustEval(t, r, `require("pkg")`, nil)
			}
			files["pkg/index.js"] = `
				exports.version = 1
				require("survivor")
				try { require("caller") } catch (e) { exports.failure = e.message }
			`
			if mustEval(t, r, load+`.failure`, nil).Value != "bad caller" {
				t.Fatal("expected the package to catch its dependency's initialization failure")
			}
			files["pkg/package.json"] = `{"main":"next.js"}`
			files["caller.js"] = `exports.read = () => require("pkg"); exports.refresh = () => require.reload("pkg")`
			got := mustEval(t, r, `
				const repaired = require("caller")
				require("survivor").read().version === 1 && repaired.read().version === 2
			`, nil)
			if got.Value != true || len(r.modLoader.pendingIDs) != 0 {
				t.Fatal("repaired caller inherited a stale binding or a surviving caller lost its binding")
			}
			files["pkg/next.js"] = `exports.version = 3`
			if mustEval(t, r, `repaired.refresh().version === 3 && require("survivor").read().version === 1`, nil).Value != true {
				t.Fatal("repaired caller did not reload the new entry independently")
			}
		})
	}
}

func TestReloadCycleDiscardsBindingsPromotedBeforeCallerFailed(t *testing.T) {
	files := reloadFiles{
		"caller.js": `
			exports.read = () => require("pkg")
			require("pkg/index")
			throw Error("bad caller")
		`,
		"pkg/index.js": `exports.version = 1; require("caller").read()`,
		"pkg/next.js":  `exports.version = 2`,
	}
	r := reloadRuntime(t, modules.NewStaticRegistry(files), modules.Limits{})
	expectReloadError(t, r, `require("caller")`, "bad caller")
	// The target finished before the caller threw, so its pending binding
	// was already promoted. The target stays cached under its own ID.
	files["pkg/package.json"] = `{"main":"next.js"}`
	files["caller.js"] = `module.exports = require("pkg")`
	if mustEval(t, r, `require("caller").version === 2 && require("pkg/index").version === 1`, nil).Value != true {
		t.Fatal("a promoted binding survived eviction of its caller")
	}
}

func TestReloadCycleGetterKeepsFirstBindingDuringFreshLoad(t *testing.T) {
	files := reloadFiles{
		"caller.js": `exports.read = () => require("pkg")`,
		"pkg/index.js": `
			Object.defineProperty(module, "exports", {get() {
				if (!exports.inner) {
					changeEntry()
					exports.inner = require("caller").read()
				}
				return exports
			}})
		`,
		"pkg/next.js": `exports.version = 2`,
	}
	r := reloadRuntime(t, modules.NewStaticRegistry(files), modules.Limits{})
	got := mustEval(t, r, `
		globalThis.changeEntry = inputs.change
		const caller = require("caller")
		const outer = caller.read()
		outer.inner.version === 2 && caller.read() === outer.inner
	`, map[string]any{"change": changePackageEntry(files)})
	if got.Value != true {
		t.Fatal("finishing a fresh load overwrote the binding established inside its getter")
	}
}

func TestReloadDiscardedCallerCannotRebindFromPromise(t *testing.T) {
	for _, fail := range []string{"caller", "candidate"} {
		t.Run(fail, func(t *testing.T) {
			files := reloadFiles{
				"pkg/index.js": `exports.version = 1`,
				"pkg/next.js":  `exports.version = 2`,
				"caller.js": `
					require("pkg")
					Promise.resolve().then(() => { globalThis.seen = require("pkg").version })
				`,
			}
			r := reloadRuntime(t, modules.NewStaticRegistry(files), modules.Limits{})
			if fail == "caller" {
				files["pkg/index.js"] = `exports.version = 1; try { require("caller") } catch {}`
				files["caller.js"] += `throw Error("discard caller")`
				mustEval(t, r, `require("pkg")`, nil)
			} else {
				mustEval(t, r, `require("pkg")`, nil)
				files["pkg/index.js"] = `require("caller"); throw Error("discard candidate")`
				expectReloadError(t, r, `require.reload("pkg")`, "discard candidate")
			}
			if mustEval(t, r, `seen`, nil).Value != int64(1) {
				t.Fatal("a queued callback could not read the published package")
			}
			files["pkg/package.json"] = `{"main":"next.js"}`
			files["caller.js"] = `module.exports = require("pkg")`
			if mustEval(t, r, `require("caller").version`, nil).Value != int64(2) {
				t.Fatal("a discarded caller recreated its binding after cleanup")
			}
		})
	}
}

func TestReloadRejectsDiscardedCallerAfterEntryChange(t *testing.T) {
	for _, fail := range []string{"caller", "candidate", "candidate dependency"} {
		t.Run(fail, func(t *testing.T) {
			files := reloadFiles{
				"caller.js":    `module.exports = require`,
				"pkg/index.js": `exports.version = 1`,
				"pkg/next.js":  `exports.version = ++globalThis.loads`,
			}
			r := reloadRuntime(t, modules.NewStaticRegistry(files), modules.Limits{})
			if fail == "caller" {
				files["caller.js"] = `globalThis.escaped = require; throw Error("discard")`
				expectReloadError(t, r, `require("caller")`, "discard")
			} else {
				mustEval(t, r, `const original = require("caller")`, nil)
				files["caller.js"] = `globalThis.escaped = require; throw Error("discard")`
				if fail == "candidate dependency" {
					files["caller.js"] = `require("./dep"); throw Error("discard")`
					files["dep.js"] = `globalThis.escaped = require`
				}
				expectReloadError(t, r, `require.reload("caller")`, "discard")
			}
			mustEval(t, r, `
				globalThis.loads = 0
				const first = escaped("pkg")
				const refresh = escaped.reload
			`, nil)
			files["pkg/package.json"] = `{"main":"next.js"}`
			files["caller.js"] = `module.exports = require`
			mustEval(t, r, `const next = require("pkg/next")`, nil)
			expectReloadError(t, r, `refresh("pkg")`, "source changed")
			if mustEval(t, r, `
				first.version === 1 && loads === 1 && require("pkg/next") === next &&
					require("caller")("pkg") === next && escaped("pkg") === first
			`, nil).Value != true {
				t.Fatal("the escaped caller replaced the new entry or pinned its successor")
			}
		})
	}
}

func TestReloadDiscardedCallerPinsStayPrivateAcrossRollback(t *testing.T) {
	files := reloadFiles{
		"caller.js":    `globalThis.escaped = require; throw Error("discard")`,
		"pkg/index.js": `exports.version = 1`,
		"pkg/next.js":  `exports.version = 2`,
		"root.js":      `exports.ready = true`,
	}
	r := reloadRuntime(t, modules.NewStaticRegistry(files), modules.Limits{})
	expectReloadError(t, r, `require("caller")`, "discard")
	mustEval(t, r, `const first = escaped; const old = first("pkg"); require("root")`, nil)
	expectReloadError(t, r, `require("caller")`, "discard")
	files["root.js"] = `escaped("pkg"); throw Error("rollback")`
	expectReloadError(t, r, `require.reload("root")`, "rollback")
	files["pkg/package.json"] = `{"main":"next.js"}`
	files["caller.js"] = `module.exports = require`
	if mustEval(t, r, `
		const next = escaped("pkg")
		next.version === 2 && first("pkg") === old && require("caller")("pkg") === next
	`, nil).Value != true {
		t.Fatal("a private binding was shared across attempts or survived candidate rollback")
	}
	files["pkg/next.js"] = `exports.version = 3`
	if mustEval(t, r, `escaped.reload("pkg").version === 3 && first("pkg") === old`, nil).Value != true {
		t.Fatal("unchanged private target could not be reloaded independently")
	}
}

func TestReloadCycleUsesNextReadWhenFirstTargetFails(t *testing.T) {
	for _, outer := range []string{"fresh", "cached", "initializing"} {
		t.Run(outer, func(t *testing.T) {
			files := reloadFiles{
				"caller.js": `exports.read = () => require("pkg"); exports.refresh = () => require.reload("pkg")`,
				"pkg/index.js": `
					Object.defineProperty(module, "exports", {get() {
						if (armed) {
							armed = false
							changeEntry()
							exports.inner = caller.read()
						}
						return exports
					}})
					if (reenter) caller.read()
				`,
				"pkg/next.js": `
					if (++attempts > 1) throw Error("retried failed target")
					globalThis.outer = reenter ? require("./index") : caller.read()
					if (outer.inner !== exports || caller.read() !== exports) throw Error("lost first read")
					throw Error("first target failed")
				`,
			}
			r := reloadRuntime(t, modules.NewStaticRegistry(files), modules.Limits{})
			mustEval(t, r, `
				globalThis.armed = false
				globalThis.attempts = 0
				globalThis.changeEntry = inputs.change
				globalThis.reenter = inputs.reenter
				const caller = require("caller")
				if (inputs.preload) require("pkg/index")
				armed = true
			`, map[string]any{"change": changePackageEntry(files), "preload": outer == "cached", "reenter": outer == "initializing"})
			expectReloadError(t, r, `require("pkg/next")`, "first target failed")
			// The package still points to the failed inner target. The outer
			// read completed second and its target finished successfully.
			if mustEval(t, r, `caller.read() === outer && attempts === 1`, nil).Value != true || len(r.modLoader.pendingIDs) != 0 {
				t.Fatal("lost the surviving read or retained a provisional binding")
			}
			files["pkg/next.js"] = `exports.version = 2`
			mustEval(t, r, `require("pkg/next")`, nil)
			expectReloadError(t, r, `caller.refresh()`, "source changed")
		})
	}
}
