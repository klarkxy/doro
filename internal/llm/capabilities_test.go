package llm

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestUsageReasoningTokensAndThreeScopes(t *testing.T) {
	// Empty check includes ReasoningTokens.
	var empty Usage
	if !empty.IsEmpty() {
		t.Fatalf("zero Usage must be empty")
	}
	onlyReasoning := Usage{ReasoningTokens: Int64Ptr(15)}
	if onlyReasoning.IsEmpty() {
		t.Fatalf("Usage with ReasoningTokens must not be empty")
	}

	// Clone & Merge preserve ReasoningTokens and never fabricate 0 for missing fields.
	cloned := onlyReasoning.Clone()
	*cloned.ReasoningTokens = 99
	if *onlyReasoning.ReasoningTokens != 15 {
		t.Fatalf("Usage.Clone aliased ReasoningTokens pointer")
	}

	var merged Usage
	merged.Merge(Usage{InputTokens: Int64Ptr(100)})
	merged.Merge(Usage{OutputTokens: Int64Ptr(50), ReasoningTokens: Int64Ptr(30)})
	if merged.InputTokens == nil || *merged.InputTokens != 100 ||
		merged.OutputTokens == nil || *merged.OutputTokens != 50 ||
		merged.ReasoningTokens == nil || *merged.ReasoningTokens != 30 ||
		merged.TotalTokens != nil || merged.CacheReadTokens != nil || merged.CacheWriteTokens != nil {
		t.Fatalf("unexpected merged Usage: %+v", merged)
	}

	raw, err := json.Marshal(merged)
	if err != nil {
		t.Fatalf("marshal Usage: %v", err)
	}
	if !strings.Contains(string(raw), `"reasoning_tokens":30`) || strings.Contains(string(raw), `"total_tokens"`) || strings.Contains(string(raw), `"cache_read_tokens"`) {
		t.Fatalf("unexpected serialized Usage JSON: %s", raw)
	}

	// EffectiveTotalTokens MUST NOT double-count ReasoningTokens or OpenAI CacheReadTokens,
	// and MUST include Anthropic's separate cache_read/cache_write input partitions.
	if got := merged.EffectiveTotalTokens(ProtocolOpenAI); got == nil || *got != 150 {
		t.Fatalf("EffectiveTotalTokens(in=100,out=50,reasoning=30) = %v, want 150", got)
	}
	withTotal := Usage{
		InputTokens:     Int64Ptr(100),
		OutputTokens:    Int64Ptr(50),
		CacheReadTokens: Int64Ptr(40),
		ReasoningTokens: Int64Ptr(30),
		TotalTokens:     Int64Ptr(150),
	}
	if got := withTotal.EffectiveTotalTokens(ProtocolOpenAI); got == nil || *got != 150 {
		t.Fatalf("EffectiveTotalTokens(withTotal) = %v, want 150", got)
	}
	if got := onlyReasoning.EffectiveTotalTokens(ProtocolOpenAI); got == nil || *got != 15 {
		t.Fatalf("EffectiveTotalTokens(onlyReasoning) = %v, want 15", got)
	}
	if got := empty.EffectiveTotalTokens(ProtocolOpenAI); got != nil {
		t.Fatalf("EffectiveTotalTokens(empty) = %v, want nil", *got)
	}
	anthWithCache := Usage{
		InputTokens:      Int64Ptr(200),
		CacheReadTokens:  Int64Ptr(15000),
		CacheWriteTokens: Int64Ptr(2000),
		OutputTokens:     Int64Ptr(300),
	}
	if got := anthWithCache.EffectiveTotalTokens(ProtocolAnthropic); got == nil || *got != 17500 {
		t.Fatalf("EffectiveTotalTokens(Anthropic with cache) = %v, want 17500", got)
	}

	// ContextOccupancy distinguishes Anthropic cache partitions vs OpenAI cached subset.
	anthReq := Usage{
		InputTokens:      Int64Ptr(120),
		CacheReadTokens:  Int64Ptr(30),
		CacheWriteTokens: Int64Ptr(10),
		OutputTokens:     Int64Ptr(40),
		ReasoningTokens:  Int64Ptr(20),
	}
	anthOcc := ContextOccupancyFromRequestUsage(anthReq, ProtocolAnthropic, 1000)
	if anthOcc.InputTokens == nil || *anthOcc.InputTokens != 160 {
		t.Fatalf("Anthropic ContextOccupancy.InputTokens = %v, want 160", anthOcc.InputTokens)
	}
	if ratio, ok := anthOcc.Ratio(); !ok || ratio < 0.159 || ratio > 0.161 {
		t.Fatalf("Anthropic ContextOccupancy.Ratio() = (%v, %v), want ~0.16", ratio, ok)
	}

	oaiReq := Usage{
		InputTokens:     Int64Ptr(200),
		CacheReadTokens: Int64Ptr(80), // subset of prompt_tokens in OpenAI
		OutputTokens:    Int64Ptr(50),
		ReasoningTokens: Int64Ptr(30), // subset of completion_tokens in OpenAI
		TotalTokens:     Int64Ptr(250),
	}
	oaiOcc := ContextOccupancyFromRequestUsage(oaiReq, ProtocolOpenAI, 1000)
	if oaiOcc.InputTokens == nil || *oaiOcc.InputTokens != 200 {
		t.Fatalf("OpenAI ContextOccupancy.InputTokens = %v, want 200 (must not double-count cached_tokens)", oaiOcc.InputTokens)
	}
	if ratio, ok := oaiOcc.Ratio(); !ok || ratio < 0.199 || ratio > 0.201 {
		t.Fatalf("OpenAI ContextOccupancy.Ratio() = (%v, %v), want ~0.20", ratio, ok)
	}

	unknownWin := ContextOccupancyFromRequestUsage(oaiReq, ProtocolOpenAI, 0)
	if _, ok := unknownWin.Ratio(); ok {
		t.Fatalf("expected Ratio() ok=false when ContextWindow is unknown (0)")
	}
}

func TestOpenAIStreamingReasoningTokensParsedWithoutDoubleCount(t *testing.T) {
	handler := NewMockHandler(MockStep{
		Chunks: []MockChunk{
			{Data: `{"id":"chatcmpl-r1","model":"o3-mini","choices":[{"index":0,"delta":{"content":"42"},"finish_reason":"stop"}]}`},
			{Data: `{"id":"chatcmpl-r1","model":"o3-mini","choices":[],"usage":{"prompt_tokens":120,"completion_tokens":80,"total_tokens":200,"prompt_tokens_details":{"cached_tokens":40},"completion_tokens_details":{"reasoning_tokens":60}}}`},
			{Data: `[DONE]`},
		},
	})
	client, _ := newOpenAITestClient(t, handler, "sk-openai-reasoning-tok")

	resp, err := client.Stream(context.Background(), Request{
		Model:    "o3-mini",
		Effort:   EffortMedium,
		Messages: []Message{TextMessage(RoleUser, "6*7")},
	}, nil)
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	if resp.Usage.InputTokens == nil || *resp.Usage.InputTokens != 120 ||
		resp.Usage.OutputTokens == nil || *resp.Usage.OutputTokens != 80 ||
		resp.Usage.ReasoningTokens == nil || *resp.Usage.ReasoningTokens != 60 ||
		resp.Usage.CacheReadTokens == nil || *resp.Usage.CacheReadTokens != 40 ||
		resp.Usage.TotalTokens == nil || *resp.Usage.TotalTokens != 200 {
		t.Fatalf("unexpected OpenAI usage: %+v", resp.Usage)
	}
	if got := resp.Usage.EffectiveTotalTokens(ProtocolOpenAI); got == nil || *got != 200 {
		t.Fatalf("EffectiveTotalTokens = %v, want 200", got)
	}
}

func TestCapabilitiesTriStateAndMergePrecedence(t *testing.T) {
	// JSON unmarshaling supports booleans, strings, and null.
	var decoded Capabilities
	raw := `{"reasoning":true,"prompt_caching":"unsupported","tool_call":true,"structured_output":null,"context_window":131072,"max_output_tokens":16384}`
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatalf("unmarshal Capabilities: %v", err)
	}
	if !decoded.Reasoning.IsSupported() || !decoded.PromptCaching.IsUnsupported() || !decoded.ToolCall.IsSupported() || decoded.StructuredOutput.IsKnown() || decoded.ContextWindow != 131072 || decoded.MaxOutputTokens != 16384 {
		t.Fatalf("unexpected decoded Capabilities: %+v", decoded)
	}

	// Unknown model keeps unknown tri-state and 0 context window.
	unknown := DefaultCapabilities(ProtocolOpenAI, "my-local-model")
	if unknown.Reasoning.IsKnown() || unknown.PromptCaching.IsKnown() || unknown.ToolCall.IsKnown() || unknown.StructuredOutput.IsKnown() || unknown.ContextWindow != 0 || unknown.MaxOutputTokens != 0 {
		t.Fatalf("expected unknown defaults for custom model, got %+v", unknown)
	}

	// Merge precedence: adapter default -> user global -> per-model -> CLI override.
	adapterDefault := DefaultCapabilities(ProtocolAnthropic, "claude-sonnet-4-5")
	if !adapterDefault.Reasoning.IsSupported() || !adapterDefault.PromptCaching.IsSupported() || adapterDefault.ContextWindow != 200000 {
		t.Fatalf("unexpected Anthropic sonnet-4 default caps: %+v", adapterDefault)
	}
	userGlobal := Capabilities{
		PromptCaching: CapabilityUnsupported, // explicit unsupported overrides adapter supported
		ContextWindow: 150000,
	}
	perModel := Capabilities{
		Reasoning:        CapabilityUnsupported,
		StructuredOutput: CapabilitySupported,
	}
	cliOverride := Capabilities{
		ContextWindow: 64000,
	}
	merged := MergeCapabilities(adapterDefault, userGlobal, perModel, cliOverride)
	if !merged.Reasoning.IsUnsupported() || !merged.PromptCaching.IsUnsupported() || !merged.StructuredOutput.IsSupported() || merged.ContextWindow != 64000 {
		t.Fatalf("unexpected merged Capabilities: %+v", merged)
	}

	// Invalid capability values are rejected.
	var bad Capabilities
	if err := json.Unmarshal([]byte(`{"reasoning":"maybe"}`), &bad); err == nil {
		t.Fatalf("expected error for invalid capability state string")
	}
	if err := (Capabilities{ContextWindow: -1}).Validate(); err == nil {
		t.Fatalf("expected error for negative context_window")
	}

	// CapabilityState Validate, IsKnown, and Merge must agree on casing and "unknown".
	if err := CapabilityState("unknown").Validate("reasoning"); err != nil {
		t.Fatalf("CapabilityState(\"unknown\").Validate() failed: %v", err)
	}
	mixedCase := CapabilityState(" Supported ")
	if err := mixedCase.Validate("reasoning"); err != nil {
		t.Fatalf("mixedCase.Validate() failed: %v", err)
	}
	if !mixedCase.IsKnown() || !mixedCase.IsSupported() {
		t.Fatalf("mixedCase IsKnown/IsSupported mismatch")
	}
	if got := (Capabilities{}).Merge(Capabilities{Reasoning: mixedCase}).Reasoning; got != CapabilitySupported {
		t.Fatalf("Merge(mixedCase) = %q, want %q", got, CapabilitySupported)
	}
}

func TestReasoningEffortLevelsAndCapabilityEnforcement(t *testing.T) {
	// Distinct default vs off vs active levels.
	for _, lvl := range []ReasoningEffort{"", EffortDefault, EffortOff, EffortMinimal, EffortLow, EffortMedium, EffortHigh, EffortXHigh} {
		parsed, err := ParseReasoningEffort(string(lvl))
		if err != nil {
			t.Fatalf("ParseReasoningEffort(%q): %v", lvl, err)
		}
		switch parsed.Effective() {
		case EffortDefault:
			if !parsed.IsDefault() || parsed.IsOff() || parsed.IsActive() {
				t.Fatalf("EffortDefault flags wrong for %q", lvl)
			}
		case EffortOff:
			if parsed.IsDefault() || !parsed.IsOff() || parsed.IsActive() {
				t.Fatalf("EffortOff flags wrong for %q", lvl)
			}
		default:
			if parsed.IsDefault() || parsed.IsOff() || !parsed.IsActive() {
				t.Fatalf("active effort flags wrong for %q", lvl)
			}
		}
	}

	if _, err := ParseReasoningEffort("turbo"); err == nil {
		t.Fatalf("expected error for unsupported effort level")
	}

	unsupportedCaps := Capabilities{Reasoning: CapabilityUnsupported}
	if err := ValidateEffort(EffortDefault, unsupportedCaps); err != nil {
		t.Fatalf("EffortDefault should be allowed on unsupported model: %v", err)
	}
	if err := ValidateEffort(EffortOff, unsupportedCaps); err != nil {
		t.Fatalf("EffortOff should be allowed on unsupported model: %v", err)
	}
	if err := ValidateEffort(EffortHigh, unsupportedCaps); err == nil {
		t.Fatalf("expected error for EffortHigh on reasoning-unsupported model")
	}
	if err := ValidateEffort(EffortHigh, Capabilities{Reasoning: CapabilityUnknown}); err != nil {
		t.Fatalf("EffortHigh should pass through on CapabilityUnknown model: %v", err)
	}

	// Adapter request-time enforcement + WithCapabilitiesResolver dynamic switching.
	handler := NewMockHandler(MockStep{
		Chunks: []MockChunk{
			{Data: `{"model":"custom-r","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`},
			{Data: `[DONE]`},
		},
	})
	client, _ := newOpenAITestClient(t, handler, "sk-openai-effort")

	// gpt-4o defaults to Reasoning=unsupported -> Request{Effort: EffortHigh} fails cleanly
	// without duplicating the error message text.
	_, err := client.Stream(context.Background(), Request{
		Model:    "gpt-4o",
		Effort:   EffortHigh,
		Messages: []Message{TextMessage(RoleUser, "hi")},
	}, nil)
	if err == nil || ErrorKindOf(err) != ErrKindBadRequest {
		t.Fatalf("expected ErrKindBadRequest for high effort on gpt-4o, got %v", err)
	}
	if strings.Count(err.Error(), "requires reasoning capability") != 1 {
		t.Fatalf("APIError duplicated effort error text: %v", err)
	}

	// Custom model (unknown reasoning) accepts EffortHigh.
	if _, err := client.Stream(context.Background(), Request{
		Model:    "custom-r",
		Effort:   EffortHigh,
		Messages: []Message{TextMessage(RoleUser, "hi")},
	}, nil); err != nil {
		t.Fatalf("expected custom model with unknown reasoning to accept EffortHigh: %v", err)
	}

	// NewClient must honor WithCapabilitiesResolver when validating Config.Effort,
	// and a partial resolver must not drop Config.Capabilities declarations.
	resClient, err := NewClient(Config{
		Protocol: ProtocolOpenAI,
		BaseURL:  "https://example.invalid/v1",
		Model:    "gpt-4o",
		APIKey:   NewSecret("sk-test"),
		Effort:   EffortHigh,
	}, WithCapabilitiesResolver(func(string) Capabilities {
		return Capabilities{Reasoning: CapabilitySupported}
	}))
	if err != nil {
		t.Fatalf("NewClient should honor WithCapabilitiesResolver for Effort validation: %v", err)
	}
	if cp, ok := resClient.(CapabilitiesProvider); !ok || !cp.Capabilities("gpt-4o").Reasoning.IsSupported() {
		t.Fatalf("expected resolver override to mark gpt-4o reasoning supported")
	}

	partialClient, err := NewClient(Config{
		Protocol:     ProtocolOpenAI,
		BaseURL:      "https://example.invalid/v1",
		Model:        "custom-model",
		APIKey:       NewSecret("sk-test"),
		Capabilities: Capabilities{Reasoning: CapabilityUnsupported},
	}, WithCapabilitiesResolver(func(string) Capabilities {
		return Capabilities{ContextWindow: 32768}
	}))
	if err != nil {
		t.Fatalf("NewClient partial resolver: %v", err)
	}
	pcaps := partialClient.(CapabilitiesProvider).Capabilities("custom-model")
	if !pcaps.Reasoning.IsUnsupported() || pcaps.ContextWindow != 32768 {
		t.Fatalf("partial WithCapabilitiesResolver dropped Config.Capabilities: %+v", pcaps)
	}

	// LoadConfig must validate Override.Capabilities before merging.
	if _, err := LoadConfig(LoadConfigOptions{
		SkipFiles: true,
		Getenv:    func(string) string { return "" },
		Override: Config{
			Protocol:     ProtocolOpenAI,
			BaseURL:      "https://example.invalid/v1",
			Model:        "gpt-4o",
			APIKey:       NewSecret("sk-test"),
			Capabilities: Capabilities{Reasoning: CapabilityState("bogus")},
		},
	}); err == nil {
		t.Fatalf("expected LoadConfig to reject invalid Override.Capabilities")
	}

	// Invalid capabilities returned by WithCapabilitiesResolver on a switched model must be rejected on Stream.
	badSwitchClient, err := NewClient(Config{
		Protocol: ProtocolOpenAI,
		BaseURL:  "https://example.invalid/v1",
		Model:    "init-model",
		APIKey:   NewSecret("sk-test"),
	}, WithCapabilitiesResolver(func(m string) Capabilities {
		if m == "init-model" {
			return Capabilities{Reasoning: CapabilitySupported}
		}
		return Capabilities{Reasoning: CapabilityState("bogus"), ContextWindow: -1}
	}))
	if err != nil {
		t.Fatalf("NewClient badSwitchClient: %v", err)
	}
	if _, err := badSwitchClient.Stream(context.Background(), Request{
		Model:    "switched-model",
		Effort:   EffortHigh,
		Messages: []Message{TextMessage(RoleUser, "hi")},
	}, nil); err == nil || ErrorKindOf(err) != ErrKindBadRequest {
		t.Fatalf("expected ErrKindBadRequest for invalid switched-model resolver capabilities, got %v", err)
	}
}

func TestCompatConfigValidationAndMerge(t *testing.T) {
	tr := true
	fl := false
	base := CompatConfig{
		MaxTokensField:        "max_tokens",
		ReasoningEffortField:  "reasoning_effort",
		ReasoningContentField: "reasoning_content",
		SupportsDeveloperRole: &tr,
		SupportsStreamUsage:   &tr,
		PreserveTurnReasoning: &tr,
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("base.Validate(): %v", err)
	}
	override := CompatConfig{
		MaxTokensField:        "max_completion_tokens",
		SupportsStreamUsage:   &fl,
		PreserveTurnReasoning: &fl,
	}
	merged := base.Merge(override)
	if merged.MaxTokensField != "max_completion_tokens" || merged.ReasoningContentField != "reasoning_content" ||
		merged.SupportsDeveloperRole == nil || !*merged.SupportsDeveloperRole ||
		merged.SupportsStreamUsage == nil || *merged.SupportsStreamUsage ||
		merged.PreserveTurnReasoning == nil || *merged.PreserveTurnReasoning {
		t.Fatalf("unexpected merged CompatConfig: %+v", merged)
	}
	// Mutating override pointer must not mutate merged.
	*override.SupportsStreamUsage = true
	if *merged.SupportsStreamUsage {
		t.Fatalf("CompatConfig.Merge aliased bool pointer")
	}

	for _, bad := range []CompatConfig{
		{MaxTokensField: "bad_field"},
		{ReasoningEffortField: "bad_effort_field"},
		{ReasoningContentField: "bad_reasoning_field"},
	} {
		err := bad.Validate()
		if err == nil {
			t.Errorf("expected Validate error for %+v", bad)
		}
		var cfgErr *ConfigError
		if !errors.As(err, &cfgErr) {
			t.Errorf("expected *ConfigError, got %T", err)
		}
	}
}
