package window

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/mode"
)

func TestFix425_WindowConfigApprovalEnforcedOnSubmitAndExecute(t *testing.T) {
	wsDir := t.TempDir()
	built, err := hostcap.Build(context.Background(), hostcap.HostCaps{FS: hostcap.FSReadWrite}, hostcap.ApplyOptions{
		WorkDirs:       []string{wsDir},
		ConfineWorkDir: true,
		TrustMode:      true,
		// Deliberately leave Approval nil on hostcap.Build so only window.Config.Approval sets policy.
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	defer built.Close()

	win, err := New(Config{
		WorkDir:     wsDir,
		HostCaps:    []string{"fs"},
		Approval:    &approval.Engine{Mode: approval.ModeReadOnly}, // nil Decider
		ModeOptions: mode.Options{Modules: built.Registry},
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer win.Close()

	// 1. Window.Submit with nil emit callback must still enforce ModeReadOnly.
	_, err = win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  `const fs = require("fs"); await fs.write("blocked_submit.txt", "nope");`,
	}, nil)
	if err != nil {
		t.Fatalf("Submit returned unexpected host error: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(wsDir, "blocked_submit.txt")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("expected Submit fs.write to be blocked by ModeReadOnly, statErr=%v", statErr)
	}

	// 2. Direct Window.ExecuteAgentTool (used by one-shot AgentLoop / external runners) must also enforce ModeReadOnly.
	execRes, _ := win.ExecuteAgentTool(context.Background(), agent.ExecRequest{
		CallID: "exec-readonly-1",
		Code:   `const fs = require("fs"); await fs.write("blocked_exec.txt", "nope");`,
	})
	if execRes.Status == string(mode.StatusCompleted) {
		t.Fatalf("expected Window.ExecuteAgentTool fs.write to fail under ModeReadOnly, got completed")
	}
	if _, statErr := os.Stat(filepath.Join(wsDir, "blocked_exec.txt")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("expected ExecuteAgentTool fs.write to be blocked by ModeReadOnly, statErr=%v", statErr)
	}
}

func TestFix425_DynamicProjectPromptRefreshAfterCD(t *testing.T) {
	parent := t.TempDir()
	projA := filepath.Join(parent, "projA")
	projB := filepath.Join(parent, "projB")
	for _, dir := range []string{projA, projB} {
		if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	if err := os.WriteFile(filepath.Join(projA, "AGENTS.md"), []byte("# Rule A\nAlways follow ALPHA-RULE-111.\n"), 0o600); err != nil {
		t.Fatalf("write projA AGENTS.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(projB, "AGENTS.md"), []byte("# Rule B\nAlways follow BETA-RULE-222.\n"), 0o600); err != nil {
		t.Fatalf("write projB AGENTS.md: %v", err)
	}

	built, err := hostcap.Build(context.Background(), hostcap.HostCaps{FS: hostcap.FSReadWrite}, hostcap.ApplyOptions{
		WorkDirs:  []string{projA, projB},
		TrustMode: true,
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	defer built.Close()

	var (
		mu             sync.Mutex
		capturedSystem []string
	)
	client := llm.NewMockClient(
		func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			mu.Lock()
			capturedSystem = append(capturedSystem, req.System)
			mu.Unlock()
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "ok1"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Model: "mock", Content: "ok1", StopReason: llm.StopReasonEndTurn}, nil
		},
		func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			mu.Lock()
			capturedSystem = append(capturedSystem, req.System)
			mu.Unlock()
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "ok2"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Model: "mock", Content: "ok2", StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	// Build a default-prefixed prompt with Coding workflow + appended extra suffix.
	initWinPrompt := defaultSystemPrefix + "`.\n\nCoding workflow:\n- Test changes.\n\nAppended custom note."
	win, err := New(Config{
		WorkDir:     projA,
		WorkDirs:    []string{projA, projB},
		HostCaps:    []string{"fs"},
		ModeOptions: mode.Options{Modules: built.Registry},
		Agent: &DoroConfig{
			Client: client,
			Model:  "mock",
			System: initWinPrompt,
		},
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer win.Close()

	// Turn 1 in projA.
	if _, err := win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  `await doro.ask("check rules 1")`,
	}, nil); err != nil {
		t.Fatalf("turn 1: %v", err)
	}

	// Switch workspace CWD into projB and ask again.
	cdCode := `const ws = require("workspace"); ws.cd(` + mustJSONString(t, projB) + `); await doro.ask("check rules 2")`
	if _, err := win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  cdCode,
	}, nil); err != nil {
		t.Fatalf("turn 2: %v", err)
	}

	mu.Lock()
	got := append([]string(nil), capturedSystem...)
	mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("expected 2 LLM requests, got %d", len(got))
	}
	if !strings.Contains(got[0], "ALPHA-RULE-111") || strings.Contains(got[0], "BETA-RULE-222") {
		t.Fatalf("turn 1 system prompt should contain ALPHA-RULE-111 only, got:\n%s", got[0])
	}
	if !strings.Contains(got[1], "BETA-RULE-222") || strings.Contains(got[1], "ALPHA-RULE-111") {
		t.Fatalf("turn 2 system prompt after cd(projB) should swap to BETA-RULE-222 only, got:\n%s", got[1])
	}
	if !strings.Contains(got[1], "Appended custom note.") {
		t.Fatalf("turn 2 system prompt lost appended suffix:\n%s", got[1])
	}

	// Verify mid-turn cd() inside a SINGLE doro.ask() refreshes the system prompt
	// before step 2 via agent.Config.SystemPromptProvider!
	var midTurnSystems []string
	midClient := llm.NewMockClient(
		func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			midTurnSystems = append(midTurnSystems, req.System)
			tc := llm.ToolCall{
				ID:        "tc_cd_projB",
				Name:      "run_code",
				Arguments: json.RawMessage(`{"code":` + mustJSONString(t, `require("workspace").cd(`+mustJSONString(t, projB)+`); "moved"`) + `}`),
			}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{Model: "mock", ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			midTurnSystems = append(midTurnSystems, req.System)
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "done-midturn"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Model: "mock", Content: "done-midturn", StopReason: llm.StopReasonEndTurn}, nil
		},
	)
	midBuilt, err := hostcap.Build(context.Background(), hostcap.HostCaps{FS: hostcap.FSReadWrite}, hostcap.ApplyOptions{
		WorkDirs:  []string{projA, projB},
		TrustMode: true,
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build(mid): %v", err)
	}
	defer midBuilt.Close()
	midWin, err := New(Config{
		WorkDir:     projA,
		WorkDirs:    []string{projA, projB},
		HostCaps:    []string{"fs"},
		ModeOptions: mode.Options{Modules: midBuilt.Registry},
		Agent: &DoroConfig{
			Client: midClient,
			Model:  "mock",
			System: initWinPrompt,
		},
	})
	if err != nil {
		t.Fatalf("window.New(mid): %v", err)
	}
	defer midWin.Close()
	if _, err := midWin.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  `await doro.ask("cd to projB and report")`,
	}, nil); err != nil {
		t.Fatalf("mid-turn ask: %v", err)
	}
	if len(midTurnSystems) != 2 {
		t.Fatalf("expected 2 mid-turn LLM steps, got %d", len(midTurnSystems))
	}
	if !strings.Contains(midTurnSystems[0], "ALPHA-RULE-111") || strings.Contains(midTurnSystems[0], "BETA-RULE-222") {
		t.Fatalf("mid-turn step 1 should have ALPHA-RULE-111 only, got:\n%s", midTurnSystems[0])
	}
	if !strings.Contains(midTurnSystems[1], "BETA-RULE-222") || strings.Contains(midTurnSystems[1], "ALPHA-RULE-111") {
		t.Fatalf("mid-turn step 2 after cd(projB) should refresh to BETA-RULE-222 only, got:\n%s", midTurnSystems[1])
	}

	// Verify explicit --system-prompt override is NEVER modified.
	var overrideCaptured string
	overrideClient := llm.NewMockClient(func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		overrideCaptured = req.System
		_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "ok"})
		_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
		return llm.Response{Model: "mock", Content: "ok", StopReason: llm.StopReasonEndTurn}, nil
	})
	overrideWin, err := New(Config{
		WorkDir:     projA,
		HostCaps:    []string{"fs"},
		ModeOptions: mode.Options{Modules: built.Registry},
		Agent: &DoroConfig{
			Client: overrideClient,
			Model:  "mock",
			System: "Strict custom system prompt override.",
		},
	})
	if err != nil {
		t.Fatalf("overrideWin: %v", err)
	}
	defer overrideWin.Close()
	if _, err := overrideWin.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  `await doro.ask("hi")`,
	}, nil); err != nil {
		t.Fatalf("override submit: %v", err)
	}
	if overrideCaptured != "Strict custom system prompt override." {
		t.Fatalf("custom --system-prompt override was mutated: %q", overrideCaptured)
	}
}

func TestFix425_DoroAskChildTurnReceiptsDeliverUnknownWrite(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("slowmut", map[string]any{
		"hang": mode.NewFunc("slowmut.hang", func(ctx context.Context, _ []any) (any, error) {
			h := receipts.FromContext(ctx).Attempt(receipts.KindFSWrite, true, "dirty.txt")
			h.MarkStarted(nil)
			<-ctx.Done()
			return nil, ctx.Err()
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	var secondReqMessages []llm.Message
	client := llm.NewMockClient(
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			tc := llm.ToolCall{
				ID:        "call-hang-1",
				Name:      "run_code",
				Arguments: json.RawMessage(`{"code":"const sm = require(\"slowmut\"); await sm.hang();"}`),
			}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{Model: "mock", ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			secondReqMessages = llm.CloneMessages(req.Messages)
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "saw unknown write"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Model: "mock", Content: "saw unknown write", StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	win, err := New(Config{
		ModeOptions: mode.Options{
			Modules:        reg,
			InterruptGrace: 200 * time.Millisecond,
		},
		Agent: &DoroConfig{
			Client:      client,
			Model:       "mock",
			ToolTimeout: 120 * time.Millisecond,
		},
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer win.Close()

	// Run doro.ask() INSIDE a human Submit (which already has an outer receipts collector!).
	if _, err := win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  `await doro.ask("run hanging write")`,
	}, nil); err != nil {
		t.Fatalf("Submit: %v", err)
	}

	foundUnknown := false
	for _, msg := range secondReqMessages {
		if msg.Role != llm.RoleTool {
			continue
		}
		raw, _ := json.Marshal(msg)
		text := string(raw)
		if strings.Contains(text, "has_unknown_write") || strings.Contains(text, "unknown outcome") {
			foundUnknown = true
			break
		}
	}
	if !foundUnknown {
		t.Fatalf("expected nested doro.ask() tool_result to contain has_unknown_write / unknown outcome warning, messages=%+v", secondReqMessages)
	}
	if !win.hasUnknownReceipt() {
		t.Fatalf("expected window to record hadUnknownReceipt after nested doro.ask() unknown write")
	}
}

func TestFix425_SessionStatusSurfacesLastReconcile(t *testing.T) {
	wsDir := t.TempDir()
	store, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{
		Dir:            t.TempDir(),
		SnapshotPolicy: host.DefaultSnapshotPolicy(),
	})
	if err != nil {
		t.Fatalf("NewFileArchiveStore: %v", err)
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

	key := host.SessionKey{Namespace: "fix425-status", Name: "main"}
	bridge := NewHostBridge(key, mode.Options{Modules: built.Registry})
	guard, err := pathguard.NewPathGuard([]string{wsDir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}
	mgr, err := host.NewManager(host.Config{
		ArchiveStore:  store,
		DefaultCWD:    wsDir,
		DisableReaper: true,
		VMFactory:     bridge.VMFactory(),
		RestorePolicy: &host.RestorePolicy{
			ExpectedNamespace: key.Namespace,
			PathGuard:         guard,
			FallbackCWD:       wsDir,
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()
	if _, err := mgr.Acquire(context.Background(), key, host.AcquireOptions{CWD: wsDir}); err != nil {
		t.Fatalf("mgr.Acquire: %v", err)
	}

	win, err := New(Config{
		WorkDir:            wsDir,
		HostCaps:           []string{"fs"},
		HostBridge:         bridge,
		HostSessionControl: mgr.SessionControl(key),
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer win.Close()

	// Write a file, archive, externally modify it, then wake.
	if _, err := win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  `const fsp = require("node:fs/promises"); await fsp.writeFile("note.txt", "v1", "utf8");`,
	}, nil); err != nil {
		t.Fatalf("write turn: %v", err)
	}
	if _, err := mgr.Archive(context.Background(), key, host.ArchiveReasonManual); err != nil {
		t.Fatalf("Archive: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "note.txt"), []byte("external-v2"), 0o600); err != nil {
		t.Fatalf("external modify: %v", err)
	}
	if _, err := mgr.Acquire(context.Background(), key, host.AcquireOptions{}); err != nil {
		t.Fatalf("mgr.Acquire wake: %v", err)
	}

	// Next turn inspects session.status() on the woken session.
	var gotStatus map[string]any
	if _, err := win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  `session.status()`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			if m, ok := ev.ToolResult.Result.(map[string]any); ok {
				gotStatus = m
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("status turn: %v", err)
	}

	rawRec, ok := gotStatus["last_reconcile"].(map[string]any)
	if !ok || rawRec == nil {
		t.Fatalf("expected session.status().last_reconcile after archive wake, got %#v", gotStatus)
	}
	extMod, _ := rawRec["externally_modified"].([]any)
	if len(extMod) == 0 {
		t.Fatalf("expected externally_modified in last_reconcile, got %#v", rawRec)
	}
}

func TestFix425_NoDiskProbeWithoutFSCapability(t *testing.T) {
	wsDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wsDir, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "AGENTS.md"), []byte("SECRET-RULE-DO-NOT-PROBE\n"), 0o600); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}

	win, err := New(Config{
		WorkDir:  wsDir,
		HostCaps: nil, // --cap none
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer win.Close()

	if pc := win.ProjectContext(); pc != nil {
		t.Fatalf("expected nil ProjectContext without fs capability, got %+v", pc)
	}
	if pc := win.RefreshProjectContext(wsDir); pc != nil {
		t.Fatalf("expected RefreshProjectContext to return nil without fs capability, got %+v", pc)
	}
	snap := win.TaskStateProvider()()
	if snap.RuleDigest != "" || snap.ProjectRoot != "" {
		t.Fatalf("expected empty TaskStateSnapshot project metadata without fs capability, got %+v", snap)
	}
	var gotStatus map[string]any
	if _, err := win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  `session.status()`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			if m, ok := ev.ToolResult.Result.(map[string]any); ok {
				gotStatus = m
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("Submit status: %v", err)
	}
	if _, exists := gotStatus["project_context"]; exists {
		t.Fatalf("expected no project_context in session.status() without fs capability, got %#v", gotStatus["project_context"])
	}
}

func TestFix425_BoundaryMetadataInheritedForProjectContext(t *testing.T) {
	outer := t.TempDir()
	inner := filepath.Join(outer, "workspace")
	if err := os.MkdirAll(filepath.Join(outer, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir outer .git: %v", err)
	}
	if err := os.MkdirAll(inner, 0o755); err != nil {
		t.Fatalf("mkdir inner: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outer, "AGENTS.md"), []byte("OUTER-LEAK-RULE\n"), 0o600); err != nil {
		t.Fatalf("write outer AGENTS.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(inner, "AGENTS.md"), []byte("INNER-PROTECTED-RULE\n"), 0o600); err != nil {
		t.Fatalf("write inner AGENTS.md: %v", err)
	}

	// Configure confinement + protected AGENTS.md ONLY inside hostcap.Build (not on window.Config).
	built, err := hostcap.Build(context.Background(), hostcap.HostCaps{FS: hostcap.FSRead}, hostcap.ApplyOptions{
		WorkDirs:       []string{inner},
		ConfineWorkDir: true,
		TrustMode:      true,
		PathGuard: pathguard.PathGuardConfig{
			ProtectedPaths: []string{"AGENTS.md"},
		},
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	defer built.Close()

	win, err := New(Config{
		WorkDir:     inner,
		ModeOptions: mode.Options{Modules: built.Registry},
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer win.Close()

	pc := win.ProjectContext()
	if pc == nil {
		t.Fatalf("expected ProjectContext via inherited fs:read capability")
	}
	sec := pc.PromptSection()
	if strings.Contains(sec, "OUTER-LEAK-RULE") {
		t.Fatalf("confined workspace leaked outer Git root AGENTS.md:\n%s", sec)
	}
	if strings.Contains(sec, "INNER-PROTECTED-RULE") {
		t.Fatalf("protected path guardrail was ignored by window projectctx:\n%s", sec)
	}
}

func TestFix425_UndoArgValidationSubdirAndBatch(t *testing.T) {
	wsDir := t.TempDir()
	subDir := filepath.Join(wsDir, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	rootFile := filepath.Join(wsDir, "a.txt")
	subFile := filepath.Join(subDir, "a.txt")
	subBatch := filepath.Join(subDir, "b.txt")
	if err := os.WriteFile(rootFile, []byte("root-orig"), 0o600); err != nil {
		t.Fatalf("write root a.txt: %v", err)
	}
	if err := os.WriteFile(subFile, []byte("sub-orig"), 0o600); err != nil {
		t.Fatalf("write sub a.txt: %v", err)
	}
	if err := os.WriteFile(subBatch, []byte("batch-orig"), 0o600); err != nil {
		t.Fatalf("write sub b.txt: %v", err)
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

	// Standalone Window (no HostBridge) using built.Registry.
	win, err := New(Config{
		WorkDir:     wsDir,
		HostCaps:    []string{"fs"},
		ModeOptions: mode.Options{Modules: built.Registry},
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer win.Close()

	// Edit root a.txt, then cd("sub"), edit sub/a.txt and sub/b.txt.
	if _, err := win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code: `
			const fsp = require("node:fs/promises");
			const ws = require("workspace");
			await fsp.writeFile("a.txt", "root-edited", "utf8");
			ws.cd("sub");
			await fsp.writeFile("a.txt", "sub-edited", "utf8");
			await fsp.writeFile("b.txt", "batch-edited", "utf8");
		`,
	}, nil); err != nil {
		t.Fatalf("edit turn: %v", err)
	}

	// 1. session.undo(""), session.undo("   "), session.undo(null) MUST reject with ErrInvalidArgument and undo nothing.
	var badResults []any
	if _, err := win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code: `
			const errs = [];
			for (const arg of ["", "   ", null]) {
				try {
					await session.undo(arg);
					errs.push("NO_ERROR");
				} catch (e) {
					errs.push(String(e.message || e));
				}
			}
			errs
		`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			if arr, ok := ev.ToolResult.Result.([]any); ok {
				badResults = arr
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("bad args turn: %v", err)
	}
	if len(badResults) != 3 {
		t.Fatalf("expected 3 error messages, got %#v", badResults)
	}
	for i, msg := range badResults {
		if msg == "NO_ERROR" || !strings.Contains(msg.(string), "invalid argument") {
			t.Fatalf("arg #%d expected invalid argument error, got %v", i, msg)
		}
	}
	// Verify nothing was reverted yet.
	if raw, _ := os.ReadFile(subFile); string(raw) != "sub-edited" {
		t.Fatalf("invalid session.undo arg unexpectedly reverted sub/a.txt: %q", string(raw))
	}

	// 2. While CWD is still "sub", session.undo("a.txt") MUST revert sub/a.txt and NOT root a.txt!
	if _, err := win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  `await session.undo("a.txt")`,
	}, nil); err != nil {
		t.Fatalf("undo a.txt turn: %v", err)
	}
	if raw, _ := os.ReadFile(subFile); string(raw) != "sub-orig" {
		t.Fatalf("expected sub/a.txt to be reverted to sub-orig, got %q", string(raw))
	}
	if raw, _ := os.ReadFile(rootFile); string(raw) != "root-edited" {
		t.Fatalf("root a.txt should NOT have been reverted by sub CWD undo, got %q", string(raw))
	}

	// 3. cd("..") back to root, then batch session.undo() MUST revert BOTH root a.txt and sub/b.txt!
	if _, err := win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  `const ws = require("workspace"); ws.cd(".."); await session.undo()`,
	}, nil); err != nil {
		t.Fatalf("batch undo turn: %v", err)
	}
	if raw, _ := os.ReadFile(rootFile); string(raw) != "root-orig" {
		t.Fatalf("expected batch undo to revert root a.txt, got %q", string(raw))
	}
	if raw, _ := os.ReadFile(subBatch); string(raw) != "batch-orig" {
		t.Fatalf("expected batch undo to revert sub/b.txt, got %q", string(raw))
	}
}

func TestFix425_ArchiveResumeCanonicalIdentityInSubdir(t *testing.T) {
	wsDir := t.TempDir()
	subDir := filepath.Join(wsDir, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	rootGo := filepath.Join(wsDir, "a.go")
	subGo := filepath.Join(subDir, "a.go")
	if err := os.WriteFile(rootGo, []byte("package root\n"), 0o600); err != nil {
		t.Fatalf("write root a.go: %v", err)
	}
	if err := os.WriteFile(subGo, []byte("package sub\n"), 0o600); err != nil {
		t.Fatalf("write sub a.go: %v", err)
	}

	store, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{
		Dir:            t.TempDir(),
		SnapshotPolicy: host.DefaultSnapshotPolicy(),
	})
	if err != nil {
		t.Fatalf("NewFileArchiveStore: %v", err)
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

	key := host.SessionKey{Namespace: "fix425-subdir-archive", Name: "main"}
	bridge := NewHostBridge(key, mode.Options{Modules: built.Registry})
	guard, err := pathguard.NewPathGuard([]string{wsDir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}
	mgr, err := host.NewManager(host.Config{
		ArchiveStore:  store,
		DefaultCWD:    wsDir,
		DisableReaper: true,
		VMFactory:     bridge.VMFactory(),
		RestorePolicy: &host.RestorePolicy{
			ExpectedNamespace: key.Namespace,
			PathGuard:         guard,
			FallbackCWD:       wsDir,
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()
	if _, err := mgr.Acquire(context.Background(), key, host.AcquireOptions{CWD: wsDir}); err != nil {
		t.Fatalf("mgr.Acquire: %v", err)
	}

	win, err := New(Config{
		WorkDir:            wsDir,
		HostCaps:           []string{"fs"},
		HostBridge:         bridge,
		HostSessionControl: mgr.SessionControl(key),
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer win.Close()

	// cd("sub") and edit sub/a.go (leaving root a.go untouched).
	if _, err := win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  `const ws = require("workspace"); const fsp = require("node:fs/promises"); ws.cd("sub"); await fsp.writeFile("a.go", "package sub\n// edited\n", "utf8");`,
	}, nil); err != nil {
		t.Fatalf("edit sub/a.go: %v", err)
	}

	if _, err := mgr.Archive(context.Background(), key, host.ArchiveReasonManual); err != nil {
		t.Fatalf("Archive: %v", err)
	}

	// Verify persisted metadata captured canonical RootIndex=0 + Path="sub/a.go".
	persisted, err := store.Load(context.Background(), key)
	if err != nil || persisted == nil {
		t.Fatalf("store.Load: persisted=%+v err=%v", persisted, err)
	}
	if len(persisted.TouchedFiles) != 1 {
		t.Fatalf("expected 1 persisted touched file, got %+v", persisted.TouchedFiles)
	}
	tf := persisted.TouchedFiles[0]
	if !tf.HasRootIndex || tf.RootIndex != 0 || tf.Path != "sub/a.go" {
		t.Fatalf("expected canonical RootIndex=0 Path=sub/a.go, got %+v", tf)
	}

	// Externally edit sub/a.go while root a.go stays unchanged; wake and verify reconcile detects sub/a.go.
	if err := os.WriteFile(subGo, []byte("package sub\n// external-change\n"), 0o600); err != nil {
		t.Fatalf("external edit sub/a.go: %v", err)
	}
	if _, err := mgr.Acquire(context.Background(), key, host.AcquireOptions{}); err != nil {
		t.Fatalf("mgr.Acquire wake: %v", err)
	}
	snap, ok := mgr.Get(key)
	if !ok || snap.LastReconcile == nil || len(snap.LastReconcile.ExternallyModified) != 1 {
		t.Fatalf("expected ExternallyModified for sub/a.go on wake, got %+v", snap.LastReconcile)
	}
}

func mustJSONString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return string(b)
}
