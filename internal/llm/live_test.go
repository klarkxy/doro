package llm

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"
)

// TestLiveSmoke exercises a real configured model endpoint when DORO_LIVE_TEST=1.
// It uses LoadConfig (DORO_* or provider fallback env vars / config files) and
// logs only redacted config, actual returned model, event counts, and token usage.
func TestLiveSmoke(t *testing.T) {
	if os.Getenv("DORO_LIVE_TEST") != "1" {
		t.Skip("set DORO_LIVE_TEST=1 with DORO_BASE_URL/DORO_MODEL/DORO_API_KEY (or provider env vars) to run live smoke verification")
	}

	cfg, err := LoadConfig(LoadConfigOptions{})
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}
	t.Logf("live config (redacted): %s (resolved_protocol=%s)", cfg.String(), cfg.ResolvedProtocol())

	client, err := NewClient(cfg)
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	var textDeltas, thinkingDeltas, toolDeltas, toolReady, usageEvents, doneEvents int
	resp, err := client.Stream(ctx, Request{
		System:    "Reply in one short sentence.",
		Messages:  []Message{TextMessage(RoleUser, "Say hello from doro live smoke test.")},
		MaxTokens: 128,
		Tools: []ToolDef{
			{
				Name:        "run_code",
				Description: "Execute a JavaScript snippet",
				Parameters:  json.RawMessage(`{"type":"object","properties":{"code":{"type":"string"}},"required":["code"]}`),
			},
		},
	}, func(ev Event) error {
		switch ev.Type {
		case EventTextDelta:
			textDeltas++
		case EventThinkingDelta:
			thinkingDeltas++
		case EventToolCallDelta:
			toolDeltas++
		case EventToolCallReady:
			toolReady++
		case EventUsage:
			usageEvents++
		case EventDone:
			doneEvents++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("live Stream failed: %v", err)
	}

	if doneEvents != 1 {
		t.Fatalf("doneEvents = %d, want 1", doneEvents)
	}
	if resp.Model == "" {
		t.Fatalf("expected non-empty actual model name from live server")
	}
	if resp.Content == "" && len(resp.ToolCalls) == 0 {
		t.Fatalf("expected non-empty content or tool call from live server")
	}

	t.Logf("live response: actual_model=%q stop_reason=%q text_len=%d tool_calls=%d deltas(text=%d,thinking=%d,tool=%d,ready=%d,usage=%d)",
		resp.Model, resp.StopReason, len(resp.Content), len(resp.ToolCalls),
		textDeltas, thinkingDeltas, toolDeltas, toolReady, usageEvents)
	t.Logf("live usage: input=%v output=%v cache_read=%v cache_write=%v total=%v",
		fmtInt64Ptr(resp.Usage.InputTokens),
		fmtInt64Ptr(resp.Usage.OutputTokens),
		fmtInt64Ptr(resp.Usage.CacheReadTokens),
		fmtInt64Ptr(resp.Usage.CacheWriteTokens),
		fmtInt64Ptr(resp.Usage.TotalTokens),
	)
}

func fmtInt64Ptr(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}
