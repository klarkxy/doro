package mcpserver

import (
	"encoding/json"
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

func TestMCPOneShotHistoryHints(t *testing.T) {
	c := openWindowClient(t, t.TempDir(), "", "readonly")
	defer c.close()
	for _, ref := range []string{"_0", "_01", "_9007199254740992", "_9007199254740991", "_1"} {
		res, err := c.cs.CallTool(t.Context(), &mcp.CallToolParams{Name: RunCodeToolName, Arguments: map[string]any{"code": ref}})
		if err != nil || !res.IsError {
			t.Fatalf("%s: %v, %v", ref, res, err)
		}
		out := decodeRunCodeOutput(t, res)
		valid := ref == "_1" || ref == "_9007199254740991"
		if out.Error == nil || strings.Contains(out.Error.Message, "(hint:") != valid ||
			strings.Contains(out.Notice, "One-shot windows") != valid || strings.Contains(out.Error.Message, "may still be in _") {
			t.Errorf("%s: error=%v, notice=%q", ref, out.Error, out.Notice)
		}
	}
}

func TestMissingHistoryRefWithRuntimeHint(t *testing.T) {
	for message, want := range map[string]bool{
		"ReferenceError: _3 is not defined":                            true,
		"ReferenceError: _3 is not defined (hint: call help())":        true,
		"ReferenceError: _0 is not defined":                            false,
		"ReferenceError: otherName is not defined (hint: call help())": false,
		"ReferenceError: _3 is not defined in some other object":       false,
	} {
		if isMissingHistoryRef(message) != want {
			t.Errorf("incorrect history recovery classification for %q", message)
		}
	}
}

func TestMCPResultIndependentNotices(t *testing.T) {
	sub := host.SubmitResult{State: host.StateHot, Result: mode.Result{
		HasResult: true, ResultRef: "_42", Truncated: true, LogsTruncated: true, BackgroundLogsTruncated: true,
	}}
	out := RunCodeOutput{Notice: "Earlier notice."}
	applyResultHints(&out, sub)
	got := out.Notice
	for _, part := range []string{"Earlier notice.", "_42", "Foreground logs", "Background logs"} {
		if !strings.Contains(got, part) {
			t.Errorf("%q missing %q", got, part)
		}
	}
	sub.Result.Truncated = false
	sub.Result.LogsTruncated = false
	out = RunCodeOutput{}
	applyResultHints(&out, sub)
	if got = out.Notice; !strings.HasPrefix(got, "Background logs") || strings.Contains(got, "_42") {
		t.Fatal(got)
	}
}

func TestMCPHistoryHintAfterSessionChange(t *testing.T) {
	c := openWindowClient(t, t.TempDir(), t.TempDir(), "readonly")
	defer c.close()
	for _, action := range []string{"reset", "close"} {
		c.run(t, action, "42")
		res, err := c.cs.CallTool(t.Context(), &mcp.CallToolParams{Name: RunCodeToolName, Arguments: map[string]any{
			"session": action, "code": "await session." + action + "(); delete globalThis._1; _1",
		}})
		if err != nil || !res.IsError {
			t.Fatalf("%s: %v, %v", action, res, err)
		}
		out := decodeRunCodeOutput(t, res)
		if out.Error == nil || !strings.Contains(out.Error.Message, "ReferenceError: _1 is not defined") ||
			out.SessionClosed != (action == "close") || out.SessionRebuilt != (action == "reset") {
			t.Fatalf("%s: %+v", action, out)
		}
		combined := out.Error.Message + " " + out.Notice
		if !strings.Contains(out.Notice, action) || strings.Contains(combined, "may still be in _") ||
			strings.Contains(combined, "session.history()") || strings.Contains(combined, "session.restore(") {
			t.Errorf("%s: stale or missing recovery advice: %s", action, combined)
		}
		c.want(t, action, "[typeof _, typeof _1].join('|')", "undefined|undefined")
	}
}

func TestMCPExpiredHintOnlyChangesReceipt(t *testing.T) {
	const ref = "ReferenceError: _9 is not defined"
	const original = ref + " (hint: save _)"
	jsErr := &mode.Error{Status: mode.StatusRuntimeError, Message: original, Filename: "turn-10.js", Line: 3, HintAdded: true}
	sub := host.SubmitResult{State: host.StateHot, Result: mode.Result{
		Status: mode.StatusRuntimeError, Error: jsErr, SessionClosed: true, LogsTruncated: true,
	}}
	out := RunCodeOutput{Notice: "Earlier notice.", Error: jsErr}
	applyResultHints(&out, sub)
	if !jsErr.HintAdded || out.Error.HintAdded {
		t.Fatalf("incorrect provenance: original=%+v receipt=%+v", jsErr, out.Error)
	}
	if jsErr.Message != original || out.Error.Message != ref || out.Error.Filename != jsErr.Filename || out.Error.Line != jsErr.Line {
		t.Fatalf("original=%+v receipt=%+v", jsErr, out.Error)
	}
	for _, part := range []string{"Earlier notice.", "window closed", "Foreground logs"} {
		if !strings.Contains(out.Notice, part) {
			t.Errorf("%q missing %q", out.Notice, part)
		}
	}
}

func TestMCPPreservesScriptHistoryHintAfterSessionChange(t *testing.T) {
	c := openWindowClient(t, t.TempDir(), t.TempDir(), "readonly")
	defer c.close()
	// Even a byte-for-byte copy of a VM hint belongs to the script on rethrow.
	generated := runtimeFailure(t, c, "source", "_9")
	if !strings.Contains(generated, " (hint: ") {
		t.Fatalf("missing source hint: %q", generated)
	}
	for _, action := range []string{"reset", "close"} {
		for _, msg := range []string{"ReferenceError: _9 is not defined (hint: keep my explanation)", generated} {
			res, err := c.cs.CallTool(t.Context(), &mcp.CallToolParams{Name: RunCodeToolName, Arguments: map[string]any{
				"session": action, "code": "await session." + action + "(); throw inputs.message",
				"inputs": map[string]any{"message": msg},
			}})
			if err != nil || !res.IsError || len(res.Content) != 1 {
				t.Fatalf("%s: %v, %v", action, res, err)
			}
			out := decodeRunCodeOutput(t, res)
			var serialized RunCodeOutput
			body, ok := res.Content[0].(*mcp.TextContent)
			if !ok || json.Unmarshal([]byte(body.Text), &serialized) != nil {
				t.Fatalf("%s: expected JSON text: %v", action, res.Content)
			}
			for _, got := range []RunCodeOutput{out, serialized} {
				if got.Error == nil || got.Error.Message != msg || !strings.Contains(got.Notice, action) {
					t.Errorf("%s: expected unchanged %q, got %v with notice %q", action, msg, got.Error, got.Notice)
				}
			}
		}
	}
}
