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
