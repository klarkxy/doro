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

func TestOpenAIInterleavedToolCallsReusingSameIndexWithDistinctIDs(t *testing.T) {
	// Some OpenAI-compatible gateways emit distinct call IDs while keeping index=0.
	handler := NewMockHandler(MockStep{
		Chunks: []MockChunk{
			{Data: `{"model":"compat-model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_x","type":"function","function":{"name":"run_code","arguments":"{\"a\":"}}]}}]}`},
			{Data: `{"model":"compat-model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_y","type":"function","function":{"name":"run_code","arguments":"{\"b\":"}}]}}]}`},
			{Data: `{"model":"compat-model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_x","function":{"arguments":"1}"}}]}}]}`},
			{Data: `{"model":"compat-model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_y","function":{"arguments":"2}"}}]},"finish_reason":"tool_calls"}]}`},
			{Data: `[DONE]`},
		},
	})
	client, _ := newOpenAITestClient(t, handler, "sk-openai-compat")

	resp, err := client.Stream(context.Background(), Request{
		Messages: []Message{TextMessage(RoleUser, "compat")},
	}, nil)
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	if len(resp.ToolCalls) != 2 {
		t.Fatalf("len(ToolCalls) = %d, want 2", len(resp.ToolCalls))
	}
	if resp.ToolCalls[0].ID != "call_x" || string(resp.ToolCalls[0].Arguments) != `{"a":1}` {
		t.Fatalf("unexpected tool call 0: %+v", resp.ToolCalls[0])
	}
	if resp.ToolCalls[1].ID != "call_y" || string(resp.ToolCalls[1].Arguments) != `{"b":2}` {
		t.Fatalf("unexpected tool call 1: %+v", resp.ToolCalls[1])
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
