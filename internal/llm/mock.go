package llm

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// MockChunk defines a single raw SSE frame emitted by MockHandler.
type MockChunk struct {
	Event string
	Data  string
	Delay time.Duration
}

// MockStep defines one scripted HTTP response returned by MockHandler.
type MockStep struct {
	StatusCode  int
	ContentType string
	Headers     map[string]string
	Body        string
	Chunks      []MockChunk
	// CloseEarly stops the response after emitting all Chunks without writing
	// any additional trailer, useful for simulating mid-stream disconnects.
	CloseEarly bool
}

// RecordedRequest captures sanitized metadata and raw body of an HTTP request
// received by MockHandler. Sensitive auth headers are redacted on capture.
type RecordedRequest struct {
	Method     string
	Path       string
	Headers    http.Header
	Body       []byte
	HasAPIKey  bool
	HasAuthHdr bool
}

// MockHandler is a replaceable local HTTP handler implementing scripted SSE
// and error responses for Anthropic and OpenAI protocol verification without
// importing testing packages into production binaries.
type MockHandler struct {
	mu       sync.Mutex
	steps    []MockStep
	index    int
	recorded []RecordedRequest
}

// NewMockHandler constructs a MockHandler that replays steps in order.
func NewMockHandler(steps ...MockStep) *MockHandler {
	copied := make([]MockStep, len(steps))
	copy(copied, steps)
	return &MockHandler{steps: copied}
}

// Recorded returns a snapshot of requests received so far.
func (h *MockHandler) Recorded() []RecordedRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]RecordedRequest, len(h.recorded))
	copy(out, h.recorded)
	return out
}

// ServeHTTP executes the next scripted MockStep.
func (h *MockHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)

	redactedHeaders := r.Header.Clone()
	hasAPIKey := redactedHeaders.Get("x-api-key") != ""
	hasAuthHdr := redactedHeaders.Get("Authorization") != ""
	if hasAPIKey {
		redactedHeaders.Set("x-api-key", RedactedValue)
	}
	if hasAuthHdr {
		redactedHeaders.Set("Authorization", RedactedValue)
	}

	h.mu.Lock()
	h.recorded = append(h.recorded, RecordedRequest{
		Method:     r.Method,
		Path:       r.URL.Path,
		Headers:    redactedHeaders,
		Body:       body,
		HasAPIKey:  hasAPIKey,
		HasAuthHdr: hasAuthHdr,
	})
	if h.index >= len(h.steps) {
		h.mu.Unlock()
		http.Error(w, `{"error":{"type":"mock_exhausted","message":"no mock step remaining"}}`, http.StatusInternalServerError)
		return
	}
	step := h.steps[h.index]
	h.index++
	h.mu.Unlock()

	for k, v := range step.Headers {
		w.Header().Set(k, v)
	}

	status := step.StatusCode
	if status == 0 {
		status = http.StatusOK
	}

	if len(step.Chunks) == 0 {
		ct := step.ContentType
		if ct == "" {
			ct = "application/json"
		}
		w.Header().Set("Content-Type", ct)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, step.Body)
		return
	}

	ct := step.ContentType
	if ct == "" {
		ct = "text/event-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(status)

	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}

	for _, chunk := range step.Chunks {
		if chunk.Delay > 0 {
			timer := time.NewTimer(chunk.Delay)
			select {
			case <-r.Context().Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		if chunk.Event != "" {
			if _, err := fmt.Fprintf(w, "event: %s\n", chunk.Event); err != nil {
				return
			}
		}
		if chunk.Data != "" {
			if _, err := fmt.Fprintf(w, "data: %s\n", chunk.Data); err != nil {
				return
			}
		}
		if _, err := io.WriteString(w, "\n"); err != nil {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
}

// MockClient is an in-process replaceable Client implementation useful for
// testing Agent Loops and embedders without opening network sockets.
type MockClient struct {
	mu       sync.Mutex
	turns    []func(ctx context.Context, req Request, emit func(Event) error) (Response, error)
	index    int
	requests []Request
}

// NewMockClient builds a MockClient from scripted turn functions.
func NewMockClient(turns ...func(ctx context.Context, req Request, emit func(Event) error) (Response, error)) *MockClient {
	copied := make([]func(ctx context.Context, req Request, emit func(Event) error) (Response, error), len(turns))
	copy(copied, turns)
	return &MockClient{turns: copied}
}

// Stream executes the next scripted turn.
func (m *MockClient) Stream(ctx context.Context, req Request, emit func(Event) error) (Response, error) {
	m.mu.Lock()
	m.requests = append(m.requests, req)
	if m.index >= len(m.turns) {
		m.mu.Unlock()
		return Response{}, &APIError{
			Kind:    ErrKindStream,
			Message: "mock client has no scripted turns remaining",
		}
	}
	fn := m.turns[m.index]
	m.index++
	m.mu.Unlock()
	return fn(ctx, req, emit)
}

// Requests returns a copy of all Requests seen by MockClient.
func (m *MockClient) Requests() []Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Request, len(m.requests))
	copy(out, m.requests)
	return out
}
