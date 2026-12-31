package subagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

func newParentSessionWithSubagent(t *testing.T, mgr *Manager, base mode.ModuleRegistry) *mode.Session {
	t.Helper()
	sess, err := mode.New(mode.Options{
		Modules: NewRegistryOverlay(base, mgr),
	})
	if err != nil {
		t.Fatalf("mode.New parent session: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return sess
}

func TestSubagentJSAPIAndHelpDiscovery(t *testing.T) {
	mgr := NewManager(ManagerConfig{
		ParentSessionID: "parent-1",
		Dispatcher:      "user",
		Getenv:          func(string) string { return "" },
	})
	t.Cleanup(func() { _ = mgr.Close() })

	sess := newParentSessionWithSubagent(t, mgr, nil)

	// 1. Discoverable via help(), help("subagent"), help(subagent.spawn), and help.search("subagent").
	res, err := sess.Submit(t.Context(), mode.Request{Code: `
		const sa = require("subagent");
		const topHelp = String(help());
		const modHelp = String(help("subagent"));
		const spawnHelp = String(help(sa.spawn));
		const searchHits = help.search("subagent");
		({
			hasSubagentInTop: topHelp.includes("subagent"),
			hasSpawnInMod: modHelp.includes("spawn") && modHelp.includes("wait") && modHelp.includes("result") && modHelp.includes("cancel"),
			hasSpawnDetail: spawnHelp.includes("independent Session"),
			searchHitCount: Array.isArray(searchHits) ? searchHits.length : (searchHits && searchHits.items ? searchHits.items.length : 0),
			exports: Object.keys(sa).sort()
		})
	`})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("help discovery failed: status=%s err=%v modeErr=%v", res.Status, err, res.Error)
	}
	m, ok := res.Value.(map[string]any)
	if !ok {
		t.Fatalf("expected object result, got %T: %#v", res.Value, res.Value)
	}
	if m["hasSubagentInTop"] != true || m["hasSpawnInMod"] != true || m["hasSpawnDetail"] != true {
		t.Fatalf("subagent help metadata incomplete: %#v", m)
	}
	gotExports, _ := m["exports"].([]any)
	wantExports := []string{"cancel", "list", "open", "result", "spawn", "status", "transcript", "wait"}
	if len(gotExports) != len(wantExports) {
		t.Fatalf("exports mismatch: got=%v want=%v", gotExports, wantExports)
	}
	for i, want := range wantExports {
		if gotExports[i] != want {
			t.Fatalf("export[%d]=%v want=%q", i, gotExports[i], want)
		}
	}
}

func TestSubagentConcurrentIsolationAndIndividualCancel(t *testing.T) {
	var openedIDs []string
	var openMu sync.Mutex

	mgr := NewManager(ManagerConfig{
		ParentSessionID: "parent-iso",
		Budget:          Budget{MaxConcurrent: 3, MaxDuration: 15 * time.Second},
		Getenv:          func(string) string { return "" },
		OnOpenTask: func(snap TaskSnapshot) {
			openMu.Lock()
			openedIDs = append(openedIDs, snap.ID)
			openMu.Unlock()
		},
	})
	t.Cleanup(func() { _ = mgr.Close() })

	sess := newParentSessionWithSubagent(t, mgr, nil)

	// Define parent VM variable that subagents MUST NOT mutate.
	res, err := sess.Submit(t.Context(), mode.Request{Code: `
		globalThis.sharedName = "parent-value";
		const sa = require("subagent");

		const t1 = sa.spawn({
			title: "slow-cancelable",
			code: "globalThis.sharedName = 'sub1'; console.log('sub1-private-log'); await new Promise(r => setTimeout(r, 5000)); 'never-reached'",
			inputs: { tag: "t1" }
		});
		const t2 = sa.spawn({
			title: "fast-compute",
			code: "globalThis.sharedName = 'sub2'; console.log('sub2-private-log'); await new Promise(r => setTimeout(r, 40)); ({ tag: inputs.tag, sum: inputs.nums.reduce((a,b) => a+b, 0), own: globalThis.sharedName })",
			inputs: { tag: "t2", nums: [10, 20, 30] }
		});

		const listRunning = sa.list();
		const openRes = sa.open(t2.id);
		const cancelRes = sa.cancel(t1.id, { reason: "stop task 1 only" });
		const r2 = await sa.wait(t2.id);
		const r1 = sa.result(t1.id);
		const tr2 = sa.transcript(t2.id);
		const tr1 = sa.transcript(t1.id);

		({
			parentVar: globalThis.sharedName,
			t1ID: t1.id,
			t2ID: t2.id,
			t1Readonly: t1.readonly,
			listCount: listRunning.length,
			openOpened: openRes.opened,
			cancelCanceled: cancelRes.canceled,
			cancelStatus: cancelRes.status,
			r2OK: r2.ok,
			r2Status: r2.status,
			r2Val: r2.value,
			r1OK: r1.ok,
			r1Status: r1.status,
			tr2Count: tr2.entries.length,
			tr2HasLog: tr2.entries.some(e => e.text.includes("sub2-private-log")),
			tr1HasCancel: tr1.entries.some(e => e.kind === "cancel"),
			diffSessions: sa.status(t1.id).child_session_id !== sa.status(t2.id).child_session_id
		})
	`})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("concurrent isolation test failed: status=%s err=%v modeErr=%v", res.Status, err, res.Error)
	}
	m := res.Value.(map[string]any)
	if m["parentVar"] != "parent-value" {
		t.Fatalf("subagent polluted parent VM global! got=%v", m["parentVar"])
	}
	if m["t1Readonly"] != true {
		t.Fatalf("expected readonly=true, got=%v", m["t1Readonly"])
	}
	if m["openOpened"] != true {
		t.Fatalf("expected open() callback to fire, got=%v", m["openOpened"])
	}
	if m["cancelCanceled"] != true || m["cancelStatus"] != "canceled" {
		t.Fatalf("cancel t1 failed: %#v", m)
	}
	if m["r2OK"] != true || m["r2Status"] != "completed" {
		t.Fatalf("canceling t1 should NOT affect t2! got=%#v", m)
	}
	r2Val, _ := m["r2Val"].(map[string]any)
	if r2Val["sum"] != int64(60) && r2Val["sum"] != float64(60) {
		t.Fatalf("unexpected r2Val: %#v", r2Val)
	}
	if m["r1OK"] != false || m["r1Status"] != "canceled" {
		t.Fatalf("expected r1 canceled, got=%#v", m)
	}
	if m["tr2HasLog"] != true || m["tr1HasCancel"] != true {
		t.Fatalf("independent transcripts missing expected entries: %#v", m)
	}
	if m["diffSessions"] != true {
		t.Fatalf("expected distinct child_session_id values for concurrent tasks")
	}
	// Verify parent turn logs did NOT contain subagent private logs!
	for _, lg := range res.Logs {
		if strings.Contains(lg.Message, "sub2-private-log") || strings.Contains(lg.Message, "sub1-private-log") {
			t.Fatalf("subagent log leaked into parent turn logs: %+v", lg)
		}
	}
	openMu.Lock()
	defer openMu.Unlock()
	if len(openedIDs) != 1 || openedIDs[0] != m["t2ID"] {
		t.Fatalf("unexpected OnOpenTask calls: %v", openedIDs)
	}
}

func TestSubagentReadOnlyGuardAnd457HookPoints(t *testing.T) {
	// 1. Default Phase-1 (#456) ReadOnlyWritePolicy rejects all write/mutating requests.
	mgr := NewManager(ManagerConfig{
		ParentSessionID: "parent-ro",
		Getenv:          func(string) string { return "" },
	})
	t.Cleanup(func() { _ = mgr.Close() })
	sess := newParentSessionWithSubagent(t, mgr, nil)

	rejectedCases := []struct {
		name     string
		js       string
		wantCode string
	}{
		{"mode_write", `require("subagent").spawn({ code: "1", mode: "write" })`, "readonly_violation"},
		{"write_flag", `require("subagent").spawn({ code: "1", write: true })`, "readonly_violation"},
		{"allowWrite_flag", `require("subagent").spawn({ code: "1", allowWrite: true })`, "readonly_violation"},
		{"writePaths", `require("subagent").spawn({ code: "1", writePaths: ["foo.txt"] })`, "readonly_violation"},
		{"cap_fs_write", `require("subagent").spawn({ code: "1", capabilities: ["fs_write"] })`, "readonly_violation"},
		{"cap_exec", `require("subagent").spawn({ code: "1", capabilities: ["exec"] })`, "readonly_violation"},
		{"cap_subagent", `require("subagent").spawn({ code: "1", capabilities: ["subagent"] })`, "recursion_forbidden"},
	}
	for _, tc := range rejectedCases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := sess.Submit(t.Context(), mode.Request{Code: tc.js})
			if err == nil && res.Status == mode.StatusCompleted {
				t.Fatalf("%s unexpectedly succeeded: %#v", tc.name, res.Value)
			}
			msg := fmt.Sprintf("%v %v", err, res.Error)
			if !strings.Contains(msg, tc.wantCode) {
				t.Fatalf("%s expected error containing %q, got: %s", tc.name, tc.wantCode, msg)
			}
		})
	}

	// 2. Verify #457 WritePolicy + ApprovalBridge hook points wire cleanly.
	var sawWritePolicyReq WritePolicyRequest
	var sawApprovalReq TaskApprovalRequest
	outPath := filepath.Join(t.TempDir(), "out.txt")
	customMgr := NewManager(ManagerConfig{
		ParentSessionID: "parent-457",
		Dispatcher:      "doro",
		Getenv:          func(string) string { return "" },
		WritePolicy: WritePolicyFunc(func(_ context.Context, req WritePolicyRequest) (WritePolicyDecision, error) {
			sawWritePolicyReq = req
			return WritePolicyDecision{
				Allowed:           true,
				AllowedWritePaths: []string{outPath},
				ApprovalRequired:  true,
			}, nil
		}),
		ApprovalBridge: ApprovalBridgeFunc(func(_ context.Context, req TaskApprovalRequest) (approval.Reply, error) {
			sawApprovalReq = req
			return approval.Reply{Decision: approval.AllowOnce, Reason: "approved-457"}, nil
		}),
		ChildSessionFactory: func(_ context.Context, params ChildSessionParams) (*mode.Session, func() error, error) {
			// Register a test mutating host func guarded by params.Approval.
			reg := mode.NewStaticRegistry(nil)
			_ = reg.RegisterModule(mode.NativeModule{
				Name: "testwrite",
				Exports: map[string]any{
					"put": mode.NewFunc("testwrite.put", func(ctx context.Context, _ []any) (any, error) {
						if err := params.Approval.Check(ctx, approval.Action{
							Kind:         approval.ActionFSWrite,
							Mutating:     true,
							Target:       "out.txt",
							ResolvedPath: outPath,
						}, nil); err != nil {
							return nil, err
						}
						return "written", nil
					}),
				},
			})
			s, err := mode.New(mode.Options{Modules: DenySubagentRegistry(reg)})
			return s, nil, err
		},
	})
	t.Cleanup(func() { _ = customMgr.Close() })

	snap, err := customMgr.Spawn(t.Context(), SpawnRequest{
		Title:      "457-hook-test",
		Code:       `await require("testwrite").put()`,
		Mode:       CapabilityWrite,
		WritePaths: []string{outPath},
	})
	if err != nil {
		t.Fatalf("457 custom write policy spawn failed: %v", err)
	}
	res, err := customMgr.Wait(t.Context(), snap.ID, 5*time.Second)
	if err != nil || !res.OK || res.Value != "written" {
		t.Fatalf("457 approval bridge execution failed: res=%+v err=%v", res, err)
	}
	if sawWritePolicyReq.TaskID != snap.ID || sawWritePolicyReq.ParentSessionID != "parent-457" {
		t.Fatalf("WritePolicy did not receive expected request metadata: %+v", sawWritePolicyReq)
	}
	if sawApprovalReq.TaskID != snap.ID || sawApprovalReq.Dispatcher != "doro" || sawApprovalReq.Action.Target != "out.txt" {
		t.Fatalf("ApprovalBridge did not receive expected TaskApprovalRequest: %+v", sawApprovalReq)
	}
}

func TestSubagentSecurityAntiEscalationSecretsRecursionAndNesting(t *testing.T) {
	scrubber := secrets.NewSecretScrubber()
	secretVal := "sk-super-secret-value-1234567890"
	scrubber.RegisterValue(secretVal)

	// Pass a base registry that ALSO has subagent overlay to prove DenySubagentRegistry strips it!
	var mgr *Manager
	mgr = NewManager(ManagerConfig{
		ParentSessionID: "parent-sec",
		Scrubber:        scrubber,
		Budget:          Budget{MaxConcurrent: 2, MaxResultBytes: 128, MaxDuration: 5 * time.Second},
		Getenv:          func(string) string { return "" },
		ChildSessionFactory: func(_ context.Context, params ChildSessionParams) (*mode.Session, func() error, error) {
			// Verify child env ALWAYS enforces DORO_NESTED=1 and DORO_NESTING_DEPTH>=1.
			hasNested := false
			hasDepth := false
			for _, e := range params.Env {
				if e == "DORO_NESTED=1" {
					hasNested = true
				}
				if strings.HasPrefix(e, "DORO_NESTING_DEPTH=") && e != "DORO_NESTING_DEPTH=0" {
					hasDepth = true
				}
			}
			if !hasNested || !hasDepth {
				return nil, nil, fmt.Errorf("child env missing nesting guard: %v", params.Env)
			}
			// Deliberately pass parent's overlay registry through DenySubagentRegistry.
			reg := DenySubagentRegistry(NewRegistryOverlay(nil, mgr))
			s, err := mode.New(mode.Options{
				Modules:        reg,
				MaxResultBytes: params.MaxResultBytes,
			})
			return s, nil, err
		},
	})
	t.Cleanup(func() { _ = mgr.Close() })
	sess := newParentSessionWithSubagent(t, mgr, nil)

	// 1. Reject functions, Symbols, Proxies, secret handles, secret literals, host handles, and authority escalation options.
	jsRejections := []struct {
		name string
		code string
	}{
		{"fn_input", `require("subagent").spawn({ code: "1", inputs: { fn: () => 1 } })`},
		{"symbol_input", `require("subagent").spawn({ code: "1", inputs: { sym: Symbol("x") } })`},
		{"proxy_input", `require("subagent").spawn({ code: "1", inputs: { p: new Proxy({}, {}) } })`},
		{"secret_handle_marker", `require("subagent").spawn({ code: "1", inputs: { tok: { __doro_secret: true, id: "s1", label: "API" } } })`},
		{"host_handle_marker", `require("subagent").spawn({ code: "1", inputs: { h: { __doro_host_handle: true } } })`},
		{"registered_secret_literal_input", fmt.Sprintf(`require("subagent").spawn({ code: "1", inputs: { s: %q } })`, secretVal)},
		{"registered_secret_literal_code", fmt.Sprintf(`require("subagent").spawn({ code: %q })`, "const x = '"+secretVal+"'; 1")},
		{"allowNested_bypass", `require("subagent").spawn({ code: "1", allowNested: true })`},
		{"DORO_NESTED_bypass", `require("subagent").spawn({ code: "1", DORO_NESTED: "0" })`},
		{"trustMode_escalation", `require("subagent").spawn({ code: "1", trustMode: true })`},
		{"approval_escalation", `require("subagent").spawn({ code: "1", approval: "yolo" })`},
		{"shareVM_escalation", `require("subagent").spawn({ code: "1", shareVM: true })`},
		{"env_override", `require("subagent").spawn({ code: "1", env: { DORO_NESTED: "0" } })`},
		{"secretEnv_option", `require("subagent").spawn({ code: "1", secretEnv: ["TOK"] })`},
		{"budget_timeout_escalation", `require("subagent").spawn({ code: "1", timeoutMs: 999999 })`},
		{"budget_result_escalation", `require("subagent").spawn({ code: "1", maxResultBytes: 999999 })`},
	}
	for _, tc := range jsRejections {
		t.Run(tc.name, func(t *testing.T) {
			res, err := sess.Submit(t.Context(), mode.Request{Code: tc.code})
			if err == nil && res.Status == mode.StatusCompleted {
				t.Fatalf("%s unexpectedly succeeded: %#v", tc.name, res.Value)
			}
		})
	}

	// 2. Direct Go SanitizeTransferValue rejects secrets.SecretHandle, *mode.HostFunc, funcs, channels.
	if _, _, err := SanitizeTransferValue(secrets.SecretHandle{ID: "s1", Label: "TOK"}, 8, 1024, scrubber, "inputs"); !errors.Is(err, ErrSecretRejected) {
		t.Fatalf("expected ErrSecretRejected for SecretHandle, got %v", err)
	}
	if _, _, err := SanitizeTransferValue(mode.NewSyncFunc("f", nil), 8, 1024, scrubber, "inputs"); !errors.Is(err, ErrEscalationDenied) {
		t.Fatalf("expected ErrEscalationDenied for HostFunc, got %v", err)
	}
	if _, _, err := SanitizeTransferValue(make(chan int), 8, 1024, scrubber, "inputs"); !errors.Is(err, ErrEscalationDenied) {
		t.Fatalf("expected ErrEscalationDenied for chan, got %v", err)
	}

	// 3. Recursive require("subagent") inside child VM MUST fail!
	res, err := sess.Submit(t.Context(), mode.Request{Code: `
		const sa = require("subagent");
		const t = sa.spawn({ code: 'require("subagent")' });
		await sa.wait(t.id);
	`})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("wait on recursive child failed unexpectedly: %v %v", err, res.Error)
	}
	m := res.Value.(map[string]any)
	if m["ok"] != false || m["status"] != "failed" {
		t.Fatalf("expected child require('subagent') to fail, got: %#v", m)
	}

	// 4. Oversized result exceeding MaxResultBytes (128 bytes) MUST fail cleanly!
	resBig, err := sess.Submit(t.Context(), mode.Request{Code: `
		const sa = require("subagent");
		const t = sa.spawn({ code: '"x".repeat(500)' });
		await sa.wait(t.id);
	`})
	if err != nil || resBig.Status != mode.StatusCompleted {
		t.Fatalf("wait on oversized result failed unexpectedly: %v %v", err, resBig.Error)
	}
	mBig := resBig.Value.(map[string]any)
	if mBig["ok"] != false {
		t.Fatalf("expected oversized result to be rejected, got: %#v", mBig)
	}

	// 5. Manager with IsSubagent=true unconditionally forbids spawning.
	subMgr := NewManager(ManagerConfig{IsSubagent: true, Getenv: func(string) string { return "" }})
	t.Cleanup(func() { _ = subMgr.Close() })
	if _, err := subMgr.Spawn(t.Context(), SpawnRequest{Code: "1+1"}); !errors.Is(err, ErrRecursionForbidden) {
		t.Fatalf("expected ErrRecursionForbidden for IsSubagent manager, got: %v", err)
	}

	// 6. Manager in DORO_NESTED=1 env without AllowNested blocks spawning.
	nestedMgr := NewManager(ManagerConfig{
		Getenv: func(k string) string {
			if k == EnvNested {
				return "1"
			}
			if k == EnvNestingDepth {
				return "2"
			}
			return ""
		},
	})
	t.Cleanup(func() { _ = nestedMgr.Close() })
	if _, err := nestedMgr.Spawn(t.Context(), SpawnRequest{Code: "1+1"}); !errors.Is(err, ErrNestingForbidden) {
		t.Fatalf("expected ErrNestingForbidden when DORO_NESTED=1, got: %v", err)
	}
}

func TestSubagentConcurrencyLimitTimeoutErrorAndCloseCleanup(t *testing.T) {
	mgr := NewManager(ManagerConfig{
		Budget: Budget{MaxConcurrent: 2, MaxDuration: 5 * time.Second},
		Getenv: func(string) string { return "" },
	})

	// Spawn 2 slow tasks -> 3rd hits ErrConcurrencyLimit.
	t1, err := mgr.Spawn(t.Context(), SpawnRequest{Title: "slow1", Code: "await new Promise(r => setTimeout(r, 3000)); 1"})
	if err != nil {
		t.Fatalf("spawn t1: %v", err)
	}
	t2, err := mgr.Spawn(t.Context(), SpawnRequest{Title: "slow2", Code: "await new Promise(r => setTimeout(r, 3000)); 2"})
	if err != nil {
		t.Fatalf("spawn t2: %v", err)
	}
	if _, err := mgr.Spawn(t.Context(), SpawnRequest{Title: "overflow", Code: "3"}); !errors.Is(err, ErrConcurrencyLimit) {
		t.Fatalf("expected ErrConcurrencyLimit, got %v", err)
	}

	// Result() before completion returns ErrTaskNotReady.
	if _, err := mgr.Result(t1.ID); !errors.Is(err, ErrTaskNotReady) {
		t.Fatalf("expected ErrTaskNotReady for running task, got %v", err)
	}

	// Wait with short timeout returns ErrWaitTimeout without killing t1.
	if _, err := mgr.Wait(t.Context(), t1.ID, 25*time.Millisecond); !errors.Is(err, ErrWaitTimeout) {
		t.Fatalf("expected ErrWaitTimeout, got %v", err)
	}
	st1, _ := mgr.Status(t1.ID)
	if st1.Status != StatusRunning {
		t.Fatalf("wait timeout must not kill running task; status=%s", st1.Status)
	}

	// Cancel t1 frees a slot so a fast timeout task & error task can run.
	_, _, _, _ = mgr.Cancel(t1.ID, "free slot")
	_, _ = mgr.Wait(t.Context(), t1.ID, 2*time.Second)

	tTimeout, err := mgr.Spawn(t.Context(), SpawnRequest{
		Title:   "will-timeout",
		Code:    "await new Promise(r => setTimeout(r, 2000)); 'late'",
		Timeout: 60 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("spawn timeout task: %v", err)
	}
	rTimeout, err := mgr.Wait(t.Context(), tTimeout.ID, 2*time.Second)
	if err != nil || rTimeout.Status != StatusTimeout || rTimeout.Error == nil || rTimeout.Error.Code != CodeTaskTimeout {
		t.Fatalf("expected timeout result, got res=%+v err=%v", rTimeout, err)
	}

	tErr, err := mgr.Spawn(t.Context(), SpawnRequest{
		Title: "will-throw",
		Code:  `throw new Error("subagent-boom")`,
	})
	if err != nil {
		t.Fatalf("spawn error task: %v", err)
	}
	rErr, err := mgr.Wait(t.Context(), tErr.ID, 2*time.Second)
	if err != nil || rErr.Status != StatusFailed || rErr.Error == nil || !strings.Contains(rErr.Error.Message, "subagent-boom") {
		t.Fatalf("expected failed result with subagent-boom, got res=%+v err=%v", rErr, err)
	}

	// Host exit Close() cancels still-running t2 and drains all goroutines cleanly.
	if err := mgr.Close(); err != nil {
		t.Fatalf("mgr.Close: %v", err)
	}
	st2, _ := mgr.Status(t2.ID)
	if !st2.Status.IsTerminal() {
		t.Fatalf("expected t2 terminal after Close(), got %s", st2.Status)
	}
	// Spawning after Close() returns ErrManagerClosed.
	if _, err := mgr.Spawn(t.Context(), SpawnRequest{Code: "1"}); !errors.Is(err, ErrManagerClosed) {
		t.Fatalf("expected ErrManagerClosed after Close(), got %v", err)
	}
}

type mockSingleToolClient struct {
	mu          sync.Mutex
	seenTools   [][]string
	step        int
	toolCode    string
	finalAnswer string
}

func (c *mockSingleToolClient) Stream(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	names := make([]string, len(req.Tools))
	for i, td := range req.Tools {
		names[i] = td.Name
	}
	c.seenTools = append(c.seenTools, names)
	c.step++
	if c.step == 1 {
		rawArgs, _ := json.Marshal(map[string]any{"code": c.toolCode})
		tc := llm.ToolCall{
			ID:        "tc-1",
			Name:      "run_code",
			Arguments: rawArgs,
		}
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
		_ = emit(llm.Event{Type: llm.EventTextDelta, Text: c.finalAnswer})
		_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
	}
	return llm.Response{
		Model:      req.Model,
		Content:    c.finalAnswer,
		StopReason: llm.StopReasonEndTurn,
	}, nil
}

func TestSubagentPromptModeUsesOnlyRunCodeTool(t *testing.T) {
	client := &mockSingleToolClient{
		toolCode:    "task_inputs.a + task_inputs.b",
		finalAnswer: "computed 42",
	}
	mgr := NewManager(ManagerConfig{
		ParentSessionID: "parent-llm",
		Getenv:          func(string) string { return "" },
		ModelResolver: func(requested string) (llm.Client, string, string, error) {
			if requested == "" {
				requested = "mock-model"
			}
			return client, requested, "readonly subagent", nil
		},
	})
	t.Cleanup(func() { _ = mgr.Close() })

	snap, err := mgr.Spawn(t.Context(), SpawnRequest{
		Title:  "add-prompt",
		Prompt: "Compute a + b",
		Inputs: map[string]any{"a": 19, "b": 23},
	})
	if err != nil {
		t.Fatalf("spawn prompt task: %v", err)
	}
	res, err := mgr.Wait(t.Context(), snap.ID, 5*time.Second)
	if err != nil || !res.OK || res.Status != StatusCompleted {
		t.Fatalf("prompt task failed: res=%+v err=%v", res, err)
	}
	val, _ := res.Value.(map[string]any)
	if val["text"] != "computed 42" {
		t.Fatalf("unexpected prompt result: %#v", val)
	}
	// Assert model saw ONLY ONE tool (`run_code`) on every step!
	client.mu.Lock()
	defer client.mu.Unlock()
	if len(client.seenTools) < 2 {
		t.Fatalf("expected 2 LLM steps, got %d", len(client.seenTools))
	}
	for i, tools := range client.seenTools {
		if len(tools) != 1 || tools[0] != "run_code" {
			t.Fatalf("step %d exposed wrong tools: %v (want only [run_code])", i, tools)
		}
	}
}

func TestSubagentArchivedTasksReadOnlyNeverReDispatches(t *testing.T) {
	mgr1 := NewManager(ManagerConfig{Getenv: func(string) string { return "" }})
	snap, err := mgr1.Spawn(t.Context(), SpawnRequest{Title: "done-job", Code: "40 + 2"})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	if _, err := mgr1.Wait(t.Context(), snap.ID, 5*time.Second); err != nil {
		t.Fatalf("wait: %v", err)
	}
	archived := mgr1.ExportArchivedTasks()
	_ = mgr1.Close()
	if len(archived) != 1 || !archived[0].Snapshot.Archived {
		t.Fatalf("expected 1 archived record, got %+v", archived)
	}

	// Load into a fresh Manager whose ChildSessionFactory panics/counts if called.
	var childSpawns atomic.Int32
	mgr2 := NewManager(ManagerConfig{
		Getenv: func(string) string { return "" },
		ChildSessionFactory: func(_ context.Context, _ ChildSessionParams) (*mode.Session, func() error, error) {
			childSpawns.Add(1)
			return nil, nil, errors.New("must never dispatch on archive load")
		},
	})
	t.Cleanup(func() { _ = mgr2.Close() })

	mgr2.LoadArchivedTasks(archived)
	if childSpawns.Load() != 0 {
		t.Fatalf("LoadArchivedTasks triggered %d unexpected dispatches", childSpawns.Load())
	}

	list := mgr2.List()
	if len(list) != 1 || !list[0].Archived || list[0].ID != snap.ID {
		t.Fatalf("archived task not visible as read-only snapshot: %+v", list)
	}
	st, err := mgr2.Status(snap.ID)
	if err != nil || !st.Archived || st.Status != StatusCompleted {
		t.Fatalf("status on archived task: st=%+v err=%v", st, err)
	}
	entries, _, _, err := mgr2.Transcript(snap.ID, 0, 10)
	if err != nil || len(entries) == 0 {
		t.Fatalf("transcript on archived task: len=%d err=%v", len(entries), err)
	}
	_, _, canceled, err := mgr2.Cancel(snap.ID, "noop")
	if err != nil || canceled {
		t.Fatalf("cancel on archived task should be safe no-op: canceled=%v err=%v", canceled, err)
	}
	if childSpawns.Load() != 0 {
		t.Fatalf("inspecting archived task triggered %d unexpected dispatches", childSpawns.Load())
	}
}
