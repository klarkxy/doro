package llm

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func TestEmbeddedModelCatalogLoadedOfflineAndSorted(t *testing.T) {
	cat := DefaultModelCatalog()
	snap := cat.Snapshot()
	if snap.SchemaVersion != modelCatalogSchemaVersion {
		t.Fatalf("SchemaVersion = %d, want %d", snap.SchemaVersion, modelCatalogSchemaVersion)
	}
	if snap.Source != "https://models.dev/api.json" {
		t.Fatalf("Source = %q, want https://models.dev/api.json", snap.Source)
	}
	if len(snap.InputSHA256) != 64 {
		t.Fatalf("InputSHA256 = %q, want 64-char hex sha256", snap.InputSHA256)
	}
	if len(snap.Providers) < 5 {
		t.Fatalf("expected curated official providers, got %d", len(snap.Providers))
	}

	// Embedded snapshot must be deterministically sorted by provider ID and model ID.
	provIDs := make([]string, len(snap.Providers))
	for i, p := range snap.Providers {
		provIDs[i] = p.ID
		modelIDs := make([]string, len(p.Models))
		for j, m := range p.Models {
			modelIDs[j] = m.ID
		}
		if !sort.StringsAreSorted(modelIDs) {
			t.Fatalf("provider %q models are not deterministically sorted", p.ID)
		}
	}
	if !sort.StringsAreSorted(provIDs) {
		t.Fatalf("providers are not deterministically sorted: %v", provIDs)
	}

	// Snapshot must exclude billing/routing keys.
	raw := string(embeddedModelsSnapshotJSON)
	for _, forbidden := range []string{`"cost"`, `"api"`, `"env"`, `"npm"`, `"billing"`} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("embedded models_snapshot.json unexpectedly contains %s", forbidden)
		}
	}
}

func TestEmbeddedModelCatalogRealModelLookupsAndCollisionSafety(t *testing.T) {
	// 1. OpenAI gpt-4o: populated from snapshot including output limit & tool_call.
	gpt4o := DefaultCapabilities(ProtocolOpenAI, "gpt-4o")
	if gpt4o.ContextWindow != 128000 || gpt4o.MaxOutputTokens != 16384 ||
		!gpt4o.Reasoning.IsUnsupported() || !gpt4o.ToolCall.IsSupported() || !gpt4o.StructuredOutput.IsSupported() {
		t.Fatalf("DefaultCapabilities(openai, gpt-4o) = %+v", gpt4o)
	}

	// 2. OpenAI gpt-5.4 vs gpt-5.4-pro (pro has structured_output=false in models.dev).
	gpt54 := DefaultCapabilities(ProtocolOpenAIResponses, "gpt-5.4")
	if gpt54.ContextWindow != 1050000 || gpt54.MaxOutputTokens != 128000 ||
		!gpt54.Reasoning.IsSupported() || !gpt54.ToolCall.IsSupported() || !gpt54.StructuredOutput.IsSupported() {
		t.Fatalf("DefaultCapabilities(openai-responses, gpt-5.4) = %+v", gpt54)
	}
	gpt54Pro := DefaultCapabilities(ProtocolOpenAIResponses, "gpt-5.4-pro")
	if gpt54Pro.ContextWindow != 1050000 || gpt54Pro.MaxOutputTokens != 128000 || !gpt54Pro.StructuredOutput.IsUnsupported() {
		t.Fatalf("DefaultCapabilities(openai-responses, gpt-5.4-pro) = %+v", gpt54Pro)
	}

	// 3. Anthropic claude-opus-4-6: 1M context & 128k output from snapshot + protocol PromptCaching.
	opus46 := DefaultCapabilities(ProtocolAnthropic, "claude-opus-4-6")
	if opus46.ContextWindow != 1000000 || opus46.MaxOutputTokens != 128000 ||
		!opus46.Reasoning.IsSupported() || !opus46.ToolCall.IsSupported() ||
		!opus46.StructuredOutput.IsSupported() || !opus46.PromptCaching.IsSupported() {
		t.Fatalf("DefaultCapabilities(anthropic, claude-opus-4-6) = %+v", opus46)
	}

	// 4. Missing fields in real snapshot stay CapabilityUnknown (not coerced to unsupported).
	mm := DefaultCapabilitiesFor(ModelLookup{
		Protocol: ProtocolAnthropic,
		Provider: "minimax",
		Model:    "MiniMax-M2.5",
	})
	if mm.ContextWindow != 204800 || mm.MaxOutputTokens != 131072 ||
		!mm.Reasoning.IsSupported() || !mm.ToolCall.IsSupported() || mm.StructuredOutput.IsKnown() {
		t.Fatalf("MiniMax-M2.5 caps = %+v, want StructuredOutput=unknown", mm)
	}

	// 5. Same model ID across different real providers (glm-5.4 in zhipuai vs alibaba).
	zhipuGLM := DefaultCapabilitiesFor(ModelLookup{
		Protocol: ProtocolOpenAI,
		Provider: "zhipuai",
		Model:    "glm-5.4",
	})
	aliGLM := DefaultCapabilitiesFor(ModelLookup{
		Protocol: ProtocolOpenAI,
		Provider: "alibaba",
		Model:    "glm-5.4",
	})
	if zhipuGLM.ContextWindow != 1000000 || aliGLM.ContextWindow != 1048576 {
		t.Fatalf("same model across providers collided: zhipuai=%+v alibaba=%+v", zhipuGLM, aliGLM)
	}
	// Official BaseURL disambiguates cleanly.
	zhipuByURL := DefaultCapabilitiesFor(ModelLookup{
		Protocol: ProtocolOpenAI,
		BaseURL:  "https://open.bigmodel.cn/api/paas/v4",
		Model:    "glm-5.4",
	})
	aliByURL := DefaultCapabilitiesFor(ModelLookup{
		Protocol: ProtocolOpenAI,
		BaseURL:  "https://dashscope-intl.aliyuncs.com/compatible-mode/v1",
		Model:    "glm-5.4",
	})
	if zhipuByURL.ContextWindow != 1000000 || aliByURL.ContextWindow != 1048576 {
		t.Fatalf("official BaseURL disambiguation failed: zhipu=%+v ali=%+v", zhipuByURL, aliByURL)
	}
	// Ambiguous bare lookup on custom gateway stays unknown rather than guessing across providers.
	ambigGLM := DefaultCapabilitiesFor(ModelLookup{
		Protocol: ProtocolOpenAI,
		BaseURL:  "https://custom-gateway.example/v1",
		Model:    "glm-5.4",
	})
	if !ambigGLM.IsEmpty() {
		t.Fatalf("ambiguous bare colliding model should stay unknown, got %+v", ambigGLM)
	}

	// 6. Same model name across deepseek vs minimax (deepseek-flash vs DeepSeek-Flash).
	dsFlash := DefaultCapabilitiesFor(ModelLookup{
		Protocol: ProtocolOpenAI,
		BaseURL:  "https://api.deepseek.com",
		Model:    "deepseek-flash",
	})
	mmFlash := DefaultCapabilitiesFor(ModelLookup{
		Protocol: ProtocolAnthropic,
		BaseURL:  "https://api.minimax.io/anthropic/v1",
		Model:    "DeepSeek-Flash",
	})
	if dsFlash.ContextWindow != 1048576 || !dsFlash.StructuredOutput.IsSupported() {
		t.Fatalf("deepseek/deepseek-flash = %+v", dsFlash)
	}
	if mmFlash.ContextWindow != 1000000 || !mmFlash.StructuredOutput.IsUnsupported() {
		t.Fatalf("minimax/DeepSeek-Flash = %+v", mmFlash)
	}

	// 7. Unknown/custom models & arbitrary non-official relay prefixes stay unknown.
	for _, m := range []string{"my-local-model", "my-relay/gpt-4o", "evil-proxy/gpt-5.4", "unknown-vendor/claude-opus-4-6"} {
		c := DefaultCapabilities(ProtocolOpenAI, m)
		if !c.IsEmpty() {
			t.Fatalf("DefaultCapabilities(openai, %q) = %+v, want all unknown", m, c)
		}
	}
	// OpenAI model requested on Anthropic protocol does not cross-match OpenAI snapshot.
	anthOAI := DefaultCapabilities(ProtocolAnthropic, "gpt-4o")
	if anthOAI.ContextWindow != 0 || anthOAI.MaxOutputTokens != 0 || anthOAI.Reasoning.IsKnown() || anthOAI.ToolCall.IsKnown() || anthOAI.StructuredOutput.IsKnown() {
		t.Fatalf("Anthropic lookup leaked OpenAI gpt-4o metadata: %+v", anthOAI)
	}

	// 8. Unscoped Alibaba full model IDs "ZHIPU/GLM-5.2" / "ZHIPU/GLM-5.3" must not
	//    be misattributed to zhipuai; explicit provider/BaseURL or canonical prefix resolves cleanly.
	if e, p, ok := DefaultModelCatalog().Lookup(ModelLookup{Protocol: ProtocolOpenAI, Model: "ZHIPU/GLM-5.2"}); ok {
		t.Fatalf("unscoped ZHIPU/GLM-5.2 should be ambiguous/unknown, got provider=%q entry=%+v", p, e)
	}
	if e, p, ok := DefaultModelCatalog().Lookup(ModelLookup{Protocol: ProtocolOpenAI, Provider: "alibaba", Model: "ZHIPU/GLM-5.2"}); !ok || p != "alibaba" || e.ID != "ZHIPU/GLM-5.2" {
		t.Fatalf("alibaba ZHIPU/GLM-5.2 lookup failed: ok=%v prov=%q entry=%+v", ok, p, e)
	}
	if e, p, ok := DefaultModelCatalog().Lookup(ModelLookup{Protocol: ProtocolOpenAI, Model: "zhipuai/glm-5.2"}); !ok || p != "zhipuai" || e.ID != "glm-5.2" {
		t.Fatalf("canonical zhipuai/glm-5.2 lookup failed: ok=%v prov=%q entry=%+v", ok, p, e)
	}

	// 9. Bedrock Claude 4.x preserves conservative 200k fallback while official claude-opus-4-6 gets 1M.
	bedrock46 := DefaultCapabilities(ProtocolAnthropic, "us.anthropic.claude-opus-4-6-v1:0")
	if bedrock46.ContextWindow != 200000 || !bedrock46.Reasoning.IsSupported() || !bedrock46.StructuredOutput.IsSupported() || !bedrock46.PromptCaching.IsSupported() {
		t.Fatalf("Bedrock claude-opus-4-6 fallback mismatch: %+v", bedrock46)
	}

	// 10. Uncataloged dated OpenAI GPT-4.1 / GPT-4o variants reuse official base snapshot,
	//     while invalid calendar dates, repeated date suffixes, custom names, and nil catalog stay safe.
	gpt41Dated := DefaultCapabilities(ProtocolOpenAI, "gpt-4.1-2025-04-14")
	if gpt41Dated.ContextWindow != 1047576 || gpt41Dated.MaxOutputTokens != 32768 || !gpt41Dated.Reasoning.IsUnsupported() || !gpt41Dated.StructuredOutput.IsSupported() {
		t.Fatalf("gpt-4.1-2025-04-14 fallback mismatch: %+v", gpt41Dated)
	}
	gpt4oMiniDated := DefaultCapabilities(ProtocolOpenAIResponses, "gpt-4o-mini-2024-07-18")
	if gpt4oMiniDated.ContextWindow != 128000 || gpt4oMiniDated.MaxOutputTokens != 16384 || !gpt4oMiniDated.Reasoning.IsUnsupported() || !gpt4oMiniDated.StructuredOutput.IsSupported() {
		t.Fatalf("gpt-4o-mini-2024-07-18 fallback mismatch: %+v", gpt4oMiniDated)
	}
	for _, badDated := range []string{"gpt-4o-custom", "gpt-4o-2025-99-99", "gpt-4o-2024-08-06-2025-01-01", "gpt-6.1-sol-2026-01-01"} {
		if c := DefaultCapabilities(ProtocolOpenAI, badDated); !c.IsEmpty() {
			t.Fatalf("%q should stay unknown, got %+v", badDated, c)
		}
	}
	if nilCat := ResolveCapabilitiesWithCatalog(nil, ModelLookup{Protocol: ProtocolOpenAI, Model: "gpt-4.1-2025-04-14"}, Capabilities{}); !nilCat.IsEmpty() {
		t.Fatalf("nil catalog dated lookup should not panic and stay unknown, got %+v", nilCat)
	}

	// 11. Custom provider with official-catalog same-named model (gpt-4o, where OpenAI
	//     has reasoning=false) must NOT inherit OpenAI's reasoning=false during
	//     Config.Validate / NewClient (ignoring CatalogProvider would fail EffortHigh).
	customOAI := Config{
		Protocol:        ProtocolOpenAI,
		CatalogProvider: "custom-vendor",
		BaseURL:         "https://custom-gateway.example/v1",
		Model:           "gpt-4o",
		APIKey:          NewSecret("sk-custom"),
		Effort:          EffortHigh,
	}
	if err := customOAI.Validate(); err != nil {
		t.Fatalf("custom-vendor gpt-4o Config.Validate failed: %v", err)
	}
	if _, err := NewClient(customOAI); err != nil {
		t.Fatalf("custom-vendor gpt-4o NewClient failed: %v", err)
	}
	// And non-OpenAI same-named model (qwen-max) also succeeds through real openAIClient.Stream.
	qwenHandler := NewMockHandler(MockStep{
		Chunks: []MockChunk{
			{Data: `{"model":"qwen-max","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`},
			{Data: `[DONE]`},
		},
	})
	qwenClient, _ := newOpenAITestClient(t, qwenHandler, "sk-custom-qwen")
	if _, err := qwenClient.Stream(context.Background(), Request{
		Model:    "qwen-max",
		Effort:   EffortHigh,
		Messages: []Message{TextMessage(RoleUser, "hi")},
	}, nil); err != nil {
		t.Fatalf("custom qwen-max Stream(EffortHigh) failed: %v", err)
	}
	if len(qwenHandler.Recorded()) != 1 {
		t.Fatalf("expected 1 recorded request for custom qwen-max, got %d", len(qwenHandler.Recorded()))
	}

	// 12. Relay-prefixed non-OpenAI model (my-relay/gemini-2.5-flash) must NOT enable
	//     native response_format structured output on real openAIClient.Stream.
	schema, err := CompileOutputSchema("out", []byte(`{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"],"additionalProperties":false}`))
	if err != nil {
		t.Fatal(err)
	}
	relayHandler := NewMockHandler(MockStep{
		Chunks: []MockChunk{
			{Data: `{"model":"my-relay/gemini-2.5-flash","choices":[{"index":0,"delta":{"content":"{\"ok\":true}"},"finish_reason":"stop"}]}`},
			{Data: `[DONE]`},
		},
	})
	relayClient, _ := newOpenAITestClient(t, relayHandler, "sk-relay")
	if _, err := relayClient.Stream(context.Background(), Request{
		Model:        "my-relay/gemini-2.5-flash",
		Messages:     []Message{TextMessage(RoleUser, "hi")},
		OutputSchema: schema,
	}, nil); err != nil {
		t.Fatalf("relay Stream failed: %v", err)
	}
	var sent map[string]any
	if err := json.Unmarshal(relayHandler.Recorded()[0].Body, &sent); err != nil {
		t.Fatalf("unmarshal relay request: %v", err)
	}
	if _, hasRF := sent["response_format"]; hasRF {
		t.Fatalf("my-relay/gemini-2.5-flash unexpectedly enabled native response_format: %s", relayHandler.Recorded()[0].Body)
	}
}

func TestParseModelCatalogRejectsInvalidData(t *testing.T) {
	badInputs := []struct {
		name string
		raw  []byte
	}{
		{name: "empty", raw: []byte("")},
		{name: "invalid utf8", raw: []byte{0xff, 0xfe}},
		{name: "bad json", raw: []byte(`{`)},
		{name: "wrong schema version", raw: []byte(`{"schema_version":99,"providers":[{"id":"openai","models":[{"id":"m","context":100}]}]}`)},
		{name: "no providers", raw: []byte(`{"schema_version":1,"providers":[]}`)},
		{name: "empty provider id", raw: []byte(`{"schema_version":1,"providers":[{"id":"","models":[{"id":"m","context":100}]}]}`)},
		{name: "duplicate provider", raw: []byte(`{"schema_version":1,"providers":[{"id":"openai","models":[{"id":"a","context":100}]},{"id":"OpenAI","models":[{"id":"b","context":100}]}]}`)},
		{name: "empty model id", raw: []byte(`{"schema_version":1,"providers":[{"id":"openai","models":[{"id":"","context":100}]}]}`)},
		{name: "duplicate model", raw: []byte(`{"schema_version":1,"providers":[{"id":"openai","models":[{"id":"M","context":100},{"id":"m","context":200}]}]}`)},
		{name: "negative context", raw: []byte(`{"schema_version":1,"providers":[{"id":"openai","models":[{"id":"m","context":-1}]}]}`)},
		{name: "negative output", raw: []byte(`{"schema_version":1,"providers":[{"id":"openai","models":[{"id":"m","output":-1}]}]}`)},
		{name: "zero models", raw: []byte(`{"schema_version":1,"providers":[{"id":"openai","models":[]}]}`)},
	}
	for _, tc := range badInputs {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseModelCatalog(tc.raw); err == nil {
				t.Fatalf("ParseModelCatalog(%s) unexpectedly succeeded", tc.name)
			}
		})
	}
}

func TestResolveCapabilitiesWithSyntheticCatalogPrecedenceAndMissingFields(t *testing.T) {
	cat, err := ParseModelCatalog([]byte(`{
  "schema_version": 1,
  "source": "test://local-sample",
  "providers": [
    {
      "id": "anthropic",
      "models": [
        {
          "id": "shared-x",
          "context": 200000,
          "output": 32000,
          "reasoning": true,
          "tool_call": true
        }
      ]
    },
    {
      "id": "deepseek",
      "models": [
        {
          "id": "shared-x",
          "context": 65536,
          "output": 8192,
          "reasoning": true,
          "structured_output": false
        }
      ]
    },
    {
      "id": "openai",
      "models": [
        {
          "id": "gpt-5-partial",
          "context": 400000,
          "reasoning": true
        },
        {
          "id": "shared-x",
          "context": 128000,
          "output": 16384,
          "reasoning": false,
          "tool_call": true,
          "structured_output": true
        }
      ]
    }
  ]
}`))
	if err != nil {
		t.Fatalf("ParseModelCatalog: %v", err)
	}

	// 1. Matched snapshot model with missing fields keeps missing fields unknown
	//    (must NOT backfill structured_output from legacy gpt-5* heuristics).
	partial := ResolveCapabilitiesWithCatalog(cat, ModelLookup{
		Protocol: ProtocolOpenAI,
		Provider: "openai",
		Model:    "gpt-5-partial",
	}, Capabilities{})
	if partial.ContextWindow != 400000 || partial.MaxOutputTokens != 0 ||
		!partial.Reasoning.IsSupported() || partial.ToolCall.IsKnown() || partial.StructuredOutput.IsKnown() {
		t.Fatalf("gpt-5-partial did not keep missing fields unknown: %+v", partial)
	}

	// 2. Same model name across openai / deepseek / anthropic stays isolated.
	oai := ResolveCapabilitiesWithCatalog(cat, ModelLookup{Protocol: ProtocolOpenAI, Provider: "openai", Model: "shared-x"}, Capabilities{})
	ds := ResolveCapabilitiesWithCatalog(cat, ModelLookup{Protocol: ProtocolOpenAI, Provider: "deepseek", Model: "shared-x"}, Capabilities{})
	anth := ResolveCapabilitiesWithCatalog(cat, ModelLookup{Protocol: ProtocolAnthropic, Model: "shared-x"}, Capabilities{})
	bareColliding := ResolveCapabilitiesWithCatalog(cat, ModelLookup{Protocol: ProtocolOpenAI, BaseURL: "https://proxy.example/v1", Model: "shared-x"}, Capabilities{})
	bareUniqueOAI := ResolveCapabilitiesWithCatalog(cat, ModelLookup{Protocol: ProtocolOpenAI, BaseURL: "https://proxy.example/v1", Model: "gpt-5-partial"}, Capabilities{})
	bareNoProto := ResolveCapabilitiesWithCatalog(cat, ModelLookup{BaseURL: "https://proxy.example/v1", Model: "shared-x"}, Capabilities{})

	if oai.ContextWindow != 128000 || oai.MaxOutputTokens != 16384 || !oai.Reasoning.IsUnsupported() || !oai.StructuredOutput.IsSupported() {
		t.Fatalf("openai/shared-x mismatch: %+v", oai)
	}
	if ds.ContextWindow != 65536 || ds.MaxOutputTokens != 8192 || !ds.Reasoning.IsSupported() || !ds.StructuredOutput.IsUnsupported() || ds.ToolCall.IsKnown() {
		t.Fatalf("deepseek/shared-x mismatch: %+v", ds)
	}
	if anth.ContextWindow != 200000 || anth.MaxOutputTokens != 32000 || !anth.PromptCaching.IsSupported() || anth.StructuredOutput.IsKnown() {
		t.Fatalf("anthropic/shared-x mismatch: %+v", anth)
	}
	if !bareColliding.IsEmpty() {
		t.Fatalf("bare colliding model on custom proxy must stay unknown, got %+v", bareColliding)
	}
	if bareUniqueOAI.ContextWindow != 400000 || !bareUniqueOAI.Reasoning.IsSupported() {
		t.Fatalf("unique openai model on ProtocolOpenAI mismatch: %+v", bareUniqueOAI)
	}
	if !bareNoProto.IsEmpty() {
		t.Fatalf("unscoped bare lookup without protocol must stay unknown, got %+v", bareNoProto)
	}

	// Prefix naming a known official provider whose catalog lacks the suffix must NEVER
	// fall through to a different provider even when that other provider holds the full string.
	prefixCat, err := ParseModelCatalog([]byte(`{
  "schema_version": 1,
  "source": "test://prefix-isolation",
  "providers": [
    {"id": "alibaba", "models": [{"id": "ZHIPU/GLM-5.2", "context": 1000000}]},
    {"id": "zhipuai", "models": [{"id": "glm-5.3", "context": 1000000}]}
  ]
}`))
	if err != nil {
		t.Fatalf("ParseModelCatalog(prefixCat): %v", err)
	}
	if e, p, ok := prefixCat.Lookup(ModelLookup{Protocol: ProtocolOpenAI, Model: "ZHIPU/GLM-5.2"}); ok {
		t.Fatalf("known prefix zhipu must not fall through to alibaba: prov=%q entry=%+v", p, e)
	}
	if e, p, ok := prefixCat.Lookup(ModelLookup{Protocol: ProtocolOpenAI, Provider: "alibaba", Model: "ZHIPU/GLM-5.2"}); !ok || p != "alibaba" || e.ID != "ZHIPU/GLM-5.2" {
		t.Fatalf("explicit provider alibaba should resolve ZHIPU/GLM-5.2: ok=%v prov=%q entry=%+v", ok, p, e)
	}

	// Ambiguous multi-provider collision on a legacy-named model (e.g. "gpt-5" in two providers)
	// must stay unknown rather than falling back to legacy prefix heuristics.
	collidingLegacyCat, err := ParseModelCatalog([]byte(`{
  "schema_version": 1,
  "source": "test://colliding-legacy",
  "providers": [
    {"id": "deepseek", "models": [{"id": "gpt-5", "context": 64000, "reasoning": false}]},
    {"id": "openai", "models": [{"id": "gpt-5", "context": 400000, "reasoning": true}]}
  ]
}`))
	if err != nil {
		t.Fatalf("ParseModelCatalog(collidingLegacyCat): %v", err)
	}
	if ambig := ResolveCapabilitiesWithCatalog(collidingLegacyCat, ModelLookup{
		Protocol: ProtocolOpenAI,
		BaseURL:  "https://custom-proxy.example/v1",
		Model:    "gpt-5",
	}, Capabilities{}); !ambig.IsEmpty() {
		t.Fatalf("ambiguous multi-provider gpt-5 must skip legacy fallback and stay unknown, got %+v", ambig)
	}

	// 3. Explicit unknown vendor must not fall back to openai.
	customVendor := ResolveCapabilitiesWithCatalog(cat, ModelLookup{
		Protocol: ProtocolOpenAI,
		Provider: "custom-vendor",
		Model:    "shared-x",
	}, Capabilities{})
	if !customVendor.IsEmpty() {
		t.Fatalf("custom vendor leaked catalog entry: %+v", customVendor)
	}

	// 4. Precedence: unknown defaults < snapshot < valid provider info < global < model_options < env < CLI.
	// Invalid provider fields (negative limits, bogus state) are ignored and fall back to snapshot.
	providerInfo := Capabilities{
		ContextWindow:    90000,                    // valid -> beats snapshot (128000)
		MaxOutputTokens:  -50,                      // invalid -> falls back to snapshot (16384)
		Reasoning:        CapabilitySupported,      // valid -> beats snapshot (unsupported)
		StructuredOutput: CapabilityState("bogus"), // invalid -> falls back to snapshot (supported)
	}
	globalUser := Capabilities{
		ContextWindow: 80000, // beats valid provider info (90000)
	}
	modelOpt := Capabilities{
		MaxOutputTokens: 12000, // beats snapshot (16384)
		ToolCall:        CapabilityUnsupported,
	}
	envOverride := Capabilities{
		ContextWindow: 70000, // beats global (80000)
	}
	cliOverride := Capabilities{
		ContextWindow: 60000, // highest precedence
	}
	resolved := ResolveCapabilitiesWithCatalog(cat, ModelLookup{
		Protocol: ProtocolOpenAI,
		Provider: "openai",
		Model:    "shared-x",
	}, providerInfo, globalUser, modelOpt, envOverride, cliOverride)

	if resolved.ContextWindow != 60000 ||
		resolved.MaxOutputTokens != 12000 ||
		!resolved.Reasoning.IsSupported() ||
		!resolved.ToolCall.IsUnsupported() ||
		!resolved.StructuredOutput.IsSupported() {
		t.Fatalf("unexpected resolved precedence capabilities: %+v", resolved)
	}

	// Without user layers, valid provider info beats snapshot while invalid/missing fields fall back to snapshot.
	provOnly := ResolveCapabilitiesWithCatalog(cat, ModelLookup{
		Protocol: ProtocolOpenAI,
		Provider: "openai",
		Model:    "shared-x",
	}, providerInfo)
	if provOnly.ContextWindow != 90000 ||
		provOnly.MaxOutputTokens != 16384 ||
		!provOnly.Reasoning.IsSupported() ||
		!provOnly.ToolCall.IsSupported() ||
		!provOnly.StructuredOutput.IsSupported() {
		t.Fatalf("unexpected provider-over-snapshot capabilities: %+v", provOnly)
	}
}

func TestDependabotConfigTargetsRootFantasyAndModeMoeJS(t *testing.T) {
	// Walk upward from package directory to repository root (go.mod).
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	var root string
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			if _, err := os.Stat(filepath.Join(dir, ".github")); err == nil {
				root = dir
				break
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Skip("repository root with .github not found")
		}
		dir = parent
	}

	raw, err := os.ReadFile(filepath.Join(root, ".github", "dependabot.yml"))
	if err != nil {
		t.Fatalf("read .github/dependabot.yml: %v", err)
	}
	text := string(raw)
	for _, want := range []string{
		"version: 2",
		`package-ecosystem: "gomod"`,
		`directory: "/"`,
		`directory: "/mode"`,
		`interval: "daily"`,
		`dependency-name: "charm.land/fantasy"`,
		`dependency-name: "github.com/MoeForge/moejs"`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf(".github/dependabot.yml missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(strings.ToLower(text), "goja") {
		t.Fatalf(".github/dependabot.yml must NOT reference legacy goja:\n%s", text)
	}
}
