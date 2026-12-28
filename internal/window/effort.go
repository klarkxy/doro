package window

import (
	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/llm"
)

// SetReasoningEffort is a host preference for subsequent requests. The
// JavaScript doro.set surface retains its existing model-only allowlist.
func (d *DoroParticipant) SetReasoningEffort(e llm.ReasoningEffort) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := llm.ValidateEffort(e, d.capabilities); err != nil {
		return err
	}
	d.modelGen++
	d.effort = llm.NormalizeEffort(string(e))
	d.contextBaseline = agent.ContextBaselineSnapshot{}
	return nil
}
