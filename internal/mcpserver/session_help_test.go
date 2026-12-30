package mcpserver

import (
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestSessionHelpDoesNotResolveLazyFacade(t *testing.T) {
	c := openWindowClient(t, t.TempDir(), "", "readonly")
	defer c.close()
	c.want(t, "", `String(!dir().includes("session") &&
		!require.available().includes("session") && require.resolve("session") === null &&
		help.search("session.history").total === 0 &&
		!help("session").includes("vm_generation"))`, "true")

	c.want(t, "docs", `
		const markers = {
			status: "turn_count", history: "result_summary", archive: "restorable",
			restore: "skipped", reset: "Live bindings", close: "deletes", diff: "unified"
		};
		const matches = Object.entries(markers).every(([key, marker]) => {
			const hit = help.search("session." + key).matches[0];
			const fn = session[key];
			return hit.module === "session" && help(hit.id).includes(marker) &&
				help(fn).includes(marker) && help(fn).includes("(async)") &&
				help(fn).includes("Example:") && !hit.summary.includes("Example:");
		});
		const id = require.resolve("session");
		String(matches && id === "module:session:session" && help(id).includes('require("session")') &&
			dir().includes("session") && dir(session).length === 7 &&
			help(session).includes("session.status()") && !help("session").includes("Example:") &&
			!help("session").includes("session.save") && !require.list().includes("session"))
	`, "true")

	// Inspecting even the destructive actions did not close/reset the VM.
	c.want(t, "docs", `String(matches && !require.list().includes("session") &&
		(await session.status()).turn_count >= 1 && require.list().includes("session") &&
		help(require("session").history).includes("result_summary") &&
		(await session.history(1)).length === 1)`, "true")
	c.want(t, "docs", `
		const statusFn = session.status;
		let invoked = false;
		Object.defineProperty(session, "status", {get(){invoked = true}});
		const inspected = help(session);
		globalThis.session = {status: function(){}};
		String(!invoked && inspected.includes("Getter") && help(statusFn).includes("turn_count") &&
			!help(session.status).includes("turn_count"))
	`, "true")
}

func TestInternalTurnDoesNotDocumentReplacedSession(t *testing.T) {
	reg := &vmOverlayRegistry{sessionExports: map[string]any{}}
	s, err := mode.New(mode.Options{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Bootstrap(t.Context(), mcpSessionGlobalBootstrapJS); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Submit(t.Context(), mode.Request{Code: `
		const originalSession = session;
		globalThis.session = {status() {}};
	`}); err != nil {
		t.Fatal(err)
	}
	if err := s.Bootstrap(t.Context(), "void 0"); err != nil {
		t.Fatal(err)
	}
	res, err := s.Submit(t.Context(), mode.Request{Code: `
		help(originalSession).startsWith("global session") &&
		!help(session).startsWith("global session") &&
		!help().includes("Host globals (inspect with help(value)): session")
	`})
	if err != nil || res.Value != true {
		t.Fatalf("host help followed a user replacement: %+v, %v", res, err)
	}
}

func TestNamedSessionResetHelpWarnsBeforeLoading(t *testing.T) {
	c := openWindowClient(t, t.TempDir(), "", "readonly")
	defer c.close()
	c.want(t, "reset-help", `
		const resetHelp = help(session.reset);
		String(resetHelp.includes("successful reset deletes the stored archive") &&
			resetHelp.includes("session.restore() cannot recover") && resetHelp.includes("public history persist") &&
			!require.list().includes("session") &&
			help(require("session").reset) === resetHelp)
	`, "true")
}
