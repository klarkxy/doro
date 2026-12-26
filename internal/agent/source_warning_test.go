package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/mode"
)

func TestSourceWarningReachesModelAfterAggregation(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	err := reg.RegisterNative("fixture", map[string]any{
		"page": mode.NewFunc("page", func(context.Context, []any) (any, error) {
			return mode.HostResult{Value: []any{"first"}, SourceWarning: &mode.SourceWarning{
				Source: "fs.list", Reason: "maxEntries", Truncated: true, NextOffset: 1, Hint: "Continue with offset: 1.",
			}}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := mode.New(mode.Options{Modules: reg, MaxResultBytes: 64})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	runner := NewSessionRunner(sess)
	for _, tc := range []struct {
		code            string
		preview, failed bool
	}{
		{`return (await require("fixture").page()).length`, false, false},
		{`await require("fixture").page();return "x".repeat(256)`, true, false},
		{`await require("fixture").page(); throw Error("after page")`, false, true},
	} {
		var feedback string
		client := llm.NewMockClient(
			func(context.Context, llm.Request, func(llm.Event) error) (llm.Response, error) {
				args, _ := json.Marshal(map[string]string{"code": tc.code})
				return llm.Response{Model: "mock", ToolCalls: []llm.ToolCall{{ID: "page", Name: DefaultToolName, Arguments: args}}, StopReason: llm.StopReasonToolUse}, nil
			},
			func(_ context.Context, req llm.Request, _ func(llm.Event) error) (llm.Response, error) {
				if tr := req.Messages[len(req.Messages)-1].ToolResult(); tr != nil {
					feedback = tr.Content
				}
				return llm.Response{Model: "mock", Content: "ok", StopReason: llm.StopReasonEndTurn}, nil
			},
		)
		loop, err := NewLoop(Config{Client: client, Runner: runner})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := loop.RunTurn(t.Context(), TurnInput{UserMessage: "check input coverage"}, nil); err != nil {
			t.Fatal(err)
		}
		var got toolFeedbackPayload
		if err := json.Unmarshal([]byte(feedback), &got); err != nil {
			t.Fatalf("model feedback %q: %v", feedback, err)
		}
		if tc.failed && (got.Status != string(mode.StatusRuntimeError) || got.Error == nil || !strings.Contains(got.Error.Message, "after page")) {
			t.Fatalf("missing script error: %s", feedback)
		}
		if got.Truncated != tc.preview || (!tc.failed && !tc.preview && got.Result != float64(1)) ||
			!strings.Contains(got.Notice, "fs.list") || !strings.Contains(got.Notice, "offset: 1") || strings.Contains(got.Notice, "retained in _") {
			t.Fatalf("missing or misleading feedback: %s", feedback)
		}
	}
}
