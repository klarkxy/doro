package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// anthropicRequest and its companion wire types are test-only JSON decoders
// used by protocol tests to verify exact wire payloads emitted by Fantasy's
// Anthropic Messages provider.
type anthropicCacheControl struct {
	Type string `json:"type"`
}

type anthropicSystemBlock struct {
	Type         string                 `json:"type"`
	Text         string                 `json:"text"`
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
}

type anthropicSystem struct {
	Text   string
	Blocks []anthropicSystemBlock
}

func (s *anthropicSystem) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*s = anthropicSystem{}
		return nil
	}
	if trimmed[0] == '"' {
		var str string
		if err := json.Unmarshal(trimmed, &str); err != nil {
			return err
		}
		*s = anthropicSystem{Text: str}
		return nil
	}
	var blocks []anthropicSystemBlock
	if err := json.Unmarshal(trimmed, &blocks); err != nil {
		return err
	}
	var sb strings.Builder
	for i, b := range blocks {
		if i > 0 {
			sb.WriteString("\n\n")
		}
		sb.WriteString(b.Text)
	}
	*s = anthropicSystem{Text: sb.String(), Blocks: blocks}
	return nil
}

type anthropicRequest struct {
	Model     string           `json:"model"`
	MaxTokens int              `json:"max_tokens"`
	Stream    bool             `json:"stream"`
	System    *anthropicSystem `json:"system,omitempty"`
	Messages  []struct {
		Role    string `json:"role"`
		Content []struct {
			Type         string                 `json:"type"`
			Text         string                 `json:"text,omitempty"`
			Thinking     string                 `json:"thinking,omitempty"`
			Signature    string                 `json:"signature,omitempty"`
			ID           string                 `json:"id,omitempty"`
			Name         string                 `json:"name,omitempty"`
			Input        json.RawMessage        `json:"input,omitempty"`
			ToolUseID    string                 `json:"tool_use_id,omitempty"`
			Content      any                    `json:"content,omitempty"`
			IsError      bool                   `json:"is_error,omitempty"`
			CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
		} `json:"content"`
	} `json:"messages"`
	Tools []struct {
		Name         string                 `json:"name"`
		Description  string                 `json:"description,omitempty"`
		InputSchema  json.RawMessage        `json:"input_schema"`
		CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
	} `json:"tools,omitempty"`
	Thinking *struct {
		Type         string `json:"type"`
		BudgetTokens int    `json:"budget_tokens,omitempty"`
	} `json:"thinking,omitempty"`
	OutputConfig *struct {
		Effort string `json:"effort,omitempty"`
		Format *struct {
			Type   string          `json:"type"`
			Schema json.RawMessage `json:"schema"`
		} `json:"format,omitempty"`
	} `json:"output_config,omitempty"`
	Temperature   *float64 `json:"temperature,omitempty"`
	StopSequences []string `json:"stop_sequences,omitempty"`
}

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
			AssistantMessage("",
				ToolCall{ID: "call_a", Name: "run_code", Arguments: json.RawMessage(`{"code":"1+1"}`)},
				ToolCall{ID: "call_b", Name: "run_code", Arguments: json.RawMessage(`{"code":"2+2"}`)},
			),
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

	t.Run("in-stream SSE transient gateway error vs non-retryable error", func(t *testing.T) {
		cases := []struct {
			name      string
			data      string
			wantKind  ErrorKind
			retryable bool
		}{
			{
				name:      "api_error mid-reply connection lost",
				data:      `{"type":"error","error":{"type":"api_error","message":"Remote magpie: connection lost mid-reply (http2: client connection lost)"}}`,
				wantKind:  ErrKindServer,
				retryable: true,
			},
			{
				name:      "flat event:error with top-level api_error type followed by message_stop",
				data:      `{"type":"api_error","message":"Remote magpie: connection lost mid-reply"}`,
				wantKind:  ErrKindServer,
				retryable: true,
			},
			{
				name:      "plain-text event:error with transient connection lost",
				data:      `Remote magpie: connection lost mid-reply (http2: client connection lost)`,
				wantKind:  ErrKindStream,
				retryable: true,
			},
			{
				name:      "model_overloaded server error code",
				data:      `{"type":"error","error":{"type":"model_overloaded","message":"Model is currently overloaded"}}`,
				wantKind:  ErrKindServer,
				retryable: true,
			},
			{
				name:      "engine_overloaded server error code",
				data:      `{"type":"error","error":{"type":"engine_overloaded","message":"Engine overloaded"}}`,
				wantKind:  ErrKindServer,
				retryable: true,
			},
			{
				name:      "unknown type with transient connection lost message",
				data:      `{"type":"error","error":{"type":"gateway_error","message":"Remote magpie: connection lost mid-reply (http2: client connection force closed)"}}`,
				wantKind:  ErrKindStream,
				retryable: true,
			},
			{
				name:      "upstream_timeout code",
				data:      `{"type":"error","error":{"type":"upstream_timeout","message":"gateway timed out"}}`,
				wantKind:  ErrKindNetwork,
				retryable: true,
			},
			{
				name:      "invalid_request_error stays non-retryable",
				data:      `{"type":"error","error":{"type":"invalid_request_error","message":"connection lost in prompt validation"}}`,
				wantKind:  ErrKindBadRequest,
				retryable: false,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				handler := NewMockHandler(MockStep{
					Chunks: []MockChunk{
						{Event: "message_start", Data: `{"type":"message_start","message":{"model":"claude-sonnet-4-5"}}`},
						{Event: "error", Data: tc.data},
						{Event: "message_stop", Data: `{"type":"message_stop"}`},
					},
				})
				client, _ := newAnthropicTestClient(t, handler, secret)

				_, err := client.Stream(context.Background(), Request{
					Messages: []Message{TextMessage(RoleUser, "hi")},
				}, nil)
				if err == nil {
					t.Fatalf("expected error")
				}
				if ErrorKindOf(err) != tc.wantKind || IsRetryableError(err) != tc.retryable {
					t.Fatalf("got kind=%q retryable=%v, want %q/%v (err=%v)", ErrorKindOf(err), IsRetryableError(err), tc.wantKind, tc.retryable, err)
				}
			})
		}

		// Data-only flat error frames without an SSE event: header must also be caught rather than ignored before message_stop.
		for _, flatCase := range []struct {
			name      string
			data      string
			wantKind  ErrorKind
			retryable bool
		}{
			{
				name:      "data-only flat api_error without event header followed by message_stop",
				data:      `{"type":"api_error","message":"Remote magpie: connection lost mid-reply"}`,
				wantKind:  ErrKindServer,
				retryable: true,
			},
			{
				name:      "data-only gateway_error with reason field followed by message_stop",
				data:      `{"type":"gateway_error","reason":"Remote magpie: connection lost mid-reply"}`,
				wantKind:  ErrKindStream,
				retryable: true,
			},
			{
				name:      "data-only string error field followed by message_stop",
				data:      `{"error":"Remote magpie: connection lost mid-reply"}`,
				wantKind:  ErrKindStream,
				retryable: true,
			},
		} {
			t.Run(flatCase.name, func(t *testing.T) {
				handler := NewMockHandler(MockStep{
					Chunks: []MockChunk{
						{Data: `{"type":"message_start","message":{"model":"claude-sonnet-4-5"}}`},
						{Data: flatCase.data},
						{Data: `{"type":"message_stop"}`},
					},
				})
				client, _ := newAnthropicTestClient(t, handler, secret)
				_, err := client.Stream(context.Background(), Request{
					Messages: []Message{TextMessage(RoleUser, "hi")},
				}, nil)
				if ErrorKindOf(err) != flatCase.wantKind || IsRetryableError(err) != flatCase.retryable {
					t.Fatalf("got kind=%q retryable=%v, want %q/%v (err=%v)", ErrorKindOf(err), IsRetryableError(err), flatCase.wantKind, flatCase.retryable, err)
				}
			})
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

func newAnthropicCustomTestClient(t *testing.T, handler http.Handler, cfg Config, opts ...ClientOption) Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	cfg.Protocol = ProtocolAnthropic
	cfg.BaseURL = srv.URL
	if cfg.Model == "" {
		cfg.Model = "claude-sonnet-4-5-20250929"
	}
	if cfg.APIKey.IsEmpty() {
		cfg.APIKey = NewSecret("sk-ant-test-key")
	}
	allOpts := append([]ClientOption{WithHTTPClient(srv.Client())}, opts...)
	client, err := NewClient(cfg, allOpts...)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return client
}

func simpleAnthropicOKStep(model, text string) MockStep {
	if model == "" {
		model = "claude-sonnet-4-5-20250929"
	}
	return MockStep{
		Chunks: []MockChunk{
			{Event: "message_start", Data: `{"type":"message_start","message":{"model":"` + model + `","usage":{"input_tokens":10}}}`},
			{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"` + text + `"}}`},
			{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":0}`},
			{Event: "message_delta", Data: `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`},
			{Event: "message_stop", Data: `{"type":"message_stop"}`},
		},
	}
}

func countCacheControlMarkers(t *testing.T, raw []byte) int {
	t.Helper()
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal raw request JSON: %v", err)
	}
	var walk func(v any) int
	walk = func(v any) int {
		switch x := v.(type) {
		case map[string]any:
			n := 0
			for k, val := range x {
				if k == "cache_control" {
					n++
				}
				n += walk(val)
			}
			return n
		case []any:
			n := 0
			for _, elem := range x {
				n += walk(elem)
			}
			return n
		default:
			return 0
		}
	}
	return walk(parsed)
}

func TestAnthropicPromptCachingPlacementLimitAndOptOut(t *testing.T) {
	t.Run("places tools, system, and 2 rolling history breakpoints within cap of 4 and never on thinking/redacted", func(t *testing.T) {
		handler := NewMockHandler(
			simpleAnthropicOKStep("claude-sonnet-4-5-20250929", "t1"),
			simpleAnthropicOKStep("claude-sonnet-4-5-20250929", "t2"),
			simpleAnthropicOKStep("claude-sonnet-4-5-20250929", "t3"),
		)
		client := newAnthropicCustomTestClient(t, handler, Config{Model: "claude-sonnet-4-5-20250929"})

		tools := []ToolDef{
			{Name: "tool_a", Description: "first", Parameters: json.RawMessage(`{"type":"object"}`)},
			{Name: "run_code", Description: "second", Parameters: json.RawMessage(`{"type":"object","properties":{"code":{"type":"string"}}}`)},
		}

		// Turn 1: [U0] -> tools[-1], system, U0 (3 breakpoints).
		h1 := []Message{TextMessage(RoleUser, "start")}
		if _, err := client.Stream(context.Background(), Request{System: "sys prompt", Tools: tools, Messages: h1}, nil); err != nil {
			t.Fatalf("turn 1 failed: %v", err)
		}

		// Turn 2: [U0, A0(thinking+redacted+tool_use), U1(tool_result)] -> tools[-1], system, U0, U1 (4 breakpoints).
		a0 := BlocksMessage(RoleAssistant,
			ThinkingContentBlock("plan 1", "sig_1", ProtocolAnthropic),
			ProviderBlock(ProtocolAnthropic, "redacted_thinking", json.RawMessage(`{"type":"redacted_thinking","data":"red_1"}`)),
			ToolCallBlock(ToolCall{ID: "call_1", Name: "run_code", Arguments: json.RawMessage(`{"code":"1"}`)}),
		)
		h2 := append(CloneMessages(h1), a0, ToolResultMessage("call_1", "run_code", "1", false))
		if _, err := client.Stream(context.Background(), Request{System: "sys prompt", Tools: tools, Messages: h2}, nil); err != nil {
			t.Fatalf("turn 2 failed: %v", err)
		}

		// Turn 3: [U0, A0, U1, A1(thinking only), U2] -> tools[-1], system, U1 (previous user), U2 (tail) (4 breakpoints).
		a1 := BlocksMessage(RoleAssistant,
			ThinkingContentBlock("plan 2", "sig_2", ProtocolAnthropic),
			ProviderBlock(ProtocolAnthropic, "redacted_thinking", json.RawMessage(`{"type":"redacted_thinking","data":"red_2"}`)),
		)
		h3 := append(CloneMessages(h2), a1, BlocksMessage(RoleUser, TextBlock("continue"), TextBlock("")))
		if _, err := client.Stream(context.Background(), Request{System: "sys prompt", Tools: tools, Messages: h3}, nil); err != nil {
			t.Fatalf("turn 3 failed: %v", err)
		}

		recs := handler.Recorded()
		if len(recs) != 3 {
			t.Fatalf("recorded = %d, want 3", len(recs))
		}

		// Turn 1 assertions.
		if got := countCacheControlMarkers(t, recs[0].Body); got != 3 {
			t.Fatalf("turn 1 cache_control count = %d, want 3: %s", got, recs[0].Body)
		}
		var req1 anthropicRequest
		if err := json.Unmarshal(recs[0].Body, &req1); err != nil {
			t.Fatalf("unmarshal req1: %v", err)
		}
		if req1.Tools[0].CacheControl != nil || req1.Tools[1].CacheControl == nil || req1.Tools[1].CacheControl.Type != "ephemeral" {
			t.Fatalf("expected cache_control only on last tool, got %+v", req1.Tools)
		}
		if req1.System == nil || len(req1.System.Blocks) != 1 || req1.System.Blocks[0].CacheControl == nil || req1.System.Blocks[0].CacheControl.Type != "ephemeral" {
			t.Fatalf("expected system block array with ephemeral cache_control, got %+v", req1.System)
		}
		if req1.Messages[0].Content[0].CacheControl == nil {
			t.Fatalf("expected cache_control on U0 in turn 1")
		}

		// Turn 2 assertions: breakpoints on U0 and U1 (total 4).
		if got := countCacheControlMarkers(t, recs[1].Body); got != 4 {
			t.Fatalf("turn 2 cache_control count = %d, want 4: %s", got, recs[1].Body)
		}
		var req2 anthropicRequest
		if err := json.Unmarshal(recs[1].Body, &req2); err != nil {
			t.Fatalf("unmarshal req2: %v", err)
		}
		if req2.Messages[0].Content[0].CacheControl == nil || req2.Messages[2].Content[0].CacheControl == nil {
			t.Fatalf("turn 2 expected cache_control on U0 and U1, got %+v", req2.Messages)
		}
		for _, blk := range req2.Messages[1].Content {
			if blk.CacheControl != nil {
				t.Fatalf("turn 2 unexpectedly cached A0 block %+v", blk)
			}
		}

		// Turn 3 assertions: rolling window moved from (U0, U1) -> (U1, U2); trailing empty text block skipped; total <= 4.
		if got := countCacheControlMarkers(t, recs[2].Body); got != 4 {
			t.Fatalf("turn 3 cache_control count = %d, want 4: %s", got, recs[2].Body)
		}
		var req3 anthropicRequest
		if err := json.Unmarshal(recs[2].Body, &req3); err != nil {
			t.Fatalf("unmarshal req3: %v", err)
		}
		if req3.Messages[0].Content[0].CacheControl != nil {
			t.Fatalf("turn 3 should have rolled prefix breakpoint off U0")
		}
		if req3.Messages[2].Content[0].CacheControl == nil {
			t.Fatalf("turn 3 expected rolling prefix breakpoint on U1")
		}
		// U2 had [TextBlock("continue"), TextBlock("")]: empty text block must be omitted
		// on the wire and cache_control must land on the non-empty "continue" block.
		if len(req3.Messages[4].Content) != 1 || req3.Messages[4].Content[0].Text != "continue" || req3.Messages[4].Content[0].CacheControl == nil {
			t.Fatalf("turn 3 expected single cached non-empty text block in U2, got %+v", req3.Messages[4].Content)
		}
		// Verify thinking/redacted_thinking never got cache_control in raw JSON.
		for _, msg := range req3.Messages {
			for _, blk := range msg.Content {
				if (blk.Type == "thinking" || blk.Type == "redacted_thinking") && blk.CacheControl != nil {
					t.Fatalf("cache_control placed on forbidden block type %q", blk.Type)
				}
			}
		}
	})

	t.Run("long history without tools or system still stays bounded at 2 message breakpoints", func(t *testing.T) {
		handler := NewMockHandler(simpleAnthropicOKStep("claude-sonnet-4-5-20250929", "ok"))
		client := newAnthropicCustomTestClient(t, handler, Config{Model: "claude-sonnet-4-5-20250929"})

		var msgs []Message
		for i := 0; i < 6; i++ {
			msgs = append(msgs, TextMessage(RoleUser, "u"), TextMessage(RoleAssistant, "a"))
		}
		msgs = append(msgs, TextMessage(RoleUser, "final"))

		if _, err := client.Stream(context.Background(), Request{Messages: msgs}, nil); err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		if got := countCacheControlMarkers(t, handler.Recorded()[0].Body); got != 2 {
			t.Fatalf("cache_control count = %d, want 2: %s", got, handler.Recorded()[0].Body)
		}
	})

	t.Run("explicit opt-out via Capabilities or WithCapabilitiesResolver disables all cache_control and uses string system", func(t *testing.T) {
		handler := NewMockHandler(
			simpleAnthropicOKStep("gateway-model", "ok1"),
			simpleAnthropicOKStep("gateway-no-cache", "ok2"),
		)
		// Opt-out via Config.Capabilities.
		client1 := newAnthropicCustomTestClient(t, handler, Config{
			Model:        "gateway-model",
			Capabilities: Capabilities{PromptCaching: CapabilityUnsupported},
		})
		if _, err := client1.Stream(context.Background(), Request{
			System: "plain system",
			Tools:  []ToolDef{{Name: "run_code", Parameters: json.RawMessage(`{"type":"object"}`)}},
			Messages: []Message{
				TextMessage(RoleUser, "hello"),
				TextMessage(RoleAssistant, "hi"),
				TextMessage(RoleUser, "again"),
			},
		}, nil); err != nil {
			t.Fatalf("client1 Stream failed: %v", err)
		}

		// Opt-out dynamically via WithCapabilitiesResolver on switched model.
		client2 := newAnthropicCustomTestClient(t, handler, Config{
			Model: "claude-sonnet-4-5-20250929",
		}, WithCapabilitiesResolver(func(model string) Capabilities {
			if model == "gateway-no-cache" {
				return Capabilities{PromptCaching: CapabilityUnsupported}
			}
			return Capabilities{}
		}))
		if _, err := client2.Stream(context.Background(), Request{
			Model:    "gateway-no-cache",
			System:   "gateway system",
			Tools:    []ToolDef{{Name: "run_code", Parameters: json.RawMessage(`{"type":"object"}`)}},
			Messages: []Message{TextMessage(RoleUser, "hello")},
		}, nil); err != nil {
			t.Fatalf("client2 Stream failed: %v", err)
		}

		recs := handler.Recorded()
		for i, rec := range recs {
			if got := countCacheControlMarkers(t, rec.Body); got != 0 {
				t.Fatalf("rec[%d] cache_control count = %d, want 0: %s", i, got, rec.Body)
			}
			var rawMap map[string]json.RawMessage
			if err := json.Unmarshal(rec.Body, &rawMap); err != nil {
				t.Fatalf("unmarshal rec[%d]: %v", i, err)
			}
			var sysStr string
			if err := json.Unmarshal(rawMap["system"], &sysStr); err != nil {
				t.Fatalf("rec[%d] expected plain JSON string system when caching disabled, got %s", i, rawMap["system"])
			}
		}
	})
}

func TestAnthropicThinkingEffortMappingExtendedAndAdaptive(t *testing.T) {
	tempVal := 0.3

	cases := []struct {
		name          string
		model         string
		effort        ReasoningEffort
		wantErr       bool
		wantThinkType string
		wantBudget    int
		wantOutEffort string
		wantMaxTokens int
		wantTempKept  bool
	}{
		// Extended thinking (Claude 4.5 / 3.7 / 4.0)
		{name: "sonnet-4.5 default", model: "claude-sonnet-4-5-20250929", effort: EffortDefault, wantMaxTokens: 16384, wantTempKept: true},
		{name: "sonnet-4.5 off", model: "claude-sonnet-4-5-20250929", effort: EffortOff, wantThinkType: "disabled", wantMaxTokens: 16384, wantTempKept: true},
		{name: "sonnet-4.5 minimal", model: "claude-sonnet-4-5-20250929", effort: EffortMinimal, wantThinkType: "enabled", wantBudget: 1024, wantMaxTokens: 16384},
		{name: "sonnet-4.5 low", model: "claude-sonnet-4-5-20250929", effort: EffortLow, wantThinkType: "enabled", wantBudget: 2048, wantMaxTokens: 16384},
		{name: "sonnet-4.5 medium", model: "claude-sonnet-4-5-20250929", effort: EffortMedium, wantThinkType: "enabled", wantBudget: 4096, wantMaxTokens: 16384},
		{name: "sonnet-4.5 high", model: "claude-sonnet-4-5-20250929", effort: EffortHigh, wantThinkType: "enabled", wantBudget: 8192, wantMaxTokens: 16384},
		{name: "sonnet-4.5 xhigh expands default max_tokens", model: "claude-sonnet-4-5-20250929", effort: EffortXHigh, wantThinkType: "enabled", wantBudget: 16384, wantMaxTokens: 20480},
		{name: "sonnet-4 dated uses extended not adaptive", model: "claude-sonnet-4-20250514", effort: EffortMedium, wantThinkType: "enabled", wantBudget: 4096, wantMaxTokens: 16384},
		{name: "claude-3-7-sonnet uses extended", model: "claude-3-7-sonnet-20250219", effort: EffortHigh, wantThinkType: "enabled", wantBudget: 8192, wantMaxTokens: 16384},

		// Adaptive thinking (Claude 4.6+ / Claude 5+)
		{name: "opus-4.6 default", model: "claude-opus-4-6", effort: EffortDefault, wantMaxTokens: 16384, wantTempKept: true},
		{name: "opus-4.6 off", model: "claude-opus-4-6", effort: EffortOff, wantThinkType: "disabled", wantMaxTokens: 16384, wantTempKept: true},
		{name: "opus-4.6 minimal -> low", model: "claude-opus-4-6", effort: EffortMinimal, wantThinkType: "adaptive", wantOutEffort: "low", wantMaxTokens: 16384},
		{name: "opus-4.6 low", model: "claude-opus-4-6", effort: EffortLow, wantThinkType: "adaptive", wantOutEffort: "low", wantMaxTokens: 16384},
		{name: "sonnet-4.6 medium", model: "claude-sonnet-4-6-20260217", effort: EffortMedium, wantThinkType: "adaptive", wantOutEffort: "medium", wantMaxTokens: 16384},
		{name: "opus-4.6 dot high", model: "claude-opus-4.6", effort: EffortHigh, wantThinkType: "adaptive", wantOutEffort: "high", wantMaxTokens: 16384},
		{name: "opus-4.6 xhigh -> max", model: "claude-opus-4-6", effort: EffortXHigh, wantThinkType: "adaptive", wantOutEffort: "max", wantMaxTokens: 16384},
		{name: "claude-sonnet-5 off", model: "anthropic/claude-sonnet-5", effort: EffortOff, wantThinkType: "disabled", wantMaxTokens: 16384, wantTempKept: true},
		{name: "claude-sonnet-5 high", model: "anthropic/claude-sonnet-5", effort: EffortHigh, wantThinkType: "adaptive", wantOutEffort: "high", wantMaxTokens: 16384},

		// Legacy non-reasoning models
		{name: "claude-3-5-sonnet default", model: "claude-3-5-sonnet-20241022", effort: EffortDefault, wantMaxTokens: 8192, wantTempKept: true},
		{name: "claude-3-5-sonnet off omits thinking", model: "claude-3-5-sonnet-20241022", effort: EffortOff, wantMaxTokens: 8192, wantTempKept: true},
		{name: "claude-3-5-sonnet high rejected", model: "claude-3-5-sonnet-20241022", effort: EffortHigh, wantErr: true},
		{name: "claude-3-haiku default", model: "claude-3-haiku-20240307", effort: EffortDefault, wantMaxTokens: 4096, wantTempKept: true},

		// Custom unknown gateway model
		{name: "custom model off omits thinking", model: "my-custom-claude", effort: EffortOff, wantMaxTokens: 16384, wantTempKept: true},
		{name: "custom model medium uses extended", model: "my-custom-claude", effort: EffortMedium, wantThinkType: "enabled", wantBudget: 4096, wantMaxTokens: 16384},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handler := NewMockHandler(simpleAnthropicOKStep(tc.model, "ok"))
			client := newAnthropicCustomTestClient(t, handler, Config{Model: tc.model})

			_, err := client.Stream(context.Background(), Request{
				Model:       tc.model,
				Effort:      tc.effort,
				Temperature: &tempVal,
				Messages:    []Message{TextMessage(RoleUser, "hi")},
			}, nil)
			if tc.wantErr {
				if err == nil || ErrorKindOf(err) != ErrKindBadRequest {
					t.Fatalf("expected ErrKindBadRequest, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Stream failed: %v", err)
			}

			var sent anthropicRequest
			if err := json.Unmarshal(handler.Recorded()[0].Body, &sent); err != nil {
				t.Fatalf("unmarshal sent: %v", err)
			}
			if sent.MaxTokens != tc.wantMaxTokens {
				t.Fatalf("max_tokens = %d, want %d", sent.MaxTokens, tc.wantMaxTokens)
			}
			if tc.wantThinkType == "" {
				if sent.Thinking != nil {
					t.Fatalf("expected nil thinking, got %+v", sent.Thinking)
				}
			} else {
				if sent.Thinking == nil || sent.Thinking.Type != tc.wantThinkType || sent.Thinking.BudgetTokens != tc.wantBudget {
					t.Fatalf("thinking = %+v, want type=%q budget=%d", sent.Thinking, tc.wantThinkType, tc.wantBudget)
				}
			}
			if tc.wantOutEffort == "" {
				if sent.OutputConfig != nil {
					t.Fatalf("expected nil output_config, got %+v", sent.OutputConfig)
				}
			} else {
				if sent.OutputConfig == nil || sent.OutputConfig.Effort != tc.wantOutEffort {
					t.Fatalf("output_config = %+v, want effort=%q", sent.OutputConfig, tc.wantOutEffort)
				}
			}
			if tc.wantTempKept {
				if sent.Temperature == nil || *sent.Temperature != tempVal {
					t.Fatalf("expected temperature %v kept, got %v", tempVal, sent.Temperature)
				}
			} else {
				if sent.Temperature != nil {
					t.Fatalf("expected temperature omitted when thinking enabled, got %v", *sent.Temperature)
				}
			}
		})
	}
}

func TestAnthropicDefaultMaxTokensBumpOverridesAndConstraints(t *testing.T) {
	t.Run("explicit Config and Request MaxTokens override default", func(t *testing.T) {
		handler := NewMockHandler(
			simpleAnthropicOKStep("claude-sonnet-4-5-20250929", "1"),
			simpleAnthropicOKStep("claude-sonnet-4-5-20250929", "2"),
		)
		client := newAnthropicCustomTestClient(t, handler, Config{
			Model:     "claude-sonnet-4-5-20250929",
			MaxTokens: 6000,
		})
		if _, err := client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "a")}}, nil); err != nil {
			t.Fatalf("cfg override failed: %v", err)
		}
		if _, err := client.Stream(context.Background(), Request{MaxTokens: 32768, Messages: []Message{TextMessage(RoleUser, "b")}}, nil); err != nil {
			t.Fatalf("req override failed: %v", err)
		}

		var r1, r2 anthropicRequest
		_ = json.Unmarshal(handler.Recorded()[0].Body, &r1)
		_ = json.Unmarshal(handler.Recorded()[1].Body, &r2)
		if r1.MaxTokens != 6000 {
			t.Fatalf("r1.MaxTokens = %d, want 6000", r1.MaxTokens)
		}
		if r2.MaxTokens != 32768 {
			t.Fatalf("r2.MaxTokens = %d, want 32768", r2.MaxTokens)
		}
	})

	t.Run("Capabilities.MaxOutputTokens clamps default, explicit, and xhigh expansion", func(t *testing.T) {
		handler := NewMockHandler(
			simpleAnthropicOKStep("claude-sonnet-4-5-20250929", "1"),
			simpleAnthropicOKStep("claude-sonnet-4-5-20250929", "2"),
			simpleAnthropicOKStep("claude-sonnet-4-5-20250929", "3"),
		)
		client := newAnthropicCustomTestClient(t, handler, Config{
			Model:        "claude-sonnet-4-5-20250929",
			Capabilities: Capabilities{MaxOutputTokens: 8192},
		})
		// Default 16384 clamped to 8192.
		if _, err := client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "a")}}, nil); err != nil {
			t.Fatalf("step 1: %v", err)
		}
		// Explicit 20000 clamped to 8192.
		if _, err := client.Stream(context.Background(), Request{MaxTokens: 20000, Messages: []Message{TextMessage(RoleUser, "b")}}, nil); err != nil {
			t.Fatalf("step 2: %v", err)
		}
		// EffortXHigh cannot exceed MaxOutputTokens=8192 and clamps budget_tokens to 6144 (< 8192).
		if _, err := client.Stream(context.Background(), Request{Effort: EffortXHigh, Messages: []Message{TextMessage(RoleUser, "c")}}, nil); err != nil {
			t.Fatalf("step 3: %v", err)
		}

		var r1, r2, r3 anthropicRequest
		_ = json.Unmarshal(handler.Recorded()[0].Body, &r1)
		_ = json.Unmarshal(handler.Recorded()[1].Body, &r2)
		_ = json.Unmarshal(handler.Recorded()[2].Body, &r3)
		if r1.MaxTokens != 8192 || r2.MaxTokens != 8192 || r3.MaxTokens != 8192 {
			t.Fatalf("expected all max_tokens clamped to 8192, got %d, %d, %d", r1.MaxTokens, r2.MaxTokens, r3.MaxTokens)
		}
		if r3.Thinking == nil || r3.Thinking.BudgetTokens != 6144 || r3.Thinking.BudgetTokens >= r3.MaxTokens {
			t.Fatalf("expected clamped budget_tokens=6144 < max_tokens=8192, got %+v", r3.Thinking)
		}
	})

	t.Run("explicit small max_tokens clamps extended budget and rejects <= 1024", func(t *testing.T) {
		handler := NewMockHandler(
			simpleAnthropicOKStep("claude-sonnet-4-5-20250929", "ok"),
			simpleAnthropicOKStep("claude-opus-4-6", "adaptive-ok"),
		)
		client := newAnthropicCustomTestClient(t, handler, Config{Model: "claude-sonnet-4-5-20250929"})

		// Explicit 4096 + EffortHigh (8192 desired) -> max_tokens stays 4096, budget clamps to 3072.
		if _, err := client.Stream(context.Background(), Request{
			MaxTokens: 4096,
			Effort:    EffortHigh,
			Messages:  []Message{TextMessage(RoleUser, "hi")},
		}, nil); err != nil {
			t.Fatalf("4096 + EffortHigh failed: %v", err)
		}
		var r1 anthropicRequest
		_ = json.Unmarshal(handler.Recorded()[0].Body, &r1)
		if r1.MaxTokens != 4096 || r1.Thinking == nil || r1.Thinking.BudgetTokens != 3072 {
			t.Fatalf("got max_tokens=%d thinking=%+v, want 4096 / budget 3072", r1.MaxTokens, r1.Thinking)
		}

		// Explicit 1024 + extended thinking fails cleanly (max_tokens must be > 1024).
		if _, err := client.Stream(context.Background(), Request{
			MaxTokens: 1024,
			Effort:    EffortMinimal,
			Messages:  []Message{TextMessage(RoleUser, "hi")},
		}, nil); err == nil || ErrorKindOf(err) != ErrKindBadRequest {
			t.Fatalf("expected ErrKindBadRequest for max_tokens=1024 with extended thinking, got %v", err)
		}

		// Negative Request.MaxTokens fails cleanly.
		if _, err := client.Stream(context.Background(), Request{
			MaxTokens: -5,
			Messages:  []Message{TextMessage(RoleUser, "hi")},
		}, nil); err == nil || ErrorKindOf(err) != ErrKindBadRequest {
			t.Fatalf("expected ErrKindBadRequest for negative Request.MaxTokens, got %v", err)
		}

		// Adaptive thinking on claude-opus-4-6 has no budget_tokens constraint and accepts max_tokens=1024.
		if _, err := client.Stream(context.Background(), Request{
			Model:     "claude-opus-4-6",
			MaxTokens: 1024,
			Effort:    EffortHigh,
			Messages:  []Message{TextMessage(RoleUser, "hi")},
		}, nil); err != nil {
			t.Fatalf("adaptive model with max_tokens=1024 failed: %v", err)
		}
	})
}

func TestAnthropicMultiTurnThinkingSignatureAndRedactedRoundTrip(t *testing.T) {
	const (
		sig1A    = "sig_turn1_partA_"
		sig1B    = "partB_999"
		sigEmpty = "sig_empty_thinking_777"
		redacted = "EmwKAhgB_redacted_opaque_turn1"
	)

	handler := NewMockHandler(
		// Turn 1: chunked thinking_delta + chunked signature_delta, redacted_thinking,
		// empty-text signed thinking block, text, and two interleaved tool_use blocks.
		MockStep{
			Chunks: []MockChunk{
				{Event: "message_start", Data: `{"type":"message_start","message":{"model":"claude-sonnet-4-5-20250929","usage":{"input_tokens":100,"cache_creation_input_tokens":80}}}`},
				{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`},
				{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"step one; "}}`},
				{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"step two"}}`},
				{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"` + sig1A + `"}}`},
				{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"` + sig1B + `"}}`},
				{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":0}`},
				{Event: "content_block_start", Data: `{"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"` + redacted + `"}}`},
				{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":1}`},
				{Event: "content_block_start", Data: `{"type":"content_block_start","index":2,"content_block":{"type":"thinking","thinking":""}}`},
				{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":2,"delta":{"type":"signature_delta","signature":"` + sigEmpty + `"}}`},
				{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":2}`},
				{Event: "content_block_start", Data: `{"type":"content_block_start","index":3,"content_block":{"type":"text","text":"Executing."}}`},
				{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":3}`},
				{Event: "content_block_start", Data: `{"type":"content_block_start","index":4,"content_block":{"type":"tool_use","id":"toolu_a","name":"run_code","input":{}}}`},
				{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":4,"delta":{"type":"input_json_delta","partial_json":"{\"code\":\"6*7\"}"}}`},
				{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":4}`},
				{Event: "message_delta", Data: `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":45}}`},
				{Event: "message_stop", Data: `{"type":"message_stop"}`},
			},
		},
		// Turn 2: replays full turn 1 assistant blocks -> another thinking + final text.
		MockStep{
			Chunks: []MockChunk{
				{Event: "message_start", Data: `{"type":"message_start","message":{"model":"claude-sonnet-4-5-20250929","usage":{"input_tokens":20,"cache_read_input_tokens":180}}}`},
				{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"verified 42","signature":"sig_turn2"}}`},
				{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":0}`},
				{Event: "content_block_start", Data: `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":"42"}}`},
				{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":1}`},
				{Event: "message_delta", Data: `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":15}}`},
				{Event: "message_stop", Data: `{"type":"message_stop"}`},
			},
		},
		// Turn 3: switching to legacy claude-3-5-sonnet strips thinking & redacted_thinking cleanly.
		simpleAnthropicOKStep("claude-3-5-sonnet-20241022", "legacy ok"),
	)

	client := newAnthropicCustomTestClient(t, handler, Config{Model: "claude-sonnet-4-5-20250929"})

	var emitted []string
	resp1, err := client.Stream(context.Background(), Request{
		Effort:   EffortMedium,
		Messages: []Message{TextMessage(RoleUser, "compute 6*7")},
	}, func(ev Event) error {
		b, _ := json.Marshal(ev)
		emitted = append(emitted, string(b))
		return nil
	})
	if err != nil {
		t.Fatalf("turn 1 failed: %v", err)
	}

	// Private signatures and redacted data must NEVER appear in public Event stream.
	evDump := strings.Join(emitted, "\n")
	for _, secret := range []string{sig1A, sig1B, sigEmpty, redacted} {
		if strings.Contains(evDump, secret) {
			t.Fatalf("private payload %q leaked into public events: %s", secret, evDump)
		}
	}

	// Verify 5 ordered blocks from turn 1.
	if len(resp1.Blocks) != 5 {
		t.Fatalf("len(resp1.Blocks) = %d, want 5: %+v", len(resp1.Blocks), resp1.Blocks)
	}
	if resp1.Blocks[0].Thinking.Text != "step one; step two" || resp1.Blocks[0].Thinking.Signature != sig1A+sig1B {
		t.Fatalf("block 0 mismatch: %+v", resp1.Blocks[0].Thinking)
	}
	if resp1.Blocks[1].Type != BlockProvider || resp1.Blocks[1].Provider.Kind != "redacted_thinking" {
		t.Fatalf("block 1 mismatch: %+v", resp1.Blocks[1])
	}
	if resp1.Blocks[2].Type != BlockThinking || resp1.Blocks[2].Thinking.Text != "" || resp1.Blocks[2].Thinking.Signature != sigEmpty {
		t.Fatalf("block 2 (empty signed thinking) mismatch: %+v", resp1.Blocks[2].Thinking)
	}

	// Turn 2: replay turn 1 history + tool_result.
	history := []Message{
		TextMessage(RoleUser, "compute 6*7"),
		resp1.Message(),
		ToolResultMessage("toolu_a", "run_code", "42", false),
	}
	resp2, err := client.Stream(context.Background(), Request{
		Effort:   EffortMedium,
		Messages: history,
	}, nil)
	if err != nil {
		t.Fatalf("turn 2 failed: %v", err)
	}
	if resp2.Content != "42" {
		t.Fatalf("resp2.Content = %q, want 42", resp2.Content)
	}

	// Inspect raw wire JSON of Turn 2 assistant blocks: exact order, signatures intact,
	// empty thinking still has `"thinking":""` key, and zero cache_control on thinking/redacted.
	var wireTurn2 struct {
		Messages []struct {
			Role    string            `json:"role"`
			Content []json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(handler.Recorded()[1].Body, &wireTurn2); err != nil {
		t.Fatalf("unmarshal turn 2 wire: %v", err)
	}
	aBlocks := wireTurn2.Messages[1].Content
	if len(aBlocks) != 5 {
		t.Fatalf("turn 2 assistant wire blocks = %d, want 5: %s", len(aBlocks), handler.Recorded()[1].Body)
	}
	wantOrder := []string{"thinking", "redacted_thinking", "thinking", "text", "tool_use"}
	for i, raw := range aBlocks {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal block %d: %v", i, err)
		}
		if m["type"] != wantOrder[i] {
			t.Fatalf("block[%d].type = %v, want %q", i, m["type"], wantOrder[i])
		}
		if i == 0 && (m["thinking"] != "step one; step two" || m["signature"] != sig1A+sig1B) {
			t.Fatalf("block[0] mismatch: %v", m)
		}
		if i == 1 && m["data"] != redacted {
			t.Fatalf("block[1] redacted_thinking mismatch: %v", m)
		}
		if i == 2 {
			if _, hasThinkingKey := m["thinking"]; !hasThinkingKey || m["thinking"] != "" || m["signature"] != sigEmpty {
				t.Fatalf("block[2] must always serialize \"thinking\":\"\" alongside signature, got %s", raw)
			}
		}
		if m["type"] == "thinking" || m["type"] == "redacted_thinking" {
			if _, hasCC := m["cache_control"]; hasCC {
				t.Fatalf("forbidden cache_control on %v block: %s", m["type"], raw)
			}
		}
	}

	// Turn 3: switch model to claude-3-5-sonnet (Reasoning=unsupported) -> thinking & redacted_thinking must be omitted.
	history = append(history, resp2.Message(), TextMessage(RoleUser, "summarize"))
	if _, err := client.Stream(context.Background(), Request{
		Model:    "claude-3-5-sonnet-20241022",
		Messages: history,
	}, nil); err != nil {
		t.Fatalf("turn 3 legacy switch failed: %v", err)
	}
	turn3Body := string(handler.Recorded()[2].Body)
	for _, forbidden := range []string{sig1A, sigEmpty, redacted, "sig_turn2", `"type":"thinking"`, `"type":"redacted_thinking"`} {
		if strings.Contains(turn3Body, forbidden) {
			t.Fatalf("legacy non-reasoning model received forbidden %q: %s", forbidden, turn3Body)
		}
	}
}

func TestAnthropicStreamRetryDiscardsPartialStateAndRebuilds(t *testing.T) {
	cases := []struct {
		name     string
		failStep MockStep
		wantKind ErrorKind
	}{
		{
			name: "mid-stream EOF after partial thinking, signature, redacted, text, and tool args",
			failStep: MockStep{
				Chunks: []MockChunk{
					{Event: "message_start", Data: `{"type":"message_start","message":{"model":"claude-sonnet-4-5-20250929","usage":{"input_tokens":50}}}`},
					{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`},
					{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"STALE_THINKING_ATTEMPT_1"}}`},
					{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"STALE_SIG_ATTEMPT_1"}}`},
					{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":0}`},
					{Event: "content_block_start", Data: `{"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"STALE_REDACTED_ATTEMPT_1"}}`},
					{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":1}`},
					{Event: "content_block_start", Data: `{"type":"content_block_start","index":2,"content_block":{"type":"text","text":"STALE_TEXT_ATTEMPT_1"}}`},
					{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":2}`},
					{Event: "content_block_start", Data: `{"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"toolu_stale","name":"run_code","input":{}}}`},
					{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":3,"delta":{"type":"input_json_delta","partial_json":"{\"code\":\"stale"}}`},
					// Unexpected EOF before content_block_stop / message_stop!
				},
			},
			wantKind: ErrKindStream,
		},
		{
			name: "in-stream SSE overloaded_error mid-thinking",
			failStep: MockStep{
				Chunks: []MockChunk{
					{Event: "message_start", Data: `{"type":"message_start","message":{"model":"claude-sonnet-4-5-20250929"}}`},
					{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"STALE_THINKING_ATTEMPT_1"}}`},
					{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"STALE_SIG_ATTEMPT_1"}}`},
					{Event: "error", Data: `{"type":"error","error":{"type":"overloaded_error","message":"temporarily overloaded"}}`},
				},
			},
			wantKind: ErrKindServer,
		},
		{
			name: "HTTP 529 overloaded with Retry-After",
			failStep: MockStep{
				StatusCode: 529,
				Headers:    map[string]string{"Retry-After": "2"},
				Body:       `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`,
			},
			wantKind: ErrKindServer,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handler := NewMockHandler(
				tc.failStep,
				// Attempt 2 (retry): clean complete response.
				MockStep{
					Chunks: []MockChunk{
						{Event: "message_start", Data: `{"type":"message_start","message":{"model":"claude-sonnet-4-5-20250929","usage":{"input_tokens":50}}}`},
						{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`},
						{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"CLEAN_THINKING_ATTEMPT_2"}}`},
						{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"CLEAN_SIG_ATTEMPT_2"}}`},
						{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":0}`},
						{Event: "content_block_start", Data: `{"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"CLEAN_REDACTED_ATTEMPT_2"}}`},
						{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":1}`},
						{Event: "content_block_start", Data: `{"type":"content_block_start","index":2,"content_block":{"type":"text","text":"CLEAN_TEXT_ATTEMPT_2"}}`},
						{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":2}`},
						{Event: "content_block_start", Data: `{"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"toolu_clean","name":"run_code","input":{}}}`},
						{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":3,"delta":{"type":"input_json_delta","partial_json":"{\"code\":\"2+2\"}"}}`},
						{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":3}`},
						{Event: "message_delta", Data: `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":30}}`},
						{Event: "message_stop", Data: `{"type":"message_stop"}`},
					},
				},
				// Turn 2: verifies only clean attempt 2 blocks are replayed.
				simpleAnthropicOKStep("claude-sonnet-4-5-20250929", "done"),
			)

			client := newAnthropicCustomTestClient(t, handler, Config{Model: "claude-sonnet-4-5-20250929"})
			req := Request{
				Effort:   EffortMedium,
				Messages: []Message{TextMessage(RoleUser, "compute 2+2")},
			}

			// Attempt 1 fails with a retryable error and zero finalized output.
			var ready1, done1 int
			resp1, err := client.Stream(context.Background(), req, func(ev Event) error {
				if ev.Type == EventToolCallReady {
					ready1++
				}
				if ev.Type == EventDone {
					done1++
				}
				return nil
			})
			if err == nil {
				t.Fatalf("expected attempt 1 to fail")
			}
			if ErrorKindOf(err) != tc.wantKind || !IsRetryableError(err) {
				t.Fatalf("attempt 1 err = %v (kind=%q, retryable=%v), want kind=%q retryable=true", err, ErrorKindOf(err), IsRetryableError(err), tc.wantKind)
			}
			if ready1 != 0 || done1 != 0 || len(resp1.Blocks) != 0 || resp1.Content != "" || resp1.Thinking != "" {
				t.Fatalf("failed attempt 1 must return empty response and zero ready/done events, got resp=%+v ready=%d done=%d", resp1, ready1, done1)
			}

			// Attempt 2 (retry) succeeds with cleanly rebuilt blocks.
			resp2, err := client.Stream(context.Background(), req, nil)
			if err != nil {
				t.Fatalf("attempt 2 retry failed: %v", err)
			}
			if resp2.Thinking != "CLEAN_THINKING_ATTEMPT_2" || resp2.Content != "CLEAN_TEXT_ATTEMPT_2" || len(resp2.ToolCalls) != 1 || resp2.ToolCalls[0].ID != "toolu_clean" {
				t.Fatalf("attempt 2 response mismatch: %+v", resp2)
			}
			if len(resp2.Blocks) != 4 || resp2.Blocks[0].Thinking.Signature != "CLEAN_SIG_ATTEMPT_2" {
				t.Fatalf("attempt 2 blocks mismatch: %+v", resp2.Blocks)
			}

			// Turn 2 replays ONLY attempt 2's blocks, with zero trace of attempt 1's partial outputs.
			_, err = client.Stream(context.Background(), Request{
				Effort: EffortMedium,
				Messages: []Message{
					TextMessage(RoleUser, "compute 2+2"),
					resp2.Message(),
					ToolResultMessage("toolu_clean", "run_code", "4", false),
				},
			}, nil)
			if err != nil {
				t.Fatalf("turn 2 failed: %v", err)
			}
			turn2Body := string(handler.Recorded()[2].Body)
			for _, stale := range []string{"STALE_THINKING_ATTEMPT_1", "STALE_SIG_ATTEMPT_1", "STALE_REDACTED_ATTEMPT_1", "STALE_TEXT_ATTEMPT_1", "toolu_stale"} {
				if strings.Contains(turn2Body, stale) {
					t.Fatalf("turn 2 leaked stale attempt 1 output %q: %s", stale, turn2Body)
				}
			}
			for _, clean := range []string{"CLEAN_THINKING_ATTEMPT_2", "CLEAN_SIG_ATTEMPT_2", "CLEAN_REDACTED_ATTEMPT_2", "CLEAN_TEXT_ATTEMPT_2", "toolu_clean"} {
				if !strings.Contains(turn2Body, clean) {
					t.Fatalf("turn 2 missing rebuilt attempt 2 output %q: %s", clean, turn2Body)
				}
			}
		})
	}
}

func TestAnthropicEdgeCasesEmptyToolResultThinkingSwitchHistoryAndStreamGuards(t *testing.T) {
	t.Run("empty tool_result omits content key and avoids cache_control", func(t *testing.T) {
		handler := NewMockHandler(simpleAnthropicOKStep("claude-sonnet-4-5-20250929", "ok"))
		client := newAnthropicCustomTestClient(t, handler, Config{Model: "claude-sonnet-4-5-20250929"})

		_, err := client.Stream(context.Background(), Request{
			Messages: []Message{
				TextMessage(RoleUser, "run noop"),
				AssistantMessage("", ToolCall{ID: "call_empty", Name: "noop", Arguments: json.RawMessage(`{}`)}),
				ToolResultMessage("call_empty", "noop", "", false),
			},
		}, nil)
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		var wire struct {
			Messages []struct {
				Role    string           `json:"role"`
				Content []map[string]any `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(handler.Recorded()[0].Body, &wire); err != nil {
			t.Fatalf("unmarshal wire: %v", err)
		}
		trBlock := wire.Messages[2].Content[0]
		if _, hasContent := trBlock["content"]; hasContent {
			t.Fatalf("empty tool_result must omit \"content\" key, got %v", trBlock)
		}
		if _, hasCC := trBlock["cache_control"]; hasCC {
			t.Fatalf("empty tool_result must not carry cache_control, got %v", trBlock)
		}
	})

	t.Run("switching to non-reasoning model omits thinking-only assistant turn instead of emitting empty text", func(t *testing.T) {
		handler := NewMockHandler(simpleAnthropicOKStep("claude-3-5-haiku-20241022", "ok"))
		client := newAnthropicCustomTestClient(t, handler, Config{Model: "claude-3-5-haiku-20241022"})

		_, err := client.Stream(context.Background(), Request{
			Messages: []Message{
				TextMessage(RoleUser, "first question"),
				BlocksMessage(RoleAssistant,
					ThinkingContentBlock("exhausted max_tokens while thinking", "sig_only", ProtocolAnthropic),
					ProviderBlock(ProtocolAnthropic, "redacted_thinking", json.RawMessage(`{"type":"redacted_thinking","data":"red_only"}`)),
				),
				TextMessage(RoleUser, "follow up"),
			},
		}, nil)
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		body := string(handler.Recorded()[0].Body)
		if strings.Contains(body, `"text":""`) {
			t.Fatalf("must not emit empty text block on wire: %s", body)
		}
		var sent anthropicRequest
		if err := json.Unmarshal(handler.Recorded()[0].Body, &sent); err != nil {
			t.Fatalf("unmarshal sent: %v", err)
		}
		// Thinking-only assistant message is omitted and adjacent user turns coalesce cleanly.
		if len(sent.Messages) != 1 || sent.Messages[0].Role != "user" || len(sent.Messages[0].Content) != 2 {
			t.Fatalf("expected coalesced single user message with 2 text blocks, got %+v", sent.Messages)
		}
	})

	t.Run("active effort downgrades on unsigned active tool-use chain and resumes on fresh user turn", func(t *testing.T) {
		handler := NewMockHandler(
			simpleAnthropicOKStep("claude-sonnet-4-5-20250929", "finished tool"),
			simpleAnthropicOKStep("claude-sonnet-4-5-20250929", "new turn"),
		)
		client := newAnthropicCustomTestClient(t, handler, Config{Model: "claude-sonnet-4-5-20250929"})

		// Step 1: trailing tool_result references an assistant tool_use with NO thinking block.
		_, err := client.Stream(context.Background(), Request{
			Effort: EffortXHigh,
			Messages: []Message{
				TextMessage(RoleUser, "run code"),
				AssistantMessage("", ToolCall{ID: "call_1", Name: "run_code", Arguments: json.RawMessage(`{"code":"1"}`)}),
				ToolResultMessage("call_1", "run_code", "1", false),
			},
		}, nil)
		if err != nil {
			t.Fatalf("step 1 failed: %v", err)
		}

		// Step 2: once assistant answered and a fresh user turn starts, thinking is re-enabled.
		_, err = client.Stream(context.Background(), Request{
			Effort: EffortHigh,
			Messages: []Message{
				TextMessage(RoleUser, "run code"),
				AssistantMessage("", ToolCall{ID: "call_1", Name: "run_code", Arguments: json.RawMessage(`{"code":"1"}`)}),
				ToolResultMessage("call_1", "run_code", "1", false),
				TextMessage(RoleAssistant, "Result is 1."),
				TextMessage(RoleUser, "now explain why"),
			},
		}, nil)
		if err != nil {
			t.Fatalf("step 2 failed: %v", err)
		}

		var r1, r2 anthropicRequest
		_ = json.Unmarshal(handler.Recorded()[0].Body, &r1)
		_ = json.Unmarshal(handler.Recorded()[1].Body, &r2)
		if r1.Thinking != nil || r1.MaxTokens != 16384 {
			t.Fatalf("step 1 should downgrade thinking and keep default 16384 max_tokens, got thinking=%+v max_tokens=%d", r1.Thinking, r1.MaxTokens)
		}
		if r2.Thinking == nil || r2.Thinking.Type != "enabled" || r2.Thinking.BudgetTokens != 8192 {
			t.Fatalf("step 2 should enable thinking on fresh user turn, got %+v", r2.Thinking)
		}
	})

	t.Run("provider-prefixed legacy models reject active effort and embedded aliases avoid false adaptive match", func(t *testing.T) {
		handler := NewMockHandler(simpleAnthropicOKStep("my-proxy-claude-5-fast", "ok"))
		client := newAnthropicCustomTestClient(t, handler, Config{Model: "claude-sonnet-4-5-20250929"})

		for _, legacy := range []string{
			"anthropic/claude-3-5-sonnet-20241022",
			"us.anthropic.claude-3-haiku-20240307-v1:0",
			"claude-2.1",
		} {
			if _, err := client.Stream(context.Background(), Request{
				Model:    legacy,
				Effort:   EffortHigh,
				Messages: []Message{TextMessage(RoleUser, "hi")},
			}, nil); err == nil || ErrorKindOf(err) != ErrKindBadRequest {
				t.Fatalf("expected ErrKindBadRequest for active effort on %q, got %v", legacy, err)
			}
		}

		// Arbitrary alias embedding "claude-5" in the middle must NOT falsely trigger adaptive thinking.
		if _, err := client.Stream(context.Background(), Request{
			Model:    "my-proxy-claude-5-fast",
			Effort:   EffortMedium,
			Messages: []Message{TextMessage(RoleUser, "hi")},
		}, nil); err != nil {
			t.Fatalf("custom alias failed: %v", err)
		}
		var sent anthropicRequest
		_ = json.Unmarshal(handler.Recorded()[0].Body, &sent)
		if sent.Thinking == nil || sent.Thinking.Type != "enabled" || sent.OutputConfig != nil {
			t.Fatalf("embedded alias should use extended thinking (not adaptive), got thinking=%+v output_config=%+v", sent.Thinking, sent.OutputConfig)
		}
	})

	t.Run("unknown-index, closed-block, mismatched, and post-message_stop deltas stay synchronized", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "message_start", Data: `{"type":"message_start","message":{"model":"claude-sonnet-4-5-20250929"}}`},
				{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`},
				{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"valid thought"}}`},
				{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"WRONG_TYPE_DELTA"}}`},
				{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig_ok"}}`},
				{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":0}`},
				{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"CLOSED_DELTA"}}`},
				{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":99,"delta":{"type":"thinking_delta","thinking":"ORPHAN_THINKING"}}`},
				{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":99,"delta":{"type":"text_delta","text":"ORPHAN_TEXT"}}`},
				{Event: "content_block_start", Data: `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":"final answer"}}`},
				// Leave index 1 unclosed to verify message_stop still stops processing immediately.
				{Event: "message_delta", Data: `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`},
				{Event: "message_stop", Data: `{"type":"message_stop"}`},
				{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"AFTER_STOP"}}`},
			},
		})
		client := newAnthropicCustomTestClient(t, handler, Config{Model: "claude-sonnet-4-5-20250929"})

		var events []Event
		resp, err := client.Stream(context.Background(), Request{
			Messages: []Message{TextMessage(RoleUser, "test")},
		}, func(ev Event) error {
			events = append(events, ev)
			return nil
		})
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		if resp.Thinking != "valid thought" || resp.Content != "final answer" {
			t.Fatalf("resp summaries = (thinking=%q, content=%q), want (%q, %q)", resp.Thinking, resp.Content, "valid thought", "final answer")
		}
		msg := resp.Message()
		if msg.ThinkingContent() != resp.Thinking || msg.TextContent() != resp.Content {
			t.Fatalf("Response.Message() out of sync with resp summaries: msg=(%q,%q) resp=(%q,%q)", msg.ThinkingContent(), msg.TextContent(), resp.Thinking, resp.Content)
		}
		if len(events) == 0 || events[len(events)-1].Type != EventDone {
			t.Fatalf("EventDone must be the final event emitted, got %+v", events)
		}
		for _, ev := range events {
			for _, bad := range []string{"WRONG_TYPE_DELTA", "CLOSED_DELTA", "ORPHAN_THINKING", "ORPHAN_TEXT", "AFTER_STOP"} {
				if strings.Contains(ev.Text, bad) || strings.Contains(ev.Thinking, bad) {
					t.Fatalf("unexpected stray delta %q emitted in event %+v", bad, ev)
				}
			}
		}
	})
}

func TestAnthropicFantasySinglePrefixEndpointsNoRetriesAndExplicitZeroUsage(t *testing.T) {
	t.Run("custom API prefixes append path once, send stop_sequences, and preserve explicit zero usage", func(t *testing.T) {
		okStep := MockStep{
			Chunks: []MockChunk{
				{Event: "message_start", Data: `{"type":"message_start","message":{"model":"claude-sonnet-4-5","usage":{"input_tokens":12,"cache_read_input_tokens":0}}}`},
				{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"done"}}`},
				{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":0}`},
				{Event: "message_delta", Data: `{"type":"message_delta","delta":{"stop_reason":"stop_sequence"},"usage":{"output_tokens":0}}`},
				{Event: "message_stop", Data: `{"type":"message_stop"}`},
			},
		}
		cases := []struct {
			suffix   string
			wantPath string
		}{
			{"", "/v1/messages"},
			{"/v1", "/v1/messages"},
			{"/v1/messages", "/v1/messages"},
			{"/custom/gw", "/custom/gw/v1/messages"},
			{"/custom/gw/v1", "/custom/gw/v1/messages"},
			{"/custom/gw/messages", "/custom/gw/messages"},
		}
		for _, tc := range cases {
			handler := NewMockHandler(okStep)
			srv := httptest.NewServer(handler)
			client, err := NewClient(Config{
				Protocol: ProtocolAnthropic,
				BaseURL:  srv.URL + tc.suffix,
				Model:    "claude-sonnet-4-5",
				APIKey:   NewSecret("sk-ant-prefix"),
			}, WithHTTPClient(srv.Client()))
			if err != nil {
				srv.Close()
				t.Fatalf("NewClient(%q): %v", tc.suffix, err)
			}
			resp, err := client.Stream(context.Background(), Request{
				Messages:      []Message{TextMessage(RoleUser, "hi")},
				StopSequences: []string{"STOP_HERE"},
			}, nil)
			srv.Close()
			if err != nil {
				t.Fatalf("Stream(%q): %v", tc.suffix, err)
			}
			recs := handler.Recorded()
			if len(recs) != 1 || recs[0].Path != tc.wantPath {
				t.Fatalf("suffix %q: got path=%q count=%d, want %q/1", tc.suffix, recs[0].Path, len(recs), tc.wantPath)
			}
			if resp.StopReason != StopReasonStopSequence {
				t.Fatalf("StopReason = %q, want %q", resp.StopReason, StopReasonStopSequence)
			}
			var sent anthropicRequest
			if err := json.Unmarshal(recs[0].Body, &sent); err != nil {
				t.Fatalf("unmarshal sent: %v", err)
			}
			if len(sent.StopSequences) != 1 || sent.StopSequences[0] != "STOP_HERE" {
				t.Fatalf("stop_sequences = %v, want [STOP_HERE]", sent.StopSequences)
			}
			if resp.Usage.InputTokens == nil || *resp.Usage.InputTokens != 12 ||
				resp.Usage.OutputTokens == nil || *resp.Usage.OutputTokens != 0 ||
				resp.Usage.CacheReadTokens == nil || *resp.Usage.CacheReadTokens != 0 ||
				resp.Usage.CacheWriteTokens != nil || resp.Usage.TotalTokens != nil {
				t.Fatalf("explicit zero vs nil usage mismatch: %+v", resp.Usage)
			}
		}
	})

	t.Run("zero hidden SDK retries on retryable HTTP status", func(t *testing.T) {
		for _, status := range []int{http.StatusTooManyRequests, http.StatusInternalServerError, 529} {
			handler := NewMockHandler(MockStep{
				StatusCode: status,
				Body:       `{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`,
			})
			client, _ := newAnthropicTestClient(t, handler, "sk-ant-no-retry")
			if _, err := client.Stream(context.Background(), Request{
				Messages: []Message{TextMessage(RoleUser, "hi")},
			}, nil); err == nil {
				t.Fatalf("expected error for HTTP %d", status)
			}
			if got := len(handler.Recorded()); got != 1 {
				t.Fatalf("HTTP %d triggered %d requests, want exactly 1 (zero hidden SDK retries)", status, got)
			}
		}
	})
}

func TestAnthropicFantasyMessageStopKeepAliveAndPostStopDisconnect(t *testing.T) {
	t.Run("completes immediately after message_stop when server holds keep-alive connection open", func(t *testing.T) {
		unblock := make(chan struct{})
		defer close(unblock)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			frames := []string{
				"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-sonnet-4-5\",\"usage\":{\"input_tokens\":8}}}\n\n",
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"keep-alive ok\"}}\n\n",
				"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\n",
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			}
			for _, f := range frames {
				_, _ = io.WriteString(w, f)
				if flusher != nil {
					flusher.Flush()
				}
			}
			// Keep the HTTP stream open until client disconnects or test exits.
			select {
			case <-r.Context().Done():
			case <-unblock:
			}
		}))
		defer srv.Close()

		client, err := NewClient(Config{
			Protocol: ProtocolAnthropic,
			BaseURL:  srv.URL,
			Model:    "claude-sonnet-4-5",
			APIKey:   NewSecret("sk-ant-keepalive"),
		}, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		var gotDone bool
		resp, err := client.Stream(ctx, Request{
			Messages: []Message{TextMessage(RoleUser, "hi")},
		}, func(ev Event) error {
			if ev.Type == EventDone {
				gotDone = true
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Stream hung or failed on keep-alive after message_stop: %v", err)
		}
		if resp.Content != "keep-alive ok" || resp.StopReason != StopReasonEndTurn || !gotDone {
			t.Fatalf("unexpected resp: content=%q stop=%q gotDone=%v", resp.Content, resp.StopReason, gotDone)
		}
	})

	t.Run("ignores post-message_stop corrupted bytes and abrupt chunked TCP disconnect", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Errorf("ResponseWriter does not implement http.Hijacker")
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				t.Errorf("Hijack: %v", err)
				return
			}
			defer conn.Close()

			// Send chunked HTTP/1.1 SSE response through message_stop, then write
			// malformed chunk bytes and close TCP without the terminating 0-chunk.
			body := strings.Join([]string{
				"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-sonnet-4-5\"}}\n\n",
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"abrupt ok\"}}\n\n",
				"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n",
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			}, "")
			_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n")
			_, _ = rw.WriteString(fmt.Sprintf("%x\r\n%s\r\n", len(body), body))
			_ = rw.Flush()
			// Abruptly close TCP without sending terminating "0\r\n\r\n" chunk.
		}))
		defer srv.Close()

		client, err := NewClient(Config{
			Protocol: ProtocolAnthropic,
			BaseURL:  srv.URL,
			Model:    "claude-sonnet-4-5",
			APIKey:   NewSecret("sk-ant-disconnect"),
		}, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		resp, err := client.Stream(context.Background(), Request{
			Messages: []Message{TextMessage(RoleUser, "hi")},
		}, nil)
		if err != nil {
			t.Fatalf("Stream failed on post-message_stop abrupt disconnect: %v", err)
		}
		if resp.Content != "abrupt ok" || resp.StopReason != StopReasonEndTurn {
			t.Fatalf("unexpected resp: content=%q stop=%q", resp.Content, resp.StopReason)
		}
	})
}

func TestAnthropicFantasyNonRedactedProviderBlockReplay(t *testing.T) {
	handler := NewMockHandler(MockStep{
		Chunks: []MockChunk{
			{Event: "message_start", Data: `{"type":"message_start","message":{"model":"claude-sonnet-4-5"}}`},
			{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"ok"}}`},
			{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":0}`},
			{Event: "message_delta", Data: `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`},
			{Event: "message_stop", Data: `{"type":"message_stop"}`},
		},
	})
	client := newAnthropicCustomTestClient(t, handler, Config{Model: "claude-sonnet-4-5"})

	rawServerBlock := json.RawMessage(`{"type":"server_tool_use","id":"srvtool_1","name":"web_search","input":{"query":"doro"}}`)
	_, err := client.Stream(context.Background(), Request{
		Messages: []Message{
			TextMessage(RoleUser, "search"),
			{
				Role: RoleAssistant,
				Blocks: []ContentBlock{
					ProviderBlock(ProtocolAnthropic, "server_tool_use", rawServerBlock),
					TextBlock("found it"),
				},
			},
			TextMessage(RoleUser, "continue"),
		},
	}, nil)
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	recs := handler.Recorded()
	if len(recs) != 1 {
		t.Fatalf("expected 1 request, got %d", len(recs))
	}
	var sent map[string]any
	if err := json.Unmarshal(recs[0].Body, &sent); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	msgs, _ := sent["messages"].([]any)
	if len(msgs) < 2 {
		t.Fatalf("expected >=2 messages, got %v", sent["messages"])
	}
	asstContent, _ := msgs[1].(map[string]any)["content"].([]any)
	if len(asstContent) != 2 {
		t.Fatalf("expected 2 assistant content blocks, got %v", asstContent)
	}
	firstBlk, _ := asstContent[0].(map[string]any)
	if firstBlk["type"] != "server_tool_use" || firstBlk["id"] != "srvtool_1" {
		t.Fatalf("expected verbatim server_tool_use provider block replay, got %v", firstBlk)
	}
	if _, hasCC := firstBlk["cache_control"]; hasCC {
		t.Fatalf("raw provider block must not receive cache_control: %v", firstBlk)
	}
}

func TestAnthropicFantasyP2Hardenings(t *testing.T) {
	t.Run("empty tool_use id with input_json_delta returns ErrKindInvalidToolArgs without panic", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "message_start", Data: `{"type":"message_start","message":{"model":"claude-sonnet-4-5"}}`},
				{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"","name":"run_code","input":{}}}`},
				{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"code\":\"1\"}"}}`},
				{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":0}`},
				{Event: "message_delta", Data: `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`},
				{Event: "message_stop", Data: `{"type":"message_stop"}`},
			},
		})
		client := newAnthropicCustomTestClient(t, handler, Config{Model: "claude-sonnet-4-5"})
		_, err := client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "hi")}}, nil)
		if err == nil || ErrorKindOf(err) != ErrKindInvalidToolArgs {
			t.Fatalf("expected ErrKindInvalidToolArgs, got %v", err)
		}
	})

	t.Run("negative content_block_stop index returns ErrKindStream without panic", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "message_start", Data: `{"type":"message_start","message":{"model":"claude-sonnet-4-5"}}`},
				{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":-1}`},
				{Event: "message_delta", Data: `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`},
				{Event: "message_stop", Data: `{"type":"message_stop"}`},
			},
		})
		client := newAnthropicCustomTestClient(t, handler, Config{Model: "claude-sonnet-4-5"})
		_, err := client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "hi")}}, nil)
		if err == nil || ErrorKindOf(err) != ErrKindStream {
			t.Fatalf("expected ErrKindStream, got %v", err)
		}
	})

	t.Run("rejects duplicate tool_use IDs across distinct indices and overwritten unclosed tool_use blocks", func(t *testing.T) {
		cases := []struct {
			name   string
			chunks []MockChunk
		}{
			{
				name: "duplicate tool_use ID across indices 0 and 1",
				chunks: []MockChunk{
					{Event: "message_start", Data: `{"type":"message_start","message":{"model":"claude-sonnet-4-5"}}`},
					{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_same","name":"run_code","input":{}}}`},
					{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"code\":\"1\"}"}}`},
					{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":0}`},
					{Event: "content_block_start", Data: `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_same","name":"run_code","input":{}}}`},
					{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"code\":\"2\"}"}}`},
					{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":1}`},
					{Event: "message_delta", Data: `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`},
					{Event: "message_stop", Data: `{"type":"message_stop"}`},
				},
			},
			{
				name: "overwritten unclosed tool_use at index 0",
				chunks: []MockChunk{
					{Event: "message_start", Data: `{"type":"message_start","message":{"model":"claude-sonnet-4-5"}}`},
					{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_a","name":"run_code","input":{}}}`},
					{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"code\":\"1\"}"}}`},
					{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_b","name":"run_code","input":{}}}`},
					{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"code\":\"2\"}"}}`},
					{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":0}`},
					{Event: "message_delta", Data: `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`},
					{Event: "message_stop", Data: `{"type":"message_stop"}`},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				handler := NewMockHandler(MockStep{Chunks: tc.chunks})
				client := newAnthropicCustomTestClient(t, handler, Config{Model: "claude-sonnet-4-5"})
				var readyCount int
				_, err := client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "hi")}}, func(ev Event) error {
					if ev.Type == EventToolCallReady {
						readyCount++
					}
					return nil
				})
				if err == nil || ErrorKindOf(err) != ErrKindInvalidToolArgs {
					t.Fatalf("expected ErrKindInvalidToolArgs, got %v", err)
				}
				if readyCount != 0 {
					t.Fatalf("expected 0 EventToolCallReady, got %d", readyCount)
				}
			})
		}
	})

	t.Run("skips Anthropic server_tool_use from local tool execution even with streamed input_json_delta", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "message_start", Data: `{"type":"message_start","message":{"model":"claude-sonnet-4-5"}}`},
				{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{}}}`},
				{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"query\":\"doro\"}"}}`},
				{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":0}`},
				{Event: "content_block_start", Data: `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":"search answer"}}`},
				{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":1}`},
				{Event: "message_delta", Data: `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`},
				{Event: "message_stop", Data: `{"type":"message_stop"}`},
			},
		})
		client := newAnthropicCustomTestClient(t, handler, Config{Model: "claude-sonnet-4-5"})
		var toolEvents int
		resp, err := client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "search")}}, func(ev Event) error {
			if ev.Type == EventToolCallDelta || ev.Type == EventToolCallReady {
				toolEvents++
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Stream failed on server_tool_use: %v", err)
		}
		if toolEvents != 0 || len(resp.ToolCalls) != 0 || resp.Content != "search answer" {
			t.Fatalf("server_tool_use leaked locally: toolEvents=%d toolCalls=%+v content=%q", toolEvents, resp.ToolCalls, resp.Content)
		}
	})

	t.Run("suppresses Fantasy auto-adaptive thinking on claude-mythos-preview when locally downgraded or off", func(t *testing.T) {
		okStep := MockStep{
			Chunks: []MockChunk{
				{Event: "message_start", Data: `{"type":"message_start","message":{"model":"claude-mythos-preview"}}`},
				{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"ok"}}`},
				{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":0}`},
				{Event: "message_delta", Data: `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`},
				{Event: "message_stop", Data: `{"type":"message_stop"}`},
			},
		}
		handler := NewMockHandler(okStep, okStep, okStep)
		client := newAnthropicCustomTestClient(t, handler, Config{Model: "claude-mythos-preview"})

		// 1. Unsigned tool chain with EffortHigh + temperature 0.3 downgrades to no thinking & keeps temperature.
		temp := 0.3
		if _, err := client.Stream(context.Background(), Request{
			Model:       "claude-mythos-preview",
			Effort:      EffortHigh,
			Temperature: &temp,
			Messages: []Message{
				TextMessage(RoleUser, "run"),
				{Role: RoleAssistant, Blocks: []ContentBlock{ToolCallBlock(ToolCall{ID: "toolu_1", Name: "run_code", Arguments: json.RawMessage(`{"code":"1"}`)})}},
				ToolResultMessage("toolu_1", "run_code", "1", false),
			},
		}, nil); err != nil {
			t.Fatalf("downgraded mythos Stream: %v", err)
		}

		// 2. Normal turn with EffortHigh + max_tokens=1024 uses adaptive thinking without fixed-budget failure.
		if _, err := client.Stream(context.Background(), Request{
			Model:     "claude-mythos-preview",
			Effort:    EffortHigh,
			MaxTokens: 1024,
			Messages:  []Message{TextMessage(RoleUser, "think")},
		}, nil); err != nil {
			t.Fatalf("adaptive mythos Stream: %v", err)
		}

		// 3. EffortOff sends thinking.type=disabled.
		if _, err := client.Stream(context.Background(), Request{
			Model:    "claude-mythos-preview",
			Effort:   EffortOff,
			Messages: []Message{TextMessage(RoleUser, "plain")},
		}, nil); err != nil {
			t.Fatalf("off mythos Stream: %v", err)
		}

		recs := handler.Recorded()
		var body0, body1, body2 map[string]any
		_ = json.Unmarshal(recs[0].Body, &body0)
		_ = json.Unmarshal(recs[1].Body, &body1)
		_ = json.Unmarshal(recs[2].Body, &body2)

		if _, hasThinking := body0["thinking"]; hasThinking {
			t.Fatalf("downgraded claude-mythos-preview must not send thinking, got %v", body0["thinking"])
		}
		if body0["temperature"] != 0.3 {
			t.Fatalf("downgraded claude-mythos-preview lost temperature: %v", body0["temperature"])
		}
		if th, _ := body1["thinking"].(map[string]any); th["type"] != "adaptive" {
			t.Fatalf("active claude-mythos-preview should send adaptive thinking, got %v", body1["thinking"])
		}
		if th, _ := body2["thinking"].(map[string]any); th["type"] != "disabled" {
			t.Fatalf("EffortOff claude-mythos-preview should send disabled thinking, got %v", body2["thinking"])
		}
	})
}
