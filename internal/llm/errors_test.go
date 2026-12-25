package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"syscall"
	"testing"
	"time"
)

type fakeTimeoutNetErr struct{}

func (fakeTimeoutNetErr) Error() string   { return "dial tcp: i/o timeout" }
func (fakeTimeoutNetErr) Timeout() bool   { return true }
func (fakeTimeoutNetErr) Temporary() bool { return true }

func TestAPIErrorIsRetryableAndIsRetryableError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "rate_limit", err: &APIError{Kind: ErrKindRateLimit, StatusCode: 429}, want: true},
		{name: "server_500", err: &APIError{Kind: ErrKindServer, StatusCode: 500}, want: true},
		{name: "network", err: &APIError{Kind: ErrKindNetwork, Message: "connection reset"}, want: true},
		{name: "stream_transient_eof", err: &APIError{Kind: ErrKindStream, Message: "unexpected EOF before [DONE]", Transient: true}, want: true},
		{name: "stream_protocol_non_transient", err: &APIError{Kind: ErrKindStream, Message: "invalid SSE JSON", Transient: false}, want: false},
		{name: "auth_401", err: &APIError{Kind: ErrKindAuth, StatusCode: 401}, want: false},
		{name: "bad_request_400", err: &APIError{Kind: ErrKindBadRequest, StatusCode: 400}, want: false},
		{name: "config", err: &APIError{Kind: ErrKindConfig}, want: false},
		{name: "invalid_tool_args", err: &APIError{Kind: ErrKindInvalidToolArgs}, want: false},
		{name: "canceled_api", err: &APIError{Kind: ErrKindCanceled}, want: false},
		{name: "config_error_struct", err: &ConfigError{Field: "api_key", Message: "missing"}, want: false},
		{name: "context_canceled", err: context.Canceled, want: false},
		{name: "wrapped_context_canceled", err: fmt.Errorf("read failed: %w", context.Canceled), want: false},
		{name: "unexpected_eof", err: io.ErrUnexpectedEOF, want: true},
		{name: "eof", err: io.EOF, want: true},
		{name: "deadline_exceeded", err: context.DeadlineExceeded, want: true},
		{name: "net_timeout", err: fakeTimeoutNetErr{}, want: true},
		{name: "econnreset", err: fmt.Errorf("read tcp: %w", syscall.ECONNRESET), want: true},
		{name: "epipe", err: fmt.Errorf("write tcp: %w", syscall.EPIPE), want: true},
		{name: "magpie_http2_force_closed", err: errors.New("Remote magpie: connection lost mid-reply (http2: client connection force closed via ClientConn.Close)"), want: true},
		{name: "magpie_http2_lost", err: errors.New("Remote magpie: connection lost mid-reply (http2: client connection lost)"), want: true},
		{name: "windows_wsarecv", err: errors.New("Remote magpie: connection lost mid-reply (read tcp 127.0.0.1:1234->127.0.0.1:443: wsarecv: A connection attempt failed)"), want: true},
		{name: "arbitrary_error", err: errors.New("invalid json schema"), want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := IsRetryableError(tc.err)
			if got != tc.want {
				t.Fatalf("IsRetryableError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}

	if got := RetryAfterOf(&APIError{Kind: ErrKindRateLimit, RetryAfter: 3 * time.Second}); got != 3*time.Second {
		t.Fatalf("RetryAfterOf = %s, want 3s", got)
	}
	if got := RetryAfterOf(errors.New("plain")); got != 0 {
		t.Fatalf("RetryAfterOf(plain) = %s, want 0", got)
	}
}

func TestHTTPClientTimeoutClassifiedAsRetryableNetworkNotCanceled(t *testing.T) {
	for _, proto := range []Protocol{ProtocolOpenAI, ProtocolAnthropic} {
		t.Run(string(proto), func(t *testing.T) {
			unblock := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-unblock:
				case <-r.Context().Done():
				}
			}))
			defer func() {
				close(unblock)
				srv.Close()
			}()

			hc := srv.Client()
			hc.Timeout = 40 * time.Millisecond

			client, err := NewClient(Config{
				Protocol: proto,
				BaseURL:  srv.URL,
				Model:    "test-model",
				APIKey:   NewSecret("sk-test-timeout-secret"),
			}, WithHTTPClient(hc))
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}

			_, err = client.Stream(context.Background(), Request{
				Messages: []Message{TextMessage(RoleUser, "slow")},
			}, nil)
			if err == nil {
				t.Fatalf("expected timeout error")
			}
			if ErrorKindOf(err) != ErrKindNetwork {
				t.Fatalf("ErrorKindOf(err) = %q, want %q (err=%v)", ErrorKindOf(err), ErrKindNetwork, err)
			}
			if !IsRetryableError(err) {
				t.Fatalf("expected HTTP client timeout to be retryable, got err=%v", err)
			}
		})
	}
}

func TestHTTPStatusClassificationRetryability(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		body      string
		wantKind  ErrorKind
		retryable bool
	}{
		{name: "408 timeout", status: http.StatusRequestTimeout, body: `{"error":{"message":"request timeout"}}`, wantKind: ErrKindNetwork, retryable: true},
		{name: "400 bad request", status: http.StatusBadRequest, body: `{"error":{"type":"invalid_request_error","message":"bad params"}}`, wantKind: ErrKindBadRequest, retryable: false},
		{name: "403 forbidden", status: http.StatusForbidden, body: `{"error":{"type":"permission_error","message":"denied"}}`, wantKind: ErrKindAuth, retryable: false},
		{name: "422 unprocessable", status: http.StatusUnprocessableEntity, body: `{"error":{"message":"unprocessable"}}`, wantKind: ErrKindBadRequest, retryable: false},
		{name: "502 bad gateway", status: http.StatusBadGateway, body: `bad gateway`, wantKind: ErrKindServer, retryable: true},
		{name: "503 unavailable", status: http.StatusServiceUnavailable, body: `unavailable`, wantKind: ErrKindServer, retryable: true},
		{name: "200 json auth error", status: http.StatusOK, body: `{"type":"error","error":{"type":"authentication_error","message":"bad key"}}`, wantKind: ErrKindAuth, retryable: false},
		{name: "200 json non-error completion", status: http.StatusOK, body: `{"id":"chatcmpl-1","object":"chat.completion","choices":[]}`, wantKind: ErrKindStream, retryable: false},
		{name: "200 json numeric 401 code", status: http.StatusOK, body: `{"error":{"code":401,"message":"unauthorized"}}`, wantKind: ErrKindAuth, retryable: false},
		{name: "200 json unknown type with known code", status: http.StatusOK, body: `{"error":{"type":"gateway_error","code":"invalid_api_key","message":"bad key"}}`, wantKind: ErrKindAuth, retryable: false},
		{name: "200 json context_length_exceeded", status: http.StatusOK, body: `{"error":{"code":"context_length_exceeded","message":"too long"}}`, wantKind: ErrKindBadRequest, retryable: false},
		{name: "200 json overloaded", status: http.StatusOK, body: `{"error":{"type":"overloaded_error","message":"busy"}}`, wantKind: ErrKindServer, retryable: true},
		{name: "200 json generic gateway connection lost", status: http.StatusOK, body: `{"error":{"type":"gateway_error","message":"Remote magpie: connection lost mid-reply (http2: client connection lost)"}}`, wantKind: ErrKindStream, retryable: true},
		{name: "200 json flat type error with top-level rate_limit_exceeded code", status: http.StatusOK, body: `{"type":"error","code":"rate_limit_exceeded","message":"slow down"}`, wantKind: ErrKindRateLimit, retryable: true},
		{name: "200 json flat top-level code with connection lost message", status: http.StatusOK, body: `{"code":"gateway_error","message":"Remote magpie: connection lost mid-reply"}`, wantKind: ErrKindStream, retryable: true},
		{name: "200 json string error with connection lost message", status: http.StatusOK, body: `{"error":"Remote magpie: connection lost mid-reply"}`, wantKind: ErrKindStream, retryable: true},
		{name: "200 json top-level gateway_error type with reason field", status: http.StatusOK, body: `{"type":"gateway_error","reason":"Remote magpie: connection lost mid-reply"}`, wantKind: ErrKindStream, retryable: true},
		{name: "200 json api_error wrapper with context_length_exceeded code stays bad_request", status: http.StatusOK, body: `{"error":{"type":"api_error","code":"context_length_exceeded","message":"too long"}}`, wantKind: ErrKindBadRequest, retryable: false},
		{name: "200 json bad request mentioning timeout stays non-retryable", status: http.StatusOK, body: `{"error":{"type":"invalid_request_error","message":"timeout parameter out of range"}}`, wantKind: ErrKindBadRequest, retryable: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handler := NewMockHandler(MockStep{
				StatusCode:  tc.status,
				ContentType: "application/json",
				Body:        tc.body,
			})
			client, _ := newAnthropicTestClient(t, handler, "sk-ant-status-test")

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
		})
	}
}

func TestClassifyStreamReadErrorAndRetryAfterOverflow(t *testing.T) {
	// net.Error timeout during body read -> ErrKindNetwork (retryable).
	err := classifyStreamReadError(context.Background(), ProtocolOpenAI, fakeTimeoutNetErr{}, "")
	if ErrorKindOf(err) != ErrKindNetwork || !IsRetryableError(err) {
		t.Fatalf("net timeout stream read = kind %q retryable=%v, want network/true", ErrorKindOf(err), IsRetryableError(err))
	}

	// os.ErrDeadlineExceeded during body read -> ErrKindNetwork (retryable).
	err = classifyStreamReadError(context.Background(), ProtocolAnthropic, os.ErrDeadlineExceeded, "")
	if ErrorKindOf(err) != ErrKindNetwork || !IsRetryableError(err) {
		t.Fatalf("os deadline stream read = kind %q retryable=%v, want network/true", ErrorKindOf(err), IsRetryableError(err))
	}

	// Oversized SSE frame -> deterministic ErrKindStream (non-retryable).
	err = classifyStreamReadError(context.Background(), ProtocolOpenAI, fmt.Errorf("%w of %d bytes", errSSEEventTooLarge, maxSSEEventBytes), "")
	if ErrorKindOf(err) != ErrKindStream || IsRetryableError(err) {
		t.Fatalf("oversized SSE frame = kind %q retryable=%v, want stream/false", ErrorKindOf(err), IsRetryableError(err))
	}

	// Socket drop during body read -> transient ErrKindStream (retryable).
	err = classifyStreamReadError(context.Background(), ProtocolOpenAI, syscall.ECONNRESET, "")
	if ErrorKindOf(err) != ErrKindStream || !IsRetryableError(err) {
		t.Fatalf("socket drop stream read = kind %q retryable=%v, want stream/true", ErrorKindOf(err), IsRetryableError(err))
	}

	// Huge Retry-After seconds must saturate instead of overflowing negative.
	if got := parseRetryAfter("9223372037"); got != time.Duration(math.MaxInt64) {
		t.Fatalf("parseRetryAfter(overflow) = %d, want MaxInt64", got)
	}
}
