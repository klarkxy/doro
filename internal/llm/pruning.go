package llm

import "strings"

// ReasoningPrunePolicy defines which reasoning/thinking blocks in conversation
// history may safely be pruned by a Thinking Pruner without violating wire
// protocol requirements or dropping opaque/signed payloads.
type ReasoningPrunePolicy struct {
	// Protocol is the active concrete wire protocol (empty/auto = unknown).
	Protocol Protocol
	// PreserveTurnReasoning, when true, preserves reasoning blocks within the
	// current active user turn (e.g. DeepSeek Reasoner multi-step tool chains).
	PreserveTurnReasoning bool
	// PreserveSignedThinking, when true, preserves signed BlockThinking blocks
	// even in completed historical turns prior to the active user turn.
	PreserveSignedThinking bool
}

// ReasoningPrunePolicyProvider may be implemented by a Client or protocol
// adapter to supply its exact reasoning-block retention policy for a model.
type ReasoningPrunePolicyProvider interface {
	ReasoningPrunePolicy(model string) ReasoningPrunePolicy
}

// DefaultReasoningPrunePolicy derives conservative protocol retention rules
// from the active protocol and compatibility switches.
func DefaultReasoningPrunePolicy(proto Protocol, compat CompatConfig) ReasoningPrunePolicy {
	return DefaultReasoningPrunePolicyForModel(proto, "", compat)
}

// DefaultReasoningPrunePolicyForModel derives conservative protocol retention
// rules from the active protocol, model name, and compatibility switches.
// Models known to require active-turn reasoning replay (such as DeepSeek
// Reasoner / R1 on OpenAI-compatible endpoints) default to PreserveTurnReasoning=true
// unless explicitly overridden via CompatConfig.PreserveTurnReasoning.
func DefaultReasoningPrunePolicyForModel(proto Protocol, model string, compat CompatConfig) ReasoningPrunePolicy {
	p := NormalizeProtocol(proto)
	preserveTurn := false
	if compat.PreserveTurnReasoning != nil {
		preserveTurn = *compat.PreserveTurnReasoning
	} else if p != ProtocolOpenAI {
		// Anthropic, OpenAI Responses, and unknown protocols conservatively
		// preserve reasoning blocks within the active user turn.
		preserveTurn = true
	} else {
		m := strings.ToLower(strings.TrimSpace(model))
		if strings.HasPrefix(m, "deepseek-reasoner") || strings.HasPrefix(m, "deepseek-r1") {
			preserveTurn = true
		}
	}
	return ReasoningPrunePolicy{
		Protocol:              p,
		PreserveTurnReasoning: preserveTurn,
	}
}

// ActiveTurnStartIndex returns the index of the latest RoleUser message in
// msgs, marking the start of the active user turn (and any ongoing assistant ->
// tool_result chain). Returns -1 if no RoleUser message is present.
func ActiveTurnStartIndex(msgs []Message) int {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == RoleUser {
			return i
		}
	}
	return -1
}

// CanPruneBlock reports whether block b at message index msgIdx (with active
// user turn starting at activeTurnStart) may safely be removed by a Thinking
// Pruner.
//
// Safety invariants:
//   - User inputs, system messages, assistant text, all tool calls (both
//     successful and failed scripts), and all tool results are NEVER pruned.
//   - Opaque BlockProvider payloads (e.g. Anthropic redacted_thinking, OpenAI
//     Responses encrypted_content, or custom provider payloads) are ALWAYS
//     preserved.
//   - Reasoning blocks required for the active tool-call turn, signed payloads
//     whose omission is not confirmed safe for the active protocol, and blocks
//     with unknown/foreign protocol or unknown block type are ALWAYS preserved.
func (p ReasoningPrunePolicy) CanPruneBlock(msgIdx, activeTurnStart int, role Role, b ContentBlock) bool {
	if role != RoleAssistant {
		return false
	}
	if b.Type != BlockThinking || b.Thinking == nil {
		// Preserves BlockText, BlockToolCall, BlockToolResult, BlockProvider,
		// and any unknown/future BlockType.
		return false
	}

	activeProto := NormalizeProtocol(p.Protocol)
	// When the active wire protocol is unknown/auto, removability cannot be
	// verified safely -> preserve conservatively.
	if !IsConcreteProtocol(activeProto) {
		return false
	}

	inActiveTurn := activeTurnStart < 0 || msgIdx >= activeTurnStart
	blockProto := NormalizeProtocol(b.Thinking.Protocol)

	// Blocks tagged with a non-empty protocol that does not match the active
	// protocol are preserved conservatively ("unknown removability").
	if blockProto != "" && blockProto != activeProto {
		return false
	}

	// Signed thinking blocks carry cryptographic/protocol integrity constraints.
	if b.Thinking.Signature != "" {
		if inActiveTurn || p.PreserveSignedThinking {
			return false
		}
		// Anthropic Messages API permits omitting thinking blocks from completed
		// user turns prior to the latest user turn; for any other protocol,
		// keep signed thinking payloads intact.
		return activeProto == ProtocolAnthropic && blockProto == ProtocolAnthropic
	}

	// Unsigned reasoning blocks inside the active user turn are preserved when
	// required by the protocol or compat setting (e.g. DeepSeek Reasoner
	// PreserveTurnReasoning, Anthropic, or OpenAI Responses).
	if inActiveTurn {
		if p.PreserveTurnReasoning {
			return false
		}
		return activeProto == ProtocolOpenAI
	}

	// Completed historical user turns under a known concrete protocol: plain
	// unsigned thinking blocks without signature or foreign tag are safe to prune.
	return true
}
