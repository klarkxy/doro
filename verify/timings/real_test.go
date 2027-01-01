package timings

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/mcpserver"
)

func testLogCleanup(t *testing.T, bin *measuredBinary) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "work"), 0700); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "debug.jsonl")
	callbackErr := errors.New("callback failed")
	for _, failure := range []string{"callback", "exit", "join", "retry"} {
		t.Run(failure, func(t *testing.T) {
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			if failure == "retry" {
				// Simulate a previous driver being killed before its defer.
				if err := os.WriteFile(logPath, []byte("stale\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var call *Call
			err := withServer(ctx, bin, dir, true, func(c *client) error {
				var err error
				call, _, err = c.call("smoke", mcpserver.RunCodeInput{Session: failure, Code: "42"}, nil)
				if err != nil {
					return err
				}
				if info, err := os.Stat(logPath); err != nil || info.Size() == 0 {
					return errors.New("expected a written raw log before injecting failure")
				}
				switch failure {
				case "callback":
					return callbackErr
				case "exit":
					stop()
					// Wait for the child to die before withServer closes stdin.
					_, _ = c.out.ReadByte()
				case "join":
					call.Status = "mismatch"
				}
				return nil
			})
			switch failure {
			case "callback":
				if !errors.Is(err, callbackErr) {
					t.Fatalf("lost callback error: %v", err)
				}
			case "exit":
				if err == nil || !strings.Contains(err.Error(), "doro mcp exit") {
					t.Fatalf("expected failed exit: %v", err)
				}
			case "join":
				if err == nil || !strings.Contains(err.Error(), "unmatched") {
					t.Fatalf("expected join failure: %v", err)
				}
			case "retry":
				if err != nil || call.Debug == nil {
					t.Fatalf("retry did not collect a fresh profile: %v", err)
				}
			}
			if _, err := os.Stat(logPath); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("raw log survived: %v", err)
			}
		})
	}
}

func TestRealStdio(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the offline doro executable")
	}
	path := filepath.Join(t.TempDir(), "doro.exe")
	build := exec.CommandContext(t.Context(), "go", "build", "-tags", "debug", "-o", path, ".")
	build.Dir = "../.."
	build.Env = append(os.Environ(), "GOPROXY=off")
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, b)
	}

	bin, err := inspectBinary(path)
	if err != nil {
		t.Fatal(err)
	}
	ambient := filepath.Join(t.TempDir(), "ambient.jsonl")
	t.Setenv("DORO_DEBUG_LOG", ambient)
	t.Run("log cleanup", func(t *testing.T) { testLogCleanup(t, bin) })
	for _, profile := range []bool{false, true} {
		dir := filepath.Join(t.TempDir(), "fixture,with,commas")
		if err := os.MkdirAll(filepath.Join(dir, "work"), 0700); err != nil {
			t.Fatal(err)
		}
		var m *Call
		var out mcpserver.RunCodeOutput
		err := withServer(t.Context(), bin, dir, profile, func(c *client) error {
			var err error
			m, out, err = c.call("smoke", mcpserver.RunCodeInput{Session: "s", Code: "42"}, nil)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if m.Status != "completed" || !out.HasResult || out.Result != float64(42) || out.Truncated || (m.Debug != nil) != profile {
			t.Fatalf("wrong receipt: %+v", m)
		}
		for _, path := range []string{ambient, filepath.Join(dir, "debug.jsonl")} {
			if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
				t.Fatal("unexpected raw log")
			}
		}
	}

	r, err := Run(t.Context(), path, 1, 3, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Checks) != 12 {
		t.Fatal("incomplete execution checks")
	}
	for _, p := range r.Checks {
		if p.Profile != (p.Call.Debug != nil) {
			t.Fatalf("unexpected profile for %s", p.Name)
		}
		switch p.Name {
		case "timeout", "cancel":
			if p.Counts["writes_before"] != 1 || p.Counts["writes_after"] != 0 ||
				(p.Name == "cancel" && (p.Call.MarkerWaitUS <= 0 || p.Call.Status != "interrupted")) {
				t.Fatalf("invalid interrupt witness: %+v", p)
			}
		case "partial":
			if p.Call.Status != "completed" || p.Counts["reads_failed"] != 1 {
				t.Fatal("lost partial failure")
			}
			if p.Profile {
				delete(p.Call.Debug.Operations, "fs.read")
				if p.verifyOperations() == nil {
					t.Fatal("accepted missing module counts")
				}
			}
		case "caps":
			if p.Counts["enumeration_cap_hits"] != 1 || p.Counts["read_truncations"] != 1 || p.Call.Truncated {
				t.Fatal("confused module and outer truncation")
			}
		case "truncation":
			if !p.Call.Truncated {
				t.Fatal("missing result truncation")
			}
		}
	}
	if len(r.Samples) != 24 || len(r.Summary) != 24 {
		t.Fatal("incomplete matrix")
	}
	wake := r.Summary["stdio/true/four_calls/wake"]
	if wake["rpc_calls"].P50 != 5 || wake["executions"].P50 != 4 || wake["window_reuses"].P50 != 3 || wake["module_calls"].P50 != 4 ||
		wake["sent_bytes"].P50 <= r.Summary["stdio/true/batch/wake"]["sent_bytes"].P50 {
		t.Fatalf("wrong wake metrics: %v", wake)
	}
	for _, key := range []string{"handler_ms", "profile_stat_us"} {
		if _, ok := r.Summary["stdio/false/noop/reuse"][key]; ok {
			t.Errorf("invented %s with recording off", key)
		}
		if r.Summary["stdio/true/noop/reuse"][key].N != 1 {
			t.Errorf("missing %s with recording on", key)
		}
	}
	checkPlan(t, r)
}

func TestServerRejectsChangedBinary(t *testing.T) {
	dir := t.TempDir()
	f, err := os.CreateTemp(dir, "doro")
	if err != nil {
		t.Fatal(err)
	}
	info, err := f.Stat()
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	bin := &measuredBinary{path: f.Name(), info: info}
	if err := bin.check(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin.path, []byte("rebuilt"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := bin.check(); !errors.Is(err, errBinaryChanged) {
		t.Fatalf("missed in-place change: %v", err)
	}

	// Replace the original with a different file of the original size and timestamp.
	if err := os.Rename(bin.path, bin.path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin.path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(bin.path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := withServer(t.Context(), bin, dir, false, nil); !errors.Is(err, errBinaryChanged) {
		t.Fatalf("expected rejection before launch, got %v", err)
	}
}

func TestNearestRank(t *testing.T) {
	if d := summarize([]int64{10, 3, 9, 8, 7, 6, 5, 4, 2, 1}); d != (distribution{10, 5, 9}) {
		t.Fatal(d)
	}
	if d := summarize([]int64{9, 7, 5}); d != (distribution{3, 7, 9}) {
		t.Fatal(d)
	}
}
