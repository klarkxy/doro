package agent

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/mode"
)

// EventType discriminates ACP-shaped agent loop events consumed by line mode,
// --json output, ACP servers, TUI, and host embedders.
type EventType string

const (
	// EventTextDelta streams assistant text chunks (ACP: session/update agent_message_chunk).
	EventTextDelta EventType = "text_delta"
	// EventThinkingDelta streams assistant reasoning chunks (ACP: session/update agent_thought_chunk).
	EventThinkingDelta EventType = "thinking_delta"
	// EventToolCallStart announces a validated tool invocation (ACP: session/update tool_call).
	EventToolCallStart EventType = "tool_call_start"
	// EventToolCallResult reports tool execution outcome (ACP: session/update tool_call_update).
	EventToolCallResult EventType = "tool_call_result"
	// EventBackgroundLogs reports asynchronous runtime logs buffered between turns (doro extension).
	EventBackgroundLogs EventType = "background_logs"
	// EventPermissionRequest asks the host for single-use approval (ACP: session/request_permission).
	EventPermissionRequest EventType = "permission_request"
	// EventPermissionReply records the host approval/denial decision (ACP: request_permission response).
	EventPermissionReply EventType = "permission_reply"
	// EventLimitReminder reports a unified convergence reminder (step_limit, time_limit, token_limit, context_limit) or final-step wrap-up (doro extension).
	EventLimitReminder EventType = "limit_reminder"
	// EventContextPruned reports a batch pruning pass of removable historical thinking blocks (doro extension).
	EventContextPruned EventType = "context_pruned"
	// EventLoopGuard reports a deterministic repetitive-loop warning without terminating the turn (doro extension).
	EventLoopGuard EventType = "loop_guard"
	// EventStreamRetry reports a bounded backoff retry after a transient model stream error (doro extension).
	EventStreamRetry EventType = "stream_retry"
	// EventOutputValidationFailed reports local JSON Schema validation failure on a final answer (doro extension).
	EventOutputValidationFailed EventType = "output_validation_failed"
	// EventUsage reports actual model name and nullable provider token usage (doro extension).
	EventUsage EventType = "usage"
	// EventTurnEnd signals loop completion or control handoff (ACP: session/prompt response).
	EventTurnEnd EventType = "turn_end"
)

// StopReason explains why RunTurn ended or handed control back to the host.
type StopReason string

const (
	StopCompleted           StopReason = "completed"
	StopMaxTurns            StopReason = "max_turns"
	StopBudgetExhausted     StopReason = "budget_exhausted"
	StopCanceled            StopReason = "canceled"
	StopStreamError         StopReason = "stream_error"
	StopPendingVerification StopReason = "pending_verification"
	StopPermissionDenied    StopReason = "permission_denied"
)

// OutcomeCategory is the normalized machine-readable result or error category
// exposed on TurnEndEvent / TurnResult and headless CLI --json streams.
// Agent loop runs map StopReason + cause (including ErrContextLimitExceeded and
// ErrOutputValidationFailed) into agent-level categories; CLI-only categories
// (config_error, output_write_error) are assigned at the CLI boundary without
// polluting agent.StopReason.
type OutcomeCategory string

const (
	OutcomeCompleted           OutcomeCategory = "completed"
	OutcomeConfigError         OutcomeCategory = "config_error"
	OutcomeStreamError         OutcomeCategory = "stream_error"
	OutcomeBudgetExhausted     OutcomeCategory = "budget_exhausted"
	OutcomeContextLimit        OutcomeCategory = "context_limit"
	OutcomeOutputInvalid       OutcomeCategory = "output_invalid"
	OutcomeOutputWriteError    OutcomeCategory = "output_write_error"
	OutcomePermissionDenied    OutcomeCategory = "permission_denied"
	OutcomePendingVerification OutcomeCategory = "pending_verification"
	OutcomeCanceled            OutcomeCategory = "canceled"
)

// OutcomeForTurn derives the canonical machine-readable OutcomeCategory from a
// RunTurn StopReason and optional underlying error.
func OutcomeForTurn(stop StopReason, cause error) OutcomeCategory {
	if errors.Is(cause, ErrOutputValidationFailed) {
		return OutcomeOutputInvalid
	}
	if errors.Is(cause, ErrContextLimitExceeded) {
		return OutcomeContextLimit
	}
	switch stop {
	case StopCompleted:
		return OutcomeCompleted
	case StopStreamError:
		return OutcomeStreamError
	case StopBudgetExhausted, StopMaxTurns:
		return OutcomeBudgetExhausted
	case StopPermissionDenied:
		return OutcomePermissionDenied
	case StopPendingVerification:
		return OutcomePendingVerification
	case StopCanceled:
		return OutcomeCanceled
	default:
		return OutcomeStreamError
	}
}

// Event is a single JSON-serializable agent loop event shaped for ACP mapping.
type Event struct {
	Type                   EventType                    `json:"type"`
	Seq                    int64                        `json:"seq"`
	Timestamp              time.Time                    `json:"timestamp"`
	Step                   int                          `json:"step,omitempty"`
	Text                   string                       `json:"text,omitempty"`
	Thinking               string                       `json:"thinking,omitempty"`
	ToolCall               *ToolCallStartEvent          `json:"tool_call,omitempty"`
	ToolResult             *ToolCallResultEvent         `json:"tool_result,omitempty"`
	BackgroundLogs         *BackgroundLogsEvent         `json:"background_logs,omitempty"`
	PermissionRequest      *PermissionRequestEvent      `json:"permission_request,omitempty"`
	PermissionReply        *PermissionReplyEvent        `json:"permission_reply,omitempty"`
	LimitReminder          *LimitReminderEvent          `json:"limit_reminder,omitempty"`
	ContextPruned          *ContextPrunedEvent          `json:"context_pruned,omitempty"`
	LoopGuard              *LoopGuardEvent              `json:"loop_guard,omitempty"`
	StreamRetry            *StreamRetryEvent            `json:"stream_retry,omitempty"`
	OutputValidationFailed *OutputValidationFailedEvent `json:"output_validation_failed,omitempty"`
	Usage                  *UsageEvent                  `json:"usage,omitempty"`
	TurnEnd                *TurnEndEvent                `json:"turn_end,omitempty"`
}

// ToolCallStartEvent carries validated single-tool invocation inputs.
type ToolCallStartEvent struct {
	CallID       string          `json:"call_id"`
	ToolName     string          `json:"tool_name"`
	Code         string          `json:"code"`
	Inputs       map[string]any  `json:"inputs,omitempty"`
	RawArguments json.RawMessage `json:"raw_arguments,omitempty"`
}

// BackgroundWarnings retains the originating turn of each late host result.
// A receipt here says nothing about truncation of the collecting turn.
type BackgroundWarnings struct {
	BackgroundSourceWarnings        []mode.BackgroundSourceWarning `json:"background_source_warnings,omitempty"`
	BackgroundSourceWarningsDropped int                            `json:"background_source_warnings_dropped,omitempty"`
}

func BackgroundWarningsFrom(res mode.Result) BackgroundWarnings {
	return BackgroundWarnings{
		BackgroundSourceWarnings:        res.BackgroundSourceWarnings,
		BackgroundSourceWarningsDropped: res.BackgroundSourceWarningsDropped,
	}
}

// ToolCallResultEvent carries structured execution results for a tool call.
type ToolCallResultEvent struct {
	BackgroundWarnings
	CallID         string                `json:"call_id"`
	ToolName       string                `json:"tool_name"`
	Index          int64                 `json:"index,omitempty"`
	VMGeneration   int                   `json:"vm_generation,omitempty"`
	Status         string                `json:"status"`
	IsError        bool                  `json:"is_error,omitempty"`
	HasResult      bool                  `json:"has_result"`
	Result         any                   `json:"result,omitempty"`
	Preview        bool                  `json:"preview,omitempty"`
	Truncated      bool                  `json:"truncated,omitempty"`
	IsNull         bool                  `json:"is_null,omitempty"`
	IsUndefined    bool                  `json:"is_undefined,omitempty"`
	Logs           []mode.LogEntry       `json:"logs,omitempty"`
	LogsTruncated  bool                  `json:"logs_truncated,omitempty"`
	LogsDropped    int                   `json:"logs_dropped,omitempty"`
	Error          *ToolError            `json:"error,omitempty"`
	StatePartial   bool                  `json:"state_partial,omitempty"`
	SessionClosed  bool                  `json:"session_closed,omitempty"`
	SessionRebuilt bool                  `json:"session_rebuilt,omitempty"`
	Notice         string                `json:"notice,omitempty"`
	Unconfirmed    bool                  `json:"unconfirmed,omitempty"`
	Receipts       *receipts.TurnSummary `json:"receipts,omitempty"`
}

// BackgroundLogsEvent carries background timer logs or unhandled promise rejections.
type BackgroundLogsEvent struct {
	CallID    string          `json:"call_id,omitempty"`
	Entries   []mode.LogEntry `json:"entries"`
	Truncated bool            `json:"truncated,omitempty"`
	Dropped   int             `json:"dropped,omitempty"`
}

// PermissionRequestEvent requests a single-use approval from the host.
type PermissionRequestEvent struct {
	RequestID  string         `json:"request_id"`
	CallID     string         `json:"call_id"`
	ToolName   string         `json:"tool_name"`
	Capability string         `json:"capability,omitempty"`
	Reason     string         `json:"reason,omitempty"`
	Code       string         `json:"code,omitempty"`
	Inputs     map[string]any `json:"inputs,omitempty"`
}

// PermissionReplyEvent records a host permission decision.
// Scope is always "once": a single loop run cannot grant future/persistent permissions.
type PermissionReplyEvent struct {
	RequestID string             `json:"request_id"`
	CallID    string             `json:"call_id"`
	Decision  PermissionDecision `json:"decision"`
	Reason    string             `json:"reason,omitempty"`
	Scope     string             `json:"scope"`
}

const (
	// LimitReminderReasonStepLimit identifies near-MaxSteps convergence reminders.
	LimitReminderReasonStepLimit = "step_limit"
	// LimitReminderReasonTimeLimit identifies near-MaxDuration wrap-up/final reminders.
	LimitReminderReasonTimeLimit = "time_limit"
	// LimitReminderReasonTokenLimit identifies near-MaxTotalTokens convergence reminders.
	LimitReminderReasonTokenLimit = "token_limit"
	// LimitReminderReasonContextLimit identifies high context-window occupancy reminders (>= 90% after pruning).
	LimitReminderReasonContextLimit = "context_limit"
)

// LimitReminderEvent records a unified convergence reminder (step_limit,
// time_limit, token_limit, context_limit) or final-step wrap-up. When multiple
// limits trigger on the same step, they are merged into a single event using
// the strictest convergence policy (e.g., if any trigger enters its final-answer
// window, FinalStep and ToolsDisabled are true).
type LimitReminderEvent struct {
	Reason              string           `json:"reason,omitempty"`
	Reasons             []string         `json:"reasons,omitempty"`
	Step                int              `json:"step"`
	MaxSteps            int              `json:"max_steps,omitempty"`
	RemainingSteps      int              `json:"remaining_steps,omitempty"`
	MaxDurationMs       int64            `json:"max_duration_ms,omitempty"`
	RemainingDurationMs *int64           `json:"remaining_duration_ms,omitempty"`
	MaxTotalTokens      int64            `json:"max_total_tokens,omitempty"`
	UsedTokens          int64            `json:"used_tokens,omitempty"`
	RemainingTokens     *int64           `json:"remaining_tokens,omitempty"`
	UsageCoverage       *UsageCoverage   `json:"usage_coverage,omitempty"`
	ContextOccupancy    *ContextEstimate `json:"context_occupancy,omitempty"`
	FinalStep           bool             `json:"final_step,omitempty"`
	ToolsDisabled       bool             `json:"tools_disabled,omitempty"`
	Message             string           `json:"message"`
}

// UsageCoverageStatus reports whether completed model steps supplied token usage.
type UsageCoverageStatus string

const (
	// UsageCoverageNone means no completed step reported token usage.
	UsageCoverageNone UsageCoverageStatus = "none"
	// UsageCoveragePartial means some, but not all, completed steps reported token usage.
	UsageCoveragePartial UsageCoverageStatus = "partial"
	// UsageCoverageComplete means every completed step reported token usage.
	UsageCoverageComplete UsageCoverageStatus = "complete"
)

// UsageCoverage summarizes provider token usage reporting completeness across
// completed LLM steps in a turn.
type UsageCoverage struct {
	ReportedSteps int                 `json:"reported_steps"`
	TotalSteps    int                 `json:"total_steps"`
	Status        UsageCoverageStatus `json:"status"`
}

// ContextPrunedEvent records a Thinking Pruner batch cleanup of removable
// historical reasoning blocks. Estimated token fields are omitted when
// occupancy cannot be reliably estimated.
type ContextPrunedEvent struct {
	Step                  int                 `json:"step"`
	RemovedBlocks         int                 `json:"removed_blocks"`
	EstimatedTokensBefore *int64              `json:"estimated_tokens_before,omitempty"`
	EstimatedTokensAfter  *int64              `json:"estimated_tokens_after,omitempty"`
	ContextWindow         int                 `json:"context_window,omitempty"`
	AvailableWindow       int                 `json:"available_window,omitempty"`
	Source                OccupancySource     `json:"source"`
	Confidence            OccupancyConfidence `json:"confidence,omitempty"`
}

// LoopGuardReason identifies which deterministic loop condition fired.
type LoopGuardReason string

const (
	// LoopGuardRepeatedCall indicates 3+ consecutive identical normalized code+inputs calls with unchanged results.
	LoopGuardRepeatedCall LoopGuardReason = "repeated_call"
	// LoopGuardRepeatedError indicates 3+ consecutive identical error kind+message outcomes.
	LoopGuardRepeatedError LoopGuardReason = "repeated_error"
)

// LoopGuardEvent records a warn-only deterministic repetition reminder emitted
// without terminating the turn.
type LoopGuardEvent struct {
	Reason    LoopGuardReason `json:"reason"`
	Count     int             `json:"count"`
	CallID    string          `json:"call_id,omitempty"`
	ToolName  string          `json:"tool_name,omitempty"`
	ErrorKind string          `json:"error_kind,omitempty"`
	Message   string          `json:"message"`
}

// StreamRetryEvent records a bounded retry attempt after a transient model stream error.
// When HadPartialOutput is true, prior text_delta/thinking_delta events emitted
// for the same Step were discarded from the turn transcript and consumers
// buffering per-step output should reset that step's buffer before the retry.
type StreamRetryEvent struct {
	Attempt          int           `json:"attempt"`
	MaxRetries       int           `json:"max_retries"`
	DelayMs          int64         `json:"delay_ms"`
	ErrorKind        llm.ErrorKind `json:"error_kind,omitempty"`
	Error            string        `json:"error"`
	HadPartialOutput bool          `json:"had_partial_output,omitempty"`
}

// OutputValidationFailedEvent records a local JSON Schema validation failure
// on the model's final answer and whether a single tool-disabled repair turn
// will be attempted within remaining turn budgets.
type OutputValidationFailedEvent struct {
	Attempt    int    `json:"attempt"`
	Error      string `json:"error"`
	WillRepair bool   `json:"will_repair"`
	SkipReason string `json:"skip_reason,omitempty"`
}

// UsageEvent reports model identity and nullable token metrics from the provider.
type UsageEvent struct {
	Model string    `json:"model,omitempty"`
	Usage llm.Usage `json:"usage"`
}

// TurnEndEvent concludes a RunTurn invocation with a normalized StopReason,
// machine-readable Outcome/ErrorCategory, elapsed duration, and nullable usage.
type TurnEndEvent struct {
	StopReason    StopReason      `json:"stop_reason,omitempty"`
	Outcome       OutcomeCategory `json:"outcome,omitempty"`
	ErrorCategory OutcomeCategory `json:"error_category,omitempty"`
	FinalText     string          `json:"final_text,omitempty"`
	Model         string          `json:"model,omitempty"`
	Steps         int             `json:"steps"`
	ToolCalls     int             `json:"tool_calls"`
	DurationMs    int64           `json:"duration_ms"`
	SessionClosed bool            `json:"session_closed,omitempty"`
	Notice        string          `json:"notice,omitempty"`
	Error         string          `json:"error,omitempty"`
	Usage         *llm.Usage      `json:"usage,omitempty"`
	UsageCoverage *UsageCoverage  `json:"usage_coverage,omitempty"`
}
