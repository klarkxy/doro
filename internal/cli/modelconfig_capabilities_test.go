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
