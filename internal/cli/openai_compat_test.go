package cli

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/klarkxy/doro/internal/llm"
)

func TestOpenAICompatGlobalAndModelOptionsEndToEnd(t *testing.T) {
	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.json")

	okStep := llm.MockStep{
		Chunks: []llm.MockChunk{
			{Data: `{"model":"m","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`},
			{Data: `[DONE]`},
		},
	}
	handler := llm.NewMockHandler(okStep, okStep)
	srv := httptest.NewServer(handler)
	defer srv.Close()

	cfgJSON := `{
  "protocol": "openai",
  "base_url": "` + srv.URL + `",
  "api_key": "sk-compat-e2e",
  "model": "gw-default",
  "models": ["gw-default", "gw-reasoning"],
  "max_tokens": 1024,
  "compat": {
    "max_tokens_field": "max_tokens",
    "supports_stream_usage": false,
    "supports_developer_role": false,
    "reasoning_effort_field": "none"
  },
  "model_options": {
    "gw-reasoning": {
      "capabilities": { "reasoning": true },
      "compat": {
        "max_tokens_field": "max_completion_tokens",
        "supports_stream_usage": true,
        "supports_developer_role": true,
        "reasoning_effort_field": "reasoning_effort",
        "preserve_turn_reasoning": true
      }
    }
  }
}`
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}

	mc, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		ConfigPath: cfgPath,
		Getenv:     emptyEnv,
	})
	if err != nil {
		t.Fatalf("ResolveModelConfigWithOptions: %v", err)
	}

	// Build a shared multi-model client the exact same way window_cmd.go does.
	baseCfg := mc.ToBaseLLMConfig()
	client, err := llm.NewClient(baseCfg,
		llm.WithHTTPClient(srv.Client()),
		llm.WithCapabilitiesResolver(func(m string) llm.Capabilities {
			return mc.perModelOverlayCapabilities(m)
		}),
	)
	if err != nil {
		t.Fatalf("llm.NewClient: %v", err)
	}
	if cs, ok := client.(llm.CompatResolverSetter); ok {
		cs.SetCompatResolver(func(m string) llm.CompatConfig {
			compat := (llm.CompatConfig{}).Merge(mc.Compat)
			if opt, ok := mc.lookupModelOption(m); ok && opt.Compat != nil {
				compat = compat.Merge(*opt.Compat)
			}
			return compat
		})
	} else {
		t.Fatalf("expected openAIClient to implement CompatResolverSetter")
	}

	// 1. Default model uses global compat: max_tokens, system role, no stream_options, no reasoning_effort.
	if _, err := client.Stream(context.Background(), llm.Request{
		Model:    "gw-default",
		System:   "sys",
		Effort:   llm.EffortHigh,
		Messages: []llm.Message{llm.TextMessage(llm.RoleUser, "hi")},
	}, nil); err != nil {
		t.Fatalf("gw-default stream: %v", err)
	}

	// 2. Switched model uses model_options compat override: max_completion_tokens, developer role,
	//    stream_options.include_usage=true, reasoning_effort="high", and preserves active-turn reasoning.
	if _, err := client.Stream(context.Background(), llm.Request{
		Model:  "gw-reasoning",
		System: "sys",
		Effort: llm.EffortHigh,
		Messages: []llm.Message{
			llm.TextMessage(llm.RoleUser, "solve"),
			llm.BlocksMessage(llm.RoleAssistant,
				llm.ThinkingContentBlock("model-opt-thought", "", llm.ProtocolOpenAI),
				llm.ToolCallBlock(llm.ToolCall{ID: "c1", Name: "run_code", Arguments: json.RawMessage(`{"code":"1"}`)}),
			),
			llm.ToolResultMessage("c1", "run_code", "1", false),
		},
	}, nil); err != nil {
		t.Fatalf("gw-reasoning stream: %v", err)
	}

	recs := handler.Recorded()
	var r0, r1 map[string]any
	_ = json.Unmarshal(recs[0].Body, &r0)
	_ = json.Unmarshal(recs[1].Body, &r1)

	if r0["max_tokens"] != float64(1024) || r0["stream_options"] != nil || r0["reasoning_effort"] != nil {
		t.Fatalf("gw-default wire payload mismatch: %v", r0)
	}
	if r0["messages"].([]any)[0].(map[string]any)["role"] != "system" {
		t.Fatalf("gw-default role mismatch: %v", r0["messages"])
	}

	if r1["max_completion_tokens"] != float64(1024) || r1["stream_options"] == nil || r1["reasoning_effort"] != "high" {
		t.Fatalf("gw-reasoning wire payload mismatch: %v", r1)
	}
	msgs1 := r1["messages"].([]any)
	if msgs1[0].(map[string]any)["role"] != "developer" {
		t.Fatalf("gw-reasoning role mismatch: %v", msgs1[0])
	}
	if msgs1[2].(map[string]any)["reasoning_content"] != "model-opt-thought" {
		t.Fatalf("gw-reasoning missing replayed reasoning_content: %v", msgs1[2])
	}

	// 3. Invalid compat enum in config.json is rejected on load.
	badCfgPath := filepath.Join(cfgDir, "bad_config.json")
	badJSON := `{"protocol":"openai","base_url":"https://example.invalid/v1","api_key":"sk-x","model":"m","compat":{"max_tokens_field":"invalid_field"}}`
	if err := os.WriteFile(badCfgPath, []byte(badJSON), 0o600); err != nil {
		t.Fatalf("write bad_config.json: %v", err)
	}
	if _, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		ConfigPath: badCfgPath,
		Getenv:     emptyEnv,
	}); err == nil {
		t.Fatalf("expected invalid compat enum in config.json to fail cleanly")
	}
}
