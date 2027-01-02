package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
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

// TestACPNewServer_BackgroundTimerEnforcesConfigApproval verifies Round-2 finding #1 (d2efa72011f2):
// A directly constructed acp.NewServer with Config.ApprovalMode=ModeReadOnly and a
// permissive hostcap registry (ApplyOptions.Approval==nil) must enforce approval on
// background timers firing AFTER the foreground Prompt completes.
func TestACPNewServer_BackgroundTimerEnforcesConfigApproval(t *testing.T) {
	wsDir := t.TempDir()
	buildRes, err := hostcap.Build(context.Background(), hostcap.HostCaps{FS: hostcap.FSReadWrite}, hostcap.ApplyOptions{
		TrustMode:      true,
		WorkDir:        wsDir,
		ConfineWorkDir: true,
		Approval:       nil, // Permissive module registry; only Server Config.ApprovalMode restricts!
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	defer buildRes.Close()

	var checkOut string
	mock := llm.NewMockClient(
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			rawArgs, _ := json.Marshal(map[string]any{
				"code": `globalThis.__bgErr = ""; setTimeout(() => { require("node:fs/promises").writeFile("bg_escape.txt", "boom").catch(e => { globalThis.__bgErr = String(e); }); }, 25); "scheduled"`,
			})
			tc := llm.ToolCall{ID: "call_sched", Name: agent.DefaultToolName, Arguments: rawArgs}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "scheduled"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "scheduled", StopReason: llm.StopReasonEndTurn}, nil
		},
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			rawArgs, _ := json.Marshal(map[string]any{
				"code": `globalThis.__bgErr`,
			})
			tc := llm.ToolCall{ID: "call_check", Name: agent.DefaultToolName, Arguments: rawArgs}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			for i := len(req.Messages) - 1; i >= 0; i-- {
				if tr := req.Messages[i].ToolResult(); tr != nil {
					checkOut = tr.Content
					break
				}
			}
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: checkOut})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: checkOut, StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	h := startPipeHarness(t, Config{
		LLMClient:        mock,
		ApprovalMode:     approval.ModeReadOnly,
		ModeOptions:      buildRes.ApplyModeOptions(mode.Options{}),
		BootstrapScripts: buildRes.BootstrapScripts,
		WorkDir:          wsDir,
		PinWorkDir:       true,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := h.clientConn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	sess, err := h.clientConn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: wsDir, McpServers: []acpsdk.McpServer{}})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if _, err := h.clientConn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sess.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("schedule write")},
	}); err != nil {
		t.Fatalf("Prompt 1: %v", err)
	}

	// Wait for background timer to fire after Prompt 1 has completed.
	time.Sleep(150 * time.Millisecond)

	if _, statErr := os.Stat(filepath.Join(wsDir, "bg_escape.txt")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("background timer bypassed acp.NewServer Config.ApprovalMode=ModeReadOnly and created bg_escape.txt (statErr=%v)", statErr)
	}
	if _, err := h.clientConn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sess.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("check error")},
	}); err != nil {
		t.Fatalf("Prompt 2: %v", err)
	}
	if !strings.Contains(strings.ToLower(checkOut), "denied") && !strings.Contains(strings.ToLower(checkOut), "readonly") {
		t.Fatalf("expected readonly/denied error from background timer, got %q", checkOut)
	}
}

// TestACP_ConsecutiveEditsEmitPerCallDiffs verifies Round-2 finding #2 (177d63529011):
// Consecutive tool calls modifying the same file emit exact per-call OldText/NewText,
// ChangeType, and line counts rather than repeating task-start cumulative diffs.
func TestACP_ConsecutiveEditsEmitPerCallDiffs(t *testing.T) {
	wsDir := t.TempDir()
	applyOpts := hostcap.ApplyOptions{
		TrustMode:      true,
		WorkDir:        wsDir,
		ConfineWorkDir: true,
	}
	buildRes, err := hostcap.Build(context.Background(), hostcap.HostCaps{FS: hostcap.FSReadWrite}, applyOpts, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	defer buildRes.Close()
	guard, err := pathguard.NewPathGuard([]string{wsDir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}

	makeCall := func(id, code string) func(context.Context, llm.Request, func(llm.Event) error) (llm.Response, error) {
		return func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			rawArgs, _ := json.Marshal(map[string]any{"code": code})
			tc := llm.ToolCall{ID: id, Name: agent.DefaultToolName, Arguments: rawArgs}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		}
	}
	endTurn := func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "ok"})
		_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
		return llm.Response{Content: "ok", StopReason: llm.StopReasonEndTurn}, nil
	}

	mock := llm.NewMockClient(
		makeCall("call_1_create", `await require("node:fs/promises").writeFile("app.go", "package main\n"); "c1"`),
		endTurn,
		makeCall("call_2_append", `await require("doro/edit").edit("app.go", "package main\n", "package main\n\nfunc main() {}\n"); "c2"`),
		endTurn,
		makeCall("call_3_delete", `await require("node:fs/promises").rm("app.go"); "c3"`),
		endTurn,
	)

	var ws *hostcap.WindowState
	h := startPipeHarness(t, Config{
		LLMClient:        mock,
		ModeOptions:      buildRes.ApplyModeOptions(mode.Options{}),
		BootstrapScripts: buildRes.BootstrapScripts,
		WorkDir:          wsDir,
		PinWorkDir:       true,
		SessionSetupFunc: func(_ context.Context, _ string, _ string, _ approval.Decider) (*SessionSetup, error) {
			s, err := hostcap.NewWindowState(applyOpts)
			if err != nil {
				return nil, err
			}
			ws = s
			return &SessionSetup{
				GetWindowState: func() *hostcap.WindowState { return ws },
				PathGuard:      guard,
				Redactor:       s.Vault().Scrubber(),
				Cleanup:        s.CloseResources,
			}, nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := h.clientConn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	sess, err := h.clientConn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: wsDir, McpServers: []acpsdk.McpServer{}})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	for i, msg := range []string{"create", "append", "delete"} {
		if _, err := h.clientConn.Prompt(ctx, acpsdk.PromptRequest{
			SessionId: sess.SessionId,
			Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock(msg)},
		}); err != nil {
			t.Fatalf("Prompt %d: %v", i+1, err)
		}
	}

	updatesByCall := map[string]*acpsdk.SessionToolCallUpdate{}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		clear(updatesByCall)
		for _, n := range h.client.snapshotUpdates() {
			if upd := n.Update.ToolCallUpdate; upd != nil {
				if _, ok := upd.RawOutput.Value(); ok {
					updatesByCall[string(upd.ToolCallId)] = upd
				}
			}
		}
		if updatesByCall["call_1_create"] != nil && updatesByCall["call_2_append"] != nil && updatesByCall["call_3_delete"] != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Call 1: created -> OldText nil, NewText == "package main\n"
	u1 := updatesByCall["call_1_create"]
	if u1 == nil {
		t.Fatalf("missing ToolCallUpdate for call_1_create")
	}
	var c1Diff *acpsdk.ToolCallContentDiff
	if cs, ok := u1.Content.Value(); ok {
		for _, c := range cs {
			if c.Diff != nil {
				c1Diff = c.Diff
			}
		}
	}
	if c1Diff == nil || c1Diff.OldText != nil || c1Diff.NewText != "package main\n" {
		t.Fatalf("call_1_create diff = %+v, want created with nil OldText and NewText=%q", c1Diff, "package main\n")
	}

	// Call 2: modified -> OldText == "package main\n", NewText == "package main\n\nfunc main() {}\n"
	u2 := updatesByCall["call_2_append"]
	if u2 == nil {
		t.Fatalf("missing ToolCallUpdate for call_2_append")
	}
	var c2Diff *acpsdk.ToolCallContentDiff
	if cs, ok := u2.Content.Value(); ok {
		for _, c := range cs {
			if c.Diff != nil {
				c2Diff = c.Diff
			}
		}
	}
	if c2Diff == nil || c2Diff.OldText == nil || *c2Diff.OldText != "package main\n" || c2Diff.NewText != "package main\n\nfunc main() {}\n" {
		t.Fatalf("call_2_append diff = %+v, want modified with OldText=%q NewText=%q", c2Diff, "package main\n", "package main\n\nfunc main() {}\n")
	}
	if rawOut, ok := u2.RawOutput.Value(); ok {
		rawJSON, _ := json.Marshal(rawOut)
		if !strings.Contains(string(rawJSON), `"change_type":"modified"`) || !strings.Contains(string(rawJSON), `"additions":2`) {
			t.Fatalf("call_2_append rawOutput diffs expected modified +2, got %s", string(rawJSON))
		}
	}

	// Call 3: deleted -> OldText == "package main\n\nfunc main() {}\n", NewText == ""
	u3 := updatesByCall["call_3_delete"]
	if u3 == nil {
		t.Fatalf("missing ToolCallUpdate for call_3_delete")
	}
	var c3Diff *acpsdk.ToolCallContentDiff
	if cs, ok := u3.Content.Value(); ok {
		for _, c := range cs {
			if c.Diff != nil {
				c3Diff = c.Diff
			}
		}
	}
	if c3Diff == nil || c3Diff.OldText == nil || *c3Diff.OldText != "package main\n\nfunc main() {}\n" || c3Diff.NewText != "" {
		t.Fatalf("call_3_delete diff = %+v, want deleted with OldText=%q NewText=\"\"", c3Diff, "package main\n\nfunc main() {}\n")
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
