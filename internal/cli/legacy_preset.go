package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/klarkxy/doro/internal/hostcap"
)

// Temporary `--preset` compatibility layer inside internal/cli/ for #322.
// Maps existing `--preset coding` / `--preset readonly` flags and JSON
// `"presets"` onto orthogonal hostcap.HostCaps until #324 switches the CLI
// and config contract to `--cap` / `host_caps`.
const (
	legacyPresetCoding   = "coding"
	legacyPresetReadOnly = "readonly"
)

var (
	errUnknownLegacyPreset  = errors.New("unknown preset")
	errLegacyPresetConflict = errors.New("conflicting presets")
)

// PresetInfo describes a resolved legacy preset entry in EffectiveConfig JSON
// output (retained until #324 switches EffectiveConfig to host_caps).
type PresetInfo struct {
	Name              string `json:"name"`
	Description       string `json:"description"`
	RequiresTrustMode bool   `json:"requires_trust_mode"`
}

func resolveLegacyPresets(names []string) (hostcap.HostCaps, []PresetInfo, error) {
	if len(names) == 0 {
		return hostcap.None(), []PresetInfo{}, nil
	}
	var (
		hasCoding   bool
		hasReadOnly bool
		details     []PresetInfo
	)
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" {
			return hostcap.None(), nil, fmt.Errorf("%w: empty preset name", errUnknownLegacyPreset)
		}
		switch name {
		case legacyPresetCoding:
			if !hasCoding {
				hasCoding = true
				details = append(details, PresetInfo{
					Name:              legacyPresetCoding,
					Description:       "Host capabilities [fs, exec, env]: filesystem (read/write/edit/list/grep/glob/stat/remove), workspace (cd/pwd), exec/$, and process",
					RequiresTrustMode: true,
				})
			}
		case legacyPresetReadOnly:
			if !hasReadOnly {
				hasReadOnly = true
				details = append(details, PresetInfo{
					Name:              legacyPresetReadOnly,
					Description:       "Host capabilities [fs:read]: read-only filesystem inspection (read/list/grep/glob/stat) and workspace (cd/pwd)",
					RequiresTrustMode: false,
				})
			}
		default:
			return hostcap.None(), nil, fmt.Errorf("%w: %q (known presets: %s, %s)", errUnknownLegacyPreset, name, legacyPresetCoding, legacyPresetReadOnly)
		}
	}
	if hasCoding && hasReadOnly {
		return hostcap.None(), nil, fmt.Errorf("%w: %q cannot be combined with %q", errLegacyPresetConflict, legacyPresetCoding, legacyPresetReadOnly)
	}
	if hasCoding {
		return hostcap.FullLocal(), details, nil
	}
	if hasReadOnly {
		return hostcap.ReadOnly(), details, nil
	}
	return hostcap.None(), []PresetInfo{}, nil
}
