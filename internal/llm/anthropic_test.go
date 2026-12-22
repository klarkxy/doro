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

func newAnthropicTestClient(t *testing.T, handler http.Handler, apiKey string) (Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	client, err := NewClient(Config{
		Protocol: ProtocolAnthropic,
		BaseURL:  srv.URL,
		Model:    "claude-requested-alias",
		APIKey:   NewSecret(apiKey),
	}, WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return client, srv
}

func TestAnthropicStreamingTextThinkingModelAndUsage(t *testing.T) {
	handler := NewMockHandler(MockStep{
		Chunks: []MockChunk{
			{Event: "message_start", Data: `{"type":"message_start","message":{"id":"msg_1","model":"claude-sonnet-4-5-20250929","usage":{"input_tokens":120,"cache_read_input_tokens":30,"cache_creation_input_tokens":10}}}`},
			{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`},
			{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"step 1"}}`},
			{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":0}`},
			{Event: "content_block_start", Data: `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`},
			{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Hello, "}}`},
			{Event: "ping", Data: `{"type":"ping"}`},
			{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"world!"}}`},
			{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":1}`},
			{Event: "message_delta", Data: `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":42}}`},
			{Event: "message_stop", Data: `{"type":"message_stop"}`},
		},
	})

	client, _ := newAnthropicTestClient(t, handler, "sk-ant-test-key-111")

	var events []Event
	resp, err := client.Stream(context.Background(), Request{
		System: "Be concise.",
		Messages: []Message{
			TextMessage(RoleUser, "hi"),
			{
				Role: RoleAssistant,
				ToolCalls: []ToolCall{
					{ID: "call_a", Name: "run_code", Arguments: json.RawMessage(`{"code":"1+1"}`)},
					{ID: "call_b", Name: "run_code", Arguments: json.RawMessage(`{"code":"2+2"}`)},
				},
			},
			ToolResultMessage("call_a", "run_code", "2", false),
			ToolResultMessage("call_b", "run_code", "4", false),
		},
		Tools: []ToolDef{
			{Name: "run_code", Description: "Execute JS", Parameters: json.RawMessage(`{"type":"object","properties":{"code":{"type":"string"}}}`)},
		},
	}, func(ev Event) error {
		events = append(events, ev)
		return nil
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}

	if resp.Model != "claude-sonnet-4-5-20250929" {
		t.Fatalf("resp.Model = %q, want actual returned model", resp.Model)
	}
	if resp.Thinking != "step 1" {
		t.Fatalf("resp.Thinking = %q, want %q", resp.Thinking, "step 1")
	}
	if resp.Content != "Hello, world!" {
		t.Fatalf("resp.Content = %q, want %q", resp.Content, "Hello, world!")
	}
	if resp.StopReason != StopReasonEndTurn {
		t.Fatalf("resp.StopReason = %q, want %q", resp.StopReason, StopReasonEndTurn)
	}
	if resp.Usage.InputTokens == nil || *resp.Usage.InputTokens != 120 {
		t.Fatalf("InputTokens = %v, want 120", resp.Usage.InputTokens)
	}
	if resp.Usage.OutputTokens == nil || *resp.Usage.OutputTokens != 42 {
		t.Fatalf("OutputTokens = %v, want 42", resp.Usage.OutputTokens)
	}
	if resp.Usage.CacheReadTokens == nil || *resp.Usage.CacheReadTokens != 30 {
		t.Fatalf("CacheReadTokens = %v, want 30", resp.Usage.CacheReadTokens)
	}
	if resp.Usage.CacheWriteTokens == nil || *resp.Usage.CacheWriteTokens != 10 {
		t.Fatalf("CacheWriteTokens = %v, want 10", resp.Usage.CacheWriteTokens)
	}
	// Anthropic does not report total_tokens; missing usage fields MUST stay nil, never 0.
	if resp.Usage.TotalTokens != nil {
		t.Fatalf("TotalTokens = %v, want nil", *resp.Usage.TotalTokens)
	}

	// Verify request path, headers, and coalesced tool_result blocks.
	recs := handler.Recorded()
	if len(recs) != 1 {
		t.Fatalf("recorded requests = %d, want 1", len(recs))
	}
	if recs[0].Path != "/v1/messages" {
		t.Fatalf("request path = %q, want /v1/messages", recs[0].Path)
	}
	if recs[0].Headers.Get("anthropic-version") != anthropicVersion {
		t.Fatalf("anthropic-version = %q, want %q", recs[0].Headers.Get("anthropic-version"), anthropicVersion)
	}
	if !recs[0].HasAPIKey || !recs[0].HasAuthHdr {
		t.Fatalf("expected both x-api-key and Authorization headers")
	}
	var sent anthropicRequest
	if err := json.Unmarshal(recs[0].Body, &sent); err != nil {
		t.Fatalf("unmarshal sent payload: %v", err)
	}
	// Expect user, assistant, coalesced user (2 tool_result blocks).
	if len(sent.Messages) != 3 || sent.Messages[2].Role != "user" || len(sent.Messages[2].Content) != 2 {
		t.Fatalf("expected 2 coalesced tool_result blocks in single user message, got %+v", sent.Messages)
	}

	// Ensure EventDone was last event and carried actual model.
	if len(events) == 0 || events[len(events)-1].Type != EventDone || events[len(events)-1].Model != "claude-sonnet-4-5-20250929" {
		t.Fatalf("unexpected final event: %+v", events)
	}
}

func TestAnthropicFragmentedAndInterleavedToolCalls(t *testing.T) {
	handler := NewMockHandler(MockStep{
		Chunks: []MockChunk{
			{Event: "message_start", Data: `{"type":"message_start","message":{"model":"claude-sonnet-4-5","usage":{"input_tokens":50}}}`},
			// Two interleaved tool_use blocks (index 0 and index 1).
			{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_01","name":"run_code","input":{}}}`},
			{Event: "content_block_start", Data: `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_02","name":"run_code","input":{}}}`},
			{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"code\":"}}`},
			{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"code\":\"2+"}}`},
			{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"\"1+1\"}"}}`},
			{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":0}`},
			{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"2\"}"}}`},
			{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":1}`},
			{Event: "message_delta", Data: `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":25}}`},
			{Event: "message_stop", Data: `{"type":"message_stop"}`},
		},
	})

	client, _ := newAnthropicTestClient(t, handler, "sk-ant-test-key-222")

	var (
		deltasBeforeFirstReady int
		readyEvents            []Event
	)
	resp, err := client.Stream(context.Background(), Request{
		Messages: []Message{TextMessage(RoleUser, "compute")},
	}, func(ev Event) error {
		switch ev.Type {
		case EventToolCallDelta:
			if len(readyEvents) == 0 {
				deltasBeforeFirstReady++
			}
		case EventToolCallReady:
			if ev.ToolCall == nil || !json.Valid(ev.ToolCall.Arguments) {
				t.Errorf("EventToolCallReady emitted invalid JSON: %+v", ev)
			}
			readyEvents = append(readyEvents, ev)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}

	if deltasBeforeFirstReady < 4 {
		t.Fatalf("expected fragmented deltas before first ToolCallReady, got %d", deltasBeforeFirstReady)
	}
	if len(readyEvents) != 2 {
		t.Fatalf("readyEvents = %d, want 2", len(readyEvents))
	}
	if readyEvents[0].ToolCall.ID != "toolu_01" || string(readyEvents[0].ToolCall.Arguments) != `{"code":"1+1"}` {
		t.Fatalf("unexpected tool call 0: %+v", readyEvents[0].ToolCall)
	}
	if readyEvents[1].ToolCall.ID != "toolu_02" || string(readyEvents[1].ToolCall.Arguments) != `{"code":"2+2"}` {
		t.Fatalf("unexpected tool call 1: %+v", readyEvents[1].ToolCall)
	}
	if len(resp.ToolCalls) != 2 || resp.StopReason != StopReasonToolUse {
		t.Fatalf("unexpected resp tool calls: %+v stop=%q", resp.ToolCalls, resp.StopReason)
	}
}

func TestAnthropicMalformedAndTruncatedToolJSONFailsWithoutReadyEvent(t *testing.T) {
	cases := []struct {
		name   string
		chunks []MockChunk
		want   ErrorKind
	}{
		{
			name: "malformed JSON at content_block_stop",
			chunks: []MockChunk{
				{Event: "message_start", Data: `{"type":"message_start","message":{"model":"claude-sonnet-4-5"}}`},
				{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_bad","name":"run_code","input":{}}}`},
				{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"code\":\"unterminated"}}`},
				{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":0}`},
				{Event: "message_stop", Data: `{"type":"message_stop"}`},
			},
			want: ErrKindInvalidToolArgs,
		},
		{
			name: "unclosed tool block at message_stop",
			chunks: []MockChunk{
				{Event: "message_start", Data: `{"type":"message_start","message":{"model":"claude-sonnet-4-5"}}`},
				{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_open","name":"run_code","input":{}}}`},
				{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"code\":\"1\"}"}}`},
				{Event: "message_stop", Data: `{"type":"message_stop"}`},
			},
			want: ErrKindInvalidToolArgs,
		},
		{
			name: "mid-stream EOF during tool arguments",
			chunks: []MockChunk{
				{Event: "message_start", Data: `{"type":"message_start","message":{"model":"claude-sonnet-4-5"}}`},
				{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_eof","name":"run_code","input":{}}}`},
				{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"code\":"}}`},
			},
			want: ErrKindStream,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handler := NewMockHandler(MockStep{Chunks: tc.chunks})
			client, _ := newAnthropicTestClient(t, handler, "sk-ant-test-key-333")

			var readyCount, doneCount int
			_, err := client.Stream(context.Background(), Request{
				Messages: []Message{TextMessage(RoleUser, "run")},
			}, func(ev Event) error {
				if ev.Type == EventToolCallReady {
					readyCount++
				}
				if ev.Type == EventDone {
					doneCount++
				}
				return nil
			})
			if err == nil {
				t.Fatalf("expected error, got nil")
			}
			if ErrorKindOf(err) != tc.want {
				t.Fatalf("ErrorKindOf(err) = %q, want %q (err=%v)", ErrorKindOf(err), tc.want, err)
			}
			if readyCount != 0 {
				t.Fatalf("readyCount = %d, want 0 (must never emit partial/invalid executable tool call)", readyCount)
			}
			if doneCount != 0 {
				t.Fatalf("doneCount = %d, want 0", doneCount)
			}
		})
	}
}

func TestAnthropicEmptyArgsToolCallAllowedWhenInitialInputPresent(t *testing.T) {
	handler := NewMockHandler(MockStep{
		Chunks: []MockChunk{
			{Event: "message_start", Data: `{"type":"message_start","message":{"model":"claude-sonnet-4-5"}}`},
			{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_empty","name":"noop","input":{}}}`},
			{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":0}`},
			{Event: "message_delta", Data: `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`},
			{Event: "message_stop", Data: `{"type":"message_stop"}`},
		},
	})
	client, _ := newAnthropicTestClient(t, handler, "sk-ant-test-key-empty")

	resp, err := client.Stream(context.Background(), Request{
		Messages: []Message{TextMessage(RoleUser, "noop")},
	}, nil)
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	if len(resp.ToolCalls) != 1 || string(resp.ToolCalls[0].Arguments) != `{}` {
		t.Fatalf("unexpected tool calls: %+v", resp.ToolCalls)
	}
}

func TestAnthropicMissingUsageStaysNil(t *testing.T) {
	handler := NewMockHandler(MockStep{
		Chunks: []MockChunk{
			{Event: "message_start", Data: `{"type":"message_start","message":{"model":"claude-no-usage"}}`},
			{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"ok"}}`},
			{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":0}`},
			{Event: "message_delta", Data: `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`},
			{Event: "message_stop", Data: `{"type":"message_stop"}`},
		},
	})

	client, _ := newAnthropicTestClient(t, handler, "sk-ant-test-key-444")

	var sawUsageEvent bool
	resp, err := client.Stream(context.Background(), Request{
		Messages: []Message{TextMessage(RoleUser, "ping")},
	}, func(ev Event) error {
		if ev.Type == EventUsage {
			sawUsageEvent = true
		}
		if ev.Type == EventDone && ev.Usage != nil {
			t.Errorf("expected nil Usage on EventDone when provider omitted usage, got %+v", ev.Usage)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	if sawUsageEvent {
		t.Fatalf("unexpected EventUsage when provider sent no usage")
	}
	if resp.Usage.InputTokens != nil || resp.Usage.OutputTokens != nil || resp.Usage.CacheReadTokens != nil || resp.Usage.CacheWriteTokens != nil || resp.Usage.TotalTokens != nil {
		t.Fatalf("missing usage fields must remain nil, got %+v", resp.Usage)
	}
}

func TestAnthropicHTTPErrorsAndSecretRedaction(t *testing.T) {
	const secret = "sk-ant-very-secret-token-777"

	t.Run("429 rate limit with Retry-After", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			StatusCode: http.StatusTooManyRequests,
			Headers: map[string]string{
				"Retry-After": "12",
				"request-id":  "req_rate_1",
			},
			Body: `{"type":"error","error":{"type":"rate_limit_error","message":"Too many requests for key ` + secret + `"}}`,
		})
		client, _ := newAnthropicTestClient(t, handler, secret)

		_, err := client.Stream(context.Background(), Request{
			Messages: []Message{TextMessage(RoleUser, "hi")},
		}, nil)
		if err == nil {
			t.Fatalf("expected 429 error")
		}
		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("expected *APIError, got %T", err)
		}
		if apiErr.Kind != ErrKindRateLimit || apiErr.StatusCode != 429 || !apiErr.IsRetryable() || apiErr.RetryAfter != 12*time.Second || apiErr.RequestID != "req_rate_1" {
			t.Fatalf("unexpected APIError: %+v", apiErr)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("429 error leaked API key: %v", err)
		}
	})

	t.Run("401 unauthorized redacts echoed key", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			StatusCode: http.StatusUnauthorized,
			Body:       `{"type":"error","error":{"type":"authentication_error","message":"Invalid x-api-key: ` + secret + ` / Bearer ` + secret + `"}}`,
		})
		client, _ := newAnthropicTestClient(t, handler, secret)

		_, err := client.Stream(context.Background(), Request{
			Messages: []Message{TextMessage(RoleUser, "hi")},
		}, nil)
		if err == nil {
			t.Fatalf("expected 401 error")
		}
		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("expected *APIError, got %T", err)
		}
		if apiErr.Kind != ErrKindAuth || apiErr.StatusCode != 401 || apiErr.IsRetryable() {
			t.Fatalf("unexpected APIError: %+v", apiErr)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("401 error leaked API key: %v", err)
		}
	})

	t.Run("in-stream SSE error event", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "message_start", Data: `{"type":"message_start","message":{"model":"claude-sonnet-4-5"}}`},
				{Event: "error", Data: `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded while using ` + secret + `"}}`},
			},
		})
		client, _ := newAnthropicTestClient(t, handler, secret)

		_, err := client.Stream(context.Background(), Request{
			Messages: []Message{TextMessage(RoleUser, "hi")},
		}, nil)
		if err == nil {
			t.Fatalf("expected SSE error")
		}
		if ErrorKindOf(err) != ErrKindServer {
			t.Fatalf("ErrorKindOf = %q, want %q", ErrorKindOf(err), ErrKindServer)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("SSE error leaked API key: %v", err)
		}
	})
}

func TestAnthropicContextCancellationMidStream(t *testing.T) {
	handler := NewMockHandler(MockStep{
		Chunks: []MockChunk{
			{Event: "message_start", Data: `{"type":"message_start","message":{"model":"claude-sonnet-4-5"}}`},
			{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
			{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"first"}}`},
			{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"never"}}`, Delay: 5 * time.Second},
			{Event: "message_stop", Data: `{"type":"message_stop"}`},
		},
	})
	client, _ := newAnthropicTestClient(t, handler, "sk-ant-test-cancel")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	start := time.Now()
	_, err := client.Stream(ctx, Request{
		Messages: []Message{TextMessage(RoleUser, "stream")},
	}, func(ev Event) error {
		if ev.Type == EventTextDelta && ev.Text == "first" {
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
