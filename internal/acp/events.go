package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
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

// acpActionDecider maps dispatch-time #411 approval.Action requests to ACP
// `session/request_permission` with strictly single-use allow_once/reject_once
// options. Even if outer run_code was approved, every gated hostcap/mcpbridge
// dispatch still passes through this decider.
type acpActionDecider struct {
	sessionID    acpsdk.SessionId
	getConn      func() *acpsdk.AgentSideConnection
	activeCallID func() string
}

func (d *acpActionDecider) DecideAction(ctx context.Context, act approval.Action) (approval.Reply, error) {
	conn := d.getConn()
	if conn == nil {
		return approval.Reply{
			Decision: approval.DenyOnce,
			Reason:   "no ACP approval channel available",
		}, approval.ErrNoChannel
	}

	rawInput := map[string]any{
		"request_id": act.RequestID,
		"kind":       string(act.Kind),
		"mutating":   act.Mutating,
		"target":     act.Target,
	}
	if act.OutOfWorkspace {
		rawInput["out_of_workspace"] = true
	}
	if act.Detail != "" {
		rawInput["detail"] = act.Detail
	}
	if len(act.SecretEnvNames) > 0 {
		rawInput["secret_env_names"] = act.SecretEnvNames
	}
	if act.BoundaryNote != "" {
		rawInput["boundary_note"] = act.BoundaryNote
	}
	rawBytes, _ := json.Marshal(rawInput)

	callID := act.RequestID
	if callID == "" {
		callID = "action"
	}
	if d.activeCallID != nil {
		if parent := strings.TrimSpace(d.activeCallID()); parent != "" {
			callID = parent + ":" + callID
		}
	}

	title := formatActionApprovalTitle(act)
	body := formatActionApprovalBody(act)

	tcUpdate := acpsdk.ToolCallUpdate{
		ToolCallId: acpsdk.ToolCallId(callID),
		Title:      acpsdk.PatchSet(title),
		Kind:       acpsdk.PatchSet(mapActionKindToToolKind(act.Kind)),
		Status:     acpsdk.PatchSet(acpsdk.ToolCallStatusPending),
		RawInput:   acpsdk.PatchSet(json.RawMessage(rawBytes)),
	}
	if body != "" {
		tcUpdate.Content = acpsdk.PatchSet([]acpsdk.ToolCallContent{
			acpsdk.ToolContent(acpsdk.TextBlock(body)),
		})
	}

	resp, err := conn.RequestPermission(ctx, acpsdk.RequestPermissionRequest{
		SessionId: d.sessionID,
		ToolCall:  tcUpdate,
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
			return approval.Reply{
				Decision: approval.DenyOnce,
				Reason:   "permission request canceled",
			}, ctx.Err()
		}
		return approval.Reply{
			Decision: approval.DenyOnce,
			Reason:   "permission request failed due to ACP transport error",
		}, fmt.Errorf("acp action permission RPC failed: %w", err)
	}

	if resp.Outcome.Cancelled != nil {
		return approval.Reply{
			Decision: approval.DenyOnce,
			Reason:   "permission request cancelled by client",
		}, context.Canceled
	}
	if resp.Outcome.Selected != nil && resp.Outcome.Selected.OptionId == permOptionAllowOnce {
		return approval.Reply{
			Decision: approval.AllowOnce,
			Reason:   "approved once via ACP",
		}, nil
	}
	return approval.Reply{
		Decision: approval.DenyOnce,
		Reason:   "rejected via ACP",
	}, nil
}

func mapActionKindToToolKind(kind approval.ActionKind) acpsdk.ToolKind {
	switch kind {
	case approval.ActionFSRead:
		return acpsdk.ToolKindRead
	case approval.ActionFSWrite, approval.ActionFSEdit:
		return acpsdk.ToolKindEdit
	case approval.ActionFSDelete:
		return acpsdk.ToolKindDelete
	default:
		return acpsdk.ToolKindExecute
	}
}

func formatActionApprovalTitle(act approval.Action) string {
	var b strings.Builder
	b.WriteString(string(act.Kind))
	if act.Target != "" {
		b.WriteByte(' ')
		b.WriteString(act.Target)
	}
	if act.OutOfWorkspace {
		b.WriteString(" [out-of-workspace]")
	}
	if len(act.SecretEnvNames) > 0 {
		b.WriteString(" [secrets: ")
		b.WriteString(strings.Join(act.SecretEnvNames, ", "))
		b.WriteByte(']')
	}
	return b.String()
}

func formatActionApprovalBody(act approval.Action) string {
	var lines []string
	lines = append(lines, fmt.Sprintf("Action: %s", act.Kind))
	if act.Target != "" {
		lines = append(lines, fmt.Sprintf("Target: %s", act.Target))
	}
	if act.Detail != "" {
		lines = append(lines, fmt.Sprintf("Detail: %s", act.Detail))
	}
	if act.OutOfWorkspace {
		lines = append(lines, "Scope: out-of-workspace")
	}
	if len(act.SecretEnvNames) > 0 {
		lines = append(lines, fmt.Sprintf("Secret env names (values redacted): %s", strings.Join(act.SecretEnvNames, ", ")))
	}
	if act.BoundaryNote != "" {
		lines = append(lines, fmt.Sprintf("Boundary: %s", act.BoundaryNote))
	}
	return strings.Join(lines, "\n")
}

type turnDiffArtifact struct {
	diff               filediff.FileDiff
	absPath            string
	oldText            string
	newText            string
	hasFullText        bool
	cumulativeFallback bool
}

// turnCallArtifacts carries per-call file diffs and path resolution context
// captured by hostSessionRunner so emitAgentEvent can emit standard ACP
// ToolDiffContent and ToolCallLocation entries on ToolCallUpdate (#410/#415).
type turnCallArtifacts struct {
	diffs     []turnDiffArtifact
	wsRoot    string
	activeCWD string
	guard     *pathguard.PathGuard
	redactor  *secrets.SecretScrubber
}

// emitAgentEvent translates a single internal/agent.Event into ACP notifications
// according to internal/agent/acp_mapping.md.
func emitAgentEvent(
	ctx context.Context,
	conn *acpsdk.AgentSideConnection,
	sessionID acpsdk.SessionId,
	ev agent.Event,
	state *turnEmitState,
	artifacts *turnCallArtifacts,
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
		if tr.Receipts != nil && tr.Receipts.Total > 0 {
			rawOut["receipts"] = tr.Receipts
		}

		var contents []acpsdk.ToolCallContent
		var locations []acpsdk.ToolCallLocation
		if artifacts != nil && len(artifacts.diffs) > 0 {
			diffMeta := make([]map[string]any, 0, len(artifacts.diffs))
			for _, art := range artifacts.diffs {
				fd := art.diff
				absPath := resolveACPDiffLocationPath(art, artifacts.activeCWD, artifacts.wsRoot, artifacts.guard, artifacts.redactor)
				firstLine := extractACPFirstChangedLine(fd)

				loc := acpsdk.ToolCallLocation{Path: absPath}
				if firstLine > 0 {
					ln := firstLine
					loc.Line = &ln
				}
				locations = append(locations, loc)

				oldText, newText, hasFull := resolveACPDiffContent(art, absPath, artifacts.guard, artifacts.redactor)
				if hasFull {
					if fd.ChangeType == "created" {
						contents = append(contents, acpsdk.ToolDiffContent(absPath, newText))
					} else {
						contents = append(contents, acpsdk.ToolDiffContent(absPath, newText, oldText))
					}
				} else if !fd.Binary {
					if patchText := formatACPFallbackPatch(art); patchText != "" {
						contents = append(contents, acpsdk.ToolContent(acpsdk.TextBlock(patchText)))
					}
				}

				entry := map[string]any{
					"path":        fd.Path,
					"change_type": fd.ChangeType,
					"additions":   fd.Additions,
					"deletions":   fd.Deletions,
				}
				if fd.Binary {
					entry["binary"] = true
				}
				if fd.Truncated {
					entry["truncated"] = true
				}
				diffMeta = append(diffMeta, entry)
			}
			rawOut["diffs"] = diffMeta
		}

		if summary := formatToolResultContent(tr, artifacts); summary != "" {
			contents = append(contents, acpsdk.ToolContent(acpsdk.TextBlock(summary)))
		}

		opts := []acpsdk.ToolCallUpdateOpt{
			acpsdk.WithUpdateStatus(status),
			acpsdk.WithUpdateRawOutput(rawOut),
		}
		if len(contents) > 0 {
			opts = append(opts, acpsdk.WithUpdateContent(contents))
		}
		if len(locations) > 0 {
			opts = append(opts, acpsdk.WithUpdateLocations(locations))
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

func formatToolResultContent(tr *agent.ToolCallResultEvent, artifacts *turnCallArtifacts) string {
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
	if artifacts != nil {
		for _, art := range artifacts.diffs {
			fd := art.diff
			if fd.Binary && fd.Unified != "" {
				parts = append(parts, fd.Unified)
			}
		}
	}
	if line := formatReceiptSummaryLine(tr.Receipts); line != "" {
		parts = append(parts, line)
	}
	if notice := tr.DisplayNotice(); notice != "" {
		parts = append(parts, notice)
	}
	return strings.Join(parts, "\n")
}

func formatReceiptSummaryLine(sum *receipts.TurnSummary) string {
	if sum == nil || sum.Total == 0 {
		return ""
	}
	var segs []string
	if sum.Completed > 0 {
		segs = append(segs, fmt.Sprintf("%d completed", sum.Completed))
	}
	if sum.Failed > 0 {
		segs = append(segs, fmt.Sprintf("%d failed", sum.Failed))
	}
	if sum.Denied > 0 {
		segs = append(segs, fmt.Sprintf("%d denied", sum.Denied))
	}
	if sum.Unknown > 0 {
		segs = append(segs, fmt.Sprintf("%d unknown", sum.Unknown))
	}
	if len(segs) == 0 {
		segs = append(segs, fmt.Sprintf("%d ops", sum.Total))
	}
	line := "[receipts] " + strings.Join(segs, " · ")
	if sum.HasUnknownWrite {
		line += " (unknown write outcome — inspect disk before retrying)"
	}
	return line
}

func resolveACPLocationPath(displayPath, activeCWD, wsRoot string, guard *pathguard.PathGuard, redactor *secrets.SecretScrubber) string {
	p := strings.TrimSpace(displayPath)
	if p == "" {
		return ""
	}
	var abs string
	if guard != nil {
		base := strings.TrimSpace(activeCWD)
		if base == "" {
			base = strings.TrimSpace(wsRoot)
		}
		if base == "" {
			base = guard.PrimaryRoot()
		}
		if resolved, _, _, err := guard.ResolvePathFrom(base, p, false); err == nil {
			abs = resolved
			// If displayPath was captured before a cd("sub"), prefer the existing file under wsRoot.
			if _, statErr := os.Lstat(abs); errors.Is(statErr, os.ErrNotExist) && wsRoot != "" && filepath.Clean(wsRoot) != filepath.Clean(base) {
				if rootResolved, _, _, rootErr := guard.ResolvePathFrom(wsRoot, p, false); rootErr == nil {
					if _, rStatErr := os.Lstat(rootResolved); rStatErr == nil {
						abs = rootResolved
					}
				}
			}
		} else if wsRoot != "" && filepath.Clean(wsRoot) != filepath.Clean(base) {
			if rootResolved, _, _, rootErr := guard.ResolvePathFrom(wsRoot, p, false); rootErr == nil {
				abs = rootResolved
			}
		}
	}
	if abs == "" {
		if guard != nil && guard.Confined() {
			out := filepath.ToSlash(p)
			if redactor != nil {
				out = redactor.RedactOverlapping(out)
			}
			return out
		}
		if filepath.IsAbs(p) {
			abs = filepath.Clean(p)
		} else if strings.TrimSpace(activeCWD) != "" {
			abs = filepath.Clean(filepath.Join(activeCWD, filepath.FromSlash(p)))
		} else if strings.TrimSpace(wsRoot) != "" {
			abs = filepath.Clean(filepath.Join(wsRoot, filepath.FromSlash(p)))
		} else {
			abs = filepath.Clean(filepath.FromSlash(p))
		}
	}
	if guard != nil && guard.Confined() {
		if _, inRoot := guard.MatchRoot(abs); !inRoot {
			abs = filepath.ToSlash(p)
		}
	}
	if redactor != nil {
		abs = redactor.RedactOverlapping(abs)
	}
	return abs
}

func resolveACPDiffLocationPath(art turnDiffArtifact, activeCWD, wsRoot string, guard *pathguard.PathGuard, redactor *secrets.SecretScrubber) string {
	if canonical := strings.TrimSpace(art.absPath); canonical != "" {
		cleanAbs := filepath.Clean(canonical)
		if guard != nil {
			base := strings.TrimSpace(wsRoot)
			if base == "" {
				base = guard.PrimaryRoot()
			}
			resolved, disp, hops, err := guard.ResolvePathFrom(base, cleanAbs, false)
			if err != nil {
				out := filepath.ToSlash(strings.TrimSpace(art.diff.Path))
				if redactor != nil {
					out = redactor.RedactOverlapping(out)
				}
				return out
			}
			if opErr := guard.CheckOperationWithHops(pathguard.PathOpRead, cleanAbs, resolved, disp, hops); opErr != nil {
				out := filepath.ToSlash(strings.TrimSpace(art.diff.Path))
				if redactor != nil {
					out = redactor.RedactOverlapping(out)
				}
				return out
			}
			cleanAbs = resolved
			if guard.Confined() {
				if _, inRoot := guard.MatchRoot(cleanAbs); !inRoot {
					out := filepath.ToSlash(strings.TrimSpace(art.diff.Path))
					if redactor != nil {
						out = redactor.RedactOverlapping(out)
					}
					return out
				}
			}
		}
		if redactor != nil {
			cleanAbs = redactor.RedactOverlapping(cleanAbs)
		}
		return cleanAbs
	}
	return resolveACPLocationPath(art.diff.Path, activeCWD, wsRoot, guard, redactor)
}

func resolveACPDiffContent(art turnDiffArtifact, absPath string, guard *pathguard.PathGuard, redactor *secrets.SecretScrubber) (oldText, newText string, ok bool) {
	if art.diff.Binary {
		return "", "", false
	}
	if art.hasFullText {
		return art.oldText, art.newText, true
	}
	if art.cumulativeFallback {
		// Consecutive edit without reliable per-call before/after texts: never
		// reconstruct ToolDiffContent from cumulative task-start unified patch.
		return "", "", false
	}
	// If the tracker does not supply full before/after texts (e.g. legacy tracker),
	// ONLY allow ToolDiffContent when the unified patch is non-truncated, single-hunk,
	// starts at line 1, and verifiably covers the entire file without omitting lines
	// or inserting synthetic "..." separators.
	oldText, newText, _, fullHunk := extractACPDiff(art.diff)
	if !fullHunk {
		return "", "", false
	}
	if art.diff.ChangeType == "deleted" {
		return oldText, "", true
	}
	// Verify the live file on disk has no omitted trailing lines beyond the single hunk
	// and preserve exact trailing newline semantics.
	if absPath != "" && filepath.IsAbs(absPath) {
		if guard != nil {
			base := guard.PrimaryRoot()
			if resolved, disp, hops, err := guard.ResolvePathFrom(base, absPath, false); err != nil ||
				guard.CheckOperationWithHops(pathguard.PathOpRead, absPath, resolved, disp, hops) != nil {
				return "", "", false
			}
		}
		if lfi, err := os.Lstat(absPath); err == nil && lfi.Mode().IsRegular() && lfi.Size() <= maxACPDiffTextBytes {
			if raw, rErr := os.ReadFile(absPath); rErr == nil && !filediff.IsBinary(raw) {
				norm, _ := filediff.NormalizeToLF(raw)
				if redactor != nil {
					norm = redactor.RedactOverlapping(norm)
				}
				diskLines := splitWholeFileLines(norm)
				hunkNewLines := splitWholeFileLines(newText)
				if len(diskLines) != len(hunkNewLines) {
					return "", "", false
				}
				hasTrailingNL := strings.HasSuffix(norm, "\n")
				if hasTrailingNL && newText != "" && !strings.HasSuffix(newText, "\n") {
					newText += "\n"
				}
				if hasTrailingNL && oldText != "" && !strings.HasSuffix(oldText, "\n") {
					oldText += "\n"
				}
				return oldText, newText, true
			}
		}
	}
	return "", "", false
}

func splitWholeFileLines(text string) []string {
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func formatACPFallbackPatch(art turnDiffArtifact) string {
	fd := art.diff
	patch := strings.TrimSpace(fd.Unified)
	if patch == "" {
		return ""
	}
	var header string
	if art.cumulativeFallback {
		header = fmt.Sprintf("[cumulative task diff summary: %s (%s, +%d/-%d) — per-call before/after text unavailable]", fd.Path, fd.ChangeType, fd.Additions, fd.Deletions)
	} else {
		header = fmt.Sprintf("[diff excerpt: %s (%s, +%d/-%d) — full file content omitted/truncated]", fd.Path, fd.ChangeType, fd.Additions, fd.Deletions)
	}
	if fd.Truncated && !strings.Contains(patch, "[diff truncated]") {
		return header + "\n" + patch + "\n... [diff truncated]"
	}
	return header + "\n" + patch
}

// extractACPFirstChangedLine returns the 1-based first changed line number from
// a FileDiff's unified diff header for ACP ToolCallLocation.
func extractACPFirstChangedLine(fd filediff.FileDiff) int64 {
	if fd.Binary || strings.TrimSpace(fd.Unified) == "" {
		return 0
	}
	for _, line := range strings.Split(fd.Unified, "\n") {
		if strings.HasPrefix(line, "@@ ") {
			oldStart, newStart := parseHunkStartLines(line)
			if fd.ChangeType == "deleted" {
				return max(int64(1), oldStart)
			}
			return max(int64(1), newStart)
		}
	}
	return 0
}

// extractACPDiff converts a non-truncated, single-hunk whole-file FileDiff
// starting at line 1 into (oldText, newText) and 1-based first changed line.
// Multi-hunk, mid-file (start > 1), binary, or truncated patches return
// hasDiff=false so callers never emit partial excerpts or synthetic "..." into
// ACP ToolDiffContent (falling back to plain-text unified patch display instead).
func extractACPDiff(fd filediff.FileDiff) (oldText, newText string, firstLine int64, hasDiff bool) {
	if fd.Binary || fd.Truncated || strings.TrimSpace(fd.Unified) == "" {
		return "", "", 0, false
	}
	lines := strings.Split(fd.Unified, "\n")
	var oldLines, newLines []string
	inHunk := false
	hunkCount := 0

	for _, line := range lines {
		if line == "... [diff truncated]" {
			return "", "", 0, false
		}
		if strings.HasPrefix(line, "@@ ") {
			oldStart, newStart := parseHunkStartLines(line)
			if hunkCount > 0 {
				// Multiple hunks omit unchanged lines in between; never synthesize "...".
				return "", "", 0, false
			}
			if oldStart > 1 || newStart > 1 {
				// Patch omits leading lines before the hunk; cannot reconstruct full file.
				return "", "", 0, false
			}
			if fd.ChangeType == "deleted" {
				firstLine = max(int64(1), oldStart)
			} else {
				firstLine = max(int64(1), newStart)
			}
			inHunk = true
			hunkCount++
			continue
		}
		if !inHunk {
			continue
		}
		if strings.HasPrefix(line, `\ No newline`) {
			continue
		}
		if len(line) == 0 {
			continue
		}
		switch line[0] {
		case ' ':
			body := line[1:]
			oldLines = append(oldLines, body)
			newLines = append(newLines, body)
		case '-':
			oldLines = append(oldLines, line[1:])
		case '+':
			newLines = append(newLines, line[1:])
		}
	}
	if hunkCount == 0 {
		return "", "", 0, false
	}
	return strings.Join(oldLines, "\n"), strings.Join(newLines, "\n"), firstLine, true
}

func parseHunkStartLines(header string) (oldStart, newStart int64) {
	// Format: @@ -oldStart[,oldCount] +newStart[,newCount] @@
	rest := strings.TrimPrefix(header, "@@ ")
	fields := strings.Fields(rest)
	for _, f := range fields {
		if strings.HasPrefix(f, "-") && oldStart == 0 {
			num := strings.TrimPrefix(f, "-")
			if i := strings.IndexByte(num, ','); i >= 0 {
				num = num[:i]
			}
			if v, err := strconv.ParseInt(num, 10, 64); err == nil {
				oldStart = v
			}
		} else if strings.HasPrefix(f, "+") && newStart == 0 {
			num := strings.TrimPrefix(f, "+")
			if i := strings.IndexByte(num, ','); i >= 0 {
				num = num[:i]
			}
			if v, err := strconv.ParseInt(num, 10, 64); err == nil {
				newStart = v
			}
		}
	}
	return oldStart, newStart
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
