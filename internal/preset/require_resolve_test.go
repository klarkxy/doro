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

func TestBootstrapShortcutHelpTracksOriginalBindings(t *testing.T) {
	for _, name := range []string{ReadOnlyPresetName, CodingPresetName} {
		s := helpWindow(t, t.TempDir(), name)
		if err := DefaultRegistry().BootstrapSession(t.Context(), s, []string{name}); err != nil {
			t.Fatal(err)
		}
		if got := helpTurn(t, s, `
			const fields = dir();
			["fs","cd","pwd","glob", ...require.available()].every(k => fields.includes(k)) &&
			!fields.includes("session") && help().includes("Host globals") &&
			require.resolve("pwd") === null && help(pwd).includes("pwd()")
		`); got != true {
			t.Fatalf("missing %s shortcuts: %v", name, helpTurn(t, s, "dir()"))
		}
		helpTurn(t, s, `
			let reads = 0;
			globalThis.fs = {};
			Object.defineProperty(globalThis,"pwd",{get(){reads++}});
			true
		`)
		if err := s.Bootstrap(t.Context(), "void 0"); err != nil {
			t.Fatal(err)
		}
		if got := helpTurn(t, s, `
			const now = dir();
			!now.includes("fs") && !now.includes("pwd") && now.includes("cd") &&
			!help(fs).includes("native") && require.resolve("fs") !== null && reads === 0
		`); got != true {
			t.Fatal("reassigned shortcut was attributed to the host or a getter was read")
		}
	}
}
