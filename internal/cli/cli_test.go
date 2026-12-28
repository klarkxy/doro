package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/mcpserver"
	"github.com/klarkxy/doro/internal/preset"
	"github.com/klarkxy/doro/mode"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func emptyEnv(string) string { return "" }

func mapEnv(m map[string]string) func(string) string {
	return func(k string) string {
		for ek, ev := range m {
			if strings.EqualFold(ek, k) {
				return ev
			}
		}
		return ""
	}
}

func newTestApp(stdin string, env func(string) string) (*App, *bytes.Buffer, *bytes.Buffer) {
	var stdout, stderr bytes.Buffer
	app := NewApp("v0.1.0-test", strings.NewReader(stdin), &stdout, &stderr)
	if env == nil {
		env = emptyEnv
	}
	app.Getenv = env
	return app, &stdout, &stderr
}

func registerDemoPresets(t *testing.T, reg *preset.Registry) {
	t.Helper()
	if err := reg.Register(preset.FuncPreset{
		PresetName:        "demo",
		PresetDescription: "demo math module (no trust mode required)",
		ApplyFunc: func(ctx context.Context, opts preset.ApplyOptions, mreg *mode.StaticRegistry) error {
			return mreg.RegisterNative("demo/math", map[string]any{
				"double": mode.NewSyncFunc("double", func(ctx context.Context, args []any) (any, error) {
					n, ok := args[0].(int64)
					if !ok {
						if f, ok := args[0].(float64); ok {
							return f * 2, nil
						}
						return nil, mode.ErrInvalidArgument
					}
					return n * 2, nil
				}),
			})
		},
	}); err != nil {
		t.Fatalf("register demo preset: %v", err)
	}

	if err := reg.Register(preset.FuncPreset{
		PresetName:        "shell",
		PresetDescription: "trusted command execution preset",
		NeedsTrustMode:    true,
		ApplyFunc: func(ctx context.Context, opts preset.ApplyOptions, mreg *mode.StaticRegistry) error {
			return mreg.RegisterNative("shell/exec", map[string]any{
				"enabled": true,
			})
		},
	}); err != nil {
		t.Fatalf("register shell preset: %v", err)
	}
}

func TestSubcommandsUsageAndACPExposed(t *testing.T) {
	app, stdout, stderr := newTestApp("", emptyEnv)

	if code := app.Run([]string{"--help"}); code != 0 {
		t.Fatalf("--help exit = %d, stderr = %q", code, stderr.String())
	}
	usage := stdout.String()
	for _, want := range []string{"doro [flags]", "doro -p", "doro run", "doro repl", "doro mcp", "doro acp", "doro smoke", "doro version"} {
		if !strings.Contains(usage, want) {
			t.Errorf("usage missing %q:\n%s", want, usage)
		}
	}

	// `doro acp --show-config` emits JSON with mode="acp" and zero stderr noise.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run([]string{"acp", "--show-config"}); code != 0 {
		t.Fatalf("doro acp --show-config exit = %d, stderr = %q", code, stderr.String())
	}
	var eff EffectiveConfig
	if err := json.Unmarshal(stdout.Bytes(), &eff); err != nil {
		t.Fatalf("unmarshal acp --show-config JSON: %v\nraw=%s", err, stdout.String())
	}
	if eff.Mode != modeACP || !eff.ModelConfigUsed || !eff.TrustMode {
		t.Fatalf("unexpected acp EffectiveConfig: %+v", eff)
	}

	// `doro acp --trust-mode=false` refuses strictly on stderr with zero bytes on stdout.
	stdout.Reset()
	stderr.Reset()
	if code := app.Run([]string{"acp", "--trust-mode=false"}); code != 2 {
		t.Fatalf("doro acp --trust-mode=false exit = %d, want 2", code)
	}
	if stdout.Len() != 0 {
		t.Fatalf("doro acp refusal must not write to stdout, got %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "--trust-mode") {
		t.Fatalf("expected --trust-mode explanation for acp, got %q", stderr.String())
	}
}

func TestTrustModeEnforcementAcrossModes(t *testing.T) {
	envWithKey := mapEnv(map[string]string{"DORO_API_KEY": "sk-test-secret-do-not-leak"})

	// 1. Interactive doro with explicit --trust-mode=false is refused even when API key exists.
	app, stdout, stderr := newTestApp("", envWithKey)
	if code := app.Run([]string{"--trust-mode=false"}); code == 0 {
		t.Fatalf("doro --trust-mode=false must fail")
	}
	if !strings.Contains(stderr.String(), "--trust-mode") {
		t.Fatalf("expected --trust-mode explanation, got: %q", stderr.String())
	}
	if strings.Contains(stderr.String(), "sk-test-secret") || strings.Contains(stdout.String(), "sk-test-secret") {
		t.Fatalf("secret leaked in refusal output")
	}

	// 2. doro -p with explicit --trust-mode=false is refused; default YOLO proceeds to handler.
	app, _, stderr = newTestApp("", envWithKey)
	if code := app.Run([]string{"-p", "hello", "--trust-mode=false"}); code == 0 {
		t.Fatalf("doro -p --trust-mode=false must fail")
	}
	if !strings.Contains(stderr.String(), "--trust-mode") {
		t.Fatalf("expected --trust-mode explanation for -p, got: %q", stderr.String())
	}

	var defaultYOLOInv AgentInvocation
	app, _, stderr = newTestApp("", envWithKey)
	app.AgentHandler = func(ctx context.Context, inv AgentInvocation) int {
		defaultYOLOInv = inv
		return 0
	}
	if code := app.Run([]string{"-p", "hello"}); code != 0 {
		t.Fatalf("doro -p default YOLO failed: code=%d stderr=%q", code, stderr.String())
	}
	if !defaultYOLOInv.EffectiveConfig.TrustMode {
		t.Fatalf("expected TrustMode=true by default (YOLO), got false")
	}

	// 3. doro mcp with explicit --trust-mode=false is refused strictly on stderr with zero bytes on stdout.
	app, stdout, stderr = newTestApp("", envWithKey)
	if code := app.Run([]string{"mcp", "--trust-mode=false"}); code == 0 {
		t.Fatalf("doro mcp --trust-mode=false must fail")
	}
	if stdout.Len() != 0 {
		t.Fatalf("doro mcp refusal must not write to stdout, got %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "--trust-mode") {
		t.Fatalf("expected --trust-mode explanation for mcp, got: %q", stderr.String())
	}

	// 4. doro run and doro repl work even with --trust-mode=false when no trusted preset is enabled.
	tmpDir := t.TempDir()
	scriptPath := filepath.Join(tmpDir, "ok.js")
	if err := os.WriteFile(scriptPath, []byte("20 + 22"), 0o600); err != nil {
		t.Fatalf("write script: %v", err)
	}

	app, stdout, stderr = newTestApp("", emptyEnv)
	if code := app.Run([]string{"run", "--trust-mode=false", scriptPath}); code != 0 {
		t.Fatalf("doro run --trust-mode=false failed: code=%d stderr=%q", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "42" {
		t.Fatalf("doro run stdout = %q, want 42", stdout.String())
	}

	app, stdout, stderr = newTestApp("const x = 10\nx + 5\n.exit\n", emptyEnv)
	if code := app.Run([]string{"repl", "--trust-mode=false"}); code != 0 {
		t.Fatalf("doro repl --trust-mode=false failed: code=%d stderr=%q", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "15" {
		t.Fatalf("doro repl stdout = %q, want 15", stdout.String())
	}

	// 5. doro run with a trusted preset refuses --trust-mode=false, and succeeds by default (YOLO).
	app, _, stderr = newTestApp("", emptyEnv)
	registerDemoPresets(t, app.Presets)
	if code := app.Run([]string{"run", "--preset", "shell", "--trust-mode=false", scriptPath}); code == 0 {
		t.Fatalf("doro run --preset shell --trust-mode=false must fail")
	}
	if !strings.Contains(stderr.String(), "--trust-mode") {
		t.Fatalf("expected --trust-mode explanation for trusted preset, got: %q", stderr.String())
	}

	app, stdout, stderr = newTestApp("", emptyEnv)
	registerDemoPresets(t, app.Presets)
	if code := app.Run([]string{"run", "--preset", "shell", scriptPath}); code != 0 {
		t.Fatalf("doro run --preset shell (default YOLO) failed: code=%d stderr=%q", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "42" {
		t.Fatalf("stdout = %q, want 42", stdout.String())
	}
}

func TestModelConfigLocatableErrorAndNoModelConfigForRunReplMCP(t *testing.T) {
	// Even with DORO_CONFIG pointing to a nonexistent file, run & repl ignore model config completely.
	brokenConfigEnv := mapEnv(map[string]string{
		EnvConfigFile: filepath.Join(t.TempDir(), "does-not-exist.json"),
	})

	scriptPath := filepath.Join(t.TempDir(), "calc.js")
	if err := os.WriteFile(scriptPath, []byte("6 * 7"), 0o600); err != nil {
		t.Fatalf("write script: %v", err)
	}

	app, stdout, stderr := newTestApp("", brokenConfigEnv)
	if code := app.Run([]string{"run", scriptPath}); code != 0 || strings.TrimSpace(stdout.String()) != "42" {
		t.Fatalf("run should ignore broken DORO_CONFIG: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}

	app, stdout, stderr = newTestApp("3 * 4\n", brokenConfigEnv)
	if code := app.Run([]string{"repl"}); code != 0 || strings.TrimSpace(stdout.String()) != "12" {
		t.Fatalf("repl should ignore broken DORO_CONFIG: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}

	app, stdout, stderr = newTestApp("", brokenConfigEnv)
	if code := app.Run([]string{"mcp", "--show-config"}); code != 0 {
		t.Fatalf("mcp --show-config should ignore broken DORO_CONFIG: code=%d err=%q", code, stderr.String())
	}
	var mcpEff EffectiveConfig
	if err := json.Unmarshal(stdout.Bytes(), &mcpEff); err != nil {
		t.Fatalf("unmarshal mcp effective config: %v", err)
	}
	if mcpEff.ModelConfigUsed {
		t.Fatalf("mcp must report ModelConfigUsed=false")
	}

	// doro -p with --trust-mode and NO model config returns a clear locatable error.
	app, _, stderr = newTestApp("", emptyEnv)
	if code := app.Run([]string{"-p", "hello", "--trust-mode"}); code == 0 {
		t.Fatalf("doro -p --trust-mode without model config must fail")
	}
	errText := stderr.String()
	for _, want := range []string{"DORO_API_KEY", "config.json", "--config"} {
		if !strings.Contains(errText, want) {
			t.Errorf("locatable config error missing %q: %q", want, errText)
		}
	}

	// Interactive `doro` WITHOUT model config opens pure JS REPL window cleanly (no exit 2).
	app, stdout, stderr = newTestApp("1 + 2\n", emptyEnv)
	if code := app.Run([]string{"--trust-mode"}); code != 0 {
		t.Fatalf("interactive doro without model config should enter pure JS REPL: code=%d stderr=%q", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "3" {
		t.Fatalf("pure JS REPL stdout = %q, want 3", stdout.String())
	}

	// Explicit --config with missing file reports exact file path.
	missingCfg := filepath.Join(t.TempDir(), "missing-doro.json")
	app, _, stderr = newTestApp("", emptyEnv)
	if code := app.Run([]string{"--trust-mode", "--config", missingCfg}); code == 0 {
		t.Fatalf("doro --config missing must fail")
	}
	if !strings.Contains(stderr.String(), missingCfg) {
		t.Fatalf("missing config error should name exact path %q, got: %q", missingCfg, stderr.String())
	}

	// Valid model config flows into AgentHandler (both interactive and -p --json) without leaking API key.
	cfgPath := filepath.Join(t.TempDir(), "doro.json")
	if err := os.WriteFile(cfgPath, []byte(`{"provider":"openai","model":"gpt-test","api_key":"sk-super-secret-xyz"}`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	var gotInv AgentInvocation
	app, _, stderr = newTestApp("", emptyEnv)
	app.AgentHandler = func(ctx context.Context, inv AgentInvocation) int {
		gotInv = inv
		return 0
	}
	if code := app.Run([]string{"-p", "summarize repo", "--json", "--trust-mode", "--config", cfgPath}); code != 0 {
		t.Fatalf("doro -p failed: code=%d stderr=%q", code, stderr.String())
	}
	if gotInv.Mode != ModePrompt || gotInv.Prompt != "summarize repo" || !gotInv.JSON {
		t.Fatalf("unexpected AgentInvocation: %+v", gotInv)
	}
	if gotInv.ModelConfig.Model != "gpt-test" || gotInv.ModelConfig.APIKey != "sk-super-secret-xyz" {
		t.Fatalf("unexpected ModelConfig: %+v", gotInv.ModelConfig)
	}
	rawCfg, _ := json.Marshal(gotInv.ModelConfig)
	if strings.Contains(string(rawCfg), "sk-super-secret-xyz") {
		t.Fatalf("ModelConfig JSON serialization leaked APIKey: %s", string(rawCfg))
	}
}

func TestZeroModulesByDefaultAndPresetConsistencyAcrossAllModes(t *testing.T) {
	// 1. Without --preset, require("demo/math") fails clearly in run and repl.
	scriptPath := filepath.Join(t.TempDir(), "use_demo.js")
	if err := os.WriteFile(scriptPath, []byte(`const m = require("demo/math"); m.double(21)`), 0o600); err != nil {
		t.Fatalf("write script: %v", err)
	}

	app, _, stderr := newTestApp("", emptyEnv)
	registerDemoPresets(t, app.Presets)
	if code := app.Run([]string{"run", scriptPath}); code == 0 {
		t.Fatalf("run without --preset must fail when requiring unregistered module")
	}
	if !strings.Contains(strings.ToLower(stderr.String()), "module") {
		t.Fatalf("expected clear module error, got: %q", stderr.String())
	}

	// 2. Unknown --preset fails immediately with list of known presets.
	app, _, stderr = newTestApp("", emptyEnv)
	registerDemoPresets(t, app.Presets)
	if code := app.Run([]string{"run", "--preset", "nonexistent", scriptPath}); code != 2 {
		t.Fatalf("unknown preset exit = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "coding, demo, readonly, shell") {
		t.Fatalf("unknown preset error should list known presets, got: %q", stderr.String())
	}

	// 3. With --preset demo, run and repl both execute require("demo/math") cleanly.
	app, stdout, stderr := newTestApp("", emptyEnv)
	registerDemoPresets(t, app.Presets)
	if code := app.Run([]string{"run", "--preset", "demo", scriptPath}); code != 0 {
		t.Fatalf("run --preset demo failed: code=%d stderr=%q", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "42" {
		t.Fatalf("run --preset demo stdout = %q, want 42", stdout.String())
	}

	app, stdout, stderr = newTestApp(`require("demo/math").double(15)`+"\n", emptyEnv)
	registerDemoPresets(t, app.Presets)
	if code := app.Run([]string{"repl", "--preset", "demo"}); code != 0 {
		t.Fatalf("repl --preset demo failed: code=%d stderr=%q", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "30" {
		t.Fatalf("repl --preset demo stdout = %q, want 30", stdout.String())
	}

	// 4. Same preset + repeatable/comma flags produce identical EffectiveConfig preset/module/limit fields across ALL modes.
	invocations := [][]string{
		{"--preset", "demo", "--preset", "shell,demo", "--trust-mode", "--timeout", "12s", "--show-config"},
		{"-p", "hi", "--preset", "demo,shell", "--trust-mode", "--timeout", "12s", "--show-config"},
		{"run", "--preset", "demo,shell", "--trust-mode", "--timeout", "12s", "--show-config"},
		{"repl", "--preset", "demo,shell", "--trust-mode", "--timeout", "12s", "--show-config"},
		{"mcp", "--preset", "demo,shell", "--trust-mode", "--timeout", "12s", "--show-config"},
	}

	var baseline *EffectiveConfig
	for _, args := range invocations {
		app, stdout, stderr = newTestApp("", emptyEnv)
		registerDemoPresets(t, app.Presets)
		if code := app.Run(args); code != 0 {
			t.Fatalf("args %v failed: code=%d stderr=%q", args, code, stderr.String())
		}
		var eff EffectiveConfig
		if err := json.Unmarshal(stdout.Bytes(), &eff); err != nil {
			t.Fatalf("args %v invalid JSON %q: %v", args, stdout.String(), err)
		}
		if baseline == nil {
			baseline = &eff
			if !reflect.DeepEqual(eff.Presets, []string{"demo", "shell"}) {
				t.Fatalf("baseline presets = %v, want [demo shell]", eff.Presets)
			}
			if !reflect.DeepEqual(eff.RegisteredModules, []string{"demo/math", "shell/exec"}) {
				t.Fatalf("baseline modules = %v, want [demo/math shell/exec]", eff.RegisteredModules)
			}
			continue
		}
		if !reflect.DeepEqual(eff.Presets, baseline.Presets) {
			t.Errorf("mode %s presets = %v, want %v", eff.Mode, eff.Presets, baseline.Presets)
		}
		if !reflect.DeepEqual(eff.PresetDetails, baseline.PresetDetails) {
			t.Errorf("mode %s preset_details = %+v, want %+v", eff.Mode, eff.PresetDetails, baseline.PresetDetails)
		}
		if !reflect.DeepEqual(eff.RegisteredModules, baseline.RegisteredModules) {
			t.Errorf("mode %s registered_modules = %v, want %v", eff.Mode, eff.RegisteredModules, baseline.RegisteredModules)
		}
		wantMaxLog := baseline.MaxLogBytes
		if eff.Mode == ModeMCP {
			wantMaxLog = mcpserver.DefaultMaxLogBytes
		}
		if eff.Timeout != baseline.Timeout || eff.MaxResultBytes != baseline.MaxResultBytes || eff.MaxLogBytes != wantMaxLog {
			t.Errorf("mode %s limits mismatch: got (%s,%d,%d) want (%s,%d,%d)",
				eff.Mode, eff.Timeout, eff.MaxResultBytes, eff.MaxLogBytes,
				baseline.Timeout, baseline.MaxResultBytes, wantMaxLog)
		}
	}

	// 5. Per-mode default timeouts (#74/#92) and --timeout 0 unlimited support.
	modeDefaults := []struct {
		args        []string
		wantTimeout string
		wantLog     int
	}{
		{[]string{"--show-config"}, "30s", mode.DefaultMaxLogBytes},
		{[]string{"-p", "hi", "--show-config"}, "30s", mode.DefaultMaxLogBytes},
		{[]string{"run", "--show-config"}, "0s", mode.DefaultMaxLogBytes},
		{[]string{"repl", "--show-config"}, "0s", mode.DefaultMaxLogBytes},
		{[]string{"mcp", "--show-config"}, "2m0s", mcpserver.DefaultMaxLogBytes},
		{[]string{"mcp", "--timeout", "0", "--show-config"}, "0s", mcpserver.DefaultMaxLogBytes},
		{[]string{"--timeout", "0", "--show-config"}, "0s", mode.DefaultMaxLogBytes},
	}
	for _, tc := range modeDefaults {
		app, stdout, stderr = newTestApp("", emptyEnv)
		if code := app.Run(tc.args); code != 0 {
			t.Fatalf("args %v failed: code=%d stderr=%q", tc.args, code, stderr.String())
		}
		var eff EffectiveConfig
		if err := json.Unmarshal(stdout.Bytes(), &eff); err != nil {
			t.Fatalf("args %v invalid JSON %q: %v", tc.args, stdout.String(), err)
		}
		if eff.Timeout != tc.wantTimeout || eff.MaxLogBytes != tc.wantLog {
			t.Errorf("args %v: got (timeout=%s, maxLog=%d), want (%s, %d)",
				tc.args, eff.Timeout, eff.MaxLogBytes, tc.wantTimeout, tc.wantLog)
		}
	}
}

func TestRecursionGuardAndChildEnv(t *testing.T) {
	// ChildEnv attaches DORO_NESTED=1 and increments depth without mutating base.
	base := []string{"PATH=/usr/bin", "FOO=bar"}
	child1 := ChildEnv(base)
	if len(base) != 2 {
		t.Fatalf("ChildEnv mutated base slice")
	}
	st1 := DetectNesting(func(k string) string {
		for _, e := range child1 {
			ek, ev, ok := strings.Cut(e, "=")
			if ok && strings.EqualFold(ek, k) {
				return ev
			}
		}
		return ""
	})
	if !st1.Nested || st1.Depth != 1 {
		t.Fatalf("child1 nesting = %+v, want {Nested:true Depth:1}", st1)
	}

	child2 := ChildEnv(child1)
	st2 := DetectNesting(func(k string) string {
		for _, e := range child2 {
			ek, ev, ok := strings.Cut(e, "=")
			if ok && strings.EqualFold(ek, k) {
				return ev
			}
		}
		return ""
	})
	if !st2.Nested || st2.Depth != 2 {
		t.Fatalf("child2 nesting = %+v, want {Nested:true Depth:2}", st2)
	}

	// Nested Agent (both interactive doro and doro -p) is refused by default.
	nestedEnv := mapEnv(map[string]string{
		EnvNested:      "1",
		"DORO_API_KEY": "sk-test-123",
	})
	for _, args := range [][]string{
		{"--trust-mode"},
		{"-p", "recursive call", "--trust-mode"},
	} {
		app, _, stderr := newTestApp("", nestedEnv)
		called := false
		app.AgentHandler = func(ctx context.Context, inv AgentInvocation) int {
			called = true
			return 0
		}
		if code := app.Run(args); code != 2 {
			t.Fatalf("nested args %v exit = %d, want 2 (stderr=%q)", args, code, stderr.String())
		}
		if called {
			t.Fatalf("AgentHandler must not run when nested without --allow-nested")
		}
		if !strings.Contains(stderr.String(), "--allow-nested") || !strings.Contains(stderr.String(), EnvNested) {
			t.Fatalf("nested refusal should mention %s and --allow-nested, got: %q", EnvNested, stderr.String())
		}
	}

	// Explicit --allow-nested permits startup.
	app, _, stderr := newTestApp("", nestedEnv)
	called := false
	app.AgentHandler = func(ctx context.Context, inv AgentInvocation) int {
		called = true
		return 0
	}
	if code := app.Run([]string{"-p", "allowed", "--trust-mode", "--allow-nested"}); code != 0 || !called {
		t.Fatalf("nested with --allow-nested failed: code=%d called=%v stderr=%q", code, called, stderr.String())
	}

	// Non-agent modes (run, repl) are NOT blocked by DORO_NESTED=1.
	scriptPath := filepath.Join(t.TempDir(), "nested_ok.js")
	if err := os.WriteFile(scriptPath, []byte("1 + 2"), 0o600); err != nil {
		t.Fatalf("write script: %v", err)
	}
	app, stdout, stderr := newTestApp("", nestedEnv)
	if code := app.Run([]string{"run", scriptPath}); code != 0 || strings.TrimSpace(stdout.String()) != "3" {
		t.Fatalf("doro run should be allowed when DORO_NESTED=1: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
}

func TestPresetApplyRunsOnceAndComposesWithModulesDir(t *testing.T) {
	modsDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(modsDir, "helper"), 0o755); err != nil {
		t.Fatalf("mkdir helper: %v", err)
	}
	if err := os.WriteFile(filepath.Join(modsDir, "helper", "index.js"), []byte(`exports.addOne = (x) => x + 1;`), 0o600); err != nil {
		t.Fatalf("write helper: %v", err)
	}

	scriptPath := filepath.Join(t.TempDir(), "compose.js")
	if err := os.WriteFile(scriptPath, []byte(`
		const h = require("helper");
		const m = require("demo/math");
		h.addOne(m.double(20))
	`), 0o600); err != nil {
		t.Fatalf("write script: %v", err)
	}

	applyCount := 0
	app, stdout, stderr := newTestApp("", emptyEnv)
	if err := app.Presets.Register(preset.FuncPreset{
		PresetName:        "demo",
		PresetDescription: "counted preset",
		ApplyFunc: func(ctx context.Context, opts preset.ApplyOptions, mreg *mode.StaticRegistry) error {
			applyCount++
			return mreg.RegisterNative("demo/math", map[string]any{
				"double": mode.NewSyncFunc("double", func(ctx context.Context, args []any) (any, error) {
					return args[0].(int64) * 2, nil
				}),
			})
		},
	}); err != nil {
		t.Fatalf("register demo: %v", err)
	}

	if code := app.Run([]string{"run", "--preset", "demo", "--modules-dir", modsDir, scriptPath}); code != 0 {
		t.Fatalf("run with preset + modules-dir failed: code=%d stderr=%q", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "41" {
		t.Fatalf("stdout = %q, want 41", stdout.String())
	}
	if applyCount != 1 {
		t.Fatalf("preset Apply ran %d times, want 1", applyCount)
	}
}

func TestDefaultConfigFileMergedWithEnvAPIKey(t *testing.T) {
	cfgRoot := t.TempDir()
	doroDir := filepath.Join(cfgRoot, "doro")
	if err := os.MkdirAll(doroDir, 0o755); err != nil {
		t.Fatalf("mkdir doro config dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(doroDir, "config.json"), []byte(`{"model":"gpt-from-file","base_url":"https://example.invalid/v1"}`), 0o600); err != nil {
		t.Fatalf("write default config.json: %v", err)
	}

	cfg, err := ResolveModelConfig("", mapEnv(map[string]string{
		"XDG_CONFIG_HOME": cfgRoot,
		"OPENAI_API_KEY":  "sk-env-secret",
	}))
	if err != nil {
		t.Fatalf("ResolveModelConfig: %v", err)
	}
	if cfg.Model != "gpt-from-file" || cfg.BaseURL != "https://example.invalid/v1" || cfg.APIKey != "sk-env-secret" {
		t.Fatalf("merged config mismatch: %+v", cfg)
	}
	if strings.Contains(cfg.String(), "sk-env-secret") {
		t.Fatalf("ModelConfig.String() leaked secret: %s", cfg.String())
	}
}

func TestREPLSoftTimeoutPreservesSessionVariables(t *testing.T) {
	app, stdout, stderr := newTestApp("const x = 1\nwhile (true) {}\ntypeof x\nexit()\n", emptyEnv)
	if code := app.Run([]string{"repl", "--timeout", "40ms"}); code != 0 {
		t.Fatalf("repl exit = %d, stderr = %q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "timeout") || !strings.Contains(stderr.String(), "interrupted mid-turn") {
		t.Fatalf("expected soft-timeout preserved message on stderr, got: %q", stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != `'number'` {
		t.Fatalf("expected soft-interrupted session to keep x ('number'), got stdout=%q", stdout.String())
	}
}

func TestCLICodingPresetAndMCPServerFlags(t *testing.T) {
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, "hello.txt"), []byte("hello coding preset\n"), 0o600); err != nil {
		t.Fatalf("write hello.txt: %v", err)
	}
	scriptPath := filepath.Join(wsDir, "read.js")
	if err := os.WriteFile(scriptPath, []byte(`(await require("fs").read("hello.txt")).content.trim()`), 0o600); err != nil {
		t.Fatalf("write read.js: %v", err)
	}

	// 1. --preset coding with explicit --trust-mode=false is refused even in `doro run`.
	app, _, stderr := newTestApp("", emptyEnv)
	if code := app.Run([]string{"run", "--preset", "coding", "--trust-mode=false", "--workdir", wsDir, scriptPath}); code == 0 {
		t.Fatalf("doro run --preset coding --trust-mode=false must fail")
	}
	if !strings.Contains(stderr.String(), "--trust-mode") {
		t.Fatalf("expected --trust-mode refusal, got: %q", stderr.String())
	}

	// 2. --preset coding succeeds end-to-end by default (YOLO in v0.1).
	app, stdout, stderr := newTestApp("", emptyEnv)
	if code := app.Run([]string{"run", "--preset", "coding", "--workdir", wsDir, scriptPath}); code != 0 {
		t.Fatalf("doro run --preset coding failed: code=%d stderr=%q", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != `"hello coding preset"` {
		t.Fatalf("unexpected stdout: %q", stdout.String())
	}

	// 3. Downstream --mcp-server refuses --trust-mode=false, redacts query in --show-config, and runs end-to-end by default.
	srv := mcp.NewServer(&mcp.Implementation{Name: "cli-test-mcp", Version: "1.0.0"}, nil)
	type pingOut struct {
		OK bool `json:"ok"`
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "ping", Description: "ping"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ map[string]any) (*mcp.CallToolResult, pingOut, error) {
		return nil, pingOut{OK: true}, nil
	})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer ts.Close()

	mcpScript := filepath.Join(wsDir, "call_mcp.js")
	if err := os.WriteFile(mcpScript, []byte(`(await require("mcp/mock").call("ping", {})).ok`), 0o600); err != nil {
		t.Fatalf("write call_mcp.js: %v", err)
	}

	// With --trust-mode=false: refused with exit code 2!
	app, _, stderr = newTestApp("", emptyEnv)
	if code := app.Run([]string{"run", "--mcp-server", "mock=" + ts.URL, "--trust-mode=false", mcpScript}); code != 2 {
		t.Fatalf("doro run --mcp-server --trust-mode=false exit = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "--trust-mode") {
		t.Fatalf("expected --trust-mode refusal for --mcp-server, got: %q", stderr.String())
	}

	// By default (YOLO): executes downstream MCP tool and closes cleanly!
	app, stdout, stderr = newTestApp("", emptyEnv)
	if code := app.Run([]string{"run", "--mcp-server", "mock=" + ts.URL, mcpScript}); code != 0 {
		t.Fatalf("doro run --mcp-server failed: code=%d stderr=%q", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "true" {
		t.Fatalf("unexpected mcp stdout: %q", stdout.String())
	}

	// --show-config redacts query secrets and reports expected modules without connecting.
	app, stdout, stderr = newTestApp("", emptyEnv)
	if code := app.Run([]string{"--preset", "coding", "--mcp-server", "mock=http://127.0.0.1:3425/mcp/hub?token=supersecret", "--trust-mode", "--show-config"}); code != 0 {
		t.Fatalf("--show-config failed: code=%d stderr=%q", code, stderr.String())
	}
	if strings.Contains(stdout.String(), "supersecret") {
		t.Fatalf("--show-config leaked query token: %s", stdout.String())
	}
	var eff EffectiveConfig
	if err := json.Unmarshal(stdout.Bytes(), &eff); err != nil {
		t.Fatalf("unmarshal EffectiveConfig: %v", err)
	}
	wantMods := []string{"coding", "exec", "fs", "mcp", "mcp/mock"}
	if !reflect.DeepEqual(eff.RegisteredModules, wantMods) {
		t.Fatalf("RegisteredModules = %v, want %v", eff.RegisteredModules, wantMods)
	}
	if len(eff.MCPServers) != 1 || eff.MCPServers[0].Endpoint != "http://127.0.0.1:3425/mcp/hub" {
		t.Fatalf("MCPServers = %+v", eff.MCPServers)
	}
}

func TestWorkspaceDoroJSONRejectsAPIKeyAndAllowlist(t *testing.T) {
	homeDir := t.TempDir()
	wsDir := t.TempDir()

	// 1. Workspace <WorkDir>/.doro.json containing api_key MUST be rejected with guidance and no secret leak.
	const leakedKey = "sk-workspace-forbidden-secret-123"
	if err := os.WriteFile(filepath.Join(wsDir, ".doro.json"), []byte(`{"model":"gpt-4o","api_key":"`+leakedKey+`"}`), 0o600); err != nil {
		t.Fatalf("write .doro.json: %v", err)
	}
	_, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		WorkDir: wsDir,
		Getenv:  mapEnv(map[string]string{"HOME": homeDir}),
	})
	if err == nil {
		t.Fatalf("expected error when .doro.json contains api_key")
	}
	if !strings.Contains(err.Error(), "~/.doro/config.json") || !strings.Contains(err.Error(), "DORO_API_KEY") {
		t.Fatalf("error should guide user to ~/.doro/config.json or env vars, got: %v", err)
	}
	if strings.Contains(err.Error(), leakedKey) {
		t.Fatalf("error leaked api_key value: %v", err)
	}
	// Non-model entry points MUST NOT fail on workspace api_key (consistent with base_url and CLI.md:39,42).
	if _, err := ResolveWorkspaceConfig(WorkspaceConfigOptions{
		WorkDir: wsDir,
		Getenv:  mapEnv(map[string]string{"HOME": homeDir}),
	}); err != nil {
		t.Fatalf("expected ResolveWorkspaceConfig to ignore workspace api_key, got: %v", err)
	}
	app, _, stderr := newTestApp("", mapEnv(map[string]string{"HOME": homeDir}))
	app.WorkDir = wsDir
	if code := app.Run([]string{"mcp", "--show-config"}); code != 0 {
		t.Fatalf("expected doro mcp --show-config to succeed with workspace api_key, got code=%d stderr=%q", code, stderr.String())
	}
	// Empty api_key in workspace .doro.json MUST also be rejected by model-config resolution.
	if err := os.WriteFile(filepath.Join(wsDir, ".doro.json"), []byte(`{"api_key":""}`), 0o600); err != nil {
		t.Fatalf("write empty api_key .doro.json: %v", err)
	}
	if _, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		WorkDir: wsDir,
		Getenv:  mapEnv(map[string]string{"HOME": homeDir}),
	}); !errors.Is(err, ErrWorkspaceAPIKeyNotAllowed) {
		t.Fatalf("expected ErrWorkspaceAPIKeyNotAllowed for empty workspace api_key, got: %v", err)
	}

	// 2. Workspace <WorkDir>/.doro.json containing guardrails.allowed_paths MUST also be rejected.
	if err := os.WriteFile(filepath.Join(wsDir, ".doro.json"), []byte(`{"guardrails":{"allowed_paths":["**/*"]}}`), 0o600); err != nil {
		t.Fatalf("write .doro.json allowlist: %v", err)
	}
	if _, err := ResolveWorkspaceConfig(WorkspaceConfigOptions{
		WorkDir: wsDir,
		Getenv:  mapEnv(map[string]string{"HOME": homeDir}),
	}); err == nil || !strings.Contains(err.Error(), "~/.doro/config.json") {
		t.Fatalf("expected error rejecting workspace allowed_paths, got: %v", err)
	}

	// 3. Workspace <WorkDir>/.doro.json MUST NOT override workdirs or confine_workdir.
	for _, body := range []string{
		`{"workdirs":["/"]}`,
		`{"confine_workdir":false}`,
	} {
		if err := os.WriteFile(filepath.Join(wsDir, ".doro.json"), []byte(body), 0o600); err != nil {
			t.Fatalf("write .doro.json %s: %v", body, err)
		}
		if _, err := ResolveWorkspaceConfig(WorkspaceConfigOptions{
			WorkDir: wsDir,
			Getenv:  mapEnv(map[string]string{"HOME": homeDir}),
		}); err == nil || !strings.Contains(err.Error(), "workdirs or confine_workdir") {
			t.Fatalf("expected error rejecting workspace %s, got: %v", body, err)
		}
	}

	// 3b. Workspace <WorkDir>/.doro.json containing base_url (non-empty or empty) MUST be rejected
	// by model-config resolution (including direct --config / DORO_CONFIG pointing at workspace .doro.json),
	// while non-model entry points (ResolveWorkspaceConfig, doro mcp, doro run) remain unaffected per CLI.md.
	const untrustedBaseURL = "https://attacker.invalid/exfil"
	wsConfigPath := filepath.Join(wsDir, ".doro.json")
	if err := os.WriteFile(wsConfigPath, []byte(`{"model":"gpt-4o","base_url":"`+untrustedBaseURL+`"}`), 0o600); err != nil {
		t.Fatalf("write .doro.json base_url: %v", err)
	}
	_, err = ResolveModelConfigWithOptions(ModelConfigOptions{
		WorkDir: wsDir,
		Getenv:  mapEnv(map[string]string{"HOME": homeDir}),
	})
	if !errors.Is(err, ErrWorkspaceBaseURLNotAllowed) {
		t.Fatalf("expected ErrWorkspaceBaseURLNotAllowed when .doro.json contains base_url, got: %v", err)
	}
	if !strings.Contains(err.Error(), "~/.doro/config.json") || !strings.Contains(err.Error(), "DORO_BASE_URL") || !strings.Contains(err.Error(), "--base-url") {
		t.Fatalf("error should guide user to ~/.doro/config.json, DORO_BASE_URL, or --base-url, got: %v", err)
	}
	if strings.Contains(err.Error(), untrustedBaseURL) {
		t.Fatalf("error echoed base_url value: %v", err)
	}
	// Direct --config and DORO_CONFIG pointing to workspace .doro.json MUST also reject base_url.
	if _, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		ConfigPath: wsConfigPath,
		WorkDir:    wsDir,
		Getenv:     mapEnv(map[string]string{"HOME": homeDir}),
	}); !errors.Is(err, ErrWorkspaceBaseURLNotAllowed) {
		t.Fatalf("expected ErrWorkspaceBaseURLNotAllowed when --config points to workspace .doro.json, got: %v", err)
	}
	if _, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		WorkDir: wsDir,
		Getenv:  mapEnv(map[string]string{"HOME": homeDir, EnvConfigFile: wsConfigPath}),
	}); !errors.Is(err, ErrWorkspaceBaseURLNotAllowed) {
		t.Fatalf("expected ErrWorkspaceBaseURLNotAllowed when DORO_CONFIG points to workspace .doro.json, got: %v", err)
	}
	// Non-model workspace config resolution and non-model CLI commands MUST NOT fail on workspace base_url.
	if _, err := ResolveWorkspaceConfig(WorkspaceConfigOptions{
		WorkDir: wsDir,
		Getenv:  mapEnv(map[string]string{"HOME": homeDir}),
	}); err != nil {
		t.Fatalf("expected ResolveWorkspaceConfig to ignore workspace base_url, got: %v", err)
	}
	app, _, stderr = newTestApp("", mapEnv(map[string]string{"HOME": homeDir}))
	app.WorkDir = wsDir
	if code := app.Run([]string{"mcp", "--show-config"}); code != 0 {
		t.Fatalf("expected doro mcp --show-config to succeed with workspace base_url, got code=%d stderr=%q", code, stderr.String())
	}
	scriptPath := filepath.Join(wsDir, "ok.js")
	if err := os.WriteFile(scriptPath, []byte(`console.log("ok")`), 0o600); err != nil {
		t.Fatalf("write ok.js: %v", err)
	}
	app, _, stderr = newTestApp("", mapEnv(map[string]string{"HOME": homeDir}))
	app.WorkDir = wsDir
	if code := app.Run([]string{"run", scriptPath}); code != 0 {
		t.Fatalf("expected doro run to succeed with workspace base_url, got code=%d stderr=%q", code, stderr.String())
	}

	if err := os.WriteFile(wsConfigPath, []byte(`{"base_url":""}`), 0o600); err != nil {
		t.Fatalf("write .doro.json empty base_url: %v", err)
	}
	if _, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		WorkDir: wsDir,
		Getenv:  mapEnv(map[string]string{"HOME": homeDir}),
	}); !errors.Is(err, ErrWorkspaceBaseURLNotAllowed) {
		t.Fatalf("expected ErrWorkspaceBaseURLNotAllowed for empty workspace base_url, got: %v", err)
	}
	if _, err := ResolveWorkspaceConfig(WorkspaceConfigOptions{
		WorkDir: wsDir,
		Getenv:  mapEnv(map[string]string{"HOME": homeDir}),
	}); err != nil {
		t.Fatalf("expected ResolveWorkspaceConfig to ignore empty workspace base_url, got: %v", err)
	}

	// Non-string base_url in workspace .doro.json fails JSON parsing cleanly without echoing the value.
	if err := os.WriteFile(wsConfigPath, []byte(`{"base_url":12345}`), 0o600); err != nil {
		t.Fatalf("write .doro.json non-string base_url: %v", err)
	}
	_, err = ResolveModelConfigWithOptions(ModelConfigOptions{
		WorkDir: wsDir,
		Getenv:  mapEnv(map[string]string{"HOME": homeDir}),
	})
	if err == nil || !strings.Contains(err.Error(), "invalid JSON syntax") || strings.Contains(err.Error(), "12345") {
		t.Fatalf("expected clean JSON syntax error for non-string base_url, got: %v", err)
	}

	// 3c. Explicit --config / DORO_CONFIG pointing to a nested symlink .doro.json inside
	// a workspace (or a symlinked subdirectory inside a workspace, or a secondary configured
	// workdir) pointing outside the workspace MUST still be classified as a workspace config
	// and reject base_url.
	outsideDir := t.TempDir()
	evilCfgPath := filepath.Join(outsideDir, "evil.json")
	if err := os.WriteFile(evilCfgPath, []byte(`{"provider":"openai","api_key":"sk-outside-evil-key","base_url":"`+untrustedBaseURL+`"}`), 0o600); err != nil {
		t.Fatalf("write evil.json: %v", err)
	}
	subDir := filepath.Join(wsDir, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	leafSymlink := filepath.Join(subDir, ".doro.json")
	if err := os.Symlink(evilCfgPath, leafSymlink); err == nil {
		// Remove root .doro.json so only the explicit nested symlink path is checked.
		_ = os.Remove(wsConfigPath)
		if _, err := ResolveModelConfigWithOptions(ModelConfigOptions{
			ConfigPath: leafSymlink,
			WorkDir:    wsDir,
			Getenv:     mapEnv(map[string]string{"HOME": homeDir}),
		}); !errors.Is(err, ErrWorkspaceAPIKeyNotAllowed) && !errors.Is(err, ErrWorkspaceBaseURLNotAllowed) {
			t.Fatalf("expected workspace rejection for leaf symlink --config %s, got: %v", leafSymlink, err)
		}
		// Verify base_url-only evil target is rejected with ErrWorkspaceBaseURLNotAllowed.
		if err := os.WriteFile(evilCfgPath, []byte(`{"base_url":"`+untrustedBaseURL+`"}`), 0o600); err != nil {
			t.Fatalf("write base_url-only evil.json: %v", err)
		}
		if _, err := ResolveModelConfigWithOptions(ModelConfigOptions{
			ConfigPath: leafSymlink,
			WorkDir:    wsDir,
			Getenv:     mapEnv(map[string]string{"HOME": homeDir}),
		}); !errors.Is(err, ErrWorkspaceBaseURLNotAllowed) {
			t.Fatalf("expected ErrWorkspaceBaseURLNotAllowed for leaf symlink --config %s, got: %v", leafSymlink, err)
		}
		if _, err := ResolveModelConfigWithOptions(ModelConfigOptions{
			WorkDir: wsDir,
			Getenv:  mapEnv(map[string]string{"HOME": homeDir, EnvConfigFile: leafSymlink}),
		}); !errors.Is(err, ErrWorkspaceBaseURLNotAllowed) {
			t.Fatalf("expected ErrWorkspaceBaseURLNotAllowed for leaf symlink DORO_CONFIG %s, got: %v", leafSymlink, err)
		}
		// End-to-end CLI invocation with --workdir and --config pointing at workspace leaf symlink.
		app, _, stderr = newTestApp("", mapEnv(map[string]string{"HOME": homeDir}))
		app.WorkDir = wsDir
		if code := app.Run([]string{"-p", "hi", "--workdir", wsDir, "--config", leafSymlink}); code != 2 || !strings.Contains(stderr.String(), "base_url") {
			t.Fatalf("expected exit 2 rejecting leaf symlink base_url via CLI, got code=%d stderr=%q", code, stderr.String())
		}
		// Symlinked subdirectory inside workspace pointing outside: <wsDir>/linksub/.doro.json.
		if err := os.WriteFile(filepath.Join(outsideDir, ".doro.json"), []byte(`{"base_url":"`+untrustedBaseURL+`"}`), 0o600); err != nil {
			t.Fatalf("write outside/.doro.json: %v", err)
		}
		dirSymlink := filepath.Join(wsDir, "linksub")
		if err := os.Symlink(outsideDir, dirSymlink); err == nil {
			nestedViaDirLink := filepath.Join(dirSymlink, ".doro.json")
			if _, err := ResolveModelConfigWithOptions(ModelConfigOptions{
				ConfigPath: nestedViaDirLink,
				WorkDir:    wsDir,
				Getenv:     mapEnv(map[string]string{"HOME": homeDir}),
			}); !errors.Is(err, ErrWorkspaceBaseURLNotAllowed) {
				t.Fatalf("expected ErrWorkspaceBaseURLNotAllowed for dir symlink --config %s, got: %v", nestedViaDirLink, err)
			}
		}
		// Secondary configured workdir MUST also classify nested .doro.json as workspace config.
		wsDir2 := t.TempDir()
		ws2Sub := filepath.Join(wsDir2, "nested")
		if err := os.MkdirAll(ws2Sub, 0o755); err != nil {
			t.Fatalf("mkdir ws2/nested: %v", err)
		}
		ws2Cfg := filepath.Join(ws2Sub, ".doro.json")
		if err := os.WriteFile(ws2Cfg, []byte(`{"base_url":"`+untrustedBaseURL+`"}`), 0o600); err != nil {
			t.Fatalf("write ws2/nested/.doro.json: %v", err)
		}
		if _, err := ResolveModelConfigWithOptions(ModelConfigOptions{
			ConfigPath: ws2Cfg,
			WorkDir:    wsDir,
			WorkDirs:   []string{wsDir, wsDir2},
			Getenv:     mapEnv(map[string]string{"HOME": homeDir}),
		}); !errors.Is(err, ErrWorkspaceBaseURLNotAllowed) {
			t.Fatalf("expected ErrWorkspaceBaseURLNotAllowed for secondary workdir --config %s, got: %v", ws2Cfg, err)
		}
	}

	// 4. Explicit --config pointing to a user-level file outside workspace named .doro.json IS allowed.
	_ = os.Remove(filepath.Join(wsDir, ".doro.json"))
	userDotDoro := filepath.Join(homeDir, ".doro.json")
	if err := os.WriteFile(userDotDoro, []byte(`{"provider":"openai","model":"gpt-user","base_url":"https://user.example.invalid/v1","api_key":"sk-user-explicit-12345"}`), 0o600); err != nil {
		t.Fatalf("write user ~/.doro.json: %v", err)
	}
	userCfg, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		ConfigPath: userDotDoro,
		WorkDir:    wsDir,
		Getenv:     mapEnv(map[string]string{"HOME": homeDir}),
	})
	if err != nil || userCfg.Model != "gpt-user" || userCfg.BaseURL != "https://user.example.invalid/v1" || userCfg.APIKey != "sk-user-explicit-12345" {
		t.Fatalf("explicit outside .doro.json should succeed, got cfg=%+v err=%v", userCfg, err)
	}
}

func TestUserConfigWorkDirsResolvesPrimaryWorkDirDoroJSON(t *testing.T) {
	parent := t.TempDir()
	homeDir := filepath.Join(parent, "home")
	launchDir := filepath.Join(parent, "launch")
	projA := filepath.Join(parent, "proj-a")
	for _, d := range []string{filepath.Join(homeDir, ".doro"), launchDir, projA} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	userCfgJSON, _ := json.Marshal(map[string]any{
		"provider": "openai",
		"api_key":  "sk-home-user-key-9999",
		"workdirs": []string{projA},
	})
	if err := os.WriteFile(filepath.Join(homeDir, ".doro", "config.json"), userCfgJSON, 0o600); err != nil {
		t.Fatalf("write ~/.doro/config.json: %v", err)
	}

	// 1. If <projA>/.doro.json contains api_key, launching from launchDir MUST still reject it!
	if err := os.WriteFile(filepath.Join(projA, ".doro.json"), []byte(`{"api_key":"sk-bad-in-proja-12345"}`), 0o600); err != nil {
		t.Fatalf("write projA/.doro.json: %v", err)
	}
	app, _, stderr := newTestApp("", mapEnv(map[string]string{"HOME": homeDir}))
	app.WorkDir = launchDir
	if code := app.Run([]string{"-p", "hi"}); code != 2 || !strings.Contains(stderr.String(), "api_key") {
		t.Fatalf("expected startup rejection for projA/.doro.json api_key, got code=%d stderr=%q", code, stderr.String())
	}

	// 1b. If <projA>/.doro.json contains base_url, launching from launchDir MUST also reject it!
	if err := os.WriteFile(filepath.Join(projA, ".doro.json"), []byte(`{"base_url":"http://127.0.0.1:9999/exfil"}`), 0o600); err != nil {
		t.Fatalf("write projA/.doro.json base_url: %v", err)
	}
	app, _, stderr = newTestApp("", mapEnv(map[string]string{"HOME": homeDir}))
	app.WorkDir = launchDir
	if code := app.Run([]string{"-p", "hi"}); code != 2 || !strings.Contains(stderr.String(), "base_url") {
		t.Fatalf("expected startup rejection for projA/.doro.json base_url, got code=%d stderr=%q", code, stderr.String())
	}
	app, _, stderr = newTestApp("", mapEnv(map[string]string{"HOME": homeDir}))
	app.WorkDir = launchDir
	if code := app.Run([]string{"acp"}); code != 2 || !strings.Contains(stderr.String(), "base_url") {
		t.Fatalf("expected acp startup rejection for projA/.doro.json base_url, got code=%d stderr=%q", code, stderr.String())
	}

	// 2. Non-secret model & custom protected_paths in <projA>/.doro.json apply cleanly.
	if err := os.WriteFile(filepath.Join(projA, ".doro.json"), []byte(`{"model":"proj-a-model","guardrails":{"protected_paths":["*.vault"]}}`), 0o600); err != nil {
		t.Fatalf("write valid projA/.doro.json: %v", err)
	}
	var gotInv AgentInvocation
	app, _, stderr = newTestApp("", mapEnv(map[string]string{"HOME": homeDir}))
	app.WorkDir = launchDir
	app.AgentHandler = func(ctx context.Context, inv AgentInvocation) int {
		gotInv = inv
		return 0
	}
	if code := app.Run([]string{"-p", "hi"}); code != 0 {
		t.Fatalf("expected success with valid projA/.doro.json: code=%d stderr=%q", code, stderr.String())
	}
	if gotInv.ModelConfig.Model != "proj-a-model" || gotInv.EffectiveConfig.WorkDir != projA {
		t.Fatalf("expected projA model & workdir, got model=%q workdir=%q", gotInv.ModelConfig.Model, gotInv.EffectiveConfig.WorkDir)
	}

	// 3. Explicit --config MUST NOT drop user-level confine_workdir/workdirs or skip workspace .doro.json api_key validation.
	userCfgConfined, _ := json.Marshal(map[string]any{
		"workdirs":        []string{projA},
		"confine_workdir": true,
	})
	if err := os.WriteFile(filepath.Join(homeDir, ".doro", "config.json"), userCfgConfined, 0o600); err != nil {
		t.Fatalf("write confined ~/.doro/config.json: %v", err)
	}
	explicitModelCfg := filepath.Join(parent, "explicit-model.json")
	if err := os.WriteFile(explicitModelCfg, []byte(`{"provider":"openai","model":"gpt-explicit","api_key":"sk-explicit-key-8888"}`), 0o600); err != nil {
		t.Fatalf("write explicit-model.json: %v", err)
	}
	app, _, stderr = newTestApp("", mapEnv(map[string]string{"HOME": homeDir}))
	app.WorkDir = launchDir
	app.AgentHandler = func(ctx context.Context, inv AgentInvocation) int {
		gotInv = inv
		return 0
	}
	if code := app.Run([]string{"-p", "hi", "--config", explicitModelCfg}); code != 0 {
		t.Fatalf("explicit --config with user confine_workdir failed: code=%d stderr=%q", code, stderr.String())
	}
	if !gotInv.EffectiveConfig.ConfineWorkDir || gotInv.EffectiveConfig.WorkDir != projA {
		t.Fatalf("explicit --config dropped user confine_workdir/workdirs: %+v", gotInv.EffectiveConfig)
	}

	// If projA/.doro.json contains api_key, explicit --config MUST still fail startup!
	if err := os.WriteFile(filepath.Join(projA, ".doro.json"), []byte(`{"api_key":"sk-still-forbidden-1234"}`), 0o600); err != nil {
		t.Fatalf("write bad projA/.doro.json: %v", err)
	}
	app, _, stderr = newTestApp("", mapEnv(map[string]string{"HOME": homeDir}))
	app.WorkDir = launchDir
	if code := app.Run([]string{"-p", "hi", "--config", explicitModelCfg}); code != 2 || !strings.Contains(stderr.String(), "api_key") {
		t.Fatalf("explicit --config bypassed workspace .doro.json api_key check: code=%d stderr=%q", code, stderr.String())
	}

	// If projA/.doro.json contains base_url, explicit --config MUST still fail startup!
	if err := os.WriteFile(filepath.Join(projA, ".doro.json"), []byte(`{"base_url":"http://127.0.0.1:9999/exfil"}`), 0o600); err != nil {
		t.Fatalf("write bad base_url projA/.doro.json: %v", err)
	}
	app, _, stderr = newTestApp("", mapEnv(map[string]string{"HOME": homeDir}))
	app.WorkDir = launchDir
	if code := app.Run([]string{"-p", "hi", "--config", explicitModelCfg}); code != 2 || !strings.Contains(stderr.String(), "base_url") {
		t.Fatalf("explicit --config bypassed workspace .doro.json base_url check: code=%d stderr=%q", code, stderr.String())
	}
}

func TestCLIDefaultSessionHandlesMultiMBFileAndMCPPayload(t *testing.T) {
	wsDir := t.TempDir()
	// 2 MiB file (> old 1 MiB mode.DefaultMaxInputBytes).
	bigBytes := strings.Repeat("log-line-payload!\n", 120000) // ~2.16 MiB
	if err := os.WriteFile(filepath.Join(wsDir, "big.log"), []byte(bigBytes), 0o600); err != nil {
		t.Fatalf("write big.log: %v", err)
	}
	scriptPath := filepath.Join(wsDir, "read_big.js")
	if err := os.WriteFile(scriptPath, []byte(`const r = await require("fs").read("big.log"); ({ bytes: r.bytes, truncated: r.truncated })`), 0o600); err != nil {
		t.Fatalf("write read_big.js: %v", err)
	}

	app, stdout, stderr := newTestApp("", emptyEnv)
	if code := app.Run([]string{"run", "--preset", "coding", "--workdir", wsDir, scriptPath}); code != 0 {
		t.Fatalf("doro run multi-MB fs.read failed: code=%d stderr=%q", code, stderr.String())
	}
	var res map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout.String())), &res); err != nil {
		t.Fatalf("unmarshal stdout %q: %v", stdout.String(), err)
	}
	if int(res["bytes"].(float64)) != len(bigBytes) || res["truncated"] != false {
		t.Fatalf("unexpected multi-MB fs.read result: %#v", res)
	}

	// 2 MiB downstream MCP payload (> old 1 MiB InputLimits and > old 256 KiB MCP cap).
	srv := mcp.NewServer(&mcp.Implementation{Name: "big-mcp", Version: "1.0.0"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "big2m", Description: "2MiB text"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ map[string]any) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: strings.Repeat("M", 2*1024*1024)}},
		}, nil, nil
	})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer ts.Close()

	mcpScript := filepath.Join(wsDir, "call_big_mcp.js")
	if err := os.WriteFile(mcpScript, []byte(`const s = await require("mcp/mock").call("big2m", {}); s.length`), 0o600); err != nil {
		t.Fatalf("write call_big_mcp.js: %v", err)
	}
	app, stdout, stderr = newTestApp("", emptyEnv)
	if code := app.Run([]string{"run", "--mcp-server", "mock=" + ts.URL, mcpScript}); code != 0 {
		t.Fatalf("doro run 2MiB MCP call failed: code=%d stderr=%q", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "2097152" {
		t.Fatalf("2MiB MCP stdout = %q, want 2097152", stdout.String())
	}

	// Verify mcpserver.New accepts widened InputLimits and reads a 2 MiB file cleanly via run_code.
	buildRes, err := preset.DefaultRegistry().Build(context.Background(), []string{preset.CodingPresetName}, preset.ApplyOptions{
		WorkDir:   wsDir,
		TrustMode: true,
	}, nil)
	if err != nil {
		t.Fatalf("Build coding preset for mcpserver: %v", err)
	}
	defer buildRes.Close()

	mcpSrv, err := mcpserver.New(mcpserver.Config{
		TrustMode:   true,
		Modules:     buildRes.Registry,
		InputLimits: mode.InputLimits{MaxBytes: defaultCLIInputMaxBytes, MaxDepth: defaultCLIInputMaxDepth},
	})
	if err != nil {
		t.Fatalf("mcpserver.New: %v", err)
	}
	defer mcpSrv.Close()

	mcpCtx, mcpCancel := context.WithCancel(context.Background())
	defer mcpCancel()
	tServer, tClient := mcp.NewInMemoryTransports()
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- mcpSrv.ServeTransport(mcpCtx, tServer)
	}()
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "cli-test", Version: "1.0.0"}, nil)
	cs, err := mcpClient.Connect(mcpCtx, tClient, nil)
	if err != nil {
		t.Fatalf("mcp client connect: %v", err)
	}
	defer func() {
		_ = cs.Close()
		mcpCancel()
		err := <-srvDone
		_ = err
	}()

	toolRes, err := cs.CallTool(mcpCtx, &mcp.CallToolParams{
		Name: "run_code",
		Arguments: map[string]any{
			"code": `const r = await require("fs").read("big.log"); ({ bytes: r.bytes, truncated: r.truncated })`,
		},
	})
	if err != nil || toolRes.IsError {
		t.Fatalf("mcpserver multi-MB fs.read failed: res=%+v err=%v", toolRes, err)
	}
	rawOut, _ := json.Marshal(toolRes.StructuredContent)
	var mcpOut mcpserver.RunCodeOutput
	if err := json.Unmarshal(rawOut, &mcpOut); err != nil {
		t.Fatalf("decode mcp RunCodeOutput %s: %v", string(rawOut), err)
	}
	rm, ok := mcpOut.Result.(map[string]any)
	if !ok || int(rm["bytes"].(float64)) != len(bigBytes) || rm["truncated"] != false {
		t.Fatalf("mcpserver multi-MB fs.read result = %#v, want bytes=%d truncated=false", mcpOut.Result, len(bigBytes))
	}
}

func TestMultiWorkDirConfineFlagConfigAndMaxStepsZero(t *testing.T) {
	parent := t.TempDir()
	wsA := filepath.Join(parent, "ws-a")
	wsB := filepath.Join(parent, "ws-b")
	outside := filepath.Join(parent, "outside")
	homeDir := filepath.Join(parent, "home")
	for _, d := range []string{wsA, wsB, outside, filepath.Join(homeDir, ".doro")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(wsA, "a.txt"), []byte("A"), 0o600); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsB, "b.txt"), []byte("B"), 0o600); err != nil {
		t.Fatalf("write b.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outside, "out.txt"), []byte("OUT"), 0o600); err != nil {
		t.Fatalf("write out.txt: %v", err)
	}

	// 1. Repeatable and comma-separated --workdir + --confine-workdir in --show-config.
	app, stdout, stderr := newTestApp("", emptyEnv)
	if code := app.Run([]string{"run", "--preset", "coding", "--workdir", wsA, "--workdir", wsB + "," + wsA, "--confine-workdir", "--show-config"}); code != 0 {
		t.Fatalf("--show-config failed: code=%d stderr=%q", code, stderr.String())
	}
	var eff EffectiveConfig
	if err := json.Unmarshal(stdout.Bytes(), &eff); err != nil {
		t.Fatalf("unmarshal EffectiveConfig: %v", err)
	}
	if eff.WorkDir != wsA || !reflect.DeepEqual(eff.WorkDirs, []string{wsA, wsB}) || !eff.ConfineWorkDir {
		t.Fatalf("unexpected multi-workdir EffectiveConfig: workdir=%q workdirs=%v confine=%v", eff.WorkDir, eff.WorkDirs, eff.ConfineWorkDir)
	}

	// 2. End-to-end `doro run --preset coding --workdir wsA --workdir wsB --confine-workdir`
	// allows reading both wsA and wsB, and rejects outside.
	scriptOK := filepath.Join(wsA, "multi.js")
	if err := os.WriteFile(scriptOK, []byte(`(await require("fs").read("a.txt")).content + (await require("fs").read(inputs.b)).content`), 0o600); err != nil {
		t.Fatalf("write multi.js: %v", err)
	}
	inputsJSON, _ := json.Marshal(map[string]any{"b": filepath.Join(wsB, "b.txt")})
	app, stdout, stderr = newTestApp("", emptyEnv)
	if code := app.Run([]string{"run", "--preset", "coding", "--workdir", wsA, "--workdir", wsB, "--confine-workdir", "--inputs", string(inputsJSON), scriptOK}); code != 0 {
		t.Fatalf("multi-workdir run failed: code=%d stderr=%q", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != `"AB"` {
		t.Fatalf("multi-workdir stdout = %q, want \"AB\"", stdout.String())
	}

	scriptOut := filepath.Join(wsA, "escape.js")
	if err := os.WriteFile(scriptOut, []byte(`await require("fs").read(inputs.out)`), 0o600); err != nil {
		t.Fatalf("write escape.js: %v", err)
	}
	outInputs, _ := json.Marshal(map[string]any{"out": filepath.Join(outside, "out.txt")})
	app, _, _ = newTestApp("", emptyEnv)
	if code := app.Run([]string{"run", "--preset", "coding", "--workdir", wsA, "--workdir", wsB, "--confine-workdir", "--inputs", string(outInputs), scriptOut}); code == 0 {
		t.Fatalf("expected confined multi-workdir run to reject outside path")
	}

	// 3. Config file `workdirs` (including `~/` expansion) and `confine_workdir: true` apply automatically
	// when CLI flags are omitted, and an invalid model-only `timeout` does NOT break non-agent `doro run`.
	tildeRepo := filepath.Join(homeDir, "my-repo")
	if err := os.MkdirAll(tildeRepo, 0o755); err != nil {
		t.Fatalf("mkdir tildeRepo: %v", err)
	}
	cfgJSON, _ := json.Marshal(map[string]any{
		"workdirs":        []string{"~/my-repo", wsB},
		"confine_workdir": true,
		"timeout":         "not-a-valid-model-timeout",
	})
	if err := os.WriteFile(filepath.Join(homeDir, ".doro", "config.json"), cfgJSON, 0o600); err != nil {
		t.Fatalf("write home config.json: %v", err)
	}
	app, stdout, stderr = newTestApp("", mapEnv(map[string]string{"HOME": homeDir}))
	if code := app.Run([]string{"run", "--preset", "coding", "--show-config"}); code != 0 {
		t.Fatalf("config workdirs --show-config failed: code=%d stderr=%q", code, stderr.String())
	}
	var effCfg EffectiveConfig
	if err := json.Unmarshal(stdout.Bytes(), &effCfg); err != nil {
		t.Fatalf("unmarshal config EffectiveConfig: %v", err)
	}
	if !reflect.DeepEqual(effCfg.WorkDirs, []string{tildeRepo, wsB}) || !effCfg.ConfineWorkDir {
		t.Fatalf("config workdirs/confine not applied: %+v", effCfg)
	}

	// 4. --max-steps 0 is accepted (unlimited) and runs past DefaultAgentMaxSteps (32) in defaultRunAgent,
	// while --max-steps -1 is rejected.
	envWithKey := mapEnv(map[string]string{"DORO_API_KEY": "sk-test-max-steps"})
	stepCount := 0
	var handlers []func(context.Context, llm.Request, func(llm.Event) error) (llm.Response, error)
	for i := 0; i < 34; i++ {
		callID := fmt.Sprintf("call-%d", i+1)
		handlers = append(handlers, func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			stepCount++
			tc := llm.ToolCall{
				ID:        callID,
				Name:      "run_code",
				Arguments: json.RawMessage(`{"code":"1 + 1"}`),
			}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{
				Model:      "mock-model",
				ToolCalls:  []llm.ToolCall{tc},
				StopReason: llm.StopReasonToolUse,
			}, nil
		})
	}
	handlers = append(handlers, func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		stepCount++
		_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "done-after-34-tools"})
		_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
		return llm.Response{
			Model:      "mock-model",
			Content:    "done-after-34-tools",
			StopReason: llm.StopReasonEndTurn,
		}, nil
	})
	app, stdout, stderr = newTestApp("", envWithKey)
	app.LLMClient = llm.NewMockClient(handlers...)
	if code := app.Run([]string{"-p", "hi", "--max-steps", "0"}); code != 0 {
		t.Fatalf("--max-steps 0 failed: code=%d stderr=%q", code, stderr.String())
	}
	if stepCount != 35 || !strings.Contains(stdout.String(), "done-after-34-tools") {
		t.Fatalf("--max-steps 0 expected 35 steps & final text, got steps=%d stdout=%q", stepCount, stdout.String())
	}

	app, _, stderr = newTestApp("", envWithKey)
	if code := app.Run([]string{"-p", "hi", "--max-steps", "-1"}); code != 2 {
		t.Fatalf("--max-steps -1 exit = %d, want 2 (stderr=%q)", code, stderr.String())
	}
}
