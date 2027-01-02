package mcpbridge

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/proctree"
	"github.com/klarkxy/doro/mode"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestHelperMCPStdioServer(t *testing.T) {
	role := os.Getenv("DORO_MCP_TEST_ROLE")
	if role != "server" {
		return
	}
	pidFile := os.Getenv("DORO_MCP_TEST_PID_FILE")
	serverMode := os.Getenv("DORO_MCP_TEST_MODE")

	if serverMode == "echo_and_exit_on_eof" {
		_, _ = os.Stdout.WriteString("ready\n")
		buf := make([]byte, 64)
		for {
			if _, err := os.Stdin.Read(buf); err != nil {
				break
			}
		}
		os.Exit(0)
	}

	selfExe, err := os.Executable()
	if err != nil {
		os.Exit(2)
	}
	grand := exec.Command(selfExe, "-test.run=^TestHelperMCPStdioGrandchild$")
	grand.Env = append(os.Environ(), "DORO_MCP_TEST_ROLE=grandchild")
	// Inherit stdout/stderr just like wrapper-launched MCP workers.
	grand.Stdout = os.Stdout
	grand.Stderr = os.Stderr
	if err := grand.Start(); err != nil {
		os.Exit(3)
	}
	if pidFile != "" {
		tmp := pidFile + ".tmp"
		if err := os.WriteFile(tmp, []byte(strconv.Itoa(grand.Process.Pid)), 0o600); err != nil {
			os.Exit(4)
		}
		if err := os.Rename(tmp, pidFile); err != nil {
			os.Exit(5)
		}
	}

	if serverMode == "hang_handshake" {
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}

	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "test-stdio-mcp",
		Version: "1.0.0",
	}, nil)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "ping",
		Description: "Return pong",
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ map[string]any) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "pong"}},
		}, nil, nil
	})

	_ = srv.Run(context.Background(), &mcp.StdioTransport{})
	if serverMode == "serve_ignore_eof" {
		// Simulate a wrapper that ignores stdin EOF so teardown must escalate
		// via proctree.Stop (SIGTERM -> SIGKILL on Unix, TerminateJobObject on Windows).
		time.Sleep(30 * time.Second)
	}
	os.Exit(0)
}

func TestHelperMCPStdioGrandchild(t *testing.T) {
	if os.Getenv("DORO_MCP_TEST_ROLE") != "grandchild" {
		return
	}
	time.Sleep(30 * time.Second)
	os.Exit(0)
}

func waitForMCPGrandchildPID(t *testing.T, path string, timeout time.Duration) int {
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
	t.Fatalf("timed out waiting for MCP grandchild pid file %q", path)
	return 0
}

func waitForMCPPIDExit(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !testPIDAlive(pid) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("MCP grandchild pid %d remained alive after %v", pid, timeout)
}

func TestMCPBridgeStdioCloseTerminatesGrandchild(t *testing.T) {
	selfExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	prevTD := stdioTerminateDuration
	stdioTerminateDuration = 200 * time.Millisecond
	t.Cleanup(func() { stdioTerminateDuration = prevTD })

	for _, serverMode := range []string{"serve", "serve_ignore_eof"} {
		t.Run(serverMode, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "mcp-grandchild.pid")
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			bridge, err := ConnectMCPBridgeWithOptions(ctx, []MCPServerSpec{
				{
					Name:    "local",
					Command: selfExe,
					Args:    []string{"-test.run=^TestHelperMCPStdioServer$"},
				},
			}, MCPBridgeOptions{
				ChildEnv: func(env []string) []string {
					return append(env,
						"DORO_MCP_TEST_ROLE=server",
						"DORO_MCP_TEST_MODE="+serverMode,
						"DORO_MCP_TEST_PID_FILE="+pidFile,
					)
				},
			})
			if err != nil {
				t.Fatalf("ConnectMCPBridgeWithOptions(%s): %v", serverMode, err)
			}

			grandPID := waitForMCPGrandchildPID(t, pidFile, 5*time.Second)
			if !testPIDAlive(grandPID) {
				_ = bridge.Close()
				t.Fatalf("expected MCP grandchild pid %d to be alive before Close", grandPID)
			}

			// Verify end-to-end tool call works over stdioProcessTransport.
			reg := mode.NewStaticRegistry(nil)
			if err := bridge.Register(reg); err != nil {
				_ = bridge.Close()
				t.Fatalf("bridge.Register: %v", err)
			}
			sess, err := mode.New(mode.Options{Modules: reg})
			if err != nil {
				_ = bridge.Close()
				t.Fatalf("mode.New: %v", err)
			}
			defer sess.Close()
			res, err := sess.Submit(ctx, mode.Request{
				Code: `await require("mcp/local").call("ping", {})`,
			})
			if err != nil {
				_ = bridge.Close()
				t.Fatalf("ping tool call failed: %v", err)
			}
			if res.Value != "pong" {
				_ = bridge.Close()
				t.Fatalf("ping result = %#v, want %q", res.Value, "pong")
			}

			if err := bridge.Close(); err != nil {
				t.Fatalf("bridge.Close(%s) returned error: %v", serverMode, err)
			}
			// Idempotent second Close must also succeed cleanly.
			if err := bridge.Close(); err != nil {
				t.Fatalf("second bridge.Close(%s) returned error: %v", serverMode, err)
			}
			waitForMCPPIDExit(t, grandPID, 3*time.Second)
		})
	}
}

func TestMCPBridgeStdioHandshakeFailureRollbackTerminatesGrandchild(t *testing.T) {
	selfExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	prevTD := stdioTerminateDuration
	stdioTerminateDuration = 200 * time.Millisecond
	t.Cleanup(func() { stdioTerminateDuration = prevTD })

	pidFile := filepath.Join(t.TempDir(), "mcp-rollback-grandchild.pid")
	hangPIDFile := filepath.Join(t.TempDir(), "mcp-hang-grandchild.pid")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Cancel handshake deterministically once both servers have started and
	// spawned their grandchildren, avoiding timing flakes under heavy -race load.
	go func() {
		ticker := time.NewTicker(15 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_, err1 := os.Stat(pidFile)
				_, err2 := os.Stat(hangPIDFile)
				if err1 == nil && err2 == nil {
					cancel()
					return
				}
			}
		}
	}()

	// Launch one healthy stdio server (spawns grandchild) alongside a second server
	// that hangs during handshake until ctx is canceled, triggering rollback teardown.
	callNum := 0
	bridge, err := ConnectMCPBridgeWithOptions(ctx, []MCPServerSpec{
		{
			Name:    "healthy",
			Command: selfExe,
			Args:    []string{"-test.run=^TestHelperMCPStdioServer$"},
		},
		{
			Name:    "hanging",
			Command: selfExe,
			Args:    []string{"-test.run=^TestHelperMCPStdioServer$"},
		},
	}, MCPBridgeOptions{
		ChildEnv: func(env []string) []string {
			callNum++
			if callNum == 1 {
				return append(env,
					"DORO_MCP_TEST_ROLE=server",
					"DORO_MCP_TEST_MODE=serve_ignore_eof",
					"DORO_MCP_TEST_PID_FILE="+pidFile,
				)
			}
			return append(env,
				"DORO_MCP_TEST_ROLE=server",
				"DORO_MCP_TEST_MODE=hang_handshake",
				"DORO_MCP_TEST_PID_FILE="+hangPIDFile,
			)
		},
	})
	if bridge != nil {
		_ = bridge.Close()
		t.Fatalf("expected nil bridge when sibling handshake fails")
	}
	if err == nil {
		t.Fatalf("expected ConnectMCPBridgeWithOptions error on handshake timeout")
	}

	healthyGrandPID := waitForMCPGrandchildPID(t, pidFile, 2*time.Second)
	waitForMCPPIDExit(t, healthyGrandPID, 3*time.Second)

	hangGrandPID := waitForMCPGrandchildPID(t, hangPIDFile, 2*time.Second)
	waitForMCPPIDExit(t, hangGrandPID, 3*time.Second)
}

func TestStdioProcessCloserFastFallbackWithoutActiveReader(t *testing.T) {
	selfExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	pidFile := filepath.Join(t.TempDir(), "mcp-noreader-grandchild.pid")
	cmd := exec.Command(selfExe, "-test.run=^TestHelperMCPStdioServer$")
	cmd.Env = append(os.Environ(),
		"DORO_MCP_TEST_ROLE=server",
		"DORO_MCP_TEST_MODE=hang_handshake",
		"DORO_MCP_TEST_PID_FILE="+pidFile,
	)

	tree, err := proctree.Prepare(cmd, proctree.Options{})
	if err != nil {
		t.Fatalf("proctree.Prepare: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		tree.Close(false)
		t.Fatalf("StdoutPipe: %v", err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = stdout.Close()
		tree.Close(false)
		t.Fatalf("StdinPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		tree.Close(false)
		t.Fatalf("cmd.Start: %v", err)
	}
	if err := tree.AfterStart(); err != nil {
		_ = stdin.Close()
		tree.Close(true)
		_ = cmd.Wait()
		t.Fatalf("tree.AfterStart: %v", err)
	}

	grandPID := waitForMCPGrandchildPID(t, pidFile, 5*time.Second)
	stdoutReader := newEOFNotifyReader(stdout)
	closer := &stdioProcessCloser{
		cmd:               cmd,
		stdin:             stdin,
		stdoutReader:      stdoutReader,
		tree:              tree,
		terminateDuration: 2 * time.Second,
	}

	start := time.Now()
	if err := closer.Close(); err != nil {
		t.Fatalf("closer.Close() returned error: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed >= 1*time.Second {
		t.Fatalf("closer.Close() without active reader took %v, expected fast fallback (< 1s)", elapsed)
	}
	waitForMCPPIDExit(t, grandPID, 3*time.Second)
}

func TestStdioProcessCloserGracefulWaitBetweenReads(t *testing.T) {
	selfExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	cmd := exec.Command(selfExe, "-test.run=^TestHelperMCPStdioServer$")
	cmd.Env = append(os.Environ(),
		"DORO_MCP_TEST_ROLE=server",
		"DORO_MCP_TEST_MODE=echo_and_exit_on_eof",
	)

	tree, err := proctree.Prepare(cmd, proctree.Options{})
	if err != nil {
		t.Fatalf("proctree.Prepare: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		tree.Close(false)
		t.Fatalf("StdoutPipe: %v", err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = stdout.Close()
		tree.Close(false)
		t.Fatalf("StdinPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		tree.Close(false)
		t.Fatalf("cmd.Start: %v", err)
	}
	if err := tree.AfterStart(); err != nil {
		_ = stdin.Close()
		tree.Close(true)
		_ = cmd.Wait()
		t.Fatalf("tree.AfterStart: %v", err)
	}

	stdoutReader := newEOFNotifyReader(stdout)
	// Perform the first Read so the reader has started and received a message,
	// then pause briefly (simulating message handling between two Read calls).
	buf := make([]byte, 32)
	if _, err := stdoutReader.Read(buf); err != nil {
		_ = stdin.Close()
		tree.Close(true)
		_ = cmd.Wait()
		t.Fatalf("initial Read: %v", err)
	}

	// Resume reading after a brief 5ms gap while closer.Close() is invoked.
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		time.Sleep(5 * time.Millisecond)
		for {
			if _, err := stdoutReader.Read(buf); err != nil {
				return
			}
		}
	}()

	closer := &stdioProcessCloser{
		cmd:               cmd,
		stdin:             stdin,
		stdoutReader:      stdoutReader,
		tree:              tree,
		terminateDuration: 500 * time.Millisecond,
	}
	if err := closer.Close(); err != nil {
		t.Fatalf("closer.Close() returned error: %v", err)
	}
	<-readerDone
	if !stdoutReader.isEOF() {
		t.Fatalf("expected stdoutReader to observe EOF gracefully during brief gap between Reads")
	}
}
