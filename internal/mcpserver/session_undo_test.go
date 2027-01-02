package mcpserver

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPSessionUndoParityAndFailClosed(t *testing.T) {
	t.Run("fs_write_undo_single_batch_drift_and_pathguard", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		wsDir := t.TempDir()
		targetPath := filepath.Join(wsDir, "app.txt")
		if err := os.WriteFile(targetPath, []byte("v1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsDir, ".env"), []byte("SECRET=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		caps := hostcap.HostCaps{FS: hostcap.FSReadWrite}
		buildRes, err := hostcap.Build(ctx, caps, hostcap.ApplyOptions{
			WorkDir:        wsDir,
			ConfineWorkDir: true,
			TrustMode:      true,
		}, nil)
		if err != nil {
			t.Fatalf("hostcap.Build: %v", err)
		}
		defer buildRes.Close()

		srv, err := New(Config{
			TrustMode:               true,
			HostCaps:                caps,
			Modules:                 buildRes.Registry,
			BootstrapScripts:        buildRes.BootstrapScripts,
			MisuseHints:             buildRes.MisuseHints,
			UnavailableCapabilities: buildRes.UnavailableCapabilities,
			WorkDirs:                []string{wsDir},
			ConfineWorkDir:          true,
			DisableArchive:          true,
		})
		if err != nil {
			t.Fatalf("mcpserver.New: %v", err)
		}
		defer srv.Close()

		tServer, tClient := mcp.NewInMemoryTransports()
		srvErr := make(chan error, 1)
		go func() { srvErr <- srv.ServeTransport(ctx, tServer) }()
		client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
		cs, err := client.Connect(ctx, tClient, nil)
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		defer func() {
			_ = cs.Close()
			cancel()
			err := <-srvErr
			_ = err
		}()

		// Turn 1: edit app.txt and create created.txt, verify diff + single-file undo + PathGuard block on .env.
		res1, err := cs.CallTool(ctx, &mcp.CallToolParams{
			Name: RunCodeToolName,
			Arguments: map[string]any{
				"session": "undo-win",
				"code": `
					const fsp = require("node:fs/promises");
					const { edit } = require("doro/edit");
					await edit("app.txt", { target: "v1", replacement: "v2" });
					await fsp.writeFile("created.txt", "temp\n");
					const beforeDiff = await session.diff("app.txt");
					const singleUndo = await session.undo("app.txt");
					const afterContent = await fsp.readFile("app.txt", "utf8");
					let envUndoErr = "";
					try { await session.undo(".env"); } catch (e) { envUndoErr = String(e.message || e); }
					const batchUndo = await session.undo();
					return {
						hasUndoGlobal: typeof session.undo === "function",
						hasUndoModule: typeof require("session").undo === "function",
						beforeCanUndo: beforeDiff ? beforeDiff.can_undo : false,
						singleAction: singleUndo.action,
						afterContent,
						envUndoErr,
						batchUndoneCount: batchUndo.undone.length,
						batchUndoneAction: batchUndo.undone[0] ? batchUndo.undone[0].action : "",
						batchConflicts: batchUndo.conflicts.length,
					};
				`,
			},
		})
		if err != nil || res1.IsError {
			t.Fatalf("CallTool undo failed: err=%v res=%+v", err, res1)
		}
		raw, _ := res1.StructuredContent.(map[string]any)
		m, _ := raw["result"].(map[string]any)
		if m["hasUndoGlobal"] != true || m["hasUndoModule"] != true || m["beforeCanUndo"] != true {
			t.Fatalf("unexpected undo availability: %#v", m)
		}
		if m["singleAction"] != "restored" || m["afterContent"] != "v1\n" {
			t.Fatalf("single-file undo did not restore app.txt: %#v", m)
		}
		if !strings.Contains(strings.ToLower(m["envUndoErr"].(string)), "guardrail") {
			t.Fatalf("expected PathGuard denial for .env undo, got %q", m["envUndoErr"])
		}
		if m["batchUndoneAction"] != "removed_created_file" {
			t.Fatalf("batch undo did not delete created.txt: %#v", m)
		}
		if _, err := os.Stat(filepath.Join(wsDir, "created.txt")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("expected created.txt deleted by batch session.undo(), stat err=%v", err)
		}
		diskBytes, err := os.ReadFile(targetPath)
		if err != nil || string(diskBytes) != "v1\n" {
			t.Fatalf("expected app.txt restored to v1\\n on disk, got %q err=%v", string(diskBytes), err)
		}
	})

	t.Run("fs_read_omits_session_undo", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		wsDir := t.TempDir()
		caps := hostcap.ReadOnly()
		buildRes, err := hostcap.Build(ctx, caps, hostcap.ApplyOptions{
			WorkDir:        wsDir,
			ConfineWorkDir: true,
			TrustMode:      true,
		}, nil)
		if err != nil {
			t.Fatalf("hostcap.Build: %v", err)
		}
		defer buildRes.Close()

		srv, err := New(Config{
			TrustMode:        true,
			HostCaps:         caps,
			Modules:          buildRes.Registry,
			BootstrapScripts: buildRes.BootstrapScripts,
			WorkDirs:         []string{wsDir},
			ConfineWorkDir:   true,
			DisableArchive:   true,
		})
		if err != nil {
			t.Fatalf("mcpserver.New: %v", err)
		}
		defer srv.Close()

		tServer, tClient := mcp.NewInMemoryTransports()
		srvErr := make(chan error, 1)
		go func() { srvErr <- srv.ServeTransport(ctx, tServer) }()
		client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
		cs, err := client.Connect(ctx, tClient, nil)
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		defer func() {
			_ = cs.Close()
			cancel()
			err := <-srvErr
			_ = err
		}()

		res, err := cs.CallTool(ctx, &mcp.CallToolParams{
			Name: RunCodeToolName,
			Arguments: map[string]any{
				"session": "ro-win",
				"code": `({
					hasDiffGlobal: typeof session.diff === "function",
					hasUndoGlobal: typeof session.undo !== "undefined",
					hasUndoModule: typeof require("session").undo !== "undefined",
				})`,
			},
		})
		if err != nil || res.IsError {
			t.Fatalf("CallTool failed: err=%v res=%+v", err, res)
		}
		raw, _ := res.StructuredContent.(map[string]any)
		m, _ := raw["result"].(map[string]any)
		if m["hasDiffGlobal"] != true || m["hasUndoGlobal"] != false || m["hasUndoModule"] != false {
			t.Fatalf("fs:read must expose session.diff and strictly omit session.undo: %#v", m)
		}
	})

	t.Run("approval_mode_readonly_fails_closed", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		wsDir := t.TempDir()
		targetPath := filepath.Join(wsDir, "note.txt")
		if err := os.WriteFile(targetPath, []byte("initial\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		caps := hostcap.HostCaps{FS: hostcap.FSReadWrite}
		roEngine := &approval.Engine{Mode: approval.ModeReadOnly}
		buildRes, err := hostcap.Build(ctx, caps, hostcap.ApplyOptions{
			WorkDir:        wsDir,
			ConfineWorkDir: true,
			TrustMode:      true,
			Approval:       roEngine,
		}, nil)
		if err != nil {
			t.Fatalf("hostcap.Build: %v", err)
		}
		defer buildRes.Close()

		srv, err := New(Config{
			TrustMode:        true,
			HostCaps:         caps,
			Modules:          buildRes.Registry,
			BootstrapScripts: buildRes.BootstrapScripts,
			Approval:         roEngine,
			WorkDirs:         []string{wsDir},
			ConfineWorkDir:   true,
			DisableArchive:   true,
		})
		if err != nil {
			t.Fatalf("mcpserver.New: %v", err)
		}
		defer srv.Close()

		tServer, tClient := mcp.NewInMemoryTransports()
		srvErr := make(chan error, 1)
		go func() { srvErr <- srv.ServeTransport(ctx, tServer) }()
		client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
		cs, err := client.Connect(ctx, tClient, nil)
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		defer func() {
			_ = cs.Close()
			cancel()
			err := <-srvErr
			_ = err
		}()

		res, err := cs.CallTool(ctx, &mcp.CallToolParams{
			Name: RunCodeToolName,
			Arguments: map[string]any{
				"session": "approval-ro-win",
				"code": `
					let errMsg = "";
					try { await session.undo("note.txt"); } catch (e) { errMsg = String(e.message || e); }
					return { errMsg };
				`,
			},
		})
		if err != nil || res.IsError {
			t.Fatalf("CallTool failed: err=%v res=%+v", err, res)
		}
		raw, _ := res.StructuredContent.(map[string]any)
		m, _ := raw["result"].(map[string]any)
		if !strings.Contains(strings.ToLower(m["errMsg"].(string)), "read-only") && !strings.Contains(strings.ToLower(m["errMsg"].(string)), "denied") {
			t.Fatalf("expected approval.ModeReadOnly denial on session.undo, got %q", m["errMsg"])
		}
	})

	t.Run("symlink_swap_rejects_undo_and_protects_other_tracked_file", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		wsDir := t.TempDir()
		aPath := filepath.Join(wsDir, "a.txt")
		bPath := filepath.Join(wsDir, "b.txt")
		if err := os.WriteFile(aPath, []byte("a-v1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bPath, []byte("b-v1\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Probe symlink creation privilege on this platform (skip only if OS blocks symlinks).
		probe := filepath.Join(wsDir, ".sym-probe")
		if err := os.Symlink(bPath, probe); err != nil {
			t.Skipf("symlink creation unavailable on host: %v", err)
		}
		_ = os.Remove(probe)

		caps := hostcap.HostCaps{FS: hostcap.FSReadWrite}
		buildRes, err := hostcap.Build(ctx, caps, hostcap.ApplyOptions{
			WorkDir:        wsDir,
			ConfineWorkDir: true,
			TrustMode:      true,
		}, nil)
		if err != nil {
			t.Fatalf("hostcap.Build: %v", err)
		}
		defer buildRes.Close()

		srv, err := New(Config{
			TrustMode:        true,
			HostCaps:         caps,
			Modules:          buildRes.Registry,
			BootstrapScripts: buildRes.BootstrapScripts,
			WorkDirs:         []string{wsDir},
			ConfineWorkDir:   true,
			DisableArchive:   true,
		})
		if err != nil {
			t.Fatalf("mcpserver.New: %v", err)
		}
		defer srv.Close()

		// Turn 1: edit both a.txt and b.txt in a named session.
		_, out1, err := srv.handleRunCode(ctx, nil, RunCodeInput{
			Session: "sym-swap",
			Code: `
				const { edit } = require("doro/edit");
				await edit("a.txt", { target: "a-v1", replacement: "a-v2" });
				await edit("b.txt", { target: "b-v1", replacement: "b-v2" });
				"edited";
			`,
		})
		if err != nil || out1.Status != "completed" {
			t.Fatalf("turn 1 failed: out=%+v err=%v", out1, err)
		}

		// Externally replace a.txt with a symlink pointing to tracked b.txt.
		if err := os.Remove(aPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(bPath, aPath); err != nil {
			t.Fatal(err)
		}

		// Turn 2: session.undo("a.txt") must fail with undo conflict and NEVER revert b.txt.
		_, out2, err := srv.handleRunCode(ctx, nil, RunCodeInput{
			Session: "sym-swap",
			Code: `
				let errMsg = "";
				try {
					await session.undo("a.txt");
				} catch (e) {
					errMsg = String(e.message || e);
				}
				return { errMsg };
			`,
		})
		if err != nil || out2.Status != "completed" {
			t.Fatalf("turn 2 failed: out=%+v err=%v", out2, err)
		}
		m, _ := out2.Result.(map[string]any)
		errMsg, _ := m["errMsg"].(string)
		if !strings.Contains(strings.ToLower(errMsg), "symbolic link") && !strings.Contains(strings.ToLower(errMsg), "changed externally") {
			t.Fatalf("expected ErrUndoConflict symlink rejection, got %q", errMsg)
		}
		bRaw, err := os.ReadFile(bPath)
		if err != nil || string(bRaw) != "b-v2\n" {
			t.Fatalf("b.txt must remain at b-v2\\n (not reverted via a.txt symlink swap), got %q err=%v", string(bRaw), err)
		}
	})

	t.Run("same_turn_write_and_undo_reconciles_diff_summary", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		wsDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(wsDir, "app.txt"), []byte("v1\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		caps := hostcap.HostCaps{FS: hostcap.FSReadWrite}
		buildRes, err := hostcap.Build(ctx, caps, hostcap.ApplyOptions{
			WorkDir:        wsDir,
			ConfineWorkDir: true,
			TrustMode:      true,
		}, nil)
		if err != nil {
			t.Fatalf("hostcap.Build: %v", err)
		}
		defer buildRes.Close()

		srv, err := New(Config{
			TrustMode:        true,
			HostCaps:         caps,
			Modules:          buildRes.Registry,
			BootstrapScripts: buildRes.BootstrapScripts,
			WorkDirs:         []string{wsDir},
			ConfineWorkDir:   true,
			DisableArchive:   true,
		})
		if err != nil {
			t.Fatalf("mcpserver.New: %v", err)
		}
		defer srv.Close()

		// 1. Create temp.txt + single-file session.undo("temp.txt") in the same turn.
		_, outCreateUndo, err := srv.handleRunCode(ctx, nil, RunCodeInput{
			Session: "reconcile-summary",
			Code: `
				const fsp = require("node:fs/promises");
				await fsp.writeFile("temp.txt", "x\ny\n", "utf8");
				await session.undo("temp.txt");
				"ok";
			`,
		})
		if err != nil || outCreateUndo.Status != "completed" {
			t.Fatalf("create+undo failed: out=%+v err=%v", outCreateUndo, err)
		}
		if outCreateUndo.DiffSummary == nil || outCreateUndo.DiffSummary.TotalFiles != 1 || len(outCreateUndo.DiffSummary.Files) != 1 {
			t.Fatalf("expected 1 reconciled file in DiffSummary, got %+v", outCreateUndo.DiffSummary)
		}
		f := outCreateUndo.DiffSummary.Files[0]
		if f.Path != "temp.txt" || f.ChangeType != "deleted" || f.Additions != 0 || f.Deletions != 0 || f.DiffID == "" {
			t.Fatalf("create+undo DiffSummary entry = %+v, want deleted +0/-0 with DiffID", f)
		}

		// 2. Edit app.txt + single-file session.undo("app.txt") in the same turn.
		_, outEditUndo, err := srv.handleRunCode(ctx, nil, RunCodeInput{
			Session: "reconcile-summary",
			Code: `
				const { edit } = require("doro/edit");
				await edit("app.txt", { target: "v1", replacement: "v2\nv3" });
				await session.undo("app.txt");
				"ok";
			`,
		})
		if err != nil || outEditUndo.Status != "completed" {
			t.Fatalf("edit+undo failed: out=%+v err=%v", outEditUndo, err)
		}
		if outEditUndo.DiffSummary == nil || outEditUndo.DiffSummary.TotalFiles != 1 || len(outEditUndo.DiffSummary.Files) != 1 {
			t.Fatalf("expected 1 reconciled file after edit+undo, got %+v", outEditUndo.DiffSummary)
		}
		f2 := outEditUndo.DiffSummary.Files[0]
		if f2.Path != "app.txt" || f2.ChangeType != "modified" || f2.Additions != 0 || f2.Deletions != 0 || f2.DiffID == "" {
			t.Fatalf("edit+undo DiffSummary entry = %+v, want modified +0/-0 with DiffID", f2)
		}

		// 3. Create batch.txt + batch session.undo() in the same turn.
		_, outBatchUndo, err := srv.handleRunCode(ctx, nil, RunCodeInput{
			Session: "reconcile-summary",
			Code: `
				const fsp = require("node:fs/promises");
				await fsp.writeFile("batch.txt", "line1\n", "utf8");
				await session.undo();
				"ok";
			`,
		})
		if err != nil || outBatchUndo.Status != "completed" {
			t.Fatalf("batch undo failed: out=%+v err=%v", outBatchUndo, err)
		}
		if outBatchUndo.DiffSummary == nil || outBatchUndo.DiffSummary.TotalFiles != 1 || len(outBatchUndo.DiffSummary.Files) != 1 {
			t.Fatalf("expected 1 reconciled file after batch undo, got %+v", outBatchUndo.DiffSummary)
		}
		f3 := outBatchUndo.DiffSummary.Files[0]
		if f3.Path != "batch.txt" || f3.ChangeType != "deleted" || f3.Additions != 0 || f3.Deletions != 0 || f3.DiffID == "" {
			t.Fatalf("batch undo DiffSummary entry = %+v, want deleted +0/-0 with DiffID", f3)
		}

		// 4. Edit app.txt -> undo -> edit app.txt again in the same turn: no double counting or stale old stats.
		_, outRedo, err := srv.handleRunCode(ctx, nil, RunCodeInput{
			Session: "reconcile-summary",
			Code: `
				const { edit } = require("doro/edit");
				await edit("app.txt", { target: "v1", replacement: "temp1\ntemp2\ntemp3" });
				await session.undo("app.txt");
				await edit("app.txt", { target: "v1", replacement: "final" });
				"ok";
			`,
		})
		if err != nil || outRedo.Status != "completed" {
			t.Fatalf("edit+undo+reedit failed: out=%+v err=%v", outRedo, err)
		}
		if outRedo.DiffSummary == nil || outRedo.DiffSummary.TotalFiles != 1 || len(outRedo.DiffSummary.Files) != 1 {
			t.Fatalf("expected 1 file after edit+undo+reedit, got %+v", outRedo.DiffSummary)
		}
		f4 := outRedo.DiffSummary.Files[0]
		if f4.Path != "app.txt" || f4.ChangeType != "modified" || f4.Additions != 1 || f4.Deletions != 1 {
			t.Fatalf("edit+undo+reedit DiffSummary entry = %+v, want modified +1/-1", f4)
		}
	})

	t.Run("batch_session_diff_enforces_out_of_workspace_read_approval", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		parentDir := t.TempDir()
		wsDir := filepath.Join(parentDir, "ws")
		sharedDir := filepath.Join(parentDir, "shared")
		if err := os.MkdirAll(wsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(sharedDir, 0o755); err != nil {
			t.Fatal(err)
		}
		extFile := filepath.Join(sharedDir, "note.txt")
		if err := os.WriteFile(extFile, []byte("SECRET_OLD_LINE\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wsDir, "in.txt"), []byte("in-old\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		var outReadPrompts int
		eng := &approval.Engine{
			Mode: approval.ModeMutating,
			Decider: approval.DeciderFunc(func(_ context.Context, act approval.Action) (approval.Reply, error) {
				if act.Kind == approval.ActionFSRead && act.OutOfWorkspace {
					outReadPrompts++
					return approval.Reply{Decision: approval.DenyOnce, Reason: "denied out-of-workspace read"}, nil
				}
				return approval.Reply{Decision: approval.AllowOnce}, nil
			}),
		}

		caps := hostcap.HostCaps{FS: hostcap.FSReadWrite}
		buildRes, err := hostcap.Build(ctx, caps, hostcap.ApplyOptions{
			WorkDir:        wsDir,
			ConfineWorkDir: false,
			TrustMode:      true,
			Approval:       eng,
		}, nil)
		if err != nil {
			t.Fatalf("hostcap.Build: %v", err)
		}
		defer buildRes.Close()

		srv, err := New(Config{
			TrustMode:        true,
			HostCaps:         caps,
			Modules:          buildRes.Registry,
			BootstrapScripts: buildRes.BootstrapScripts,
			Approval:         eng,
			WorkDirs:         []string{wsDir},
			ConfineWorkDir:   false,
			DisableArchive:   true,
		})
		if err != nil {
			t.Fatalf("mcpserver.New: %v", err)
		}
		defer srv.Close()

		_, out, err := srv.handleRunCode(ctx, nil, RunCodeInput{
			Session: "oows-diff",
			Code: `
				const fsp = require("node:fs/promises");
				await fsp.writeFile("in.txt", "in-new\n", "utf8");
				await fsp.writeFile("../shared/note.txt", "ext-new\n", "utf8");
				let singleDenied = false;
				try { await session.diff("../shared/note.txt"); } catch (e) { singleDenied = true; }
				const batchNoArg = await session.diff();
				const batchNull = await session.diff(null);
				const batchBlank = await session.diff("   ");
				return { singleDenied, batchNoArg, batchNull, batchBlank };
			`,
		})
		if err != nil || out.Status != "completed" {
			t.Fatalf("run_code failed: out=%+v err=%v", out, err)
		}
		if outReadPrompts < 4 {
			t.Fatalf("expected >=4 out-of-workspace read approval prompts (single + 3 batch calls), got %d", outReadPrompts)
		}
		resMap, _ := out.Result.(map[string]any)
		if resMap["singleDenied"] != true {
			t.Fatalf("expected single-file out-of-workspace session.diff to be denied: %+v", resMap)
		}
		for _, key := range []string{"batchNoArg", "batchNull", "batchBlank"} {
			items, _ := resMap[key].([]any)
			if len(items) != 1 {
				t.Fatalf("%s returned %d items (expected only in-workspace in.txt): %#v", key, len(items), items)
			}
			first, _ := items[0].(map[string]any)
			if first["path"] != "in.txt" {
				t.Fatalf("%s returned unexpected entry %#v", key, first)
			}
			if strings.Contains(strings.ToUpper(first["unified"].(string)), "SECRET_OLD_LINE") {
				t.Fatalf("%s leaked out-of-workspace content!", key)
			}
		}
	})
}
