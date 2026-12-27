package mcpserver

import (
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/mode"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPResultBinding(t *testing.T) {
	c := openWindowClient(t, t.TempDir(), "", "readonly")
	defer c.close()
	const big = `"x".repeat(70000)`
	const protect = `Object.defineProperty(globalThis, "_1", {value: "mine", configurable: false}); `

	for _, tc := range []struct {
		name, setup, contains, excludes, probe, want string
	}{
		{"owned", `const _ = "mine"; `, "available in _1", "full", `[_, _1.length].join("|")`, "mine|70000"},
		{"fallback", protect, "available in _ ", "available in _1", `[_.length, _1].join("|")`, "70000|mine"},
		{"blocked", protect + `const _ = "mine"; `, "No automatic history", "available in _", `[_, _1].join("|")`, "mine|mine"},
		{"shadow", `globalThis = {}; `, "available in _1", "untruncated", `String(_1.length)`, "70000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := c.run(t, tc.name, tc.setup+big)
			if !out.Truncated || !strings.Contains(out.Notice, tc.contains) || strings.Contains(out.Notice, tc.excludes) {
				t.Errorf("incorrect binding: %q", out.Notice)
			}
			c.want(t, tc.name, tc.probe, tc.want)
		})
	}
}

func TestMCPResultLifetime(t *testing.T) {
	c := openWindowClient(t, t.TempDir(), t.TempDir(), "readonly")
	defer c.close()
	const big = `"a".repeat(70000)`
	for _, tc := range []struct {
		name, setup, reason, advice string
	}{
		{"", "", "one-shot", "named session"},
		{"reset", "await session.reset(); ", "reset", "Recompute"},
		{"closed", "await session.close(); ", "closed", "new named session"},
	} {
		out := c.run(t, tc.name, tc.setup+big)
		if !out.Truncated || strings.Contains(out.Notice, "available in _") || !strings.Contains(out.Notice, tc.reason) ||
			!strings.Contains(out.Notice, tc.advice) || (tc.name != "reset" && !out.SessionClosed) {
			t.Fatalf("session %q, closed=%t: %q", tc.name, out.SessionClosed, out.Notice)
		}
		if tc.name != "" {
			c.want(t, tc.name, "typeof _1", "undefined")
		}
	}

	first := c.run(t, "archived", `const saved = "kept"; `+big)
	if _, err := c.srv.HostManager().Archive(t.Context(), c.key("archived"), host.ArchiveReasonManual); err != nil {
		t.Fatal(err)
	}
	wake := c.run(t, first.SessionID, `throw Error("must not execute")`)
	if wake.Status != "session_archived" || !strings.Contains(wake.Notice, "_n references expired") ||
		!strings.Contains(wake.Notice, "session.restore()") || wake.VMGeneration == first.VMGeneration {
		t.Fatal(wake)
	}
	c.want(t, first.SessionID, `await session.restore("saved"); [typeof _1,saved].join("|")`, "undefined|kept")
}

func TestMCPResultHistoryEvictionAndDeletion(t *testing.T) {
	c := openWindowClient(t, t.TempDir(), "", "readonly")
	defer c.close()
	// With 65 registered results, dir() indexes _2 through _65 and help()
	// shows only _50 through _65. An older binding can still be read.
	c.run(t, "history", `const saved = "x".repeat(70000); saved`)
	for range 64 {
		c.run(t, "history", "1")
	}
	c.want(t, "history", `
		const indexed = dir().filter(name => /^_\d+$/.test(name))
		const expected = Array.from({length:64}, (_,i) => "_"+(i+2))
		const shown = help().split("\n").find(line => line.startsWith("History vars: "))
		return [indexed.length, expected.every(name => indexed.includes(name)),
			shown === "History vars: "+expected.slice(-16).join(", "),
			indexed.includes("_1"), _1.length].join("|")`, "64|true|true|false|70000")
	c.want(t, "history", `delete globalThis._1; delete globalThis._2; [dir().includes("_2"), saved.length].join("|")`, "false|70000")
	for _, ref := range []string{"_1", "otherName"} {
		res, err := c.cs.CallTool(t.Context(), &mcp.CallToolParams{Name: RunCodeToolName,
			Arguments: map[string]any{"session": "history", "code": ref}})
		if err != nil || !res.IsError {
			t.Fatalf("%s: %v, %v", ref, res, err)
		}
		out := decodeRunCodeOutput(t, res)
		if strings.Contains(out.Notice, "session.history()") != (ref == "_1") {
			t.Errorf("%s: error=%v, notice=%q", ref, out.Error, out.Notice)
		}
	}
}

func TestMCPResultIndependentNotices(t *testing.T) {
	sub := host.SubmitResult{State: host.StateHot, Result: mode.Result{
		HasResult: true, ResultRef: "_42", Truncated: true, LogsTruncated: true, BackgroundLogsTruncated: true,
	}}
	got := appendTruncationHint("Earlier notice.", sub)
	for _, part := range []string{"Earlier notice.", "_42", "Foreground logs", "Background logs"} {
		if !strings.Contains(got, part) {
			t.Errorf("%q missing %q", got, part)
		}
	}
	sub.Result.Truncated = false
	sub.Result.LogsTruncated = false
	if got = appendTruncationHint("", sub); !strings.HasPrefix(got, "Background logs") || strings.Contains(got, "_42") {
		t.Fatal(got)
	}
}
