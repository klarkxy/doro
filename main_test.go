package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestCLIVersion(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"version"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("version exit = %d, stderr = %q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "doro ") {
		t.Fatalf("unexpected version output: %q", stdout.String())
	}
}

func TestCLISmoke(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"smoke"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("smoke exit = %d, stderr = %q", code, stderr.String())
	}

	var parsed struct {
		Turn1 struct {
			Status    string  `json:"status"`
			HasResult bool    `json:"has_result"`
			Result    float64 `json:"result"`
		} `json:"turn1"`
		Turn2 struct {
			Status    string   `json:"status"`
			HasResult bool     `json:"has_result"`
			Result    []string `json:"result"`
		} `json:"turn2"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal smoke output %q: %v", stdout.String(), err)
	}
	if parsed.Turn1.Status != "completed" || !parsed.Turn1.HasResult || parsed.Turn1.Result != 1 {
		t.Fatalf("turn1 mismatch: %+v", parsed.Turn1)
	}
	if parsed.Turn2.Status != "completed" || !parsed.Turn2.HasResult || len(parsed.Turn2.Result) != 1 || parsed.Turn2.Result[0] != "parser" {
		t.Fatalf("turn2 mismatch: %+v", parsed.Turn2)
	}
}

func TestCLIMCPRequiresTrustModeAndValidFlags(t *testing.T) {
	// Missing --trust-mode must refuse on stderr with zero bytes on stdout.
	var stdout, stderr bytes.Buffer
	code := run([]string{"mcp"}, &stdout, &stderr)
	if code == 0 {
		t.Fatalf("expected non-zero exit when --trust-mode is omitted")
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout must remain empty on mcp refusal, got: %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "--trust-mode") {
		t.Fatalf("stderr must explain --trust-mode requirement, got: %q", stderr.String())
	}

	// Invalid flags also stay strictly on stderr.
	badArgs := [][]string{
		{"mcp", "--trust-mode", "--max-sessions", "0"},
		{"mcp", "--trust-mode", "--timeout", "-1s"},
		{"mcp", "--trust-mode", "--max-result-bytes", "0"},
		{"mcp", "--trust-mode", "--max-log-bytes", "0"},
		{"mcp", "--trust-mode", "--modules-dir", "nonexistent-dir-xyz-999"},
		{"mcp", "--trust-mode", "extra-arg"},
	}
	for _, args := range badArgs {
		stdout.Reset()
		stderr.Reset()
		code := run(args, &stdout, &stderr)
		if code == 0 {
			t.Errorf("expected non-zero exit for args %v", args)
		}
		if stdout.Len() != 0 {
			t.Errorf("args %v wrote to stdout: %q", args, stdout.String())
		}
	}
}

func TestHelperDoroProcess(t *testing.T) {
	if os.Getenv("DORO_TEST_MCP_SUBPROCESS") != "1" {
		return
	}
	os.Exit(run([]string{"mcp", "--trust-mode", "--timeout", "2s"}, os.Stdout, os.Stderr))
}

func TestCLIMCPSubprocessStdio(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^TestHelperDoroProcess$")
	cmd.Env = append(os.Environ(), "DORO_TEST_MCP_SUBPROCESS=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client := mcp.NewClient(&mcp.Implementation{Name: "cli-stdio-client", Version: "1.0.0"}, nil)
	cs, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatalf("Connect over stdio subprocess: %v (stderr=%q)", err, stderr.String())
	}

	res1, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: "run_code",
		Arguments: map[string]any{
			"session": "cli-e2e",
			"code":    "const x = inputs.n * 2; x",
			"inputs":  map[string]any{"n": 21},
		},
	})
	if err != nil || res1.IsError {
		t.Fatalf("subprocess turn 1 failed: res=%+v err=%v stderr=%q", res1, err, stderr.String())
	}
	res2, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: "run_code",
		Arguments: map[string]any{
			"session": "cli-e2e",
			"code":    "x + 1",
		},
	})
	if err != nil || res2.IsError {
		t.Fatalf("subprocess turn 2 failed: res=%+v err=%v stderr=%q", res2, err, stderr.String())
	}
	raw, _ := json.Marshal(res2.StructuredContent)
	if !strings.Contains(string(raw), `"result":43`) {
		t.Fatalf("unexpected subprocess turn 2 output: %s", string(raw))
	}

	if err := cs.Close(); err != nil {
		t.Fatalf("client close: %v (stderr=%q)", err, stderr.String())
	}
}
