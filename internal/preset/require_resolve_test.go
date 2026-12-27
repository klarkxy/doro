package preset

import "testing"

func TestResolveMatchesMountedPresets(t *testing.T) {
	for _, names := range [][]string{nil, {ReadOnlyPresetName}, {CodingPresetName}} {
		s := helpWindow(t, t.TempDir(), names...)
		got := helpTurn(t, s, `
			const names = require.available();
			const live = names.every(name => {
				const id = require.resolve(name);
				const hit = help.search(name).matches.find(row => row.id === id);
				return hit?.module === name && help(id).includes("require(") && !id.includes("node_modules");
			});
			live && !require.list().length && help().includes("require.resolve(name)") &&
			(require.resolve("$") !== null) === names.includes("coding") &&
			(require.resolve("exec") !== null) === names.includes("coding") &&
			(require.resolve("fs") !== null) === (names.length > 0) && require.resolve("session") === null
		`)
		if got != true {
			t.Fatalf("unexpected capabilities for presets %v", names)
		}
	}
}
