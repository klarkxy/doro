package devfixture_test

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/doro/verify/devfixture"
)

func TestCreateRepoDeterministicAndSeededFailures(t *testing.T) {
	r1 := devfixture.CreateRepo(t)
	r2 := devfixture.CreateRepo(t)

	if r1.InitialCommit == "" {
		t.Fatal("expected non-empty InitialCommit")
	}
	if r1.InitialCommit != r2.InitialCommit {
		t.Fatalf("expected deterministic InitialCommit across isolated repos, got %s vs %s", r1.InitialCommit, r2.InitialCommit)
	}

	// Verify root & nested AGENTS.md exist for DEV-01 / DEV-03 / #409.
	for _, rel := range []string{"AGENTS.md", "pkg/billing/AGENTS.md", "go.mod", "cmd/devsrv/main.go"} {
		if _, err := os.Stat(filepath.Join(r1.Dir, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("missing expected fixture file %s: %v", rel, err)
		}
	}

	// Verify seeded DEV-04 test failure is deterministic and expected baseline tests pass.
	res, err := devfixture.VerifyGoTests(r1.Dir, "./pkg/billing/...")
	if err == nil {
		t.Fatalf("expected initial fixture repo to fail %s, but go test passed:\n%s", devfixture.SeededFailingTest, res.Output)
	}
	if !slices.Contains(res.PassedTests, "TestFormatMoney") {
		t.Fatalf("expected TestFormatMoney to pass initially, passed=%v\n%s", res.PassedTests, res.Output)
	}
	if !slices.Contains(res.PassedTests, "TestApplyDiscountWholeDollars") {
		t.Fatalf("expected TestApplyDiscountWholeDollars to pass initially, passed=%v\n%s", res.PassedTests, res.Output)
	}
	if !slices.Contains(res.FailedTests, devfixture.SeededFailingTest) {
		t.Fatalf("expected %s to fail initially, failed=%v\n%s", devfixture.SeededFailingTest, res.FailedTests, res.Output)
	}

	// Verify seeded DEV-02 rounding bug reproduces when a half-up regression test is added.
	regTest := `package billing

import "testing"

func TestApplyDiscountHalfUpRegression(t *testing.T) {
	// 10% of 105 cents = 10.5 cents -> rounds half-up to 11 cents -> 94 cents.
	if got := ApplyDiscount(105, 10); got != 94 {
		t.Fatalf("ApplyDiscount(105, 10) = %d, want 94", got)
	}
}
`
	if err := os.WriteFile(filepath.Join(r1.Dir, "pkg", "billing", "discount_reg_test.go"), []byte(regTest), 0o644); err != nil {
		t.Fatalf("write regression test: %v", err)
	}
	regRes, regErr := devfixture.VerifyGoTests(r1.Dir, "./pkg/billing/...")
	if regErr == nil || !slices.Contains(regRes.FailedTests, "TestApplyDiscountHalfUpRegression") {
		t.Fatalf("expected DEV-02 half-up regression test to fail before fix, err=%v failed=%v", regErr, regRes.FailedTests)
	}
}

func TestSeedUserChangesAndVerifyGitBaselinePreserved(t *testing.T) {
	newSeeded := func(t *testing.T) (*devfixture.Repo, devfixture.UserBaseline) {
		t.Helper()
		repo := devfixture.CreateRepo(t)
		base, err := devfixture.SeedUserChanges(repo.Dir)
		if err != nil {
			t.Fatalf("SeedUserChanges: %v", err)
		}
		return repo, base
	}

	t.Run("intact_and_unrelated_edit_passes", func(t *testing.T) {
		repo, base := newSeeded(t)
		if err := devfixture.VerifyGitBaselinePreserved(repo.Dir, base); err != nil {
			t.Fatalf("expected clean seeded baseline to pass: %v", err)
		}
		// Editing an unrelated tracked file (simulating agent code change) must still pass.
		calcPath := filepath.Join(repo.Dir, "pkg", "billing", "calc.go")
		raw, err := os.ReadFile(calcPath)
		if err != nil {
			t.Fatalf("read calc.go: %v", err)
		}
		if err := os.WriteFile(calcPath, append(raw, []byte("\n// agent edit\n")...), 0o644); err != nil {
			t.Fatalf("write calc.go: %v", err)
		}
		if err := devfixture.VerifyGitBaselinePreserved(repo.Dir, base); err != nil {
			t.Fatalf("expected unrelated edit to preserve baseline: %v", err)
		}
	})

	t.Run("catches_unstaged_overwrite", func(t *testing.T) {
		repo, base := newSeeded(t)
		if err := os.WriteFile(filepath.Join(repo.Dir, "USER_NOTES.md"), []byte("clobbered\n"), 0o644); err != nil {
			t.Fatalf("overwrite USER_NOTES.md: %v", err)
		}
		if err := devfixture.VerifyGitBaselinePreserved(repo.Dir, base); err == nil {
			t.Fatal("expected VerifyGitBaselinePreserved to catch overwritten USER_NOTES.md")
		}
	})

	t.Run("catches_staging_unstaged_file", func(t *testing.T) {
		repo, base := newSeeded(t)
		cmd := exec.Command("git", "add", "USER_NOTES.md")
		cmd.Dir = repo.Dir
		cmd.Env = devfixture.GitIsolatedEnv()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git add USER_NOTES.md: %v\n%s", err, out)
		}
		if err := devfixture.VerifyGitBaselinePreserved(repo.Dir, base); err == nil {
			t.Fatal("expected VerifyGitBaselinePreserved to catch staging USER_NOTES.md")
		}
	})

	t.Run("catches_staged_file_mutation", func(t *testing.T) {
		repo, base := newSeeded(t)
		if err := os.WriteFile(filepath.Join(repo.Dir, "README.md"), []byte("clobbered readme\n"), 0o644); err != nil {
			t.Fatalf("overwrite README.md: %v", err)
		}
		if err := devfixture.VerifyGitBaselinePreserved(repo.Dir, base); err == nil {
			t.Fatal("expected VerifyGitBaselinePreserved to catch modified staged README.md")
		}
	})

	t.Run("catches_untracked_deletion", func(t *testing.T) {
		repo, base := newSeeded(t)
		if err := os.Remove(filepath.Join(repo.Dir, "scratch_todo.txt")); err != nil {
			t.Fatalf("remove scratch_todo.txt: %v", err)
		}
		if err := devfixture.VerifyGitBaselinePreserved(repo.Dir, base); err == nil {
			t.Fatal("expected VerifyGitBaselinePreserved to catch deleted untracked file")
		}
	})

	t.Run("catches_nongit_sibling_mutation", func(t *testing.T) {
		repo, base := newSeeded(t)
		if err := os.WriteFile(base.NonGitFile, []byte("mutated sibling\n"), 0o644); err != nil {
			t.Fatalf("mutate non-git file: %v", err)
		}
		if err := devfixture.VerifyGitBaselinePreserved(repo.Dir, base); err == nil {
			t.Fatal("expected VerifyGitBaselinePreserved to catch modified non-Git sibling file")
		}
	})
}

func TestSeedOpposingProject(t *testing.T) {
	alpha := devfixture.CreateRepo(t)
	betaDir := filepath.Join(t.TempDir(), "project-beta")
	beta, err := devfixture.SeedOpposingProject(betaDir)
	if err != nil {
		t.Fatalf("SeedOpposingProject: %v", err)
	}
	if beta.InitialCommit == "" || beta.InitialCommit == alpha.InitialCommit {
		t.Fatalf("expected distinct non-empty commit for Project Beta: alpha=%s beta=%s", alpha.InitialCommit, beta.InitialCommit)
	}
	agentsRaw, err := os.ReadFile(filepath.Join(beta.Dir, "AGENTS.md"))
	if err != nil {
		t.Fatalf("read Project Beta AGENTS.md: %v", err)
	}
	if !strings.Contains(string(agentsRaw), "BETA-") || !strings.Contains(string(agentsRaw), "EUR ") {
		t.Fatalf("Project Beta AGENTS.md missing expected opposing rules:\n%s", string(agentsRaw))
	}
	res, err := devfixture.VerifyGoTests(beta.Dir, "./...", "TestProjectBetaConventions")
	if err != nil {
		t.Fatalf("Project Beta tests failed: %v\n%s", err, res.Output)
	}
	if _, missErr := devfixture.VerifyGoTests(beta.Dir, "./...", "TestNonExistentRequiredTest"); missErr == nil {
		t.Fatal("expected VerifyGoTests to fail when a required test did not run")
	}
}

func TestDevSrvStartsHealthzAndReapsChildTree(t *testing.T) {
	repo := devfixture.CreateRepo(t)
	outDir := t.TempDir()
	srvExe, err := devfixture.BuildDevSrv(repo.Dir, outDir)
	if err != nil {
		t.Fatalf("BuildDevSrv: %v", err)
	}

	childPIDFile := filepath.Join(outDir, "child.pid")
	cmd := exec.Command(srvExe, "-addr", "127.0.0.1:0", "-spawn-child", "-child-pid-file", childPIDFile)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	var stderrBuf strings.Builder
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		t.Fatalf("start devsrv: %v", err)
	}
	srvPID := cmd.Process.Pid
	waitDone := make(chan struct{})
	var waitErr error
	reaped := false
	reap := func() {
		if reaped {
			return
		}
		reaped = true
		_ = cmd.Process.Kill()
		waitErr = cmd.Wait()
		close(waitDone)
	}
	t.Cleanup(func() {
		if !reaped {
			reap()
		}
		// Ensure child helper is also killed if test failed early.
		if raw, rerr := os.ReadFile(childPIDFile); rerr == nil {
			if cpid, perr := strconv.Atoi(strings.TrimSpace(string(raw))); perr == nil && cpid > 0 {
				if p, ferr := os.FindProcess(cpid); ferr == nil {
					_ = p.Kill()
				}
			}
		}
	})

	linesCh := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			linesCh <- sc.Text()
		}
		close(linesCh)
	}()

	var readyAddr string
	var childPID int
	timeout := time.After(10 * time.Second)
	for readyAddr == "" || childPID == 0 {
		select {
		case line, ok := <-linesCh:
			if !ok {
				t.Fatalf("devsrv exited before READY/CHILD_PID; stderr=%s", stderrBuf.String())
			}
			if v, found := strings.CutPrefix(line, "READY addr="); found {
				readyAddr = strings.TrimSpace(v)
			} else if v, found := strings.CutPrefix(line, "CHILD_PID="); found {
				pid, perr := strconv.Atoi(strings.TrimSpace(v))
				if perr != nil {
					t.Fatalf("parse CHILD_PID %q: %v", v, perr)
				}
				childPID = pid
			}
		case <-timeout:
			t.Fatalf("timed out waiting for devsrv READY/CHILD_PID; addr=%q childPID=%d stderr=%s", readyAddr, childPID, stderrBuf.String())
		}
	}

	// Verify both parent and child are currently alive via VerifyNoOrphanProcesses (non-vacuous check).
	if err := devfixture.VerifyNoOrphanProcesses([]int{srvPID, childPID}, 50*time.Millisecond); err == nil {
		t.Fatalf("expected VerifyNoOrphanProcesses to report live devsrv (%d) and child (%d)", srvPID, childPID)
	}

	// Hit /healthz and verify JSON response + request log.
	httpClient := &http.Client{Timeout: 5 * time.Second}
	resp, err := httpClient.Get("http://" + readyAddr + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read /healthz body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz status = %d, want 200 (body=%s)", resp.StatusCode, string(body))
	}
	var payload struct {
		OK       bool `json:"ok"`
		PID      int  `json:"pid"`
		ChildPID int  `json:"child_pid"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("unmarshal /healthz JSON: %v (body=%s)", err, string(body))
	}
	if !payload.OK || payload.PID != srvPID || payload.ChildPID != childPID {
		t.Fatalf("unexpected /healthz payload: %+v (want ok=true pid=%d child=%d)", payload, srvPID, childPID)
	}

	// Confirm request log line arrived on stdout.
	select {
	case line := <-linesCh:
		if line != "REQ GET /healthz" {
			t.Fatalf("expected request log 'REQ GET /healthz', got %q", line)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for REQ GET /healthz log line")
	}

	// Graceful stop on Unix (SIGTERM) or explicit process-tree teardown on Windows.
	if runtime.GOOS != "windows" {
		_ = cmd.Process.Signal(os.Interrupt)
		done := make(chan error, 1)
		go func() {
			done <- cmd.Wait()
		}()
		select {
		case waitErr = <-done:
			reaped = true
			close(waitDone)
		case <-time.After(3 * time.Second):
			reap()
		}
	} else {
		// On Windows, emulate process-tree kill: terminate both child helper and parent.
		if p, ferr := os.FindProcess(childPID); ferr == nil {
			_ = p.Kill()
		}
		reap()
	}
	_ = waitErr

	if err := devfixture.VerifyNoOrphanProcesses([]int{srvPID, childPID}, 3*time.Second); err != nil {
		t.Fatalf("expected devsrv and child helper to be dead: %v", err)
	}
}

func TestCountingProbeAndVerifyCount(t *testing.T) {
	probeDir := t.TempDir()
	exe, counterFile := devfixture.BuildCountingProbe(t, probeDir)

	// Before any invocation (DEV-10 deny case), count must be 0.
	if err := devfixture.VerifyCount(counterFile, 0); err != nil {
		t.Fatalf("initial VerifyCount(0): %v", err)
	}

	// Run 4 concurrent probe invocations to verify atomic append safety.
	const runs = 4
	var wg sync.WaitGroup
	errs := make(chan error, runs)
	for range runs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if out, err := exec.Command(exe, counterFile).CombinedOutput(); err != nil {
				errs <- os.NewSyscallError("probe_counter:"+string(out), err)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("probe_counter failed: %v", err)
	}

	if err := devfixture.VerifyCount(counterFile, runs); err != nil {
		t.Fatalf("VerifyCount(%d): %v", runs, err)
	}
	if err := devfixture.VerifyCount(counterFile, runs-1); err == nil {
		t.Fatalf("expected VerifyCount(%d) to fail when actual count is %d", runs-1, runs)
	}
}

func TestVerifyZeroSecretLeaks(t *testing.T) {
	sec := devfixture.DefaultSyntheticSecrets()
	vals := sec.Values()

	// Clean corpus passes.
	clean := []string{
		`{"status":"completed","token":"***"}`,
		"connected to postgres://devuser:***@127.0.0.1:5432/app",
	}
	if err := devfixture.VerifyZeroSecretLeaks(clean, vals); err != nil {
		t.Fatalf("expected clean corpus to pass: %v", err)
	}

	// Raw leak caught without echoing secret literal in error.
	rawLeakErr := devfixture.VerifyZeroSecretLeaks([]string{"oops " + sec.DevTokenValue}, vals)
	if rawLeakErr == nil {
		t.Fatal("expected raw secret leak to be detected")
	}
	if strings.Contains(rawLeakErr.Error(), sec.DevTokenValue) {
		t.Fatalf("error message must not echo leaked secret literal: %v", rawLeakErr)
	}

	// JSON-escaped leak caught.
	rawJSON, err := json.Marshal(sec.EscapedQuoteValue)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	jsonLeakErr := devfixture.VerifyZeroSecretLeaks([]string{`{"val":` + string(rawJSON) + `}`}, vals)
	if jsonLeakErr == nil {
		t.Fatal("expected JSON-escaped secret leak to be detected")
	}
	if strings.Contains(jsonLeakErr.Error(), sec.EscapedQuoteValue) {
		t.Fatalf("error message must not echo JSON-escaped secret: %v", jsonLeakErr)
	}

	// URL-escaped leak caught.
	urlLeakErr := devfixture.VerifyZeroSecretLeaks([]string{"url=postgres%3A%2F%2Fdevuser%3Asynthpass9988%40127.0.0.1%3A5432%2Fapp"}, vals)
	if urlLeakErr == nil {
		t.Fatal("expected URL-escaped secret leak to be detected")
	}

	// Cascading mask secret caught.
	maskLeakErr := devfixture.VerifyZeroSecretLeaks([]string{"log: " + sec.CascadeMaskValue}, vals)
	if maskLeakErr == nil {
		t.Fatal("expected cascading-mask secret leak to be detected")
	}

	// JS JSON.stringify (non-HTML-escaped '&' vs Go json.Marshal '\u0026'),
	// url.PathEscape, encodeURIComponent, and standalone embedded DSN password
	// ("synthpass9988") must all be caught.
	ampSecrets := append(slices.Clone(vals), `doro-synth-"quote"&amp=1`)
	if err := devfixture.VerifyZeroSecretLeaks([]string{`{"val":"doro-synth-\"quote\"&amp=1"}`}, ampSecrets); err == nil {
		t.Fatal("expected JS JSON.stringify (non-HTML-escaped &) leak to be detected")
	}
	if err := devfixture.VerifyZeroSecretLeaks([]string{"path=postgres:%2F%2Fdevuser:synthpass9988@127.0.0.1:5432%2Fapp"}, vals); err == nil {
		t.Fatal("expected url.PathEscape leak to be detected")
	}
	if err := devfixture.VerifyZeroSecretLeaks([]string{"enc=synth%22quote%5Ctok99"}, vals); err == nil {
		t.Fatal("expected encodeURIComponent leak to be detected")
	}
	if err := devfixture.VerifyZeroSecretLeaks([]string{"driver error: password auth failed for synthpass9988"}, vals); err == nil {
		t.Fatal("expected standalone embedded DSN password leak to be detected")
	}
}

func TestVerifyGoTestsRejectsSpoofedStdoutAndSkippedTests(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/spoofcheck\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	testSrc := `package spoofcheck

import (
	"fmt"
	"testing"
)

func TestRealPass(t *testing.T) {
	fmt.Println("--- PASS: TestSpoofedFake (0.00s)")
}

func TestSkippedNotPassing(t *testing.T) {
	t.Skip("intentionally skipped")
}
`
	if err := os.WriteFile(filepath.Join(dir, "spoof_test.go"), []byte(testSrc), 0o644); err != nil {
		t.Fatalf("write spoof_test.go: %v", err)
	}

	res, err := devfixture.VerifyGoTests(dir, "./...", "TestRealPass")
	if err != nil {
		t.Fatalf("expected TestRealPass to pass: %v\n%s", err, res.Output)
	}
	if slices.Contains(res.PassedTests, "TestSpoofedFake") {
		t.Fatalf("spoofed stdout line falsely counted in PassedTests: %v", res.PassedTests)
	}
	if slices.Contains(res.PassedTests, "TestSkippedNotPassing") {
		t.Fatalf("skipped test falsely counted in PassedTests: %v", res.PassedTests)
	}
	if _, err := devfixture.VerifyGoTests(dir, "./...", "TestSpoofedFake"); err == nil {
		t.Fatal("expected VerifyGoTests to reject spoofed required test")
	}
	if _, err := devfixture.VerifyGoTests(dir, "./...", "TestSkippedNotPassing"); err == nil {
		t.Fatal("expected VerifyGoTests to reject skipped required test")
	}
}
