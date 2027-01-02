package bgproc_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/bgproc"
	"github.com/klarkxy/doro/internal/secrets"
)

// TestBGProcHelper acts as a zero-dependency cross-platform subprocess fixture
// when invoked with BGPROC_HELPER_MODE set in its environment.
func TestBGProcHelper(t *testing.T) {
	mode := os.Getenv("BGPROC_HELPER_MODE")
	if mode == "" {
		return
	}

	switch mode {
	case "sleeper":
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
		<-sigCh
		os.Exit(0)

	case "split_utf8":
		// Write multi-byte UTF-8 runes 1 byte at a time across separate Write calls.
		payload := []byte("你好世界🚀完成\n")
		for _, b := range payload {
			_, _ = os.Stdout.Write([]byte{b})
			time.Sleep(2 * time.Millisecond)
		}
		os.Exit(0)

	case "dev_server":
		var childCmd *exec.Cmd
		childPID := 0
		if os.Getenv("BGPROC_SPAWN_CHILD") == "1" {
			childCmd = exec.Command(os.Args[0], "-test.run=^TestBGProcHelper$")
			childCmd.Env = append(os.Environ(), "BGPROC_HELPER_MODE=sleeper", "BGPROC_SPAWN_CHILD=0")
			if err := childCmd.Start(); err != nil {
				fmt.Fprintf(os.Stderr, "spawn child failed: %v\n", err)
				os.Exit(2)
			}
			childPID = childCmd.Process.Pid
			if pidFile := os.Getenv("BGPROC_CHILD_PID_FILE"); pidFile != "" {
				_ = os.WriteFile(pidFile, []byte(strconv.Itoa(childPID)+"\n"), 0o644)
			}
			fmt.Printf("CHILD_PID=%d\n", childPID)
		}

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			fmt.Fprintf(os.Stderr, "listen failed: %v\n", err)
			os.Exit(2)
		}
		mux := http.NewServeMux()
		mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
			fmt.Printf("REQ %s\n", r.URL.Path)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		})
		srv := &http.Server{Handler: mux}
		fmt.Printf("READY addr=%s\n", ln.Addr().String())
		_ = os.Stdout.Sync()

		go func() { _ = srv.Serve(ln) }()

		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
		<-sigCh
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_ = srv.Shutdown(ctx)
		cancel()
		if childCmd != nil {
			_ = childCmd.Process.Kill()
			_ = childCmd.Wait()
		}
		os.Exit(0)

	case "flood_logs":
		line := strings.Repeat("A", 120)
		for i := 0; i < 400; i++ {
			fmt.Printf("line-%04d %s\n", i, line)
		}
		os.Exit(0)

	case "early_exit":
		fmt.Println("booting...")
		fmt.Fprintln(os.Stderr, "fatal: missing config")
		os.Exit(42)

	case "slow_no_ready":
		fmt.Println("starting slowly...")
		time.Sleep(30 * time.Second)
		os.Exit(0)

	case "secret_echo":
		tok := os.Getenv("BGPROC_TEST_SECRET")
		mask := os.Getenv("BGPROC_TEST_MASK_SECRET")
		// Split secret deliberately across two writes!
		mid := len(tok) / 2
		_, _ = os.Stdout.Write([]byte("prefix=" + tok[:mid]))
		time.Sleep(10 * time.Millisecond)
		_, _ = os.Stdout.Write([]byte(tok[mid:] + "\n"))
		// Cascading "***" mask secret test.
		if mask != "" {
			_, _ = os.Stderr.Write([]byte("cascade=" + mask + "\n"))
		}
		os.Exit(0)

	case "cascade_no_newline":
		// Emit a newline-less payload containing inner secret ("12345678") wrapped
		// inside outer cascading secret ("abcd***efgh") split 1 byte at a time!
		payload := []byte(strings.Repeat("p", 80) + "abcd12345678efgh" + strings.Repeat("q", 20))
		for _, b := range payload {
			_, _ = os.Stdout.Write([]byte{b})
			time.Sleep(1 * time.Millisecond)
		}
		os.Exit(0)

	case "multi_chunks":
		for i := 0; i < 6; i++ {
			fmt.Printf("chunk-%d-abcdefghij\n", i)
			_ = os.Stdout.Sync()
			time.Sleep(15 * time.Millisecond)
		}
		os.Exit(0)

	case "echo_env":
		fmt.Printf("VAL=%s\n", os.Getenv("BGPROC_ECHO_VAL"))
		os.Exit(0)

	default:
		os.Exit(3)
	}
}

func helperSpec(mode string, extraEnv ...string) bgproc.StartSpec {
	env := append([]string{}, os.Environ()...)
	env = append(env, "BGPROC_HELPER_MODE="+mode)
	env = append(env, extraEnv...)
	return bgproc.StartSpec{
		Command:        os.Args[0],
		DisplayCommand: "helper-" + mode,
		Args:           []string{"-test.run=^TestBGProcHelper$"},
		Env:            env,
	}
}

func waitUntilDead(t *testing.T, pids []int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		var alive []int
		for _, pid := range pids {
			if pid > 0 && testPIDAlivePlatform(pid) {
				alive = append(alive, pid)
			}
		}
		if len(alive) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("orphan processes still alive after %s: pids=%v", timeout, alive)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestManager_SplitUTF8MultibyteChunks(t *testing.T) {
	mgr := bgproc.NewManager(1, 4, nil)
	t.Cleanup(func() { _ = mgr.CloseAll(time.Second) })

	info, err := mgr.Start(context.Background(), helperSpec("split_utf8"))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	exited, timedOut, err := mgr.WaitExit(context.Background(), info.ID, 5*time.Second)
	if err != nil || timedOut {
		t.Fatalf("WaitExit: err=%v timedOut=%v", err, timedOut)
	}
	if exited.Status != bgproc.StateExited || exited.ExitCode == nil || *exited.ExitCode != 0 {
		t.Fatalf("unexpected exit info: %+v", exited)
	}

	logs, err := mgr.Logs(info.ID, bgproc.LogsOptions{Stream: "stdout"})
	if err != nil {
		t.Fatalf("Logs: %v", err)
	}
	var got strings.Builder
	for _, ch := range logs.Chunks {
		got.WriteString(ch.Text)
	}
	const want = "你好世界🚀完成\n"
	if got.String() != want {
		t.Fatalf("split UTF-8 logs = %q, want %q", got.String(), want)
	}
}

func TestManager_DevServerWaitReadyLogTCPHTTPAndProcessTreeReap(t *testing.T) {
	t.Run("stop_reaps_child_tree", func(t *testing.T) {
		mgr := bgproc.NewManager(1, 4, nil)
		t.Cleanup(func() { _ = mgr.CloseAll(time.Second) })

		pidFile := filepath.Join(t.TempDir(), "child.pid")
		info, err := mgr.Start(context.Background(), helperSpec(
			"dev_server",
			"BGPROC_SPAWN_CHILD=1",
			"BGPROC_CHILD_PID_FILE="+pidFile,
		))
		if err != nil {
			t.Fatalf("Start: %v", err)
		}

		// 1. WaitReady by regex on stdout.
		wr, err := mgr.WaitReady(context.Background(), info.ID, bgproc.WaitReadyOptions{
			Regex:   `READY addr=127\.0\.0\.1:\d+`,
			Stream:  "stdout",
			Timeout: 10 * time.Second,
		})
		if err != nil || !wr.Ready || wr.TimedOut {
			t.Fatalf("WaitReady regex failed: res=%+v err=%v", wr, err)
		}
		addr := strings.TrimPrefix(wr.Matched, "READY addr=")
		_, portStr, err := net.SplitHostPort(addr)
		if err != nil {
			t.Fatalf("SplitHostPort(%q): %v", addr, err)
		}
		port, err := strconv.Atoi(portStr)
		if err != nil {
			t.Fatalf("Atoi(%q): %v", portStr, err)
		}

		// 2. WaitReady by loopback TCP port.
		wrPort, err := mgr.WaitReady(context.Background(), info.ID, bgproc.WaitReadyOptions{
			Port:    port,
			Timeout: 5 * time.Second,
		})
		if err != nil || !wrPort.Ready {
			t.Fatalf("WaitReady port failed: res=%+v err=%v", wrPort, err)
		}

		// 3. WaitReady by loopback HTTP URL.
		wrURL, err := mgr.WaitReady(context.Background(), info.ID, bgproc.WaitReadyOptions{
			URL:     "http://" + addr + "/healthz",
			Timeout: 5 * time.Second,
		})
		if err != nil || !wrURL.Ready || wrURL.Matched != "http:200" {
			t.Fatalf("WaitReady URL failed: res=%+v err=%v", wrURL, err)
		}

		// Verify child helper PID exists and is alive before Stop.
		rawPID, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatalf("read child pid file: %v", err)
		}
		childPID, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
		if err != nil || childPID <= 0 {
			t.Fatalf("invalid child PID %q: %v", string(rawPID), err)
		}
		if !testPIDAlivePlatform(info.PID) || !testPIDAlivePlatform(childPID) {
			t.Fatalf("expected parent (%d) and child (%d) to be alive before Stop", info.PID, childPID)
		}

		// Stop must kill BOTH parent and spawned child helper (0 orphans).
		stopped, err := mgr.Stop(context.Background(), info.ID, 500*time.Millisecond)
		if err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if stopped.Status != bgproc.StateStopped {
			t.Fatalf("Status after Stop = %q, want %q", stopped.Status, bgproc.StateStopped)
		}
		waitUntilDead(t, []int{info.PID, childPID}, 4*time.Second)

		// Stop is idempotent.
		stopped2, err := mgr.Stop(context.Background(), info.ID, 500*time.Millisecond)
		if err != nil || stopped2.Status != bgproc.StateStopped {
			t.Fatalf("second Stop: info=%+v err=%v", stopped2, err)
		}
	})

	t.Run("closeall_reaps_child_tree_and_is_idempotent", func(t *testing.T) {
		mgr := bgproc.NewManager(2, 4, nil)
		pidFile := filepath.Join(t.TempDir(), "child2.pid")
		info, err := mgr.Start(context.Background(), helperSpec(
			"dev_server",
			"BGPROC_SPAWN_CHILD=1",
			"BGPROC_CHILD_PID_FILE="+pidFile,
		))
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		wr, err := mgr.WaitReady(context.Background(), info.ID, bgproc.WaitReadyOptions{
			Pattern: "READY addr=",
			Timeout: 10 * time.Second,
		})
		if err != nil || !wr.Ready {
			t.Fatalf("WaitReady: res=%+v err=%v", wr, err)
		}
		rawPID, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatalf("read child pid file: %v", err)
		}
		childPID, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
		if err != nil {
			t.Fatalf("parse child PID: %v", err)
		}

		if err := mgr.CloseAll(500 * time.Millisecond); err != nil {
			t.Fatalf("CloseAll: %v", err)
		}
		waitUntilDead(t, []int{info.PID, childPID}, 4*time.Second)

		// Second CloseAll is idempotent; subsequent Start/Status fail with ErrManagerClosed.
		if err := mgr.CloseAll(500 * time.Millisecond); err != nil {
			t.Fatalf("second CloseAll: %v", err)
		}
		if _, err := mgr.Status(info.ID); !errors.Is(err, bgproc.ErrManagerClosed) {
			t.Fatalf("Status after CloseAll err = %v, want ErrManagerClosed", err)
		}
		if _, err := mgr.Start(context.Background(), helperSpec("early_exit")); !errors.Is(err, bgproc.ErrManagerClosed) {
			t.Fatalf("Start after CloseAll err = %v, want ErrManagerClosed", err)
		}
	})
}

func TestManager_WaitReadyTimeoutDoesNotStopProcess(t *testing.T) {
	mgr := bgproc.NewManager(1, 4, nil)
	t.Cleanup(func() { _ = mgr.CloseAll(time.Second) })

	info, err := mgr.Start(context.Background(), helperSpec("slow_no_ready"))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	// Wait for first line so we know process is definitely running.
	first, err := mgr.WaitReady(context.Background(), info.ID, bgproc.WaitReadyOptions{
		Pattern: "starting slowly",
		Timeout: 5 * time.Second,
	})
	if err != nil || !first.Ready {
		t.Fatalf("initial WaitReady: res=%+v err=%v", first, err)
	}

	// Now wait for a pattern that never arrives with short timeout.
	wr, err := mgr.WaitReady(context.Background(), info.ID, bgproc.WaitReadyOptions{
		Pattern: "NEVER_APPEARS",
		Timeout: 120 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("WaitReady timeout returned error: %v", err)
	}
	if wr.Ready || !wr.TimedOut || wr.Status != bgproc.StateRunning {
		t.Fatalf("unexpected WaitReady timeout result: %+v", wr)
	}

	// Confirm the process is STILL running after WaitReady timeout!
	st, err := mgr.Status(info.ID)
	if err != nil || st.Status != bgproc.StateRunning || !testPIDAlivePlatform(info.PID) {
		t.Fatalf("process should remain alive after WaitReady timeout: st=%+v err=%v", st, err)
	}
}

func TestManager_EarlyExitDuringWaitReadyAndLaunchFailure(t *testing.T) {
	mgr := bgproc.NewManager(1, 4, nil)
	t.Cleanup(func() { _ = mgr.CloseAll(time.Second) })

	// Early exit during WaitReady reports exit status & code cleanly.
	info, err := mgr.Start(context.Background(), helperSpec("early_exit"))
	if err != nil {
		t.Fatalf("Start early_exit: %v", err)
	}
	wr, err := mgr.WaitReady(context.Background(), info.ID, bgproc.WaitReadyOptions{
		Pattern: "READY_NEVER",
		Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("WaitReady early_exit error: %v", err)
	}
	if wr.Ready || wr.TimedOut || wr.Status != bgproc.StateExited || wr.ExitCode == nil || *wr.ExitCode != 42 {
		t.Fatalf("unexpected early_exit WaitReady result: %+v", wr)
	}
	stderrLogs, err := mgr.Logs(info.ID, bgproc.LogsOptions{Stream: "stderr"})
	if err != nil {
		t.Fatalf("Logs stderr: %v", err)
	}
	var errTxt strings.Builder
	for _, ch := range stderrLogs.Chunks {
		errTxt.WriteString(ch.Text)
	}
	if !strings.Contains(errTxt.String(), "fatal: missing config") {
		t.Fatalf("expected stderr to contain fatal message, got %q", errTxt.String())
	}

	// Launch failure on missing binary returns error and does not leak active slot.
	missingPath := filepath.Join(t.TempDir(), "does-not-exist-binary")
	failInfo, failErr := mgr.Start(context.Background(), bgproc.StartSpec{Command: missingPath})
	if failErr == nil {
		t.Fatal("expected Start on nonexistent binary to fail")
	}
	if failInfo.Status != bgproc.StateFailed {
		t.Fatalf("failed launch status = %q, want %q", failInfo.Status, bgproc.StateFailed)
	}
}

func TestManager_LogEvictionTailLinesAndCursor(t *testing.T) {
	mgr := bgproc.NewManager(1, 4, nil)
	t.Cleanup(func() { _ = mgr.CloseAll(time.Second) })

	spec := helperSpec("flood_logs")
	spec.MaxLogBytes = 4096 // small ring buffer to force eviction
	info, err := mgr.Start(context.Background(), spec)
	if err != nil {
		t.Fatalf("Start flood_logs: %v", err)
	}
	exited, timedOut, err := mgr.WaitExit(context.Background(), info.ID, 10*time.Second)
	if err != nil || timedOut {
		t.Fatalf("WaitExit: err=%v timedOut=%v", err, timedOut)
	}
	if exited.StdoutDroppedBytes == 0 {
		t.Fatalf("expected StdoutDroppedBytes > 0 on flooded 4KiB ring buffer, got %+v", exited)
	}

	// TailLines returns last 3 lines cleanly.
	tailRes, err := mgr.Logs(info.ID, bgproc.LogsOptions{Stream: "stdout", TailLines: 3})
	if err != nil {
		t.Fatalf("Logs TailLines: %v", err)
	}
	if tailRes.DroppedBytes == 0 || !tailRes.Truncated {
		t.Fatalf("expected DroppedBytes > 0 and Truncated=true, got %+v", tailRes)
	}
	var tailTxt strings.Builder
	for _, ch := range tailRes.Chunks {
		tailTxt.WriteString(ch.Text)
	}
	lines := strings.Split(strings.TrimSuffix(tailTxt.String(), "\n"), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[2], "line-0399 ") {
		t.Fatalf("unexpected TailLines output (%d lines): %q", len(lines), tailTxt.String())
	}

	// Polling again with After: NextCursor returns 0 chunks.
	again, err := mgr.Logs(info.ID, bgproc.LogsOptions{Stream: "stdout", After: tailRes.NextCursor})
	if err != nil || len(again.Chunks) != 0 {
		t.Fatalf("expected empty incremental read after NextCursor, got chunks=%d err=%v", len(again.Chunks), err)
	}
}

func TestManager_SecretRedactionSplitAndCascading(t *testing.T) {
	const synthTok = "doro-synth-bg-secret-77665544-extra-long-token-exceeding-ready-line"
	const synthMask = "***synthbgmask88"
	scrubber := secrets.NewSecretScrubber(synthTok, synthMask)

	mgr := bgproc.NewManager(1, 4, scrubber)
	t.Cleanup(func() { _ = mgr.CloseAll(time.Second) })

	// 1. Verify split-write secret + cascading "***" mask redaction.
	info, err := mgr.Start(context.Background(), helperSpec(
		"secret_echo",
		"BGPROC_TEST_SECRET="+synthTok,
		"BGPROC_TEST_MASK_SECRET="+synthMask,
	))
	if err != nil {
		t.Fatalf("Start secret_echo: %v", err)
	}
	if _, timedOut, err := mgr.WaitExit(context.Background(), info.ID, 5*time.Second); err != nil || timedOut {
		t.Fatalf("WaitExit: err=%v timedOut=%v", err, timedOut)
	}

	logs, err := mgr.Logs(info.ID, bgproc.LogsOptions{Stream: "all"})
	if err != nil {
		t.Fatalf("Logs: %v", err)
	}
	var combined, stdoutBuf, stderrBuf strings.Builder
	for _, ch := range logs.Chunks {
		combined.WriteString(ch.Text)
		switch ch.Stream {
		case "stdout":
			stdoutBuf.WriteString(ch.Text)
		case "stderr":
			stderrBuf.WriteString(ch.Text)
		}
	}
	out := combined.String()
	stdoutOut := stdoutBuf.String()
	stderrOut := stderrBuf.String()
	if strings.Contains(out, synthTok) || strings.Contains(out, synthMask) ||
		strings.Contains(stdoutOut, synthTok) || strings.Contains(stderrOut, synthMask) {
		t.Fatalf("secret leaked into bgproc logs: combined=%q stdout=%q stderr=%q", out, stdoutOut, stderrOut)
	}
	if !strings.Contains(stdoutOut, "prefix=***") || !strings.Contains(stderrOut, "cascade=***") {
		t.Fatalf("expected redacted markers per stream, got stdout=%q stderr=%q combined=%q", stdoutOut, stderrOut, out)
	}

	// 2. Verify a long registered secret does NOT stall WaitReady on a shorter
	// newline-terminated READY line emitted by a long-running dev server.
	srvInfo, err := mgr.Start(context.Background(), helperSpec("dev_server", "BGPROC_SPAWN_CHILD=0"))
	if err != nil {
		t.Fatalf("Start dev_server with long secret scrubber: %v", err)
	}
	wr, err := mgr.WaitReady(context.Background(), srvInfo.ID, bgproc.WaitReadyOptions{
		Pattern: "READY addr=",
		Stream:  "stdout",
		Timeout: 5 * time.Second,
	})
	if err != nil || !wr.Ready || wr.TimedOut {
		t.Fatalf("WaitReady stalled under long secret scrubber: res=%+v err=%v", wr, err)
	}
	if _, err := mgr.Stop(context.Background(), srvInfo.ID, 500*time.Millisecond); err != nil {
		t.Fatalf("Stop dev_server: %v", err)
	}
}

func TestManager_RestartLoopbackValidationAndConcurrency(t *testing.T) {
	mgr := bgproc.NewManager(7, 2, nil)
	t.Cleanup(func() { _ = mgr.CloseAll(time.Second) })

	if mgr.OwnerGeneration() != 7 {
		t.Fatalf("OwnerGeneration() = %d, want 7", mgr.OwnerGeneration())
	}

	// Start two concurrent slow processes up to maxProcs=2; third must fail ErrMaxProcesses.
	p1, err := mgr.Start(context.Background(), helperSpec("slow_no_ready"))
	if err != nil {
		t.Fatalf("Start p1: %v", err)
	}
	p2, err := mgr.Start(context.Background(), helperSpec("slow_no_ready"))
	if err != nil {
		t.Fatalf("Start p2: %v", err)
	}
	if _, err := mgr.Start(context.Background(), helperSpec("slow_no_ready")); !errors.Is(err, bgproc.ErrMaxProcesses) {
		t.Fatalf("3rd Start err = %v, want ErrMaxProcesses", err)
	}

	// Non-loopback WaitReady probes MUST be rejected.
	if _, err := mgr.WaitReady(context.Background(), p1.ID, bgproc.WaitReadyOptions{Host: "example.com", Port: 80}); !errors.Is(err, bgproc.ErrNonLoopbackTarget) {
		t.Fatalf("non-loopback host err = %v, want ErrNonLoopbackTarget", err)
	}
	if _, err := mgr.WaitReady(context.Background(), p1.ID, bgproc.WaitReadyOptions{URL: "http://8.8.8.8:8080/healthz"}); !errors.Is(err, bgproc.ErrNonLoopbackTarget) {
		t.Fatalf("non-loopback url err = %v, want ErrNonLoopbackTarget", err)
	}

	// Restart works even while at maxProcs=2 (stops old p1 first, starts new handle).
	restarted, err := mgr.Restart(context.Background(), p1.ID, 500*time.Millisecond, func() (bgproc.StartSpec, error) {
		return helperSpec("echo_env", "BGPROC_ECHO_VAL=restarted-ok"), nil
	})
	if err != nil {
		t.Fatalf("Restart: %v", err)
	}
	if restarted.ID == p1.ID {
		t.Fatalf("expected Restart to allocate a fresh handle ID, both %q", restarted.ID)
	}
	wr, err := mgr.WaitReady(context.Background(), restarted.ID, bgproc.WaitReadyOptions{
		Pattern: "VAL=restarted-ok",
		Timeout: 5 * time.Second,
	})
	if err != nil || !wr.Ready {
		t.Fatalf("WaitReady on restarted proc: res=%+v err=%v", wr, err)
	}

	// Concurrent Logs/Status/List + Stop safety.
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = mgr.Status(p2.ID)
			_, _ = mgr.Logs(p2.ID, bgproc.LogsOptions{})
			_ = mgr.List()
		}()
	}
	_, _ = mgr.Stop(context.Background(), p2.ID, 500*time.Millisecond)
	wg.Wait()

	// Cross-window isolation: another Manager cannot access p1.ID.
	otherMgr := bgproc.NewManager(8, 4, nil)
	t.Cleanup(func() { _ = otherMgr.CloseAll(time.Second) })
	if _, err := otherMgr.Status(p1.ID); !errors.Is(err, bgproc.ErrProcessNotFound) {
		t.Fatalf("otherMgr.Status(p1.ID) err = %v, want ErrProcessNotFound", err)
	}
}

func TestManager_CrossChunkCascadingSecretWithoutNewlines(t *testing.T) {
	scrubber := secrets.NewSecretScrubber("12345678", "abcd***efgh")
	mgr := bgproc.NewManager(1, 4, scrubber)
	t.Cleanup(func() { _ = mgr.CloseAll(time.Second) })

	info, err := mgr.Start(context.Background(), helperSpec("cascade_no_newline"))
	if err != nil {
		t.Fatalf("Start cascade_no_newline: %v", err)
	}
	if _, timedOut, err := mgr.WaitExit(context.Background(), info.ID, 5*time.Second); err != nil || timedOut {
		t.Fatalf("WaitExit: err=%v timedOut=%v", err, timedOut)
	}
	logs, err := mgr.Logs(info.ID, bgproc.LogsOptions{Stream: "stdout"})
	if err != nil {
		t.Fatalf("Logs: %v", err)
	}
	var out strings.Builder
	for _, ch := range logs.Chunks {
		out.WriteString(ch.Text)
	}
	got := out.String()
	for _, forbidden := range []string{"12345678", "abcd***efgh", "abcd***", "***efgh"} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("cascading secret leaked %q in newline-less stream: %q", forbidden, got)
		}
	}
	want := strings.Repeat("p", 80) + "***" + strings.Repeat("q", 20)
	if got != want {
		t.Fatalf("newline-less cascading stream = %q, want %q", got, want)
	}
}

func TestManager_WaitReadyIgnoresHTTPProxy(t *testing.T) {
	// Point HTTP_PROXY to an unreachable blackhole proxy; WaitReady's custom
	// loopback Transport{Proxy: nil} must bypass it and reach 127.0.0.1 directly.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")

	mgr := bgproc.NewManager(1, 4, nil)
	t.Cleanup(func() { _ = mgr.CloseAll(time.Second) })

	info, err := mgr.Start(context.Background(), helperSpec("dev_server", "BGPROC_SPAWN_CHILD=0"))
	if err != nil {
		t.Fatalf("Start dev_server: %v", err)
	}
	wr, err := mgr.WaitReady(context.Background(), info.ID, bgproc.WaitReadyOptions{
		Pattern: "READY addr=",
		Timeout: 10 * time.Second,
	})
	if err != nil || !wr.Ready {
		t.Fatalf("WaitReady pattern: res=%+v err=%v", wr, err)
	}
	addr := strings.TrimPrefix(wr.Matched, "READY addr=")
	wrHTTP, err := mgr.WaitReady(context.Background(), info.ID, bgproc.WaitReadyOptions{
		URL:     "http://" + addr + "/healthz",
		Timeout: 5 * time.Second,
	})
	if err != nil || !wrHTTP.Ready || wrHTTP.Matched != "http:200" {
		t.Fatalf("WaitReady HTTP probe must bypass HTTP_PROXY: res=%+v err=%v", wrHTTP, err)
	}
}

func TestManager_LosslessLogsPaginationAndConcurrentStartClose(t *testing.T) {
	// 1. Lossless MaxBytes pagination: reading in small 25-byte pages must
	// retrieve every line without dropping bytes when a chunk overflows.
	mgr := bgproc.NewManager(1, 4, nil)
	t.Cleanup(func() { _ = mgr.CloseAll(time.Second) })

	info, err := mgr.Start(context.Background(), helperSpec("multi_chunks"))
	if err != nil {
		t.Fatalf("Start multi_chunks: %v", err)
	}
	if _, timedOut, err := mgr.WaitExit(context.Background(), info.ID, 5*time.Second); err != nil || timedOut {
		t.Fatalf("WaitExit: err=%v timedOut=%v", err, timedOut)
	}

	var assembled strings.Builder
	var cursor int64
	for step := 0; step < 20; step++ {
		res, err := mgr.Logs(info.ID, bgproc.LogsOptions{
			Stream:   "stdout",
			After:    cursor,
			MaxBytes: 25,
		})
		if err != nil {
			t.Fatalf("Logs page %d: %v", step, err)
		}
		for _, ch := range res.Chunks {
			assembled.WriteString(ch.Text)
		}
		cursor = res.NextCursor
		if !res.Truncated {
			break
		}
	}
	for i := 0; i < 6; i++ {
		wantLine := fmt.Sprintf("chunk-%d-abcdefghij\n", i)
		if !strings.Contains(assembled.String(), wantLine) {
			t.Fatalf("lossless pagination dropped %q; got:\n%s", wantLine, assembled.String())
		}
	}

	// 2. Race concurrent Start + CloseAll: must never deadlock or leak orphans.
	raceMgr := bgproc.NewManager(2, 4, nil)
	var pidsMu sync.Mutex
	var pids []int
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		inf, serr := raceMgr.Start(context.Background(), helperSpec("slow_no_ready"))
		if serr == nil && inf.PID > 0 {
			pidsMu.Lock()
			pids = append(pids, inf.PID)
			pidsMu.Unlock()
		}
	}()
	go func() {
		defer wg.Done()
		time.Sleep(15 * time.Millisecond)
		_ = raceMgr.CloseAll(300 * time.Millisecond)
	}()
	wg.Wait()
	_ = raceMgr.CloseAll(300 * time.Millisecond)
	waitUntilDead(t, pids, 4*time.Second)
}

func TestManager_RestartCloseAllRace(t *testing.T) {
	const iterations = 20

	for i := 0; i < iterations; i++ {
		mgr := bgproc.NewManager(100+i, 4, nil)
		info, err := mgr.Start(context.Background(), helperSpec("sleeper", "BGPROC_TEST_SECRET=top-secret-value"))
		if err != nil {
			_ = mgr.CloseAll(300 * time.Millisecond)
			t.Fatalf("iteration %d: Start sleeper: %v", i, err)
		}

		var (
			wg         sync.WaitGroup
			startGate  = make(chan struct{})
			restartErr error
			restarted  bgproc.Info
		)

		wg.Add(2)
		go func() {
			defer wg.Done()
			<-startGate
			restarted, restartErr = mgr.Restart(context.Background(), info.ID, 500*time.Millisecond, nil)
		}()
		go func() {
			defer wg.Done()
			<-startGate
			_ = mgr.CloseAll(500 * time.Millisecond)
		}()

		close(startGate)
		wg.Wait()

		_ = mgr.CloseAll(500 * time.Millisecond)
		if restartErr != nil && !errors.Is(restartErr, bgproc.ErrManagerClosed) && !errors.Is(restartErr, bgproc.ErrProcessNotFound) {
			t.Fatalf("iteration %d: unexpected Restart error: %v", i, restartErr)
		}

		pids := []int{info.PID}
		if restartErr == nil && restarted.PID > 0 {
			pids = append(pids, restarted.PID)
		}
		waitUntilDead(t, pids, 4*time.Second)
	}
}
