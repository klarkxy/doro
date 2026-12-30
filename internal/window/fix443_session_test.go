package window

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/mode"
)

func TestFix443_BatchSessionDiffEnforcesOutOfWorkspaceReadApproval(t *testing.T) {
	parentDir := t.TempDir()
	wsDir := filepath.Join(parentDir, "ws")
	sharedDir := filepath.Join(parentDir, "shared")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sharedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "in.txt"), []byte("inside-old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sharedDir, "note.txt"), []byte("OUTSIDE_SECRET_OLD\n"), 0o600); err != nil {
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

	built, err := hostcap.Build(context.Background(), hostcap.HostCaps{FS: hostcap.FSReadWrite}, hostcap.ApplyOptions{
		WorkDirs:       []string{wsDir},
		ConfineWorkDir: false,
		TrustMode:      true,
		Approval:       eng,
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	defer built.Close()

	win, err := New(Config{
		WorkDir:        wsDir,
		WorkDirs:       []string{wsDir},
		ConfineWorkDir: false,
		HostCaps:       []string{"fs"},
		PathGuard:      built.WindowState.Guard(),
		WindowState:    built.WindowState,
		Approval:       eng,
		ModeOptions:    built.ApplyModeOptions(mode.Options{}),
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer win.Close()

	var resultVal any
	_, err = win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code: `
			const fsp = require("node:fs/promises");
			await fsp.writeFile("in.txt", "inside-new\n", "utf8");
			await fsp.writeFile("../shared/note.txt", "outside-new\n", "utf8");
			let singleDenied = false;
			try { await session.diff("../shared/note.txt"); } catch (e) { singleDenied = true; }
			const bNoArg = await session.diff();
			const bNull = await session.diff(null);
			const bBlank = await session.diff("   ");
			({
				singleDenied,
				noArgPaths: bNoArg.map(d => d.path),
				nullPaths: bNull.map(d => d.path),
				blankPaths: bBlank.map(d => d.path),
				anySecret: JSON.stringify([bNoArg, bNull, bBlank]).includes("OUTSIDE_SECRET_OLD"),
			});
		`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			resultVal = ev.ToolResult.Result
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Submit failed: err=%v", err)
	}
	if outReadPrompts < 4 {
		t.Fatalf("expected >=4 out-of-workspace read approval prompts, got %d", outReadPrompts)
	}
	m, _ := resultVal.(map[string]any)
	if m["singleDenied"] != true || m["anySecret"] != false {
		t.Fatalf("batch session.diff leaked out-of-workspace diff: %#v", m)
	}
	for _, k := range []string{"noArgPaths", "nullPaths", "blankPaths"} {
		paths, _ := m[k].([]any)
		if len(paths) != 1 || paths[0] != "in.txt" {
			t.Fatalf("%s = %#v, want [in.txt] only", k, paths)
		}
	}
}

func TestFix443_InspectionSurfacesSessionDiffUndoAndLiveDiscoverySnapshot(t *testing.T) {
	wsDir := t.TempDir()

	// 1. FSReadWrite window: Inspection exposes both session.diff and session.undo,
	// and DiscoverySnapshot reflects mounted modules + live dynamic additions.
	rwBuilt, err := hostcap.Build(context.Background(), hostcap.HostCaps{FS: hostcap.FSReadWrite}, hostcap.ApplyOptions{
		WorkDirs:       []string{wsDir},
		ConfineWorkDir: true,
		TrustMode:      true,
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build(rw): %v", err)
	}
	defer rwBuilt.Close()

	rwWin, err := New(Config{
		WorkDir:        wsDir,
		WorkDirs:       []string{wsDir},
		ConfineWorkDir: true,
		HostCaps:       []string{"fs"},
		PathGuard:      rwBuilt.WindowState.Guard(),
		WindowState:    rwBuilt.WindowState,
		ModeOptions:    rwBuilt.ApplyModeOptions(mode.Options{}),
	})
	if err != nil {
		t.Fatalf("window.New(rw): %v", err)
	}
	defer rwWin.Close()

	infoRW, err := rwWin.Inspect(context.Background())
	if err != nil {
		t.Fatalf("Inspect(rw): %v", err)
	}
	var rwSessionNames []string
	for _, item := range infoRW.Members["session"] {
		rwSessionNames = append(rwSessionNames, item.Name)
	}
	if !slices.Contains(rwSessionNames, "diff") || !slices.Contains(rwSessionNames, "undo") {
		t.Fatalf("FSReadWrite Inspection session members = %v, want diff and undo", rwSessionNames)
	}

	// Dynamic mount change reflected immediately in DiscoverySnapshot().
	snapBefore := rwWin.DiscoverySnapshot()
	if snapBefore == nil {
		t.Fatal("DiscoverySnapshot() returned nil")
	}
	var labelsBefore []string
	for _, c := range snapBefore.CompletionCandidates() {
		labelsBefore = append(labelsBefore, c.Label)
	}
	if !slices.Contains(labelsBefore, "node:fs/promises") || !slices.Contains(labelsBefore, "doro/edit") {
		t.Fatalf("DiscoverySnapshot missing expected FS candidates: %v", labelsBefore)
	}
	if err := rwBuilt.Static.RegisterModule(mode.NativeModule{
		Name: "mcp/dynamic_test",
		Discover: func() []mode.Operation {
			return []mode.Operation{{Source: "mcp", Name: "ping", Summary: "Ping"}}
		},
	}); err != nil {
		t.Fatal(err)
	}
	snapAfter := rwWin.DiscoverySnapshot()
	foundDynamic := false
	for _, c := range snapAfter.CompletionCandidates() {
		if c.Label == "mcp/dynamic_test" {
			foundDynamic = true
			break
		}
	}
	if !foundDynamic {
		t.Fatalf("DiscoverySnapshot did not reflect dynamically registered module mcp/dynamic_test")
	}

	// 2. FSRead window: Inspection exposes session.diff and strictly omits session.undo.
	roBuilt, err := hostcap.Build(context.Background(), hostcap.ReadOnly(), hostcap.ApplyOptions{
		WorkDirs:       []string{wsDir},
		ConfineWorkDir: true,
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build(ro): %v", err)
	}
	defer roBuilt.Close()

	roWin, err := New(Config{
		WorkDir:        wsDir,
		WorkDirs:       []string{wsDir},
		ConfineWorkDir: true,
		HostCaps:       []string{"fs:read"},
		PathGuard:      roBuilt.WindowState.Guard(),
		WindowState:    roBuilt.WindowState,
		ModeOptions:    roBuilt.ApplyModeOptions(mode.Options{}),
	})
	if err != nil {
		t.Fatalf("window.New(ro): %v", err)
	}
	defer roWin.Close()

	infoRO, err := roWin.Inspect(context.Background())
	if err != nil {
		t.Fatalf("Inspect(ro): %v", err)
	}
	var roSessionNames []string
	for _, item := range infoRO.Members["session"] {
		roSessionNames = append(roSessionNames, item.Name)
	}
	if !slices.Contains(roSessionNames, "diff") {
		t.Fatalf("FSRead Inspection session members = %v, want diff", roSessionNames)
	}
	if slices.Contains(roSessionNames, "undo") {
		t.Fatalf("FSRead Inspection leaked session.undo: %v", roSessionNames)
	}

	// 3. No-FS window: Inspection omits both session.diff and session.undo.
	noneWin, err := New(Config{})
	if err != nil {
		t.Fatalf("window.New(none): %v", err)
	}
	defer noneWin.Close()
	infoNone, err := noneWin.Inspect(context.Background())
	if err != nil {
		t.Fatalf("Inspect(none): %v", err)
	}
	for _, item := range infoNone.Members["session"] {
		if item.Name == "diff" || item.Name == "undo" {
			t.Fatalf("no-FS Inspection leaked session.%s: %#v", item.Name, infoNone.Members["session"])
		}
	}
	// Verify diff help description is non-empty.
	if sum, _ := windowSessionHelp("diff"); !strings.Contains(sum, "session.diff") {
		t.Fatalf("unexpected windowSessionHelp(diff) summary: %q", sum)
	}
}

func TestFix443P2_SessionDiffEmitsApprovalEvents(t *testing.T) {
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, "app.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	eng := &approval.Engine{
		Mode: approval.ModeAll,
		Decider: approval.DeciderFunc(func(_ context.Context, _ approval.Action) (approval.Reply, error) {
			return approval.Reply{Decision: approval.AllowOnce}, nil
		}),
	}

	built, err := hostcap.Build(context.Background(), hostcap.HostCaps{FS: hostcap.FSReadWrite}, hostcap.ApplyOptions{
		WorkDirs:       []string{wsDir},
		ConfineWorkDir: true,
		TrustMode:      true,
		Approval:       eng,
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	defer built.Close()

	win, err := New(Config{
		WorkDir:        wsDir,
		WorkDirs:       []string{wsDir},
		ConfineWorkDir: true,
		HostCaps:       []string{"fs"},
		PathGuard:      built.WindowState.Guard(),
		WindowState:    built.WindowState,
		Approval:       eng,
		ModeOptions:    built.ApplyModeOptions(mode.Options{}),
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer win.Close()

	var diffReqCount, diffReplyCount int
	_, err = win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code: `
			const fsp = require("node:fs/promises");
			await fsp.writeFile("app.txt", "v2\n", "utf8");
			await session.diff("app.txt");
			await session.diff();
			"ok";
		`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventActionApprovalRequest && ev.ActionApprovalRequest != nil && ev.ActionApprovalRequest.Action.Detail == "session.diff" {
			diffReqCount++
		}
		if ev.Type == console.EventActionApprovalReply && ev.ActionApprovalReply != nil && diffReqCount > diffReplyCount {
			diffReplyCount++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}
	if diffReqCount < 2 || diffReplyCount < 2 {
		t.Fatalf("expected >=2 session.diff approval request & reply events, got req=%d reply=%d", diffReqCount, diffReplyCount)
	}
}
