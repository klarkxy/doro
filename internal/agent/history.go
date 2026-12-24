package agent

import (
	"context"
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
		calls := m.ToolCalls()
		if m.Role == llm.RoleAssistant && len(calls) > 0 {
			expected := make(map[string]int, len(calls))
			for _, tc := range calls {
				expected[tc.ID]++
			}
			j := i + 1
			for j < len(msgs) && msgs[j].Role == llm.RoleTool {
				results := msgs[j].ToolResults()
				if len(results) == 0 {
					break
				}
				// Verify every result in msgs[j] matches a remaining expected call ID.
				needed := make(map[string]int, len(results))
				matched := true
				for _, tr := range results {
					needed[tr.ToolCallID]++
					if needed[tr.ToolCallID] > expected[tr.ToolCallID] {
						matched = false
						break
					}
				}
				if !matched {
					break
				}
				for id, cnt := range needed {
					expected[id] -= cnt
					if expected[id] == 0 {
						delete(expected, id)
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
// matching RoleTool result, no RoleTool result is orphaned, and tool_call /
// tool_result blocks only appear on their valid roles.
func ValidateMessagePairs(msgs []llm.Message) error {
	for i := 0; i < len(msgs); {
		m := msgs[i]
		switch m.Role {
		case llm.RoleTool:
			return fmt.Errorf("orphaned tool result at index %d (tool_call_id=%q) without preceding assistant tool_use", i, toolResultID(m))
		case llm.RoleAssistant:
			if len(m.ToolResults()) > 0 {
				return fmt.Errorf("assistant message at index %d must not contain tool_result blocks", i)
			}
			calls := m.ToolCalls()
			if len(calls) == 0 {
				i++
				continue
			}
			pending := make(map[string]int, len(calls))
			for _, tc := range calls {
				pending[tc.ID]++
			}
			j := i + 1
			for j < len(msgs) && msgs[j].Role == llm.RoleTool {
				if msgs[j].HasToolCalls() {
					return fmt.Errorf("tool message at index %d must not contain tool_call blocks", j)
				}
				results := msgs[j].ToolResults()
				if len(results) == 0 {
					return fmt.Errorf("tool message at index %d missing tool_result", j)
				}
				for _, tr := range results {
					if pending[tr.ToolCallID] <= 0 {
						return fmt.Errorf("tool result at index %d references unexpected tool_call_id %q", j, tr.ToolCallID)
					}
					pending[tr.ToolCallID]--
					if pending[tr.ToolCallID] == 0 {
						delete(pending, tr.ToolCallID)
					}
				}
				j++
			}
			if len(pending) > 0 {
				unmatched := 0
				for _, count := range pending {
					unmatched += count
				}
				return fmt.Errorf("assistant message at index %d has %d unmatched tool_call(s)", i, unmatched)
			}
			i = j
		default:
			if m.HasToolCalls() {
				return fmt.Errorf("%s message at index %d must not contain tool_call blocks", m.Role, i)
			}
			if len(m.ToolResults()) > 0 {
				return fmt.Errorf("%s message at index %d must not contain tool_result blocks", m.Role, i)
			}
			i++
		}
	}
	return nil
}

func toolResultID(m llm.Message) string {
	tr := m.ToolResult()
	if tr == nil {
		return ""
	}
	return tr.ToolCallID
}

func countMessagesChars(msgs []llm.Message) int {
	n := 0
	for _, m := range msgs {
		for _, b := range m.Blocks {
			switch b.Type {
			case llm.BlockText:
				n += len(b.Text)
			case llm.BlockThinking:
				if b.Thinking != nil {
					n += len(b.Thinking.Text) + len(b.Thinking.Signature)
				}
			case llm.BlockToolCall:
				if b.ToolCall != nil {
					n += len(b.ToolCall.ID) + len(b.ToolCall.Name) + len(b.ToolCall.Arguments)
				}
			case llm.BlockToolResult:
				if b.ToolResult != nil {
					n += len(b.ToolResult.ToolCallID) + len(b.ToolResult.Name) + len(b.ToolResult.Content)
				}
			case llm.BlockProvider:
				if b.Provider != nil {
					n += len(b.Provider.Data)
				}
			}
		}
	}
	return n
}

func cloneMessages(msgs []llm.Message) []llm.Message {
	return llm.CloneMessages(msgs)
}
