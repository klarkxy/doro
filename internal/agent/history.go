package agent

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/klarkxy/doro/internal/llm"
)

// Compactor trims or compacts conversation history before an LLM call.
// Implementations MUST preserve tool_use / tool_result pairing invariants.
type Compactor interface {
	Compact(ctx context.Context, messages []llm.Message) ([]llm.Message, error)
}

// CompactorFunc adapts a plain function into a Compactor.
type CompactorFunc func(ctx context.Context, messages []llm.Message) ([]llm.Message, error)

// Compact invokes f.
func (f CompactorFunc) Compact(ctx context.Context, messages []llm.Message) ([]llm.Message, error) {
	return f(ctx, messages)
}

// WindowCompactor drops the oldest non-system history units until message count
// and approximate character budget are within bounds, while NEVER splitting an
// assistant tool_use message from its matching tool_result messages.
type WindowCompactor struct {
	MaxMessages int
	MaxChars    int
}

// Compact trims messages by dropping whole atomic units from the oldest end.
func (c WindowCompactor) Compact(_ context.Context, messages []llm.Message) ([]llm.Message, error) {
	cloned := cloneMessages(messages)
	if c.MaxMessages <= 0 && c.MaxChars <= 0 {
		return cloned, nil
	}

	var systemPrefix []llm.Message
	idx := 0
	for idx < len(cloned) && cloned[idx].Role == llm.RoleSystem {
		systemPrefix = append(systemPrefix, cloned[idx])
		idx++
	}

	units := groupHistoryUnits(cloned[idx:])
	if len(units) == 0 {
		return cloned, nil
	}

	totalMsgs := len(systemPrefix)
	totalChars := countMessagesChars(systemPrefix)
	unitChars := make([]int, len(units))
	for i, u := range units {
		totalMsgs += len(u)
		uc := countMessagesChars(u)
		unitChars[i] = uc
		totalChars += uc
	}

	// Keep at least the most recent atomic unit so the active turn context is never emptied.
	start := 0
	for start < len(units)-1 {
		overMsgs := c.MaxMessages > 0 && totalMsgs > c.MaxMessages
		overChars := c.MaxChars > 0 && totalChars > c.MaxChars
		if !overMsgs && !overChars {
			break
		}
		totalMsgs -= len(units[start])
		totalChars -= unitChars[start]
		start++
	}

	out := make([]llm.Message, 0, totalMsgs)
	out = append(out, systemPrefix...)
	for i := start; i < len(units); i++ {
		out = append(out, units[i]...)
	}
	return out, nil
}

// groupHistoryUnits partitions messages into indivisible units so that an
// assistant message with ToolCalls and all immediately following RoleTool
// messages matching those ToolCall IDs are always kept or dropped together.
func groupHistoryUnits(msgs []llm.Message) [][]llm.Message {
	var units [][]llm.Message
	for i := 0; i < len(msgs); {
		m := msgs[i]
		if m.Role == llm.RoleAssistant && len(m.ToolCalls) > 0 {
			expected := make(map[string]struct{}, len(m.ToolCalls))
			for _, tc := range m.ToolCalls {
				if tc.ID != "" {
					expected[tc.ID] = struct{}{}
				}
			}
			j := i + 1
			for j < len(msgs) && msgs[j].Role == llm.RoleTool {
				if len(expected) > 0 && msgs[j].ToolResult != nil {
					if _, ok := expected[msgs[j].ToolResult.ToolCallID]; !ok {
						break
					}
				}
				j++
			}
			units = append(units, msgs[i:j])
			i = j
			continue
		}
		units = append(units, msgs[i:i+1])
		i++
	}
	return units
}

// ValidateMessagePairs verifies that every assistant ToolCall is followed by a
// matching RoleTool result and no RoleTool result is orphaned.
func ValidateMessagePairs(msgs []llm.Message) error {
	for i := 0; i < len(msgs); {
		m := msgs[i]
		switch m.Role {
		case llm.RoleTool:
			return fmt.Errorf("orphaned tool result at index %d (tool_call_id=%q) without preceding assistant tool_use", i, toolResultID(m))
		case llm.RoleAssistant:
			if len(m.ToolCalls) == 0 {
				i++
				continue
			}
			pending := make(map[string]bool, len(m.ToolCalls))
			for _, tc := range m.ToolCalls {
				pending[tc.ID] = true
			}
			j := i + 1
			for j < len(msgs) && msgs[j].Role == llm.RoleTool {
				if msgs[j].ToolResult == nil {
					return fmt.Errorf("tool message at index %d missing tool_result", j)
				}
				id := msgs[j].ToolResult.ToolCallID
				if !pending[id] {
					return fmt.Errorf("tool result at index %d references unexpected tool_call_id %q", j, id)
				}
				delete(pending, id)
				j++
			}
			if len(pending) > 0 {
				return fmt.Errorf("assistant message at index %d has %d unmatched tool_call(s)", i, len(pending))
			}
			i = j
		default:
			i++
		}
	}
	return nil
}

func toolResultID(m llm.Message) string {
	if m.ToolResult == nil {
		return ""
	}
	return m.ToolResult.ToolCallID
}

func countMessagesChars(msgs []llm.Message) int {
	n := 0
	for _, m := range msgs {
		n += len(m.Content)
		for _, tc := range m.ToolCalls {
			n += len(tc.ID) + len(tc.Name) + len(tc.Arguments)
		}
		if m.ToolResult != nil {
			n += len(m.ToolResult.ToolCallID) + len(m.ToolResult.Name) + len(m.ToolResult.Content)
		}
	}
	return n
}

func cloneMessages(msgs []llm.Message) []llm.Message {
	if len(msgs) == 0 {
		return nil
	}
	out := make([]llm.Message, len(msgs))
	for i, m := range msgs {
		cp := llm.Message{
			Role:    m.Role,
			Content: m.Content,
		}
		if len(m.ToolCalls) > 0 {
			cp.ToolCalls = make([]llm.ToolCall, len(m.ToolCalls))
			for j, tc := range m.ToolCalls {
				cp.ToolCalls[j] = llm.ToolCall{
					ID:        tc.ID,
					Name:      tc.Name,
					Arguments: append(json.RawMessage(nil), tc.Arguments...),
				}
			}
		}
		if m.ToolResult != nil {
			tr := *m.ToolResult
			cp.ToolResult = &tr
		}
		out[i] = cp
	}
	return out
}
