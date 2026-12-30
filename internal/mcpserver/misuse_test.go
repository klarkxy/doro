package mcpserver

import (
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/host"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func runtimeFailure(t *testing.T, c windowClient, session, code string) string {
	t.Helper()
	args := map[string]any{"code": code}
	if session != "" {
		args["session"] = session
	}
	res, err := c.cs.CallTool(t.Context(), &mcp.CallToolParams{Name: RunCodeToolName, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	out := decodeRunCodeOutput(t, res)
	if !res.IsError || out.Status != "runtime_error" || out.Error == nil || out.HasResult {
		t.Fatalf("%s: %+v", code, out)
	}
	return out.Error.Message
}

func TestMCPMisuseZeroModules(t *testing.T) {
	srv, err := New(Config{TrustMode: true, DisableArchive: true})
	if err != nil {
		t.Fatal(err)
	}
	cs, _, closeClient := connectTestClient(t, srv)
	defer closeClient()
	c := windowClient{srv, cs, closeClient}
	c.want(t, "", `JSON.stringify(require.available())`, "[]")
	c.want(t, "", `String(help.search("fs.read").total)`, "0")
	msg := runtimeFailure(t, c, "", `require("fs").readFileSync("private")`)
	if !strings.Contains(msg, "help.search") || strings.Contains(msg, "fs.read") || strings.Contains(msg, "private") {
		t.Fatal(msg)
	}
}

func TestMCPMisuseAfterArchive(t *testing.T) {
	c := openWindowClient(t, t.TempDir(), t.TempDir(), "readonly")
	defer c.close()
	const name = "recovery"
	first := c.run(t, name, `const saved = "end"; "x".repeat(90000) + saved`)
	if !first.Truncated || !strings.Contains(first.Notice, "_1") {
		t.Fatalf("missing live result guidance: %q", first.Notice)
	}
	c.want(t, name, `_1.slice(-3)`, "end")
	if _, err := c.srv.HostManager().Archive(t.Context(), c.key(name), host.ArchiveReasonManual); err != nil {
		t.Fatal(err)
	}
	beat := c.run(t, name, `globalThis.replayed = true`)
	if beat.Status != "session_archived" || beat.TurnSeq != 0 || beat.SessionID != first.SessionID ||
		!strings.Contains(beat.Notice, "not executed") || !strings.Contains(beat.Notice, "session.restore") {
		t.Fatalf("unexpected wake receipt: %+v", beat)
	}
	msg := runtimeFailure(t, c, name, `_1.slice(-3)`)
	for _, part := range []string{"unavailable", "await session.history()", "await session.archive()", "await session.restore(name)"} {
		if !strings.Contains(msg, part) {
			t.Fatalf("missing %q in %q", part, msg)
		}
	}
	c.want(t, name, `String((await session.history()).some(t => t.turn_seq === 1))`, "true")
	c.want(t, name, `(await session.archive()).bindings.find(b => b.restorable).name`, "saved")
	c.want(t, name, `await session.restore("saved"); [saved, typeof _1, typeof replayed].join("|")`, "end|undefined|undefined")
}

func TestMCPWrappedNativeArgumentHelp(t *testing.T) {
	c := openLegacyWindowClient(t, t.TempDir(), "", "readonly")
	defer c.close()
	msg := runtimeFailure(t, c, "wrapped", `
		const mod = require("fs")
		const read = mod.read
		mod.read = (...args) => read(...args)
		await mod.read(undefined)
	`)
	const link = `help("function:fs:read")`
	if !strings.Contains(msg, link) || strings.Contains(msg, "pass the called function") {
		t.Fatalf("expected native catalog help: %s", msg)
	}
	c.want(t, "wrapped", `String(!help(mod.read).includes("maxBytes") && `+link+`.includes("maxBytes"))`, "true")
}
