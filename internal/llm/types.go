package llm

import (
	"bytes"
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

// BlockType identifies the semantic kind of a ContentBlock.
type BlockType string

const (
	// BlockText carries plain text content.
	BlockText BlockType = "text"
	// BlockThinking carries model reasoning/thinking text and optional protocol metadata.
	BlockThinking BlockType = "thinking"
	// BlockToolCall carries a complete, JSON-validated tool invocation.
	BlockToolCall BlockType = "tool_call"
	// BlockToolResult carries the execution result for a prior ToolCall.
	BlockToolResult BlockType = "tool_result"
	// BlockProvider carries an opaque, protocol-specific payload preserved for
	// lossless round-trips within the same protocol only.
	BlockProvider BlockType = "provider"
)

// ThinkingBlock carries reasoning text along with optional protocol metadata
// (such as Anthropic thinking signatures) required for same-protocol replay.
type ThinkingBlock struct {
	Text      string   `json:"text,omitempty"`
	Signature string   `json:"signature,omitempty"`
	Protocol  Protocol `json:"protocol,omitempty"`
}

// Clone returns a copy of ThinkingBlock.
func (t ThinkingBlock) Clone() ThinkingBlock {
	return t
}

// ProviderPayload carries opaque, protocol-specific structured data that must
// only be handed back to the matching protocol adapter and never forwarded
// across protocols or exposed to public events, window history, or debug logs.
type ProviderPayload struct {
	Protocol Protocol        `json:"protocol"`
	Kind     string          `json:"kind"`
	Data     json.RawMessage `json:"data,omitempty"`
}

// Clone returns a deep copy of ProviderPayload.
func (p ProviderPayload) Clone() ProviderPayload {
	return ProviderPayload{
		Protocol: p.Protocol,
		Kind:     p.Kind,
		Data:     cloneRawMessage(p.Data),
	}
}

// ContentBlock is a single ordered semantic unit within a Message.
type ContentBlock struct {
	Type       BlockType        `json:"type"`
	Text       string           `json:"text,omitempty"`
	Thinking   *ThinkingBlock   `json:"thinking,omitempty"`
	ToolCall   *ToolCall        `json:"tool_call,omitempty"`
	ToolResult *ToolResult      `json:"tool_result,omitempty"`
	Provider   *ProviderPayload `json:"provider,omitempty"`
}

// Clone returns a deep copy of ContentBlock with no shared mutable slices or pointers.
func (b ContentBlock) Clone() ContentBlock {
	cp := ContentBlock{
		Type: b.Type,
		Text: b.Text,
	}
	if b.Thinking != nil {
		t := b.Thinking.Clone()
		cp.Thinking = &t
	}
	if b.ToolCall != nil {
		tc := b.ToolCall.Clone()
		cp.ToolCall = &tc
	}
	if b.ToolResult != nil {
		tr := b.ToolResult.Clone()
		cp.ToolResult = &tr
	}
	if b.Provider != nil {
		p := b.Provider.Clone()
		cp.Provider = &p
	}
	return cp
}

// TextBlock constructs a BlockText ContentBlock.
func TextBlock(text string) ContentBlock {
	return ContentBlock{
		Type: BlockText,
		Text: text,
	}
}

// ThinkingContentBlock constructs a BlockThinking ContentBlock.
func ThinkingContentBlock(text, signature string, protocol Protocol) ContentBlock {
	return ContentBlock{
		Type: BlockThinking,
		Thinking: &ThinkingBlock{
			Text:      text,
			Signature: signature,
			Protocol:  NormalizeProtocol(protocol),
		},
	}
}

// ToolCallBlock constructs a BlockToolCall ContentBlock with a deep copy of tc.
func ToolCallBlock(tc ToolCall) ContentBlock {
	cp := tc.Clone()
	return ContentBlock{
		Type:     BlockToolCall,
		ToolCall: &cp,
	}
}

// ToolResultBlock constructs a BlockToolResult ContentBlock with a copy of tr.
func ToolResultBlock(tr ToolResult) ContentBlock {
	cp := tr.Clone()
	return ContentBlock{
		Type:       BlockToolResult,
		ToolResult: &cp,
	}
}

// ProviderBlock constructs a BlockProvider ContentBlock with a deep copy of data.
func ProviderBlock(protocol Protocol, kind string, data json.RawMessage) ContentBlock {
	return ContentBlock{
		Type: BlockProvider,
		Provider: &ProviderPayload{
			Protocol: NormalizeProtocol(protocol),
			Kind:     strings.TrimSpace(kind),
			Data:     cloneRawMessage(data),
		},
	}
}

// Message represents a single turn or tool result in a model conversation.
// Blocks is the single authoritative content representation.
type Message struct {
	Role   Role           `json:"role"`
	Blocks []ContentBlock `json:"blocks,omitempty"`
}

// BlocksMessage constructs a message with a deep copy of the given ordered blocks.
func BlocksMessage(role Role, blocks ...ContentBlock) Message {
	return Message{
		Role:   role,
		Blocks: cloneContentBlocks(blocks),
	}
}

// TextMessage constructs a plain-text message for the given role.
func TextMessage(role Role, content string) Message {
	if content == "" {
		return Message{Role: role}
	}
	return Message{
		Role:   role,
		Blocks: []ContentBlock{TextBlock(content)},
	}
}

// AssistantMessage constructs a RoleAssistant message with optional text and tool calls.
func AssistantMessage(content string, toolCalls ...ToolCall) Message {
	var blocks []ContentBlock
	if content != "" {
		blocks = append(blocks, TextBlock(content))
	}
	for _, tc := range toolCalls {
		blocks = append(blocks, ToolCallBlock(tc))
	}
	return Message{
		Role:   RoleAssistant,
		Blocks: blocks,
	}
}

// ToolResultMessage constructs a RoleTool message carrying a tool execution result.
func ToolResultMessage(callID, name, content string, isError bool) Message {
	return Message{
		Role: RoleTool,
		Blocks: []ContentBlock{
			ToolResultBlock(ToolResult{
				ToolCallID: callID,
				Name:       name,
				Content:    content,
				IsError:    isError,
			}),
		},
	}
}

// TextContent returns the concatenated text of all BlockText blocks in order.
func (m Message) TextContent() string {
	var first string
	var sb strings.Builder
	count := 0
	for _, b := range m.Blocks {
		if b.Type != BlockText {
			continue
		}
		if count == 0 {
			first = b.Text
		} else {
			if count == 1 {
				sb.WriteString(first)
			}
			sb.WriteString(b.Text)
		}
		count++
	}
	if count <= 1 {
		return first
	}
	return sb.String()
}

// ThinkingContent returns the concatenated reasoning text of all BlockThinking blocks in order.
func (m Message) ThinkingContent() string {
	var first string
	var sb strings.Builder
	count := 0
	for _, b := range m.Blocks {
		if b.Type != BlockThinking || b.Thinking == nil {
			continue
		}
		if count == 0 {
			first = b.Thinking.Text
		} else {
			if count == 1 {
				sb.WriteString(first)
			}
			sb.WriteString(b.Thinking.Text)
		}
		count++
	}
	if count <= 1 {
		return first
	}
	return sb.String()
}

// HasToolCalls reports whether m contains at least one BlockToolCall.
func (m Message) HasToolCalls() bool {
	for _, b := range m.Blocks {
		if b.Type == BlockToolCall && b.ToolCall != nil {
			return true
		}
	}
	return false
}

// ToolCalls returns deep copies of all BlockToolCall blocks in order.
func (m Message) ToolCalls() []ToolCall {
	var out []ToolCall
	for _, b := range m.Blocks {
		if b.Type == BlockToolCall && b.ToolCall != nil {
			out = append(out, b.ToolCall.Clone())
		}
	}
	return out
}

// ToolResult returns a copy of the first BlockToolResult in m, or nil if none exists.
func (m Message) ToolResult() *ToolResult {
	for _, b := range m.Blocks {
		if b.Type == BlockToolResult && b.ToolResult != nil {
			tr := b.ToolResult.Clone()
			return &tr
		}
	}
	return nil
}

// ToolResults returns copies of all BlockToolResult blocks in order.
func (m Message) ToolResults() []ToolResult {
	var out []ToolResult
	for _, b := range m.Blocks {
		if b.Type == BlockToolResult && b.ToolResult != nil {
			out = append(out, b.ToolResult.Clone())
		}
	}
	return out
}

// HasProviderPayloads reports whether m contains any BlockProvider blocks.
func (m Message) HasProviderPayloads() bool {
	for _, b := range m.Blocks {
		if b.Type == BlockProvider && b.Provider != nil {
			return true
		}
	}
	return false
}

// ProviderPayloadsFor returns deep copies of BlockProvider payloads scoped to
// the given concrete protocol. Empty or ProtocolAuto never matches any payload.
func (m Message) ProviderPayloadsFor(proto Protocol) []ProviderPayload {
	target := NormalizeProtocol(proto)
	if !IsConcreteProtocol(target) {
		return nil
	}
	var out []ProviderPayload
	for _, b := range m.Blocks {
		if b.Type == BlockProvider && b.Provider != nil && NormalizeProtocol(b.Provider.Protocol) == target {
			out = append(out, b.Provider.Clone())
		}
	}
	return out
}

// Clone returns a deep copy of Message with no shared mutable backing arrays or pointers.
func (m Message) Clone() Message {
	return Message{
		Role:   m.Role,
		Blocks: cloneContentBlocks(m.Blocks),
	}
}

// FilterForProtocol returns a deep copy of m containing only blocks safe for
// target protocol: BlockProvider payloads from other protocols (or when target
// is empty/auto) are dropped, and cross-protocol thinking signatures/protocol
// tags are cleared while keeping portable text, tool calls, tool results, and
// readable thinking text intact.
func (m Message) FilterForProtocol(target Protocol) Message {
	targetNorm := NormalizeProtocol(target)
	concrete := IsConcreteProtocol(targetNorm)
	if len(m.Blocks) == 0 {
		return Message{Role: m.Role}
	}
	out := make([]ContentBlock, 0, len(m.Blocks))
	for _, b := range m.Blocks {
		switch b.Type {
		case BlockProvider:
			if !concrete || b.Provider == nil || NormalizeProtocol(b.Provider.Protocol) != targetNorm {
				continue
			}
			out = append(out, b.Clone())
		case BlockThinking:
			if b.Thinking == nil {
				continue
			}
			cp := b.Clone()
			tbProto := NormalizeProtocol(cp.Thinking.Protocol)
			if concrete && tbProto == targetNorm {
				cp.Thinking.Protocol = tbProto
			} else {
				cp.Thinking.Signature = ""
				cp.Thinking.Protocol = ""
			}
			out = append(out, cp)
		default:
			out = append(out, b.Clone())
		}
	}
	if len(out) == 0 {
		out = nil
	}
	return Message{
		Role:   m.Role,
		Blocks: out,
	}
}

// StripProviderPayloads returns a deep copy of m with all BlockProvider blocks
// removed and protocol-private thinking signatures cleared, suitable for public
// views, cross-protocol export, or debug output.
func (m Message) StripProviderPayloads() Message {
	return m.FilterForProtocol("")
}

// UnmarshalJSON decodes either the canonical Blocks representation or legacy
// flat JSON messages (content / tool_calls / tool_result) into Message.Blocks.
func (m *Message) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*m = Message{}
		return nil
	}

	var wire struct {
		Role       Role            `json:"role"`
		Blocks     *[]ContentBlock `json:"blocks"`
		Content    string          `json:"content"`
		ToolCalls  []ToolCall      `json:"tool_calls"`
		ToolResult *ToolResult     `json:"tool_result"`
	}
	if err := json.Unmarshal(trimmed, &wire); err != nil {
		return err
	}

	if wire.Blocks != nil {
		validated := make([]ContentBlock, 0, len(*wire.Blocks))
		for i, b := range *wire.Blocks {
			norm, err := validateDecodedBlock(b)
			if err != nil {
				return fmt.Errorf("message block[%d]: %w", i, err)
			}
			validated = append(validated, norm)
		}
		if len(validated) == 0 {
			validated = nil
		}
		*m = Message{
			Role:   wire.Role,
			Blocks: validated,
		}
		return nil
	}

	// Legacy JSON compatibility: convert content / tool_calls / tool_result into Blocks.
	var blocks []ContentBlock
	if wire.Content != "" {
		blocks = append(blocks, TextBlock(wire.Content))
	}
	for i, tc := range wire.ToolCalls {
		norm, err := validateDecodedToolCall(tc)
		if err != nil {
			return fmt.Errorf("legacy tool_calls[%d]: %w", i, err)
		}
		blocks = append(blocks, ToolCallBlock(norm))
	}
	if wire.ToolResult != nil {
		blocks = append(blocks, ToolResultBlock(*wire.ToolResult))
	}
	*m = Message{
		Role:   wire.Role,
		Blocks: blocks,
	}
	return nil
}

func validateDecodedBlock(b ContentBlock) (ContentBlock, error) {
	switch b.Type {
	case BlockText:
		return TextBlock(b.Text), nil
	case BlockThinking:
		if b.Thinking == nil {
			return ContentBlock{}, fmt.Errorf("thinking block missing thinking payload")
		}
		return ThinkingContentBlock(b.Thinking.Text, b.Thinking.Signature, b.Thinking.Protocol), nil
	case BlockToolCall:
		if b.ToolCall == nil {
			return ContentBlock{}, fmt.Errorf("tool_call block missing tool_call payload")
		}
		norm, err := validateDecodedToolCall(*b.ToolCall)
		if err != nil {
			return ContentBlock{}, err
		}
		return ToolCallBlock(norm), nil
	case BlockToolResult:
		if b.ToolResult == nil {
			return ContentBlock{}, fmt.Errorf("tool_result block missing tool_result payload")
		}
		return ToolResultBlock(*b.ToolResult), nil
	case BlockProvider:
		if b.Provider == nil {
			return ContentBlock{}, fmt.Errorf("provider block missing provider payload")
		}
		proto := NormalizeProtocol(b.Provider.Protocol)
		if !IsConcreteProtocol(proto) {
			return ContentBlock{}, fmt.Errorf("provider block requires a concrete protocol, got %q", b.Provider.Protocol)
		}
		kind := strings.TrimSpace(b.Provider.Kind)
		if kind == "" {
			return ContentBlock{}, fmt.Errorf("provider block missing kind")
		}
		return ProviderBlock(proto, kind, b.Provider.Data), nil
	default:
		return ContentBlock{}, fmt.Errorf("unsupported content block type %q", b.Type)
	}
}

func validateDecodedToolCall(tc ToolCall) (ToolCall, error) {
	if strings.TrimSpace(tc.Name) == "" {
		return ToolCall{}, fmt.Errorf("tool_call missing name")
	}
	raw := strings.TrimSpace(string(tc.Arguments))
	if raw == "" {
		return ToolCall{
			ID:        tc.ID,
			Name:      tc.Name,
			Arguments: json.RawMessage(`{}`),
		}, nil
	}
	validArgs, err := validateToolArguments(raw)
	if err != nil {
		return ToolCall{}, fmt.Errorf("tool_call %q: %w", tc.Name, err)
	}
	return ToolCall{
		ID:        tc.ID,
		Name:      tc.Name,
		Arguments: validArgs,
	}, nil
}

// CloneMessages returns a deep copy of msgs with no shared mutable slices or pointers.
func CloneMessages(msgs []Message) []Message {
	if len(msgs) == 0 {
		return nil
	}
	out := make([]Message, len(msgs))
	for i, m := range msgs {
		out[i] = m.Clone()
	}
	return out
}

// FilterMessagesForProtocol returns a deep copy of msgs with cross-protocol
// provider payloads and thinking signatures filtered for target protocol.
func FilterMessagesForProtocol(msgs []Message, target Protocol) []Message {
	if len(msgs) == 0 {
		return nil
	}
	out := make([]Message, len(msgs))
	for i, m := range msgs {
		out[i] = m.FilterForProtocol(target)
	}
	return out
}

// StripProviderPayloads returns a deep copy of msgs with all protocol-private
// payloads and thinking signatures removed.
func StripProviderPayloads(msgs []Message) []Message {
	return FilterMessagesForProtocol(msgs, "")
}

// NormalizeProtocol lowercases and trims a Protocol identifier.
func NormalizeProtocol(p Protocol) Protocol {
	return Protocol(strings.ToLower(strings.TrimSpace(string(p))))
}

// IsConcreteProtocol reports whether p identifies a specific wire protocol
// (non-empty and not ProtocolAuto).
func IsConcreteProtocol(p Protocol) bool {
	np := NormalizeProtocol(p)
	return np != "" && np != ProtocolAuto
}

// IsKnownWireProtocol reports whether p is a wire protocol supported by
// built-in doro LLM adapters.
func IsKnownWireProtocol(p Protocol) bool {
	switch NormalizeProtocol(p) {
	case ProtocolAnthropic, ProtocolOpenAI, ProtocolOpenAIResponses:
		return true
	default:
		return false
	}
}

// ProtocolProvider may be implemented by a Client to advertise its concrete
// wire protocol for protocol-aware history loading and isolation.
type ProtocolProvider interface {
	Protocol() Protocol
}

func cloneContentBlocks(blocks []ContentBlock) []ContentBlock {
	if len(blocks) == 0 {
		return nil
	}
	out := make([]ContentBlock, len(blocks))
	for i, b := range blocks {
		out[i] = b.Clone()
	}
	return out
}

func cloneRawMessage(raw json.RawMessage) json.RawMessage {
	if raw == nil {
		return nil
	}
	out := make(json.RawMessage, len(raw))
	copy(out, raw)
	return out
}

func isValidJSONObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '{' && json.Valid(trimmed)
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

// Clone returns a deep copy of ToolCall.
func (tc ToolCall) Clone() ToolCall {
	return ToolCall{
		ID:        tc.ID,
		Name:      tc.Name,
		Arguments: cloneRawMessage(tc.Arguments),
	}
}

// ToolResult represents the output returned to the model for a previous ToolCall.
type ToolResult struct {
	ToolCallID string `json:"tool_call_id"`
	Name       string `json:"name,omitempty"`
	Content    string `json:"content"`
	IsError    bool   `json:"is_error,omitempty"`
}

// Clone returns a copy of ToolResult.
func (tr ToolResult) Clone() ToolResult {
	return tr
}

// Request defines a model streaming invocation.
// Effort carries the unified reasoning intensity level (validated against model
// capabilities here; per-protocol wire encoding is wired in HRN-03/04/05).
type Request struct {
	Model         string            `json:"model,omitempty"`
	System        string            `json:"system,omitempty"`
	Messages      []Message         `json:"messages"`
	Tools         []ToolDef         `json:"tools,omitempty"`
	MaxTokens     int               `json:"max_tokens,omitempty"`
	Effort        ReasoningEffort   `json:"effort,omitempty"`
	OutputSchema  *OutputSchema     `json:"output_schema,omitempty"`
	Temperature   *float64          `json:"temperature,omitempty"`
	StopSequences []string          `json:"stop_sequences,omitempty"`
	Metadata      map[string]string `json:"metadata,omitempty"`
}

// Usage captures token accounting reported by the model provider.
// Fields are nullable pointers so omitted provider metrics remain nil rather
// than being fabricated or filled with zero.
//
// Accounting semantics:
//   - ReasoningTokens reports the reasoning/thinking token subset (already
//     included in OutputTokens where reported by providers such as OpenAI);
//     never add ReasoningTokens on top of OutputTokens or TotalTokens.
//   - CacheReadTokens / CacheWriteTokens follow provider semantics (Anthropic
//     reports them alongside non-cached InputTokens; OpenAI reports cached_tokens
//     as a subset of prompt_tokens). Use ContextInputTokens(proto) when deriving
//     single-request context occupancy.
type Usage struct {
	InputTokens      *int64 `json:"input_tokens,omitempty"`
	OutputTokens     *int64 `json:"output_tokens,omitempty"`
	CacheReadTokens  *int64 `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens *int64 `json:"cache_write_tokens,omitempty"`
	ReasoningTokens  *int64 `json:"reasoning_tokens,omitempty"`
	TotalTokens      *int64 `json:"total_tokens,omitempty"`
}

// IsEmpty reports whether all usage metrics are absent (nil).
func (u Usage) IsEmpty() bool {
	return u.InputTokens == nil &&
		u.OutputTokens == nil &&
		u.CacheReadTokens == nil &&
		u.CacheWriteTokens == nil &&
		u.ReasoningTokens == nil &&
		u.TotalTokens == nil
}

// Clone returns a deep copy of Usage so callers cannot alias pointer fields.
func (u Usage) Clone() Usage {
	return Usage{
		InputTokens:      cloneInt64Ptr(u.InputTokens),
		OutputTokens:     cloneInt64Ptr(u.OutputTokens),
		CacheReadTokens:  cloneInt64Ptr(u.CacheReadTokens),
		CacheWriteTokens: cloneInt64Ptr(u.CacheWriteTokens),
		ReasoningTokens:  cloneInt64Ptr(u.ReasoningTokens),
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
	if other.ReasoningTokens != nil {
		u.ReasoningTokens = cloneInt64Ptr(other.ReasoningTokens)
	}
	if other.TotalTokens != nil {
		u.TotalTokens = cloneInt64Ptr(other.TotalTokens)
	}
}

// Add accumulates each non-nil field of other onto u while keeping never-reported
// fields nil (never fabricating 0).
func (u *Usage) Add(other Usage) {
	u.InputTokens = addInt64Ptr(u.InputTokens, other.InputTokens)
	u.OutputTokens = addInt64Ptr(u.OutputTokens, other.OutputTokens)
	u.CacheReadTokens = addInt64Ptr(u.CacheReadTokens, other.CacheReadTokens)
	u.CacheWriteTokens = addInt64Ptr(u.CacheWriteTokens, other.CacheWriteTokens)
	u.ReasoningTokens = addInt64Ptr(u.ReasoningTokens, other.ReasoningTokens)
	u.TotalTokens = addInt64Ptr(u.TotalTokens, other.TotalTokens)
}

// ContextInputTokens computes the single-request input context footprint for
// proto without double-counting provider cache subsets:
//   - ProtocolAnthropic: input_tokens + cache_read_tokens + cache_write_tokens
//     (Anthropic reports cached partitions separately from input_tokens).
//   - ProtocolOpenAI / others: input_tokens directly (cached_tokens is already
//     a subset of prompt_tokens).
//
// Returns nil when no relevant input token metric was reported.
func (u Usage) ContextInputTokens(proto Protocol) *int64 {
	if NormalizeProtocol(proto) == ProtocolAnthropic {
		if u.InputTokens == nil && u.CacheReadTokens == nil && u.CacheWriteTokens == nil {
			return nil
		}
		var sum int64
		if u.InputTokens != nil {
			sum += *u.InputTokens
		}
		if u.CacheReadTokens != nil {
			sum += *u.CacheReadTokens
		}
		if u.CacheWriteTokens != nil {
			sum += *u.CacheWriteTokens
		}
		return &sum
	}
	return cloneInt64Ptr(u.InputTokens)
}

// EffectiveTotalTokens returns the total token count for u using protocol-aware
// input semantics without double-counting ReasoningTokens or OpenAI cache subsets:
//   - Uses TotalTokens directly when reported by the provider.
//   - Otherwise sums ContextInputTokens(proto) (including Anthropic's separate
//     cache_read/cache_write partitions without double-counting OpenAI cached_tokens)
//     plus OutputTokens (falling back to ReasoningTokens only if OutputTokens is nil).
//   - Returns nil when none of those metrics are reported.
func (u Usage) EffectiveTotalTokens(proto Protocol) *int64 {
	if u.TotalTokens != nil {
		return cloneInt64Ptr(u.TotalTokens)
	}
	in := u.ContextInputTokens(proto)
	if in == nil && u.OutputTokens == nil && u.ReasoningTokens == nil {
		return nil
	}
	var sum int64
	if in != nil {
		sum += *in
	}
	if u.OutputTokens != nil {
		sum += *u.OutputTokens
	} else if u.ReasoningTokens != nil {
		sum += *u.ReasoningTokens
	}
	return &sum
}

func addInt64Ptr(dst, delta *int64) *int64 {
	if delta == nil {
		return dst
	}
	if dst == nil {
		v := *delta
		return &v
	}
	v := *dst + *delta
	return &v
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
// Blocks preserves the exact ordered semantic blocks (including thinking,
// text, tool calls, and protocol-scoped provider payloads). Content, Thinking,
// and ToolCalls remain populated as convenience summaries.
type Response struct {
	Model      string         `json:"model,omitempty"`
	Blocks     []ContentBlock `json:"blocks,omitempty"`
	Content    string         `json:"content,omitempty"`
	Thinking   string         `json:"thinking,omitempty"`
	ToolCalls  []ToolCall     `json:"tool_calls,omitempty"`
	Usage      Usage          `json:"usage,omitempty"`
	StopReason StopReason     `json:"stop_reason,omitempty"`
}

// Message builds the authoritative RoleAssistant Message from Response.
// When Blocks is populated, its exact block ordering and provider payloads are
// preserved via deep copy; if a custom Client populated only partial Blocks
// alongside flat Thinking/Content/ToolCalls fields, missing block categories
// are backfilled from the flat summary fields.
func (r Response) Message() Message {
	if len(r.Blocks) > 0 {
		blocks := cloneContentBlocks(r.Blocks)
		var hasThinking, hasText, hasToolCall bool
		for _, b := range blocks {
			switch b.Type {
			case BlockThinking:
				if b.Thinking != nil {
					hasThinking = true
				}
			case BlockText:
				hasText = true
			case BlockToolCall:
				if b.ToolCall != nil {
					hasToolCall = true
				}
			}
		}
		if r.Thinking != "" && !hasThinking {
			blocks = append([]ContentBlock{ThinkingContentBlock(r.Thinking, "", "")}, blocks...)
		}
		if r.Content != "" && !hasText {
			blocks = append(blocks, TextBlock(r.Content))
		}
		if len(r.ToolCalls) > 0 && !hasToolCall {
			for _, tc := range r.ToolCalls {
				blocks = append(blocks, ToolCallBlock(tc))
			}
		}
		return Message{
			Role:   RoleAssistant,
			Blocks: blocks,
		}
	}
	var blocks []ContentBlock
	if r.Thinking != "" {
		blocks = append(blocks, ThinkingContentBlock(r.Thinking, "", ""))
	}
	if r.Content != "" {
		blocks = append(blocks, TextBlock(r.Content))
	}
	for _, tc := range r.ToolCalls {
		blocks = append(blocks, ToolCallBlock(tc))
	}
	return Message{
		Role:   RoleAssistant,
		Blocks: blocks,
	}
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
