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

// SetReasoningEffort is a host preference for subsequent requests. The
// JavaScript doro.set surface retains its existing model-only allowlist.
func (d *DoroParticipant) SetReasoningEffort(e llm.ReasoningEffort) error {
	protocol := d.reasoningProtocol()
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.effortSupportedLocked(protocol) {
		return errors.New("reasoning effort is unavailable for this model connection")
	}
	if err := llm.ValidateEffort(e, d.capabilities); err != nil {
		return err
	}
	d.modelGen++
	d.effort = llm.NormalizeEffort(string(e))
	d.contextBaseline = agent.ContextBaselineSnapshot{}
	return nil
}
