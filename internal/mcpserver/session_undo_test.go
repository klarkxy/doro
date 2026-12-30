package mcpserver

import (
	"context"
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
			<-srvErr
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
		if _, err := os.Stat(filepath.Join(wsDir, "created.txt")); !os.IsNotExist(err) {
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
			<-srvErr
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
			<-srvErr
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
}
