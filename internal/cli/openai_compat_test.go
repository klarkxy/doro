package cli

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/llm"
)

func TestOpenAICompatGlobalAndModelOptionsEndToEnd(t *testing.T) {
	homeDir := t.TempDir()
	wsDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(homeDir, ".doro"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Step 1: gw-default responds with plain text.
	// Step 2: after doro.set({ model: "gw-reasoning" }), model thinks and calls run_code.
	// Step 3: model receives tool result (with replayed reasoning_content!) and replies.
	handler := llm.NewMockHandler(
		llm.MockStep{
			Chunks: []llm.MockChunk{
				{Data: `{"model":"gw-default","choices":[{"index":0,"delta":{"content":"default-ok"},"finish_reason":"stop"}]}`},
				{Data: `[DONE]`},
			},
		},
		llm.MockStep{
			Chunks: []llm.MockChunk{
				{Data: `{"model":"gw-reasoning","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"model-opt-thought"}}]}`},
				{Data: `{"model":"gw-reasoning","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_r1","type":"function","function":{"name":"run_code","arguments":"{\"code\":\"2+2\"}"}}]},"finish_reason":"tool_calls"}]}`},
				{Data: `[DONE]`},
			},
		},
		llm.MockStep{
			Chunks: []llm.MockChunk{
				{Data: `{"model":"gw-reasoning","choices":[{"index":0,"delta":{"content":"reasoning-ok"},"finish_reason":"stop"}]}`},
				{Data: `[DONE]`},
			},
		},
	)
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
      "effort": "high",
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
	if err := os.WriteFile(filepath.Join(homeDir, ".doro", "config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}

	// Drive the REAL interactive window via App.Run (App.LLMClient == nil) so
	// window_cmd.go's production SetCompatResolver wiring is exercised end-to-end!
	script := strings.Join([]string{
		`// ask gw-default`,
		`doro.set({ model: "gw-reasoning" })`,
		`// ask gw-reasoning`,
		`exit(0)`,
	}, "\n") + "\n"

	env := mapEnv(map[string]string{"HOME": homeDir, "USERPROFILE": homeDir})
	app, _, stderr := newTestApp(script, env)
	app.WorkDir = wsDir

	if code := app.Run(nil); code != ExitOK {
		t.Fatalf("interactive window real HTTP exit = %d, stderr = %q", code, stderr.String())
	}

	recs := handler.Recorded()
	if len(recs) != 3 {
		t.Fatalf("expected 3 HTTP requests (default + reasoning tool-call + reasoning final), got %d", len(recs))
	}

	var r0, r1, r2 map[string]any
	if err := json.Unmarshal(recs[0].Body, &r0); err != nil {
		t.Fatalf("unmarshal r0: %v", err)
	}
	if err := json.Unmarshal(recs[1].Body, &r1); err != nil {
		t.Fatalf("unmarshal r1: %v", err)
	}
	if err := json.Unmarshal(recs[2].Body, &r2); err != nil {
		t.Fatalf("unmarshal r2: %v", err)
	}

	// 1. gw-default uses global compat: max_tokens, system role, no stream_options, no reasoning_effort.
	if r0["model"] != "gw-default" || r0["max_tokens"] != float64(1024) || r0["stream_options"] != nil || r0["reasoning_effort"] != nil {
		t.Fatalf("gw-default wire payload mismatch: %v", r0)
	}
	if r0["messages"].([]any)[0].(map[string]any)["role"] != "system" {
		t.Fatalf("gw-default role mismatch: %v", r0["messages"])
	}

	// 2. Switched gw-reasoning uses model_options compat override on the REAL HTTP client!
	if r1["model"] != "gw-reasoning" || r1["max_completion_tokens"] != float64(1024) || r1["stream_options"] == nil || r1["reasoning_effort"] != "high" {
		t.Fatalf("gw-reasoning wire payload mismatch: %v", r1)
	}
	if _, hasOld := r1["max_tokens"]; hasOld {
		t.Fatalf("gw-reasoning unexpectedly sent max_tokens: %v", r1)
	}
	if r1["messages"].([]any)[0].(map[string]any)["role"] != "developer" {
		t.Fatalf("gw-reasoning role mismatch: %v", r1["messages"])
	}

	// 3. Tool-call follow-up on gw-reasoning replays active-turn reasoning_content!
	foundReplay := false
	for _, rawMsg := range r2["messages"].([]any) {
		mm := rawMsg.(map[string]any)
		if mm["role"] == "assistant" && mm["reasoning_content"] == "model-opt-thought" {
			foundReplay = true
			break
		}
	}
	if !foundReplay {
		t.Fatalf("gw-reasoning tool-call follow-up missing replayed reasoning_content: %s", recs[2].Body)
	}

	// 4. Injected App.LLMClient also receives config.json global + model_options compat overrides.
	injHandler := llm.NewMockHandler(
		llm.MockStep{
			Chunks: []llm.MockChunk{
				{Data: `{"model":"gw-reasoning","choices":[{"index":0,"delta":{"content":"injected-ok"},"finish_reason":"stop"}]}`},
				{Data: `[DONE]`},
			},
		},
	)
	injSrv := httptest.NewServer(injHandler)
	defer injSrv.Close()
	injClient, err := llm.NewClient(llm.Config{
		Protocol: llm.ProtocolOpenAI,
		BaseURL:  injSrv.URL,
		APIKey:   llm.NewSecret("sk-injected"),
		Model:    "gw-default",
	}, llm.WithHTTPClient(injSrv.Client()))
	if err != nil {
		t.Fatalf("NewClient injected: %v", err)
	}
	injScript := strings.Join([]string{
		`doro.set({ model: "gw-reasoning" })`,
		`// ask injected`,
		`exit(0)`,
	}, "\n") + "\n"
	injApp, _, injStderr := newTestApp(injScript, env)
	injApp.WorkDir = wsDir
	injApp.LLMClient = injClient
	if code := injApp.Run(nil); code != ExitOK {
		t.Fatalf("injected client interactive window exit = %d, stderr = %q", code, injStderr.String())
	}
	injRecs := injHandler.Recorded()
	if len(injRecs) != 1 {
		t.Fatalf("expected 1 injected HTTP request, got %d", len(injRecs))
	}
	var injReq map[string]any
	if err := json.Unmarshal(injRecs[0].Body, &injReq); err != nil {
		t.Fatalf("unmarshal injReq: %v", err)
	}
	if injReq["model"] != "gw-reasoning" || injReq["max_completion_tokens"] != float64(1024) || injReq["stream_options"] == nil || injReq["reasoning_effort"] != "high" {
		t.Fatalf("injected gw-reasoning wire payload mismatch: %v", injReq)
	}
	if injReq["messages"].([]any)[0].(map[string]any)["role"] != "developer" {
		t.Fatalf("injected gw-reasoning role mismatch: %v", injReq["messages"])
	}

	// 5. Invalid compat enum in config.json is rejected cleanly on load.
	badCfgPath := filepath.Join(t.TempDir(), "bad_config.json")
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
