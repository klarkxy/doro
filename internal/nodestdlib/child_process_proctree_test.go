package nodestdlib_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/hostcap/capstate"
	"github.com/klarkxy/doro/internal/nodestdlib"
	"github.com/klarkxy/doro/mode"
)

func TestHelperChildProcTreeParent(t *testing.T) {
	if os.Getenv("DORO_CP_PROCTREE_ROLE") != "parent" {
		return
	}
	pidFile := os.Getenv("DORO_CP_PROCTREE_PID_FILE")
	selfExe, err := os.Executable()
	if err != nil {
		os.Exit(2)
	}
	grand := exec.Command(selfExe, "-test.run=^TestHelperChildProcTreeGrandchild$")
	grand.Env = append(os.Environ(), "DORO_CP_PROCTREE_ROLE=grandchild")
	grand.Stdout = os.Stdout
	grand.Stderr = os.Stderr
	if err := grand.Start(); err != nil {
		os.Exit(3)
	}
	tmp := pidFile + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.Itoa(grand.Process.Pid)), 0o600); err != nil {
		os.Exit(4)
	}
	if err := os.Rename(tmp, pidFile); err != nil {
		os.Exit(5)
	}
	if os.Getenv("DORO_CP_PROCTREE_FLOOD") == "1" {
		chunk := strings.Repeat("X", 4096)
		for range 1000 {
			_, _ = os.Stdout.WriteString(chunk)
		}
	} else if os.Getenv("DORO_CP_PROCTREE_READY") == "1" {
		_, _ = os.Stdout.WriteString("ready\n")
	}
	time.Sleep(30 * time.Second)
	os.Exit(0)
}

func TestHelperChildProcTreeGrandchild(t *testing.T) {
	if os.Getenv("DORO_CP_PROCTREE_ROLE") != "grandchild" {
		return
	}
	time.Sleep(30 * time.Second)
	os.Exit(0)
}

func waitForCPGrandchildPID(t *testing.T, path string, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path)
		if err == nil {
			if pid, parseErr := strconv.Atoi(strings.TrimSpace(string(raw))); parseErr == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for grandchild pid file %q", path)
	return 0
}

func waitForCPPIDExit(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !testPIDAlive(pid) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("grandchild pid %d remained alive after %v", pid, timeout)
}

func jsStringLiteral(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("json.Marshal(%q): %v", s, err)
	}
	return string(b)
}

func newExecSessionForProcTree(t *testing.T) *mode.Session {
	t.Helper()
	b, err := nodestdlib.Build(nodestdlib.Options{
		HostCaps: capstate.HostCaps{Exec: true},
	})
	if err != nil {
		t.Fatalf("nodestdlib.Build: %v", err)
	}
	sess, err := mode.New(b.ApplyModeOptions(mode.Options{}))
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	if err := b.BootstrapSession(context.Background(), sess); err != nil {
		t.Fatalf("BootstrapSession: %v", err)
	}
	return sess
}

func TestChildProcessProcTreeTimeoutOverflowKillAndCancel(t *testing.T) {
	selfExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	tmpDir := t.TempDir()

	t.Run("timeout_direct_and_shell", func(t *testing.T) {
		sess := newExecSessionForProcTree(t)

		// Direct execFile timeout.
		pidFileDirect := filepath.Join(tmpDir, "timeout-direct.pid")
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		res, err := sess.Submit(ctx, mode.Request{
			Code: `
				const cp = require("child_process");
				const env = Object.assign({}, process.env, {
					DORO_CP_PROCTREE_ROLE: "parent",
					DORO_CP_PROCTREE_PID_FILE: ` + jsStringLiteral(t, pidFileDirect) + `,
				});
				const r = cp.spawnSync(` + jsStringLiteral(t, selfExe) + `, ["-test.run=^TestHelperChildProcTreeParent$"], {
					env,
					timeout: 2500,
				});
				return { errCode: r.error ? r.error.code : "", signal: r.signal };
			`,
		})
		if err != nil {
			t.Fatalf("direct timeout Submit: %v", err)
		}
		m := res.Value.(map[string]any)
		if m["errCode"] != "ETIMEDOUT" {
			t.Fatalf("direct timeout errCode = %v, want ETIMEDOUT (%#v)", m["errCode"], m)
		}
		grandPID := waitForCPGrandchildPID(t, pidFileDirect, 2*time.Second)
		waitForCPPIDExit(t, grandPID, 3*time.Second)

		// Shell exec timeout.
		pidFileShell := filepath.Join(tmpDir, "timeout-shell.pid")
		shellCmd := fmt.Sprintf(`"%s" -test.run=^TestHelperChildProcTreeParent$`, selfExe)
		if runtime.GOOS != "windows" {
			shellCmd = fmt.Sprintf(`'%s' -test.run=^TestHelperChildProcTreeParent$`, strings.ReplaceAll(selfExe, "'", `'\''`))
		}
		resShell, err := sess.Submit(ctx, mode.Request{
			Code: `
				const cp = require("child_process");
				const env = Object.assign({}, process.env, {
					DORO_CP_PROCTREE_ROLE: "parent",
					DORO_CP_PROCTREE_PID_FILE: ` + jsStringLiteral(t, pidFileShell) + `,
				});
				const r = cp.spawnSync(` + jsStringLiteral(t, shellCmd) + `, {
					shell: true,
					env,
					timeout: 2500,
				});
				return { errCode: r.error ? r.error.code : "", signal: r.signal };
			`,
		})
		if err != nil {
			t.Fatalf("shell timeout Submit: %v", err)
		}
		ms := resShell.Value.(map[string]any)
		if ms["errCode"] != "ETIMEDOUT" {
			t.Fatalf("shell timeout errCode = %v, want ETIMEDOUT (%#v)", ms["errCode"], ms)
		}
		grandShellPID := waitForCPGrandchildPID(t, pidFileShell, 2*time.Second)
		waitForCPPIDExit(t, grandShellPID, 3*time.Second)
	})

	t.Run("maxBuffer_overflow", func(t *testing.T) {
		sess := newExecSessionForProcTree(t)
		pidFile := filepath.Join(tmpDir, "overflow.pid")
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		var floodStartNano atomic.Int64
		stopPoll := make(chan struct{})
		pollDone := make(chan struct{})
		go func() {
			defer close(pollDone)
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				if _, statErr := os.Stat(pidFile); statErr == nil {
					floodStartNano.Store(time.Now().UnixNano())
					return
				}
				select {
				case <-stopPoll:
					return
				case <-ticker.C:
				}
			}
		}()

		start := time.Now()
		res, err := sess.Submit(ctx, mode.Request{
			Code: `
				const cp = require("child_process");
				const env = Object.assign({}, process.env, {
					DORO_CP_PROCTREE_ROLE: "parent",
					DORO_CP_PROCTREE_PID_FILE: ` + jsStringLiteral(t, pidFile) + `,
					DORO_CP_PROCTREE_FLOOD: "1",
				});
				const r = cp.spawnSync(` + jsStringLiteral(t, selfExe) + `, ["-test.run=^TestHelperChildProcTreeParent$"], {
					env,
					maxBuffer: 1024,
				});
				return { errCode: r.error ? r.error.code : "", signal: r.signal };
			`,
		})
		endTime := time.Now()
		close(stopPoll)
		<-pollDone
		teardownStart := start
		if ns := floodStartNano.Load(); ns > 0 {
			teardownStart = time.Unix(0, ns)
		}
		elapsed := endTime.Sub(teardownStart)
		if err != nil {
			t.Fatalf("maxBuffer Submit: %v", err)
		}
		m := res.Value.(map[string]any)
		if m["errCode"] != "ERR_CHILD_PROCESS_STDIO_MAXBUFFER" {
			t.Fatalf("maxBuffer errCode = %v, want ERR_CHILD_PROCESS_STDIO_MAXBUFFER (%#v)", m["errCode"], m)
		}
		if elapsed >= 2*time.Second {
			t.Errorf("maxBuffer overflow teardown took %v, expected prompt exit without WaitDelay stall", elapsed)
		}
		grandPID := waitForCPGrandchildPID(t, pidFile, 2*time.Second)
		waitForCPPIDExit(t, grandPID, 3*time.Second)
	})

	t.Run("child_kill", func(t *testing.T) {
		sess := newExecSessionForProcTree(t)
		pidFile := filepath.Join(tmpDir, "kill.pid")
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		res, err := sess.Submit(ctx, mode.Request{
			Code: `
				const cp = require("child_process");
				const env = Object.assign({}, process.env, {
					DORO_CP_PROCTREE_ROLE: "parent",
					DORO_CP_PROCTREE_PID_FILE: ` + jsStringLiteral(t, pidFile) + `,
					DORO_CP_PROCTREE_READY: "1",
				});
				return await new Promise((resolve) => {
					const c = cp.spawn(` + jsStringLiteral(t, selfExe) + `, ["-test.run=^TestHelperChildProcTreeParent$"], { env });
					let sent = false;
					const triggerKill = () => {
						if (sent) return;
						sent = true;
						c.kill("SIGTERM");
					};
					const fallback = setTimeout(triggerKill, 10000);
					let buf = "";
					if (c.stdout) {
						c.stdout.on("data", (chunk) => {
							buf += String(chunk);
							if (buf.includes("ready")) {
								clearTimeout(fallback);
								triggerKill();
							}
						});
					}
					c.on("close", (code, sig) => {
						clearTimeout(fallback);
						resolve({ code, sig, killed: c.killed });
					});
				});
			`,
		})
		if err != nil {
			t.Fatalf("child.kill Submit: %v", err)
		}
		m := res.Value.(map[string]any)
		if m["killed"] != true || m["sig"] != "SIGTERM" {
			t.Fatalf("child.kill result = %#v, want killed=true sig=SIGTERM", m)
		}
		grandPID := waitForCPGrandchildPID(t, pidFile, 2*time.Second)
		waitForCPPIDExit(t, grandPID, 3*time.Second)
	})

	t.Run("parent_context_cancel", func(t *testing.T) {
		sess := newExecSessionForProcTree(t)
		pidFile := filepath.Join(tmpDir, "cancel.pid")

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := sess.Submit(ctx, mode.Request{
				Code: `
					const cp = require("child_process");
					const env = Object.assign({}, process.env, {
						DORO_CP_PROCTREE_ROLE: "parent",
						DORO_CP_PROCTREE_PID_FILE: ` + jsStringLiteral(t, pidFile) + `,
					});
					cp.spawnSync(` + jsStringLiteral(t, selfExe) + `, ["-test.run=^TestHelperChildProcTreeParent$"], { env });
					return "done";
				`,
			})
			done <- err
		}()

		grandPID := waitForCPGrandchildPID(t, pidFile, 5*time.Second)
		cancelStart := time.Now()
		cancel()
		select {
		case err := <-done:
			_ = err
		case <-time.After(5 * time.Second):
			t.Fatalf("Submit did not return promptly after parent context cancellation")
		}
		if elapsed := time.Since(cancelStart); elapsed >= 2*time.Second {
			t.Errorf("parent context cancel took %v, expected prompt exit without WaitDelay stall", elapsed)
		}
		waitForCPPIDExit(t, grandPID, 3*time.Second)
	})
}
