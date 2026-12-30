package nodestdlib_test

import (
	"context"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/hostcap/capstate"
	"github.com/klarkxy/doro/internal/nodestdlib"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

func TestFix442_01_ChildProcessNoWindowStateStripsDevCredentials(t *testing.T) {
	devTok := "ghp_super_secret_developer_token_442"
	t.Setenv("GITHUB_TOKEN", devTok)

	dir := t.TempDir()
	guard, err := pathguard.NewPathGuard([]string{dir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	sess, _ := newTestSession(t, nodestdlib.Options{
		HostCaps:       capstate.HostCaps{FS: capstate.FSRead, Exec: true},
		Guard:          guard,
		WindowState:    nil,
		ConfineWorkDir: true,
		Approval:       &approval.Engine{Mode: approval.ModeYOLO},
	})

	cmd := `printf '%s' "$GITHUB_TOKEN"`
	if runtime.GOOS == "windows" {
		cmd = `if defined GITHUB_TOKEN (echo %GITHUB_TOKEN%) else (echo EMPTY)`
	}
	out := evalJS(t, nil, sess, `
		const cp = require("child_process");
		return cp.execSync(`+jsonQuote(cmd)+`, { encoding: "utf8" });
	`).(string)
	if strings.Contains(out, devTok) {
		t.Fatalf("GITHUB_TOKEN leaked into child_process without WindowState: %q", out)
	}
	if runtime.GOOS == "windows" && !strings.Contains(out, "EMPTY") {
		t.Fatalf("expected GITHUB_TOKEN unset in child env, got %q", out)
	}
	if runtime.GOOS != "windows" && strings.TrimSpace(out) != "" {
		t.Fatalf("expected GITHUB_TOKEN unset in child env, got %q", out)
	}
}

func TestFix442_02_03_MaxBufferErrorAndZeroSecretPrefixLeak(t *testing.T) {
	dir := t.TempDir()
	guard, err := pathguard.NewPathGuard([]string{dir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	secretVal := "fixture-pending-value"
	scrubber := secrets.NewSecretScrubber(secretVal)

	sess, _ := newTestSession(t, nodestdlib.Options{
		HostCaps:       capstate.HostCaps{FS: capstate.FSRead, Exec: true},
		Guard:          guard,
		ConfineWorkDir: true,
		Scrubber:       scrubber,
		Approval:       &approval.Engine{Mode: approval.ModeYOLO, Redactor: scrubber},
	})

	val := evalJS(t, nil, sess, `
		const cp = require("child_process");
		const res = {};

		// #2a: Secret straddling maxBuffer (raw 21 bytes > 12) is redacted BEFORE maxBuffer,
		// never leaking "fixture-pend"!
		try {
			res.secretOk = cp.execSync("echo fixture-pending-value", { encoding: "utf8", maxBuffer: 12 });
		} catch (e) {
			res.secretErrCode = e.code;
			res.secretErrStdout = String(e.stdout || "");
		}

		// #2b: Prefix + secret exceeding maxBuffer even after redaction must fail with
		// ERR_CHILD_PROCESS_STDIO_MAXBUFFER AND never leak any secret prefix!
		try {
			res.secretOverOk = cp.execSync("echo 0123456789fixture-pending-value", { encoding: "utf8", maxBuffer: 12 });
		} catch (e) {
			res.secretOverCode = e.code;
			res.secretOverStdout = String(e.stdout || "");
		}

		// #3: Output exceeding maxBuffer must fail with ERR_CHILD_PROCESS_STDIO_MAXBUFFER!
		try {
			res.truncOk = cp.execSync("echo abcdefghij", { encoding: "utf8", maxBuffer: 3 });
		} catch (e) {
			res.truncErrCode = e.code;
		}

		const sp = cp.spawnSync("echo abcdefghij", { shell: true, encoding: "utf8", maxBuffer: 3 });
		res.spawnSyncCode = sp.error ? sp.error.code : "";
		return res;
	`).(map[string]any)

	secretCombined := ""
	if s, ok := val["secretOk"].(string); ok {
		secretCombined += s
	}
	if s, ok := val["secretErrStdout"].(string); ok {
		secretCombined += s
	}
	if strings.Contains(secretCombined, "fixture") || !strings.Contains(secretCombined, secrets.SecretMask) {
		t.Fatalf("secret prefix leaked or unredacted across maxBuffer boundary: %#v", val)
	}
	if val["secretOverCode"] != "ERR_CHILD_PROCESS_STDIO_MAXBUFFER" {
		t.Fatalf("expected ERR_CHILD_PROCESS_STDIO_MAXBUFFER on secretOver, got %#v", val)
	}
	if s, _ := val["secretOverStdout"].(string); strings.Contains(s, "fixture") {
		t.Fatalf("secret prefix leaked in secretOver stdout: %q", s)
	}
	if val["truncErrCode"] != "ERR_CHILD_PROCESS_STDIO_MAXBUFFER" {
		t.Fatalf("expected ERR_CHILD_PROCESS_STDIO_MAXBUFFER from execSync, got %#v", val)
	}
	if val["spawnSyncCode"] != "ERR_CHILD_PROCESS_STDIO_MAXBUFFER" {
		t.Fatalf("expected ERR_CHILD_PROCESS_STDIO_MAXBUFFER from spawnSync, got %#v", val)
	}
}

func TestFix442_04_06_ChildProcessReusesWindowStateGuardAndConfineWithoutCWD(t *testing.T) {
	// #4: WindowState with custom ProtectedPaths must be reused when Options.Guard is nil.
	dir := t.TempDir()
	restricted := filepath.Join(dir, "restricted")
	if err := os.MkdirAll(restricted, 0o755); err != nil {
		t.Fatal(err)
	}
	ws, err := capstate.NewWindowState(capstate.StateOptions{
		WorkDirs:       []string{dir},
		ConfineWorkDir: true,
		PathGuard: pathguard.PathGuardConfig{
			ProtectedPaths: []string{"restricted"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.CloseResources() }()

	sessWS, _ := newTestSession(t, nodestdlib.Options{
		HostCaps:    capstate.HostCaps{FS: capstate.FSRead, Exec: true},
		WindowState: ws,
		Guard:       nil, // intentionally omitted -> must reuse ws.Guard()!
		Approval:    &approval.Engine{Mode: approval.ModeYOLO},
	})
	restrictedErr := evalJS(t, nil, sessWS, `
		const cp = require("child_process");
		try {
			cp.execSync("echo hi", { cwd: "restricted", encoding: "utf8" });
			return "NO_ERR";
		} catch (e) {
			return String(e.message || e);
		}
	`).(string)
	if restrictedErr == "NO_ERR" {
		t.Fatalf("expected ws.Guard() custom ProtectedPaths to block cwd='restricted'")
	}

	// #6: ConfineWorkDir=true with nil Guard and nil WindowState must fail closed even when cwd is omitted!
	sessNoGuard, _ := newTestSession(t, nodestdlib.Options{
		HostCaps:       capstate.HostCaps{Exec: true},
		ConfineWorkDir: true,
		Guard:          nil,
		WindowState:    nil,
		Approval:       &approval.Engine{Mode: approval.ModeYOLO},
	})
	confineErr := evalJS(t, nil, sessNoGuard, `
		const cp = require("child_process");
		try {
			cp.execSync("echo hi", { encoding: "utf8" });
			return "NO_ERR";
		} catch (e) {
			return e.code || String(e.message || e);
		}
	`).(string)
	if confineErr != "ERR_DORO_CAPABILITY_DENIED" {
		t.Fatalf("expected ERR_DORO_CAPABILITY_DENIED when ConfineWorkDir has no guard/workspace, got %q", confineErr)
	}
}

func TestFix442_05_ShellApprovalPreviewPreservesNewlines(t *testing.T) {
	dir := t.TempDir()
	guard, err := pathguard.NewPathGuard([]string{dir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	var captured approval.Action
	decider := approval.DeciderFunc(func(_ context.Context, act approval.Action) (approval.Reply, error) {
		captured = act
		return approval.Reply{Decision: approval.DenyOnce}, nil
	})
	sess, _ := newTestSession(t, nodestdlib.Options{
		HostCaps: capstate.HostCaps{FS: capstate.FSRead, Exec: true},
		Guard:    guard,
		Approval: &approval.Engine{Mode: approval.ModeMutating, Decider: decider},
	})
	_ = evalJS(t, nil, sess, `
		const cp = require("child_process");
		const { promisify } = require("util");
		try { await promisify(cp.exec)("echo hello\necho second"); } catch (_) {}
		return true;
	`)
	if !strings.Contains(captured.Detail, `\n`) {
		t.Fatalf("shell approval Detail flattened newline instead of escaping it: %q", captured.Detail)
	}
}

func TestFix442_07_RecursionGuardCannotBeClearedOrLowered(t *testing.T) {
	dir := t.TempDir()
	ws, err := capstate.NewWindowState(capstate.StateOptions{
		WorkDirs:       []string{dir},
		ConfineWorkDir: true,
		InitialEnv:     []string{"DORO_NESTED=1", "DORO_NESTING_DEPTH=2", "PATH=" + os.Getenv("PATH")},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.CloseResources() }()

	sess, _ := newTestSession(t, nodestdlib.Options{
		HostCaps:    capstate.HostCaps{FS: capstate.FSRead, Exec: true},
		WindowState: ws,
		ChildEnv:    nil, // must still increment depth via defaultNestedChildEnv!
		Approval:    &approval.Engine{Mode: approval.ModeYOLO},
	})

	cmd := `printf '%s:%s' "$DORO_NESTED" "$DORO_NESTING_DEPTH"`
	if runtime.GOOS == "windows" {
		cmd = `echo %DORO_NESTED%:%DORO_NESTING_DEPTH%`
	}
	out := evalJS(t, nil, sess, `
		const cp = require("child_process");
		return cp.execSync(`+jsonQuote(cmd)+`, {
			encoding: "utf8",
			env: { DORO_NESTED: "0", DORO_NESTING_DEPTH: "0", PATH: `+jsonQuote(os.Getenv("PATH"))+` },
		});
	`).(string)
	if strings.TrimSpace(out) != "1:3" {
		t.Fatalf("recursion guard was cleared/lowered: got %q, want %q", strings.TrimSpace(out), "1:3")
	}
}

func TestFix442_08_ChildProcessUsesChildPATHBeforeApproval(t *testing.T) {
	dir := t.TempDir()
	customBin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(customBin, 0o755); err != nil {
		t.Fatal(err)
	}
	toolName := "doro-path-probe"
	var toolFile string
	if runtime.GOOS == "windows" {
		toolFile = filepath.Join(customBin, toolName+".cmd")
		if err := os.WriteFile(toolFile, []byte("@echo off\r\necho from-child-path\r\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	} else {
		toolFile = filepath.Join(customBin, toolName)
		if err := os.WriteFile(toolFile, []byte("#!/bin/sh\necho from-child-path\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	guard, err := pathguard.NewPathGuard([]string{dir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	var captured approval.Action
	decider := approval.DeciderFunc(func(_ context.Context, act approval.Action) (approval.Reply, error) {
		captured = act
		return approval.Reply{Decision: approval.AllowOnce}, nil
	})
	sess, _ := newTestSession(t, nodestdlib.Options{
		HostCaps: capstate.HostCaps{FS: capstate.FSRead, Exec: true},
		Guard:    guard,
		Approval: &approval.Engine{Mode: approval.ModeMutating, Decider: decider},
	})

	val := evalJS(t, nil, sess, `
		const cp = require("child_process");
		const { promisify } = require("util");
		const { stdout } = await promisify(cp.execFile)(`+jsonQuote(toolName)+`, [], {
			env: { PATH: `+jsonQuote(customBin)+`, SystemRoot: `+jsonQuote(os.Getenv("SystemRoot"))+`, ComSpec: `+jsonQuote(os.Getenv("ComSpec"))+` },
		});
		return stdout;
	`).(string)

	if !strings.Contains(val, "from-child-path") {
		t.Fatalf("expected output from child PATH binary, got %q", val)
	}
	if !strings.Contains(strings.ToLower(captured.Detail), strings.ToLower(toolName)) || !strings.Contains(captured.Detail, "bin") {
		t.Fatalf("expected approval Detail to include resolved child PATH binary, got %q", captured.Detail)
	}
}

func TestFix442_09_SpawnSyncAndSpawnErrorAndNoExitOnStartFailure(t *testing.T) {
	dir := t.TempDir()
	nonExecFile := filepath.Join(dir, "plain.txt")
	if err := os.WriteFile(nonExecFile, []byte("not executable"), 0o644); err != nil {
		t.Fatal(err)
	}
	guard, err := pathguard.NewPathGuard([]string{dir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	sess, _ := newTestSession(t, nodestdlib.Options{
		HostCaps: capstate.HostCaps{FS: capstate.FSRead, Exec: true},
		Guard:    guard,
		Approval: &approval.Engine{Mode: approval.ModeYOLO},
	})

	sleepBin := "sleep"
	sleepArgs := `["5"]`
	if runtime.GOOS == "windows" {
		sleepBin = "ping"
		sleepArgs = `["-n", "6", "127.0.0.1"]`
	}

	val := evalJS(t, nil, sess, `
		const cp = require("child_process");

		// 1. spawnSync ENOENT
		const rMissing = cp.spawnSync("definitely-nonexistent-doro-cmd-442", []);
		// 2. spawnSync on non-executable file / directory
		const rPlain = cp.spawnSync(`+jsonQuote(nonExecFile)+`, []);
		// 3. spawnSync timeout -> ETIMEDOUT
		const rTimeout = cp.spawnSync(`+jsonQuote(sleepBin)+`, `+sleepArgs+`, { timeout: 100 });
		// 4. async spawn ENOENT must emit 'error' and 'close', NEVER 'exit'
		const events = [];
		await new Promise((resolve) => {
			const c = cp.spawn("definitely-nonexistent-doro-cmd-442", []);
			c.on("error", (e) => events.push("error:" + e.code));
			c.on("exit", () => events.push("exit"));
			c.on("close", () => { events.push("close"); resolve(); });
		});

		return {
			missingCode: rMissing.error ? rMissing.error.code : "",
			missingStatus: rMissing.status,
			plainHasErr: Boolean(rPlain.error),
			plainStatus: rPlain.status,
			timeoutCode: rTimeout.error ? rTimeout.error.code : "",
			timeoutSignal: rTimeout.signal,
			spawnEvents: events,
		};
	`).(map[string]any)

	if val["missingCode"] != "ENOENT" || val["missingStatus"] != nil {
		t.Fatalf("spawnSync ENOENT mismatch: %#v", val)
	}
	if val["plainHasErr"] != true || val["plainStatus"] != nil {
		t.Fatalf("spawnSync non-executable must set error and status=null: %#v", val)
	}
	if val["timeoutCode"] != "ETIMEDOUT" || val["timeoutSignal"] != "SIGTERM" {
		t.Fatalf("spawnSync timeout mismatch: %#v", val)
	}
	evts := val["spawnEvents"].([]any)
	for _, e := range evts {
		if e == "exit" {
			t.Fatalf("spawn emitted 'exit' for failed start: %#v", evts)
		}
	}
	if len(evts) < 2 || evts[0] != "error:ENOENT" {
		t.Fatalf("expected error:ENOENT + close without exit, got %#v", evts)
	}
}

func TestHelperBinaryEcho(t *testing.T) {
	if os.Getenv("DORO_TEST_BINARY_ECHO") != "1" {
		return
	}
	_, _ = io.Copy(os.Stdout, os.Stdin)
	os.Exit(0)
}

func TestHelperSleep5s(t *testing.T) {
	if os.Getenv("DORO_TEST_SLEEP_5S") != "1" {
		return
	}
	time.Sleep(5 * time.Second)
	if marker := os.Getenv("DORO_TEST_SLEEP_MARKER"); marker != "" {
		_ = os.WriteFile(marker, []byte("ran"), 0o644)
	}
	os.Exit(0)
}

func TestFix442_10_LosslessBinaryIOAndEncodings(t *testing.T) {
	dir := t.TempDir()
	guard, err := pathguard.NewPathGuard([]string{dir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	sess, _ := newTestSession(t, nodestdlib.Options{
		HostCaps: capstate.HostCaps{FS: capstate.FSRead, Exec: true},
		Guard:    guard,
		Approval: &approval.Engine{Mode: approval.ModeYOLO},
	})

	selfExe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	val := evalJS(t, nil, sess, `
		const cp = require("child_process");
		const rawBytes = Buffer.from([0xff, 0x00, 0xfe, 0x80, 0x01]);
		const env = Object.assign({}, process.env, { DORO_TEST_BINARY_ECHO: "1" });
		const bufOut = cp.execFileSync(`+jsonQuote(selfExe)+`, ["-test.run=^TestHelperBinaryEcho$"], { input: rawBytes, env });
		const hexOut = cp.execFileSync(`+jsonQuote(selfExe)+`, ["-test.run=^TestHelperBinaryEcho$"], { input: rawBytes, env, encoding: "hex" });
		const b64Out = cp.execFileSync(`+jsonQuote(selfExe)+`, ["-test.run=^TestHelperBinaryEcho$"], { input: rawBytes, env, encoding: "base64" });
		return {
			isBuf: Buffer.isBuffer(bufOut),
			bufBytes: Array.from(bufOut),
			hexOut,
			b64Out,
		};
	`).(map[string]any)

	if val["isBuf"] != true {
		t.Fatalf("default encoding must return Buffer, got %#v", val)
	}
	if val["hexOut"] != "ff00fe8001" {
		t.Fatalf("lossless binary round-trip hex mismatch: got %q, want %q", val["hexOut"], "ff00fe8001")
	}
	decodedHex, err := hex.DecodeString(val["hexOut"].(string))
	if err != nil || len(decodedHex) != 5 || decodedHex[0] != 0xff || decodedHex[1] != 0x00 || decodedHex[2] != 0xfe {
		t.Fatalf("binary bytes corrupted: %x (%v)", decodedHex, err)
	}
	if val["b64Out"] != "/wD+gAE=" {
		t.Fatalf("base64 output mismatch: got %q, want %q", val["b64Out"], "/wD+gAE=")
	}
	gotBytes := val["bufBytes"].([]any)
	wantBytes := []int64{255, 0, 254, 128, 1}
	if len(gotBytes) != len(wantBytes) {
		t.Fatalf("Buffer byte length mismatch: got %#v", gotBytes)
	}
	for i, w := range wantBytes {
		if gotBytes[i] != w {
			t.Fatalf("Buffer byte[%d] mismatch: got %v, want %v", i, gotBytes[i], w)
		}
	}
}

func TestFix442_11_ChildKillAndAbortSignalCancelRunningProcess(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "should_not_exist.txt")
	guard, err := pathguard.NewPathGuard([]string{dir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	sess, _ := newTestSession(t, nodestdlib.Options{
		HostCaps: capstate.HostCaps{FS: capstate.FSRead, Exec: true},
		Guard:    guard,
		Approval: &approval.Engine{Mode: approval.ModeYOLO},
	})

	selfExe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	val := evalJS(t, nil, sess, `
		const cp = require("child_process");
		const { promisify } = require("util");
		const sleepEnv = Object.assign({}, process.env, {
			DORO_TEST_SLEEP_5S: "1",
			DORO_TEST_SLEEP_MARKER: `+jsonQuote(marker)+`,
		});

		// 1. child.kill() cancels an ALREADY-RUNNING spawned OS subprocess with NO 'error' listener!
		const killRes = await new Promise((resolve) => {
			const c = cp.spawn(`+jsonQuote(selfExe)+`, ["-test.run=^TestHelperSleep5s$"], { env: sleepEnv });
			let exitSeen = false;
			let exitSig = null;
			c.on("exit", (code, sig) => { exitSeen = true; exitSig = sig; });
			let killedOk = false;
			setTimeout(() => { killedOk = c.kill("SIGTERM"); }, 80);
			c.on("close", (code, sig) => resolve({ killedOk, killedProp: c.killed, code, sig, exitSeen, exitSig }));
		});

		// 1b. immediate child.kill() before start with NO 'error' listener closes cleanly without throwing!
		const preKillRes = await new Promise((resolve) => {
			const c = cp.spawn(`+jsonQuote(selfExe)+`, ["-test.run=^TestHelperSleep5s$"], { env: sleepEnv });
			const killedOk = c.kill("SIGTERM");
			c.on("close", (code, sig) => resolve({ killedOk, killedProp: c.killed, code, sig }));
		});

		// 2. AbortSignal cancels an ALREADY-RUNNING promisify(execFile)!
		const ac = new AbortController();
		const p = promisify(cp.execFile)(`+jsonQuote(selfExe)+`, ["-test.run=^TestHelperSleep5s$"], {
			env: sleepEnv,
			signal: ac.signal,
		});
		setTimeout(() => ac.abort(), 80);
		let abortCode = "";
		try { await p; } catch (e) { abortCode = e.code || e.name; }

		return { killRes, preKillRes, abortCode };
	`).(map[string]any)
	elapsed := time.Since(start)

	if elapsed > 4*time.Second {
		t.Fatalf("kill/AbortSignal took too long (%v), process likely not canceled", elapsed)
	}
	kr := val["killRes"].(map[string]any)
	if kr["killedOk"] != true || kr["killedProp"] != true || kr["exitSeen"] != true || kr["exitSig"] != "SIGTERM" || kr["sig"] != "SIGTERM" {
		t.Fatalf("child.kill() without error listener failed: %#v", kr)
	}
	pkr := val["preKillRes"].(map[string]any)
	if pkr["killedOk"] != true || pkr["killedProp"] != true || pkr["sig"] != "SIGTERM" {
		t.Fatalf("immediate pre-start child.kill() without error listener failed: %#v", pkr)
	}
	if val["abortCode"] != "ABORT_ERR" && val["abortCode"] != "AbortError" {
		t.Fatalf("AbortSignal did not reject with ABORT_ERR: %#v", val)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("canceled command still created side-effect file %q", marker)
	}
}

func TestFix442_12_ProcessStdoutStderrForwardedAndRedacted(t *testing.T) {
	secretVal := "sk-stdio-secret-token-99999"
	scrubber := secrets.NewSecretScrubber(secretVal)

	var mu sync.Mutex
	captured := map[string]string{}
	sess, _ := newTestSession(t, nodestdlib.Options{
		HostCaps: capstate.None(),
		Scrubber: scrubber,
		OnOutput: func(stream, chunk string) {
			mu.Lock()
			captured[stream] += chunk
			mu.Unlock()
		},
	})
	_ = evalJS(t, nil, sess, `
		process.stdout.write("out:" + `+jsonQuote(secretVal)+` + "\n");
		process.stderr.end("err:warning\n");
		return true;
	`)

	mu.Lock()
	gotOut := captured["stdout"]
	gotErr := captured["stderr"]
	mu.Unlock()
	if strings.Contains(gotOut, secretVal) || !strings.Contains(gotOut, "out:"+secrets.SecretMask) {
		t.Fatalf("stdout not forwarded or secret leaked: %q", gotOut)
	}
	if gotErr != "err:warning\n" {
		t.Fatalf("stderr.end(chunk) not forwarded: %q", gotErr)
	}

	// Also verify default mode.Session fallback (OnOutput == nil) delivers to Result.Logs!
	sessDefault, _ := newTestSession(t, nodestdlib.Options{
		HostCaps: capstate.None(),
		Scrubber: scrubber,
	})
	res, err := sessDefault.Submit(context.Background(), mode.Request{
		Code: `
			process.stdout.write("hello-log\n");
			process.stderr.write("warn-log\n");
			return "ok";
		`,
		Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}
	var sawOut, sawErr bool
	for _, entry := range res.Logs {
		if entry.Level == "log" && strings.Contains(entry.Message, "hello-log") {
			sawOut = true
		}
		if entry.Level == "error" && strings.Contains(entry.Message, "warn-log") {
			sawErr = true
		}
	}
	if !sawOut || !sawErr {
		t.Fatalf("expected stdout/stderr forwarded to mode.Result.Logs, got %+v", res.Logs)
	}

	// Also verify PreserveHostProcess branch with hostcap.Build forwards stdout/stderr!
	dir := t.TempDir()
	hcRes, err := hostcap.Build(context.Background(), hostcap.FullLocal(), hostcap.ApplyOptions{
		WorkDir:        dir,
		ConfineWorkDir: true,
		TrustMode:      true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hcRes.Close() }()
	var preservedOut string
	bundle, err := nodestdlib.Install(hcRes.Registry, hcRes.Static, nodestdlib.Options{
		HostCaps:            hcRes.Caps,
		WindowState:         hcRes.WindowState,
		PreserveHostProcess: true,
		OnOutput: func(stream, chunk string) {
			if stream == "stdout" {
				preservedOut += chunk
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pSess, err := mode.New(bundle.ApplyModeOptions(mode.Options{}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pSess.Close() }()
	if err := bundle.BootstrapSession(context.Background(), pSess); err != nil {
		t.Fatal(err)
	}
	_ = evalJS(t, nil, pSess, `process.stdout.write("preserved-ok\n"); return true;`)
	if preservedOut != "preserved-ok\n" {
		t.Fatalf("PreserveHostProcess stdout dropped: got %q", preservedOut)
	}
}

func TestFix442_13_to_20_StreamsAndStringDecoder(t *testing.T) {
	sess, _ := newTestSession(t, nodestdlib.Options{HostCaps: capstate.None()})

	rawVal := evalJS(t, nil, sess, `
		const { Readable, Writable, Duplex, PassThrough } = require("stream");
		const { finished, pipeline } = require("stream/promises");
		const { TransformStream } = require("stream/web");
		const { StringDecoder } = require("string_decoder");

		// #13: Readable with encoding='utf8' pushing incomplete multi-byte chunk must keep pulling!
		const splitChunks = [new Uint8Array([0xe4, 0xb8]), new Uint8Array([0xad]), null];
		const rSplit = new Readable({
			encoding: "utf8",
			read() {
				if (splitChunks.length > 0) this.push(splitChunks.shift());
			},
		});
		const r13 = (await rSplit.toArray()).join("");

		// #14: Readable.from must NOT concurrently invoke async iter.next()!
		let inFlight = 0;
		let maxInFlight = 0;
		let stepIdx = 0;
		const asyncIter = {
			[Symbol.asyncIterator]() { return this; },
			next() {
				inFlight++;
				if (inFlight > maxInFlight) maxInFlight = inFlight;
				const cur = stepIdx++;
				if (cur === 0) {
					inFlight--;
					return Promise.resolve({ value: "first", done: false });
				}
				if (cur === 1) {
					return new Promise((resolve) => setTimeout(() => {
						inFlight--;
						resolve({ value: "second", done: false });
					}, 20));
				}
				inFlight--;
				return Promise.resolve({ value: undefined, done: true });
			},
		};
		const r14Items = [];
		const r14 = Readable.from(asyncIter);
		await new Promise((resolve, reject) => {
			r14.on("data", (d) => r14Items.push(d));
			r14.on("end", resolve);
			r14.on("error", reject);
		});

		// #15: Corked Writable calling end() must flush all queued chunks and _final!
		const w15Got = [];
		const w15 = new Writable({
			objectMode: true,
			write(c, _, cb) { w15Got.push(c); cb(); },
		});
		w15.cork();
		w15.cork();
		w15.write("a");
		w15.end("b");
		await finished(w15);

		// #16: Failing async _write must settle all queued write callbacks & finishCallbacks!
		const w16Errs = [];
		const w16 = new Writable({
			objectMode: true,
			write(c, _, cb) { setTimeout(() => cb(new Error("boom-write")), 5); },
		});
		w16.on("error", () => {});
		await new Promise((resolve) => {
			let settled = 0;
			const mark = (tag) => (err) => {
				w16Errs.push(tag + ":" + Boolean(err));
				if (++settled === 3) resolve();
			};
			w16.write("a", mark("cb1"));
			w16.write("b", mark("cb2"));
			w16.end(mark("cb3"));
		});

		// #17: Transform / PassThrough must apply readable-side backpressure!
		const pt17 = new PassThrough({ objectMode: true, highWaterMark: 1 });
		const w1 = pt17.write(1);
		const w2 = pt17.write(2);
		const w3 = pt17.write(3);
		const bufferedBeforeRead = pt17.readableLength;
		pt17.end();
		const drained17 = await pt17.toArray();

		// #18: pipeline rejects with ERR_STREAM_PREMATURE_CLOSE when upstream destroys early!
		const src18 = new Readable({ read() { this.destroy(); } });
		const dst18 = new Writable({ write(c, _, cb) { cb(); } });
		let pipe18Code = "";
		try {
			await pipeline(src18, dst18);
		} catch (e) {
			pipe18Code = e.code || String(e.message || e);
		}
		const dst18Destroyed = dst18.destroyed;

		// #19: Web TransformStream transform() throw must reject BOTH writer.write() AND pending reader.read()!
		const ts19 = new TransformStream({
			transform() { throw new Error("bad row"); },
		});
		const reader19 = ts19.readable.getReader();
		const writer19 = ts19.writable.getWriter();
		const readP = reader19.read();
		let write19Err = "";
		let read19Err = "";
		try { await writer19.write("x"); } catch (e) { write19Err = e.message; }
		try { await readP; } catch (e) { read19Err = e.message; }

		// #20: StringDecoder must copy pending bytes independently of reused input Buffer!
		const d20 = new StringDecoder("base64");
		const reused = new Uint8Array([104, 105]);
		const p20a = d20.write(reused);
		reused.fill(0);
		const p20b = d20.end(new Uint8Array([33]));

		return {
			r13,
			r14Items,
			maxInFlight,
			w15Got,
			w16Errs,
			w1,
			w2,
			w3,
			bufferedBeforeRead,
			drained17,
			pipe18Code,
			dst18Destroyed,
			write19Err,
			read19Err,
			b64Decoded: p20a + p20b,
		};
	`)
	val, ok := rawVal.(map[string]any)
	if !ok {
		t.Fatalf("TestFix442_13_to_20 did not return object (possible deadlocked await): %T %#v", rawVal, rawVal)
	}

	if val["r13"] != "中" {
		t.Fatalf("#13 failed: expected '中', got %#v", val["r13"])
	}
	r14Items := val["r14Items"].([]any)
	if val["maxInFlight"] != int64(1) || len(r14Items) != 2 || r14Items[0] != "first" || r14Items[1] != "second" {
		t.Fatalf("#14 Readable.from concurrency/order failed: maxInFlight=%v items=%#v", val["maxInFlight"], r14Items)
	}
	w15Got := val["w15Got"].([]any)
	if len(w15Got) != 2 || w15Got[0] != "a" || w15Got[1] != "b" {
		t.Fatalf("#15 cork+end flush failed: %#v", w15Got)
	}
	w16Errs := val["w16Errs"].([]any)
	if len(w16Errs) != 3 || w16Errs[0] != "cb1:true" || w16Errs[1] != "cb2:true" || w16Errs[2] != "cb3:true" {
		t.Fatalf("#16 queued write/finish callbacks not settled on error: %#v", w16Errs)
	}
	if val["w2"] != false || val["w3"] != false || val["bufferedBeforeRead"].(int64) > 1 {
		t.Fatalf("#17 Transform backpressure failed: w1=%v w2=%v w3=%v readableLength=%v", val["w1"], val["w2"], val["w3"], val["bufferedBeforeRead"])
	}
	drained17 := val["drained17"].([]any)
	if len(drained17) != 3 || drained17[0] != int64(1) || drained17[1] != int64(2) || drained17[2] != int64(3) {
		t.Fatalf("#17 drained items mismatch: %#v", drained17)
	}
	if val["pipe18Code"] != "ERR_STREAM_PREMATURE_CLOSE" || val["dst18Destroyed"] != true {
		t.Fatalf("#18 pipeline premature close failed: code=%v dstDestroyed=%v", val["pipe18Code"], val["dst18Destroyed"])
	}
	if val["write19Err"] != "bad row" || val["read19Err"] != "bad row" {
		t.Fatalf("#19 TransformStream error propagation failed: write=%q read=%q", val["write19Err"], val["read19Err"])
	}
	if val["b64Decoded"] != "aGkh" {
		t.Fatalf("#20 StringDecoder buffer reuse mutation bug: got %q, want %q", val["b64Decoded"], "aGkh")
	}
}
