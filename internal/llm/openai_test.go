package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// openAIRequest is a test-only wire decoder used by protocol tests to verify
// exact JSON payloads produced by Fantasy's OpenAI Chat Completions provider.
type openAIRequest struct {
	Model    string `json:"model"`
	Messages []struct {
		Role             string `json:"role"`
		Content          any    `json:"content,omitempty"`
		ReasoningContent string `json:"reasoning_content,omitempty"`
		Reasoning        string `json:"reasoning,omitempty"`
		Name             string `json:"name,omitempty"`
		ToolCallID       string `json:"tool_call_id,omitempty"`
		ToolCalls        []struct {
			ID       string `json:"id"`
			Type     string `json:"type"`
			Function struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function"`
		} `json:"tool_calls,omitempty"`
	} `json:"messages"`
	Tools []struct {
		Type     string `json:"type"`
		Function struct {
			Name        string          `json:"name"`
			Description string          `json:"description,omitempty"`
			Parameters  json.RawMessage `json:"parameters,omitempty"`
		} `json:"function"`
	} `json:"tools,omitempty"`
	Stream        bool `json:"stream"`
	StreamOptions *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options,omitempty"`
	MaxTokens           int    `json:"max_tokens,omitempty"`
	MaxCompletionTokens int    `json:"max_completion_tokens,omitempty"`
	ReasoningEffort     string `json:"reasoning_effort,omitempty"`
	ResponseFormat      *struct {
		Type       string `json:"type"`
		JSONSchema *struct {
			Name        string          `json:"name"`
			Description string          `json:"description,omitempty"`
			Schema      json.RawMessage `json:"schema"`
			Strict      *bool           `json:"strict,omitempty"`
		} `json:"json_schema,omitempty"`
	} `json:"response_format,omitempty"`
	Temperature *float64 `json:"temperature,omitempty"`
	Stop        []string `json:"stop,omitempty"`
}

func newOpenAITestClient(t *testing.T, handler http.Handler, apiKey string) (Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	client, err := NewClient(Config{
		Protocol: ProtocolOpenAI,
		BaseURL:  srv.URL,
		Model:    "gpt-4o-requested",
		APIKey:   NewSecret(apiKey),
	}, WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return client, srv
}

func TestOpenAIStreamingTextReasoningModelAndUsage(t *testing.T) {
	handler := NewMockHandler(MockStep{
		Chunks: []MockChunk{
			{Data: `{"id":"chatcmpl-1","model":"gpt-4o-2024-11-20","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"think "},"finish_reason":null}]}`},
			{Data: `{"id":"chatcmpl-1","model":"gpt-4o-2024-11-20","choices":[{"index":0,"delta":{"content":"Hello "},"finish_reason":null}]}`},
			{Data: `{"id":"chatcmpl-1","model":"gpt-4o-2024-11-20","choices":[{"index":0,"delta":{"content":"OpenAI!"},"finish_reason":"stop"}]}`},
			{Data: `{"id":"chatcmpl-1","model":"gpt-4o-2024-11-20","choices":[],"usage":{"prompt_tokens":80,"completion_tokens":15,"total_tokens":95,"prompt_tokens_details":{"cached_tokens":20}}}`},
			{Data: `[DONE]`},
		},
	})

	client, _ := newOpenAITestClient(t, handler, "sk-openai-test-111")

	var events []Event
	resp, err := client.Stream(context.Background(), Request{
		System: "You are concise.",
		Messages: []Message{
			TextMessage(RoleUser, "hi"),
		},
		Tools: []ToolDef{
			{Name: "run_code", Description: "Run JS", Parameters: json.RawMessage(`{"type":"object","properties":{"code":{"type":"string"}}}`)},
		},
	}, func(ev Event) error {
		events = append(events, ev)
		return nil
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}

	if resp.Model != "gpt-4o-2024-11-20" {
		t.Fatalf("resp.Model = %q, want actual returned model", resp.Model)
	}
	if resp.Thinking != "think " {
		t.Fatalf("resp.Thinking = %q, want %q", resp.Thinking, "think ")
	}
	if resp.Content != "Hello OpenAI!" {
		t.Fatalf("resp.Content = %q, want %q", resp.Content, "Hello OpenAI!")
	}
	if resp.StopReason != StopReasonEndTurn {
		t.Fatalf("resp.StopReason = %q, want %q", resp.StopReason, StopReasonEndTurn)
	}
	if resp.Usage.InputTokens == nil || *resp.Usage.InputTokens != 80 {
		t.Fatalf("InputTokens = %v, want 80", resp.Usage.InputTokens)
	}
	if resp.Usage.OutputTokens == nil || *resp.Usage.OutputTokens != 15 {
		t.Fatalf("OutputTokens = %v, want 15", resp.Usage.OutputTokens)
	}
	if resp.Usage.TotalTokens == nil || *resp.Usage.TotalTokens != 95 {
		t.Fatalf("TotalTokens = %v, want 95", resp.Usage.TotalTokens)
	}
	if resp.Usage.CacheReadTokens == nil || *resp.Usage.CacheReadTokens != 20 {
		t.Fatalf("CacheReadTokens = %v, want 20", resp.Usage.CacheReadTokens)
	}
	if resp.Usage.CacheWriteTokens != nil {
		t.Fatalf("CacheWriteTokens = %v, want nil", *resp.Usage.CacheWriteTokens)
	}

	recs := handler.Recorded()
	if len(recs) != 1 || recs[0].Path != "/v1/chat/completions" || !recs[0].HasAuthHdr {
		t.Fatalf("unexpected recorded request: %+v", recs)
	}
	var sent openAIRequest
	if err := json.Unmarshal(recs[0].Body, &sent); err != nil {
		t.Fatalf("unmarshal sent payload: %v", err)
	}
	if !sent.Stream || sent.StreamOptions == nil || !sent.StreamOptions.IncludeUsage {
		t.Fatalf("expected stream=true and stream_options.include_usage=true, got %+v", sent)
	}
	if len(events) == 0 || events[len(events)-1].Type != EventDone {
		t.Fatalf("expected final EventDone, got %+v", events)
	}
}

func TestOpenAIFragmentedAndInterleavedToolCalls(t *testing.T) {
	handler := NewMockHandler(MockStep{
		Chunks: []MockChunk{
			// Interleave 3 tool calls across chunks (indices 0, 1, 2 out of order).
			{Data: `{"model":"gpt-4.1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_0","type":"function","function":{"name":"run_code","arguments":"{\"code\":"}}]}}]}`},
			{Data: `{"model":"gpt-4.1","choices":[{"index":0,"delta":{"tool_calls":[{"index":2,"id":"call_2","type":"function","function":{"name":"run_code","arguments":"{\"code\":\"3"}}]}}]` + `}`},
			{Data: `{"model":"gpt-4.1","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_1","type":"function","function":{"name":"run_code","arguments":"{\"code\":\"2\"}"}}]}}]}`},
			{Data: `{"model":"gpt-4.1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"1\"}"}}]}}]}`},
			{Data: `{"model":"gpt-4.1","choices":[{"index":0,"delta":{"tool_calls":[{"index":2,"function":{"arguments":"\"}"}}]},"finish_reason":"tool_calls"}]}`},
			{Data: `{"model":"gpt-4.1","choices":[],"usage":{"prompt_tokens":40,"completion_tokens":20}}`},
			{Data: `[DONE]`},
		},
	})

	client, _ := newOpenAITestClient(t, handler, "sk-openai-test-222")

	var (
		deltasBeforeReady int
		readyEvents       []Event
		usageSeenBefore   bool
	)
	resp, err := client.Stream(context.Background(), Request{
		Messages: []Message{TextMessage(RoleUser, "run 3")},
	}, func(ev Event) error {
		switch ev.Type {
		case EventToolCallDelta:
			if len(readyEvents) > 0 {
				t.Errorf("received EventToolCallDelta after EventToolCallReady")
			}
			deltasBeforeReady++
		case EventUsage:
			if len(readyEvents) == 0 {
				usageSeenBefore = true
			}
		case EventToolCallReady:
			readyEvents = append(readyEvents, ev)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	if deltasBeforeReady != 5 {
		t.Fatalf("deltasBeforeReady = %d, want 5", deltasBeforeReady)
	}
	if !usageSeenBefore {
		t.Fatalf("expected usage event before finalization")
	}
	if len(readyEvents) != 3 {
		t.Fatalf("readyEvents = %d, want 3", len(readyEvents))
	}
	// Deterministic ascending index ordering: 0, 1, 2.
	wantIDs := []string{"call_0", "call_1", "call_2"}
	wantArgs := []string{`{"code":"1"}`, `{"code":"2"}`, `{"code":"3"}`}
	for i := range wantIDs {
		if readyEvents[i].ToolCall.ID != wantIDs[i] || string(readyEvents[i].ToolCall.Arguments) != wantArgs[i] {
			t.Fatalf("tool call %d = %+v, want id=%s args=%s", i, readyEvents[i].ToolCall, wantIDs[i], wantArgs[i])
		}
	}
	if len(resp.ToolCalls) != 3 || resp.StopReason != StopReasonToolUse {
		t.Fatalf("unexpected resp tool calls: %+v stop=%q", resp.ToolCalls, resp.StopReason)
	}
	// TotalTokens omitted in partial usage chunk -> must remain nil.
	if resp.Usage.TotalTokens != nil {
		t.Fatalf("TotalTokens = %v, want nil", *resp.Usage.TotalTokens)
	}
}

func TestOpenAIMalformedToolJSONAndMidStreamDisconnect(t *testing.T) {
	cases := []struct {
		name   string
		chunks []MockChunk
		want   ErrorKind
	}{
		{
			name: "truncated JSON at [DONE] emits zero ToolCallReady",
			chunks: []MockChunk{
				{Data: `{"model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_ok","type":"function","function":{"name":"run_code","arguments":"{\"code\":\"1\"}"}}]}}]}`},
				{Data: `{"model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_bad","type":"function","function":{"name":"run_code","arguments":"{\"code\":"}}]},"finish_reason":"length"}]}`},
				{Data: `[DONE]`},
			},
			want: ErrKindInvalidToolArgs,
		},
		{
			name: "EOF before [DONE] while streaming fragmented tool args",
			chunks: []MockChunk{
				{Data: `{"model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_cut","type":"function","function":{"name":"run_code","arguments":"{\"code\":"}}]}}]}`},
			},
			want: ErrKindStream,
		},
		{
			name: "EOF after finish_reason without [DONE]",
			chunks: []MockChunk{
				{Data: `{"model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_cut2","type":"function","function":{"name":"run_code","arguments":"{\"code\":\"1\"}"}}]},"finish_reason":"tool_calls"}]}`},
			},
			want: ErrKindStream,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handler := NewMockHandler(MockStep{Chunks: tc.chunks})
			client, _ := newOpenAITestClient(t, handler, "sk-openai-test-333")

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
				t.Fatalf("readyCount = %d, want 0", readyCount)
			}
			if doneCount != 0 {
				t.Fatalf("doneCount = %d, want 0", doneCount)
			}
		})
	}
}

func TestOpenAIMissingUsageStaysNil(t *testing.T) {
	handler := NewMockHandler(MockStep{
		Chunks: []MockChunk{
			{Data: `{"model":"gpt-no-usage","choices":[{"index":0,"delta":{"content":"plain"},"finish_reason":"stop"}]}`},
			{Data: `[DONE]`},
		},
	})
	client, _ := newOpenAITestClient(t, handler, "sk-openai-test-444")

	resp, err := client.Stream(context.Background(), Request{
		Messages: []Message{TextMessage(RoleUser, "hi")},
	}, nil)
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	if resp.Usage.InputTokens != nil || resp.Usage.OutputTokens != nil || resp.Usage.CacheReadTokens != nil || resp.Usage.CacheWriteTokens != nil || resp.Usage.TotalTokens != nil {
		t.Fatalf("missing usage fields must remain nil, got %+v", resp.Usage)
	}
}

func TestOpenAIHTTPErrorsAndSecretRedaction(t *testing.T) {
	const secret = "sk-openai-super-secret-888"

	t.Run("429 rate limit", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			StatusCode: http.StatusTooManyRequests,
			Headers: map[string]string{
				"Retry-After":  "7",
				"x-request-id": "req_oai_429",
			},
			Body: `{"error":{"type":"requests","code":"rate_limit_exceeded","message":"Rate limit hit for Bearer ` + secret + `"}}`,
		})
		client, _ := newOpenAITestClient(t, handler, secret)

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
		if apiErr.Kind != ErrKindRateLimit || apiErr.StatusCode != 429 || !apiErr.IsRetryable() || apiErr.RetryAfter != 7*time.Second {
			t.Fatalf("unexpected APIError: %+v", apiErr)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("429 error leaked API key: %v", err)
		}
	})

	t.Run("401 unauthorized", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			StatusCode: http.StatusUnauthorized,
			Body:       `{"error":{"type":"invalid_request_error","code":"invalid_api_key","message":"Incorrect API key provided: ` + secret + `"}}`,
		})
		client, _ := newOpenAITestClient(t, handler, secret)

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

	t.Run("in-stream error chunk", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Data: `{"error":{"type":"rate_limit_error","message":"Stream throttled for ` + secret + `"}}`},
			},
		})
		client, _ := newOpenAITestClient(t, handler, secret)

		_, err := client.Stream(context.Background(), Request{
			Messages: []Message{TextMessage(RoleUser, "hi")},
		}, nil)
		if err == nil {
			t.Fatalf("expected stream error")
		}
		if ErrorKindOf(err) != ErrKindRateLimit {
			t.Fatalf("ErrorKindOf = %q, want %q", ErrorKindOf(err), ErrKindRateLimit)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("stream error leaked API key: %v", err)
		}
	})

	t.Run("in-stream api_error and transient gateway disconnect chunks", func(t *testing.T) {
		cases := []struct {
			name      string
			chunks    []MockChunk
			wantKind  ErrorKind
			retryable bool
		}{
			{
				name: "magpie api_error mid-reply http2 force closed",
				chunks: []MockChunk{
					{Data: `{"model":"deepseek-v4.1-flash","choices":[{"index":0,"delta":{"content":"partial"}}]}`},
					{Data: `{"error":{"type":"api_error","message":"Remote magpie: connection lost mid-reply (http2: client connection force closed via ClientConn.Close)"}}`},
				},
				wantKind:  ErrKindServer,
				retryable: true,
			},
			{
				name: "generic gateway error code with transient connection lost message",
				chunks: []MockChunk{
					{Data: `{"error":{"type":"gateway_proxy_error","message":"Remote magpie: connection lost mid-reply (read tcp 127.0.0.1: wsarecv: A connection attempt failed)"}}`},
				},
				wantKind:  ErrKindStream,
				retryable: true,
			},
			{
				name: "flat SSE event error frame with api_error",
				chunks: []MockChunk{
					{Event: "error", Data: `{"type":"api_error","message":"Remote magpie: connection lost mid-reply (http2: client connection lost)"}`},
				},
				wantKind:  ErrKindServer,
				retryable: true,
			},
			{
				name: "plain-text SSE event error frame with transient connection lost",
				chunks: []MockChunk{
					{Event: "error", Data: `Remote magpie: connection lost mid-reply (http2: client connection lost) for Bearer ` + secret},
				},
				wantKind:  ErrKindStream,
				retryable: true,
			},
			{
				name: "flat data-only type=error frame followed by DONE does not silently succeed",
				chunks: []MockChunk{
					{Data: `{"model":"m","choices":[{"index":0,"delta":{"content":"partial"}}]}`},
					{Data: `{"type":"error","code":"overloaded_error","message":"Overloaded"}`},
					{Data: `[DONE]`},
				},
				wantKind:  ErrKindServer,
				retryable: true,
			},
			{
				name: "flat data-only api_error frame followed by DONE does not silently succeed",
				chunks: []MockChunk{
					{Data: `{"model":"m","choices":[{"index":0,"delta":{"content":"partial"}}]}`},
					{Data: `{"type":"api_error","message":"Remote magpie: connection lost mid-reply"}`},
					{Data: `[DONE]`},
				},
				wantKind:  ErrKindServer,
				retryable: true,
			},
			{
				name: "flat data-only message-only transient disconnect followed by DONE",
				chunks: []MockChunk{
					{Data: `{"model":"m","choices":[{"index":0,"delta":{"content":"partial"}}]}`},
					{Data: `{"message":"Remote magpie: connection lost mid-reply"}`},
					{Data: `[DONE]`},
				},
				wantKind:  ErrKindStream,
				retryable: true,
			},
			{
				name: "flat data-only string error field with transient disconnect followed by DONE",
				chunks: []MockChunk{
					{Data: `{"error":"Remote magpie: connection lost mid-reply"}`},
					{Data: `[DONE]`},
				},
				wantKind:  ErrKindStream,
				retryable: true,
			},
			{
				name: "flat data-only gateway_error with reason field followed by DONE",
				chunks: []MockChunk{
					{Data: `{"type":"gateway_error","reason":"Remote magpie: connection lost mid-reply"}`},
					{Data: `[DONE]`},
				},
				wantKind:  ErrKindStream,
				retryable: true,
			},
			{
				name: "api_error wrapper with explicit context_length_exceeded code stays non-retryable bad_request",
				chunks: []MockChunk{
					{Data: `{"error":{"type":"api_error","code":"context_length_exceeded","message":"too many tokens"}}`},
				},
				wantKind:  ErrKindBadRequest,
				retryable: false,
			},
			{
				name: "api_error wrapper with numeric 401 code stays non-retryable auth",
				chunks: []MockChunk{
					{Data: `{"error":{"type":"api_error","code":401,"message":"bad key"}}`},
				},
				wantKind:  ErrKindAuth,
				retryable: false,
			},
			{
				name: "timeout error code classified as retryable network error",
				chunks: []MockChunk{
					{Data: `{"error":{"type":"upstream_timeout","message":"upstream timed out"}}`},
				},
				wantKind:  ErrKindNetwork,
				retryable: true,
			},
			{
				name: "bad request mentioning timeout remains non-retryable",
				chunks: []MockChunk{
					{Data: `{"error":{"type":"invalid_request_error","message":"connection lost parameter invalid"}}`},
				},
				wantKind:  ErrKindBadRequest,
				retryable: false,
			},
			{
				name: "unknown non-transient stream error stays non-retryable",
				chunks: []MockChunk{
					{Data: `{"error":{"type":"custom_validation_error","message":"unsupported tool schema"}}`},
				},
				wantKind:  ErrKindStream,
				retryable: false,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				handler := NewMockHandler(MockStep{Chunks: tc.chunks})
				client, _ := newOpenAITestClient(t, handler, secret)

				_, err := client.Stream(context.Background(), Request{
					Messages: []Message{TextMessage(RoleUser, "hi")},
				}, nil)
				if err == nil {
					t.Fatalf("expected error")
				}
				if ErrorKindOf(err) != tc.wantKind {
					t.Fatalf("ErrorKindOf(err) = %q, want %q (err=%v)", ErrorKindOf(err), tc.wantKind, err)
				}
				if IsRetryableError(err) != tc.retryable {
					t.Fatalf("IsRetryableError(err) = %v, want %v (err=%v)", IsRetryableError(err), tc.retryable, err)
				}
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("error leaked API key: %v", err)
				}
			})
		}
	})
}

func TestOpenAIContextCancellationMidStream(t *testing.T) {
	handler := NewMockHandler(MockStep{
		Chunks: []MockChunk{
			{Data: `{"model":"gpt-4o","choices":[{"index":0,"delta":{"content":"chunk1"}}]}`},
			{Data: `{"model":"gpt-4o","choices":[{"index":0,"delta":{"content":"never"}}]}`, Delay: 5 * time.Second},
			{Data: `[DONE]`},
		},
	})
	client, _ := newOpenAITestClient(t, handler, "sk-openai-cancel")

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

func boolPtr(v bool) *bool { return &v }

func TestOpenAICompatSwitchesAndEffortMapping(t *testing.T) {
	okStep := MockStep{
		Chunks: []MockChunk{
			{Data: `{"model":"test-model","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`},
			{Data: `[DONE]`},
		},
	}

	t.Run("restricted gateway disables stream_options, developer role, and reasoning_effort", func(t *testing.T) {
		handler := NewMockHandler(okStep)
		srv := httptest.NewServer(handler)
		defer srv.Close()

		client, err := NewClient(Config{
			Protocol:  ProtocolOpenAI,
			BaseURL:   srv.URL,
			Model:     "custom-gateway-model",
			APIKey:    NewSecret("sk-gw"),
			MaxTokens: 512,
			Compat: CompatConfig{
				MaxTokensField:        "max_tokens",
				ReasoningEffortField:  "none",
				SupportsDeveloperRole: boolPtr(false),
				SupportsStreamUsage:   boolPtr(false),
			},
		}, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		_, err = client.Stream(context.Background(), Request{
			System:   "sys prompt",
			Effort:   EffortHigh,
			Messages: []Message{TextMessage(RoleUser, "hello")},
		}, nil)
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}

		var raw map[string]any
		if err := json.Unmarshal(handler.Recorded()[0].Body, &raw); err != nil {
			t.Fatalf("unmarshal sent body: %v", err)
		}
		if _, exists := raw["stream_options"]; exists {
			t.Fatalf("stream_options must be omitted when supports_stream_usage=false: %v", raw)
		}
		if _, exists := raw["reasoning_effort"]; exists {
			t.Fatalf("reasoning_effort must be omitted when reasoning_effort_field=none: %v", raw)
		}
		if _, exists := raw["max_completion_tokens"]; exists {
			t.Fatalf("max_completion_tokens must be omitted when max_tokens_field=max_tokens: %v", raw)
		}
		if got := raw["max_tokens"]; got != float64(512) {
			t.Fatalf("max_tokens = %v, want 512", got)
		}
		msgs := raw["messages"].([]any)
		if role := msgs[0].(map[string]any)["role"]; role != "system" {
			t.Fatalf("system role = %v, want system", role)
		}
	})

	t.Run("o3-mini defaults to developer role and max_completion_tokens and clamps legacy effort levels", func(t *testing.T) {
		handler := NewMockHandler(okStep, okStep, okStep, okStep, okStep)
		srv := httptest.NewServer(handler)
		defer srv.Close()

		// Zero explicit Compat: o3-mini must automatically use developer role & max_completion_tokens!
		client, err := NewClient(Config{
			Protocol:  ProtocolOpenAI,
			BaseURL:   srv.URL,
			Model:     "o3-mini",
			APIKey:    NewSecret("sk-o3"),
			MaxTokens: 2048,
		}, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		for _, eff := range []ReasoningEffort{EffortDefault, EffortOff, EffortMinimal, EffortHigh, EffortXHigh} {
			_, err := client.Stream(context.Background(), Request{
				System: "dev instructions",
				Effort: eff,
				Messages: []Message{
					TextMessage(RoleSystem, "extra sys"),
					TextMessage(RoleUser, "hi"),
				},
			}, nil)
			if err != nil {
				t.Fatalf("Stream(effort=%q) failed: %v", eff, err)
			}
		}

		recs := handler.Recorded()
		// OpenAI o3-mini only accepts low/medium/high (rejects "none", "minimal", "xhigh").
		wantEfforts := []string{"", "", "low", "high", "high"}
		for i, wantEff := range wantEfforts {
			var raw map[string]any
			if err := json.Unmarshal(recs[i].Body, &raw); err != nil {
				t.Fatalf("unmarshal rec[%d]: %v", i, err)
			}
			if raw["max_completion_tokens"] != float64(2048) {
				t.Fatalf("rec[%d] max_completion_tokens = %v, want 2048", i, raw["max_completion_tokens"])
			}
			if _, exists := raw["max_tokens"]; exists {
				t.Fatalf("rec[%d] unexpected max_tokens alongside max_completion_tokens", i)
			}
			gotEff, exists := raw["reasoning_effort"]
			if wantEff == "" {
				if exists {
					t.Fatalf("rec[%d] should omit reasoning_effort, got %v", i, gotEff)
				}
			} else if gotEff != wantEff {
				t.Fatalf("rec[%d] reasoning_effort = %v, want %q", i, gotEff, wantEff)
			}
			// Both req.System and RoleSystem messages must default to "developer" role on o3-mini.
			msgs := raw["messages"].([]any)
			if msgs[0].(map[string]any)["role"] != "developer" || msgs[1].(map[string]any)["role"] != "developer" {
				t.Fatalf("rec[%d] expected developer role for system messages: %#v", i, msgs)
			}
		}
	})

	t.Run("gpt-5 sends full effort spectrum including off->none, minimal, xhigh; o1-mini omits reasoning_effort", func(t *testing.T) {
		handler := NewMockHandler(okStep, okStep, okStep, okStep, okStep)
		srv := httptest.NewServer(handler)
		defer srv.Close()

		client, err := NewClient(Config{
			Protocol: ProtocolOpenAI,
			BaseURL:  srv.URL,
			Model:    "gpt-5",
			APIKey:   NewSecret("sk-gpt5"),
		}, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		for _, eff := range []ReasoningEffort{EffortDefault, EffortOff, EffortMinimal, EffortXHigh} {
			if _, err := client.Stream(context.Background(), Request{
				System:   "sys",
				Effort:   eff,
				Messages: []Message{TextMessage(RoleUser, "hi")},
			}, nil); err != nil {
				t.Fatalf("gpt-5 Stream(%q): %v", eff, err)
			}
		}
		// o1-mini defaults reasoning_effort_field=none and supports_developer_role=false.
		if _, err := client.Stream(context.Background(), Request{
			Model:    "o1-mini",
			System:   "sys",
			Effort:   EffortHigh,
			Messages: []Message{TextMessage(RoleUser, "hi")},
		}, nil); err != nil {
			t.Fatalf("o1-mini Stream: %v", err)
		}

		recs := handler.Recorded()
		wantGPT5 := []string{"", "none", "minimal", "xhigh"}
		for i, want := range wantGPT5 {
			var raw map[string]any
			_ = json.Unmarshal(recs[i].Body, &raw)
			got, exists := raw["reasoning_effort"]
			if want == "" && exists {
				t.Fatalf("gpt-5 rec[%d] should omit reasoning_effort, got %v", i, got)
			} else if want != "" && got != want {
				t.Fatalf("gpt-5 rec[%d] reasoning_effort = %v, want %q", i, got, want)
			}
		}
		var rawO1Mini map[string]any
		_ = json.Unmarshal(recs[4].Body, &rawO1Mini)
		if _, exists := rawO1Mini["reasoning_effort"]; exists {
			t.Fatalf("o1-mini must omit reasoning_effort by default, got %v", rawO1Mini)
		}
		if rawO1Mini["messages"].([]any)[0].(map[string]any)["role"] != "system" {
			t.Fatalf("o1-mini must default to system role, got %v", rawO1Mini["messages"])
		}
		// Separator consistency: o1-mini_x matches o1-mini defaults just like o1-mini-2024-09-12.
		if c := defaultOpenAICompat("o1-mini_x"); c.ReasoningEffortField != "none" || c.SupportsDeveloperRole == nil || *c.SupportsDeveloperRole {
			t.Fatalf("o1-mini_x compat mismatch: %+v", c)
		}
	})

	t.Run("EffortOff and EffortHigh on gpt-4o and official openai/gpt-4o behave identically while non-official o1/gpt-4o stays unknown", func(t *testing.T) {
		handler := NewMockHandler(okStep, okStep, okStep)
		client, _ := newOpenAITestClient(t, handler, "sk-4o")
		for _, m := range []string{"gpt-4o", "openai/gpt-4o"} {
			if _, err := client.Stream(context.Background(), Request{
				Model:    m,
				Effort:   EffortOff,
				Messages: []Message{TextMessage(RoleUser, "hi")},
			}, nil); err != nil {
				t.Fatalf("Stream(%s, EffortOff) failed: %v", m, err)
			}
			// Active effort on known non-reasoning model (bare or official openai/) must be rejected locally.
			if _, err := client.Stream(context.Background(), Request{
				Model:    m,
				Effort:   EffortHigh,
				Messages: []Message{TextMessage(RoleUser, "hi")},
			}, nil); err == nil {
				t.Fatalf("Stream(%s, EffortHigh) should be rejected locally", m)
			}
		}
		for i, rec := range handler.Recorded() {
			var raw map[string]any
			_ = json.Unmarshal(rec.Body, &raw)
			if _, exists := raw["reasoning_effort"]; exists {
				t.Fatalf("rec[%d] EffortOff on non-reasoning model must omit reasoning_effort: %v", i, raw)
			}
		}

		// Non-official prefix o1/gpt-4o must neither strip its prefix to inherit official
		// gpt-4o capabilities nor be misclassified as legacy o1 in defaultOpenAICompat.
		if c := defaultOpenAICompat("o1/gpt-4o"); c.MaxTokensField != "max_tokens" || c.SupportsDeveloperRole == nil || *c.SupportsDeveloperRole {
			t.Fatalf("o1/gpt-4o compat unexpectedly classified as o1: %+v", c)
		}
		if _, err := client.Stream(context.Background(), Request{
			Model:    "o1/gpt-4o",
			Effort:   EffortHigh,
			Messages: []Message{TextMessage(RoleUser, "hi")},
		}, nil); err != nil {
			t.Fatalf("Stream(o1/gpt-4o, EffortHigh) should pass through as unknown non-official prefix: %v", err)
		}
	})
}

func TestOpenAIDeepSeekMultiTurnToolCallReasoningReplay(t *testing.T) {
	// Step 1: Model thinks and calls run_code (call_1).
	// Step 2: Model receives call_1 tool result (with step 1's reasoning_content replayed!),
	//         thinks again, and calls run_code (call_2).
	// Step 3: Model receives call_2 tool result (with BOTH step 1 & step 2 reasoning_content
	//         replayed!), and returns final text.
	// Step 4: New user turn -> prior completed user turn's reasoning_content MUST NOT be replayed!
	handler := NewMockHandler(
		MockStep{
			Chunks: []MockChunk{
				{Data: `{"model":"deepseek-reasoner","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"step1-thought-A "}}]}`},
				{Data: `{"model":"deepseek-reasoner","choices":[{"index":0,"delta":{"reasoning_content":"step1-thought-B"}}]}`},
				{Data: `{"model":"deepseek-reasoner","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"run_code","arguments":"{\"code\":\"1+1\"}"}}]},"finish_reason":"tool_calls"}]}`},
				{Data: `{"model":"deepseek-reasoner","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":45,"total_tokens":145,"prompt_cache_hit_tokens":30,"completion_tokens_details":{"reasoning_tokens":25}}}`},
				{Data: `[DONE]`},
			},
		},
		MockStep{
			Chunks: []MockChunk{
				{Data: `{"model":"deepseek-reasoner","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"step2-thought"}}]}`},
				{Data: `{"model":"deepseek-reasoner","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_2","type":"function","function":{"name":"run_code","arguments":"{\"code\":\"2+2\"}"}}]},"finish_reason":"tool_calls"}]}`},
				{Data: `{"model":"deepseek-reasoner","choices":[],"usage":{"prompt_tokens":150,"completion_tokens":35,"prompt_tokens_details":{"cached_tokens":40},"completion_tokens_details":{"reasoning_tokens":18}}}`},
				{Data: `[DONE]`},
			},
		},
		MockStep{
			Chunks: []MockChunk{
				{Data: `{"model":"deepseek-reasoner","choices":[{"index":0,"delta":{"reasoning_content":"final-thought"}}]}`},
				{Data: `{"model":"deepseek-reasoner","choices":[{"index":0,"delta":{"content":"Result is 4"},"finish_reason":"stop"}]}`},
				{Data: `[DONE]`},
			},
		},
		MockStep{
			Chunks: []MockChunk{
				{Data: `{"model":"deepseek-reasoner","choices":[{"index":0,"delta":{"content":"Follow-up ok"},"finish_reason":"stop"}]}`},
				{Data: `[DONE]`},
			},
		},
	)

	srv := httptest.NewServer(handler)
	defer srv.Close()

	// deepseek-reasoner defaults PreserveTurnReasoning=true automatically.
	client, err := NewClient(Config{
		Protocol: ProtocolOpenAI,
		BaseURL:  srv.URL,
		Model:    "deepseek-reasoner",
		APIKey:   NewSecret("sk-ds"),
	}, WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx := context.Background()
	history := []Message{TextMessage(RoleUser, "compute 1+1 then 2+2")}

	// Step 1
	r1, err := client.Stream(ctx, Request{Messages: history}, nil)
	if err != nil {
		t.Fatalf("step 1 failed: %v", err)
	}
	if r1.Thinking != "step1-thought-A step1-thought-B" {
		t.Fatalf("r1.Thinking = %q", r1.Thinking)
	}
	// Verify DeepSeek prompt_cache_hit_tokens + reasoning_tokens without double-counting.
	if r1.Usage.InputTokens == nil || *r1.Usage.InputTokens != 100 ||
		r1.Usage.OutputTokens == nil || *r1.Usage.OutputTokens != 45 ||
		r1.Usage.CacheReadTokens == nil || *r1.Usage.CacheReadTokens != 30 ||
		r1.Usage.ReasoningTokens == nil || *r1.Usage.ReasoningTokens != 25 {
		t.Fatalf("r1.Usage mismatch: %+v", r1.Usage)
	}
	if ctxIn := r1.Usage.ContextInputTokens(ProtocolOpenAI); ctxIn == nil || *ctxIn != 100 {
		t.Fatalf("ContextInputTokens = %v, want 100 (no cache double-count)", ctxIn)
	}

	history = append(history, r1.Message(), ToolResultMessage("call_1", "run_code", "2", false))

	// Step 2
	r2, err := client.Stream(ctx, Request{Messages: history}, nil)
	if err != nil {
		t.Fatalf("step 2 failed: %v", err)
	}
	// Verify TotalTokens omitted -> EffectiveTotalTokens sums Input + Output WITHOUT adding ReasoningTokens or CacheReadTokens!
	if r2.Usage.TotalTokens != nil {
		t.Fatalf("r2.Usage.TotalTokens = %v, want nil", *r2.Usage.TotalTokens)
	}
	if effTotal := r2.Usage.EffectiveTotalTokens(ProtocolOpenAI); effTotal == nil || *effTotal != 185 {
		t.Fatalf("r2 EffectiveTotalTokens = %v, want 185 (150+35, no double-count of 40 cached or 18 reasoning)", effTotal)
	}
	if r2.Usage.CacheReadTokens == nil || *r2.Usage.CacheReadTokens != 40 || r2.Usage.ReasoningTokens == nil || *r2.Usage.ReasoningTokens != 18 {
		t.Fatalf("r2 detail usage mismatch: %+v", r2.Usage)
	}

	history = append(history, r2.Message(), ToolResultMessage("call_2", "run_code", "4", false))

	// Step 3 (final answer for turn 1) WITH synthetic trailing RoleUser reminders
	// appended after ToolResult (mirroring agent.Loop budget + context_limit notices):
	// active-turn reasoning MUST STILL replay!
	step3Msgs := append(
		CloneMessages(history),
		TextMessage(RoleUser, "[System context limit notice] Context occupancy is at 92%; converge soon."),
		TextMessage(RoleUser, "[System budget notice] 1 step remaining; wrap up."),
	)
	r3, err := client.Stream(ctx, Request{Messages: step3Msgs}, nil)
	if err != nil {
		t.Fatalf("step 3 failed: %v", err)
	}
	if r3.Content != "Result is 4" {
		t.Fatalf("r3.Content = %q", r3.Content)
	}

	// Step 4: start a NEW user turn; prior turn's assistant reasoning must NOT be replayed.
	history = append(history, r3.Message(), TextMessage(RoleUser, "next question"))
	if _, err := client.Stream(ctx, Request{Messages: history}, nil); err != nil {
		t.Fatalf("step 4 failed: %v", err)
	}

	recs := handler.Recorded()
	if len(recs) != 4 {
		t.Fatalf("expected 4 recorded requests, got %d", len(recs))
	}

	// Inspect Step 2 wire payload: assistant message[1] must carry reasoning_content="step1-thought-A step1-thought-B".
	var sent2 openAIRequest
	if err := json.Unmarshal(recs[1].Body, &sent2); err != nil {
		t.Fatalf("unmarshal sent2: %v", err)
	}
	if sent2.Messages[1].ReasoningContent != "step1-thought-A step1-thought-B" {
		t.Fatalf("step 2 missing replayed reasoning_content: %+v", sent2.Messages[1])
	}

	// Inspect Step 3 wire payload: BOTH assistant messages [1] and [3] in active turn replay reasoning_content!
	var sent3 openAIRequest
	if err := json.Unmarshal(recs[2].Body, &sent3); err != nil {
		t.Fatalf("unmarshal sent3: %v", err)
	}
	if sent3.Messages[1].ReasoningContent != "step1-thought-A step1-thought-B" {
		t.Fatalf("step 3 msg[1] reasoning_content = %q", sent3.Messages[1].ReasoningContent)
	}
	if sent3.Messages[3].ReasoningContent != "step2-thought" {
		t.Fatalf("step 3 msg[3] reasoning_content = %q", sent3.Messages[3].ReasoningContent)
	}

	// Inspect Step 4 wire payload: ALL prior completed turn assistant messages must omit reasoning_content.
	var sent4 openAIRequest
	if err := json.Unmarshal(recs[3].Body, &sent4); err != nil {
		t.Fatalf("unmarshal sent4: %v", err)
	}
	for i, msg := range sent4.Messages {
		if msg.ReasoningContent != "" || msg.Reasoning != "" {
			t.Fatalf("step 4 (new user turn) unexpectedly replayed prior turn reasoning on msg[%d]: %+v", i, msg)
		}
	}

	// Step 5: Previous turn ended immediately after RoleTool (e.g. DenyStopTurn / cancel / MaxSteps)
	// followed by a REAL new user message -> MUST start a new turn and NOT replay prior reasoning!
	toolEndedHandler := NewMockHandler(
		MockStep{
			Chunks: []MockChunk{
				{Data: `{"model":"deepseek-reasoner","choices":[{"index":0,"delta":{"content":"fresh-turn"},"finish_reason":"stop"}]}`},
				{Data: `[DONE]`},
			},
		},
		MockStep{
			Chunks: []MockChunk{
				{Data: `{"model":"deepseek-reasoner","choices":[{"index":0,"delta":{"content":"no-user"},"finish_reason":"stop"}]}`},
				{Data: `[DONE]`},
			},
		},
	)
	toolEndedSrv := httptest.NewServer(toolEndedHandler)
	defer toolEndedSrv.Close()
	toolEndedClient, err := NewClient(Config{
		Protocol: ProtocolOpenAI,
		BaseURL:  toolEndedSrv.URL,
		Model:    "deepseek-reasoner",
		APIKey:   NewSecret("sk-ds"),
	}, WithHTTPClient(toolEndedSrv.Client()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	abortedPrevTurn := []Message{
		TextMessage(RoleUser, "turn 1"),
		r1.Message(),
		ToolResultMessage("call_1", "run_code", "permission denied", true),
		TextMessage(RoleUser, "try another approach"),
	}
	if _, err := toolEndedClient.Stream(ctx, Request{Messages: abortedPrevTurn}, nil); err != nil {
		t.Fatalf("tool-ended turn 2 failed: %v", err)
	}
	// History with NO real RoleUser (lastUserIdx == -1) must NOT replay assistant reasoning.
	if _, err := toolEndedClient.Stream(ctx, Request{Messages: []Message{r1.Message()}}, nil); err != nil {
		t.Fatalf("no-user-turn stream failed: %v", err)
	}
	teRecs := toolEndedHandler.Recorded()
	for idx, rec := range teRecs {
		var sent openAIRequest
		if err := json.Unmarshal(rec.Body, &sent); err != nil {
			t.Fatalf("unmarshal teRecs[%d]: %v", idx, err)
		}
		for mi, msg := range sent.Messages {
			if msg.ReasoningContent != "" || msg.Reasoning != "" {
				t.Fatalf("teRecs[%d] msg[%d] unexpectedly replayed reasoning: %+v", idx, mi, msg)
			}
		}
	}
}

func TestOpenAIReasoningContentFieldVariantsAndCrossProtocolIsolation(t *testing.T) {
	t.Run("reasoning field replays in 'reasoning' and excludes foreign-protocol thinking", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Data: `{"model":"custom-r","choices":[{"index":0,"delta":{"reasoning":"from-reasoning-field"}}]}`},
				{Data: `{"model":"custom-r","choices":[{"index":0,"delta":{"content":"done"},"finish_reason":"stop"}]}`},
				{Data: `[DONE]`},
			},
		})
		srv := httptest.NewServer(handler)
		defer srv.Close()

		client, err := NewClient(Config{
			Protocol: ProtocolOpenAI,
			BaseURL:  srv.URL,
			Model:    "custom-r",
			APIKey:   NewSecret("sk-r"),
			Compat: CompatConfig{
				ReasoningContentField: "reasoning",
				PreserveTurnReasoning: boolPtr(true),
			},
		}, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		// Mix an OpenAI thinking block (must replay) with a foreign Anthropic thinking block (must NOT replay).
		msgs := []Message{
			TextMessage(RoleUser, "q"),
			BlocksMessage(RoleAssistant,
				ThinkingContentBlock("anthropic-private-thought", "sig-anth", ProtocolAnthropic),
				ThinkingContentBlock("openai-thought", "", ProtocolOpenAI),
				ToolCallBlock(ToolCall{ID: "c1", Name: "run_code", Arguments: json.RawMessage(`{"code":"1"}`)}),
			),
			ToolResultMessage("c1", "run_code", "1", false),
		}

		resp, err := client.Stream(context.Background(), Request{Messages: msgs}, nil)
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		if resp.Thinking != "from-reasoning-field" {
			t.Fatalf("resp.Thinking = %q, want from-reasoning-field", resp.Thinking)
		}

		var sent openAIRequest
		if err := json.Unmarshal(handler.Recorded()[0].Body, &sent); err != nil {
			t.Fatalf("unmarshal sent: %v", err)
		}
		if sent.Messages[1].Reasoning != "openai-thought" || sent.Messages[1].ReasoningContent != "" {
			t.Fatalf("expected reasoning='openai-thought' and empty reasoning_content, got %+v", sent.Messages[1])
		}
	})

	t.Run("reasoning_content_field=none suppresses both parsing and replay", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Data: `{"model":"custom-r","choices":[{"index":0,"delta":{"reasoning_content":"ignored-thought","content":"plain"},"finish_reason":"stop"}]}`},
				{Data: `[DONE]`},
			},
		})
		srv := httptest.NewServer(handler)
		defer srv.Close()

		client, err := NewClient(Config{
			Protocol: ProtocolOpenAI,
			BaseURL:  srv.URL,
			Model:    "deepseek-reasoner",
			APIKey:   NewSecret("sk-none"),
			Compat: CompatConfig{
				ReasoningContentField: "none",
				PreserveTurnReasoning: boolPtr(true),
			},
		}, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}

		msgs := []Message{
			TextMessage(RoleUser, "q"),
			BlocksMessage(RoleAssistant,
				ThinkingContentBlock("do-not-send", "", ProtocolOpenAI),
				ToolCallBlock(ToolCall{ID: "c1", Name: "run_code", Arguments: json.RawMessage(`{"code":"1"}`)}),
			),
			ToolResultMessage("c1", "run_code", "1", false),
		}
		resp, err := client.Stream(context.Background(), Request{Messages: msgs}, nil)
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		if resp.Thinking != "" {
			t.Fatalf("expected empty Thinking when reasoning_content_field=none, got %q", resp.Thinking)
		}
		var sent openAIRequest
		_ = json.Unmarshal(handler.Recorded()[0].Body, &sent)
		if sent.Messages[1].ReasoningContent != "" || sent.Messages[1].Reasoning != "" {
			t.Fatalf("reasoning_content_field=none must not replay reasoning: %+v", sent.Messages[1])
		}
	})
}

func TestOpenAICompatValidationAndDynamicResolver(t *testing.T) {
	// Invalid compat enum values rejected at NewClient.
	for _, bad := range []CompatConfig{
		{MaxTokensField: "max_out"},
		{ReasoningEffortField: "thinking_level"},
		{ReasoningContentField: "thought"},
	} {
		_, err := NewClient(Config{
			Protocol: ProtocolOpenAI,
			BaseURL:  "https://example.invalid/v1",
			Model:    "gpt-4o",
			APIKey:   NewSecret("sk-test"),
			Compat:   bad,
		})
		if err == nil {
			t.Fatalf("NewClient should reject invalid compat %+v", bad)
		}
		var cfgErr *ConfigError
		if !errors.As(err, &cfgErr) {
			t.Fatalf("expected *ConfigError for invalid compat %+v, got %T: %v", bad, err, err)
		}
	}

	// Dynamic CompatResolverSetter switches compat per model cleanly and rejects invalid overrides.
	okStep := MockStep{
		Chunks: []MockChunk{
			{Data: `{"model":"m","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`},
			{Data: `[DONE]`},
		},
	}
	handler := NewMockHandler(okStep, okStep)
	srv := httptest.NewServer(handler)
	defer srv.Close()

	client, err := NewClient(Config{
		Protocol:  ProtocolOpenAI,
		BaseURL:   srv.URL,
		Model:     "model-a",
		APIKey:    NewSecret("sk-multi"),
		MaxTokens: 1000,
	}, WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	setter, ok := client.(CompatResolverSetter)
	if !ok {
		t.Fatalf("openAIClient must implement CompatResolverSetter")
	}
	setter.SetCompatResolver(func(model string) CompatConfig {
		switch model {
		case "model-a":
			return CompatConfig{
				MaxTokensField:      "max_tokens",
				SupportsStreamUsage: boolPtr(false),
			}
		case "model-b":
			return CompatConfig{
				MaxTokensField:        "max_completion_tokens",
				SupportsDeveloperRole: boolPtr(true),
				SupportsStreamUsage:   boolPtr(true),
			}
		default:
			return CompatConfig{MaxTokensField: "bogus_field"}
		}
	})

	if _, err := client.Stream(context.Background(), Request{Model: "model-a", System: "s", Messages: []Message{TextMessage(RoleUser, "a")}}, nil); err != nil {
		t.Fatalf("model-a stream: %v", err)
	}
	if _, err := client.Stream(context.Background(), Request{Model: "model-b", System: "s", Messages: []Message{TextMessage(RoleUser, "b")}}, nil); err != nil {
		t.Fatalf("model-b stream: %v", err)
	}
	if _, err := client.Stream(context.Background(), Request{Model: "model-bad", Messages: []Message{TextMessage(RoleUser, "bad")}}, nil); err == nil {
		t.Fatalf("expected error for invalid dynamic compat override")
	}

	recs := handler.Recorded()
	var rawA, rawB map[string]any
	_ = json.Unmarshal(recs[0].Body, &rawA)
	_ = json.Unmarshal(recs[1].Body, &rawB)
	if _, hasSO := rawA["stream_options"]; hasSO || rawA["max_tokens"] != float64(1000) {
		t.Fatalf("model-a compat not applied: %v", rawA)
	}
	if _, hasSO := rawB["stream_options"]; !hasSO || rawB["max_completion_tokens"] != float64(1000) {
		t.Fatalf("model-b compat not applied: %v", rawB)
	}
	if rawB["messages"].([]any)[0].(map[string]any)["role"] != "developer" {
		t.Fatalf("model-b developer role not applied: %v", rawB["messages"])
	}
}

func TestOpenAIFantasySinglePrefixEndpointsNoRetriesAndExplicitZeroUsage(t *testing.T) {
	t.Run("custom API prefixes append path once and never double-prefix", func(t *testing.T) {
		okStep := MockStep{
			Chunks: []MockChunk{
				{Data: `{"model":"gpt-4o","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`},
				{Data: `{"model":"gpt-4o","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":0,"prompt_tokens_details":{"cached_tokens":0}}}`},
				{Data: `[DONE]`},
			},
		}
		cases := []struct {
			suffix   string
			wantPath string
		}{
			{"", "/v1/chat/completions"},
			{"/v1", "/v1/chat/completions"},
			{"/v1/chat/completions", "/v1/chat/completions"},
			{"/custom/api", "/custom/api/v1/chat/completions"},
			{"/custom/api/v1", "/custom/api/v1/chat/completions"},
			{"/custom/api/chat/completions", "/custom/api/chat/completions"},
		}
		for _, tc := range cases {
			handler := NewMockHandler(okStep)
			srv := httptest.NewServer(handler)
			client, err := NewClient(Config{
				Protocol: ProtocolOpenAI,
				BaseURL:  srv.URL + tc.suffix,
				Model:    "gpt-4o",
				APIKey:   NewSecret("sk-prefix"),
			}, WithHTTPClient(srv.Client()))
			if err != nil {
				srv.Close()
				t.Fatalf("NewClient(%q): %v", tc.suffix, err)
			}
			temp := 0.2
			resp, err := client.Stream(context.Background(), Request{
				Messages:      []Message{TextMessage(RoleUser, "hi")},
				Temperature:   &temp,
				StopSequences: []string{"END"},
			}, nil)
			srv.Close()
			if err != nil {
				t.Fatalf("Stream(%q): %v", tc.suffix, err)
			}
			recs := handler.Recorded()
			if len(recs) != 1 || recs[0].Path != tc.wantPath {
				t.Fatalf("suffix %q: got path=%q count=%d, want %q/1", tc.suffix, recs[0].Path, len(recs), tc.wantPath)
			}
			var sent openAIRequest
			if err := json.Unmarshal(recs[0].Body, &sent); err != nil {
				t.Fatalf("unmarshal sent: %v", err)
			}
			if sent.Temperature == nil || *sent.Temperature != 0.2 || len(sent.Stop) != 1 || sent.Stop[0] != "END" {
				t.Fatalf("unexpected temperature/stop: %+v", sent)
			}
			// Explicit 0 completion_tokens and cached_tokens must remain non-nil 0 while omitted total_tokens stays nil.
			if resp.Usage.InputTokens == nil || *resp.Usage.InputTokens != 10 ||
				resp.Usage.OutputTokens == nil || *resp.Usage.OutputTokens != 0 ||
				resp.Usage.CacheReadTokens == nil || *resp.Usage.CacheReadTokens != 0 ||
				resp.Usage.TotalTokens != nil {
				t.Fatalf("explicit zero vs nil usage mismatch: %+v", resp.Usage)
			}
		}
	})

	t.Run("zero hidden SDK retries on retryable HTTP status", func(t *testing.T) {
		for _, status := range []int{http.StatusTooManyRequests, http.StatusInternalServerError} {
			handler := NewMockHandler(MockStep{
				StatusCode: status,
				Body:       `{"error":{"type":"server_error","message":"boom"}}`,
			})
			client, _ := newOpenAITestClient(t, handler, "sk-no-retry")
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

func TestOpenAIFantasyNullErrorAndFinishOnlyWithoutDelta(t *testing.T) {
	t.Run("null error field in SSE chunks does not abort valid stream", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Data: `{"id":"cmpl_1","model":"gpt-4o","error":null,"choices":[{"index":0,"delta":{"content":"hello "}}]}`},
				{Data: `{"id":"cmpl_1","model":"gpt-4o","error": null,"choices":[{"index":0,"delta":{"content":"world"},"finish_reason":"stop"}]}`},
				{Data: `{"id":"cmpl_1","model":"gpt-4o","error":null,"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`},
				{Data: `[DONE]`},
			},
		})
		client, _ := newOpenAITestClient(t, handler, "sk-null-err")
		resp, err := client.Stream(context.Background(), Request{
			Messages: []Message{TextMessage(RoleUser, "hi")},
		}, nil)
		if err != nil {
			t.Fatalf("Stream failed on valid chunk with error:null: %v", err)
		}
		if resp.Content != "hello world" || resp.StopReason != StopReasonEndTurn {
			t.Fatalf("unexpected resp: content=%q stop=%q", resp.Content, resp.StopReason)
		}
		if resp.Usage.TotalTokens == nil || *resp.Usage.TotalTokens != 15 {
			t.Fatalf("unexpected usage: %+v", resp.Usage)
		}
	})

	t.Run("non-null error field in SSE chunk still aborts with classified APIError", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Data: `{"error":{"type":"server_error","message":"backend exploded"}}`},
			},
		})
		client, _ := newOpenAITestClient(t, handler, "sk-real-err")
		_, err := client.Stream(context.Background(), Request{
			Messages: []Message{TextMessage(RoleUser, "hi")},
		}, nil)
		if err == nil || ErrorKindOf(err) != ErrKindServer {
			t.Fatalf("expected ErrKindServer, got %v", err)
		}
	})

	t.Run("finish-only chunk omitting delta and multi-choice chunks do not fail or duplicate reasoning", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Data: `{"model":"deepseek-reasoner","choices":[{"index":0,"delta":{"reasoning_content":"step 1"}},{"index":1,"delta":{"reasoning_content":"OTHER_CHOICE"}}]}`},
				{Data: `{"model":"deepseek-reasoner","choices":[{"index":0,"delta":{"content":"done"}}]}`},
				{Data: `{"model":"deepseek-reasoner","choices":[{"index":0,"finish_reason":"stop"}]}`},
				{Data: `[DONE]`},
			},
		})
		client, _ := newOpenAITestClient(t, handler, "sk-finish-only")
		resp, err := client.Stream(context.Background(), Request{
			Model:    "deepseek-reasoner",
			Messages: []Message{TextMessage(RoleUser, "think")},
		}, nil)
		if err != nil {
			t.Fatalf("Stream failed on finish-only chunk without delta: %v", err)
		}
		if resp.Thinking != "step 1" || resp.Content != "done" || resp.StopReason != StopReasonEndTurn {
			t.Fatalf("unexpected resp: thinking=%q content=%q stop=%q", resp.Thinking, resp.Content, resp.StopReason)
		}
	})

	t.Run("finish-only chunk with explicit null delta succeeds", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Data: `{"model":"gpt-4o","choices":[{"index":0,"delta":{"content":"ok"}}]}`},
				{Data: `{"model":"gpt-4o","choices":[{"index":0,"delta":null,"finish_reason":"stop"}]}`},
				{Data: `[DONE]`},
			},
		})
		client, _ := newOpenAITestClient(t, handler, "sk-null-delta")
		resp, err := client.Stream(context.Background(), Request{
			Messages: []Message{TextMessage(RoleUser, "hi")},
		}, nil)
		if err != nil {
			t.Fatalf("Stream failed on null delta chunk: %v", err)
		}
		if resp.Content != "ok" || resp.StopReason != StopReasonEndTurn {
			t.Fatalf("unexpected resp: content=%q stop=%q", resp.Content, resp.StopReason)
		}
	})
}

func TestOpenAIFantasyP2Hardenings(t *testing.T) {
	t.Run("emit error on EventUsage during content_filter finish does not panic", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Data: `{"model":"gpt-4o","choices":[{"index":0,"delta":{},"finish_reason":"content_filter"}]}`},
				{Data: `{"model":"gpt-4o","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":0}}`},
				{Data: `[DONE]`},
			},
		})
		client, _ := newOpenAITestClient(t, handler, "sk-usage-err")
		wantErr := errors.New("stop on usage")
		_, err := client.Stream(context.Background(), Request{
			Messages: []Message{TextMessage(RoleUser, "hi")},
		}, func(ev Event) error {
			if ev.Type == EventUsage {
				return wantErr
			}
			return nil
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
	})

	t.Run("skips empty/event-only SSE frames and normalizes leading whitespace before [DONE]", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"a\"}}]}\n\n")
			_, _ = io.WriteString(w, "event: ping\n\n")
			_, _ = io.WriteString(w, "data:\n\n")
			_, _ = io.WriteString(w, "data: {\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"b\"},\"finish_reason\":\"stop\"}]}\n\n")
			_, _ = io.WriteString(w, "data:  [DONE]\n\n")
		}))
		defer srv.Close()

		client, err := NewClient(Config{
			Protocol: ProtocolOpenAI,
			BaseURL:  srv.URL,
			Model:    "gpt-4o",
			APIKey:   NewSecret("sk-ws-done"),
		}, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		resp, err := client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "hi")}}, nil)
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		if resp.Content != "ab" || resp.StopReason != StopReasonEndTurn {
			t.Fatalf("unexpected resp: content=%q stop=%q", resp.Content, resp.StopReason)
		}
	})

	t.Run("reasoning_content_field=reasoning preserves whitespace and newlines across chunks", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Data: `{"model":"custom-r","choices":[{"index":0,"delta":{"reasoning":"first "}}]}`},
				{Data: `{"model":"custom-r","choices":[{"index":0,"delta":{"reasoning":"step\n"}}]}`},
				{Data: `{"model":"custom-r","choices":[{"index":0,"delta":{"reasoning":"next"}}]}`},
				{Data: `{"model":"custom-r","choices":[{"index":0,"delta":{"content":"ans"},"finish_reason":"stop"}]}`},
				{Data: `[DONE]`},
			},
		})
		srv := httptest.NewServer(handler)
		defer srv.Close()
		client, err := NewClient(Config{
			Protocol: ProtocolOpenAI,
			BaseURL:  srv.URL,
			Model:    "custom-r",
			APIKey:   NewSecret("sk-reason-ws"),
			Compat: CompatConfig{
				ReasoningContentField: "reasoning",
				PreserveTurnReasoning: boolPtr(true),
			},
		}, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		resp, err := client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "hi")}}, nil)
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		if resp.Thinking != "first step\nnext" {
			t.Fatalf("Thinking = %q, want %q", resp.Thinking, "first step\nnext")
		}
	})

	t.Run("accumulates chunked tool ID/name, avoids repeated full name duplication, and ignores choice index != 0", func(t *testing.T) {
		handler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Data: `{"model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_b","type":"function"}]}},{"index":1,"delta":{"content":"IGNORED_CHOICE_1"}}]}`},
				{Data: `{"model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"name":"run_","arguments":"{"}}]}}]}`},
				{Data: `{"model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"name":"code","arguments":"\"code\":\"2\"}"}}]}}]}`},
				{Data: `{"model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"run_code","arguments":"{\"code\":\"1\"}"}}]}}]}`},
				{Data: `{"model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"run_code","arguments":""}}]},"finish_reason":"tool_calls"}]}`},
				{Data: `[DONE]`},
			},
		})
		client, _ := newOpenAITestClient(t, handler, "sk-chunked-tool")
		resp, err := client.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "hi")}}, nil)
		if err != nil {
			t.Fatalf("Stream: %v", err)
		}
		if resp.Content != "" {
			t.Fatalf("choice index 1 text leaked into Content: %q", resp.Content)
		}
		if len(resp.ToolCalls) != 2 {
			t.Fatalf("len(ToolCalls) = %d, want 2 (%+v)", len(resp.ToolCalls), resp.ToolCalls)
		}
		if resp.ToolCalls[0].ID != "call_a" || resp.ToolCalls[0].Name != "run_code" || string(resp.ToolCalls[0].Arguments) != `{"code":"1"}` {
			t.Fatalf("ToolCalls[0] = %+v", resp.ToolCalls[0])
		}
		if resp.ToolCalls[1].ID != "call_b" || resp.ToolCalls[1].Name != "run_code" || string(resp.ToolCalls[1].Arguments) != `{"code":"2"}` {
			t.Fatalf("ToolCalls[1] = %+v", resp.ToolCalls[1])
		}
	})

	t.Run("rejects missing-argument tool call instead of backfilling {} and rejects missing/unknown finish_reason", func(t *testing.T) {
		cases := []struct {
			name   string
			chunks []MockChunk
		}{
			{
				name: "missing arguments backfilled by SDK",
				chunks: []MockChunk{
					{Data: `{"model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"run_code","arguments":"{\"code\":\"1\"}"}}]}}]}`},
					{Data: `{"model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_2","type":"function","function":{"name":"run_code"}}]},"finish_reason":"tool_calls"}]}`},
					{Data: `[DONE]`},
				},
			},
			{
				name: "missing finish_reason with valid tool call",
				chunks: []MockChunk{
					{Data: `{"model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"run_code","arguments":"{\"code\":\"1\"}"}}]}}]}`},
					{Data: `[DONE]`},
				},
			},
			{
				name: "unrecognized error finish_reason with valid tool call",
				chunks: []MockChunk{
					{Data: `{"model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"run_code","arguments":"{\"code\":\"1\"}"}}]},"finish_reason":"error"}]}`},
					{Data: `[DONE]`},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				handler := NewMockHandler(MockStep{Chunks: tc.chunks})
				client, _ := newOpenAITestClient(t, handler, "sk-gate")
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
}
