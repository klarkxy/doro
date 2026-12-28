package window

import (
	"errors"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/llm"
)

// CanSetReasoningEffort reports whether the current model profile and its
// transport can use the preference. Capability metadata alone is insufficient.
func (d *DoroParticipant) CanSetReasoningEffort() bool {
	protocol := d.reasoningProtocol()
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.effortSupportedLocked(protocol)
}

func (d *DoroParticipant) reasoningProtocol() llm.Protocol {
	if p, ok := d.client.(llm.ProtocolProvider); ok {
		return p.Protocol()
	}
	return ""
}

func (d *DoroParticipant) effortSupportedLocked(protocol llm.Protocol) bool {
	if !d.capabilities.Reasoning.IsSupported() {
		return false
	}
	return llm.EffortFieldEnabled(protocol, d.model, d.compat)
}

// AllowsReasoningEffort checks one choice against the actual transport budget.
func (d *DoroParticipant) AllowsReasoningEffort(e llm.ReasoningEffort) bool {
	protocol := d.reasoningProtocol()
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.effortSupportedLocked(protocol) && llm.ValidateEffortBudget(protocol, d.model, e, d.capabilities, d.maxTokens) == nil
}

// SetReasoningEffort is a host preference for subsequent requests. The
// JavaScript doro.set surface retains its existing model-only allowlist.
func (d *DoroParticipant) SetReasoningEffort(e llm.ReasoningEffort) error {
	protocol := d.reasoningProtocol()
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.effortSupportedLocked(protocol) {
		return errors.New("reasoning effort is unavailable for this model connection")
	}
	if err := llm.ValidateEffortBudget(protocol, d.model, e, d.capabilities, d.maxTokens); err != nil {
		return err
	}
	d.modelGen++
	d.effort = llm.NormalizeEffort(string(e))
	d.contextBaseline = agent.ContextBaselineSnapshot{}
	return nil
}
