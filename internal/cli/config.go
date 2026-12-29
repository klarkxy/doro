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
	"github.com/klarkxy/doro/internal/catalog"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/mcpbridge"
	"github.com/klarkxy/doro/internal/mcpserver"
	"github.com/klarkxy/doro/internal/pathguard"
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
// modules-dir, workspaces, guardrails, and trust mode resolve identically everywhere.
type CommonFlags struct {
	Presets           []string
	ModulesDir        string
	WorkDir           string
	WorkDirs          []string
	ConfineWorkDir    bool
	ConfineWorkDirSet bool
	Guardrails        pathguard.PathGuardConfig
	MCPServers        []string
	CLI               []CLIDeclaration
	discoveryErr      error
	MCPHints          []MCPHint
	TrustMode         bool
	Timeout           time.Duration
	MaxResultBytes    int
	MaxLogBytes       int
	MaxSummaryBytes   int
	ShowConfig        bool

	// Mode-specific optional fields reflected in EffectiveConfig when applicable.
	MaxSessions int
	AllowNested bool
	JSONOutput  bool
	ConfigPath  string
}

// EffectiveWorkDirs returns the ordered, deduplicated workspace directories from
// WorkDirs and WorkDir, falling back to fallbackWD when neither is set.
func (f CommonFlags) EffectiveWorkDirs(fallbackWD string) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(dir string) {
		d := strings.TrimSpace(dir)
		if d == "" || seen[d] {
			return
		}
		seen[d] = true
		out = append(out, d)
	}
	for _, d := range f.WorkDirs {
		add(d)
	}
	add(f.WorkDir)
	if len(out) == 0 {
		add(fallbackWD)
	}
	return out
}

// PrimaryWorkDir returns the first configured workspace directory (or fallbackWD).
func (f CommonFlags) PrimaryWorkDir(fallbackWD string) string {
	dirs := f.EffectiveWorkDirs(fallbackWD)
	if len(dirs) == 0 {
		return ""
	}
	return dirs[0]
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

// DefaultCommonFlagsForMode returns a CommonFlags populated with defaults for mode m.
// Phase 1 (v0.1) defaults to YOLO (TrustMode: true); finer-grained permission
// policies and interactive approvals are deferred to later releases.
func DefaultCommonFlagsForMode(m Mode) CommonFlags {
	return CommonFlags{
		Presets:         []string{},
		TrustMode:       true,
		Timeout:         DefaultTimeoutForMode(m),
		MaxResultBytes:  mode.DefaultMaxResultBytes,
		MaxLogBytes:     DefaultMaxLogBytesForMode(m),
		MaxSummaryBytes: catalog.SummaryBytes,
	}
}

// EffectiveMCPServer is the redacted downstream MCP server metadata in EffectiveConfig.
type EffectiveMCPServer struct {
	Name     string `json:"name"`
	Endpoint string `json:"endpoint"`
}

// EffectiveConfig is the queryable, secret-free effective configuration for any mode.
type EffectiveConfig struct {
	taskIndex         string               // derived from the runtime registry, omitted from --show-config
	Mode              Mode                 `json:"mode"`
	Presets           []string             `json:"presets"`
	PresetDetails     []PresetInfo         `json:"preset_details"`
	RegisteredModules []string             `json:"registered_modules"`
	ModulesDir        string               `json:"modules_dir,omitempty"`
	WorkDir           string               `json:"workdir,omitempty"`
	WorkDirs          []string             `json:"workdirs,omitempty"`
	ConfineWorkDir    bool                 `json:"confine_workdir,omitempty"`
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
	MaxSummaryBytes   int                  `json:"max_summary_bytes"`
	MaxSessions       int                  `json:"max_sessions,omitempty"`
	JSONOutput        bool                 `json:"json_output,omitempty"`
	ModelConfigUsed   bool                 `json:"model_config_used"`
}

// Validate checks shared numeric bounds and flag syntax across all modes.
func (f CommonFlags) Validate(m Mode) error {
	if f.discoveryErr != nil {
		return f.discoveryErr
	}
	if err := validateMCPHints(f.MCPHints, f.MCPServers); err != nil {
		return err
	}
	if err := validateDeclarations(f.CLI); err != nil {
		return err
	}
	if f.Timeout < 0 {
		return fmt.Errorf("--timeout must be >= 0 (0 = unlimited; got %s)", f.Timeout)
	}
	if f.MaxResultBytes <= 0 {
		return fmt.Errorf("--max-result-bytes must be > 0 (got %d)", f.MaxResultBytes)
	}
	if f.MaxLogBytes <= 0 {
		return fmt.Errorf("--max-log-bytes must be > 0 (got %d)", f.MaxLogBytes)
	}
	if err := catalog.ValidateSummaryBytes(f.MaxSummaryBytes); err != nil {
		return fmt.Errorf("--max-summary-bytes %w", err)
	}
	if m == ModeMCP && f.MaxSessions <= 0 {
		return fmt.Errorf("--max-sessions must be > 0 (got %d)", f.MaxSessions)
	}
	if _, err := mcpbridge.ParseMCPServerSpecs(f.MCPServers); err != nil {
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

type workdirListFlag struct {
	dst *CommonFlags
}

func (w *workdirListFlag) String() string {
	if w == nil || w.dst == nil || len(w.dst.WorkDirs) == 0 {
		return ""
	}
	return strings.Join(w.dst.WorkDirs, ",")
}

func (w *workdirListFlag) Set(raw string) error {
	parts := strings.Split(raw, ",")
	if len(parts) == 0 {
		return errors.New("workdir must not be empty")
	}
	for _, part := range parts {
		dir := strings.TrimSpace(part)
		if dir == "" {
			return fmt.Errorf("empty directory in --workdir %q", raw)
		}
		if !slices.Contains(w.dst.WorkDirs, dir) {
			w.dst.WorkDirs = append(w.dst.WorkDirs, dir)
		}
	}
	if len(w.dst.WorkDirs) > 0 {
		w.dst.WorkDir = w.dst.WorkDirs[0]
	}
	return nil
}

type mcpServerListFlag []string

func (m *mcpServerListFlag) String() string {
	if m == nil || len(*m) == 0 {
		return ""
	}
	return strings.Join(*m, ",")
}

func (m *mcpServerListFlag) Set(raw string) error {
	if _, err := mcpbridge.ParseMCPServerSpec(raw); err != nil {
		return err
	}
	*m = append(*m, strings.TrimSpace(raw))
	return nil
}

func registerCommonFlags(fs *flag.FlagSet, dst *CommonFlags, presetsFlag *presetListFlag) {
	fs.Var(presetsFlag, "preset", "explicitly enable a registered module preset (repeatable or comma-separated; default: none)")
	fs.StringVar(&dst.ModulesDir, "modules-dir", "", "optional local directory mounted as read-only virtual CommonJS modules")
	fs.Var(&workdirListFlag{dst: dst}, "workdir", "workspace root directory for presets such as coding (repeatable or comma-separated; first is initial cwd)")
	fs.BoolVar(&dst.ConfineWorkDir, "confine-workdir", false, "strictly confine fs.* and exec cwd to configured --workdir directories (including symlink/junction checks)")
	// flag.Func echoes the entire input on failure. Delay diagnostics to
	// validation so malformed metadata never becomes executable help text.
	privateFlag := func(parse func(string) error) func(string) error {
		return func(raw string) error {
			if err := parse(raw); err != nil && dst.discoveryErr == nil {
				dst.discoveryErr = err
			}
			return nil
		}
	}
	fs.Func("mcp-hint", "describe an existing MCP operation for discovery: server/tool=purpose (repeatable)", privateFlag(dst.declareMCPHint))
	fs.Func("cli", "describe an existing command for discovery: name=purpose (repeatable, requires exec)", privateFlag(dst.declareCLI))
	fs.Var((*mcpServerListFlag)(&dst.MCPServers), "mcp-server", "mount a downstream MCP server as name=url or name=stdio:cmd (repeatable)")
	fs.BoolVar(&dst.TrustMode, "trust-mode", true, "enable trusted in-process JS execution (default true / YOLO in v0.1; pass --trust-mode=false to refuse)")
	fs.DurationVar(&dst.Timeout, "timeout", dst.Timeout, "per-call JavaScript execution timeout (0 = unlimited)")
	fs.IntVar(&dst.MaxResultBytes, "max-result-bytes", dst.MaxResultBytes, "maximum serialized result/preview size in bytes")
	fs.IntVar(&dst.MaxLogBytes, "max-log-bytes", dst.MaxLogBytes, "maximum foreground and background log buffer size in bytes")
	fs.IntVar(&dst.MaxSummaryBytes, "max-summary-bytes", dst.MaxSummaryBytes, fmt.Sprintf("startup capability summary size in UTF-8 bytes (%d-%d)", catalog.MinSummaryBytes, catalog.MaxSummaryBytes))
	fs.BoolVar(&dst.ShowConfig, "show-config", false, "print the resolved effective configuration as JSON and exit")
}

func markVisitedCommonFlags(fs *flag.FlagSet, dst *CommonFlags) {
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "confine-workdir" {
			dst.ConfineWorkDirSet = true
		}
	})
}

func (a *App) applyWorkspaceConfig(m Mode, flags *CommonFlags) error {
	return a.applyWorkspaceConfigWithFallback(m, flags, a.workDir())
}

func (a *App) applyWorkspaceConfigWithFallback(m Mode, flags *CommonFlags, fallbackWD string) error {
	cfgPath := ""
	if m.usesModelConfig() {
		cfgPath = strings.TrimSpace(flags.ConfigPath)
		if cfgPath == "" {
			cfgPath = strings.TrimSpace(a.getenv(EnvConfigFile))
		}
	}
	wsCfg, err := ResolveWorkspaceConfig(WorkspaceConfigOptions{
		ConfigPath:      cfgPath,
		WorkDir:         flags.PrimaryWorkDir(""),
		WorkDirs:        flags.EffectiveWorkDirs(""),
		FallbackWorkDir: fallbackWD,
		Getenv:          a.getenv,
	})
	if err != nil {
		return err
	}
	if len(flags.WorkDirs) == 0 && strings.TrimSpace(flags.WorkDir) == "" && len(wsCfg.WorkDirs) > 0 {
		flags.WorkDirs = slices.Clone(wsCfg.WorkDirs)
		flags.WorkDir = wsCfg.WorkDirs[0]
	}
	if !flags.ConfineWorkDirSet && wsCfg.ConfineWorkDirSet {
		flags.ConfineWorkDir = wsCfg.ConfineWorkDir
	}
	flags.Guardrails.ProtectedPaths = appendUniqueStrings(flags.Guardrails.ProtectedPaths, wsCfg.Guardrails.ProtectedPaths...)
	flags.Guardrails.ProtectedWritePaths = appendUniqueStrings(flags.Guardrails.ProtectedWritePaths, wsCfg.Guardrails.ProtectedWritePaths...)
	flags.Guardrails.AllowedPaths = appendUniqueStrings(flags.Guardrails.AllowedPaths, wsCfg.Guardrails.AllowedPaths...)
	return nil
}

// protectMCPPaths applies the same implicit exclusions to startup and
// offline discovery. A configuration file can itself be valid JSON source.
func (a *App) protectMCPPaths(common *CommonFlags, pool MCPPoolFlags) string {
	archiveDir := strings.TrimSpace(pool.ArchiveDir)
	defaultArchiveDir, _ := host.DefaultArchiveDir()
	if !pool.NoArchive && archiveDir == "" {
		archiveDir = defaultArchiveDir
	}

	workDirs := common.EffectiveWorkDirs(a.workDir())
	// Protect cold session archive directories (both configured and default ~/.doro/sessions)
	// and any explicit --config file from being read or modified by mounted presets.
	var protectedInternal []string
	if archiveDir != "" {
		protectedInternal = append(protectedInternal, protectedPathVariants(archiveDir, workDirs...)...)
	}
	if defaultArchiveDir != "" {
		protectedInternal = append(protectedInternal, protectedPathVariants(defaultArchiveDir, workDirs...)...)
	}
	if strings.TrimSpace(pool.ConfigPath) != "" {
		protectedInternal = append(protectedInternal, protectedPathVariants(pool.ConfigPath, workDirs...)...)
	}
	if len(protectedInternal) > 0 {
		common.Guardrails.ProtectedPaths = appendUniqueStrings(common.Guardrails.ProtectedPaths, protectedInternal...)
	}
	return archiveDir
}

// Diagnostic commands borrow no loader and must release the pin themselves.
func validateModulesDir(dir string) error {
	if strings.TrimSpace(dir) == "" {
		return nil
	}
	mount, err := mcpserver.NewModuleMount(dir)
	if err != nil {
		return err
	}
	return mount.Close()
}

// EffectiveConfig resolves the effective configuration for mode m and flags without starting execution.
func (a *App) EffectiveConfig(ctx context.Context, m Mode, flags CommonFlags) (EffectiveConfig, error) {
	if flags.MaxResultBytes == 0 {
		flags.MaxResultBytes = mode.DefaultMaxResultBytes
	}
	if flags.MaxLogBytes == 0 {
		flags.MaxLogBytes = DefaultMaxLogBytesForMode(m)
	}
	if flags.MaxSummaryBytes == 0 {
		flags.MaxSummaryBytes = catalog.SummaryBytes
	}
	if m == ModeMCP && flags.MaxSessions == 0 {
		flags.MaxSessions = mcpserver.DefaultMaxSessions
	}
	if err := flags.Validate(m); err != nil {
		return EffectiveConfig{}, err
	}

	caps, presetDetails, err := resolveLegacyPresets(flags.Presets)
	if err != nil {
		return EffectiveConfig{}, err
	}

	if err := validateModulesDir(flags.ModulesDir); err != nil {
		return EffectiveConfig{}, err
	}

	if err := a.applyWorkspaceConfig(m, &flags); err != nil {
		return EffectiveConfig{}, err
	}

	registeredModules := []string{}
	if !caps.IsEmpty() && (!caps.RequiresTrustMode() || flags.TrustMode) {
		applyOpts := a.applyOptionsForFlags(flags, nil)
		applyOpts.RunMode = m == ModeRun
		buildRes, err := hostcap.Build(ctx, caps, applyOpts, nil)
		if err != nil {
			return EffectiveConfig{}, err
		}
		registeredModules = slices.Clone(buildRes.Modules)
		_ = buildRes.Close()
	}

	if mcpSpecs, err := mcpbridge.ParseMCPServerSpecs(flags.MCPServers); err == nil && len(mcpSpecs) > 0 && flags.TrustMode {
		registeredModules = append(registeredModules, "mcp")
		for _, spec := range mcpSpecs {
			registeredModules = append(registeredModules, "mcp/"+spec.Name)
		}
		slices.Sort(registeredModules)
		registeredModules = slices.Compact(registeredModules)
	}
	if extraNames, err := validateExtraNativeModules(a.ExtraNativeModules); err != nil {
		return EffectiveConfig{}, err
	} else if len(extraNames) > 0 {
		registeredModules = append(registeredModules, extraNames...)
		slices.Sort(registeredModules)
		registeredModules = slices.Compact(registeredModules)
	}

	return a.assembleEffectiveConfig(m, flags, caps, presetDetails, registeredModules), nil
}

func validateExtraNativeModules(mods []mode.NativeModule) ([]string, error) {
	if len(mods) == 0 {
		return nil, nil
	}
	probe := mode.NewStaticRegistry(nil)
	names := make([]string, 0, len(mods))
	for _, mod := range mods {
		if hostcap.IsReservedInternalModule(mod.Name) {
			return nil, fmt.Errorf("%w: %q is reserved for internal host bindings", mode.ErrInvalidModuleName, strings.TrimSpace(mod.Name))
		}
		if err := probe.RegisterModule(mode.NativeModule{Name: mod.Name}); err != nil {
			return nil, err
		}
		names = append(names, strings.TrimSpace(mod.Name))
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

func (a *App) assembleEffectiveConfig(m Mode, flags CommonFlags, caps hostcap.HostCaps, presetDetails []PresetInfo, registeredModules []string) EffectiveConfig {
	presetNames := make([]string, 0, len(presetDetails))
	for _, p := range presetDetails {
		presetNames = append(presetNames, strings.TrimSpace(p.Name))
	}
	if presetDetails == nil {
		presetDetails = []PresetInfo{}
	}
	if registeredModules == nil {
		registeredModules = []string{}
	}

	mcpSpecs, _ := mcpbridge.ParseMCPServerSpecs(flags.MCPServers)
	var effMCP []EffectiveMCPServer
	for _, spec := range mcpSpecs {
		effMCP = append(effMCP, EffectiveMCPServer{
			Name:     spec.Name,
			Endpoint: spec.RedactedEndpoint(),
		})
	}

	policy := EvaluateTrustPolicy(m, caps)
	if len(mcpSpecs) > 0 && !policy.Required {
		policy = TrustPolicy{
			Required: true,
			Reason:   "downstream --mcp-server endpoints require --trust-mode before approval (#17) is implemented",
		}
	}
	nesting := DetectNesting(a.getenv)

	workDirs := flags.EffectiveWorkDirs(a.workDir())
	primaryWD := ""
	if len(workDirs) > 0 {
		primaryWD = workDirs[0]
	}

	cfg := EffectiveConfig{
		Mode:              m,
		Presets:           presetNames,
		PresetDetails:     presetDetails,
		RegisteredModules: slices.Clone(registeredModules),
		ModulesDir:        strings.TrimSpace(flags.ModulesDir),
		WorkDir:           primaryWD,
		WorkDirs:          workDirs,
		ConfineWorkDir:    flags.ConfineWorkDir,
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
		MaxSummaryBytes:   flags.MaxSummaryBytes,
		JSONOutput:        flags.JSONOutput,
		ModelConfigUsed:   m.usesModelConfig(),
	}
	if m == ModeMCP {
		cfg.MaxSessions = flags.MaxSessions
	}
	return cfg
}
