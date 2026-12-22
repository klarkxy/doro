package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/klarkxy/doro/internal/mcpserver"
	"github.com/klarkxy/doro/internal/preset"
)

// ErrTrustModeRequired indicates execution was refused because --trust-mode was not explicitly enabled.
var ErrTrustModeRequired = errors.New("refusing execution without --trust-mode")

// TrustPolicy describes whether --trust-mode is required for a mode + preset combination and why.
type TrustPolicy struct {
	Required bool
	Reason   string
}

// EvaluateTrustPolicy computes the unified trust-mode requirement for mode m and presets.
//
// Policy:
//   - Agent modes (doro, doro -p) and doro mcp run model-generated JavaScript in-process
//     without isolation or approval (#17), so --trust-mode is always required.
//   - Human-authored modes (doro run, doro repl) do not require --trust-mode by default,
//     unless an explicitly selected preset declares RequiresTrustMode() == true.
func EvaluateTrustPolicy(m Mode, presets []preset.Preset) TrustPolicy {
	var trustedPresets []string
	for _, p := range presets {
		if p.RequiresTrustMode() {
			trustedPresets = append(trustedPresets, p.Name())
		}
	}

	switch m {
	case ModeMCP:
		return TrustPolicy{
			Required: true,
			Reason:   "doro mcp executes model-supplied JavaScript in-process without isolation or approval",
		}
	case ModeAgent, ModePrompt:
		return TrustPolicy{
			Required: true,
			Reason:   "agent mode executes model-generated JavaScript in-process without isolation or approval (code and read files may contain prompt injection)",
		}
	case ModeRun, ModeREPL:
		if len(trustedPresets) > 0 {
			return TrustPolicy{
				Required: true,
				Reason:   fmt.Sprintf("selected preset(s) [%s] require --trust-mode before approval (#17) is implemented", strings.Join(trustedPresets, ", ")),
			}
		}
		return TrustPolicy{
			Required: false,
			Reason:   "human-authored input; --trust-mode not required",
		}
	default:
		return TrustPolicy{
			Required: false,
			Reason:   "non-executing mode",
		}
	}
}

// CheckTrustMode enforces EvaluateTrustPolicy and returns a descriptive refusal error when violated.
func CheckTrustMode(m Mode, trustMode bool, presets []preset.Preset) error {
	policy := EvaluateTrustPolicy(m, presets)
	if !policy.Required || trustMode {
		return nil
	}

	if m == ModeMCP {
		return fmt.Errorf("%w: %w", ErrTrustModeRequired, mcpserver.ErrTrustModeRequired)
	}

	return fmt.Errorf(
		"%w: refusing to run doro %s without --trust-mode (%s); pass --trust-mode to explicitly acknowledge trusted in-process execution",
		ErrTrustModeRequired, m, policy.Reason,
	)
}
