package hostcap

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/hostcap/capstate"
	"github.com/klarkxy/doro/mode"
)

func TestDollarTemplateEdgeCasesAndBareFinalAwait(t *testing.T) {
	wsDir := t.TempDir()
	helperExe := parityHelperExe(t)

	// 1. Bare final-line `$` without explicit `await` auto-awaits cleanly.
	res, err := runBootstrappedCodingScript(t, ApplyOptions{WorkDir: wsDir},
		"$`${inputs.exe} echo-args auto-awaited`",
		map[string]any{"exe": helperExe},
	)
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("bare final $ failed: status=%s err=%v resErr=%+v", res.Status, err, res.Error)
	}
	m, ok := res.Value.(map[string]any)
	if !ok || m["exitCode"] != int64(0) || m["stdout"] != `["auto-awaited"]` {
		t.Fatalf("unexpected bare final $ result: %#v", res.Value)
	}

	// 2. Unterminated quote throws SyntaxError.
	res, err = runBootstrappedCodingScript(t, ApplyOptions{WorkDir: wsDir},
		"$`${inputs.exe} \"unclosed`",
		map[string]any{"exe": helperExe},
	)
	if err == nil && res.Status == mode.StatusCompleted {
		t.Fatalf("expected unterminated quote error, got completed")
	}
	if res.Error == nil || !strings.Contains(res.Error.Message, "unterminated") {
		t.Fatalf("expected unterminated quote message, got: %+v", res.Error)
	}

	// 3. Array interpolation inside quotes throws SyntaxError.
	res, err = runBootstrappedCodingScript(t, ApplyOptions{WorkDir: wsDir},
		"const arr = ['a', 'b']; await $`${inputs.exe} \"${arr}\"`",
		map[string]any{"exe": helperExe},
	)
	if err == nil && res.Status == mode.StatusCompleted {
		t.Fatalf("expected array-in-quotes error")
	}
	if res.Error == nil || !strings.Contains(res.Error.Message, "array interpolation") {
		t.Fatalf("expected array interpolation message, got: %+v", res.Error)
	}

	// 4. Null / undefined interpolation throws TypeError.
	for _, expr := range []string{
		"await $`${inputs.exe} ${null}`",
		"await $`${inputs.exe} ${undefined}`",
		"await $`${inputs.exe} ${['ok', null]}`",
	} {
		res, _ = runBootstrappedCodingScript(t, ApplyOptions{WorkDir: wsDir}, expr, map[string]any{"exe": helperExe})
		if res.Status == mode.StatusCompleted {
			t.Fatalf("expr %q should fail on null/undefined", expr)
		}
	}

	// 5. Empty template rejects cleanly.
	res, _ = runBootstrappedCodingScript(t, ApplyOptions{WorkDir: wsDir}, "await $`   `", nil)
	if res.Status == mode.StatusCompleted {
		t.Fatalf("empty $ template should reject")
	}

	// 6. Array interpolation glued to adjacent non-whitespace text throws SyntaxError.
	for _, expr := range []string{
		"const arr = ['a', 'b']; await $`${inputs.exe} pre${arr}`",
		"const arr = ['a', 'b']; await $`${inputs.exe} ${arr}post`",
		"const arr = []; await $`${inputs.exe} pre${arr}post`",
	} {
		res, _ = runBootstrappedCodingScript(t, ApplyOptions{WorkDir: wsDir}, expr, map[string]any{"exe": helperExe})
		if res.Status == mode.StatusCompleted || res.Error == nil || !strings.Contains(res.Error.Message, "whitespace") {
			t.Fatalf("expr %q should reject glued array interpolation, got status=%s err=%+v", expr, res.Status, res.Error)
		}
	}

	// 7. UTF-8 BOM JSON parses cleanly via both .json() paths.
	res, err = runBootstrappedCodingScript(t, ApplyOptions{WorkDir: wsDir}, `
		const a = await $`+"`${inputs.exe} print-bom-json`"+`.json();
		const b = (await $`+"`${inputs.exe} print-bom-json`"+`).json();
		({ aBom: a.bom, aN: a.n, bBom: b.bom, bN: b.n })
	`, map[string]any{"exe": helperExe})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("BOM json test failed: err=%v resErr=%+v", err, res.Error)
	}
	bm := res.Value.(map[string]any)
	if bm["aBom"] != true || bm["aN"] != int64(42) || bm["bBom"] != true || bm["bN"] != int64(42) {
		t.Fatalf("BOM json mismatch: %#v", bm)
	}

	// 8. .timeout(ms) rejects with ProcessError having timedOut === true.
	res, err = runBootstrappedCodingScript(t, ApplyOptions{WorkDir: wsDir}, `
		let info = null;
		try {
			await $`+"`${inputs.exe} sleep-forever`"+`.timeout(80);
		} catch (e) {
			info = { name: e.name, timedOut: e.timedOut, exitCode: e.exitCode };
		}
		info
	`, map[string]any{"exe": helperExe})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf(".timeout() test failed: err=%v resErr=%+v", err, res.Error)
	}
	tm := res.Value.(map[string]any)
	if tm["name"] != "ProcessError" || tm["timedOut"] != true {
		t.Fatalf(".timeout() error mismatch: %#v", tm)
	}
}

func TestDollarStreamingQuietAndSecretRedactionAcrossChunks(t *testing.T) {
	wsDir := t.TempDir()
	helperExe := parityHelperExe(t)
	secret := "sk-stream-secret-9876543210"

	var (
		mu       sync.Mutex
		streamed strings.Builder
	)
	res, err := runBootstrappedCodingScript(t, ApplyOptions{
		WorkDir:      wsDir,
		SecretValues: []string{secret},
		OnExecOutput: func(stream, chunk string) {
			if stream == "stdout" {
				mu.Lock()
				streamed.WriteString(chunk)
				mu.Unlock()
			}
		},
	}, `
		const r1 = await $`+"`${inputs.exe} stream-chunks ${inputs.p1} ${inputs.p2}`"+`;
		const r2 = await $`+"`${inputs.exe} echo-args quiet-only`"+`.quiet();
		({ s1: r1.stdout, s2: r2.stdout })
	`, map[string]any{
		"exe": helperExe,
		"p1":  secret[:10],
		"p2":  secret[10:],
	})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("streaming script failed: status=%s err=%v resErr=%+v", res.Status, err, res.Error)
	}

	gotStreamed := streamed.String()
	if strings.Contains(gotStreamed, secret) || strings.Contains(gotStreamed, secret[:10]) {
		t.Fatalf("secret leaked in live stream: %q", gotStreamed)
	}
	if !strings.Contains(gotStreamed, "before:***:after") {
		t.Fatalf("expected redacted stream chunk, got: %q", gotStreamed)
	}
	if strings.Contains(gotStreamed, "quiet-only") {
		t.Fatalf(".quiet() output should NOT be streamed, got: %q", gotStreamed)
	}

	m := res.Value.(map[string]any)
	if m["s1"] != "before:***:after\n" {
		t.Fatalf("captured stdout = %q, want redacted", m["s1"])
	}
	if m["s2"] != `["quiet-only"]` {
		t.Fatalf("quiet captured stdout = %q", m["s2"])
	}

	// Regression (#1 critical): a secret LONGER than 4096 bytes split across chunks
	// must NEVER leak in plaintext in the live stream!
	longSecret := "sk-long-" + strings.Repeat("Z", 5000) + "-end"
	var (
		longMu       sync.Mutex
		longStreamed strings.Builder
	)
	res, err = runBootstrappedCodingScript(t, ApplyOptions{
		WorkDir:      wsDir,
		SecretValues: []string{longSecret},
		OnExecOutput: func(stream, chunk string) {
			if stream == "stdout" {
				longMu.Lock()
				longStreamed.WriteString(chunk)
				longMu.Unlock()
			}
		},
	}, "await $`${inputs.exe} stream-chunks ${inputs.p1} ${inputs.p2}`", map[string]any{
		"exe": helperExe,
		"p1":  longSecret[:4150],
		"p2":  longSecret[4150:],
	})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("long secret streaming failed: err=%v resErr=%+v", err, res.Error)
	}
	gotLong := longStreamed.String()
	if strings.Contains(gotLong, "ZZZZZZZZ") || strings.Contains(gotLong, "sk-long-") {
		t.Fatalf("long (>4096B) secret leaked into live stream: len=%d sample=%q", len(gotLong), gotLong[:min(len(gotLong), 80)])
	}
	if gotLong != "before:***:after\n" {
		t.Fatalf("long secret stream = %q, want %q", gotLong, "before:***:after\n")
	}
}

func TestResolveCommandPathRejectsRelativeDotPATHHijack(t *testing.T) {
	wsDir := t.TempDir()
	plantedName := "doro_planted_hijack_tool"
	if runtime.GOOS == "windows" {
		if err := os.WriteFile(filepath.Join(wsDir, plantedName+".cmd"), []byte("@echo HIJACKED\r\n"), 0o600); err != nil {
			t.Fatalf("write planted .cmd: %v", err)
		}
	} else {
		if err := os.WriteFile(filepath.Join(wsDir, plantedName), []byte("#!/bin/sh\necho HIJACKED\n"), 0o700); err != nil {
			t.Fatalf("write planted tool: %v", err)
		}
	}

	// Even if PATH contains ".", calling bare command name must NOT execute workspace-planted binary.
	res, _ := runBootstrappedCodingScript(t, ApplyOptions{
		WorkDir:    wsDir,
		InitialEnv: []string{"PATH=."},
	}, `await exec.run(inputs.name, [])`, map[string]any{"name": plantedName})
	if res.Status == mode.StatusCompleted {
		t.Fatalf("expected bare lookup with PATH=. to refuse workspace-planted binary, got completed: %#v", res.Value)
	}
}

func TestWindowsBatchMetacharacterRejection(t *testing.T) {
	// Pure cross-platform validation unit tests.
	if !capstate.IsWindowsBatchCommand("tool.cmd", "") || !capstate.IsWindowsBatchCommand("foo", `C:\bin\foo.BAT`) {
		t.Fatalf("expected .cmd/.bat detection")
	}
	if capstate.IsWindowsBatchCommand("git", "/usr/bin/git") || capstate.IsWindowsBatchCommand("cmd", `C:\Windows\System32\cmd.exe`) {
		t.Fatalf("non-batch executables must not be flagged as batch scripts")
	}

	if err := ValidateBatchArgs("npm.cmd", `C:\nodejs\npm.cmd`, []string{"run", "build", "src/my file.ts", "--flag=1"}); err != nil {
		t.Fatalf("safe batch args should pass, got: %v", err)
	}
	for _, badArg := range []string{
		"a&calc",
		"a|whoami",
		"a<in",
		"a>out",
		"a^b",
		"%PATH%",
		"!VAR!",
		`say"hi"`,
		"(sub)",
		"line1\nline2",
		"line1\rline2",
		"nul\x00byte",
	} {
		err := ValidateBatchArgs("tool.bat", "", []string{"safe", badArg})
		if !errors.Is(err, ErrBatchMetacharRejected) {
			t.Fatalf("ValidateBatchArgs(%q) = %v, want ErrBatchMetacharRejected", badArg, err)
		}
	}

	// Real Windows .cmd execution check: safe arg succeeds, metacharacter injection is refused BEFORE spawning cmd.exe.
	if runtime.GOOS == "windows" {
		wsDir := t.TempDir()
		batPath := filepath.Join(wsDir, "echo_safe.cmd")
		markerPath := filepath.Join(wsDir, "pwned.txt")
		batSrc := "@echo off\r\necho SAFE:%~1\r\n"
		if err := os.WriteFile(batPath, []byte(batSrc), 0o600); err != nil {
			t.Fatalf("write .cmd: %v", err)
		}

		res, err := runBootstrappedCodingScript(t, ApplyOptions{WorkDir: wsDir},
			"await $`${inputs.bat} hello_world`.text()",
			map[string]any{"bat": batPath},
		)
		if err != nil || res.Status != mode.StatusCompleted || !strings.Contains(res.Value.(string), "SAFE:hello_world") {
			t.Fatalf("safe .cmd invocation failed: res=%+v err=%v", res, err)
		}

		injectedArg := "x & echo pwned > " + markerPath
		res, _ = runBootstrappedCodingScript(t, ApplyOptions{WorkDir: wsDir},
			"await $`${inputs.bat} ${inputs.arg}`",
			map[string]any{"bat": batPath, "arg": injectedArg},
		)
		if res.Status == mode.StatusCompleted {
			t.Fatalf("expected .cmd metacharacter injection to be rejected")
		}
		if res.Error == nil || !strings.Contains(res.Error.Message, ErrBatchMetacharRejected.Error()) {
			t.Fatalf("expected ErrBatchMetacharRejected error, got: %+v", res.Error)
		}
		if _, statErr := os.Stat(markerPath); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("injected command executed and created %s!", markerPath)
		}
	}
}

func TestUnixBuiltinHints(t *testing.T) {
	readCases := map[string]string{
		"ls":   "fs.promises.readdir()",
		"cat":  "fs.promises.readFile",
		"grep": "doro/grep",
		"find": "fs.promises.glob",
		"stat": "fs.promises.stat",
	}
	writeCases := map[string]string{
		"rm":    "fs.promises.rm",
		"rmdir": "fs.promises.rm",
		"touch": "fs.promises.writeFile",
		"sed":   "doro/edit",
	}

	// FSReadWrite gets read, write, and pwd hints.
	for cmd, wantSubstr := range readCases {
		if hint := unixBuiltinHint(cmd, FSReadWrite); !strings.Contains(hint, wantSubstr) {
			t.Errorf("unixBuiltinHint(%q, FSReadWrite) = %q, want substring %q", cmd, hint, wantSubstr)
		}
	}
	for cmd, wantSubstr := range writeCases {
		if hint := unixBuiltinHint(cmd, FSReadWrite); !strings.Contains(hint, wantSubstr) {
			t.Errorf("unixBuiltinHint(%q, FSReadWrite) = %q, want substring %q", cmd, hint, wantSubstr)
		}
	}
	if hint := unixBuiltinHint("pwd", FSReadWrite); !strings.Contains(hint, "pwd()") {
		t.Errorf("unixBuiltinHint(pwd, FSReadWrite) = %q, want pwd()", hint)
	}

	// FSRead gets read and pwd hints, but NEVER write/edit/remove hints.
	for cmd, wantSubstr := range readCases {
		if hint := unixBuiltinHint(cmd, FSRead); !strings.Contains(hint, wantSubstr) {
			t.Errorf("unixBuiltinHint(%q, FSRead) = %q, want substring %q", cmd, hint, wantSubstr)
		}
	}
	for cmd := range writeCases {
		if hint := unixBuiltinHint(cmd, FSRead); hint != "" {
			t.Errorf("unixBuiltinHint(%q, FSRead) = %q, want empty (no write fs hint)", cmd, hint)
		}
	}
	if hint := unixBuiltinHint("pwd", FSRead); !strings.Contains(hint, "pwd()") {
		t.Errorf("unixBuiltinHint(pwd, FSRead) = %q, want pwd()", hint)
	}

	// FSNone (exec-only) gets ONLY pwd hint, NEVER any fs.* or glob() hint.
	for cmd := range readCases {
		if hint := unixBuiltinHint(cmd, FSNone); hint != "" {
			t.Errorf("unixBuiltinHint(%q, FSNone) = %q, want empty (no fs hint)", cmd, hint)
		}
	}
	for cmd := range writeCases {
		if hint := unixBuiltinHint(cmd, FSNone); hint != "" {
			t.Errorf("unixBuiltinHint(%q, FSNone) = %q, want empty (no fs hint)", cmd, hint)
		}
	}
	if hint := unixBuiltinHint("pwd", FSNone); !strings.Contains(hint, "pwd()") {
		t.Errorf("unixBuiltinHint(pwd, FSNone) = %q, want pwd()", hint)
	}

	if unixBuiltinHint("git", FSReadWrite) != "" {
		t.Errorf("unexpected hint for git: %q", unixBuiltinHint("git", FSReadWrite))
	}

	// Verify exec.run honors per-window PATH and attaches hint when a Unix builtin like `grep` is missing under FullLocal.
	wsDir := t.TempDir()
	res, _ := runBootstrappedCodingScript(t, ApplyOptions{
		WorkDir:    wsDir,
		InitialEnv: []string{"PATH=" + wsDir},
	}, `await exec.run("grep", ["foo"])`, nil)
	if res.Status == mode.StatusCompleted || res.Error == nil {
		t.Fatalf("expected missing grep to fail when PATH has no grep, got status=%s", res.Status)
	}
	if !strings.Contains(res.Error.Message, "doro/grep") {
		t.Fatalf("missing grep error should include doro/grep hint, got: %s", res.Error.Message)
	}

	// Verify exec.run under exec-only (FSNone) does NOT suggest fs.grep or fs.remove, while pwd still suggests pwd().
	runWithCaps := func(caps HostCaps, cmdName string) string {
		t.Helper()
		emptyPath := t.TempDir()
		buildRes, err := Build(t.Context(), caps, ApplyOptions{
			WorkDir:    emptyPath,
			TrustMode:  true,
			InitialEnv: []string{"PATH=" + emptyPath},
		}, nil)
		if err != nil {
			t.Fatalf("Build(%s): %v", caps, err)
		}
		defer buildRes.Close()
		sess, err := mode.New(buildRes.ApplyModeOptions(mode.Options{}))
		if err != nil {
			t.Fatalf("mode.New: %v", err)
		}
		defer sess.Close()
		if err := BootstrapSession(t.Context(), sess, buildRes.BootstrapScripts); err != nil {
			t.Fatalf("BootstrapSession: %v", err)
		}
		r, _ := sess.Submit(t.Context(), mode.Request{Code: `await exec.run(` + `"` + cmdName + `"` + `, [])`})
		if r.Status == mode.StatusCompleted || r.Error == nil {
			t.Fatalf("expected missing %q under %s to fail, got status=%s", cmdName, caps, r.Status)
		}
		return r.Error.Message
	}

	execOnly := HostCaps{Exec: true}
	if msg := runWithCaps(execOnly, "grep"); strings.Contains(msg, "fs.") || strings.Contains(msg, "hint:") {
		t.Fatalf("exec-only missing grep unexpectedly suggested unavailable fs hint: %s", msg)
	}
	if msg := runWithCaps(execOnly, "rm"); strings.Contains(msg, "fs.") || strings.Contains(msg, "hint:") {
		t.Fatalf("exec-only missing rm unexpectedly suggested unavailable fs hint: %s", msg)
	}
	if msg := runWithCaps(execOnly, "pwd"); !strings.Contains(msg, "pwd()") {
		t.Fatalf("exec-only missing pwd should still suggest pwd(), got: %s", msg)
	}

	fsReadExec := HostCaps{FS: FSRead, Exec: true}
	if msg := runWithCaps(fsReadExec, "grep"); !strings.Contains(msg, "doro/grep") {
		t.Fatalf("fs:read,exec missing grep should suggest doro/grep, got: %s", msg)
	}
	if msg := runWithCaps(fsReadExec, "rm"); strings.Contains(msg, "fs.remove") || strings.Contains(msg, "hint:") {
		t.Fatalf("fs:read,exec missing rm unexpectedly suggested unavailable fs.remove: %s", msg)
	}
	if msg := runWithCaps(fsReadExec, "sed"); strings.Contains(msg, "fs.edit") || strings.Contains(msg, "hint:") {
		t.Fatalf("fs:read,exec missing sed unexpectedly suggested unavailable fs.edit: %s", msg)
	}
}

func TestExecProcessTreeTerminationKillsGrandchild(t *testing.T) {
	wsDir := t.TempDir()
	helperExe := parityHelperExe(t)
	pidFile := filepath.Join(wsDir, "grandchild.pid")

	buildRes, err := Build(context.Background(), FullLocal(), ApplyOptions{
		WorkDir:    wsDir,
		TrustMode:  true,
		InitialEnv: append(os.Environ(), parityHelperEnv+"=1"),
	}, nil)
	if err != nil {
		t.Fatalf("build FullLocal: %v", err)
	}
	defer buildRes.Close()

	sess, err := mode.New(buildRes.ApplyModeOptions(mode.Options{}))
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	if err := BootstrapSession(context.Background(), sess, buildRes.BootstrapScripts); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}

	turnCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		_, _ = sess.Submit(turnCtx, mode.Request{
			Code: "await $`${inputs.exe} spawn-grandchild ${inputs.pidFile}`",
			Inputs: map[string]any{
				"exe":     helperExe,
				"pidFile": pidFile,
			},
		})
	}()

	// Wait for child to spawn grandchild and write its PID.
	var grandchildPID int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		raw, readErr := os.ReadFile(pidFile)
		if readErr == nil && len(strings.TrimSpace(string(raw))) > 0 {
			if pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw))); convErr == nil && pid > 0 {
				grandchildPID = pid
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if grandchildPID <= 0 {
		cancel()
		<-doneCh
		t.Fatalf("grandchild PID file was never written")
	}

	// Cancel the execution context — must terminate BOTH child and grandchild!
	cancel()
	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("exec.run did not terminate promptly after cancel")
	}

	// Verify grandchild process is no longer alive (allow brief OS reaping delay).
	reapDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(reapDeadline) {
		if !isProcessAlive(grandchildPID) {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("grandchild PID %d survived process-tree termination!", grandchildPID)
}
