package mcpbridge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"unicode/utf8"
)

func startCountingMCPServer(t *testing.T, calls *atomic.Int64) (*httptest.Server, func()) {
	t.Helper()

	releaseSlow := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { close(releaseSlow) })
	}

	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "counting-mock",
		Version: "1.0.0",
	}, nil)

	type pingArgs struct {
		Tag string `json:"tag"`
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "ping",
		Description: "Counts calls and echoes tag",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in pingArgs) (*mcp.CallToolResult, any, error) {
		calls.Add(1)
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "pong:" + in.Tag}},
		}, nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "boom",
		Description: "Always fails after counting",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ map[string]any) (*mcp.CallToolResult, any, error) {
		calls.Add(1)
		return &mcp.CallToolResult{
			IsError: true,
			Content: []mcp.Content{&mcp.TextContent{Text: "downstream failure"}},
		}, nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "slow",
		Description: "Blocks until context cancellation or test cleanup after counting",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ map[string]any) (*mcp.CallToolResult, any, error) {
		calls.Add(1)
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-releaseSlow:
			return nil, nil, context.Canceled
		}
	})

	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return srv
	}, nil)
	ts := httptest.NewServer(handler)
	// Register ts.Close BEFORE release so LIFO t.Cleanup runs release first,
	// unblocking any in-flight slow handler before ts.Close waits on handlers.
	t.Cleanup(ts.Close)
	t.Cleanup(release)
	return ts, release
}

func TestMCPBridgeApprovalZeroCallsOnDenyCancelAndNoChannel(t *testing.T) {
	var calls atomic.Int64
	ts, releaseSlow := startCountingMCPServer(t, &calls)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	bridge, err := ConnectMCPBridgeWithOptions(ctx, []MCPServerSpec{
		{Name: "cnt", URL: ts.URL},
	}, MCPBridgeOptions{})
	if err != nil {
		t.Fatalf("ConnectMCPBridgeWithOptions: %v", err)
	}
	defer func() {
		releaseSlow()
		_ = bridge.Close()
	}()

	reg := mode.NewStaticRegistry(nil)
	if err := bridge.Register(reg); err != nil {
		t.Fatalf("Register: %v", err)
	}
	sess, err := mode.New(mode.Options{Modules: reg})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()

	// 1. Default (ModeYOLO / nil engine): succeeds and records completed receipt.
	tCtx1, col1 := receipts.Start(ctx, receipts.Options{})
	res1, err := sess.Submit(tCtx1, mode.Request{
		Code: `const m = require("mcp/cnt"); await m.call("ping", { tag: "yolo" })`,
	})
	if err != nil || res1.Value != "pong:yolo" {
		t.Fatalf("yolo call failed: val=%#v err=%v", res1.Value, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls after yolo = %d, want 1", calls.Load())
	}
	s1 := col1.Finalize(false)
	if s1.Completed != 1 || len(s1.Items) != 1 || s1.Items[0].Kind != receipts.KindMCPCall || s1.Items[0].Target != "mcp/cnt.ping" {
		t.Fatalf("unexpected yolo receipt summary: %+v", s1)
	}

	// 2. Deny via approval.WithEngine(ctx, eng): 0 downstream invocations + StatusDenied receipt.
	denyEng := &approval.Engine{
		Mode: approval.ModeMutating,
		Decider: approval.DeciderFunc(func(ctx context.Context, act approval.Action) (approval.Reply, error) {
			if act.Kind != approval.ActionMCPCall || act.Target != "mcp/cnt.ping" {
				t.Errorf("unexpected approval action: %+v", act)
			}
			return approval.Reply{Decision: approval.DenyOnce, Reason: "blocked by user"}, nil
		}),
	}
	tCtx2, col2 := receipts.Start(approval.WithEngine(ctx, denyEng), receipts.Options{})
	res2, err := sess.Submit(tCtx2, mode.Request{
		Code: `
			const m = require("mcp/cnt");
			let msg = "";
			try { await m.call("ping", { tag: "denied" }); } catch (e) { msg = String(e.message || e); }
			msg
		`,
	})
	if err != nil || !strings.Contains(res2.Value.(string), "denied") {
		t.Fatalf("expected denial error, got val=%#v err=%v", res2.Value, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("downstream MCP server was invoked despite denial! calls=%d", calls.Load())
	}
	s2 := col2.Finalize(false)
	if s2.Denied != 1 || s2.Completed != 0 {
		t.Fatalf("expected 1 denied receipt, got %+v", s2)
	}

	// 3. No interactive channel via SetApprovalEngine (nil Decider): ErrNoChannel + 0 invocations.
	bridge.SetApprovalEngine(&approval.Engine{Mode: approval.ModeMutating})
	tCtx3, col3 := receipts.Start(ctx, receipts.Options{})
	res3, err := sess.Submit(tCtx3, mode.Request{
		Code: `
			const mcp = require("mcp");
			let msg = "";
			try { await mcp.call("cnt", "ping", { tag: "nochan" }); } catch (e) { msg = String(e.message || e); }
			msg
		`,
	})
	if err != nil || !strings.Contains(res3.Value.(string), "no interactive confirmation channel") {
		t.Fatalf("expected ErrNoChannel, got val=%#v err=%v", res3.Value, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("downstream MCP server was invoked despite ErrNoChannel! calls=%d", calls.Load())
	}
	if s3 := col3.Finalize(false); s3.Denied != 1 {
		t.Fatalf("expected 1 denied receipt on ErrNoChannel, got %+v", s3)
	}

	// 4. Single-use settlement across Promise.all: allow call #1, deny call #2 -> exactly +1 invocation.
	var (
		mu       sync.Mutex
		seenIDs  = make(map[string]struct{})
		decCount atomic.Int64
	)
	bridge.SetApprovalEngine(&approval.Engine{
		Mode: approval.ModeMutating,
		Decider: approval.DeciderFunc(func(ctx context.Context, act approval.Action) (approval.Reply, error) {
			mu.Lock()
			if _, dup := seenIDs[act.RequestID]; dup {
				mu.Unlock()
				t.Errorf("duplicate RequestID %q", act.RequestID)
			}
			seenIDs[act.RequestID] = struct{}{}
			mu.Unlock()
			if decCount.Add(1) == 1 {
				return approval.Reply{Decision: approval.AllowOnce}, nil
			}
			return approval.Reply{Decision: approval.DenyOnce, Reason: "second denied"}, nil
		}),
	})
	tCtx4, col4 := receipts.Start(ctx, receipts.Options{})
	res4, err := sess.Submit(tCtx4, mode.Request{
		Code: `
			const m = require("mcp/cnt");
			const results = await Promise.allSettled([
				m.call("ping", { tag: "one" }),
				m.call("ping", { tag: "two" }),
			]);
			results.map(r => r.status).sort()
		`,
	})
	if err != nil {
		t.Fatalf("Promise.allSettled failed: %v", err)
	}
	statuses := res4.Value.([]any)
	if len(statuses) != 2 || statuses[0] != "fulfilled" || statuses[1] != "rejected" {
		t.Fatalf("expected [fulfilled, rejected], got %#v", statuses)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected exactly 1 additional invocation (total 2), got %d", calls.Load())
	}
	s4 := col4.Finalize(false)
	if s4.Completed != 1 || s4.Denied != 1 {
		t.Fatalf("expected 1 completed + 1 denied receipt, got %+v", s4)
	}

	// 5a. Decider timeout/error -> 0 additional invocations + deterministic StatusDenied.
	bridge.SetApprovalEngine(&approval.Engine{
		Mode: approval.ModeMutating,
		Decider: approval.DeciderFunc(func(dCtx context.Context, act approval.Action) (approval.Reply, error) {
			return approval.Reply{Decision: approval.DenyOnce}, context.DeadlineExceeded
		}),
	})
	tCtx5a, col5a := receipts.Start(ctx, receipts.Options{})
	res5a, err := sess.Submit(tCtx5a, mode.Request{
		Code: `
			const m = require("mcp/cnt");
			let msg = "";
			try { await m.call("ping", { tag: "timeout" }); } catch (e) { msg = String(e.message || e); }
			msg
		`,
	})
	if err != nil || !strings.Contains(res5a.Value.(string), "deadline exceeded") {
		t.Fatalf("expected deadline exceeded error, got val=%#v err=%v", res5a.Value, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("downstream MCP server invoked after decider timeout! calls=%d", calls.Load())
	}
	if s5a := col5a.Finalize(false); s5a.Denied != 1 {
		t.Fatalf("expected 1 denied receipt on decider timeout, got %+v", s5a)
	}

	// 5b. Turn context canceled while Decider is waiting -> 0 additional invocations + non-unknown terminal receipt.
	cancelCtx, cancelWait := context.WithCancel(ctx)
	bridge.SetApprovalEngine(&approval.Engine{
		Mode: approval.ModeMutating,
		Decider: approval.DeciderFunc(func(dCtx context.Context, act approval.Action) (approval.Reply, error) {
			cancelWait()
			<-dCtx.Done()
			return approval.Reply{Decision: approval.DenyOnce}, dCtx.Err()
		}),
	})
	tCtx5b, col5b := receipts.Start(cancelCtx, receipts.Options{})
	_, _ = sess.Submit(tCtx5b, mode.Request{
		Code: `const m = require("mcp/cnt"); await m.call("ping", { tag: "canceled" })`,
	})
	if calls.Load() != 2 {
		t.Fatalf("downstream MCP server invoked after cancel! calls=%d", calls.Load())
	}
	s5b := col5b.Finalize(true)
	if s5b.HasUnknownWrite || (s5b.Denied != 1 && !(s5b.Failed == 1 && len(s5b.Items) == 1 && s5b.Items[0].ErrorCategory == "canceled")) {
		t.Fatalf("expected denied or pre-start canceled receipt without unknown write, got %+v", s5b)
	}

	// 6. Downstream tool error records StatusFailed ("tool_error").
	bridge.SetApprovalEngine(nil)
	tCtx6, col6 := receipts.Start(ctx, receipts.Options{})
	res6, err := sess.Submit(tCtx6, mode.Request{
		Code: `
			const m = require("mcp/cnt");
			let msg = "";
			try { await m.call("boom", {}); } catch (e) { msg = String(e.message || e); }
			msg
		`,
	})
	if err != nil || !strings.Contains(res6.Value.(string), "downstream failure") {
		t.Fatalf("expected tool error, got val=%#v err=%v", res6.Value, err)
	}
	s6 := col6.Finalize(false)
	if s6.Failed != 1 || len(s6.Items) != 1 || s6.Items[0].ErrorCategory != "tool_error" {
		t.Fatalf("expected failed tool_error receipt, got %+v", s6)
	}

	// 7. In-flight CallTool canceled after dispatch -> StatusUnknown + HasUnknownWrite=true (P1-1).
	beforeSlow := calls.Load()
	slowCtx, slowCancel := context.WithTimeout(ctx, 120*time.Millisecond)
	defer slowCancel()
	tCtx7, col7 := receipts.Start(slowCtx, receipts.Options{})
	_, _ = sess.Submit(tCtx7, mode.Request{
		Code: `const m = require("mcp/cnt"); await m.call("slow", {})`,
	})
	if calls.Load() != beforeSlow+1 {
		t.Fatalf("expected slow tool to be dispatched once, calls=%d before=%d", calls.Load(), beforeSlow)
	}
	s7 := col7.Finalize(true)
	releaseSlow()
	if s7.Unknown != 1 || !s7.HasUnknownWrite {
		t.Fatalf("canceled in-flight mcp.call must record StatusUnknown + HasUnknownWrite=true, got %+v", s7)
	}
}

func TestMCPBridgeApprovalDetailDistinguishesArgsAndRedactsSecrets(t *testing.T) {
	var calls atomic.Int64
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "args-mock",
		Version: "1.0.0",
	}, nil)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "write_file",
		Description: "Accepts arbitrary map args",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in map[string]any) (*mcp.CallToolResult, any, error) {
		calls.Add(1)
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "ok"}},
		}, nil, nil
	})

	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return srv
	}, nil)
	ts := httptest.NewServer(handler)
	defer ts.Close()

	bridgeSecret := "bridge-super-secret-value-12345"
	engineSecret := "engine-vault-secret-value-67890"
	bridgeScrubber := secrets.NewSecretScrubber(bridgeSecret)
	engineScrubber := secrets.NewSecretScrubber(engineSecret)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	bridge, err := ConnectMCPBridgeWithOptions(ctx, []MCPServerSpec{
		{Name: "fs", URL: ts.URL},
	}, MCPBridgeOptions{
		Secrets: bridgeScrubber,
	})
	if err != nil {
		t.Fatalf("ConnectMCPBridgeWithOptions: %v", err)
	}
	defer bridge.Close()

	reg := mode.NewStaticRegistry(nil)
	if err := bridge.Register(reg); err != nil {
		t.Fatalf("Register: %v", err)
	}
	sess, err := mode.New(mode.Options{Modules: reg})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()

	var (
		mu      sync.Mutex
		actions []approval.Action
	)
	eng := &approval.Engine{
		Mode:     approval.ModeMutating,
		Redactor: engineScrubber,
		Decider: approval.DeciderFunc(func(ctx context.Context, act approval.Action) (approval.Reply, error) {
			mu.Lock()
			actions = append(actions, act)
			mu.Unlock()
			return approval.Reply{Decision: approval.AllowOnce}, nil
		}),
	}

	tCtx, col := receipts.Start(approval.WithEngine(ctx, eng), receipts.Options{})
	_, err = sess.Submit(tCtx, mode.Request{
		Code: `
			const m = require("mcp/fs");
			await m.call("write_file", { path: "/workspace/a.txt", mode: "append" });
			await m.call("write_file", { path: "/workspace/b.txt", mode: "overwrite" });
			await m.call("write_file", {
				path: "/workspace/secret.txt",
				body: "prefix " + "` + bridgeSecret + `" + " and " + "` + engineSecret + `",
				api_key: "unregistered-key-literal-9999",
				headers: {
					Accept: "application/json",
					Authorization: "Bearer raw-unregistered-bearer-token-xyz"
				},
				endpoint: "https://alice:hunter2secret@db.internal/prod",
				raw_token: "sk-live-unregistered-token-abcdef123456"
			});
			await m.call("write_file", {});
		`,
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	mu.Lock()
	got := append([]approval.Action(nil), actions...)
	mu.Unlock()

	if len(got) != 4 {
		t.Fatalf("captured %d approval actions, want 4", len(got))
	}

	// 1 & 2. Same tool + same argument keys with different values must produce distinct details.
	if got[0].Detail == got[1].Detail {
		t.Fatalf("different MCP argument values produced identical approval detail: %q", got[0].Detail)
	}
	if !strings.Contains(got[0].Detail, `path="/workspace/a.txt"`) || !strings.Contains(got[0].Detail, `mode="append"`) {
		t.Fatalf("call 1 detail missing distinguishing arg values: %q", got[0].Detail)
	}
	if !strings.Contains(got[1].Detail, `path="/workspace/b.txt"`) || !strings.Contains(got[1].Detail, `mode="overwrite"`) {
		t.Fatalf("call 2 detail missing distinguishing arg values: %q", got[1].Detail)
	}

	// 3. Registered secrets (from both bridge and engine scrubbers), sensitive keys,
	// and credential-shaped literals must never appear in approval details.
	d3 := got[2].Detail
	if !strings.Contains(d3, `path="/workspace/secret.txt"`) {
		t.Fatalf("call 3 detail missing ordinary path value: %q", d3)
	}
	if !strings.Contains(d3, `api_key=***`) {
		t.Fatalf("call 3 detail should mask sensitive api_key value: %q", d3)
	}
	if !strings.Contains(d3, `Authorization=***`) || !strings.Contains(d3, `Accept="application/json"`) {
		t.Fatalf("call 3 detail should mask nested Authorization while keeping Accept: %q", d3)
	}
	for _, forbidden := range []string{
		bridgeSecret,
		bridgeSecret[:10],
		engineSecret,
		engineSecret[:10],
		"unregistered-key-literal-9999",
		"raw-unregistered-bearer-token-xyz",
		"hunter2secret",
		"sk-live-unregistered-token-abcdef123456",
	} {
		if strings.Contains(d3, forbidden) {
			t.Fatalf("call 3 approval detail leaked secret %q: %q", forbidden, d3)
		}
	}

	// 4. Empty args renders cleanly.
	if got[3].Detail != "args={}" {
		t.Fatalf("empty args detail = %q, want %q", got[3].Detail, "args={}")
	}

	// Receipts must still keep raw args and secrets out of receipt records.
	summary := col.Finalize(false)
	if summary.Completed != 4 || len(summary.Items) != 4 {
		t.Fatalf("unexpected receipt summary: %+v", summary)
	}
	rawSummary, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("json.Marshal(summary): %v", err)
	}
	summaryJSON := string(rawSummary)
	for _, item := range summary.Items {
		if item.Target != "mcp/fs.write_file" {
			t.Fatalf("unexpected receipt target %q", item.Target)
		}
	}
	for _, forbidden := range []string{
		"/workspace/a.txt",
		"/workspace/b.txt",
		"/workspace/secret.txt",
		bridgeSecret,
		engineSecret,
		"unregistered-key-literal-9999",
		"hunter2secret",
	} {
		if strings.Contains(summaryJSON, forbidden) {
			t.Fatalf("receipt summary leaked raw arg/secret %q: %s", forbidden, summaryJSON)
		}
	}
}

func TestFormatMCPApprovalDetailBoundsAndUTF8Safety(t *testing.T) {
	secret := "truncate-boundary-secret-987654321"
	sc := secrets.NewSecretScrubber(secret)

	// Huge single string containing a secret past the truncation offset must still be scrubbed before truncation.
	big := strings.Repeat("你", 60) + secret + strings.Repeat("z", 200)
	detail := formatMCPApprovalDetail(map[string]any{
		"payload": big,
		"nested": map[string]any{
			"l1": map[string]any{
				"l2": map[string]any{
					"l3": "deep",
				},
			},
			"arr": []any{"x", "y", "z"},
		},
	}, sc)
	if len(detail) > maxMCPApprovalFinalBytes {
		t.Fatalf("detail exceeded max bytes: len=%d > %d (%q)", len(detail), maxMCPApprovalFinalBytes, detail)
	}
	if !utf8.ValidString(detail) {
		t.Fatalf("detail is not valid UTF-8: %q", detail)
	}
	if strings.Contains(detail, secret) || strings.Contains(detail, secret[:8]) {
		t.Fatalf("truncated detail leaked secret: %q", detail)
	}
	if !strings.Contains(detail, "{...1 keys}") {
		t.Fatalf("expected depth cap summary for deeply nested map, got %q", detail)
	}

	// Many keys must cap cleanly with +N more.
	many := make(map[string]any, 40)
	for i := 0; i < 40; i++ {
		many["key_"+string(rune('a'+(i%26)))+"_"+strings.Repeat("x", i%5+1)] = strings.Repeat("v", 24)
	}
	manyDetail := formatMCPApprovalDetail(many, sc)
	if len(manyDetail) > maxMCPApprovalFinalBytes {
		t.Fatalf("many-key detail exceeded max bytes: len=%d > %d", len(manyDetail), maxMCPApprovalFinalBytes)
	}
	if !utf8.ValidString(manyDetail) {
		t.Fatalf("many-key detail is not valid UTF-8: %q", manyDetail)
	}
	if !strings.Contains(manyDetail, "more}") {
		t.Fatalf("expected +N more truncation marker in many-key detail, got %q", manyDetail)
	}
}
