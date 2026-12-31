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

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/subagent"
	"github.com/klarkxy/doro/mode"
)

type coexistenceMockLLM struct {
	mu      sync.Mutex
	replies map[string]string
	calls   []string
}

func (m *coexistenceMockLLM) Stream(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
	m.mu.Lock()
	m.calls = append(m.calls, req.Model)
	reply := m.replies[req.Model]
	if reply == "" {
		reply = "reply-from-" + req.Model
	}
	m.mu.Unlock()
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

// TestWindowCoexistenceParticipantsSubagentCrossTaskApprovalConflictAndTakeover
// verifies #457 end-to-end inside a single *window.Window:
//   - In-session participant relay (#455: doro + invited gemini sharing live VM & _n)
//     coexists cleanly with independent parallel subagents (#456/#457).
//   - Parent `await subagent.wait(id)` resolves host-independent cross-task write
//     approvals without deadlock.
//   - Parent + subagent concurrent write to the same file detects conflict cleanly.
//   - Human takeover revokes pending cross-task approvals AND reports BOTH
//     already-occurred external side effects AND still-running background subagents.
//   - Window.Close() cancels and drains all active subagents & pending approvals.
func TestWindowCoexistenceParticipantsSubagentCrossTaskApprovalConflictAndTakeover(t *testing.T) {
	dir := t.TempDir()
	reportPath := filepath.Join(dir, "report.txt")
	if err := os.WriteFile(reportPath, []byte("seed-v0"), 0o644); err != nil {
		t.Fatal(err)
	}

	parentBuild, err := hostcap.Build(t.Context(), hostcap.HostCaps{FS: hostcap.FSReadWrite}, hostcap.ApplyOptions{
		TrustMode:      true,
		WorkDir:        dir,
		WorkDirs:       []string{dir},
		ConfineWorkDir: true,
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	t.Cleanup(func() { _ = parentBuild.Close() })

	mock := &coexistenceMockLLM{
		replies: map[string]string{
			"model-doro":   "doro-ok",
			"model-gemini": "gemini-ok",
		},
	}

	type pendingPrompt struct {
		req   subagent.TaskApprovalRequest
		reply chan approval.Reply
	}
	promptCh := make(chan pendingPrompt, 8)

	cfg := Config{
		HumanActor:     "user",
		WorkDir:        dir,
		WorkDirs:       []string{dir},
		ConfineWorkDir: true,
		HostCaps:       []string{"fs"},
		WindowState:    parentBuild.WindowState,
		Agent: &DoroConfig{
			Name:          "doro",
			Client:        mock,
			Model:         "model-doro",
			AllowedModels: []string{"model-doro", "model-gemini"},
		},
		ModeOptions: mode.Options{
			Modules: parentBuild.Registry,
		},
	}

	subBridge, err := AttachSubagent(&cfg, SubagentBridgeConfig{
		ParentSessionID:    "win-coexist-457",
		Dispatcher:         "user",
		WorkDir:            dir,
		WorkDirs:           []string{dir},
		ConfineWorkDir:     true,
		ParentHostCaps:     hostcap.HostCaps{FS: hostcap.FSReadWrite},
		EnableScopedWrites: true,
		Budget:             subagent.Budget{MaxConcurrent: 4, MaxDuration: 15 * time.Second},
		Getenv:             func(string) string { return "" },
		ApprovalBridge: subagent.ApprovalBridgeFunc(func(ctx context.Context, req subagent.TaskApprovalRequest) (approval.Reply, error) {
			repCh := make(chan approval.Reply, 1)
			select {
			case promptCh <- pendingPrompt{req: req, reply: repCh}:
			case <-ctx.Done():
				return approval.Reply{Decision: approval.DenyOnce, Reason: "canceled"}, ctx.Err()
			}
			select {
			case rep := <-repCh:
				return rep, nil
			case <-ctx.Done():
				return approval.Reply{Decision: approval.DenyOnce, Reason: "canceled"}, ctx.Err()
			}
		}),
	})
	if err != nil {
		t.Fatalf("AttachSubagent: %v", err)
	}
	t.Cleanup(func() { _ = subBridge.Close() })

	w, err := New(cfg)
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })

	// 1. In-session participant (#455): invite `gemini`, verify live VM sharing and @gemini relay.
	_, disc, err := w.InviteParticipant(InviteParticipantOptions{
		Name:         "gemini",
		Model:        "model-gemini",
		Provider:     "google",
		HistoryScope: HistoryScopeFromJoin,
	})
	if err != nil {
		t.Fatalf("InviteParticipant: %v", err)
	}
	if disc.ParticipantName != "gemini" || !strings.Contains(disc.SharedVMWarning, "共享 VM") {
		t.Fatalf("unexpected onboarding disclosure: %+v", disc)
	}

	submitWindowTurn(t, w, `const sharedCounter = 7; sharedCounter * 3`)
	_, evsGemini := submitWindowTurn(t, w, `// @gemini check sharedCounter`)
	sawGeminiReply := false
	for _, ev := range evsGemini {
		if ev.Type == console.EventTextDelta && strings.Contains(ev.Text, "gemini-ok") {
			sawGeminiReply = true
		}
	}
	if !sawGeminiReply {
		t.Fatalf("expected @gemini reply in coexistence window, events=%+v", evsGemini)
	}

	// 2. Parent blocked in `await subagent.wait(id)` while child requests write approval -> APPROVE without deadlock!
	doneWait := make(chan []console.WindowEvent, 1)
	go func() {
		_, evs := submitWindowTurn(t, w, `
			const sa = require("subagent");
			const tW = sa.spawn({
				title: "update-report",
				mode: "write",
				writePaths: ["report.txt"],
				code: 'const fsp = require("node:fs/promises"); await fsp.writeFile("report.txt", "subagent-v1"); "sub-wrote"'
			});
			JSON.stringify(await sa.wait(tW.id))
		`)
		doneWait <- evs
	}()

	select {
	case p := <-promptCh:
		if p.req.Dispatcher != "user" || p.req.TaskTitle != "update-report" || !strings.Contains(p.req.TargetPath, "report.txt") || p.req.ImpactScope == "" {
			t.Fatalf("cross-task approval missing required fields: %+v", p.req)
		}
		p.reply <- approval.Reply{Decision: approval.AllowOnce, Reason: "approved"}
	case <-time.After(5 * time.Second):
		t.Fatal("deadlock: host never received child approval while parent awaited subagent.wait")
	}

	evsWrite := <-doneWait
	var waitJSON string
	for _, ev := range evsWrite {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			waitJSON = fmt.Sprint(ev.ToolResult.Result)
		}
	}
	if !strings.Contains(waitJSON, `"ok":true`) || !strings.Contains(waitJSON, `sub-wrote`) {
		t.Fatalf("expected approved subagent write result, got %q", waitJSON)
	}
	if disk, _ := os.ReadFile(reportPath); string(disk) != "subagent-v1" {
		t.Fatalf("expected report.txt='subagent-v1', got %q", string(disk))
	}

	// 3. Parent vs Child concurrent same-file write conflict protection!
	// Spawn a child that waits for approval on report.txt; BEFORE approving child,
	// parent modifies report.txt -> child's stale approval MUST be rejected cleanly!
	conflictSnap, err := subBridge.Manager().Spawn(t.Context(), subagent.SpawnRequest{
		Title:      "conflict-child",
		Mode:       subagent.CapabilityWrite,
		WritePaths: []string{"report.txt"},
		Code:       `const fsp = require("node:fs/promises"); await fsp.readFile("report.txt", "utf8"); await fsp.writeFile("report.txt", "child-clobber"); "clobbered"`,
	})
	if err != nil {
		t.Fatalf("spawn conflict-child: %v", err)
	}
	var conflictPrompt pendingPrompt
	select {
	case conflictPrompt = <-promptCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for conflict-child approval")
	}

	// Parent now writes report.txt via the live Window turn (through shared WriteGuard!).
	submitWindowTurn(t, w, `const fsp = require("node:fs/promises"); await fsp.writeFile("report.txt", "parent-v2"); "parent-wrote"`)
	if disk, _ := os.ReadFile(reportPath); string(disk) != "parent-v2" {
		t.Fatalf("expected parent write to succeed: got %q", string(disk))
	}

	// Now approve child's stale request -> MUST fail and MUST NOT clobber parent-v2!
	conflictPrompt.reply <- approval.Reply{Decision: approval.AllowOnce}
	conflictRes, err := subBridge.Manager().Wait(t.Context(), conflictSnap.ID, 5*time.Second)
	if err != nil {
		t.Fatalf("wait conflict-child: %v", err)
	}
	if conflictRes.OK {
		t.Fatalf("child write against parent-modified file MUST fail, got %+v", conflictRes)
	}
	if disk, _ := os.ReadFile(reportPath); string(disk) != "parent-v2" {
		t.Fatalf("stale child write clobbered parent-v2! got %q", string(disk))
	}

	// 4. Safe Human Takeover during active turn:
	//    - Spawn a long-running background subagent (stays running)
	//    - Spawn a second subagent awaiting approval (gets revoked by takeover!)
	//    - Verify TakeoverResult reports BOTH already-occurred external side effects
	//      AND still-running background subagent tasks, AND preserves main VM variables!
	bgRunning, err := subBridge.Manager().Spawn(t.Context(), subagent.SpawnRequest{
		Title: "bg-still-running",
		Code:  `await new Promise(r => setTimeout(r, 10000)); "slow"`,
	})
	if err != nil {
		t.Fatalf("spawn bgRunning: %v", err)
	}
	pendingRevokeSnap, err := subBridge.Manager().Spawn(t.Context(), subagent.SpawnRequest{
		Title:      "pending-revoke",
		Mode:       subagent.CapabilityWrite,
		WritePaths: []string{"report.txt"},
		Code:       `const fsp = require("node:fs/promises"); await fsp.writeFile("report.txt", "should-revoke"); "bad"`,
	})
	if err != nil {
		t.Fatalf("spawn pending-revoke: %v", err)
	}
	select {
	case <-promptCh:
		// Leave approval pending so Takeover revokes it!
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for pending-revoke approval")
	}

	// Start a slow parent turn that performs a write before awaiting bgRunning, then trigger Takeover!
	slowDone := make(chan error, 1)
	go func() {
		_, sErr := w.Submit(t.Context(), console.SubmitRequest{
			Actor: "user",
			Code:  fmt.Sprintf(`await require("node:fs/promises").writeFile("turn-effect.txt", "before-takeover"); await require("subagent").wait(%q)`, bgRunning.ID),
		}, nil)
		slowDone <- sErr
	}()
	// Give the parent turn a moment to finish the pre-wait write and enter wait().
	turnEffectPath := filepath.Join(dir, "turn-effect.txt")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, statErr := os.Stat(turnEffectPath); statErr == nil && w.Session() != nil && w.Session().FloorDepth() > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	takeoverCtx, cancelTakeover := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelTakeover()
	res := w.Takeover(takeoverCtx)
	if err := <-slowDone; err != nil {
		t.Logf("slow turn finished after takeover: %v", err)
	}

	if !res.WasBusy || !res.Released || !res.PreservedVM {
		t.Fatalf("expected clean takeover preserving VM: %+v", res)
	}
	if res.RevokedApprovals < 1 {
		t.Fatalf("expected takeover to revoke pending subagent approval, got revoked=%d", res.RevokedApprovals)
	}
	if len(res.SideEffects) == 0 {
		t.Fatalf("expected takeover to report already-occurred external side effects: %+v", res)
	}
	foundBG := false
	for _, tk := range res.RunningSubagents {
		if tk.ID == bgRunning.ID {
			foundBG = true
			break
		}
	}
	if !foundBG {
		t.Fatalf("expected takeover to report still-running background subagent %s; got %+v", bgRunning.ID, res.RunningSubagents)
	}

	// Pending-revoke task must have failed (revoked), never mutating report.txt.
	revokedRes, _ := subBridge.Manager().Wait(t.Context(), pendingRevokeSnap.ID, 5*time.Second)
	if revokedRes.OK {
		t.Fatalf("revoked approval task unexpectedly succeeded: %+v", revokedRes)
	}
	if disk, _ := os.ReadFile(reportPath); string(disk) != "parent-v2" {
		t.Fatalf("revoked task mutated report.txt! got %q", string(disk))
	}

	// Main VM variable `sharedCounter` is still preserved after takeover!
	_, evsAfter := submitWindowTurn(t, w, `JSON.stringify({ sharedCounter, _1 })`)
	rawAfter, _ := json.Marshal(evsAfter)
	if !strings.Contains(string(rawAfter), `sharedCounter\":7`) || !strings.Contains(string(rawAfter), `_1\":21`) {
		t.Fatalf("main VM variables not preserved after takeover: %s", string(rawAfter))
	}

	// 5. Host exit cleanup: Window.Close() cancels & drains still-running bgRunning cleanly!
	if err := w.Close(); err != nil {
		t.Fatalf("Window.Close: %v", err)
	}
	if !subBridge.Manager().Closed() {
		t.Fatalf("expected Window.Close to close linked SubagentBridge")
	}
	stBG, _ := subBridge.Manager().Status(bgRunning.ID)
	if !stBG.Status.IsTerminal() {
		t.Fatalf("expected bgRunning terminal after Window.Close(), got %s", stBG.Status)
	}
}
