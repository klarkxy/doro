package preset

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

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
		Secrets:        NewSecretScrubber("sk-mcp-secret-token"),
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
		Secrets:        NewSecretScrubber("sk-mcp-secret-token"),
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
	redactedMap := redactWireValue(map[string]any{"sk-mcp-secret-token": "val"}, NewSecretScrubber("sk-mcp-secret-token")).(map[string]any)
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
