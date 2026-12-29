package agent

import (
	"context"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/klarkxy/doro/internal/llm"
)

const (
	// DefaultCompactThreshold is the post-thinking-prune occupancy ratio (80%)
	// at which DevCompactor performs content-level task-state compaction.
	DefaultCompactThreshold = 0.80

	// DefaultCompactKeepRecent is the minimum number of recent messages preserved
	// verbatim during content-level compaction (adjusted to atomic tool pairs).
	DefaultCompactKeepRecent = 6

	// DefaultMaxCheckpointBytes bounds the serialized [Task State Checkpoint]
	// message inserted during compaction.
	DefaultMaxCheckpointBytes = 4096

	taskStateCheckpointHeader = "[Task State Checkpoint]"
	checkpointTruncatedSuffix = "\n... [truncated]"
)

// TaskStateSnapshot captures live development task state preserved across
// history compaction (#416). Providers should return current active-project
// state so switching projects never carries over stale rules.
type TaskStateSnapshot struct {
	ProjectRoot       string
	RuleDigest        string   // active AGENTS.md rule paths and key constraints
	CompletedEdits    []string // e.g. "M pkg/billing/calc.go (+4/-2)"
	RecentFailures    []string // latest failing commands or test errors
	PendingTodos      []string // open work items carried forward
	UnknownSideEffect bool     // true when prior interrupted turn had unknown write outcome
}

// IsEmpty reports whether s contains any task-state metadata worth recording.
func (s TaskStateSnapshot) IsEmpty() bool {
	return strings.TrimSpace(s.ProjectRoot) == "" &&
		strings.TrimSpace(s.RuleDigest) == "" &&
		len(s.CompletedEdits) == 0 &&
		len(s.RecentFailures) == 0 &&
		len(s.PendingTodos) == 0 &&
		!s.UnknownSideEffect
}

// TaskStateProvider returns a fresh TaskStateSnapshot for the currently active
// project and session at compaction time.
type TaskStateProvider func() TaskStateSnapshot

// DevCompactor composes ThinkingPruner with deterministic content-level
// task-state compaction (#416). It preserves:
//  1. Leading system messages and the initial user goal (Turn 1 user message).
//  2. A bounded, redacted [Task State Checkpoint] refreshed from live State
//     (replacing any prior checkpoint so switched-project rules never leak).
//  3. At least KeepRecent trailing messages without ever splitting an assistant
//     tool_use message from its matching tool_result messages.
type DevCompactor struct {
	// Thinking optionally runs protocol-aware historical thinking pruning first.
	Thinking *ThinkingPruner

	// State supplies live active-project conventions, completed edits, recent
	// failures, pending TODOs, and unknown-side-effect flags.
	State TaskStateProvider

	// CompactThreshold triggers content-level compaction when occupancy ratio
	// remains >= threshold after Thinking pruning. Zero defaults to
	// DefaultCompactThreshold (0.80).
	CompactThreshold float64

	// ContextWindow overrides context window size for occupancy checks when
	// Thinking is nil or Thinking's ContextWindow is 0.
	ContextWindow int

	// ReservedOutputTokens overrides output headroom for occupancy checks.
	ReservedOutputTokens int

	// Protocol optionally specifies wire protocol for headroom estimation.
	Protocol llm.Protocol

	// MaxMessages optionally triggers content-level compaction whenever message
	// count exceeds MaxMessages (even when ContextWindow is 0).
	MaxMessages int

	// MaxChars optionally triggers content-level compaction whenever serialized
	// message characters exceed MaxChars (even when ContextWindow is 0).
	MaxChars int

	// KeepRecent is the minimum number of trailing messages kept verbatim
	// (expanded to whole atomic tool_use/tool_result units). Zero defaults to
	// DefaultCompactKeepRecent (6).
	KeepRecent int

	// MaxCheckpointBytes caps the rendered [Task State Checkpoint] text.
	// Zero defaults to DefaultMaxCheckpointBytes (4096).
	MaxCheckpointBytes int

	// Redact optionally scrubs secrets from all checkpoint fields before insertion
	// (e.g. scrubber.RedactOverlapping).
	Redact func(string) string
}

// Validate checks DevCompactor configuration invariants.
func (c *DevCompactor) Validate() error {
	if c == nil {
		return nil
	}
	if c.Thinking != nil {
		if err := c.Thinking.Validate(); err != nil {
			return err
		}
	}
	thresh := c.CompactThreshold
	if thresh == 0 {
		thresh = DefaultCompactThreshold
	}
	if math.IsNaN(thresh) || math.IsInf(thresh, 0) || thresh <= 0 || thresh > 1 {
		return fmt.Errorf("agent: invalid DevCompactor CompactThreshold %v (must be in (0, 1])", thresh)
	}
	if c.ContextWindow < 0 {
		return fmt.Errorf("agent: invalid DevCompactor ContextWindow %d", c.ContextWindow)
	}
	if c.ReservedOutputTokens < 0 {
		return fmt.Errorf("agent: invalid DevCompactor ReservedOutputTokens %d", c.ReservedOutputTokens)
	}
	if c.MaxMessages < 0 {
		return fmt.Errorf("agent: invalid DevCompactor MaxMessages %d", c.MaxMessages)
	}
	if c.MaxChars < 0 {
		return fmt.Errorf("agent: invalid DevCompactor MaxChars %d", c.MaxChars)
	}
	if c.KeepRecent < 0 {
		return fmt.Errorf("agent: invalid DevCompactor KeepRecent %d", c.KeepRecent)
	}
	if c.MaxCheckpointBytes < 0 {
		return fmt.Errorf("agent: invalid DevCompactor MaxCheckpointBytes %d", c.MaxCheckpointBytes)
	}
	return nil
}

// Compact implements Compactor for automatic pre-LLM-step history management.
func (c *DevCompactor) Compact(ctx context.Context, messages []llm.Message) ([]llm.Message, error) {
	return c.CompactWithForce(ctx, messages, false)
}

// CompactForced unconditionally performs content-level compaction (e.g. for
// explicit `doro.compact()` requests), preserving Turn 1 goal, live checkpoint,
// and recent atomic tool pairs.
func (c *DevCompactor) CompactForced(ctx context.Context, messages []llm.Message) ([]llm.Message, error) {
	return c.CompactWithForce(ctx, messages, true)
}

// CompactWithForce runs ThinkingPruner first, then performs deterministic
// content-level compaction when occupancy/size thresholds are exceeded or force
// is true.
func (c *DevCompactor) CompactWithForce(ctx context.Context, messages []llm.Message, force bool) ([]llm.Message, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if c == nil {
		return cloneMessages(messages), nil
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if len(messages) == 0 {
		return nil, nil
	}

	// Stage 1: Thinking pruning first (preserves all content blocks).
	// Propagate DevCompactor's ContextWindow/ReservedOutputTokens/Protocol
	// overrides into ThinkingPruner when ThinkingPruner omitted them.
	working := cloneMessages(messages)
	if pruner := c.effectiveThinkingPruner(); pruner != nil {
		pruned, err := pruner.Compact(ctx, working)
		if err != nil {
			return nil, err
		}
		working = pruned
	}

	// Stage 2: Check whether content-level compaction is triggered.
	if !force && !c.shouldCompactContent(working) {
		return working, nil
	}

	// Stage 3: Deterministic content-level compaction.
	compacted, err := c.compactContent(working, force)
	if err != nil {
		return nil, err
	}
	if err := ValidateMessagePairs(compacted); err != nil {
		return nil, fmt.Errorf("agent: DevCompactor produced invalid message pairing: %w", err)
	}
	return compacted, nil
}

// IsCheckpointMessage reports whether m is a synthetic DevCompactor checkpoint.
func IsCheckpointMessage(m llm.Message) bool {
	if m.Role != llm.RoleUser || len(m.Blocks) != 1 || m.Blocks[0].Type != llm.BlockText {
		return false
	}
	text := m.Blocks[0].Text
	return text == taskStateCheckpointHeader || strings.HasPrefix(text, taskStateCheckpointHeader+"\n")
}

func (c *DevCompactor) effectiveThinkingPruner() *ThinkingPruner {
	if c == nil || c.Thinking == nil {
		return nil
	}
	cfg := c.Thinking.cfg
	changed := false
	if cfg.ContextWindow <= 0 && c.ContextWindow > 0 {
		cfg.ContextWindow = c.ContextWindow
		changed = true
	}
	if cfg.ReservedOutputTokens <= 0 && c.ReservedOutputTokens > 0 {
		cfg.ReservedOutputTokens = c.ReservedOutputTokens
		changed = true
	}
	if !llm.IsConcreteProtocol(cfg.Protocol) && llm.IsConcreteProtocol(c.Protocol) {
		cfg.Protocol = c.Protocol
		changed = true
	}
	if !changed {
		return c.Thinking
	}
	return NewThinkingPruner(cfg)
}

func (c *DevCompactor) shouldCompactContent(msgs []llm.Message) bool {
	if c.MaxMessages > 0 && len(msgs) > c.MaxMessages {
		return true
	}
	if c.MaxChars > 0 && countMessagesChars(msgs) > c.MaxChars {
		return true
	}

	ctxWindow := c.ContextWindow
	reserved := c.ReservedOutputTokens
	proto := c.Protocol
	if c.Thinking != nil {
		if ctxWindow <= 0 {
			ctxWindow = c.Thinking.cfg.ContextWindow
		}
		if reserved <= 0 {
			reserved = c.Thinking.cfg.ReservedOutputTokens
		}
		if !llm.IsConcreteProtocol(proto) {
			proto = c.Thinking.cfg.Protocol
		}
	}
	if ctxWindow <= 0 {
		return false
	}

	thresh := c.CompactThreshold
	if thresh == 0 {
		thresh = DefaultCompactThreshold
	}
	est := estimateContextOccupancy(nil, msgs, "", nil, proto, ctxWindow, reserved, 0, 0)
	if est.AvailableWindow <= 0 {
		return true
	}
	return est.Ratio >= thresh
}

func (c *DevCompactor) compactContent(msgs []llm.Message, force bool) ([]llm.Message, error) {
	// Separate leading system messages.
	var systemPrefix []llm.Message
	idx := 0
	for idx < len(msgs) && msgs[idx].Role == llm.RoleSystem {
		systemPrefix = append(systemPrefix, msgs[idx].Clone())
		idx++
	}

	// Partition non-system messages into atomic tool_use/tool_result units.
	// Keep the first non-system RoleUser message as the Turn-1 goal even if the
	// user's prompt happens to begin with "[Task State Checkpoint]", and strip
	// any subsequent synthetic [Task State Checkpoint] messages so stale project
	// rules never survive across project switches or repeated compactions.
	rawUnits := groupHistoryUnits(msgs[idx:])
	units := make([][]llm.Message, 0, len(rawUnits))
	hadPriorCheckpoint := false
	goalUnitIdx := -1
	for _, u := range rawUnits {
		if len(u) == 1 && u[0].Role == llm.RoleUser {
			if goalUnitIdx < 0 {
				goalUnitIdx = len(units)
				units = append(units, u)
				continue
			}
			if IsCheckpointMessage(u[0]) {
				hadPriorCheckpoint = true
				continue
			}
		}
		units = append(units, u)
	}
	if len(units) == 0 {
		return systemPrefix, nil
	}

	keepRecent := c.KeepRecent
	if keepRecent <= 0 {
		keepRecent = DefaultCompactKeepRecent
	}

	// Collect trailing atomic units after the goal unit until we have at least
	// keepRecent messages (never splitting an assistant tool_use from its tool_result).
	tailStart := len(units)
	tailMsgs := 0
	minTailStart := 0
	if goalUnitIdx >= 0 {
		minTailStart = goalUnitIdx + 1
	}
	for i := len(units) - 1; i >= minTailStart; i-- {
		if tailMsgs >= keepRecent && tailStart < len(units) {
			break
		}
		tailStart = i
		tailMsgs += len(units[i])
	}

	// Count omitted messages between goal (or start) and tailStart.
	droppedMsgs := 0
	for i := 0; i < tailStart; i++ {
		if i == goalUnitIdx {
			continue
		}
		droppedMsgs += len(units[i])
	}

	var snap TaskStateSnapshot
	if c.State != nil {
		snap = c.State()
	}

	// Decide whether to emit a refreshed checkpoint:
	//   - Always emit when earlier messages were dropped in this pass.
	//   - Refresh a prior checkpoint (or forced compaction) only when live state
	//     is non-empty so we never emit a bare empty header stub.
	needCheckpoint := droppedMsgs > 0 || (!snap.IsEmpty() && (hadPriorCheckpoint || force))
	if !needCheckpoint && !hadPriorCheckpoint && droppedMsgs == 0 {
		return cloneMessages(msgs), nil
	}

	out := make([]llm.Message, 0, len(systemPrefix)+tailMsgs+2)
	out = append(out, systemPrefix...)
	if goalUnitIdx >= 0 {
		for _, m := range units[goalUnitIdx] {
			out = append(out, m.Clone())
		}
	}
	if needCheckpoint {
		checkpointText := c.renderCheckpoint(snap, droppedMsgs)
		out = append(out, llm.TextMessage(llm.RoleUser, checkpointText))
	}
	for i := tailStart; i < len(units); i++ {
		for _, m := range units[i] {
			out = append(out, m.Clone())
		}
	}
	return out, nil
}

func (c *DevCompactor) scrub(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || c.Redact == nil {
		return s
	}
	return c.Redact(s)
}

func (c *DevCompactor) renderCheckpoint(snap TaskStateSnapshot, droppedMsgs int) string {
	maxBytes := c.MaxCheckpointBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxCheckpointBytes
	}

	rendered := c.formatCheckpoint(snap, droppedMsgs, 0)
	if len(rendered) > maxBytes {
		// Re-render with per-section budgets so a huge RuleDigest or edit list
		// never starves RecentFailures or PendingTodos before hard truncation.
		sectionBudget := max(128, maxBytes/4)
		rendered = c.formatCheckpoint(snap, droppedMsgs, sectionBudget)
	}
	if len(rendered) <= maxBytes {
		return rendered
	}
	if maxBytes <= len(checkpointTruncatedSuffix) {
		return truncateUTF8String(rendered, maxBytes)
	}
	cut := truncateUTF8String(rendered, maxBytes-len(checkpointTruncatedSuffix))
	return cut + checkpointTruncatedSuffix
}

func (c *DevCompactor) formatCheckpoint(snap TaskStateSnapshot, droppedMsgs int, sectionBudget int) string {
	var b strings.Builder
	b.WriteString(taskStateCheckpointHeader)
	if droppedMsgs > 0 {
		fmt.Fprintf(&b, "\nOmitted earlier messages: %d", droppedMsgs)
	}
	if snap.UnknownSideEffect {
		b.WriteString("\nWARNING: Previous interrupted turn had an unknown write/command outcome. Inspect on-disk state before re-running any mutating action; do NOT blindly replay writes.")
	}
	if root := c.scrub(snap.ProjectRoot); root != "" {
		fmt.Fprintf(&b, "\nProject Root: %s", root)
	}
	if digest := c.scrub(snap.RuleDigest); digest != "" {
		if sectionBudget > 0 && len(digest) > sectionBudget {
			digest = truncateSection(digest, sectionBudget)
		}
		fmt.Fprintf(&b, "\nActive Project Rules:\n%s", digest)
	}

	writeList := func(title string, items []string) {
		var clean []string
		for _, item := range items {
			if v := c.scrub(item); v != "" {
				clean = append(clean, v)
			}
		}
		if len(clean) == 0 {
			return
		}
		var sb strings.Builder
		fmt.Fprintf(&sb, "\n%s:", title)
		for _, item := range clean {
			fmt.Fprintf(&sb, "\n- %s", item)
		}
		sec := sb.String()
		if sectionBudget > 0 && len(sec) > sectionBudget {
			sec = truncateSection(sec, sectionBudget)
		}
		b.WriteString(sec)
	}

	writeList("Completed Edits", snap.CompletedEdits)
	writeList("Recent Failures", snap.RecentFailures)
	writeList("Pending TODOs", snap.PendingTodos)

	rendered := b.String()
	if c.Redact != nil {
		rendered = c.Redact(rendered)
	}
	return rendered
}

func truncateSection(s string, maxBytes int) string {
	const ellipsis = "... [trimmed]"
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	if maxBytes <= len(ellipsis) {
		return truncateUTF8String(s, maxBytes)
	}
	return truncateUTF8String(s, maxBytes-len(ellipsis)) + ellipsis
}

func truncateUTF8String(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	s = s[:maxBytes]
	n := len(s)
	start := max(0, n-utf8.UTFMax)
	for i := n - 1; i >= start; i-- {
		if utf8.RuneStart(s[i]) {
			if !utf8.FullRuneInString(s[i:]) {
				return s[:i]
			}
			break
		}
	}
	return s
}
