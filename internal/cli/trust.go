package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/mcpserver"
)

// ErrTrustModeRequired indicates execution was refused because --trust-mode was not explicitly enabled.
var ErrTrustModeRequired = errors.New("refusing execution without --trust-mode")

// TrustPolicy describes whether --trust-mode is required for a mode + host capability combination and why.
type TrustPolicy struct {
	Required bool
	Reason   string
}

// EvaluateTrustPolicy computes the unified trust-mode requirement for mode m and caps.
//
// Policy:
//   - Agent modes (doro, doro -p) and doro mcp run model-generated JavaScript in-process
//     without isolation or approval (#17), so --trust-mode is always required.
//   - Human-authored modes (doro run, doro repl) do not require --trust-mode by default,
//     unless an enabled host capability requires --trust-mode (fs, exec, env).
func EvaluateTrustPolicy(m Mode, caps hostcap.HostCaps) TrustPolicy {
	trustedCaps := caps.TrustRequiredNames()

	switch m {
	case ModeMCP:
		return TrustPolicy{
			Required: true,
			Reason:   "doro mcp executes model-supplied JavaScript in-process without isolation or approval",
		}
	case ModeAgent, ModePrompt, ModeACP:
		return TrustPolicy{
			Required: true,
			Reason:   "agent mode executes model-generated JavaScript in-process without isolation or approval (code and read files may contain prompt injection)",
		}
	case ModeRun, ModeREPL:
		if len(trustedCaps) > 0 {
			return TrustPolicy{
				Required: true,
				Reason:   fmt.Sprintf("selected host capabilities [%s] require --trust-mode before approval (#17) is implemented", strings.Join(trustedCaps, ", ")),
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
func CheckTrustMode(m Mode, trustMode bool, caps hostcap.HostCaps) error {
	policy := EvaluateTrustPolicy(m, caps)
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

// CheckTrustModeWithMCP enforces CheckTrustMode plus the --mcp-server trust guard.
func CheckTrustModeWithMCP(m Mode, trustMode bool, caps hostcap.HostCaps, mcpServers []string) error {
	if err := CheckTrustMode(m, trustMode, caps); err != nil {
		return err
	}
	if len(mcpServers) > 0 && !trustMode {
		return fmt.Errorf("%w: --mcp-server requires --trust-mode because downstream MCP tools run without isolation or approval (#17)", ErrTrustModeRequired)
	}
	return nil
}
