package hostcap

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/mode"
)

func evalHostcapJS(t *testing.T, buildRes *BuildResult, ctx context.Context, code string) mode.Result {
	t.Helper()
	sess, err := mode.New(mode.Options{
		Modules: buildRes.Registry,
	})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	for _, script := range buildRes.BootstrapScripts {
		if _, err := sess.Submit(ctx, mode.Request{Code: script}); err != nil {
			t.Fatalf("bootstrap eval: %v", err)
		}
	}
	res, err := sess.Submit(ctx, mode.Request{Code: code})
	if err != nil {
		t.Fatalf("eval error: %v (res=%+v)", err, res)
	}
	return res
}

// Regression for 798d4571b232: exec.run live output and final return value must
// both use fixed-point overlapping StreamRedactor so a short secret replaced
// with "***" cannot synthesize and leak a longer registered secret ("abcd***efgh").
func TestExecRunFixedPointCascadingMaskRedaction(t *testing.T) {
	dir := t.TempDir()
	var liveMu sync.Mutex
	var liveOut strings.Builder

	buildRes, err := Build(t.Context(), FullLocal(), ApplyOptions{
		TrustMode:      true,
		CompatLegacyFS: true,
		WorkDirs:       []string{dir},
		SecretValues:   []string{"12345678", "abcd***efgh"},
		OnExecOutput: func(stream, chunk string) {
			if stream == "stdout" {
				liveMu.Lock()
				liveOut.WriteString(chunk)
				liveMu.Unlock()
			}
		},
	}, nil)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer buildRes.Close()

	var cmdJS string
	if runtime.GOOS == "windows" {
		cmdJS = `const r = await exec.run("cmd", ["/c", "echo abcd12345678efgh"]); r.stdout`
	} else {
		cmdJS = `const r = await exec.run("sh", ["-c", "printf 'abcd12345678efgh\\n'"]); r.stdout`
	}
	res := evalHostcapJS(t, buildRes, t.Context(), cmdJS)
	gotStdout, _ := res.Value.(string)
	if strings.Contains(gotStdout, "abcd***efgh") || strings.Contains(gotStdout, "12345678") {
		t.Fatalf("exec.run return stdout leaked synthesized cascading secret: %q", gotStdout)
	}
	if !strings.Contains(gotStdout, "***") {
		t.Fatalf("exec.run return stdout missing mask: %q", gotStdout)
	}
	liveMu.Lock()
	gotLive := liveOut.String()
	liveMu.Unlock()
	if strings.Contains(gotLive, "abcd***efgh") || strings.Contains(gotLive, "12345678") {
		t.Fatalf("exec.run live stream leaked synthesized cascading secret: %q", gotLive)
	}
}

// Regression for a8bae0551a1e: exec.logs must cross-chunk re-redact dynamically
// registered Vault secrets that span two existing log chunks.
func TestExecLogsCrossChunkDynamicSecretRedaction(t *testing.T) {
	dir := t.TempDir()
	ws, err := NewWindowState(ApplyOptions{
		TrustMode:      true,
		CompatLegacyFS: true,
		WorkDirs:       []string{dir},
	})
	if err != nil {
		t.Fatalf("NewWindowState: %v", err)
	}
	defer func() { _ = ws.CloseResources() }()

	buildRes, err := Build(t.Context(), FullLocal(), ApplyOptions{
		TrustMode:      true,
		CompatLegacyFS: true,
		WorkDirs:       []string{dir},
		WindowState:    ws,
	}, nil)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer buildRes.Close()

	var startJS string
	if runtime.GOOS == "windows" {
		startJS = `const p = await exec.start("powershell", ["-NoProfile", "-Command", "[Console]::Out.Write('fixture-'); [Console]::Out.Flush(); Start-Sleep -Milliseconds 150; [Console]::Out.Write('credential\\n'); [Console]::Out.Flush()"]); await exec.waitExit(p.id, { timeoutMs: 10000 }); p.id`
	} else {
		startJS = `const p = await exec.start("sh", ["-c", "printf 'fixture-'; sleep 0.15; printf 'credential\\n'"]); await exec.waitExit(p.id, { timeoutMs: 10000 }); p.id`
	}
	sess, err := mode.New(mode.Options{Modules: buildRes.Registry})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	for _, s := range buildRes.BootstrapScripts {
		if _, err := sess.Submit(t.Context(), mode.Request{Code: s}); err != nil {
			t.Fatalf("bootstrap: %v", err)
		}
	}
	r1, err := sess.Submit(t.Context(), mode.Request{Code: startJS})
	if err != nil || r1.Status != mode.StatusCompleted {
		t.Fatalf("exec.start eval failed: res=%+v err=%v", r1, err)
	}
	id, _ := r1.Value.(string)
	if id == "" {
		t.Fatalf("empty proc id")
	}

	// Dynamically register secret AFTER both chunks were already ingested.
	ws.Vault().Put("dyn-token", "fixture-credential")

	r2, err := sess.Submit(t.Context(), mode.Request{Code: `const lg = await exec.logs(` + "`" + id + "`" + `); (lg.chunks || []).map(c => c.text).join("")`})
	if err != nil || r2.Status != mode.StatusCompleted {
		t.Fatalf("exec.logs eval failed: res=%+v err=%v", r2, err)
	}
	got, _ := r2.Value.(string)
	if strings.Contains(got, "fixture-") || strings.Contains(got, "credential") {
		t.Fatalf("exec.logs leaked dynamic cross-chunk secret: %q", got)
	}
	if !strings.Contains(got, "***") {
		t.Fatalf("expected *** in redacted exec.logs, got %q", got)
	}
}

// Regression for b512847f3d61: approval cards must include resolved executable
// target and bounded redacted arguments for exec.run, exec.start, and exec.restart.
func TestExecApprovalDistinguishesResolvedTargetsArgsAndRestart(t *testing.T) {
	dir := t.TempDir()
	var mu sync.Mutex
	var actions []approval.Action
	decider := approval.DeciderFunc(func(_ context.Context, act approval.Action) (approval.Reply, error) {
		mu.Lock()
		actions = append(actions, act)
		mu.Unlock()
		if act.Kind == approval.ActionExecRun {
			return approval.Reply{Decision: approval.DenyOnce, Reason: "inspect-only"}, nil
		}
		return approval.Reply{Decision: approval.AllowOnce}, nil
	})
	eng := &approval.Engine{Mode: approval.ModeMutating, Decider: decider}

	buildRes, err := Build(t.Context(), FullLocal(), ApplyOptions{
		TrustMode:      true,
		CompatLegacyFS: true,
		WorkDirs:       []string{dir},
		Approval:       eng,
		SecretValues:   []string{"super-secret-arg-999"},
	}, nil)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer buildRes.Close()

	var cmdName, arg1, arg2 string
	if runtime.GOOS == "windows" {
		cmdName = "cmd"
		arg1 = `["/c", "echo status"]`
		arg2 = `["/c", "echo clean super-secret-arg-999"]`
	} else {
		cmdName = "sh"
		arg1 = `["-c", "echo status"]`
		arg2 = `["-c", "echo clean super-secret-arg-999"]`
	}

	js := `
		try { await exec.run("` + cmdName + `", ` + arg1 + `); } catch (_) {}
		try { await exec.run("` + cmdName + `", ` + arg2 + `); } catch (_) {}
		const p = await exec.start("` + cmdName + `", ` + arg1 + `);
		await exec.waitExit(p.id, { timeoutMs: 5000 });
		const p2 = await exec.restart(p.id);
		await exec.waitExit(p2.id, { timeoutMs: 5000 });
		"OK"
	`
	evalHostcapJS(t, buildRes, t.Context(), js)

	mu.Lock()
	defer mu.Unlock()
	var runDetails []string
	var startDetail, restartDetail string
	for _, a := range actions {
		switch a.Kind {
		case approval.ActionExecRun:
			runDetails = append(runDetails, a.Detail)
		case approval.ActionExecStart:
			startDetail = a.Detail
		case approval.ActionExecRestart:
			restartDetail = a.Detail
		}
	}
	if len(runDetails) != 2 {
		t.Fatalf("expected 2 ActionExecRun approvals, got %d (%v)", len(runDetails), runDetails)
	}
	if runDetails[0] == runDetails[1] {
		t.Fatalf("approval details failed to distinguish different args: both %q", runDetails[0])
	}
	if !strings.Contains(runDetails[0], "status") || !strings.Contains(runDetails[1], "clean") {
		t.Fatalf("approval details missing argument values: %v", runDetails)
	}
	if strings.Contains(runDetails[1], "super-secret-arg-999") {
		t.Fatalf("approval detail leaked secret argument: %q", runDetails[1])
	}
	if !strings.Contains(startDetail, "bin=") || !strings.Contains(startDetail, "status") {
		t.Fatalf("exec.start approval detail missing resolved bin/args: %q", startDetail)
	}
	if !strings.Contains(restartDetail, "bin=") || !strings.Contains(restartDetail, "status") {
		t.Fatalf("exec.restart approval detail missing resolved bin/args: %q", restartDetail)
	}
}

// Regression for 55ee40f3f851: exec.waitReady TCP/HTTP network probes must pass
// through approval (blocked in readonly, prompted in mutating/all) with zero
// requests sent on deny, and background queries must prompt under ModeAll.
func TestExecWaitReadyNetProbeApprovalAndModeAllQueries(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	dir := t.TempDir()
	ws, err := NewWindowState(ApplyOptions{
		TrustMode:      true,
		CompatLegacyFS: true,
		WorkDirs:       []string{dir},
	})
	if err != nil {
		t.Fatalf("NewWindowState: %v", err)
	}
	defer func() { _ = ws.CloseResources() }()

	var mu sync.Mutex
	var seenKinds []approval.ActionKind
	denyAll := false
	eng := &approval.Engine{
		Mode: approval.ModeAll,
		Decider: approval.DeciderFunc(func(_ context.Context, act approval.Action) (approval.Reply, error) {
			mu.Lock()
			seenKinds = append(seenKinds, act.Kind)
			shouldDeny := denyAll
			mu.Unlock()
			if shouldDeny {
				return approval.Reply{Decision: approval.DenyOnce, Reason: "blocked"}, nil
			}
			return approval.Reply{Decision: approval.AllowOnce}, nil
		}),
	}
	ws.SetApprovalEngine(eng)

	buildRes, err := Build(t.Context(), FullLocal(), ApplyOptions{
		TrustMode:      true,
		CompatLegacyFS: true,
		WorkDirs:       []string{dir},
		WindowState:    ws,
	}, nil)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer buildRes.Close()

	var cmdJS string
	if runtime.GOOS == "windows" {
		cmdJS = `const p = await exec.start("cmd", ["/c", "echo READY"]); await exec.waitExit(p.id, { timeoutMs: 5000 }); p.id`
	} else {
		cmdJS = `const p = await exec.start("sh", ["-c", "echo READY"]); await exec.waitExit(p.id, { timeoutMs: 5000 }); p.id`
	}
	sess, err := mode.New(mode.Options{Modules: buildRes.Registry})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	for _, s := range buildRes.BootstrapScripts {
		_, _ = sess.Submit(t.Context(), mode.Request{Code: s})
	}
	rStart, err := sess.Submit(t.Context(), mode.Request{Code: cmdJS})
	if err != nil {
		t.Fatalf("start eval: %v", err)
	}
	id, _ := rStart.Value.(string)

	// Deny subsequent actions under ModeAll: waitReady URL probe and bg queries must all be denied.
	mu.Lock()
	denyAll = true
	seenKinds = nil
	mu.Unlock()

	rDeny, err := sess.Submit(t.Context(), mode.Request{Code: `
		const errs = [];
		for (const fn of [
			() => exec.waitReady("` + id + `", { url: "` + srv.URL + `", timeoutMs: 500 }),
			() => exec.status("` + id + `"),
			() => exec.logs("` + id + `"),
			() => exec.list(),
		]) {
			try { await fn(); errs.push("ALLOWED"); } catch (e) { errs.push(String(e)); }
		}
		errs
	`})
	if err != nil {
		t.Fatalf("deny eval: %v", err)
	}
	vals, _ := rDeny.Value.([]any)
	if len(vals) != 4 {
		t.Fatalf("expected 4 results, got %v", vals)
	}
	for i, v := range vals {
		if s, _ := v.(string); s == "ALLOWED" {
			t.Fatalf("call %d was unexpectedly allowed under ModeAll deny", i)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("denied exec.waitReady still sent %d HTTP requests", hits.Load())
	}

	// Switch to ModeReadOnly: URL probe MUST be denied without sending any HTTP request.
	ws.SetApprovalEngine(&approval.Engine{Mode: approval.ModeReadOnly})
	rRO, err := sess.Submit(t.Context(), mode.Request{Code: `let msg = "ALLOWED"; try { await exec.waitReady("` + id + `", { url: "` + srv.URL + `", timeoutMs: 500 }); } catch (e) { msg = String(e); } msg`})
	if err != nil {
		t.Fatalf("readonly eval: %v", err)
	}
	if msg, _ := rRO.Value.(string); msg == "ALLOWED" || !strings.Contains(msg, "readonly") {
		t.Fatalf("expected readonly denial on waitReady URL probe, got %q", msg)
	}
	if hits.Load() != 0 {
		t.Fatalf("readonly exec.waitReady still sent %d HTTP requests", hits.Load())
	}
}

// Regression for b8b5dd098fbc: closing a BindWindow-bound VM must immediately
// reap its spawned WindowState (including background processes) and remove it
// from workspace.spawned without waiting for BuildResult.Close().
func TestCloseBoundWindowReapsBGProcAndUntracksSpawnedState(t *testing.T) {
	dir := t.TempDir()
	buildRes, err := Build(t.Context(), FullLocal(), ApplyOptions{
		TrustMode:      true,
		CompatLegacyFS: true,
		WorkDirs:       []string{dir},
	}, nil)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer buildRes.Close()

	bind1, close1 := BindWindowWithCleanup(BindWindowOptions{CWD: dir, VMGeneration: 1})
	bind2, close2 := BindWindowWithCleanup(BindWindowOptions{CWD: dir, VMGeneration: 2})
	defer func() { _ = close2() }()

	ctx1 := bind1(t.Context())
	ctx2 := bind2(t.Context())

	var sleepCmd string
	if runtime.GOOS == "windows" {
		sleepCmd = `const p = await exec.start("powershell", ["-NoProfile", "-Command", "Start-Sleep -Seconds 60"]); p.pid`
	} else {
		sleepCmd = `const p = await exec.start("sleep", ["60"]); p.pid`
	}
	r1 := evalHostcapJS(t, buildRes, ctx1, sleepCmd)
	pid1, ok := r1.Value.(int64)
	if !ok || pid1 <= 0 {
		t.Fatalf("expected valid pid1, got %#v", r1.Value)
	}
	// Resolve ctx2 so a second spawned state is active.
	evalHostcapJS(t, buildRes, ctx2, `pwd()`)

	// Close ONLY window 1 (NOT buildRes.Close()).
	if err := close1(); err != nil {
		t.Fatalf("close1: %v", err)
	}

	// Verify window 1's background process was reaped promptly while buildRes stays open.
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if !isProcessAlive(int(pid1)) {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if isProcessAlive(int(pid1)) {
		t.Fatalf("window 1 bgproc pid %d remained alive after CloseBoundWindow", pid1)
	}

	// Verify CloseBoundWindow(ctx2) also works via context lookup and leaves window 2 cleanly closed.
	if err := CloseBoundWindow(ctx2); err != nil {
		t.Fatalf("CloseBoundWindow(ctx2): %v", err)
	}
}

// Regression for da26c975b507: fs.glob with static prefix escaping the workspace
// (e.g. "../shared/*.txt") must check approval against the resolved out-of-workspace
// walk root BEFORE walking, so ModeReadOnly denies and ModeMutating prompts.
func TestFSGlobApprovesResolvedOutOfWorkspaceStaticPrefix(t *testing.T) {
	parent := t.TempDir()
	wsDir := filepath.Join(parent, "project")
	sharedDir := filepath.Join(parent, "shared")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sharedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "local.txt"), []byte("local"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sharedDir, "secret_report.txt"), []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. ModeReadOnly (unconfined): must deny "../shared/*.txt" and brace-expanded "{*.txt,../shared/*.txt}".
	roBuild, err := Build(t.Context(), ParseMustReadOnly(), ApplyOptions{
		TrustMode:      true,
		CompatLegacyFS: true,
		WorkDirs:       []string{wsDir},
		ConfineWorkDir: false,
		Approval:       &approval.Engine{Mode: approval.ModeReadOnly},
	}, nil)
	if err != nil {
		t.Fatalf("Build(ro): %v", err)
	}
	defer roBuild.Close()

	resRO := evalHostcapJS(t, roBuild, t.Context(), `
		const out = {};
		out.local = await glob("*.txt");
		try { await glob("../shared/*.txt"); out.escape = "ALLOWED"; } catch (e) { out.escape = String(e); }
		try { await glob("{*.txt,../shared/*.txt}"); out.brace = "ALLOWED"; } catch (e) { out.brace = String(e); }
		out
	`)
	mRO, _ := resRO.Value.(map[string]any)
	if mRO["escape"] == "ALLOWED" || !strings.Contains(mRO["escape"].(string), "readonly") {
		t.Fatalf("readonly allowed out-of-workspace glob ../shared/*.txt: %#v", mRO["escape"])
	}
	if mRO["brace"] == "ALLOWED" || !strings.Contains(mRO["brace"].(string), "readonly") {
		t.Fatalf("readonly allowed brace-escaped out-of-workspace glob: %#v", mRO["brace"])
	}

	// 2. ModeMutating (unconfined): must prompt with OutOfWorkspace=true before walking "../shared".
	var prompted []approval.Action
	mutBuild, err := Build(t.Context(), ParseMustReadOnly(), ApplyOptions{
		TrustMode:      true,
		CompatLegacyFS: true,
		WorkDirs:       []string{wsDir},
		ConfineWorkDir: false,
		Approval: &approval.Engine{
			Mode: approval.ModeMutating,
			Decider: approval.DeciderFunc(func(_ context.Context, act approval.Action) (approval.Reply, error) {
				prompted = append(prompted, act)
				return approval.Reply{Decision: approval.DenyOnce, Reason: "outside"}, nil
			}),
		},
	}, nil)
	if err != nil {
		t.Fatalf("Build(mut): %v", err)
	}
	defer mutBuild.Close()

	resMut := evalHostcapJS(t, mutBuild, t.Context(), `let r = "ALLOWED"; try { await glob("../shared/*.txt"); } catch (e) { r = String(e); } r`)
	if s, _ := resMut.Value.(string); s == "ALLOWED" {
		t.Fatalf("mutating allowed out-of-workspace glob despite DenyOnce")
	}
	if len(prompted) != 1 || !prompted[0].OutOfWorkspace {
		t.Fatalf("expected 1 OutOfWorkspace=true approval prompt for ../shared, got %+v", prompted)
	}
}

func ParseMustReadOnly() HostCaps {
	return HostCaps{FS: FSRead}
}
