package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/subagent"
)

// TestFix463DesktopHostStandaloneSubagentWiring verifies Finding #1:
// real desktop/host.go standalone() wires ParentHostCaps, WorkDirs, PathGuard,
// Scrubber, and EnableScopedWrites so GUI-dispatched subagents can perform
// read-only FS reads AND scoped writes gated by cross-task approval cards.
func TestFix463DesktopHostStandaloneSubagentWiring(t *testing.T) {
	dir := t.TempDir()
	readmePath := filepath.Join(dir, "readme.txt")
	if err := os.WriteFile(readmePath, []byte("hello-desktop-subagent"), 0o644); err != nil {
		t.Fatalf("seed readme.txt: %v", err)
	}

	ws, err := newWorkspace(dir, filepath.Join(t.TempDir(), "layout.json"))
	if err != nil {
		t.Fatalf("newWorkspace: %v", err)
	}
	t.Cleanup(func() { ws.close() })

	sh := ws.active()
	if sh.release != nil {
		sh.release()
		sh.release = nil
	}
	sh.project = dir
	sh.boundary = capabilityBoundary{
		Version:        archiveScopeVersion,
		PrimaryWorkDir: dir,
		WorkDirs:       []string{dir},
		HostCaps:       []string{"fs", "exec"},
		ConfineWorkDir: true,
	}

	if err := standalone(ws, sh); err != nil {
		t.Fatalf("standalone() failed: %v", err)
	}

	// 1. Read-only subagent can read workspace file via node:fs/promises.
	var readEvs []console.WindowEvent
	_, err = sh.win.Submit(t.Context(), console.SubmitRequest{
		Actor: "user",
		Code:  `const sa = require("subagent"); const tk = sa.spawn({title: "read-readme", code: 'await require("node:fs/promises").readFile("readme.txt", "utf8")'}); const r = await sa.wait(tk.id); r.value`,
	}, func(ev console.WindowEvent) error {
		readEvs = append(readEvs, ev)
		return nil
	})
	if err != nil {
		t.Fatalf("read subagent Submit failed: %v", err)
	}
	rawRead, _ := json.Marshal(readEvs)
	if !strings.Contains(string(rawRead), "hello-desktop-subagent") {
		t.Fatalf("expected read-only subagent to read readme.txt via real desktop/host.go wiring, got %s", string(rawRead))
	}

	// 2. Scoped write subagent surfaces a cross-task approval card and commits after approval.
	writeDone := make(chan string, 1)
	go func() {
		var evs []console.WindowEvent
		_, _ = sh.win.Submit(context.Background(), console.SubmitRequest{
			Actor: "user",
			Code:  `const sa = require("subagent"); const tk = sa.spawn({title: "write-out", mode: "write", writePaths: ["out.txt"], code: 'await require("node:fs/promises").writeFile("out.txt", "written-via-gui"); "ok"'}); const r = await sa.wait(tk.id); r.status + ":" + r.value`,
		}, func(ev console.WindowEvent) error {
			evs = append(evs, ev)
			return nil
		})
		raw, _ := json.Marshal(evs)
		writeDone <- string(raw)
	}()

	var pending []subagent.TaskApprovalRequest
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		pending = ws.pendingSubagentApprovals(sh)
		if len(pending) > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if len(pending) != 1 {
		t.Fatalf("expected 1 pending cross-task approval card from desktop/host.go wiring, got %d", len(pending))
	}
	if err := ws.decideSubagentApproval(sh, pending[0].RequestID, true, "approved-test"); err != nil {
		t.Fatalf("decideSubagentApproval: %v", err)
	}

	select {
	case summary := <-writeDone:
		if !strings.Contains(summary, "completed:ok") {
			t.Fatalf("expected write subagent to complete cleanly, got %q", summary)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for scoped write subagent to finish")
	}

	disk, err := os.ReadFile(filepath.Join(dir, "out.txt"))
	if err != nil || string(disk) != "written-via-gui" {
		t.Fatalf("expected out.txt written, got %q err=%v", string(disk), err)
	}
}

// TestFix463ArchiveReopenTaskIDIsolationAndPanelCleanup verifies Findings #3 and #18:
//   - Reopening an archived sheet seeds new manager task IDs past archived `sub-1`
//     and never reuses archived rows as live rows.
//   - Closing a workspace removes its entry from subagentPanelsByWS.
func TestFix463ArchiveReopenTaskIDIsolationAndPanelCleanup(t *testing.T) {
	ws, err := newWorkspace(t.TempDir(), filepath.Join(t.TempDir(), "layout.json"))
	if err != nil {
		t.Fatalf("newWorkspace: %v", err)
	}
	sh := ws.active()
	t.Cleanup(func() {
		cleanupSubagentsOnClose(sh.id)
		ws.close()
	})

	// Seed archived sub-1 task and archived main-window row.
	mgr1 := subagent.NewManager(subagent.ManagerConfig{ParentSessionID: sh.id})
	ws.attachSubagentManager(sh, mgr1)
	snap1, err := mgr1.Spawn(t.Context(), subagent.SpawnRequest{Title: "first", Code: "1+1"})
	if err != nil {
		t.Fatalf("spawn first: %v", err)
	}
	if _, err := mgr1.Wait(t.Context(), snap1.ID, 5*time.Second); err != nil {
		t.Fatalf("wait first: %v", err)
	}
	ws.ensureSubagentTaskRow(sh, snap1)
	// Archive the sheet and mark existing subagent row archived.
	snapshotSubagentsForArchive(sh)
	for _, r := range sh.rows.Peek() {
		if r.kind == "subagent_task" {
			r.archived = "readonly"
		}
	}

	// Reopen with a brand-new Manager: next task ID MUST NOT collide with sub-1,
	// and a new live row MUST be appended without mutating the archived row.
	mgr2 := subagent.NewManager(subagent.ManagerConfig{ParentSessionID: sh.id})
	t.Cleanup(func() { _ = mgr2.Close() })
	ws.attachSubagentManager(sh, mgr2)
	snap2, err := mgr2.Spawn(t.Context(), subagent.SpawnRequest{Title: "second", Code: "2+2"})
	if err != nil {
		t.Fatalf("spawn second: %v", err)
	}
	if snap2.ID == snap1.ID {
		t.Fatalf("reopened manager reused archived task ID %q!", snap2.ID)
	}
	ws.ensureSubagentTaskRow(sh, snap2)

	var archivedCount, liveCount int
	for _, r := range sh.rows.Peek() {
		if r.kind != "subagent_task" {
			continue
		}
		if r.archived != "" {
			archivedCount++
		} else {
			liveCount++
		}
	}
	if archivedCount != 1 || liveCount != 1 {
		t.Fatalf("expected 1 archived and 1 live subagent row, got archived=%d live=%d", archivedCount, liveCount)
	}

	// Finding #18: workspace panel cache entry is cleaned up on workspace.close().
	_ = ws.subagentPanel()
	subagentStateMu.Lock()
	_, cachedBefore := subagentPanelsByWS[ws]
	subagentStateMu.Unlock()
	if !cachedBefore {
		t.Fatal("expected subagentPanelsByWS to contain ws before close")
	}
	ws.close()
	subagentStateMu.Lock()
	_, cachedAfter := subagentPanelsByWS[ws]
	subagentStateMu.Unlock()
	if cachedAfter {
		t.Fatal("expected subagentPanelsByWS entry to be removed on workspace.close()")
	}
}
