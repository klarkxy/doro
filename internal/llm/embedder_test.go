package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// consumerResult simulates a downstream Agent Loop consumer (like #50 or Dorothy)
// that depends ONLY on the Client interface and unified Event stream.
type consumerResult struct {
	Model         string
	Text          string
	ExecutedCalls []ToolCall
	Done          bool
	Usage         Usage
}

func runConsumerTurn(ctx context.Context, client Client, prompt string) (consumerResult, error) {
	var out consumerResult
	resp, err := client.Stream(ctx, Request{
		Messages: []Message{TextMessage(RoleUser, prompt)},
		Tools:    []ToolDef{{Name: "run_code", Description: "Run JS"}},
	}, func(ev Event) error {
		switch ev.Type {
		case EventTextDelta:
			out.Text += ev.Text
		case EventToolCallReady:
			if ev.ToolCall == nil {
				return errors.New("nil tool call in ready event")
			}
			out.ExecutedCalls = append(out.ExecutedCalls, *ev.ToolCall)
		case EventUsage:
			if ev.Usage != nil {
				out.Usage.Merge(*ev.Usage)
			}
		case EventDone:
			out.Done = true
			out.Model = ev.Model
		}
		return nil
	})
	if err != nil {
		return consumerResult{}, err
	}
	if out.Model == "" {
		out.Model = resp.Model
	}
	return out, nil
}

func TestEmbedderClientSwapZeroConsumerChanges(t *testing.T) {
	// 1. Anthropic HTTP client via local mock server.
	anthHandler := NewMockHandler(MockStep{
		Chunks: []MockChunk{
			{Event: "message_start", Data: `{"type":"message_start","message":{"model":"actual-model-v1","usage":{"input_tokens":10}}}`},
			{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"running "}}`},
			{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":0}`},
			{Event: "content_block_start", Data: `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"call_1","name":"run_code","input":{}}}`},
			{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"code\":\"42\"}"}}`},
			{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":1}`},
			{Event: "message_delta", Data: `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}`},
			{Event: "message_stop", Data: `{"type":"message_stop"}`},
		},
	})
	anthClient, _ := newAnthropicTestClient(t, anthHandler, "sk-ant-swap-1")

	// 2. OpenAI HTTP client via local mock server.
	oaiHandler := NewMockHandler(MockStep{
		Chunks: []MockChunk{
			{Data: `{"model":"actual-model-v1","choices":[{"index":0,"delta":{"content":"running "}}]}`},
			{Data: `{"model":"actual-model-v1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"run_code","arguments":"{\"code\":\"42\"}"}}]},"finish_reason":"tool_calls"}]}`},
			{Data: `{"model":"actual-model-v1","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5}}`},
			{Data: `[DONE]`},
		},
	})
	oaiClient, _ := newOpenAITestClient(t, oaiHandler, "sk-oai-swap-2")

	// 3. Custom in-process embedder implementation (e.g., Dorothy custom Client).
	embedderClient := NewMockClient(func(ctx context.Context, req Request, emit func(Event) error) (Response, error) {
		tc := ToolCall{ID: "call_1", Name: "run_code", Arguments: json.RawMessage(`{"code":"42"}`)}
		u := Usage{InputTokens: Int64Ptr(10), OutputTokens: Int64Ptr(5)}
		_ = emitEvent(emit, Event{Type: EventTextDelta, Text: "running "})
		_ = emitEvent(emit, Event{Type: EventUsage, Model: "actual-model-v1", Usage: &u})
		_ = emitEvent(emit, Event{Type: EventToolCallReady, ToolCallID: tc.ID, ToolCallName: tc.Name, ToolCall: &tc})
		_ = emitEvent(emit, Event{Type: EventDone, Model: "actual-model-v1", StopReason: StopReasonToolUse, Usage: &u})
		return Response{
			Model:      "actual-model-v1",
			Content:    "running ",
			ToolCalls:  []ToolCall{tc},
			Usage:      u,
			StopReason: StopReasonToolUse,
		}, nil
	})

	clients := map[string]Client{
		"anthropic-http": anthClient,
		"openai-http":    oaiClient,
		"custom-embed":   embedderClient,
	}

	for name, cl := range clients {
		t.Run(name, func(t *testing.T) {
			got, err := runConsumerTurn(context.Background(), cl, "answer 42")
			if err != nil {
				t.Fatalf("runConsumerTurn(%s): %v", name, err)
			}
			if !got.Done || got.Model != "actual-model-v1" || got.Text != "running " {
				t.Fatalf("unexpected consumer result: %+v", got)
			}
			if len(got.ExecutedCalls) != 1 || got.ExecutedCalls[0].ID != "call_1" || got.ExecutedCalls[0].Name != "run_code" || string(got.ExecutedCalls[0].Arguments) != `{"code":"42"}` {
				t.Fatalf("unexpected tool calls: %+v", got.ExecutedCalls)
			}
			if got.Usage.InputTokens == nil || *got.Usage.InputTokens != 10 || got.Usage.OutputTokens == nil || *got.Usage.OutputTokens != 5 || got.Usage.TotalTokens != nil {
				t.Fatalf("unexpected usage: %+v", got.Usage)
			}
		})
	}
}

func TestSSELargePayloadBeyond64KBAndConcurrentStreams(t *testing.T) {
	largeCode := strings.Repeat("a", 128*1024)
	argJSON, err := json.Marshal(map[string]string{"code": largeCode})
	if err != nil {
		t.Fatal(err)
	}
	partialJSONEncoded, err := json.Marshal(string(argJSON))
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		chunks := []string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-large\"}}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_big\",\"name\":\"run_code\",\"input\":{}}}\n\n",
			fmt.Sprintf("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":%s}}\n\n", string(partialJSONEncoded)),
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"}}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		}
		for _, c := range chunks {
			_, _ = w.Write([]byte(c))
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	client, err := NewClient(Config{
		Protocol: ProtocolAnthropic,
		BaseURL:  srv.URL,
		Model:    "claude-large",
		APIKey:   NewSecret("sk-ant-large-concurrent"),
	}, WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatal(err)
	}

	const workers = 4
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := client.Stream(context.Background(), Request{
				Messages: []Message{TextMessage(RoleUser, "big")},
			}, nil)
			if err != nil {
				errs <- err
				return
			}
			if len(resp.ToolCalls) != 1 || string(resp.ToolCalls[0].Arguments) != string(argJSON) {
				errs <- fmt.Errorf("unexpected large args length: got %d want %d", len(resp.ToolCalls[0].Arguments), len(argJSON))
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestEmitCallbackErrorAbortsStream(t *testing.T) {
	handler := NewMockHandler(MockStep{
		Chunks: []MockChunk{
			{Data: `{"model":"gpt-4o","choices":[{"index":0,"delta":{"content":"first"}}]}`},
			{Data: `{"model":"gpt-4o","choices":[{"index":0,"delta":{"content":"second"}}]}`},
			{Data: `[DONE]`},
		},
	})
	client, _ := newOpenAITestClient(t, handler, "sk-openai-emit-err")

	sentinel := errors.New("consumer aborted")
	_, err := client.Stream(context.Background(), Request{
		Messages: []Message{TextMessage(RoleUser, "hi")},
	}, func(ev Event) error {
		if ev.Type == EventTextDelta {
			return sentinel
		}
		return nil
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("expected sentinel error, got %v", err)
	}
}
