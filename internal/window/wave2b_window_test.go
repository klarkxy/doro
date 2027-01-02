package window

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

func TestWave2B_UserAskSecretHandleAndFailClosed(t *testing.T) {
	wsDir := t.TempDir()
	const secretVal = "super-secret-deploy-token-999111"

	// 1. SupportsSecretAsk=true but responder returns SecretProtected=false -> MUST fail closed!
	unprotectedWin, err := New(Config{
		WorkDir:           wsDir,
		SupportsSecretAsk: true,
		UserAsker: func(_ context.Context, _ UserAskRequest) (UserAskReply, error) {
			return UserAskReply{DirectValue: secretVal, HasDirectValue: true, SecretProtected: false}, nil
		},
	})
	if err != nil {
		t.Fatalf("New unprotected: %v", err)
	}
	defer unprotectedWin.Close()

	var unprotErr any
	_, err = unprotectedWin.Submit(context.Background(), console.SubmitRequest{
		Actor: "doro",
		Code:  `let m = ""; try { await user.ask("deploy token", { secret: true }); } catch (e) { m = String(e.message || e); } m`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			unprotErr = ev.ToolResult.Result
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Submit unprotected: %v", err)
	}
	if !strings.Contains(unprotErr.(string), secrets.ErrSecretInputUnavailable.Error()) {
		t.Fatalf("expected ErrSecretInputUnavailable when SecretProtected=false, got %q", unprotErr)
	}

	// 2. SecretAsker configured -> returns frozen opaque SecretHandle stored in WindowState.Vault(),
	//    never leaks plaintext into PublicRecord or emitted WindowEvents, and passes into Vault.
	ws, err := hostcap.NewWindowState(hostcap.ApplyOptions{WorkDir: wsDir})
	if err != nil {
		t.Fatalf("NewWindowState: %v", err)
	}
	defer func() { _ = ws.CloseResources() }()

	var receivedSecretArg any
	probeReg := mode.NewStaticRegistry(nil)
	if err := probeReg.RegisterNative("probe", map[string]any{
		"inspect": mode.NewSyncFunc("probe.inspect", func(_ context.Context, args []any) (any, error) {
			if len(args) > 0 {
				receivedSecretArg = args[0]
			}
			return true, nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNative probe: %v", err)
	}

	win, err := New(Config{
		WorkDir:     wsDir,
		WindowState: ws,
		ModeOptions: mode.Options{Modules: probeReg},
		SecretAsker: func(_ context.Context, req UserAskRequest) (string, error) {
			if !req.Secret || req.Question != "Enter deploy token" {
				t.Errorf("unexpected secret ask request: %+v", req)
			}
			return secretVal, nil
		},
	})
	if err != nil {
		t.Fatalf("New secret win: %v", err)
	}
	defer win.Close()

	var (
		gotVal any
		events []console.WindowEvent
	)
	_, err = win.Submit(context.Background(), console.SubmitRequest{
		Actor: "doro",
		Code: `
			const probe = require("probe");
			const h = await user.ask("Enter deploy token", { secret: true });
			probe.inspect({ secretEnv: { DEPLOY_TOK: h } });
			({
				frozen: Object.isFrozen(h),
				marker: h.__doro_secret,
				id: h.id,
				label: h.label,
				str: String(h),
				json: JSON.stringify(h),
				hasPlaintext: JSON.stringify(h).includes("super-secret"),
			})
		`,
	}, func(ev console.WindowEvent) error {
		events = append(events, ev)
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			gotVal = ev.ToolResult.Result
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Submit secret ask: %v", err)
	}
	m := gotVal.(map[string]any)
	if m["frozen"] != true || m["marker"] != true || m["str"] != "[REDACTED_SECRET]" || m["json"] != `"[REDACTED_SECRET]"` || m["hasPlaintext"] != false {
		t.Fatalf("unexpected SecretHandle JS shape: %#v", m)
	}
	id := m["id"].(string)
	argMap, ok := receivedSecretArg.(map[string]any)
	if !ok {
		t.Fatalf("HostFunc did not receive SecretHandle map: %#v", receivedSecretArg)
	}
	secEnv, _ := argMap["secretEnv"].(map[string]any)
	handleObj, ok := secEnv["DEPLOY_TOK"].(map[string]any)
	if !ok || handleObj["__doro_secret"] != true || handleObj["id"] != id {
		t.Fatalf("HostFunc secretEnv received wrong handle shape (toJSON conflict?): %#v", secEnv["DEPLOY_TOK"])
	}
	resolved, ok, rErr := ws.Vault().ResolveForSubprocess(id)
	if rErr != nil || !ok || resolved != secretVal {
		t.Fatalf("Vault.ResolveForSubprocess(%q) = (%q, %v, %v), want %q", id, resolved, ok, rErr, secretVal)
	}

	// Plaintext must NEVER appear anywhere in PublicRecord or emitted WindowEvents.
	exported := win.Record().ExportJS()
	if strings.Contains(exported, secretVal) {
		t.Fatalf("secret leaked into PublicRecord ExportJS: %s", exported)
	}
	evBytes, _ := json.Marshal(events)
	if strings.Contains(string(evBytes), secretVal) {
		t.Fatalf("secret leaked into emitted WindowEvents: %s", string(evBytes))
	}
}

func TestWave2B_SessionUndoApprovalSaveAndReceipts(t *testing.T) {
	wsDir := t.TempDir()
	origFile := filepath.Join(wsDir, "app.txt")
	if err := os.WriteFile(origFile, []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	driftFile := filepath.Join(wsDir, "drift.txt")
	if err := os.WriteFile(driftFile, []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ws, err := hostcap.NewWindowState(hostcap.ApplyOptions{WorkDir: wsDir})
	if err != nil {
		t.Fatalf("NewWindowState: %v", err)
	}
	defer func() { _ = ws.CloseResources() }()

	var (
		mu             sync.Mutex
		approvalEvents []console.WindowEvent
		denyNextSave   atomic.Bool
	)
	eng := &approval.Engine{
		Mode: approval.ModeMutating,
		Decider: approval.DeciderFunc(func(_ context.Context, act approval.Action) (approval.Reply, error) {
			if act.Kind == approval.ActionSessionSave && denyNextSave.Load() {
				return approval.Reply{Decision: approval.DenyOnce, Reason: "save denied"}, nil
			}
			return approval.Reply{Decision: approval.AllowOnce}, nil
		}),
	}
	buildRes, err := hostcap.Build(context.Background(), hostcap.FullLocal(), hostcap.ApplyOptions{
		WorkDir:     wsDir,
		TrustMode:   true,
		WindowState: ws,
		Approval:    eng,
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	defer buildRes.Close()

	guard, err := pathguard.NewPathGuard([]string{wsDir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}

	win, err := New(Config{
		WorkDir:        wsDir,
		ConfineWorkDir: true,
		HostCaps:       []string{"fs", "exec", "env"},
		TrustMode:      true,
		PathGuard:      guard,
		WindowState:    ws,
		Approval:       eng,
		SaveFileFunc:   PathGuardedSaveFileFunc(guard),
		ModeOptions:    buildRes.ApplyModeOptions(mode.Options{}),
		OnSessionReady: func(ctx context.Context, sess *mode.Session) error {
			return hostcap.BootstrapSession(ctx, sess, buildRes.BootstrapScripts)
		},
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer win.Close()

	// Edit app.txt and drift.txt via fs.edit; capture WindowEvent.Receipts, FileDiffs, and ActionApproval events.
	var lastResultEv console.WindowEvent
	_, err = win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code: `
			const { edit } = require("doro/edit");
			await edit("app.txt", { target: "v1", replacement: "v2" });
			await edit("drift.txt", { target: "init", replacement: "doro-edit" });
			"edited"
		`,
	}, func(ev console.WindowEvent) error {
		mu.Lock()
		if ev.Type == console.EventActionApprovalRequest || ev.Type == console.EventActionApprovalReply {
			approvalEvents = append(approvalEvents, ev)
		}
		if ev.Type == console.EventToolCallResult {
			lastResultEv = ev
		}
		mu.Unlock()
		return nil
	})
	if err != nil {
		t.Fatalf("edit Submit: %v", err)
	}
	if lastResultEv.Receipts == nil || lastResultEv.Receipts.Completed < 2 {
		t.Fatalf("expected >= 2 completed receipts on WindowEvent, got %+v", lastResultEv.Receipts)
	}
	if len(lastResultEv.FileDiffs) != 2 {
		t.Fatalf("expected 2 FileDiffs on WindowEvent, got %+v", lastResultEv.FileDiffs)
	}
	if len(approvalEvents) < 4 {
		t.Fatalf("expected ActionApprovalRequest+Reply events, got %d", len(approvalEvents))
	}

	// Simulate external modification on drift.txt, then call session.undo() (all) ->
	// app.txt must be restored to "v1\n", while drift.txt reports conflict and stays "external\n"!
	if err := os.WriteFile(driftFile, []byte("external\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var undoAllVal any
	_, err = win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  `await session.undo()`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			undoAllVal = ev.ToolResult.Result
		}
		return nil
	})
	if err != nil {
		t.Fatalf("session.undo() failed: %v", err)
	}
	undoMap := undoAllVal.(map[string]any)
	if len(undoMap["undone"].([]any)) != 1 || len(undoMap["conflicts"].([]any)) != 1 {
		t.Fatalf("expected 1 undone + 1 conflict, got %#v", undoMap)
	}
	if got, _ := os.ReadFile(origFile); string(got) != "v1\n" {
		t.Fatalf("app.txt after undo = %q, want v1\\n", string(got))
	}
	if got, _ := os.ReadFile(driftFile); string(got) != "external\n" {
		t.Fatalf("drift.txt was overwritten despite external conflict! got %q", string(got))
	}

	// Verify session.save respects approval Engine (deny -> 0 disk writes + StatusDenied receipt).
	denyNextSave.Store(true)
	var saveDeniedEv console.WindowEvent
	_, err = win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  `let eMsg = ""; try { await session.save("blocked.js"); } catch (e) { eMsg = String(e.message || e); } eMsg`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult {
			saveDeniedEv = ev
		}
		return nil
	})
	if err != nil {
		t.Fatalf("denied save Submit: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(wsDir, "blocked.js")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("denied session.save wrote blocked.js to disk!")
	}
	if saveDeniedEv.Receipts == nil || saveDeniedEv.Receipts.Denied != 1 {
		t.Fatalf("expected 1 denied receipt for session.save, got %+v", saveDeniedEv.Receipts)
	}

	// Verify read-only window does NOT mount session.undo.
	roWin, err := New(Config{WorkDir: wsDir, HostCaps: []string{"fs:read"}})
	if err != nil {
		t.Fatalf("New roWin: %v", err)
	}
	defer roWin.Close()
	roRes, err := roWin.Session().Submit(context.Background(), mode.Request{Code: `typeof session.undo`})
	if err != nil || roRes.Value != "undefined" {
		t.Fatalf("read-only window mounted session.undo: val=%#v err=%v", roRes.Value, err)
	}
}

func TestWave2B_ProjectContextStatusRefreshAndDoroCompact(t *testing.T) {
	projA := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(projA); err == nil {
		projA = resolved
	}
	projB := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(projB); err == nil {
		projB = resolved
	}

	if err := os.WriteFile(filepath.Join(projA, "go.mod"), []byte("module example.com/proja\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projA, "AGENTS.md"), []byte("Rule A: always run go test."), 0o644); err != nil {
		t.Fatal(err)
	}
	subA := filepath.Join(projA, "pkg")
	if err := os.MkdirAll(subA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subA, "AGENTS.md"), []byte("Subdir A rule."), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(projB, "package.json"), []byte(`{"name":"projb","scripts":{"test":"vitest"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projB, "AGENTS.md"), []byte("Rule B: vitest only."), 0o644); err != nil {
		t.Fatal(err)
	}

	ws, err := hostcap.NewWindowState(hostcap.ApplyOptions{WorkDir: projA})
	if err != nil {
		t.Fatalf("NewWindowState: %v", err)
	}
	defer func() { _ = ws.CloseResources() }()

	// Seed a tracked edit so TaskStateProvider includes CompletedEdits in DevCompactor checkpoint.
	targetA := filepath.Join(projA, "main.go")
	ws.Tracker().CaptureBaselineOnce(targetA, "main.go", nil, 0o644, false, "untracked")
	ws.Tracker().RecordMutation(targetA, "main.go", "created", nil, []byte("package main\n"), "")

	// Seed long history (10 messages) for between-turn doro.compact().
	var initHist []llm.Message
	initHist = append(initHist, llm.TextMessage(llm.RoleUser, "Goal: implement billing calc"))
	for i := 0; i < 5; i++ {
		initHist = append(initHist,
			llm.TextMessage(llm.RoleAssistant, "step response"),
			llm.TextMessage(llm.RoleUser, "follow up"),
		)
	}

	mock := llm.NewMockClient(
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			// In-turn doro.compact() call must NOT deadlock RunTurn!
			tc := llm.ToolCall{
				ID:        "tc-compact",
				Name:      agent.DefaultToolName,
				Arguments: json.RawMessage(`{"code":"doro.compact()"}`),
			}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "compacted ok"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "compacted ok", StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	win, err := New(Config{
		WorkDir:     projA,
		HostCaps:    []string{"fs", "exec"},
		WindowState: ws,
		Agent: &DoroConfig{
			Client:         mock,
			Model:          "mock-m",
			InitialHistory: initHist,
			Compactor:      agent.NewThinkingPruner(agent.ThinkingPrunerConfig{}),
		},
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer win.Close()

	// 1. session.status() exposes project_context for projA.
	stRes, err := win.Session().Submit(context.Background(), mode.Request{Code: `session.status().project_context`})
	if err != nil {
		t.Fatalf("session.status().project_context: %v", err)
	}
	pcMap := stRes.Value.(map[string]any)
	if !strings.HasSuffix(pcMap["project_root"].(string), filepath.Base(projA)) {
		t.Fatalf("project_root = %#v, want projA", pcMap["project_root"])
	}

	// 2. RefreshProjectContext(subA) cascades subdir AGENTS.md; RefreshProjectContext(projB) carries ZERO projA rules!
	subCtx := win.RefreshProjectContext(subA)
	if len(subCtx.Instructions) < 2 {
		t.Fatalf("expected root + subdir AGENTS.md in subA, got %+v", subCtx.Instructions)
	}
	bCtx := win.RefreshProjectContext(projB)
	for _, src := range bCtx.Instructions {
		if strings.Contains(src.Content, "Rule A") || strings.Contains(src.Content, "Subdir A") {
			t.Fatalf("projA rule leaked into projB: %+v", src)
		}
	}
	// Switch back to projA before compaction test.
	win.RefreshProjectContext(projA)

	// 3. Between-turn doro.compact() compacts history with live [Task State Checkpoint].
	compRes := win.Doro().Compact()
	if compRes["compacted"] != true {
		t.Fatalf("between-turn doro.compact() unexpected: %#v", compRes)
	}
	histAfter := win.Doro().History()
	var sawCheckpoint bool
	for _, msg := range histAfter {
		if agent.IsCheckpointMessage(msg) {
			sawCheckpoint = true
			txt := msg.Blocks[0].Text
			if !strings.Contains(txt, "AGENTS.md") || !strings.Contains(txt, "main.go") {
				t.Fatalf("checkpoint missing live project rule digest or completed edit: %s", txt)
			}
		}
	}
	if !sawCheckpoint {
		t.Fatalf("expected [Task State Checkpoint] after doro.compact(), history=%+v", histAfter)
	}

	// 4. In-turn doro.compact() inside run_code calls Loop.RequestCompact() lock-free without deadlocking!
	reply, err := win.Doro().Ask(context.Background(), "trigger in-turn compact")
	if err != nil || reply != "compacted ok" {
		t.Fatalf("in-turn doro.compact() ask failed: reply=%#v err=%v", reply, err)
	}

	// 5. Verify bridgedHostVM.ResumeMetadata returns TouchedFiles with hex SHA-256 hash.
	key := host.SessionKey{Namespace: "test", Name: "resume"}
	bridge := NewHostBridge(key, mode.Options{})
	mgr, err := host.NewManager(host.Config{DisableReaper: true, VMFactory: bridge.VMFactory(), DefaultCWD: projA})
	if err != nil {
		t.Fatalf("host.NewManager: %v", err)
	}
	defer mgr.Close()
	if _, err := mgr.Acquire(context.Background(), key, host.AcquireOptions{CWD: projA}); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if err := os.WriteFile(targetA, []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	bWin, err := New(Config{
		WorkDir:            projA,
		HostCaps:           []string{"fs"},
		WindowState:        ws,
		HostBridge:         bridge,
		HostSessionControl: mgr.SessionControl(key),
	})
	if err != nil {
		t.Fatalf("New bridged win: %v", err)
	}
	defer bWin.Close()
	meta := bWin.resumeMetadata(context.Background())
	if len(meta.TouchedFiles) != 1 || meta.TouchedFiles[0].Path != "main.go" || len(meta.TouchedFiles[0].LastWrittenHash) != 64 {
		t.Fatalf("unexpected resumeMetadata: %+v", meta)
	}
}

// TestWave2B_HostBridgeRealBuildWiring verifies end-to-end HostBridge + hostcap.Build
// wiring WITHOUT manually passing window.Config.WindowState (#103 P1-1):
//   - user.ask({secret:true}) -> SecretHandle stored in VM's real Vault + scrubber
//     and usable by exec.run({secretEnv})
//   - fs.write -> WindowEvent.FileDiffs + TaskStateProvider.CompletedEdits
//   - bridgedHostVM.ResumeMetadata(ctx) captures TouchedFiles with SHA-256 hash
//   - session.undo(path) reverts tracked edit
func TestWave2B_HostBridgeRealBuildWiring(t *testing.T) {
	wsDir := t.TempDir()
	key := host.SessionKey{Namespace: "test", Name: "bridge-real"}
	var buildRes *hostcap.BuildResult
	bridge := NewHostBridgeWithConfig(HostBridgeConfig{
		Key: key,
		BuildModeOptions: func(vmCtx context.Context, spec host.VMSpec) (mode.Options, func() error, error) {
			caps := hostcap.HostCaps{FS: hostcap.FSReadWrite, Exec: true, Env: true}
			res, err := hostcap.Build(vmCtx, caps, hostcap.ApplyOptions{
				WorkDir:        wsDir,
				ConfineWorkDir: true,
				TrustMode:      true,
			}, nil)
			if err != nil {
				return mode.Options{}, nil, err
			}
			buildRes = res
			return res.ApplyModeOptions(mode.Options{}), res.Close, nil
		},
	})
	mgr, err := host.NewManager(host.Config{
		DisableReaper: true,
		VMFactory:     bridge.VMFactory(),
		DefaultCWD:    wsDir,
	})
	if err != nil {
		t.Fatalf("host.NewManager: %v", err)
	}
	defer mgr.Close()
	if _, err := mgr.Acquire(context.Background(), key, host.AcquireOptions{CWD: wsDir}); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if buildRes == nil || buildRes.WindowState == nil {
		t.Fatalf("expected BuildResult.WindowState to be populated")
	}

	const secretVal = "sk-bridge-live-secret-987654"
	win, err := New(Config{
		WorkDir:            wsDir,
		ConfineWorkDir:     true,
		HostCaps:           []string{"fs", "exec", "env"},
		HostBridge:         bridge,
		HostSessionControl: mgr.SessionControl(key),
		SupportsSecretAsk:  true,
		SecretAsker: func(ctx context.Context, req UserAskRequest) (string, error) {
			return secretVal, nil
		},
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer win.Close()

	// 1. user.ask({secret:true}) -> SecretHandle resolves inside exec.run({secretEnv})
	//    AND its raw value is redacted by the live VM scrubber!
	res, err := win.Session().Submit(context.Background(), mode.Request{
		Actor: "doro",
		Code: `
			const exec = require("exec");
			const process = require("process");
			const h = await user.ask("API key?", { secret: true });
			const cmd = process.platform === "win32"
				? ["cmd", "/c", "echo %MY_SECRET%"]
				: ["sh", "-c", "printf %s \"$MY_SECRET\""];
			const out = await exec.run(cmd[0], cmd.slice(1), { secretEnv: { MY_SECRET: h } });
			({ exitCode: out.exitCode, stdout: out.stdout })
		`,
	})
	if err != nil {
		t.Fatalf("bridge secretEnv flow failed: %v", err)
	}
	m, ok := res.Value.(map[string]any)
	if !ok || m["exitCode"] != int64(0) {
		t.Fatalf("unexpected exec.run result: %#v", res.Value)
	}
	stdoutStr := fmt.Sprint(m["stdout"])
	if strings.Contains(stdoutStr, secretVal) {
		t.Fatalf("secret leaked unredacted in exec.run stdout: %q", stdoutStr)
	}
	if !strings.Contains(stdoutStr, "***") {
		t.Fatalf("expected scrubbed '***' in stdout (proving secret reached subprocess and was scrubbed), got %q", stdoutStr)
	}

	// 2. fs.write produces WindowEvent.FileDiffs, TaskStateProvider.CompletedEdits,
	//    and bridgedHostVM.ResumeMetadata().TouchedFiles!
	var diffs []filediff.FileDiff
	_, err = win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  `const fsp = require("node:fs/promises"); await fsp.writeFile("hello.txt", "world\n", "utf8"); "ok"`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult {
			diffs = append(diffs, ev.FileDiffs...)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("fs.write Submit: %v", err)
	}
	if len(diffs) != 1 || diffs[0].Path != "hello.txt" {
		t.Fatalf("expected WindowEvent.FileDiffs for hello.txt on HostBridge, got %+v", diffs)
	}
	snap := win.TaskStateProvider()()
	if len(snap.CompletedEdits) != 1 || !strings.Contains(snap.CompletedEdits[0], "hello.txt") {
		t.Fatalf("expected TaskStateProvider.CompletedEdits to contain hello.txt, got %+v", snap.CompletedEdits)
	}
	bridge.mu.RLock()
	vm := bridge.vm
	bridge.mu.RUnlock()
	if vm == nil {
		t.Fatalf("expected active bridgedHostVM")
	}
	meta := vm.ResumeMetadata(context.Background())
	if len(meta.TouchedFiles) != 1 || meta.TouchedFiles[0].Path != "hello.txt" || len(meta.TouchedFiles[0].LastWrittenHash) != 64 {
		t.Fatalf("bridgedHostVM.ResumeMetadata missing hello.txt hash: %+v", meta)
	}

	// 3. session.undo("hello.txt") removes the newly created file!
	_, err = win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  `await session.undo("hello.txt")`,
	}, nil)
	if err != nil {
		t.Fatalf("session.undo failed on HostBridge: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(wsDir, "hello.txt")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("expected hello.txt to be removed by session.undo, statErr=%v", statErr)
	}
}

// TestWave2B_SessionSavePathGuardBeforeApprovalAndCancelUnknown verifies #103 P1-2:
//   - PathGuard blocks out-of-workspace confined paths BEFORE approval.Engine prompts.
//   - Non-confined out-of-workspace save sets OutOfWorkspace=true on approval.Action.
//   - Canceled SaveFileFunc leaves receipt as StatusUnknown / HasUnknownWrite=true.
func TestWave2B_SessionSavePathGuardBeforeApprovalAndCancelUnknown(t *testing.T) {
	wsDir := t.TempDir()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "escape.js")

	var approvalCalled atomic.Bool
	eng := &approval.Engine{
		Mode: approval.ModeMutating,
		Decider: approval.DeciderFunc(func(_ context.Context, act approval.Action) (approval.Reply, error) {
			approvalCalled.Store(true)
			return approval.Reply{Decision: approval.AllowOnce}, nil
		}),
	}
	guard, err := pathguard.NewPathGuard([]string{wsDir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}
	win, err := New(Config{
		WorkDir:        wsDir,
		ConfineWorkDir: true,
		PathGuard:      guard,
		Approval:       eng,
		SaveFileFunc:   PathGuardedSaveFileFunc(guard),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer win.Close()

	// Confined escape must fail at PathGuard BEFORE approval decider is called!
	_, err = win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  fmt.Sprintf(`try { await session.save(%q); } catch (e) { String(e.message || e); }`, outsideFile),
	}, nil)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if approvalCalled.Load() {
		t.Fatalf("approval.Decider was called for confined escape path before PathGuard rejected it!")
	}

	// Non-confined out-of-workspace path must set OutOfWorkspace=true AND preserve StatusUnknown on ctx cancel.
	var sawOutOfWS atomic.Bool
	unconfinedGuard, err := pathguard.NewPathGuard([]string{wsDir}, false, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard unconfined: %v", err)
	}
	cancelCtx, cancel := context.WithCancel(context.Background())
	win2, err := New(Config{
		WorkDir:   wsDir,
		PathGuard: unconfinedGuard,
		Approval: &approval.Engine{
			Mode: approval.ModeMutating,
			Decider: approval.DeciderFunc(func(_ context.Context, act approval.Action) (approval.Reply, error) {
				if act.OutOfWorkspace {
					sawOutOfWS.Store(true)
				}
				return approval.Reply{Decision: approval.AllowOnce}, nil
			}),
		},
		SaveFileFunc: func(ctx context.Context, p string, content []byte) (string, error) {
			cancel()
			return "", context.Canceled
		},
	})
	if err != nil {
		t.Fatalf("New win2: %v", err)
	}
	defer win2.Close()

	var cancelEv console.WindowEvent
	_, _ = win2.Submit(cancelCtx, console.SubmitRequest{
		Actor: "user",
		Code:  fmt.Sprintf(`await session.save(%q)`, outsideFile),
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult {
			cancelEv = ev
		}
		return nil
	})
	if !sawOutOfWS.Load() {
		t.Fatalf("expected OutOfWorkspace=true on approval.Action for out-of-workspace session.save")
	}
	if cancelEv.Receipts == nil || !cancelEv.Receipts.HasUnknownWrite {
		t.Fatalf("expected HasUnknownWrite=true when session.save canceled after MarkStarted, got %+v", cancelEv.Receipts)
	}
}
