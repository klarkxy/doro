package verify

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestDoroModeReceipts runs the Skill examples against a real stdio server.
// A fresh one-shot VM evaluates the caller's JS on each actual tool reply,
// keeping the named window's history free of test code.
func TestDoroModeReceipts(t *testing.T) {
	bin := buildSharedDoroBinary(t)
	env, work, archive := isolatedEnv(t), t.TempDir(), t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	start := func() *mcpSubprocess {
		return startRealMCPSubprocess(t, ctx, bin, env, work, "mcp",
			"--cap", "fs,exec", "--workdir", work, "--confine-workdir", "--archive-dir", archive)
	}
	p := start()
	call := func(args map[string]any) *mcp.CallToolResult {
		t.Helper()
		reply, err := p.session.CallTool(ctx, &mcp.CallToolParams{Name: "run_code", Arguments: args})
		if err != nil {
			t.Fatalf("run_code: %v (stderr=%q)", err, p.stderr.String())
		}
		return reply
	}
	example := func(info string) string {
		t.Helper()
		return integrationExample(t, "doro-mode/SKILL.md", info)
	}
	handler := example("js receipt") + "\nreadReceipt(inputs)"
	for _, status := range []string{"busy", "pool_busy"} {
		reply := call(map[string]any{"code": handler, "inputs": map[string]any{"isError": true, "structuredContent": map[string]any{"status": status, "has_result": false}}})
		out := decodeMCPOutput(t, reply)
		got, ok := out.Result.(map[string]any)
		if !ok || got["kind"] != "not-run" {
			t.Fatalf("unexpected %s classification: %+v", status, out)
		}
	}
	run := func(args map[string]any, status, kind string) mcpserver.RunCodeOutput {
		t.Helper()
		reply := call(args)
		out := decodeMCPOutput(t, reply)
		wantResult := kind == "value" || kind == "undefined" || kind == "preview"
		if out.Status != status || out.HasResult != wantResult || reply.IsError != (kind == "error") {
			t.Fatalf("%v: want %s/%s, got isError=%t %+v", args, status, kind, reply.IsError, out)
		}
		if kind == "error" && (out.Error == nil || out.Error.Message == "") {
			t.Fatalf("missing diagnostic: %+v", out)
		}
		handledReply := call(map[string]any{
			"code":   handler,
			"inputs": map[string]any{"isError": reply.IsError, "structuredContent": reply.StructuredContent},
		})
		// Compare the two wire objects directly so both retain SDK json.Number values.
		raw, _ := reply.StructuredContent.(map[string]any)
		handled, _ := handledReply.StructuredContent.(map[string]any)
		got, ok := handled["result"].(map[string]any)
		if handled["status"] != "completed" || !ok || got["kind"] != kind || !reflect.DeepEqual(got["receipt"], raw) {
			t.Fatalf("readReceipt should report %s and preserve %+v, got %+v", kind, reply.StructuredContent, handled)
		}
		if value, present := got["value"]; kind == "value" && (!present || !reflect.DeepEqual(value, raw["result"])) {
			t.Fatalf("readReceipt dropped value: got %#v, want %#v", got, out.Result)
		}
		if _, hasTurn := raw["turn_seq"]; kind == "not-run" && hasTurn {
			t.Fatalf("archive notice consumed a turn: %+v", raw)
		}
		trace, err := json.Marshal(raw)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: %s", kind, trace)
		return out
	}
	sequence := func(info string, kinds ...string) []mcpserver.RunCodeOutput {
		t.Helper()
		lines := strings.Split(example(info), "\n")
		if len(lines) != len(kinds) {
			t.Fatalf("%s: expected %d calls, got %d", info, len(kinds), len(lines))
		}
		var turns []mcpserver.RunCodeOutput
		for i, line := range lines {
			var args map[string]any
			if err := json.Unmarshal([]byte(line), &args); err != nil {
				t.Fatal(err)
			}
			status := "completed"
			if kinds[i] == "error" {
				status = "runtime_error"
			}
			out := run(args, status, kinds[i])
			if out.TurnSeq != int64(i+1) || out.VMGeneration != 1 || out.SessionID == "" || (i > 0 && out.SessionID != turns[0].SessionID) {
				t.Fatalf("%s call %d lost window identity or numbering: %+v", info, i+1, out)
			}
			turns = append(turns, out)
		}
		return turns
	}

	// A transport failure has no usable tool receipt. Never infer success.
	missing := decodeMCPOutput(t, call(map[string]any{"code": handler, "inputs": map[string]any{}}))
	if missing.Status != "runtime_error" || missing.Error == nil || !strings.Contains(missing.Error.Message, "Missing run_code receipt") {
		t.Fatalf("missing reply should stop processing: %+v", missing)
	}

	block := sequence("jsonl block", "no-result", "no-result", "value")
	if block[2].Result != float64(42) {
		t.Fatalf("explicit return: %+v", block[2])
	}
	for _, tc := range []struct {
		code, kind string
		want       any
	}{
		{"return;", "no-result", nil},
		{"undefined", "undefined", "undefined"},
		{"return undefined", "undefined", "undefined"},
		{"null", "value", nil},
		{"0", "value", float64(0)},
		{"false", "value", false},
		{`""`, "value", ""},
		{"[]", "value", []any{}},
		{`"undefined"`, "value", "undefined"},
	} {
		out := run(map[string]any{"code": tc.code}, "completed", tc.kind)
		if !reflect.DeepEqual(out.Result, tc.want) || out.IsNull != (tc.code == "null") || out.IsUndefined != (tc.kind == "undefined") {
			t.Fatalf("%s: unexpected receipt %+v", tc.code, out)
		}
	}
	run(map[string]any{"code": "(() => 1)"}, "completed", "preview")

	seed := sequence("jsonl history", "value", "no-result", "error")[0]
	basket := func(code string, turn int64, gen int) mcpserver.RunCodeOutput {
		t.Helper()
		out := run(map[string]any{"session": "basket", "code": code}, "completed", "value")
		if out.SessionID != seed.SessionID || out.TurnSeq != turn || out.VMGeneration != gen {
			t.Fatalf("want session %s turn %d vm %d, got %+v", seed.SessionID, turn, gen, out)
		}
		return out
	}
	compared := basket(example("js compare"), 4, 1)
	if !reflect.DeepEqual(compared.Result, map[string]any{
		"before": "[10,20]", "now": float64(12), "same": true, "error": "check", "sum": float64(32),
	}) {
		t.Fatalf("history vs live result: %+v", compared)
	}
	stopped := run(map[string]any{
		"session": "basket", "code": "await sleep(10000)", "timeout_ms": 250,
	}, "timeout", "error")
	if stopped.SessionID != seed.SessionID || stopped.VMGeneration != 1 || stopped.TurnSeq != 5 ||
		!stopped.StatePartial || stopped.SessionClosed || stopped.Notice == "" {
		t.Fatalf("expected a recoverable soft timeout: %+v", stopped)
	}
	if resumed := basket("total(rows)", 6, 1); resumed.Result != float64(32) {
		t.Fatalf("state lost after timeout: %+v", resumed)
	}

	// Check that this exact write is possible before using it as an external
	// execution marker. A VM-local flag would disappear during a rebuild.
	const marker = `await require("node:fs/promises").writeFile("marker.txt", inputs.value); return true;`
	checkMarker := func() {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(work, "marker.txt"))
		if err != nil || string(data) != "ready" {
			t.Fatalf("unexpected external marker %q: %v", data, err)
		}
	}
	run(map[string]any{"code": marker, "inputs": map[string]any{"value": "ready"}}, "completed", "value")
	checkMarker()
	if err := p.CloseGracefully(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	p = start()
	wake := run(map[string]any{
		"session": "basket", "code": marker, "inputs": map[string]any{"value": "replayed"},
	}, "session_archived", "not-run")
	if wake.SessionID != seed.SessionID || wake.VMGeneration != 2 || wake.TurnSeq != 0 ||
		!wake.SessionRebuilt || !strings.Contains(wake.Notice, "not executed") || !strings.Contains(wake.Notice, "session.restore()") {
		t.Fatalf("missing two-beat wake instructions: %+v", wake)
	}
	checkMarker()

	// Deliberately send only the new inspection request on beat two.
	inspect := basket(example("js inspect"), 7, 2)
	state, _ := inspect.Result.(map[string]any)
	if state["latest"] != "undefined" || state["old"] != "undefined" ||
		state["data"] != "undefined" || state["fn"] != "undefined" ||
		!reflect.DeepEqual(state["previous"], []any{float64(6), float64(1)}) {
		t.Fatalf("unexpected state after wake: %+v", inspect)
	}
	bindings, _ := state["bindings"].([]any)
	byName := make(map[string]map[string]any)
	for _, item := range bindings {
		b, _ := item.(map[string]any)
		name, _ := b["name"].(string)
		byName[name] = b
	}
	reason, _ := byName["total"]["unarchived_reason"].(string)
	if byName["rows"]["restorable"] != true || byName["total"]["restorable"] != false || reason == "" {
		t.Fatalf("unexpected manifest: %+v", bindings)
	}
	restore := example("js restore")
	restored := basket(restore, 8, 2)
	if !reflect.DeepEqual(restored.Result, map[string]any{
		"restored": []any{"rows"}, "skipped": []any{map[string]any{"name": "total", "reason": reason}}, "sum": float64(32),
	}) {
		t.Fatalf("expected restored data and a redeclared function: %+v", restored)
	}
	continued := basket(`return [total(rows), typeof label, typeof _1, _8.sum, (await session.status()).turn_count]`, 9, 2)
	if !reflect.DeepEqual(continued.Result, []any{float64(32), "undefined", "undefined", float64(32), float64(8)}) {
		t.Fatalf("expected selective restore and logical numbering: %+v", continued)
	}
	// No saved inputs: the example must stop before computing a sum.
	empty := run(map[string]any{"session": "empty", "code": restore}, "completed", "value")
	report, _ := empty.Result.(map[string]any)
	skipped, _ := report["skipped"].([]any)
	if _, computed := report["sum"]; computed || len(skipped) != 2 {
		t.Fatalf("missing data should produce a skip report: %+v", empty)
	}
	if err := p.CloseGracefully(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	checkMarker()
}
