package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestMessageSingleAuthoritativeBlocksAndGetters(t *testing.T) {
	rawArgs := json.RawMessage(`{"code":"1+1"}`)
	rawProvider := json.RawMessage(`{"type":"redacted_thinking","data":"opaque-secret-blob"}`)

	msg := BlocksMessage(
		RoleAssistant,
		ThinkingContentBlock("step 1 ", "sig-abc", ProtocolAnthropic),
		ThinkingContentBlock("step 2", "", ProtocolAnthropic),
		ProviderBlock(ProtocolAnthropic, "redacted_thinking", rawProvider),
		TextBlock("hello "),
		TextBlock("world"),
		ToolCallBlock(ToolCall{ID: "tc_1", Name: "run_code", Arguments: rawArgs}),
	)

	// Mutating input slices must not affect the constructed Message.
	rawArgs[0] = 'X'
	rawProvider[0] = 'Y'

	if msg.TextContent() != "hello world" {
		t.Fatalf("TextContent() = %q, want %q", msg.TextContent(), "hello world")
	}
	if msg.ThinkingContent() != "step 1 step 2" {
		t.Fatalf("ThinkingContent() = %q, want %q", msg.ThinkingContent(), "step 1 step 2")
	}
	if !msg.HasToolCalls() {
		t.Fatalf("HasToolCalls() = false, want true")
	}
	calls := msg.ToolCalls()
	if len(calls) != 1 || calls[0].ID != "tc_1" || string(calls[0].Arguments) != `{"code":"1+1"}` {
		t.Fatalf("ToolCalls() = %+v", calls)
	}
	// Mutating getter output must not mutate Message.
	calls[0].Arguments[0] = 'Z'
	if string(msg.ToolCalls()[0].Arguments) != `{"code":"1+1"}` {
		t.Fatalf("Message ToolCall arguments mutated through getter")
	}

	if !msg.HasProviderPayloads() {
		t.Fatalf("HasProviderPayloads() = false, want true")
	}
	anthPayloads := msg.ProviderPayloadsFor(ProtocolAnthropic)
	if len(anthPayloads) != 1 || anthPayloads[0].Kind != "redacted_thinking" || string(anthPayloads[0].Data) != `{"type":"redacted_thinking","data":"opaque-secret-blob"}` {
		t.Fatalf("ProviderPayloadsFor(anthropic) = %+v", anthPayloads)
	}
	anthPayloads[0].Data[0] = 'W'
	if string(msg.ProviderPayloadsFor(ProtocolAnthropic)[0].Data) != `{"type":"redacted_thinking","data":"opaque-secret-blob"}` {
		t.Fatalf("Message ProviderPayload data mutated through getter")
	}
	if got := msg.ProviderPayloadsFor(ProtocolOpenAI); len(got) != 0 {
		t.Fatalf("ProviderPayloadsFor(openai) = %+v, want empty", got)
	}
	if got := msg.ProviderPayloadsFor(ProtocolAuto); len(got) != 0 {
		t.Fatalf("ProviderPayloadsFor(auto) = %+v, want empty", got)
	}
	if got := msg.ProviderPayloadsFor(""); len(got) != 0 {
		t.Fatalf("ProviderPayloadsFor(\"\") = %+v, want empty", got)
	}

	trMsg := ToolResultMessage("tc_1", "run_code", "2", true)
	tr := trMsg.ToolResult()
	if tr == nil || tr.ToolCallID != "tc_1" || tr.Name != "run_code" || tr.Content != "2" || !tr.IsError {
		t.Fatalf("ToolResult() = %+v", tr)
	}
	tr.Content = "MUTATED"
	if trMsg.ToolResult().Content != "2" {
		t.Fatalf("ToolResultMessage mutated through getter")
	}
}

func TestMessageDeepCloneIsolation(t *testing.T) {
	orig := []Message{
		BlocksMessage(
			RoleAssistant,
			ThinkingContentBlock("reasoning", "sig-1", ProtocolAnthropic),
			ProviderBlock(ProtocolAnthropic, "redacted_thinking", json.RawMessage(`{"type":"redacted_thinking","data":"abc"}`)),
			TextBlock("answer"),
			ToolCallBlock(ToolCall{ID: "c1", Name: "run_code", Arguments: json.RawMessage(`{"code":"1"}`)}),
		),
		ToolResultMessage("c1", "run_code", `{"result":1}`, false),
	}

	cloned := CloneMessages(orig)
	if len(cloned) != len(orig) {
		t.Fatalf("len(cloned) = %d, want %d", len(cloned), len(orig))
	}

	// Mutate every mutable part of cloned.
	cloned[0].Blocks[0].Thinking.Text = "MUTATED"
	cloned[0].Blocks[0].Thinking.Signature = "MUTATED_SIG"
	cloned[0].Blocks[1].Provider.Data[0] = '!'
	cloned[0].Blocks[1].Provider.Kind = "mutated"
	cloned[0].Blocks[2].Text = "MUTATED_TEXT"
	cloned[0].Blocks[3].ToolCall.Arguments[0] = '!'
	cloned[0].Blocks[3].ToolCall.Name = "mutated_tool"
	cloned[1].Blocks[0].ToolResult.Content = "MUTATED_RESULT"

	// Verify orig is completely untouched.
	if orig[0].Blocks[0].Thinking.Text != "reasoning" || orig[0].Blocks[0].Thinking.Signature != "sig-1" {
		t.Fatalf("orig thinking mutated: %+v", orig[0].Blocks[0].Thinking)
	}
	if string(orig[0].Blocks[1].Provider.Data) != `{"type":"redacted_thinking","data":"abc"}` || orig[0].Blocks[1].Provider.Kind != "redacted_thinking" {
		t.Fatalf("orig provider payload mutated: %+v", orig[0].Blocks[1].Provider)
	}
	if orig[0].Blocks[2].Text != "answer" {
		t.Fatalf("orig text mutated: %q", orig[0].Blocks[2].Text)
	}
	if string(orig[0].Blocks[3].ToolCall.Arguments) != `{"code":"1"}` || orig[0].Blocks[3].ToolCall.Name != "run_code" {
		t.Fatalf("orig tool call mutated: %+v", orig[0].Blocks[3].ToolCall)
	}
	if orig[1].Blocks[0].ToolResult.Content != `{"result":1}` {
		t.Fatalf("orig tool result mutated: %+v", orig[1].Blocks[0].ToolResult)
	}
}

func TestMessageJSONLegacyAndCanonicalRoundTrip(t *testing.T) {
	legacyJSON := `[
		{"role":"system","content":"rules"},
		{"role":"user","content":"compute 2+2"},
		{"role":"assistant","content":"running","tool_calls":[{"id":"c1","name":"run_code","arguments":{"code":"2+2"}}]},
		{"role":"tool","tool_result":{"tool_call_id":"c1","name":"run_code","content":"4","is_error":false}},
		{"role":"assistant","content":"4"}
	]`

	var msgs []Message
	if err := json.Unmarshal([]byte(legacyJSON), &msgs); err != nil {
		t.Fatalf("unmarshal legacy JSON: %v", err)
	}
	if len(msgs) != 5 {
		t.Fatalf("len(msgs) = %d, want 5", len(msgs))
	}
	if msgs[0].TextContent() != "rules" || msgs[1].TextContent() != "compute 2+2" {
		t.Fatalf("unexpected decoded text messages: %+v", msgs[:2])
	}
	if msgs[2].TextContent() != "running" || len(msgs[2].ToolCalls()) != 1 || msgs[2].ToolCalls()[0].ID != "c1" {
		t.Fatalf("unexpected decoded assistant message: %+v", msgs[2])
	}
	if tr := msgs[3].ToolResult(); tr == nil || tr.ToolCallID != "c1" || tr.Content != "4" || tr.IsError {
		t.Fatalf("unexpected decoded tool message: %+v", msgs[3])
	}

	// Re-marshal produces canonical blocks JSON and round-trips cleanly.
	encoded, err := json.Marshal(msgs)
	if err != nil {
		t.Fatalf("marshal canonical JSON: %v", err)
	}
	if strings.Contains(string(encoded), `"tool_calls"`) {
		t.Fatalf("canonical JSON should emit blocks, not legacy tool_calls: %s", encoded)
	}
	var roundTripped []Message
	if err := json.Unmarshal(encoded, &roundTripped); err != nil {
		t.Fatalf("unmarshal canonical JSON: %v", err)
	}
	if len(roundTripped) != len(msgs) || roundTripped[2].ToolCalls()[0].ID != "c1" || roundTripped[3].ToolResult().Content != "4" {
		t.Fatalf("canonical round-trip mismatch: %+v", roundTripped)
	}

	// When both blocks and legacy fields are present, blocks is authoritative.
	mixed := `{"role":"assistant","content":"stale","blocks":[{"type":"text","text":"authoritative"}]}`
	var mixedMsg Message
	if err := json.Unmarshal([]byte(mixed), &mixedMsg); err != nil {
		t.Fatalf("unmarshal mixed JSON: %v", err)
	}
	if mixedMsg.TextContent() != "authoritative" || len(mixedMsg.Blocks) != 1 {
		t.Fatalf("expected blocks to be authoritative over legacy fields, got %+v", mixedMsg)
	}

	// Explicit empty blocks array stays empty (does not fall back to legacy content).
	emptyBlocks := `{"role":"assistant","content":"ignored","blocks":[]}`
	var emptyMsg Message
	if err := json.Unmarshal([]byte(emptyBlocks), &emptyMsg); err != nil {
		t.Fatalf("unmarshal empty blocks JSON: %v", err)
	}
	if len(emptyMsg.Blocks) != 0 {
		t.Fatalf("expected empty blocks to remain empty, got %+v", emptyMsg)
	}

	// Invalid block definitions are rejected cleanly.
	badCases := []string{
		`{"role":"assistant","blocks":[{"type":"unknown"}]}`,
		`{"role":"assistant","blocks":[{"type":"thinking"}]}`,
		`{"role":"assistant","blocks":[{"type":"tool_call"}]}`,
		`{"role":"assistant","blocks":[{"type":"tool_call","tool_call":{"id":"c1","name":"","arguments":{}}}]}`,
		`{"role":"assistant","blocks":[{"type":"tool_call","tool_call":{"id":"c1","name":"run_code","arguments":[1,2]}}]}`,
		`{"role":"assistant","blocks":[{"type":"tool_call","tool_call":{"id":"c1","name":"run_code","arguments":"abc"}}]}`,
		`{"role":"assistant","tool_calls":[{"id":"c1","name":"run_code","arguments":[1,2]}]}`,
		`{"role":"assistant","tool_calls":[{"id":"c1","name":"","arguments":{}}]}`,
		`{"role":"tool","blocks":[{"type":"tool_result"}]}`,
		`{"role":"assistant","blocks":[{"type":"provider"}]}`,
		`{"role":"assistant","blocks":[{"type":"provider","provider":{"protocol":"auto","kind":"x"}}]}`,
		`{"role":"assistant","blocks":[{"type":"provider","provider":{"protocol":"anthropic","kind":""}}]}`,
	}
	for _, raw := range badCases {
		var bad Message
		if err := json.Unmarshal([]byte(raw), &bad); err == nil {
			t.Errorf("expected error for invalid JSON %s, got %+v", raw, bad)
		}
	}
}

func TestFilterMessagesForProtocolAndStripProviderPayloads(t *testing.T) {
	orig := []Message{
		BlocksMessage(
			RoleAssistant,
			ThinkingContentBlock("claude thoughts", "sig-anth-1", ProtocolAnthropic),
			ProviderBlock(ProtocolAnthropic, "redacted_thinking", json.RawMessage(`{"type":"redacted_thinking","data":"anth-opaque"}`)),
			ProviderBlock(ProtocolOpenAI, "reasoning_item", json.RawMessage(`{"id":"rs_1","encrypted_content":"oai-opaque"}`)),
			TextBlock("calling tool"),
			ToolCallBlock(ToolCall{ID: "c1", Name: "run_code", Arguments: json.RawMessage(`{"code":"1"}`)}),
		),
		ToolResultMessage("c1", "run_code", "1", false),
	}

	// Same protocol (anthropic): keeps Anthropic provider payload & signature, strips OpenAI payload.
	forAnth := FilterMessagesForProtocol(orig, ProtocolAnthropic)
	if len(forAnth[0].Blocks) != 4 {
		t.Fatalf("expected 4 blocks for anthropic, got %+v", forAnth[0].Blocks)
	}
	if forAnth[0].Blocks[0].Thinking.Signature != "sig-anth-1" || forAnth[0].Blocks[0].Thinking.Protocol != ProtocolAnthropic {
		t.Fatalf("anthropic thinking signature lost: %+v", forAnth[0].Blocks[0].Thinking)
	}
	if len(forAnth[0].ProviderPayloadsFor(ProtocolAnthropic)) != 1 || len(forAnth[0].ProviderPayloadsFor(ProtocolOpenAI)) != 0 {
		t.Fatalf("anthropic filtering failed: %+v", forAnth[0].Blocks)
	}

	// Cross protocol (openai): strips Anthropic payload & signature, keeps OpenAI payload & portable blocks.
	forOAI := FilterMessagesForProtocol(orig, ProtocolOpenAI)
	if len(forOAI[0].Blocks) != 4 {
		t.Fatalf("expected 4 blocks for openai, got %+v", forOAI[0].Blocks)
	}
	if forOAI[0].Blocks[0].Thinking.Text != "claude thoughts" || forOAI[0].Blocks[0].Thinking.Signature != "" || forOAI[0].Blocks[0].Thinking.Protocol != "" {
		t.Fatalf("cross-protocol thinking signature not cleared: %+v", forOAI[0].Blocks[0].Thinking)
	}
	if len(forOAI[0].ProviderPayloadsFor(ProtocolAnthropic)) != 0 || len(forOAI[0].ProviderPayloadsFor(ProtocolOpenAI)) != 1 {
		t.Fatalf("openai filtering failed: %+v", forOAI[0].Blocks)
	}

	// StripProviderPayloads / unknown target protocol: drops ALL provider payloads & signatures.
	stripped := StripProviderPayloads(orig)
	if stripped[0].HasProviderPayloads() {
		t.Fatalf("StripProviderPayloads left provider payloads behind: %+v", stripped[0].Blocks)
	}
	if stripped[0].Blocks[0].Thinking.Signature != "" || stripped[0].Blocks[0].Thinking.Protocol != "" {
		t.Fatalf("StripProviderPayloads left signature behind: %+v", stripped[0].Blocks[0].Thinking)
	}
	if stripped[0].TextContent() != "calling tool" || len(stripped[0].ToolCalls()) != 1 {
		t.Fatalf("StripProviderPayloads altered portable blocks: %+v", stripped[0].Blocks)
	}

	// Thinking block with empty/unknown protocol must also have its signature cleared
	// even when filtering for a concrete protocol.
	unknownSig := BlocksMessage(RoleAssistant, ThinkingContentBlock("untagged thought", "orphan-sig", ""))
	filteredConcrete := unknownSig.FilterForProtocol(ProtocolOpenAI)
	if filteredConcrete.Blocks[0].Thinking.Text != "untagged thought" || filteredConcrete.Blocks[0].Thinking.Signature != "" {
		t.Fatalf("expected untagged thinking signature to be cleared, got %+v", filteredConcrete.Blocks[0].Thinking)
	}
}

func TestResponseMessagePartialBlocksBackfillAndAnthropicProviderValidation(t *testing.T) {
	// Custom Client returning partial Blocks + flat Content/ToolCalls must not lose Content/ToolCalls.
	partialResp := Response{
		Blocks: []ContentBlock{
			ThinkingContentBlock("plan", "", ProtocolOpenAI),
		},
		Content: "answer",
		ToolCalls: []ToolCall{{
			ID:        "c1",
			Name:      "run_code",
			Arguments: json.RawMessage(`{"code":"1+1"}`),
		}},
	}
	msg := partialResp.Message()
	if msg.ThinkingContent() != "plan" || msg.TextContent() != "answer" || len(msg.ToolCalls()) != 1 || msg.ToolCalls()[0].ID != "c1" {
		t.Fatalf("Response.Message() failed to backfill partial blocks: %+v", msg)
	}

	// Anthropic buildPayload must ignore ProviderPayload on RoleUser and malformed ProviderPayload
	// whose JSON Data lacks matching "type".
	anthHandler := NewMockHandler(MockStep{
		Chunks: []MockChunk{
			{Event: "message_start", Data: `{"type":"message_start","message":{"model":"claude-sonnet-4-5"}}`},
			{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"ok"}}`},
			{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":0}`},
			{Event: "message_delta", Data: `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`},
			{Event: "message_stop", Data: `{"type":"message_stop"}`},
		},
	})
	anthClient, _ := newAnthropicTestClient(t, anthHandler, "sk-ant-validate")
	if pp, ok := anthClient.(ProtocolProvider); !ok || pp.Protocol() != ProtocolAnthropic {
		t.Fatalf("anthropicClient must implement ProtocolProvider with ProtocolAnthropic")
	}

	_, err := anthClient.Stream(context.Background(), Request{
		Messages: []Message{
			BlocksMessage(
				RoleUser,
				TextBlock("hi"),
				ProviderBlock(ProtocolAnthropic, "redacted_thinking", json.RawMessage(`{"type":"redacted_thinking","data":"user_should_not_send"}`)),
			),
			BlocksMessage(
				RoleAssistant,
				ProviderBlock(ProtocolAnthropic, "redacted_thinking", json.RawMessage(`{"data":"missing_type_field"}`)),
				ProviderBlock(ProtocolAnthropic, "redacted_thinking", json.RawMessage(`{"type":"wrong_kind","data":"mismatched_type"}`)),
				TextBlock("clean"),
			),
			TextMessage(RoleUser, "next"),
		},
	}, nil)
	if err != nil {
		t.Fatalf("Anthropic Stream failed: %v", err)
	}
	body := string(anthHandler.Recorded()[0].Body)
	for _, forbidden := range []string{"user_should_not_send", "missing_type_field", "mismatched_type"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("Anthropic request unexpectedly included invalid provider payload %q: %s", forbidden, body)
		}
	}
}

func TestAnthropicMultiTurnRoundTripFidelityAndCrossProtocolIsolation(t *testing.T) {
	const (
		secretSig      = "sig_private_anthropic_999"
		redactedOpaque = "opaque_redacted_thinking_payload_888"
		foreignOpaque  = "foreign_openai_encrypted_payload_777"
	)

	anthHandler := NewMockHandler(
		// Turn 1: thinking + signature_delta + redacted_thinking + text + tool_use (ordered).
		MockStep{
			Chunks: []MockChunk{
				{Event: "message_start", Data: `{"type":"message_start","message":{"model":"claude-sonnet-4-5","usage":{"input_tokens":50}}}`},
				{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`},
				{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"analyze first"}}`},
				{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"` + secretSig + `"}}`},
				{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":0}`},
				{Event: "content_block_start", Data: `{"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"` + redactedOpaque + `"}}`},
				{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":1}`},
				{Event: "content_block_start", Data: `{"type":"content_block_start","index":2,"content_block":{"type":"text","text":""}}`},
				{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"Running code."}}`},
				{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":2}`},
				{Event: "content_block_start", Data: `{"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"toolu_1","name":"run_code","input":{}}}`},
				{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":3,"delta":{"type":"input_json_delta","partial_json":"{\"code\":\"21*2\"}"}}`},
				{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":3}`},
				{Event: "message_delta", Data: `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":30}}`},
				{Event: "message_stop", Data: `{"type":"message_stop"}`},
			},
		},
		// Turn 2: final answer after receiving tool_result.
		MockStep{
			Chunks: []MockChunk{
				{Event: "message_start", Data: `{"type":"message_start","message":{"model":"claude-sonnet-4-5"}}`},
				{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"Answer: 42"}}`},
				{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":0}`},
				{Event: "message_delta", Data: `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`},
				{Event: "message_stop", Data: `{"type":"message_stop"}`},
			},
		},
	)

	anthClient, _ := newAnthropicTestClient(t, anthHandler, "sk-ant-roundtrip")

	var emittedJSON []string
	resp1, err := anthClient.Stream(context.Background(), Request{
		Messages: []Message{TextMessage(RoleUser, "what is 21*2?")},
	}, func(ev Event) error {
		raw, _ := json.Marshal(ev)
		emittedJSON = append(emittedJSON, string(raw))
		return nil
	})
	if err != nil {
		t.Fatalf("Anthropic turn 1 failed: %v", err)
	}

	// Verify private signature and redacted_thinking payload NEVER leaked into public llm.Event stream.
	allEvents := strings.Join(emittedJSON, "\n")
	if strings.Contains(allEvents, secretSig) || strings.Contains(allEvents, redactedOpaque) {
		t.Fatalf("private Anthropic payload leaked into public Event stream: %s", allEvents)
	}

	// Verify exact block order on resp1.Blocks.
	if len(resp1.Blocks) != 4 {
		t.Fatalf("len(resp1.Blocks) = %d, want 4: %+v", len(resp1.Blocks), resp1.Blocks)
	}
	wantTypes := []BlockType{BlockThinking, BlockProvider, BlockText, BlockToolCall}
	for i, wt := range wantTypes {
		if resp1.Blocks[i].Type != wt {
			t.Fatalf("resp1.Blocks[%d].Type = %q, want %q", i, resp1.Blocks[i].Type, wt)
		}
	}
	if resp1.Blocks[0].Thinking.Text != "analyze first" || resp1.Blocks[0].Thinking.Signature != secretSig || resp1.Blocks[0].Thinking.Protocol != ProtocolAnthropic {
		t.Fatalf("unexpected thinking block: %+v", resp1.Blocks[0].Thinking)
	}
	if resp1.Blocks[1].Provider.Protocol != ProtocolAnthropic || resp1.Blocks[1].Provider.Kind != "redacted_thinking" || !strings.Contains(string(resp1.Blocks[1].Provider.Data), redactedOpaque) {
		t.Fatalf("unexpected provider block: %+v", resp1.Blocks[1].Provider)
	}

	// Inject a foreign OpenAI provider block & unsigned foreign thinking into the assistant message
	// to verify Anthropic strictly drops foreign payloads while preserving Anthropic blocks in exact order.
	assistantMsg := resp1.Message()
	assistantMsg.Blocks = append(assistantMsg.Blocks,
		ProviderBlock(ProtocolOpenAI, "reasoning_item", json.RawMessage(`{"type":"reasoning","encrypted_content":"`+foreignOpaque+`"}`)),
		ThinkingContentBlock("foreign thought", "foreign_sig", ProtocolOpenAI),
	)

	turn2History := []Message{
		TextMessage(RoleUser, "what is 21*2?"),
		assistantMsg,
		ToolResultMessage("toolu_1", "run_code", "42", false),
	}

	resp2, err := anthClient.Stream(context.Background(), Request{Messages: turn2History}, nil)
	if err != nil {
		t.Fatalf("Anthropic turn 2 failed: %v", err)
	}
	if resp2.Content != "Answer: 42" {
		t.Fatalf("resp2.Content = %q, want %q", resp2.Content, "Answer: 42")
	}

	recs := anthHandler.Recorded()
	if len(recs) != 2 {
		t.Fatalf("recorded requests = %d, want 2", len(recs))
	}
	if bytes.Contains(recs[1].Body, []byte(foreignOpaque)) || bytes.Contains(recs[1].Body, []byte("foreign_sig")) {
		t.Fatalf("foreign OpenAI payload leaked into Anthropic request: %s", recs[1].Body)
	}

	var sentAnth struct {
		Messages []struct {
			Role    string            `json:"role"`
			Content []json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(recs[1].Body, &sentAnth); err != nil {
		t.Fatalf("unmarshal turn 2 Anthropic request: %v", err)
	}
	if len(sentAnth.Messages) != 3 || sentAnth.Messages[1].Role != "assistant" {
		t.Fatalf("unexpected turn 2 Anthropic messages: %s", recs[1].Body)
	}
	assistantBlocks := sentAnth.Messages[1].Content
	if len(assistantBlocks) != 4 {
		t.Fatalf("expected 4 preserved Anthropic assistant blocks in order, got %d: %s", len(assistantBlocks), recs[1].Body)
	}
	var gotWireTypes []string
	for _, raw := range assistantBlocks {
		var hdr struct {
			Type      string `json:"type"`
			Signature string `json:"signature"`
			Data      string `json:"data"`
			ID        string `json:"id"`
		}
		if err := json.Unmarshal(raw, &hdr); err != nil {
			t.Fatalf("unmarshal assistant block: %v", err)
		}
		gotWireTypes = append(gotWireTypes, hdr.Type)
		if hdr.Type == "thinking" && hdr.Signature != secretSig {
			t.Fatalf("thinking signature mismatch: %q", hdr.Signature)
		}
		if hdr.Type == "redacted_thinking" && hdr.Data != redactedOpaque {
			t.Fatalf("redacted_thinking data mismatch: %q", hdr.Data)
		}
		if hdr.Type == "tool_use" && hdr.ID != "toolu_1" {
			t.Fatalf("tool_use id mismatch: %q", hdr.ID)
		}
	}
	wantWireTypes := []string{"thinking", "redacted_thinking", "text", "tool_use"}
	if strings.Join(gotWireTypes, ",") != strings.Join(wantWireTypes, ",") {
		t.Fatalf("assistant wire block order = %v, want %v", gotWireTypes, wantWireTypes)
	}

	// Cross-protocol check: replay the exact same Anthropic history to OpenAI Chat Completions.
	// OpenAI MUST NOT receive Anthropic redacted_thinking, signatures, or foreign provider payloads.
	oaiHandler := NewMockHandler(MockStep{
		Chunks: []MockChunk{
			{Data: `{"model":"gpt-4o","choices":[{"index":0,"delta":{"content":"OpenAI saw 42"},"finish_reason":"stop"}]}`},
			{Data: `[DONE]`},
		},
	})
	oaiClient, _ := newOpenAITestClient(t, oaiHandler, "sk-openai-cross")
	oaiResp, err := oaiClient.Stream(context.Background(), Request{Messages: turn2History}, nil)
	if err != nil {
		t.Fatalf("OpenAI cross-protocol replay failed: %v", err)
	}
	if oaiResp.Content != "OpenAI saw 42" {
		t.Fatalf("oaiResp.Content = %q", oaiResp.Content)
	}
	oaiRecs := oaiHandler.Recorded()
	if len(oaiRecs) != 1 {
		t.Fatalf("oaiRecs = %d, want 1", len(oaiRecs))
	}
	bodyStr := string(oaiRecs[0].Body)
	for _, forbidden := range []string{secretSig, redactedOpaque, foreignOpaque, "redacted_thinking", "foreign_sig"} {
		if strings.Contains(bodyStr, forbidden) {
			t.Fatalf("OpenAI request leaked forbidden protocol payload %q: %s", forbidden, bodyStr)
		}
	}
	var sentOAI openAIRequest
	if err := json.Unmarshal(oaiRecs[0].Body, &sentOAI); err != nil {
		t.Fatalf("unmarshal OpenAI request: %v", err)
	}
	if len(sentOAI.Messages) != 3 || sentOAI.Messages[1].Role != "assistant" || len(sentOAI.Messages[1].ToolCalls) != 1 || sentOAI.Messages[1].ToolCalls[0].ID != "toolu_1" || sentOAI.Messages[2].ToolCallID != "toolu_1" {
		t.Fatalf("OpenAI cross-protocol replay broke tool call/result linkage: %+v", sentOAI.Messages)
	}
}
