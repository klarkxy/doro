package acp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/projectctx"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

func TestExtractACPDiffAndLocations_CreatedModifiedDeletedAndBinary(t *testing.T) {
	t.Run("created", func(t *testing.T) {
		res := filediff.ComputeUnifiedDiff("pkg/new.go", nil, []byte("package pkg\n\nfunc Hello() {}\n"), filediff.DiffOptions{})
		oldText, newText, line, ok := extractACPDiff(filediff.FileDiff{
			Path:       "pkg/new.go",
			ChangeType: "created",
			Unified:    res.Unified,
		})
		if !ok || line != 1 {
			t.Fatalf("ok=%v line=%d, want ok=true line=1 (unified:\n%s)", ok, line, res.Unified)
		}
		if oldText != "" || !strings.Contains(newText, "func Hello()") {
			t.Fatalf("unexpected created diff texts: old=%q new=%q", oldText, newText)
		}
	})

	t.Run("modified_mid_file_rejects_partial_hunk", func(t *testing.T) {
		orig := "l1\nl2\nl3\nl4\nl5\nold6\nl7\n"
		next := "l1\nl2\nl3\nl4\nl5\nnew6\nl7\n"
		res := filediff.ComputeUnifiedDiff("a.txt", []byte(orig), []byte(next), filediff.DiffOptions{})
		fd := filediff.FileDiff{
			Path:       "a.txt",
			ChangeType: "modified",
			Additions:  res.Additions,
			Deletions:  res.Deletions,
			Unified:    res.Unified,
		}
		_, _, _, ok := extractACPDiff(fd)
		if ok {
			t.Fatalf("expected mid-file unified hunk omitting leading lines to reject ToolDiffContent reconstruction (unified:\n%s)", res.Unified)
		}
		if line := extractACPFirstChangedLine(fd); line < 1 {
			t.Fatalf("extractACPFirstChangedLine = %d, want >= 1", line)
		}
	})

	t.Run("modified_whole_small_file_from_line_1", func(t *testing.T) {
		orig := "l1\nold2\nl3\n"
		next := "l1\nnew2\nl3\n"
		res := filediff.ComputeUnifiedDiff("a.txt", []byte(orig), []byte(next), filediff.DiffOptions{})
		oldText, newText, line, ok := extractACPDiff(filediff.FileDiff{
			Path:       "a.txt",
			ChangeType: "modified",
			Unified:    res.Unified,
		})
		if !ok || line != 1 {
			t.Fatalf("ok=%v line=%d, want ok=true line=1 (unified:\n%s)", ok, line, res.Unified)
		}
		if !strings.Contains(oldText, "old2") || !strings.Contains(newText, "new2") {
			t.Fatalf("unexpected modified texts: old=%q new=%q", oldText, newText)
		}
	})

	t.Run("deleted", func(t *testing.T) {
		res := filediff.ComputeUnifiedDiff("old.txt", []byte("bye\n"), nil, filediff.DiffOptions{})
		oldText, newText, line, ok := extractACPDiff(filediff.FileDiff{
			Path:       "old.txt",
			ChangeType: "deleted",
			Unified:    res.Unified,
		})
		if !ok || line != 1 || oldText != "bye" || newText != "" {
			t.Fatalf("unexpected deleted diff: ok=%v line=%d old=%q new=%q", ok, line, oldText, newText)
		}
	})

	t.Run("binary_skipped", func(t *testing.T) {
		_, _, _, ok := extractACPDiff(filediff.FileDiff{
			Path:       "img.bin",
			ChangeType: "modified",
			Binary:     true,
			Unified:    "Binary files a/img.bin and b/img.bin differ",
		})
		if ok {
			t.Fatalf("expected binary FileDiff to skip ToolDiffContent")
		}
	})
}

func TestACPWave3_DispatchApprovalNonBypassableAndDiffLocationEmission(t *testing.T) {
	wsDir := t.TempDir()
	existingFile := filepath.Join(wsDir, "app.go")
	if err := os.WriteFile(existingFile, []byte("package app\nconst V = 1\n"), 0o600); err != nil {
		t.Fatalf("write app.go: %v", err)
	}

	const devSecretVal = "doro-synth-dev-secret-acp-4411"
	const devSecretName = "MY_SERVICE_TOKEN"

	caps := hostcap.FullLocal()
	applyOpts := hostcap.ApplyOptions{
		WorkDir:            wsDir,
		ConfineWorkDir:     true,
		TrustMode:          true,
		InitialEnv:         []string{devSecretName + "=" + devSecretVal},
		ExtraSecretEnvVars: []string{devSecretName},
	}
	buildRes, err := hostcap.Build(context.Background(), caps, applyOpts, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	t.Cleanup(func() { _ = buildRes.Close() })

	var ws *hostcap.WindowState
	guard, err := pathguard.NewPathGuard([]string{wsDir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}

	// Counting probe proves outer run_code allow NEVER bypasses dispatch-time approval!
	var probeInvocations atomic.Int32
	if err := buildRes.Static.RegisterNative("probe", map[string]any{
		"mutate": mode.NewFunc("probe.mutate", func(ctx context.Context, _ []any) (any, error) {
			rh := receipts.FromContext(ctx).Attempt(receipts.KindMCPCall, true, "probe.mutate")
			if eng := approval.FromContext(ctx); eng != nil {
				if err := eng.Check(ctx, approval.Action{
					Kind:           approval.ActionMCPCall,
					Mutating:       true,
					Target:         "probe.mutate",
					Detail:         "downstream counting probe",
					SecretEnvNames: []string{devSecretName},
				}, rh); err != nil {
					return nil, err
				}
			}
			rh.MarkStarted(nil)
			n := probeInvocations.Add(1)
			rh.MarkCompleted(nil, nil)
			return n, nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNative probe: %v", err)
	}

	mock := llm.NewMockClient(
		// Turn 1: outer run_code is allowed, but inside it:
		//  - fs.read("app.go") auto-allows (safe local read under ModeMutating)
		//  - fs.write("denied.txt", "nope") is REJECTED at dispatch time -> 0 writes!
		//  - probe.mutate() is REJECTED at dispatch time -> 0 invocations!
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			code := `
				const fsp = require("node:fs/promises");
				const content = await fsp.readFile("app.go", "utf8");
				let writeErr = "", probeErr = "";
				try { await fsp.writeFile("denied.txt", "should-not-exist"); } catch (e) { writeErr = e.message; }
				try { await require("probe").mutate(); } catch (e) { probeErr = e.message; }
				({ okRead: content.includes("const V = 1"), writeErr, probeErr })
			`
			rawArgs, _ := json.Marshal(map[string]any{"code": code})
			tc := llm.ToolCall{ID: "call_deny", Name: agent.DefaultToolName, Arguments: rawArgs}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			text := lastToolResultContent(req)
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: text})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: text, StopReason: llm.StopReasonEndTurn}, nil
		},
		// Turn 2: doro/edit("app.go", ...) is ALLOWED -> emits ToolDiffContent + ToolCallLocation + receipts!
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			code := `await require("doro/edit").edit("app.go", "const V = 1", "const V = 2")`
			rawArgs, _ := json.Marshal(map[string]any{"code": code})
			tc := llm.ToolCall{ID: "call_edit", Name: agent.DefaultToolName, Arguments: rawArgs}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "edited"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "edited", StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	h := startPipeHarness(t, Config{
		LLMClient:        mock,
		Confirm:          true, // Outer run_code approval + dispatch-time ModeMutating!
		ModeOptions:      buildRes.ApplyModeOptions(mode.Options{}),
		BootstrapScripts: buildRes.BootstrapScripts,
		WorkDir:          wsDir,
		PinWorkDir:       true,
		SessionSetupFunc: func(_ context.Context, _ string, _ string, actionDecider approval.Decider) (*SessionSetup, error) {
			s, err := hostcap.NewWindowState(applyOpts)
			if err != nil {
				return nil, err
			}
			ws = s
			sc := s.Vault().Scrubber()
			return &SessionSetup{
				GetWindowState: func() *hostcap.WindowState { return ws },
				PathGuard:      guard,
				Redactor:       sc,
				Approval: &approval.Engine{
					Mode:     approval.ModeMutating,
					Decider:  actionDecider,
					Redactor: sc,
				},
				Cleanup: s.CloseResources,
			}, nil
		},
	})

	var sawActionKinds []string
	var permMu sync.Mutex
	h.client.onPermission = func(_ context.Context, req acpsdk.RequestPermissionRequest) (acpsdk.RequestPermissionResponse, error) {
		for _, opt := range req.Options {
			if opt.Kind != acpsdk.PermissionOptionKindAllowOnce && opt.Kind != acpsdk.PermissionOptionKindRejectOnce {
				t.Errorf("unexpected persistent option kind %q", opt.Kind)
			}
		}
		rawBytes, _ := json.Marshal(req.ToolCall.RawInput)
		rawStr := string(rawBytes)
		if strings.Contains(rawStr, devSecretVal) {
			t.Errorf("permission prompt leaked raw secret value: %s", rawStr)
		}

		// Parse dispatch-time action kind if present; outer run_code has {"code": ...}.
		var payload map[string]any
		_ = json.Unmarshal(rawBytes, &payload)
		kind, _ := payload["kind"].(string)
		permMu.Lock()
		sawActionKinds = append(sawActionKinds, kind)
		permMu.Unlock()

		// Approve outer run_code (kind=="") and fs.edit; REJECT fs.write and mcp.call!
		optID := permOptionAllowOnce
		if kind == string(approval.ActionFSWrite) || kind == string(approval.ActionMCPCall) {
			optID = permOptionRejectOnce
		}
		if kind == string(approval.ActionMCPCall) && !strings.Contains(rawStr, devSecretName) {
			t.Errorf("expected secret_env_names to contain %q, got %s", devSecretName, rawStr)
		}
		return acpsdk.RequestPermissionResponse{
			Outcome: acpsdk.RequestPermissionOutcome{
				Selected: &acpsdk.RequestPermissionOutcomeSelected{OptionId: optID},
			},
		}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if _, err := h.clientConn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	sess, err := h.clientConn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: wsDir, McpServers: []acpsdk.McpServer{}})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	// Turn 1: outer run_code approved, but fs.write & probe.mutate denied at dispatch time.
	r1, err := h.clientConn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sess.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("read and attempt blocked writes")},
	})
	if err != nil || r1.StopReason != acpsdk.StopReasonEndTurn {
		t.Fatalf("Turn 1: resp=%+v err=%v", r1, err)
	}
	if _, statErr := os.Stat(filepath.Join(wsDir, "denied.txt")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("denied fs.write created file on disk: statErr=%v", statErr)
	}
	if probeInvocations.Load() != 0 {
		t.Fatalf("denied probe executed %d times, want 0", probeInvocations.Load())
	}

	// Turn 2: fs.edit approved -> emits ACP ToolDiffContent + ToolCallLocation + receipts!
	r2, err := h.clientConn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sess.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("edit app.go")},
	})
	if err != nil || r2.StopReason != acpsdk.StopReasonEndTurn {
		t.Fatalf("Turn 2: resp=%+v err=%v", r2, err)
	}

	// Verify dispatch-time permission prompts fired even after outer run_code allow.
	permMu.Lock()
	kindsSnapshot := append([]string(nil), sawActionKinds...)
	permMu.Unlock()
	joinedKinds := strings.Join(kindsSnapshot, ",")
	for _, want := range []string{string(approval.ActionFSWrite), string(approval.ActionMCPCall), string(approval.ActionFSEdit)} {
		if !strings.Contains(joinedKinds, want) {
			t.Fatalf("expected dispatch-time approval for %q, saw kinds: %v", want, kindsSnapshot)
		}
	}

	// Inspect ToolCallUpdate for call_edit: must include Diff + Location + receipts!
	var sawDiff, sawLocation, sawReceipts bool
	for _, n := range h.client.snapshotUpdates() {
		upd := n.Update.ToolCallUpdate
		if upd == nil || upd.ToolCallId != "call_edit" {
			continue
		}
		if contents, ok := upd.Content.Value(); ok {
			for _, c := range contents {
				if c.Diff != nil {
					if strings.HasSuffix(filepath.ToSlash(c.Diff.Path), "/app.go") &&
						c.Diff.OldText != nil && strings.Contains(*c.Diff.OldText, "const V = 1") &&
						strings.Contains(c.Diff.NewText, "const V = 2") {
						sawDiff = true
					}
				}
			}
		}
		if locs, ok := upd.Locations.Value(); ok {
			for _, loc := range locs {
				if strings.HasSuffix(filepath.ToSlash(loc.Path), "/app.go") && loc.Line != nil && *loc.Line >= 1 {
					sawLocation = true
				}
			}
		}
		if rawOut, ok := upd.RawOutput.Value(); ok {
			rawBytes, _ := json.Marshal(rawOut)
			if strings.Contains(string(rawBytes), `"receipts"`) && strings.Contains(string(rawBytes), `"fs.edit"`) {
				sawReceipts = true
			}
		}
	}
	if !sawDiff {
		t.Fatalf("ToolCallUpdate for call_edit missing ToolDiffContent")
	}
	if !sawLocation {
		t.Fatalf("ToolCallUpdate for call_edit missing ToolCallLocation with 1-based line")
	}
	if !sawReceipts {
		t.Fatalf("ToolCallUpdate for call_edit missing structured receipts in rawOutput")
	}

	// Also verify no-channel acpActionDecider fails closed with approval.ErrNoChannel.
	noChan := &acpActionDecider{
		sessionID: "s1",
		getConn:   func() *acpsdk.AgentSideConnection { return nil },
	}
	reply, err := noChan.DecideAction(context.Background(), approval.Action{Kind: approval.ActionFSWrite, Target: "a.go"})
	if !errors.Is(err, approval.ErrNoChannel) || reply.Decision != approval.DenyOnce {
		t.Fatalf("no-channel DecideAction = (%+v, %v), want (DenyOnce, ErrNoChannel)", reply, err)
	}
}

func TestACPWave3_UserAskSecretFailsClosedEvenWhenElicitationSupported(t *testing.T) {
	mock := llm.NewMockClient(
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			tc := llm.ToolCall{
				ID:        "call_secret_ask",
				Name:      agent.DefaultToolName,
				Arguments: json.RawMessage(`{"code":"let errMsg = ''; try { await user.ask('Enter secret', { secret: true }); } catch (e) { errMsg = e.message; } errMsg"}`),
			}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			txt := lastToolResultContent(req)
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: txt})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: txt, StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	h := startPipeHarness(t, Config{LLMClient: mock, WorkDir: t.TempDir()})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Explicitly advertise form elicitation support on client.
	if _, err := h.clientConn.Initialize(ctx, acpsdk.InitializeRequest{
		ProtocolVersion: acpsdk.ProtocolVersionNumber,
		ClientCapabilities: acpsdk.ClientCapabilities{
			Elicitation: &acpsdk.ElicitationCapabilities{
				Form: &acpsdk.ElicitationFormCapabilities{},
			},
		},
	}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	sess, err := h.clientConn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: t.TempDir(), McpServers: []acpsdk.McpServer{}})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if _, err := h.clientConn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sess.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("request secret")},
	}); err != nil {
		t.Fatalf("Prompt: %v", err)
	}

	h.client.mu.Lock()
	elicitCount := len(h.client.elicitationReqs)
	h.client.mu.Unlock()
	if elicitCount != 0 {
		t.Fatalf("user.ask({secret:true}) sent %d elicitation/create RPCs, want 0 (must fail closed)", elicitCount)
	}
	if got := h.client.collectedAgentText(); !strings.Contains(got, secrets.ErrSecretInputUnavailable.Error()) {
		t.Fatalf("expected secrets.ErrSecretInputUnavailable in output, got: %s", got)
	}
}

func TestACPWave3_CancelSurfacesUnknownWriteAndContinuesInSameSession(t *testing.T) {
	opStarted := make(chan struct{})
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("slowwrite", map[string]any{
		"run": mode.NewFunc("slowwrite.run", func(ctx context.Context, _ []any) (any, error) {
			rh := receipts.FromContext(ctx).Attempt(receipts.KindFSWrite, true, "pkg/state.go")
			rh.MarkStarted(nil)
			close(opStarted)
			<-ctx.Done()
			// Intentionally do NOT call MarkFailed so Finalize(true) marks StatusUnknown!
			return nil, ctx.Err()
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	mock := llm.NewMockClient(
		// Turn 1: set variable preserved across cancel.
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			tc := llm.ToolCall{ID: "c_init", Name: agent.DefaultToolName, Arguments: json.RawMessage(`{"code":"var keptVal = 77; keptVal"}`)}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "initialized"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "initialized", StopReason: llm.StopReasonEndTurn}, nil
		},
		// Turn 2: slow mutating op gets canceled mid-flight.
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			tc := llm.ToolCall{ID: "c_slow", Name: agent.DefaultToolName, Arguments: json.RawMessage(`{"code":"await require('slowwrite').run()"}`)}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		// Turn 3: continue in same session verifying keptVal === 77!
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			tc := llm.ToolCall{ID: "c_after", Name: agent.DefaultToolName, Arguments: json.RawMessage(`{"code":"keptVal"}`)}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			txt := lastToolResultContent(req)
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "AFTER:" + txt})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "AFTER:" + txt, StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	h := startPipeHarness(t, Config{
		LLMClient:   mock,
		ModeOptions: mode.Options{Modules: reg},
		WorkDir:     t.TempDir(),
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if _, err := h.clientConn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	sess, err := h.clientConn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: t.TempDir(), McpServers: []acpsdk.McpServer{}})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	if r1, err := h.clientConn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sess.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("init")},
	}); err != nil || r1.StopReason != acpsdk.StopReasonEndTurn {
		t.Fatalf("Turn 1: resp=%+v err=%v", r1, err)
	}

	turn2Done := make(chan acpsdk.PromptResponse, 1)
	go func() {
		resp, _ := h.clientConn.Prompt(ctx, acpsdk.PromptRequest{
			SessionId: sess.SessionId,
			Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("slow write")},
		})
		turn2Done <- resp
	}()

	select {
	case <-opStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for slowwrite to start")
	}
	if err := h.clientConn.Cancel(ctx, acpsdk.CancelNotification{SessionId: sess.SessionId}); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	r2 := <-turn2Done
	if r2.StopReason != acpsdk.StopReasonCancelled {
		t.Fatalf("Turn 2 StopReason = %q, want cancelled", r2.StopReason)
	}

	// Verify ToolCallUpdate for c_slow surfaced has_unknown_write:true and caution text!
	var sawUnknownReceipt bool
	for _, n := range h.client.snapshotUpdates() {
		upd := n.Update.ToolCallUpdate
		if upd == nil || upd.ToolCallId != "c_slow" {
			continue
		}
		if rawOut, ok := upd.RawOutput.Value(); ok {
			rawBytes, _ := json.Marshal(rawOut)
			if strings.Contains(string(rawBytes), `"has_unknown_write":true`) && strings.Contains(string(rawBytes), `pkg/state.go`) {
				sawUnknownReceipt = true
			}
		}
	}
	if !sawUnknownReceipt {
		t.Fatalf("canceled ToolCallUpdate for c_slow missing has_unknown_write receipt")
	}

	// Turn 3 continues cleanly in the same session with keptVal preserved!
	if r3, err := h.clientConn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sess.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("continue")},
	}); err != nil || r3.StopReason != acpsdk.StopReasonEndTurn {
		t.Fatalf("Turn 3: resp=%+v err=%v", r3, err)
	}
	if got := h.client.collectedAgentText(); !strings.Contains(got, `"result":77`) {
		t.Fatalf("expected keptVal=77 preserved after cancel, got: %s", got)
	}
}

func TestACPWave3_DevCompactorLiveTaskStateProvider(t *testing.T) {
	wsDir := t.TempDir()
	projCtx := &projectctx.Context{
		ProjectRoot: wsDir,
		ActiveDir:   wsDir,
		Instructions: []projectctx.InstructionSource{
			{Scope: "project", Path: "AGENTS.md", Bytes: 42},
		},
	}

	var capturedMsgs []llm.Message
	step := 0
	mock := llm.NewMockClient(
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			step++
			capturedMsgs = llm.CloneMessages(req.Messages)
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "ok"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "ok", StopReason: llm.StopReasonEndTurn}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			step++
			capturedMsgs = llm.CloneMessages(req.Messages)
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "ok2"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "ok2", StopReason: llm.StopReasonEndTurn}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			step++
			capturedMsgs = llm.CloneMessages(req.Messages)
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "ok3"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "ok3", StopReason: llm.StopReasonEndTurn}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			step++
			capturedMsgs = llm.CloneMessages(req.Messages)
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "ok4"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "ok4", StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	h := startPipeHarness(t, Config{
		LLMClient: mock,
		WorkDir:   wsDir,
		Compactor: &agent.DevCompactor{
			KeepRecent:  2,
			MaxMessages: 4,
		},
		SessionSetupFunc: func(_ context.Context, _, _ string, _ approval.Decider) (*SessionSetup, error) {
			return &SessionSetup{
				ProjectCtx: projCtx,
			}, nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := h.clientConn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	sess, err := h.clientConn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: wsDir, McpServers: []acpsdk.McpServer{}})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	for _, msg := range []string{"goal 1", "step 2", "step 3", "step 4"} {
		if _, err := h.clientConn.Prompt(ctx, acpsdk.PromptRequest{
			SessionId: sess.SessionId,
			Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock(msg)},
		}); err != nil {
			t.Fatalf("Prompt %q: %v", msg, err)
		}
	}

	foundCheckpoint := false
	for _, m := range capturedMsgs {
		if agent.IsCheckpointMessage(m) && strings.Contains(m.TextContent(), "AGENTS.md") {
			foundCheckpoint = true
			break
		}
	}
	if !foundCheckpoint {
		t.Fatalf("expected DevCompactor to inject live [Task State Checkpoint] with AGENTS.md, got msgs: %+v", capturedMsgs)
	}
}

func TestResolveACPLocationPath_ConfinedNeverLeaksHostPathOnFailedResolve(t *testing.T) {
	wsDir := t.TempDir()
	guard, err := pathguard.NewPathGuard([]string{wsDir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}
	const synthSecret = "doro-synth-loc-secret-1122"
	scrubber := secrets.NewSecretScrubber(synthSecret)

	// Escaping path rejected by ResolvePathFrom must NOT fall back to lexical
	// filepath.Join(wsDir, ...) under confined mode.
	got := resolveACPLocationPath("../outside/"+synthSecret+".txt", wsDir, wsDir, guard, scrubber)
	if strings.Contains(got, wsDir) {
		t.Fatalf("confined resolveACPLocationPath leaked host wsDir %q in %q", wsDir, got)
	}
	if strings.Contains(got, synthSecret) {
		t.Fatalf("confined resolveACPLocationPath leaked secret in %q", got)
	}
	if got != "../outside/***.txt" {
		t.Fatalf("got = %q, want %q", got, "../outside/***.txt")
	}
}
