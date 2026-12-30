package hostcap

import "testing"

func TestResolveMatchesMountedPresets(t *testing.T) {
	for _, caps := range []HostCaps{None(), ReadOnly(), FullLocal()} {
		s := helpWindow(t, t.TempDir(), caps)
		got := helpTurn(t, s, `
			const names = require.available();
			const live = names.every(name => {
				const id = require.resolve(name);
				const hit = help.search(name).matches.find(row => row.id === id);
				return hit?.module === name && help(id).includes("require(") && !id.includes("node_modules");
			});
			live && !require.list().length && help().includes("require.resolve(name)") &&
			(require.resolve("$") !== null) === names.includes("exec") &&
			(require.resolve("exec") !== null) === names.includes("exec") &&
			(require.resolve("fs") !== null) === names.includes("fs") && require.resolve("session") === null
		`)
		if got != true {
			t.Fatalf("unexpected capabilities for caps %s", caps)
		}
	}
}

func TestBootstrapShortcutHelpTracksOriginalBindings(t *testing.T) {
	for _, caps := range []HostCaps{ReadOnly(), FullLocal()} {
		s, build := helpWindowBuild(t, t.TempDir(), caps)
		if err := BootstrapSession(t.Context(), s, build.BootstrapScripts); err != nil {
			t.Fatal(err)
		}
		if got := helpTurn(t, s, `
			const fields = dir();
			["fs","cd","pwd","glob","process", ...(require.available().includes("exec") ? ["exec","$"] : [])].every(k => fields.includes(k)) &&
			!fields.includes("session") && help().includes("Host globals") &&
			require.resolve("pwd") === null && help(pwd).includes("pwd()")
		`); got != true {
			t.Fatalf("missing %s shortcuts: %v", caps, helpTurn(t, s, "dir()"))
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
