package window

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/subagent"
)

func submitWindowTurn(t *testing.T, w *Window, code string) (console.SubmitOutcome, []console.WindowEvent) {
	t.Helper()
	var events []console.WindowEvent
	out, err := w.Submit(t.Context(), console.SubmitRequest{
		Actor: "user",
		Code:  code,
	}, func(ev console.WindowEvent) error {
		events = append(events, ev)
		return nil
	})
	if err != nil {
		t.Fatalf("Submit(%q) error: %v", code, err)
	}
	return out, events
}

func TestWindowSubagentNonPollutionOfMainUnderscoreAndVars(t *testing.T) {
	var seenEvents []subagent.TaskEvent
	var evMu sync.Mutex

	cfg := Config{
		HumanActor: "user",
	}
	bridge, err := AttachSubagent(&cfg, SubagentBridgeConfig{
		ParentSessionID: "win-main-1",
		Getenv:          func(string) string { return "" },
		Budget:          subagent.Budget{MaxConcurrent: 3, MaxDuration: 10 * time.Second},
		OnTaskEvent: func(ev subagent.TaskEvent) {
			evMu.Lock()
			seenEvents = append(seenEvents, ev)
			evMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("AttachSubagent: %v", err)
	}
	t.Cleanup(func() { _ = bridge.Close() })

	w, err := New(cfg)
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })

	// Turn 1: establish main-window variable `mainVal` and `_` / `_1`.
	submitWindowTurn(t, w, `const mainVal = 100; mainVal + 1`)

	// Turn 2: spawn two background subagents without awaiting them.
	// Both mutate their own globals, log private text, and return distinct results.
	_, evs2 := submitWindowTurn(t, w, `
		const sa = require("subagent");
		const t1 = sa.spawn({
			title: "bg-job-1",
			code: "globalThis.mainVal = 999; console.log('sub1-hidden-log'); await new Promise(r => setTimeout(r, 30)); 'bg-result-1'"
		});
		const t2 = sa.spawn({
			title: "bg-job-2",
			code: "globalThis.mainVal = 888; console.log('sub2-hidden-log'); await new Promise(r => setTimeout(r, 40)); 'bg-result-2'"
		});
		({ id1: t1.id, id2: t2.id })
	`)
	_ = evs2

	// Wait in Go until BOTH background subagents finish completely while main window is idle!
	tasks := bridge.Manager().List()
	if len(tasks) != 2 {
		t.Fatalf("expected 2 spawned tasks, got %d", len(tasks))
	}
	for _, tk := range tasks {
		res, wErr := bridge.Manager().Wait(t.Context(), tk.ID, 5*time.Second)
		if wErr != nil || !res.OK {
			t.Fatalf("background task %s failed: res=%+v err=%v", tk.ID, res, wErr)
		}
	}

	// Turn 3: verify background completions NEVER polluted main VM variables,
	// NEVER changed `_` or `_1`/`_2`, and NEVER inserted extra turns or logs!
	_, evs3 := submitWindowTurn(t, w, `JSON.stringify({ mainVal, _1, prevHasId1: Boolean(_ && _.id1 === t1.id), turnCount: session.status().turn_count })`)
	var turn3Val string
	for _, ev := range evs3 {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			turn3Val = fmt.Sprint(ev.ToolResult.Result)
		}
	}
	if !strings.Contains(turn3Val, `"mainVal":100`) || !strings.Contains(turn3Val, `"_1":101`) || !strings.Contains(turn3Val, `"prevHasId1":true`) {
		t.Fatalf("background subagent completion polluted main VM or _/_n! got=%s", turn3Val)
	}
	// PublicRecord MUST NOT contain subagent private logs!
	for _, tr := range w.Record().History(0) {
		resText := fmt.Sprint(tr.Result)
		if strings.Contains(resText, "sub1-hidden-log") || strings.Contains(resText, "sub2-hidden-log") {
			t.Fatalf("subagent private log leaked into main window record: %+v", tr)
		}
		for _, lg := range tr.Logs {
			if strings.Contains(lg.Message, "sub1-hidden-log") || strings.Contains(lg.Message, "sub2-hidden-log") {
				t.Fatalf("subagent private log leaked into main window logs: %+v", lg)
			}
		}
	}

	// Turn 4: explicit subagent.result(id) produces ONLY ONE normal turn result!
	beforeTurns := len(w.Record().History(0))
	_, evs4 := submitWindowTurn(t, w, `require("subagent").result(t1.id).value`)
	afterTurns := len(w.Record().History(0))
	if afterTurns-beforeTurns != 1 {
		t.Fatalf("explicit result() must produce exactly 1 parent turn, got delta=%d", afterTurns-beforeTurns)
	}
	resultEvents := 0
	var gotVal string
	for _, ev := range evs4 {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			resultEvents++
			gotVal = fmt.Sprint(ev.ToolResult.Result)
		}
	}
	if resultEvents != 1 || !strings.Contains(gotVal, "bg-result-1") {
		t.Fatalf("expected 1 normal turn result 'bg-result-1', got count=%d val=%q", resultEvents, gotVal)
	}

	// Turn 5: parent-turn `await subagent.wait(...)` produces ONLY ONE normal turn result!
	beforeWait := len(w.Record().History(0))
	_, evs5 := submitWindowTurn(t, w, `
		const t3 = require("subagent").spawn({ title: "awaited", code: "21 * 2" });
		(await require("subagent").wait(t3.id)).value
	`)
	afterWait := len(w.Record().History(0))
	if afterWait-beforeWait != 1 {
		t.Fatalf("parent-turn await wait() must produce exactly 1 parent turn, got delta=%d", afterWait-beforeWait)
	}
	waitResultEvents := 0
	var waitVal string
	for _, ev := range evs5 {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			waitResultEvents++
			waitVal = fmt.Sprint(ev.ToolResult.Result)
		}
	}
	if waitResultEvents != 1 || waitVal != "42" {
		t.Fatalf("expected 1 normal turn result '42', got count=%d val=%q", waitResultEvents, waitVal)
	}
}

func TestWindowSubagentHostBridgeAndReadOnlyFS(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "readme.txt"), []byte("hello-readonly"), 0o644); err != nil {
		t.Fatal(err)
	}

	key := host.SessionKey{Namespace: "test-sub", Name: "w1"}
	hbCfg := HostBridgeConfig{
		Key:        key,
		HumanActor: "user",
	}
	subBridge, err := AttachSubagentToHostBridge(&hbCfg, SubagentBridgeConfig{
		ParentSessionID: "host-w1",
		WorkDir:         dir,
		ConfineWorkDir:  true,
		ParentHostCaps:  hostcap.FullLocal(), // Parent has full fs+exec+env, child MUST clamp to FSRead only!
		Getenv:          func(string) string { return "" },
	})
	if err != nil {
		t.Fatalf("AttachSubagentToHostBridge: %v", err)
	}
	t.Cleanup(func() { _ = subBridge.Close() })

	hb := NewHostBridgeWithConfig(hbCfg)
	mgr, err := host.NewManager(host.Config{
		DisableReaper: true,
		VMFactory:     hb.VMFactory(),
		DefaultCWD:    dir,
	})
	if err != nil {
		t.Fatalf("host.NewManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	if _, err := mgr.Acquire(t.Context(), key, host.AcquireOptions{CWD: dir}); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	ctrl := mgr.SessionControl(key)
	w, err := New(Config{
		HumanActor:         "user",
		WorkDir:            dir,
		HostBridge:         hb,
		HostSessionControl: ctrl,
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })

	// 1. Subagent CAN read workspace file via clamped read-only fs!
	_, evsRead := submitWindowTurn(t, w, `
		const sa = require("subagent");
		const tRead = sa.spawn({
			title: "read-file",
			code: 'const fsp = require("node:fs/promises"); await fsp.readFile("readme.txt", "utf8")'
		});
		(await sa.wait(tRead.id)).value
	`)
	foundHello := false
	for _, ev := range evsRead {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil && strings.Contains(fmt.Sprint(ev.ToolResult.Result), "hello-readonly") {
			foundHello = true
		}
	}
	if !foundHello {
		t.Fatalf("read-only subagent failed to read workspace file: %+v", evsRead)
	}

	// 2. Subagent CANNOT write workspace file even though parent had hostcap.FullLocal()!
	_, evsWrite := submitWindowTurn(t, w, `
		const sa = require("subagent");
		const tWrite = sa.spawn({
			title: "attempt-write",
			code: 'const fsp = require("node:fs/promises"); await fsp.writeFile("hacked.txt", "nope")'
		});
		JSON.stringify(await sa.wait(tWrite.id))
	`)
	var writeRes string
	for _, ev := range evsWrite {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			writeRes = fmt.Sprint(ev.ToolResult.Result)
		}
	}
	if !strings.Contains(writeRes, `"ok":false`) {
		t.Fatalf("read-only subagent unexpectedly succeeded writing a file! res=%s", writeRes)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "hacked.txt")); statErr == nil {
		t.Fatalf("read-only subagent created hacked.txt on disk!")
	}
}

type windowMockLLM struct {
	mu        sync.Mutex
	seenTools [][]string
	calls     int
}

func (m *windowMockLLM) Stream(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	names := make([]string, len(req.Tools))
	for i, td := range req.Tools {
		names[i] = td.Name
	}
	m.seenTools = append(m.seenTools, names)
	m.calls++
	if m.calls == 1 {
		args, _ := json.Marshal(map[string]any{
			"code": `const sa = require("subagent"); const t = sa.spawn({ title: "calc", code: "6 * 7" }); (await sa.wait(t.id)).value`,
		})
		tc := llm.ToolCall{ID: "c1", Name: "run_code", Arguments: args}
		if emit != nil {
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
		}
		return llm.Response{
			Model:      req.Model,
			ToolCalls:  []llm.ToolCall{tc},
			StopReason: llm.StopReasonToolUse,
		}, nil
	}
	if emit != nil {
		_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "The subagent computed 42."})
		_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
	}
	return llm.Response{
		Model:      req.Model,
		Content:    "The subagent computed 42.",
		StopReason: llm.StopReasonEndTurn,
	}, nil
}

func TestWindowSubagentAgentStillHasSingleRunCodeToolOnly(t *testing.T) {
	mock := &windowMockLLM{}
	cfg := Config{
		HumanActor: "user",
		Agent: &DoroConfig{
			Name:   "doro",
			Client: mock,
			Model:  "mock-model",
		},
	}
	bridge, err := AttachSubagent(&cfg, SubagentBridgeConfig{
		Getenv: func(string) string { return "" },
	})
	if err != nil {
		t.Fatalf("AttachSubagent: %v", err)
	}
	t.Cleanup(func() { _ = bridge.Close() })

	w, err := New(cfg)
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })

	_, evs := submitWindowTurn(t, w, `// dispatch a subagent to compute 6*7`)
	gotReply := false
	for _, ev := range evs {
		if ev.Type == console.EventTextDelta && strings.Contains(ev.Text, "42") {
			gotReply = true
		}
	}
	if !gotReply {
		t.Fatalf("expected agent reply mentioning 42, events=%+v", evs)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.seenTools) < 2 {
		t.Fatalf("expected >= 2 LLM requests, got %d", len(mock.seenTools))
	}
	for i, tools := range mock.seenTools {
		if len(tools) != 1 || tools[0] != "run_code" {
			t.Fatalf("LLM step %d saw tools %v; model MUST have ONLY [run_code]", i, tools)
		}
	}
}
