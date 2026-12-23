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

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/mcpserver"
	"github.com/klarkxy/doro/internal/preset"
)

// MCPConfigFile is the minimal JSON configuration schema accepted by `doro mcp --config <path>`.
// Unknown fields are strictly rejected during decoding.
type MCPConfigFile struct {
	Presets        []string           `json:"presets,omitempty"`
	WorkDir        string             `json:"workdir,omitempty"`
	WorkDirs       []string           `json:"workdirs,omitempty"`
	ConfineWorkDir *bool              `json:"confine_workdir,omitempty"`
	Guardrails     *MCPGuardrailsJSON `json:"guardrails,omitempty"`
	ModulesDir     string             `json:"modules_dir,omitempty"`
	MCPServers     []string           `json:"mcp_servers,omitempty"`
	TrustMode      *bool              `json:"trust_mode,omitempty"`
	Timeout        *string            `json:"timeout,omitempty"`
	MaxResultBytes *int               `json:"max_result_bytes,omitempty"`
	MaxLogBytes    *int               `json:"max_log_bytes,omitempty"`
	MaxHotVMs      *int               `json:"max_hot_vms,omitempty"`
	MaxSessions    *int               `json:"max_sessions,omitempty"`
	IdleTTL        *string            `json:"idle_ttl,omitempty"`
	Archive        *MCPArchiveJSON    `json:"archive,omitempty"`
	Namespace      string             `json:"namespace,omitempty"`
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
	Path                string
	Presets             []string
	WorkDirs            []string
	ConfineWorkDir      *bool
	Guardrails          preset.PathGuardConfig
	ModulesDir          string
	MCPServers          []string
	TrustMode           *bool
	Timeout             *time.Duration
	MaxResultBytes      *int
	MaxLogBytes         *int
	MaxHotVMs           *int
	IdleTTL             *time.Duration
	ArchiveDir          string
	ArchiveDisabled     *bool
	ArchiveRetention    *time.Duration
	Namespace           string
}

// LoadMCPConfigFile reads, strictly decodes (DisallowUnknownFields), and validates a
// `doro mcp --config <path>` JSON file. Errors always pinpoint the offending field path
// and redact embedded URL/header credentials or secrets.
func LoadMCPConfigFile(path string) (ResolvedMCPConfig, error) {
	cleanPath := strings.TrimSpace(path)
	if cleanPath == "" {
		return ResolvedMCPConfig{}, errors.New("mcp config: --config path must not be empty")
	}

	raw, err := os.ReadFile(cleanPath)
	if err != nil {
		return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: read file: %w", cleanPath, err)
	}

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

	res := ResolvedMCPConfig{
		Path:      cleanPath,
		Namespace: strings.TrimSpace(file.Namespace),
	}

	// presets
	seenPresets := make(map[string]bool, len(file.Presets))
	for i, p := range file.Presets {
		name := strings.TrimSpace(p)
		if name == "" {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: field %q must not be empty", cleanPath, fmt.Sprintf("presets[%d]", i))
		}
		if !seenPresets[name] {
			seenPresets[name] = true
			res.Presets = append(res.Presets, name)
		}
	}

	// workdir vs workdirs conflict
	if strings.TrimSpace(file.WorkDir) != "" && len(file.WorkDirs) > 0 {
		return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: conflicting fields \"workdir\" and \"workdirs\": set only one", cleanPath)
	}
	if wd := strings.TrimSpace(file.WorkDir); wd != "" {
		res.WorkDirs = []string{expandHomePath(wd)}
	}
	for i, rawDir := range file.WorkDirs {
		d := strings.TrimSpace(rawDir)
		if d == "" {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: field %q must not be empty", cleanPath, fmt.Sprintf("workdirs[%d]", i))
		}
		expanded := expandHomePath(d)
		if !slices.Contains(res.WorkDirs, expanded) {
			res.WorkDirs = append(res.WorkDirs, expanded)
		}
	}

	res.ConfineWorkDir = file.ConfineWorkDir
	res.TrustMode = file.TrustMode

	if file.Guardrails != nil {
		res.Guardrails = preset.PathGuardConfig{
			ProtectedPaths:      cleanStringList(file.Guardrails.ProtectedPaths),
			ProtectedWritePaths: cleanStringList(file.Guardrails.ProtectedWritePaths),
			AllowedPaths:        cleanStringList(file.Guardrails.AllowedPaths),
		}
	}

	if md := strings.TrimSpace(file.ModulesDir); md != "" {
		res.ModulesDir = expandHomePath(md)
	}

	// mcp_servers (redact any embedded credentials in validation errors!)
	for i, spec := range file.MCPServers {
		trimmed := strings.TrimSpace(spec)
		if trimmed == "" {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: field %q must not be empty", cleanPath, fmt.Sprintf("mcp_servers[%d]", i))
		}
		if _, err := preset.ParseMCPServerSpec(trimmed); err != nil {
			return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: field %q: %s", cleanPath, fmt.Sprintf("mcp_servers[%d]", i), redactSecretErrorText(err.Error()))
		}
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

	// max_result_bytes / max_log_bytes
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

	// max_hot_vms vs deprecated max_sessions
	if file.MaxHotVMs != nil && *file.MaxHotVMs < 0 {
		return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: field \"max_hot_vms\" must be >= 0 (got %d)", cleanPath, *file.MaxHotVMs)
	}
	if file.MaxSessions != nil && *file.MaxSessions < 0 {
		return ResolvedMCPConfig{}, fmt.Errorf("mcp config %q: field \"max_sessions\" must be >= 0 (got %d)", cleanPath, *file.MaxSessions)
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
			archDir = expandHomePath(archDir)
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

func expandHomePath(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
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
	secretQueryRe  = regexp.MustCompile(`(?i)([?&](?:token|api_key|apikey|key|secret|password|auth|access_token)=)([^&\s"']+)`)
	secretBearerRe = regexp.MustCompile(`(?i)(bearer\s+)([^\s"']+)`)
	secretKeyValRe = regexp.MustCompile(`(?i)\b([a-z0-9_]*(?:api_key|secret|token|password|passwd|credential)[a-z0-9_]*\s*[:=]\s*)([^\s,"'}\]]+)`)
	urlInErrRe     = regexp.MustCompile(`https?://[^\s"']+`)
)

// redactSecretErrorText strips embedded URL userinfo/query tokens, bearer tokens,
// and key=secret pairs before returning configuration errors to stderr.
func redactSecretErrorText(msg string) string {
	redacted := urlInErrRe.ReplaceAllStringFunc(msg, func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil {
			return "[REDACTED_URL]"
		}
		if u.User != nil {
			u.User = url.UserPassword(u.User.Username(), "***")
		}
		if u.RawQuery != "" {
			q := u.Query()
			for k := range q {
				if host.IsSecretEnvKey(k) || strings.EqualFold(k, "key") {
					q.Set(k, "***")
				}
			}
			u.RawQuery = q.Encode()
		}
		return u.String()
	})
	redacted = secretQueryRe.ReplaceAllString(redacted, "${1}***")
	redacted = secretBearerRe.ReplaceAllString(redacted, "${1}***")
	redacted = secretKeyValRe.ReplaceAllString(redacted, "${1}***")
	return redacted
}

// applyMCPConfigFile merges a loaded MCPConfigFile into common and pool flags,
// giving precedence to explicitly visited CLI flags.
func applyMCPConfigFile(cfg ResolvedMCPConfig, common *CommonFlags, pool *MCPPoolFlags, visited map[string]bool) {
	if !visited["preset"] && len(cfg.Presets) > 0 {
		common.Presets = slices.Clone(cfg.Presets)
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
	if !visited["mcp-server"] && len(cfg.MCPServers) > 0 {
		common.MCPServers = slices.Clone(cfg.MCPServers)
	}
	if !visited["trust-mode"] && cfg.TrustMode != nil {
		common.TrustMode = *cfg.TrustMode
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
	if !pool.MaxHotVMsSet && !pool.MaxSessionsSet && cfg.MaxHotVMs != nil {
		pool.MaxHotVMs = *cfg.MaxHotVMs
		pool.MaxHotVMsSet = true
	}
	if !pool.IdleTTLSet && cfg.IdleTTL != nil {
		pool.IdleTTL = *cfg.IdleTTL
		pool.IdleTTLSet = true
	}
	if !pool.NoArchiveSet && !pool.ArchiveDirSet {
		if cfg.ArchiveDisabled != nil && *cfg.ArchiveDisabled {
			pool.NoArchive = true
			pool.NoArchiveSet = true
		} else if cfg.ArchiveDir != "" {
			pool.ArchiveDir = cfg.ArchiveDir
			pool.ArchiveDirSet = true
		}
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
