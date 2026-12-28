package agent

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"

	"github.com/klarkxy/doro/internal/llm"
)

const (
	// DefaultPruneThreshold is the default occupancy ratio (75%) at which the
	// Thinking Pruner performs a one-pass batch prune of all removable
	// historical reasoning blocks.
	DefaultPruneThreshold = 0.75

	// DefaultWarnThreshold is the default occupancy ratio (90%) at which a
	// context_limit convergence reminder is emitted if occupancy remains high
	// after pruning.
	DefaultWarnThreshold = 0.90

	defaultReservedOutputTokens   = 4096
	anthropicMinReservedOutTokens = 4096
)

// ErrContextLimitExceeded indicates estimated request input tokens exceed the
// active model's available context window even after pruning removable thinking blocks.
var ErrContextLimitExceeded = errors.New("agent: context window limit exceeded")

// OccupancySource identifies how a ContextEstimate was derived.
type OccupancySource string

const (
	// OccupancySourceNone means no reliable context window capacity is known.
	OccupancySourceNone OccupancySource = "none"
	// OccupancySourceProviderDelta anchors on the provider's latest reported
	// single-request input tokens plus deterministic deltas for subsequent
	// messages, system/tool definition changes, and pruned thinking blocks.
	OccupancySourceProviderDelta OccupancySource = "provider_delta"
	// OccupancySourceHeuristic estimates prompt tokens from serialized message,
	// system, and tool-definition byte lengths when no provider baseline exists yet.
	OccupancySourceHeuristic OccupancySource = "heuristic"
)

// OccupancyConfidence reflects the reliability of a ContextEstimate.
type OccupancyConfidence string

const (
	OccupancyConfidenceNone   OccupancyConfidence = "none"
	OccupancyConfidenceHigh   OccupancyConfidence = "high"
	OccupancyConfidenceMedium OccupancyConfidence = "medium"
	OccupancyConfidenceLow    OccupancyConfidence = "low"
)

// ContextEstimate summarizes estimated context window occupancy for the next LLM step.
type ContextEstimate struct {
	ContextWindow   int                 `json:"context_window,omitempty"`
	ReservedOutput  int                 `json:"reserved_output,omitempty"`
	AvailableWindow int                 `json:"available_window,omitempty"`
	EstimatedTokens int64               `json:"estimated_tokens,omitempty"`
	Ratio           float64             `json:"ratio,omitempty"`
	Source          OccupancySource     `json:"source"`
	Confidence      OccupancyConfidence `json:"confidence"`
	// Reliable is true when anchored on a provider input-token baseline
	// (OccupancySourceProviderDelta). Heuristic estimates have ContextWindow > 0
	// (enabling soft pruning/reminders) but Reliable == false so low-confidence
	// byte heuristics do not emit misleading "reliable" token counts or hard-fail
	// requests that the provider may still accept.
	Reliable bool `json:"reliable"`
}

// ContextBaselineSnapshot captures the Loop's latest provider-anchored input
// token baseline so hosts that reconstruct a Loop per turn (such as
// window.DoroParticipant) can hand off provider_delta continuity across turns.
type ContextBaselineSnapshot struct {
	Valid               bool
	Model               string
	InputTokens         int64
	MsgCount            int
	OverheadChars       int
	PrunedCharsSinceRef int
}

// ThinkingPrunerConfig configures the built-in ThinkingPruner Compactor.
type ThinkingPrunerConfig struct {
	// PruneThreshold triggers one-pass batch pruning when occupancy >= threshold.
	// Zero defaults to DefaultPruneThreshold (0.75).
	PruneThreshold float64
	// WarnThreshold triggers a context_limit convergence reminder if occupancy
	// remains >= threshold after pruning. Zero defaults to DefaultWarnThreshold (0.90).
	WarnThreshold float64
	// ReservedOutputTokens optionally overrides reserved output token headroom.
	// Zero derives headroom from Config.MaxTokens / Capabilities.MaxOutputTokens / default.
	ReservedOutputTokens int
	// ContextWindow optionally overrides the active model's context window
	// (useful for standalone Compact calls or explicit host overrides; 0 uses Capabilities).
	ContextWindow int
	// Protocol optionally sets the concrete wire protocol used for standalone
	// Compact calls (and as fallback when Loop has no ProtocolProvider).
	Protocol llm.Protocol
	// Compat optionally sets compatibility flags for standalone Compact calls.
	Compat llm.CompatConfig
	// Policy optionally overrides the protocol reasoning retention policy.
	// When nil, RunTurn derives it from Client / Config.Protocol / Config.Model /
	// Config.Compat, and standalone Compact derives it from Config.Protocol / Config.Compat.
	Policy *llm.ReasoningPrunePolicy
}

func (c ThinkingPrunerConfig) normalized() (ThinkingPrunerConfig, error) {
	out := c
	if out.PruneThreshold == 0 {
		out.PruneThreshold = DefaultPruneThreshold
	}
	if out.WarnThreshold == 0 {
		out.WarnThreshold = DefaultWarnThreshold
	}
	if math.IsNaN(out.PruneThreshold) || math.IsInf(out.PruneThreshold, 0) || out.PruneThreshold <= 0 || out.PruneThreshold > 1 {
		return ThinkingPrunerConfig{}, fmt.Errorf("agent: invalid ThinkingPruner PruneThreshold %v (must be in (0, 1])", out.PruneThreshold)
	}
	if math.IsNaN(out.WarnThreshold) || math.IsInf(out.WarnThreshold, 0) || out.WarnThreshold <= 0 || out.WarnThreshold > 1 {
		return ThinkingPrunerConfig{}, fmt.Errorf("agent: invalid ThinkingPruner WarnThreshold %v (must be in (0, 1])", out.WarnThreshold)
	}
	if out.WarnThreshold < out.PruneThreshold {
		return ThinkingPrunerConfig{}, fmt.Errorf("agent: ThinkingPruner WarnThreshold (%v) must be >= PruneThreshold (%v)", out.WarnThreshold, out.PruneThreshold)
	}
	if out.ReservedOutputTokens < 0 {
		return ThinkingPrunerConfig{}, fmt.Errorf("agent: invalid ThinkingPruner ReservedOutputTokens %d", out.ReservedOutputTokens)
	}
	if out.ContextWindow < 0 {
		return ThinkingPrunerConfig{}, fmt.Errorf("agent: invalid ThinkingPruner ContextWindow %d", out.ContextWindow)
	}
	if err := out.Compat.Validate(); err != nil {
		return ThinkingPrunerConfig{}, fmt.Errorf("agent: %w", err)
	}
	out.Protocol = llm.NormalizeProtocol(out.Protocol)
	out.Compat = out.Compat.Clone()
	if c.Policy != nil {
		p := *c.Policy
		out.Policy = &p
	}
	return out, nil
}

// ThinkingPruner is the built-in default Compactor implementing minimal,
// explainable context management: it preserves ALL user inputs, assistant text,
// executed scripts (both successful and failed), and tool results, and only
// batch-prunes protocol-removable historical thinking blocks once occupancy
// reaches PruneThreshold.
type ThinkingPruner struct {
	cfg ThinkingPrunerConfig

	mu              sync.Mutex
	lastPrunedCount int
}

// NewThinkingPruner constructs a ThinkingPruner with cfg. Invalid thresholds
// are surfaced via Validate() and agent.NewLoop().
func NewThinkingPruner(cfg ThinkingPrunerConfig) *ThinkingPruner {
	norm, err := cfg.normalized()
	if err != nil {
		return &ThinkingPruner{cfg: cfg}
	}
	return &ThinkingPruner{cfg: norm}
}

// Validate checks ThinkingPruner's configuration.
func (p *ThinkingPruner) Validate() error {
	if p == nil {
		return nil
	}
	_, err := p.cfg.normalized()
	return err
}

// LastPrunedMessageCount returns the history length covered by the most recent
// prune pass (for cache-stability diagnostics and tests).
func (p *ThinkingPruner) LastPrunedMessageCount() int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastPrunedCount
}

// Compact implements Compactor for standalone use outside RunTurn.
// When ContextWindow is unknown (<= 0) or p is nil, messages are returned unmodified.
func (p *ThinkingPruner) Compact(ctx context.Context, messages []llm.Message) ([]llm.Message, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if p == nil {
		return cloneMessages(messages), nil
	}
	norm, err := p.cfg.normalized()
	if err != nil {
		return nil, err
	}
	if norm.ContextWindow <= 0 {
		return cloneMessages(messages), nil
	}
	policy := llm.DefaultReasoningPrunePolicy(norm.Protocol, norm.Compat)
	if norm.Policy != nil {
		policy = *norm.Policy
	}
	est := estimateContextOccupancy(nil, messages, "", nil, norm.Protocol, norm.ContextWindow, norm.ReservedOutputTokens, 0, 0)
	res := p.evaluateAndPrune(messages, est, policy, 0)
	return res.Messages, nil
}

type prunePassResult struct {
	Messages            []llm.Message
	Pruned              bool
	RemovedBlocks       int
	RemovedChars        int
	RemovedBaselineChar int
	EstimateBefore      ContextEstimate
	EstimateAfter       ContextEstimate
	WarnContextLimit    bool
	ExceedsWindow       bool
}

func (p *ThinkingPruner) evaluateAndPrune(
	messages []llm.Message,
	est ContextEstimate,
	policy llm.ReasoningPrunePolicy,
	baselineMsgCount int,
) prunePassResult {
	out := prunePassResult{
		Messages:       messages,
		EstimateBefore: est,
		EstimateAfter:  est,
	}
	if p == nil {
		return out
	}

	norm, err := p.cfg.normalized()
	if err != nil {
		norm = ThinkingPrunerConfig{
			PruneThreshold: DefaultPruneThreshold,
			WarnThreshold:  DefaultWarnThreshold,
		}
	}

	// Without a declared positive context window, skip automatic percentage
	// pruning cleanly and preserve existing budgets and provider error handling.
	if est.ContextWindow <= 0 {
		return out
	}

	if est.AvailableWindow <= 0 {
		out.ExceedsWindow = true
		return out
	}

	// Below PruneThreshold -> operate normally without touching history.
	if est.Ratio < norm.PruneThreshold {
		return out
	}

	// At or above PruneThreshold -> inspect whether any removable historical
	// thinking blocks exist before mutating history (avoid unnecessary cache busts).
	// Never strip all blocks from an assistant message that has no non-thinking
	// content, so we never produce invalid empty assistant turns.
	activeStart := llm.ActiveTurnStartIndex(messages)
	msgCanPrune := make([]bool, len(messages))
	removableCount := 0
	for i, m := range messages {
		if m.Role != llm.RoleAssistant || len(m.Blocks) == 0 {
			continue
		}
		prunableInMsg := 0
		keptInMsg := 0
		for _, b := range m.Blocks {
			if policy.CanPruneBlock(i, activeStart, m.Role, b) {
				prunableInMsg++
			} else {
				keptInMsg++
			}
		}
		if prunableInMsg > 0 && keptInMsg > 0 {
			msgCanPrune[i] = true
			removableCount += prunableInMsg
		}
	}

	if removableCount > 0 {
		prunedMsgs := make([]llm.Message, len(messages))
		removedBlocks := 0
		removedChars := 0
		removedBaselineChars := 0
		for i, m := range messages {
			if !msgCanPrune[i] {
				prunedMsgs[i] = m.Clone()
				continue
			}
			var kept []llm.ContentBlock
			for _, b := range m.Blocks {
				if policy.CanPruneBlock(i, activeStart, m.Role, b) {
					removedBlocks++
					sz := blockCharSize(b)
					removedChars += sz
					if baselineMsgCount > 0 && i < baselineMsgCount {
						removedBaselineChars += sz
					}
					continue
				}
				kept = append(kept, b.Clone())
			}
			prunedMsgs[i] = llm.Message{
				Role:   m.Role,
				Blocks: kept,
			}
		}

		p.mu.Lock()
		p.lastPrunedCount = len(prunedMsgs)
		p.mu.Unlock()

		out.Messages = prunedMsgs
		out.Pruned = true
		out.RemovedBlocks = removedBlocks
		out.RemovedChars = removedChars
		out.RemovedBaselineChar = removedBaselineChars

		after := est
		removedTokens := estimateTokensFromChars(removedChars)
		after.EstimatedTokens = max(0, est.EstimatedTokens-removedTokens)
		if after.AvailableWindow > 0 {
			after.Ratio = float64(after.EstimatedTokens) / float64(after.AvailableWindow)
		}
		out.EstimateAfter = after
	}

	// Post-prune checks against available window and WarnThreshold (90%).
	// Hard-stop with ErrContextLimitExceeded only when backed by a reliable
	// provider_delta baseline (or when AvailableWindow <= 0); low-confidence
	// heuristic estimates trigger the soft context_limit convergence reminder
	// instead of false-failing a request the provider may still accept.
	if out.EstimateAfter.Reliable && out.EstimateAfter.EstimatedTokens > int64(out.EstimateAfter.AvailableWindow) {
		out.ExceedsWindow = true
	} else if out.EstimateAfter.Ratio >= norm.WarnThreshold {
		out.WarnContextLimit = true
	}

	return out
}

// contextBaseline records the last completed provider request's real input token
// footprint so subsequent steps can estimate context occupancy via provider_delta
// instead of pure heuristics.
type contextBaseline struct {
	valid               bool
	model               string
	inputTokens         int64
	msgCount            int
	overheadChars       int
	prunedCharsSinceRef int
}

func (b *contextBaseline) reset() {
	*b = contextBaseline{}
}

func (b *contextBaseline) record(model string, inputTokens int64, msgCount int, overheadChars int) {
	b.valid = true
	b.model = model
	b.inputTokens = inputTokens
	b.msgCount = msgCount
	b.overheadChars = overheadChars
	b.prunedCharsSinceRef = 0
}

func (b *contextBaseline) recordPrunedBaselineChars(n int) {
	if b.valid && n > 0 {
		b.prunedCharsSinceRef += n
	}
}

func (b contextBaseline) snapshot() ContextBaselineSnapshot {
	return ContextBaselineSnapshot{
		Valid:               b.valid,
		Model:               b.model,
		InputTokens:         b.inputTokens,
		MsgCount:            b.msgCount,
		OverheadChars:       b.overheadChars,
		PrunedCharsSinceRef: b.prunedCharsSinceRef,
	}
}

func baselineFromSnapshot(s ContextBaselineSnapshot) contextBaseline {
	if !s.Valid || s.InputTokens <= 0 || s.MsgCount < 0 {
		return contextBaseline{}
	}
	return contextBaseline{
		valid:               true,
		model:               s.Model,
		inputTokens:         s.InputTokens,
		msgCount:            s.MsgCount,
		overheadChars:       s.OverheadChars,
		prunedCharsSinceRef: s.PrunedCharsSinceRef,
	}
}

func resolveReservedOutputTokens(proto llm.Protocol, contextWindow, explicitReserved, reqMaxTokens, capMaxOutput int) int {
	if contextWindow <= 0 {
		return 0
	}
	if explicitReserved > 0 {
		return explicitReserved
	}
	if reqMaxTokens > 0 {
		return reqMaxTokens
	}
	if capMaxOutput > 0 {
		return min(capMaxOutput, contextWindow/4)
	}
	if llm.NormalizeProtocol(proto) == llm.ProtocolAnthropic {
		return min(anthropicMinReservedOutTokens, contextWindow)
	}
	return min(defaultReservedOutputTokens, contextWindow/8)
}

func overheadCharSize(system string, tools []llm.ToolDef) int {
	n := len(system)
	for _, t := range tools {
		n += len(t.Name) + len(t.Description) + len(t.Parameters)
	}
	return n
}

func blockCharSize(b llm.ContentBlock) int {
	switch b.Type {
	case llm.BlockText:
		return len(b.Text)
	case llm.BlockThinking:
		if b.Thinking != nil {
			return len(b.Thinking.Text) + len(b.Thinking.Signature)
		}
	case llm.BlockToolCall:
		if b.ToolCall != nil {
			return len(b.ToolCall.ID) + len(b.ToolCall.Name) + len(b.ToolCall.Arguments)
		}
	case llm.BlockToolResult:
		if b.ToolResult != nil {
			return len(b.ToolResult.ToolCallID) + len(b.ToolResult.Name) + len(b.ToolResult.Content)
		}
	case llm.BlockProvider:
		if b.Provider != nil {
			return len(b.Provider.Kind) + len(b.Provider.Data)
		}
	}
	return 0
}

func estimateTokensFromChars(chars int) int64 {
	if chars <= 0 {
		return 0
	}
	return (int64(chars) + 3) / 4
}

func estimateMessagesTokens(msgs []llm.Message) int64 {
	if len(msgs) == 0 {
		return 0
	}
	var chars int
	for _, m := range msgs {
		for _, b := range m.Blocks {
			chars += blockCharSize(b)
		}
	}
	// Include modest per-message framing overhead (+4 tokens per message).
	return estimateTokensFromChars(chars) + int64(len(msgs))*4
}

func estimateContextOccupancy(
	baseline *contextBaseline,
	msgs []llm.Message,
	system string,
	tools []llm.ToolDef,
	proto llm.Protocol,
	contextWindow int,
	explicitReserved int,
	reqMaxTokens int,
	capMaxOutput int,
) ContextEstimate {
	if contextWindow <= 0 {
		return ContextEstimate{
			Source:     OccupancySourceNone,
			Confidence: OccupancyConfidenceNone,
			Reliable:   false,
		}
	}

	reserved := resolveReservedOutputTokens(proto, contextWindow, explicitReserved, reqMaxTokens, capMaxOutput)
	available := contextWindow - reserved
	if available < 0 {
		available = 0
	}

	curOverhead := overheadCharSize(system, tools)

	if baseline != nil && baseline.valid && baseline.msgCount >= 0 && baseline.msgCount <= len(msgs) {
		deltaNew := estimateMessagesTokens(msgs[baseline.msgCount:])
		deltaOverhead := estimateTokensFromChars(curOverhead) - estimateTokensFromChars(baseline.overheadChars)
		deltaPruned := estimateTokensFromChars(baseline.prunedCharsSinceRef)

		estTokens := baseline.inputTokens + deltaNew + deltaOverhead - deltaPruned
		if estTokens < 0 {
			estTokens = 0
		}

		conf := OccupancyConfidenceHigh
		if deltaNew != 0 || deltaOverhead != 0 || deltaPruned != 0 {
			conf = OccupancyConfidenceMedium
		}

		ratio := 0.0
		if available > 0 {
			ratio = float64(estTokens) / float64(available)
		} else if estTokens > 0 {
			ratio = math.Inf(1)
		}

		return ContextEstimate{
			ContextWindow:   contextWindow,
			ReservedOutput:  reserved,
			AvailableWindow: available,
			EstimatedTokens: estTokens,
			Ratio:           ratio,
			Source:          OccupancySourceProviderDelta,
			Confidence:      conf,
			Reliable:        true,
		}
	}

	estTokens := estimateTokensFromChars(curOverhead) + estimateMessagesTokens(msgs)
	ratio := 0.0
	if available > 0 {
		ratio = float64(estTokens) / float64(available)
	} else if estTokens > 0 {
		ratio = math.Inf(1)
	}

	return ContextEstimate{
		ContextWindow:   contextWindow,
		ReservedOutput:  reserved,
		AvailableWindow: available,
		EstimatedTokens: estTokens,
		Ratio:           ratio,
		Source:          OccupancySourceHeuristic,
		Confidence:      OccupancyConfidenceLow,
		Reliable:        false,
	}
}

func buildContextLimitReminder(stepNum int, est ContextEstimate, pruned bool) LimitReminderEvent {
	pct := int(math.Round(est.Ratio * 100))
	qualifier := "(no removable historical thinking blocks available)"
	if pruned {
		qualifier = "even after pruning removable historical thinking blocks"
	}
	estCopy := est
	return LimitReminderEvent{
		Reason:           LimitReminderReasonContextLimit,
		Reasons:          []string{LimitReminderReasonContextLimit},
		Step:             stepNum,
		ContextOccupancy: &estCopy,
		Message: fmt.Sprintf(
			"[System context limit notice] Context window occupancy is ~%d%% (%d / %d available tokens, window %d) %s. Stop further exploration and synthesize your concise final answer now.",
			pct, est.EstimatedTokens, est.AvailableWindow, est.ContextWindow, qualifier,
		),
	}
}
