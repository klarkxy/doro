package bgproc

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/secrets"
)

// TestHelperBGProcChildExitsEarly is a subprocess test helper used by
// TestExitedLeaderWithChildHoldingPipeCompletesAndReapsChild.
func TestHelperBGProcChildExitsEarly(t *testing.T) {
	mode := os.Getenv("DORO_BGPROC_HELPER_MODE")
	if mode == "" {
		return
	}
	switch mode {
	case "sleeper":
		time.Sleep(60 * time.Second)
		os.Exit(0)
	case "leader_inherit_pipe", "leader_redirect_devnull":
		pidFile := os.Getenv("DORO_BGPROC_HELPER_PIDFILE")
		exe, err := os.Executable()
		if err != nil {
			os.Exit(91)
		}
		child := exec.Command(exe, "-test.run=^TestHelperBGProcChildExitsEarly$")
		child.Env = append(os.Environ(), "DORO_BGPROC_HELPER_MODE=sleeper")
		if mode == "leader_inherit_pipe" {
			child.Stdout = os.Stdout
			child.Stderr = os.Stderr
		}
		if err := child.Start(); err != nil {
			os.Exit(92)
		}
		if pidFile != "" {
			_ = os.WriteFile(pidFile, []byte(strconv.Itoa(child.Process.Pid)), 0o644)
		}
		fmt.Println("LEADER_DONE")
		os.Exit(42)
	}
}

// Regression for a8bae0551a1e: dynamically registered secrets spanning two
// existing ring-buffer chunks must be cross-chunk re-redacted before returning
// logs or matching WaitReady, and evicted-head boundaries must fail closed.
func TestCrossChunkDynamicSecretReRedaction(t *testing.T) {
	scrubber := secrets.NewSecretScrubber()
	buf := newLogBuffer(DefaultMaxLogBytes)
	now := time.Now().UTC()

	// Stored while scrubber is empty (two separate chunks).
	buf.appendChunkWithVer("stdout", "prefix fixture-", now, scrubber.Version())
	buf.appendChunkWithVer("stdout", "credential suffix\n", now, scrubber.Version())
	buf.appendChunkWithVer("stdout", "safe tail line\n", now, scrubber.Version())

	// Dynamically register secret spanning chunk 1 and chunk 2.
	scrubber.RegisterValue("fixture-credential")

	res := buf.read("bg_test", StateRunning, LogsOptions{}, scrubber)
	var combined strings.Builder
	for _, ch := range res.Chunks {
		combined.WriteString(ch.Text)
	}
	got := combined.String()
	if strings.Contains(got, "fixture-") || strings.Contains(got, "credential") {
		t.Fatalf("cross-chunk dynamic secret leaked: %q", got)
	}
	want := "prefix *** suffix\nsafe tail line\n"
	if got != want {
		t.Fatalf("redacted logs = %q, want %q", got, want)
	}

	// Evicted-head boundary fail-closed test: evict the first half of a secret
	// before it is registered, then register the secret; surviving suffix must
	// not leak unmasked.
	small := newLogBuffer(20)
	sc2 := secrets.NewSecretScrubber()
	small.appendChunkWithVer("stdout", "1234567890fixture-", now, sc2.Version())
	small.appendChunkWithVer("stdout", "credential ok\n", now, sc2.Version())
	sc2.RegisterValue("fixture-credential")
	res2 := small.read("bg_small", StateRunning, LogsOptions{}, sc2)
	var comb2 strings.Builder
	for _, ch := range res2.Chunks {
		comb2.WriteString(ch.Text)
	}
	if strings.Contains(comb2.String(), "credential") {
		t.Fatalf("evicted-head dynamic secret suffix leaked: %q", comb2.String())
	}
}

// Regression for 776522167b7d: separate Manager instances with identical
// ownerGen must produce globally distinct IDs so cross-window Stop/Status fail.
func TestManagerInstanceIDsNeverCollideAcrossWindows(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	mA := NewManager(1, 4, nil)
	defer func() { _ = mA.CloseAll(time.Second) }()
	mB := NewManager(1, 4, nil)
	defer func() { _ = mB.CloseAll(time.Second) }()

	spec := StartSpec{
		Command: exe,
		Args:    []string{"-test.run=^TestHelperBGProcChildExitsEarly$"},
		Env:     append(os.Environ(), "DORO_BGPROC_HELPER_MODE=sleeper"),
	}
	infoA, err := mA.Start(context.Background(), spec)
	if err != nil {
		t.Fatalf("mA.Start: %v", err)
	}
	infoB, err := mB.Start(context.Background(), spec)
	if err != nil {
		t.Fatalf("mB.Start: %v", err)
	}
	if infoA.ID == infoB.ID {
		t.Fatalf("ID collision across separate managers: both got %q", infoA.ID)
	}
	if _, err := mB.Stop(context.Background(), infoA.ID, time.Second); err == nil {
		t.Fatalf("mB.Stop(infoA.ID) unexpectedly succeeded")
	}
	stB, err := mB.Status(infoB.ID)
	if err != nil || stB.Status != StateRunning {
		t.Fatalf("mB process should still be running, got (%+v, %v)", stB, err)
	}
}

// Regression for b2c43a5b8295 & 57948ddd3131: when a leader spawns a long-lived
// child (either inheriting stdout/stderr pipes OR redirecting them) and exits
// early, WaitExit must report exit code promptly and reap the surviving child.
func TestExitedLeaderWithChildCompletesAndReapsChild(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"leader_inherit_pipe", "leader_redirect_devnull"} {
		t.Run(mode, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "child.pid")
			mgr := NewManager(1, 4, nil)
			defer func() { _ = mgr.CloseAll(time.Second) }()

			info, err := mgr.Start(context.Background(), StartSpec{
				Command: exe,
				Args:    []string{"-test.run=^TestHelperBGProcChildExitsEarly$"},
				Env: append(os.Environ(),
					"DORO_BGPROC_HELPER_MODE="+mode,
					"DORO_BGPROC_HELPER_PIDFILE="+pidFile,
				),
			})
			if err != nil {
				t.Fatalf("Start(%s): %v", mode, err)
			}

			exited, timedOut, err := mgr.WaitExit(context.Background(), info.ID, 5*time.Second)
			if err != nil || timedOut {
				t.Fatalf("WaitExit(%s) = (%+v, timedOut=%v, err=%v), want prompt exit", mode, exited, timedOut, err)
			}
			if exited.Status != StateExited {
				t.Fatalf("status = %s, want %s", exited.Status, StateExited)
			}
			if exited.ExitCode == nil || *exited.ExitCode != 42 {
				t.Fatalf("exitCode = %v, want 42", exited.ExitCode)
			}

			rawPID, readErr := os.ReadFile(pidFile)
			if readErr != nil {
				t.Fatalf("read child pid file: %v", readErr)
			}
			childPID, convErr := strconv.Atoi(strings.TrimSpace(string(rawPID)))
			if convErr != nil || childPID <= 0 {
				t.Fatalf("invalid child pid %q", string(rawPID))
			}

			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				if !bgTestPIDAlive(childPID) {
					return
				}
				time.Sleep(40 * time.Millisecond)
			}
			t.Fatalf("%s left orphan child pid %d alive after leader exit", mode, childPID)
		})
	}
}

type mockExactCommitter struct {
	vals []string
}

func (m mockExactCommitter) SafeStreamCommitLen(raw []byte) int {
	s := string(raw)
	hold := 0
	for _, v := range m.vals {
		maxN := min(len(v)-1, len(s))
		for n := maxN; n >= 1; n-- {
			if n <= hold {
				break
			}
			if strings.HasSuffix(s, v[:n]) {
				hold = n
				break
			}
		}
		// If secret contains '*', pull back for potential left-cascade prefix before '*'.
		if star := strings.IndexByte(v, '*'); star > 0 {
			pre := v[:star]
			if strings.Contains(s, pre) {
				if idx := strings.LastIndex(s, pre); len(s)-idx > hold {
					hold = len(s) - idx
				}
			}
		}
	}
	if hold >= len(raw) {
		return 0
	}
	return splitCompleteUTF8(raw[:len(raw)-hold])
}

// Regression for 1a64f27fee14: exact prefix-overlap holdback must commit short
// newline-less "READY" and multiline-secret "READY\n" immediately while holding
// genuine secret prefixes and cascading "***" prefixes without leaks.
func TestStreamIngesterExactPrefixCommitFlushesShortReadyAndMultiline(t *testing.T) {
	t.Run("newline_less_ready_flushes_immediately", func(t *testing.T) {
		sc := secrets.NewSecretScrubber("fixture-secret")
		buf := newLogBuffer(DefaultMaxLogBytes)
		ing := newStreamIngester("stdout", buf, sc)
		ing.committer = mockExactCommitter{vals: []string{"fixture-secret"}}

		ing.Write([]byte("READY"))
		chunks, _ := buf.snapshotAfter("stdout", 0, sc)
		if len(chunks) != 1 || chunks[0].Text != "READY" {
			t.Fatalf("expected immediate READY flush, got chunks=%+v pending=%q", chunks, string(ing.pending))
		}
	})

	t.Run("multiline_secret_does_not_block_ready_line", func(t *testing.T) {
		sc := secrets.NewSecretScrubber("fixture\ncredential")
		buf := newLogBuffer(DefaultMaxLogBytes)
		ing := newStreamIngester("stdout", buf, sc)
		ing.committer = mockExactCommitter{vals: []string{"fixture\ncredential"}}

		ing.Write([]byte("READY\n"))
		chunks, _ := buf.snapshotAfter("stdout", 0, sc)
		if len(chunks) != 1 || chunks[0].Text != "READY\n" {
			t.Fatalf("expected immediate READY\\n flush under multiline secret, got chunks=%+v", chunks)
		}
	})

	t.Run("partial_prefix_and_cascade_held_without_leak", func(t *testing.T) {
		sc := secrets.NewSecretScrubber("12345678", "abcd***efgh")
		buf := newLogBuffer(DefaultMaxLogBytes)
		ing := newStreamIngester("stdout", buf, sc)
		ing.committer = mockExactCommitter{vals: []string{"12345678", "abcd***efgh"}}

		ing.Write([]byte("ok "))
		ing.Write([]byte("abcd1234"))
		ing.Write([]byte("5678"))
		ing.Write([]byte("efgh done"))
		ing.FlushEOF()

		res := buf.read("bg", StateRunning, LogsOptions{}, sc)
		var out strings.Builder
		for _, ch := range res.Chunks {
			out.WriteString(ch.Text)
		}
		if out.String() != "ok *** done" {
			t.Fatalf("cascading stream = %q, want %q", out.String(), "ok *** done")
		}
	})

	t.Run("overlapping_secrets_across_chunks_held_until_resolved", func(t *testing.T) {
		sc := secrets.NewSecretScrubber("ABCD1234", "1234WXYZ")
		buf := newLogBuffer(DefaultMaxLogBytes)
		ing := newStreamIngester("stdout", buf, sc)
		ing.committer = mockExactCommitter{vals: []string{"ABCD1234", "1234WXYZ"}}

		ing.Write([]byte("ABCD1234"))
		// Raw tail "1234" is a prefix of "1234WXYZ", so must stay held until next chunk.
		if chunks, _ := buf.snapshotAfter("stdout", 0, sc); len(chunks) != 0 {
			t.Fatalf("expected overlapping raw prefix to remain held, got chunks=%+v", chunks)
		}
		ing.Write([]byte("WXYZ READY"))
		// Now "ABCD1234WXYZ READY" redacts to "*** READY" with zero raw or redacted tail overlap.
		chunks, _ := buf.snapshotAfter("stdout", 0, sc)
		var out strings.Builder
		for _, ch := range chunks {
			out.WriteString(ch.Text)
		}
		if strings.Contains(out.String(), "WXYZ") || out.String() != "*** READY" {
			t.Fatalf("overlapping secret stream = %q, want %q", out.String(), "*** READY")
		}
	})
}

// Regression for b512847f3d61: Spec() returns resolved Command/Args/CWD for
// restart approval cards without exposing Env or Stdin.
func TestManagerSpecOmitsEnvAndStdin(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(1, 4, nil)
	defer func() { _ = mgr.CloseAll(time.Second) }()

	info, err := mgr.Start(context.Background(), StartSpec{
		Command: exe,
		Args:    []string{"-test.run=^TestHelperBGProcChildExitsEarly$"},
		Env:     append(os.Environ(), "DORO_BGPROC_HELPER_MODE=sleeper", "SECRET_TOK=super-secret-value"),
		Stdin:   "private-stdin",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	spec, err := mgr.Spec(info.ID)
	if err != nil {
		t.Fatalf("Spec: %v", err)
	}
	if spec.Command != exe || len(spec.Args) != 1 || spec.Args[0] != "-test.run=^TestHelperBGProcChildExitsEarly$" {
		t.Fatalf("unexpected spec: %+v", spec)
	}
	if spec.Env != nil || spec.Stdin != "" {
		t.Fatalf("Spec leaked Env or Stdin: envLen=%d stdin=%q", len(spec.Env), spec.Stdin)
	}
}
