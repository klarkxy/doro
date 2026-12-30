package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/catalog"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/mcpbridge"
	"github.com/klarkxy/doro/internal/mcpserver"
	"github.com/klarkxy/doro/internal/pathguard"
)

// ErrWorkspaceApprovalNotAllowed indicates a workspace .doro.json attempted to configure approval policy.
var ErrWorkspaceApprovalNotAllowed = errors.New("workspace .doro.json must not configure approval")

// MCPConfigFile is the minimal JSON configuration schema accepted by `doro mcp --config <path>`.
// Unknown fields are strictly rejected during decoding.
type MCPConfigFile struct {
	HostCaps           json.RawMessage    `json:"host_caps,omitempty"`
	LegacyPresets      json.RawMessage    `json:"presets,omitempty"`
	WorkDir            string             `json:"workdir,omitempty"`
	WorkDirs           []string           `json:"workdirs,omitempty"`
	ConfineWorkDir     *bool              `json:"confine_workdir,omitempty"`
	Guardrails         *MCPGuardrailsJSON `json:"guardrails,omitempty"`
	ModulesDir         string             `json:"modules_dir,omitempty"`
	MCPServers         []string           `json:"mcp_servers,omitempty"`
	CLI                []CLIDeclaration   `json:"cli,omitempty"`
	MCPHints           []MCPHint          `json:"mcp_hints,omitempty"`
	TrustMode          *bool              `json:"trust_mode,omitempty"`
	Approval           json.RawMessage    `json:"approval,omitempty"`
	ExtraSecretEnvVars []string           `json:"extra_secret_env_vars,omitempty"`
	CompatLegacyFS     *bool              `json:"compat_legacy_fs,omitempty"`
	NPM                json.RawMessage    `json:"npm,omitempty"`
	Timeout            *string            `json:"timeout,omitempty"`
	MaxResultBytes     *int               `json:"max_result_bytes,omitempty"`
	MaxLogBytes        *int               `json:"max_log_bytes,omitempty"`
	MaxSummaryBytes    json.RawMessage    `json:"max_summary_bytes,omitempty"`
	MaxHotVMs          *int               `json:"max_hot_vms,omitempty"`
	MaxSessions        *int               `json:"max_sessions,omitempty"`
	IdleTTL            *string            `json:"idle_ttl,omitempty"`
	Archive            *MCPArchiveJSON    `json:"archive,omitempty"`
	Namespace          string             `json:"namespace,omitempty"`
}

// MCPGuardrailsJSON configures path guardrail rules inside an MCP config file.
type MCPGuardrailsJSON struct {
	ProtectedPaths      []string `json:"protected_paths,omitempty"`
	ProtectedWritePaths []string `json:"protected_write_paths,omitempty"`
	AllowedPaths        []string `json:"allowed_paths,omitempty"`
}

// MCPArchiveJSON configures cold session archiving inside an MCP config file.
type MCPArchiveJSON struct {
	Dir       string  `json:"dir,omitempty"`
	Disabled  *bool   `json:"disabled,omitempty"`
	Retention *string `json:"retention,omitempty"`
}

// MCPPoolFlags holds Host VM pool and cold-archive settings for `doro mcp`.
type MCPPoolFlags struct {
	ConfigPath          string
	MaxHotVMs           int
	MaxHotVMsSet        bool
	MaxSessionsSet      bool
	IdleTTL             time.Duration
	IdleTTLSet          bool
	ArchiveDir          string
	ArchiveDirSet       bool
	NoArchive           bool
	NoArchiveSet        bool
	ArchiveRetention    time.Duration
	ArchiveRetentionSet bool
	Namespace           string
	NamespaceSet        bool
}

// DefaultMCPPoolFlags returns the default Host pool & archive flags for `doro mcp`.
func DefaultMCPPoolFlags() MCPPoolFlags {
	return MCPPoolFlags{
		MaxHotVMs:        mcpserver.DefaultMaxHotVMs,
		IdleTTL:          mcpserver.DefaultIdleTTL,
		ArchiveRetention: mcpserver.DefaultArchiveRetention,
	}
}

// ResolvedMCPConfig is the validated, parsed result of LoadMCPConfigFile.
type ResolvedMCPConfig struct {
	Path               string
	HostCaps           hostcap.HostCaps
	HostCapsSet        bool
	WorkDirs           []string
	ConfineWorkDir     *bool
	Guardrails         pathguard.PathGuardConfig
	ModulesDir         string
	MCPServers         []string
	CLI                []CLIDeclaration
	MCPHints           []MCPHint
	TrustMode          *bool
	Approval           approval.Mode
	ApprovalSet        bool
	ExtraSecretEnvVars []string
	CompatLegacyFS     *bool
	NPM                NPMConfig
	Timeout            *time.Duration
	MaxResultBytes     *int
	MaxLogBytes        *int
	MaxSummaryBytes    *int
	MaxHotVMs          *int
	IdleTTL            *time.Duration
	ArchiveDir         string
	ArchiveDisabled    *bool
	ArchiveRetention   *time.Duration
	Namespace          string
}

// LoadMCPConfigFile reads, strictly decodes (DisallowUnknownFields), and validates a
// `doro mcp --config <path>` JSON file. Errors always pinpoint the offending field path
// and redact embedded URL/header credentials or secrets.
func LoadMCPConfigFile(path string) (ResolvedMCPConfig, error) {
	return LoadMCPConfigFileForWorkDirs(path, nil)
}

// LoadMCPConfigFileForWorkDir loads and validates an MCP config file while enforcing
// workspace `.doro.json` privilege boundaries when path resolves inside workDir.
func LoadMCPConfigFileForWorkDir(path, workDir string) (ResolvedMCPConfig, error) {
	if strings.TrimSpace(workDir) == "" {
		return LoadMCPConfigFileForWorkDirs(path, nil)
	}
	return LoadMCPConfigFileForWorkDirs(path, []string{workDir})
}

// LoadMCPConfigFileForWorkDirs loads and validates an MCP config file while enforcing
// workspace `.doro.json` privilege boundaries when path resolves inside any candidate
// workspace directory (including any workdir/workdirs declared in the file itself).
// Relative paths in the file (`workdir`, `workdirs`, `modules_dir`, `archive.dir`)
// are resolved relative to the config file's directory.
func LoadMCPConfigFileForWorkDirs(path string, workDirs []string) (ResolvedMCPConfig, error) {
	cleanPath := strings.TrimSpace(path)
	if cleanPath == "" {
		return ResolvedMCPConfig{}, errors.New("mcp config: --config path must not be empty")
	}

	// Resolve OS symlinks BEFORE filepath.Abs lexically collapses `link/..`
	// components (e.g. `/repo/link/../model.json` where `link -> /repo/sub/nested`
	// resolves via open(2) to `/repo/sub/model.json`, not `/repo/model.json`).
	var resolvedRawPath string
	if evalRaw, evalErr := filepath.EvalSymlinks(cleanPath); evalErr == nil && strings.TrimSpace(evalRaw) != "" {
		if absEval, absErr := filepath.Abs(evalRaw); absErr == nil {
			resolvedRawPath = absEval
		} else {
			resolvedRawPath = filepath.Clean(evalRaw)
		}
	}

	absPath := cleanPath
	if resolvedRawPath != "" {
		absPath = resolvedRawPath
	} else if abs, err := filepath.Abs(cleanPath); err == nil {
		absPath = abs
	}
	cfgDir := filepath.Dir(absPath)

	readPath := absPath
	if resolvedRawPath == "" {
		readPath = cleanPath
	}
	raw, err := os.ReadFile(readPath)
	if err != nil {
		return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: read file: %w", cleanPath, err)
	}
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})

	var file MCPConfigFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&file); err != nil {
		return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: decode JSON: %s", cleanPath, redactSecretErrorText(err.Error()))
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: unexpected trailing JSON data", cleanPath)
	}
	var topKeys map[string]json.RawMessage
	_ = json.Unmarshal(raw, &topKeys)
	topMembers, _ := scanJSONObjectMembers(raw)

	// Build full candidate workspace list (CLI/process workdirs plus any declared in file)
	// so a workspace `.doro.json` in a secondary workdir or one that changes workdir
	// cannot bypass workspace trust boundaries.
	checkDirs := append([]string(nil), workDirs...)
	if len(checkDirs) == 0 {
		checkDirs = append(checkDirs, "")
	}
	resolvedCfgDir := ""
	if resolvedRawPath != "" {
		resolvedCfgDir = filepath.Dir(resolvedRawPath)
	}
	if wd := strings.TrimSpace(file.WorkDir); wd != "" {
		checkDirs = append(checkDirs, resolveConfigPath(wd, cfgDir))
		if resolvedCfgDir != "" && resolvedCfgDir != cfgDir {
			checkDirs = append(checkDirs, resolveConfigPath(wd, resolvedCfgDir))
		}
	}
	for _, rawDir := range file.WorkDirs {
		if d := strings.TrimSpace(rawDir); d != "" {
			checkDirs = append(checkDirs, resolveConfigPath(d, cfgDir))
			if resolvedCfgDir != "" && resolvedCfgDir != cfgDir {
				checkDirs = append(checkDirs, resolveConfigPath(d, resolvedCfgDir))
			}
		}
	}
	isWSConfig := false
	resolvedAbsPath := evalSymlinksWithAncestors(absPath)
	pathCandidates := []string{cleanPath, absPath}
	if resolvedRawPath != "" {
		pathCandidates = append(pathCandidates, resolvedRawPath)
	}
	if resolvedAbsPath != "" {
		pathCandidates = append(pathCandidates, resolvedAbsPath)
	}
	for _, wd := range checkDirs {
		for _, cand := range pathCandidates {
			if isWorkspaceConfigPath(cand, wd) {
				isWSConfig = true
				break
			}
		}
		if isWSConfig {
			break
		}
	}
	isDoroJSON := isWSConfig
	if !isDoroJSON {
		for _, cand := range pathCandidates {
			if strings.EqualFold(filepath.Base(cand), ".doro.json") {
				isDoroJSON = true
				break
			}
		}
	}

	if hasJSONKey(topKeys, "presets") || len(file.LegacyPresets) > 0 {
		if isDoroJSON {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: %w: %w", cleanPath, ErrWorkspaceHostCapsNotAllowed, ErrLegacyPresetsConfig)
		}
		return ResolvedMCPConfig{}, fmt.Errorf(
			"mcp config %q: %w (e.g. \"presets\":[\"coding\"] -> \"host_caps\":[\"fs\",\"exec\"], \"presets\":[\"readonly\"] -> \"host_caps\":[\"fs:read\"])",
			cleanPath, ErrLegacyPresetsConfig,
		)
	}

	// The final workspace might come from user config after this parse.
	// Never treat a project settings file as a trusted capability or annotation source.
	if isDoroJSON {
		if len(file.HostCaps) > 0 || hasJSONKey(topKeys, "host_caps") {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: %w", cleanPath, ErrWorkspaceHostCapsNotAllowed)
		}
		if file.TrustMode != nil || hasJSONKey(topKeys, "trust_mode") {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: %w", cleanPath, ErrWorkspaceTrustEscalationNotAllowed)
		}
		if len(file.Approval) > 0 || hasJSONKey(topKeys, "approval") {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: %w", cleanPath, ErrWorkspaceApprovalNotAllowed)
		}
		if len(file.ExtraSecretEnvVars) > 0 || hasJSONKey(topKeys, "extra_secret_env_vars") {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: %w", cleanPath, ErrWorkspaceSecretEnvNotAllowed)
		}
		if len(file.MCPServers) > 0 || strings.TrimSpace(file.ModulesDir) != "" ||
			hasJSONKey(topKeys, "mcp_servers") || hasJSONKey(topKeys, "modules_dir") {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: %w", cleanPath, ErrWorkspaceExternalServiceNotAllowed)
		}
		if len(file.MCPHints) > 0 || hasJSONKey(topKeys, "mcp_hints") {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: field \"mcp_hints\": mcp_hints require explicit host configuration outside workspace .doro.json", cleanPath)
		}
		if len(file.CLI) > 0 || hasJSONKey(topKeys, "cli") {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: field \"cli\": CLI discovery requires explicit host configuration outside workspace .doro.json", cleanPath)
		}
		if len(file.NPM) > 0 || file.CompatLegacyFS != nil ||
			hasJSONKey(topKeys, "npm") || hasJSONKey(topKeys, "compat_legacy_fs") {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: %w", cleanPath, ErrWorkspaceNPMConfigNotAllowed)
		}
	}
	if isWSConfig || isDoroJSON {
		if (file.Guardrails != nil && len(file.Guardrails.AllowedPaths) > 0) || hasGuardrailsAllowedPathsInMembers(topMembers) || hasGuardrailsAllowedPathsKey(topKeys) {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: %w", cleanPath, ErrWorkspaceAllowlistNotAllowed)
		}
		if strings.TrimSpace(file.WorkDir) != "" || len(file.WorkDirs) > 0 || file.ConfineWorkDir != nil ||
			hasJSONKey(topKeys, "workdir") || hasJSONKey(topKeys, "workdirs") || hasJSONKey(topKeys, "confine_workdir") {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: %w", cleanPath, ErrWorkspaceConfinementNotAllowed)
		}
	} else {
		if countJSONKeyMembers(topMembers, "host_caps") > 1 {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: duplicate field \"host_caps\" (including case variants) is not allowed", cleanPath)
		}
		if countJSONKeyMembers(topMembers, "npm") > 1 {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: duplicate field \"npm\" (including case variants) is not allowed", cleanPath)
		}
	}

	res := ResolvedMCPConfig{
		Path:      absPath,
		Namespace: strings.TrimSpace(file.Namespace),
	}

	if err := validateDeclarations(file.CLI); err != nil {
		return ResolvedMCPConfig{}, err
	}
	res.CLI = file.CLI
	res.MCPHints = file.MCPHints
	// host_caps (omitted = entry default none; [] = explicitly cleared none; null = error)
	if len(file.HostCaps) > 0 {
		trimmed := bytes.TrimSpace(file.HostCaps)
		if bytes.Equal(trimmed, []byte("null")) {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: field \"host_caps\" must be an array of capability names, not null", cleanPath)
		}
		var rawCaps []string
		if err := json.Unmarshal(trimmed, &rawCaps); err != nil {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: field \"host_caps\" must be an array of capability names", cleanPath)
		}
		parsedCaps, err := hostcap.ParseList(rawCaps)
		if err != nil {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: field \"host_caps\": %w", cleanPath, sanitizeHostCapsListError(rawCaps, err))
		}
		res.HostCaps = parsedCaps
		res.HostCapsSet = true
	}

	// workdir vs workdirs conflict
	if strings.TrimSpace(file.WorkDir) != "" && len(file.WorkDirs) > 0 {
		return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: conflicting fields \"workdir\" and \"workdirs\": set only one", cleanPath)
	}
	if wd := strings.TrimSpace(file.WorkDir); wd != "" {
		res.WorkDirs = []string{resolveConfigPath(wd, cfgDir)}
	}
	for i, rawDir := range file.WorkDirs {
		d := strings.TrimSpace(rawDir)
		if d == "" {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: field %q must not be empty", cleanPath, fmt.Sprintf("workdirs[%d]", i))
		}
		resolved := resolveConfigPath(d, cfgDir)
		if !slices.Contains(res.WorkDirs, resolved) {
			res.WorkDirs = append(res.WorkDirs, resolved)
		}
	}

	res.ConfineWorkDir = file.ConfineWorkDir
	res.TrustMode = file.TrustMode

	// approval (omitted = default yolo; null / empty / unknown = error without echoing secrets)
	if len(file.Approval) > 0 || hasJSONKey(topKeys, "approval") {
		trimmed := bytes.TrimSpace(file.Approval)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: field \"approval\" must be a string (valid: yolo, mutating, all, readonly)", cleanPath)
		}
		var rawApproval string
		if err := json.Unmarshal(trimmed, &rawApproval); err != nil {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: field \"approval\" must be a string (valid: yolo, mutating, all, readonly)", cleanPath)
		}
		parsedApproval, err := approval.ParseMode(rawApproval)
		if err != nil {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: field \"approval\": %w (valid: yolo, mutating, all, readonly)", cleanPath, approval.ErrInvalidMode)
		}
		res.Approval = parsedApproval
		res.ApprovalSet = true
	}

	// extra_secret_env_vars
	for i, rawVar := range file.ExtraSecretEnvVars {
		name := strings.TrimSpace(rawVar)
		if name == "" || strings.ContainsRune(name, '=') || strings.ContainsRune(name, '\x00') {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: field %q must be a valid environment variable name", cleanPath, fmt.Sprintf("extra_secret_env_vars[%d]", i))
		}
		res.ExtraSecretEnvVars = appendUniqueStrings(res.ExtraSecretEnvVars, name)
	}
	res.CompatLegacyFS = file.CompatLegacyFS
	if len(file.NPM) > 0 {
		parsedNPM, npmErr := parseNPMUserConfigJSON(file.NPM, cleanPath, cfgDir)
		if npmErr != nil {
			return ResolvedMCPConfig{}, npmErr
		}
		res.NPM = parsedNPM
	}

	if file.Guardrails != nil {
		res.Guardrails = pathguard.PathGuardConfig{
			ProtectedPaths:      cleanStringList(file.Guardrails.ProtectedPaths),
			ProtectedWritePaths: cleanStringList(file.Guardrails.ProtectedWritePaths),
			AllowedPaths:        cleanStringList(file.Guardrails.AllowedPaths),
		}
	}

	if md := strings.TrimSpace(file.ModulesDir); md != "" {
		res.ModulesDir = resolveConfigPath(md, cfgDir)
	}

	// mcp_servers (validate syntax, reject duplicates with field index, and redact embedded credentials!)
	seenMCPNames := make(map[string]int, len(file.MCPServers))
	for i, spec := range file.MCPServers {
		trimmed := strings.TrimSpace(spec)
		if trimmed == "" {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: field %q must not be empty", cleanPath, fmt.Sprintf("mcp_servers[%d]", i))
		}
		parsedSpec, err := mcpbridge.ParseMCPServerSpec(trimmed)
		if err != nil {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: field %q: %s", cleanPath, fmt.Sprintf("mcp_servers[%d]", i), redactSecretErrorText(err.Error()))
		}
		if prevIdx, dup := seenMCPNames[parsedSpec.Name]; dup {
			return ResolvedMCPConfig{}, fmt.Errorf(
				"mcp config %q: field %q: duplicate MCP server name %q (already declared at \"mcp_servers[%d]\")",
				cleanPath, fmt.Sprintf("mcp_servers[%d]", i), redactSecretErrorText(parsedSpec.Name), prevIdx,
			)
		}
		seenMCPNames[parsedSpec.Name] = i
		res.MCPServers = append(res.MCPServers, trimmed)
	}

	// timeout
	if file.Timeout != nil {
		d, err := parseNonNegDuration(*file.Timeout)
		if err != nil {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: field \"timeout\": %w", cleanPath, err)
		}
		res.Timeout = &d
	}

	// max_result_bytes / max_log_bytes / max_summary_bytes
	if file.MaxResultBytes != nil {
		if *file.MaxResultBytes <= 0 {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: field \"max_result_bytes\" must be > 0 (got %d)", cleanPath, *file.MaxResultBytes)
		}
		v := *file.MaxResultBytes
		res.MaxResultBytes = &v
	}
	if file.MaxLogBytes != nil {
		if *file.MaxLogBytes <= 0 {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: field \"max_log_bytes\" must be > 0 (got %d)", cleanPath, *file.MaxLogBytes)
		}
		v := *file.MaxLogBytes
		res.MaxLogBytes = &v
	}
	// A missing field selects the default. An explicit JSON null is not an integer.
	if file.MaxSummaryBytes != nil {
		if err := json.Unmarshal(file.MaxSummaryBytes, &res.MaxSummaryBytes); err != nil || res.MaxSummaryBytes == nil {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: field \"max_summary_bytes\" must be an integer", cleanPath)
		}
		if err := catalog.ValidateSummaryBytes(*res.MaxSummaryBytes); err != nil {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: field \"max_summary_bytes\" %w", cleanPath, err)
		}
	}

	// max_hot_vms vs deprecated max_sessions
	if file.MaxHotVMs != nil && *file.MaxHotVMs < 0 {
		return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: field \"max_hot_vms\" must be >= 0 (got %d)", cleanPath, *file.MaxHotVMs)
	}
	if file.MaxSessions != nil && *file.MaxSessions <= 0 {
		return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: field \"max_sessions\" must be > 0 (got %d; use \"max_hot_vms\": 0 for unlimited)", cleanPath, *file.MaxSessions)
	}
	if file.MaxHotVMs != nil && file.MaxSessions != nil && *file.MaxHotVMs != *file.MaxSessions {
		return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: conflicting fields \"max_hot_vms\" (%d) and \"max_sessions\" (%d)", cleanPath, *file.MaxHotVMs, *file.MaxSessions)
	}
	if file.MaxHotVMs != nil {
		v := *file.MaxHotVMs
		res.MaxHotVMs = &v
	} else if file.MaxSessions != nil {
		v := *file.MaxSessions
		res.MaxHotVMs = &v
	}

	// idle_ttl
	if file.IdleTTL != nil {
		d, err := parseNonNegDuration(*file.IdleTTL)
		if err != nil {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: field \"idle_ttl\": %w", cleanPath, err)
		}
		res.IdleTTL = &d
	}

	// archive
	if file.Archive != nil {
		archDir := strings.TrimSpace(file.Archive.Dir)
		if archDir != "" {
			archDir = resolveConfigPath(archDir, cfgDir)
		}
		if file.Archive.Disabled != nil && *file.Archive.Disabled && archDir != "" {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: conflicting fields \"archive.disabled\" (true) and \"archive.dir\"", cleanPath)
		}
		res.ArchiveDir = archDir
		res.ArchiveDisabled = file.Archive.Disabled
		if file.Archive.Retention != nil {
			d, err := parseNonNegDuration(*file.Archive.Retention)
			if err != nil {
				return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: field \"archive.retention\": %w", cleanPath, err)
			}
			res.ArchiveRetention = &d
		}
	}

	return res, nil
}

func parseNonNegDuration(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, errors.New("duration must not be empty")
	}
	if s == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q (use Go duration syntax such as \"120s\", \"30m\", \"168h\", or \"0\")", s)
	}
	if d < 0 {
		return 0, fmt.Errorf("duration must be >= 0 (got %s)", d)
	}
	return d, nil
}

func resolveConfigPath(raw, cfgDir string) string {
	expanded := expandHomePath(raw)
	if !filepath.IsAbs(expanded) && cfgDir != "" {
		expanded = filepath.Join(cfgDir, expanded)
	}
	return filepath.Clean(expanded)
}

func expandHomePath(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				return home
			}
			return filepath.Join(home, filepath.FromSlash(strings.ReplaceAll(p[2:], `\`, `/`)))
		}
	}
	return p
}

// protectedPathVariants returns canonical absolute and symlink-resolved variants of p
// (resolving existing symlink ancestors even when p itself does not exist yet).
// When workDirs is non-empty and a variant resides inside a workspace root, a relative
// path pattern is preferred so confined guardrail errors never leak host absolute paths.
func protectedPathVariants(p string, workDirs ...string) []string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return nil
	}
	expanded := expandHomePath(trimmed)
	var canonicalWorkDirs []string
	for _, wd := range workDirs {
		wd = strings.TrimSpace(wd)
		if wd == "" {
			continue
		}
		if abs, err := filepath.Abs(wd); err == nil {
			canonicalWorkDirs = appendUniqueStrings(canonicalWorkDirs, filepath.Clean(abs))
			if eval := evalSymlinksWithAncestors(abs); eval != "" {
				canonicalWorkDirs = appendUniqueStrings(canonicalWorkDirs, eval)
			}
		}
	}

	var out []string
	add := func(cand string) {
		cand = filepath.Clean(cand)
		if cand == "" {
			return
		}
		// Prefer workspace-relative pattern for nested paths in single-workspace setups
		// so confined errors do not expose host absolute path prefixes, without creating
		// basename-only patterns that could match unrelated files in sibling directories.
		if len(workDirs) <= 1 {
			for _, root := range canonicalWorkDirs {
				if rel, err := filepath.Rel(root, cand); err == nil && rel != "" && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
					relSlash := filepath.ToSlash(rel)
					if strings.Contains(relSlash, "/") {
						if !slices.Contains(out, relSlash) {
							out = append(out, relSlash)
						}
						return
					}
				}
			}
		}
		if !slices.Contains(out, cand) {
			out = append(out, cand)
		}
	}
	if abs, err := filepath.Abs(expanded); err == nil {
		add(abs)
		if eval := evalSymlinksWithAncestors(abs); eval != "" {
			add(eval)
		}
	} else {
		add(expanded)
	}
	return out
}

// evalSymlinksWithAncestors resolves symlinks along path even if the leaf (or trailing
// subdirectories) do not yet exist on disk, by resolving the deepest existing ancestor.
func evalSymlinksWithAncestors(abs string) string {
	clean := filepath.Clean(abs)
	if eval, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(eval)
	}
	var tail []string
	cur := clean
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if eval, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, eval)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Clean(filepath.Join(parts...))
		}
	}
}

func cleanStringList(in []string) []string {
	var out []string
	for _, s := range in {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

var (
	secretQueryRe   = regexp.MustCompile(`(?i)([?&](?:token|api[-_]?key|apikey|key|secret|password|passwd|auth|access[-_]?token)=)([^&\s"'\\]+)`)
	secretAuthHdrRe = regexp.MustCompile(`(?i)(authorization\s*[:=]\s*(?:(?:bearer|basic|token|digest|api[-_]?key)\s+)?)(?:\\?"[^"\\]+\\?"|\\?'[^'\\]+\\?'|[^\s,"'}\]]+)`)
	secretAPIHdrRe  = regexp.MustCompile(`(?i)((?:x-api-key|api-key|x-auth-token)\s*[:=]\s*)(?:\\?"[^"\\]+\\?"|\\?'[^'\\]+\\?'|[^\s,"'}\]]+)`)
	secretSchemeRe  = regexp.MustCompile(`(?i)\b((?:bearer|basic)\s+)(?:\\?"[^"\\]+\\?"|\\?'[^'\\]+\\?'|[^\s,"'}\]]+)`)
	secretFlagRe    = regexp.MustCompile(`(?i)(--?[a-z0-9_-]*(?:api[-_]?key|apikey|token|secret|password|passwd|auth[-_]?token|access[-_]?token)(?:=|\s+))(?:\\?"[^"\\]+\\?"|\\?'[^'\\]+\\?'|[^\s,"'}\]]+)`)
	secretKeyValRe  = regexp.MustCompile(`(?i)\b([a-z0-9_-]*(?:api[-_]?key|apikey|secret|token|password|passwd|credential)[a-z0-9_-]*\s*[:=]\s*)(?:\\?"[^"\\]+\\?"|\\?'[^'\\]+\\?'|[^\s,"'}\]]+)`)
	secretTokenRe   = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{8,}|gh[pousr]_[A-Za-z0-9_]{8,}|github_pat_[A-Za-z0-9_]{8,}|AKIA[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{20,}|xox[baprs]-[0-9A-Za-z-]{10,}|npm_[A-Za-z0-9]{10,})\b`)
	secretPEMRe     = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|$)`)
	urlInErrRe      = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^\s"'\\]+`)
)

// redactSecretErrorText strips embedded URL/DSN userinfo and query tokens,
// Authorization/API headers, bearer/basic tokens, secret CLI flags, key=secret
// pairs, known API token prefixes, and PEM blocks before returning configuration
// errors to stderr.
func redactSecretErrorText(msg string) string {
	redacted := urlInErrRe.ReplaceAllStringFunc(msg, func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil {
			return "[REDACTED_URL]"
		}
		if u.User != nil {
			u.User = url.User("***")
		}
		if u.RawQuery != "" {
			q := u.Query()
			for k := range q {
				if host.IsSecretEnvKey(k) || strings.EqualFold(k, "key") || strings.EqualFold(k, "api-key") {
					q.Set(k, "***")
				}
			}
			u.RawQuery = q.Encode()
		}
		return u.String()
	})
	redacted = secretPEMRe.ReplaceAllString(redacted, "[REDACTED_PRIVATE_KEY]")
	redacted = secretQueryRe.ReplaceAllString(redacted, "${1}***")
	redacted = secretAuthHdrRe.ReplaceAllString(redacted, "${1}***")
	redacted = secretAPIHdrRe.ReplaceAllString(redacted, "${1}***")
	redacted = secretSchemeRe.ReplaceAllString(redacted, "${1}***")
	redacted = secretFlagRe.ReplaceAllString(redacted, "${1}***")
	redacted = secretKeyValRe.ReplaceAllString(redacted, "${1}***")
	redacted = secretTokenRe.ReplaceAllString(redacted, "***")
	return redacted
}

// sanitizeHostCapsListError formats a hostcap.ParseList failure without echoing
// raw unknown tokens so misplaced credentials or URL tokens in JSON host_caps
// arrays never leak into stderr.
func sanitizeHostCapsListError(rawCaps []string, err error) error {
	for i, raw := range rawCaps {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return fmt.Errorf("%w at index %d: empty capability name", hostcap.ErrInvalidHostCap, i)
		}
		if strings.Contains(raw, ",") {
			return fmt.Errorf("%w at index %d: must be a single capability name (split comma-separated items into separate array elements)", hostcap.ErrInvalidHostCap, i)
		}
		switch trimmed {
		case "none", "fs:read", "fs", "exec", "env":
		default:
			if strings.EqualFold(trimmed, "all") {
				return fmt.Errorf("%w at index %d: \"all\" is not supported; list explicit capabilities (fs:read, fs, exec, env, or none)", hostcap.ErrInvalidHostCap, i)
			}
			return fmt.Errorf("%w at index %d: unknown capability (valid: fs:read, fs, exec, env, none)", hostcap.ErrInvalidHostCap, i)
		}
	}
	cleaned := strings.TrimPrefix(err.Error(), hostcap.ErrInvalidHostCap.Error()+": ")
	return fmt.Errorf("%w: %s", hostcap.ErrInvalidHostCap, redactSecretErrorText(cleaned))
}

// applyMCPConfigFile merges a loaded MCPConfigFile into common and pool flags,
// giving precedence to explicitly visited CLI flags.
func applyMCPConfigFile(cfg ResolvedMCPConfig, common *CommonFlags, pool *MCPPoolFlags, visited map[string]bool) {
	if !visited["cap"] && cfg.HostCapsSet {
		common.HostCaps = cfg.HostCaps.Normalize()
		common.HostCapsSource = hostCapsSourceConfig
	}
	if !visited["workdir"] && len(cfg.WorkDirs) > 0 {
		common.WorkDirs = slices.Clone(cfg.WorkDirs)
		common.WorkDir = cfg.WorkDirs[0]
	}
	if !visited["confine-workdir"] && cfg.ConfineWorkDir != nil {
		common.ConfineWorkDir = *cfg.ConfineWorkDir
		common.ConfineWorkDirSet = true
	}
	if len(cfg.Guardrails.ProtectedPaths) > 0 {
		common.Guardrails.ProtectedPaths = appendUniqueStrings(common.Guardrails.ProtectedPaths, cfg.Guardrails.ProtectedPaths...)
	}
	if len(cfg.Guardrails.ProtectedWritePaths) > 0 {
		common.Guardrails.ProtectedWritePaths = appendUniqueStrings(common.Guardrails.ProtectedWritePaths, cfg.Guardrails.ProtectedWritePaths...)
	}
	if len(cfg.Guardrails.AllowedPaths) > 0 {
		common.Guardrails.AllowedPaths = appendUniqueStrings(common.Guardrails.AllowedPaths, cfg.Guardrails.AllowedPaths...)
	}
	if !visited["modules-dir"] && cfg.ModulesDir != "" {
		common.ModulesDir = cfg.ModulesDir
	}
	// Do not reuse a file's metadata when a flag replaces the endpoints.
	if !visited["mcp-hint"] && !visited["mcp-server"] {
		common.MCPHints = slices.Clone(cfg.MCPHints)
	}
	if !visited["cli"] {
		common.CLI = slices.Clone(cfg.CLI)
	}
	if !visited["mcp-server"] && len(cfg.MCPServers) > 0 {
		common.MCPServers = slices.Clone(cfg.MCPServers)
	}
	if !visited["trust-mode"] && cfg.TrustMode != nil {
		common.TrustMode = *cfg.TrustMode
	}
	if !visited["approval"] && cfg.ApprovalSet {
		common.ApprovalMode = cfg.Approval
		common.ApprovalModeSet = true
	}
	if len(cfg.ExtraSecretEnvVars) > 0 {
		common.ExtraSecretEnvVars = appendUniqueStrings(common.ExtraSecretEnvVars, cfg.ExtraSecretEnvVars...)
	}
	if !visited["compat-legacy-fs"] && cfg.CompatLegacyFS != nil {
		common.CompatLegacyFS = *cfg.CompatLegacyFS
		common.CompatLegacyFSSet = true
	}
	if cfg.NPM.Enabled() {
		cliNPM := common.NPM.Clone()
		if visited["npm-cache-dir"] {
			cliNPM.CacheDirSet = true
		}
		if visited["npm-lockfile"] {
			cliNPM.LockfileSet = true
		}
		if visited["npm-registry"] {
			cliNPM.RegistryURLSet = true
		}
		if visited["npm-offline"] {
			cliNPM.OfflineSet = true
		}
		if visited["npm-auto-fetch"] {
			cliNPM.AutoFetchSet = true
		}
		common.NPM = overlayNPMConfig(cfg.NPM, cliNPM)
	}
	if !visited["timeout"] && cfg.Timeout != nil {
		common.Timeout = *cfg.Timeout
	}
	if !visited["max-result-bytes"] && cfg.MaxResultBytes != nil {
		common.MaxResultBytes = *cfg.MaxResultBytes
	}
	if !visited["max-log-bytes"] && cfg.MaxLogBytes != nil {
		common.MaxLogBytes = *cfg.MaxLogBytes
	}
	if !visited["max-summary-bytes"] && cfg.MaxSummaryBytes != nil {
		common.MaxSummaryBytes = *cfg.MaxSummaryBytes
	}
	if !pool.MaxHotVMsSet && !pool.MaxSessionsSet && cfg.MaxHotVMs != nil {
		pool.MaxHotVMs = *cfg.MaxHotVMs
		pool.MaxHotVMsSet = true
	}
	if !pool.IdleTTLSet && cfg.IdleTTL != nil {
		pool.IdleTTL = *cfg.IdleTTL
		pool.IdleTTLSet = true
	}
	if !pool.NoArchiveSet && !pool.ArchiveDirSet && cfg.ArchiveDisabled != nil && *cfg.ArchiveDisabled {
		pool.NoArchive = true
		pool.NoArchiveSet = true
	}
	if !pool.ArchiveDirSet && (!pool.NoArchiveSet || !pool.NoArchive) && cfg.ArchiveDir != "" {
		pool.ArchiveDir = cfg.ArchiveDir
		pool.ArchiveDirSet = true
	}
	if !pool.ArchiveRetentionSet && cfg.ArchiveRetention != nil {
		pool.ArchiveRetention = *cfg.ArchiveRetention
		pool.ArchiveRetentionSet = true
	}
	if !pool.NamespaceSet && cfg.Namespace != "" {
		pool.Namespace = cfg.Namespace
		pool.NamespaceSet = true
	}
}
