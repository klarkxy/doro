package window

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/console"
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
