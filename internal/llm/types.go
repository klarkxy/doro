package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// Role identifies the sender of a conversation message.
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// Message represents a single turn or tool result in a model conversation.
type Message struct {
	Role       Role        `json:"role"`
	Content    string      `json:"content,omitempty"`
	ToolCalls  []ToolCall  `json:"tool_calls,omitempty"`
	ToolResult *ToolResult `json:"tool_result,omitempty"`
}

// TextMessage constructs a plain-text message for the given role.
func TextMessage(role Role, content string) Message {
	return Message{
		Role:    role,
		Content: content,
	}
}

// ToolResultMessage constructs a RoleTool message carrying a tool execution result.
func ToolResultMessage(callID, name, content string, isError bool) Message {
	return Message{
		Role: RoleTool,
		ToolResult: &ToolResult{
			ToolCallID: callID,
			Name:       name,
			Content:    content,
			IsError:    isError,
		},
	}
}

// ToolDef describes a callable tool exposed to the model.
type ToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// ToolCall represents a fully assembled and JSON-validated tool invocation.
type ToolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// ToolResult represents the output returned to the model for a previous ToolCall.
type ToolResult struct {
	ToolCallID string `json:"tool_call_id"`
	Name       string `json:"name,omitempty"`
	Content    string `json:"content"`
	IsError    bool   `json:"is_error,omitempty"`
}

// Request defines a model streaming invocation.
type Request struct {
	Model         string            `json:"model,omitempty"`
	System        string            `json:"system,omitempty"`
	Messages      []Message         `json:"messages"`
	Tools         []ToolDef         `json:"tools,omitempty"`
	MaxTokens     int               `json:"max_tokens,omitempty"`
	Temperature   *float64          `json:"temperature,omitempty"`
	StopSequences []string          `json:"stop_sequences,omitempty"`
	Metadata      map[string]string `json:"metadata,omitempty"`
}

// Usage captures token accounting reported by the model provider.
// Fields are nullable pointers so omitted provider metrics remain nil rather
// than being fabricated or filled with zero.
type Usage struct {
	InputTokens      *int64 `json:"input_tokens,omitempty"`
	OutputTokens     *int64 `json:"output_tokens,omitempty"`
	CacheReadTokens  *int64 `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens *int64 `json:"cache_write_tokens,omitempty"`
	TotalTokens      *int64 `json:"total_tokens,omitempty"`
}

// IsEmpty reports whether all usage metrics are absent (nil).
func (u Usage) IsEmpty() bool {
	return u.InputTokens == nil &&
		u.OutputTokens == nil &&
		u.CacheReadTokens == nil &&
		u.CacheWriteTokens == nil &&
		u.TotalTokens == nil
}

// Clone returns a deep copy of Usage so callers cannot alias pointer fields.
func (u Usage) Clone() Usage {
	return Usage{
		InputTokens:      cloneInt64Ptr(u.InputTokens),
		OutputTokens:     cloneInt64Ptr(u.OutputTokens),
		CacheReadTokens:  cloneInt64Ptr(u.CacheReadTokens),
		CacheWriteTokens: cloneInt64Ptr(u.CacheWriteTokens),
		TotalTokens:      cloneInt64Ptr(u.TotalTokens),
	}
}

// Merge copies any non-nil fields from other into u without filling missing fields with 0.
func (u *Usage) Merge(other Usage) {
	if other.InputTokens != nil {
		u.InputTokens = cloneInt64Ptr(other.InputTokens)
	}
	if other.OutputTokens != nil {
		u.OutputTokens = cloneInt64Ptr(other.OutputTokens)
	}
	if other.CacheReadTokens != nil {
		u.CacheReadTokens = cloneInt64Ptr(other.CacheReadTokens)
	}
	if other.CacheWriteTokens != nil {
		u.CacheWriteTokens = cloneInt64Ptr(other.CacheWriteTokens)
	}
	if other.TotalTokens != nil {
		u.TotalTokens = cloneInt64Ptr(other.TotalTokens)
	}
}

func cloneInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// Int64Ptr is a convenience helper for constructing *int64 usage values.
func Int64Ptr(v int64) *int64 {
	return &v
}

// StopReason normalizes why the model stopped generating.
type StopReason string

const (
	StopReasonUnknown      StopReason = ""
	StopReasonEndTurn      StopReason = "end_turn"
	StopReasonToolUse      StopReason = "tool_use"
	StopReasonMaxTokens    StopReason = "max_tokens"
	StopReasonStopSequence StopReason = "stop_sequence"
	StopReasonOther        StopReason = "other"
)

// EventType discriminates unified streaming events emitted by a Client.
type EventType string

const (
	// EventTextDelta carries incremental assistant text output.
	EventTextDelta EventType = "text_delta"
	// EventThinkingDelta carries incremental reasoning/thinking text output.
	EventThinkingDelta EventType = "thinking_delta"
	// EventToolCallDelta carries a raw non-executable tool call fragment for observation only.
	EventToolCallDelta EventType = "tool_call_delta"
	// EventToolCallReady carries a complete, JSON-validated executable tool call.
	// Clients MUST NEVER emit EventToolCallReady while arguments are still fragmented or invalid JSON.
	EventToolCallReady EventType = "tool_call_ready"
	// EventUsage carries reported token usage and actual model name.
	EventUsage EventType = "usage"
	// EventDone signals clean completion of the model response stream.
	EventDone EventType = "done"
)

// Event is a unified provider-agnostic streaming event.
type Event struct {
	Type           EventType  `json:"type"`
	Text           string     `json:"text,omitempty"`
	Thinking       string     `json:"thinking,omitempty"`
	ToolCallIndex  int        `json:"tool_call_index,omitempty"`
	ToolCallID     string     `json:"tool_call_id,omitempty"`
	ToolCallName   string     `json:"tool_call_name,omitempty"`
	ArgumentsDelta string     `json:"arguments_delta,omitempty"`
	ToolCall       *ToolCall  `json:"tool_call,omitempty"`
	Usage          *Usage     `json:"usage,omitempty"`
	Model          string     `json:"model,omitempty"`
	StopReason     StopReason `json:"stop_reason,omitempty"`
}

// Response is the aggregated result of a completed Stream call.
type Response struct {
	Model      string     `json:"model,omitempty"`
	Content    string     `json:"content,omitempty"`
	Thinking   string     `json:"thinking,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	Usage      Usage      `json:"usage,omitempty"`
	StopReason StopReason `json:"stop_reason,omitempty"`
}

// Client is the pluggable model streaming interface consumed by Agent Loops
// and host embedders (such as Dorothy). Replacing the Client implementation
// requires zero changes to consumer loop logic or event handling.
type Client interface {
	Stream(ctx context.Context, req Request, emit func(Event) error) (Response, error)
}

// ClientFunc adapts a plain function into a Client.
type ClientFunc func(ctx context.Context, req Request, emit func(Event) error) (Response, error)

// Stream invokes f.
func (f ClientFunc) Stream(ctx context.Context, req Request, emit func(Event) error) (Response, error) {
	return f(ctx, req, emit)
}

func emitEvent(emit func(Event) error, ev Event) error {
	if emit == nil {
		return nil
	}
	return emit(ev)
}

// validateToolArguments verifies that raw is a complete, valid JSON object with
// no trailing garbage. It returns a cloned json.RawMessage on success.
func validateToolArguments(raw string) (json.RawMessage, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("empty tool arguments JSON")
	}
	if trimmed[0] != '{' {
		return nil, fmt.Errorf("tool arguments must be a JSON object")
	}
	data := []byte(trimmed)
	if !json.Valid(data) {
		return nil, fmt.Errorf("incomplete or malformed tool arguments JSON")
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, fmt.Errorf("invalid tool arguments JSON object: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, fmt.Errorf("trailing tokens after tool arguments JSON object")
	}
	out := make(json.RawMessage, len(data))
	copy(out, data)
	return out, nil
}
