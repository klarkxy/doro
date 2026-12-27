package mcpserver

import "testing"

func TestBootstrapReplacementCannotInheritSessionHelp(t *testing.T) {
	for _, replace := range []string{
		`globalThis.session = {status(){return "custom"}}`,
		`Object.defineProperty(globalThis, "session", {value:{status(){return "custom"}}, enumerable:true})`,
	} {
		srv, err := New(Config{TrustMode: true, DisableArchive: true, WorkDirs: []string{t.TempDir()},
			BootstrapScripts: []string{`globalThis.originalSession = session`, replace, "void 0"}})
		if err != nil {
			t.Fatal(err)
		}
		cs, _, stop := connectTestClient(t, srv)
		defer stop()
		c := windowClient{srv, cs, stop}
		c.want(t, "replacement", `
			String(help(originalSession).startsWith("global session") &&
				help(originalSession.status).includes("turn_count") && session.status() === "custom" &&
				!help(session).startsWith("global session") && !help(session.status).includes("turn_count") &&
				!dir().includes("session") && !help().includes("Host globals (inspect with help(value)): session") &&
				help("session").includes("session.status()") && !require.list().includes("session"))
		`, "true")
	}
}

func TestSessionDiscoverySkipsPrototypeDescriptorHooks(t *testing.T) {
	c := openWindowClient(t, t.TempDir(), "", "readonly")
	defer c.close()
	c.want(t, "hooks", `
		const rows = [1, 2];
		(() => {
			let hits = 0;
			const names = ["value","get","set","writable","configurable","enumerable"];
			for (const name of names) {
				const d = Object.create(null);
				d.configurable = true;
				d.get = d.set = () => { hits++ };
				Object.defineProperty(Object.prototype, name, d);
			}
			try {
				const keys = dir();
				const overview = help();
				const members = help(session);
				const fake = {get x(){hits++}, set y(v){hits++}};
				const inspected = help(fake);
				return [hits, keys.includes("session"), overview.includes("Host globals"),
					members.includes("session.status()"), inspected.includes("[Getter]"),
					inspected.includes("[Setter]"), require.list().includes("session")].join(",");
			} finally {
				for (const name of names) delete Object.prototype[name];
			}
		})()
	`, "0,true,true,true,true,true,false")
}

func TestLazyHelpTracksActualDelegation(t *testing.T) {
	c := openWindowClient(t, t.TempDir(), "", "readonly")
	defer c.close()
	c.want(t, "lazy", `
		const original = session.status;
		const hasDoc = () => help(original).includes("turn_count") && help(session).includes("session.status()");
		const wasLazy = hasDoc() && !require.list().includes("session");
		const controls = require("session"), status = controls.status;
		const initial = hasDoc();
		controls.status = () => "local";
		const replaced = session.status() === "local" && !help(original).includes("turn_count") &&
			!help(session).includes("session.status()") && help(status).includes("turn_count");
		let reads = 0;
		Object.defineProperty(controls, "status", {configurable: true, get() { reads++; return status; }});
		const guarded = !help(original).includes("turn_count") && !help(session).includes("session.status()") && reads === 0;
		Object.defineProperty(controls, "status", {value: status});
		String(wasLazy && initial && replaced && guarded && hasDoc() &&
			help(session.history).includes("RFC 3339") && help(session.restore).includes("let/const"))
	`, "true")
}
