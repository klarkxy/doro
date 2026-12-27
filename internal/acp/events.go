package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/llm"
)

const (
	// ExtensionMethodDoroEvent is the ACP extension notification method carrying
	// doro-specific agent events that have no direct core ACP session/update variant
	// (background_logs, limit_reminder, context_pruned, loop_guard, stream_retry).
	ExtensionMethodDoroEvent = "_doro/event"

	permOptionAllowOnce  = acpsdk.PermissionOptionId("allow_once")
	permOptionRejectOnce = acpsdk.PermissionOptionId("reject_once")
)

type turnEmitState struct {
	lastTurnEnd *agent.TurnEndEvent
	lastUsage   *llm.Usage
	lastModel   string
}

// acpPermissionDecider maps single-use agent.PermissionRequest prompts to ACP
// `session/request_permission` when --confirm is explicitly enabled.
// It exposes ONLY single-use (`allow_once` / `reject_once`) options and denies
// cleanly if no ACP connection is available (never silently approves).
type acpPermissionDecider struct {
	sessionID acpsdk.SessionId
	getConn   func() *acpsdk.AgentSideConnection
}

func (d *acpPermissionDecider) Decide(ctx context.Context, req agent.PermissionRequest) (agent.PermissionReply, error) {
	conn := d.getConn()
	if conn == nil {
		return agent.PermissionReply{
			Decision: agent.PermissionDeny,
			Reason:   "no ACP approval channel available",
		}, nil
	}

	rawInput := map[string]any{}
	if req.Code != "" {
		rawInput["code"] = req.Code
	}
	if len(req.Inputs) > 0 {
		rawInput["inputs"] = req.Inputs
	}
	rawBytes, _ := json.Marshal(rawInput)

	title := req.ToolName
	if title == "" {
		title = agent.DefaultToolName
	}

	resp, err := conn.RequestPermission(ctx, acpsdk.RequestPermissionRequest{
		SessionId: d.sessionID,
		ToolCall: acpsdk.ToolCallUpdate{
			ToolCallId: acpsdk.ToolCallId(req.CallID),
			Title:      acpsdk.PatchSet(title),
			Kind:       acpsdk.PatchSet(acpsdk.ToolKindExecute),
			Status:     acpsdk.PatchSet(acpsdk.ToolCallStatusPending),
			RawInput:   acpsdk.PatchSet(json.RawMessage(rawBytes)),
		},
		Options: []acpsdk.PermissionOption{
			{
				OptionId: permOptionAllowOnce,
				Name:     "Allow once",
				Kind:     acpsdk.PermissionOptionKindAllowOnce,
			},
			{
				OptionId: permOptionRejectOnce,
				Name:     "Reject once",
				Kind:     acpsdk.PermissionOptionKindRejectOnce,
			},
		},
	})
	if err != nil {
		if ctx.Err() != nil {
			return agent.PermissionReply{
				Decision: agent.PermissionDeny,
				Reason:   "permission request canceled",
			}, ctx.Err()
		}
		return agent.PermissionReply{
			Decision: agent.PermissionDeny,
			Reason:   "permission request failed due to ACP transport error",
		}, fmt.Errorf("acp permission RPC failed: %w", err)
	}

	if resp.Outcome.Cancelled != nil {
		return agent.PermissionReply{
			Decision: agent.PermissionDeny,
			Reason:   "permission request cancelled by client",
		}, context.Canceled
	}
	if resp.Outcome.Selected != nil && resp.Outcome.Selected.OptionId == permOptionAllowOnce {
		return agent.PermissionReply{
			Decision: agent.PermissionAllow,
			Reason:   "approved once via ACP",
		}, nil
	}
	return agent.PermissionReply{
		Decision: agent.PermissionDeny,
		Reason:   "rejected via ACP",
	}, nil
}

// emitAgentEvent translates a single internal/agent.Event into ACP notifications
// according to internal/agent/acp_mapping.md.
func emitAgentEvent(
	ctx context.Context,
	conn *acpsdk.AgentSideConnection,
	sessionID acpsdk.SessionId,
	ev agent.Event,
	state *turnEmitState,
) error {
	switch ev.Type {
	case agent.EventTextDelta:
		if ev.Text == "" || conn == nil {
			return nil
		}
		return conn.SessionUpdate(ctx, acpsdk.SessionNotification{
			SessionId: sessionID,
			Update:    acpsdk.UpdateAgentMessageText(ev.Text),
		})

	case agent.EventThinkingDelta:
		if ev.Thinking == "" || conn == nil {
			return nil
		}
		return conn.SessionUpdate(ctx, acpsdk.SessionNotification{
			SessionId: sessionID,
			Update:    acpsdk.UpdateAgentThoughtText(ev.Thinking),
		})

	case agent.EventToolCallStart:
		if ev.ToolCall == nil || conn == nil {
			return nil
		}
		tc := ev.ToolCall
		title := tc.ToolName
		if title == "" {
			title = agent.DefaultToolName
		}
		rawIn := map[string]any{
			"code": tc.Code,
		}
		if len(tc.Inputs) > 0 {
			rawIn["inputs"] = tc.Inputs
		}
		opts := []acpsdk.ToolCallStartOpt{
			acpsdk.WithStartName(title),
			acpsdk.WithStartKind(acpsdk.ToolKindExecute),
			acpsdk.WithStartStatus(acpsdk.ToolCallStatusInProgress),
			acpsdk.WithStartRawInput(rawIn),
		}
		if strings.TrimSpace(tc.Code) != "" {
			opts = append(opts, acpsdk.WithStartContent([]acpsdk.ToolCallContent{
				acpsdk.ToolContent(acpsdk.TextBlock(tc.Code)),
			}))
		}
		return conn.SessionUpdate(ctx, acpsdk.SessionNotification{
			SessionId: sessionID,
			Update:    acpsdk.StartToolCall(acpsdk.ToolCallId(tc.CallID), title, opts...),
		})

	case agent.EventToolCallResult:
		if ev.ToolResult == nil || conn == nil {
			return nil
		}
		tr := ev.ToolResult
		status := acpsdk.ToolCallStatusCompleted
		if tr.IsError || tr.Status != agent.StatusCompleted {
			status = acpsdk.ToolCallStatusFailed
		}
		rawOut := map[string]any{
			"status":       tr.Status,
			"is_error":     tr.IsError,
			"has_result":   tr.HasResult,
			"preview":      tr.Preview,
			"truncated":    tr.Truncated,
			"is_null":      tr.IsNull,
			"is_undefined": tr.IsUndefined,
		}
		if tr.Index > 0 {
			rawOut["index"] = tr.Index
		}
		if tr.VMGeneration > 0 {
			rawOut["vm_generation"] = tr.VMGeneration
		}
		if tr.HasResult {
			rawOut["result"] = tr.Result
		}
		if len(tr.Logs) > 0 {
			rawOut["logs"] = tr.Logs
		}
		if len(tr.BackgroundSourceWarnings) > 0 {
			rawOut["background_source_warnings"] = tr.BackgroundSourceWarnings
		}
		if tr.BackgroundSourceWarningsDropped > 0 {
			rawOut["background_source_warnings_dropped"] = tr.BackgroundSourceWarningsDropped
		}
		if tr.LogsTruncated {
			rawOut["logs_truncated"] = true
			rawOut["logs_dropped"] = tr.LogsDropped
		}
		if tr.Error != nil {
			rawOut["error"] = tr.Error
		}
		if tr.StatePartial {
			rawOut["state_partial"] = true
		}
		if tr.SessionClosed {
			rawOut["session_closed"] = true
		}
		if tr.SessionRebuilt {
			rawOut["session_rebuilt"] = true
		}
		if tr.Notice != "" {
			rawOut["notice"] = tr.Notice
		}
		if tr.Unconfirmed {
			rawOut["unconfirmed"] = true
		}

		opts := []acpsdk.ToolCallUpdateOpt{
			acpsdk.WithUpdateStatus(status),
			acpsdk.WithUpdateRawOutput(rawOut),
		}
		if summary := formatToolResultContent(tr); summary != "" {
			opts = append(opts, acpsdk.WithUpdateContent([]acpsdk.ToolCallContent{
				acpsdk.ToolContent(acpsdk.TextBlock(summary)),
			}))
		}
		return conn.SessionUpdate(ctx, acpsdk.SessionNotification{
			SessionId: sessionID,
			Update:    acpsdk.UpdateToolCall(acpsdk.ToolCallId(tr.CallID), opts...),
		})

	case agent.EventBackgroundLogs, agent.EventLimitReminder, agent.EventContextPruned, agent.EventLoopGuard, agent.EventStreamRetry:
		if conn == nil {
			return nil
		}
		// Extension notification per ACP extensibility spec (`_`-prefixed method).
		return conn.NotifyExtension(ctx, ExtensionMethodDoroEvent, map[string]any{
			"sessionId": string(sessionID),
			"event":     ev,
		})

	case agent.EventUsage:
		if ev.Usage != nil {
			if ev.Usage.Model != "" {
				state.lastModel = ev.Usage.Model
			}
			u := ev.Usage.Usage
			state.lastUsage = &u
		}
		return nil

	case agent.EventTurnEnd:
		if ev.TurnEnd != nil {
			cp := *ev.TurnEnd
			state.lastTurnEnd = &cp
			if cp.Model != "" {
				state.lastModel = cp.Model
			}
			if cp.Usage != nil {
				u := *cp.Usage
				state.lastUsage = &u
			}
		}
		return nil

	case agent.EventPermissionRequest, agent.EventPermissionReply:
		// Permission request/reply are exchanged over session/request_permission RPC directly.
		return nil
	}
	return nil
}

func formatToolResultContent(tr *agent.ToolCallResultEvent) string {
	var parts []string
	for _, entry := range tr.Logs {
		if entry.Level != "" && entry.Level != "log" {
			parts = append(parts, fmt.Sprintf("[%s] %s", entry.Level, entry.Message))
		} else {
			parts = append(parts, entry.Message)
		}
	}
	if tr.HasResult {
		switch {
		case tr.IsUndefined:
			parts = append(parts, "undefined")
		case tr.IsNull:
			parts = append(parts, "null")
		default:
			if s, ok := tr.Result.(string); ok && tr.Preview {
				parts = append(parts, s)
			} else if raw, err := json.Marshal(tr.Result); err == nil {
				parts = append(parts, string(raw))
			} else {
				parts = append(parts, fmt.Sprint(tr.Result))
			}
		}
	}
	if tr.Error != nil {
		if tr.Error.Line > 0 {
			parts = append(parts, fmt.Sprintf("error: %s (%s:%d:%d)", tr.Error.Message, tr.Error.Filename, tr.Error.Line, tr.Error.Column))
		} else {
			parts = append(parts, fmt.Sprintf("error: %s", tr.Error.Message))
		}
	}
	if notice := tr.DisplayNotice(); notice != "" {
		parts = append(parts, notice)
	}
	return strings.Join(parts, "\n")
}

func buildPromptResponse(turnRes agent.TurnResult, state *turnEmitState) (acpsdk.PromptResponse, error) {
	reason := turnRes.StopReason
	if reason == "" && state.lastTurnEnd != nil {
		reason = state.lastTurnEnd.StopReason
	}

	if reason == agent.StopStreamError {
		errMsg := turnRes.Error
		if errMsg == "" && state.lastTurnEnd != nil {
			errMsg = state.lastTurnEnd.Error
		}
		if errMsg == "" {
			errMsg = "model stream error"
		}
		return acpsdk.PromptResponse{}, acpsdk.NewInternalError(map[string]any{
			"stop_reason": string(reason),
			"error":       errMsg,
		})
	}

	resp := acpsdk.PromptResponse{
		StopReason: mapStopReason(reason),
	}

	meta := map[string]any{}
	if errors.Is(turnRes.Err, agent.ErrContextLimitExceeded) {
		meta["doro_stop_reason"] = "context_limit_exceeded"
		if turnRes.Error != "" {
			meta["doro_error"] = turnRes.Error
		}
	} else if reason == agent.StopPendingVerification || reason == agent.StopBudgetExhausted {
		meta["doro_stop_reason"] = string(reason)
		if turnRes.Error != "" {
			meta["doro_error"] = turnRes.Error
		} else if state.lastTurnEnd != nil && state.lastTurnEnd.Error != "" {
			meta["doro_error"] = state.lastTurnEnd.Error
		}
	}
	if turnRes.Notice != "" {
		meta["doro_notice"] = turnRes.Notice
	} else if state.lastTurnEnd != nil && state.lastTurnEnd.Notice != "" {
		meta["doro_notice"] = state.lastTurnEnd.Notice
	}
	if turnRes.SessionClosed {
		meta["doro_session_closed"] = true
	}
	durationMs := turnRes.DurationMs
	if durationMs == 0 && state.lastTurnEnd != nil && state.lastTurnEnd.DurationMs > 0 {
		durationMs = state.lastTurnEnd.DurationMs
	}
	if durationMs > 0 || (state.lastTurnEnd != nil && state.lastTurnEnd.Outcome != "") {
		meta["doro_duration_ms"] = durationMs
	}
	outcome := turnRes.Outcome
	if outcome == "" && state.lastTurnEnd != nil {
		outcome = state.lastTurnEnd.Outcome
	}
	if outcome != "" {
		meta["doro_outcome"] = string(outcome)
		if outcome != agent.OutcomeCompleted {
			meta["doro_error_category"] = string(outcome)
		}
	}

	var usage *llm.Usage
	if !turnRes.Usage.IsEmpty() {
		u := turnRes.Usage
		usage = &u
	} else if state.lastUsage != nil && !state.lastUsage.IsEmpty() {
		u := *state.lastUsage
		usage = &u
	}
	model := turnRes.Model
	if model == "" {
		model = state.lastModel
	}
	if model != "" {
		meta["doro_model"] = model
	}
	if usage != nil {
		meta["doro_usage"] = usage
		// Only populate ACP Usage struct when input & output counts are genuinely present
		// (never zero-fill missing provider metrics).
		if usage.InputTokens != nil && usage.OutputTokens != nil {
			total := *usage.InputTokens + *usage.OutputTokens
			if usage.TotalTokens != nil {
				total = *usage.TotalTokens
			}
			resp.Usage = &acpsdk.Usage{
				InputTokens:       *usage.InputTokens,
				OutputTokens:      *usage.OutputTokens,
				TotalTokens:       total,
				CachedReadTokens:  usage.CacheReadTokens,
				CachedWriteTokens: usage.CacheWriteTokens,
			}
		}
	}
	cov := turnRes.UsageCoverage
	if cov == nil && state.lastTurnEnd != nil {
		cov = state.lastTurnEnd.UsageCoverage
	}
	if cov != nil {
		meta["doro_usage_coverage"] = cov
	}
	if len(meta) > 0 {
		if encoded, err := acpsdk.NewMeta(meta); err == nil {
			resp.Meta = encoded
		}
	}
	return resp, nil
}

func mapStopReason(reason agent.StopReason) acpsdk.StopReason {
	switch reason {
	case agent.StopCompleted:
		return acpsdk.StopReasonEndTurn
	case agent.StopMaxTurns:
		return acpsdk.StopReasonMaxTurnRequests
	case agent.StopBudgetExhausted:
		return acpsdk.StopReasonMaxTokens
	case agent.StopCanceled:
		return acpsdk.StopReasonCancelled
	case agent.StopPermissionDenied, agent.StopPendingVerification:
		return acpsdk.StopReasonRefusal
	default:
		return acpsdk.StopReasonEndTurn
	}
}

// extractPromptText flattens baseline ACP prompt content blocks (text and
// resource_link) into the user message string sent to agent.Loop.
func extractPromptText(blocks []acpsdk.ContentBlock) string {
	var parts []string
	for _, b := range blocks {
		switch {
		case b.Text != nil && b.Text.Text != "":
			parts = append(parts, b.Text.Text)
		case b.ResourceLink != nil:
			if b.ResourceLink.Name != "" {
				parts = append(parts, fmt.Sprintf("[resource: %s (%s)]", b.ResourceLink.Name, b.ResourceLink.Uri))
			} else if b.ResourceLink.Uri != "" {
				parts = append(parts, fmt.Sprintf("[resource: %s]", b.ResourceLink.Uri))
			}
		case b.Resource != nil && b.Resource.Resource.TextResourceContents != nil:
			rc := b.Resource.Resource.TextResourceContents
			if rc.Text != "" {
				parts = append(parts, rc.Text)
			}
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}
