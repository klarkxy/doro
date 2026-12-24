package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/llm"
)

func TestModelConfig_CapabilitiesModelOptionsAndPrecedence(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(homeDir, ".doro"), 0o755); err != nil {
		t.Fatal(err)
	}

	cfgJSON := `{
  "protocol": "anthropic",
  "base_url": "http://127.0.0.1:3425",
  "model": "claude-sonnet-4-5",
  "models": ["claude-sonnet-4-5", "claude-3-5-haiku", "custom-gateway-model"],
  "api_key": "sk-test-capabilities-secret",
  "effort": "medium",
  "context_window": 180000,
  "max_tokens": 4096,
  "compat": {
    "max_tokens_field": "max_tokens",
    "supports_stream_usage": true
  },
  "model_options": {
    "claude-sonnet-4-5": {
      "effort": "high",
      "context_window": 200000,
      "max_tokens": 8192
    },
    "claude-3-5-haiku": {
      "effort": "off",
      "context_window": 100000,
      "max_tokens": 2048,
      "capabilities": {
        "reasoning": false,
        "prompt_caching": true
      }
    },
    "custom-gateway-model": {
      "effort": "default",
      "context_window": 64000,
      "capabilities": {
        "reasoning": "supported",
        "structured_output": "unsupported"
      },
      "compat": {
        "supports_stream_usage": false
      }
    }
  }
}`
	if err := os.WriteFile(filepath.Join(homeDir, ".doro", "config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		WorkDir: workDir,
		Getenv:  mapEnv(map[string]string{"HOME": homeDir, "USERPROFILE": homeDir}),
	})
	if err != nil {
		t.Fatalf("ResolveModelConfigWithOptions: %v", err)
	}

	// Verify per-model resolution for claude-sonnet-4-5.
	sonnet, err := cfg.ResolveForModel("claude-sonnet-4-5")
	if err != nil {
		t.Fatalf("ResolveForModel(sonnet): %v", err)
	}
	if sonnet.Effort != llm.EffortHigh || sonnet.MaxTokens != 8192 || sonnet.Capabilities.ContextWindow != 200000 || !sonnet.Capabilities.Reasoning.IsSupported() || !sonnet.Capabilities.PromptCaching.IsSupported() {
		t.Fatalf("unexpected sonnet resolved settings: %+v", sonnet)
	}

	// Verify per-model resolution for claude-3-5-haiku (distinct off effort & smaller window).
	haiku, err := cfg.ResolveForModel("claude-3-5-haiku")
	if err != nil {
		t.Fatalf("ResolveForModel(haiku): %v", err)
	}
	if haiku.Effort != llm.EffortOff || haiku.MaxTokens != 2048 || haiku.Capabilities.ContextWindow != 100000 || !haiku.Capabilities.Reasoning.IsUnsupported() {
		t.Fatalf("unexpected haiku resolved settings: %+v", haiku)
	}

	// Verify custom-gateway-model overrides global effort="medium" back to "default" and compat switch to false.
	custom, err := cfg.ResolveForModel("custom-gateway-model")
	if err != nil {
		t.Fatalf("ResolveForModel(custom): %v", err)
	}
	if custom.Effort != llm.EffortDefault || custom.Capabilities.ContextWindow != 64000 || !custom.Capabilities.Reasoning.IsSupported() || !custom.Capabilities.StructuredOutput.IsUnsupported() {
		t.Fatalf("unexpected custom resolved settings: %+v", custom)
	}
	if custom.Compat.SupportsStreamUsage == nil || *custom.Compat.SupportsStreamUsage {
		t.Fatalf("expected custom compat supports_stream_usage=false, got %+v", custom.Compat)
	}

	// Verify CLI overrides beat both global config and model_options.
	cfgCLI, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		WorkDir:       workDir,
		Getenv:        mapEnv(map[string]string{"HOME": homeDir, "USERPROFILE": homeDir}),
		Effort:        "xhigh",
		ContextWindow: 96000,
		MaxTokens:     12000,
	})
	if err != nil {
		t.Fatalf("ResolveModelConfigWithOptions CLI override: %v", err)
	}
	sonnetCLI, err := cfgCLI.ResolveForModel("claude-sonnet-4-5")
	if err != nil {
		t.Fatalf("ResolveForModel(sonnetCLI): %v", err)
	}
	if sonnetCLI.Effort != llm.EffortXHigh || sonnetCLI.Capabilities.ContextWindow != 96000 || sonnetCLI.MaxTokens != 12000 {
		t.Fatalf("CLI override did not take precedence: %+v", sonnetCLI)
	}
	// Switching to reasoning-unsupported haiku while CLI pinned --effort xhigh must fail explicitly.
	if _, err := cfgCLI.ResolveForModel("claude-3-5-haiku"); err == nil {
		t.Fatalf("expected error resolving haiku when CLI pinned --effort xhigh")
	}

	// Verify DORO_EFFORT & DORO_CONTEXT_WINDOW env vars work and invalid values fail.
	cfgEnv, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		WorkDir: workDir,
		Getenv: mapEnv(map[string]string{
			"HOME":                homeDir,
			"USERPROFILE":         homeDir,
			"DORO_EFFORT":         "low",
			"DORO_CONTEXT_WINDOW": "150000",
			"DORO_MODEL":          "unlisted-model",
		}),
	})
	if err != nil {
		t.Fatalf("ResolveModelConfigWithOptions env: %v", err)
	}
	unlisted, err := cfgEnv.ResolveForModel("unlisted-model")
	if err != nil {
		t.Fatalf("ResolveForModel(unlisted): %v", err)
	}
	if unlisted.Effort != llm.EffortLow || unlisted.Capabilities.ContextWindow != 150000 {
		t.Fatalf("unexpected env-resolved settings: %+v", unlisted)
	}

	// Verify invalid compat enum fails cleanly.
	badCfgPath := filepath.Join(t.TempDir(), "bad_compat.json")
	if err := os.WriteFile(badCfgPath, []byte(`{"protocol":"openai","model":"gpt-4o","api_key":"sk-x","compat":{"max_tokens_field":"bogus"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveModelConfigWithOptions(ModelConfigOptions{ConfigPath: badCfgPath, Getenv: emptyEnv}); err == nil {
		t.Fatalf("expected invalid compat enum to fail config loading")
	}
}

func TestWindow_DynamicModelSwitchReResolvesCapabilitiesAndEffort(t *testing.T) {
	homeDir := t.TempDir()
	wsDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(homeDir, ".doro"), 0o755); err != nil {
		t.Fatal(err)
	}

	cfgJSON := `{
  "protocol": "anthropic",
  "base_url": "https://example.invalid",
  "model": "claude-sonnet-4-5",
  "models": ["claude-sonnet-4-5", "claude-3-5-haiku"],
  "api_key": "sk-switch-secret",
  "model_options": {
    "claude-sonnet-4-5": {
      "effort": "high",
      "context_window": 200000,
      "max_tokens": 8192
    },
    "claude-3-5-haiku": {
      "effort": "off",
      "context_window": 100000,
      "max_tokens": 4096,
      "capabilities": {
        "reasoning": false
      }
    }
  }
}`
	if err := os.WriteFile(filepath.Join(homeDir, ".doro", "config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	type seenReq struct {
		model     string
		effort    llm.ReasoningEffort
		maxTokens int
	}
	var seen []seenReq

	mockClient := llm.NewMockClient(
		func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			seen = append(seen, seenReq{model: req.Model, effort: req.Effort, maxTokens: req.MaxTokens})
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "sonnet-ok"})
			return llm.Response{Model: req.Model, Content: "sonnet-ok", StopReason: llm.StopReasonEndTurn}, nil
		},
		func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			seen = append(seen, seenReq{model: req.Model, effort: req.Effort, maxTokens: req.MaxTokens})
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "haiku-ok"})
			return llm.Response{Model: req.Model, Content: "haiku-ok", StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	script := strings.Join([]string{
		`const s1 = doro.status()`,
		`// ask 1`,
		`const sw = doro.set({ model: "claude-3-5-haiku" })`,
		`const s2 = doro.status()`,
		`// ask 2`,
		`JSON.stringify({ s1Win: s1.context_window, s1Eff: s1.effort, s1Reas: s1.capabilities.reasoning, swWin: sw.context_window, swEff: sw.effort, s2Win: s2.context_window, s2Eff: s2.effort, s2Reas: s2.capabilities.reasoning })`,
		`exit(0)`,
	}, "\n") + "\n"

	env := mapEnv(map[string]string{"HOME": homeDir, "USERPROFILE": homeDir})
	app, stdout, stderr := newTestApp(script, env)
	app.WorkDir = wsDir
	app.LLMClient = mockClient

	if code := app.Run(nil); code != ExitOK {
		t.Fatalf("interactive window exit = %d, stderr = %q", code, stderr.String())
	}

	if len(seen) != 2 {
		t.Fatalf("expected 2 requests, got %+v", seen)
	}
	if seen[0].model != "claude-sonnet-4-5" || seen[0].effort != llm.EffortHigh || seen[0].maxTokens != 8192 {
		t.Fatalf("ask 1 request mismatch: %+v", seen[0])
	}
	if seen[1].model != "claude-3-5-haiku" || seen[1].effort != llm.EffortOff || seen[1].maxTokens != 4096 {
		t.Fatalf("ask 2 request carried stale params after model switch: %+v", seen[1])
	}

	// Verify status JSON reported updated capabilities & context window after switch.
	out := stdout.String()
	for _, want := range []string{
		`"s1Win":200000`,
		`"s1Eff":"high"`,
		`"s1Reas":"supported"`,
		`"swWin":100000`,
		`"swEff":"off"`,
		`"s2Win":100000`,
		`"s2Eff":"off"`,
		`"s2Reas":"unsupported"`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("stdout missing %s:\n%s", want, out)
		}
	}
}

func TestCLI_EffortFlagValidationAndReasoningUsageFormatting(t *testing.T) {
	// Invalid --effort fails with exit code 2.
	appBad, _, errBad := newTestApp("", emptyEnv)
	appBad.LLMClient = llm.NewMockClient()
	if code := appBad.Run([]string{"-p", "hi", "--effort", "ultra", "--trust-mode"}); code != ExitSyntaxError {
		t.Fatalf("invalid --effort exit = %d, want %d (stderr=%q)", code, ExitSyntaxError, errBad.String())
	}

	// Unsupported --effort high on known reasoning-unsupported gpt-4o fails with exit code 2.
	appUnsup, _, errUnsup := newTestApp("", emptyEnv)
	appUnsup.LLMClient = llm.NewMockClient()
	if code := appUnsup.Run([]string{"-p", "hi", "--protocol", "openai", "--model", "gpt-4o", "--effort", "high", "--trust-mode"}); code != ExitSyntaxError {
		t.Fatalf("unsupported --effort on gpt-4o exit = %d, want %d (stderr=%q)", code, ExitSyntaxError, errUnsup.String())
	}

	// formatUsageSummary prints reasoning=<n> only when non-nil.
	summary := formatUsageSummary("o3-mini", llm.Usage{
		InputTokens:     llm.Int64Ptr(100),
		OutputTokens:    llm.Int64Ptr(50),
		ReasoningTokens: llm.Int64Ptr(30),
	})
	if !strings.Contains(summary, "reasoning=30") || strings.Contains(summary, "total=") {
		t.Fatalf("unexpected formatUsageSummary: %q", summary)
	}
	summaryNoReas := formatUsageSummary("gpt-4o", llm.Usage{
		InputTokens:  llm.Int64Ptr(100),
		OutputTokens: llm.Int64Ptr(50),
	})
	if strings.Contains(summaryNoReas, "reasoning=") {
		t.Fatalf("formatUsageSummary fabricated reasoning for nil ReasoningTokens: %q", summaryNoReas)
	}

	// Print mode passes --effort through to llm.Request and emits reasoning_tokens in --json.
	var gotEffort llm.ReasoningEffort
	appOK, outOK, errOK := newTestApp("", emptyEnv)
	appOK.LLMClient = llm.NewMockClient(func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		gotEffort = req.Effort
		u := llm.Usage{
			InputTokens:     llm.Int64Ptr(40),
			OutputTokens:    llm.Int64Ptr(25),
			ReasoningTokens: llm.Int64Ptr(15),
		}
		_ = emit(llm.Event{Type: llm.EventUsage, Model: "o3-mini", Usage: &u})
		_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "done"})
		return llm.Response{Model: "o3-mini", Content: "done", Usage: u, StopReason: llm.StopReasonEndTurn}, nil
	})
	if code := appOK.Run([]string{"-p", "think", "--json", "--protocol", "openai", "--model", "o3-mini", "--effort", "high", "--trust-mode"}); code != ExitOK {
		t.Fatalf("-p --effort high exit = %d, stderr = %q", code, errOK.String())
	}
	if gotEffort != llm.EffortHigh {
		t.Fatalf("gotEffort = %q, want high", gotEffort)
	}
	var sawReasoningInUsage, sawReasoningInTurnEnd bool
	for _, line := range strings.Split(strings.TrimSpace(outOK.String()), "\n") {
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("invalid NDJSON line %q: %v", line, err)
		}
		if ev["type"] == "usage" && strings.Contains(line, `"reasoning_tokens":15`) {
			sawReasoningInUsage = true
		}
		if ev["type"] == "turn_end" && strings.Contains(line, `"reasoning_tokens":15`) {
			sawReasoningInTurnEnd = true
		}
	}
	if !sawReasoningInUsage || !sawReasoningInTurnEnd {
		t.Fatalf("missing reasoning_tokens in NDJSON events:\n%s", outOK.String())
	}
}
