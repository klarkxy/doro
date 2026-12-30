package cli

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/approval"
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
	ModeACP    Mode = "acp"
)

func (m Mode) isAgentMode() bool {
	return m == ModeAgent || m == ModePrompt || m == ModeACP
}

func (m Mode) usesModelConfig() bool {
	return m == ModeAgent || m == ModePrompt || m == ModeACP
}

// hostCapsSource tracks how CommonFlags.HostCaps was determined so implicit
// entry defaults can degrade under --trust-mode=false while explicit config or
// CLI capabilities fail fast instead of silently degrading.
type hostCapsSource uint8

const (
	hostCapsSourceDefault hostCapsSource = iota
	hostCapsSourceConfig
	hostCapsSourceCLI
)

// CommonFlags holds CLI flags shared across execution modes so host capabilities,
// limits, modules-dir, workspaces, guardrails, and trust mode resolve identically everywhere.
type CommonFlags struct {
	HostCaps           hostcap.HostCaps
	HostCapsSource     hostCapsSource
	ModulesDir         string
	WorkDir            string
	WorkDirs           []string
	ConfineWorkDir     bool
	ConfineWorkDirSet  bool
	Guardrails         pathguard.PathGuardConfig
	MCPServers         []string
	CLI                []CLIDeclaration
	discoveryErr       error
	MCPHints           []MCPHint
	TrustMode          bool
	ApprovalMode       approval.Mode
	ApprovalModeSet    bool
	ExtraSecretEnvVars []string
	CompatLegacyFS     bool
	CompatLegacyFSSet  bool
	NPM                NPMConfig
	NPMCacheDirSet     bool
	NPMLockfileSet     bool
	NPMRegistrySet     bool
	NPMOfflineSet      bool
	NPMAutoFetchSet    bool
	Timeout            time.Duration
	MaxResultBytes     int
	MaxLogBytes        int
	MaxSummaryBytes    int
	ShowConfig         bool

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
	case ModeAgent, ModePrompt, ModeACP:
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
		HostCaps:        hostcap.None(),
		HostCapsSource:  hostCapsSourceDefault,
		TrustMode:       true,
		ApprovalMode:    approval.ModeYOLO,
		Timeout:         DefaultTimeoutForMode(m),
		MaxResultBytes:  mode.DefaultMaxResultBytes,
		MaxLogBytes:     DefaultMaxLogBytesForMode(m),
		MaxSummaryBytes: catalog.SummaryBytes,
	}
}

func userConfigHostCapsKey(m Mode) string {
	switch m {
	case ModeAgent:
		return "interactive"
	case ModeREPL:
		return "repl"
	case ModeRun:
		return "run"
	case ModePrompt:
		return "prompt"
	case ModeACP:
		return "acp"
	default:
		// doro mcp never inherits user-level config host_caps.
		return ""
	}
}

func defaultHostCapsForMode(m Mode, trustMode bool) hostcap.HostCaps {
	switch m {
	case ModeAgent, ModeREPL, ModeRun:
		if trustMode {
			return hostcap.FullLocal()
		}
		return hostcap.None()
	default:
		return hostcap.None()
	}
}

func (f *CommonFlags) applyUserHostCaps(m Mode, wsCfg WorkspaceConfig) {
	if f.HostCapsSource != hostCapsSourceDefault || !f.HostCaps.IsEmpty() {
		return
	}
	entryKey := userConfigHostCapsKey(m)
	if entryKey == "" || len(wsCfg.HostCaps) == 0 {
		return
	}
	if caps, ok := wsCfg.HostCaps[entryKey]; ok {
		f.HostCaps = caps.Normalize()
		f.HostCapsSource = hostCapsSourceConfig
	}
}

// finalizeHostCaps resolves entry defaults when neither CLI --cap nor trusted
// config set HostCaps, and normalizes the final capability set.
func (f *CommonFlags) finalizeHostCaps(m Mode) hostcap.HostCaps {
	if f.HostCapsSource == hostCapsSourceDefault && f.HostCaps.IsEmpty() {
		f.HostCaps = defaultHostCapsForMode(m, f.TrustMode)
	}
	f.HostCaps = f.HostCaps.Normalize()
	return f.HostCaps
}

// EffectiveMCPServer is the redacted downstream MCP server metadata in EffectiveConfig.
type EffectiveMCPServer struct {
	Name     string `json:"name"`
	Endpoint string `json:"endpoint"`
}

// EffectiveArchiveScope is the secret-free resolved session archive scope shown by
// `doro mcp --show-config`, derived via the unified host.DeriveArchiveScope rule.
type EffectiveArchiveScope struct {
	Version           int      `json:"version"`
	LogicalNamespace  string   `json:"logical_namespace,omitempty"`
	ExplicitNamespace bool     `json:"explicit_namespace,omitempty"`
	BoundaryID        string   `json:"boundary_id"`
	ScopeID           string   `json:"scope_id"`
	PhysicalNamespace string   `json:"physical_namespace"`
	HostCaps          []string `json:"host_caps"`
	WorkDirsCount     int      `json:"workdirs_count"`
	ConfineWorkDir    bool     `json:"confine_workdir"`
	HasModulesDir     bool     `json:"has_modules_dir,omitempty"`
	MCPServerCount    int      `json:"mcp_server_count,omitempty"`
	Disabled          bool     `json:"disabled,omitempty"`
}

// EffectiveConfig is the queryable, secret-free effective configuration for any mode.
type EffectiveConfig struct {
	taskIndex          string                    // derived from the runtime registry, omitted from --show-config
	guardrails         pathguard.PathGuardConfig // omitted from --show-config, used for projectctx discovery
	userConfigDir      string                    // omitted from --show-config, honors App.Getenv isolation
	homeDir            string                    // omitted from --show-config, honors App.Getenv isolation
	Mode               Mode                      `json:"mode"`
	HostCaps           []string                  `json:"host_caps"`
	RegisteredModules  []string                  `json:"registered_modules"`
	ModulesDir         string                    `json:"modules_dir,omitempty"`
	WorkDir            string                    `json:"workdir,omitempty"`
	WorkDirs           []string                  `json:"workdirs,omitempty"`
	ConfineWorkDir     bool                      `json:"confine_workdir,omitempty"`
	MCPServers         []EffectiveMCPServer      `json:"mcp_servers,omitempty"`
	ArchiveScope       *EffectiveArchiveScope    `json:"archive_scope,omitempty"`
	TrustMode          bool                      `json:"trust_mode"`
	TrustModeRequired  bool                      `json:"trust_mode_required"`
	TrustModeReason    string                    `json:"trust_mode_reason"`
	ApprovalMode       string                    `json:"approval_mode,omitempty"`
	ExtraSecretEnvVars []string                  `json:"extra_secret_env_vars,omitempty"`
	CompatLegacyFS     bool                      `json:"compat_legacy_fs,omitempty"`
	NPM                *EffectiveNPMConfig       `json:"npm,omitempty"`
	Nesting            NestingState              `json:"nesting"`
	AllowNested        bool                      `json:"allow_nested,omitempty"`
	Timeout            string                    `json:"timeout"`
	TimeoutMS          int64                     `json:"timeout_ms"`
	MaxResultBytes     int                       `json:"max_result_bytes"`
	MaxLogBytes        int                       `json:"max_log_bytes"`
	MaxSummaryBytes    int                       `json:"max_summary_bytes"`
	MaxSessions        int                       `json:"max_sessions,omitempty"`
	JSONOutput         bool                      `json:"json_output,omitempty"`
	ModelConfigUsed    bool                      `json:"model_config_used"`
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
	if err := f.HostCaps.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(string(f.ApprovalMode)) != "" {
		if _, err := approval.ParseMode(string(f.ApprovalMode)); err != nil {
			return fmt.Errorf("--approval: %w", err)
		}
	}
	for _, name := range f.ExtraSecretEnvVars {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" || strings.ContainsRune(trimmed, '=') || strings.ContainsRune(trimmed, '\x00') {
			return fmt.Errorf("--secret-env: invalid environment variable name %q (must be a bare variable name, not NAME=VALUE)", sanitizeSecretEnvNameForError(name))
		}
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
	if err := ValidateNPMConfig(f.NPM); err != nil {
		return err
	}
	return nil
}

// capListFlag implements flag.Value for repeatable and/or comma-separated --cap flags.
type capListFlag struct {
	specs   []string
	caps    hostcap.HostCaps
	set     bool
	lastErr error
}

func (c *capListFlag) String() string {
	if c == nil || !c.set {
		return ""
	}
	return c.caps.String()
}

type errInvalidCapFlag struct {
	err error
}

func (e errInvalidCapFlag) Error() string { return e.err.Error() }
func (e errInvalidCapFlag) Unwrap() error { return e.err }

func sanitizeCapSpecError(specs []string, err error) error {
	var tokens []string
	for _, spec := range specs {
		if strings.TrimSpace(spec) == "" {
			return fmt.Errorf("%w: empty capability specification (valid: fs:read, fs, exec, env, none)", hostcap.ErrInvalidHostCap)
		}
		for _, part := range strings.Split(spec, ",") {
			tokens = append(tokens, part)
		}
	}
	for _, tok := range tokens {
		trimmed := strings.TrimSpace(tok)
		if trimmed == "" {
			return fmt.Errorf("%w: empty capability name (valid: fs:read, fs, exec, env, none)", hostcap.ErrInvalidHostCap)
		}
		switch trimmed {
		case "none", "fs:read", "fs", "exec", "env":
		default:
			if strings.EqualFold(trimmed, "all") {
				return fmt.Errorf("%w: \"all\" is not supported; list explicit capabilities (fs:read, fs, exec, env, or none)", hostcap.ErrInvalidHostCap)
			}
			return fmt.Errorf("%w: unknown capability (valid: fs:read, fs, exec, env, none)", hostcap.ErrInvalidHostCap)
		}
	}
	cleaned := strings.TrimPrefix(err.Error(), hostcap.ErrInvalidHostCap.Error()+": ")
	return fmt.Errorf("%w: %s", hostcap.ErrInvalidHostCap, redactSecretErrorText(cleaned))
}

func (c *capListFlag) Set(raw string) error {
	nextSpecs := append(slices.Clone(c.specs), raw)
	parsed, err := hostcap.ParseSpecs(nextSpecs)
	if err != nil {
		sanitized := errInvalidCapFlag{err: sanitizeCapSpecError(nextSpecs, err)}
		c.lastErr = sanitized
		return sanitized
	}
	c.lastErr = nil
	c.specs = nextSpecs
	c.caps = parsed
	c.set = true
	return nil
}

func (c *capListFlag) ApplyTo(dst *CommonFlags) {
	if c == nil || !c.set {
		return
	}
	dst.HostCaps = c.caps.Normalize()
	dst.HostCapsSource = hostCapsSourceCLI
}

type errLegacyPresetFlag struct {
	msg string
}

func (e errLegacyPresetFlag) Error() string { return e.msg }

func isUndefinedPresetFlagError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.HasPrefix(msg, "flag provided but not defined: -preset") &&
		(len(msg) == len("flag provided but not defined: -preset") || msg[len("flag provided but not defined: -preset")] == ' ')
}

// extractLegacyPresetValue walks args up to the first undefined -preset/--preset
// option using FlagSet's exact flag-consumption rules so positional args and
// values of other flags (e.g. -p "--preset coding") are never misread.
func extractLegacyPresetValue(fs *flag.FlagSet, args []string) (string, bool) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" || !strings.HasPrefix(arg, "-") || arg == "-" {
			break
		}
		trimmed := arg[1:]
		if strings.HasPrefix(trimmed, "-") {
			trimmed = trimmed[1:]
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "-") || strings.HasPrefix(trimmed, "=") {
			break
		}
		name, val, hasEq := strings.Cut(trimmed, "=")
		if name == "preset" {
			if hasEq {
				return val, true
			}
			if i+1 < len(args) {
				return args[i+1], true
			}
			return "", true
		}
		f := fs.Lookup(name)
		if f == nil {
			break
		}
		if !hasEq {
			if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); !ok || !bf.IsBoolFlag() {
				i++
			}
		}
	}
	return "", false
}

func formatLegacyPresetMigrationError(raw string, redactUnknown bool) string {
	var hasCoding, hasReadOnly, hasOther bool
	for _, part := range strings.Split(raw, ",") {
		tok := strings.TrimSpace(part)
		switch tok {
		case "":
		case "coding":
			hasCoding = true
		case "readonly":
			hasReadOnly = true
		default:
			hasOther = true
		}
	}
	if !redactUnknown {
		if hasCoding && !hasReadOnly && !hasOther {
			return "--preset coding was removed; use --cap fs,exec instead"
		}
		if hasReadOnly && !hasCoding && !hasOther {
			return "--preset readonly was removed; use --cap fs:read instead"
		}
	}
	return "--preset was removed; use --cap <fs:read|fs|exec|env|none> instead (e.g. --preset coding -> --cap fs,exec; --preset readonly -> --cap fs:read)"
}

// parseFlagsWithLegacyPresetCheck parses fs with args while intercepting the
// removed --preset flag with an explicit migration error instead of registering
// --preset in --help output.
func parseFlagsWithLegacyPresetCheck(fs *flag.FlagSet, args []string, errOut io.Writer, cmdPrefix string, redactUnknown bool) error {
	var buf bytes.Buffer
	fs.SetOutput(&buf)
	err := fs.Parse(args)
	if err == nil {
		return nil
	}
	if errors.Is(err, flag.ErrHelp) {
		if errOut != nil && buf.Len() > 0 {
			_, _ = errOut.Write(buf.Bytes())
		}
		return err
	}
	if isUndefinedPresetFlagError(err) {
		val, _ := extractLegacyPresetValue(fs, args)
		msg := formatLegacyPresetMigrationError(val, redactUnknown)
		if errOut != nil {
			if cmdPrefix != "" {
				fmt.Fprintf(errOut, "%s: %s\n", cmdPrefix, msg)
			} else {
				fmt.Fprintln(errOut, msg)
			}
		}
		return errLegacyPresetFlag{msg: msg}
	}
	var capErr errInvalidCapFlag
	if f := fs.Lookup("cap"); f != nil {
		if cf, ok := f.Value.(*capListFlag); ok && cf != nil && cf.lastErr != nil {
			errors.As(cf.lastErr, &capErr)
		}
	}
	if capErr.err != nil {
		msg := "--cap: " + capErr.Error()
		if errOut != nil {
			if cmdPrefix != "" {
				fmt.Fprintf(errOut, "%s: %s\n", cmdPrefix, msg)
			} else {
				fmt.Fprintln(errOut, msg)
			}
		}
		return capErr
	}
	if errOut != nil && buf.Len() > 0 {
		_, _ = errOut.Write(buf.Bytes())
	}
	return err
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

func registerCommonFlags(fs *flag.FlagSet, dst *CommonFlags, capsFlag *capListFlag) {
	fs.Var(capsFlag, "cap", "enable built-in host capabilities: fs:read, fs, exec, env, or none (repeatable or comma-separated; replaces defaults/config)")
	fs.StringVar(&dst.ModulesDir, "modules-dir", "", "optional local directory mounted as read-only virtual CommonJS modules")
	fs.Var(&workdirListFlag{dst: dst}, "workdir", "workspace root directory for fs/workspace/exec capabilities (repeatable or comma-separated; first is initial cwd)")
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
	fs.Func("approval", "dispatch-time per-action confirmation mode: yolo | mutating | all | readonly (default: yolo)", func(raw string) error {
		parsed, err := approval.ParseMode(raw)
		if err != nil {
			return err
		}
		dst.ApprovalMode = parsed
		dst.ApprovalModeSet = true
		return nil
	})
	fs.Func("secret-env", "additional env var name to hide from process.env and store in window Vault (repeatable)", privateFlag(func(raw string) error {
		name := strings.TrimSpace(raw)
		if name == "" || strings.ContainsRune(name, '=') || strings.ContainsRune(name, '\x00') {
			return fmt.Errorf("--secret-env: invalid environment variable name %q (must be a bare variable name, not NAME=VALUE)", sanitizeSecretEnvNameForError(raw))
		}
		dst.ExtraSecretEnvVars = appendUniqueStrings(dst.ExtraSecretEnvVars, name)
		return nil
	}))
	fs.BoolVar(&dst.CompatLegacyFS, "compat-legacy-fs", false, "enable legacy fs/glob compatibility globals alongside node:fs/promises (#436 rollback)")
	fs.StringVar(&dst.NPM.CacheDir, "npm-cache-dir", "", "directory for cross-window SRI-verified npm package cache (default: user cache dir or DORO_NPM_CACHE_DIR)")
	fs.StringVar(&dst.NPM.Lockfile, "npm-lockfile", "", "optional doro-lock.json lockfile path for deterministic offline package replay")
	fs.StringVar(&dst.NPM.RegistryURL, "npm-registry", "", "default npm registry base URL (overrides https://registry.npmjs.org; never embed credentials)")
	fs.BoolVar(&dst.NPM.Offline, "npm-offline", false, "disable npm network access (strict offline cache/lockfile replay only)")
	fs.StringVar(&dst.NPM.AutoFetch, "npm-auto-fetch", "", "policy-gated on-demand import() auto-fetch mode: disabled | prompt | allowed (default: disabled)")
	fs.DurationVar(&dst.Timeout, "timeout", dst.Timeout, "per-call JavaScript execution timeout (0 = unlimited)")
	fs.IntVar(&dst.MaxResultBytes, "max-result-bytes", dst.MaxResultBytes, "maximum serialized result/preview size in bytes")
	fs.IntVar(&dst.MaxLogBytes, "max-log-bytes", dst.MaxLogBytes, "maximum foreground and background log buffer size in bytes")
	fs.IntVar(&dst.MaxSummaryBytes, "max-summary-bytes", dst.MaxSummaryBytes, fmt.Sprintf("startup capability summary size in UTF-8 bytes (%d-%d)", catalog.MinSummaryBytes, catalog.MaxSummaryBytes))
	fs.BoolVar(&dst.ShowConfig, "show-config", false, "print the resolved effective configuration as JSON and exit")
}

func markVisitedCommonFlags(fs *flag.FlagSet, dst *CommonFlags) {
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "confine-workdir":
			dst.ConfineWorkDirSet = true
		case "compat-legacy-fs":
			dst.CompatLegacyFSSet = true
		case "npm-cache-dir":
			dst.NPMCacheDirSet = true
			dst.NPM.CacheDirSet = true
			dst.NPM.Configured = true
		case "npm-lockfile":
			dst.NPMLockfileSet = true
			dst.NPM.LockfileSet = true
			dst.NPM.Configured = true
		case "npm-registry":
			dst.NPMRegistrySet = true
			dst.NPM.RegistryURLSet = true
			dst.NPM.Configured = true
		case "npm-offline":
			dst.NPMOfflineSet = true
			dst.NPM.OfflineSet = true
			dst.NPM.Configured = true
		case "npm-auto-fetch":
			dst.NPMAutoFetchSet = true
			dst.NPM.AutoFetchSet = true
			dst.NPM.Configured = true
		}
	})
}

func (a *App) applyWorkspaceConfig(m Mode, flags *CommonFlags) error {
	return a.applyWorkspaceConfigWithOptions(m, flags, a.workDir(), false)
}

func (a *App) applyWorkspaceConfigWithFallback(m Mode, flags *CommonFlags, fallbackWD string) error {
	return a.applyWorkspaceConfigWithOptions(m, flags, fallbackWD, false)
}

func (a *App) applyWorkspaceConfigWithOptions(m Mode, flags *CommonFlags, fallbackWD string, ignoreMissingExplicit bool) error {
	cfgPath := ""
	if m.usesModelConfig() {
		cfgPath = strings.TrimSpace(flags.ConfigPath)
		if cfgPath == "" {
			cfgPath = strings.TrimSpace(a.getenv(EnvConfigFile))
		}
	}
	wsCfg, err := ResolveWorkspaceConfig(WorkspaceConfigOptions{
		ConfigPath:                  cfgPath,
		WorkDir:                     flags.PrimaryWorkDir(""),
		WorkDirs:                    flags.EffectiveWorkDirs(""),
		FallbackWorkDir:             fallbackWD,
		IgnoreMissingExplicitConfig: ignoreMissingExplicit,
		Getenv:                      a.getenv,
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
	flags.ExtraSecretEnvVars = appendUniqueStrings(flags.ExtraSecretEnvVars, wsCfg.ExtraSecretEnvVars...)
	if !flags.CompatLegacyFSSet && wsCfg.CompatLegacyFSSet {
		flags.CompatLegacyFS = wsCfg.CompatLegacyFS
	}
	if wsCfg.NPM.Enabled() {
		cliOrMCP := flags.NPM.Clone()
		if flags.NPMCacheDirSet {
			cliOrMCP.CacheDirSet = true
		}
		if flags.NPMLockfileSet {
			cliOrMCP.LockfileSet = true
		}
		if flags.NPMRegistrySet {
			cliOrMCP.RegistryURLSet = true
		}
		if flags.NPMOfflineSet {
			cliOrMCP.OfflineSet = true
		}
		if flags.NPMAutoFetchSet {
			cliOrMCP.AutoFetchSet = true
		}
		flags.NPM = overlayNPMConfig(wsCfg.NPM, cliOrMCP)
	}
	flags.applyUserHostCaps(m, wsCfg)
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

func mcpServerIdentitiesFromSpecs(specs []mcpbridge.MCPServerSpec) []host.MCPServerIdentity {
	if len(specs) == 0 {
		return nil
	}
	out := make([]host.MCPServerIdentity, 0, len(specs))
	for _, spec := range specs {
		if strings.TrimSpace(spec.URL) != "" {
			out = append(out, host.NewHTTPMCPServerIdentity(spec.Name, spec.URL))
		} else if strings.TrimSpace(spec.Command) != "" {
			out = append(out, host.NewStdioMCPServerIdentity(spec.Name, spec.Command, spec.Args))
		}
	}
	return out
}

func cloneCommonGuardrails(common CommonFlags) CommonFlags {
	cp := common
	cp.Guardrails.ProtectedPaths = slices.Clone(common.Guardrails.ProtectedPaths)
	cp.Guardrails.ProtectedWritePaths = slices.Clone(common.Guardrails.ProtectedWritePaths)
	cp.Guardrails.AllowedPaths = slices.Clone(common.Guardrails.AllowedPaths)
	return cp
}

// resolveMCPArchiveScope applies internal MCP path protections and derives the
// canonical logical + physical archive scope shared by `doro mcp`, `doro mcp --show-config`,
// and `doro doctor`.
func (a *App) resolveMCPArchiveScope(common CommonFlags, pool MCPPoolFlags) (host.ArchiveScope, string, CommonFlags, error) {
	return a.resolveMCPArchiveScopeWithMount(common, pool, nil)
}

// resolveMCPArchiveScopeWithMount derives the canonical archive scope using an
// already pinned ModuleMount when available so runtime mount identity and
// ArchiveBoundary can never diverge due to symlink swaps or whitespace trimming.
func (a *App) resolveMCPArchiveScopeWithMount(common CommonFlags, pool MCPPoolFlags, mount *mcpserver.ModuleMount) (host.ArchiveScope, string, CommonFlags, error) {
	protected := cloneCommonGuardrails(common)

	archiveDir := a.protectMCPPaths(&protected, pool)
	workDirs := protected.EffectiveWorkDirs(a.workDir())
	primaryWD := protected.PrimaryWorkDir(a.workDir())

	mcpSpecs, err := mcpbridge.ParseMCPServerSpecs(protected.MCPServers)
	if err != nil {
		return host.ArchiveScope{}, archiveDir, protected, err
	}
	var customModules []string
	for _, mod := range a.ExtraNativeModules {
		if name := strings.TrimSpace(mod.Name); name != "" {
			customModules = append(customModules, "native:"+name)
		}
	}
	customModules = append(customModules, NPMArchiveCustomModules(protected.NPM, protected.CompatLegacyFS, a.getenv)...)
	modReal := protected.ModulesDir
	modConfigured := ""
	if mount != nil {
		modReal = mount.RealRoot()
		modConfigured = mount.ConfiguredRoot()
	}
	boundary := host.ArchiveBoundary{
		Version:              host.ArchiveBoundaryVersion,
		WorkDirs:             workDirs,
		PrimaryWorkDir:       primaryWD,
		HostCaps:             protected.HostCaps.Normalize(),
		ConfineWorkDir:       protected.ConfineWorkDir,
		Guardrails:           host.GuardrailBoundaryFromConfig(protected.Guardrails),
		ModulesDir:           modReal,
		ModulesDirConfigured: modConfigured,
		MCPServers:           mcpServerIdentitiesFromSpecs(mcpSpecs),
		CustomModules:        customModules,
	}
	scope := host.DeriveArchiveScope(pool.Namespace, boundary)
	return scope, archiveDir, protected, nil
}

func effectiveArchiveScopeFromHost(scope host.ArchiveScope, disabled bool) *EffectiveArchiveScope {
	return &EffectiveArchiveScope{
		Version:           scope.Version,
		LogicalNamespace:  scope.LogicalNamespace,
		ExplicitNamespace: scope.ExplicitNamespace,
		BoundaryID:        scope.BoundaryID,
		ScopeID:           scope.ScopeID,
		PhysicalNamespace: scope.PhysicalNamespace,
		HostCaps:          scope.Boundary.HostCaps.Names(),
		WorkDirsCount:     len(scope.Boundary.WorkDirs),
		ConfineWorkDir:    scope.Boundary.ConfineWorkDir,
		HasModulesDir:     scope.Boundary.ModulesDir != "",
		MCPServerCount:    len(scope.Boundary.MCPServers),
		Disabled:          disabled,
	}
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
	eff, _, err := a.effectiveConfigWithResolvedFlags(ctx, m, flags)
	return eff, err
}

func (a *App) effectiveConfigWithResolvedFlags(ctx context.Context, m Mode, flags CommonFlags) (EffectiveConfig, CommonFlags, error) {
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
		return EffectiveConfig{}, flags, err
	}

	if err := validateModulesDir(flags.ModulesDir); err != nil {
		return EffectiveConfig{}, flags, err
	}

	if err := a.applyWorkspaceConfig(m, &flags); err != nil {
		return EffectiveConfig{}, flags, err
	}
	caps := flags.finalizeHostCaps(m)

	registeredModules := []string{}
	if !caps.IsEmpty() && (!caps.RequiresTrustMode() || flags.TrustMode) {
		applyOpts := a.applyOptionsForFlags(flags, nil)
		applyOpts.RunMode = m == ModeRun
		buildRes, err := hostcap.Build(ctx, caps, applyOpts, nil)
		if err != nil {
			return EffectiveConfig{}, flags, err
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
	if flags.NPM.Enabled() && (flags.TrustMode || flags.NPM.Offline) {
		registeredModules = append(registeredModules, "npm")
		slices.Sort(registeredModules)
		registeredModules = slices.Compact(registeredModules)
	}
	if extraNames, err := validateExtraNativeModules(a.ExtraNativeModules); err != nil {
		return EffectiveConfig{}, flags, err
	} else if len(extraNames) > 0 {
		registeredModules = append(registeredModules, extraNames...)
		slices.Sort(registeredModules)
		registeredModules = slices.Compact(registeredModules)
	}

	return a.assembleEffectiveConfig(m, flags, caps, registeredModules), flags, nil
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

func (a *App) assembleEffectiveConfig(m Mode, flags CommonFlags, caps hostcap.HostCaps, registeredModules []string) EffectiveConfig {
	caps = caps.Normalize()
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
	if !policy.Required && flags.NPM.Enabled() && !flags.NPM.Offline {
		policy = TrustPolicy{
			Required: true,
			Reason:   "online npm registry access requires --trust-mode (use --npm-offline for zero-network lockfile replay)",
		}
	}
	nesting := DetectNesting(a.getenv)

	workDirs := flags.EffectiveWorkDirs(a.workDir())
	primaryWD := ""
	if len(workDirs) > 0 {
		primaryWD = workDirs[0]
	}

	approvalMode := string(flags.ApprovalMode)
	if approvalMode == "" {
		approvalMode = string(approval.ModeYOLO)
	}
	var userCfgDir, homeDir string
	if m.isAgentMode() {
		customEnv := a != nil && a.Getenv != nil
		if customEnv {
			if p := defaultConfigPathForEnv(a.getenv); p != "" {
				userCfgDir = filepath.Dir(filepath.Dir(p))
			}
			homeDir = homeDirForEnv(a.getenv, true)
		} else {
			if d, err := os.UserConfigDir(); err == nil {
				userCfgDir = d
			}
			if h, err := os.UserHomeDir(); err == nil {
				homeDir = h
			}
		}
	}
	cfg := EffectiveConfig{
		guardrails:         flags.Guardrails,
		userConfigDir:      userCfgDir,
		homeDir:            homeDir,
		Mode:               m,
		HostCaps:           caps.Names(),
		RegisteredModules:  slices.Clone(registeredModules),
		ModulesDir:         strings.TrimSpace(flags.ModulesDir),
		WorkDir:            primaryWD,
		WorkDirs:           workDirs,
		ConfineWorkDir:     flags.ConfineWorkDir,
		MCPServers:         effMCP,
		TrustMode:          flags.TrustMode,
		TrustModeRequired:  policy.Required,
		TrustModeReason:    policy.Reason,
		ApprovalMode:       approvalMode,
		ExtraSecretEnvVars: slices.Clone(flags.ExtraSecretEnvVars),
		CompatLegacyFS:     flags.CompatLegacyFS,
		NPM:                effectiveNPMConfigSummary(flags.NPM, a.getenv),
		Nesting:            nesting,
		AllowNested:        flags.AllowNested,
		Timeout:            flags.Timeout.String(),
		TimeoutMS:          flags.Timeout.Milliseconds(),
		MaxResultBytes:     flags.MaxResultBytes,
		MaxLogBytes:        flags.MaxLogBytes,
		MaxSummaryBytes:    flags.MaxSummaryBytes,
		JSONOutput:         flags.JSONOutput,
		ModelConfigUsed:    m.usesModelConfig(),
	}
	if m == ModeMCP {
		cfg.MaxSessions = flags.MaxSessions
	}
	return cfg
}

func sanitizeSecretEnvNameForError(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if idx := strings.IndexRune(trimmed, '='); idx >= 0 {
		prefix := strings.TrimSpace(trimmed[:idx])
		if prefix == "" {
			return "<empty>=<redacted>"
		}
		return prefix + "=<redacted>"
	}
	if strings.ContainsRune(trimmed, '\x00') {
		return "<contains NUL byte>"
	}
	return trimmed
}
