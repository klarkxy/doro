package console

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/receipts"
)

func TestFromAgentEventPropagatesReceiptsAndJSONRoundTrip(t *testing.T) {
	summary := &receipts.TurnSummary{
		Total:        1,
		Completed:    1,
		MutatedPaths: []string{"app.go"},
		Items: []receipts.Receipt{
			{
				ID:       "rcpt_1",
				Kind:     receipts.KindFSWrite,
				Status:   receipts.StatusCompleted,
				Mutating: true,
				Target:   "app.go",
				Diff:     &receipts.DiffStat{ChangeType: "modified", Additions: 2, Deletions: 1},
			},
		},
	}

	we := FromAgentEvent("doro", 1, agent.Event{
		Type: agent.EventToolCallResult,
		ToolResult: &agent.ToolCallResultEvent{
			CallID:   "tc-1",
			Status:   "completed",
			Receipts: summary,
		},
	})
	if we.Type != EventToolCallResult {
		t.Fatalf("Type = %q, want %q", we.Type, EventToolCallResult)
	}
	if we.Receipts == nil || we.Receipts.Total != 1 || we.ToolResult.Receipts == nil {
		t.Fatalf("Receipts not propagated: we.Receipts=%+v toolResult=%+v", we.Receipts, we.ToolResult)
	}

	we.FileDiffs = []filediff.FileDiff{
		{ID: "diff_1", Path: "app.go", ChangeType: "modified", Additions: 2, Deletions: 1, CanUndo: true},
	}
	raw, err := json.Marshal(we)
	if err != nil {
		t.Fatalf("Marshal WindowEvent: %v", err)
	}
	var decoded WindowEvent
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("Unmarshal WindowEvent: %v", err)
	}
	if decoded.Receipts == nil || decoded.Receipts.Total != 1 || len(decoded.FileDiffs) != 1 || decoded.FileDiffs[0].Path != "app.go" {
		t.Fatalf("decoded WindowEvent mismatch: %+v", decoded)
	}

	// Verify ActionApprovalRequestEvent / ActionApprovalReplyEvent JSON shape and secret safety.
	reqEv := WindowEvent{
		Type: EventActionApprovalRequest,
		ActionApprovalRequest: &ActionApprovalRequestEvent{
			Action: approval.Action{
				RequestID:      "apr_1",
				Kind:           approval.ActionExecRun,
				Mutating:       true,
				Target:         "go",
				SecretEnvNames: []string{"GH_TOKEN"},
				BoundaryNote:   "no OS sandbox",
			},
		},
	}
	reqRaw, err := json.Marshal(reqEv)
	if err != nil {
		t.Fatalf("Marshal ActionApprovalRequest: %v", err)
	}
	if !strings.Contains(string(reqRaw), `"action_approval_request"`) || !strings.Contains(string(reqRaw), `"GH_TOKEN"`) {
		t.Fatalf("unexpected approval request JSON: %s", reqRaw)
	}

	// Verify omitempty preserves backward-compatible minimal JSON when Wave 2B fields are unset.
	minRaw, err := json.Marshal(WindowEvent{Type: EventTextDelta, Text: "hi"})
	if err != nil {
		t.Fatalf("Marshal minimal event: %v", err)
	}
	for _, unexpected := range []string{"receipts", "file_diffs", "action_approval_request", "action_approval_reply"} {
		if strings.Contains(string(minRaw), unexpected) {
			t.Fatalf("minimal event unexpectedly emitted %q: %s", unexpected, minRaw)
		}
	}
}

func TestActionApprovalHandlerAdapter(t *testing.T) {
	var nilHandler ActionApprovalHandler
	if _, err := nilHandler.DecideAction(context.Background(), approval.Action{Kind: approval.ActionFSWrite}); !errors.Is(err, approval.ErrNoChannel) {
		t.Fatalf("nil ActionApprovalHandler err = %v, want ErrNoChannel", err)
	}

	called := false
	h := ActionApprovalHandler(func(_ context.Context, act approval.Action) (approval.Reply, error) {
		called = true
		return approval.Reply{Decision: approval.AllowOnce, Reason: "ok:" + act.Target}, nil
	})
	rep, err := h.DecideAction(context.Background(), approval.Action{Target: "main.go"})
	if err != nil || !called || rep.Decision != approval.AllowOnce || rep.Reason != "ok:main.go" {
		t.Fatalf("ActionApprovalHandler unexpected result: rep=%+v err=%v called=%v", rep, err, called)
	}
}
