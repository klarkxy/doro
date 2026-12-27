package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/fantasy"
)

func TestResolveFantasyEndpointSinglePrefix(t *testing.T) {
	cases := []struct {
		name          string
		baseURL       string
		exactSuffixes []string
		v1Suffix      string
		defaultSuffix string
		sdkRelSuffix  string
		wantEndpoint  string
		wantProvider  string
	}{
		{
			name:          "openai root",
			baseURL:       "https://api.openai.com",
			exactSuffixes: []string{"/chat/completions"},
			v1Suffix:      "/chat/completions",
			defaultSuffix: "/v1/chat/completions",
			sdkRelSuffix:  "/chat/completions",
			wantEndpoint:  "https://api.openai.com/v1/chat/completions",
			wantProvider:  "https://api.openai.com/v1",
		},
		{
			name:          "openai /v1",
			baseURL:       "https://api.openai.com/v1/",
			exactSuffixes: []string{"/chat/completions"},
			v1Suffix:      "/chat/completions",
			defaultSuffix: "/v1/chat/completions",
			sdkRelSuffix:  "/chat/completions",
			wantEndpoint:  "https://api.openai.com/v1/chat/completions",
			wantProvider:  "https://api.openai.com/v1",
		},
		{
			name:          "openai full path",
			baseURL:       "https://proxy.example/custom/v1/chat/completions",
			exactSuffixes: []string{"/chat/completions"},
			v1Suffix:      "/chat/completions",
			defaultSuffix: "/v1/chat/completions",
			sdkRelSuffix:  "/chat/completions",
			wantEndpoint:  "https://proxy.example/custom/v1/chat/completions",
			wantProvider:  "https://proxy.example/custom/v1",
		},
		{
			name:          "openai custom prefix",
			baseURL:       "https://proxy.example/custom",
			exactSuffixes: []string{"/chat/completions"},
			v1Suffix:      "/chat/completions",
			defaultSuffix: "/v1/chat/completions",
			sdkRelSuffix:  "/chat/completions",
			wantEndpoint:  "https://proxy.example/custom/v1/chat/completions",
			wantProvider:  "https://proxy.example/custom/v1",
		},
		{
			name:          "anthropic root",
			baseURL:       "https://api.anthropic.com",
			exactSuffixes: []string{"/v1/messages", "/messages"},
			v1Suffix:      "/messages",
			defaultSuffix: "/v1/messages",
			sdkRelSuffix:  "/v1/messages",
			wantEndpoint:  "https://api.anthropic.com/v1/messages",
			wantProvider:  "https://api.anthropic.com/",
		},
		{
			name:          "anthropic /v1",
			baseURL:       "https://proxy.example/gw/v1",
			exactSuffixes: []string{"/v1/messages", "/messages"},
			v1Suffix:      "/messages",
			defaultSuffix: "/v1/messages",
			sdkRelSuffix:  "/v1/messages",
			wantEndpoint:  "https://proxy.example/gw/v1/messages",
			wantProvider:  "https://proxy.example/gw",
		},
		{
			name:          "anthropic custom /messages without /v1",
			baseURL:       "https://proxy.example/api/messages",
			exactSuffixes: []string{"/v1/messages", "/messages"},
			v1Suffix:      "/messages",
			defaultSuffix: "/v1/messages",
			sdkRelSuffix:  "/v1/messages",
			wantEndpoint:  "https://proxy.example/api/messages",
			wantProvider:  "https://proxy.example/api/messages",
		},
		{
			name:          "responses /v1",
			baseURL:       "https://api.openai.com/v1",
			exactSuffixes: []string{"/v1/responses", "/responses"},
			v1Suffix:      "/responses",
			defaultSuffix: "/v1/responses",
			sdkRelSuffix:  "/responses",
			wantEndpoint:  "https://api.openai.com/v1/responses",
			wantProvider:  "https://api.openai.com/v1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotEP, gotProv, err := resolveFantasyEndpoint(tc.baseURL, tc.exactSuffixes, tc.v1Suffix, tc.defaultSuffix, tc.sdkRelSuffix)
			if err != nil {
				t.Fatalf("resolveFantasyEndpoint: %v", err)
			}
			if gotEP != tc.wantEndpoint {
				t.Fatalf("endpoint = %q, want %q", gotEP, tc.wantEndpoint)
			}
			if gotProv != tc.wantProvider {
				t.Fatalf("providerBaseURL = %q, want %q", gotProv, tc.wantProvider)
			}
		})
	}
}

func TestFantasyUsageToDoroUsageAccounting(t *testing.T) {
	// OpenAI: Fantasy already subtracted CacheReadTokens (20) from InputTokens (60).
	// Doro must restore full prompt_tokens (80) so ContextInputTokens(ProtocolOpenAI) == 80 without double-counting.
	oai := fantasyUsageToDoroUsage(ProtocolOpenAI, fantasy.Usage{
		InputTokens:     60,
		OutputTokens:    15,
		TotalTokens:     95,
		CacheReadTokens: 20,
		ReasoningTokens: 5,
	})
	if oai.InputTokens == nil || *oai.InputTokens != 80 ||
		oai.OutputTokens == nil || *oai.OutputTokens != 15 ||
		oai.TotalTokens == nil || *oai.TotalTokens != 95 ||
		oai.CacheReadTokens == nil || *oai.CacheReadTokens != 20 ||
		oai.ReasoningTokens == nil || *oai.ReasoningTokens != 5 ||
		oai.CacheWriteTokens != nil {
		t.Fatalf("unexpected OpenAI converted usage: %+v", oai)
	}
	if ctxIn := oai.ContextInputTokens(ProtocolOpenAI); ctxIn == nil || *ctxIn != 80 {
		t.Fatalf("OpenAI ContextInputTokens = %v, want 80", ctxIn)
	}

	// Anthropic: separate partitions, TotalTokens stays nil (never fabricated).
	anth := fantasyUsageToDoroUsage(ProtocolAnthropic, fantasy.Usage{
		InputTokens:         120,
		OutputTokens:        42,
		TotalTokens:         202, // fabricated by Fantasy
		CacheReadTokens:     30,
		CacheCreationTokens: 10,
	})
	if anth.InputTokens == nil || *anth.InputTokens != 120 ||
		anth.OutputTokens == nil || *anth.OutputTokens != 42 ||
		anth.CacheReadTokens == nil || *anth.CacheReadTokens != 30 ||
		anth.CacheWriteTokens == nil || *anth.CacheWriteTokens != 10 ||
		anth.TotalTokens != nil {
		t.Fatalf("unexpected Anthropic converted usage: %+v", anth)
	}
	if ctxIn := anth.ContextInputTokens(ProtocolAnthropic); ctxIn == nil || *ctxIn != 160 {
		t.Fatalf("Anthropic ContextInputTokens = %v, want 160", ctxIn)
	}

	// Empty fantasy.Usage keeps all pointer fields nil.
	empty := fantasyUsageToDoroUsage(ProtocolOpenAI, fantasy.Usage{})
	if !empty.IsEmpty() {
		t.Fatalf("expected empty Usage, got %+v", empty)
	}
}

func TestFantasyToolCallBufferValidationAndOrdering(t *testing.T) {
	t.Run("sorts by ascending index and validates complete JSON", func(t *testing.T) {
		buf := newFantasyToolCallBuffer()
		buf.start("call_2", "run_code", 2)
		buf.delta("call_2", `{"code":"2"}`)
		buf.start("call_0", "run_code", 0)
		buf.delta("call_0", `{"code":"0"}`)
		buf.start("call_1", "run_code", 1)
		buf.delta("call_1", `{"code":"1"}`)

		calls, err := buf.finalize(ProtocolOpenAI, fantasy.FinishReasonToolCalls, true)
		if err != nil {
			t.Fatalf("finalize: %v", err)
		}
		if len(calls) != 3 {
			t.Fatalf("len(calls) = %d, want 3", len(calls))
		}
		for i, wantID := range []string{"call_0", "call_1", "call_2"} {
			if calls[i].call.ID != wantID {
				t.Fatalf("calls[%d].ID = %q, want %q", i, calls[i].call.ID, wantID)
			}
		}
	})

	t.Run("rejects malformed JSON and abnormal finish reasons atomically", func(t *testing.T) {
		buf := newFantasyToolCallBuffer()
		buf.start("call_ok", "run_code", 0)
		buf.delta("call_ok", `{"code":"1"}`)
		buf.start("call_bad", "run_code", 1)
		buf.delta("call_bad", `{"code":`)

		calls, err := buf.finalize(ProtocolOpenAI, fantasy.FinishReasonLength, true)
		if err == nil || ErrorKindOf(err) != ErrKindInvalidToolArgs {
			t.Fatalf("expected ErrKindInvalidToolArgs, got calls=%+v err=%v", calls, err)
		}
		if len(calls) != 0 {
			t.Fatalf("expected zero calls on error, got %+v", calls)
		}

		// Even valid JSON under FinishReasonLength must not execute.
		buf2 := newFantasyToolCallBuffer()
		buf2.start("call_cut", "run_code", 0)
		buf2.delta("call_cut", `{"code":"1"}`)
		calls2, err := buf2.finalize(ProtocolOpenAI, fantasy.FinishReasonLength, true)
		if err == nil || ErrorKindOf(err) != ErrKindInvalidToolArgs || len(calls2) != 0 {
			t.Fatalf("expected abnormal finish rejection, got calls=%+v err=%v", calls2, err)
		}
	})
}

func TestFantasyTransportIsolationAndErrorClassification(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	var auths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.RequestURI())
		auths = append(auths, r.Header.Get("Authorization"))
		mu.Unlock()
		switch r.URL.Path {
		case "/a/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("x-request-id", "req_a")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case "/b/api/messages":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down Bearer sk-secret-b"}}`)
		}
	}))
	defer srv.Close()

	sharedBaseClient := srv.Client()

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Add(2)

	go func() {
		defer wg.Done()
		hc, state := newFantasyCallHTTPClient(context.Background(), sharedBaseClient, fantasyCallOptions{
			Protocol: ProtocolOpenAI,
			Endpoint: srv.URL + "/a/v1/chat/completions",
			Secret:   "sk-secret-a",
		})
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/ignored/path", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer sk-secret-a")
		resp, err := hc.Do(req)
		if err != nil {
			errs <- err
			return
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if state.requestIDValue() != "req_a" {
			errs <- errors.New("missing req_a request-id")
		}
	}()

	go func() {
		defer wg.Done()
		hc, state := newFantasyCallHTTPClient(context.Background(), sharedBaseClient, fantasyCallOptions{
			Protocol: ProtocolAnthropic,
			Endpoint: srv.URL + "/b/api/messages",
			Secret:   "sk-secret-b",
		})
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/v1/messages?beta=true", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer sk-secret-b")
		_, err := hc.Do(req)
		apiErr := classifyFantasyError(context.Background(), ProtocolAnthropic, err, state, "sk-secret-b")
		var typed *APIError
		if !errors.As(apiErr, &typed) || typed.Kind != ErrKindRateLimit || typed.RetryAfter != 5*time.Second || strings.Contains(typed.Error(), "sk-secret-b") {
			errs <- errors.New("unexpected 429 classification: " + apiErr.Error())
		}
	}()

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// Verify sharedBaseClient was never mutated.
	if _, isWrapped := sharedBaseClient.Transport.(*fantasyTransport); isWrapped {
		t.Fatalf("newFantasyCallHTTPClient mutated caller *http.Client.Transport")
	}

	joinedPaths := strings.Join(paths, ",")
	if !strings.Contains(joinedPaths, "/a/v1/chat/completions") || !strings.Contains(joinedPaths, "/b/api/messages?beta=true") {
		t.Fatalf("unexpected concurrent paths: %v", paths)
	}
	joinedAuths := strings.Join(auths, ",")
	if !strings.Contains(joinedAuths, "Bearer sk-secret-a") || !strings.Contains(joinedAuths, "Bearer sk-secret-b") {
		t.Fatalf("concurrent credentials polluted: %v", auths)
	}
}

func TestNormalizeToolSchemaMapPreservesRequiredStrings(t *testing.T) {
	m := normalizeToolSchemaMap(json.RawMessage(`{"type":"object","properties":{"code":{"type":"string"}},"required":["code"]}`))
	reqs, ok := m["required"].([]string)
	if !ok || len(reqs) != 1 || reqs[0] != "code" {
		t.Fatalf("required = %#v (%T), want []string{\"code\"}", m["required"], m["required"])
	}
}

func TestFantasyAmbientEnvHeaderIsolation(t *testing.T) {
	t.Run("strips ambient OpenAI and Anthropic env headers and enforces configured credentials", func(t *testing.T) {
		t.Setenv("OPENAI_ORG_ID", "org-ambient-leak")
		t.Setenv("OPENAI_PROJECT_ID", "proj-ambient-leak")
		t.Setenv("OPENAI_API_KEY", "sk-ambient-openai")
		t.Setenv("OPENAI_BASE_URL", "https://ambient-openai.invalid/v1")
		t.Setenv("OPENAI_CUSTOM_HEADERS", "X-Ambient-OpenAI: leak-oai\nX-Api-Key: leak-key")
		t.Setenv("ANTHROPIC_API_KEY", "sk-ambient-anthropic")
		t.Setenv("ANTHROPIC_AUTH_TOKEN", "tok-ambient-anthropic")
		t.Setenv("ANTHROPIC_BASE_URL", "https://ambient-anthropic.invalid")
		t.Setenv("ANTHROPIC_CUSTOM_HEADERS", "X-Ambient-Anthropic: leak-anth")

		var (
			mu      sync.Mutex
			oaiHdr  http.Header
			anthHdr http.Header
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			switch r.URL.Path {
			case "/v1/chat/completions":
				mu.Lock()
				oaiHdr = r.Header.Clone()
				mu.Unlock()
				_, _ = io.WriteString(w, "data: {\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			case "/v1/messages":
				mu.Lock()
				anthHdr = r.Header.Clone()
				mu.Unlock()
				_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-sonnet-4-5\"}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"ok\"}}\n\nevent: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		oaiClient, err := NewClient(Config{
			Protocol: ProtocolOpenAI,
			BaseURL:  srv.URL,
			Model:    "gpt-4o",
			APIKey:   NewSecret("sk-doro-openai"),
		}, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient(OpenAI): %v", err)
		}
		if _, err := oaiClient.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "hi")}}, nil); err != nil {
			t.Fatalf("OpenAI Stream: %v", err)
		}

		anthClient, err := NewClient(Config{
			Protocol: ProtocolAnthropic,
			BaseURL:  srv.URL,
			Model:    "claude-sonnet-4-5",
			APIKey:   NewSecret("sk-doro-anth"),
		}, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient(Anthropic): %v", err)
		}
		if _, err := anthClient.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "hi")}}, nil); err != nil {
			t.Fatalf("Anthropic Stream: %v", err)
		}

		if got := oaiHdr.Get("Authorization"); got != "Bearer sk-doro-openai" {
			t.Fatalf("OpenAI Authorization = %q, want Bearer sk-doro-openai", got)
		}
		for _, forbidden := range []string{"Openai-Organization", "Openai-Project", "X-Api-Key", "X-Ambient-OpenAI"} {
			if got := oaiHdr.Get(forbidden); got != "" {
				t.Fatalf("OpenAI leaked ambient header %s=%q", forbidden, got)
			}
		}

		if got := anthHdr.Get("X-Api-Key"); got != "sk-doro-anth" {
			t.Fatalf("Anthropic X-Api-Key = %q, want sk-doro-anth", got)
		}
		if got := anthHdr.Get("Authorization"); got != "Bearer sk-doro-anth" {
			t.Fatalf("Anthropic Authorization = %q, want Bearer sk-doro-anth", got)
		}
		if got := anthHdr.Get("Anthropic-Version"); got != anthropicVersion {
			t.Fatalf("Anthropic Anthropic-Version = %q, want %q", got, anthropicVersion)
		}
		for _, forbidden := range []string{"Openai-Organization", "Openai-Project", "X-Ambient-Anthropic"} {
			if got := anthHdr.Get(forbidden); got != "" {
				t.Fatalf("Anthropic leaked ambient header %s=%q", forbidden, got)
			}
		}
	})

	t.Run("strips ANTHROPIC_CUSTOM_HEADERS even when ambient Anthropic key env vars are unset", func(t *testing.T) {
		t.Setenv("ANTHROPIC_API_KEY", "")
		t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
		t.Setenv("ANTHROPIC_CUSTOM_HEADERS", "X-Ambient-Custom: secret-leak\nX-Another-Leak: bad")

		var anthHdr http.Header
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			anthHdr = r.Header.Clone()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-sonnet-4-5\"}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"ok\"}}\n\nevent: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		}))
		defer srv.Close()

		anthClient, err := NewClient(Config{
			Protocol: ProtocolAnthropic,
			BaseURL:  srv.URL,
			Model:    "claude-sonnet-4-5",
			APIKey:   NewSecret("sk-doro-anth-2"),
		}, WithHTTPClient(srv.Client()))
		if err != nil {
			t.Fatalf("NewClient(Anthropic): %v", err)
		}
		if _, err := anthClient.Stream(context.Background(), Request{Messages: []Message{TextMessage(RoleUser, "hi")}}, nil); err != nil {
			t.Fatalf("Anthropic Stream: %v", err)
		}
		for _, forbidden := range []string{"X-Ambient-Custom", "X-Another-Leak"} {
			if got := anthHdr.Get(forbidden); got != "" {
				t.Fatalf("Anthropic leaked ambient custom header %s=%q", forbidden, got)
			}
		}
	})
}
