package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"charm.land/fantasy"
)

// fantasySSEFrame represents a single Server-Sent Event frame observed on the
// wire while passing through to a Fantasy provider stream.
type fantasySSEFrame struct {
	Event string
	Data  string
}

// fantasySSEInspector observes SSE frames flowing into a Fantasy provider's
// LanguageModel.Stream without duplicating provider content/tool parsing.
// Implementations may tap protocol metadata (actual model, nullable usage),
// intercept mid-stream SSE error frames, synthesize missing event headers,
// or verify terminal sentinels on EOF.
//
// Returning io.EOF from InspectFrame signals a clean terminal SSE frame: any
// non-dropped frame and extra frames are flushed to the stream consumer first,
// after which subsequent Reads return io.EOF immediately without reading
// further from the underlying HTTP response body (preventing hangs or
// post-terminal socket errors on keep-alive connections).
type fantasySSEInspector interface {
	InspectFrame(frame *fantasySSEFrame) (extra []fantasySSEFrame, drop bool, err error)
	OnEOF() error
}

// fantasyCallOptions configures per-request HTTP transport behavior for a
// single Fantasy LanguageModel.Stream invocation.
type fantasyCallOptions struct {
	Protocol     Protocol
	Endpoint     string
	Secret       string
	BodyMutator  func([]byte) ([]byte, error)
	SSEInspector fantasySSEInspector
}

// fantasyCallState stores isolated per-call state captured by fantasyTransport
// and fantasySSEBodyGuard. Each Stream call allocates a fresh fantasyCallState
// so concurrent clients and concurrent streams never share mutable state.
type fantasyCallState struct {
	mu          sync.Mutex
	proto       Protocol
	secret      string
	requestID   string
	apiErr      *APIError
	model       string
	usage       Usage
	usageSeen   bool
	usageDirty  bool
	bodyToClose io.Closer
}

func (s *fantasyCallState) setAPIError(err *APIError) {
	if s == nil || err == nil {
		return
	}
	s.mu.Lock()
	if s.apiErr == nil {
		s.apiErr = err
	}
	s.mu.Unlock()
}

func (s *fantasyCallState) apiError() *APIError {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.apiErr
}

func (s *fantasyCallState) setRequestID(id string) {
	if s == nil || id == "" {
		return
	}
	s.mu.Lock()
	s.requestID = id
	s.mu.Unlock()
}

func (s *fantasyCallState) requestIDValue() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requestID
}

func (s *fantasyCallState) setModel(model string) {
	if s == nil {
		return
	}
	if m := strings.TrimSpace(model); m != "" {
		s.mu.Lock()
		s.model = m
		s.mu.Unlock()
	}
}

func (s *fantasyCallState) modelName() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.model
}

func (s *fantasyCallState) mergeUsage(u Usage) {
	if s == nil || u.IsEmpty() {
		return
	}
	s.mu.Lock()
	s.usage.Merge(u)
	s.usageSeen = true
	s.usageDirty = true
	s.mu.Unlock()
}

func (s *fantasyCallState) takeDirtyUsage() (Usage, string, bool) {
	if s == nil {
		return Usage{}, "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.usageDirty || !s.usageSeen {
		return Usage{}, "", false
	}
	s.usageDirty = false
	return s.usage.Clone(), s.model, true
}

func (s *fantasyCallState) currentUsage() (Usage, bool) {
	if s == nil {
		return Usage{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.usageSeen {
		return Usage{}, false
	}
	return s.usage.Clone(), true
}

func (s *fantasyCallState) trackBody(c io.Closer) {
	if s == nil || c == nil {
		return
	}
	s.mu.Lock()
	s.bodyToClose = c
	s.mu.Unlock()
}

func (s *fantasyCallState) closeBody() {
	if s == nil {
		return
	}
	s.mu.Lock()
	c := s.bodyToClose
	s.bodyToClose = nil
	s.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

// resolveFantasyEndpoint computes the exact canonical single-prefix endpoint
// URL using Doro's resolveEndpointURL rules, alongside a normalized base URL
// suitable for passing to a Fantasy provider's WithBaseURL option.
func resolveFantasyEndpoint(baseURL string, exactSuffixes []string, v1Suffix, defaultSuffix, sdkRelSuffix string) (endpoint string, providerBaseURL string, err error) {
	endpoint, err = resolveEndpointURL(baseURL, exactSuffixes, v1Suffix, defaultSuffix)
	if err != nil {
		return "", "", err
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", "", err
	}
	trimmedPath := strings.TrimRight(u.Path, "/")
	rel := strings.ToLower(strings.TrimRight(sdkRelSuffix, "/"))
	if rel != "" && strings.HasSuffix(strings.ToLower(trimmedPath), rel) {
		u.Path = trimmedPath[:len(trimmedPath)-len(rel)]
	} else {
		u.Path = trimmedPath
	}
	if u.Path == "" {
		u.Path = "/"
	}
	return endpoint, u.String(), nil
}

// newFantasyCallHTTPClient returns a shallow clone of base with a per-call
// fantasyTransport installed. The caller's *http.Client is never mutated,
// preserving Timeout, CheckRedirect, Jar, and underlying Transport across
// concurrent requests.
func newFantasyCallHTTPClient(ctx context.Context, base *http.Client, opts fantasyCallOptions) (*http.Client, *fantasyCallState) {
	state := &fantasyCallState{proto: opts.Protocol, secret: opts.Secret}
	var cloned http.Client
	if base != nil {
		cloned = *base
	}
	baseRT := cloned.Transport
	if baseRT == nil {
		baseRT = http.DefaultTransport
	}
	cloned.Transport = &fantasyTransport{
		callCtx:      ctx,
		base:         baseRT,
		endpoint:     opts.Endpoint,
		proto:        opts.Protocol,
		secret:       opts.Secret,
		bodyMutator:  opts.BodyMutator,
		sseInspector: opts.SSEInspector,
		state:        state,
	}
	return &cloned, state
}

type fantasyTransport struct {
	callCtx      context.Context
	base         http.RoundTripper
	endpoint     string
	proto        Protocol
	secret       string
	bodyMutator  func([]byte) ([]byte, error)
	sseInspector fantasySSEInspector
	state        *fantasyCallState
}

func (t *fantasyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	reqCopy := req.Clone(req.Context())
	if t.endpoint != "" {
		targetURL, err := url.Parse(t.endpoint)
		if err != nil {
			return nil, &ConfigError{Field: "base_url", Message: "invalid resolved endpoint URL", Cause: err}
		}
		if reqCopy.URL != nil && reqCopy.URL.RawQuery != "" {
			q := targetURL.Query()
			for k, vals := range reqCopy.URL.Query() {
				for _, v := range vals {
					q.Add(k, v)
				}
			}
			targetURL.RawQuery = q.Encode()
		}
		reqCopy.URL = targetURL
		reqCopy.Host = targetURL.Host
	}
	sanitizeFantasyRequestHeaders(reqCopy, t.proto, t.secret)

	if t.bodyMutator != nil && reqCopy.Body != nil {
		origBody, err := io.ReadAll(reqCopy.Body)
		_ = reqCopy.Body.Close()
		if err != nil {
			apiErr := classifyFantasyTransportErr(t.callCtx, t.proto, err, t.secret)
			t.state.setAPIError(apiErr)
			return nil, apiErr
		}
		mutated, err := t.bodyMutator(origBody)
		if err != nil {
			apiErr := &APIError{Kind: ErrKindBadRequest, Protocol: t.proto, Message: RedactSecrets(err.Error(), t.secret), Err: err}
			t.state.setAPIError(apiErr)
			return nil, apiErr
		}
		reqCopy.Body = io.NopCloser(bytes.NewReader(mutated))
		reqCopy.ContentLength = int64(len(mutated))
		reqCopy.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(mutated)), nil
		}
	}

	resp, err := t.base.RoundTrip(reqCopy)
	if err != nil {
		apiErr := classifyFantasyTransportErr(t.callCtx, t.proto, err, t.secret)
		t.state.setAPIError(apiErr)
		return nil, apiErr
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 ||
		strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "application/json") {
		apiErr, _ := classifyHTTPError(t.proto, resp, t.secret).(*APIError)
		_ = resp.Body.Close()
		t.state.setAPIError(apiErr)
		return nil, apiErr
	}

	t.state.setRequestID(firstNonEmpty(
		resp.Header.Get("request-id"),
		resp.Header.Get("x-request-id"),
		resp.Header.Get("anthropic-request-id"),
	))

	if t.sseInspector != nil && resp.Body != nil {
		resp.Body = &fantasySSEBodyGuard{
			ctx:       t.callCtx,
			src:       resp.Body,
			reader:    newSSEReader(resp.Body),
			proto:     t.proto,
			secret:    t.secret,
			state:     t.state,
			inspector: t.sseInspector,
		}
	}
	if resp.Body != nil {
		t.state.trackBody(resp.Body)
	}
	return resp, nil
}

func sanitizeFantasyRequestHeaders(req *http.Request, proto Protocol, secret string) {
	if req == nil {
		return
	}
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	// Strip ambient OpenAI org/project headers injected by SDK DefaultClientOptions.
	req.Header.Del("Openai-Organization")
	req.Header.Del("Openai-Project")

	switch NormalizeProtocol(proto) {
	case ProtocolAnthropic:
		stripAmbientCustomHeaders(req.Header, "ANTHROPIC_CUSTOM_HEADERS")
		if secret != "" {
			req.Header.Set("X-Api-Key", secret)
			req.Header.Set("Authorization", "Bearer "+secret)
		} else {
			req.Header.Del("X-Api-Key")
			req.Header.Del("Authorization")
		}
		req.Header.Set("Anthropic-Version", anthropicVersion)
	default:
		stripAmbientCustomHeaders(req.Header, "OPENAI_CUSTOM_HEADERS")
		req.Header.Del("X-Api-Key")
		if secret != "" {
			req.Header.Set("Authorization", "Bearer "+secret)
		} else {
			req.Header.Del("Authorization")
		}
	}
}

func stripAmbientCustomHeaders(h http.Header, envVar string) {
	raw, ok := os.LookupEnv(envVar)
	if !ok || strings.TrimSpace(raw) == "" {
		return
	}
	for _, line := range strings.Split(raw, "\n") {
		colon := strings.Index(line, ":")
		if colon < 0 {
			continue
		}
		key := strings.TrimSpace(line[:colon])
		if key == "" || isProtectedWireHeader(key) {
			continue
		}
		h.Del(key)
	}
}

func isProtectedWireHeader(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "content-type", "accept", "content-encoding", "accept-encoding",
		"content-length", "host", "user-agent", "anthropic-version", "anthropic-beta":
		return true
	default:
		return false
	}
}

func classifyFantasyTransportErr(callCtx context.Context, proto Protocol, err error, secret string) *APIError {
	if callCtx != nil {
		if ctxErr := callCtx.Err(); ctxErr != nil {
			return &APIError{Kind: ErrKindCanceled, Protocol: proto, Message: "request canceled", Err: ctxErr}
		}
	}
	if isTimeoutError(err) {
		return &APIError{Kind: ErrKindNetwork, Protocol: proto, Message: RedactSecrets(err.Error(), secret)}
	}
	if apiErr, ok := classifyTransportError(callCtx, proto, err, secret).(*APIError); ok {
		return apiErr
	}
	return &APIError{Kind: ErrKindNetwork, Protocol: proto, Message: RedactSecrets(err.Error(), secret)}
}

// fantasySSEBodyGuard transparently forwards SSE frames read via sseReader to
// Fantasy's provider stream while running a protocol-specific inspector.
type fantasySSEBodyGuard struct {
	ctx       context.Context
	src       io.ReadCloser
	reader    *sseReader
	proto     Protocol
	secret    string
	state     *fantasyCallState
	inspector fantasySSEInspector

	out    bytes.Buffer
	done   bool
	eofErr error
}

func (g *fantasySSEBodyGuard) Read(p []byte) (int, error) {
	if g.out.Len() > 0 {
		return g.out.Read(p)
	}
	if g.done {
		if g.eofErr != nil {
			return 0, g.eofErr
		}
		return 0, io.EOF
	}

	for {
		ev, err := g.reader.Next()
		if errors.Is(err, io.EOF) {
			eofErr := g.inspector.OnEOF()
			if eofErr != nil {
				if apiErr, ok := eofErr.(*APIError); ok {
					g.state.setAPIError(apiErr)
				}
				g.done, g.eofErr = true, eofErr
				return 0, eofErr
			}
			g.done, g.eofErr = true, io.EOF
			return 0, io.EOF
		}
		if err != nil {
			apiErr := g.recordReadErr(err)
			g.done, g.eofErr = true, apiErr
			return 0, apiErr
		}

		frame := fantasySSEFrame{Event: ev.Event, Data: ev.Data}
		extra, drop, inspectErr := g.inspector.InspectFrame(&frame)
		if inspectErr != nil {
			if errors.Is(inspectErr, io.EOF) {
				if !drop {
					writeSSEFrame(&g.out, frame)
				}
				for _, ex := range extra {
					writeSSEFrame(&g.out, ex)
				}
				g.done, g.eofErr = true, io.EOF
				if g.out.Len() > 0 {
					return g.out.Read(p)
				}
				return 0, io.EOF
			}
			if apiErr, ok := inspectErr.(*APIError); ok {
				g.state.setAPIError(apiErr)
			}
			g.done, g.eofErr = true, inspectErr
			return 0, inspectErr
		}
		if !drop {
			writeSSEFrame(&g.out, frame)
		}
		for _, ex := range extra {
			writeSSEFrame(&g.out, ex)
		}
		if g.out.Len() > 0 {
			return g.out.Read(p)
		}
	}
}

func writeSSEFrame(dst *bytes.Buffer, f fantasySSEFrame) {
	if f.Event != "" {
		dst.WriteString("event: ")
		dst.WriteString(f.Event)
		dst.WriteByte('\n')
	}
	for _, ln := range strings.Split(f.Data, "\n") {
		dst.WriteString("data: ")
		dst.WriteString(ln)
		dst.WriteByte('\n')
	}
	dst.WriteByte('\n')
}

func (g *fantasySSEBodyGuard) recordReadErr(err error) *APIError {
	if g.ctx != nil {
		if ctxErr := g.ctx.Err(); ctxErr != nil {
			apiErr := &APIError{Kind: ErrKindCanceled, Protocol: g.proto, Message: "stream canceled", Err: ctxErr}
			g.state.setAPIError(apiErr)
			return apiErr
		}
	}
	if isTimeoutError(err) {
		apiErr := &APIError{Kind: ErrKindNetwork, Protocol: g.proto, Message: RedactSecrets(err.Error(), g.secret)}
		g.state.setAPIError(apiErr)
		return apiErr
	}
	apiErr, _ := classifyStreamReadError(g.ctx, g.proto, err, g.secret).(*APIError)
	if apiErr == nil {
		apiErr = &APIError{Kind: ErrKindStream, Protocol: g.proto, Message: RedactSecrets(err.Error(), g.secret), Transient: true}
	}
	g.state.setAPIError(apiErr)
	return apiErr
}

func (g *fantasySSEBodyGuard) Close() error {
	return g.src.Close()
}

// classifyFantasyError converts any error produced by a Fantasy provider call
// or stream into Doro's classified *APIError (or passes through *ConfigError),
// preserving exact error kind, retryability, Retry-After, request-id, and
// secret redaction.
func classifyFantasyError(ctx context.Context, proto Protocol, err error, state *fantasyCallState, secret string) error {
	if err == nil {
		return nil
	}
	if state != nil {
		if apiErr := state.apiError(); apiErr != nil {
			return apiErr
		}
	}
	var cfgErr *ConfigError
	if errors.As(err, &cfgErr) {
		return cfgErr
	}
	var existingAPI *APIError
	if errors.As(err, &existingAPI) {
		return existingAPI
	}
	if ctx != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return &APIError{Kind: ErrKindCanceled, Protocol: proto, Message: "stream canceled", Err: ctxErr}
		}
	}
	if isTimeoutError(err) {
		return &APIError{Kind: ErrKindNetwork, Protocol: proto, Message: RedactSecrets(err.Error(), secret)}
	}
	if errors.Is(err, context.Canceled) {
		return &APIError{Kind: ErrKindCanceled, Protocol: proto, Message: "stream canceled", Err: err}
	}

	reqID := ""
	if state != nil {
		reqID = state.requestIDValue()
	}
	var provErr *fantasy.ProviderError
	if errors.As(err, &provErr) {
		return classifyFantasyProviderError(proto, provErr, reqID, secret)
	}
	return classifyStreamReadError(ctx, proto, err, secret)
}

func classifyFantasyProviderError(proto Protocol, provErr *fantasy.ProviderError, fallbackReqID, secret string) *APIError {
	reqID := firstNonEmpty(provErr.RequestID, fallbackReqID)
	var retryAfter time.Duration
	for k, v := range provErr.ResponseHeaders {
		if strings.EqualFold(k, "retry-after") {
			retryAfter = parseRetryAfter(v)
			break
		}
	}

	if provErr.StatusCode >= 400 {
		msg := firstNonEmpty(provErr.Message, http.StatusText(provErr.StatusCode))
		return &APIError{
			Kind:       kindFromStatus(provErr.StatusCode),
			Protocol:   proto,
			StatusCode: provErr.StatusCode,
			Code:       RedactSecrets(provErr.ErrorType, secret),
			Message:    truncateDiagnosticText(RedactSecrets(msg, secret), 512),
			RequestID:  RedactSecrets(reqID, secret),
			RetryAfter: retryAfter,
		}
	}
	if len(bytes.TrimSpace(provErr.ResponseBody)) > 0 {
		if apiErr, ok := parseProviderSSEError(proto, string(provErr.ResponseBody), "", reqID, secret, true); ok {
			if apiErr.RetryAfter == 0 {
				apiErr.RetryAfter = retryAfter
			}
			return apiErr
		}
	}
	if provErr.AuthError {
		return &APIError{
			Kind:      ErrKindAuth,
			Protocol:  proto,
			Code:      RedactSecrets(provErr.ErrorType, secret),
			Message:   truncateDiagnosticText(RedactSecrets(provErr.Message, secret), 512),
			RequestID: RedactSecrets(reqID, secret),
		}
	}
	if provErr.IsContextTooLarge() {
		return &APIError{
			Kind:      ErrKindBadRequest,
			Protocol:  proto,
			Code:      RedactSecrets(firstNonEmpty(provErr.ErrorType, "context_length_exceeded"), secret),
			Message:   truncateDiagnosticText(RedactSecrets(provErr.Message, secret), 512),
			RequestID: RedactSecrets(reqID, secret),
		}
	}
	if provErr.ErrorType != "" {
		kind := classifyProviderEventError(provErr.ErrorType)
		msg := truncateDiagnosticText(RedactSecrets(firstNonEmpty(provErr.Message, provErr.Error()), secret), 512)
		return &APIError{
			Kind:       kind,
			Protocol:   proto,
			Code:       RedactSecrets(provErr.ErrorType, secret),
			Message:    msg,
			RequestID:  RedactSecrets(reqID, secret),
			RetryAfter: retryAfter,
			Transient:  kind == ErrKindStream && (provErr.TransientError || isTransientTransportMessage(msg)),
		}
	}
	msg := truncateDiagnosticText(RedactSecrets(firstNonEmpty(provErr.Message, provErr.Error()), secret), 512)
	return &APIError{
		Kind:       ErrKindStream,
		Protocol:   proto,
		Message:    msg,
		RequestID:  RedactSecrets(reqID, secret),
		RetryAfter: retryAfter,
		Transient:  errors.Is(provErr.Cause, io.ErrUnexpectedEOF) || fantasy.IsTransportError(provErr.Cause) || provErr.TransientError || provErr.IsRetryable() || isTransientTransportMessage(msg),
	}
}

// fantasyUsageToDoroUsage converts a Fantasy Usage struct into Doro's nullable
// Usage representation following protocol-specific input/cache semantics:
//   - ProtocolOpenAI / ProtocolOpenAIResponses: Fantasy already subtracted
//     CacheReadTokens from InputTokens, so Doro restores full prompt_tokens
//     (`InputTokens + CacheReadTokens`) to match Usage.ContextInputTokens.
//   - ProtocolAnthropic: InputTokens, CacheReadTokens, and CacheWriteTokens
//     are separate partitions; TotalTokens is left nil because Anthropic does
//     not report total_tokens on the wire.
//
// Zero-valued fields remain nil so omitted provider metrics are never
// fabricated into zero; wire-level presence taps record explicit zeros onto
// fantasyCallState directly.
func fantasyUsageToDoroUsage(proto Protocol, u fantasy.Usage) Usage {
	var out Usage
	isAnth := NormalizeProtocol(proto) == ProtocolAnthropic
	in := u.InputTokens
	if !isAnth {
		in += u.CacheReadTokens
	}
	if in > 0 {
		out.InputTokens = Int64Ptr(in)
	}
	if u.OutputTokens > 0 {
		out.OutputTokens = Int64Ptr(u.OutputTokens)
	}
	if u.CacheReadTokens > 0 {
		out.CacheReadTokens = Int64Ptr(u.CacheReadTokens)
	}
	if u.CacheCreationTokens > 0 {
		out.CacheWriteTokens = Int64Ptr(u.CacheCreationTokens)
	}
	if u.ReasoningTokens > 0 {
		out.ReasoningTokens = Int64Ptr(u.ReasoningTokens)
	}
	if !isAnth && u.TotalTokens > 0 {
		out.TotalTokens = Int64Ptr(u.TotalTokens)
	}
	return out
}

// mapFantasyFinishReason maps a Fantasy FinishReason into Doro's StopReason.
func mapFantasyFinishReason(r fantasy.FinishReason) StopReason {
	switch r {
	case fantasy.FinishReasonStop:
		return StopReasonEndTurn
	case fantasy.FinishReasonToolCalls:
		return StopReasonToolUse
	case fantasy.FinishReasonLength:
		return StopReasonMaxTokens
	case fantasy.FinishReasonContentFilter, fantasy.FinishReasonOther, fantasy.FinishReasonError:
		return StopReasonOther
	default:
		return StopReasonUnknown
	}
}

func isAbnormalFantasyFinishReason(r fantasy.FinishReason) bool {
	return r == fantasy.FinishReasonLength || r == fantasy.FinishReasonContentFilter || r == fantasy.FinishReasonError
}

type fantasyToolCallSlot struct {
	index      int
	seq        int
	id         string
	name       string
	argsBuf    strings.Builder
	finalInput string
	hasFinal   bool
	inputEnded bool
}

type validatedFantasyToolCall struct {
	index int
	call  ToolCall
}

// fantasyToolCallBuffer buffers tool calls from a Fantasy StreamResponse and
// validates them atomically ONLY on a valid normal terminal finish. Zero
// EventToolCallReady events are emitted on truncated, canceled, errored,
// missing-terminal, or malformed-JSON streams.
type fantasyToolCallBuffer struct {
	byID  map[string]*fantasyToolCallSlot
	order []*fantasyToolCallSlot
}

func newFantasyToolCallBuffer() *fantasyToolCallBuffer {
	return &fantasyToolCallBuffer{byID: make(map[string]*fantasyToolCallSlot)}
}

func (b *fantasyToolCallBuffer) start(id, name string, index int) *fantasyToolCallSlot {
	if id != "" {
		if existing, ok := b.byID[id]; ok {
			if existing.name == "" && name != "" {
				existing.name = name
			}
			if index >= 0 {
				existing.index = index
			}
			return existing
		}
	}
	if index < 0 {
		index = len(b.order)
	}
	slot := &fantasyToolCallSlot{index: index, seq: len(b.order), id: id, name: name}
	if id != "" {
		b.byID[id] = slot
	}
	b.order = append(b.order, slot)
	return slot
}

func (b *fantasyToolCallBuffer) delta(id, argsDelta string) (*fantasyToolCallSlot, bool) {
	slot, ok := b.byID[id]
	if !ok {
		return nil, false
	}
	if argsDelta != "" {
		slot.argsBuf.WriteString(argsDelta)
	}
	return slot, true
}

func (b *fantasyToolCallBuffer) endInput(id string) {
	if slot, ok := b.byID[id]; ok {
		slot.inputEnded = true
	}
}

// complete records a Fantasy StreamPartTypeToolCall payload and immediately
// validates its name and JSON object arguments so malformed tool calls fail
// deterministically as ErrKindInvalidToolArgs without emitting EventToolCallReady.
func (b *fantasyToolCallBuffer) complete(proto Protocol, id, name, input string) (*fantasyToolCallSlot, error) {
	slot := b.start(id, name, -1)
	if name != "" {
		slot.name = name
	}
	slot.finalInput = input
	slot.hasFinal = true
	slot.inputEnded = true

	if strings.TrimSpace(slot.name) == "" {
		return nil, &APIError{
			Kind:     ErrKindInvalidToolArgs,
			Protocol: proto,
			Message:  fmt.Sprintf("tool call at index %d (id=%q) missing function name", slot.index, slot.id),
		}
	}
	if _, err := validateToolArguments(slot.rawArguments()); err != nil {
		return nil, &APIError{
			Kind:     ErrKindInvalidToolArgs,
			Protocol: proto,
			Message:  fmt.Sprintf("tool call %q (index %d, id=%q): %v", slot.name, slot.index, slot.id, err),
		}
	}
	return slot, nil
}

func (s *fantasyToolCallSlot) rawArguments() string {
	if s.hasFinal && strings.TrimSpace(s.finalInput) != "" {
		return s.finalInput
	}
	if s.argsBuf.Len() > 0 {
		return s.argsBuf.String()
	}
	if s.hasFinal {
		return s.finalInput
	}
	return ""
}

// finalize atomically validates all buffered tool calls in deterministic
// ascending index order on terminal finish.
func (b *fantasyToolCallBuffer) finalize(proto Protocol, finishReason fantasy.FinishReason, sortByIndex bool) ([]validatedFantasyToolCall, error) {
	if len(b.order) == 0 {
		return nil, nil
	}
	slots := make([]*fantasyToolCallSlot, len(b.order))
	copy(slots, b.order)
	if sortByIndex {
		sort.Slice(slots, func(i, j int) bool {
			if slots[i].index != slots[j].index {
				return slots[i].index < slots[j].index
			}
			return slots[i].seq < slots[j].seq
		})
	}

	out := make([]validatedFantasyToolCall, 0, len(slots))
	for _, slot := range slots {
		if strings.TrimSpace(slot.name) == "" {
			return nil, &APIError{
				Kind:     ErrKindInvalidToolArgs,
				Protocol: proto,
				Message:  fmt.Sprintf("tool call at index %d (id=%q) missing function name", slot.index, slot.id),
			}
		}
		validArgs, err := validateToolArguments(slot.rawArguments())
		if err != nil {
			return nil, &APIError{
				Kind:     ErrKindInvalidToolArgs,
				Protocol: proto,
				Message:  fmt.Sprintf("tool call %q (index %d, id=%q): %v", slot.name, slot.index, slot.id, err),
			}
		}
		if isAbnormalFantasyFinishReason(finishReason) {
			return nil, &APIError{
				Kind:     ErrKindInvalidToolArgs,
				Protocol: proto,
				Message:  fmt.Sprintf("tool call %q (index %d, id=%q) interrupted by abnormal finish_reason %q", slot.name, slot.index, slot.id, finishReason),
			}
		}
		out = append(out, validatedFantasyToolCall{
			index: slot.index,
			call:  ToolCall{ID: slot.id, Name: slot.name, Arguments: validArgs},
		})
	}
	return out, nil
}

// finalizeFantasyStream performs the shared post-stream verification and event
// emission shared across OpenAI Chat, Anthropic Messages, and OpenAI Responses:
// checks recorded errors/cancellation/terminal finish, validates buffered tool
// calls atomically, emits pending usage, and emits EventToolCallReady in order.
func finalizeFantasyStream(
	ctx context.Context,
	proto Protocol,
	callState *fantasyCallState,
	toolBuf *fantasyToolCallBuffer,
	finishReason fantasy.FinishReason,
	sawFinish bool,
	secret string,
	emit func(Event) error,
	resp *Response,
) ([]validatedFantasyToolCall, error) {
	if apiErr := callState.apiError(); apiErr != nil {
		return nil, apiErr
	}
	if err := ctx.Err(); err != nil {
		return nil, classifyStreamReadError(ctx, proto, err, secret)
	}
	if !sawFinish {
		return nil, classifyFantasyError(ctx, proto, fantasy.NewIncompleteStreamError(), callState, secret)
	}
	if m := callState.modelName(); m != "" {
		resp.Model = m
	}

	validatedCalls, err := toolBuf.finalize(proto, finishReason, true)
	if err != nil {
		return nil, err
	}
	if err := emitPendingCallUsage(callState, emit, resp); err != nil {
		return nil, err
	}
	for _, vc := range validatedCalls {
		resp.ToolCalls = append(resp.ToolCalls, vc.call)
		tcCopy := vc.call.Clone()
		if err := emitEvent(emit, Event{
			Type:          EventToolCallReady,
			ToolCallIndex: vc.index,
			ToolCallID:    tcCopy.ID,
			ToolCallName:  tcCopy.Name,
			ToolCall:      &tcCopy,
		}); err != nil {
			return nil, err
		}
	}
	return validatedCalls, nil
}

// emitFantasyStreamDone emits the final EventDone carrying actual model, stop
// reason, and cloned usage (nil when no provider usage was reported).
func emitFantasyStreamDone(emit func(Event) error, resp *Response) error {
	var doneUsage *Usage
	if !resp.Usage.IsEmpty() {
		u := resp.Usage.Clone()
		doneUsage = &u
	}
	return emitEvent(emit, Event{
		Type:       EventDone,
		Model:      resp.Model,
		StopReason: resp.StopReason,
		Usage:      doneUsage,
	})
}

// normalizeToolSchemaMap decodes a ToolDef JSON Schema into a map suitable for
// fantasy.FunctionTool.InputSchema, converting "required" from []any to
// []string so Fantasy providers (notably Anthropic) preserve required fields.
func normalizeToolSchemaMap(raw json.RawMessage) map[string]any {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	var m map[string]any
	if err := json.Unmarshal(trimmed, &m); err != nil || m == nil {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	if _, ok := m["type"]; !ok {
		m["type"] = "object"
	}
	if _, ok := m["properties"]; !ok {
		m["properties"] = map[string]any{}
	}
	if reqRaw, ok := m["required"].([]any); ok {
		reqs := make([]string, 0, len(reqRaw))
		for _, item := range reqRaw {
			if s, ok := item.(string); ok {
				reqs = append(reqs, s)
			}
		}
		m["required"] = reqs
	}
	return m
}

// toolDefsToFantasyTools converts Doro ToolDefs into Fantasy FunctionTools,
// optionally attaching providerOptions to the final tool (e.g. Anthropic cache_control).
func toolDefsToFantasyTools(defs []ToolDef, lastToolOpts fantasy.ProviderOptions) []fantasy.Tool {
	if len(defs) == 0 {
		return nil
	}
	tools := make([]fantasy.Tool, 0, len(defs))
	for i, d := range defs {
		ft := fantasy.FunctionTool{
			Name:        d.Name,
			Description: d.Description,
			InputSchema: normalizeToolSchemaMap(d.Parameters),
		}
		if i == len(defs)-1 && lastToolOpts != nil {
			ft.ProviderOptions = lastToolOpts
		}
		tools = append(tools, ft)
	}
	return tools
}

func parseNonNegIndex(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n < 0 {
		return -1
	}
	return n
}

func emitPendingCallUsage(state *fantasyCallState, emit func(Event) error, resp *Response) error {
	u, model, ok := state.takeDirtyUsage()
	if !ok {
		return nil
	}
	if model != "" {
		resp.Model = model
	}
	resp.Usage.Merge(u)
	evUsage := resp.Usage.Clone()
	return emitEvent(emit, Event{Type: EventUsage, Model: resp.Model, Usage: &evUsage})
}
