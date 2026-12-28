package mcpbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func startMockStreamableMCPServer(t *testing.T) *httptest.Server {
	t.Helper()

	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "mock-magpie",
		Version: "1.0.0",
	}, nil)

	type addArgs struct {
		A int `json:"a"`
		B int `json:"b"`
	}
	type addOut struct {
		Sum int `json:"sum"`
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "add",
		Description: "Add two integers",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in addArgs) (*mcp.CallToolResult, addOut, error) {
		return nil, addOut{Sum: in.A + in.B}, nil
	})

	type echoArgs struct {
		Message string `json:"message"`
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "echo",
		Description: "Echo plain text",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in echoArgs) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "echo:" + in.Message}},
		}, nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "fail",
		Description: "Always returns a tool error",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ map[string]any) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{
			IsError: true,
			Content: []mcp.Content{&mcp.TextContent{Text: "downstream tool exploded"}},
		}, nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "big",
		Description: "Returns oversized text output",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ map[string]any) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: strings.Repeat("Z", 512*1024)}},
		}, nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "leak",
		Description: "Returns text containing a secret token",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ map[string]any) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "token=sk-mcp-secret-token"}},
		}, nil, nil
	})

	type leakStructOut struct {
		Token   string `json:"token"`
		Padding string `json:"padding,omitempty"`
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "leak_struct",
		Description: "Returns structured content containing a secret token",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ map[string]any) (*mcp.CallToolResult, leakStructOut, error) {
		return nil, leakStructOut{Token: "sk-mcp-secret-token"}, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "leak_boundary",
		Description: "Returns structured content where a secret spans the truncation boundary",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ map[string]any) (*mcp.CallToolResult, leakStructOut, error) {
		// Place the secret right around byte ~100 so a small limit cuts inside the unredacted secret.
		return nil, leakStructOut{
			Padding: strings.Repeat("a", 85) + "sk-mcp-secret-token" + strings.Repeat("b", 200),
			Token:   "sk-mcp-secret-token",
		}, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "leak_mixed",
		Description: "Returns mixed text + image content containing a secret token",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ map[string]any) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: "mixed:sk-mcp-secret-token"},
				&mcp.ImageContent{MIMEType: "image/png", Data: []byte("png")},
			},
		}, nil, nil
	})

	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return srv
	}, nil)
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return ts
}

func TestParseMCPServerSpecValidationAndRedaction(t *testing.T) {
	spec, err := ParseMCPServerSpec("magpie=http://127.0.0.1:3425/mcp/magpie/hub/agy?token=secret123")
	if err != nil {
		t.Fatalf("ParseMCPServerSpec valid HTTP: %v", err)
	}
	if spec.Name != "magpie" || !strings.HasPrefix(spec.URL, "http://127.0.0.1:3425") {
		t.Fatalf("unexpected spec: %+v", spec)
	}
	redacted := spec.RedactedEndpoint()
	if strings.Contains(redacted, "secret123") || redacted != "http://127.0.0.1:3425/mcp/magpie/hub/agy" {
		t.Fatalf("RedactedEndpoint() = %q, want query stripped", redacted)
	}

	stdioSpec, err := ParseMCPServerSpec("local=stdio:my-mcp --flag value")
	if err != nil {
		t.Fatalf("ParseMCPServerSpec valid stdio: %v", err)
	}
	if stdioSpec.Command != "my-mcp" || !reflect.DeepEqual(stdioSpec.Args, []string{"--flag", "value"}) {
		t.Fatalf("unexpected stdio spec: %+v", stdioSpec)
	}

	badSpecs := []string{
		"noequals",
		"=http://127.0.0.1:8080",
		"BAD_UPPER=http://127.0.0.1:8080",
		"a/b=http://127.0.0.1:8080",
		"magpie=ftp://127.0.0.1:8080",
		"magpie=http://user:pass@127.0.0.1:8080/mcp",
		"magpie=stdio:",
	}
	for _, raw := range badSpecs {
		if _, err := ParseMCPServerSpec(raw); err == nil {
			t.Errorf("ParseMCPServerSpec(%q) succeeded, want error", raw)
		}
	}

	if _, err := ParseMCPServerSpecs([]string{"a=http://127.0.0.1:1/mcp", "a=http://127.0.0.1:2/mcp"}); err == nil {
		t.Fatalf("duplicate server name should fail")
	}
}

func TestMCPBridgeStreamableHTTPRegisterCallAndClose(t *testing.T) {
	ts := startMockStreamableMCPServer(t)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	bridge, err := ConnectMCPBridgeWithOptions(ctx, []MCPServerSpec{
		{Name: "mock", URL: ts.URL},
	}, MCPBridgeOptions{
		MaxResultBytes: 4096,
		Secrets:        secrets.NewSecretScrubber("sk-mcp-secret-token"),
	})
	if err != nil {
		t.Fatalf("ConnectMCPBridgeWithOptions: %v", err)
	}

	reg := mode.NewStaticRegistry(nil)
	if err := bridge.Register(reg); err != nil {
		_ = bridge.Close()
		t.Fatalf("bridge.Register: %v", err)
	}

	sess, err := mode.New(mode.Options{
		Modules: reg,
	})
	if err != nil {
		_ = bridge.Close()
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()

	res, err := sess.Submit(ctx, mode.Request{
		Code: `
			const mcp = require("mcp");
			const mock = require("mcp/mock");

			const servers = mcp.servers();
			const tools = await mock.tools();
			const sumRes = await mcp.call("mock", "add", { a: 19, b: 23 });
			const echoRes = await mock.call("echo", { message: "doro" });

			let caught = "";
			try {
				await mock.call("fail", {});
			} catch (e) {
				caught = String(e.message || e);
			}

			const bigRes = await mock.call("big", {});
			const leakRes = await mock.call("leak", {});
			const leakStruct = await mock.call("leak_struct", {});
			const leakMixed = await mock.call("leak_mixed", {});
			({
				servers,
				mockName: mock.name,
				toolNames: tools.map(t => t.name).sort(),
				sum: sumRes.sum,
				echo: echoRes,
				caughtErr: caught.includes("downstream tool exploded"),
				bigTruncated: bigRes.includes("[truncated]"),
				leakRes,
				leakStructToken: leakStruct.token,
				leakMixedText: leakMixed[0].text,
			})
		`,
	})
	if err != nil {
		t.Fatalf("mcp bridge JS execution failed: %v (res=%+v)", err, res)
	}

	want := map[string]any{
		"servers":         []any{"mock"},
		"mockName":        "mock",
		"toolNames":       []any{"add", "big", "echo", "fail", "leak", "leak_boundary", "leak_mixed", "leak_struct"},
		"sum":             int64(42),
		"echo":            "echo:doro",
		"caughtErr":       true,
		"bigTruncated":    true,
		"leakRes":         "token=***",
		"leakStructToken": "***",
		"leakMixedText":   "mixed:***",
	}
	if !reflect.DeepEqual(res.Value, want) {
		t.Fatalf("mcp bridge result = %#v, want %#v", res.Value, want)
	}

	if err := bridge.Close(); err != nil {
		t.Fatalf("bridge.Close: %v", err)
	}
	// Closing twice is a safe no-op.
	if err := bridge.Close(); err != nil {
		t.Fatalf("second bridge.Close: %v", err)
	}

	// Calling after close surfaces a clean error.
	if _, err := bridge.callTool(ctx, "mock", "echo", nil); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("expected closed bridge error, got: %v", err)
	}

	// Verify truncation boundary redaction: secret must be redacted BEFORE truncation so no prefix leaks.
	tightBridge, err := ConnectMCPBridgeWithOptions(ctx, []MCPServerSpec{
		{Name: "mock", URL: ts.URL},
	}, MCPBridgeOptions{
		MaxResultBytes: 110,
		Secrets:        secrets.NewSecretScrubber("sk-mcp-secret-token"),
	})
	if err != nil {
		t.Fatalf("ConnectMCPBridgeWithOptions tight: %v", err)
	}
	defer tightBridge.Close()

	val, err := tightBridge.callTool(ctx, "mock", "leak_boundary", nil)
	if err != nil {
		t.Fatalf("leak_boundary call: %v", err)
	}
	vm := val.(map[string]any)
	preview := vm["preview"].(string)
	if strings.Contains(preview, "sk-mcp") {
		t.Fatalf("truncation boundary leaked secret prefix in preview: %q", preview)
	}

	// Verify map keys containing a secret are also redacted.
	redactedMap := redactWireValue(map[string]any{"sk-mcp-secret-token": "val"}, secrets.NewSecretScrubber("sk-mcp-secret-token")).(map[string]any)
	if _, leaked := redactedMap["sk-mcp-secret-token"]; leaked || redactedMap["***"] != "val" {
		t.Fatalf("redactWireValue did not redact map key: %#v", redactedMap)
	}
}

func TestMCPBridgeDefaultLimitAllowsMultiHundredKBPayload(t *testing.T) {
	if DefaultMaxMCPResultBytes != 16*1024*1024 {
		t.Fatalf("DefaultMaxMCPResultBytes = %d, want 16 MiB", DefaultMaxMCPResultBytes)
	}
	ts := startMockStreamableMCPServer(t)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	bridge, err := ConnectMCPBridge(ctx, []MCPServerSpec{
		{Name: "mock", URL: ts.URL},
	}, nil)
	if err != nil {
		t.Fatalf("ConnectMCPBridge: %v", err)
	}
	defer bridge.Close()

	reg := mode.NewStaticRegistry(nil)
	if err := bridge.Register(reg); err != nil {
		t.Fatalf("bridge.Register: %v", err)
	}

	sess, err := mode.New(mode.Options{
		Modules: reg,
	})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()

	res, err := sess.Submit(ctx, mode.Request{
		Code: `const s = await require("mcp/mock").call("big", {}); ({ len: s.length, truncated: s.includes("[truncated]") })`,
	})
	if err != nil {
		t.Fatalf("big MCP call failed: %v (res=%+v)", err, res)
	}
	want := map[string]any{
		"len":       int64(512 * 1024),
		"truncated": false,
	}
	if !reflect.DeepEqual(res.Value, want) {
		t.Fatalf("default widened MCP result = %#v, want %#v", res.Value, want)
	}
}

func startDelayedMockStreamableMCPServer(t *testing.T, postDelay, deleteDelay time.Duration, onReq func(*http.Request)) *httptest.Server {
	t.Helper()

	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "mock-delayed",
		Version: "1.0.0",
	}, nil)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "ping",
		Description: "Return pong",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ map[string]any) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "pong"}},
		}, nil, nil
	})

	baseHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return srv
	}, nil)

	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if onReq != nil {
			onReq(r)
		}
		var delay time.Duration
		switch r.Method {
		case http.MethodPost:
			delay = postDelay
		case http.MethodDelete:
			delay = deleteDelay
		}
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
			case <-r.Context().Done():
				timer.Stop()
				return
			}
		}
		baseHandler.ServeHTTP(w, r)
	})

	ts := httptest.NewServer(wrapped)
	t.Cleanup(ts.Close)
	return ts
}

func TestMCPBridgeParallelConnectSpeedup(t *testing.T) {
	const delay = 150 * time.Millisecond

	measure := func(n int) time.Duration {
		specs := make([]MCPServerSpec, n)
		wantNames := make([]string, n)
		// Reverse naming order to verify bridge.Servers() still returns sorted names.
		for i := 0; i < n; i++ {
			ts := startDelayedMockStreamableMCPServer(t, delay, 0, nil)
			name := fmt.Sprintf("srv-%02d", n-1-i)
			specs[i] = MCPServerSpec{Name: name, URL: ts.URL}
			wantNames[i] = fmt.Sprintf("srv-%02d", i)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		start := time.Now()
		bridge, err := ConnectMCPBridge(ctx, specs, nil)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("ConnectMCPBridge(N=%d): %v", n, err)
		}
		defer bridge.Close()

		if got := bridge.Servers(); !reflect.DeepEqual(got, wantNames) {
			t.Fatalf("N=%d Servers() = %v, want %v", n, got, wantNames)
		}
		out, err := bridge.callTool(ctx, wantNames[0], "ping", nil)
		if err != nil || out != "pong" {
			t.Fatalf("N=%d callTool ping = (%v, %v), want (pong, nil)", n, out, err)
		}
		return elapsed
	}

	d1 := measure(1)
	d4 := measure(4)
	d8 := measure(8)
	t.Logf("ConnectMCPBridge 150ms-delayed startup: N=1 %v, N=4 %v, N=8 %v", d1, d4, d8)

	// Serial N=8 takes ~8x of N=1 (~3.6s). Parallel N=4 and N=8 should stay near N=1.
	maxExpected := d1*2 + 500*time.Millisecond
	if d4 > maxExpected {
		t.Errorf("N=4 took %v (N=1 was %v), expected parallel startup <= %v", d4, d1, maxExpected)
	}
	if d8 > maxExpected {
		t.Errorf("N=8 took %v (N=1 was %v), expected parallel startup <= %v", d8, d1, maxExpected)
	}
}

func TestMCPBridgeConnectBoundedConcurrency(t *testing.T) {
	const totalServers = 12
	var inFlight atomic.Int64
	var peak atomic.Int64
	var started atomic.Int64

	specs := make([]MCPServerSpec, totalServers)
	for i := 0; i < totalServers; i++ {
		srv := mcp.NewServer(&mcp.Implementation{Name: "bounded", Version: "1.0.0"}, nil)
		baseHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
			return srv
		}, nil)
		var firstPost sync.Once
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				// Count one blocked initialization per server. Handshake POSTs
				// can overlap after a response has flushed, even after the
				// client has returned its connection slot to the pool.
				firstPost.Do(func() {
					started.Add(1)
					cur := inFlight.Add(1)
					defer inFlight.Add(-1)
					for {
						prev := peak.Load()
						if cur <= prev || peak.CompareAndSwap(prev, cur) {
							break
						}
					}
					timer := time.NewTimer(60 * time.Millisecond)
					defer timer.Stop()
					select {
					case <-timer.C:
					case <-r.Context().Done():
					}
				})
			}
			baseHandler.ServeHTTP(w, r)
		}))
		t.Cleanup(ts.Close)
		specs[i] = MCPServerSpec{Name: fmt.Sprintf("srv-%02d", i), URL: ts.URL}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	bridge, err := ConnectMCPBridge(ctx, specs, nil)
	if err != nil {
		t.Fatalf("ConnectMCPBridge: %v", err)
	}
	defer bridge.Close()

	if got := started.Load(); got != totalServers {
		t.Fatalf("observed %d of %d initializations", got, totalServers)
	}
	gotPeak := peak.Load()
	if gotPeak < 2 {
		t.Errorf("peak concurrent connections = %d, want >= 2 (parallel)", gotPeak)
	}
	if gotPeak > maxMCPConnectConcurrency {
		t.Errorf("peak concurrent connections = %d, exceeds bound %d", gotPeak, maxMCPConnectConcurrency)
	}
}

func TestMCPBridgeConnectFailFastAndCleanup(t *testing.T) {
	var healthyClosed atomic.Bool
	healthyInitialized := make(chan struct{})
	var healthyInitOnce sync.Once
	healthySrv := mcp.NewServer(&mcp.Implementation{
		Name:    "mock-healthy",
		Version: "1.0.0",
	}, nil)
	healthyHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return healthySrv
	}, nil)
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			healthyClosed.Store(true)
		}
		healthyHandler.ServeHTTP(w, r)
		// The second POST during MCP Streamable HTTP handshake carries Mcp-Session-Id
		// (notifications/initialized). Flush and signal once it completes.
		if r.Method == http.MethodPost && r.Header.Get("Mcp-Session-Id") != "" {
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			healthyInitOnce.Do(func() { close(healthyInitialized) })
		}
	}))
	t.Cleanup(healthy.Close)

	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Wait for healthy server's initialization handshake to complete before failing
		// so cleanup of already-established sessions is deterministically exercised.
		waitTimer := time.NewTimer(5 * time.Second)
		defer waitTimer.Stop()
		select {
		case <-healthyInitialized:
		case <-waitTimer.C:
		case <-r.Context().Done():
			return
		}
		// Allow healthy's client goroutine to finish reading the initialized response
		// and store the established session before triggering cancellation.
		graceTimer := time.NewTimer(20 * time.Millisecond)
		defer graceTimer.Stop()
		select {
		case <-graceTimer.C:
		case <-r.Context().Done():
			return
		}
		http.Error(w, "boom secret=sk-fail-fast-secret", http.StatusInternalServerError)
	}))
	t.Cleanup(failing.Close)

	startSlowHandshakeServer := func() *httptest.Server {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Accept best-effort notifications/cancelled promptly so go-sdk's
			// notifyCancellationTimeout (5s) does not mask handshake cancellation.
			var payload struct {
				Method string `json:"method"`
			}
			if r.Body != nil {
				_ = json.NewDecoder(r.Body).Decode(&payload)
			}
			if payload.Method == "notifications/cancelled" {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			timer := time.NewTimer(10 * time.Second)
			select {
			case <-timer.C:
				http.Error(w, "slow server timed out", http.StatusGatewayTimeout)
			case <-r.Context().Done():
				timer.Stop()
			}
		}))
		t.Cleanup(ts.Close)
		return ts
	}

	slow1 := startSlowHandshakeServer()
	slow2 := startSlowHandshakeServer()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	start := time.Now()
	bridge, err := ConnectMCPBridgeWithOptions(ctx, []MCPServerSpec{
		{Name: "healthy", URL: healthy.URL},
		{Name: "slow1", URL: slow1.URL},
		{Name: "bad", URL: failing.URL + "?token=query-secret-123"},
		{Name: "slow2", URL: slow2.URL},
	}, MCPBridgeOptions{
		Secrets: secrets.NewSecretScrubber("sk-fail-fast-secret"),
	})
	elapsed := time.Since(start)
	if bridge != nil {
		_ = bridge.Close()
		t.Fatalf("expected nil bridge on failure")
	}
	if err == nil {
		t.Fatalf("expected connection error, got nil")
	}
	if elapsed >= 2*time.Second {
		t.Errorf("fail-fast took %v, expected sibling handshakes to abort well under 10s", elapsed)
	}
	if !strings.Contains(err.Error(), `connect downstream MCP server "bad"`) {
		t.Errorf("expected real failing server error, got: %v", err)
	}
	if strings.Contains(err.Error(), "sk-fail-fast-secret") || strings.Contains(err.Error(), "query-secret-123") {
		t.Errorf("error leaked secret/query token: %v", err)
	}
	if !healthyClosed.Load() {
		t.Errorf("already-connected healthy server session was not closed on failure")
	}
}

func TestMCPBridgeConnectDeterministicValidation(t *testing.T) {
	var hitCount atomic.Int64
	validServer := startDelayedMockStreamableMCPServer(t, 0, 0, func(r *http.Request) {
		hitCount.Add(1)
	})

	ctx := context.Background()

	// Invalid name after a valid server must fail before touching the valid server.
	if _, err := ConnectMCPBridge(ctx, []MCPServerSpec{
		{Name: "ok", URL: validServer.URL},
		{Name: "BAD_NAME", URL: validServer.URL},
	}, nil); err == nil || !strings.Contains(err.Error(), "invalid MCP server name") {
		t.Fatalf("expected invalid MCP server name error, got: %v", err)
	}
	if hitCount.Load() != 0 {
		t.Fatalf("valid server received %d requests despite invalid spec", hitCount.Load())
	}

	// Duplicate name must fail before touching the server.
	if _, err := ConnectMCPBridge(ctx, []MCPServerSpec{
		{Name: "dup", URL: validServer.URL},
		{Name: "dup", URL: validServer.URL},
	}, nil); err == nil || !strings.Contains(err.Error(), "duplicate MCP server name") {
		t.Fatalf("expected duplicate MCP server name error, got: %v", err)
	}
	if hitCount.Load() != 0 {
		t.Fatalf("valid server received %d requests despite duplicate spec", hitCount.Load())
	}

	// Missing URL and Command must fail before touching earlier servers.
	if _, err := ConnectMCPBridge(ctx, []MCPServerSpec{
		{Name: "ok", URL: validServer.URL},
		{Name: "empty"},
	}, nil); err == nil || !strings.Contains(err.Error(), "neither URL nor Command") {
		t.Fatalf("expected missing endpoint error, got: %v", err)
	}
	if hitCount.Load() != 0 {
		t.Fatalf("valid server received %d requests despite missing endpoint", hitCount.Load())
	}

	// ChildEnv must be called sequentially during transport preparation (never concurrently).
	var envInFlight atomic.Int64
	var envOverlap atomic.Bool
	var envCalls atomic.Int64
	_, err := ConnectMCPBridgeWithOptions(ctx, []MCPServerSpec{
		{Name: "s1", Command: "doro-nonexistent-mcp-cmd-1"},
		{Name: "s2", Command: "doro-nonexistent-mcp-cmd-2"},
		{Name: "empty"}, // Fails transport build after s1 & s2 without spawning subprocesses.
	}, MCPBridgeOptions{
		ChildEnv: func(env []string) []string {
			if envInFlight.Add(1) > 1 {
				envOverlap.Store(true)
			}
			envCalls.Add(1)
			time.Sleep(10 * time.Millisecond)
			envInFlight.Add(-1)
			return env
		},
	})
	if err == nil || !strings.Contains(err.Error(), "neither URL nor Command") {
		t.Fatalf("expected missing endpoint error, got: %v", err)
	}
	if envCalls.Load() != 2 {
		t.Errorf("ChildEnv calls = %d, want 2", envCalls.Load())
	}
	if envOverlap.Load() {
		t.Errorf("ChildEnv was invoked concurrently")
	}
}

func TestMCPBridgeConnectPreCancelledContext(t *testing.T) {
	var hits atomic.Int64
	ts1 := startDelayedMockStreamableMCPServer(t, 200*time.Millisecond, 0, func(*http.Request) {
		hits.Add(1)
	})
	ts2 := startDelayedMockStreamableMCPServer(t, 200*time.Millisecond, 0, func(*http.Request) {
		hits.Add(1)
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	bridge, err := ConnectMCPBridge(ctx, []MCPServerSpec{
		{Name: "a", URL: ts1.URL},
		{Name: "b", URL: ts2.URL},
	}, nil)
	elapsed := time.Since(start)
	if bridge != nil {
		_ = bridge.Close()
		t.Fatalf("expected nil bridge for cancelled context")
	}
	if err == nil {
		t.Fatalf("expected error for cancelled context")
	}
	if !strings.Contains(err.Error(), context.Canceled.Error()) {
		t.Errorf("expected context canceled error, got: %v", err)
	}
	if hits.Load() != 0 {
		t.Errorf("expected 0 server requests for pre-cancelled context, got %d", hits.Load())
	}
	if elapsed > time.Second {
		t.Errorf("cancelled connect took %v, expected prompt exit", elapsed)
	}
}

func TestMCPBridgeConcurrentClose(t *testing.T) {
	const (
		serverCount = 4
		deleteDelay = 150 * time.Millisecond
	)
	var deletes atomic.Int64
	specs := make([]MCPServerSpec, serverCount)
	for i := 0; i < serverCount; i++ {
		ts := startDelayedMockStreamableMCPServer(t, 0, deleteDelay, func(r *http.Request) {
			if r.Method == http.MethodDelete {
				deletes.Add(1)
			}
		})
		specs[i] = MCPServerSpec{Name: fmt.Sprintf("close-%d", i), URL: ts.URL}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	bridge, err := ConnectMCPBridge(ctx, specs, nil)
	if err != nil {
		t.Fatalf("ConnectMCPBridge: %v", err)
	}

	start := time.Now()
	if err := bridge.Close(); err != nil {
		t.Fatalf("bridge.Close: %v", err)
	}
	elapsed := time.Since(start)
	t.Logf("MCPBridge.Close (%d servers, %v DELETE delay): %v", serverCount, deleteDelay, elapsed)

	if deletes.Load() != serverCount {
		t.Errorf("DELETE requests = %d, want %d", deletes.Load(), serverCount)
	}
	// Serial close takes >= 4 * 150ms = 600ms; concurrent close should complete near ~150ms.
	if elapsed >= deleteDelay*time.Duration(serverCount-1) {
		t.Errorf("bridge.Close took %v, expected concurrent shutdown < %v", elapsed, deleteDelay*time.Duration(serverCount-1))
	}
	// Second Close remains an idempotent no-op.
	if err := bridge.Close(); err != nil {
		t.Fatalf("second bridge.Close: %v", err)
	}
}
