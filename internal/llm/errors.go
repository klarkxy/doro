package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// RedactedValue is the constant placeholder substituted for secrets in logs,
// string formatting, JSON serialization, and error messages.
const RedactedValue = "[REDACTED]"

// ErrorKind categorizes model API and configuration failures so callers can
// handle retries, auth prompts, and cancellation cleanly.
type ErrorKind string

const (
	ErrKindConfig          ErrorKind = "config"
	ErrKindAuth            ErrorKind = "auth"
	ErrKindRateLimit       ErrorKind = "rate_limit"
	ErrKindBadRequest      ErrorKind = "bad_request"
	ErrKindServer          ErrorKind = "server"
	ErrKindNetwork         ErrorKind = "network"
	ErrKindStream          ErrorKind = "stream"
	ErrKindInvalidToolArgs ErrorKind = "invalid_tool_args"
	ErrKindCanceled        ErrorKind = "canceled"
)

// ConfigError indicates a missing or invalid configuration field.
type ConfigError struct {
	Field   string
	Message string
	Cause   error
}

// Error implements error without exposing any secret values.
func (e *ConfigError) Error() string {
	if e == nil {
		return ""
	}
	if e.Field != "" {
		if e.Cause != nil {
			return fmt.Sprintf("llm config error (%s): %s: %v", e.Field, e.Message, e.Cause)
		}
		return fmt.Sprintf("llm config error (%s): %s", e.Field, e.Message)
	}
	if e.Cause != nil {
		return fmt.Sprintf("llm config error: %s: %v", e.Message, e.Cause)
	}
	return fmt.Sprintf("llm config error: %s", e.Message)
}

// Unwrap returns the underlying error if present.
func (e *ConfigError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// APIError represents a classified failure from a model API call or stream.
type APIError struct {
	Kind       ErrorKind
	Protocol   Protocol
	StatusCode int
	Code       string
	Message    string
	RequestID  string
	RetryAfter time.Duration
	// Transient marks stream interruptions (e.g. unexpected EOF or mid-stream
	// socket drop) that are safe to retry, distinguishing them from
	// deterministic protocol/decoding ErrKindStream failures.
	Transient bool
	Err       error
}

// Error returns a concise diagnostic message with secrets redacted.
func (e *APIError) Error() string {
	if e == nil {
		return ""
	}
	var parts []string
	if e.Protocol != "" {
		parts = append(parts, string(e.Protocol))
	}
	if e.Kind != "" {
		parts = append(parts, string(e.Kind))
	}
	if e.StatusCode > 0 {
		parts = append(parts, fmt.Sprintf("http %d", e.StatusCode))
	}
	if e.Code != "" {
		parts = append(parts, fmt.Sprintf("code=%s", e.Code))
	}
	if e.RequestID != "" {
		parts = append(parts, fmt.Sprintf("request_id=%s", e.RequestID))
	}
	if e.RetryAfter > 0 {
		parts = append(parts, fmt.Sprintf("retry_after=%s", e.RetryAfter))
	}
	prefix := "llm error"
	if len(parts) > 0 {
		prefix = fmt.Sprintf("llm error (%s)", strings.Join(parts, ", "))
	}
	switch {
	case e.Message != "" && e.Err != nil:
		return fmt.Sprintf("%s: %s: %v", prefix, e.Message, e.Err)
	case e.Message != "":
		return fmt.Sprintf("%s: %s", prefix, e.Message)
	case e.Err != nil:
		return fmt.Sprintf("%s: %v", prefix, e.Err)
	default:
		return prefix
	}
}

// Unwrap returns the underlying error if present.
func (e *APIError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// IsRetryable reports whether this failure is typically transient.
func (e *APIError) IsRetryable() bool {
	if e == nil {
		return false
	}
	switch e.Kind {
	case ErrKindRateLimit, ErrKindServer, ErrKindNetwork:
		return true
	case ErrKindStream:
		return e.Transient
	default:
		return false
	}
}

// IsRetryableError reports whether err represents a transient upstream,
// transport, timeout, or mid-stream error that is safe to retry.
// Explicit cancellation, configuration errors, auth failures, bad requests,
// and invalid tool arguments are never retryable.
func IsRetryableError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.IsRetryable()
	}
	var cfgErr *ConfigError
	if errors.As(err, &cfgErr) {
		return false
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	if errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.ETIMEDOUT) {
		return true
	}
	if isTransientTransportMessage(err.Error()) {
		return true
	}
	return false
}

// classifyProviderEventError classifies provider/gateway error codes and types
// consistently across OpenAI, Anthropic, and OpenAI Responses protocols.
//
// Callers should pass specific error codes before broader wrapper types (e.g.
// errCode before errType) so explicit codes such as "invalid_api_key",
// "context_length_exceeded", "rate_limit_exceeded", or numeric HTTP statuses
// take precedence over generic wrappers like "api_error" or "invalid_request_error".
func classifyProviderEventError(codes ...string) ErrorKind {
	for _, raw := range codes {
		c := strings.ToLower(strings.TrimSpace(raw))
		if c == "" {
			continue
		}
		if k, ok := classifyNumericStatusCode(c); ok {
			return k
		}
		switch c {
		case "authentication_error", "invalid_api_key", "permission_error", "unauthorized", "forbidden":
			return ErrKindAuth
		case "rate_limit_exceeded", "rate_limit_error", "insufficient_quota", "too_many_requests":
			return ErrKindRateLimit
		case "invalid_request_error", "bad_request", "not_found_error", "request_too_large", "context_length_exceeded", "model_not_found", "invalid_model", "invalid_prompt", "unsupported_parameter", "invalid_value":
			return ErrKindBadRequest
		case "api_error", "server_error", "overloaded", "overloaded_error", "service_unavailable", "internal_error", "upstream_error", "bad_gateway", "engine_overloaded", "model_error", "model_overloaded", "temporarily_unavailable":
			return ErrKindServer
		case "timeout", "timeout_error", "request_timeout", "gateway_timeout", "upstream_timeout", "connection_error", "connection_lost":
			return ErrKindNetwork
		}
	}
	return ErrKindStream
}

// isTransientTransportMessage reports whether a raw transport or gateway error
// message indicates a transient connection drop, HTTP/2 reset, socket read/write
// failure, or upstream timeout that is safe to retry.
func isTransientTransportMessage(msg string) bool {
	lower := strings.ToLower(strings.TrimSpace(msg))
	if lower == "" {
		return false
	}
	for _, needle := range []string{
		"unexpected eof",
		"connection reset",
		"broken pipe",
		"forcibly closed",
		"connection aborted",
		"connection lost",
		"connection closed",
		"stream closed",
		"mid-reply",
		"http2: client connection",
		"http2: response body closed",
		"http2: server sent goaway",
		"wsarecv",
		"wsasend",
		"tls handshake timeout",
		"i/o timeout",
		"timed out",
		"context deadline exceeded",
		"use of closed network connection",
		"server closed idle connection",
		"bad gateway",
		"service unavailable",
		"temporarily unavailable",
		"gateway timeout",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

// RetryAfterOf extracts the provider-requested Retry-After delay if present.
func RetryAfterOf(err error) time.Duration {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.RetryAfter > 0 {
		return apiErr.RetryAfter
	}
	return 0
}

// ErrorKindOf extracts the ErrorKind from an error if available.
func ErrorKindOf(err error) ErrorKind {
	if err == nil {
		return ""
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Kind
	}
	var cfgErr *ConfigError
	if errors.As(err, &cfgErr) {
		return ErrKindConfig
	}
	return ""
}

var (
	reBearerToken = regexp.MustCompile(`(?i)(bearer\s+)([^\s"'\x60,;]+)`)
	reKeyPrefix   = regexp.MustCompile(`\b(?:sk-ant-[A-Za-z0-9_\-]{6,}|sk-[A-Za-z0-9_\-]{8,})\b`)
	reAPIKeyKV    = regexp.MustCompile(`(?i)((?:x-api-key|api[_-]?key|authorization)\s*[:=]\s*)([^\s"',;]+)`)
)

// RedactSecrets scrubs exact secret values and common credential token patterns
// from s so upstream error payloads or transport errors cannot leak API keys.
func RedactSecrets(s string, secrets ...string) string {
	if s == "" {
		return ""
	}
	out := s
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		out = strings.ReplaceAll(out, secret, RedactedValue)
	}
	out = reBearerToken.ReplaceAllString(out, "${1}"+RedactedValue)
	out = reAPIKeyKV.ReplaceAllString(out, "${1}"+RedactedValue)
	out = reKeyPrefix.ReplaceAllString(out, RedactedValue)
	return out
}
