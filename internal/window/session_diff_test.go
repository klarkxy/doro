package window

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/mode"
)

func TestWindow_SessionDiffWithNodeFSAndDoroEditAndPathGuard(t *testing.T) {
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, "app.go"), []byte("package app\nconst v = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, ".env"), []byte("SECRET=super-secret-value\n"), 0o600); err != nil {
		t.Fatal(err)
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

	win, err := New(Config{
		WorkDir:     wsDir,
		HostCaps:    []string{"fs"},
		ModeOptions: built.ApplyModeOptions(mode.Options{}),
		OnSessionReady: func(ctx context.Context, sess *mode.Session) error {
			return hostcap.BootstrapSession(ctx, sess, built.BootstrapScripts)
		},
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer win.Close()

	var result map[string]any
	_, err = win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code: `
			const fsp = require("node:fs/promises");
			const { edit } = require("doro/edit");
			const { grep } = require("doro/grep");
			await edit("app.go", { target: "const v = 1", replacement: "const v = 2" });
			await fsp.writeFile("extra.txt", "needle\n", "utf8");
			const g = await grep("needle");
			const all = await session.diff();
			const one = await session.diff("app.go");
			let envBlocked = false;
			try { await session.diff(".env"); } catch (_) { envBlocked = true; }
			({
				noGlobalFS: typeof globalThis.fs === "undefined" && typeof globalThis.glob === "undefined",
				grepCount: g.matches.length,
				diffCount: all.length,
				appUnified: one ? one.unified : "",
				appCanUndo: one ? one.can_undo : false,
				envBlocked,
			})
		`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			if m, ok := ev.ToolResult.Result.(map[string]any); ok {
				result = m
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}
	if result == nil {
		t.Fatalf("expected map result from Submit")
	}
	if result["noGlobalFS"] != true {
		t.Fatalf("expected globalThis.fs and globalThis.glob undefined, got %#v", result)
	}
	if result["grepCount"] != int64(1) || result["diffCount"] != int64(2) {
		t.Fatalf("unexpected grep/diff counts: %#v", result)
	}
	if !strings.Contains(result["appUnified"].(string), "+const v = 2") || result["appCanUndo"] != true {
		t.Fatalf("unexpected session.diff('app.go'): %#v", result)
	}
	if result["envBlocked"] != true {
		t.Fatalf("expected session.diff('.env') blocked by PathGuard, got %#v", result)
	}
}

func TestWindow_SessionUndoRedactsReturnedPaths(t *testing.T) {
	wsDir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(wsDir); err == nil {
		wsDir = resolved
	}
	const secret = "WIN_SECRET_TOKEN_456"
	singleName := "single_" + secret + ".txt"
	batchName := "batch_" + secret + ".txt"
	if err := os.WriteFile(filepath.Join(wsDir, singleName), []byte("s1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, batchName), []byte("b1\n"), 0o600); err != nil {
		t.Fatal(err)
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

	mo := built.ApplyModeOptions(mode.Options{
		Redact: func(s string) string {
			return strings.ReplaceAll(s, secret, "[REDACTED]")
		},
	})
	win, err := New(Config{
		WorkDir:        wsDir,
		WorkDirs:       []string{wsDir},
		ConfineWorkDir: true,
		HostCaps:       []string{"fs"},
		PathGuard:      built.WindowState.Guard(),
		WindowState:    built.WindowState,
		ModeOptions:    mo,
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer win.Close()

	var result map[string]any
	_, err = win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code: `
			const fsp = require("node:fs/promises");
			await fsp.writeFile("` + singleName + `", "s2\n", "utf8");
			await fsp.writeFile("` + batchName + `", "b2\n", "utf8");
			const singleUndo = await session.undo("` + singleName + `");
			const batchUndo = await session.undo();
			({
				singlePath: singleUndo.path,
				batchPaths: batchUndo.undone.map(u => u.path),
			});
		`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			if m, ok := ev.ToolResult.Result.(map[string]any); ok {
				result = m
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}
	if result == nil {
		t.Fatal("expected map result from Submit")
	}
	singlePath, _ := result["singlePath"].(string)
	if strings.Contains(singlePath, secret) || !strings.Contains(singlePath, "[REDACTED]") {
		t.Fatalf("single session.undo returned unredacted path: %q", singlePath)
	}
	batchPaths, _ := result["batchPaths"].([]any)
	if len(batchPaths) != 1 {
		t.Fatalf("expected 1 batch undone path, got %#v", batchPaths)
	}
	batchPath, _ := batchPaths[0].(string)
	if strings.Contains(batchPath, secret) || !strings.Contains(batchPath, "[REDACTED]") {
		t.Fatalf("batch session.undo returned unredacted path: %q", batchPath)
	}
}

func TestWindow_SessionDiffAndUndo_CapabilityGatesNilContextAndNilTracker(t *testing.T) {
	var nilCtx context.Context

	// 1. Window without FS capability denies both session.diff and session.undo.
	noFSWin, err := New(Config{})
	if err != nil {
		t.Fatalf("window.New(noFS): %v", err)
	}
	defer noFSWin.Close()
	if _, err := noFSWin.sessionDiffJS(nilCtx, nil); !errors.Is(err, ErrSaveNotPermitted) {
		t.Fatalf("no-FS sessionDiffJS(nil, nil) err = %v, want ErrSaveNotPermitted", err)
	}
	if _, err := noFSWin.sessionUndoJS(nilCtx, nil); !errors.Is(err, ErrSaveNotPermitted) {
		t.Fatalf("no-FS sessionUndoJS(nil, nil) err = %v, want ErrSaveNotPermitted", err)
	}

	// 2. Read-only FS window allows session.diff (including nil ctx) and denies session.undo.
	roWin, err := New(Config{
		HostCaps: []string{"fs:read"},
	})
	if err != nil {
		t.Fatalf("window.New(ro): %v", err)
	}
	defer roWin.Close()
	if res, err := roWin.sessionDiffJS(nilCtx, nil); err != nil {
		t.Fatalf("ro sessionDiffJS(nil, nil) failed: %v", err)
	} else if list, ok := res.([]any); !ok || len(list) != 0 {
		t.Fatalf("ro sessionDiffJS(nil, nil) = %#v, want empty []any", res)
	}
	if _, err := roWin.sessionUndoJS(nilCtx, nil); !errors.Is(err, ErrSaveNotPermitted) {
		t.Fatalf("ro sessionUndoJS(nil, nil) err = %v, want ErrSaveNotPermitted", err)
	}

	// 3. FS write-capable window with nil tracker preserves explicit ErrUndoNotTracked contract.
	rwNoTrackerWin, err := New(Config{
		HostCaps: []string{"fs"},
	})
	if err != nil {
		t.Fatalf("window.New(rwNoTracker): %v", err)
	}
	defer rwNoTrackerWin.Close()
	if _, err := rwNoTrackerWin.sessionUndoJS(nilCtx, nil); !errors.Is(err, filediff.ErrUndoNotTracked) {
		t.Fatalf("nil-tracker batch sessionUndoJS(nil, nil) err = %v, want ErrUndoNotTracked", err)
	}
	if _, err := rwNoTrackerWin.sessionUndoJS(context.Background(), []any{"app.go"}); !errors.Is(err, filediff.ErrUndoNotTracked) {
		t.Fatalf("nil-tracker single sessionUndoJS(ctx, ['app.go']) err = %v, want ErrUndoNotTracked", err)
	}
}
