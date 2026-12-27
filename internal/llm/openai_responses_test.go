package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// openAIResponsesRequest is a test-only wire decoder used by protocol tests to
// verify exact JSON payloads emitted by Fantasy's OpenAI Responses provider.
type openAIResponsesRequest struct {
	Model        string `json:"model"`
	Instructions string `json:"instructions,omitempty"`
	Input        []any  `json:"input"`
	Tools        []struct {
		Type        string          `json:"type"`
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		Parameters  json.RawMessage `json:"parameters,omitempty"`
		Strict      *bool           `json:"strict,omitempty"`
	} `json:"tools,omitempty"`
	Stream          bool     `json:"stream"`
	Store           *bool    `json:"store,omitempty"`
	Include         []string `json:"include,omitempty"`
	MaxOutputTokens int      `json:"max_output_tokens,omitempty"`
	Reasoning       *struct {
		Effort  string `json:"effort,omitempty"`
		Summary string `json:"summary,omitempty"`
	} `json:"reasoning,omitempty"`
	Text        *openAIResponsesText `json:"text,omitempty"`
	Temperature *float64             `json:"temperature,omitempty"`
	Metadata    map[string]string    `json:"metadata,omitempty"`
}

func newOpenAIResponsesTestClient(t *testing.T, handler http.Handler, model, apiKey string, opts ...func(*Config)) (Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	cfg := Config{
		Protocol: ProtocolOpenAIResponses,
		BaseURL:  srv.URL,
		Model:    model,
		APIKey:   NewSecret(apiKey),
	}
	for _, fn := range opts {
		if fn != nil {
			fn(&cfg)
		}
	}
	client, err := NewClient(cfg, WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return client, srv
}

func TestOpenAIResponsesProtocolRoutingCapabilitiesAndEffort(t *testing.T) {
	if !IsKnownWireProtocol(ProtocolOpenAIResponses) {
		t.Fatalf("IsKnownWireProtocol(ProtocolOpenAIResponses) = false, want true")
	}

	// Auto-detection for /responses and /v1/responses URLs, plus explicit protocol override.
	cases := []struct {
		cfg  Config
		want Protocol
	}{
		{Config{Protocol: ProtocolOpenAIResponses, BaseURL: "https://api.openai.com/v1", Model: "gpt-5"}, ProtocolOpenAIResponses},
		{Config{Protocol: ProtocolAuto, BaseURL: "https://api.openai.com/v1/responses", Model: "gpt-5"}, ProtocolOpenAIResponses},
		{Config{BaseURL: "http://127.0.0.1:8080/v1/responses", Model: "custom"}, ProtocolOpenAIResponses},
		{Config{BaseURL: "http://127.0.0.1:8080/openai/responses/", Model: "custom"}, ProtocolOpenAIResponses},
	}
	for _, tc := range cases {
		if got := tc.cfg.ResolvedProtocol(); got != tc.want {
			t.Errorf("ResolvedProtocol(%+v) = %q, want %q", tc.cfg, got, tc.want)
		}
	}

	// LoadConfig with DORO_PROTOCOL=openai-responses picks up OPENAI_* fallback env vars.
	envMap := map[string]string{
		"DORO_PROTOCOL":   "openai-responses",
		"OPENAI_BASE_URL": "https://api.openai.com/v1",
		"OPENAI_MODEL":    "gpt-5",
		"OPENAI_API_KEY":  "sk-resp-env-key",
	}
	loadedCfg, err := LoadConfig(LoadConfigOptions{
		SkipFiles: true,
		Getenv:    func(k string) string { return envMap[k] },
	})
	if err != nil {
		t.Fatalf("LoadConfig(openai-responses): %v", err)
	}
	if loadedCfg.ResolvedProtocol() != ProtocolOpenAIResponses || loadedCfg.Model != "gpt-5" || loadedCfg.APIKey.Value() != "sk-resp-env-key" {
		t.Fatalf("unexpected loadedCfg: %+v", loadedCfg)
	}

	// DefaultCapabilities for Responses API models.
	gpt5Caps := DefaultCapabilities(ProtocolOpenAIResponses, "gpt-5-codex")
	if !gpt5Caps.Reasoning.IsSupported() || !gpt5Caps.StructuredOutput.IsSupported() {
		t.Fatalf("gpt-5-codex caps = %+v, want reasoning+structured_output supported", gpt5Caps)
	}
	codexCaps := DefaultCapabilities(ProtocolOpenAIResponses, "codex-mini-latest")
	if !codexCaps.Reasoning.IsSupported() || !codexCaps.StructuredOutput.IsSupported() {
		t.Fatalf("codex-mini-latest caps = %+v, want reasoning+structured_output supported", codexCaps)
	}
	gpt4oCaps := DefaultCapabilities(ProtocolOpenAIResponses, "gpt-4o")
	if !gpt4oCaps.Reasoning.IsUnsupported() || !gpt4oCaps.StructuredOutput.IsSupported() || gpt4oCaps.ContextWindow != 128000 {
		t.Fatalf("gpt-4o caps = %+v, want reasoning unsupported, structured_output supported, window 128000", gpt4oCaps)
	}
	customCaps := DefaultCapabilities(ProtocolOpenAIResponses, "my-custom-responses-model")
	if customCaps.Reasoning.IsKnown() || customCaps.ContextWindow != 0 {
		t.Fatalf("custom model caps = %+v, want unknown", customCaps)
	}

	// Verify effort wire encoding: default vs off vs minimal..xhigh, plus text.format extension point.
	okChunk := []MockChunk{
		{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_e","model":"gpt-5","status":"completed","output":[{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok"}]}]}}`},
	}
	handler := NewMockHandler(
		MockStep{Chunks: okChunk}, // 1: gpt-5 default
		MockStep{Chunks: okChunk}, // 2: gpt-5 off
		MockStep{Chunks: okChunk}, // 3: gpt-5 minimal
		MockStep{Chunks: okChunk}, // 4: gpt-5 xhigh
		MockStep{Chunks: okChunk}, // 5: gpt-4o default
		MockStep{Chunks: okChunk}, // 6: gpt-4o off
	)
	client, _ := newOpenAIResponsesTestClient(t, handler, "gpt-5", "sk-resp-effort")

	if pp, ok := client.(ProtocolProvider); !ok || pp.Protocol() != ProtocolOpenAIResponses {
		t.Fatalf("client must implement ProtocolProvider with %q", ProtocolOpenAIResponses)
	}
	if cp, ok := client.(CapabilitiesProvider); !ok || !cp.Capabilities("gpt-5").Reasoning.IsSupported() {
		t.Fatalf("client must implement CapabilitiesProvider")
	}

	// Active effort on reasoning-unsupported model must fail cleanly before HTTP call.
	if _, err := client.Stream(context.Background(), Request{
		Model:    "gpt-4o",
		Effort:   EffortHigh,
		Messages: []Message{TextMessage(RoleUser, "hi")},
	}, nil); err == nil || ErrorKindOf(err) != ErrKindBadRequest {
		t.Fatalf("expected ErrKindBadRequest for high effort on gpt-4o, got %v", err)
	}
	if len(handler.Recorded()) != 0 {
		t.Fatalf("invalid effort should fail before sending HTTP request")
	}

	effCases := []struct {
		model       string
		effort      ReasoningEffort
		wantEffort  string // "" means reasoning field omitted
		wantInclude bool
	}{
		{"gpt-5", EffortDefault, "", true},
		{"gpt-5", EffortOff, "none", false},
		{"gpt-5", EffortMinimal, "minimal", true},
		{"gpt-5", EffortXHigh, "xhigh", true},
		{"gpt-4o", EffortDefault, "", false},
		{"gpt-4o", EffortOff, "", false},
	}
	for _, tc := range effCases {
		if _, err := client.Stream(context.Background(), Request{
			Model:    tc.model,
			Effort:   tc.effort,
			Messages: []Message{TextMessage(RoleUser, "ping")},
		}, nil); err != nil {
			t.Fatalf("Stream(%s, %s) failed: %v", tc.model, tc.effort, err)
		}
	}

	recs := handler.Recorded()
	if len(recs) != len(effCases) {
		t.Fatalf("recorded %d requests, want %d", len(recs), len(effCases))
	}
	for i, tc := range effCases {
		var sent map[string]any
		if err := json.Unmarshal(recs[i].Body, &sent); err != nil {
			t.Fatalf("case %d unmarshal body: %v", i, err)
		}
		if _, hasText := sent["text"]; hasText {
			t.Fatalf("case %d: expected text field omitted when structured output is unset, got %v", i, sent["text"])
		}
		if store, ok := sent["store"].(bool); !ok || store {
			t.Fatalf("case %d: expected store=false, got %v", i, sent["store"])
		}
		if tc.wantEffort == "" {
			if _, ok := sent["reasoning"]; ok {
				t.Fatalf("case %d (%s/%s): expected reasoning omitted, got %v", i, tc.model, tc.effort, sent["reasoning"])
			}
		} else {
			rm, ok := sent["reasoning"].(map[string]any)
			if !ok || rm["effort"] != tc.wantEffort {
				t.Fatalf("case %d (%s/%s): reasoning = %v, want effort=%q", i, tc.model, tc.effort, sent["reasoning"], tc.wantEffort)
			}
		}
		inc, hasInc := sent["include"].([]any)
		if tc.wantInclude {
			if !hasInc || len(inc) != 1 || inc[0] != "reasoning.encrypted_content" {
				t.Fatalf("case %d (%s/%s): include = %v, want [reasoning.encrypted_content]", i, tc.model, tc.effort, sent["include"])
			}
		} else if hasInc && len(inc) > 0 {
			t.Fatalf("case %d (%s/%s): expected include omitted, got %v", i, tc.model, tc.effort, inc)
		}
	}

	// Verify reserved text.format extension point marshals to Responses API wire schema cleanly.
	strictTrue := true
	textBytes, err := json.Marshal(openAIResponsesText{
		Format: &openAIResponsesTextFormat{
			Type:   "json_schema",
			Name:   "result",
			Schema: json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}}}`),
			Strict: &strictTrue,
		},
	})
	if err != nil {
		t.Fatalf("marshal openAIResponsesText: %v", err)
	}
	if !strings.Contains(string(textBytes), `"format":{"type":"json_schema","name":"result"`) || !strings.Contains(string(textBytes), `"strict":true`) {
		t.Fatalf("unexpected text.format JSON: %s", textBytes)
	}
}

func TestOpenAIResponsesStreamingTextReasoningAndUsage(t *testing.T) {
	const encSecret = "gAAAAAB_encrypted_reasoning_blob_12345"

	handler := NewMockHandler(MockStep{
		Chunks: []MockChunk{
			{Event: "response.created", Data: `{"type":"response.created","response":{"id":"resp_1","model":"gpt-5-2025-08-07","status":"in_progress"}}`},
			{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"rs_1","type":"reasoning","status":"in_progress","summary":[]}}`},
			{Event: "response.reasoning_summary_text.delta", Data: `{"type":"response.reasoning_summary_text.delta","item_id":"rs_1","output_index":0,"summary_index":0,"delta":"Step 1: "}`},
			{Event: "response.reasoning_summary_text.delta", Data: `{"type":"response.reasoning_summary_text.delta","item_id":"rs_1","output_index":0,"summary_index":0,"delta":"analyze."}`},
			// Duplicate .done after deltas must NOT double-emit thinking.
			{Event: "response.reasoning_summary_text.done", Data: `{"type":"response.reasoning_summary_text.done","item_id":"rs_1","output_index":0,"summary_index":0,"text":"Step 1: analyze."}`},
			{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"rs_1","type":"reasoning","status":"completed","summary":[{"type":"summary_text","text":"Step 1: analyze."}],"encrypted_content":"` + encSecret + `"}}`},
			{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":1,"item":{"id":"msg_1","type":"message","status":"in_progress","role":"assistant","content":[]}}`},
			{Event: "response.output_text.delta", Data: `{"type":"response.output_text.delta","item_id":"msg_1","output_index":1,"content_index":0,"delta":"Hello "}`},
			{Event: "response.output_text.delta", Data: `{"type":"response.output_text.delta","item_id":"msg_1","output_index":1,"content_index":0,"delta":"Responses!"}`},
			// Duplicate .done after deltas must NOT double-emit text.
			{Event: "response.output_text.done", Data: `{"type":"response.output_text.done","item_id":"msg_1","output_index":1,"content_index":0,"text":"Hello Responses!"}`},
			{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":1,"item":{"id":"msg_1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Hello Responses!"}]}}`},
			{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_1","model":"gpt-5-2025-08-07","status":"completed","usage":{"input_tokens":150,"input_tokens_details":{"cached_tokens":50},"output_tokens":90,"output_tokens_details":{"reasoning_tokens":60},"total_tokens":240}}}`},
		},
	})

	client, _ := newOpenAIResponsesTestClient(t, handler, "gpt-5", "sk-resp-stream-1")

	var (
		events      []Event
		streamText  strings.Builder
		streamThink strings.Builder
	)
	temp := 0.2
	resp, err := client.Stream(context.Background(), Request{
		System: "Be concise.",
		Messages: []Message{
			TextMessage(RoleSystem, "Extra rule."),
			TextMessage(RoleUser, "hi"),
		},
		Tools: []ToolDef{
			{Name: "run_code", Description: "Run JS", Parameters: json.RawMessage(`{"type":"object","properties":{"code":{"type":"string"}}}`)},
		},
		MaxTokens:   2048,
		Effort:      EffortMedium,
		Temperature: &temp,
		Metadata:    map[string]string{"trace": "t1"},
	}, func(ev Event) error {
		events = append(events, ev)
		if ev.Type == EventTextDelta {
			streamText.WriteString(ev.Text)
		}
		if ev.Type == EventThinkingDelta {
			streamThink.WriteString(ev.Thinking)
		}
		// encrypted_content must NEVER leak into public events.
		rawEv, _ := json.Marshal(ev)
		if strings.Contains(string(rawEv), encSecret) {
			t.Errorf("encrypted_content leaked into public Event: %s", rawEv)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}

	if resp.Model != "gpt-5-2025-08-07" {
		t.Fatalf("resp.Model = %q, want gpt-5-2025-08-07", resp.Model)
	}
	if resp.Thinking != "Step 1: analyze." || streamThink.String() != "Step 1: analyze." {
		t.Fatalf("thinking = (%q, stream=%q), want %q", resp.Thinking, streamThink.String(), "Step 1: analyze.")
	}
	if resp.Content != "Hello Responses!" || streamText.String() != "Hello Responses!" {
		t.Fatalf("content = (%q, stream=%q), want %q", resp.Content, streamText.String(), "Hello Responses!")
	}
	if resp.StopReason != StopReasonEndTurn {
		t.Fatalf("StopReason = %q, want %q", resp.StopReason, StopReasonEndTurn)
	}

	// Verify Usage accounting without double-counting.
	if resp.Usage.InputTokens == nil || *resp.Usage.InputTokens != 150 ||
		resp.Usage.OutputTokens == nil || *resp.Usage.OutputTokens != 90 ||
		resp.Usage.CacheReadTokens == nil || *resp.Usage.CacheReadTokens != 50 ||
		resp.Usage.ReasoningTokens == nil || *resp.Usage.ReasoningTokens != 60 ||
		resp.Usage.TotalTokens == nil || *resp.Usage.TotalTokens != 240 ||
		resp.Usage.CacheWriteTokens != nil {
		t.Fatalf("unexpected Usage: %+v", resp.Usage)
	}
	if got := resp.Usage.ContextInputTokens(ProtocolOpenAIResponses); got == nil || *got != 150 {
		t.Fatalf("ContextInputTokens = %v, want 150 (must not double-count cached_tokens)", got)
	}
	if got := resp.Usage.EffectiveTotalTokens(ProtocolOpenAIResponses); got == nil || *got != 240 {
		t.Fatalf("EffectiveTotalTokens = %v, want 240 (must not double-count reasoning_tokens)", got)
	}

	// Verify recorded HTTP request payload structure.
	recs := handler.Recorded()
	if len(recs) != 1 || recs[0].Path != "/v1/responses" || !recs[0].HasAuthHdr {
		t.Fatalf("unexpected recorded request: %+v", recs)
	}
	var sent openAIResponsesRequest
	if err := json.Unmarshal(recs[0].Body, &sent); err != nil {
		t.Fatalf("unmarshal sent payload: %v", err)
	}
	if sent.Instructions != "Be concise.\n\nExtra rule." {
		t.Fatalf("Instructions = %q, want %q", sent.Instructions, "Be concise.\n\nExtra rule.")
	}
	if !sent.Stream || sent.Store == nil || *sent.Store != false {
		t.Fatalf("expected stream=true, store=false; got stream=%v store=%v", sent.Stream, sent.Store)
	}
	if sent.MaxOutputTokens != 2048 || sent.Reasoning == nil || sent.Reasoning.Effort != "medium" {
		t.Fatalf("unexpected max_output_tokens/reasoning: %+v", sent)
	}
	if len(sent.Tools) != 1 || sent.Tools[0].Type != "function" || sent.Tools[0].Name != "run_code" || sent.Tools[0].Strict == nil || *sent.Tools[0].Strict {
		t.Fatalf("expected flat Responses API function tool with strict=false, got %+v", sent.Tools)
	}
	if sent.Metadata["trace"] != "t1" {
		t.Fatalf("Metadata = %+v, want trace=t1", sent.Metadata)
	}
	if len(events) == 0 || events[len(events)-1].Type != EventDone {
		t.Fatalf("expected final EventDone, got %+v", events)
	}
}

func TestOpenAIResponsesMultiTurnFunctionCallAndEncryptedReasoningRoundTrip(t *testing.T) {
	const (
		encTurn1      = "enc_opaque_reasoning_turn_1"
		foreignSecret = "anthropic_redacted_should_never_leak"
	)

	handler := NewMockHandler(
		// Turn 1: reasoning (with encrypted_content) + text + fragmented function_call.
		MockStep{
			Chunks: []MockChunk{
				{Event: "response.created", Data: `{"type":"response.created","response":{"id":"resp_t1","model":"gpt-5","status":"in_progress"}}`},
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"rs_t1","type":"reasoning","status":"in_progress","summary":[]}}`},
				{Event: "response.reasoning_summary_text.delta", Data: `{"type":"response.reasoning_summary_text.delta","item_id":"rs_t1","output_index":0,"summary_index":0,"delta":"Compute via JS."}`},
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"rs_t1","type":"reasoning","status":"completed","summary":[{"type":"summary_text","text":"Compute via JS."}],"encrypted_content":"` + encTurn1 + `"}}`},
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":1,"item":{"id":"msg_t1","type":"message","status":"in_progress","role":"assistant","content":[]}}`},
				{Event: "response.output_text.delta", Data: `{"type":"response.output_text.delta","item_id":"msg_t1","output_index":1,"content_index":0,"delta":"Running code."}`},
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":1,"item":{"id":"msg_t1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Running code."}]}}`},
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":2,"item":{"id":"fc_t1","type":"function_call","status":"in_progress","call_id":"call_t1","name":"run_code","arguments":""}}`},
				{Event: "response.function_call_arguments.delta", Data: `{"type":"response.function_call_arguments.delta","item_id":"fc_t1","output_index":2,"delta":"{\"code\":"}`},
				{Event: "response.function_call_arguments.delta", Data: `{"type":"response.function_call_arguments.delta","item_id":"fc_t1","output_index":2,"delta":"\"6*7\"}"}`},
				{Event: "response.function_call_arguments.done", Data: `{"type":"response.function_call_arguments.done","item_id":"fc_t1","output_index":2,"arguments":"{\"code\":\"6*7\"}"}`},
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":2,"item":{"id":"fc_t1","type":"function_call","status":"completed","call_id":"call_t1","name":"run_code","arguments":"{\"code\":\"6*7\"}"}}`},
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_t1","model":"gpt-5","status":"completed","usage":{"input_tokens":100,"output_tokens":40,"total_tokens":140}}}`},
			},
		},
		// Turn 2: final answer after tool result.
		MockStep{
			Chunks: []MockChunk{
				{Event: "response.created", Data: `{"type":"response.created","response":{"id":"resp_t2","model":"gpt-5","status":"in_progress"}}`},
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"msg_t2","type":"message","status":"in_progress","role":"assistant","content":[]}}`},
				{Event: "response.output_text.delta", Data: `{"type":"response.output_text.delta","item_id":"msg_t2","output_index":0,"content_index":0,"delta":"The answer is 42."}`},
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_t2","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"The answer is 42."}]}}`},
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_t2","model":"gpt-5","status":"completed","usage":{"input_tokens":180,"input_tokens_details":{"cached_tokens":80},"output_tokens":12,"total_tokens":192}}}`},
			},
		},
	)

	client, _ := newOpenAIResponsesTestClient(t, handler, "gpt-5", "sk-resp-roundtrip")

	userMsg := TextMessage(RoleUser, "What is 6*7?")
	resp1, err := client.Stream(context.Background(), Request{
		Messages: []Message{userMsg},
		Tools:    []ToolDef{{Name: "run_code"}},
	}, nil)
	if err != nil {
		t.Fatalf("Turn 1 failed: %v", err)
	}
	if resp1.StopReason != StopReasonToolUse || len(resp1.ToolCalls) != 1 {
		t.Fatalf("Turn 1 unexpected stop=%q calls=%+v", resp1.StopReason, resp1.ToolCalls)
	}
	if resp1.ToolCalls[0].ID != "call_t1" || resp1.ToolCalls[0].Name != "run_code" || string(resp1.ToolCalls[0].Arguments) != `{"code":"6*7"}` {
		t.Fatalf("Turn 1 unexpected tool call: %+v", resp1.ToolCalls[0])
	}

	assistantMsg := resp1.Message()

	// Cross-protocol filtering MUST strip encrypted_content and fc_t1 metadata while keeping readable content & tool call.
	forAnthropic := assistantMsg.FilterForProtocol(ProtocolAnthropic)
	if rawAnth, _ := json.Marshal(forAnthropic); strings.Contains(string(rawAnth), encTurn1) || strings.Contains(string(rawAnth), "fc_t1") {
		t.Fatalf("FilterForProtocol(anthropic) leaked Responses provider payloads: %s", rawAnth)
	}
	if forAnthropic.ThinkingContent() != "Compute via JS." || forAnthropic.TextContent() != "Running code." || len(forAnthropic.ToolCalls()) != 1 {
		t.Fatalf("FilterForProtocol(anthropic) lost portable content: %+v", forAnthropic)
	}
	stripped := assistantMsg.StripProviderPayloads()
	if rawStripped, _ := json.Marshal(stripped); strings.Contains(string(rawStripped), encTurn1) || strings.Contains(string(rawStripped), "fc_t1") {
		t.Fatalf("StripProviderPayloads leaked provider payloads: %s", rawStripped)
	}

	// Inject foreign Anthropic payloads into history to prove openai-responses never replays cross-protocol blobs.
	assistantWithForeign := assistantMsg.Clone()
	assistantWithForeign.Blocks = append(assistantWithForeign.Blocks,
		ProviderBlock(ProtocolAnthropic, "redacted_thinking", json.RawMessage(`{"type":"redacted_thinking","data":"`+foreignSecret+`"}`)),
		ThinkingContentBlock("foreign thought", "sig_foreign", ProtocolAnthropic),
		// Malformed same-protocol provider block whose type mismatches kind must also be ignored.
		ProviderBlock(ProtocolOpenAIResponses, "reasoning", json.RawMessage(`{"type":"wrong_type","encrypted_content":"bad"}`)),
	)

	resp2, err := client.Stream(context.Background(), Request{
		Messages: []Message{
			userMsg,
			assistantWithForeign,
			ToolResultMessage("call_t1", "run_code", "42", false),
		},
		Tools: []ToolDef{{Name: "run_code"}},
	}, nil)
	if err != nil {
		t.Fatalf("Turn 2 failed: %v", err)
	}
	if resp2.Content != "The answer is 42." || resp2.StopReason != StopReasonEndTurn {
		t.Fatalf("Turn 2 unexpected resp: %+v", resp2)
	}

	recs := handler.Recorded()
	if len(recs) != 2 {
		t.Fatalf("expected 2 HTTP requests, got %d", len(recs))
	}
	turn2Body := string(recs[1].Body)
	if strings.Contains(turn2Body, foreignSecret) || strings.Contains(turn2Body, "sig_foreign") || strings.Contains(turn2Body, "wrong_type") {
		t.Fatalf("Turn 2 leaked foreign or invalid provider payload: %s", turn2Body)
	}

	var sent2 struct {
		Store   *bool            `json:"store"`
		Include []string         `json:"include"`
		Input   []map[string]any `json:"input"`
	}
	if err := json.Unmarshal(recs[1].Body, &sent2); err != nil {
		t.Fatalf("unmarshal Turn 2 body: %v", err)
	}
	if sent2.Store == nil || *sent2.Store {
		t.Fatalf("Turn 2 expected explicit store=false, got %v", sent2.Store)
	}
	if len(sent2.Include) != 1 || sent2.Include[0] != "reasoning.encrypted_content" {
		t.Fatalf("Turn 2 include = %v, want [reasoning.encrypted_content]", sent2.Include)
	}
	if len(sent2.Input) != 5 {
		t.Fatalf("Turn 2 input item count = %d, want 5; body=%s", len(sent2.Input), turn2Body)
	}
	// 0: user message
	if sent2.Input[0]["type"] != "message" || sent2.Input[0]["role"] != "user" {
		t.Fatalf("input[0] = %+v, want user message", sent2.Input[0])
	}
	// 1: exact reasoning item with id + encrypted_content
	if sent2.Input[1]["type"] != "reasoning" || sent2.Input[1]["id"] != "rs_t1" || sent2.Input[1]["encrypted_content"] != encTurn1 {
		t.Fatalf("input[1] = %+v, want faithful reasoning item with encrypted_content", sent2.Input[1])
	}
	// 2: assistant text message
	if sent2.Input[2]["type"] != "message" || sent2.Input[2]["role"] != "assistant" {
		t.Fatalf("input[2] = %+v, want assistant message", sent2.Input[2])
	}
	// 3: function_call with correlated id (fc_t1) and call_id (call_t1)
	if sent2.Input[3]["type"] != "function_call" || sent2.Input[3]["id"] != "fc_t1" || sent2.Input[3]["call_id"] != "call_t1" || sent2.Input[3]["name"] != "run_code" || sent2.Input[3]["arguments"] != `{"code":"6*7"}` {
		t.Fatalf("input[3] = %+v, want correlated function_call item", sent2.Input[3])
	}
	// 4: function_call_output matching call_id
	if sent2.Input[4]["type"] != "function_call_output" || sent2.Input[4]["call_id"] != "call_t1" || sent2.Input[4]["output"] != "42" {
		t.Fatalf("input[4] = %+v, want function_call_output", sent2.Input[4])
	}

	t.Run("encrypted_content and phase only in response.completed with no summary, restart recovery, and model switch isolation", func(t *testing.T) {
		const encCompletedOnly = "enc_only_in_response_completed_blob"
		srvHandler := NewMockHandler(
			// Turn 1: reasoning (empty summary, encrypted_content ONLY in response.completed),
			// commentary assistant message with phase, and function_call — all delivered via response.completed.output.
			MockStep{
				Chunks: []MockChunk{
					{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_comp_1","model":"gpt-5.3-codex","status":"completed","output":[{"id":"rs_comp_1","type":"reasoning","status":"completed","summary":[],"encrypted_content":"` + encCompletedOnly + `"},{"id":"msg_comp_1","type":"message","role":"assistant","status":"completed","phase":"commentary","content":[{"type":"output_text","text":"Checking workspace."}]},{"id":"fc_comp_1","type":"function_call","status":"completed","call_id":"call_comp_1","name":"run_code","arguments":"{\"code\":\"2+2\"}"}],"usage":{"input_tokens":90,"output_tokens":35,"total_tokens":125}}}`},
				},
			},
			// Turn 2 (after restart recovery on same reasoning model): returns final_answer.
			MockStep{
				Chunks: []MockChunk{
					{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_comp_2","model":"gpt-5.3-codex","status":"completed","output":[{"id":"msg_comp_2","type":"message","role":"assistant","status":"completed","phase":"final_answer","content":[{"type":"output_text","text":"4"}]}]}}`},
				},
			},
			// Turn 3 (model switch to non-reasoning gpt-4o): must drop incompatible reasoning + phase state.
			MockStep{
				Chunks: []MockChunk{
					{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_comp_3","model":"gpt-4o","status":"completed","output":[{"id":"msg_comp_3","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"switched ok"}]}]}}`},
				},
			},
		)

		c1, srv := newOpenAIResponsesTestClient(t, srvHandler, "gpt-5.3-codex", "sk-resp-restart")
		u1 := TextMessage(RoleUser, "What is 2+2?")
		r1, err := c1.Stream(context.Background(), Request{
			Messages: []Message{u1},
			Tools:    []ToolDef{{Name: "run_code"}},
		}, func(ev Event) error {
			rawEv, _ := json.Marshal(ev)
			if strings.Contains(string(rawEv), encCompletedOnly) || strings.Contains(string(rawEv), "commentary") {
				t.Errorf("provider-private state leaked into public event: %s", rawEv)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Turn 1 failed: %v", err)
		}
		if r1.Thinking != "" || r1.Content != "Checking workspace." || len(r1.ToolCalls) != 1 || r1.ToolCalls[0].ID != "call_comp_1" {
			t.Fatalf("unexpected Turn 1 response: thinking=%q content=%q calls=%+v", r1.Thinking, r1.Content, r1.ToolCalls)
		}

		// Cross-protocol filtering strips encrypted_content, phase message_meta, and function_call_meta.
		for _, target := range []Protocol{ProtocolAnthropic, ProtocolOpenAI} {
			filtered := r1.Message().FilterForProtocol(target)
			rawFiltered, _ := json.Marshal(filtered)
			if strings.Contains(string(rawFiltered), encCompletedOnly) || strings.Contains(string(rawFiltered), "commentary") || strings.Contains(string(rawFiltered), "fc_comp_1") {
				t.Fatalf("FilterForProtocol(%s) leaked Responses state: %s", target, rawFiltered)
			}
		}

		// Persist full history to JSON and reload in a brand-new client (restart recovery).
		persisted, err := json.Marshal([]Message{
			u1,
			r1.Message(),
			ToolResultMessage("call_comp_1", "run_code", "4", false),
		})
		if err != nil {
			t.Fatalf("marshal persisted history: %v", err)
		}
		var reloaded []Message
		if err := json.Unmarshal(persisted, &reloaded); err != nil {
			t.Fatalf("unmarshal persisted history: %v", err)
		}

		cRestarted, err := NewClient(Config{
			Protocol: ProtocolOpenAIResponses,
			BaseURL:  srv.URL,
			Model:    "gpt-5.3-codex",
			APIKey:   NewSecret("sk-resp-restart"),
		}, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient (restarted): %v", err)
		}

		r2, err := cRestarted.Stream(context.Background(), Request{
			Messages: reloaded,
			Tools:    []ToolDef{{Name: "run_code"}},
		}, nil)
		if err != nil {
			t.Fatalf("Turn 2 (restarted) failed: %v", err)
		}
		if r2.Content != "4" {
			t.Fatalf("Turn 2 content = %q, want 4", r2.Content)
		}

		// Model switch to reasoning-unsupported gpt-4o using the same persisted history.
		r3, err := cRestarted.Stream(context.Background(), Request{
			Model:    "gpt-4o",
			Messages: reloaded,
			Tools:    []ToolDef{{Name: "run_code"}},
		}, nil)
		if err != nil {
			t.Fatalf("Turn 3 (model switch to gpt-4o) failed: %v", err)
		}
		if r3.Content != "switched ok" {
			t.Fatalf("Turn 3 content = %q, want switched ok", r3.Content)
		}

		allRecs := srvHandler.Recorded()
		if len(allRecs) != 3 {
			t.Fatalf("recorded %d requests, want 3", len(allRecs))
		}

		// Inspect Turn 2 actual request JSON: store=false, inline encrypted reasoning, phase=commentary, correlated fc_comp_1.
		var req2 struct {
			Store   *bool            `json:"store"`
			Include []string         `json:"include"`
			Input   []map[string]any `json:"input"`
		}
		if err := json.Unmarshal(allRecs[1].Body, &req2); err != nil {
			t.Fatalf("unmarshal Turn 2: %v", err)
		}
		if req2.Store == nil || *req2.Store {
			t.Fatalf("Turn 2 store = %v, want false", req2.Store)
		}
		if len(req2.Include) != 1 || req2.Include[0] != "reasoning.encrypted_content" {
			t.Fatalf("Turn 2 include = %v, want [reasoning.encrypted_content]", req2.Include)
		}
		if len(req2.Input) != 5 {
			t.Fatalf("Turn 2 input count = %d, want 5; body=%s", len(req2.Input), allRecs[1].Body)
		}
		if req2.Input[1]["type"] != "reasoning" || req2.Input[1]["id"] != "rs_comp_1" || req2.Input[1]["encrypted_content"] != encCompletedOnly {
			t.Fatalf("Turn 2 input[1] = %+v, want inline reasoning item with encrypted_content", req2.Input[1])
		}
		if req2.Input[2]["type"] != "message" || req2.Input[2]["role"] != "assistant" || req2.Input[2]["phase"] != "commentary" {
			t.Fatalf("Turn 2 input[2] = %+v, want assistant message preserving phase=commentary", req2.Input[2])
		}
		if req2.Input[3]["type"] != "function_call" || req2.Input[3]["id"] != "fc_comp_1" || req2.Input[3]["call_id"] != "call_comp_1" {
			t.Fatalf("Turn 2 input[3] = %+v, want correlated function_call", req2.Input[3])
		}

		// Inspect Turn 3 (gpt-4o) actual request JSON: incompatible reasoning + phase dropped, portable content preserved.
		req3Body := string(allRecs[2].Body)
		if strings.Contains(req3Body, encCompletedOnly) || strings.Contains(req3Body, "rs_comp_1") || strings.Contains(req3Body, `"phase"`) {
			t.Fatalf("Turn 3 (gpt-4o) carried incompatible reasoning/phase state: %s", req3Body)
		}
		var req3 struct {
			Store     *bool            `json:"store"`
			Include   []string         `json:"include"`
			Reasoning map[string]any   `json:"reasoning"`
			Input     []map[string]any `json:"input"`
		}
		if err := json.Unmarshal(allRecs[2].Body, &req3); err != nil {
			t.Fatalf("unmarshal Turn 3: %v", err)
		}
		if req3.Store == nil || *req3.Store || len(req3.Include) != 0 || req3.Reasoning != nil {
			t.Fatalf("Turn 3 (gpt-4o) unexpected store/include/reasoning: %+v", req3)
		}
		if len(req3.Input) != 4 {
			t.Fatalf("Turn 3 (gpt-4o) input count = %d, want 4 (user, assistant, function_call, function_call_output); body=%s", len(req3.Input), req3Body)
		}
	})

	t.Run("encrypted_content and phase in output_item.done with empty text and custom -chat model ID reasoning bridge", func(t *testing.T) {
		const encDoneOnly = "enc_only_in_output_item_done_no_summary"
		srvHandler := NewMockHandler(
			MockStep{
				Chunks: []MockChunk{
					{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"rs_d1","type":"reasoning","status":"in_progress","summary":[]}}`},
					{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"rs_d1","type":"reasoning","status":"completed","summary":[],"encrypted_content":"` + encDoneOnly + `"}}`},
					// Empty text message item must not produce a bogus empty assistant message on Turn 2.
					{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":1,"item":{"id":"msg_empty","type":"message","role":"assistant","status":"completed","phase":"commentary","content":[{"type":"output_text","text":""}]}}`},
					{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":2,"item":{"id":"msg_d1","type":"message","role":"assistant","status":"completed","phase":"commentary","content":[{"type":"output_text","text":"Working"}]}}`},
					{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":3,"item":{"id":"fc_d1","type":"function_call","status":"completed","call_id":"call_d1","name":"run_code","arguments":"{\"code\":\"1\"}"}}`},
					{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_d1","model":"custom-chat-reasoner","status":"completed"}}`},
				},
			},
			MockStep{
				Chunks: []MockChunk{
					{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_d2","model":"custom-chat-reasoner","status":"completed","output":[{"id":"msg_d2","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok"}]}]}}`},
				},
			},
		)

		// Model name contains "-chat" which Fantasy v0.48.6's built-in regex classifies
		// as non-reasoning; Doro's protocol-boundary bridge must still send reasoning + include.
		cCustom, _ := newOpenAIResponsesTestClient(t, srvHandler, "custom-chat-reasoner", "sk-resp-custom-chat")
		u := TextMessage(RoleUser, "run")
		r1, err := cCustom.Stream(context.Background(), Request{
			Effort:   EffortHigh,
			Messages: []Message{u},
		}, nil)
		if err != nil {
			t.Fatalf("Turn 1 failed: %v", err)
		}
		if r1.Thinking != "" || r1.Content != "Working" || len(r1.ToolCalls) != 1 {
			t.Fatalf("unexpected Turn 1: thinking=%q content=%q calls=%+v", r1.Thinking, r1.Content, r1.ToolCalls)
		}

		if _, err := cCustom.Stream(context.Background(), Request{
			Effort: EffortHigh,
			Messages: []Message{
				u,
				r1.Message(),
				ToolResultMessage("call_d1", "run_code", "1", false),
			},
		}, nil); err != nil {
			t.Fatalf("Turn 2 failed: %v", err)
		}

		allRecs := srvHandler.Recorded()
		var sent1, sent2 openAIResponsesRequest
		_ = json.Unmarshal(allRecs[0].Body, &sent1)
		_ = json.Unmarshal(allRecs[1].Body, &sent2)
		if sent1.Store == nil || *sent1.Store || sent1.Reasoning == nil || sent1.Reasoning.Effort != "high" ||
			len(sent1.Include) != 1 || sent1.Include[0] != "reasoning.encrypted_content" {
			t.Fatalf("custom -chat model Turn 1 missing store=false/reasoning/include: %+v", sent1)
		}
		if sent2.Store == nil || *sent2.Store || len(sent2.Input) != 5 {
			t.Fatalf("Turn 2 expected store=false and 5 input items (empty text message omitted), got %d: %s", len(sent2.Input), allRecs[1].Body)
		}
		if !strings.Contains(string(allRecs[1].Body), encDoneOnly) || !strings.Contains(string(allRecs[1].Body), `"phase":"commentary"`) {
			t.Fatalf("Turn 2 missing replayed encrypted_content or phase: %s", allRecs[1].Body)
		}
	})
}

func TestOpenAIResponsesEncryptedReasoningOnlyWithoutSummary(t *testing.T) {
	const encOnly = "enc_without_summary_blob"

	handler := NewMockHandler(
		MockStep{
			Chunks: []MockChunk{
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"rs_nosum","type":"reasoning","status":"in_progress","summary":[]}}`},
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"rs_nosum","type":"reasoning","status":"completed","summary":[],"encrypted_content":"` + encOnly + `"}}`},
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_1","type":"function_call","status":"in_progress","call_id":"call_1","name":"run_code","arguments":""}}`},
				// Non-fragmented tool call delivered via arguments.done only.
				{Event: "response.function_call_arguments.done", Data: `{"type":"response.function_call_arguments.done","item_id":"fc_1","output_index":1,"arguments":"{\"code\":\"1\"}"}`},
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":1,"item":{"id":"fc_1","type":"function_call","status":"completed","call_id":"call_1","name":"run_code","arguments":"{\"code\":\"1\"}"}}`},
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_ns","model":"gpt-5","status":"completed"}}`},
			},
		},
		MockStep{
			Chunks: []MockChunk{
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_ns2","model":"gpt-5","status":"completed","output":[{"id":"msg_2","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"done"}]}]}}`},
			},
		},
	)

	client, _ := newOpenAIResponsesTestClient(t, handler, "gpt-5", "sk-resp-nosum")
	resp1, err := client.Stream(context.Background(), Request{
		Messages: []Message{TextMessage(RoleUser, "go")},
	}, nil)
	if err != nil {
		t.Fatalf("Turn 1 failed: %v", err)
	}
	if resp1.Thinking != "" {
		t.Fatalf("expected empty Thinking when no summary was emitted, got %q", resp1.Thinking)
	}
	if len(resp1.Message().ProviderPayloadsFor(ProtocolOpenAIResponses)) < 1 {
		t.Fatalf("expected encrypted reasoning ProviderPayload preserved even with empty summary")
	}

	resp2, err := client.Stream(context.Background(), Request{
		Messages: []Message{
			TextMessage(RoleUser, "go"),
			resp1.Message(),
			ToolResultMessage("call_1", "run_code", "1", false),
		},
	}, nil)
	if err != nil {
		t.Fatalf("Turn 2 failed: %v", err)
	}
	if resp2.Content != "done" {
		t.Fatalf("Turn 2 content = %q, want %q (backfilled from response.completed.output)", resp2.Content, "done")
	}

	recs := handler.Recorded()
	if !strings.Contains(string(recs[1].Body), encOnly) {
		t.Fatalf("Turn 2 did not replay encrypted_content-only reasoning item: %s", recs[1].Body)
	}
}

func TestOpenAIResponsesFragmentedInterleavedFunctionCallsAndCallIDCorrelation(t *testing.T) {
	handler := NewMockHandler(MockStep{
		Chunks: []MockChunk{
			{Event: "response.created", Data: `{"type":"response.created","response":{"id":"resp_multi","model":"gpt-5","status":"in_progress"}}`},
			// Add 3 function calls out of output_index order (0, 2, 1) with distinct item_id vs call_id.
			{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_zero","type":"function_call","status":"in_progress","call_id":"call_0","name":"run_code","arguments":""}}`},
			{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":2,"item":{"id":"fc_two","type":"function_call","status":"in_progress","call_id":"call_2","name":"run_code","arguments":""}}`},
			{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_one","type":"function_call","status":"in_progress","call_id":"call_1","name":"run_code","arguments":""}}`},
			// Interleaved argument deltas referencing ONLY item_id (some without output_index).
			{Event: "response.function_call_arguments.delta", Data: `{"type":"response.function_call_arguments.delta","item_id":"fc_zero","delta":"{\"code\":"}`},
			{Event: "response.function_call_arguments.delta", Data: `{"type":"response.function_call_arguments.delta","item_id":"fc_two","delta":"{\"code\":\"3\"}"}`},
			{Event: "response.function_call_arguments.delta", Data: `{"type":"response.function_call_arguments.delta","item_id":"fc_one","delta":"{\"code\":\"2"}`},
			{Event: "response.function_call_arguments.delta", Data: `{"type":"response.function_call_arguments.delta","item_id":"fc_zero","delta":"\"1\"}"}`},
			{Event: "response.function_call_arguments.delta", Data: `{"type":"response.function_call_arguments.delta","item_id":"fc_one","delta":"\"}"}`},
			{Event: "response.function_call_arguments.done", Data: `{"type":"response.function_call_arguments.done","item_id":"fc_zero","arguments":"{\"code\":\"1\"}"}`},
			{Event: "response.function_call_arguments.done", Data: `{"type":"response.function_call_arguments.done","item_id":"fc_one","arguments":"{\"code\":\"2\"}"}`},
			{Event: "response.function_call_arguments.done", Data: `{"type":"response.function_call_arguments.done","item_id":"fc_two","arguments":"{\"code\":\"3\"}"}`},
			{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_zero","type":"function_call","status":"completed","call_id":"call_0","name":"run_code","arguments":"{\"code\":\"1\"}"}}`},
			{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":1,"item":{"id":"fc_one","type":"function_call","status":"completed","call_id":"call_1","name":"run_code","arguments":"{\"code\":\"2\"}"}}`},
			{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":2,"item":{"id":"fc_two","type":"function_call","status":"completed","call_id":"call_2","name":"run_code","arguments":"{\"code\":\"3\"}"}}`},
			{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_multi","model":"gpt-5","status":"completed","usage":{"input_tokens":60,"output_tokens":30}}}`},
		},
	})

	client, _ := newOpenAIResponsesTestClient(t, handler, "gpt-5", "sk-resp-interleaved")

	var (
		deltaEvents []Event
		readyEvents []Event
	)
	resp, err := client.Stream(context.Background(), Request{
		Messages: []Message{TextMessage(RoleUser, "run 3")},
	}, func(ev Event) error {
		switch ev.Type {
		case EventToolCallDelta:
			if len(readyEvents) > 0 {
				t.Errorf("received EventToolCallDelta after EventToolCallReady")
			}
			// Every delta must correlate to call_id, never leaking fc_* as ToolCallID.
			if !strings.HasPrefix(ev.ToolCallID, "call_") {
				t.Errorf("EventToolCallDelta ToolCallID = %q, want call_* correlated ID", ev.ToolCallID)
			}
			deltaEvents = append(deltaEvents, ev)
		case EventToolCallReady:
			readyEvents = append(readyEvents, ev)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	if len(deltaEvents) != 8 { // 3 added + 5 argument deltas
		t.Fatalf("deltaEvents = %d, want 8", len(deltaEvents))
	}
	if len(readyEvents) != 3 {
		t.Fatalf("readyEvents = %d, want 3", len(readyEvents))
	}
	wantIDs := []string{"call_0", "call_1", "call_2"}
	wantArgs := []string{`{"code":"1"}`, `{"code":"2"}`, `{"code":"3"}`}
	for i := range wantIDs {
		if readyEvents[i].ToolCall.ID != wantIDs[i] || string(readyEvents[i].ToolCall.Arguments) != wantArgs[i] {
			t.Fatalf("readyEvents[%d] = %+v, want id=%s args=%s", i, readyEvents[i].ToolCall, wantIDs[i], wantArgs[i])
		}
		if resp.ToolCalls[i].ID != wantIDs[i] || string(resp.ToolCalls[i].Arguments) != wantArgs[i] {
			t.Fatalf("resp.ToolCalls[%d] = %+v, want id=%s args=%s", i, resp.ToolCalls[i], wantIDs[i], wantArgs[i])
		}
	}
	if resp.StopReason != StopReasonToolUse {
		t.Fatalf("StopReason = %q, want %q", resp.StopReason, StopReasonToolUse)
	}
	if resp.Usage.TotalTokens != nil || resp.Usage.CacheReadTokens != nil || resp.Usage.ReasoningTokens != nil {
		t.Fatalf("omitted usage fields must stay nil, got %+v", resp.Usage)
	}
}

func TestOpenAIResponsesIncompleteFailedCanceledAndMalformedToolCalls(t *testing.T) {
	const secret = "sk-resp-secret-redact-999"

	t.Run("incomplete max_output_tokens on text succeeds with StopReasonMaxTokens", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"msg_inc","type":"message","role":"assistant","status":"in_progress","content":[]}}`},
				{Event: "response.output_text.delta", Data: `{"type":"response.output_text.delta","item_id":"msg_inc","output_index":0,"content_index":0,"delta":"partial answer"}`},
				{Event: "response.incomplete", Data: `{"type":"response.incomplete","response":{"id":"resp_inc","model":"gpt-5","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":50,"output_tokens":100}}}`},
			},
		})
		client, _ := newOpenAIResponsesTestClient(t, handler, "gpt-5", secret)
		var doneCount int
		resp, err := client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "long")}}, func(ev Event) error {
			if ev.Type == EventDone {
				doneCount++
			}
			return nil
		})
		if err != nil {
			t.Fatalf("incomplete text should return Response with StopReasonMaxTokens, got err: %v", err)
		}
		if resp.StopReason != StopReasonMaxTokens || resp.Content != "partial answer" || doneCount != 1 {
			t.Fatalf("unexpected incomplete resp: stop=%q content=%q doneCount=%d", resp.StopReason, resp.Content, doneCount)
		}
	})

	t.Run("incomplete content_filter maps to StopReasonOther", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "response.incomplete", Data: `{"type":"response.incomplete","response":{"id":"resp_cf","model":"gpt-5","status":"incomplete","incomplete_details":{"reason":"content_filter"}}}`},
			},
		})
		client, _ := newOpenAIResponsesTestClient(t, handler, "gpt-5", secret)
		resp, err := client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "x")}}, nil)
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		if resp.StopReason != StopReasonOther {
			t.Fatalf("StopReason = %q, want %q", resp.StopReason, StopReasonOther)
		}
	})

	t.Run("incomplete truncated function_call rejects atomically", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_ok","type":"function_call","status":"in_progress","call_id":"call_ok","name":"run_code","arguments":""}}`},
				{Event: "response.function_call_arguments.delta", Data: `{"type":"response.function_call_arguments.delta","item_id":"fc_ok","output_index":0,"delta":"{\"code\":\"1\"}"}`},
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_ok","type":"function_call","status":"completed","call_id":"call_ok","name":"run_code","arguments":"{\"code\":\"1\"}"}}`},
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_bad","type":"function_call","status":"in_progress","call_id":"call_bad","name":"run_code","arguments":""}}`},
				{Event: "response.function_call_arguments.delta", Data: `{"type":"response.function_call_arguments.delta","item_id":"fc_bad","output_index":1,"delta":"{\"code\":"}`},
				{Event: "response.incomplete", Data: `{"type":"response.incomplete","response":{"id":"resp_inc_fc","model":"gpt-5","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}}`},
			},
		})
		client, _ := newOpenAIResponsesTestClient(t, handler, "gpt-5", secret)
		var readyCount, doneCount int
		_, err := client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "run")}}, func(ev Event) error {
			if ev.Type == EventToolCallReady {
				readyCount++
			}
			if ev.Type == EventDone {
				doneCount++
			}
			return nil
		})
		if err == nil || ErrorKindOf(err) != ErrKindInvalidToolArgs || IsRetryableError(err) {
			t.Fatalf("expected non-retryable ErrKindInvalidToolArgs, got %v", err)
		}
		if readyCount != 0 || doneCount != 0 {
			t.Fatalf("expected 0 ready and 0 done events, got ready=%d done=%d", readyCount, doneCount)
		}
	})

	t.Run("malformed JSON on completed function_call emits zero ToolCallReady", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_0","type":"function_call","status":"in_progress","call_id":"call_0","name":"run_code","arguments":""}}`},
				{Event: "response.function_call_arguments.delta", Data: `{"type":"response.function_call_arguments.delta","item_id":"fc_0","output_index":0,"delta":"{\"code\":\"1\"}"}`},
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_0","type":"function_call","status":"completed","call_id":"call_0","name":"run_code","arguments":"{\"code\":\"1\"}"}}`},
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_1","type":"function_call","status":"in_progress","call_id":"call_1","name":"run_code","arguments":""}}`},
				{Event: "response.function_call_arguments.delta", Data: `{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":1,"delta":"not-json"}`},
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":1,"item":{"id":"fc_1","type":"function_call","status":"completed","call_id":"call_1","name":"run_code","arguments":"not-json"}}`},
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_badjson","model":"gpt-5","status":"completed"}}`},
			},
		})
		client, _ := newOpenAIResponsesTestClient(t, handler, "gpt-5", secret)
		var readyCount int
		_, err := client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "run")}}, func(ev Event) error {
			if ev.Type == EventToolCallReady {
				readyCount++
			}
			return nil
		})
		if err == nil || ErrorKindOf(err) != ErrKindInvalidToolArgs || readyCount != 0 {
			t.Fatalf("expected ErrKindInvalidToolArgs with 0 readyCount, got err=%v ready=%d", err, readyCount)
		}
	})

	t.Run("response.failed classification, usage emission, and redaction", func(t *testing.T) {
		failedCases := []struct {
			name      string
			code      string
			wantKind  ErrorKind
			retryable bool
		}{
			{"rate_limit_exceeded", "rate_limit_exceeded", ErrKindRateLimit, true},
			{"server_error", "server_error", ErrKindServer, true},
			{"context_length_exceeded", "context_length_exceeded", ErrKindBadRequest, false},
			{"authentication_error", "authentication_error", ErrKindAuth, false},
		}
		for _, tc := range failedCases {
			t.Run(tc.name, func(t *testing.T) {
				handler := NewMockHandler(MockStep{
					Headers: map[string]string{"x-request-id": "req_fail_1"},
					Chunks: []MockChunk{
						{Event: "response.failed", Data: `{"type":"response.failed","response":{"id":"resp_f","model":"gpt-5","status":"failed","error":{"code":"` + tc.code + `","message":"boom for Bearer ` + secret + `"},"usage":{"input_tokens":25,"output_tokens":5}}}`},
					},
				})
				client, _ := newOpenAIResponsesTestClient(t, handler, "gpt-5", secret)
				var sawUsage bool
				_, err := client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "hi")}}, func(ev Event) error {
					if ev.Type == EventUsage && ev.Usage != nil && ev.Usage.InputTokens != nil && *ev.Usage.InputTokens == 25 {
						sawUsage = true
					}
					return nil
				})
				if err == nil {
					t.Fatalf("expected error")
				}
				if ErrorKindOf(err) != tc.wantKind || IsRetryableError(err) != tc.retryable {
					t.Fatalf("got kind=%q retryable=%v, want %q/%v (err=%v)", ErrorKindOf(err), IsRetryableError(err), tc.wantKind, tc.retryable, err)
				}
				if !sawUsage {
					t.Fatalf("expected usage from response.failed to be emitted before returning error")
				}
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("error leaked secret: %v", err)
				}
				var apiErr *APIError
				if !errors.As(err, &apiErr) || apiErr.RequestID != "req_fail_1" {
					t.Fatalf("expected RequestID req_fail_1, got %+v", apiErr)
				}
			})
		}
	})

	t.Run("response.cancelled returns ErrKindCanceled", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "response.cancelled", Data: `{"type":"response.cancelled","response":{"id":"resp_can","model":"gpt-5","status":"cancelled"}}`},
			},
		})
		client, _ := newOpenAIResponsesTestClient(t, handler, "gpt-5", secret)
		_, err := client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "hi")}}, nil)
		if err == nil || ErrorKindOf(err) != ErrKindCanceled || IsRetryableError(err) {
			t.Fatalf("expected non-retryable ErrKindCanceled, got %v", err)
		}
	})

	t.Run("top-level SSE error event and HTTP 429/401/200-json errors", func(t *testing.T) {
		handler := NewMockHandler(
			// 1: top-level flat SSE error
			MockStep{
				Chunks: []MockChunk{
					{Event: "error", Data: `{"type":"error","code":"rate_limit_exceeded","message":"slow down ` + secret + `"}`},
				},
			},
			// 2: HTTP 429 with Retry-After
			MockStep{
				StatusCode: http.StatusTooManyRequests,
				Headers:    map[string]string{"Retry-After": "9", "x-request-id": "req_429"},
				Body:       `{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"throttled ` + secret + `"}}`,
			},
			// 3: HTTP 401
			MockStep{
				StatusCode: http.StatusUnauthorized,
				Body:       `{"error":{"type":"authentication_error","code":"invalid_api_key","message":"bad key ` + secret + `"}}`,
			},
			// 4: HTTP 200 application/json error envelope
			MockStep{
				StatusCode:  http.StatusOK,
				ContentType: "application/json",
				Body:        `{"error":{"code":"invalid_prompt","message":"bad prompt ` + secret + `"}}`,
			},
		)
		client, _ := newOpenAIResponsesTestClient(t, handler, "gpt-5", secret)

		// 1
		_, err := client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "1")}}, nil)
		if ErrorKindOf(err) != ErrKindRateLimit || !IsRetryableError(err) || strings.Contains(err.Error(), secret) {
			t.Fatalf("step 1 unexpected err: %v", err)
		}
		// 2
		_, err = client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "2")}}, nil)
		if ErrorKindOf(err) != ErrKindRateLimit || RetryAfterOf(err) != 9*time.Second || strings.Contains(err.Error(), secret) {
			t.Fatalf("step 2 unexpected err: %v", err)
		}
		// 3
		_, err = client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "3")}}, nil)
		if ErrorKindOf(err) != ErrKindAuth || IsRetryableError(err) || strings.Contains(err.Error(), secret) {
			t.Fatalf("step 3 unexpected err: %v", err)
		}
		// 4
		_, err = client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "4")}}, nil)
		if ErrorKindOf(err) != ErrKindBadRequest || IsRetryableError(err) || strings.Contains(err.Error(), secret) {
			t.Fatalf("step 4 unexpected err: %v", err)
		}
	})

	t.Run("SSE error event api_error and transient gateway disconnect", func(t *testing.T) {
		handler := NewMockHandler(
			MockStep{
				Chunks: []MockChunk{
					{Event: "error", Data: `{"type":"error","code":"api_error","message":"Remote magpie: connection lost mid-reply (http2: client connection lost)"}`},
				},
			},
			MockStep{
				Chunks: []MockChunk{
					{Event: "error", Data: `{"type":"error","code":"gateway_error","message":"Remote magpie: connection lost mid-reply (wsarecv: connection reset)"}`},
				},
			},
			MockStep{
				Chunks: []MockChunk{
					{Event: "error", Data: `{"type":"error","code":"invalid_request_error","message":"connection lost field rejected"}`},
				},
			},
			MockStep{
				Chunks: []MockChunk{
					{Event: "response.output_text.delta", Data: `{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"partial"}`},
					{Event: "error", Data: `{"type":"api_error","message":"Remote magpie: connection lost mid-reply"}`},
					{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_1","model":"gpt-5","status":"completed"}}`},
				},
			},
			MockStep{
				Chunks: []MockChunk{
					{Event: "error", Data: `Remote magpie: connection lost mid-reply (http2: client connection lost)`},
				},
			},
			MockStep{
				Chunks: []MockChunk{
					{Data: `{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"partial"}`},
					{Data: `{"type":"api_error","message":"Remote magpie: connection lost mid-reply"}`},
					{Data: `{"type":"response.completed","response":{"id":"resp_1","model":"gpt-5","status":"completed"}}`},
				},
			},
			MockStep{
				Chunks: []MockChunk{
					{Data: `{"type":"gateway_error","reason":"Remote magpie: connection lost mid-reply"}`},
					{Data: `{"type":"response.completed","response":{"id":"resp_1","model":"gpt-5","status":"completed"}}`},
				},
			},
			MockStep{
				Chunks: []MockChunk{
					{Data: `{"error":"Remote magpie: connection lost mid-reply"}`},
					{Data: `{"type":"response.completed","response":{"id":"resp_1","model":"gpt-5","status":"completed"}}`},
				},
			},
		)
		client, _ := newOpenAIResponsesTestClient(t, handler, "gpt-5", secret)

		_, err := client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "1")}}, nil)
		if ErrorKindOf(err) != ErrKindServer || !IsRetryableError(err) {
			t.Fatalf("api_error unexpected err: kind=%q retryable=%v err=%v", ErrorKindOf(err), IsRetryableError(err), err)
		}
		_, err = client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "2")}}, nil)
		if ErrorKindOf(err) != ErrKindStream || !IsRetryableError(err) {
			t.Fatalf("transient gateway_error unexpected err: kind=%q retryable=%v err=%v", ErrorKindOf(err), IsRetryableError(err), err)
		}
		_, err = client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "3")}}, nil)
		if ErrorKindOf(err) != ErrKindBadRequest || IsRetryableError(err) {
			t.Fatalf("invalid_request_error unexpected err: kind=%q retryable=%v err=%v", ErrorKindOf(err), IsRetryableError(err), err)
		}
		_, err = client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "4")}}, nil)
		if ErrorKindOf(err) != ErrKindServer || !IsRetryableError(err) {
			t.Fatalf("flat event:error with api_error type unexpected err: kind=%q retryable=%v err=%v", ErrorKindOf(err), IsRetryableError(err), err)
		}
		_, err = client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "5")}}, nil)
		if ErrorKindOf(err) != ErrKindStream || !IsRetryableError(err) {
			t.Fatalf("plain-text event:error unexpected err: kind=%q retryable=%v err=%v", ErrorKindOf(err), IsRetryableError(err), err)
		}
		_, err = client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "6")}}, nil)
		if ErrorKindOf(err) != ErrKindServer || !IsRetryableError(err) {
			t.Fatalf("data-only flat api_error unexpected err: kind=%q retryable=%v err=%v", ErrorKindOf(err), IsRetryableError(err), err)
		}
		_, err = client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "7")}}, nil)
		if ErrorKindOf(err) != ErrKindStream || !IsRetryableError(err) {
			t.Fatalf("data-only gateway_error with reason unexpected err: kind=%q retryable=%v err=%v", ErrorKindOf(err), IsRetryableError(err), err)
		}
		_, err = client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "8")}}, nil)
		if ErrorKindOf(err) != ErrKindStream || !IsRetryableError(err) {
			t.Fatalf("data-only string error unexpected err: kind=%q retryable=%v err=%v", ErrorKindOf(err), IsRetryableError(err), err)
		}
	})
}

func TestOpenAIResponsesMissingUsageStaysNilAndZeroPreserved(t *testing.T) {
	handler := NewMockHandler(
		// 1: No usage at all.
		MockStep{
			Chunks: []MockChunk{
				{Event: "response.output_text.delta", Data: `{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"plain"}`},
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_nu","model":"gpt-5","status":"completed"}}`},
			},
		},
		// 2: Explicit zero cached_tokens and reasoning_tokens preserved as non-nil *0.
		MockStep{
			Chunks: []MockChunk{
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_z","model":"gpt-5","status":"completed","output":[{"id":"msg_2","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"zero"}]}],"usage":{"input_tokens":10,"input_tokens_details":{"cached_tokens":0},"output_tokens":5,"output_tokens_details":{"reasoning_tokens":0}}}}`},
			},
		},
	)
	client, _ := newOpenAIResponsesTestClient(t, handler, "gpt-5", "sk-resp-usage")

	resp1, err := client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "1")}}, nil)
	if err != nil {
		t.Fatalf("Stream 1 failed: %v", err)
	}
	if !resp1.Usage.IsEmpty() {
		t.Fatalf("missing usage fields must remain nil, got %+v", resp1.Usage)
	}

	resp2, err := client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "2")}}, nil)
	if err != nil {
		t.Fatalf("Stream 2 failed: %v", err)
	}
	if resp2.Usage.CacheReadTokens == nil || *resp2.Usage.CacheReadTokens != 0 ||
		resp2.Usage.ReasoningTokens == nil || *resp2.Usage.ReasoningTokens != 0 ||
		resp2.Usage.TotalTokens != nil || resp2.Usage.CacheWriteTokens != nil {
		t.Fatalf("unexpected zero-vs-nil usage: %+v", resp2.Usage)
	}

	t.Run("duplicate terminal events do not double-count usage or duplicate output", func(t *testing.T) {
		dupHandler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"rs_dup","type":"reasoning","status":"in_progress","summary":[]}}`},
				// reasoning_summary_part.added must NOT inject a spurious leading "\n".
				{Event: "response.reasoning_summary_part.added", Data: `{"type":"response.reasoning_summary_part.added","item_id":"rs_dup","output_index":0,"summary_index":0,"part":{"type":"summary_text","text":""}}`},
				{Event: "response.reasoning_summary_text.delta", Data: `{"type":"response.reasoning_summary_text.delta","item_id":"rs_dup","output_index":0,"summary_index":0,"delta":"Exact thought"}`},
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"rs_dup","type":"reasoning","status":"completed","summary":[{"type":"summary_text","text":"Exact thought"}]}}`},
				{Event: "response.output_text.delta", Data: `{"type":"response.output_text.delta","item_id":"msg_dup","output_index":1,"content_index":0,"delta":"hi"}`},
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_dup","model":"gpt-5","status":"completed","usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":40},"output_tokens":20,"output_tokens_details":{"reasoning_tokens":10},"total_tokens":120}}}`},
				// Duplicate terminal event with inflated numbers and extra output must be ignored.
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_dup","model":"gpt-5","status":"completed","output":[{"id":"msg_dup2","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"duplicate"}]}],"usage":{"input_tokens":999,"input_tokens_details":{"cached_tokens":500},"output_tokens":888,"total_tokens":1887}}}`},
			},
		})
		dupClient, _ := newOpenAIResponsesTestClient(t, dupHandler, "gpt-5", "sk-resp-dup")
		var usageEvents, doneEvents int
		resp, err := dupClient.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "dup")}}, func(ev Event) error {
			switch ev.Type {
			case EventUsage:
				usageEvents++
			case EventDone:
				doneEvents++
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		if resp.Thinking != "Exact thought" {
			t.Fatalf("Thinking = %q, want %q (no spurious leading newline)", resp.Thinking, "Exact thought")
		}
		if resp.Content != "hi" {
			t.Fatalf("Content = %q, want %q", resp.Content, "hi")
		}
		if usageEvents != 1 || doneEvents != 1 {
			t.Fatalf("usageEvents=%d doneEvents=%d, want 1/1", usageEvents, doneEvents)
		}
		if resp.Usage.InputTokens == nil || *resp.Usage.InputTokens != 100 ||
			resp.Usage.CacheReadTokens == nil || *resp.Usage.CacheReadTokens != 40 ||
			resp.Usage.OutputTokens == nil || *resp.Usage.OutputTokens != 20 ||
			resp.Usage.ReasoningTokens == nil || *resp.Usage.ReasoningTokens != 10 ||
			resp.Usage.TotalTokens == nil || *resp.Usage.TotalTokens != 120 {
			t.Fatalf("duplicate terminal contaminated usage: %+v", resp.Usage)
		}
		if ctxIn := resp.Usage.ContextInputTokens(ProtocolOpenAIResponses); ctxIn == nil || *ctxIn != 100 {
			t.Fatalf("ContextInputTokens = %v, want 100", ctxIn)
		}
		if effTot := resp.Usage.EffectiveTotalTokens(ProtocolOpenAIResponses); effTot == nil || *effTot != 120 {
			t.Fatalf("EffectiveTotalTokens = %v, want 120", effTot)
		}
	})

	t.Run("single-prefix BaseURL resolution and zero hidden SDK retries", func(t *testing.T) {
		okStep := MockStep{
			Chunks: []MockChunk{
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_ep","model":"gpt-5","status":"completed","output":[{"id":"msg_ep","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok"}]}]}}`},
			},
		}
		prefixCases := []struct {
			suffix   string
			wantPath string
		}{
			{"", "/v1/responses"},
			{"/v1", "/v1/responses"},
			{"/v1/responses", "/v1/responses"},
			{"/responses", "/responses"},
			{"/custom/gw", "/custom/gw/v1/responses"},
			{"/custom/gw/v1", "/custom/gw/v1/responses"},
			{"/custom/gw/responses", "/custom/gw/responses"},
		}
		for _, tc := range prefixCases {
			h := NewMockHandler(okStep)
			srv := httptest.NewServer(h)
			c, err := NewClient(Config{
				Protocol: ProtocolOpenAIResponses,
				BaseURL:  srv.URL + tc.suffix,
				Model:    "gpt-5",
				APIKey:   NewSecret("sk-resp-prefix"),
			}, WithHTTPClient(srv.Client()))
			if err != nil {
				srv.Close()
				t.Fatalf("NewClient(%q): %v", tc.suffix, err)
			}
			_, err = c.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "hi")}}, nil)
			srv.Close()
			if err != nil {
				t.Fatalf("Stream(%q): %v", tc.suffix, err)
			}
			recs := h.Recorded()
			if len(recs) != 1 || recs[0].Path != tc.wantPath {
				t.Fatalf("suffix %q: got path=%q count=%d, want %q/1", tc.suffix, recs[0].Path, len(recs), tc.wantPath)
			}
		}

		for _, status := range []int{http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusServiceUnavailable} {
			h := NewMockHandler(MockStep{
				StatusCode: status,
				Body:       `{"error":{"type":"server_error","message":"busy"}}`,
			})
			c, _ := newOpenAIResponsesTestClient(t, h, "gpt-5", "sk-resp-no-retry")
			if _, err := c.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "hi")}}, nil); err == nil {
				t.Fatalf("expected error for HTTP %d", status)
			}
			if got := len(h.Recorded()); got != 1 {
				t.Fatalf("HTTP %d triggered %d requests, want exactly 1 (zero hidden SDK retries)", status, got)
			}
		}
	})

	t.Run("top-level null error field and keep-alive post-completed stream do not fail or hang", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			_, _ = w.Write([]byte("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"error\":null,\"item_id\":\"msg_ka\",\"output_index\":0,\"content_index\":0,\"delta\":\"hello\"}\n\n"))
			_, _ = w.Write([]byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"error\":null,\"response\":{\"id\":\"resp_ka\",\"model\":\"gpt-5\",\"status\":\"completed\",\"usage\":{\"input_tokens\":12,\"output_tokens\":3}}}\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
			// Simulate a keep-alive proxy holding the connection open after response.completed.
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}))
		defer srv.Close()

		c, err := NewClient(Config{
			Protocol: ProtocolOpenAIResponses,
			BaseURL:  srv.URL,
			Model:    "gpt-5",
			APIKey:   NewSecret("sk-resp-ka"),
		}, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		start := time.Now()
		resp, err := c.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "hi")}}, nil)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("Stream failed on null-error / keep-alive stream: %v", err)
		}
		if resp.Content != "hello" || resp.Usage.InputTokens == nil || *resp.Usage.InputTokens != 12 {
			t.Fatalf("unexpected response: content=%q usage=%+v", resp.Content, resp.Usage)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("keep-alive stream hung for %s after response.completed", elapsed)
		}
	})

	t.Run("incomplete terminal with already-completed function_call rejects atomically with zero ToolCallReady", func(t *testing.T) {
		incHandler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_done","type":"function_call","status":"in_progress","call_id":"call_done","name":"run_code","arguments":""}}`},
				{Event: "response.function_call_arguments.delta", Data: `{"type":"response.function_call_arguments.delta","item_id":"fc_done","output_index":0,"delta":"{\"code\":\"1\"}"}`},
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_done","type":"function_call","status":"completed","call_id":"call_done","name":"run_code","arguments":"{\"code\":\"1\"}"}}`},
				{Event: "response.incomplete", Data: `{"type":"response.incomplete","response":{"id":"resp_inc_done","model":"gpt-5","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}}`},
			},
		})
		incClient, _ := newOpenAIResponsesTestClient(t, incHandler, "gpt-5", "sk-resp-inc-done")
		var readyCount int
		_, err := incClient.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "run")}}, func(ev Event) error {
			if ev.Type == EventToolCallReady {
				readyCount++
			}
			return nil
		})
		if err == nil || ErrorKindOf(err) != ErrKindInvalidToolArgs || readyCount != 0 {
			t.Fatalf("expected ErrKindInvalidToolArgs with 0 ToolCallReady on response.incomplete, got err=%v ready=%d", err, readyCount)
		}
	})

	t.Run("abnormal response.completed status/error/incomplete_details, in_progress item.status, and keep-alive response.cancelled gate tools", func(t *testing.T) {
		gateCases := []struct {
			name     string
			chunks   []MockChunk
			wantKind ErrorKind
		}{
			{
				name: "response.completed with non-null response.error",
				chunks: []MockChunk{
					{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_e","type":"function_call","status":"completed","call_id":"call_e","name":"run_code","arguments":"{\"code\":\"1\"}"}}`},
					{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_err","model":"gpt-5","status":"completed","error":{"code":"server_error","message":"upstream failed"}}}`},
				},
				wantKind: ErrKindServer,
			},
			{
				name: "response.completed with non-empty incomplete_details.reason",
				chunks: []MockChunk{
					{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_r","type":"function_call","status":"completed","call_id":"call_r","name":"run_code","arguments":"{\"code\":\"1\"}"}}`},
					{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_r","model":"gpt-5","status":"completed","incomplete_details":{"reason":"turn_detected"}}}`},
				},
				wantKind: ErrKindInvalidToolArgs,
			},
			{
				name: "response.completed with response.status incomplete",
				chunks: []MockChunk{
					{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_si","type":"function_call","status":"completed","call_id":"call_si","name":"run_code","arguments":"{\"code\":\"1\"}"}}`},
					{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_si","model":"gpt-5","status":"incomplete"}}`},
				},
				wantKind: ErrKindInvalidToolArgs,
			},
			{
				name: "output_item.done function_call with status in_progress",
				chunks: []MockChunk{
					{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_ip","type":"function_call","status":"in_progress","call_id":"call_ip","name":"run_code","arguments":""}}`},
					{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_ip","type":"function_call","status":"in_progress","call_id":"call_ip","name":"run_code","arguments":"{\"code\":\"1\"}"}}`},
					{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_ip","model":"gpt-5","status":"completed"}}`},
				},
				wantKind: ErrKindInvalidToolArgs,
			},
			{
				name: "response.completed.output function_call with status in_progress",
				chunks: []MockChunk{
					{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_ip2","model":"gpt-5","status":"completed","output":[{"id":"fc_ip2","type":"function_call","status":"in_progress","call_id":"call_ip2","name":"run_code","arguments":"{\"code\":\"1\"}"}]}}`},
				},
				wantKind: ErrKindInvalidToolArgs,
			},
		}
		for _, tc := range gateCases {
			t.Run(tc.name, func(t *testing.T) {
				h := NewMockHandler(MockStep{Chunks: tc.chunks})
				c, _ := newOpenAIResponsesTestClient(t, h, "gpt-5", "sk-resp-gate")
				var readyCount int
				_, err := c.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "run")}}, func(ev Event) error {
					if ev.Type == EventToolCallReady {
						readyCount++
					}
					return nil
				})
				if err == nil || ErrorKindOf(err) != tc.wantKind || readyCount != 0 {
					t.Fatalf("%s: got err=%v (kind=%q) ready=%d, want kind=%q ready=0", tc.name, err, ErrorKindOf(err), readyCount, tc.wantKind)
				}
			})
		}

		// response.cancelled on a keep-alive connection must flush usage, emit 0 ToolCallReady, and return promptly.
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			_, _ = w.Write([]byte("event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"id\":\"fc_can\",\"type\":\"function_call\",\"status\":\"completed\",\"call_id\":\"call_can\",\"name\":\"run_code\",\"arguments\":\"{\\\"code\\\":\\\"1\\\"}\"}}\n\n"))
			_, _ = w.Write([]byte("event: response.cancelled\ndata: {\"type\":\"response.cancelled\",\"response\":{\"id\":\"resp_can_ka\",\"model\":\"gpt-5\",\"status\":\"cancelled\",\"usage\":{\"input_tokens\":33,\"output_tokens\":7}}}\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}))
		defer srv.Close()

		cCan, err := NewClient(Config{
			Protocol: ProtocolOpenAIResponses,
			BaseURL:  srv.URL,
			Model:    "gpt-5",
			APIKey:   NewSecret("sk-resp-can-ka"),
		}, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		var sawUsage bool
		var readyCount int
		start := time.Now()
		_, err = cCan.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "run")}}, func(ev Event) error {
			if ev.Type == EventUsage && ev.Usage != nil && ev.Usage.InputTokens != nil && *ev.Usage.InputTokens == 33 {
				sawUsage = true
			}
			if ev.Type == EventToolCallReady {
				readyCount++
			}
			return nil
		})
		elapsed := time.Since(start)
		if err == nil || ErrorKindOf(err) != ErrKindCanceled || !errors.Is(err, context.Canceled) {
			t.Fatalf("expected ErrKindCanceled wrapping context.Canceled, got %v", err)
		}
		if !sawUsage || readyCount != 0 || elapsed > 2*time.Second {
			t.Fatalf("response.cancelled keep-alive mismatch: sawUsage=%v ready=%d elapsed=%s", sawUsage, readyCount, elapsed)
		}
	})

	t.Run("ambient SDK env vars do not leak headers into Responses requests", func(t *testing.T) {
		t.Setenv("OPENAI_ORG_ID", "org-ambient-leak")
		t.Setenv("OPENAI_PROJECT_ID", "proj-ambient-leak")
		t.Setenv("OPENAI_API_KEY", "sk-ambient-wrong")
		t.Setenv("OPENAI_CUSTOM_HEADERS", "X-Ambient-Leak: leaked\n")

		var gotAuth, gotOrg, gotProj, gotCustom string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuth = r.Header.Get("Authorization")
			gotOrg = r.Header.Get("Openai-Organization")
			gotProj = r.Header.Get("Openai-Project")
			gotCustom = r.Header.Get("X-Ambient-Leak")
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_env\",\"model\":\"gpt-5\",\"status\":\"completed\",\"output\":[{\"id\":\"msg_e\",\"type\":\"message\",\"role\":\"assistant\",\"status\":\"completed\",\"content\":[{\"type\":\"output_text\",\"text\":\"isolated\"}]}]}}\n\n"))
		}))
		defer srv.Close()

		c, err := NewClient(Config{
			Protocol: ProtocolOpenAIResponses,
			BaseURL:  srv.URL,
			Model:    "gpt-5",
			APIKey:   NewSecret("sk-explicit-responses-key"),
		}, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		resp, err := c.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "hi")}}, nil)
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		if resp.Content != "isolated" {
			t.Fatalf("Content = %q, want isolated", resp.Content)
		}
		if gotAuth != "Bearer sk-explicit-responses-key" || gotOrg != "" || gotProj != "" || gotCustom != "" {
			t.Fatalf("ambient headers leaked: auth=%q org=%q proj=%q custom=%q", gotAuth, gotOrg, gotProj, gotCustom)
		}
	})

	t.Run("negative part/output indices, huge reasoning index, and item/index/call_id collisions fail non-transiently", func(t *testing.T) {
		completedTail := MockChunk{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_guard_tail","model":"gpt-5","status":"completed"}}`}
		cases := []struct {
			name   string
			chunks []MockChunk
		}{
			{
				name: "negative summary_index",
				chunks: []MockChunk{
					{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"rs_neg","type":"reasoning","status":"in_progress","summary":[]}}`},
					{Event: "response.reasoning_summary_text.delta", Data: `{"type":"response.reasoning_summary_text.delta","item_id":"rs_neg","output_index":0,"summary_index":-1,"delta":"boom"}`},
					completedTail,
				},
			},
			{
				name: "negative content_index on reasoning_text",
				chunks: []MockChunk{
					{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"rs_neg2","type":"reasoning","status":"in_progress","summary":[]}}`},
					{Event: "response.reasoning_text.delta", Data: `{"type":"response.reasoning_text.delta","item_id":"rs_neg2","output_index":0,"content_index":-1,"delta":"boom"}`},
					completedTail,
				},
			},
			{
				name: "negative output_index",
				chunks: []MockChunk{
					{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":-1,"item":{"id":"msg_neg","type":"message","role":"assistant","status":"in_progress","content":[]}}`},
					completedTail,
				},
			},
			{
				name: "duplicate call_id across distinct function_call items",
				chunks: []MockChunk{
					{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","status":"in_progress","call_id":"call_dup","name":"run_code","arguments":""}}`},
					{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_2","type":"function_call","status":"in_progress","call_id":"call_dup","name":"run_code","arguments":""}}`},
					completedTail,
				},
			},
			{
				name: "conflicting item_id and output_index on function_call_arguments.delta",
				chunks: []MockChunk{
					{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_idx0","type":"function_call","status":"in_progress","call_id":"call_idx0","name":"run_code","arguments":""}}`},
					{Event: "response.function_call_arguments.delta", Data: `{"type":"response.function_call_arguments.delta","item_id":"fc_idx0","output_index":1,"delta":"{\"code\":\"bad\"}"}`},
					completedTail,
				},
			},
			{
				name: "late output_index binding cannot collide with occupied index",
				chunks: []MockChunk{
					{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","item":{"id":"fc_unidx","type":"function_call","status":"in_progress","call_id":"call_unidx","name":"run_code","arguments":""}}`},
					{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_occ","type":"function_call","status":"in_progress","call_id":"call_occ","name":"run_code","arguments":""}}`},
					{Event: "response.function_call_arguments.delta", Data: `{"type":"response.function_call_arguments.delta","item_id":"fc_unidx","output_index":0,"delta":"{\"code\":\"1\"}"}`},
					completedTail,
				},
			},
			{
				name: "same item_id changing call_id is rejected",
				chunks: []MockChunk{
					{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_mut","type":"function_call","status":"in_progress","call_id":"call_first","name":"run_code","arguments":""}}`},
					{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_mut","type":"function_call","status":"completed","call_id":"call_second","name":"run_code","arguments":"{\"code\":\"1\"}"}}`},
					completedTail,
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				h := NewMockHandler(MockStep{Chunks: tc.chunks})
				c, _ := newOpenAIResponsesTestClient(t, h, "gpt-5", "sk-resp-guard")
				_, err := c.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "hi")}}, nil)
				var apiErr *APIError
				if err == nil || ErrorKindOf(err) != ErrKindStream || !errors.As(err, &apiErr) || apiErr.Transient {
					t.Fatalf("%s: expected non-transient ErrKindStream, got %v (apiErr=%+v)", tc.name, err, apiErr)
				}
			})
		}

		// Large positive reasoning content_index must not OOM Fantasy's slice growth loop.
		hLarge := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"rs_big","type":"reasoning","status":"in_progress","summary":[]}}`},
				{Event: "response.reasoning_text.delta", Data: `{"type":"response.reasoning_text.delta","item_id":"rs_big","output_index":0,"content_index":100000000,"delta":"safe"}`},
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_big","model":"gpt-5","status":"completed"}}`},
			},
		})
		cLarge, _ := newOpenAIResponsesTestClient(t, hLarge, "gpt-5", "sk-resp-large")
		resp, err := cLarge.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "hi")}}, nil)
		if err != nil || resp.Thinking != "safe" {
			t.Fatalf("large content_index stream failed: resp=%+v err=%v", resp, err)
		}

		// Replaying a reasoning ProviderPayload that omitted "summary" must normalize "summary": [].
		hNorm := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_norm","model":"gpt-5","status":"completed","output":[{"id":"msg_n","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok"}]}]}}`},
			},
		})
		cNorm, _ := newOpenAIResponsesTestClient(t, hNorm, "gpt-5", "sk-resp-norm")
		if _, err := cNorm.Stream(context.Background(), Request{
			Messages: []Message{
				TextMessage(RoleUser, "hi"),
				BlocksMessage(RoleAssistant,
					ProviderBlock(ProtocolOpenAIResponses, "reasoning", json.RawMessage(`{"id":"rs_nosum_field","type":"reasoning","encrypted_content":"enc_no_sum_key"}`)),
					TextBlock("prior"),
				),
				TextMessage(RoleUser, "next"),
			},
		}, nil); err != nil {
			t.Fatalf("Stream with omitted summary reasoning item failed: %v", err)
		}
		var sentNorm struct {
			Input []map[string]any `json:"input"`
		}
		if err := json.Unmarshal(hNorm.Recorded()[0].Body, &sentNorm); err != nil {
			t.Fatalf("unmarshal norm body: %v", err)
		}
		sum, ok := sentNorm.Input[1]["summary"].([]any)
		if !ok || len(sum) != 0 {
			t.Fatalf("replayed reasoning item missing normalized empty summary array: %+v", sentNorm.Input[1])
		}
	})

	t.Run("WithCapabilitiesResolver override enables reasoning on gpt-4-prefixed custom model", func(t *testing.T) {
		ovHandler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_ov","model":"gpt-4-custom-reasoner","status":"completed","output":[{"id":"msg_ov","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok"}]}]}}`},
			},
		})
		srv := httptest.NewServer(ovHandler)
		defer srv.Close()

		c, err := NewClient(Config{
			Protocol: ProtocolOpenAIResponses,
			BaseURL:  srv.URL,
			Model:    "gpt-4-custom-reasoner",
			APIKey:   NewSecret("sk-resp-ov"),
		}, WithHTTPClient(srv.Client()), WithCapabilitiesResolver(func(model string) Capabilities {
			if model == "gpt-4-custom-reasoner" {
				return Capabilities{Reasoning: CapabilitySupported}
			}
			return Capabilities{}
		}))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		if _, err := c.Stream(context.Background(), Request{
			Effort:   EffortMedium,
			Messages: []Message{TextMessage(RoleUser, "think")},
		}, nil); err != nil {
			t.Fatalf("Stream: %v", err)
		}
		var sent openAIResponsesRequest
		if err := json.Unmarshal(ovHandler.Recorded()[0].Body, &sent); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if sent.Store == nil || *sent.Store || sent.Reasoning == nil || sent.Reasoning.Effort != "medium" ||
			len(sent.Include) != 1 || sent.Include[0] != "reasoning.encrypted_content" {
			t.Fatalf("gpt-4-custom-reasoner with Reasoning override missing store=false/reasoning/include: %+v", sent)
		}
	})

	t.Run("all three clients scope capabilities by CatalogProvider and BaseURL without arbitrary relay prefix stripping", func(t *testing.T) {
		schema, err := CompileOutputSchema("scoped", []byte(`{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"],"additionalProperties":false}`))
		if err != nil {
			t.Fatalf("CompileOutputSchema: %v", err)
		}

		// 1. OpenAI Responses: custom-vendor + gpt-4o + EffortHigh succeeds at Stream time;
		//    my-relay/gpt-4o + OutputSchema uses prompt fallback rather than native text.format.
		respHandler := NewMockHandler(
			MockStep{Chunks: []MockChunk{{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"r_cv","model":"gpt-4o","status":"completed","output":[{"id":"m1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok"}]}]}}`}}},
			MockStep{Chunks: []MockChunk{{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"r_rel","model":"my-relay/gpt-4o","status":"completed","output":[{"id":"m2","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"{\"ok\":true}"}]}]}}`}}},
		)
		respSrv := httptest.NewServer(respHandler)
		defer respSrv.Close()
		cRespCustom, err := NewClient(Config{
			Protocol:        ProtocolOpenAIResponses,
			CatalogProvider: "custom-vendor",
			BaseURL:         respSrv.URL,
			Model:           "gpt-4o",
			APIKey:          NewSecret("sk-scoped-resp"),
			Effort:          EffortHigh,
		}, WithHTTPClient(respSrv.Client()))
		if err != nil {
			t.Fatalf("NewClient(responses custom-vendor gpt-4o): %v", err)
		}
		if _, err := cRespCustom.Stream(context.Background(), Request{
			Messages: []Message{TextMessage(RoleUser, "hi")},
		}, nil); err != nil {
			t.Fatalf("Responses Stream(custom-vendor gpt-4o EffortHigh) failed: %v", err)
		}
		cRespRelay, err := NewClient(Config{
			Protocol: ProtocolOpenAIResponses,
			BaseURL:  respSrv.URL,
			Model:    "my-relay/gpt-4o",
			APIKey:   NewSecret("sk-scoped-resp"),
		}, WithHTTPClient(respSrv.Client()))
		if err != nil {
			t.Fatalf("NewClient(responses relay): %v", err)
		}
		if _, err := cRespRelay.Stream(context.Background(), Request{
			Messages:     []Message{TextMessage(RoleUser, "hi")},
			OutputSchema: schema,
		}, nil); err != nil {
			t.Fatalf("Responses Stream(my-relay/gpt-4o) failed: %v", err)
		}
		var sentRelayResp openAIResponsesRequest
		_ = json.Unmarshal(respHandler.Recorded()[1].Body, &sentRelayResp)
		if sentRelayResp.Text != nil || !strings.Contains(sentRelayResp.Instructions, "[Output Schema Requirement]") {
			t.Fatalf("my-relay/gpt-4o unexpectedly enabled native text.format: %s", respHandler.Recorded()[1].Body)
		}

		// 2. OpenAI Chat: custom-vendor + gpt-4o + EffortHigh succeeds at Stream time;
		//    my-relay/gpt-4o + OutputSchema uses prompt fallback rather than native response_format.
		chatHandler := NewMockHandler(
			MockStep{Chunks: []MockChunk{
				{Data: `{"id":"c1","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`},
				{Data: `[DONE]`},
			}},
			MockStep{Chunks: []MockChunk{
				{Data: `{"id":"c2","model":"my-relay/gpt-4o","choices":[{"index":0,"delta":{"content":"{\"ok\":true}"},"finish_reason":"stop"}]}`},
				{Data: `[DONE]`},
			}},
		)
		chatSrv := httptest.NewServer(chatHandler)
		defer chatSrv.Close()
		cChatCustom, err := NewClient(Config{
			Protocol:        ProtocolOpenAI,
			CatalogProvider: "custom-vendor",
			BaseURL:         chatSrv.URL,
			Model:           "gpt-4o",
			APIKey:          NewSecret("sk-scoped-chat"),
			Effort:          EffortHigh,
		}, WithHTTPClient(chatSrv.Client()))
		if err != nil {
			t.Fatalf("NewClient(openai custom-vendor gpt-4o): %v", err)
		}
		if _, err := cChatCustom.Stream(context.Background(), Request{
			Messages: []Message{TextMessage(RoleUser, "hi")},
		}, nil); err != nil {
			t.Fatalf("OpenAI Chat Stream(custom-vendor gpt-4o EffortHigh) failed: %v", err)
		}
		cChatRelay, err := NewClient(Config{
			Protocol: ProtocolOpenAI,
			BaseURL:  chatSrv.URL,
			Model:    "my-relay/gpt-4o",
			APIKey:   NewSecret("sk-scoped-chat"),
		}, WithHTTPClient(chatSrv.Client()))
		if err != nil {
			t.Fatalf("NewClient(openai relay): %v", err)
		}
		if _, err := cChatRelay.Stream(context.Background(), Request{
			Messages:     []Message{TextMessage(RoleUser, "hi")},
			OutputSchema: schema,
		}, nil); err != nil {
			t.Fatalf("OpenAI Chat Stream(my-relay/gpt-4o) failed: %v", err)
		}
		if strings.Contains(string(chatHandler.Recorded()[1].Body), `"response_format"`) {
			t.Fatalf("my-relay/gpt-4o unexpectedly enabled native response_format: %s", chatHandler.Recorded()[1].Body)
		}

		// 3. Anthropic: custom-vendor + claude-3-5-sonnet-20241022 + EffortHigh succeeds at Stream time;
		//    my-relay/claude-sonnet-4-6 + OutputSchema uses prompt fallback rather than output_config.format.
		anthHandler := NewMockHandler(
			MockStep{Chunks: []MockChunk{
				{Event: "message_start", Data: `{"type":"message_start","message":{"id":"m1","model":"claude-3-5-sonnet-20241022","usage":{"input_tokens":5,"output_tokens":1}}}`},
				{Event: "message_delta", Data: `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`},
				{Event: "message_stop", Data: `{"type":"message_stop"}`},
			}},
			MockStep{Chunks: []MockChunk{
				{Event: "message_start", Data: `{"type":"message_start","message":{"id":"m2","model":"my-relay/claude-sonnet-4-6","usage":{"input_tokens":5,"output_tokens":1}}}`},
				{Event: "message_delta", Data: `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`},
				{Event: "message_stop", Data: `{"type":"message_stop"}`},
			}},
		)
		anthSrv := httptest.NewServer(anthHandler)
		defer anthSrv.Close()
		cAnthCustom, err := NewClient(Config{
			Protocol:        ProtocolAnthropic,
			CatalogProvider: "custom-vendor",
			BaseURL:         anthSrv.URL,
			Model:           "claude-3-5-sonnet-20241022",
			APIKey:          NewSecret("sk-scoped-anth"),
			Effort:          EffortHigh,
		}, WithHTTPClient(anthSrv.Client()))
		if err != nil {
			t.Fatalf("NewClient(anthropic custom-vendor claude-3-5): %v", err)
		}
		if _, err := cAnthCustom.Stream(context.Background(), Request{
			Messages: []Message{TextMessage(RoleUser, "hi")},
		}, nil); err != nil {
			t.Fatalf("Anthropic Stream(custom-vendor claude-3-5 EffortHigh) failed: %v", err)
		}
		cAnthRelay, err := NewClient(Config{
			Protocol: ProtocolAnthropic,
			BaseURL:  anthSrv.URL,
			Model:    "my-relay/claude-sonnet-4-6",
			APIKey:   NewSecret("sk-scoped-anth"),
		}, WithHTTPClient(anthSrv.Client()))
		if err != nil {
			t.Fatalf("NewClient(anthropic relay): %v", err)
		}
		if _, err := cAnthRelay.Stream(context.Background(), Request{
			Messages:     []Message{TextMessage(RoleUser, "hi")},
			OutputSchema: schema,
		}, nil); err != nil {
			t.Fatalf("Anthropic Stream(my-relay/claude-sonnet-4-6) failed: %v", err)
		}
		if strings.Contains(string(anthHandler.Recorded()[1].Body), `"output_config"`) {
			t.Fatalf("my-relay/claude-sonnet-4-6 unexpectedly enabled native output_config: %s", anthHandler.Recorded()[1].Body)
		}
	})
}

func TestOpenAIResponsesStreamRetryDiscardAndRebuild(t *testing.T) {
	handler := NewMockHandler(
		// Attempt 1: emits partial thinking, partial text, and truncated tool call then EOFs mid-stream.
		MockStep{
			Chunks: []MockChunk{
				{Event: "response.created", Data: `{"type":"response.created","response":{"id":"resp_drop","model":"gpt-5","status":"in_progress"}}`},
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"rs_drop","type":"reasoning","status":"in_progress","summary":[]}}`},
				{Event: "response.reasoning_summary_text.delta", Data: `{"type":"response.reasoning_summary_text.delta","item_id":"rs_drop","output_index":0,"summary_index":0,"delta":"STALE_THINK"}`},
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":1,"item":{"id":"msg_drop","type":"message","status":"in_progress","role":"assistant","content":[]}}`},
				{Event: "response.output_text.delta", Data: `{"type":"response.output_text.delta","item_id":"msg_drop","output_index":1,"content_index":0,"delta":"STALE_TEXT"}`},
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":2,"item":{"id":"fc_drop","type":"function_call","status":"in_progress","call_id":"call_stale","name":"run_code","arguments":""}}`},
				{Event: "response.function_call_arguments.delta", Data: `{"type":"response.function_call_arguments.delta","item_id":"fc_drop","output_index":2,"delta":"{\"code\":\"STALE"}`},
			},
			CloseEarly: true,
		},
		// Attempt 2: clean stream after caller discards attempt 1 buffers and retries.
		MockStep{
			Chunks: []MockChunk{
				{Event: "response.created", Data: `{"type":"response.created","response":{"id":"resp_ok","model":"gpt-5","status":"in_progress"}}`},
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"rs_ok","type":"reasoning","status":"in_progress","summary":[]}}`},
				{Event: "response.reasoning_summary_text.delta", Data: `{"type":"response.reasoning_summary_text.delta","item_id":"rs_ok","output_index":0,"summary_index":0,"delta":"FRESH_THINK"}`},
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"rs_ok","type":"reasoning","status":"completed","summary":[{"type":"summary_text","text":"FRESH_THINK"}],"encrypted_content":"enc_fresh"}}`},
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":1,"item":{"id":"msg_ok","type":"message","status":"in_progress","role":"assistant","content":[]}}`},
				{Event: "response.output_text.delta", Data: `{"type":"response.output_text.delta","item_id":"msg_ok","output_index":1,"content_index":0,"delta":"FRESH_TEXT"}`},
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":1,"item":{"id":"msg_ok","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"FRESH_TEXT"}]}}`},
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":2,"item":{"id":"fc_ok","type":"function_call","status":"in_progress","call_id":"call_fresh","name":"run_code","arguments":""}}`},
				{Event: "response.function_call_arguments.delta", Data: `{"type":"response.function_call_arguments.delta","item_id":"fc_ok","output_index":2,"delta":"{\"code\":\"fresh\"}"}`},
				{Event: "response.function_call_arguments.done", Data: `{"type":"response.function_call_arguments.done","item_id":"fc_ok","output_index":2,"arguments":"{\"code\":\"fresh\"}"}`},
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":2,"item":{"id":"fc_ok","type":"function_call","status":"completed","call_id":"call_fresh","name":"run_code","arguments":"{\"code\":\"fresh\"}"}}`},
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_ok","model":"gpt-5","status":"completed","usage":{"input_tokens":70,"output_tokens":30,"total_tokens":100}}}`},
			},
		},
	)

	client, _ := newOpenAIResponsesTestClient(t, handler, "gpt-5", "sk-resp-retry")
	req := Request{Messages: []Message{TextMessage(RoleUser, "retry me")}}

	// Attempt 1 must fail with retryable transient ErrKindStream and emit zero ready/done events.
	var ready1, done1 int
	_, err := client.Stream(context.Background(), req, func(ev Event) error {
		if ev.Type == EventToolCallReady {
			ready1++
		}
		if ev.Type == EventDone {
			done1++
		}
		return nil
	})
	if err == nil || ErrorKindOf(err) != ErrKindStream || !IsRetryableError(err) {
		t.Fatalf("attempt 1 expected retryable ErrKindStream, got %v", err)
	}
	if ready1 != 0 || done1 != 0 {
		t.Fatalf("attempt 1 emitted ready=%d done=%d, want 0/0", ready1, done1)
	}

	// Attempt 2 rebuilds cleanly with zero stale state from Attempt 1.
	var rebuiltText, rebuiltThink strings.Builder
	var ready2 []Event
	resp, err := client.Stream(context.Background(), req, func(ev Event) error {
		switch ev.Type {
		case EventTextDelta:
			rebuiltText.WriteString(ev.Text)
		case EventThinkingDelta:
			rebuiltThink.WriteString(ev.Thinking)
		case EventToolCallReady:
			ready2 = append(ready2, ev)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("attempt 2 failed: %v", err)
	}
	if resp.Content != "FRESH_TEXT" || rebuiltText.String() != "FRESH_TEXT" {
		t.Fatalf("rebuilt text contaminated: resp=%q stream=%q", resp.Content, rebuiltText.String())
	}
	if resp.Thinking != "FRESH_THINK" || rebuiltThink.String() != "FRESH_THINK" {
		t.Fatalf("rebuilt thinking contaminated: resp=%q stream=%q", resp.Thinking, rebuiltThink.String())
	}
	if len(resp.ToolCalls) != 1 || len(ready2) != 1 || resp.ToolCalls[0].ID != "call_fresh" || string(resp.ToolCalls[0].Arguments) != `{"code":"fresh"}` {
		t.Fatalf("rebuilt tool calls contaminated: resp=%+v ready=%+v", resp.ToolCalls, ready2)
	}
}

func TestOpenAIResponsesContextCancellationMidStream(t *testing.T) {
	handler := NewMockHandler(MockStep{
		Chunks: []MockChunk{
			{Event: "response.output_text.delta", Data: `{"type":"response.output_text.delta","item_id":"msg_c","output_index":0,"content_index":0,"delta":"chunk1"}`},
			{Event: "response.output_text.delta", Data: `{"type":"response.output_text.delta","item_id":"msg_c","output_index":0,"content_index":0,"delta":"never"}`, Delay: 5 * time.Second},
			{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_c","model":"gpt-5","status":"completed"}}`},
		},
	})
	client, _ := newOpenAIResponsesTestClient(t, handler, "gpt-5", "sk-resp-cancel")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	start := time.Now()
	_, err := client.Stream(ctx, Request{
		Messages: []Message{TextMessage(RoleUser, "stream")},
	}, func(ev Event) error {
		if ev.Type == EventTextDelta && ev.Text == "chunk1" {
			cancel()
		}
		return nil
	})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("expected cancellation error")
	}
	if ErrorKindOf(err) != ErrKindCanceled || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled error, got kind=%q err=%v", ErrorKindOf(err), err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("cancellation took too long: %s", elapsed)
	}
}

func TestOpenAIResponsesReviewRegressions(t *testing.T) {
	const secret = "sk-resp-reg-secret-777"

	t.Run("auto-detect rejects non-suffix /v1/responses paths", func(t *testing.T) {
		for _, base := range []string{
			"http://127.0.0.1:8080/v1/responses/tenant",
			"http://127.0.0.1:8080/v1/responses_proxy",
		} {
			got := (Config{Protocol: ProtocolAuto, BaseURL: base, Model: "custom"}).ResolvedProtocol()
			if got == ProtocolOpenAIResponses {
				t.Fatalf("ResolvedProtocol(%q) = %q, must not false-match mid-path /v1/responses", base, got)
			}
		}
	})

	t.Run("buildPayload rejects stop_sequences and empty call_id, omits thinking-only assistant turn, and requests include on unknown models", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_reg","model":"custom-gw","status":"completed","output":[{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok"}]}]}}`},
			},
		})
		client, _ := newOpenAIResponsesTestClient(t, handler, "custom-gw", secret)

		// StopSequences must be rejected rather than silently dropped.
		if _, err := client.Stream(context.Background(), Request{
			Messages:      []Message{TextMessage(RoleUser, "hi")},
			StopSequences: []string{"STOP"},
		}, nil); ErrorKindOf(err) != ErrKindBadRequest {
			t.Fatalf("expected ErrKindBadRequest for StopSequences, got %v", err)
		}

		// Empty ToolCall.ID rejected.
		if _, err := client.Stream(context.Background(), Request{
			Messages: []Message{
				TextMessage(RoleUser, "hi"),
				AssistantMessage("", ToolCall{ID: "", Name: "run_code", Arguments: json.RawMessage(`{"code":"1"}`)}),
			},
		}, nil); ErrorKindOf(err) != ErrKindBadRequest {
			t.Fatalf("expected ErrKindBadRequest for empty ToolCall.ID, got %v", err)
		}

		// Empty ToolResult.ToolCallID rejected.
		if _, err := client.Stream(context.Background(), Request{
			Messages: []Message{
				TextMessage(RoleUser, "hi"),
				ToolResultMessage("", "run_code", "1", false),
			},
		}, nil); ErrorKindOf(err) != ErrKindBadRequest {
			t.Fatalf("expected ErrKindBadRequest for empty ToolResult.ToolCallID, got %v", err)
		}

		// Thinking-only assistant message & unencrypted reasoning BlockProvider are omitted (no empty output_text, no dangling rs_* ID);
		// unknown model under default effort still requests include: ["reasoning.encrypted_content"].
		if _, err := client.Stream(context.Background(), Request{
			Messages: []Message{
				TextMessage(RoleUser, "first"),
				BlocksMessage(RoleAssistant,
					ThinkingContentBlock("only thought", "", ProtocolOpenAIResponses),
					ProviderBlock(ProtocolOpenAIResponses, "reasoning", json.RawMessage(`{"id":"rs_no_enc","type":"reasoning","summary":[{"type":"summary_text","text":"only thought"}]}`)),
				),
				TextMessage(RoleUser, "second"),
			},
		}, nil); err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		recs := handler.Recorded()
		if len(recs) != 1 {
			t.Fatalf("expected 1 HTTP request, got %d", len(recs))
		}
		var sent struct {
			Include []string         `json:"include"`
			Input   []map[string]any `json:"input"`
		}
		if err := json.Unmarshal(recs[0].Body, &sent); err != nil {
			t.Fatalf("unmarshal sent: %v", err)
		}
		if len(sent.Include) != 1 || sent.Include[0] != "reasoning.encrypted_content" {
			t.Fatalf("unknown model default effort include = %v, want [reasoning.encrypted_content]", sent.Include)
		}
		if len(sent.Input) != 2 {
			t.Fatalf("expected 2 user items (thinking-only assistant & unencrypted reasoning omitted), got %d: %s", len(sent.Input), recs[0].Body)
		}
		if strings.Contains(string(recs[0].Body), "rs_no_enc") {
			t.Fatalf("unencrypted reasoning rs_* ID must not be replayed under store:false: %s", recs[0].Body)
		}
	})

	t.Run("unencrypted reasoning output keeps BlockThinking without storing replayable BlockProvider", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"rs_plain","type":"reasoning","status":"in_progress","summary":[]}}`},
				{Event: "response.reasoning_summary_text.delta", Data: `{"type":"response.reasoning_summary_text.delta","item_id":"rs_plain","output_index":0,"summary_index":0,"delta":"plain thought"}`},
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"rs_plain","type":"reasoning","status":"completed","summary":[{"type":"summary_text","text":"plain thought"}]}}`},
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_plain","model":"gpt-5","status":"completed"}}`},
			},
		})
		client, _ := newOpenAIResponsesTestClient(t, handler, "gpt-5", secret)
		resp, err := client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "hi")}}, nil)
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		if resp.Thinking != "plain thought" {
			t.Fatalf("Thinking = %q, want %q", resp.Thinking, "plain thought")
		}
		if len(resp.Message().ProviderPayloadsFor(ProtocolOpenAIResponses)) != 0 {
			t.Fatalf("unencrypted reasoning item must not be stored as replayable ProviderPayload: %+v", resp.Blocks)
		}
	})

	t.Run("response.completed null response fails as ErrKindStream", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "response.completed", Data: `{"type":"response.completed","response":null}`},
			},
		})
		client, _ := newOpenAIResponsesTestClient(t, handler, "gpt-5", secret)
		_, err := client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "hi")}}, nil)
		if ErrorKindOf(err) != ErrKindStream {
			t.Fatalf("expected ErrKindStream for null response, got %v", err)
		}
	})

	t.Run("mismatched item_id does not merge into another item at same output_index", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_a","type":"function_call","status":"in_progress","call_id":"call_a","name":"run_code","arguments":""}}`},
				{Event: "response.function_call_arguments.delta", Data: `{"type":"response.function_call_arguments.delta","item_id":"fc_other","output_index":0,"delta":"{\"code\":\"bad\"}"}`},
			},
		})
		client, _ := newOpenAIResponsesTestClient(t, handler, "gpt-5", secret)
		_, err := client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "hi")}}, nil)
		if ErrorKindOf(err) != ErrKindStream {
			t.Fatalf("expected ErrKindStream for mismatched item_id, got %v", err)
		}
	})

	t.Run("missing output_index does not clobber byIndex and binds when real index arrives", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				// First item arrives without output_index.
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","item":{"id":"fc_second","type":"function_call","status":"in_progress","call_id":"call_2","name":"run_code","arguments":""}}`},
				// Second item explicitly has output_index: 0.
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_first","type":"function_call","status":"in_progress","call_id":"call_1","name":"run_code","arguments":""}}`},
				// Index-only delta for output_index: 0 MUST route to fc_first, not fc_second.
				{Event: "response.function_call_arguments.delta", Data: `{"type":"response.function_call_arguments.delta","output_index":0,"delta":"{\"code\":\"1\"}"}`},
				// Authoritative output_index: 1 later arrives for fc_second.
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":1,"item":{"id":"fc_second","type":"function_call","status":"completed","call_id":"call_2","name":"run_code","arguments":"{\"code\":\"2\"}"}}`},
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_first","type":"function_call","status":"completed","call_id":"call_1","name":"run_code","arguments":"{\"code\":\"1\"}"}}`},
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_idx","model":"gpt-5","status":"completed"}}`},
			},
		})
		client, _ := newOpenAIResponsesTestClient(t, handler, "gpt-5", secret)
		resp, err := client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "hi")}}, nil)
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		if len(resp.ToolCalls) != 2 || resp.ToolCalls[0].ID != "call_1" || string(resp.ToolCalls[0].Arguments) != `{"code":"1"}` ||
			resp.ToolCalls[1].ID != "call_2" || string(resp.ToolCalls[1].Arguments) != `{"code":"2"}` {
			t.Fatalf("unexpected ToolCalls ordering/args: %+v", resp.ToolCalls)
		}
	})

	t.Run("completed output omitting status on function_call and authoritative done arguments win over subset deltas", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_s","type":"function_call","status":"in_progress","call_id":"call_s","name":"run_code","arguments":""}}`},
				// Subset/throttled delta only.
				{Event: "response.function_call_arguments.delta", Data: `{"type":"response.function_call_arguments.delta","item_id":"fc_s","output_index":0,"delta":"{\"code\":"}`},
				// Terminal response.completed provides full arguments and omits status.
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_s","model":"gpt-5","status":"completed","output":[{"id":"fc_s","type":"function_call","call_id":"call_s","name":"run_code","arguments":"{\"code\":\"final\"}"}]}}`},
			},
		})
		client, _ := newOpenAIResponsesTestClient(t, handler, "gpt-5", secret)
		resp, err := client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "hi")}}, nil)
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		if len(resp.ToolCalls) != 1 || string(resp.ToolCalls[0].Arguments) != `{"code":"final"}` {
			t.Fatalf("unexpected ToolCalls: %+v", resp.ToolCalls)
		}
	})

	t.Run("delayed call_id holds deltas and missing call_id is rejected instead of substituting item_id", func(t *testing.T) {
		// Delayed call_id arrives in output_item.done -> all emitted deltas carry call_delayed.
		handlerDelayed := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_delayed","type":"function_call","status":"in_progress","name":"run_code","arguments":""}}`},
				{Event: "response.function_call_arguments.delta", Data: `{"type":"response.function_call_arguments.delta","item_id":"fc_delayed","output_index":0,"delta":"{\"code\":\"ok\"}"}`},
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_delayed","type":"function_call","status":"completed","call_id":"call_delayed","name":"run_code","arguments":"{\"code\":\"ok\"}"}}`},
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_d","model":"gpt-5","status":"completed"}}`},
			},
		})
		clientD, _ := newOpenAIResponsesTestClient(t, handlerDelayed, "gpt-5", secret)
		var deltaIDs []string
		resp, err := clientD.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "hi")}}, func(ev Event) error {
			if ev.Type == EventToolCallDelta {
				deltaIDs = append(deltaIDs, ev.ToolCallID)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("delayed call_id Stream failed: %v", err)
		}
		if len(deltaIDs) != 2 || deltaIDs[0] != "call_delayed" || deltaIDs[1] != "call_delayed" || resp.ToolCalls[0].ID != "call_delayed" {
			t.Fatalf("unexpected delayed call_id deltas=%v calls=%+v", deltaIDs, resp.ToolCalls)
		}

		// Completely missing call_id must fail with ErrKindInvalidToolArgs (never substitute fc_missing).
		handlerMissing := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_missing","type":"function_call","status":"in_progress","name":"run_code","arguments":""}}`},
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_missing","type":"function_call","status":"completed","name":"run_code","arguments":"{\"code\":\"ok\"}"}}`},
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_m","model":"gpt-5","status":"completed"}}`},
			},
		})
		clientM, _ := newOpenAIResponsesTestClient(t, handlerMissing, "gpt-5", secret)
		if _, err := clientM.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "hi")}}, nil); ErrorKindOf(err) != ErrKindInvalidToolArgs {
			t.Fatalf("expected ErrKindInvalidToolArgs for missing call_id, got %v", err)
		}
	})

	t.Run("per-part content backfill and typeless unknown item history round-trip safety", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"msg_parts","type":"message","role":"assistant","status":"in_progress","content":[]}}`},
				// Part 0 streamed via delta; part 1 delivered only on output_item.done.
				{Event: "response.output_text.delta", Data: `{"type":"response.output_text.delta","item_id":"msg_parts","output_index":0,"content_index":0,"delta":"part0 "}`},
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_parts","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"part0 "},{"type":"output_text","text":"part1"}]}}`},
				// Typeless unknown item must not produce invalid Kind=="" BlockProvider.
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":1,"item":{"id":"weird_1"}}`},
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_p","model":"gpt-5","status":"completed"}}`},
			},
		})
		client, _ := newOpenAIResponsesTestClient(t, handler, "gpt-5", secret)
		resp, err := client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "hi")}}, nil)
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		if resp.Content != "part0 part1" {
			t.Fatalf("Content = %q, want %q", resp.Content, "part0 part1")
		}
		// Persisted Message must round-trip cleanly through JSON Unmarshal.
		msgBytes, err := json.Marshal(resp.Message())
		if err != nil {
			t.Fatalf("marshal Message: %v", err)
		}
		var reloaded Message
		if err := json.Unmarshal(msgBytes, &reloaded); err != nil {
			t.Fatalf("reloaded Message failed Unmarshal (invalid BlockProvider leaked): %v (json=%s)", err, msgBytes)
		}
	})

	t.Run("error code takes precedence over generic type, unknown response.failed is retryable, and server cancel wraps context.Canceled", func(t *testing.T) {
		handler := NewMockHandler(
			// 1: 200 JSON with generic type=invalid_request_error + specific code=rate_limit_exceeded -> retryable ErrKindRateLimit.
			MockStep{
				StatusCode:  http.StatusOK,
				ContentType: "application/json",
				Body:        `{"error":{"type":"invalid_request_error","code":"rate_limit_exceeded","message":"quota"}}`,
			},
			// 2: SSE error with generic type=invalid_request_error + specific code=invalid_api_key -> ErrKindAuth.
			MockStep{
				Chunks: []MockChunk{
					{Event: "error", Data: `{"type":"error","error":{"type":"invalid_request_error","code":"invalid_api_key","message":"bad key"}}`},
				},
			},
			// 3: response.failed with unrecognized code -> retryable transient ErrKindStream.
			MockStep{
				Chunks: []MockChunk{
					{Event: "response.failed", Data: `{"type":"response.failed","response":{"id":"resp_u","model":"gpt-5","status":"failed","error":{"code":"upstream_blip","message":"transient"}}}`},
				},
			},
			// 4: response.cancelled wraps context.Canceled.
			MockStep{
				Chunks: []MockChunk{
					{Event: "response.cancelled", Data: `{"type":"response.cancelled","response":{"id":"resp_c","model":"gpt-5","status":"cancelled"}}`},
				},
			},
		)
		client, _ := newOpenAIResponsesTestClient(t, handler, "gpt-5", secret)

		if _, err := client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "1")}}, nil); ErrorKindOf(err) != ErrKindRateLimit || !IsRetryableError(err) {
			t.Fatalf("case 1 expected retryable ErrKindRateLimit, got %v", err)
		}
		if _, err := client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "2")}}, nil); ErrorKindOf(err) != ErrKindAuth || IsRetryableError(err) {
			t.Fatalf("case 2 expected non-retryable ErrKindAuth, got %v", err)
		}
		if _, err := client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "3")}}, nil); ErrorKindOf(err) != ErrKindStream || !IsRetryableError(err) {
			t.Fatalf("case 3 expected retryable transient ErrKindStream, got %v", err)
		}
		if _, err := client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "4")}}, nil); ErrorKindOf(err) != ErrKindCanceled || !errors.Is(err, context.Canceled) {
			t.Fatalf("case 4 expected ErrKindCanceled wrapping context.Canceled, got %v", err)
		}
	})

	t.Run("deferred tool completion honors terminal precedence, gates invalid terminal args, and avoids aborting before response.failed", func(t *testing.T) {
		// 1. Precedence: arguments.delta -> arguments.done -> output_item.done -> response.completed.output (terminal wins for both name and args).
		hPrec := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_p","type":"function_call","status":"in_progress","call_id":"call_p","name":"tool_v0","arguments":""}}`},
				{Event: "response.function_call_arguments.delta", Data: `{"type":"response.function_call_arguments.delta","item_id":"fc_p","output_index":0,"delta":"{\"stage\":\"delta\"}"}`},
				{Event: "response.function_call_arguments.done", Data: `{"type":"response.function_call_arguments.done","item_id":"fc_p","output_index":0,"arguments":"{\"stage\":\"args_done\"}"}`},
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_p","type":"function_call","status":"completed","call_id":"call_p","name":"tool_v1","arguments":"{\"stage\":\"item_done\"}"}}`},
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_p","model":"gpt-5","status":"completed","output":[{"id":"fc_p","type":"function_call","status":"completed","call_id":"call_p","name":"tool_final","arguments":"{\"stage\":\"terminal\"}"}]}}`},
			},
		})
		cPrec, _ := newOpenAIResponsesTestClient(t, hPrec, "gpt-5", secret)
		var readyEvents []Event
		resp, err := cPrec.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "run")}}, func(ev Event) error {
			if ev.Type == EventToolCallReady {
				readyEvents = append(readyEvents, ev)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("precedence Stream failed: %v", err)
		}
		if len(resp.ToolCalls) != 1 || len(readyEvents) != 1 ||
			resp.ToolCalls[0].Name != "tool_final" || string(resp.ToolCalls[0].Arguments) != `{"stage":"terminal"}` ||
			readyEvents[0].ToolCall.Name != "tool_final" || string(readyEvents[0].ToolCall.Arguments) != `{"stage":"terminal"}` {
			t.Fatalf("terminal snapshot did not win: resp=%+v ready=%+v", resp.ToolCalls, readyEvents)
		}

		// 2. Invalid mid-stream output_item.done followed by response.failed must NOT abort early; terminal usage & server error win.
		hFail := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_f","type":"function_call","status":"in_progress","call_id":"call_f","name":"run_code","arguments":""}}`},
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_f","type":"function_call","status":"completed","call_id":"call_f","name":"run_code","arguments":"{\"broken"}}`},
				{Event: "response.failed", Data: `{"type":"response.failed","response":{"id":"resp_fail_late","model":"gpt-5","status":"failed","error":{"code":"server_error","message":"upstream crash"},"usage":{"input_tokens":55,"output_tokens":12}}}`},
			},
		})
		cFail, _ := newOpenAIResponsesTestClient(t, hFail, "gpt-5", secret)
		var sawUsage bool
		var readyCount int
		_, err = cFail.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "run")}}, func(ev Event) error {
			if ev.Type == EventUsage && ev.Usage != nil && ev.Usage.InputTokens != nil && *ev.Usage.InputTokens == 55 {
				sawUsage = true
			}
			if ev.Type == EventToolCallReady {
				readyCount++
			}
			return nil
		})
		if ErrorKindOf(err) != ErrKindServer || !sawUsage || readyCount != 0 {
			t.Fatalf("expected ErrKindServer with terminal usage and 0 ready, got err=%v sawUsage=%v ready=%d", err, sawUsage, readyCount)
		}

		// 3. Valid output_item.done overridden by invalid response.completed.output args must fail with ErrKindInvalidToolArgs, 0 ready, and emit terminal usage.
		hBadTerm := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_bt","type":"function_call","status":"in_progress","call_id":"call_bt","name":"run_code","arguments":""}}`},
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_bt","type":"function_call","status":"completed","call_id":"call_bt","name":"run_code","arguments":"{\"code\":\"ok\"}"}}`},
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_bt","model":"gpt-5","status":"completed","output":[{"id":"fc_bt","type":"function_call","status":"completed","call_id":"call_bt","name":"run_code","arguments":"{\"broken"}],"usage":{"input_tokens":44,"output_tokens":8}}}`},
			},
		})
		cBadTerm, _ := newOpenAIResponsesTestClient(t, hBadTerm, "gpt-5", secret)
		sawUsage = false
		readyCount = 0
		_, err = cBadTerm.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "run")}}, func(ev Event) error {
			if ev.Type == EventUsage && ev.Usage != nil && ev.Usage.InputTokens != nil && *ev.Usage.InputTokens == 44 {
				sawUsage = true
			}
			if ev.Type == EventToolCallReady {
				readyCount++
			}
			return nil
		})
		if ErrorKindOf(err) != ErrKindInvalidToolArgs || !sawUsage || readyCount != 0 {
			t.Fatalf("expected ErrKindInvalidToolArgs with terminal usage and 0 ready, got err=%v sawUsage=%v ready=%d", err, sawUsage, readyCount)
		}
	})

	t.Run("large integer precision preserved in tool schemas and OutputSchema", func(t *testing.T) {
		schema, err := CompileOutputSchema("bigint", []byte(`{"type":"object","properties":{"n":{"type":"integer","maximum":9007199254740993}},"required":["n"],"additionalProperties":false}`))
		if err != nil {
			t.Fatalf("CompileOutputSchema: %v", err)
		}
		h := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_int","model":"gpt-5","status":"completed","output":[{"id":"msg_i","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"{\"n\":1}"}]}]}}`},
			},
		})
		c, _ := newOpenAIResponsesTestClient(t, h, "gpt-5", secret)
		if _, err := c.Stream(context.Background(), Request{
			Messages: []Message{TextMessage(RoleUser, "hi")},
			Tools: []ToolDef{{
				Name:        "check_limit",
				Description: "check exact integer",
				Parameters:  json.RawMessage(`{"type":"object","properties":{"limit":{"type":"integer","maximum":9007199254740993}},"required":["limit"]}`),
			}},
			OutputSchema: schema,
		}, nil); err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		body := string(h.Recorded()[0].Body)
		if strings.Count(body, "9007199254740993") < 2 || strings.Contains(body, "9007199254740992") {
			t.Fatalf("large integer rounded in outgoing request body: %s", body)
		}
	})

	t.Run("late output_index updates EventToolCallDelta and keeps Ready, ToolCalls, and Blocks in identical orderedItems order", func(t *testing.T) {
		h := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				// Unindexed item arrives first; stays unindexed through completion.
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","item":{"id":"fc_unindexed","type":"function_call","status":"in_progress","call_id":"call_unindexed","name":"run_code","arguments":""}}`},
				// Second item starts unindexed, then learns output_index: 2 on its delta.
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","item":{"id":"fc_late","type":"function_call","status":"in_progress","call_id":"call_late","name":"run_code","arguments":""}}`},
				{Event: "response.function_call_arguments.delta", Data: `{"type":"response.function_call_arguments.delta","item_id":"fc_late","output_index":2,"delta":"{\"code\":\"late\"}"}`},
				// Third item has explicit output_index: 0.
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_zero","type":"function_call","status":"in_progress","call_id":"call_zero","name":"run_code","arguments":""}}`},
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","item":{"id":"fc_unindexed","type":"function_call","status":"completed","call_id":"call_unindexed","name":"run_code","arguments":"{\"code\":\"unindexed\"}"}}`},
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":2,"item":{"id":"fc_late","type":"function_call","status":"completed","call_id":"call_late","name":"run_code","arguments":"{\"code\":\"late\"}"}}`},
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_zero","type":"function_call","status":"completed","call_id":"call_zero","name":"run_code","arguments":"{\"code\":\"zero\"}"}}`},
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_ord","model":"gpt-5","status":"completed"}}`},
			},
		})
		c, _ := newOpenAIResponsesTestClient(t, h, "gpt-5", secret)
		var (
			lateDeltaIdx = -1
			readyIDs     []string
		)
		resp, err := c.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "run")}}, func(ev Event) error {
			if ev.Type == EventToolCallDelta && ev.ToolCallID == "call_late" && ev.ArgumentsDelta != "" {
				lateDeltaIdx = ev.ToolCallIndex
			}
			if ev.Type == EventToolCallReady {
				readyIDs = append(readyIDs, ev.ToolCall.ID)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		if lateDeltaIdx != 2 {
			t.Fatalf("late output_index delta ToolCallIndex = %d, want 2", lateDeltaIdx)
		}
		wantOrder := []string{"call_zero", "call_late", "call_unindexed"}
		var callIDs, blockIDs []string
		for _, tc := range resp.ToolCalls {
			callIDs = append(callIDs, tc.ID)
		}
		for _, b := range resp.Blocks {
			if b.Type == BlockToolCall && b.ToolCall != nil {
				blockIDs = append(blockIDs, b.ToolCall.ID)
			}
		}
		if strings.Join(readyIDs, ",") != strings.Join(wantOrder, ",") ||
			strings.Join(callIDs, ",") != strings.Join(wantOrder, ",") ||
			strings.Join(blockIDs, ",") != strings.Join(wantOrder, ",") {
			t.Fatalf("order mismatch: ready=%v calls=%v blocks=%v want=%v", readyIDs, callIDs, blockIDs, wantOrder)
		}
	})

	t.Run("un-ID'd item streamKey never collides with server item literally named __doro_item_0", func(t *testing.T) {
		h := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "response.output_text.delta", Data: `{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"anon"}`},
				{Event: "response.output_text.delta", Data: `{"type":"response.output_text.delta","item_id":"__doro_item_0","output_index":1,"content_index":0,"delta":"named"}`},
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_sk","model":"gpt-5","status":"completed"}}`},
			},
		})
		c, _ := newOpenAIResponsesTestClient(t, h, "gpt-5", secret)
		resp, err := c.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "hi")}}, nil)
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		var texts []string
		for _, b := range resp.Blocks {
			if b.Type == BlockText {
				texts = append(texts, b.Text)
			}
		}
		if len(texts) != 2 || texts[0] != "anon" || texts[1] != "named" {
			t.Fatalf("streamKey collision corrupted text blocks: %+v", texts)
		}
	})

	t.Run("response.cancelled and response.failed with top-level error preserve cancel kind and terminal usage", func(t *testing.T) {
		h := NewMockHandler(
			MockStep{
				Chunks: []MockChunk{
					{Event: "response.cancelled", Data: `{"type":"response.cancelled","error":{"message":"canceled by proxy"},"response":{"id":"resp_can_err","model":"gpt-5","status":"cancelled","usage":{"input_tokens":31,"output_tokens":4}}}`},
				},
			},
			MockStep{
				Chunks: []MockChunk{
					{Event: "response.failed", Data: `{"type":"response.failed","error":{"code":"rate_limit_exceeded","message":"throttled"},"response":{"id":"resp_fail_err","model":"gpt-5","status":"failed","usage":{"input_tokens":41,"output_tokens":9}}}`},
				},
			},
		)
		c, _ := newOpenAIResponsesTestClient(t, h, "gpt-5", secret)

		var usage1 int64
		_, err := c.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "1")}}, func(ev Event) error {
			if ev.Type == EventUsage && ev.Usage != nil && ev.Usage.InputTokens != nil {
				usage1 = *ev.Usage.InputTokens
			}
			return nil
		})
		if ErrorKindOf(err) != ErrKindCanceled || !errors.Is(err, context.Canceled) || usage1 != 31 {
			t.Fatalf("response.cancelled with top-level error: err=%v usage1=%d, want ErrKindCanceled + 31", err, usage1)
		}

		var usage2 int64
		_, err = c.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "2")}}, func(ev Event) error {
			if ev.Type == EventUsage && ev.Usage != nil && ev.Usage.InputTokens != nil {
				usage2 = *ev.Usage.InputTokens
			}
			return nil
		})
		if ErrorKindOf(err) != ErrKindRateLimit || usage2 != 41 {
			t.Fatalf("response.failed with top-level error: err=%v usage2=%d, want ErrKindRateLimit + 41", err, usage2)
		}
	})

	t.Run("status allowlists, missing completion evidence, and whitespace authoritative arguments reject atomically", func(t *testing.T) {
		cases := []struct {
			name   string
			chunks []MockChunk
		}{
			{
				name: "response.completed with status queued",
				chunks: []MockChunk{
					{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_q","type":"function_call","status":"completed","call_id":"call_q","name":"run_code","arguments":"{\"code\":\"1\"}"}}`},
					{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_q","model":"gpt-5","status":"queued"}}`},
				},
			},
			{
				name: "response.completed with status in_progress",
				chunks: []MockChunk{
					{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_p","type":"function_call","status":"completed","call_id":"call_p","name":"run_code","arguments":"{\"code\":\"1\"}"}}`},
					{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_p","model":"gpt-5","status":"in_progress"}}`},
				},
			},
			{
				name: "output_item.done with status failed",
				chunks: []MockChunk{
					{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_f","type":"function_call","status":"failed","call_id":"call_f","name":"run_code","arguments":"{\"code\":\"1\"}"}}`},
					{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_f","model":"gpt-5","status":"completed"}}`},
				},
			},
			{
				name: "output_item.done with status cancelled",
				chunks: []MockChunk{
					{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_c","type":"function_call","status":"cancelled","call_id":"call_c","name":"run_code","arguments":"{\"code\":\"1\"}"}}`},
					{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_c","model":"gpt-5","status":"completed"}}`},
				},
			},
			{
				name: "function_call without status or completion evidence rejects whole batch",
				chunks: []MockChunk{
					{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_ok","type":"function_call","status":"completed","call_id":"call_ok","name":"run_code","arguments":"{\"code\":\"1\"}"}}`},
					{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_nodone","type":"function_call","call_id":"call_nodone","name":"run_code","arguments":""}}`},
					{Event: "response.function_call_arguments.delta", Data: `{"type":"response.function_call_arguments.delta","item_id":"fc_nodone","output_index":1,"delta":"{\"code\":\"2\"}"}`},
					{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_nd","model":"gpt-5","status":"completed"}}`},
				},
			},
			{
				name: "explicit whitespace arguments on output_item.done never falls back to deltas",
				chunks: []MockChunk{
					{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_ws","type":"function_call","status":"in_progress","call_id":"call_ws","name":"run_code","arguments":""}}`},
					{Event: "response.function_call_arguments.delta", Data: `{"type":"response.function_call_arguments.delta","item_id":"fc_ws","output_index":0,"delta":"{\"code\":\"1\"}"}`},
					{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_ws","type":"function_call","status":"completed","call_id":"call_ws","name":"run_code","arguments":"   "}}`},
					{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_ws","model":"gpt-5","status":"completed"}}`},
				},
			},
			{
				name: "explicit whitespace arguments on function_call_arguments.done never falls back to deltas",
				chunks: []MockChunk{
					{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_ws2","type":"function_call","status":"in_progress","call_id":"call_ws2","name":"run_code","arguments":""}}`},
					{Event: "response.function_call_arguments.delta", Data: `{"type":"response.function_call_arguments.delta","item_id":"fc_ws2","output_index":0,"delta":"{\"code\":\"1\"}"}`},
					{Event: "response.function_call_arguments.done", Data: `{"type":"response.function_call_arguments.done","item_id":"fc_ws2","output_index":0,"arguments":"   "}`},
					{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_ws2","type":"function_call","status":"completed","call_id":"call_ws2","name":"run_code"}}`},
					{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_ws2","model":"gpt-5","status":"completed"}}`},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				h := NewMockHandler(MockStep{Chunks: tc.chunks})
				c, _ := newOpenAIResponsesTestClient(t, h, "gpt-5", secret)
				var readyCount int
				_, err := c.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "run")}}, func(ev Event) error {
					if ev.Type == EventToolCallReady {
						readyCount++
					}
					return nil
				})
				if ErrorKindOf(err) != ErrKindInvalidToolArgs || readyCount != 0 {
					t.Fatalf("%s: got err=%v ready=%d, want ErrKindInvalidToolArgs and ready=0", tc.name, err, readyCount)
				}
			})
		}
	})

	t.Run("message_meta phase survives displaced non-adjacent BlockProvider order via text_index", func(t *testing.T) {
		h := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_pm","model":"gpt-5","status":"completed","output":[{"id":"msg_pm","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok"}]}]}}`},
			},
		})
		c, _ := newOpenAIResponsesTestClient(t, h, "gpt-5", secret)
		// Simulate history where message_meta with text_index was moved to the end of Blocks.
		if _, err := c.Stream(context.Background(), Request{
			Messages: []Message{
				TextMessage(RoleUser, "hi"),
				BlocksMessage(RoleAssistant,
					TextBlock("first commentary"),
					ToolCallBlock(ToolCall{ID: "call_pm", Name: "run_code", Arguments: json.RawMessage(`{"code":"1"}`)}),
					ProviderBlock(ProtocolOpenAIResponses, "message_meta", json.RawMessage(`{"item_id":"msg_1","phase":"commentary","text_index":0}`)),
				),
				ToolResultMessage("call_pm", "run_code", "1", false),
			},
		}, nil); err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		var sent struct {
			Input []map[string]any `json:"input"`
		}
		if err := json.Unmarshal(h.Recorded()[0].Body, &sent); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(sent.Input) < 2 || sent.Input[1]["role"] != "assistant" || sent.Input[1]["phase"] != "commentary" {
			t.Fatalf("displaced message_meta phase was lost: %+v", sent.Input)
		}
	})
}
