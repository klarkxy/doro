package cli

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/window"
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

func TestWindow_RealHTTPSwitchDoesNotCarryOverInitialModelMaxTokens(t *testing.T) {
	handler := llm.NewMockHandler(
		llm.MockStep{
			Chunks: []llm.MockChunk{
				{Data: `{"model":"model-a","choices":[{"index":0,"delta":{"content":"a-ok"},"finish_reason":"stop"}]}`},
				{Data: `[DONE]`},
			},
		},
		llm.MockStep{
			Chunks: []llm.MockChunk{
				{Data: `{"model":"model-b","choices":[{"index":0,"delta":{"content":"b-ok"},"finish_reason":"stop"}]}`},
				{Data: `[DONE]`},
			},
		},
	)
	srv := httptest.NewServer(handler)
	defer srv.Close()

	homeDir := t.TempDir()
	wsDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(homeDir, ".doro"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgJSON := `{
  "protocol": "openai",
  "base_url": "` + srv.URL + `",
  "model": "model-a",
  "models": ["model-a", "model-b"],
  "api_key": "sk-http-switch-secret",
  "model_options": {
    "model-a": { "max_tokens": 8192 },
    "model-b": {}
  }
}`
	if err := os.WriteFile(filepath.Join(homeDir, ".doro", "config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	script := strings.Join([]string{
		`// ask model a`,
		`doro.set({ model: "model-b" })`,
		`// ask model b`,
		`exit(0)`,
	}, "\n") + "\n"

	env := mapEnv(map[string]string{"HOME": homeDir, "USERPROFILE": homeDir})
	app, _, stderr := newTestApp(script, env)
	app.WorkDir = wsDir
	// Intentionally leave app.LLMClient == nil so the real HTTP openAIClient is constructed!

	if code := app.Run(nil); code != ExitOK {
		t.Fatalf("interactive window real HTTP exit = %d, stderr = %q", code, stderr.String())
	}

	recs := handler.Recorded()
	if len(recs) != 2 {
		t.Fatalf("expected 2 HTTP requests, got %d", len(recs))
	}
	var reqA, reqB map[string]any
	if err := json.Unmarshal(recs[0].Body, &reqA); err != nil {
		t.Fatalf("unmarshal reqA: %v", err)
	}
	if err := json.Unmarshal(recs[1].Body, &reqB); err != nil {
		t.Fatalf("unmarshal reqB: %v", err)
	}
	if reqA["model"] != "model-a" || reqA["max_tokens"] != float64(8192) {
		t.Fatalf("model-a request mismatch: %+v", reqA)
	}
	if reqB["model"] != "model-b" {
		t.Fatalf("model-b request model = %v", reqB["model"])
	}
	if _, hasMax := reqB["max_tokens"]; hasMax {
		t.Fatalf("model-b request leaked model-a max_tokens: %s", recs[1].Body)
	}
}

func TestModelConfig_EnvPrecedenceCrossFileContextWindowAndValidation(t *testing.T) {
	homeDir := t.TempDir()
	wsDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(homeDir, ".doro"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Lower-priority user config uses capabilities.context_window; higher-priority workspace uses top-level context_window.
	userCfg := `{
  "protocol": "openai",
  "base_url": "https://api.openai.com/v1",
  "model": "o3-mini",
  "api_key": "sk-env-precedence",
  "capabilities": { "context_window": 150000 },
  "compat": { "max_tokens_field": " MAX_TOKENS " },
  "model_options": {
    "o3-mini": { "effort": "low", "max_tokens": 4096, "context_window": 100000 }
  }
}`
	if err := os.WriteFile(filepath.Join(homeDir, ".doro", "config.json"), []byte(userCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	wsCfg := `{"context_window": 64000}`
	if err := os.WriteFile(filepath.Join(wsDir, ".doro.json"), []byte(wsCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Cross-file: workspace context_window (64000) beats user capabilities.context_window (150000) for models without model_options.
	cfgFiles, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		WorkDir: wsDir,
		Getenv:  mapEnv(map[string]string{"HOME": homeDir, "USERPROFILE": homeDir}),
	})
	if err != nil {
		t.Fatalf("ResolveModelConfigWithOptions files: %v", err)
	}
	otherRes, err := cfgFiles.ResolveForModel("custom-model")
	if err != nil {
		t.Fatalf("ResolveForModel(custom-model): %v", err)
	}
	if otherRes.Capabilities.ContextWindow != 64000 {
		t.Fatalf("workspace context_window lost to user capabilities.context_window: got %d, want 64000", otherRes.Capabilities.ContextWindow)
	}
	if otherRes.Compat.MaxTokensField != "max_tokens" {
		t.Fatalf("Compat.MaxTokensField not normalized: %q", otherRes.Compat.MaxTokensField)
	}

	// 2. Env DORO_EFFORT / DORO_CONTEXT_WINDOW / DORO_MAX_TOKENS beat file model_options!
	cfgEnv, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		WorkDir: wsDir,
		Getenv: mapEnv(map[string]string{
			"HOME":                homeDir,
			"USERPROFILE":         homeDir,
			"DORO_EFFORT":         "high",
			"DORO_MAX_TOKENS":     "8192",
			"DORO_CONTEXT_WINDOW": "180000",
		}),
	})
	if err != nil {
		t.Fatalf("ResolveModelConfigWithOptions env: %v", err)
	}
	envRes, err := cfgEnv.ResolveForModel("o3-mini")
	if err != nil {
		t.Fatalf("ResolveForModel(o3-mini env): %v", err)
	}
	if envRes.Effort != llm.EffortHigh || envRes.MaxTokens != 8192 || envRes.Capabilities.ContextWindow != 180000 {
		t.Fatalf("DORO_* env vars were overridden by model_options: %+v", envRes)
	}

	// 3. Duplicate model_options key after trimming whitespace is rejected.
	dupPath := filepath.Join(t.TempDir(), "dup.json")
	if err := os.WriteFile(dupPath, []byte(`{"protocol":"openai","model":"foo","api_key":"sk-x","model_options":{"foo":{"effort":"high"}," foo ":{"effort":"low"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveModelConfigWithOptions(ModelConfigOptions{ConfigPath: dupPath, Getenv: emptyEnv}); err == nil {
		t.Fatalf("expected error for duplicate trimmed model_options key")
	}

	// 4. ResolveForModel rejects negative MaxTokens and invalid Capabilities on struct literals BEFORE Merge.
	badStruct := ModelConfig{
		Model:     "m",
		MaxTokens: -10,
	}
	if _, err := badStruct.ResolveForModel("m"); err == nil {
		t.Fatalf("expected error for negative MaxTokens in ResolveForModel")
	}
	badCapStruct := ModelConfig{
		Model: "m",
		ModelOptions: map[string]ModelOption{
			"m": {Capabilities: &llm.Capabilities{Reasoning: llm.CapabilityState("bogus")}},
		},
	}
	if _, err := badCapStruct.ResolveForModel("m"); err == nil {
		t.Fatalf("expected error for invalid Capabilities in model_options")
	}

	// 5. Injected client preserves DORO_EFFORT without API key, leaves req.Effort empty when unset,
	// tolerates missing --config, and honors client's CapabilitiesProvider.
	var capturedEffort llm.ReasoningEffort
	appEnv, _, errEnv := newTestApp("", mapEnv(map[string]string{"DORO_EFFORT": "low"}))
	appEnv.LLMClient = llm.NewMockClient(func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		capturedEffort = req.Effort
		return llm.Response{Model: "m1", Content: "ok", StopReason: llm.StopReasonEndTurn}, nil
	})
	if code := appEnv.Run([]string{"-p", "hi", "--config", filepath.Join(t.TempDir(), "missing.json"), "--trust-mode"}); code != ExitOK {
		t.Fatalf("injected client with DORO_EFFORT & missing --config exit = %d, stderr = %q", code, errEnv.String())
	}
	if capturedEffort != llm.EffortLow {
		t.Fatalf("injected client lost DORO_EFFORT: got %q, want low", capturedEffort)
	}

	var unsetEffort llm.ReasoningEffort = "sentinel"
	appUnset, _, errUnset := newTestApp("", emptyEnv)
	appUnset.LLMClient = llm.NewMockClient(func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		unsetEffort = req.Effort
		return llm.Response{Model: "m1", Content: "ok", StopReason: llm.StopReasonEndTurn}, nil
	})
	if code := appUnset.Run([]string{"-p", "hi", "--trust-mode"}); code != ExitOK {
		t.Fatalf("injected unset effort exit = %d, stderr = %q", code, errUnset.String())
	}
	if unsetEffort != "" {
		t.Fatalf("expected unset req.Effort == \"\", got %q", unsetEffort)
	}

	// 6. DoroParticipant.Set calls ResolveModel outside d.mu (re-entrant Status() must not deadlock).
	var win *window.Window
	var reentered bool
	win, err = window.New(window.Config{
		Agent: &window.DoroConfig{
			Client:        llm.NewMockClient(),
			Model:         "m1",
			AllowedModels: []string{"m1", "m2"},
			ResolveModel: func(target string) (window.ResolvedModelProfile, error) {
				if win != nil && win.Doro() != nil {
					_ = win.Doro().Status()
					reentered = true
				}
				return window.ResolvedModelProfile{
					Model:        target,
					Capabilities: llm.Capabilities{ContextWindow: 50000},
				}, nil
			},
		},
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer win.Close()
	if _, err := win.Doro().Set(map[string]any{"model": "m2"}); err != nil {
		t.Fatalf("Doro.Set reentrant: %v", err)
	}
	if !reentered {
		t.Fatalf("expected ResolveModel to re-enter Doro().Status() without deadlock")
	}

	// 7. Explicit DORO_MAX_TOKENS=0 / DORO_CONTEXT_WINDOW=0 override file model_options.
	cfgEnvZero, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		WorkDir: wsDir,
		Getenv: mapEnv(map[string]string{
			"HOME":                homeDir,
			"USERPROFILE":         homeDir,
			"DORO_MAX_TOKENS":     "0",
			"DORO_CONTEXT_WINDOW": "0",
		}),
	})
	if err != nil {
		t.Fatalf("ResolveModelConfigWithOptions env zero: %v", err)
	}
	zeroRes, err := cfgEnvZero.ResolveForModel("o3-mini")
	if err != nil {
		t.Fatalf("ResolveForModel(o3-mini zero env): %v", err)
	}
	if zeroRes.MaxTokens != 0 || zeroRes.Capabilities.ContextWindow != 0 {
		t.Fatalf("expected DORO_MAX_TOKENS=0 & DORO_CONTEXT_WINDOW=0 to override model_options, got %+v", zeroRes)
	}

	// 8. Doro.Set rejects invalid ResolveModel profiles (conflicting effort / negative max_tokens) without mutating model.
	winBad, err := window.New(window.Config{
		Agent: &window.DoroConfig{
			Client:        llm.NewMockClient(),
			Model:         "m1",
			AllowedModels: []string{"m1", "m2"},
			ResolveModel: func(target string) (window.ResolvedModelProfile, error) {
				if target == "m2" {
					return window.ResolvedModelProfile{
						Model:        "m2",
						Effort:       llm.EffortHigh,
						Capabilities: llm.Capabilities{Reasoning: llm.CapabilityUnsupported},
					}, nil
				}
				return window.ResolvedModelProfile{Model: target}, nil
			},
		},
	})
	if err != nil {
		t.Fatalf("window.New winBad: %v", err)
	}
	defer winBad.Close()
	if _, err := winBad.Doro().Set(map[string]any{"model": "m2"}); err == nil {
		t.Fatalf("expected Doro.Set to reject conflicting effort/capabilities profile")
	}
	if winBad.Doro().Status().Model != "m1" {
		t.Fatalf("failed Doro.Set mutated active model to %q", winBad.Doro().Status().Model)
	}
}

type stubCapabilitiesClient struct {
	proto llm.Protocol
	caps  func(model string) llm.Capabilities
}

func (s *stubCapabilitiesClient) Stream(context.Context, llm.Request, func(llm.Event) error) (llm.Response, error) {
	return llm.Response{}, nil
}

func (s *stubCapabilitiesClient) Protocol() llm.Protocol {
	return s.proto
}

func (s *stubCapabilitiesClient) Capabilities(model string) llm.Capabilities {
	if s.caps != nil {
		return s.caps(model)
	}
	return llm.Capabilities{}
}

func TestModelConfig_ModelsDevSnapshotFallbackPrecedenceAndBoundaries(t *testing.T) {
	homeDir := t.TempDir()
	wsDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(homeDir, ".doro"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Snapshot fills missing capabilities/limits, NEVER derives Effort from reasoning,
	//    NEVER uses limit.output as default request MaxTokens, and NEVER alters routing/allowlist.
	baseCfgJSON := `{
  "protocol": "openai",
  "base_url": "https://api.openai.com/v1",
  "model": "gpt-5.4",
  "models": ["gpt-5.4", "gpt-4o", "my-custom-model"],
  "api_key": "sk-snapshot-boundary"
}`
	if err := os.WriteFile(filepath.Join(homeDir, ".doro", "config.json"), []byte(baseCfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		WorkDir: wsDir,
		Getenv:  mapEnv(map[string]string{"HOME": homeDir, "USERPROFILE": homeDir}),
	})
	if err != nil {
		t.Fatalf("ResolveModelConfigWithOptions: %v", err)
	}

	res54, err := cfg.ResolveForModel("gpt-5.4")
	if err != nil {
		t.Fatalf("ResolveForModel(gpt-5.4): %v", err)
	}
	if res54.Capabilities.ContextWindow != 1050000 ||
		res54.Capabilities.MaxOutputTokens != 128000 ||
		!res54.Capabilities.Reasoning.IsSupported() ||
		!res54.Capabilities.ToolCall.IsSupported() ||
		!res54.Capabilities.StructuredOutput.IsSupported() {
		t.Fatalf("gpt-5.4 snapshot capabilities mismatch: %+v", res54.Capabilities)
	}
	if res54.Effort != "" {
		t.Fatalf("snapshot reasoning=true must NOT derive Effort, got %q", res54.Effort)
	}
	if res54.MaxTokens != 0 {
		t.Fatalf("snapshot limit.output must NOT become default request MaxTokens, got %d", res54.MaxTokens)
	}
	if llmCfg := cfg.ToLLMConfig(); llmCfg.MaxTokens != 0 || llmCfg.Effort != "" || llmCfg.BaseURL != "https://api.openai.com/v1" || llmCfg.ResolvedProtocol() != llm.ProtocolOpenAI {
		t.Fatalf("ToLLMConfig altered non-capability fields: %+v", llmCfg)
	}
	if got := cfg.AllowedModels(); len(got) != 3 || got[0] != "gpt-5.4" || got[1] != "gpt-4o" || got[2] != "my-custom-model" {
		t.Fatalf("AllowedModels altered: %v", got)
	}

	// Unknown model keeps all capabilities unknown and stays allowed.
	resUnknown, err := cfg.ResolveForModel("my-custom-model")
	if err != nil {
		t.Fatalf("ResolveForModel(my-custom-model): %v", err)
	}
	if !resUnknown.Capabilities.IsEmpty() || resUnknown.MaxTokens != 0 || resUnknown.Effort != "" {
		t.Fatalf("unknown model must stay unknown, got %+v", resUnknown)
	}

	// 2. Valid provider info beats snapshot, invalid/missing provider fields fall back to snapshot,
	//    and explicit user config (global < model_options < env < CLI) beats valid provider info.
	injected := &stubCapabilitiesClient{
		proto: llm.ProtocolOpenAI,
		caps: func(string) llm.Capabilities {
			return llm.Capabilities{
				ContextWindow:   250000,                    // valid provider info -> beats snapshot (1050000)
				MaxOutputTokens: -1,                        // invalid -> falls back to snapshot (128000)
				Reasoning:       llm.CapabilityUnknown,     // missing -> falls back to snapshot (supported)
				ToolCall:        llm.CapabilityUnsupported, // valid provider info -> beats snapshot (supported)
			}
		},
	}
	withProv, err := cfg.ResolveForModelWithClient("gpt-5.4", injected, true)
	if err != nil {
		t.Fatalf("ResolveForModelWithClient(provider): %v", err)
	}
	if withProv.Capabilities.ContextWindow != 250000 ||
		withProv.Capabilities.MaxOutputTokens != 128000 ||
		!withProv.Capabilities.Reasoning.IsSupported() ||
		!withProv.Capabilities.ToolCall.IsUnsupported() ||
		!withProv.Capabilities.StructuredOutput.IsSupported() {
		t.Fatalf("valid provider info vs snapshot precedence failed: %+v", withProv.Capabilities)
	}

	// Explicit global config beats valid provider info and snapshot.
	cfgGlobal := cfg
	cfgGlobal.ContextWindow = 220000
	cfgGlobal.Capabilities = llm.Capabilities{ToolCall: llm.CapabilitySupported}
	withGlobal, err := cfgGlobal.ResolveForModelWithClient("gpt-5.4", injected, true)
	if err != nil {
		t.Fatalf("ResolveForModelWithClient(global): %v", err)
	}
	if withGlobal.Capabilities.ContextWindow != 220000 || !withGlobal.Capabilities.ToolCall.IsSupported() {
		t.Fatalf("global user config failed to beat valid provider info: %+v", withGlobal.Capabilities)
	}

	// Explicit model_options beats global config; env beats model_options; CLI beats env.
	cfgGlobal.ModelOptions = map[string]ModelOption{
		"gpt-5.4": {ContextWindow: 180000},
	}
	withModelOpt, err := cfgGlobal.ResolveForModelWithClient("gpt-5.4", injected, true)
	if err != nil {
		t.Fatalf("ResolveForModelWithClient(model_options): %v", err)
	}
	if withModelOpt.Capabilities.ContextWindow != 180000 {
		t.Fatalf("model_options failed to beat global config: got %d, want 180000", withModelOpt.Capabilities.ContextWindow)
	}
	cfgGlobal.EnvContextWindow = 140000
	cfgGlobal.EnvContextWindowSet = true
	withEnv, err := cfgGlobal.ResolveForModelWithClient("gpt-5.4", injected, true)
	if err != nil {
		t.Fatalf("ResolveForModelWithClient(env): %v", err)
	}
	if withEnv.Capabilities.ContextWindow != 140000 {
		t.Fatalf("env failed to beat model_options: got %d, want 140000", withEnv.Capabilities.ContextWindow)
	}
	cfgGlobal.CLIContextWindow = 96000
	withCLI, err := cfgGlobal.ResolveForModelWithClient("gpt-5.4", injected, true)
	if err != nil {
		t.Fatalf("ResolveForModelWithClient(cli): %v", err)
	}
	if withCLI.Capabilities.ContextWindow != 96000 {
		t.Fatalf("CLI failed to beat env: got %d, want 96000", withCLI.Capabilities.ContextWindow)
	}

	// Explicit DORO_CONTEXT_WINDOW=0 clears snapshot context_window back to unknown (0).
	cfgEnvZero, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		WorkDir: wsDir,
		Getenv: mapEnv(map[string]string{
			"HOME":                homeDir,
			"USERPROFILE":         homeDir,
			"DORO_CONTEXT_WINDOW": "0",
		}),
	})
	if err != nil {
		t.Fatalf("ResolveModelConfigWithOptions(env zero): %v", err)
	}
	resZero, err := cfgEnvZero.ResolveForModel("gpt-5.4")
	if err != nil {
		t.Fatalf("ResolveForModel(gpt-5.4 env zero): %v", err)
	}
	if resZero.Capabilities.ContextWindow != 0 {
		t.Fatalf("DORO_CONTEXT_WINDOW=0 did not clear snapshot context window: got %d", resZero.Capabilities.ContextWindow)
	}

	// 3. Same model name across different providers (zhipuai vs alibaba for glm-5.4)
	//    on a custom gateway URL: explicit provider disambiguates cleanly, while
	//    missing provider stays unknown instead of colliding.
	zhipuCfgPath := filepath.Join(t.TempDir(), "zhipu.json")
	if err := os.WriteFile(zhipuCfgPath, []byte(`{
  "provider": "zhipuai",
  "protocol": "openai",
  "base_url": "https://custom-gateway.example/v1",
  "model": "glm-5.4",
  "api_key": "sk-zhipu"
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	aliCfgPath := filepath.Join(t.TempDir(), "alibaba.json")
	if err := os.WriteFile(aliCfgPath, []byte(`{
  "provider": "alibaba",
  "protocol": "openai",
  "base_url": "https://custom-gateway.example/v1",
  "model": "glm-5.4",
  "api_key": "sk-ali"
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ambigCfgPath := filepath.Join(t.TempDir(), "ambig.json")
	if err := os.WriteFile(ambigCfgPath, []byte(`{
  "protocol": "openai",
  "base_url": "https://custom-gateway.example/v1",
  "model": "glm-5.4",
  "api_key": "sk-ambig"
}`), 0o600); err != nil {
		t.Fatal(err)
	}

	zCfg, err := ResolveModelConfigWithOptions(ModelConfigOptions{ConfigPath: zhipuCfgPath, Getenv: emptyEnv, Protocol: "openai"})
	if err != nil {
		t.Fatalf("load zhipu config: %v", err)
	}
	aCfg, err := ResolveModelConfigWithOptions(ModelConfigOptions{ConfigPath: aliCfgPath, Getenv: emptyEnv})
	if err != nil {
		t.Fatalf("load alibaba config: %v", err)
	}
	ambigCfg, err := ResolveModelConfigWithOptions(ModelConfigOptions{ConfigPath: ambigCfgPath, Getenv: emptyEnv})
	if err != nil {
		t.Fatalf("load ambig config: %v", err)
	}

	zRes, err := zCfg.ResolveForModel("glm-5.4")
	if err != nil {
		t.Fatalf("ResolveForModel(zhipuai/glm-5.4): %v", err)
	}
	aRes, err := aCfg.ResolveForModel("glm-5.4")
	if err != nil {
		t.Fatalf("ResolveForModel(alibaba/glm-5.4): %v", err)
	}
	ambigRes, err := ambigCfg.ResolveForModel("glm-5.4")
	if err != nil {
		t.Fatalf("ResolveForModel(ambig/glm-5.4): %v", err)
	}
	if zRes.Capabilities.ContextWindow != 1000000 || aRes.Capabilities.ContextWindow != 1048576 {
		t.Fatalf("cross-provider collision for glm-5.4: zhipuai=%d alibaba=%d", zRes.Capabilities.ContextWindow, aRes.Capabilities.ContextWindow)
	}
	if !ambigRes.Capabilities.IsEmpty() {
		t.Fatalf("ambiguous custom gateway glm-5.4 should stay unknown, got %+v", ambigRes.Capabilities)
	}
	if zCfg.ToLLMConfig().Capabilities.ContextWindow != 1000000 || aCfg.ToLLMConfig().Capabilities.ContextWindow != 1048576 {
		t.Fatalf("ToLLMConfig did not preserve provider-scoped snapshot: zhipuai=%+v alibaba=%+v", zCfg.ToLLMConfig().Capabilities, aCfg.ToLLMConfig().Capabilities)
	}

	// 4. Official BaseURL disambiguates DeepSeek vs MiniMax without needing provider field,
	//    and missing structured_output on MiniMax-M2.5 stays CapabilityUnknown.
	dsCfgPath := filepath.Join(t.TempDir(), "deepseek.json")
	if err := os.WriteFile(dsCfgPath, []byte(`{
  "protocol": "openai",
  "base_url": "https://api.deepseek.com",
  "model": "deepseek-flash",
  "api_key": "sk-ds"
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	mmCfgPath := filepath.Join(t.TempDir(), "minimax.json")
	if err := os.WriteFile(mmCfgPath, []byte(`{
  "protocol": "anthropic",
  "base_url": "https://api.minimax.io/anthropic/v1",
  "model": "MiniMax-M2.5",
  "api_key": "sk-mm"
}`), 0o600); err != nil {
		t.Fatal(err)
	}

	dsCfg, err := ResolveModelConfigWithOptions(ModelConfigOptions{ConfigPath: dsCfgPath, Getenv: emptyEnv})
	if err != nil {
		t.Fatalf("load deepseek config: %v", err)
	}
	dsRes, err := dsCfg.ResolveForModel("deepseek-flash")
	if err != nil {
		t.Fatalf("ResolveForModel(deepseek-flash): %v", err)
	}
	if dsRes.Capabilities.ContextWindow != 1048576 || dsRes.Capabilities.MaxOutputTokens != 393216 || !dsRes.Capabilities.StructuredOutput.IsSupported() || dsRes.MaxTokens != 0 || dsRes.Effort != "" {
		t.Fatalf("unexpected deepseek-flash resolved settings: %+v", dsRes)
	}

	mmCfg, err := ResolveModelConfigWithOptions(ModelConfigOptions{ConfigPath: mmCfgPath, Getenv: emptyEnv})
	if err != nil {
		t.Fatalf("load minimax config: %v", err)
	}
	mmRes, err := mmCfg.ResolveForModel("MiniMax-M2.5")
	if err != nil {
		t.Fatalf("ResolveForModel(MiniMax-M2.5): %v", err)
	}
	if mmRes.Capabilities.ContextWindow != 204800 || mmRes.Capabilities.MaxOutputTokens != 131072 || !mmRes.Capabilities.Reasoning.IsSupported() || !mmRes.Capabilities.ToolCall.IsSupported() || mmRes.Capabilities.StructuredOutput.IsKnown() {
		t.Fatalf("unexpected MiniMax-M2.5 resolved settings: %+v", mmRes.Capabilities)
	}

	// 5. DORO_PROVIDER alongside DORO_PROTOCOL disambiguates colliding bare model IDs
	//    without altering the wire protocol, and perModelOverlayCapabilities keeps global
	//    user overrides ahead of provider-scoped snapshot fallback.
	envProvCfg, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		ConfigPath: ambigCfgPath,
		Getenv: mapEnv(map[string]string{
			"DORO_PROTOCOL": "openai",
			"DORO_PROVIDER": "alibaba",
		}),
	})
	if err != nil {
		t.Fatalf("load env provider config: %v", err)
	}
	envProvRes, err := envProvCfg.ResolveForModel("glm-5.4")
	if err != nil {
		t.Fatalf("ResolveForModel(env alibaba/glm-5.4): %v", err)
	}
	if envProvRes.Protocol != llm.ProtocolOpenAI || envProvRes.Capabilities.ContextWindow != 1048576 {
		t.Fatalf("DORO_PROVIDER failed to disambiguate without altering protocol: %+v", envProvRes)
	}
	envProvCfg.ContextWindow = 500000
	if ov := envProvCfg.perModelOverlayCapabilities("glm-5.4"); ov.ContextWindow != 500000 || ov.MaxOutputTokens != 131072 {
		t.Fatalf("perModelOverlayCapabilities failed user-over-snapshot precedence: %+v", ov)
	}
}

func TestModelConfig_ReviewFixesIsolationAndDynamicProtocol(t *testing.T) {
	// 1. [P0] DORO_PROTOCOL=openai + DORO_PROVIDER=anthropic must NEVER route
	//    OPENAI_API_KEY to ANTHROPIC_BASE_URL or pull ANTHROPIC_MODEL.
	cfgMixedEnv, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		Getenv: mapEnv(map[string]string{
			"DORO_PROTOCOL":      "openai",
			"DORO_PROVIDER":      "anthropic",
			"OPENAI_API_KEY":     "sk-openai-secret-only",
			"OPENAI_MODEL":       "gpt-4o",
			"OPENAI_BASE_URL":    "https://openai-expected.example/v1",
			"ANTHROPIC_BASE_URL": "https://anthropic-must-not-receive-openai-key.example",
			"ANTHROPIC_MODEL":    "claude-3-5-haiku",
		}),
	})
	if err != nil {
		t.Fatalf("ResolveModelConfigWithOptions(mixed env): %v", err)
	}
	if cfgMixedEnv.Protocol != "openai" || cfgMixedEnv.APIKey != "sk-openai-secret-only" ||
		cfgMixedEnv.Model != "gpt-4o" || cfgMixedEnv.BaseURL != "https://openai-expected.example/v1" {
		t.Fatalf("DORO_PROTOCOL=openai + DORO_PROVIDER=anthropic leaked Anthropic endpoint/model: %+v", cfgMixedEnv)
	}
	// Even when OPENAI_BASE_URL is omitted, BaseURL must default to OpenAI, never ANTHROPIC_BASE_URL.
	cfgNoOAIURL, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		Getenv: mapEnv(map[string]string{
			"DORO_PROTOCOL":      "openai",
			"DORO_PROVIDER":      "anthropic",
			"OPENAI_API_KEY":     "sk-openai-secret-only",
			"OPENAI_MODEL":       "gpt-4o",
			"ANTHROPIC_BASE_URL": "https://anthropic-must-not-receive-openai-key.example",
		}),
	})
	if err != nil {
		t.Fatalf("ResolveModelConfigWithOptions(mixed env no OPENAI_BASE_URL): %v", err)
	}
	if cfgNoOAIURL.BaseURL != "" {
		t.Fatalf("expected empty BaseURL (not ANTHROPIC_BASE_URL), got %q", cfgNoOAIURL.BaseURL)
	}
	if gotURL := cfgNoOAIURL.ToLLMConfig().BaseURL; gotURL != "https://api.openai.com/v1" {
		t.Fatalf("ToLLMConfig().BaseURL = %q, want https://api.openai.com/v1", gotURL)
	}

	// 1b. [P0] Explicit concrete --protocol openai must NOT adopt ANTHROPIC_API_KEY
	//     and send it to OPENAI_BASE_URL when OPENAI_API_KEY / DORO_API_KEY are absent.
	if _, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		Protocol: "openai",
		Getenv: mapEnv(map[string]string{
			"ANTHROPIC_API_KEY": "sk-anthropic-must-not-leak-to-openai",
			"OPENAI_MODEL":      "gpt-4o",
			"OPENAI_BASE_URL":   "https://openai-gateway.example/v1",
		}),
	}); err == nil {
		t.Fatalf("expected missing credentials error when --protocol openai has only ANTHROPIC_API_KEY")
	}
	// Conversely, --protocol anthropic must NOT adopt OPENAI_API_KEY.
	if _, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		Protocol: "anthropic",
		Getenv: mapEnv(map[string]string{
			"OPENAI_API_KEY":     "sk-openai-must-not-leak-to-anthropic",
			"ANTHROPIC_MODEL":    "claude-sonnet-4-6",
			"ANTHROPIC_BASE_URL": "https://anthropic-gateway.example",
		}),
	}); err == nil {
		t.Fatalf("expected missing credentials error when --protocol anthropic has only OPENAI_API_KEY")
	}
	// Explicit --protocol auto still discovers vendor key + model + base URL together.
	cfgAutoEnv, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		Protocol: "auto",
		Getenv: mapEnv(map[string]string{
			"OPENAI_API_KEY":  "sk-auto-openai",
			"OPENAI_MODEL":    "gpt-4o",
			"OPENAI_BASE_URL": "https://gateway.example/v1",
		}),
	})
	if err != nil {
		t.Fatalf("ResolveModelConfigWithOptions(--protocol auto): %v", err)
	}
	if cfgAutoEnv.Protocol != "auto" || cfgAutoEnv.APIKey != "sk-auto-openai" || cfgAutoEnv.Model != "gpt-4o" || cfgAutoEnv.BaseURL != "https://gateway.example/v1" {
		t.Fatalf("--protocol auto failed vendor env discovery: %+v", cfgAutoEnv)
	}

	// 2. Repeating same protocol (--protocol openai or DORO_PROTOCOL=openai) preserves
	//    explicit provider:"openai" restriction on a custom endpoint (qwen-max stays unknown).
	oaiScopedPath := filepath.Join(t.TempDir(), "oai_scoped.json")
	if err := os.WriteFile(oaiScopedPath, []byte(`{
  "provider": "openai",
  "protocol": "openai",
  "base_url": "https://custom-gateway.example/v1",
  "model": "qwen-max",
  "effort": "high",
  "api_key": "sk-oai-scoped"
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		opts ModelConfigOptions
	}{
		{name: "no flag", opts: ModelConfigOptions{ConfigPath: oaiScopedPath, Getenv: emptyEnv}},
		{name: "duplicate --protocol openai", opts: ModelConfigOptions{ConfigPath: oaiScopedPath, Getenv: emptyEnv, Protocol: "openai"}},
		{name: "duplicate DORO_PROTOCOL=openai", opts: ModelConfigOptions{ConfigPath: oaiScopedPath, Getenv: mapEnv(map[string]string{"DORO_PROTOCOL": "openai"})}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mc, err := ResolveModelConfigWithOptions(tc.opts)
			if err != nil {
				t.Fatalf("ResolveModelConfigWithOptions(%s): %v", tc.name, err)
			}
			res, err := mc.ResolveForModel("qwen-max")
			if err != nil {
				t.Fatalf("ResolveForModel(qwen-max): %v", err)
			}
			if !res.Capabilities.IsEmpty() {
				t.Fatalf("%s leaked non-openai capabilities: %+v", tc.name, res.Capabilities)
			}
			if _, err := llm.NewClient(mc.ToLLMConfig()); err != nil {
				t.Fatalf("%s llm.NewClient failed: %v", tc.name, err)
			}
		})
	}

	// 3. Higher layer overriding to a DIFFERENT protocol or DIFFERENT official host clears
	//    stale ExplicitProvider from config.json.
	dsFilePath := filepath.Join(t.TempDir(), "ds_base.json")
	if err := os.WriteFile(dsFilePath, []byte(`{
  "provider": "deepseek",
  "protocol": "openai",
  "base_url": "https://api.deepseek.com",
  "model": "deepseek-flash",
  "api_key": "sk-ds"
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	overrideProtoCfg, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		ConfigPath: dsFilePath,
		Getenv:     emptyEnv,
		Protocol:   "anthropic",
		BaseURL:    "https://api.anthropic.com",
		Model:      "claude-opus-4-6",
	})
	if err != nil {
		t.Fatalf("override protocol to anthropic: %v", err)
	}
	if res, err := overrideProtoCfg.ResolveForModel("claude-opus-4-6"); err != nil || res.Capabilities.ContextWindow != 1000000 {
		t.Fatalf("stale deepseek ExplicitProvider blocked anthropic override: res=%+v err=%v", res, err)
	}
	overrideHostCfg, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		ConfigPath: dsFilePath,
		Getenv:     emptyEnv,
		BaseURL:    "https://api.openai.com/v1",
		Model:      "gpt-5.4",
	})
	if err != nil {
		t.Fatalf("override base_url to openai: %v", err)
	}
	if res, err := overrideHostCfg.ResolveForModel("gpt-5.4"); err != nil || res.Capabilities.ContextWindow != 1050000 {
		t.Fatalf("stale deepseek ExplicitProvider blocked openai host override: res=%+v err=%v", res, err)
	}

	// 3b. Official --base-url override also clears a protocol-named stale provider (provider:"anthropic" + protocol:"openai").
	anthProvFilePath := filepath.Join(t.TempDir(), "anth_prov_oai_proto.json")
	if err := os.WriteFile(anthProvFilePath, []byte(`{
  "provider": "anthropic",
  "protocol": "openai",
  "base_url": "https://custom-gateway.example/v1",
  "model": "gpt-5.4",
  "api_key": "sk-oai-2"
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	overrideAnthProvCfg, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		ConfigPath: anthProvFilePath,
		Getenv:     emptyEnv,
		BaseURL:    "https://api.openai.com/v1",
		Model:      "gpt-5.4",
	})
	if err != nil {
		t.Fatalf("override base_url over provider=anthropic: %v", err)
	}
	if res, err := overrideAnthProvCfg.ResolveForModel("gpt-5.4"); err != nil || res.Capabilities.ContextWindow != 1050000 {
		t.Fatalf("stale protocol-named Provider=anthropic resurrected after --base-url override: res=%+v err=%v", res, err)
	}

	// 3c. Supplying --protocol openai to a provider-only config (provider:"alibaba", no protocol)
	//     MUST preserve ExplicitProvider:"alibaba" on custom gateway!
	provOnlyPath := filepath.Join(t.TempDir(), "prov_only.json")
	if err := os.WriteFile(provOnlyPath, []byte(`{
  "provider": "alibaba",
  "base_url": "https://custom-gateway.example/v1",
  "model": "glm-5.4",
  "api_key": "sk-ali-only"
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	provOnlyCfg, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		ConfigPath: provOnlyPath,
		Getenv:     emptyEnv,
		Protocol:   "openai",
	})
	if err != nil {
		t.Fatalf("provider-only config + --protocol openai: %v", err)
	}
	if res, err := provOnlyCfg.ResolveForModel("glm-5.4"); err != nil || res.Capabilities.ContextWindow != 1048576 {
		t.Fatalf("supplying --protocol openai dropped ExplicitProvider=alibaba: res=%+v err=%v", res, err)
	}
	// Overriding --base-url on provider-only config to an official OpenAI host clears stale alibaba placeholder.
	provOnlyHostCfg, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		ConfigPath: provOnlyPath,
		Getenv:     emptyEnv,
		BaseURL:    "https://api.openai.com/v1",
		Model:      "gpt-5.4",
	})
	if err != nil {
		t.Fatalf("provider-only config + official openai --base-url: %v", err)
	}
	if res, err := provOnlyHostCfg.ResolveForModel("gpt-5.4"); err != nil || res.Capabilities.ContextWindow != 1050000 {
		t.Fatalf("official --base-url did not clear stale non-protocol Provider placeholder: res=%+v err=%v", res, err)
	}

	// 3d. Explicit --protocol auto overrides lower-priority concrete protocol in config.json during env discovery.
	anthFileOnlyPath := filepath.Join(t.TempDir(), "anth_proto_only.json")
	if err := os.WriteFile(anthFileOnlyPath, []byte(`{"protocol":"anthropic"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	autoOverrideCfg, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		ConfigPath: anthFileOnlyPath,
		Protocol:   "auto",
		Getenv: mapEnv(map[string]string{
			"OPENAI_API_KEY":  "sk-auto-override-openai",
			"OPENAI_MODEL":    "gpt-4o",
			"OPENAI_BASE_URL": "https://gateway.example/v1",
		}),
	})
	if err != nil {
		t.Fatalf("--protocol auto over file protocol=anthropic failed: %v", err)
	}
	if autoOverrideCfg.Protocol != "auto" || autoOverrideCfg.APIKey != "sk-auto-override-openai" || autoOverrideCfg.Model != "gpt-4o" || autoOverrideCfg.BaseURL != "https://gateway.example/v1" {
		t.Fatalf("--protocol auto did not override lower-priority concrete protocol: %+v", autoOverrideCfg)
	}

	// 4. Custom provider with same-named model (custom-vendor + qwen-max + effort=high)
	//    must succeed in BOTH ResolveModelConfigWithOptions AND llm.NewClient(ToLLMConfig()).
	customVendorPath := filepath.Join(t.TempDir(), "custom_vendor.json")
	if err := os.WriteFile(customVendorPath, []byte(`{
  "provider": "custom-vendor",
  "protocol": "openai",
  "base_url": "https://custom-gateway.example/v1",
  "model": "qwen-max",
  "effort": "high",
  "api_key": "sk-custom-vendor"
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cvCfg, err := ResolveModelConfigWithOptions(ModelConfigOptions{ConfigPath: customVendorPath, Getenv: emptyEnv})
	if err != nil {
		t.Fatalf("ResolveModelConfigWithOptions(custom-vendor): %v", err)
	}
	if _, err := llm.NewClient(cvCfg.ToLLMConfig()); err != nil {
		t.Fatalf("llm.NewClient(custom-vendor qwen-max effort=high) failed: %v", err)
	}

	// 5. Auto protocol on custom gateway with shared client fixed to Anthropic:
	//    doro.set({ model: "gpt-4o" }) with model_options effort=high must stay aligned
	//    with the shared client's fixed protocol on the actual HTTP request too!
	anthStep := func(model, text string) llm.MockStep {
		return llm.MockStep{
			Chunks: []llm.MockChunk{
				{Event: "message_start", Data: `{"type":"message_start","message":{"id":"m1","model":"` + model + `","usage":{"input_tokens":10,"output_tokens":1}}}`},
				{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
				{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"` + text + `"}}`},
				{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":0}`},
				{Event: "message_delta", Data: `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`},
				{Event: "message_stop", Data: `{"type":"message_stop"}`},
			},
		}
	}
	autoHandler := llm.NewMockHandler(anthStep("claude-sonnet-4-6", "c-ok"), anthStep("gpt-4o", "g-ok"))
	autoSrv := httptest.NewServer(autoHandler)
	defer autoSrv.Close()

	autoHome := t.TempDir()
	autoWS := t.TempDir()
	if err := os.MkdirAll(filepath.Join(autoHome, ".doro"), 0o755); err != nil {
		t.Fatal(err)
	}
	autoCfgJSON := `{
  "protocol": "auto",
  "base_url": "` + autoSrv.URL + `",
  "model": "claude-sonnet-4-6",
  "models": ["claude-sonnet-4-6", "gpt-4o"],
  "api_key": "sk-auto-switch",
  "model_options": {
    "gpt-4o": { "effort": "high" }
  }
}`
	if err := os.WriteFile(filepath.Join(autoHome, ".doro", "config.json"), []byte(autoCfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	autoScript := strings.Join([]string{
		`// ask claude`,
		`doro.set({ model: "gpt-4o" })`,
		`// ask gpt4o on fixed anthropic client`,
		`exit(0)`,
	}, "\n") + "\n"
	autoApp, _, autoStderr := newTestApp(autoScript, mapEnv(map[string]string{"HOME": autoHome, "USERPROFILE": autoHome}))
	autoApp.WorkDir = autoWS
	if code := autoApp.Run(nil); code != ExitOK {
		t.Fatalf("auto-protocol switch real HTTP exit = %d, stderr = %q", code, autoStderr.String())
	}
	autoRecs := autoHandler.Recorded()
	if len(autoRecs) != 2 {
		t.Fatalf("expected 2 real HTTP requests on shared Anthropic client, got %d", len(autoRecs))
	}
	for i, rec := range autoRecs {
		if !strings.HasSuffix(rec.Path, "/messages") {
			t.Fatalf("autoRecs[%d] path = %q, want Anthropic /messages", i, rec.Path)
		}
	}
	var autoReq0, autoReq1 map[string]any
	if err := json.Unmarshal(autoRecs[0].Body, &autoReq0); err != nil {
		t.Fatalf("unmarshal autoRecs[0]: %v", err)
	}
	if err := json.Unmarshal(autoRecs[1].Body, &autoReq1); err != nil {
		t.Fatalf("unmarshal autoRecs[1]: %v", err)
	}
	if autoReq0["model"] != "claude-sonnet-4-6" {
		t.Fatalf("autoRecs[0] model = %v, want claude-sonnet-4-6", autoReq0["model"])
	}
	if autoReq1["model"] != "gpt-4o" {
		t.Fatalf("autoRecs[1] model = %v, want gpt-4o", autoReq1["model"])
	}
	thinkingMap, ok := autoReq1["thinking"].(map[string]any)
	if !ok || thinkingMap["type"] != "enabled" || thinkingMap["budget_tokens"] != float64(8192) {
		t.Fatalf("autoRecs[1] thinking = %v, want enabled budget_tokens=8192", autoReq1["thinking"])
	}

	// 6. doro.status() and doro.set() must expose capabilities.tool_call when known
	//    ("supported" for alibaba/qwen-max, "unsupported" for alibaba/qwen-mt-flash).
	tcHome := t.TempDir()
	tcWS := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tcHome, ".doro"), 0o755); err != nil {
		t.Fatal(err)
	}
	tcCfgJSON := `{
  "provider": "alibaba",
  "protocol": "openai",
  "base_url": "https://custom-gateway.example/v1",
  "model": "qwen-max",
  "models": ["qwen-max", "qwen-mt-flash"],
  "api_key": "sk-toolcall-status"
}`
	if err := os.WriteFile(filepath.Join(tcHome, ".doro", "config.json"), []byte(tcCfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	tcScript := strings.Join([]string{
		`const s1 = doro.status()`,
		`const sw = doro.set({ model: "qwen-mt-flash" })`,
		`const s2 = doro.status()`,
		`JSON.stringify({ tc1: s1.capabilities.tool_call, tcSw: sw.capabilities.tool_call, tc2: s2.capabilities.tool_call })`,
		`exit(0)`,
	}, "\n") + "\n"
	tcApp, tcOut, tcStderr := newTestApp(tcScript, mapEnv(map[string]string{"HOME": tcHome, "USERPROFILE": tcHome}))
	tcApp.WorkDir = tcWS
	tcApp.LLMClient = llm.NewMockClient()
	if code := tcApp.Run(nil); code != ExitOK {
		t.Fatalf("tool_call status window exit = %d, stderr = %q", code, tcStderr.String())
	}
	for _, want := range []string{`"tc1":"supported"`, `"tcSw":"unsupported"`, `"tc2":"unsupported"`} {
		if !strings.Contains(tcOut.String(), want) {
			t.Fatalf("doro.status()/set() output missing %s:\n%s", want, tcOut.String())
		}
	}
}
