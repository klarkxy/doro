package verify

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExamplesAnalysis(t *testing.T) {
	// --workdir splits on commas, including those in a host's temp path.
	const workdir = "sample"
	generate := []string{"--cap", "fs,exec", "--workdir", workdir, "--confine-workdir", "examples/analysis/generate.js"}
	summarize := []string{"--cap", "fs:read", "--workdir", workdir, "--confine-workdir", "examples/analysis/summarize.js"}
	newSample := func(t *testing.T) (exampleWorkspace, string) {
		t.Helper()
		ws := newExampleWorkspace(t, "analysis")
		dir := filepath.Join(ws.dir, workdir)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		return ws, dir
	}

	t.Run("failed second batch", func(t *testing.T) {
		ws, dir := newSample(t)
		// Exercise a real write failure after the first file has landed.
		config := `{"guardrails":{"protected_write_paths":["logs/worker/**"]}}`
		if err := os.WriteFile(filepath.Join(dir, ".doro.json"), []byte(config), 0600); err != nil {
			t.Fatal(err)
		}
		ws.reject(t, 1, "custom:protected-write", generate...)
		first, err := os.ReadFile(filepath.Join(dir, "logs", "api", "requests.jsonl"))
		if err != nil || !strings.Contains(string(first), `{"status":503}`) {
			t.Fatalf("expected a readable first batch, got %q, %v", first, err)
		}
		ws.reject(t, 1, "missing manifest", summarize...)
		ws.reject(t, 1, "logs already exists", generate...)

		// An interrupted final write must not count as a completion marker.
		if err := os.WriteFile(filepath.Join(dir, "logs", "manifest.json"), []byte(`["logs/api/requests.jsonl",`), 0600); err != nil {
			t.Fatal(err)
		}
		ws.reject(t, 1, "invalid manifest", summarize...)
	})

	t.Run("missing generated file", func(t *testing.T) {
		ws, dir := newSample(t)
		ws.check(t, `{"generated":2}`, generate...)
		if err := os.Remove(filepath.Join(dir, "logs", "worker", "requests.jsonl")); err != nil {
			t.Fatal(err)
		}
		ws.reject(t, 1, "incomplete sample", summarize...)
	})

	ws, scratch := newSample(t)
	ws.check(t, `{"generated":2}`, generate...)
	ws.check(t, `{"directories":2,"files":3,"jsonl":2,"requests":5,"failures":2}`, summarize...)

	t.Run("unreadable additional directory", func(t *testing.T) {
		blocked := filepath.Join(scratch, "logs", "blocked")
		if err := os.Mkdir(blocked, 0000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Remove(blocked); err != nil {
				t.Fatal(err)
			}
		})
		if _, err := os.ReadDir(blocked); err == nil {
			t.Skip("this user can list a mode-0000 directory")
		} else if !errors.Is(err, fs.ErrPermission) {
			t.Fatal(err)
		}
		ws.reject(t, 1, "blocked", summarize...)
	})

	log := filepath.Join(scratch, "logs", "api", "requests.jsonl")
	write := func(contents string) {
		t.Helper()
		if err := os.WriteFile(log, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// Exercise another dataset, including an empty line and no final newline.
	write("{\"status\":504}\r\n\r\n{\"status\":400}")
	ws.reject(t, 1, "logs already exists", generate...)
	ws.check(t, `{"directories":2,"files":3,"jsonl":2,"requests":4,"failures":2}`, summarize...)

	write("{\"status\":200}\n{")
	ws.reject(t, 1, "requests.jsonl:2 invalid JSON", summarize...)
	write(`{"status":"500"}`)
	ws.reject(t, 1, "requests.jsonl:1 invalid HTTP status", summarize...)
	write(strings.Repeat("{\"status\":200}\n", 600))
	ws.reject(t, 1, "incomplete read", summarize...)

	// The global budget includes directories and non-JSONL files at every level.
	write(`{"status":200}`)
	for i := range 95 {
		path := filepath.Join(scratch, "logs", "api", fmt.Sprintf("note-%d.txt", i))
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	ws.check(t, `{"directories":2,"files":98,"jsonl":2,"requests":3,"failures":1}`, summarize...)
	if err := os.WriteFile(filepath.Join(scratch, "logs", "worker", "extra.txt"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	ws.reject(t, 1, "too many entries", summarize...)
}

func TestExamplesBatch(t *testing.T) {
	ws := newExampleWorkspace(t, "basic", "automation")
	const script = "examples/automation/batch.js"
	const timings = "@examples/basic/timings.json"
	args := func(input string) []string {
		return []string{"--cap", "fs,exec", "--workdir", ".", "--confine-workdir", "--inputs", input, script}
	}
	ws.reject(t, 1, "pass the path to doro", args(timings)...)
	ws.check(t, `[{"limit":15,"count":3},{"limit":"typo","exit":1},{"limit":30,"count":2}]`, append(args(timings), ws.bin)...)

	// The isolated PATH must not resolve an installed doro.
	ws.check(t, `[{"limit":15,"error":"command failed"},{"limit":"typo","error":"command failed"},{"limit":30,"error":"command failed"}]`,
		append(args(timings), "doro")...)
	ws.check(t, `[{"limit":15,"count":0},{"limit":"typo","exit":1},{"limit":30,"count":0}]`,
		append(args(`{"ms":[]}`), ws.bin)...)

	// The first filtered array alone would exceed the CLI's 64 KiB result
	// budget and the input would not fit on a Windows command line.
	large := `{"ms":[` + strings.Repeat("18.123456789012345,", 4000) + `9,35,41]}`
	if err := os.WriteFile(filepath.Join(ws.dir, "large.json"), []byte(large), 0600); err != nil {
		t.Fatal(err)
	}
	ws.check(t, `[{"limit":15,"count":4002},{"limit":"typo","exit":1},{"limit":30,"count":2}]`,
		append(args("@large.json"), ws.bin)...)

	// Force a real preview on a later chunk in the copied child script.
	// Its earlier counts must be discarded without losing the other outcomes.
	child := filepath.Join(ws.dir, "examples", "basic", "slow.js")
	source, err := os.ReadFile(child)
	if err != nil {
		t.Fatal(err)
	}
	prefix := `if (inputs.limit === 15 && inputs.ms.includes(41)) return Array(40000).fill(41);` + "\n"
	if err := os.WriteFile(child, append([]byte(prefix), source...), 0600); err != nil {
		t.Fatal(err)
	}
	ws.check(t, `[{"limit":15,"error":"incomplete result"},{"limit":"typo","exit":1},{"limit":30,"count":2}]`,
		append(args("@large.json"), ws.bin)...)
}
