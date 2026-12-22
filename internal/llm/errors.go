package llm

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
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
	Err        error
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
	default:
		return false
	}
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
