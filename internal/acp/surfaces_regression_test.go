package acp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
)

// TestResolveACPDiffLocationPath_CanonicalAbsPathAfterCD verifies finding #6 (33f3e9f41d7a):
// editing root app.go then cd("sub") (where sub/app.go also exists) must resolve
// ACP diff/location paths using the canonical tracker absPath rather than guessing
// from end-of-turn activeCWD.
func TestResolveACPDiffLocationPath_CanonicalAbsPathAfterCD(t *testing.T) {
	wsDir := t.TempDir()
	subDir := filepath.Join(wsDir, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rootApp := filepath.Join(wsDir, "app.go")
	subApp := filepath.Join(subDir, "app.go")
	if err := os.WriteFile(rootApp, []byte("package root\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(subApp, []byte("package sub\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	guard, err := pathguard.NewPathGuard([]string{wsDir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	scrubber := secrets.NewSecretScrubberFromEnv(nil)

	t.Run("modified_root_file_after_cd_sub", func(t *testing.T) {
		art := turnDiffArtifact{
			diff:    filediff.FileDiff{ID: "diff_1", Path: "app.go", ChangeType: "modified"},
			absPath: rootApp,
		}
		got := resolveACPDiffLocationPath(art, subDir, wsDir, guard, scrubber)
		want, _, _, err := guard.ResolvePathFrom(wsDir, rootApp, false)
		if err != nil {
			t.Fatal(err)
		}
		if filepath.Clean(got) != filepath.Clean(want) {
			t.Fatalf("resolveACPDiffLocationPath = %q, want %q (must not pick sub/app.go)", got, want)
		}
	})

	t.Run("deleted_root_file_after_cd_sub", func(t *testing.T) {
		if err := os.Remove(rootApp); err != nil {
			t.Fatal(err)
		}
		art := turnDiffArtifact{
			diff:    filediff.FileDiff{ID: "diff_2", Path: "app.go", ChangeType: "deleted"},
			absPath: rootApp,
		}
		got := resolveACPDiffLocationPath(art, subDir, wsDir, guard, scrubber)
		want, _, _, err := guard.ResolvePathFrom(wsDir, rootApp, false)
		if err != nil {
			t.Fatal(err)
		}
		if filepath.Clean(got) != filepath.Clean(want) {
			t.Fatalf("deleted root resolveACPDiffLocationPath = %q, want %q", got, want)
		}
	})

	t.Run("confined_blocks_outside_absPath_and_redacts", func(t *testing.T) {
		outsideDir := t.TempDir()
		secretVal := "synth-acp-path-secret-9988"
		secScrub := secrets.NewSecretScrubberFromEnv(nil, secretVal)
		art := turnDiffArtifact{
			diff:    filediff.FileDiff{ID: "diff_3", Path: "safe_" + secretVal + ".txt", ChangeType: "modified"},
			absPath: filepath.Join(outsideDir, "escape.txt"),
		}
		got := resolveACPDiffLocationPath(art, wsDir, wsDir, guard, secScrub)
		if strings.Contains(got, outsideDir) || strings.Contains(got, secretVal) {
			t.Fatalf("confined resolveACPDiffLocationPath leaked outside path or secret: %q", got)
		}
	})
}

// TestExtractACPDiff_NeverTruncatesOrSynthesizesEllipsis verifies finding #7 (e6c7af676c95):
//   - Multi-hunk, mid-file, or truncated unified patches NEVER emit partial excerpts or
//     synthetic "..." into ToolDiffContent; they fall back to plain-text unified patch
//     content with an explicit excerpt/truncation header while preserving ToolCallLocation.Line.
//   - Bounded full before/after texts from Tracker.RedactedTextsByID emit complete
//     ToolDiffContent preserving trailing newlines and unchanged lines.
func TestExtractACPDiff_NeverTruncatesOrSynthesizesEllipsis(t *testing.T) {
	var oldLines, newLines []string
	for i := 1; i <= 100; i++ {
		line := fmt.Sprintf("line-%03d", i)
		oldLines = append(oldLines, line)
		switch i {
		case 50:
			newLines = append(newLines, "line-050-edited")
		case 80:
			newLines = append(newLines, "line-080-edited")
		default:
			newLines = append(newLines, line)
		}
	}
	oldFull := strings.Join(oldLines, "\n") + "\n"
	newFull := strings.Join(newLines, "\n") + "\n"

	res := filediff.ComputeUnifiedDiff("app.go", []byte(oldFull), []byte(newFull), filediff.DiffOptions{})
	fd := filediff.FileDiff{
		ID:         "diff_1",
		Path:       "app.go",
		ChangeType: "modified",
		Additions:  res.Additions,
		Deletions:  res.Deletions,
		Truncated:  res.Truncated,
		Unified:    res.Unified,
	}

	// 1. Multi-hunk unified patch without full texts must NOT synthesize "..." into ToolDiffContent.
	if _, _, _, ok := extractACPDiff(fd); ok {
		t.Fatalf("expected multi-hunk unified patch to return ok=false")
	}
	if line := extractACPFirstChangedLine(fd); line != 47 {
		t.Fatalf("extractACPFirstChangedLine = %d, want 47", line)
	}

	// Emit via real ACP connection loop and inspect ToolCallUpdate content.
	h := startPipeHarness(t, Config{LLMClient: llm.NewMockClient()})
	state := &turnEmitState{}
	ctx := context.Background()
	if _, err := h.clientConn.Initialize(ctx, acpsdk.InitializeRequest{
		ProtocolVersion: acpsdk.ProtocolVersionNumber,
	}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	wsDir := t.TempDir()
	absPath := filepath.Join(wsDir, "app.go")
	if err := os.WriteFile(absPath, []byte(newFull), 0o600); err != nil {
		t.Fatal(err)
	}

	// Case A: hasFullText == false (e.g. file exceeded full-text cap) -> plain-text patch, NO ToolDiffContent.
	err := emitAgentEvent(ctx, h.srv.getConn(), "s1", agent.Event{
		Type: agent.EventToolCallResult,
		ToolResult: &agent.ToolCallResultEvent{
			CallID: "call_fallback",
			Status: "completed",
		},
	}, state, &turnCallArtifacts{
		diffs:  []turnDiffArtifact{{diff: fd, absPath: absPath, hasFullText: false}},
		wsRoot: wsDir,
	})
	if err != nil {
		t.Fatalf("emit fallback: %v", err)
	}

	// Case B: hasFullText == true (supplied by Tracker.RedactedTextsByID) -> complete 100-line ToolDiffContent.
	err = emitAgentEvent(ctx, h.srv.getConn(), "s1", agent.Event{
		Type: agent.EventToolCallResult,
		ToolResult: &agent.ToolCallResultEvent{
			CallID: "call_full",
			Status: "completed",
		},
	}, state, &turnCallArtifacts{
		diffs: []turnDiffArtifact{{
			diff:        fd,
			absPath:     absPath,
			oldText:     oldFull,
			newText:     newFull,
			hasFullText: true,
		}},
		wsRoot: wsDir,
	})
	if err != nil {
		t.Fatalf("emit full: %v", err)
	}

	// Wait deterministically for both asynchronous SessionUpdate JSON-RPC
	// notifications to arrive at the client over the in-process pipe.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var gotFallback, gotFull bool
		for _, n := range h.client.snapshotUpdates() {
			if upd := n.Update.ToolCallUpdate; upd != nil {
				switch upd.ToolCallId {
				case "call_fallback":
					gotFallback = true
				case "call_full":
					gotFull = true
				}
			}
		}
		if gotFallback && gotFull {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	var (
		fallbackHasDiff, fallbackHasPatchText, fallbackHasLoc bool
		fullHasExactDiff                                      bool
	)
	for _, n := range h.client.snapshotUpdates() {
		upd := n.Update.ToolCallUpdate
		if upd == nil {
			continue
		}
		switch upd.ToolCallId {
		case "call_fallback":
			if contents, ok := upd.Content.Value(); ok {
				for _, c := range contents {
					if c.Diff != nil {
						fallbackHasDiff = true
					}
					if c.Content != nil && c.Content.Content.Text != nil {
						txt := c.Content.Content.Text.Text
						if strings.Contains(txt, "[diff excerpt: app.go") && strings.Contains(txt, "line-050-edited") {
							fallbackHasPatchText = true
						}
					}
				}
			}
			if locs, ok := upd.Locations.Value(); ok && len(locs) == 1 && locs[0].Line != nil && *locs[0].Line == 47 {
				fallbackHasLoc = true
			}
		case "call_full":
			if contents, ok := upd.Content.Value(); ok {
				for _, c := range contents {
					if c.Diff != nil {
						if c.Diff.OldText != nil && *c.Diff.OldText == oldFull && c.Diff.NewText == newFull {
							fullHasExactDiff = true
						}
						if strings.Contains(c.Diff.NewText, "\n...\n") {
							t.Fatalf("ToolDiffContent contained synthetic '...' separator")
						}
					}
				}
			}
		}
	}
	if fallbackHasDiff {
		t.Fatalf("call_fallback must NOT emit partial/multi-hunk ToolDiffContent")
	}
	if !fallbackHasPatchText {
		t.Fatalf("call_fallback missing plain-text bounded unified patch excerpt")
	}
	if !fallbackHasLoc {
		t.Fatalf("call_fallback missing 1-based ToolCallLocation.Line")
	}
	if !fullHasExactDiff {
		t.Fatalf("call_full did not emit exact 100-line OldText/NewText with trailing newline in ToolDiffContent")
	}
}

// TestRecordReceiptState_PropagatesUnknownWriteToExternalHostManager verifies
// #284: when an ACP runner records HasUnknownWrite on an externally injected
// host.Manager (without SnapshotMetadataProvider), MarkUnknownReceipt propagates
// HadUnknownReceipts into persisted archives.
func TestRecordReceiptState_PropagatesUnknownWriteToExternalHostManager(t *testing.T) {
	store, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{
		Dir:            t.TempDir(),
		SnapshotPolicy: host.DefaultSnapshotPolicy(),
	})
	if err != nil {
		t.Fatalf("NewFileArchiveStore: %v", err)
	}
	wsDir := t.TempDir()
	mgr, err := host.NewManager(host.Config{
		ArchiveStore:  store,
		DefaultCWD:    wsDir,
		DisableReaper: true,
	})
	if err != nil {
		t.Fatalf("host.NewManager: %v", err)
	}
	defer mgr.Close()

	key := host.SessionKey{Namespace: "acp-ext", Name: "s1"}
	if _, err := mgr.Acquire(context.Background(), key, host.AcquireOptions{CWD: wsDir}); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	runner := &hostSessionRunner{mgr: mgr, key: key}
	runner.recordReceiptState(&receipts.TurnSummary{HasUnknownWrite: true})

	if _, err := mgr.Archive(context.Background(), key, host.ArchiveReasonManual); err != nil {
		t.Fatalf("Archive: %v", err)
	}
	persisted, err := store.Load(context.Background(), key)
	if err != nil || persisted == nil {
		t.Fatalf("store.Load = (%+v, %v)", persisted, err)
	}
	if !persisted.HadUnknownReceipts {
		t.Fatalf("expected persisted.HadUnknownReceipts=true via MarkUnknownReceipt, got false")
	}
}
