package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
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
			HostCaps:          []string{"fs:read"},
			RegisteredModules: []string{"fs", "workspace"},
			WorkDir:           "/repo",
			ConfineWorkDir:    true,
		}
		sp := buildAgentSystemPrompt(eff, "")
		for _, want := range []string{
			"Host capabilities [fs:read]",
			"not an OS sandbox",
			"no file-write, edit, remove, or command-execution modules are mounted",
			`confined to workspace "/repo"`,
			`require("fs")`,
			`require("workspace")`,
			"numbered?",
			"noIgnore?",
			"truncatedReason?",
			"cd(dir)/pwd()",
			"Promise.all",
			"Reporting discipline:",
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
			HostCaps:          []string{"fs:read"},
			RegisteredModules: []string{"fs", "workspace", "custom/writer"},
			WorkDir:           "/repo",
		}
		sp := buildAgentSystemPrompt(eff, "")
		for _, want := range []string{
			"Host capabilities [fs:read]",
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
			HostCaps:          []string{"fs:read"},
			RegisteredModules: []string{"fs", "workspace", "mcp", "mcp/gh"},
			MCPServers:        []EffectiveMCPServer{{Name: "gh", Endpoint: "http://127.0.0.1:9999/mcp"}},
			WorkDir:           "/repo",
		}
		sp := buildAgentSystemPrompt(eff, "")
		for _, want := range []string{
			"Host capabilities [fs:read]",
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
			HostCaps:          []string{"fs:read"},
			RegisteredModules: []string{"fs", "workspace"},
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
			HostCaps:          []string{"fs", "exec", "env"},
			RegisteredModules: []string{"exec", "fs", "workspace", "custom/helper", "mcp", "mcp/docs"},
			MCPServers:        []EffectiveMCPServer{{Name: "docs", Endpoint: "http://127.0.0.1:8080/mcp"}},
			WorkDir:           "/repo",
		}
		sp := buildAgentSystemPrompt(effCoding, "Follow strict style.")
		for _, want := range []string{
			"Host capabilities [fs, exec, env]",
			"globals fs, glob, cd, pwd, exec, $, process",
			`require("fs")`,
			`require("workspace")`,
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
			"Workspace hygiene:",
			"Reporting discipline:",
			`require("mcp")`,
			`require("mcp/docs")`,
			`require("custom/helper")`,
			"Follow strict style.",
		} {
			if !strings.Contains(sp, want) {
				t.Errorf("coding prompt missing %q:\n%s", want, sp)
			}
		}

		// In ACP mode, host globals are bootstrapped into each session VM so prompts advertise them directly.
		effACP := effCoding
		effACP.Mode = modeACP
		spACP := buildAgentSystemPrompt(effACP, "")
		if !strings.Contains(spACP, "globals fs, glob, cd, pwd, exec, $, process") {
			t.Errorf("ACP prompt should advertise bootstrapped host globals:\n%s", spACP)
		}

		// Unpinned ACP readonly describes per-session working directory instead of a fixed startup dir.
		effACPRO := EffectiveConfig{
			Mode:              modeACP,
			HostCaps:          []string{"fs:read"},
			RegisteredModules: []string{"fs", "workspace"},
			ConfineWorkDir:    true,
		}
		spACPRO := buildAgentSystemPrompt(effACPRO, "")
		for _, want := range []string{
			"confined to each session's working directory",
			"globals fs, glob, cd, pwd",
		} {
			if !strings.Contains(spACPRO, want) {
				t.Errorf("unpinned ACP readonly prompt missing %q:\n%s", want, spACPRO)
			}
		}
	})

	t.Run("mcp_submodule_and_hostcap_prompt_edge_cases", func(t *testing.T) {
		// 1. Standalone mcp/writer module without mcp hub must still appear and mark HasOtherCaps=true.
		effSubMCP := EffectiveConfig{
			Mode:              ModePrompt,
			HostCaps:          []string{"fs:read"},
			RegisteredModules: []string{"fs", "workspace", "mcp/writer"},
			WorkDir:           "/repo",
		}
		spSubMCP := buildAgentSystemPrompt(effSubMCP, "")
		if !strings.Contains(spSubMCP, `require("mcp/writer")`) || strings.Contains(spSubMCP, `require("mcp")`) {
			t.Errorf("standalone mcp/writer prompt mismatch:\n%s", spSubMCP)
		}
		if !strings.Contains(spSubMCP, "other mounted modules/MCP tools below") {
			t.Errorf("readonly + mcp/writer must not claim whole window has no write/exec modules:\n%s", spSubMCP)
		}

		// 2. MCPServers metadata alone (when mcp is NOT in RegisteredModules) must NOT advertise require("mcp").
		effMetaOnly := EffectiveConfig{
			Mode:              ModePrompt,
			HostCaps:          []string{"fs:read"},
			RegisteredModules: []string{"fs", "workspace"},
			MCPServers:        []EffectiveMCPServer{{Name: "gh", Endpoint: "http://127.0.0.1:9999/mcp"}},
			WorkDir:           "/repo",
		}
		spMetaOnly := buildAgentSystemPrompt(effMetaOnly, "")
		if strings.Contains(spMetaOnly, `require("mcp")`) || strings.Contains(spMetaOnly, `require("mcp/gh")`) {
			t.Errorf("unmounted MCPServers metadata should not advertise require(mcp):\n%s", spMetaOnly)
		}

		// 3. Orthogonal HostCaps prompt sections omit unmounted capabilities accurately.
		spExecOnly := hostcap.PromptSection(hostcap.HostCaps{Exec: true}, hostcap.PromptContext{WorkDir: "/repo", GlobalsBootstrapped: true})
		for _, want := range []string{"Host capabilities [exec, env]", `require("exec")`, `require("workspace")`, `require("process")`} {
			if !strings.Contains(spExecOnly, want) {
				t.Errorf("exec-only prompt missing %q:\n%s", want, spExecOnly)
			}
		}
		if strings.Contains(spExecOnly, `require("fs")`) || strings.Contains(spExecOnly, "fs.read") {
			t.Errorf("exec-only prompt leaked fs guidance:\n%s", spExecOnly)
		}

		spEnvOnly := hostcap.PromptSection(hostcap.HostCaps{Env: true}, hostcap.PromptContext{WorkDir: "/repo", GlobalsBootstrapped: true})
		if !strings.Contains(spEnvOnly, "Host capabilities [env]") || !strings.Contains(spEnvOnly, `require("process")`) ||
			strings.Contains(spEnvOnly, `require("fs")`) || strings.Contains(spEnvOnly, `require("workspace")`) || strings.Contains(spEnvOnly, `require("exec")`) {
			t.Errorf("env-only prompt mismatch:\n%s", spEnvOnly)
		}
	})
}

func TestCLIReadOnlyPresetEndToEnd_PromptRunAndSessionExportBlocked(t *testing.T) {
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, "hello.txt"), []byte("world\n"), 0o600); err != nil {
		t.Fatalf("write hello.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, ".env"), []byte("SECRET=nope\n"), 0o600); err != nil {
		t.Fatalf("write .env: %v", err)
	}

	// 1. `doro run --cap fs:read --trust-mode=false` executes read-only script with bootstrapped globals.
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
	code := appRun.Run([]string{"run", "--cap", "fs:read", "--trust-mode=false", "--workdir", wsDir, "--json", scriptPath})
	if code != ExitOK {
		t.Fatalf("doro run --cap fs:read exit=%d stderr=%q stdout=%q", code, stderrRun.String(), stdoutRun.String())
	}
	if !strings.Contains(stdoutRun.String(), `"1: world\n"`) ||
		!strings.Contains(stdoutRun.String(), `"hasWrite":"undefined"`) ||
		!strings.Contains(strings.ToLower(stdoutRun.String()), "capability not found") {
		t.Fatalf("unexpected doro run --cap fs:read output: %s", stdoutRun.String())
	}

	// 2. `doro -p --cap fs:read` sends dynamic readonly prompt and keeps session.save & write/exec unavailable.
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

	pCode := appPrompt.Run([]string{"-p", "inspect", "--cap", "fs:read", "--workdir", wsDir, "--confine-workdir"})
	if pCode != ExitOK {
		t.Fatalf("doro -p --cap fs:read exit=%d stderr=%q stdout=%q", pCode, stderrPrompt.String(), stdoutPrompt.String())
	}
	if !strings.Contains(capturedSystem, "Host capabilities [fs:read]") || strings.Contains(capturedSystem, "fs.write") {
		t.Fatalf("unexpected system prompt in -p --cap fs:read:\n%s", capturedSystem)
	}
	outStr := stdoutPrompt.String()
	for _, want := range []string{`"rd":"world"`, `"writeType":"undefined"`, `"execType":"undefined"`, `"dollarType":"undefined"`, `"saveType":"undefined"`} {
		if !strings.Contains(outStr, want) {
			t.Fatalf("doro -p --cap fs:read output missing %q: %s", want, outStr)
		}
	}

	// 3. Invalid --cap (`--cap none,fs:read`) and removed `--preset` consistently exit with ExitSyntaxError (2)
	// before model-config checks across -p, run, and repl.
	for _, argv := range [][]string{
		{"-p", "hi", "--cap", "none,fs:read"},
		{"-p", "hi", "--cap", "none,fs:read", "--show-config", "--trust-mode=false"},
		{"run", "--cap", "none,fs:read", scriptPath},
		{"repl", "--cap", "none,fs:read", "--json"},
	} {
		appC, _, stderrC := newTestApp(wsDir, emptyEnv)
		if c := appC.Run(argv); c != ExitSyntaxError {
			t.Errorf("Run(%v) exit = %d, want %d (stderr=%q)", argv, c, ExitSyntaxError, stderrC.String())
		} else if !strings.Contains(stderrC.String(), "standalone") {
			t.Errorf("Run(%v) stderr = %q, want standalone none error", argv, stderrC.String())
		}
	}

	// 4. `doro repl --cap fs:read --json` keeps readonly globals across .reset.
	replInput := "(await fs.read('hello.txt')).content.trim()\n.reset\n({ f: typeof fs, w: typeof fs.write, cd: typeof cd, pwd: typeof pwd })\n.exit\n"
	appRepl, stdoutRepl, stderrRepl := newTestApp(replInput, emptyEnv)
	appRepl.WorkDir = wsDir
	if c := appRepl.Run([]string{"repl", "--cap", "fs:read", "--trust-mode=false", "--workdir", wsDir, "--json"}); c != ExitOK {
		t.Fatalf("repl --cap fs:read exit=%d stderr=%q stdout=%q", c, stderrRepl.String(), stdoutRepl.String())
	}
	if !strings.Contains(stdoutRepl.String(), `"world"`) || !strings.Contains(stdoutRepl.String(), `"f":"object"`) || !strings.Contains(stdoutRepl.String(), `"w":"undefined"`) || !strings.Contains(stdoutRepl.String(), `"cd":"function"`) || !strings.Contains(stdoutRepl.String(), `"pwd":"function"`) {
		t.Fatalf("unexpected repl --cap fs:read output: %s", stdoutRepl.String())
	}
}
