package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/cli"
	"github.com/klarkxy/doro/internal/preset"
	"github.com/klarkxy/doro/mode"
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
	// Explicit --trust-mode=false must refuse on stderr with zero bytes on stdout.
	var stdout, stderr bytes.Buffer
	code := run([]string{"mcp", "--trust-mode=false"}, &stdout, &stderr)
	if code == 0 {
		t.Fatalf("expected non-zero exit when --trust-mode=false is passed")
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout must remain empty on mcp refusal, got: %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "--trust-mode") {
		t.Fatalf("stderr must explain --trust-mode requirement, got: %q", stderr.String())
	}

	// Invalid flags also stay strictly on stderr.
	badArgs := [][]string{
		{"mcp", "--max-sessions", "0"},
		{"mcp", "--timeout", "-1s"},
		{"mcp", "--max-result-bytes", "0"},
		{"mcp", "--max-log-bytes", "0"},
		{"mcp", "--modules-dir", "nonexistent-dir-xyz-999"},
		{"mcp", "extra-arg"},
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
	// Starts cleanly in default YOLO mode without requiring explicit --trust-mode.
	os.Exit(run([]string{"mcp", "--no-archive", "--timeout", "2s"}, os.Stdout, os.Stderr))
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

func TestHelperDoroPresetMCPProcess(t *testing.T) {
	if os.Getenv("DORO_TEST_PRESET_MCP_SUBPROCESS") != "1" {
		return
	}
	app := cli.NewApp(version, os.Stdin, os.Stdout, os.Stderr)
	if err := app.Presets.Register(preset.FuncPreset{
		PresetName:        "e2e-demo",
		PresetDescription: "test preset for MCP subprocess e2e",
		ApplyFunc: func(ctx context.Context, opts preset.ApplyOptions, reg *mode.StaticRegistry) error {
			return reg.RegisterNative("demo/greet", map[string]any{
				"hello": mode.NewSyncFunc("hello", func(ctx context.Context, args []any) (any, error) {
					name, _ := args[0].(string)
					return "hello:" + name, nil
				}),
			})
		},
	}); err != nil {
		os.Exit(99)
	}
	os.Exit(app.Run([]string{"mcp", "--trust-mode", "--preset", "e2e-demo", "--timeout", "2s"}))
}

func TestCLIMCPSubprocessWithPresetAndNoModelConfig(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^TestHelperDoroPresetMCPProcess$")
	// Deliberately point DORO_CONFIG to a nonexistent file and strip model API keys: MCP must ignore model config.
	var env []string
	for _, kv := range os.Environ() {
		upper := strings.ToUpper(kv)
		if strings.HasPrefix(upper, "DORO_") ||
			strings.HasPrefix(upper, "OPENAI_") ||
			strings.HasPrefix(upper, "ANTHROPIC_") ||
			strings.HasPrefix(upper, "GEMINI_") {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(env,
		"DORO_TEST_PRESET_MCP_SUBPROCESS=1",
		"DORO_CONFIG="+filepath.Join(t.TempDir(), "nonexistent.json"),
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client := mcp.NewClient(&mcp.Implementation{Name: "cli-preset-client", Version: "1.0.0"}, nil)
	cs, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatalf("Connect over stdio subprocess: %v (stderr=%q)", err, stderr.String())
	}

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: "run_code",
		Arguments: map[string]any{
			"code": `require("demo/greet").hello("doro")`,
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("preset run_code failed: res=%+v err=%v stderr=%q", res, err, stderr.String())
	}
	raw, _ := json.Marshal(res.StructuredContent)
	if !strings.Contains(string(raw), `"result":"hello:doro"`) {
		t.Fatalf("unexpected preset output: %s", string(raw))
	}

	if err := cs.Close(); err != nil {
		t.Fatalf("client close: %v (stderr=%q)", err, stderr.String())
	}
}

func TestModeModuleDependencyGuard(t *testing.T) {
	cmd := exec.Command("go", "list", "-deps", "./...")
	cmd.Dir = "mode"
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps in mode/: %v\n%s", err, string(out))
	}

	forbiddenPrefixes := []string{
		"github.com/dop251/goja",
		"github.com/dop251/goja_nodejs",
		"github.com/modelcontextprotocol/",
		"github.com/openai/",
		"github.com/anthropics/",
		"google.golang.org/genai",
		"github.com/charmbracelet/",
	}
	for _, line := range strings.Split(string(out), "\n") {
		pkg := strings.TrimSpace(line)
		for _, bad := range forbiddenPrefixes {
			if strings.HasPrefix(pkg, bad) {
				t.Fatalf("forbidden dependency %q found in mode/ runtime module", pkg)
			}
		}
	}
}

func TestCLIRunInChineseSpacePath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "中文 路径 测试")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir unicode dir: %v", err)
	}
	scriptPath := filepath.Join(dir, "测试 脚本.js")
	if err := os.WriteFile(scriptPath, []byte(`"你好 " + (20 + 22)`), 0o600); err != nil {
		t.Fatalf("write script: %v", err)
	}

	var stdout, stderr bytes.Buffer
	code := run([]string{"run", scriptPath}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("run unicode path exit = %d, stderr = %q", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != `"你好 42"` {
		t.Fatalf("unexpected stdout: %q", stdout.String())
	}
}
