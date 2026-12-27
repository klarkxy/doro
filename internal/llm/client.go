package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const maxErrorBodyBytes = 64 << 10 // 64 KiB cap for HTTP error diagnostics

// ClientOption configures optional HTTP behavior for NewClient.
type ClientOption func(*clientOptions)

type clientOptions struct {
	httpClient   *http.Client
	capsResolver func(model string) Capabilities
}

// WithHTTPClient overrides the underlying *http.Client used for API requests.
func WithHTTPClient(hc *http.Client) ClientOption {
	return func(o *clientOptions) {
		o.httpClient = hc
	}
}

// WithCapabilitiesResolver supplies a dynamic per-model Capabilities overlay
// resolver used by the client when requests switch models at runtime
// (e.g. doro.set({model})). Returned fields are merged on top of
// DefaultCapabilities(proto, model) and Config.Capabilities so partial overrides
// never drop baseline or global declarations.
func WithCapabilitiesResolver(fn func(model string) Capabilities) ClientOption {
	return func(o *clientOptions) {
		o.capsResolver = fn
	}
}

// NewClient constructs a streaming Client for the configured model provider.
// It validates cfg up front (taking any WithCapabilitiesResolver into account)
// and resolves ProtocolAuto to ProtocolAnthropic, ProtocolOpenAI, or
// ProtocolOpenAIResponses.
func NewClient(cfg Config, opts ...ClientOption) (Client, error) {
	var co clientOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&co)
		}
	}
	if err := cfg.validateBase(); err != nil {
		return nil, err
	}

	proto := cfg.ResolvedProtocol()
	effectiveCaps := MergeCapabilities(DefaultCapabilities(proto, cfg.Model), cfg.Capabilities)
	if co.capsResolver != nil {
		resCaps := co.capsResolver(strings.TrimSpace(cfg.Model))
		if err := resCaps.Validate(); err != nil {
			return nil, err
		}
		effectiveCaps = effectiveCaps.Merge(resCaps)
	}
	if err := ValidateEffort(cfg.Effort, effectiveCaps); err != nil {
		return nil, err
	}

	hc := co.httpClient
	if hc == nil {
		timeout := cfg.Timeout
		if timeout == 0 {
			timeout = DefaultTimeout
		}
		hc = &http.Client{
			Timeout: timeout,
		}
	}

	switch proto {
	case ProtocolAnthropic:
		return &anthropicClient{
			cfg:          cfg,
			httpClient:   hc,
			capsResolver: co.capsResolver,
		}, nil
	case ProtocolOpenAI:
		return &openAIClient{
			cfg:          cfg,
			httpClient:   hc,
			capsResolver: co.capsResolver,
		}, nil
	case ProtocolOpenAIResponses:
		return &openAIResponsesClient{
			cfg:          cfg,
			httpClient:   hc,
			capsResolver: co.capsResolver,
		}, nil
	default:
		return nil, &ConfigError{
			Field:   "protocol",
			Message: fmt.Sprintf("unsupported resolved protocol %q", proto),
		}
	}
}

func resolveEndpointURL(baseURL string, exactSuffixes []string, v1Suffix, defaultSuffix string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return "", err
	}
	trimmedPath := strings.TrimRight(u.Path, "/")
	lowerPath := strings.ToLower(trimmedPath)
	for _, s := range exactSuffixes {
		if strings.HasSuffix(lowerPath, s) {
			u.Path = trimmedPath
			return u.String(), nil
		}
	}
	if strings.HasSuffix(lowerPath, "/v1") {
		u.Path = trimmedPath + v1Suffix
	} else {
		u.Path = trimmedPath + defaultSuffix
	}
	return u.String(), nil
}

func classifyTransportError(ctx context.Context, proto Protocol, err error, secret string) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return &APIError{
			Kind:     ErrKindCanceled,
			Protocol: proto,
			Message:  "request canceled",
			Err:      ctxErr,
		}
	}
	if errors.Is(err, context.Canceled) {
		return &APIError{
			Kind:     ErrKindCanceled,
			Protocol: proto,
			Message:  "request canceled",
			Err:      err,
		}
	}
	// When ctx.Err() == nil, deadline/timeout errors come from transport or
	// http.Client timeouts rather than caller cancellation and are retryable.
	return &APIError{
		Kind:     ErrKindNetwork,
		Protocol: proto,
		Message:  RedactSecrets(err.Error(), secret),
	}
}

func classifyStreamReadError(ctx context.Context, proto Protocol, err error, secret string) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return &APIError{
			Kind:     ErrKindCanceled,
			Protocol: proto,
			Message:  "stream canceled",
			Err:      ctxErr,
		}
	}
	if errors.Is(err, context.Canceled) {
		return &APIError{
			Kind:     ErrKindCanceled,
			Protocol: proto,
			Message:  "stream canceled",
			Err:      err,
		}
	}
	if errors.Is(err, errSSEEventTooLarge) {
		return &APIError{
			Kind:      ErrKindStream,
			Protocol:  proto,
			Message:   RedactSecrets(err.Error(), secret),
			Transient: false,
		}
	}
	if isTimeoutError(err) {
		return &APIError{
			Kind:     ErrKindNetwork,
			Protocol: proto,
			Message:  RedactSecrets(err.Error(), secret),
		}
	}
	return &APIError{
		Kind:      ErrKindStream,
		Protocol:  proto,
		Message:   RedactSecrets(err.Error(), secret),
		Transient: true,
	}
}

func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

type providerErrorEnvelope struct {
	Type    string          `json:"type"`
	Code    any             `json:"code"`
	Error   json.RawMessage `json:"error"`
	Message string          `json:"message"`
}

type providerNestedError struct {
	Type    string `json:"type"`
	Code    any    `json:"code"`
	Message string `json:"message"`
}

func classifyHTTPError(proto Protocol, resp *http.Response, secret string) error {
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	requestID := firstNonEmpty(
		resp.Header.Get("request-id"),
		resp.Header.Get("x-request-id"),
		resp.Header.Get("anthropic-request-id"),
	)
	retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))

	kind := kindFromStatus(resp.StatusCode)
	var code, msg string
	var errType, errCode, topType, topCode string
	var hasErrorEnvelope bool

	if len(bodyBytes) > 0 {
		var env providerErrorEnvelope
		if json.Unmarshal(bodyBytes, &env) == nil {
			topCode = stringifyAny(env.Code)
			if t := strings.TrimSpace(env.Type); t != "" && !strings.EqualFold(t, "error") {
				topType = t
			}
			var nested providerNestedError
			var errStr string
			trimmedErr := strings.TrimSpace(string(env.Error))
			if trimmedErr != "" && trimmedErr != "null" {
				if json.Unmarshal(env.Error, &nested) == nil {
					errType = nested.Type
					errCode = stringifyAny(nested.Code)
					hasErrorEnvelope = hasErrorEnvelope ||
						strings.TrimSpace(nested.Type) != "" ||
						nested.Code != nil ||
						strings.TrimSpace(nested.Message) != ""
				} else if json.Unmarshal(env.Error, &errStr) == nil && strings.TrimSpace(errStr) != "" {
					hasErrorEnvelope = true
				}
			}
			hasErrorEnvelope = hasErrorEnvelope ||
				strings.EqualFold(strings.TrimSpace(env.Type), "error") ||
				strings.Contains(strings.ToLower(topType), "error") ||
				classifyProviderEventError(topType) != ErrKindStream ||
				env.Code != nil ||
				strings.TrimSpace(env.Message) != ""

			code = firstNonEmpty(errType, errCode, topCode, topType)
			msg = firstNonEmpty(nested.Message, errStr, env.Message)
		} else {
			// Non-JSON payload returned with an application/json error status or header.
			hasErrorEnvelope = true
		}
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		// 2xx application/json is never a transient network failure by itself;
		// classify from the parsed error envelope and default to non-retryable stream error.
		switch proto {
		case ProtocolAnthropic:
			kind = classifyAnthropicEventError(errCode, errType, topCode, topType)
		case ProtocolOpenAI:
			kind = classifyProviderEventError(errCode, errType, topCode, topType)
		case ProtocolOpenAIResponses:
			kind = classifyOpenAIResponsesEventError(errCode, errType, topCode, topType)
		default:
			kind = ErrKindStream
		}
	}
	if msg == "" {
		raw := strings.TrimSpace(string(bodyBytes))
		if raw != "" {
			if len(raw) > 512 {
				raw = raw[:512] + "..."
			}
			msg = raw
		} else {
			msg = http.StatusText(resp.StatusCode)
		}
	}

	transient := resp.StatusCode >= 200 && resp.StatusCode < 300 &&
		kind == ErrKindStream &&
		hasErrorEnvelope &&
		isTransientTransportMessage(msg)

	return &APIError{
		Kind:       kind,
		Protocol:   proto,
		StatusCode: resp.StatusCode,
		Code:       RedactSecrets(code, secret),
		Message:    RedactSecrets(msg, secret),
		RequestID:  RedactSecrets(requestID, secret),
		RetryAfter: retryAfter,
		Transient:  transient,
	}
}

func kindFromStatus(status int) ErrorKind {
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return ErrKindAuth
	case status == http.StatusRequestTimeout:
		return ErrKindNetwork
	case status == http.StatusTooManyRequests:
		return ErrKindRateLimit
	case status >= 400 && status < 500:
		return ErrKindBadRequest
	case status >= 500:
		return ErrKindServer
	default:
		return ErrKindNetwork
	}
}

func parseRetryAfter(val string) time.Duration {
	val = strings.TrimSpace(val)
	if val == "" {
		return 0
	}
	if secs, err := strconv.ParseInt(val, 10, 64); err == nil && secs > 0 {
		const maxRetryAfterSecs = math.MaxInt64 / int64(time.Second)
		if secs >= maxRetryAfterSecs {
			return time.Duration(math.MaxInt64)
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(val); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

func classifyNumericStatusCode(raw string) (ErrorKind, bool) {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 400 || n >= 600 {
		return "", false
	}
	return kindFromStatus(n), true
}

func parseProviderSSEError(proto Protocol, data, frameEvent, requestID, secret string, forceError bool) (*APIError, bool) {
	var env struct {
		Type    string          `json:"type"`
		Code    any             `json:"code"`
		Error   json.RawMessage `json:"error"`
		Message json.RawMessage `json:"message"`
		Reason  string          `json:"reason"`
	}
	if err := json.Unmarshal([]byte(data), &env); err != nil {
		if forceError {
			redacted := truncateDiagnosticText(RedactSecrets(data, secret), 512)
			return &APIError{
				Kind:      ErrKindStream,
				Protocol:  proto,
				RequestID: RedactSecrets(requestID, secret),
				Message:   redacted,
				Transient: isTransientTransportMessage(redacted),
			}, true
		}
		return nil, false
	}

	var (
		nested         providerNestedError
		errType        string
		errCode        string
		errStr         string
		hasNestedError = hasJSONValue(env.Error)
	)
	if hasNestedError {
		if json.Unmarshal(env.Error, &nested) == nil {
			errType = strings.TrimSpace(nested.Type)
			errCode = stringifyAny(nested.Code)
		} else {
			errStr = decodeJSONString(env.Error)
		}
	}

	rawTopType := strings.TrimSpace(env.Type)
	isLiteralErrorType := strings.EqualFold(rawTopType, "error")
	topType := rawTopType
	if isLiteralErrorType {
		topType = ""
	}
	topCode := stringifyAny(env.Code)
	topMsg := firstNonEmpty(decodeJSONString(env.Message), strings.TrimSpace(env.Reason))

	kind := classifyProviderEventError(errCode, errType, topCode, topType)
	msg := firstNonEmpty(nested.Message, errStr, topMsg)

	isErrorEvent := forceError ||
		strings.EqualFold(strings.TrimSpace(frameEvent), "error") ||
		isLiteralErrorType ||
		hasNestedError ||
		kind != ErrKindStream ||
		topCode != "" ||
		strings.Contains(strings.ToLower(topType), "error") ||
		(msg != "" && isTransientTransportMessage(msg))
	if !isErrorEvent {
		return nil, false
	}

	var code string
	if proto == ProtocolOpenAIResponses {
		code = firstNonEmpty(errCode, errType, topCode, topType)
	} else {
		code = firstNonEmpty(errType, errCode, topType, topCode)
	}

	if msg == "" {
		msg = "stream error event"
	}
	redactedMsg := truncateDiagnosticText(RedactSecrets(msg, secret), 512)
	return &APIError{
		Kind:      kind,
		Protocol:  proto,
		Code:      RedactSecrets(code, secret),
		Message:   redactedMsg,
		RequestID: RedactSecrets(requestID, secret),
		Transient: kind == ErrKindStream && isTransientTransportMessage(redactedMsg),
	}, true
}

func hasJSONValue(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func decodeJSONString(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return ""
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return ""
	}
	return strings.TrimSpace(s)
}

func truncateDiagnosticText(raw string, maxBytes int) string {
	s := strings.TrimSpace(raw)
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func stringifyAny(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatInt(int64(x), 10)
	default:
		return fmt.Sprint(x)
	}
}
