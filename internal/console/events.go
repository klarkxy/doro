package console

import (
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/receipts"
)

// WindowEventType discriminates structured events from human and Agent turns.
type WindowEventType string

const (
	EventInput                 WindowEventType = "input"
	EventTextDelta             WindowEventType = "text_delta"
	EventThinkingDelta         WindowEventType = "thinking_delta"
	EventToolCallStart         WindowEventType = "tool_call_start"
	EventToolCallResult        WindowEventType = "tool_call_result"
	EventBackgroundLogs        WindowEventType = "background_logs"
	EventPermissionRequest     WindowEventType = "permission_request"
	EventPermissionReply       WindowEventType = "permission_reply"
	EventActionApprovalRequest WindowEventType = "action_approval_request"
	EventActionApprovalReply   WindowEventType = "action_approval_reply"
	EventLimitReminder         WindowEventType = "limit_reminder"
	EventContextPruned         WindowEventType = "context_pruned"
	EventLoopGuard             WindowEventType = "loop_guard"
	EventStreamRetry           WindowEventType = "stream_retry"
	EventUsage                 WindowEventType = "usage"
	EventAskPrompt             WindowEventType = "ask_prompt"
	EventView                  WindowEventType = "view"
	EventTurnEnd               WindowEventType = "turn_end"
	EventSystemNotice          WindowEventType = "system_notice"
)

// ActorKind explicitly classifies the participant kind on an event or projected
// record. The zero value (ActorUnknown) is reserved for legacy records missing
// source metadata so frontends degrade neutrally without guessing from focus.
type ActorKind string

const (
	ActorUnknown ActorKind = ""
	ActorHuman   ActorKind = "human"
	ActorAgent   ActorKind = "agent"
	ActorSystem  ActorKind = "system"
)

// ViewEvent carries optional structured Deep View display or form metadata
// emitted by show_view / ask_view or rich execution results.
type ViewEvent struct {
	RequestID string `json:"request_id,omitempty"`
	CallID    string `json:"call_id,omitempty"`
	Title     string `json:"title,omitempty"`
	Kind      string `json:"kind,omitempty"` // "display", "form", or "result_card"
	Blocking  bool   `json:"blocking,omitempty"`
	Status    string `json:"status,omitempty"` // "shown", "waiting", "submitted", "cancelled", "timed_out", "readonly"
	Summary   string `json:"summary,omitempty"`
	View      any    `json:"view,omitempty"`
}

// WindowEvent carries structured data before any text or widget rendering.
type WindowEvent struct {
	Submission SubmissionID    `json:"-"` // frontend routing only, not part of CLI JSON
	Type       WindowEventType `json:"type"`
	Seq        int64           `json:"seq,omitempty"`
	Timestamp  time.Time       `json:"timestamp,omitempty"`
	Actor      string          `json:"actor,omitempty"`
	FloorDepth int             `json:"floor_depth,omitempty"`
	TurnIndex  int             `json:"turn_index,omitempty"`
	ShowIndex  int             `json:"show_index,omitempty"`
	Step       int             `json:"step,omitempty"`

	// Input / code submission fields (used by EventInput and EventToolCallStart).
	Code          string `json:"code,omitempty"`
	IsHuman       bool   `json:"is_human,omitempty"`
	IsCommentOnly bool   `json:"is_comment_only,omitempty"`
	AlreadyEchoed bool   `json:"already_echoed,omitempty"`

	// Streaming text / private thinking fields.
	Text     string `json:"text,omitempty"`
	Thinking string `json:"thinking,omitempty"`

	// Structured ACP-aligned payloads reused directly from internal/agent.
	ToolCall              *agent.ToolCallStartEvent     `json:"tool_call,omitempty"`
	ToolResult            *agent.ToolCallResultEvent    `json:"tool_result,omitempty"`
	BackgroundLogs        *agent.BackgroundLogsEvent    `json:"background_logs,omitempty"`
	PermissionRequest     *agent.PermissionRequestEvent `json:"permission_request,omitempty"`
	PermissionReply       *agent.PermissionReplyEvent   `json:"permission_reply,omitempty"`
	ActionApprovalRequest *ActionApprovalRequestEvent   `json:"action_approval_request,omitempty"`
	ActionApprovalReply   *ActionApprovalReplyEvent     `json:"action_approval_reply,omitempty"`
	LimitReminder         *agent.LimitReminderEvent     `json:"limit_reminder,omitempty"`
	ContextPruned         *agent.ContextPrunedEvent     `json:"context_pruned,omitempty"`
	LoopGuard             *agent.LoopGuardEvent         `json:"loop_guard,omitempty"`
	StreamRetry           *agent.StreamRetryEvent       `json:"stream_retry,omitempty"`
	Usage                 *agent.UsageEvent             `json:"usage,omitempty"`
	TurnEnd               *agent.TurnEndEvent           `json:"turn_end,omitempty"`

	// Receipts carries bounded, redacted host action receipts for this turn (#419).
	Receipts *receipts.TurnSummary `json:"receipts,omitempty"`
	// FileDiffs carries bounded, redacted current-turn file diffs (#410).
	FileDiffs []filediff.FileDiff `json:"file_diffs,omitempty"`

	// SourceCode optionally provides the turn source for error caret excerpts.
	SourceCode string `json:"source_code,omitempty"`
	// Duration optionally supplies elapsed turn wall-clock time for the Agent summary line.
	Duration time.Duration `json:"duration,omitempty"`

	// Optional explicit attribution and causal correlation fields (#448).
	// All fields are omitempty so minimal CLI JSON output and legacy records
	// stay strictly backward-compatible.
	SessionID     string    `json:"session_id,omitempty"`
	VMGeneration  int       `json:"vm_generation,omitempty"`
	EventID       string    `json:"event_id,omitempty"`
	ParentEventID string    `json:"parent_event_id,omitempty"`
	CallID        string    `json:"call_id,omitempty"`
	TurnSeq       int64     `json:"turn_seq,omitempty"`
	ParentTurnSeq int64     `json:"parent_turn_seq,omitempty"`
	FloorFrameID  uint64    `json:"floor_frame_id,omitempty"`
	ActorKind     ActorKind `json:"actor_kind,omitempty"`
	Detached      bool      `json:"detached,omitempty"`

	// AskPrompt carries nested user.ask() prompt metadata.
	AskPrompt *AskPromptEvent `json:"ask_prompt,omitempty"`
	// View carries optional structured Deep View display/form metadata.
	View *ViewEvent `json:"view,omitempty"`
	// Notice carries system/lifecycle messages for EventSystemNotice.
	Notice string `json:"notice,omitempty"`
}

// AskPromptEvent announces a nested `user.ask(question, { secret })` prompt.
// When Secret is true, frontends MUST capture the answer via a non-echoing
// protected channel and NEVER echo or persist the plaintext value into
// scrollback, transcripts, or PublicRecord.
type AskPromptEvent struct {
	FromActor string `json:"from_actor,omitempty"`
	Question  string `json:"question,omitempty"`
	Secret    bool   `json:"secret,omitempty"`
}

// ActionApprovalRequestEvent carries a dispatch-time per-action confirmation
// prompt (#411) for TUI and Desktop GUI frontends. All fields are already
// redacted and bounded; SecretEnvNames carries variable names only.
type ActionApprovalRequestEvent struct {
	Action approval.Action `json:"action"`
}

// ActionApprovalReplyEvent records the single-use user decision for a
// dispatch-time ActionApprovalRequestEvent (#411).
type ActionApprovalReplyEvent struct {
	RequestID string            `json:"request_id"`
	Decision  approval.Decision `json:"decision"`
	Reason    string            `json:"reason,omitempty"`
}

// FromAgentEvent adapts an internal/agent.Event into a WindowEvent at actor and floorDepth.
func FromAgentEvent(actor string, floorDepth int, ev agent.Event) WindowEvent {
	if actor == "" {
		actor = "doro"
	}
	we := WindowEvent{
		Seq:               ev.Seq,
		Timestamp:         ev.Timestamp,
		Actor:             actor,
		ActorKind:         ActorAgent,
		FloorDepth:        floorDepth,
		Step:              ev.Step,
		Text:              ev.Text,
		Thinking:          ev.Thinking,
		ToolCall:          ev.ToolCall,
		ToolResult:        ev.ToolResult,
		BackgroundLogs:    ev.BackgroundLogs,
		PermissionRequest: ev.PermissionRequest,
		PermissionReply:   ev.PermissionReply,
		LimitReminder:     ev.LimitReminder,
		ContextPruned:     ev.ContextPruned,
		LoopGuard:         ev.LoopGuard,
		StreamRetry:       ev.StreamRetry,
		Usage:             ev.Usage,
		TurnEnd:           ev.TurnEnd,
	}
	switch ev.Type {
	case agent.EventTextDelta:
		we.Type = EventTextDelta
	case agent.EventThinkingDelta:
		we.Type = EventThinkingDelta
	case agent.EventToolCallStart:
		we.Type = EventToolCallStart
		if ev.ToolCall != nil {
			we.Code = ev.ToolCall.Code
			we.CallID = ev.ToolCall.CallID
		}
	case agent.EventToolCallResult:
		we.Type = EventToolCallResult
		if ev.ToolResult != nil {
			we.CallID = ev.ToolResult.CallID
			if ev.ToolResult.VMGeneration > 0 {
				we.VMGeneration = ev.ToolResult.VMGeneration
			}
			if ev.ToolResult.Receipts != nil {
				we.Receipts = ev.ToolResult.Receipts
			}
		}
	case agent.EventBackgroundLogs:
		we.Type = EventBackgroundLogs
		if ev.BackgroundLogs != nil {
			we.CallID = ev.BackgroundLogs.CallID
		}
		if we.CallID == "" {
			we.Detached = true
		}
	case agent.EventPermissionRequest:
		we.Type = EventPermissionRequest
		if ev.PermissionRequest != nil {
			we.CallID = ev.PermissionRequest.CallID
		}
	case agent.EventPermissionReply:
		we.Type = EventPermissionReply
		if ev.PermissionReply != nil {
			we.CallID = ev.PermissionReply.CallID
		}
	case agent.EventLimitReminder:
		we.Type = EventLimitReminder
	case agent.EventContextPruned:
		we.Type = EventContextPruned
	case agent.EventLoopGuard:
		we.Type = EventLoopGuard
		if ev.LoopGuard != nil {
			we.CallID = ev.LoopGuard.CallID
		}
	case agent.EventStreamRetry:
		we.Type = EventStreamRetry
	case agent.EventUsage:
		we.Type = EventUsage
	case agent.EventTurnEnd:
		we.Type = EventTurnEnd
	default:
		we.Type = WindowEventType(ev.Type)
	}
	return we
}
