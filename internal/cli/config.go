package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/doro/internal/agent"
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
	WorkDir        string
	MCPServers     []string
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

// DefaultTimeoutForMode returns the frontend-owned default per-call execution
// timeout for mode m (0 means unlimited).
func DefaultTimeoutForMode(m Mode) time.Duration {
	switch m {
	case ModeAgent, ModePrompt:
		return agent.DefaultToolTimeout
	case ModeMCP:
		return mcpserver.DefaultTimeout
	case ModeRun, ModeREPL:
		return 0
	default:
		return 0
	}
}

// DefaultMaxLogBytesForMode returns the default log buffer budget for mode m.
func DefaultMaxLogBytesForMode(m Mode) int {
	if m == ModeMCP {
		return mcpserver.DefaultMaxLogBytes
	}
	return mode.DefaultMaxLogBytes
}

// DefaultCommonFlags returns a CommonFlags populated with Agent-mode defaults.
// Use DefaultCommonFlagsForMode for mode-specific defaults (e.g. unlimited timeout for run/repl, 120s for mcp).
func DefaultCommonFlags() CommonFlags {
	return DefaultCommonFlagsForMode(ModeAgent)
}

// DefaultCommonFlagsForMode returns a CommonFlags populated with defaults for mode m.
// Phase 1 (v0.1) defaults to YOLO (TrustMode: true); finer-grained permission
// policies and interactive approvals are deferred to later releases.
func DefaultCommonFlagsForMode(m Mode) CommonFlags {
	return CommonFlags{
		Presets:        []string{},
		TrustMode:      true,
		Timeout:        DefaultTimeoutForMode(m),
		MaxResultBytes: mode.DefaultMaxResultBytes,
		MaxLogBytes:    DefaultMaxLogBytesForMode(m),
	}
}

// EffectiveMCPServer is the redacted downstream MCP server metadata in EffectiveConfig.
type EffectiveMCPServer struct {
	Name     string `json:"name"`
	Endpoint string `json:"endpoint"`
}

// EffectiveConfig is the queryable, secret-free effective configuration for any mode.
type EffectiveConfig struct {
	Mode              Mode                 `json:"mode"`
	Presets           []string             `json:"presets"`
	PresetDetails     []preset.Info        `json:"preset_details"`
	RegisteredModules []string             `json:"registered_modules"`
	ModulesDir        string               `json:"modules_dir,omitempty"`
	WorkDir           string               `json:"workdir,omitempty"`
	MCPServers        []EffectiveMCPServer `json:"mcp_servers,omitempty"`
	TrustMode         bool                 `json:"trust_mode"`
	TrustModeRequired bool                 `json:"trust_mode_required"`
	TrustModeReason   string               `json:"trust_mode_reason"`
	Nesting           NestingState         `json:"nesting"`
	AllowNested       bool                 `json:"allow_nested,omitempty"`
	Timeout           string               `json:"timeout"`
	TimeoutMS         int64                `json:"timeout_ms"`
	MaxResultBytes    int                  `json:"max_result_bytes"`
	MaxLogBytes       int                  `json:"max_log_bytes"`
	MaxSessions       int                  `json:"max_sessions,omitempty"`
	JSONOutput        bool                 `json:"json_output,omitempty"`
	ModelConfigUsed   bool                 `json:"model_config_used"`
}

// Validate checks shared numeric bounds and flag syntax across all modes.
func (f CommonFlags) Validate(m Mode) error {
	if f.Timeout < 0 {
		return fmt.Errorf("--timeout must be >= 0 (0 = unlimited; got %s)", f.Timeout)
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
	if _, err := preset.ParseMCPServerSpecs(f.MCPServers); err != nil {
		return err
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

type mcpServerListFlag []string

func (m *mcpServerListFlag) String() string {
	if m == nil || len(*m) == 0 {
		return ""
	}
	return strings.Join(*m, ",")
}

func (m *mcpServerListFlag) Set(raw string) error {
	if _, err := preset.ParseMCPServerSpec(raw); err != nil {
		return err
	}
	*m = append(*m, strings.TrimSpace(raw))
	return nil
}

func registerCommonFlags(fs *flag.FlagSet, dst *CommonFlags, presetsFlag *presetListFlag) {
	fs.Var(presetsFlag, "preset", "explicitly enable a registered module preset (repeatable or comma-separated; default: none)")
	fs.StringVar(&dst.ModulesDir, "modules-dir", "", "optional local directory mounted as read-only virtual CommonJS modules")
	fs.StringVar(&dst.WorkDir, "workdir", "", "workspace root directory for presets such as coding (defaults to current working directory)")
	fs.Var((*mcpServerListFlag)(&dst.MCPServers), "mcp-server", "mount a downstream MCP server as name=url or name=stdio:cmd (repeatable)")
	fs.BoolVar(&dst.TrustMode, "trust-mode", true, "enable trusted in-process JS execution (default true / YOLO in v0.1; pass --trust-mode=false to refuse)")
	fs.DurationVar(&dst.Timeout, "timeout", dst.Timeout, "per-call JavaScript execution timeout (0 = unlimited)")
	fs.IntVar(&dst.MaxResultBytes, "max-result-bytes", dst.MaxResultBytes, "maximum serialized result/preview size in bytes")
	fs.IntVar(&dst.MaxLogBytes, "max-log-bytes", dst.MaxLogBytes, "maximum foreground and background log buffer size in bytes")
	fs.BoolVar(&dst.ShowConfig, "show-config", false, "print the resolved effective configuration as JSON and exit")
}

// EffectiveConfig resolves the effective configuration for mode m and flags without starting execution.
func (a *App) EffectiveConfig(ctx context.Context, m Mode, flags CommonFlags) (EffectiveConfig, error) {
	if flags.MaxResultBytes == 0 {
		flags.MaxResultBytes = mode.DefaultMaxResultBytes
	}
	if flags.MaxLogBytes == 0 {
		flags.MaxLogBytes = DefaultMaxLogBytesForMode(m)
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
		buildRes, err := reg.Build(ctx, presetNames, a.applyOptionsWithWorkDir(flags.TrustMode, flags.WorkDir), nil)
		if err != nil {
			return EffectiveConfig{}, err
		}
		registeredModules = slices.Clone(buildRes.Modules)
		_ = buildRes.Close()
	}

	if mcpSpecs, err := preset.ParseMCPServerSpecs(flags.MCPServers); err == nil && len(mcpSpecs) > 0 && flags.TrustMode {
		registeredModules = append(registeredModules, "mcp")
		for _, spec := range mcpSpecs {
			registeredModules = append(registeredModules, "mcp/"+spec.Name)
		}
		slices.Sort(registeredModules)
		registeredModules = slices.Compact(registeredModules)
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

	mcpSpecs, _ := preset.ParseMCPServerSpecs(flags.MCPServers)
	var effMCP []EffectiveMCPServer
	for _, spec := range mcpSpecs {
		effMCP = append(effMCP, EffectiveMCPServer{
			Name:     spec.Name,
			Endpoint: spec.RedactedEndpoint(),
		})
	}

	policy := EvaluateTrustPolicy(m, resolved)
	if len(mcpSpecs) > 0 && !policy.Required {
		policy = TrustPolicy{
			Required: true,
			Reason:   "downstream --mcp-server endpoints require --trust-mode before approval (#17) is implemented",
		}
	}
	nesting := DetectNesting(a.getenv)

	cfg := EffectiveConfig{
		Mode:              m,
		Presets:           presetNames,
		PresetDetails:     presetDetails,
		RegisteredModules: slices.Clone(registeredModules),
		ModulesDir:        strings.TrimSpace(flags.ModulesDir),
		WorkDir:           strings.TrimSpace(flags.WorkDir),
		MCPServers:        effMCP,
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
