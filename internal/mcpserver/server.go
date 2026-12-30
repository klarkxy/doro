package mcpserver

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/catalog"
	"github.com/klarkxy/doro/internal/debuglog"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/npmpkg"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/projectctx"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

//go:embed doro.png
var serverIcon []byte

const (
	// RunCodeToolName is the sole MCP tool exposed by doro mcp in v0.1.
	RunCodeToolName = "run_code"

	// DefaultMaxHotVMs is the default cap on simultaneously live Hot VMs (64).
	DefaultMaxHotVMs = host.DefaultMaxHotVMs

	// DefaultMaxSessions is a deprecated alias for DefaultMaxHotVMs kept for compatibility.
	DefaultMaxSessions = DefaultMaxHotVMs

	// DefaultIdleTTL is the default foreground inactivity duration before demoting an idle Hot VM (30m).
	DefaultIdleTTL = host.DefaultIdleTTL

	// DefaultArchiveRetention is the default disk retention period for cold session archives (7 days).
	DefaultArchiveRetention = host.DefaultArchiveRetention

	// DefaultTimeout is the default per-call execution timeout for doro mcp (120s).
	DefaultTimeout = 120 * time.Second

	// DefaultMaxLogBytes is the default foreground/background log budget for doro mcp (32 KiB).
	DefaultMaxLogBytes = 32 * 1024

	maxDestroyedHistory = 1024
)

// ErrTrustModeRequired is returned when starting the MCP server without explicit --trust-mode.
var ErrTrustModeRequired = errors.New("refusing to start doro mcp without --trust-mode: v0.1 executes JavaScript in-process without isolation or approval; pass --trust-mode to acknowledge trusted execution")

// Config configures the MCP stdio server backed by host.Manager.
type Config struct {
	// Version is advertised in the MCP server Implementation metadata.
	Version string

	// TrustMode must be explicitly true to start the server (--trust-mode).
	TrustMode bool

	// HostCaps specifies the enabled built-in host capabilities (e.g. fs, exec, env).
	HostCaps hostcap.HostCaps

	// BootstrapScripts optionally specifies JS bootstrap snippets (such as host
	// convenience globals like `fs`, `glob`, `cd`, `pwd`, `exec`, `$`, `process`)
	// to execute on every newly created VM (named, ephemeral, and after archive wake / reset).
	// When empty and HostCaps is non-empty, convenience globals are inferred from
	// the mounted modules in the VM registry.
	BootstrapScripts []string

	// MCPServerNames lists mounted downstream MCP server names for dynamic tools/list introspection.
	MCPServerNames []string

	// MCPServerIdentities supplies secret-free opaque identities for configured
	// downstream MCP servers (full HTTP target URL or stdio command + ordered args
	// hashed into TargetDigest) used to derive the ArchiveBoundary scope.
	MCPServerIdentities []host.MCPServerIdentity

	// ModulesDir optionally mounts a local directory as read-only virtual CommonJS modules.
	// When empty (and Modules is nil), no modules are available to require().
	ModulesDir string

	// Modules optionally supplies a pre-built controlled module registry (e.g. in tests).
	// When non-nil, it takes precedence over ModulesDir and remains caller-owned.
	Modules mode.ModuleRegistry

	// ModuleFactory optionally constructs a per-VM ModuleRegistry (and optional per-VM
	// cleanup callback) from VMSpec so session-specific Env overrides can be materialized
	// into presets while keeping shared bridges (e.g. downstream MCP servers) intact.
	// When nil, the static Modules / ModulesDir registry is used directly.
	ModuleFactory func(ctx context.Context, spec host.VMSpec) (mode.ModuleRegistry, func() error, error)

	// HasLocalModules indicates that a caller-supplied Modules registry already
	// includes a local directory loader (such as --modules-dir wired by the CLI).
	HasLocalModules bool

	// WorkDirs optionally supplies workspace root directories used to derive the
	// default session Namespace (when Namespace is empty), ArchiveBoundary, and default CWD.
	WorkDirs []string

	// ConfineWorkDir reports whether workspace confinement (--confine-workdir) is active.
	// Included in ArchiveBoundary and enforced when re-validating restored session CWDs.
	ConfineWorkDir bool

	// Guardrails configures effective path guardrails (user-configured plus internal
	// host protections). Included in ArchiveBoundary and enforced on CWD restore.
	Guardrails pathguard.PathGuardConfig

	// Namespace optionally overrides the logical session namespace used for logical grouping.
	// Physical archive isolation always combines this logical namespace with ArchiveBoundary.
	Namespace string

	// ArchiveBoundary optionally supplies a pre-assembled ArchiveBoundary; when nil,
	// ResolveArchiveScope constructs it from WorkDirs, HostCaps, ConfineWorkDir,
	// Guardrails, ModulesDir, and MCPServerIdentities (or MCPServerNames).
	ArchiveBoundary *host.ArchiveBoundary

	// MaxHotVMs bounds simultaneously live Hot VMs in the Host pool.
	// Zero uses DefaultMaxHotVMs (64) unless UnlimitedHotVMs is true.
	MaxHotVMs int

	// UnlimitedHotVMs disables the Hot VM cap (equivalent to --max-hot-vms 0).
	UnlimitedHotVMs bool

	// MaxSessions is a deprecated alias for MaxHotVMs.
	// Setting both MaxHotVMs and MaxSessions to different positive values is rejected.
	MaxSessions int

	// IdleTTL is the foreground-inactivity duration after which an idle Hot session
	// is demoted to StateArchived. Zero uses DefaultIdleTTL (30m) unless DisableIdleTTL is true.
	IdleTTL time.Duration

	// DisableIdleTTL disables automatic idle VM demotion (equivalent to --idle-ttl 0).
	DisableIdleTTL bool

	// ReapInterval optionally overrides the background idle reaper interval (primarily for tests).
	ReapInterval time.Duration

	// DisableReaper disables the background idle reaper goroutine (primarily for deterministic tests).
	DisableReaper bool

	// ArchiveDir sets the disk directory for cold session archives (e.g. ~/.doro/sessions).
	// When empty and ArchiveStore is nil, disk persistence defaults to disabled so embedded
	// callers and tests do not write to the user's home directory unless configured (CLI wires
	// host.DefaultArchiveDir() unless --no-archive is set).
	ArchiveDir string

	// DisableArchive explicitly disables disk archive persistence (equivalent to --no-archive).
	DisableArchive bool

	// ArchiveRetention sets cold archive disk retention. Zero uses DefaultArchiveRetention (7d)
	// unless ArchiveNoExpiration is true.
	ArchiveRetention time.Duration

	// ArchiveNoExpiration disables expiration of disk archives (equivalent to --archive-retention 0).
	ArchiveNoExpiration bool

	// ArchiveStore optionally injects a custom host.ArchiveStore (takes precedence over ArchiveDir).
	ArchiveStore host.ArchiveStore

	// Clock optionally injects a time source for deterministic IdleTTL/retention tests.
	Clock func() time.Time

	// Timeout bounds each run_code execution. Zero uses DefaultTimeout (120s)
	// unless NoTimeout is true.
	Timeout time.Duration

	// NoTimeout disables the default per-call timeout (equivalent to --timeout 0).
	NoTimeout bool

	// InterruptGrace optionally overrides soft-interrupt grace duration before
	// destroying an unresponsive session. Zero uses mode.DefaultInterruptGrace.
	InterruptGrace time.Duration

	// MaxResultBytes bounds serialized JSON results and previews. Zero uses mode.DefaultMaxResultBytes (64 KiB).
	MaxResultBytes int

	// MaxLogBytes bounds foreground logs and background_logs buffers. Zero uses DefaultMaxLogBytes (32 KiB).
	MaxLogBytes int

	// MaxSummaryBytes bounds each startup task index. Zero uses catalog.SummaryBytes.
	MaxSummaryBytes int

	// ModuleLimits optionally bounds CommonJS loading depth, count, and total bytes per session.
	ModuleLimits mode.ModuleLimits

	// InputLimits optionally bounds host-boundary payload size and nesting depth per session.
	// Zero uses mode defaults (32 MiB / depth 128).
	InputLimits mode.InputLimits

	// MisuseHints optionally appends host module migration/availability hints.
	MisuseHints []mode.MisuseHint

	// UnavailableCapabilities optionally registers omitted capability notices for help().
	UnavailableCapabilities []mode.UnavailableCapability

	// Secrets protects mode egress and partial preview windows. It defaults
	// to the secrets discovered by secrets.NewSecretScrubberFromEnv.
	Secrets *secrets.SecretScrubber

	// Redact overrides Secrets with a custom whole-field redactor.
	Redact func(string) string

	// Approval optionally sets a per-turn dispatch-time confirmation engine
	// (e.g. ModeMutating / ModeAll / ModeReadOnly). When configured on doro mcp
	// without a Decider, prompted actions fail closed with approval_required / ErrNoChannel
	// and 0 side effects (#411).
	Approval *approval.Engine

	// OnClose optionally registers caller-owned resource teardown (such as
	// downstream MCP bridges or BuildResult.Close) invoked during Server.Close().
	OnClose func() error

	// DebugRecorder optionally records execution telemetry in `-tags debug` builds.
	// In standard release builds this is always a no-op.
	DebugRecorder *debuglog.Recorder

	// NPMBridge optionally mounts a single controlled `npm` module and virtual
	// package loader (#437) into MCP VMs without escalating HostCaps.
	// For multi-session isolation, prefer NPMBridgeFactory.
	NPMBridge *npmpkg.Bridge

	// NPMBridgeFactory optionally constructs a fresh isolated *npmpkg.Bridge and
	// optional *mode.PackageContext for each MCP VM (preventing cross-window
	// npm.install leakage across named sessions and session.reset() while sharing
	// only the immutable content-addressed disk cache).
	NPMBridgeFactory func(ctx context.Context, spec host.VMSpec) (*npmpkg.Bridge, *mode.PackageContext, error)

	// NPMPackageContext optionally supplies a pre-seeded multi-version virtual
	// PackageContext derived from `--npm-lockfile` for MCP VMs.
	NPMPackageContext *mode.PackageContext

	// NPMBoundaryDigest carries the secret-free npm registry/lockfile boundary
	// fingerprint so windows with different npm configs never share archives.
	NPMBoundaryDigest string

	// CompatLegacyFS records whether `--compat-legacy-fs` rollback mode is active.
	CompatLegacyFS bool
}

// RunCodeInput defines the MCP input schema for the run_code tool.
type RunCodeInput struct {
	Code      string         `json:"code" jsonschema:"JavaScript source code to evaluate in the session"`
	Inputs    map[string]any `json:"inputs,omitempty" jsonschema:"Optional JSON object exposed to the script as per-turn inputs"`
	Session   string         `json:"session,omitempty" jsonschema:"Optional named session to persist variables across calls; pass \"new\" for a unique Host-allocated session name, or omit for an ephemeral one-shot window"`
	TimeoutMS *int64         `json:"timeout_ms,omitempty" jsonschema:"Optional per-call execution timeout in milliseconds (0 = no timeout; overrides server default)"`
}

// RunCodeOutput defines the structured JSON response for the run_code tool.
type RunCodeOutput struct {
	// Independent of output/log truncation, even for scalar JS results.
	SourceWarnings        []mode.SourceWarning `json:"source_warnings,omitempty"`
	SourceWarningsDropped int                  `json:"source_warnings_dropped,omitempty"`

	Session                 string          `json:"session,omitempty"`
	SessionID               string          `json:"session_id,omitempty"`
	VMGeneration            int             `json:"vm_generation,omitempty"`
	TurnSeq                 int64           `json:"turn_seq,omitempty"`
	SessionRebuilt          bool            `json:"session_rebuilt,omitempty"`
	Notice                  string          `json:"notice,omitempty"`
	StatePartial            bool            `json:"state_partial,omitempty"`
	SessionClosed           bool            `json:"session_closed,omitempty"`
	Status                  string          `json:"status"`
	HasResult               bool            `json:"has_result"`
	Result                  any             `json:"result,omitempty"`
	Preview                 bool            `json:"preview,omitempty"`
	Truncated               bool            `json:"truncated,omitempty"`
	IsNull                  bool            `json:"is_null,omitempty"`
	IsUndefined             bool            `json:"is_undefined,omitempty"`
	Logs                    []mode.LogEntry `json:"logs,omitempty"`
	LogsTruncated           bool            `json:"logs_truncated,omitempty"`
	LogsDropped             int             `json:"logs_dropped,omitempty"`
	BackgroundLogs          []mode.LogEntry `json:"background_logs,omitempty"`
	BackgroundLogsTruncated bool            `json:"background_logs_truncated,omitempty"`
	BackgroundLogsDropped   int             `json:"background_logs_dropped,omitempty"`
	Error                   *mode.Error     `json:"error,omitempty"`

	// Late deliveries belong to the indicated original turns, independently
	// of the current result and its output budget.
	BackgroundSourceWarnings        []mode.BackgroundSourceWarning `json:"background_source_warnings,omitempty"`
	BackgroundSourceWarningsDropped int                            `json:"background_source_warnings_dropped,omitempty"`

	// Receipts summarizes bounded, secret-redacted host operations executed in
	// this turn (#419). Omitted when no host actions occurred or on Beat-1 wake.
	Receipts *receipts.TurnSummary `json:"receipts,omitempty"`

	// DiffSummary provides a compact per-file mutation summary for this turn
	// (#410), directing callers to `await fs.diff(path)` for full unified diffs.
	DiffSummary *DiffSummary `json:"diff_summary,omitempty"`

	// Reconcile reports on-disk & runtime reconciliation facts on Beat-1
	// `session_archived` wake responses (#416/#10).
	Reconcile *host.ReconcileReport `json:"reconcile,omitempty"`
}

func unwrapHostBaseRegistry(reg mode.ModuleRegistry) mode.ModuleRegistry {
	cur := reg
	for range 16 {
		if cur == nil {
			return nil
		}
		switch r := cur.(type) {
		case *mcpNPMOverlayRegistry:
			cur = r.base
		case *mcpDiscoveryNPMRegistry:
			cur = r.base
		default:
			return cur
		}
	}
	return cur
}

func extractHostCapBoundary(reg mode.ModuleRegistry) (hostcap.BoundaryMetadata, bool) {
	return hostcap.BoundaryMetadataForRegistry(unwrapHostBaseRegistry(reg))
}

func randomBoundaryToken() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return hex.EncodeToString(buf[:])
	}
	return fmt.Sprintf("%d", time.Now().UnixNano())
}

func mergeHostCaps(a, b hostcap.HostCaps) hostcap.HostCaps {
	a = a.Normalize()
	b = b.Normalize()
	fsAccess := a.FS
	if b.FS > fsAccess {
		fsAccess = b.FS
	}
	return hostcap.HostCaps{
		FS:   fsAccess,
		Exec: a.Exec || b.Exec,
		Env:  a.Env || b.Env,
	}.Normalize()
}

func mergePathGuardConfigs(a, b pathguard.PathGuardConfig) pathguard.PathGuardConfig {
	out := pathguard.PathGuardConfig{
		ProtectedPaths:      append(slices.Clone(a.ProtectedPaths), b.ProtectedPaths...),
		ProtectedWritePaths: append(slices.Clone(a.ProtectedWritePaths), b.ProtectedWritePaths...),
		AllowedPaths:        append(slices.Clone(a.AllowedPaths), b.AllowedPaths...),
		HomeDir:             a.HomeDir,
		UserConfigDir:       a.UserConfigDir,
	}
	if out.HomeDir == "" {
		out.HomeDir = b.HomeDir
	}
	if out.UserConfigDir == "" {
		out.UserConfigDir = b.UserConfigDir
	}
	return out
}

func (cfg Config) effectiveBoundaryAndGuardrails() (host.ArchiveBoundary, pathguard.PathGuardConfig) {
	return cfg.effectiveBoundaryAndGuardrailsWithRuntime(cfg.Modules, "", "", "")
}

func (cfg Config) effectiveBoundaryAndGuardrailsWithRuntime(reg mode.ModuleRegistry, pinnedModConfigured, pinnedModReal, factoryToken string) (host.ArchiveBoundary, pathguard.PathGuardConfig) {
	meta, hasMeta := extractHostCapBoundary(reg)

	caps := cfg.HostCaps.Normalize()
	workDirs := slices.Clone(cfg.WorkDirs)
	confine := cfg.ConfineWorkDir
	guardrails := cfg.Guardrails
	if hasMeta {
		caps = mergeHostCaps(caps, meta.Caps)
		if len(workDirs) == 0 && len(meta.WorkDirs) > 0 {
			workDirs = slices.Clone(meta.WorkDirs)
		}
		confine = confine || meta.ConfineWorkDir
		guardrails = mergePathGuardConfigs(guardrails, meta.Guardrails)
		if pinnedModConfigured == "" {
			pinnedModConfigured = meta.ModulesDirConfigured
		}
		if pinnedModReal == "" {
			pinnedModReal = meta.ModulesDirReal
		}
	}

	servers := slices.Clone(cfg.MCPServerIdentities)
	if len(servers) == 0 && len(cfg.MCPServerNames) > 0 {
		servers = make([]host.MCPServerIdentity, 0, len(cfg.MCPServerNames))
		for _, name := range cfg.MCPServerNames {
			if trimmed := strings.TrimSpace(name); trimmed != "" {
				servers = append(servers, host.MCPServerIdentity{Name: trimmed})
			}
		}
	}

	hasModulesDir := strings.TrimSpace(cfg.ModulesDir) != "" || strings.TrimSpace(pinnedModReal) != "" || strings.TrimSpace(pinnedModConfigured) != ""

	var customModules []string
	if cfg.ModuleFactory != nil {
		if factoryToken != "" {
			customModules = append(customModules, factoryToken)
		} else {
			customModules = append(customModules, fmt.Sprintf("custom:module-factory:fn:%x", reflect.ValueOf(cfg.ModuleFactory).Pointer()))
		}
	}
	if reg != nil {
		accountedNative := make(map[string]struct{}, 8)
		if caps.HasFS() {
			accountedNative["fs"] = struct{}{}
		}
		if caps.HasWorkspace() {
			accountedNative["workspace"] = struct{}{}
		}
		if caps.Exec {
			accountedNative["exec"] = struct{}{}
		}
		if len(servers) > 0 {
			accountedNative["mcp"] = struct{}{}
			for _, srv := range servers {
				if name := strings.TrimSpace(srv.Name); name != "" {
					accountedNative["mcp/"+name] = struct{}{}
				}
			}
		}

		accountedPkg := make(map[string]struct{}, 24)
		if caps.Exec {
			accountedPkg["$"] = struct{}{}
		}
		if caps.HasProcess(hasMeta && meta.RunMode) {
			accountedPkg["process"] = struct{}{}
		}
		if hasMeta {
			// Account for hostcap.Build's built-in nodestdlib and fsbackend packages
			// so Config.ResolveArchiveScope() matches identically with or without Config.Modules.
			for _, pkg := range []string{
				"assert", "child_process", "doro", "events", "fs", "os", "path",
				"process", "stream", "string_decoder", "timers", "tty", "url", "util",
			} {
				accountedPkg[pkg] = struct{}{}
			}
		}
		if hasModulesDir {
			if sr, ok := reg.(interface{ ListSourcePackages() []string }); ok {
				for _, name := range sr.ListSourcePackages() {
					accountedPkg[name] = struct{}{}
				}
			}
		} else if cfg.HasLocalModules || (hasMeta && meta.HasSourceLoader) {
			customModules = append(customModules, "custom:local-modules")
		}

		for _, name := range reg.ListNative() {
			if _, ok := accountedNative[name]; !ok {
				customModules = append(customModules, "native:"+name)
			}
		}
		for _, info := range mode.ModuleCandidates(reg) {
			if info.Kind != "package" {
				continue
			}
			if _, ok := accountedPkg[info.Name]; !ok {
				customModules = append(customModules, "package:"+info.Name)
			}
		}

		if len(customModules) == 0 && !hasMeta && !hasModulesDir {
			customModules = append(customModules, "custom:modules-registry")
		}
	}

	if (cfg.NPMBridgeFactory != nil || cfg.NPMBridge != nil) && !slices.Contains(customModules, "native:npm") {
		customModules = append(customModules, "native:npm")
	}
	if cfg.NPMBridge != nil {
		for _, pkg := range cfg.NPMBridge.ListPackages() {
			tag := "package:" + pkg
			if !slices.Contains(customModules, tag) {
				customModules = append(customModules, tag)
			}
		}
	}
	if d := strings.TrimSpace(cfg.NPMBoundaryDigest); d != "" {
		customModules = append(customModules, "npm:"+d)
	}
	if cfg.CompatLegacyFS || (hasMeta && meta.CompatLegacyFS) {
		customModules = append(customModules, "compat:legacy-fs")
	}

	modReal := cfg.ModulesDir
	modConfigured := ""
	if strings.TrimSpace(pinnedModReal) != "" || strings.TrimSpace(pinnedModConfigured) != "" {
		modReal = pinnedModReal
		modConfigured = pinnedModConfigured
	}

	boundary := host.ArchiveBoundary{
		Version:              host.ArchiveBoundaryVersion,
		WorkDirs:             workDirs,
		HostCaps:             caps,
		ConfineWorkDir:       confine,
		Guardrails:           host.GuardrailBoundaryFromConfig(guardrails),
		ModulesDir:           modReal,
		ModulesDirConfigured: modConfigured,
		MCPServers:           servers,
		CustomModules:        customModules,
	}
	return boundary, guardrails
}

func guardrailBoundariesEqual(a, b host.GuardrailBoundary) bool {
	return slices.Equal(a.ProtectedPaths, b.ProtectedPaths) &&
		slices.Equal(a.ProtectedWritePaths, b.ProtectedWritePaths) &&
		slices.Equal(a.AllowedPaths, b.AllowedPaths) &&
		a.EffectiveHomeDir == b.EffectiveHomeDir &&
		a.EffectiveUserConfigDir == b.EffectiveUserConfigDir
}

func validateExplicitArchiveBoundary(explicit host.ArchiveBoundary, cfg Config, reg mode.ModuleRegistry, derived host.ArchiveBoundary) error {
	exp := explicit.Normalize()
	der := derived.Normalize()
	_, hasMeta := extractHostCapBoundary(reg)

	if hasMeta || !cfg.HostCaps.IsEmpty() {
		if exp.HostCaps != der.HostCaps {
			return fmt.Errorf("mcpserver: explicit ArchiveBoundary host_caps (%s) does not match runtime host_caps (%s)", exp.HostCaps, der.HostCaps)
		}
	}
	if hasMeta || cfg.ConfineWorkDir {
		if exp.ConfineWorkDir != der.ConfineWorkDir {
			return fmt.Errorf("mcpserver: explicit ArchiveBoundary confine_workdir (%t) does not match runtime (%t)", exp.ConfineWorkDir, der.ConfineWorkDir)
		}
	}
	if len(der.WorkDirs) > 0 {
		if exp.PrimaryWorkDir != der.PrimaryWorkDir || !slices.Equal(exp.WorkDirs, der.WorkDirs) {
			return errors.New("mcpserver: explicit ArchiveBoundary workdirs do not match runtime workdirs")
		}
	}
	if der.ModulesDir != "" || der.ModulesDirConfigured != "" {
		if exp.ModulesDir != der.ModulesDir || exp.ModulesDirConfigured != der.ModulesDirConfigured {
			return errors.New("mcpserver: explicit ArchiveBoundary modules_dir does not match mounted modules directory")
		}
	}
	if hasMeta || !der.Guardrails.IsEmpty() || strings.TrimSpace(cfg.Guardrails.HomeDir) != "" || strings.TrimSpace(cfg.Guardrails.UserConfigDir) != "" {
		if !guardrailBoundariesEqual(exp.Guardrails, der.Guardrails) {
			return errors.New("mcpserver: explicit ArchiveBoundary guardrails do not match runtime guardrails")
		}
	}
	if len(der.MCPServers) > 0 && !slices.Equal(exp.MCPServers, der.MCPServers) {
		return errors.New("mcpserver: explicit ArchiveBoundary mcp_servers do not match runtime MCP servers")
	}
	// Enforce exact consistency of npm module, npm digest, and legacy-fs compat
	// markers between explicit ArchiveBoundary and effective runtime config, while
	// preserving any embedder-supplied custom module tags.
	expHasNPMNative := slices.Contains(exp.CustomModules, "native:npm")
	derHasNPMNative := slices.Contains(der.CustomModules, "native:npm")
	if expHasNPMNative != derHasNPMNative {
		return fmt.Errorf("mcpserver: explicit ArchiveBoundary native:npm (%t) does not match runtime (%t)", expHasNPMNative, derHasNPMNative)
	}
	var expNPMDigests, derNPMDigests []string
	for _, m := range exp.CustomModules {
		if strings.HasPrefix(m, "npm:") {
			expNPMDigests = append(expNPMDigests, m)
		}
	}
	for _, m := range der.CustomModules {
		if strings.HasPrefix(m, "npm:") {
			derNPMDigests = append(derNPMDigests, m)
		}
	}
	if cfg.NPMBridgeFactory != nil && len(derNPMDigests) == 0 && len(expNPMDigests) > 0 {
		// Embedder supplied explicit npm:* identity in ArchiveBoundary for a factory.
	} else if !slices.Equal(expNPMDigests, derNPMDigests) {
		return fmt.Errorf("mcpserver: explicit ArchiveBoundary npm digest (%v) does not match runtime (%v)", expNPMDigests, derNPMDigests)
	}
	expCompatLegacy := slices.Contains(exp.CustomModules, "compat:legacy-fs")
	derCompatLegacy := slices.Contains(der.CustomModules, "compat:legacy-fs")
	if expCompatLegacy != derCompatLegacy {
		return fmt.Errorf("mcpserver: explicit ArchiveBoundary compat:legacy-fs (%t) does not match runtime (%t)", expCompatLegacy, derCompatLegacy)
	}
	if reg != nil {
		// Verify mounted native/package modules are accounted for by explicit boundary.
		expMCP := make(map[string]struct{}, len(exp.MCPServers))
		for _, srv := range exp.MCPServers {
			expMCP[srv.Name] = struct{}{}
		}
		for _, name := range reg.ListNative() {
			switch name {
			case "fs":
				if !exp.HostCaps.HasFS() {
					return errors.New("mcpserver: explicit ArchiveBoundary omits mounted fs capability")
				}
			case "workspace":
				if !exp.HostCaps.HasWorkspace() {
					return errors.New("mcpserver: explicit ArchiveBoundary omits mounted workspace capability")
				}
			case "exec":
				if !exp.HostCaps.Exec {
					return errors.New("mcpserver: explicit ArchiveBoundary omits mounted exec capability")
				}
			case "mcp":
				if len(exp.MCPServers) == 0 && !slices.Contains(exp.CustomModules, "native:mcp") {
					return errors.New("mcpserver: explicit ArchiveBoundary omits mounted mcp module")
				}
			default:
				if srvName, isMCP := strings.CutPrefix(name, "mcp/"); isMCP && srvName != "" {
					if _, ok := expMCP[srvName]; !ok && !slices.Contains(exp.CustomModules, "native:"+name) {
						return fmt.Errorf("mcpserver: explicit ArchiveBoundary omits mounted downstream MCP server %q", srvName)
					}
					continue
				}
				if !slices.Contains(exp.CustomModules, "native:"+name) {
					return fmt.Errorf("mcpserver: explicit ArchiveBoundary omits mounted native module %q", name)
				}
			}
		}
	}
	return nil
}

func validatePerVMRegistryAgainstBoundary(perVMReg mode.ModuleRegistry, boundary host.ArchiveBoundary) error {
	if perVMReg == nil {
		return nil
	}
	exp := boundary.Normalize()
	if meta, ok := extractHostCapBoundary(perVMReg); ok {
		if meta.Caps.Normalize() != exp.HostCaps {
			return fmt.Errorf("mcpserver: ModuleFactory registry host_caps (%s) does not match ArchiveBoundary (%s)", meta.Caps.Normalize(), exp.HostCaps)
		}
		if meta.ConfineWorkDir != exp.ConfineWorkDir {
			return fmt.Errorf("mcpserver: ModuleFactory registry confine_workdir (%t) does not match ArchiveBoundary (%t)", meta.ConfineWorkDir, exp.ConfineWorkDir)
		}
		if len(meta.WorkDirs) > 0 {
			metaBoundary := (host.ArchiveBoundary{WorkDirs: meta.WorkDirs}).Normalize()
			if metaBoundary.PrimaryWorkDir != exp.PrimaryWorkDir || !slices.Equal(metaBoundary.WorkDirs, exp.WorkDirs) {
				return errors.New("mcpserver: ModuleFactory registry workdirs do not match ArchiveBoundary")
			}
		}
		if meta.ModulesDirReal != "" || meta.ModulesDirConfigured != "" {
			metaMod := (host.ArchiveBoundary{
				ModulesDir:           meta.ModulesDirReal,
				ModulesDirConfigured: meta.ModulesDirConfigured,
			}).Normalize()
			if metaMod.ModulesDir != exp.ModulesDir || metaMod.ModulesDirConfigured != exp.ModulesDirConfigured {
				return errors.New("mcpserver: ModuleFactory registry modules_dir does not match ArchiveBoundary")
			}
		}
		metaGuard := host.GuardrailBoundaryFromConfig(meta.Guardrails)
		if !guardrailBoundariesEqual(metaGuard, exp.Guardrails) {
			return errors.New("mcpserver: ModuleFactory registry guardrails do not match ArchiveBoundary")
		}
		if meta.CompatLegacyFS != slices.Contains(exp.CustomModules, "compat:legacy-fs") {
			return fmt.Errorf("mcpserver: ModuleFactory registry compat_legacy_fs (%t) does not match ArchiveBoundary (%t)", meta.CompatLegacyFS, slices.Contains(exp.CustomModules, "compat:legacy-fs"))
		}
		return nil
	}

	expMCP := make(map[string]struct{}, len(exp.MCPServers))
	for _, srv := range exp.MCPServers {
		expMCP[srv.Name] = struct{}{}
	}
	for _, name := range perVMReg.ListNative() {
		switch name {
		case "fs":
			if !exp.HostCaps.HasFS() {
				return errors.New("mcpserver: ModuleFactory mounted fs module outside ArchiveBoundary")
			}
		case "workspace":
			if !exp.HostCaps.HasWorkspace() {
				return errors.New("mcpserver: ModuleFactory mounted workspace module outside ArchiveBoundary")
			}
		case "exec":
			if !exp.HostCaps.Exec {
				return errors.New("mcpserver: ModuleFactory mounted exec module outside ArchiveBoundary")
			}
		case "mcp":
			if len(exp.MCPServers) == 0 && !slices.Contains(exp.CustomModules, "native:mcp") {
				return errors.New("mcpserver: ModuleFactory mounted mcp module outside ArchiveBoundary")
			}
		default:
			if srvName, isMCP := strings.CutPrefix(name, "mcp/"); isMCP && srvName != "" {
				if _, ok := expMCP[srvName]; !ok && !slices.Contains(exp.CustomModules, "native:"+name) {
					return fmt.Errorf("mcpserver: ModuleFactory mounted downstream MCP server %q outside ArchiveBoundary", srvName)
				}
			}
		}
	}
	return nil
}

func orderedWorkDirsFromBoundary(b host.ArchiveBoundary) []string {
	if b.PrimaryWorkDir == "" && len(b.WorkDirs) == 0 {
		return nil
	}
	out := make([]string, 0, len(b.WorkDirs)+1)
	if b.PrimaryWorkDir != "" {
		out = append(out, filepath.FromSlash(b.PrimaryWorkDir))
	}
	for _, dir := range b.WorkDirs {
		if dir == "" || dir == b.PrimaryWorkDir {
			continue
		}
		out = append(out, filepath.FromSlash(dir))
	}
	return out
}

// ResolveArchiveScope derives the canonical logical + physical archive scope for cfg
// using the unified host.DeriveArchiveScope rule.
func (cfg Config) ResolveArchiveScope() host.ArchiveScope {
	if cfg.ArchiveBoundary != nil {
		return host.DeriveArchiveScope(cfg.Namespace, *cfg.ArchiveBoundary)
	}
	boundary, _ := cfg.effectiveBoundaryAndGuardrails()
	return host.DeriveArchiveScope(cfg.Namespace, boundary)
}

// Server exposes doro mode over MCP stdio with a single run_code tool backed by host.Manager.
type Server struct {
	cfg            Config
	modeOpts       mode.Options
	scrubber       *secrets.SecretScrubber
	pathGuard      *pathguard.PathGuard
	projectCtx     *projectctx.Context
	projectHint    string
	defaultTimeout time.Duration
	scope          host.ArchiveScope
	namespace      string
	hostMgr        *host.Manager
	closeModules   func() error
	archiveStore   host.ArchiveStore
	debugRec       *debuglog.Recorder
	mcpServer      *mcp.Server

	mu              sync.Mutex
	inFlightKeys    map[host.SessionKey]struct{}
	destroyedReason map[host.SessionKey]string
	closeDone       chan struct{} // non-nil as soon as shutdown starts
	closeErr        error         // published by closing closeDone
}

// New validates cfg, mounts any configured --modules-dir, initializes host.Manager,
// and creates a ready MCP Server.
func New(cfg Config) (server *Server, err error) {
	if !cfg.TrustMode {
		return nil, ErrTrustModeRequired
	}
	if cfg.MaxHotVMs < 0 {
		return nil, fmt.Errorf("invalid --max-hot-vms %d: must be >= 0", cfg.MaxHotVMs)
	}
	if cfg.MaxSessions < 0 {
		return nil, fmt.Errorf("invalid --max-sessions %d: must be >= 0", cfg.MaxSessions)
	}
	if cfg.MaxHotVMs > 0 && cfg.MaxSessions > 0 && cfg.MaxHotVMs != cfg.MaxSessions {
		return nil, fmt.Errorf("conflicting hot VM pool caps: max_hot_vms (%d) != max_sessions (%d)", cfg.MaxHotVMs, cfg.MaxSessions)
	}
	if cfg.UnlimitedHotVMs && (cfg.MaxHotVMs > 0 || cfg.MaxSessions > 0) {
		return nil, errors.New("conflicting hot VM pool caps: UnlimitedHotVMs cannot be combined with a positive MaxHotVMs/MaxSessions")
	}
	if cfg.IdleTTL < 0 {
		return nil, fmt.Errorf("invalid --idle-ttl %s: must be >= 0", cfg.IdleTTL)
	}
	if cfg.DisableIdleTTL && cfg.IdleTTL > 0 {
		return nil, fmt.Errorf("conflicting idle TTL config: DisableIdleTTL cannot be combined with IdleTTL=%s", cfg.IdleTTL)
	}
	if cfg.ReapInterval < 0 {
		return nil, fmt.Errorf("invalid reap interval %s: must be >= 0", cfg.ReapInterval)
	}
	if cfg.ArchiveRetention < 0 {
		return nil, fmt.Errorf("invalid --archive-retention %s: must be >= 0", cfg.ArchiveRetention)
	}
	if cfg.ArchiveNoExpiration && cfg.ArchiveRetention > 0 {
		return nil, fmt.Errorf("conflicting archive retention config: ArchiveNoExpiration cannot be combined with ArchiveRetention=%s", cfg.ArchiveRetention)
	}
	if cfg.DisableArchive && strings.TrimSpace(cfg.ArchiveDir) != "" {
		return nil, errors.New("conflicting archive config: --no-archive cannot be combined with --archive-dir")
	}
	if cfg.Timeout < 0 {
		return nil, fmt.Errorf("invalid --timeout %s: must be >= 0", cfg.Timeout)
	}
	if cfg.NoTimeout && cfg.Timeout > 0 {
		return nil, fmt.Errorf("conflicting timeout config: NoTimeout cannot be combined with Timeout=%s", cfg.Timeout)
	}
	if cfg.MaxResultBytes < 0 {
		return nil, fmt.Errorf("invalid --max-result-bytes %d: must be > 0", cfg.MaxResultBytes)
	}
	if cfg.MaxLogBytes < 0 {
		return nil, fmt.Errorf("invalid --max-log-bytes %d: must be > 0", cfg.MaxLogBytes)
	}
	if cfg.MaxSummaryBytes == 0 {
		cfg.MaxSummaryBytes = catalog.SummaryBytes
	}
	if err := catalog.ValidateSummaryBytes(cfg.MaxSummaryBytes); err != nil {
		return nil, fmt.Errorf("--max-summary-bytes %w", err)
	}

	maxHotVMs := cfg.MaxHotVMs
	if cfg.UnlimitedHotVMs {
		maxHotVMs = 0
	} else if maxHotVMs == 0 {
		if cfg.MaxSessions > 0 {
			maxHotVMs = cfg.MaxSessions
		} else {
			maxHotVMs = DefaultMaxHotVMs
		}
	}

	idleTTL := cfg.IdleTTL
	if cfg.DisableIdleTTL {
		idleTTL = 0
	} else if idleTTL == 0 {
		idleTTL = DefaultIdleTTL
	}

	timeout := cfg.Timeout
	if cfg.NoTimeout {
		timeout = 0
	} else if timeout == 0 {
		timeout = DefaultTimeout
	}
	maxResultBytes := cfg.MaxResultBytes
	if maxResultBytes == 0 {
		maxResultBytes = mode.DefaultMaxResultBytes
	}
	maxLogBytes := cfg.MaxLogBytes
	if maxLogBytes == 0 {
		maxLogBytes = DefaultMaxLogBytes
	}

	persistentArchive := !cfg.DisableArchive && (cfg.ArchiveStore != nil || strings.TrimSpace(cfg.ArchiveDir) != "")
	if cfg.ModuleFactory != nil && cfg.ArchiveBoundary == nil && persistentArchive {
		return nil, errors.New("mcpserver: persistent archiving with ModuleFactory requires an explicit ArchiveBoundary describing the factory's effective capability boundary")
	}
	if persistentArchive && cfg.NPMBridgeFactory != nil && strings.TrimSpace(cfg.NPMBoundaryDigest) == "" {
		hasExplicitNPMTag := false
		if cfg.ArchiveBoundary != nil {
			for _, m := range cfg.ArchiveBoundary.Normalize().CustomModules {
				if strings.HasPrefix(m, "npm:") {
					hasExplicitNPMTag = true
					break
				}
			}
		}
		if !hasExplicitNPMTag {
			return nil, errors.New("mcpserver: persistent archiving with NPMBridgeFactory requires NPMBoundaryDigest or an explicit ArchiveBoundary npm identity")
		}
	}

	reg := cfg.Modules
	if reg != nil && cfg.CompatLegacyFS {
		if preMeta, ok := extractHostCapBoundary(reg); ok && !preMeta.CompatLegacyFS {
			return nil, errors.New("mcpserver: Config.CompatLegacyFS=true contradicts pre-built Modules registry built with CompatLegacyFS=false")
		}
	}
	hasLocalModules := cfg.HasLocalModules
	var (
		closeModules        func() error
		pinnedModConfigured string
		pinnedModReal       string
	)
	if reg == nil && strings.TrimSpace(cfg.ModulesDir) != "" {
		loader, err := NewDirSourceLoader(cfg.ModulesDir)
		if err != nil {
			return nil, err
		}
		if mi, ok := loader.(interface {
			ConfiguredRoot() string
			RealRoot() string
		}); ok {
			pinnedModConfigured = mi.ConfiguredRoot()
			pinnedModReal = mi.RealRoot()
		}
		var srcLoader mode.SourceLoader = loader
		if cfg.NPMBridge != nil {
			srcLoader = &mcpNPMSourceLoader{local: loader, bridge: cfg.NPMBridge}
		}
		staticReg := mode.NewStaticRegistry(srcLoader)
		if cfg.NPMBridge != nil {
			if err := npmpkg.RegisterNPMModule(staticReg, cfg.NPMBridge); err != nil {
				_ = loader.Close()
				return nil, err
			}
		}
		reg = staticReg
		closeModules = loader.Close
		defer func() {
			if server == nil {
				_ = closeModules()
			}
		}()
		hasLocalModules = true
	} else if reg == nil && cfg.NPMBridge != nil {
		npmReg := mode.NewStaticRegistry(cfg.NPMBridge)
		if err := npmpkg.RegisterNPMModule(npmReg, cfg.NPMBridge); err != nil {
			return nil, err
		}
		reg = npmReg
	} else if reg != nil && cfg.NPMBridge != nil && cfg.NPMBridgeFactory == nil {
		reg = &mcpNPMOverlayRegistry{
			base:   reg,
			bridge: cfg.NPMBridge,
			mod:    npmpkg.BuildNPMModule(cfg.NPMBridge),
		}
	}

	factoryToken := ""
	if cfg.ModuleFactory != nil && cfg.ArchiveBoundary == nil {
		// In-memory-only ModuleFactory without explicit ArchiveBoundary receives an
		// ephemeral per-server token so distinct factories never share scopes.
		factoryToken = "custom:module-factory:ephemeral:" + randomBoundaryToken()
	}
	derivedBoundary, effGuardrails := cfg.effectiveBoundaryAndGuardrailsWithRuntime(reg, pinnedModConfigured, pinnedModReal, factoryToken)
	var scope host.ArchiveScope
	if cfg.ArchiveBoundary != nil {
		if err := validateExplicitArchiveBoundary(*cfg.ArchiveBoundary, cfg, reg, derivedBoundary); err != nil {
			return nil, err
		}
		scope = host.DeriveArchiveScope(cfg.Namespace, *cfg.ArchiveBoundary)
	} else {
		scope = host.DeriveArchiveScope(cfg.Namespace, derivedBoundary)
	}
	ns := scope.PhysicalNamespace

	meta, hasMeta := extractHostCapBoundary(reg)
	var effWorkDirs []string
	switch {
	case len(cfg.WorkDirs) > 0:
		effWorkDirs = slices.Clone(cfg.WorkDirs)
	case cfg.ArchiveBoundary == nil && hasMeta && len(meta.WorkDirs) > 0:
		effWorkDirs = slices.Clone(meta.WorkDirs)
	default:
		effWorkDirs = orderedWorkDirsFromBoundary(scope.Boundary)
	}
	defaultCWD := ""
	if len(effWorkDirs) > 0 && strings.TrimSpace(effWorkDirs[0]) != "" {
		defaultCWD = host.ResolveWorkspaceDir(effWorkDirs[0])
	}

	caps := scope.Boundary.HostCaps.Normalize()
	effConfine := scope.Boundary.ConfineWorkDir
	restorePolicy := &host.RestorePolicy{
		ExpectedNamespace: ns,
		FallbackCWD:       defaultCWD,
		DiscardEnv:        !caps.Env,
	}
	if len(effWorkDirs) > 0 || caps.HasFS() || caps.HasWorkspace() || effConfine {
		pg, err := pathguard.NewPathGuard(effWorkDirs, effConfine, effGuardrails)
		if err != nil {
			return nil, err
		}
		restorePolicy.PathGuard = pg
		if restorePolicy.FallbackCWD == "" {
			restorePolicy.FallbackCWD = pg.PrimaryRoot()
		}
	}

	store := cfg.ArchiveStore
	if store == nil {
		retention := cfg.ArchiveRetention
		if cfg.ArchiveNoExpiration {
			retention = 0
		} else if retention == 0 {
			retention = DefaultArchiveRetention
		}
		archiveDir := strings.TrimSpace(cfg.ArchiveDir)
		disabled := cfg.DisableArchive || archiveDir == ""
		fileStore, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{
			Dir:               archiveDir,
			Disabled:          disabled,
			Retention:         retention,
			AutoPruneInterval: host.DefaultAutoPruneInterval,
			SnapshotPolicy:    host.DefaultSnapshotPolicy(),
			Clock:             cfg.Clock,
		})
		if err != nil {
			return nil, err
		}
		store = fileStore
	}

	redact := cfg.Redact
	scrubber := cfg.Secrets
	var redactEdge func(string, bool) (string, bool)
	if redact == nil {
		if scrubber == nil {
			scrubber = secrets.NewSecretScrubberFromEnv(os.Environ())
		}
		redact, redactEdge = scrubber.RedactOverlapping, scrubber.RedactPreviewEdge
	}

	var projectCtx *projectctx.Context
	var projectHint string
	if caps.HasFS() && len(effWorkDirs) > 0 && defaultCWD != "" {
		projectCtx = projectctx.Resolve(projectctx.ResolveOptions{
			ActiveDir:         defaultCWD,
			WorkDirs:          effWorkDirs,
			ConfineWorkDir:    effConfine,
			Guard:             restorePolicy.PathGuard,
			DisableUserGlobal: true,
		})
		if projectCtx != nil {
			projectHint = strings.TrimSpace(projectCtx.MCPSummary())
		}
	}

	misuseHints := slices.Clone(cfg.MisuseHints)
	for _, legacy := range hostcap.LegacyModuleMisuseHints() {
		dup := false
		for _, cur := range misuseHints {
			if cur.Module == legacy.Module && cur.Member == legacy.Member {
				dup = true
				break
			}
		}
		if !dup {
			misuseHints = append(misuseHints, legacy)
		}
	}

	npmPkgCtx := cfg.NPMPackageContext
	if npmPkgCtx == nil && cfg.NPMBridge != nil {
		npmPkgCtx = npmPackageContextFromLockfile(cfg.NPMBridge.Lockfile())
	}

	baseModeOpts := mode.Options{
		InterruptGrace:          cfg.InterruptGrace,
		Modules:                 reg,
		PackageContext:          npmPkgCtx,
		PackageContextProvider:  mcpLivePackageContextProvider(cfg.NPMBridge, npmPkgCtx),
		PrepareDynamicImport:    mcpPrepareDynamicImportHook(cfg.NPMBridge),
		ModuleLimits:            cfg.ModuleLimits,
		InputLimits:             cfg.InputLimits,
		MaxResultBytes:          maxResultBytes,
		SamplePreviews:          true,
		RedactPreviewEdge:       redactEdge,
		MaxLogBytes:             maxLogBytes,
		MaxBackgroundLogBytes:   maxLogBytes,
		Redact:                  redact,
		MisuseHints:             misuseHints,
		UnavailableCapabilities: slices.Clone(cfg.UnavailableCapabilities),
	}

	var hostMgr *host.Manager
	vmFactory := func(ctx context.Context, spec host.VMSpec) (host.VM, error) {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		baseReg := baseModeOpts.Modules
		var cleanup func() error
		if cfg.ModuleFactory != nil {
			perVMReg, perVMCleanup, err := cfg.ModuleFactory(ctx, spec)
			if err != nil {
				if perVMCleanup != nil {
					_ = perVMCleanup()
				}
				return nil, err
			}
			if cfg.ArchiveBoundary != nil {
				if err := validatePerVMRegistryAgainstBoundary(perVMReg, scope.Boundary); err != nil {
					if perVMCleanup != nil {
						_ = perVMCleanup()
					}
					return nil, err
				}
			}
			baseReg = perVMReg
			cleanup = perVMCleanup
		}
		vmModeOpts := baseModeOpts
		if cfg.NPMBridgeFactory != nil {
			vmBridge, vmPkgCtx, npmErr := cfg.NPMBridgeFactory(ctx, spec)
			if npmErr != nil {
				if cleanup != nil {
					_ = cleanup()
				}
				return nil, npmErr
			}
			if vmBridge != nil {
				baseReg = &mcpNPMOverlayRegistry{
					base:   baseReg,
					bridge: vmBridge,
					mod:    npmpkg.BuildNPMModule(vmBridge),
				}
				if vmPkgCtx == nil {
					vmPkgCtx = npmPackageContextFromLockfile(vmBridge.Lockfile())
				}
				vmModeOpts.PackageContext = vmPkgCtx
				vmModeOpts.PackageContextProvider = mcpLivePackageContextProvider(vmBridge, vmPkgCtx)
				vmModeOpts.PrepareDynamicImport = mcpPrepareDynamicImportHook(vmBridge)
			}
		} else if cfg.NPMBridge != nil && cfg.ModuleFactory != nil {
			// When ModuleFactory replaces baseReg while a direct Config.NPMBridge is
			// configured, overlay the bridge onto perVMReg so runtime mounting matches
			// the derived ArchiveBoundary (which declares native:npm).
			baseReg = &mcpNPMOverlayRegistry{
				base:   baseReg,
				bridge: cfg.NPMBridge,
				mod:    npmpkg.BuildNPMModule(cfg.NPMBridge),
			}
			vmPkgCtx := cfg.NPMPackageContext
			if vmPkgCtx == nil {
				vmPkgCtx = npmPackageContextFromLockfile(cfg.NPMBridge.Lockfile())
			}
			vmModeOpts.PackageContext = vmPkgCtx
			vmModeOpts.PackageContextProvider = mcpLivePackageContextProvider(cfg.NPMBridge, vmPkgCtx)
			vmModeOpts.PrepareDynamicImport = mcpPrepareDynamicImportHook(cfg.NPMBridge)
		}
		return newMCPSessionVM(ctx, mcpVMBuildConfig{
			ModeOpts:         vmModeOpts,
			BaseRegistry:     baseReg,
			HostCaps:         cfg.HostCaps,
			BootstrapScripts: cfg.BootstrapScripts,
			Cleanup:          cleanup,
			HostMgr:          hostMgr,
			Spec:             spec,
			PathGuard:        restorePolicy.PathGuard,
			ProjectCtx:       projectCtx,
			ConfineWorkDir:   effConfine,
			Scrubber:         scrubber,
			Approval:         cfg.Approval,
		})
	}

	hostMgr, err = host.NewManager(host.Config{
		MaxHotVMs:     maxHotVMs,
		IdleTTL:       idleTTL,
		ReapInterval:  cfg.ReapInterval,
		DisableReaper: cfg.DisableReaper,
		DefaultCWD:    defaultCWD,
		ModeOptions:   baseModeOpts,
		VMFactory:     vmFactory,
		ArchiveStore:  store,
		RestorePolicy: restorePolicy,
		Clock:         cfg.Clock,
	})
	if err != nil {
		return nil, err
	}

	ver := strings.TrimSpace(cfg.Version)
	if ver == "" {
		ver = "v0.1.0-dev"
	}

	s := &Server{
		cfg:             cfg,
		modeOpts:        baseModeOpts,
		scrubber:        scrubber,
		pathGuard:       restorePolicy.PathGuard,
		projectCtx:      projectCtx,
		projectHint:     projectHint,
		defaultTimeout:  timeout,
		scope:           scope,
		namespace:       ns,
		hostMgr:         hostMgr,
		closeModules:    closeModules,
		archiveStore:    store,
		debugRec:        cfg.DebugRecorder,
		inFlightKeys:    make(map[host.SessionKey]struct{}),
		destroyedReason: make(map[host.SessionKey]string),
	}

	var toolDesc, serverInstructions, summary string
	if cfg.ModuleFactory != nil {
		// The factory replaces the startup registry. It may vary by session.
		toolDesc, serverInstructions = describeMCPCapabilities(nil, nil, false, nil, hostcap.HostCaps{}, false)
		summary = "Capabilities vary by window. Use help.search(query)."
	} else {
		var native, packages []string
		discoveryReg := reg
		if cfg.NPMBridgeFactory != nil {
			discoveryReg = &mcpDiscoveryNPMRegistry{base: reg}
		}
		installedPkgs := mcpInstalledPackagesForDiscovery(cfg.NPMBridge, npmPkgCtx)
		summary, native, packages = catalog.StartupCatalogWithBudget(discoveryReg, redact, cfg.MaxSummaryBytes)
		var local []string
		localSet := make(map[string]bool)
		if sr, ok := unwrapHostBaseRegistry(reg).(interface{ ListSourcePackages() []string }); hasLocalModules && ok {
			for _, name := range sr.ListSourcePackages() {
				if _, visible := slices.BinarySearch(packages, name); visible {
					local = append(local, name)
					localSet[name] = true
				}
			}
		}
		var builtinPackages []string
		for _, pkg := range packages {
			if !localSet[pkg] {
				builtinPackages = append(builtinPackages, pkg)
			}
		}
		builtinCaps, hasBuiltinCaps := hostcap.BuiltinHostCapsForRegistry(unwrapHostBaseRegistry(reg))
		if hasBuiltinCaps && !cfg.HostCaps.IsEmpty() {
			reqCaps := cfg.HostCaps.Normalize()
			if !reqCaps.Exec {
				builtinCaps.Exec = false
			}
			if reqCaps.FS < builtinCaps.FS {
				builtinCaps.FS = reqCaps.FS
			}
			if !reqCaps.Env {
				builtinCaps.Env = false
			}
		}
		toolDesc, serverInstructions = describeMCPCapabilities(native, builtinPackages, hasLocalModules, local, builtinCaps, hasBuiltinCaps)
		if hasBuiltinCaps || cfg.NPMBridgeFactory != nil || cfg.NPMBridge != nil || len(installedPkgs) > 0 {
			if card := strings.TrimSpace(BuildMCPCapabilityCard(discoveryReg, MCPDiscoveryOptions{
				InstalledPackages: installedPkgs,
				Redact:            redact,
				SummaryBytes:      cfg.MaxSummaryBytes,
			})); card != "" {
				toolDesc = strings.TrimSpace(toolDesc) + "\n" + card
				serverInstructions = strings.TrimSpace(serverInstructions) + "\n" + card
			}
		}
	}
	if projectHint != "" {
		serverInstructions = strings.TrimSpace(serverInstructions) + " " + projectHint
	}
	toolDesc, serverInstructions = redactMCPDescriptions(toolDesc, serverInstructions, summary, cfg.MaxSummaryBytes, redact)

	s.mcpServer = mcp.NewServer(&mcp.Implementation{
		Name:    "doro",
		Version: ver,
		Icons: []mcp.Icon{{
			Source:   "data:image/png;base64," + base64.StdEncoding.EncodeToString(serverIcon),
			MIMEType: "image/png",
			Sizes:    []string{"64x64"},
		}},
	}, &mcp.ServerOptions{
		Instructions: serverInstructions,
	})

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        RunCodeToolName,
		Description: toolDesc,
		InputSchema: runCodeInputSchema,
	}, s.handleRunCode)

	return s, nil
}

// Redact whole messages so matches can span generated labels or the join
// with the body. Publish only a common, bounded prefix, never a cut identifier.
func redactMCPDescriptions(description, instructions, summary string, budget int, redact func(string) string) (string, string) {
	desc, inst := redact(description), redact(instructions)
	if summary == "" {
		return desc, inst
	}
	for _, candidate := range []string{summary, "Task index: (partial). help.search(query)", "help.search(query)"} {
		tool := redact(candidate + " " + description)
		index, ok := strings.CutSuffix(tool, " "+desc)
		if !ok || index == "" || len(index) > budget || !utf8.ValidString(index) {
			continue
		}
		if server := redact(candidate + " " + instructions); server == index+" "+inst {
			return tool, server
		}
	}
	return desc, inst
}

func describeMCPCapabilities(native, builtinPackages []string, hasModulesDir bool, virtualModules []string, builtinCaps hostcap.HostCaps, hasBuiltinCaps bool) (toolDesc, serverInstructions string) {
	var mountParts []string
	if len(native) > 0 {
		mountParts = append(mountParts, fmt.Sprintf("mounted modules (%s)", strings.Join(native, ", ")))
	}
	if len(builtinPackages) > 0 {
		mountParts = append(mountParts, fmt.Sprintf("mounted packages (%s)", strings.Join(builtinPackages, ", ")))
	}
	// Only mounted mcp/<name> modules represent configured services.
	var verifiedMCP []string
	for _, modName := range native {
		if name, ok := strings.CutPrefix(modName, "mcp/"); ok && name != "" {
			verifiedMCP = append(verifiedMCP, name)
		}
	}
	if len(verifiedMCP) > 0 {
		mountParts = append(mountParts, fmt.Sprintf("downstream MCP servers (%s)", strings.Join(verifiedMCP, ", ")))
	}
	if hasModulesDir {
		if len(virtualModules) > 0 {
			const maxList = 8
			shown := virtualModules
			suffix := ""
			if len(shown) > maxList {
				shown = shown[:maxList]
				suffix = fmt.Sprintf(", +%d more", len(virtualModules)-maxList)
			}
			mountParts = append(mountParts, fmt.Sprintf("local virtual modules (%s%s)", strings.Join(shown, ", "), suffix))
		} else {
			mountParts = append(mountParts, "local virtual modules")
		}
	}

	normCaps := builtinCaps.Normalize()
	boundaryNote := ""
	hasBuiltinFS := normCaps.HasFS() && (slices.Contains(native, "fs") || slices.Contains(builtinPackages, "fs"))
	if hasBuiltinCaps && normCaps.Exec && slices.Contains(native, "exec") {
		switch {
		case hasBuiltinFS && normCaps.FS == hostcap.FSRead:
			boundaryNote = " Execution boundary: PathGuard restricts filesystem inspection APIs and exec cwd checks, while launched exec subprocesses have no OS sandbox and may modify host files."
		case hasBuiltinFS:
			boundaryNote = " Execution boundary: PathGuard restricts filesystem APIs and exec cwd checks, while launched exec subprocesses have no OS sandbox and may modify host files."
		default:
			boundaryNote = " Execution boundary: PathGuard restricts exec cwd checks, while launched exec subprocesses have no OS sandbox and may read or modify host files."
		}
	} else if hasBuiltinCaps && hasBuiltinFS {
		if normCaps.FS == hostcap.FSRead {
			boundaryNote = " Execution boundary: PathGuard restricts filesystem inspection APIs (read-only interface, not an OS sandbox)."
		} else {
			boundaryNote = " Execution boundary: PathGuard restricts filesystem APIs (interface restriction, not an OS sandbox)."
		}
	}

	sessionGuide := `Omit session for a one-shot run, pass a session name or session_id to keep state across calls, or pass session: "new" to allocate a unique collision-free session name (recommended for parallel subagents). ` +
		`Named sessions expose session.archive(), session.restore(), session.reset(), session.close(), session.history(), and session.status(); ` +
		`doro mcp does not spawn subagents (orchestration stays with the host harness).`

	if len(mountParts) > 0 {
		mounted := strings.Join(mountParts, ", ")
		if len(mounted) > 512 {
			mounted = "registered modules (see help.search(query))"
		}
		toolDesc = fmt.Sprintf(
			"Execute JavaScript in a powerful, open-ended doro window with require() access to %s.%s "+
				"%s Call help() or require.available() inside the window to inspect available capabilities. "+
				"Reach for this whenever writing code is cleaner, faster, or more expressive than chaining individual tools—such as multi-step analysis, batch inspection, data processing, scripting, or open-ended exploration.",
			mounted,
			boundaryNote,
			sessionGuide,
		)
		serverInstructions = fmt.Sprintf(
			"doro provides a powerful, open-ended JavaScript window via run_code with require() access to %s.%s "+
				"Feel free to reach for it whenever solving a task in code is cleaner or faster than chaining separate tools; use a named session (or session: \"new\" for parallel workers) to keep state across turns, and inspect capabilities with help() or require.available(). "+
				"Subagent orchestration is intentionally disabled in doro mcp.",
			mounted,
			boundaryNote,
		)
		return toolDesc, serverInstructions
	}

	toolDesc = "Execute JavaScript in a flexible, open-ended doro window. " +
		sessionGuide + " Call help() inside the window for runtime guidance. " +
		"Reach for this whenever writing code is cleaner or faster for computation, parsing, transformation, or multi-step exploration."
	serverInstructions = "doro provides a flexible, open-ended JavaScript window via run_code. " +
		"Feel free to reach for it for computation, parsing, data transformation, or multi-step exploration; use a named session (or session: \"new\" for parallel workers) to keep state across turns. " +
		"Subagent orchestration is intentionally disabled in doro mcp."
	return toolDesc, serverInstructions
}

var runCodeInputSchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"code": {
			"type": "string",
			"description": "JavaScript source code to evaluate in the session"
		},
		"inputs": {
			"type": ["object", "null"],
			"description": "Optional JSON object exposed to the script as per-turn inputs"
		},
		"session": {
			"type": "string",
			"description": "Optional named session to persist variables across calls; pass \"new\" for a unique Host-allocated session name, or omit for an ephemeral one-shot window"
		},
		"timeout_ms": {
			"type": "integer",
			"minimum": 0,
			"description": "Optional per-call execution timeout in milliseconds (0 disables timeout; overrides server default)"
		}
	},
	"required": ["code"],
	"additionalProperties": false
}`)

// Config returns the configuration used to create this Server.
func (s *Server) Config() Config {
	return s.cfg
}

// HostManager returns the underlying host.Manager powering this MCP Server.
func (s *Server) HostManager() *host.Manager {
	return s.hostMgr
}

// Namespace returns the resolved physical session archive namespace for this Server.
func (s *Server) Namespace() string {
	return s.namespace
}

// ArchiveScope returns the resolved logical and physical archive scope for this Server.
func (s *Server) ArchiveScope() host.ArchiveScope {
	return s.scope
}

// ActiveSessions returns the number of currently live Hot VMs in the Host pool.
func (s *Server) ActiveSessions() int {
	return s.hostMgr.Stats().HotVMs
}

// ProjectContext returns the read-only startup project context snapshot for
// this server (nil when no workspace directory was configured).
func (s *Server) ProjectContext() *projectctx.Context {
	return s.projectCtx
}

// ProjectContextHint returns the compact, redacted read-only MCPSummary() hint
// for this server without duplicating full AGENTS.md contents.
func (s *Server) ProjectContextHint() string {
	return s.redactString(s.projectHint)
}

// DownstreamSources reports the non-blocking health status of all mounted
// downstream MCP servers (`mcp/<name>`) on this server.
func (s *Server) DownstreamSources() []DownstreamSourceStatus {
	return inspectDownstreamSources(s.modeOpts.Modules)
}

// Serve runs the MCP server over stdin/stdout and gracefully archives/closes all sessions on exit.
func (s *Server) Serve(ctx context.Context) error {
	return s.ServeTransport(ctx, &mcp.StdioTransport{})
}

// ServeTransport runs the MCP server over the provided transport and gracefully archives/closes all sessions on exit.
func (s *Server) ServeTransport(ctx context.Context, transport mcp.Transport) error {
	if !s.cfg.TrustMode {
		return ErrTrustModeRequired
	}
	if ctx == nil {
		ctx = context.Background()
	}
	defer s.Close()
	return s.mcpServer.Run(ctx, transport)
}

// Close gracefully archives idle sessions, closes all live VMs, and stops the Host Manager.
// Concurrent and repeated calls wait for server-owned mounts to be released
// and return the same shutdown result.
func (s *Server) Close() error {
	s.mu.Lock()
	if done := s.closeDone; done != nil {
		s.mu.Unlock()
		<-done
		return s.closeErr
	}
	s.closeDone = make(chan struct{})
	s.destroyedReason = nil
	s.mu.Unlock()

	defer close(s.closeDone)
	s.closeErr = s.hostMgr.Close()
	if s.closeModules != nil {
		s.closeErr = errors.Join(s.closeErr, s.closeModules())
	}
	if s.cfg.OnClose != nil {
		s.closeErr = errors.Join(s.closeErr, s.cfg.OnClose())
	}
	return s.closeErr
}

func (s *Server) handleRunCode(ctx context.Context, _ *mcp.CallToolRequest, in RunCodeInput) (*mcp.CallToolResult, RunCodeOutput, error) {
	var start *debuglog.Timer
	if debuglog.Enabled && s.debugRec != nil {
		ctx, start = debuglog.Start(ctx)
	}

	rawSession := strings.TrimSpace(in.Session)
	callTimeout := s.defaultTimeout
	if in.TimeoutMS != nil {
		const maxTimeoutMS = int64(math.MaxInt64 / time.Millisecond)
		if *in.TimeoutMS < 0 || *in.TimeoutMS > maxTimeoutMS {
			out := RunCodeOutput{
				Session: rawSession,
				Status:  string(mode.StatusInvalidInput),
				Error: &mode.Error{
					Status:  mode.StatusInvalidInput,
					Message: fmt.Sprintf("invalid timeout_ms %d: must be between 0 and %d", *in.TimeoutMS, maxTimeoutMS),
				},
			}
			if debuglog.Enabled && s.debugRec != nil {
				s.recordRunCode(start, in, out, true)
			}
			return buildToolResult(out, true)
		}
		if *in.TimeoutMS == 0 {
			callTimeout = 0
		} else {
			callTimeout = time.Duration(*in.TimeoutMS) * time.Millisecond
		}
	}

	req := mode.Request{
		Code:    in.Code,
		Inputs:  in.Inputs,
		Timeout: callTimeout,
	}

	receiptBudget := receiptsBudgetForResultCap(s.modeOpts.MaxResultBytes)
	diffBudget := diffSummaryBudgetForResultCap(s.modeOpts.MaxResultBytes)
	runCtx, collector := receipts.Start(ctx, receipts.Options{
		MaxJSONBytes: receiptBudget,
		Redactor:     s.scrubber,
	})
	if s.cfg.Approval != nil {
		runCtx = approval.WithEngine(runCtx, s.cfg.Approval)
	}

	finalizeStructuredOutputs := func(out *RunCodeOutput, res mode.Result, ephemeral bool, namedKey *host.SessionKey, isErr *bool) {
		interrupted := res.Status == mode.StatusTimeout ||
			res.Status == mode.StatusInterrupted ||
			res.Status == mode.StatusCanceled ||
			ctx.Err() != nil
		summary := collector.Finalize(interrupted)
		if summary.Total > 0 {
			redactedSummary := redactTurnSummary(&summary, s.redactString)
			out.Receipts = redactedSummary
			out.DiffSummary = buildDiffSummary(*redactedSummary, ephemeral, diffBudget, s.redactString)
			if redactedSummary.HasUnknownWrite && namedKey != nil {
				s.hostMgr.MarkUnknownReceipt(*namedKey)
			}
			if applyApprovalOutcome(out, *redactedSummary, res) {
				*isErr = true
			}
			summarizeReceiptsNotice(out, *redactedSummary, s.DownstreamSources())
		} else if applyApprovalOutcome(out, summary, res) {
			*isErr = true
		}
	}

	// Ephemeral one-shot execution when session is omitted.
	if rawSession == "" {
		subRes, err := s.hostMgr.RunEphemeral(runCtx, req, host.EphemeralOptions{})
		if err != nil && subRes.Result.Status == "" {
			out := s.buildHostErrorOutput("", err)
			isErr := true
			finalizeStructuredOutputs(&out, subRes.Result, true, nil, &isErr)
			out.Notice = s.redactString(out.Notice)
			if debuglog.Enabled && s.debugRec != nil {
				s.recordRunCode(start, in, out, true)
			}
			return buildToolResult(out, true)
		}
		isErr := err != nil
		out := buildRunCodeOutput("", subRes.SessionID, subRes.VMGeneration, subRes.Result, false, "")
		applyResultHints(&out, subRes)
		finalizeStructuredOutputs(&out, subRes.Result, true, nil, &isErr)
		out.Notice = s.redactString(out.Notice)
		out.SessionClosed = true
		if debuglog.Enabled && s.debugRec != nil {
			s.recordRunCode(start, in, out, isErr)
		}
		return buildToolResult(out, isErr)
	}

	// Named session (supports `session: "new"` for collision-free swarm allocation,
	// explicit session names, and resuming existing logical sessions by session_id).
	key, keyErr := s.resolveSessionInput(ctx, rawSession)
	if debuglog.Enabled && start != nil {
		start.Resolved()
	}
	if keyErr != nil {
		out := s.buildHostErrorOutput(rawSession, keyErr)
		if debuglog.Enabled && s.debugRec != nil {
			s.recordRunCode(start, in, out, true)
		}
		return buildToolResult(out, true)
	}

	// Non-blocking per-key serialization ensures concurrent calls to the same logical
	// session return status: "busy" immediately (or "closed" if Server is closed) and
	// never race with hard-destroy cleanup or destroyedReason delivery.
	if acqErr := s.tryAcquireKey(key); acqErr != nil {
		out := s.buildHostErrorOutput(key.Name, acqErr)
		if debuglog.Enabled && s.debugRec != nil {
			s.recordRunCode(start, in, out, true)
		}
		return buildToolResult(out, true)
	}
	defer s.releaseKey(key)

	priorDestroyed := s.peekDestroyedReason(key)

	subRes, err := s.hostMgr.Submit(runCtx, key, req, host.SubmitOptions{
		WakePolicy:          host.WakeTwoBeat,
		Participant:         "mcp",
		LogicalTurnSeq:      true,
		OmitPreviousArchive: true,
	})

	// Host-level error before JS ran (e.g. ErrPoolBusy, ErrSessionBusy, ErrHostClosed).
	// Preserve any pending destroyedReason so the caller still receives the rebuilt notice on retry.
	if err != nil && !subRes.CodeExecuted {
		out := s.buildHostErrorOutput(key.Name, err)
		if debuglog.Enabled && s.debugRec != nil {
			s.recordRunCode(start, in, out, true)
		}
		return buildToolResult(out, true)
	}

	// Two-beat wake-up interception (Beat 1): code did NOT execute; fresh VM is ready under same SessionID.
	if subRes.WokeFromArchive && !subRes.CodeExecuted && subRes.Result.Status == host.StatusSessionArchived {
		s.clearDestroyedReason(key)
		reconcile := redactReconcileReport(subRes.Reconcile, diffBudget, s.redactString)
		wakeNotice := strings.TrimSpace(subRes.Notice)
		if reconcile != nil {
			appendNoticeField(&wakeNotice, reconcile.Notice())
		}
		appendNoticeField(&wakeNotice, "Previous _n references expired with the archived VM. Only saved named bindings can be restored.")
		out := RunCodeOutput{
			Session:        key.Name,
			SessionID:      subRes.SessionID,
			VMGeneration:   subRes.VMGeneration,
			SessionRebuilt: true,
			Notice:         s.redactString(wakeNotice),
			Status:         string(host.StatusSessionArchived),
			HasResult:      false,
			Reconcile:      reconcile,
		}
		if debuglog.Enabled && s.debugRec != nil {
			s.recordRunCode(start, in, out, false)
		}
		return buildToolResult(out, false)
	}

	notice := subRes.Notice
	rebuilt := subRes.WokeFromArchive || subRes.ResetAfterTurn
	if priorDestroyed != "" {
		s.clearDestroyedReason(key)
		rebuilt = true
		rebuiltNotice := fmt.Sprintf("Previous session %q %s; a fresh session was created and all previous variables were lost.", key.Name, priorDestroyed)
		if notice == "" {
			notice = rebuiltNotice
		} else {
			notice = rebuiltNotice + " " + notice
		}
	}

	// If a hard timeout/interrupt destroyed the physical VM (not an explicit session.close()
	// or a completed scheduled session.reset() that already attached a fresh VM), close the
	// logical session using a detached bounded context while holding this key's exclusive
	// in-flight lock so a canceled caller ctx cannot skip cleanup and no concurrent caller
	// can wake a fresh VM underneath CloseSession.
	if subRes.ResetAfterTurn {
		if subRes.Result.Status == mode.StatusTimeout || subRes.Result.Status == mode.StatusInterrupted {
			notice = strings.TrimSpace(notice + " The session was reset after this turn. Previous variables were cleared.")
		}
	} else if subRes.Result.SessionClosed && subRes.State != host.StateClosed && !(subRes.State == host.StateHot && subRes.Result.Status == mode.StatusCompleted) {
		reason := "was destroyed"
		switch subRes.Result.Status {
		case mode.StatusTimeout:
			reason = "timed out and was destroyed"
		case mode.StatusCanceled, mode.StatusInterrupted:
			reason = "was interrupted and destroyed"
		}
		closeCtx, cancelClose := context.WithTimeout(context.Background(), 5*time.Second)
		closeErr := s.hostMgr.CloseSession(closeCtx, key)
		cancelClose()
		if closeErr == nil || errors.Is(closeErr, host.ErrSessionNotFound) || errors.Is(closeErr, host.ErrSessionClosed) {
			s.recordDestroyedReason(key, reason)
		}
	} else if (subRes.Result.Status == mode.StatusTimeout || subRes.Result.Status == mode.StatusInterrupted) && !subRes.Result.SessionClosed && subRes.State == host.StateHot && notice == "" {
		notice = fmt.Sprintf("Execution stopped mid-turn (%s); partial state may have changed, and named session %q and its variables were preserved.", subRes.Result.Status, key.Name)
	}

	out := buildRunCodeOutput(key.Name, subRes.SessionID, subRes.VMGeneration, subRes.Result, rebuilt, notice)
	if subRes.ResetAfterTurn && subRes.State == host.StateHot {
		// The previous VM may have been destroyed by a hard interrupt.
		// Report the availability of the replacement logical session.
		out.SessionClosed = false
	} else if subRes.State == host.StateClosed {
		out.SessionClosed = true
	}
	if err != nil {
		if out.Error == nil {
			errOut := s.buildHostErrorOutput(key.Name, err)
			out.Status = errOut.Status
			out.Error = errOut.Error
		} else if !strings.Contains(err.Error(), out.Error.Message) || err.Error() != out.Error.Error() {
			// Preserve post-turn host errors (e.g. failed scheduled reset/close) alongside JS errors.
			if strings.Contains(err.Error(), "\n") {
				// A joined error repeats the original VM hint, which may have expired.
				cleanup := strings.TrimPrefix(err.Error(), out.Error.Error()+"\n")
				suffix := s.redactString("Post-turn session cleanup error: " + cleanup)
				if out.Notice == "" {
					out.Notice = suffix
				} else {
					out.Notice += " " + suffix
				}
			}
		}
	}
	isErr := err != nil
	applyResultHints(&out, subRes)
	if subRes.CodeExecuted {
		finalizeStructuredOutputs(&out, subRes.Result, false, &key, &isErr)
	}
	out.Notice = s.redactString(out.Notice)
	if debuglog.Enabled && s.debugRec != nil {
		s.recordRunCode(start, in, out, isErr)
	}
	return buildToolResult(out, isErr)
}

func (s *Server) resolveSessionInput(ctx context.Context, rawSession string) (host.SessionKey, error) {
	if strings.EqualFold(rawSession, host.SessionNameNew) {
		key, _, err := s.hostMgr.ResolveSessionKey(s.namespace, rawSession)
		return key, err
	}
	if key, ok := s.hostMgr.LookupSession(s.namespace, rawSession); ok {
		return key, nil
	}
	// Also check cold archives on disk so callers resuming by session_id after restart succeed.
	if finder, ok := s.archiveStore.(interface {
		LookupSessionID(context.Context, string, string) (host.SessionKey, bool, error)
	}); ok {
		key, found, err := finder.LookupSessionID(ctx, s.namespace, rawSession)
		if err != nil {
			return host.SessionKey{}, err
		}
		if found {
			key = key.Normalize()
			if key.Namespace == s.namespace && key.Validate() == nil {
				return key, nil
			}
		}
	} else if lister, ok := s.archiveStore.(interface {
		List(ctx context.Context, namespace string) ([]host.PersistedSession, error)
	}); ok {
		if ctx == nil {
			ctx = context.Background()
		}
		if archived, err := lister.List(ctx, s.namespace); err == nil {
			for _, ps := range archived {
				if ps.SessionID == rawSession {
					key := ps.Key.Normalize()
					if key.Namespace == s.namespace && key.Validate() == nil {
						return key, nil
					}
				}
			}
		}
	}
	key, _, err := s.hostMgr.ResolveSessionKey(s.namespace, rawSession)
	return key, err
}

func (s *Server) tryAcquireKey(key host.SessionKey) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closeDone != nil {
		return host.ErrHostClosed
	}
	if s.inFlightKeys == nil {
		s.inFlightKeys = make(map[host.SessionKey]struct{})
	}
	if _, busy := s.inFlightKeys[key]; busy {
		return host.ErrSessionBusy
	}
	s.inFlightKeys[key] = struct{}{}
	return nil
}

func (s *Server) releaseKey(key host.SessionKey) {
	s.mu.Lock()
	delete(s.inFlightKeys, key)
	s.mu.Unlock()
}

func (s *Server) redactString(v string) string {
	if s == nil || s.modeOpts.Redact == nil || v == "" {
		return v
	}
	return s.modeOpts.Redact(v)
}

func (s *Server) buildHostErrorOutput(sessionName string, err error) RunCodeOutput {
	out := buildHostErrorOutput(sessionName, err)
	if out.Error != nil {
		out.Error.Message = s.redactString(out.Error.Message)
	}
	return out
}

func buildHostErrorOutput(sessionName string, err error) RunCodeOutput {
	status := "session_error"
	switch {
	case errors.Is(err, host.ErrPoolBusy):
		status = "pool_busy"
	case errors.Is(err, host.ErrSessionBusy):
		status = string(mode.StatusBusy)
	case errors.Is(err, host.ErrHostClosed), errors.Is(err, host.ErrSessionClosed), errors.Is(err, mode.ErrClosed):
		status = string(mode.StatusClosed)
	case errors.Is(err, host.ErrInvalidSessionName):
		status = string(mode.StatusInvalidInput)
	case errors.Is(err, context.DeadlineExceeded):
		status = string(mode.StatusTimeout)
	case errors.Is(err, context.Canceled):
		status = string(mode.StatusInterrupted)
	}
	return RunCodeOutput{
		Session: sessionName,
		Status:  status,
		Error: &mode.Error{
			Status:  mode.Status(status),
			Message: err.Error(),
		},
	}
}

func (s *Server) recordDestroyedReason(key host.SessionKey, reason string) {
	if reason == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closeDone != nil {
		return
	}
	if len(s.destroyedReason) >= maxDestroyedHistory {
		clear(s.destroyedReason)
	}
	s.destroyedReason[key] = reason
}

func (s *Server) peekDestroyedReason(key host.SessionKey) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.destroyedReason == nil {
		return ""
	}
	return s.destroyedReason[key]
}

func (s *Server) clearDestroyedReason(key host.SessionKey) {
	s.mu.Lock()
	if s.destroyedReason != nil {
		delete(s.destroyedReason, key)
	}
	s.mu.Unlock()
}

func (s *Server) recordRunCode(start *debuglog.Timer, in RunCodeInput, out RunCodeOutput, isError bool) {
	duration, profile := start.Snapshot()
	// Deliberately omit in.Inputs. Even a short input preview can copy
	// private source material into diagnostics when JS only returned ranks.
	// Keep the operation profile and the already scrubbed egress instead.
	ev := debuglog.Execution{
		Session:                 s.redactString(out.Session),
		SessionID:               out.SessionID,
		SessionRebuilt:          out.SessionRebuilt,
		SessionClosed:           out.SessionClosed,
		Code:                    s.redactString(in.Code),
		Duration:                duration,
		Profile:                 profile,
		Status:                  out.Status,
		IsError:                 isError,
		HasResult:               out.HasResult,
		Result:                  out.Result,
		IsNull:                  out.IsNull,
		IsUndefined:             out.IsUndefined,
		Preview:                 out.Preview,
		Truncated:               out.Truncated,
		LogsCount:               len(out.Logs),
		LogsTruncated:           out.LogsTruncated,
		LogsDropped:             out.LogsDropped,
		BackgroundLogsCount:     len(out.BackgroundLogs),
		BackgroundLogsTruncated: out.BackgroundLogsTruncated,
		BackgroundLogsDropped:   out.BackgroundLogsDropped,
		Notice:                  out.Notice,
	}
	if out.Error != nil {
		ev.ErrorStatus = string(out.Error.Status)
		ev.ErrorMessage = out.Error.Message
		// Input validation can echo arbitrary property paths and numbers.
		// Keep the detailed response for the caller only. A timeout rejected
		// before dispatch has no VM error and never inspects the input map.
		if out.Error.Status == mode.StatusInvalidInput && out.Error.Cause != nil {
			ev.ErrorMessage = "invalid input"
		}
		ev.ErrorFilename = out.Error.Filename
		ev.ErrorLine = out.Error.Line
		ev.ErrorColumn = out.Error.Column
	}
	s.debugRec.Record(ev)
}

func buildToolResult(out RunCodeOutput, isError bool) (*mcp.CallToolResult, RunCodeOutput, error) {
	if !isError {
		return nil, out, nil
	}
	raw, err := json.Marshal(out)
	if err != nil {
		raw = []byte(fmt.Sprintf(`{"status":%q}`, out.Status))
	}
	return &mcp.CallToolResult{
		IsError:           true,
		StructuredContent: out,
		Content:           []mcp.Content{&mcp.TextContent{Text: string(raw)}},
	}, out, nil
}

func buildRunCodeOutput(sessionName, logicalSessionID string, vmGen int, res mode.Result, rebuilt bool, notice string) RunCodeOutput {
	sessionID := logicalSessionID
	if sessionID == "" {
		sessionID = res.SessionID
	}
	// A one-byte cap cannot carry even the two quotes of a JSON string.
	// Omit an empty, cut sample, preserving the receipt and the live value.
	if res.Preview && res.Truncated && res.Value == "" {
		res.Value = nil
	}
	return RunCodeOutput{
		Session:                 sessionName,
		SessionID:               sessionID,
		VMGeneration:            vmGen,
		TurnSeq:                 res.TurnSeq,
		SourceWarnings:          res.SourceWarnings,
		SourceWarningsDropped:   res.SourceWarningsDropped,
		SessionRebuilt:          rebuilt,
		Notice:                  notice,
		StatePartial:            res.StatePartial,
		SessionClosed:           res.SessionClosed,
		Status:                  string(res.Status),
		HasResult:               res.HasResult,
		Result:                  res.Value,
		Preview:                 res.Preview,
		Truncated:               res.Truncated,
		IsNull:                  res.IsNull,
		IsUndefined:             res.IsUndefined,
		Logs:                    res.Logs,
		LogsTruncated:           res.LogsTruncated,
		LogsDropped:             res.LogsDropped,
		BackgroundLogs:          res.BackgroundLogs,
		BackgroundLogsTruncated: res.BackgroundLogsTruncated,
		BackgroundLogsDropped:   res.BackgroundLogsDropped,
		Error:                   res.Error,

		BackgroundSourceWarnings:        res.BackgroundSourceWarnings,
		BackgroundSourceWarningsDropped: res.BackgroundSourceWarningsDropped,
	}
}

type mcpNPMSourceLoader struct {
	local  mode.SourceLoader
	bridge *npmpkg.Bridge
}

func mcpLocalOwnsRootPackage(loadFn func(string) ([]byte, error), listFn func() []string, virtualPath string) bool {
	if loadFn == nil && listFn == nil {
		return false
	}
	clean := path.Clean(virtualPath)
	if !strings.HasPrefix(clean, "/node_modules/") {
		return false
	}
	rest := strings.TrimPrefix(clean, "/node_modules/")
	firstSeg := rest
	if idx := strings.Index(rest, "/node_modules/"); idx >= 0 {
		firstSeg = rest[:idx]
	}
	pkgName := ""
	if strings.HasPrefix(firstSeg, "@") {
		parts := strings.SplitN(firstSeg, "/", 3)
		if len(parts) >= 2 && parts[0] != "@" && parts[1] != "" {
			pkgName = parts[0] + "/" + parts[1]
		}
	} else {
		if idx := strings.IndexByte(firstSeg, '/'); idx > 0 {
			pkgName = firstSeg[:idx]
		} else if firstSeg != "" {
			pkgName = firstSeg
		}
	}
	if pkgName == "" || npmpkg.ValidatePackageName(pkgName) != nil {
		return false
	}
	if loadFn != nil {
		if _, err := loadFn("/node_modules/" + pkgName + "/package.json"); err == nil {
			return true
		}
	}
	if listFn != nil && slices.Contains(listFn(), pkgName) {
		return true
	}
	return false
}

func (l *mcpNPMSourceLoader) Load(virtualPath string) ([]byte, error) {
	if err := validateMCPVirtualPath(virtualPath); err != nil {
		return nil, err
	}
	clean := path.Clean(virtualPath)
	if strings.HasPrefix(clean, "/pkg/") {
		return l.bridge.Load(clean)
	}
	if l.local != nil {
		data, err := l.local.Load(virtualPath)
		if err == nil || !errors.Is(err, mode.ErrModuleNotFound) {
			return data, err
		}
		var listFn func() []string
		if pl, ok := l.local.(mode.PackageLister); ok {
			listFn = pl.ListPackages
		}
		if mcpLocalOwnsRootPackage(l.local.Load, listFn, clean) {
			return nil, mode.ErrModuleNotFound
		}
	}
	return loadNPMBridgeWithNested(l.bridge, clean)
}

func (l *mcpNPMSourceLoader) LoadSourceWithOrigin(virtualPath string) ([]byte, string, error) {
	if err := validateMCPVirtualPath(virtualPath); err != nil {
		return nil, "", err
	}
	clean := path.Clean(virtualPath)
	if strings.HasPrefix(clean, "/pkg/") {
		data, err := l.bridge.Load(clean)
		return data, "", err
	}
	if l.local != nil {
		if ol, ok := l.local.(interface {
			LoadSourceWithOrigin(string) ([]byte, string, error)
		}); ok {
			data, origin, err := ol.LoadSourceWithOrigin(virtualPath)
			if err == nil || !errors.Is(err, mode.ErrModuleNotFound) {
				return data, origin, err
			}
		} else {
			data, err := l.local.Load(virtualPath)
			if err == nil || !errors.Is(err, mode.ErrModuleNotFound) {
				return data, "", err
			}
		}
		var listFn func() []string
		if pl, ok := l.local.(mode.PackageLister); ok {
			listFn = pl.ListPackages
		}
		if mcpLocalOwnsRootPackage(l.local.Load, listFn, clean) {
			return nil, "", mode.ErrModuleNotFound
		}
	}
	data, err := loadNPMBridgeWithNested(l.bridge, clean)
	return data, "", err
}

func (l *mcpNPMSourceLoader) ListPackages() []string {
	var out []string
	if pl, ok := l.local.(mode.PackageLister); ok {
		out = append(out, pl.ListPackages()...)
	}
	if l.bridge != nil {
		out = append(out, l.bridge.ListPackages()...)
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// mcpDiscoveryNPMRegistry is a lightweight read-only startup discovery overlay
// that advertises the guaranteed per-VM `npm` module without instantiating a
// mutable per-VM *npmpkg.Bridge at server startup.
type mcpDiscoveryNPMRegistry struct {
	base mode.ModuleRegistry
}

func (r *mcpDiscoveryNPMRegistry) LookupNative(name string) (*mode.NativeModule, bool) {
	if name == "npm" {
		return &mode.NativeModule{
			Name:        "npm",
			Description: "Controlled npm package search, inspection, and installation",
			Exports:     map[string]any{},
		}, true
	}
	if r.base != nil {
		return r.base.LookupNative(name)
	}
	return nil, false
}

func (r *mcpDiscoveryNPMRegistry) ListNative() []string {
	var out []string
	if r.base != nil {
		out = append(out, r.base.ListNative()...)
	}
	out = append(out, "npm")
	slices.Sort(out)
	return slices.Compact(out)
}

func (r *mcpDiscoveryNPMRegistry) ListAvailable() []mode.ModuleInfo {
	var out []mode.ModuleInfo
	if r.base != nil {
		out = append(out, mode.ModuleCandidates(r.base)...)
	}
	for _, item := range out {
		if item.Kind == "native" && item.Name == "npm" {
			return out
		}
	}
	out = append(out, mode.ModuleInfo{
		Name:        "npm",
		Kind:        "native",
		Description: "Controlled npm package search, inspection, and installation",
	})
	return out
}

func (r *mcpDiscoveryNPMRegistry) LoadSource(virtualPath string) ([]byte, error) {
	if r.base != nil {
		return r.base.LoadSource(virtualPath)
	}
	return nil, mode.ErrModuleNotFound
}

func (r *mcpDiscoveryNPMRegistry) CatalogNativeSource(owner mode.ModuleRegistry, name string) mode.ModuleRegistry {
	if r == nil || owner != r || name == "npm" {
		return nil
	}
	return r.base
}

func (r *mcpDiscoveryNPMRegistry) LookupBuiltinSource(bareName string) ([]byte, bool) {
	if r == nil {
		return nil, false
	}
	cur := r.base
	for range 16 {
		if cur == nil {
			return nil, false
		}
		if bl, ok := cur.(interface {
			LookupBuiltinSource(string) ([]byte, bool)
		}); ok {
			if src, found := bl.LookupBuiltinSource(bareName); found {
				return src, true
			}
		}
		u, ok := cur.(interface {
			UnwrapModuleSources() mode.ModuleRegistry
		})
		if !ok {
			return nil, false
		}
		next := u.UnwrapModuleSources()
		if next == cur {
			return nil, false
		}
		cur = next
	}
	return nil, false
}

func (r *mcpDiscoveryNPMRegistry) UnwrapInMemoryHelp() mode.ModuleRegistry {
	if r == nil {
		return nil
	}
	return r.base
}

func (r *mcpDiscoveryNPMRegistry) HostCapBoundaryOptional() (hostcap.BoundaryMetadata, bool) {
	if r == nil {
		return hostcap.BoundaryMetadata{}, false
	}
	return hostcap.BoundaryMetadataForRegistry(r.base)
}

func mcpInstalledPackagesForDiscovery(bridge *npmpkg.Bridge, pkgCtx *mode.PackageContext) []catalog.InstalledPackage {
	seen := make(map[string]catalog.InstalledPackage)
	if pkgCtx != nil {
		for rootName, vRoot := range pkgCtx.RootDependencies {
			name := strings.TrimSpace(rootName)
			if name == "" {
				continue
			}
			version := ""
			if inst := pkgCtx.Packages[vRoot]; inst != nil {
				if strings.TrimSpace(inst.Name) != "" {
					name = strings.TrimSpace(inst.Name)
				}
				version = strings.TrimSpace(inst.Version)
			}
			seen[name] = catalog.InstalledPackage{Name: name, Version: version}
		}
	}
	if bridge != nil {
		if lock := bridge.Lockfile(); lock != nil {
			for rootName, id := range lock.Roots {
				name := strings.TrimSpace(rootName)
				if name == "" {
					continue
				}
				version := ""
				if entry, ok := lock.Packages[id]; ok {
					if strings.TrimSpace(entry.Name) != "" {
						name = strings.TrimSpace(entry.Name)
					}
					version = strings.TrimSpace(entry.Version)
				}
				seen[name] = catalog.InstalledPackage{Name: name, Version: version}
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	names := make([]string, 0, len(seen))
	for k := range seen {
		names = append(names, k)
	}
	slices.Sort(names)
	out := make([]catalog.InstalledPackage, 0, len(names))
	for _, k := range names {
		out = append(out, seen[k])
	}
	return out
}

// mcpNPMOverlayRegistry layers a per-VM isolated *npmpkg.Bridge + `npm` module
// over a shared base registry without mutating the shared base across windows.
type mcpNPMOverlayRegistry struct {
	base   mode.ModuleRegistry
	bridge *npmpkg.Bridge
	mod    mode.NativeModule
}

func (r *mcpNPMOverlayRegistry) HostContextInitializer() func(context.Context) {
	if r == nil || r.base == nil {
		return nil
	}
	if h, ok := r.base.(interface{ HostContextInitializer() func(context.Context) }); ok && h != nil {
		return h.HostContextInitializer()
	}
	return nil
}

func (r *mcpNPMOverlayRegistry) LookupNative(name string) (*mode.NativeModule, bool) {
	if name == "npm" {
		cp := r.mod
		return &cp, true
	}
	if r.base != nil {
		return r.base.LookupNative(name)
	}
	return nil, false
}

func (r *mcpNPMOverlayRegistry) ListNative() []string {
	var out []string
	if r.base != nil {
		out = append(out, r.base.ListNative()...)
	}
	out = append(out, "npm")
	slices.Sort(out)
	return slices.Compact(out)
}

func (r *mcpNPMOverlayRegistry) ListAvailable() []mode.ModuleInfo {
	var out []mode.ModuleInfo
	if r.base != nil {
		out = append(out, mode.ModuleCandidates(r.base)...)
	}
	hasNPM := false
	for _, item := range out {
		if item.Kind == "native" && item.Name == "npm" {
			hasNPM = true
			break
		}
	}
	if !hasNPM {
		out = append(out, mode.ModuleInfo{
			Name:        r.mod.Name,
			Kind:        "native",
			Description: r.mod.Description,
		})
	}
	for _, pkg := range r.bridge.ListPackages() {
		out = append(out, mode.ModuleInfo{Name: pkg, Kind: "package"})
	}
	return out
}

// UnwrapInMemoryHelp allows LookupInMemorySourceHelp to inspect built-in
// in-memory PackageHelp (e.g. doro/edit, doro/grep, node:fs/promises)
// without exposing UnwrapModuleSources to non-help paths.
func (r *mcpNPMOverlayRegistry) UnwrapInMemoryHelp() mode.ModuleRegistry {
	if r == nil {
		return nil
	}
	return r.base
}

func (r *mcpNPMOverlayRegistry) HostCapBoundaryOptional() (hostcap.BoundaryMetadata, bool) {
	if r == nil {
		return hostcap.BoundaryMetadata{}, false
	}
	return hostcap.BoundaryMetadataForRegistry(r.base)
}

func (r *mcpNPMOverlayRegistry) LookupBuiltinSource(bareName string) ([]byte, bool) {
	cur := r.base
	for range 16 {
		if cur == nil {
			return nil, false
		}
		if bl, ok := cur.(interface {
			LookupBuiltinSource(string) ([]byte, bool)
		}); ok {
			if src, found := bl.LookupBuiltinSource(bareName); found {
				return src, true
			}
		}
		u, ok := cur.(interface {
			UnwrapModuleSources() mode.ModuleRegistry
		})
		if !ok {
			return nil, false
		}
		next := u.UnwrapModuleSources()
		if next == cur {
			return nil, false
		}
		cur = next
	}
	return nil, false
}

func (r *mcpNPMOverlayRegistry) LoadSource(virtualPath string) ([]byte, error) {
	if err := validateMCPVirtualPath(virtualPath); err != nil {
		return nil, err
	}
	clean := path.Clean(virtualPath)
	if strings.HasPrefix(clean, "/pkg/") {
		return r.bridge.Load(clean)
	}
	if r.base != nil {
		data, err := r.base.LoadSource(virtualPath)
		if err == nil || !errors.Is(err, mode.ErrModuleNotFound) {
			return data, err
		}
		var listFn func() []string
		if sp, ok := unwrapHostBaseRegistry(r.base).(interface{ ListSourcePackages() []string }); ok {
			listFn = sp.ListSourcePackages
		}
		if mcpLocalOwnsRootPackage(r.base.LoadSource, listFn, clean) {
			return nil, mode.ErrModuleNotFound
		}
	}
	return loadNPMBridgeWithNested(r.bridge, clean)
}

func (r *mcpNPMOverlayRegistry) LoadSourceWithOrigin(virtualPath string) ([]byte, string, error) {
	if err := validateMCPVirtualPath(virtualPath); err != nil {
		return nil, "", err
	}
	clean := path.Clean(virtualPath)
	if strings.HasPrefix(clean, "/pkg/") {
		data, err := r.bridge.Load(clean)
		return data, "", err
	}
	if r.base != nil {
		data, origin, err := mode.LoadSourceWithOrigin(r.base, virtualPath)
		if err == nil || !errors.Is(err, mode.ErrModuleNotFound) {
			return data, origin, err
		}
		var listFn func() []string
		if sp, ok := unwrapHostBaseRegistry(r.base).(interface{ ListSourcePackages() []string }); ok {
			listFn = sp.ListSourcePackages
		}
		if mcpLocalOwnsRootPackage(r.base.LoadSource, listFn, clean) {
			return nil, "", mode.ErrModuleNotFound
		}
	}
	data, err := loadNPMBridgeWithNested(r.bridge, clean)
	return data, "", err
}

func validateMCPVirtualPath(virtualPath string) error {
	if strings.ContainsRune(virtualPath, '\x00') || strings.ContainsRune(virtualPath, '\\') {
		return fmt.Errorf("%w: invalid virtual path", mode.ErrInvalidSpecifier)
	}
	for _, seg := range strings.Split(virtualPath, "/") {
		if seg == ".." {
			return fmt.Errorf("%w: path traversal forbidden", mode.ErrInvalidSpecifier)
		}
	}
	return nil
}

func loadNPMBridgeWithNested(bridge *npmpkg.Bridge, clean string) ([]byte, error) {
	if bridge == nil {
		return nil, mode.ErrModuleNotFound
	}
	if data, err := bridge.Load(clean); err == nil || !errors.Is(err, mode.ErrModuleNotFound) {
		return data, err
	}
	if !strings.HasPrefix(clean, "/node_modules/") {
		return nil, mode.ErrModuleNotFound
	}
	parts := strings.Split(strings.TrimPrefix(clean, "/node_modules/"), "/node_modules/")
	if len(parts) < 2 {
		return nil, mode.ErrModuleNotFound
	}
	vfs := bridge.VirtualView()
	if vfs == nil {
		return nil, mode.ErrModuleNotFound
	}
	cur, ok := vfs.RootInstance(parts[0])
	if !ok {
		return nil, mode.ErrModuleNotFound
	}
	for i := 1; i < len(parts)-1; i++ {
		next, found := vfs.ResolveDependency(cur.InstanceID, parts[i])
		if !found {
			return nil, mode.ErrModuleNotFound
		}
		cur = next
	}
	lastSeg := parts[len(parts)-1]
	var depName, relPath string
	if strings.HasPrefix(lastSeg, "@") {
		segs := strings.SplitN(lastSeg, "/", 3)
		if len(segs) < 3 || segs[2] == "" {
			return nil, mode.ErrModuleNotFound
		}
		depName, relPath = segs[0]+"/"+segs[1], segs[2]
	} else {
		segs := strings.SplitN(lastSeg, "/", 2)
		if len(segs) < 2 || segs[1] == "" {
			return nil, mode.ErrModuleNotFound
		}
		depName, relPath = segs[0], segs[1]
	}
	target, found := vfs.ResolveDependency(cur.InstanceID, depName)
	if !found {
		return nil, mode.ErrModuleNotFound
	}
	return bridge.Load(target.VirtualRoot + "/" + relPath)
}

func mcpLivePackageContextProvider(bridge *npmpkg.Bridge, fallback *mode.PackageContext) func() *mode.PackageContext {
	if bridge == nil {
		if fallback == nil {
			return nil
		}
		return func() *mode.PackageContext { return fallback }
	}
	var (
		mu       sync.Mutex
		lastView npmpkg.VirtualFSView
		lastCtx  = fallback
	)
	if cur := bridge.VirtualView(); cur != nil {
		lastView = cur
		if built := npmPackageContextFromLockfile(bridge.Lockfile()); built != nil {
			lastCtx = built
		}
	}
	return func() *mode.PackageContext {
		cur := bridge.VirtualView()
		mu.Lock()
		defer mu.Unlock()
		if cur == lastView {
			return lastCtx
		}
		lastView = cur
		if built := npmPackageContextFromLockfile(bridge.Lockfile()); built != nil {
			lastCtx = built
		} else {
			lastCtx = fallback
		}
		return lastCtx
	}
}

func mcpPrepareDynamicImportHook(bridge *npmpkg.Bridge) func(ctx context.Context, specifier, referrer string) error {
	if bridge == nil {
		return nil
	}
	return func(ctx context.Context, specifier, referrer string) error {
		if cleanRef := path.Clean(strings.TrimSpace(referrer)); strings.HasPrefix(cleanRef, "/pkg/") {
			pkgName, ok := npmpkg.ParseBarePackageName(specifier)
			if !ok {
				pkgName = specifier
			}
			return bridge.FormatMissingPackageError(pkgName, specifier, referrer)
		}
		_, err := bridge.PrepareForImport(ctx, specifier, referrer)
		return err
	}
}

func npmPackageContextFromLockfile(lock *npmpkg.Lockfile) *mode.PackageContext {
	if lock == nil || len(lock.Packages) == 0 {
		return nil
	}
	ctx := &mode.PackageContext{
		RootDependencies: make(map[string]string, len(lock.Roots)),
		Packages:         make(map[string]*mode.PackageInstance, len(lock.Packages)),
	}
	for rootName, instID := range lock.Roots {
		if pkg, ok := lock.Packages[instID]; ok {
			ctx.RootDependencies[rootName] = pkg.VirtualRoot
		}
	}
	for _, pkg := range lock.Packages {
		deps := make(map[string]string, len(pkg.Dependencies)+len(pkg.OptionalDependencies)+len(pkg.PeerDependencies))
		for depName, childID := range pkg.OptionalDependencies {
			if child, ok := lock.Packages[childID]; ok {
				deps[depName] = child.VirtualRoot
			}
		}
		for depName, childID := range pkg.PeerDependencies {
			if child, ok := lock.Packages[childID]; ok {
				deps[depName] = child.VirtualRoot
			}
		}
		for depName, childID := range pkg.Dependencies {
			if child, ok := lock.Packages[childID]; ok {
				deps[depName] = child.VirtualRoot
			}
		}
		ctx.Packages[pkg.VirtualRoot] = &mode.PackageInstance{
			Root:         pkg.VirtualRoot,
			RegistryID:   pkg.RegistryID,
			Name:         pkg.Name,
			Version:      pkg.Version,
			Integrity:    pkg.Integrity,
			Dependencies: deps,
		}
	}
	return ctx
}
