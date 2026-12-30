package mcpserver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/npmpkg"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/mode"
)

// Regression tests for PR #443 Round-2 P2 warnings in internal/mcpserver:
// - 1a8a6eb2aa18: ModuleFactory + direct Config.NPMBridge overlays npm onto per-VM registries
// - 7e621085bd53: mcpDiscoveryNPMRegistry & mcpNPMOverlayRegistry preserve HostCapBoundary()
// - 86a621fa8d59: mcpNPMSourceLoader & mcpNPMOverlayRegistry do not mix local-owned root packages with npm
// - a5a49e4fde6f: global session.undo facade forwards expectedID argument
// - c2573bfd3d18: zero-stat real mutations are not misclassified as undone/replaced in buildDiffSummary
func TestMargo443R2P2_MCPServerWarnings(t *testing.T) {
	// 1. 7e621085bd53: BoundaryMetadata preserved through mcpDiscoveryNPMRegistry and mcpNPMOverlayRegistry.
	t.Run("7e621085bd53_npm_wrappers_preserve_hostcap_boundary", func(t *testing.T) {
		ws := t.TempDir()
		built, err := hostcap.Build(context.Background(), hostcap.ReadOnly(), hostcap.ApplyOptions{
			WorkDir:        ws,
			ConfineWorkDir: true,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer built.Close()

		bridge := newTestEmptyNPMBridge(t)
		discReg := &mcpDiscoveryNPMRegistry{base: built.Registry}
		card1 := BuildMCPCapabilityCard(discReg, MCPDiscoveryOptions{})
		if strings.Contains(card1, "FS unconfined") || !strings.Contains(card1, "FS confined to workspace") {
			t.Fatalf("mcpDiscoveryNPMRegistry lost confined workspace boundary:\n%s", card1)
		}

		ovReg := &mcpNPMOverlayRegistry{base: built.Registry, bridge: bridge, mod: npmpkg.BuildNPMModule(bridge)}
		card2 := BuildMCPCapabilityCard(ovReg, MCPDiscoveryOptions{})
		if strings.Contains(card2, "FS unconfined") || !strings.Contains(card2, "FS confined to workspace") {
			t.Fatalf("mcpNPMOverlayRegistry lost confined workspace boundary:\n%s", card2)
		}
	})

	// 2. 1a8a6eb2aa18: ModuleFactory + direct NPMBridge mounts require("npm") in VMs.
	t.Run("1a8a6eb2aa18_module_factory_with_direct_npm_bridge", func(t *testing.T) {
		bridge := newTestEmptyNPMBridge(t)
		srv, err := New(Config{
			TrustMode:      true,
			DisableArchive: true,
			NPMBridge:      bridge,
			ModuleFactory: func(ctx context.Context, spec host.VMSpec) (mode.ModuleRegistry, func() error, error) {
				return mode.NewStaticRegistry(nil), nil, nil
			},
		})
		if err != nil {
			t.Fatalf("New(ModuleFactory+NPMBridge): %v", err)
		}
		defer srv.Close()

		_, res, err := srv.handleRunCode(context.Background(), nil, RunCodeInput{
			Code: `typeof require("npm").install`,
		})
		if err != nil {
			t.Fatalf("handleRunCode: %v", err)
		}
		if res.Result != "function" {
			t.Fatalf("require(\"npm\").install = %#v, want \"function\"", res.Result)
		}
	})

	// 3. 86a621fa8d59: mcpNPMSourceLoader does not fall back to npm when local owns the root package.
	t.Run("86a621fa8d59_mcp_loader_local_owns_root_package", func(t *testing.T) {
		bridge := newTestEmptyNPMBridge(t)
		local := &testMapSourceLoader{files: map[string]string{
			"/node_modules/foo/package.json": `{"name":"foo","version":"1.0.0"}`,
		}}
		loader := &mcpNPMSourceLoader{local: local, bridge: bridge}
		if _, err := loader.Load("/node_modules/foo/missing.js"); !errors.Is(err, mode.ErrModuleNotFound) {
			t.Fatalf("expected ErrModuleNotFound, got %v", err)
		}
		if !mcpLocalOwnsRootPackage(local.Load, nil, "/node_modules/foo/node_modules/bar/index.js") {
			t.Fatalf("expected nested path under local-owned foo to be owned by local")
		}
	})

	// 4. a5a49e4fde6f: global session.undo(path, wrongID) fails with conflict rather than dropping wrongID.
	t.Run("a5a49e4fde6f_global_session_undo_forwards_expected_id", func(t *testing.T) {
		ws := t.TempDir()
		target := filepath.Join(ws, "note.txt")
		if err := os.WriteFile(target, []byte("original\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		built, err := hostcap.Build(context.Background(), hostcap.FullLocal(), hostcap.ApplyOptions{
			WorkDir:        ws,
			ConfineWorkDir: true,
			TrustMode:      true,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer built.Close()

		srv, err := New(Config{
			TrustMode:        true,
			HostCaps:         hostcap.FullLocal(),
			Modules:          built.Registry,
			BootstrapScripts: built.BootstrapScripts,
			WorkDirs:         []string{ws},
			ConfineWorkDir:   true,
			DisableArchive:   true,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer srv.Close()

		_, out, err := srv.handleRunCode(context.Background(), nil, RunCodeInput{
			Session: "undo-id-test",
			Code: `
				const fsp = await import("node:fs/promises");
				await fsp.writeFile("note.txt", "changed\n");
				let errMsg = "";
				try {
					await session.undo("note.txt", "wrong-diff-id");
				} catch (e) {
					errMsg = String(e && e.message || e);
				}
				return { errMsg, content: await fsp.readFile("note.txt", "utf8") };
			`,
		})
		if err != nil {
			t.Fatalf("handleRunCode: %v", err)
		}
		m, ok := out.Result.(map[string]any)
		if !ok {
			t.Fatalf("unexpected result: %#v", out.Result)
		}
		if m["errMsg"] == "" {
			t.Fatalf("expected session.undo(path, wrongID) to reject with conflict error, got empty errMsg")
		}
		if m["content"] != "changed\n" {
			t.Fatalf("expected file content to remain changed after wrong expectedID, got %q", m["content"])
		}
	})

	// 5. c2573bfd3d18: zero-stat real mutation is NOT treated as undone or overwritten by another DiffID.
	t.Run("c2573bfd3d18_zero_stat_real_mutation_not_treated_as_undone", func(t *testing.T) {
		sum := receipts.TurnSummary{
			Total: 2,
			Items: []receipts.Receipt{
				{
					Kind:     receipts.KindFSRemove,
					Status:   receipts.StatusCompleted,
					Mutating: true,
					Target:   "data.txt",
					Diff:     &receipts.DiffStat{ChangeType: "deleted", Additions: 0, Deletions: 0, DiffID: "d1"},
				},
				{
					Kind:     receipts.KindFSWrite,
					Status:   receipts.StatusCompleted,
					Mutating: true,
					Target:   "data.txt",
					Diff:     &receipts.DiffStat{ChangeType: "modified", Additions: 3, Deletions: 1, DiffID: "d2"},
				},
			},
		}
		ds := buildDiffSummary(sum, false, 4096, nil)
		if ds == nil || ds.TotalFiles != 2 || len(ds.Files) != 2 {
			t.Fatalf("expected 2 distinct DiffID entries (d1 + d2), got %+v", ds)
		}
		// Contrast: explicit undo receipt ("restored") IS replaced cleanly on subsequent rewrite.
		sumUndo := receipts.TurnSummary{
			Total: 3,
			Items: []receipts.Receipt{
				{
					Kind:     receipts.KindFSWrite,
					Status:   receipts.StatusCompleted,
					Mutating: true,
					Target:   "a.txt",
					Diff:     &receipts.DiffStat{ChangeType: "modified", Additions: 2, Deletions: 0, DiffID: "u1"},
				},
				{
					Kind:     receipts.KindFSWrite,
					Status:   receipts.StatusCompleted,
					Mutating: true,
					Target:   "a.txt",
					Diff:     &receipts.DiffStat{ChangeType: "restored", Additions: 0, Deletions: 0, DiffID: "u1"},
				},
				{
					Kind:     receipts.KindFSWrite,
					Status:   receipts.StatusCompleted,
					Mutating: true,
					Target:   "a.txt",
					Diff:     &receipts.DiffStat{ChangeType: "modified", Additions: 5, Deletions: 0, DiffID: "u2"},
				},
			},
		}
		dsUndo := buildDiffSummary(sumUndo, false, 4096, nil)
		if dsUndo == nil || dsUndo.TotalFiles != 1 || dsUndo.Files[0].DiffID != "u2" || dsUndo.Files[0].Additions != 5 {
			t.Fatalf("expected undo+rewrite to coalesce to 1 entry (u2, +5), got %+v", dsUndo)
		}
	})
}

type testMapSourceLoader struct {
	files map[string]string
}

func (l *testMapSourceLoader) Load(p string) ([]byte, error) {
	if v, ok := l.files[p]; ok {
		return []byte(v), nil
	}
	return nil, mode.ErrModuleNotFound
}
