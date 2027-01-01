package window

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/bgproc"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/mode"
)

func TestR2Fix425_BridgedWindowCloseReapsBGProcOnSharedRegistry(t *testing.T) {
	wsDir := t.TempDir()
	built, err := hostcap.Build(context.Background(), hostcap.HostCaps{FS: hostcap.FSReadWrite, Exec: true}, hostcap.ApplyOptions{
		WorkDirs:       []string{wsDir},
		ConfineWorkDir: true,
		TrustMode:      true,
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	defer built.Close()

	key := host.SessionKey{Namespace: "r2-6499be8993cd", Name: "main"}
	bridge := NewHostBridge(key, mode.Options{Modules: built.Registry})
	mgr, err := host.NewManager(host.Config{
		DefaultCWD:    wsDir,
		DisableReaper: true,
		VMFactory:     bridge.VMFactory(),
	})
	if err != nil {
		t.Fatalf("host.NewManager: %v", err)
	}
	defer mgr.Close()

	if _, err := mgr.Acquire(context.Background(), key, host.AcquireOptions{CWD: wsDir}); err != nil {
		t.Fatalf("mgr.Acquire: %v", err)
	}

	win, err := New(Config{
		WorkDir:            wsDir,
		HostCaps:           []string{"fs", "exec"},
		HostBridge:         bridge,
		HostSessionControl: mgr.SessionControl(key),
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}

	oldWS := bridge.ActiveWindowState()
	if oldWS == nil {
		t.Fatalf("expected non-nil ActiveWindowState on bridged window")
	}

	startCall := `await ex.start("sh", ["-c", "sleep 30"], { name: "shared-reg-srv" });`
	if runtime.GOOS == "windows" {
		startCall = `await ex.start("cmd", ["/c", "ping -n 30 127.0.0.1 >nul"], { name: "shared-reg-srv" });`
	}
	if _, err := win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  `const ex = require("exec"); ` + startCall,
	}, nil); err != nil {
		t.Fatalf("start bgproc turn: %v", err)
	}

	runningBefore := 0
	for _, info := range oldWS.BGProc().List() {
		if info.Status == bgproc.StateRunning {
			runningBefore++
		}
	}
	if runningBefore != 1 {
		t.Fatalf("expected 1 running bgproc before win.Close(), got %d (%+v)", runningBefore, oldWS.BGProc().List())
	}

	// Directly close the bridged Window while keeping the shared hostcap.BuildResult alive!
	if err := win.Close(); err != nil {
		t.Fatalf("win.Close(): %v", err)
	}

	// All bgprocs spawned by the closed window generation MUST be immediately reaped.
	for _, info := range oldWS.BGProc().List() {
		if info.Status == bgproc.StateRunning {
			t.Fatalf("bgproc %s survived direct win.Close() on shared registry: %+v", info.ID, info)
		}
	}

	// Re-acquiring the same logical session on the same shared registry must succeed cleanly.
	if _, err := mgr.Acquire(context.Background(), key, host.AcquireOptions{CWD: wsDir}); err != nil {
		t.Fatalf("mgr.Acquire after direct win.Close(): %v", err)
	}
	if bridge.ActiveWindowState() == oldWS {
		t.Fatalf("expected fresh WindowState on re-acquired generation")
	}
}

func TestR2Fix425_PerTurnDiffsUndoDiffAndNestedDoroNoDuplicate(t *testing.T) {
	wsDir := t.TempDir()
	aPath := filepath.Join(wsDir, "a.txt")
	if err := os.WriteFile(aPath, []byte("lineA\n"), 0o600); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}

	built, err := hostcap.Build(context.Background(), hostcap.HostCaps{FS: hostcap.FSReadWrite}, hostcap.ApplyOptions{
		WorkDirs:       []string{wsDir},
		ConfineWorkDir: true,
		TrustMode:      true,
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	defer built.Close()

	client := llm.NewMockClient(
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			tc := llm.ToolCall{
				ID:        "call-doro-edit-1",
				Name:      "run_code",
				Arguments: json.RawMessage(`{"code":"const fsp = require(\"node:fs/promises\"); await fsp.writeFile(\"agent.txt\", \"from-agent\\n\", \"utf8\"); \"done\""}`),
			}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{Model: "mock", ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "Created agent.txt."})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Model: "mock", Content: "Created agent.txt.", StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	win, err := New(Config{
		WorkDir:     wsDir,
		HostCaps:    []string{"fs"},
		ModeOptions: mode.Options{Modules: built.Registry},
		Agent: &DoroConfig{
			Client: client,
			Model:  "mock",
		},
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer win.Close()

	collectDiffs := func(code string) ([]filediff.FileDiff, any) {
		t.Helper()
		var diffs []filediff.FileDiff
		var result any
		_, err := win.Submit(context.Background(), console.SubmitRequest{
			Actor: "user",
			Code:  code,
		}, func(ev console.WindowEvent) error {
			if ev.Type == console.EventToolCallResult {
				diffs = append(diffs, ev.FileDiffs...)
				if ev.ToolResult != nil {
					result = ev.ToolResult.Result
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Submit(%s): %v", code, err)
		}
		return diffs, result
	}

	// Turn 1: A -> B
	d1, _ := collectDiffs(`const fsp = require("node:fs/promises"); await fsp.writeFile("a.txt", "lineB\n", "utf8");`)
	if len(d1) != 1 || !strings.Contains(d1[0].Unified, "-lineA") || !strings.Contains(d1[0].Unified, "+lineB") {
		t.Fatalf("turn 1 expected A->B diff, got %+v", d1)
	}

	// Turn 2: B -> C (event MUST show per-turn B->C, NOT cumulative A->C!)
	d2, _ := collectDiffs(`const fsp = require("node:fs/promises"); await fsp.writeFile("a.txt", "lineC\n", "utf8");`)
	if len(d2) != 1 {
		t.Fatalf("turn 2 expected 1 diff, got %+v", d2)
	}
	if !strings.Contains(d2[0].Unified, "-lineB") || !strings.Contains(d2[0].Unified, "+lineC") {
		t.Fatalf("turn 2 expected per-turn B->C diff, got:\n%s", d2[0].Unified)
	}
	if strings.Contains(d2[0].Unified, "-lineA") {
		t.Fatalf("turn 2 leaked cumulative task baseline (-lineA) instead of per-turn B->C:\n%s", d2[0].Unified)
	}

	// Verify session.diff("a.txt") STILL preserves the cumulative task baseline A -> C!
	_, cumRaw := collectDiffs(`await session.diff("a.txt")`)
	cumMap, _ := cumRaw.(map[string]any)
	cumUnified, _ := cumMap["unified"].(string)
	if !strings.Contains(cumUnified, "-lineA") || !strings.Contains(cumUnified, "+lineC") {
		t.Fatalf("session.diff() lost cumulative task baseline A->C, got: %#v", cumRaw)
	}

	// Turn 3: session.undo("a.txt") restores C -> A and MUST emit a turn diff C->A!
	d3, _ := collectDiffs(`await session.undo("a.txt")`)
	if len(d3) != 1 {
		t.Fatalf("turn 3 undo expected 1 diff, got %+v", d3)
	}
	if !strings.Contains(d3[0].Unified, "-lineC") || !strings.Contains(d3[0].Unified, "+lineA") {
		t.Fatalf("turn 3 undo expected C->A diff, got:\n%s", d3[0].Unified)
	}

	// Turn 4 & 5: create fresh.txt, then undo fresh.txt -> Turn 5 MUST emit a "deleted" diff!
	_, _ = collectDiffs(`const fsp = require("node:fs/promises"); await fsp.writeFile("fresh.txt", "brand-new\n", "utf8");`)
	d5, _ := collectDiffs(`await session.undo("fresh.txt")`)
	if len(d5) != 1 || d5[0].ChangeType != "deleted" || !strings.Contains(d5[0].Unified, "-brand-new") {
		t.Fatalf("turn 5 undo of created file expected deleted diff with -brand-new, got %+v", d5)
	}

	// Part B: comment-only turn `// create agent.txt` must emit FileDiffs ONLY on Agent's tool result,
	// NEVER duplicated on the outer user result event!
	var diffActors []string
	var userResultEvents int
	if _, err := win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  `// create agent.txt`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult {
			if ev.Actor == "user" {
				userResultEvents++
			}
			if len(ev.FileDiffs) > 0 {
				diffActors = append(diffActors, ev.Actor)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("comment-only doro turn: %v", err)
	}
	if len(diffActors) != 1 || diffActors[0] != "doro" {
		t.Fatalf("expected FileDiffs attributed once to 'doro' only (no outer user duplicate), got actors=%v", diffActors)
	}
	if userResultEvents != 0 {
		t.Fatalf("expected comment-only streamed Agent turn to suppress outer user EventToolCallResult, got %d", userResultEvents)
	}
}

func TestR2Fix425_SessionUndoPerFileApprovalAndActionKind(t *testing.T) {
	wsDir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(wsDir); err == nil {
		wsDir = resolved
	}
	outsideDir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(outsideDir); err == nil {
		outsideDir = resolved
	}
	const synthSecret = "undo-path-secret-556677"

	singleExist := filepath.Join(wsDir, "single_exist.txt")
	batchExist := filepath.Join(wsDir, "existing.txt")
	if err := os.WriteFile(singleExist, []byte("orig-single\n"), 0o600); err != nil {
		t.Fatalf("write single_exist.txt: %v", err)
	}
	if err := os.WriteFile(batchExist, []byte("orig-batch\n"), 0o600); err != nil {
		t.Fatalf("write existing.txt: %v", err)
	}

	built, err := hostcap.Build(context.Background(), hostcap.HostCaps{FS: hostcap.FSReadWrite}, hostcap.ApplyOptions{
		WorkDirs:       []string{wsDir},
		ConfineWorkDir: false,
		TrustMode:      true,
		SecretValues:   []string{synthSecret},
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	defer built.Close()

	var (
		mu      sync.Mutex
		actions []approval.Action
		decide  func(approval.Action) approval.Decision
	)
	eng := &approval.Engine{
		Mode: approval.ModeMutating,
		Decider: approval.DeciderFunc(func(_ context.Context, act approval.Action) (approval.Reply, error) {
			mu.Lock()
			actions = append(actions, act)
			fn := decide
			mu.Unlock()
			if fn != nil {
				return approval.Reply{Decision: fn(act)}, nil
			}
			return approval.Reply{Decision: approval.AllowOnce}, nil
		}),
	}

	win, err := New(Config{
		WorkDir:     wsDir,
		HostCaps:    []string{"fs"},
		Approval:    eng,
		ModeOptions: mode.Options{Modules: built.Registry},
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer win.Close()

	// Seed mutations (decider allows writes during setup).
	outsideFile := filepath.Join(outsideDir, "outside_"+synthSecret+".txt")
	setupCode := `
		const fsp = require("node:fs/promises");
		await fsp.writeFile("single_new.txt", "new-1", "utf8");
		await fsp.writeFile("single_exist.txt", "mod-1", "utf8");
		await fsp.writeFile("existing.txt", "mod-batch", "utf8");
		await fsp.writeFile("generated.txt", "gen-batch", "utf8");
		await fsp.writeFile(` + mustJSONString(t, outsideFile) + `, "out-batch", "utf8");
	`
	if _, err := win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: setupCode}, nil); err != nil {
		t.Fatalf("setup writes: %v", err)
	}

	// Part A: Single-file undo classifies created -> ActionFSDelete and modified -> ActionFSWrite.
	mu.Lock()
	actions = nil
	decide = func(_ approval.Action) approval.Decision { return approval.AllowOnce }
	mu.Unlock()

	if _, err := win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  `await session.undo("single_new.txt"); await session.undo("single_exist.txt");`,
	}, nil); err != nil {
		t.Fatalf("single-file undo: %v", err)
	}

	mu.Lock()
	singleActs := append([]approval.Action(nil), actions...)
	mu.Unlock()
	if len(singleActs) != 2 {
		t.Fatalf("expected 2 single-file undo approval requests, got %+v", singleActs)
	}
	if singleActs[0].Kind != approval.ActionFSDelete || !strings.Contains(singleActs[0].Target, "single_new.txt") {
		t.Fatalf("undo of created file expected ActionFSDelete targeting single_new.txt, got %+v", singleActs[0])
	}
	if singleActs[1].Kind != approval.ActionFSWrite || !strings.Contains(singleActs[1].Target, "single_exist.txt") {
		t.Fatalf("undo of modified file expected ActionFSWrite targeting single_exist.txt, got %+v", singleActs[1])
	}

	// Part B: Batch session.undo() prompts PER FILE with exact action kind, redacted path, and OutOfWorkspace,
	// allowing the user to restore existing.txt while selectively denying deletion of generated.txt & outside file!
	mu.Lock()
	actions = nil
	decide = func(act approval.Action) approval.Decision {
		if strings.Contains(act.Target, "existing.txt") {
			return approval.AllowOnce
		}
		return approval.DenyOnce
	}
	mu.Unlock()

	var batchResult map[string]any
	if _, err := win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  `await session.undo()`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			if m, ok := ev.ToolResult.Result.(map[string]any); ok {
				batchResult = m
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("batch session.undo(): %v", err)
	}

	mu.Lock()
	batchActs := append([]approval.Action(nil), actions...)
	mu.Unlock()
	if len(batchActs) != 3 {
		t.Fatalf("expected 3 per-file approval requests for batch undo, got %d: %+v (batchResult=%+v)", len(batchActs), batchActs, batchResult)
	}
	var sawExisting, sawGenerated, sawOutside bool
	for _, act := range batchActs {
		if strings.Contains(act.Target, synthSecret) {
			t.Fatalf("secret leaked in batch undo approval target: %+v", act)
		}
		switch {
		case strings.Contains(act.Target, "existing.txt"):
			sawExisting = true
			if act.Kind != approval.ActionFSWrite || act.OutOfWorkspace {
				t.Fatalf("existing.txt expected ActionFSWrite in-workspace, got %+v", act)
			}
		case strings.Contains(act.Target, "generated.txt"):
			sawGenerated = true
			if act.Kind != approval.ActionFSDelete || act.OutOfWorkspace {
				t.Fatalf("generated.txt expected ActionFSDelete in-workspace, got %+v", act)
			}
		case strings.Contains(act.Target, "outside_"):
			sawOutside = true
			if act.Kind != approval.ActionFSDelete || !act.OutOfWorkspace {
				t.Fatalf("outside file expected ActionFSDelete OutOfWorkspace=true, got %+v", act)
			}
		default:
			t.Fatalf("unexpected batch undo approval action: %+v", act)
		}
	}
	if !sawExisting || !sawGenerated || !sawOutside {
		t.Fatalf("missing expected per-file batch approval actions: existing=%v generated=%v outside=%v", sawExisting, sawGenerated, sawOutside)
	}

	// Verify selective execution: existing.txt restored, generated.txt & outsideFile preserved!
	if raw, _ := os.ReadFile(batchExist); string(raw) != "orig-batch\n" {
		t.Fatalf("expected existing.txt to be restored to orig-batch, got %q", string(raw))
	}
	if _, statErr := os.Stat(filepath.Join(wsDir, "generated.txt")); statErr != nil {
		t.Fatalf("denied generated.txt should NOT have been deleted, statErr=%v", statErr)
	}
	if _, statErr := os.Stat(outsideFile); statErr != nil {
		t.Fatalf("denied outside file should NOT have been deleted, statErr=%v", statErr)
	}
	undoneArr, _ := batchResult["undone"].([]any)
	conflictsArr, _ := batchResult["conflicts"].([]any)
	if len(undoneArr) != 1 || len(conflictsArr) != 2 {
		t.Fatalf("expected 1 undone and 2 conflicts, got %#v", batchResult)
	}
	rawBatchJSON, _ := json.Marshal(batchResult)
	if strings.Contains(string(rawBatchJSON), synthSecret) {
		t.Fatalf("secret leaked in batch undo result: %s", string(rawBatchJSON))
	}

	// Part C: ModeReadOnly fails closed immediately on batch session.undo().
	eng.Mode = approval.ModeReadOnly
	var roErrMsg string
	if _, err := win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  `await session.undo()`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil && ev.ToolResult.Error != nil {
			roErrMsg = ev.ToolResult.Error.Message
		}
		return nil
	}); err != nil {
		t.Fatalf("readonly batch undo submit: %v", err)
	}
	if roErrMsg == "" {
		t.Fatalf("expected batch session.undo() under ModeReadOnly to fail with approval error")
	}
	if _, statErr := os.Stat(filepath.Join(wsDir, "generated.txt")); statErr != nil {
		t.Fatalf("generated.txt should still exist after ModeReadOnly rejection, statErr=%v", statErr)
	}
}
