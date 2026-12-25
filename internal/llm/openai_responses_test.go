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
		events       []Event
		streamText   strings.Builder
		streamThink  strings.Builder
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
		Input []map[string]any `json:"input"`
	}
	if err := json.Unmarshal(recs[1].Body, &sent2); err != nil {
		t.Fatalf("unmarshal Turn 2 body: %v", err)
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
}
