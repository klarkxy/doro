package console

import (
	"time"

	"github.com/klarkxy/doro/internal/agent"
)

// WindowEventType discriminates structured events from human and Agent turns.
type WindowEventType string

const (
	EventInput             WindowEventType = "input"
	EventTextDelta         WindowEventType = "text_delta"
	EventThinkingDelta     WindowEventType = "thinking_delta"
	EventToolCallStart     WindowEventType = "tool_call_start"
	EventToolCallResult    WindowEventType = "tool_call_result"
	EventBackgroundLogs    WindowEventType = "background_logs"
	EventPermissionRequest WindowEventType = "permission_request"
	EventPermissionReply   WindowEventType = "permission_reply"
	EventLimitReminder     WindowEventType = "limit_reminder"
	EventContextPruned     WindowEventType = "context_pruned"
	EventLoopGuard         WindowEventType = "loop_guard"
	EventStreamRetry       WindowEventType = "stream_retry"
	EventUsage             WindowEventType = "usage"
	EventAskPrompt         WindowEventType = "ask_prompt"
	EventTurnEnd           WindowEventType = "turn_end"
	EventSystemNotice      WindowEventType = "system_notice"
)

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
	ToolCall          *agent.ToolCallStartEvent     `json:"tool_call,omitempty"`
	ToolResult        *agent.ToolCallResultEvent    `json:"tool_result,omitempty"`
	BackgroundLogs    *agent.BackgroundLogsEvent    `json:"background_logs,omitempty"`
	PermissionRequest *agent.PermissionRequestEvent `json:"permission_request,omitempty"`
	PermissionReply   *agent.PermissionReplyEvent   `json:"permission_reply,omitempty"`
	LimitReminder     *agent.LimitReminderEvent     `json:"limit_reminder,omitempty"`
	ContextPruned     *agent.ContextPrunedEvent     `json:"context_pruned,omitempty"`
	LoopGuard         *agent.LoopGuardEvent         `json:"loop_guard,omitempty"`
	StreamRetry       *agent.StreamRetryEvent       `json:"stream_retry,omitempty"`
	Usage             *agent.UsageEvent             `json:"usage,omitempty"`
	TurnEnd           *agent.TurnEndEvent           `json:"turn_end,omitempty"`

	// SourceCode optionally provides the turn source for error caret excerpts.
	SourceCode string `json:"source_code,omitempty"`
	// Duration optionally supplies elapsed turn wall-clock time for the Agent summary line.
	Duration time.Duration `json:"duration,omitempty"`

	// AskPrompt carries nested user.ask() prompt metadata.
	AskPrompt *AskPromptEvent `json:"ask_prompt,omitempty"`
	// Notice carries system/lifecycle messages for EventSystemNotice.
	Notice string `json:"notice,omitempty"`
}

// AskPromptEvent announces a nested `user.ask(question, { secret })` prompt.
type AskPromptEvent struct {
	FromActor string `json:"from_actor,omitempty"`
	Question  string `json:"question,omitempty"`
	Secret    bool   `json:"secret,omitempty"`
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
		}
	case agent.EventToolCallResult:
		we.Type = EventToolCallResult
	case agent.EventBackgroundLogs:
		we.Type = EventBackgroundLogs
	case agent.EventPermissionRequest:
		we.Type = EventPermissionRequest
	case agent.EventPermissionReply:
		we.Type = EventPermissionReply
	case agent.EventLimitReminder:
		we.Type = EventLimitReminder
	case agent.EventContextPruned:
		we.Type = EventContextPruned
	case agent.EventLoopGuard:
		we.Type = EventLoopGuard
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
