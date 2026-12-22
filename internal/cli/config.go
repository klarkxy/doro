package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/doro/internal/mcpserver"
	"github.com/klarkxy/doro/internal/preset"
	"github.com/klarkxy/doro/mode"
)

// Mode identifies a user-facing doro execution mode.
type Mode string

const (
	ModeAgent  Mode = "agent"
	ModePrompt Mode = "prompt"
	ModeRun    Mode = "run"
	ModeREPL   Mode = "repl"
	ModeMCP    Mode = "mcp"
)

func (m Mode) isAgentMode() bool {
	return m == ModeAgent || m == ModePrompt
}

func (m Mode) usesModelConfig() bool {
	return m == ModeAgent || m == ModePrompt
}

// CommonFlags holds CLI flags shared across execution modes so presets, limits,
// modules-dir, and trust mode resolve identically everywhere.
type CommonFlags struct {
	Presets        []string
	ModulesDir     string
	TrustMode      bool
	Timeout        time.Duration
	MaxResultBytes int
	MaxLogBytes    int
	ShowConfig     bool

	// Mode-specific optional fields reflected in EffectiveConfig when applicable.
	MaxSessions int
	AllowNested bool
	JSONOutput  bool
	ConfigPath  string
}

// DefaultCommonFlags returns a CommonFlags populated with runtime defaults.
func DefaultCommonFlags() CommonFlags {
	return CommonFlags{
		Presets:        []string{},
		Timeout:        mode.DefaultTimeout,
		MaxResultBytes: mode.DefaultMaxResultBytes,
		MaxLogBytes:    mode.DefaultMaxLogBytes,
	}
}

// EffectiveConfig is the queryable, secret-free effective configuration for any mode.
type EffectiveConfig struct {
	Mode              Mode          `json:"mode"`
	Presets           []string      `json:"presets"`
	PresetDetails     []preset.Info `json:"preset_details"`
	RegisteredModules []string      `json:"registered_modules"`
	ModulesDir        string        `json:"modules_dir,omitempty"`
	TrustMode         bool          `json:"trust_mode"`
	TrustModeRequired bool          `json:"trust_mode_required"`
	TrustModeReason   string        `json:"trust_mode_reason"`
	Nesting           NestingState  `json:"nesting"`
	AllowNested       bool          `json:"allow_nested,omitempty"`
	Timeout           string        `json:"timeout"`
	TimeoutMS         int64         `json:"timeout_ms"`
	MaxResultBytes    int           `json:"max_result_bytes"`
	MaxLogBytes       int           `json:"max_log_bytes"`
	MaxSessions       int           `json:"max_sessions,omitempty"`
	JSONOutput        bool          `json:"json_output,omitempty"`
	ModelConfigUsed   bool          `json:"model_config_used"`
}

// Validate checks shared numeric bounds across all modes.
func (f CommonFlags) Validate(m Mode) error {
	if f.Timeout <= 0 {
		return fmt.Errorf("--timeout must be > 0 (got %s)", f.Timeout)
	}
	if f.MaxResultBytes <= 0 {
		return fmt.Errorf("--max-result-bytes must be > 0 (got %d)", f.MaxResultBytes)
	}
	if f.MaxLogBytes <= 0 {
		return fmt.Errorf("--max-log-bytes must be > 0 (got %d)", f.MaxLogBytes)
	}
	if m == ModeMCP && f.MaxSessions <= 0 {
		return fmt.Errorf("--max-sessions must be > 0 (got %d)", f.MaxSessions)
	}
	return nil
}

// presetListFlag implements flag.Value for repeatable and/or comma-separated --preset flags.
type presetListFlag struct {
	values []string
	seen   map[string]bool
}

func (p *presetListFlag) String() string {
	if p == nil || len(p.values) == 0 {
		return ""
	}
	return strings.Join(p.values, ",")
}

func (p *presetListFlag) Set(raw string) error {
	parts := strings.Split(raw, ",")
	if len(parts) == 0 {
		return errors.New("preset name must not be empty")
	}
	if p.seen == nil {
		p.seen = make(map[string]bool)
	}
	for _, part := range parts {
		name := strings.TrimSpace(part)
		if name == "" {
			return fmt.Errorf("empty preset name in --preset %q", raw)
		}
		if !p.seen[name] {
			p.seen[name] = true
			p.values = append(p.values, name)
		}
	}
	return nil
}

func (p *presetListFlag) Values() []string {
	if p == nil || len(p.values) == 0 {
		return []string{}
	}
	return slices.Clone(p.values)
}

func registerCommonFlags(fs *flag.FlagSet, dst *CommonFlags, presetsFlag *presetListFlag) {
	fs.Var(presetsFlag, "preset", "explicitly enable a registered module preset (repeatable or comma-separated; default: none)")
	fs.StringVar(&dst.ModulesDir, "modules-dir", "", "optional local directory mounted as read-only virtual CommonJS modules")
	fs.BoolVar(&dst.TrustMode, "trust-mode", false, "explicitly enable trusted in-process JS execution")
	fs.DurationVar(&dst.Timeout, "timeout", mode.DefaultTimeout, "per-call JavaScript execution timeout")
	fs.IntVar(&dst.MaxResultBytes, "max-result-bytes", mode.DefaultMaxResultBytes, "maximum serialized result/preview size in bytes")
	fs.IntVar(&dst.MaxLogBytes, "max-log-bytes", mode.DefaultMaxLogBytes, "maximum foreground and background log buffer size in bytes")
	fs.BoolVar(&dst.ShowConfig, "show-config", false, "print the resolved effective configuration as JSON and exit")
}

// EffectiveConfig resolves the effective configuration for mode m and flags without starting execution.
func (a *App) EffectiveConfig(ctx context.Context, m Mode, flags CommonFlags) (EffectiveConfig, error) {
	if flags.Timeout == 0 {
		flags.Timeout = mode.DefaultTimeout
	}
	if flags.MaxResultBytes == 0 {
		flags.MaxResultBytes = mode.DefaultMaxResultBytes
	}
	if flags.MaxLogBytes == 0 {
		flags.MaxLogBytes = mode.DefaultMaxLogBytes
	}
	if m == ModeMCP && flags.MaxSessions == 0 {
		flags.MaxSessions = mcpserver.DefaultMaxSessions
	}
	if err := flags.Validate(m); err != nil {
		return EffectiveConfig{}, err
	}

	reg := a.presetRegistry()
	resolved, err := reg.Resolve(flags.Presets)
	if err != nil {
		return EffectiveConfig{}, err
	}

	if strings.TrimSpace(flags.ModulesDir) != "" {
		if _, err := mcpserver.NewDirSourceLoader(flags.ModulesDir); err != nil {
			return EffectiveConfig{}, err
		}
	}

	presetNames := make([]string, 0, len(resolved))
	anyPresetNeedsTrust := false
	for _, p := range resolved {
		presetNames = append(presetNames, strings.TrimSpace(p.Name()))
		if p.RequiresTrustMode() {
			anyPresetNeedsTrust = true
		}
	}

	registeredModules := []string{}
	if len(resolved) > 0 && (!anyPresetNeedsTrust || flags.TrustMode) {
		buildRes, err := reg.Build(ctx, presetNames, a.applyOptions(flags.TrustMode), nil)
		if err != nil {
			return EffectiveConfig{}, err
		}
		registeredModules = slices.Clone(buildRes.Modules)
		_ = buildRes.Close()
	}

	return a.assembleEffectiveConfig(m, flags, resolved, registeredModules), nil
}

func (a *App) assembleEffectiveConfig(m Mode, flags CommonFlags, resolved []preset.Preset, registeredModules []string) EffectiveConfig {
	presetNames := make([]string, 0, len(resolved))
	presetDetails := make([]preset.Info, 0, len(resolved))
	for _, p := range resolved {
		name := strings.TrimSpace(p.Name())
		presetNames = append(presetNames, name)
		presetDetails = append(presetDetails, preset.Info{
			Name:              name,
			Description:       p.Description(),
			RequiresTrustMode: p.RequiresTrustMode(),
		})
	}
	if registeredModules == nil {
		registeredModules = []string{}
	}

	policy := EvaluateTrustPolicy(m, resolved)
	nesting := DetectNesting(a.getenv)

	cfg := EffectiveConfig{
		Mode:              m,
		Presets:           presetNames,
		PresetDetails:     presetDetails,
		RegisteredModules: slices.Clone(registeredModules),
		ModulesDir:        strings.TrimSpace(flags.ModulesDir),
		TrustMode:         flags.TrustMode,
		TrustModeRequired: policy.Required,
		TrustModeReason:   policy.Reason,
		Nesting:           nesting,
		AllowNested:       flags.AllowNested,
		Timeout:           flags.Timeout.String(),
		TimeoutMS:         flags.Timeout.Milliseconds(),
		MaxResultBytes:    flags.MaxResultBytes,
		MaxLogBytes:       flags.MaxLogBytes,
		JSONOutput:        flags.JSONOutput,
		ModelConfigUsed:   m.usesModelConfig(),
	}
	if m == ModeMCP {
		cfg.MaxSessions = flags.MaxSessions
	}
	return cfg
}
