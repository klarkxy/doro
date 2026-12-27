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

// newFantasyCallHTTPClient returns an isolated per-call HTTP client wrapper
// implementing option.HTTPClient (Do) around base. The caller's *http.Client is
// never mutated, preserving Timeout, Jar, CheckRedirect, and Transport across
// concurrent requests.
//
// URL rewriting, allowlisted header sanitization, and body mutation happen
// before base.Do so Cookie Jars and CheckRedirect see the canonical resolved
// endpoint and same-origin 307/308 redirects follow their Location header
// without being rewritten back to the initial endpoint.
//
// Note: upstream charm.land/fantasy v0.48.6 does not expose SDK
// WithoutEnvironmentDefaults hooks for providers/openai or providers/anthropic,
// so ambient syntactically invalid OPENAI_BASE_URL/ANTHROPIC_BASE_URL env vars
// cannot be suppressed without mutating process env (which is intentionally
// avoided for concurrency safety).
func newFantasyCallHTTPClient(ctx context.Context, base *http.Client, opts fantasyCallOptions) (*fantasyHTTPClient, *fantasyCallState) {
	state := &fantasyCallState{proto: opts.Protocol, secret: opts.Secret}
	return &fantasyHTTPClient{
		callCtx:      ctx,
		base:         base,
		endpoint:     opts.Endpoint,
		proto:        opts.Protocol,
		secret:       opts.Secret,
		bodyMutator:  opts.BodyMutator,
		sseInspector: opts.SSEInspector,
		state:        state,
	}, state
}

type fantasyHTTPClient struct {
	callCtx      context.Context
	base         *http.Client
	endpoint     string
	proto        Protocol
	secret       string
	bodyMutator  func([]byte) ([]byte, error)
	sseInspector fantasySSEInspector
	state        *fantasyCallState
}

func (c *fantasyHTTPClient) Do(req *http.Request) (*http.Response, error) {
	reqCopy := req.Clone(req.Context())
	reqCopy.RequestURI = ""
	if c.endpoint != "" {
		targetURL, err := url.Parse(c.endpoint)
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
	reqCopy.Header = buildCleanFantasyHeaders(req.Header, c.proto, c.secret)

	if c.bodyMutator != nil && reqCopy.Body != nil {
		origBody, err := io.ReadAll(reqCopy.Body)
		_ = reqCopy.Body.Close()
		if err != nil {
			apiErr := classifyFantasyTransportErr(c.callCtx, c.proto, err, c.secret)
			c.state.setAPIError(apiErr)
			return nil, apiErr
		}
		mutated, err := c.bodyMutator(origBody)
		if err != nil {
			apiErr := &APIError{Kind: ErrKindBadRequest, Protocol: c.proto, Message: RedactSecrets(err.Error(), c.secret), Err: err}
			c.state.setAPIError(apiErr)
			return nil, apiErr
		}
		reqCopy.Body = io.NopCloser(bytes.NewReader(mutated))
		reqCopy.ContentLength = int64(len(mutated))
		reqCopy.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(mutated)), nil
		}
	}

	var client http.Client
	if c.base != nil {
		client = *c.base
	}
	origCheck := client.CheckRedirect
	client.CheckRedirect = func(redirReq *http.Request, via []*http.Request) error {
		if len(via) > 0 && !sameOriginURL(via[0].URL, redirReq.URL) {
			redirReq.Header.Del("Authorization")
			redirReq.Header.Del("X-Api-Key")
		}
		if origCheck != nil {
			return origCheck(redirReq, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}

	resp, err := client.Do(reqCopy)
	if err != nil {
		apiErr := classifyFantasyTransportErr(c.callCtx, c.proto, err, c.secret)
		c.state.setAPIError(apiErr)
		return nil, apiErr
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 ||
		strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "application/json") {
		apiErr, _ := classifyHTTPError(c.proto, resp, c.secret).(*APIError)
		_ = resp.Body.Close()
		c.state.setAPIError(apiErr)
		return nil, apiErr
	}

	c.state.setRequestID(firstNonEmpty(
		resp.Header.Get("request-id"),
		resp.Header.Get("x-request-id"),
		resp.Header.Get("anthropic-request-id"),
	))

	if c.sseInspector != nil && resp.Body != nil {
		resp.Body = &fantasySSEBodyGuard{
			ctx:       c.callCtx,
			src:       resp.Body,
			reader:    newSSEReader(resp.Body),
			proto:     c.proto,
			secret:    c.secret,
			state:     c.state,
			inspector: c.sseInspector,
		}
	} else if resp.Body != nil {
		resp.Body = &onceReadCloser{ReadCloser: resp.Body}
	}
	if resp.Body != nil {
		c.state.trackBody(resp.Body)
	}
	return resp, nil
}

func sameOriginURL(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
}

// buildCleanFantasyHeaders constructs outbound HTTP headers strictly from an
// allowlist + explicit Doro config credentials so ambient SDK environment vars
// (OPENAI_ORG_ID, OPENAI_PROJECT_ID, OPENAI_CUSTOM_HEADERS,
// ANTHROPIC_CUSTOM_HEADERS, ambient API keys/auth tokens, Content-Encoding,
// Accept-Encoding, Content-Type overrides) can never leak or corrupt requests.
func buildCleanFantasyHeaders(orig http.Header, proto Protocol, secret string) http.Header {
	clean := make(http.Header)
	clean.Set("Content-Type", "application/json")
	clean.Set("Accept", "text/event-stream")
	if orig != nil {
		if ua := strings.TrimSpace(orig.Get("User-Agent")); ua != "" {
			clean.Set("User-Agent", ua)
		}
	}

	switch NormalizeProtocol(proto) {
	case ProtocolAnthropic:
		if secret != "" {
			clean.Set("X-Api-Key", secret)
			clean.Set("Authorization", "Bearer "+secret)
		}
		clean.Set("Anthropic-Version", anthropicVersion)
		if orig != nil {
			for _, v := range filterAmbientHeaderValues(orig.Values("Anthropic-Beta"), "ANTHROPIC_CUSTOM_HEADERS", "anthropic-beta") {
				clean.Add("Anthropic-Beta", v)
			}
		}
	default:
		if secret != "" {
			clean.Set("Authorization", "Bearer "+secret)
		}
	}
	return clean
}

func filterAmbientHeaderValues(vals []string, envVar, headerKey string) []string {
	if len(vals) == 0 {
		return nil
	}
	raw, ok := os.LookupEnv(envVar)
	if !ok || strings.TrimSpace(raw) == "" {
		return vals
	}
	ambient := make(map[string]bool)
	for _, line := range strings.Split(raw, "\n") {
		colon := strings.Index(line, ":")
		if colon < 0 {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(line[:colon]), headerKey) {
			ambient[strings.TrimSpace(line[colon+1:])] = true
		}
	}
	if len(ambient) == 0 {
		return vals
	}
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		if !ambient[strings.TrimSpace(v)] {
			out = append(out, v)
		}
	}
	return out
}

type onceReadCloser struct {
	io.ReadCloser
	once sync.Once
	err  error
}

func (o *onceReadCloser) Close() error {
	o.once.Do(func() {
		if o.ReadCloser != nil {
			o.err = o.ReadCloser.Close()
		}
	})
	return o.err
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

	out       bytes.Buffer
	done      bool
	eofErr    error
	closeOnce sync.Once
	closeErr  error
}

func (g *fantasySSEBodyGuard) checkCanceled() error {
	if g.ctx != nil {
		if ctxErr := g.ctx.Err(); ctxErr != nil {
			apiErr := &APIError{Kind: ErrKindCanceled, Protocol: g.proto, Message: "stream canceled", Err: ctxErr}
			g.state.setAPIError(apiErr)
			g.out.Reset()
			g.done, g.eofErr = true, apiErr
			return apiErr
		}
	}
	return nil
}

func (g *fantasySSEBodyGuard) Read(p []byte) (int, error) {
	if err := g.checkCanceled(); err != nil {
		return 0, err
	}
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
		if err := g.checkCanceled(); err != nil {
			return 0, err
		}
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
		if strings.TrimSpace(ev.Data) == "" && !strings.EqualFold(strings.TrimSpace(ev.Event), "error") {
			continue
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
	g.closeOnce.Do(func() {
		if g.src != nil {
			g.closeErr = g.src.Close()
		}
	})
	return g.closeErr
}

// consumeFantasyStream iterates a Fantasy StreamResponse directly rather than
// via `for range`, preventing Go rangefunc runtime panics if an upstream
// provider calls yield again after returning false (e.g. Fantasy v0.48.6's
// OpenAI provider yielding StreamPartTypeFinish after an unchecked
// StreamPartTypeWarnings yield).
func consumeFantasyStream(stream fantasy.StreamResponse, fn func(fantasy.StreamPart) error) error {
	var stopErr error
	stream(func(part fantasy.StreamPart) bool {
		if stopErr != nil {
			return false
		}
		if err := fn(part); err != nil {
			stopErr = err
			return false
		}
		return true
	})
	return stopErr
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

func isNormalToolCallFinishReason(r fantasy.FinishReason) bool {
	return r == fantasy.FinishReasonToolCalls || r == fantasy.FinishReasonStop
}

type fantasyToolCallSlot struct {
	index      int
	seq        int
	id         string
	name       string
	argsBuf    strings.Builder
	finalInput string
	sawArgs    bool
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
	byID            map[string]*fantasyToolCallSlot
	order           []*fantasyToolCallSlot
	requireWireArgs bool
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

func (b *fantasyToolCallBuffer) startChecked(proto Protocol, id, name string, index int) (*fantasyToolCallSlot, error) {
	if strings.TrimSpace(id) == "" {
		return nil, &APIError{
			Kind:     ErrKindInvalidToolArgs,
			Protocol: proto,
			Message:  fmt.Sprintf("tool call at index %d missing call id", index),
		}
	}
	if existing, ok := b.byID[id]; ok {
		if existing.hasFinal || existing.inputEnded || (index >= 0 && existing.index >= 0 && existing.index != index) {
			return nil, &APIError{
				Kind:     ErrKindInvalidToolArgs,
				Protocol: proto,
				Message:  fmt.Sprintf("duplicate tool call id %q across indices %d and %d", id, existing.index, index),
			}
		}
	}
	return b.start(id, name, index), nil
}

func (b *fantasyToolCallBuffer) markHasWireArgs(id string) {
	if slot, ok := b.byID[id]; ok {
		slot.sawArgs = true
	}
}

func (b *fantasyToolCallBuffer) delta(id, argsDelta string) (*fantasyToolCallSlot, bool) {
	slot, ok := b.byID[id]
	if !ok {
		return nil, false
	}
	if argsDelta != "" {
		slot.sawArgs = true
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
	return b.completeWithMeta(proto, id, id, name, -1, false, input)
}

func (b *fantasyToolCallBuffer) completeWithMeta(proto Protocol, lookupID, finalID, finalName string, index int, sawArgs bool, input string) (*fantasyToolCallSlot, error) {
	key := lookupID
	if strings.TrimSpace(key) == "" {
		key = finalID
	}
	if strings.TrimSpace(key) == "" {
		return nil, &APIError{
			Kind:     ErrKindInvalidToolArgs,
			Protocol: proto,
			Message:  fmt.Sprintf("tool call at index %d missing call id", index),
		}
	}
	if existing, ok := b.byID[key]; ok && existing.hasFinal {
		return nil, &APIError{
			Kind:     ErrKindInvalidToolArgs,
			Protocol: proto,
			Message:  fmt.Sprintf("duplicate completion for tool call id %q", key),
		}
	}
	slot := b.start(key, finalName, index)
	if strings.TrimSpace(finalID) != "" {
		slot.id = finalID
	}
	if finalName != "" {
		slot.name = finalName
	}
	if index >= 0 {
		slot.index = index
	}
	if sawArgs {
		slot.sawArgs = true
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
	if b.requireWireArgs && !slot.sawArgs {
		return nil, &APIError{
			Kind:     ErrKindInvalidToolArgs,
			Protocol: proto,
			Message:  fmt.Sprintf("tool call %q (index %d, id=%q) missing arguments", slot.name, slot.index, slot.id),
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
	if !isNormalToolCallFinishReason(finishReason) {
		first := b.order[0]
		return nil, &APIError{
			Kind:     ErrKindInvalidToolArgs,
			Protocol: proto,
			Message:  fmt.Sprintf("tool call %q (index %d, id=%q) interrupted by non-terminal or abnormal finish_reason %q", first.name, first.index, first.id, finishReason),
		}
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

	seenIDs := make(map[string]bool, len(slots))
	out := make([]validatedFantasyToolCall, 0, len(slots))
	for _, slot := range slots {
		if strings.TrimSpace(slot.id) == "" {
			return nil, &APIError{
				Kind:     ErrKindInvalidToolArgs,
				Protocol: proto,
				Message:  fmt.Sprintf("tool call at index %d missing call id", slot.index),
			}
		}
		if seenIDs[slot.id] {
			return nil, &APIError{
				Kind:     ErrKindInvalidToolArgs,
				Protocol: proto,
				Message:  fmt.Sprintf("duplicate tool call id %q", slot.id),
			}
		}
		seenIDs[slot.id] = true
		if !slot.inputEnded || !slot.hasFinal {
			return nil, &APIError{
				Kind:     ErrKindInvalidToolArgs,
				Protocol: proto,
				Message:  fmt.Sprintf("tool call %q (index %d, id=%q) did not complete before finish", slot.name, slot.index, slot.id),
			}
		}
		if strings.TrimSpace(slot.name) == "" {
			return nil, &APIError{
				Kind:     ErrKindInvalidToolArgs,
				Protocol: proto,
				Message:  fmt.Sprintf("tool call at index %d (id=%q) missing function name", slot.index, slot.id),
			}
		}
		if b.requireWireArgs && !slot.sawArgs {
			return nil, &APIError{
				Kind:     ErrKindInvalidToolArgs,
				Protocol: proto,
				Message:  fmt.Sprintf("tool call %q (index %d, id=%q) missing arguments", slot.name, slot.index, slot.id),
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
	if err := ctx.Err(); err != nil {
		return nil, classifyStreamReadError(ctx, proto, err, secret)
	}
	if err := emitPendingCallUsage(callState, emit, resp); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, classifyStreamReadError(ctx, proto, err, secret)
	}
	for _, vc := range validatedCalls {
		if err := ctx.Err(); err != nil {
			return nil, classifyStreamReadError(ctx, proto, err, secret)
		}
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
		if err := ctx.Err(); err != nil {
			return nil, classifyStreamReadError(ctx, proto, err, secret)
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
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil || m == nil {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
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
