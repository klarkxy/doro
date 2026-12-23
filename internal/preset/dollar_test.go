package preset

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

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
}

func TestWindowsBatchMetacharacterRejection(t *testing.T) {
	// Pure cross-platform validation unit tests.
	if !IsWindowsBatchCommand("tool.cmd", "") || !IsWindowsBatchCommand("foo", `C:\bin\foo.BAT`) {
		t.Fatalf("expected .cmd/.bat detection")
	}
	if IsWindowsBatchCommand("git", "/usr/bin/git") || IsWindowsBatchCommand("cmd", `C:\Windows\System32\cmd.exe`) {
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
		if _, statErr := os.Stat(markerPath); !os.IsNotExist(statErr) {
			t.Fatalf("injected command executed and created %s!", markerPath)
		}
	}
}

func TestUnixBuiltinHints(t *testing.T) {
	cases := map[string]string{
		"ls":   "fs.list()",
		"cat":  "fs.read",
		"grep": "fs.grep",
		"find": "glob",
		"rm":   "fs.remove",
		"pwd":  "pwd()",
		"sed":  "fs.edit",
		"stat": "fs.stat",
	}
	for cmd, wantSubstr := range cases {
		hint := unixBuiltinHint(cmd)
		if !strings.Contains(hint, wantSubstr) {
			t.Errorf("unixBuiltinHint(%q) = %q, want substring %q", cmd, hint, wantSubstr)
		}
	}
	if unixBuiltinHint("git") != "" {
		t.Errorf("unexpected hint for git: %q", unixBuiltinHint("git"))
	}

	// Verify exec.run honors per-window PATH and attaches hint when a Unix builtin like `grep` is missing.
	wsDir := t.TempDir()
	res, _ := runBootstrappedCodingScript(t, ApplyOptions{
		WorkDir:    wsDir,
		InitialEnv: []string{"PATH=" + wsDir},
	}, `await exec.run("grep", ["foo"])`, nil)
	if res.Status == mode.StatusCompleted || res.Error == nil {
		t.Fatalf("expected missing grep to fail when PATH has no grep, got status=%s", res.Status)
	}
	if !strings.Contains(res.Error.Message, "fs.grep") {
		t.Fatalf("missing grep error should include fs.grep hint, got: %s", res.Error.Message)
	}
}

func TestExecProcessTreeTerminationKillsGrandchild(t *testing.T) {
	wsDir := t.TempDir()
	helperExe := parityHelperExe(t)
	pidFile := filepath.Join(wsDir, "grandchild.pid")

	reg := NewRegistry()
	if err := reg.Register(NewCodingPreset()); err != nil {
		t.Fatalf("register coding: %v", err)
	}
	buildRes, err := reg.Build(context.Background(), []string{CodingPresetName}, ApplyOptions{
		WorkDir:    wsDir,
		TrustMode:  true,
		InitialEnv: append(os.Environ(), parityHelperEnv+"=1"),
	}, nil)
	if err != nil {
		t.Fatalf("build preset: %v", err)
	}
	defer buildRes.Close()

	sess, err := mode.New(mode.Options{Modules: buildRes.Registry})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	if err := BootstrapCodingSession(context.Background(), sess); err != nil {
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
