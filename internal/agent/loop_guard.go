package agent

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/klarkxy/doro/mode"
)

const loopGuardThreshold = 3

// normalizeGuardCode applies conservative normalization only: unify CRLF/CR
// line endings to LF and trim leading/trailing whitespace while preserving
// internal formatting and JS semantics.
func normalizeGuardCode(code string) string {
	s := strings.ReplaceAll(code, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.TrimSpace(s)
}

func canonicalInputsKey(inputs map[string]any) string {
	if len(inputs) == 0 {
		return ""
	}
	raw, err := json.Marshal(inputs)
	if err != nil {
		return fmt.Sprintf("%#v", inputs)
	}
	return string(raw)
}

type guardErrorKey struct {
	Kind    string
	Message string
}

func errorSignature(ev ToolCallResultEvent) (guardErrorKey, bool) {
	if !ev.IsError {
		return guardErrorKey{}, false
	}
	status := strings.TrimSpace(ev.Status)
	var code, msg string
	if ev.Error != nil {
		if s := strings.TrimSpace(ev.Error.Status); s != "" {
			status = s
		}
		code = strings.TrimSpace(ev.Error.Code)
		msg = normalizeGuardCode(ev.Error.Message)
	}
	kind := status
	if code != "" && code != status {
		if kind != "" {
			kind += ":" + code
		} else {
			kind = code
		}
	}
	if kind == "" && msg == "" {
		return guardErrorKey{}, false
	}
	return guardErrorKey{Kind: kind, Message: msg}, true
}

// guardOutcomeSnapshot captures the substantive outcome of a tool call while
// deliberately excluding per-turn monotonic metadata (CallID, Index, Notice,
// and error filename/line/stack) so identical results across turns match and
// any substantive change in result, logs, error, or VM generation breaks the streak.
type guardOutcomeSnapshot struct {
	Status                  string          `json:"status"`
	IsError                 bool            `json:"is_error,omitempty"`
	HasResult               bool            `json:"has_result"`
	Result                  any             `json:"result,omitempty"`
	Preview                 bool            `json:"preview,omitempty"`
	Truncated               bool            `json:"truncated,omitempty"`
	IsNull                  bool            `json:"is_null,omitempty"`
	IsUndefined             bool            `json:"is_undefined,omitempty"`
	Logs                    []mode.LogEntry `json:"logs,omitempty"`
	LogsTruncated           bool            `json:"logs_truncated,omitempty"`
	LogsDropped             int             `json:"logs_dropped,omitempty"`
	BackgroundLogs          []mode.LogEntry `json:"background_logs,omitempty"`
	BackgroundLogsTruncated bool            `json:"background_logs_truncated,omitempty"`
	BackgroundLogsDropped   int             `json:"background_logs_dropped,omitempty"`
	ErrorKind               string          `json:"error_kind,omitempty"`
	ErrorMessage            string          `json:"error_message,omitempty"`
	StatePartial            bool            `json:"state_partial,omitempty"`
	SessionClosed           bool            `json:"session_closed,omitempty"`
	SessionRebuilt          bool            `json:"session_rebuilt,omitempty"`
	VMGeneration            int             `json:"vm_generation,omitempty"`
	Unconfirmed             bool            `json:"unconfirmed,omitempty"`
}

type guardCallSignature struct {
	ToolName string               `json:"tool_name"`
	Code     string               `json:"code"`
	Inputs   string               `json:"inputs,omitempty"`
	Outcome  guardOutcomeSnapshot `json:"outcome"`
}

func makeCallKey(toolName, code string, inputs map[string]any, ev ToolCallResultEvent, bg *BackgroundLogsEvent) string {
	outcome := guardOutcomeSnapshot{
		Status:         ev.Status,
		IsError:        ev.IsError,
		HasResult:      ev.HasResult,
		Result:         ev.Result,
		Preview:        ev.Preview,
		Truncated:      ev.Truncated,
		IsNull:         ev.IsNull,
		IsUndefined:    ev.IsUndefined,
		Logs:           ev.Logs,
		LogsTruncated:  ev.LogsTruncated,
		LogsDropped:    ev.LogsDropped,
		StatePartial:   ev.StatePartial,
		SessionClosed:  ev.SessionClosed,
		SessionRebuilt: ev.SessionRebuilt,
		VMGeneration:   ev.VMGeneration,
		Unconfirmed:    ev.Unconfirmed,
	}
	if bg != nil {
		outcome.BackgroundLogs = bg.Entries
		outcome.BackgroundLogsTruncated = bg.Truncated
		outcome.BackgroundLogsDropped = bg.Dropped
	}
	if errKey, ok := errorSignature(ev); ok {
		outcome.ErrorKind = errKey.Kind
		outcome.ErrorMessage = errKey.Message
	}
	sig := guardCallSignature{
		ToolName: toolName,
		Code:     normalizeGuardCode(code),
		Inputs:   canonicalInputsKey(inputs),
		Outcome:  outcome,
	}
	raw, err := json.Marshal(sig)
	if err != nil {
		return fmt.Sprintf("%#v", sig)
	}
	return string(raw)
}

// loopGuard tracks per-RunTurn deterministic repetition streaks and emits
// at most one warn-only reminder per unbroken streak.
type loopGuard struct {
	lastCallKey string
	callStreak  int
	callWarned  bool

	lastErrKey guardErrorKey
	hasLastErr bool
	errStreak  int
	errWarned  bool
}

func newLoopGuard() *loopGuard {
	return &loopGuard{}
}

// Observe records one tool call outcome and returns a LoopGuardEvent when a
// deterministic repetition threshold (3 consecutive calls) is newly reached.
func (g *loopGuard) Observe(
	toolName string,
	callID string,
	hasValidCode bool,
	code string,
	inputs map[string]any,
	ev ToolCallResultEvent,
	bg *BackgroundLogsEvent,
) (*LoopGuardEvent, bool) {
	if !hasValidCode {
		g.lastCallKey = ""
		g.callStreak = 0
		g.callWarned = false
	} else {
		callKey := makeCallKey(toolName, code, inputs, ev, bg)
		if callKey == g.lastCallKey {
			g.callStreak++
		} else {
			g.lastCallKey = callKey
			g.callStreak = 1
			g.callWarned = false
		}
	}

	if errKey, ok := errorSignature(ev); ok {
		if g.hasLastErr && errKey == g.lastErrKey {
			g.errStreak++
		} else {
			g.lastErrKey = errKey
			g.hasLastErr = true
			g.errStreak = 1
			g.errWarned = false
		}
	} else {
		g.lastErrKey = guardErrorKey{}
		g.hasLastErr = false
		g.errStreak = 0
		g.errWarned = false
	}

	errTriggered := g.errStreak >= loopGuardThreshold && !g.errWarned
	callTriggered := g.callStreak >= loopGuardThreshold && !g.callWarned

	if errTriggered {
		g.errWarned = true
		if g.callStreak >= loopGuardThreshold {
			g.callWarned = true
		}
		errDesc := g.lastErrKey.Kind
		if errDesc == "" {
			errDesc = "error"
		}
		return &LoopGuardEvent{
			Reason:    LoopGuardRepeatedError,
			Count:     g.errStreak,
			CallID:    callID,
			ToolName:  toolName,
			ErrorKind: g.lastErrKey.Kind,
			Message: fmt.Sprintf(
				"Loop guard: the same error (%s) has occurred %d times in a row. Stop repeating the failing pattern, inspect the cause, try a different approach, or report what is blocking progress.",
				errDesc, g.errStreak,
			),
		}, true
	}

	// Suppress a secondary repeated_call alert while already inside an warned
	// unbroken error streak so consecutive calls never spam two alerts back-to-back.
	if callTriggered && !g.errWarned {
		g.callWarned = true
		return &LoopGuardEvent{
			Reason:   LoopGuardRepeatedCall,
			Count:    g.callStreak,
			CallID:   callID,
			ToolName: toolName,
			Message: fmt.Sprintf(
				"Loop guard: the same code and inputs have produced an unchanged result %d times in a row. Change your approach, adjust inputs or logic, inspect existing window variables, or wrap up your answer.",
				g.callStreak,
			),
		}, true
	}

	return nil, false
}

// isDataSourceTruncated reports whether a tool result value carries explicit
// data-source truncation markers (fs.read, exec.run, or downstream MCP),
// distinct from output-budget truncation performed at the feedback boundary.
func isDataSourceTruncated(val any) bool {
	switch v := val.(type) {
	case map[string]any:
		for _, key := range []string{"truncated", "stdoutTruncated", "stderrTruncated", "stdout_truncated", "stderr_truncated"} {
			if b, ok := v[key].(bool); ok && b {
				return true
			}
		}
		return false
	case string:
		// Downstream MCP all-text cap appends "\n...[truncated]" (distinct from
		// mode's "... [truncated]" output-budget suffix).
		if strings.HasSuffix(v, "\n...[truncated]") {
			return true
		}
		trimmed := strings.TrimSpace(v)
		// Preview strings of source-truncated objects where the boolean flag
		// appears as the leading property before any truncated body.
		for _, prefix := range []string{
			`{"truncated":true`,
			`{ truncated: true`,
			`{"stdoutTruncated":true`,
			`{ stdoutTruncated: true`,
			`{"stderrTruncated":true`,
			`{ stderrTruncated: true`,
		} {
			if strings.HasPrefix(trimmed, prefix) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// buildResultTruncationHint returns an explicit _<index> slicing hint ONLY when
// the turn completed cleanly in a live VM, its output was truncated by the
// feedback budget (including mode's Preview+Truncated output truncation), the
// result itself is not data-source truncated, and the complete untruncated value
// is genuinely retained in _<index>.
func buildResultTruncationHint(ev ToolCallResultEvent) string {
	if !ev.Truncated {
		return ""
	}
	if ev.IsError || ev.Status != StatusCompleted {
		return ""
	}
	if ev.SessionClosed || ev.SessionRebuilt {
		return ""
	}
	if ev.Index <= 0 || !ev.HasResult || ev.IsUndefined || ev.IsNull {
		return ""
	}
	if isDataSourceTruncated(ev.Result) {
		return ""
	}
	if ev.VMGeneration > 0 {
		return fmt.Sprintf(
			"Output was truncated to fit the feedback budget; the full untruncated value is retained in _%d (vm_generation %d). Slice or filter _%d directly instead of re-fetching.",
			ev.Index, ev.VMGeneration, ev.Index,
		)
	}
	return fmt.Sprintf(
		"Output was truncated to fit the feedback budget; the full untruncated value is retained in _%d. Slice or filter _%d directly instead of re-fetching.",
		ev.Index, ev.Index,
	)
}

func appendNotice(base, extra string) string {
	base = strings.TrimSpace(base)
	extra = strings.TrimSpace(extra)
	switch {
	case base == "":
		return extra
	case extra == "":
		return base
	default:
		return base + " " + extra
	}
}
