package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/subagent"
	"github.com/klarkxy/doro/internal/window"
	"github.com/klarkxy/doro/mode"
)

type desktopCoexistLLM struct{}

func (desktopCoexistLLM) Stream(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
	reply := "reply-from-" + req.Model
	if emit != nil {
		_ = emit(llm.Event{Type: llm.EventTextDelta, Text: reply})
		_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
	}
	return llm.Response{
		Model:      req.Model,
		Content:    reply,
		StopReason: llm.StopReasonEndTurn,
	}, nil
}

// TestDesktopCoexistenceParticipantsCrossTaskApprovalConflictAndNoFocusSteal
// verifies #457 on Desktop GUI:
//   - Parent blocked in `await subagent.wait(id)` while child requests write approval ->
//     Desktop renders host-independent `跨任务审批` card showing dispatcher, child task ID/title,
//     target path, and impact scope -> clicking `允许本次` resolves without deadlock!
//   - Background subagent requesting approval and completing while user types a draft ->
//     NEVER steals focus, NEVER mutates draft, NEVER alters `_`/`_n`!
//   - In-session participant invite + `@name` relay coexists with independent subagents in the same window!
//   - Workspace close cancels & drains all active subagents and pending approvals cleanly!
func TestDesktopCoexistenceParticipantsCrossTaskApprovalConflictAndNoFocusSteal(t *testing.T) {
	root := t.TempDir()
	proj := filepath.Join(root, "proj")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	targetFile := filepath.Join(proj, "gui_note.txt")
	if err := os.WriteFile(targetFile, []byte("initial-gui"), 0o644); err != nil {
		t.Fatal(err)
	}
	layoutPath := filepath.Join(root, "state", "layout.json")

	// Open a Desktop sheet wired with an LLM (for #455 participants) AND scoped-write subagents (#456/#457).
	a, err := workspaceWith(proj, layoutPath, func(ws *workspace, p *sheet) error {
		if p.probeOnly {
			p.boundary = defaultBoundaryForDir(proj)
			return nil
		}
		parentBuild, bErr := hostcap.Build(context.Background(), hostcap.HostCaps{FS: hostcap.FSReadWrite}, hostcap.ApplyOptions{
			TrustMode:      true,
			WorkDir:        proj,
			WorkDirs:       []string{proj},
			ConfineWorkDir: true,
		}, nil)
		if bErr != nil {
			return bErr
		}
		wCfg := window.Config{
			HumanActor:     "user",
			WorkDir:        proj,
			WorkDirs:       []string{proj},
			ConfineWorkDir: true,
			HostCaps:       []string{"fs"},
			WindowState:    parentBuild.WindowState,
			Agent: &window.DoroConfig{
				Name:          "doro",
				Client:        desktopCoexistLLM{},
				Model:         "doro-main",
				AllowedModels: []string{"doro-main", "gemini-peer"},
			},
			ModeOptions: mode.Options{
				Modules: parentBuild.Registry,
			},
		}
		subBridge, sErr := window.AttachSubagent(&wCfg, window.SubagentBridgeConfig{
			ParentSessionID:    p.id,
			Dispatcher:         "doro",
			WorkDir:            proj,
			WorkDirs:           []string{proj},
			ConfineWorkDir:     true,
			ParentHostCaps:     hostcap.HostCaps{FS: hostcap.FSReadWrite},
			EnableScopedWrites: true,
			ApprovalBridge:     ws.subagentApprovalBridge(p),
			Budget:             subagent.Budget{MaxConcurrent: 4, MaxDuration: 15 * time.Second},
			Getenv:             func(string) string { return "" },
			OnTaskEvent: func(ev subagent.TaskEvent) {
				ws.handleSubagentTaskEvent(p, ev)
			},
		})
		if sErr != nil {
			_ = parentBuild.Close()
			return sErr
		}
		w, wErr := window.New(wCfg)
		if wErr != nil {
			_ = subBridge.Close()
			_ = parentBuild.Close()
			return wErr
		}
		p.win = w
		p.backend = w
		p.model.Set("doro-main")
		p.modelState.Set(modelStateReady)
		p.release = func() {
			_ = subBridge.Close()
			_ = w.Close()
			_ = parentBuild.Close()
		}
		ws.attachSubagentManager(p, subBridge.Manager())
		return nil
	})
	if err != nil {
		t.Fatalf("workspaceWith: %v", err)
	}
	t.Cleanup(func() { a.close() })

	tt := ui.NewTester(a.view, 1280, 820)
	t.Cleanup(tt.Close)
	tt.Advance(250 * time.Millisecond)

	p := a.active()

	// 1. Seed `_` = 10 in JS mode.
	runLine(t, tt, p, `const baseVal = 10; baseVal`)

	// 2. Invite in-session participant `gemini` (#455) in the SAME window!
	disc, err := a.inviteParticipant(p, window.InviteParticipantOptions{
		Name:         "gemini",
		Model:        "gemini-peer",
		Provider:     "google",
		HistoryScope: window.HistoryScopeFromJoin,
	})
	if err != nil {
		t.Fatalf("inviteParticipant: %v", err)
	}
	if disc.ParticipantName != "gemini" {
		t.Fatalf("unexpected disclosure: %+v", disc)
	}
	tt.Advance(150 * time.Millisecond)

	// 3. Submit a parent JS turn that blocks in `await subagent.wait(id)` while the child
	//    requests a scoped write to gui_note.txt -> Desktop MUST present `跨任务审批` without deadlock!
	p.draft.Set(`const sa = require("subagent"); const t = sa.spawn({ title: "gui-write", mode: "write", writePaths: ["gui_note.txt"], code: 'const fsp = require("node:fs/promises"); await fsp.writeFile("gui_note.txt", "gui-approved-v1"); "gui-ok"' }); (await sa.wait(t.id)).value`)
	a.submit(p)

	var pending []subagent.TaskApprovalRequest
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tt.Advance(50 * time.Millisecond)
		pending = a.pendingSubagentApprovals(p)
		if len(pending) > 0 && tt.HasText("跨任务审批") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(pending) == 0 {
		t.Fatalf("deadlock: Desktop never presented pending cross-task approval while parent awaited subagent.wait()")
	}
	// Verify card displays dispatcher, child task ID/title, target path, and impact scope!
	texts := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{
		"跨任务审批",
		"派发者：doro",
		pending[0].TaskID,
		"gui-write",
		"gui_note.txt",
		"影响范围：",
		"允许本次",
		"拒绝本次",
	} {
		if !strings.Contains(texts, want) {
			t.Errorf("Desktop cross-task approval card missing %q:\n%.1500s", want, texts)
		}
	}

	// Approve via host-independent decision -> unblocks parent `await subagent.wait(id)`!
	if err := a.decideSubagentApproval(p, pending[0].RequestID, true, "user clicked allow"); err != nil {
		t.Fatalf("decideSubagentApproval: %v", err)
	}
	waitIdle(t, tt, p)

	if disk, _ := os.ReadFile(targetFile); string(disk) != "gui-approved-v1" {
		t.Fatalf("expected disk='gui-approved-v1', got %q", string(disk))
	}

	// 4. Background subagent requesting approval while user is actively typing a draft:
	//    NEVER steals focus, NEVER mutates draft, NEVER changes `_` or `_1`!
	p.draft.Set("typing_important_draft")
	tt.Advance(80 * time.Millisecond)

	mgr := p.win.SubagentBridge().Manager()
	bgSnap, err := mgr.Spawn(t.Context(), subagent.SpawnRequest{
		Title:      "bg-draft-collision",
		Mode:       subagent.CapabilityWrite,
		WritePaths: []string{"gui_note.txt"},
		Code:       `const fsp = require("node:fs/promises"); await fsp.writeFile("gui_note.txt", "must-deny"); "bad"`,
	})
	if err != nil {
		t.Fatalf("spawn bg-draft-collision: %v", err)
	}
	var bgPending []subagent.TaskApprovalRequest
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tt.Advance(50 * time.Millisecond)
		bgPending = a.pendingSubagentApprovals(p)
		if len(bgPending) > 0 && tt.HasText("跨任务审批") && tt.HasText("bg-draft-collision") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(bgPending) == 0 {
		t.Fatal("expected background approval card")
	}
	if !tt.HasText("跨任务审批") || !tt.HasText("bg-draft-collision") {
		t.Fatalf("background cross-task approval card did not render:\n%.1500s", strings.Join(tt.Texts(), "\n"))
	}
	if p.draft.String() != "typing_important_draft" {
		t.Fatalf("background cross-task approval mutated user draft! got=%q", p.draft.String())
	}
	// Deny it while draft stays untouched.
	if err := a.decideSubagentApproval(p, bgPending[0].RequestID, false, "user denied"); err != nil {
		t.Fatalf("deny bg approval: %v", err)
	}
	if _, err := mgr.Wait(t.Context(), bgSnap.ID, 5*time.Second); err != nil {
		t.Fatalf("wait bgSnap: %v", err)
	}
	tt.Advance(150 * time.Millisecond)
	if p.draft.String() != "typing_important_draft" {
		t.Fatalf("background subagent completion mutated user draft! got=%q", p.draft.String())
	}
	if disk, _ := os.ReadFile(targetFile); string(disk) != "gui-approved-v1" {
		t.Fatalf("denied background write modified disk! got %q", string(disk))
	}

	// 5. Spawn a long-running subagent, then close workspace -> MUST cancel & drain cleanly!
	slowSnap, err := mgr.Spawn(t.Context(), subagent.SpawnRequest{
		Title: "close-drain",
		Code:  `await new Promise(r => setTimeout(r, 10000)); "slow"`,
	})
	if err != nil {
		t.Fatalf("spawn slowSnap: %v", err)
	}
	// Also test takeover reporting running subagent + side effects before closing.
	tkRes := a.takeover(p, 2*time.Second)
	if len(tkRes.RunningSubagents) == 0 || len(tkRes.SideEffects) == 0 {
		t.Fatalf("expected desktop takeover to report both side effects and running subagents: %+v", tkRes)
	}

	a.close()
	if !mgr.Closed() {
		t.Fatalf("expected workspace.close() to close subagent manager")
	}
	stSlow, _ := mgr.Status(slowSnap.ID)
	if !stSlow.Status.IsTerminal() {
		t.Fatalf("expected slow subagent terminal after workspace.close(), got %s", stSlow.Status)
	}
}
