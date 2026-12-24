package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/preset"
	"github.com/klarkxy/doro/mode"
)

func TestDynamicSystemPromptCombinations(t *testing.T) {
	t.Run("zero_modules", func(t *testing.T) {
		sp := buildAgentSystemPrompt(EffectiveConfig{}, "")
		for _, want := range []string{
			"run_code",
			"top-level bindings persist",
			"_<n>",
			"inputs",
			"help()",
			"dir(x)",
			"require.available()",
			"partial state",
			"Mounted capabilities: none",
		} {
			if !strings.Contains(sp, want) {
				t.Errorf("zero-module prompt missing %q:\n%s", want, sp)
			}
		}
		for _, forbidden := range []string{`require("fs")`, `require("exec")`, `require("readonly")`, `require("mcp")`} {
			if strings.Contains(sp, forbidden) {
				t.Errorf("zero-module prompt should not mention %q:\n%s", forbidden, sp)
			}
		}
	})

	t.Run("pure_readonly", func(t *testing.T) {
		eff := EffectiveConfig{
			Mode:              ModePrompt,
			Presets:           []string{preset.ReadOnlyPresetName},
			RegisteredModules: []string{"fs", preset.ReadOnlyPresetName},
			WorkDir:           "/repo",
			ConfineWorkDir:    true,
		}
		sp := buildAgentSystemPrompt(eff, "")
		for _, want := range []string{
			`Preset "readonly"`,
			"not an OS sandbox",
			"no file-write, edit, remove, or command-execution modules are mounted",
			`confined to workspace "/repo"`,
			`require("fs")`,
			`require("readonly")`,
			"numbered?",
			"noIgnore?",
			"truncatedReason?",
			"cd(dir)/pwd()",
			"Promise.all",
		} {
			if !strings.Contains(sp, want) {
				t.Errorf("pure readonly prompt missing %q:\n%s", want, sp)
			}
		}
		for _, forbidden := range []string{"fs.write", "fs.edit", "fs.remove", "exec.run", `require("exec")`, `require("$")`} {
			if strings.Contains(sp, forbidden) {
				t.Errorf("pure readonly prompt leaked writable/exec capability %q:\n%s", forbidden, sp)
			}
		}
	})

	t.Run("readonly_with_custom_module_does_not_claim_whole_window_readonly", func(t *testing.T) {
		eff := EffectiveConfig{
			Mode:              ModePrompt,
			Presets:           []string{preset.ReadOnlyPresetName},
			RegisteredModules: []string{"fs", preset.ReadOnlyPresetName, "custom/writer"},
			WorkDir:           "/repo",
		}
		sp := buildAgentSystemPrompt(eff, "")
		for _, want := range []string{
			`Preset "readonly"`,
			"not an OS sandbox",
			"other mounted modules/MCP tools below have their own capabilities and may have side effects",
			`require("custom/writer")`,
		} {
			if !strings.Contains(sp, want) {
				t.Errorf("mixed readonly+custom prompt missing %q:\n%s", want, sp)
			}
		}
		if strings.Contains(sp, "no file-write, edit, remove, or command-execution modules are mounted") {
			t.Errorf("mixed readonly+custom prompt must not claim the whole window has no write/exec modules:\n%s", sp)
		}
	})

	t.Run("readonly_with_mcp_does_not_claim_whole_window_readonly", func(t *testing.T) {
		eff := EffectiveConfig{
			Mode:              ModePrompt,
			Presets:           []string{preset.ReadOnlyPresetName},
			RegisteredModules: []string{"fs", preset.ReadOnlyPresetName, "mcp", "mcp/gh"},
			MCPServers:        []EffectiveMCPServer{{Name: "gh", Endpoint: "http://127.0.0.1:9999/mcp"}},
			WorkDir:           "/repo",
		}
		sp := buildAgentSystemPrompt(eff, "")
		for _, want := range []string{
			`Preset "readonly"`,
			"other mounted modules/MCP tools below have their own capabilities and may have side effects",
			`require("mcp")`,
			`require("mcp/gh")`,
		} {
			if !strings.Contains(sp, want) {
				t.Errorf("mixed readonly+mcp prompt missing %q:\n%s", want, sp)
			}
		}
		if strings.Contains(sp, "no file-write, edit, remove, or command-execution modules are mounted") {
			t.Errorf("mixed readonly+mcp prompt must not claim whole window is read-only:\n%s", sp)
		}
	})

	t.Run("readonly_with_modules_dir_does_not_claim_whole_window_readonly", func(t *testing.T) {
		eff := EffectiveConfig{
			Mode:              ModePrompt,
			Presets:           []string{preset.ReadOnlyPresetName},
			RegisteredModules: []string{"fs", preset.ReadOnlyPresetName},
			ModulesDir:        "/extra-mods",
			WorkDir:           "/repo",
		}
		sp := buildAgentSystemPrompt(eff, "")
		if !strings.Contains(sp, "--modules-dir") || !strings.Contains(sp, "other mounted modules/MCP tools below") {
			t.Errorf("readonly+modules-dir prompt mismatch:\n%s", sp)
		}
		if strings.Contains(sp, "no file-write, edit, remove, or command-execution modules are mounted") {
			t.Errorf("readonly+modules-dir prompt must not claim whole window has no other capabilities:\n%s", sp)
		}
	})

	t.Run("coding_preset_and_acp_globals_difference", func(t *testing.T) {
		effCoding := EffectiveConfig{
			Mode:              ModeAgent,
			Presets:           []string{preset.CodingPresetName},
			RegisteredModules: []string{"fs", "exec", "coding", "custom/helper", "mcp", "mcp/docs"},
			MCPServers:        []EffectiveMCPServer{{Name: "docs", Endpoint: "http://127.0.0.1:8080/mcp"}},
			WorkDir:           "/repo",
		}
		sp := buildAgentSystemPrompt(effCoding, "Follow strict style.")
		for _, want := range []string{
			`Preset "coding"`,
			"globals fs, exec, $, cd, pwd, glob, process, coding",
			`require("fs")`,
			"numbered?",
			"glob?, context?, mode?, offset?, maxMatches?, noIgnore?",
			"fs.write",
			"fs.edit",
			"fs.remove",
			`require("exec")`,
			"$`cmd arg`",
			".nothrow()",
			"cd(dir)/pwd()",
			"Promise.all",
			`require("mcp")`,
			`require("mcp/docs")`,
			`require("custom/helper")`,
			"Follow strict style.",
		} {
			if !strings.Contains(sp, want) {
				t.Errorf("coding prompt missing %q:\n%s", want, sp)
			}
		}

		// In ACP mode, globals are not bootstrapped so prompt guides explicit require(...) bindings.
		effACP := effCoding
		effACP.Mode = modeACP
		spACP := buildAgentSystemPrompt(effACP, "")
		if strings.Contains(spACP, "globals fs, exec, $") {
			t.Errorf("ACP prompt should not advertise unbootstrapped globals:\n%s", spACP)
		}
		if !strings.Contains(spACP, `bind first via const fs = require("fs")`) {
			t.Errorf("ACP prompt missing explicit require(...) binding guidance:\n%s", spACP)
		}

		// Unpinned ACP readonly describes per-session working directory instead of a fixed startup dir.
		effACPRO := EffectiveConfig{
			Mode:              modeACP,
			Presets:           []string{preset.ReadOnlyPresetName},
			RegisteredModules: []string{"fs", preset.ReadOnlyPresetName},
			ConfineWorkDir:    true,
		}
		spACPRO := buildAgentSystemPrompt(effACPRO, "")
		for _, want := range []string{
			"confined to each session's working directory",
			`bind first via const fs = require("fs"), { cd, pwd, glob } = require("readonly")`,
		} {
			if !strings.Contains(spACPRO, want) {
				t.Errorf("unpinned ACP readonly prompt missing %q:\n%s", want, spACPRO)
			}
		}
	})

	t.Run("empty_prompt_provider_and_mcp_submodule_edge_cases", func(t *testing.T) {
		reg := preset.DefaultRegistry()
		if err := reg.Register(emptyPromptPreset{}); err != nil {
			t.Fatalf("register empty prompt preset: %v", err)
		}
		// 1. Empty PromptSection must NOT swallow its OwnedModules into silence.
		effEmpty := EffectiveConfig{
			Mode:              ModePrompt,
			Presets:           []string{preset.ReadOnlyPresetName, "silent"},
			RegisteredModules: []string{"fs", preset.ReadOnlyPresetName, "silent/mod"},
			WorkDir:           "/repo",
		}
		spEmpty := buildAgentSystemPromptWithRegistry(reg, effEmpty, "")
		if !strings.Contains(spEmpty, `require("silent/mod")`) {
			t.Errorf("empty PromptProvider swallowed module silent/mod:\n%s", spEmpty)
		}
		if !strings.Contains(spEmpty, "other mounted modules/MCP tools below") {
			t.Errorf("readonly paired with silent/mod should note other capabilities:\n%s", spEmpty)
		}

		// 2. Standalone mcp/writer module without mcp hub must still appear and mark HasOtherCaps=true.
		effSubMCP := EffectiveConfig{
			Mode:              ModePrompt,
			Presets:           []string{preset.ReadOnlyPresetName},
			RegisteredModules: []string{"fs", preset.ReadOnlyPresetName, "mcp/writer"},
			WorkDir:           "/repo",
		}
		spSubMCP := buildAgentSystemPromptWithRegistry(reg, effSubMCP, "")
		if !strings.Contains(spSubMCP, `require("mcp/writer")`) || strings.Contains(spSubMCP, `require("mcp")`) {
			t.Errorf("standalone mcp/writer prompt mismatch:\n%s", spSubMCP)
		}
		if !strings.Contains(spSubMCP, "other mounted modules/MCP tools below") {
			t.Errorf("readonly + mcp/writer must not claim whole window has no write/exec modules:\n%s", spSubMCP)
		}

		// 3. MCPServers metadata alone (when mcp is NOT in RegisteredModules) must NOT advertise require("mcp").
		effMetaOnly := EffectiveConfig{
			Mode:              ModePrompt,
			Presets:           []string{preset.ReadOnlyPresetName},
			RegisteredModules: []string{"fs", preset.ReadOnlyPresetName},
			MCPServers:        []EffectiveMCPServer{{Name: "gh", Endpoint: "http://127.0.0.1:9999/mcp"}},
			WorkDir:           "/repo",
		}
		spMetaOnly := buildAgentSystemPromptWithRegistry(reg, effMetaOnly, "")
		if strings.Contains(spMetaOnly, `require("mcp")`) || strings.Contains(spMetaOnly, `require("mcp/gh")`) {
			t.Errorf("unmounted MCPServers metadata should not advertise require(mcp):\n%s", spMetaOnly)
		}
	})

	t.Run("custom_prompt_provider_preset", func(t *testing.T) {
		reg := preset.DefaultRegistry()
		if err := reg.Register(customPromptPreset{}); err != nil {
			t.Fatalf("register custom prompt preset: %v", err)
		}
		eff := EffectiveConfig{
			Mode:              ModePrompt,
			Presets:           []string{preset.ReadOnlyPresetName, "metrics"},
			RegisteredModules: []string{"fs", preset.ReadOnlyPresetName, "metrics"},
			WorkDir:           "/repo",
		}
		sp := buildAgentSystemPromptWithRegistry(reg, eff, "")
		if !strings.Contains(sp, `Preset "metrics": custom telemetry reader`) {
			t.Errorf("custom PromptProvider section missing:\n%s", sp)
		}
		// metrics is owned by customPromptPreset so it should not be duplicated in Additional mounted modules.
		if strings.Contains(sp, "Additional mounted modules:") {
			t.Errorf("owned custom preset module was duplicated in Additional mounted modules:\n%s", sp)
		}
		if !strings.Contains(sp, "other mounted modules/MCP tools below") {
			t.Errorf("readonly paired with second preset should note other mounted capabilities:\n%s", sp)
		}
	})
}

type customPromptPreset struct{}

func (customPromptPreset) Name() string            { return "metrics" }
func (customPromptPreset) Description() string     { return "metrics reader" }
func (customPromptPreset) RequiresTrustMode() bool { return false }
func (customPromptPreset) OwnedModules() []string  { return []string{"metrics"} }
func (customPromptPreset) PromptSection(preset.PromptContext) string {
	return `Preset "metrics": custom telemetry reader via require("metrics").`
}
func (customPromptPreset) Apply(_ context.Context, _ preset.ApplyOptions, reg *mode.StaticRegistry) error {
	return reg.RegisterNative("metrics", map[string]any{"ok": true})
}

type emptyPromptPreset struct{}

func (emptyPromptPreset) Name() string                           { return "silent" }
func (emptyPromptPreset) Description() string                    { return "silent module" }
func (emptyPromptPreset) RequiresTrustMode() bool                { return false }
func (emptyPromptPreset) OwnedModules() []string                 { return []string{"silent/mod"} }
func (emptyPromptPreset) PromptSection(preset.PromptContext) string { return "" }
func (emptyPromptPreset) Apply(_ context.Context, _ preset.ApplyOptions, reg *mode.StaticRegistry) error {
	return reg.RegisterNative("silent/mod", map[string]any{"ok": true})
}

func TestCLIReadOnlyPresetEndToEnd_PromptRunAndSessionExportBlocked(t *testing.T) {
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, "hello.txt"), []byte("world\n"), 0o600); err != nil {
		t.Fatalf("write hello.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, ".env"), []byte("SECRET=nope\n"), 0o600); err != nil {
		t.Fatalf("write .env: %v", err)
	}

	// 1. `doro run --preset readonly --trust-mode=false` executes read-only script with bootstrapped globals.
	scriptPath := filepath.Join(wsDir, "inspect.js")
	script := `
		const txt = (await fs.read("hello.txt", { numbered: true })).content;
		let execErr = "";
		try { require("exec"); } catch (e) { execErr = String(e.message || e); }
		({ txt, hasWrite: typeof fs.write, execErr });
	`
	if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
		t.Fatalf("write inspect.js: %v", err)
	}

	appRun, stdoutRun, stderrRun := newTestApp(wsDir, emptyEnv)
	code := appRun.Run([]string{"run", "--preset", "readonly", "--trust-mode=false", "--workdir", wsDir, "--json", scriptPath})
	if code != ExitOK {
		t.Fatalf("doro run --preset readonly exit=%d stderr=%q stdout=%q", code, stderrRun.String(), stdoutRun.String())
	}
	if !strings.Contains(stdoutRun.String(), `"1: world\n"`) ||
		!strings.Contains(stdoutRun.String(), `"hasWrite":"undefined"`) ||
		!strings.Contains(strings.ToLower(stdoutRun.String()), "capability not found") {
		t.Fatalf("unexpected doro run --preset readonly output: %s", stdoutRun.String())
	}

	// 2. `doro -p --preset readonly` sends dynamic readonly prompt and keeps session.save & write/exec unavailable.
	var capturedSystem string
	step := 0
	appPrompt, stdoutPrompt, stderrPrompt := newTestApp(wsDir, emptyEnv)
	appPrompt.LLMClient = llm.ClientFunc(func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		step++
		if step == 1 {
			capturedSystem = req.System
			call := llm.ToolCall{
				ID:        "call_ro_1",
				Name:      "run_code",
				Arguments: json.RawMessage(`{"code":"({ rd: (await fs.read('hello.txt')).content.trim(), writeType: typeof fs.write, execType: typeof globalThis.exec, dollarType: typeof globalThis.$, saveType: typeof session.save })"}`),
			}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
			return llm.Response{Model: "m1", ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
		}
		// Inspect tool result returned on turn 2.
		var toolResultText string
		for _, m := range req.Messages {
			for _, b := range m.Blocks {
				if b.Type == llm.BlockToolResult && b.ToolResult != nil {
					toolResultText = b.ToolResult.Content
				}
			}
		}
		reply := "VERIFIED:" + toolResultText
		_ = emit(llm.Event{Type: llm.EventTextDelta, Text: reply})
		return llm.Response{Model: "m1", Content: reply, StopReason: llm.StopReasonEndTurn}, nil
	})

	pCode := appPrompt.Run([]string{"-p", "inspect", "--preset", "readonly", "--workdir", wsDir, "--confine-workdir"})
	if pCode != ExitOK {
		t.Fatalf("doro -p --preset readonly exit=%d stderr=%q stdout=%q", pCode, stderrPrompt.String(), stdoutPrompt.String())
	}
	if !strings.Contains(capturedSystem, `Preset "readonly"`) || strings.Contains(capturedSystem, "fs.write") {
		t.Fatalf("unexpected system prompt in -p --preset readonly:\n%s", capturedSystem)
	}
	outStr := stdoutPrompt.String()
	for _, want := range []string{`"rd":"world"`, `"writeType":"undefined"`, `"execType":"undefined"`, `"dollarType":"undefined"`, `"saveType":"undefined"`} {
		if !strings.Contains(outStr, want) {
			t.Fatalf("doro -p --preset readonly output missing %q: %s", want, outStr)
		}
	}

	// 3. Conflicting presets (`--preset coding,readonly`) consistently exit with ExitSyntaxError (2)
	// before model-config checks across -p, run, and --show-config --trust-mode=false.
	for _, argv := range [][]string{
		{"-p", "hi", "--preset", "coding,readonly"},
		{"-p", "hi", "--preset", "coding,readonly", "--show-config", "--trust-mode=false"},
		{"run", "--preset", "coding,readonly", scriptPath},
		{"repl", "--preset", "coding,readonly", "--json"},
	} {
		appC, _, stderrC := newTestApp(wsDir, emptyEnv)
		if c := appC.Run(argv); c != ExitSyntaxError {
			t.Errorf("Run(%v) exit = %d, want %d (stderr=%q)", argv, c, ExitSyntaxError, stderrC.String())
		} else if !strings.Contains(stderrC.String(), "conflicting presets") {
			t.Errorf("Run(%v) stderr = %q, want conflicting presets", argv, stderrC.String())
		}
	}

	// 4. `doro repl --preset readonly --json` keeps readonly globals across .reset.
	replInput := "(await fs.read('hello.txt')).content.trim()\n.reset\n({ f: typeof fs, w: typeof fs.write, r: typeof readonly })\n.exit\n"
	appRepl, stdoutRepl, stderrRepl := newTestApp(replInput, emptyEnv)
	appRepl.WorkDir = wsDir
	if c := appRepl.Run([]string{"repl", "--preset", "readonly", "--trust-mode=false", "--workdir", wsDir, "--json"}); c != ExitOK {
		t.Fatalf("repl --preset readonly exit=%d stderr=%q stdout=%q", c, stderrRepl.String(), stdoutRepl.String())
	}
	if !strings.Contains(stdoutRepl.String(), `"world"`) || !strings.Contains(stdoutRepl.String(), `"f":"object"`) || !strings.Contains(stdoutRepl.String(), `"w":"undefined"`) {
		t.Fatalf("unexpected repl --preset readonly output: %s", stdoutRepl.String())
	}
}
