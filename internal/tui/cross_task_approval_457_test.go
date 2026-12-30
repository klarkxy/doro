package tui

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nyaosorg/go-readline-ny/keys"
	"github.com/nyaosorg/go-ttyadapter/auto"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/subagent"
	"github.com/klarkxy/doro/mode"
)

func TestTUICrossTaskApprovalFormattingAndNoColor(t *testing.T) {
	act := approval.Action{
		RequestID:    "subapr_sub-1_1",
		Kind:         approval.ActionFSWrite,
		Mutating:     true,
		Target:       "notes/out.md",
		Detail:       "writeFile bytes=42",
		TaskID:       "sub-1",
		TaskTitle:    "update-notes",
		Dispatcher:   "doro",
		ImpactScope:  "scoped paths [out.md]",
		Precondition: "exists size=10 sha256=abcdef",
	}
	rendered := FormatActionApprovalRequest(act, 1, console.DefaultTheme(false))
	if strings.ContainsRune(rendered, '\x1b') {
		t.Fatalf("NO_COLOR cross-task approval prompt contained ANSI escapes: %q", rendered)
	}
	for _, want := range []string{
		"[confirm subagent action] fs.write -> notes/out.md",
		"dispatcher: doro",
		"task: sub-1 (update-notes)",
		"target: notes/out.md",
		"impact scope: scoped paths [out.md]",
		"precondition: exists size=10 sha256=abcdef",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("formatted cross-task approval missing %q:\n%s", want, rendered)
		}
	}
}

func TestTUIParentAwaitSubagentApprovalNoDeadlockAndDraftPreserved(t *testing.T) {
	dir := t.TempDir()
	outFile := filepath.Join(dir, "tui_out.txt")
	if err := os.WriteFile(outFile, []byte("before"), 0o644); err != nil {
		t.Fatal(err)
	}

	policy, err := subagent.NewScopedWritePolicy(subagent.ScopedWritePolicyConfig{
		ParentHostCaps: hostcap.HostCaps{FS: hostcap.FSReadWrite},
		WorkDirs:       []string{dir},
		ConfineWorkDir: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Scripted terminal:
	// 1) User runs parent turn that awaits child write -> host prompts confirmation -> user types "y" + Enter!
	// 2) Then user runs `.approvals` and `exit(0)`.
	var termBuf, outBuf, errBuf bytes.Buffer
	pilot := &auto.Pilot{Text: []string{
		"run_parent_await", keys.Enter,
		"y", keys.Enter,
		".approvals", keys.Enter,
		"exit(0)", keys.Enter,
	}}
	ed := NewReadlineEditor(ReadlineConfig{Writer: &termBuf, Tty: pilot, Color: false})
	defer func() { _ = ed.Close() }()

	var ui *TUI
	var mgr *subagent.Manager

	wg := approval.NewWriteGuard()
	mgr = subagent.NewManager(subagent.ManagerConfig{
		ParentSessionID: "tui-457",
		Dispatcher:      "doro",
		ParentHostCaps:  hostcap.HostCaps{FS: hostcap.FSReadWrite},
		WorkDir:         dir,
		WritePolicy:     policy,
		WriteGuard:      wg,
		Budget:          subagent.Budget{MaxConcurrent: 3, MaxDuration: 10 * time.Second},
		Getenv:          func(string) string { return "" },
		ApprovalBridge: subagent.ApprovalBridgeFunc(func(ctx context.Context, req subagent.TaskApprovalRequest) (approval.Reply, error) {
			return ui.PromptTaskApproval(ctx, req)
		}),
		ChildSessionFactory: func(ctx context.Context, params subagent.ChildSessionParams) (*mode.Session, func() error, error) {
			buildRes, bErr := hostcap.Build(ctx, params.HostCaps, hostcap.ApplyOptions{
				TrustMode:      true,
				WorkDir:        dir,
				WorkDirs:       []string{dir},
				ConfineWorkDir: true,
				Approval:       params.Approval,
				InitialEnv:     params.Env,
			}, nil)
			if bErr != nil {
				return nil, nil, bErr
			}
			s, mErr := mode.New(mode.Options{
				Modules: subagent.DenySubagentRegistry(buildRes.Registry),
				WithHostContext: func(hCtx context.Context) context.Context {
					hCtx = approval.WithEngine(hCtx, params.Approval)
					hCtx = approval.WithWriteGuard(hCtx, wg, params.TaskID)
					return hCtx
				},
			})
			if mErr != nil {
				_ = buildRes.Close()
				return nil, nil, mErr
			}
			return s, buildRes.Close, nil
		},
	})
	t.Cleanup(func() { _ = mgr.Close() })

	ui = New(Config{
		Editor:    ed,
		Stdout:    &outBuf,
		Stderr:    &errBuf,
		LookupEnv: func(k string) (string, bool) { return "1", k == "NO_COLOR" },
		Backend: console.WindowBackendFunc{
			SubmitFunc: func(ctx context.Context, req console.SubmitRequest, emit func(console.WindowEvent) error) (console.SubmitOutcome, error) {
				if req.Code == "run_parent_await" {
					// Simulate parent turn blocked in `await subagent.wait(id)`!
					snap, sErr := mgr.Spawn(ctx, subagent.SpawnRequest{
						Title:      "tui-write-job",
						Mode:       subagent.CapabilityWrite,
						WritePaths: []string{"tui_out.txt"},
						Code:       `const fsp = require("node:fs/promises"); await fsp.writeFile("tui_out.txt", "tui-approved-write"); "done-tui"`,
					})
					if sErr != nil {
						return console.SubmitOutcome{}, sErr
					}
					res, wErr := mgr.Wait(ctx, snap.ID, 5*time.Second)
					if wErr != nil {
						return console.SubmitOutcome{}, wErr
					}
					_ = emit(console.WindowEvent{
						Type:       console.EventToolCallResult,
						Actor:      "user",
						TurnIndex:  1,
						ToolResult: &agent.ToolCallResultEvent{Status: "completed", HasResult: true, Result: res.Value},
					})
					return console.SubmitOutcome{}, nil
				}
				if req.Code == "exit(0)" {
					return console.SubmitOutcome{Exit: true}, nil
				}
				return console.SubmitOutcome{}, nil
			},
		},
	})
	ui.SetSubagentManager(mgr)
	defer func() {
		ui.SetSubagentManager(nil)
		_ = ui.Close()
	}()

	if err := ui.Run(t.Context()); err != nil {
		t.Fatalf("ui.Run: %v", err)
	}

	gotDisk, _ := os.ReadFile(outFile)
	if string(gotDisk) != "tui-approved-write" {
		t.Fatalf("expected disk content 'tui-approved-write', got %q\nout=%s", string(gotDisk), outBuf.String())
	}
	outText := outBuf.String() + "\n" + errBuf.String()
	for _, want := range []string{
		"[confirm subagent action] fs.write -> tui_out.txt",
		"dispatcher: doro",
		"tui-write-job",
		"impact scope:",
		"done-tui",
		"pending subagent approvals (0)",
	} {
		if !strings.Contains(outText, want) {
			t.Errorf("TUI output missing %q:\n%s", want, outText)
		}
	}
}

type fakeTakeoverBackend struct {
	console.WindowBackendFunc
	sideEffects []string
}

func (f *fakeTakeoverBackend) TakeoverStatus(_ context.Context) (wasBusy, released, stillBusy, preservedVM bool, revoked int, holders, sideEffects []string) {
	return true, true, false, true, 1, nil, f.sideEffects
}

func TestTUITakeoverReportsSideEffectsAndRunningSubagentsAndApproveDotCommands(t *testing.T) {
	mgr := subagent.NewManager(subagent.ManagerConfig{
		ParentSessionID: "tui-takeover-457",
		Budget:          subagent.Budget{MaxConcurrent: 3, MaxDuration: 15 * time.Second},
		Getenv:          func(string) string { return "" },
	})
	t.Cleanup(func() { _ = mgr.Close() })

	// Spawn a still-running background subagent.
	bgTask, err := mgr.Spawn(t.Context(), subagent.SpawnRequest{
		Title: "bg-monitor",
		Code:  `await new Promise(r => setTimeout(r, 5000)); "still-running"`,
	})
	if err != nil {
		t.Fatalf("spawn bgTask: %v", err)
	}

	// Open a pending cross-task approval ticket so `.approvals` and `.deny` can be exercised!
	ticket := mgr.ApprovalCoordinator().Open(subagent.TaskApprovalRequest{
		RequestID:   "subapr_manual_1",
		TaskID:      bgTask.ID,
		TaskTitle:   "bg-monitor",
		Dispatcher:  "doro",
		TargetPath:  "app.go",
		ImpactScope: "scoped paths [app.go]",
		Action: approval.Action{
			RequestID: "subapr_manual_1",
			Kind:      approval.ActionFSWrite,
			Target:    "app.go",
		},
	}, subagent.ApprovalBinding{
		TaskID:       bgTask.ID,
		RequestID:    "subapr_manual_1",
		VMGeneration: 1,
		ActionKind:   approval.ActionFSWrite,
		TargetPath:   "app.go",
	})

	var outBuf, errBuf bytes.Buffer
	ui := New(Config{
		Stdout:    &outBuf,
		Stderr:    &errBuf,
		LookupEnv: func(k string) (string, bool) { return "1", k == "NO_COLOR" },
		Backend: &fakeTakeoverBackend{
			sideEffects: []string{"file modified: main.go (+3/-1)"},
		},
	})
	ui.SetSubagentManager(mgr)
	defer func() {
		ui.SetSubagentManager(nil)
		_ = ui.Close()
	}()

	// 1. Inspect pending approvals and deny via dot-command without touching user draft!
	ui.SetQueuedDraft("keep_my_unsent_draft")
	if err := ui.RecallPendingApprovals(0); err != nil {
		t.Fatalf("RecallPendingApprovals: %v", err)
	}
	if handled, err := ui.tryHandleSubagentCommand(".deny subapr_manual_1 not now"); !handled || err != nil {
		t.Fatalf(".deny failed: handled=%v err=%v", handled, err)
	}
	if ticket.State() != subagent.ApprovalDenied {
		t.Fatalf("expected ticket denied, got %s", ticket.State())
	}
	if ui.QueuedDraft() != "keep_my_unsent_draft" {
		t.Fatalf("draft mutated by approval command! got=%q", ui.QueuedDraft())
	}

	// 2. Takeover MUST report BOTH already-occurred side effects AND still-running background subagents!
	outcome := ui.Takeover(t.Context())
	if !outcome.WasBusy || !outcome.Released || outcome.RevokedApprovals != 1 {
		t.Fatalf("unexpected takeover outcome: %+v", outcome)
	}
	if len(outcome.SideEffects) != 1 || len(outcome.RunningSubagents) != 1 {
		t.Fatalf("expected both side effects and running subagents reported: %+v", outcome)
	}
	outText := outBuf.String() + "\n" + errBuf.String()
	for _, want := range []string{
		"subapr_manual_1",
		"dispatcher=doro",
		"app.go",
		"file modified: main.go (+3/-1)",
		bgTask.ID,
		"bg-monitor",
		"仍在运行的后台子任务",
	} {
		if !strings.Contains(outText, want) {
			t.Errorf("TUI output missing %q:\n%s", want, outText)
		}
	}
}
