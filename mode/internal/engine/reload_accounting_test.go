package engine

import (
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode/internal/modules"
)

func TestRequirePromiseCallbackReservesOneModule(t *testing.T) {
	const js = `exports.n = ++globalThis.inits`
	const caller = `module.exports = require`
	for _, tc := range []struct {
		name, file, source string
		local, spare       bool
	}{
		{"exact count and bytes", "a.js", js, false, false},
		{"spare count and bytes", "a.js", js, false, true},
		{"local require", "a.js", js, true, true},
		{"JSON", "a.json", `{"n":1}`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := reloadFiles{tc.file: tc.source, "caller.js": caller, "extra.js": strings.Repeat(" ", len(tc.source))}
			load := "require"
			count, size := 1, len(tc.source)
			if tc.local {
				load = `require("caller")`
				count++
				size += len(caller)
			}
			limits := modules.Limits{MaxModules: count, MaxTotalBytes: size}
			if tc.spare {
				limits.MaxModules++
				limits.MaxTotalBytes += len(files["extra.js"])
			}
			r := reloadRuntime(t, modules.NewStaticRegistry(files), limits)
			// Queue a second load in the preceding reaction. A bare native
			// callback can drain it inside RunProgram or JSON.parse, after
			// reserving quota but before publishing the first entry.
			got := mustEval(t, r, `
				globalThis.inits = 0
				const load = `+load+`
				let second
				Promise.resolve().then(() => { second = Promise.resolve("a").then(load) })
				const first = await Promise.resolve("a").then(load)
				const other = await second
				first === other && first === load("a") && first.n === 1 && inits === (inputs.isJS ? 1 : 0)
			`, map[string]any{"isJS": tc.source == js})
			m := r.modLoader
			if got.Value != true || len(m.cache) != count || m.loadedCount != count || m.totalBytes != size || len(m.cycles) != 0 {
				t.Fatalf("same single initialization=%v cache=%d count=%d bytes=%d cycles=%v", got.Value, len(m.cache), m.loadedCount, m.totalBytes, m.cycles)
			}
			if tc.spare {
				mustEval(t, r, `require("extra")`, nil)
			}
		})
	}
}

func TestReloadLoadedSetterFailureRollsBack(t *testing.T) {
	const initial = `exports.version = 1`
	const candidate = `
		Object.defineProperty(module, "loaded", {set(value) {
			if (!value || require("./dep").a !== exports) throw Error("unexpected cycle")
			setInterval(() => {}, 60000)
			throw Error("loaded setter")
		}})
	`
	const dep = `exports.a = require("./a")`
	const limit = len(candidate) + len(dep)
	files := reloadFiles{
		"a.js": initial, "dep.js": dep,
		"extra.js": strings.Repeat(" ", limit-len(initial)),
	}
	r := reloadRuntime(t, modules.NewStaticRegistry(files), modules.Limits{MaxModules: 2, MaxTotalBytes: limit})
	mustEval(t, r, `const old = require("a")`, nil)
	files["a.js"] = candidate
	for range 2 {
		expectReloadError(t, r, `require.reload("a")`, "loaded setter")
		m := r.modLoader
		if m.loadedCount != 1 || m.totalBytes != len(initial) || len(m.pendingIDs) != 0 ||
			len(m.resolvedIDs) != 1 || len(m.cycles) != 0 || r.loop.ActiveTimers() != 0 {
			t.Fatalf("failed finalization retained candidate state: count=%d bytes=%d timers=%d", m.loadedCount, m.totalBytes, r.loop.ActiveTimers())
		}
		if mustEval(t, r, `require("a") === old && require.list().length === 1`, nil).Value != true {
			t.Fatal("failed finalization replaced the original module")
		}
	}
	// Both the spare module slot and every remaining byte must be reusable.
	mustEval(t, r, `require("extra")`, nil)
	files["a.js"] = `exports.version = 2`
	if mustEval(t, r, `require.reload("a").version === 2 && old.version === 1`, nil).Value != true {
		t.Fatal("retry after failed finalization did not replace just the requested entry")
	}
}

func TestRequireReadOnlyLoadedDoesNotCommit(t *testing.T) {
	files := reloadFiles{"a.js": `Object.freeze(module)`}
	r := reloadRuntime(t, modules.NewStaticRegistry(files), modules.Limits{MaxModules: 1})
	if got := mustEval(t, r, `
		let failed = false
		try { require("a") } catch (e) { failed = e instanceof TypeError }
		failed && require.list().length === 0
	`, nil); got.Value != true || r.modLoader.loadedCount != 0 || r.modLoader.totalBytes != 0 {
		t.Fatal("initial load with a read-only loaded property committed or leaked quota")
	}
	files["a.js"] = `exports.ready = () => module.loaded`
	if mustEval(t, r, `require("a").ready()`, nil).Value != true {
		t.Fatal("a repaired first load did not reach loaded state")
	}
}

func TestRequireReadOnlyLoadedPreservesIndependentTimers(t *testing.T) {
	files := reloadFiles{
		"peer.js": `exports.handle = setInterval(() => {}, 60000)`,
		"dep.js":  `exports.handle = setInterval(() => {}, 60000); exports.n = ++depLoads`,
		"bad.js": `
			handles.push(setInterval(() => {}, 60000))
			require("./dep")
			Object.freeze(module)
		`,
	}
	r := reloadRuntime(t, modules.NewStaticRegistry(files), modules.Limits{MaxModules: 3})
	got := mustEval(t, r, `
		globalThis.handles = []
		globalThis.depLoads = 0
		const peer = require("peer")
		for (let i = 0; i < 2; i++) {
			try { require("bad") } catch (e) {
				if (!(e instanceof TypeError)) throw e
			}
		}
		const dep = require("dep")
		handles.length === 2 && depLoads === 1 && dep.n === 1 && require.list().length === 2
	`, nil)
	m := r.modLoader
	if got.Value != true || m.loadedCount != 2 || m.totalBytes != len(files["peer.js"])+len(files["dep.js"]) {
		t.Fatalf("unexpected retry result=%v count=%d bytes=%d", got.Value, m.loadedCount, m.totalBytes)
	}
	// Ordinary require makes no promise to undo side effects. Observe the
	// cost of retrying without making survival of failed timers mandatory.
	t.Logf("active timers before caller cleanup: %d (two belong to retained modules)", r.loop.ActiveTimers())
	mustEval(t, r, `handles.forEach(clearInterval)`, nil)
	if n := r.loop.ActiveTimers(); n != 2 {
		t.Fatalf("want both peer and retained dependency timers, got %d", n)
	}
	mustEval(t, r, `clearInterval(peer.handle); clearInterval(dep.handle)`, nil)
	if n := r.loop.ActiveTimers(); n != 0 {
		t.Fatalf("explicit cleanup left %d timers", n)
	}
}
