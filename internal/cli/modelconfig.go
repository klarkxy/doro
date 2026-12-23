package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/preset"
)

const (
	// EnvConfigFile optionally points to a JSON model configuration file.
	EnvConfigFile = "DORO_CONFIG"
)

var (
	// ErrModelConfigMissing indicates that required model configuration could not be located.
	ErrModelConfigMissing = errors.New("model configuration not found")

	// ErrWorkspaceAPIKeyNotAllowed indicates a workspace .doro.json file attempted to set api_key.
	ErrWorkspaceAPIKeyNotAllowed = errors.New("workspace .doro.json must not contain api_key")

	// ErrWorkspaceAllowlistNotAllowed indicates a workspace .doro.json file attempted to set guardrails.allowed_paths.
	ErrWorkspaceAllowlistNotAllowed = errors.New("workspace .doro.json must not configure guardrails.allowed_paths")

	// ErrWorkspaceConfinementNotAllowed indicates a workspace .doro.json file attempted to configure workdirs or confine_workdir.
	ErrWorkspaceConfinementNotAllowed = errors.New("workspace .doro.json must not configure workdirs or confine_workdir")
)

// ModelConfig holds the model connection settings required to start Agent modes.
// APIKey is excluded from JSON serialization and formatted diagnostics to avoid secret leaks.
type ModelConfig struct {
	Provider  string        `json:"provider,omitempty"`
	Protocol  string        `json:"protocol,omitempty"`
	Model     string        `json:"model,omitempty"`
	Models    []string      `json:"models,omitempty"`
	BaseURL   string        `json:"base_url,omitempty"`
	APIKey    string        `json:"-"`
	MaxTokens int           `json:"max_tokens,omitempty"`
	Timeout   time.Duration `json:"timeout,omitempty"`
	Source    string        `json:"source,omitempty"`
}

// AllowedModels returns the deduplicated list of configured switchable models,
// always starting with the active Model when set.
func (c ModelConfig) AllowedModels() []string {
	var out []string
	out = appendUniqueStrings(out, c.Model)
	out = appendUniqueStrings(out, c.Models...)
	return out
}

// String returns a redacted diagnostic representation that never exposes APIKey.
func (c ModelConfig) String() string {
	keyState := "unset"
	if c.APIKey != "" {
		keyState = "[REDACTED]"
	}
	return fmt.Sprintf("ModelConfig{provider:%q, protocol:%q, model:%q, base_url:%q, api_key:%s, source:%q}",
		c.Provider, c.Protocol, c.Model, c.BaseURL, keyState, c.Source)
}

// ToLLMConfig converts ModelConfig into an internal/llm.Config with Secret redaction
// and provider-appropriate default BaseURL when omitted.
func (c ModelConfig) ToLLMConfig() llm.Config {
	protoStr := strings.ToLower(strings.TrimSpace(c.Protocol))
	if protoStr == "" {
		protoStr = strings.ToLower(strings.TrimSpace(c.Provider))
	}
	baseURL := strings.TrimSpace(c.BaseURL)
	if baseURL == "" {
		switch protoStr {
		case string(llm.ProtocolOpenAI):
			baseURL = "https://api.openai.com/v1"
		case string(llm.ProtocolAnthropic):
			baseURL = "https://api.anthropic.com"
		}
	}
	return llm.Config{
		Protocol:  llm.Protocol(protoStr),
		BaseURL:   baseURL,
		Model:     strings.TrimSpace(c.Model),
		APIKey:    llm.NewSecret(c.APIKey),
		Timeout:   c.Timeout,
		MaxTokens: c.MaxTokens,
	}
}

// WorkspaceConfig holds non-secret workspace and guardrail settings resolved from
// user-level and optional workspace-level JSON configuration files.
type WorkspaceConfig struct {
	WorkDirs          []string
	ConfineWorkDir    bool
	ConfineWorkDirSet bool
	Guardrails        preset.PathGuardConfig
}

// WorkspaceConfigOptions configures resolution of non-secret workspace settings.
type WorkspaceConfigOptions struct {
	// ConfigPath optionally points to an explicit config file (used by Agent modes).
	// Non-agent modes leave this empty so they ignore DORO_CONFIG.
	ConfigPath string
	// WorkDir is an explicit CLI/caller workspace directory. When empty, user-level
	// config workdirs[0] (if configured) takes precedence over FallbackWorkDir
	// before locating <PrimaryWorkDir>/.doro.json.
	WorkDir         string
	FallbackWorkDir string
	Getenv          func(string) string
}

// ModelConfigOptions configures aligned model configuration resolution across
// CLI flags, environment variables, and JSON config files.
type ModelConfigOptions struct {
	ConfigPath      string
	WorkDir         string
	FallbackWorkDir string
	Getenv          func(string) string

	// Explicit CLI flag overrides (highest precedence).
	Protocol  string
	BaseURL   string
	Model     string
	MaxTokens int
}

type fileModelConfig struct {
	Provider       string                  `json:"provider"`
	Protocol       string                  `json:"protocol"`
	Model          string                  `json:"model"`
	Models         []string                `json:"models"`
	BaseURL        string                  `json:"base_url"`
	APIKey         *string                 `json:"api_key"`
	MaxTokens      int                     `json:"max_tokens"`
	Timeout        string                  `json:"timeout"`
	WorkDirs       []string                `json:"workdirs"`
	ConfineWorkDir *bool                   `json:"confine_workdir"`
	Guardrails     *preset.PathGuardConfig `json:"guardrails"`
}

type loadedConfigFile struct {
	model     ModelConfig
	workspace WorkspaceConfig
}

// DefaultConfigPath returns the default user-level doro config file path.
func DefaultConfigPath() string {
	dir, err := os.UserConfigDir()
	if err != nil || strings.TrimSpace(dir) == "" {
		return filepath.Join(".config", "doro", "config.json")
	}
	return filepath.Join(dir, "doro", "config.json")
}

func defaultConfigPathForEnv(getenv func(string) string) string {
	if getenv == nil {
		return DefaultConfigPath()
	}
	if xdg := strings.TrimSpace(getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(xdg, "doro", "config.json")
	}
	if appData := strings.TrimSpace(getenv("APPDATA")); appData != "" {
		return filepath.Join(appData, "doro", "config.json")
	}
	if home := strings.TrimSpace(getenv("HOME")); home != "" {
		if runtime.GOOS == "darwin" {
			return filepath.Join(home, "Library", "Application Support", "doro", "config.json")
		}
		return filepath.Join(home, ".config", "doro", "config.json")
	}
	return filepath.Join(".config", "doro", "config.json")
}

func homeDirForEnv(getenv func(string) string, customEnv bool) string {
	if !customEnv {
		home, _ := os.UserHomeDir()
		return strings.TrimSpace(home)
	}
	if h := strings.TrimSpace(getenv("HOME")); h != "" {
		return h
	}
	if h := strings.TrimSpace(getenv("USERPROFILE")); h != "" {
		return h
	}
	return ""
}

func userConfigCandidates(defaultPath string, getenv func(string) string, customEnv bool) []string {
	var candidates []string
	seen := make(map[string]bool)
	addCandidate := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		clean := filepath.Clean(p)
		if !seen[clean] {
			seen[clean] = true
			candidates = append(candidates, clean)
		}
	}

	addCandidate(defaultPath)
	if home := homeDirForEnv(getenv, customEnv); home != "" {
		addCandidate(filepath.Join(home, ".doro", "config.json"))
	}
	return candidates
}

// UserDoroConfigPath returns the canonical user-level `~/.doro/config.json` path
// written by the first-run setup wizard (falling back to an absolute user config
// directory when home is unavailable, or "" if no absolute user config directory
// can be resolved so setup never writes secrets into the current working directory).
func UserDoroConfigPath(getenv func(string) string, customEnv bool) string {
	if home := homeDirForEnv(getenv, customEnv); home != "" {
		p := filepath.Join(home, ".doro", "config.json")
		if filepath.IsAbs(p) {
			return p
		}
	}
	var fallback string
	if customEnv {
		fallback = defaultConfigPathForEnv(getenv)
	} else {
		fallback = DefaultConfigPath()
	}
	if filepath.IsAbs(fallback) {
		return fallback
	}
	return ""
}

// HasExistingUserConfig reports whether any standard user-level doro config file
// already exists on disk.
func HasExistingUserConfig(getenv func(string) string, customEnv bool) bool {
	defaultPath := DefaultConfigPath()
	if customEnv {
		defaultPath = defaultConfigPathForEnv(getenv)
	}
	for _, cand := range userConfigCandidates(defaultPath, getenv, customEnv) {
		if _, err := os.Stat(cand); err == nil {
			return true
		}
	}
	return false
}

// ResolveWorkspaceConfig resolves workdirs, confine_workdir, and guardrail settings
// from user-level and optional workspace-level config files without requiring model
// credentials. When WorkDir is empty and user-level config defines workdirs,
// workdirs[0] is used to locate <workdirs[0]>/.doro.json.
func ResolveWorkspaceConfig(opts WorkspaceConfigOptions) (WorkspaceConfig, error) {
	customEnv := opts.Getenv != nil
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}

	explicitPath := strings.TrimSpace(opts.ConfigPath)
	defaultPath := DefaultConfigPath()
	if customEnv {
		defaultPath = defaultConfigPathForEnv(getenv)
	}

	effectiveWD := strings.TrimSpace(opts.WorkDir)
	fallbackWD := strings.TrimSpace(opts.FallbackWorkDir)
	wsCheckDir := effectiveWD
	if wsCheckDir == "" {
		wsCheckDir = fallbackWD
	}

	homeDir := homeDirForEnv(getenv, customEnv)
	var wsCfg WorkspaceConfig

	// Pass 1: always load user-level config files (<UserConfigDir>/doro/config.json,
	// ~/.doro/config.json) so setting --config / DORO_CONFIG for model credentials
	// never silently drops user-level workdirs, confine_workdir, or guardrails.
	for _, cand := range userConfigCandidates(defaultPath, getenv, customEnv) {
		if _, err := os.Stat(cand); err == nil {
			loaded, loadErr := loadConfigFile(cand, false, false, defaultPath, homeDir)
			if loadErr != nil {
				return WorkspaceConfig{}, loadErr
			}
			mergeWorkspaceConfig(&wsCfg, loaded.workspace)
		}
	}

	if explicitPath != "" {
		loaded, err := loadConfigFile(explicitPath, isWorkspaceConfigPath(explicitPath, wsCheckDir), false, defaultPath, homeDir)
		if err != nil {
			return WorkspaceConfig{}, err
		}
		mergeWorkspaceConfig(&wsCfg, loaded.workspace)
	}

	// Determine effective primary workspace before checking <PrimaryWorkDir>/.doro.json:
	// explicit CLI WorkDir > user/config workdirs[0] > FallbackWorkDir.
	primaryWD := effectiveWD
	if primaryWD == "" && len(wsCfg.WorkDirs) > 0 {
		primaryWD = wsCfg.WorkDirs[0]
	}
	if primaryWD == "" {
		primaryWD = fallbackWD
	}

	// Pass 2: always inspect optional workspace <PrimaryWorkDir>/.doro.json so
	// forbidden keys (api_key, allowed_paths, workdirs, confine_workdir) are never
	// bypassed when --config / DORO_CONFIG is set.
	if primaryWD != "" {
		wsFile := filepath.Join(primaryWD, ".doro.json")
		if _, err := os.Stat(wsFile); err == nil {
			loaded, loadErr := loadConfigFile(wsFile, true, false, defaultPath, homeDir)
			if loadErr != nil {
				return WorkspaceConfig{}, loadErr
			}
			mergeWorkspaceConfig(&wsCfg, loaded.workspace)
		}
	}
	return wsCfg, nil
}

// ResolveModelConfig locates model credentials/settings for Agent modes (doro / doro -p).
// Non-agent modes (doro mcp, doro run, doro repl) MUST NOT call this function.
func ResolveModelConfig(configPath string, getenv func(string) string) (ModelConfig, error) {
	return ResolveModelConfigWithOptions(ModelConfigOptions{
		ConfigPath: configPath,
		Getenv:     getenv,
	})
}

// ResolveModelConfigWithOptions resolves model settings from:
//  1. Explicit --config / DORO_CONFIG file, or default config files in two passes:
//     <UserConfigDir>/doro/config.json -> ~/.doro/config.json -> <EffectiveWorkDir>/.doro.json.
//     Note: workspace <EffectiveWorkDir>/.doro.json must NOT contain api_key, workdirs,
//     confine_workdir, or guardrails.allowed_paths.
//  2. Provider fallback env vars (ANTHROPIC_* / OPENAI_*) and DORO_* env vars.
//  3. Explicit CLI flag overrides (--protocol, --base-url, --model, --max-tokens).
//
// Returned errors never contain API key values and always identify the exact env vars
// and config file path checked.
func ResolveModelConfigWithOptions(opts ModelConfigOptions) (ModelConfig, error) {
	customEnv := opts.Getenv != nil
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}

	explicitPath := strings.TrimSpace(opts.ConfigPath)
	if explicitPath == "" {
		explicitPath = strings.TrimSpace(getenv(EnvConfigFile))
	}

	defaultPath := DefaultConfigPath()
	if customEnv {
		defaultPath = defaultConfigPathForEnv(getenv)
	}

	explicitWD := strings.TrimSpace(opts.WorkDir)
	fallbackWD := strings.TrimSpace(opts.FallbackWorkDir)
	wsCheckDir := explicitWD
	if wsCheckDir == "" {
		wsCheckDir = fallbackWD
	}

	homeDir := homeDirForEnv(getenv, customEnv)
	var cfg ModelConfig

	if explicitPath != "" {
		loaded, err := loadConfigFile(explicitPath, isWorkspaceConfigPath(explicitPath, wsCheckDir), true, defaultPath, homeDir)
		if err != nil {
			return ModelConfig{}, err
		}
		cfg = loaded.model
		// Still validate <PrimaryWorkDir>/.doro.json if present so forbidden
		// api_key in a workspace config is never bypassed by --config / DORO_CONFIG.
		primaryWD := explicitWD
		if primaryWD == "" && len(loaded.workspace.WorkDirs) > 0 {
			primaryWD = loaded.workspace.WorkDirs[0]
		}
		if primaryWD == "" {
			primaryWD = fallbackWD
		}
		if primaryWD != "" {
			wsFile := filepath.Join(primaryWD, ".doro.json")
			if _, statErr := os.Stat(wsFile); statErr == nil {
				if _, loadErr := loadConfigFile(wsFile, true, true, defaultPath, homeDir); loadErr != nil {
					return ModelConfig{}, loadErr
				}
			}
		}
	} else {
		// Pass 1: user-level config files.
		var wsCfg WorkspaceConfig
		for _, cand := range userConfigCandidates(defaultPath, getenv, customEnv) {
			if _, err := os.Stat(cand); err == nil {
				loaded, loadErr := loadConfigFile(cand, false, true, defaultPath, homeDir)
				if loadErr != nil {
					return ModelConfig{}, loadErr
				}
				mergeModelConfig(&cfg, loaded.model)
				mergeWorkspaceConfig(&wsCfg, loaded.workspace)
			}
		}

		// Pass 2: workspace <EffectiveWorkDir>/.doro.json (explicit WorkDir > user workdirs[0] > FallbackWorkDir).
		primaryWD := explicitWD
		if primaryWD == "" && len(wsCfg.WorkDirs) > 0 {
			primaryWD = wsCfg.WorkDirs[0]
		}
		if primaryWD == "" {
			primaryWD = fallbackWD
		}
		if primaryWD != "" {
			wsFile := filepath.Join(primaryWD, ".doro.json")
			if _, err := os.Stat(wsFile); err == nil {
				loaded, loadErr := loadConfigFile(wsFile, true, true, defaultPath, homeDir)
				if loadErr != nil {
					return ModelConfig{}, loadErr
				}
				mergeModelConfig(&cfg, loaded.model)
			}
		}
	}

	// Apply environment overrides / discovery (env takes precedence over config files).
	protoHint := strings.ToLower(strings.TrimSpace(opts.Protocol))
	if err := applyEnvModelConfig(&cfg, getenv, protoHint); err != nil {
		return ModelConfig{}, err
	}

	// Apply explicit CLI flag overrides (highest precedence).
	if v := strings.TrimSpace(opts.Protocol); v != "" {
		cfg.Protocol = strings.ToLower(v)
		cfg.Provider = cfg.Protocol
	}
	if v := strings.TrimSpace(opts.BaseURL); v != "" {
		cfg.BaseURL = v
	}
	if v := strings.TrimSpace(opts.Model); v != "" {
		cfg.Model = v
	}
	if opts.MaxTokens > 0 {
		cfg.MaxTokens = opts.MaxTokens
	}
	if cfg.Protocol == "" && cfg.Provider != "" {
		cfg.Protocol = strings.ToLower(cfg.Provider)
	}
	if cfg.Provider == "" && cfg.Protocol != "" {
		cfg.Provider = cfg.Protocol
	}

	if cfg.APIKey != "" {
		return cfg, nil
	}

	checkedPath := defaultPath
	if explicitPath != "" {
		checkedPath = explicitPath
	}
	return ModelConfig{}, fmt.Errorf(
		"%w: set DORO_API_KEY (or ANTHROPIC_API_KEY / ANTHROPIC_AUTH_TOKEN / OPENAI_API_KEY) with DORO_MODEL / DORO_BASE_URL, or configure api_key in %s / ~/.doro/config.json (or pass --config <path> / %s)",
		ErrModelConfigMissing, checkedPath, EnvConfigFile,
	)
}

// isWorkspaceConfigPath reports whether path actually refers to <workDir>/.doro.json
// (or a .doro.json located inside workDir) rather than a user-level file outside
// the workspace that happens to share the filename (such as ~/.doro.json).
func isWorkspaceConfigPath(path, workDir string) bool {
	trimmed := strings.TrimSpace(path)
	if !strings.EqualFold(filepath.Base(trimmed), ".doro.json") {
		return false
	}
	wd := strings.TrimSpace(workDir)
	if wd == "" {
		if cur, err := os.Getwd(); err == nil {
			wd = cur
		}
	}
	if wd == "" {
		return false
	}
	normPath := canonicalizePathForCompare(trimmed)
	normWD := canonicalizePathForCompare(wd)
	if normPath == "" || normWD == "" {
		return false
	}
	rel, err := filepath.Rel(normWD, normPath)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func canonicalizePathForCompare(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	if eval, err := filepath.EvalSymlinks(abs); err == nil {
		abs = eval
	}
	if runtime.GOOS == "windows" {
		return strings.ToLower(filepath.Clean(abs))
	}
	return filepath.Clean(abs)
}

func mergeModelConfig(dst *ModelConfig, src ModelConfig) {
	if src.Provider != "" {
		dst.Provider = src.Provider
	}
	if src.Protocol != "" {
		dst.Protocol = src.Protocol
	}
	if src.Model != "" {
		dst.Model = src.Model
	}
	if src.BaseURL != "" {
		dst.BaseURL = src.BaseURL
	}
	if src.APIKey != "" {
		dst.APIKey = src.APIKey
	}
	if len(src.Models) > 0 {
		dst.Models = appendUniqueStrings(dst.Models, src.Models...)
	}
	if src.MaxTokens > 0 {
		dst.MaxTokens = src.MaxTokens
	}
	if src.Timeout > 0 {
		dst.Timeout = src.Timeout
	}
	if src.Source != "" {
		dst.Source = src.Source
	}
}

func mergeWorkspaceConfig(dst *WorkspaceConfig, src WorkspaceConfig) {
	if len(src.WorkDirs) > 0 {
		dst.WorkDirs = slices.Clone(src.WorkDirs)
	}
	if src.ConfineWorkDirSet {
		dst.ConfineWorkDir = src.ConfineWorkDir
		dst.ConfineWorkDirSet = true
	}
	dst.Guardrails.ProtectedPaths = appendUniqueStrings(dst.Guardrails.ProtectedPaths, src.Guardrails.ProtectedPaths...)
	dst.Guardrails.ProtectedWritePaths = appendUniqueStrings(dst.Guardrails.ProtectedWritePaths, src.Guardrails.ProtectedWritePaths...)
	dst.Guardrails.AllowedPaths = appendUniqueStrings(dst.Guardrails.AllowedPaths, src.Guardrails.AllowedPaths...)
}

func appendUniqueStrings(dst []string, items ...string) []string {
	for _, raw := range items {
		s := strings.TrimSpace(raw)
		if s == "" || slices.Contains(dst, s) {
			continue
		}
		dst = append(dst, s)
	}
	return dst
}

func loadConfigFile(path string, isWorkspace, validateModelFields bool, userDefaultPath, homeDir string) (loadedConfigFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return loadedConfigFile{}, fmt.Errorf("read model config %q: %w", path, err)
	}
	var raw fileModelConfig
	if err := json.Unmarshal(data, &raw); err != nil {
		return loadedConfigFile{}, fmt.Errorf("parse model config %q: invalid JSON syntax", path)
	}

	if isWorkspace {
		if raw.APIKey != nil {
			return loadedConfigFile{}, fmt.Errorf(
				"%w (%q): move api_key to user-level config (~/.doro/config.json or %s) or set DORO_API_KEY / ANTHROPIC_API_KEY / OPENAI_API_KEY",
				ErrWorkspaceAPIKeyNotAllowed, path, userDefaultPath,
			)
		}
		if raw.Guardrails != nil && len(raw.Guardrails.AllowedPaths) > 0 {
			return loadedConfigFile{}, fmt.Errorf(
				"%w (%q): configure guardrails.allowed_paths in user-level config (~/.doro/config.json or %s) instead",
				ErrWorkspaceAllowlistNotAllowed, path, userDefaultPath,
			)
		}
		if len(raw.WorkDirs) > 0 || raw.ConfineWorkDir != nil {
			return loadedConfigFile{}, fmt.Errorf(
				"%w (%q): configure workdirs and confine_workdir in user-level config (~/.doro/config.json or %s) or via --workdir / --confine-workdir flags instead",
				ErrWorkspaceConfinementNotAllowed, path, userDefaultPath,
			)
		}
	}

	var timeout time.Duration
	if validateModelFields {
		if t := strings.TrimSpace(raw.Timeout); t != "" {
			d, err := parseModelTimeout(t)
			if err != nil {
				return loadedConfigFile{}, fmt.Errorf("parse model config %q: invalid timeout %q", path, t)
			}
			timeout = d
		}
	}
	proto := strings.ToLower(strings.TrimSpace(raw.Protocol))
	prov := strings.ToLower(strings.TrimSpace(raw.Provider))
	if proto == "" {
		proto = prov
	}
	if prov == "" {
		prov = proto
	}
	apiKey := ""
	if raw.APIKey != nil {
		apiKey = strings.TrimSpace(*raw.APIKey)
	}

	cfgDir := filepath.Dir(path)
	var workDirs []string
	for _, wd := range raw.WorkDirs {
		trimmed := strings.TrimSpace(wd)
		if trimmed == "" {
			continue
		}
		if homeDir != "" {
			if trimmed == "~" {
				trimmed = homeDir
			} else if strings.HasPrefix(trimmed, "~/") || strings.HasPrefix(trimmed, `~\`) {
				trimmed = filepath.Join(homeDir, filepath.FromSlash(strings.ReplaceAll(trimmed[2:], `\`, `/`)))
			}
		}
		if !filepath.IsAbs(trimmed) {
			trimmed = filepath.Clean(filepath.Join(cfgDir, trimmed))
		}
		workDirs = appendUniqueStrings(workDirs, trimmed)
	}

	var wsCfg WorkspaceConfig
	wsCfg.WorkDirs = workDirs
	if raw.ConfineWorkDir != nil {
		wsCfg.ConfineWorkDir = *raw.ConfineWorkDir
		wsCfg.ConfineWorkDirSet = true
	}
	if raw.Guardrails != nil {
		wsCfg.Guardrails = preset.PathGuardConfig{
			ProtectedPaths:      appendUniqueStrings(nil, raw.Guardrails.ProtectedPaths...),
			ProtectedWritePaths: appendUniqueStrings(nil, raw.Guardrails.ProtectedWritePaths...),
			AllowedPaths:        appendUniqueStrings(nil, raw.Guardrails.AllowedPaths...),
		}
	}

	return loadedConfigFile{
		model: ModelConfig{
			Provider:  prov,
			Protocol:  proto,
			Model:     strings.TrimSpace(raw.Model),
			Models:    appendUniqueStrings(nil, raw.Models...),
			BaseURL:   strings.TrimSpace(raw.BaseURL),
			APIKey:    apiKey,
			MaxTokens: raw.MaxTokens,
			Timeout:   timeout,
			Source:    "file:" + path,
		},
		workspace: wsCfg,
	}, nil
}

func applyEnvModelConfig(cfg *ModelConfig, getenv func(string) string, cliProtoHint string) error {
	if v := strings.TrimSpace(getenv("DORO_PROTOCOL")); v != "" {
		cfg.Protocol = strings.ToLower(v)
		cfg.Provider = cfg.Protocol
	} else if v := strings.TrimSpace(getenv("DORO_PROVIDER")); v != "" {
		cfg.Provider = strings.ToLower(v)
		cfg.Protocol = cfg.Provider
	}
	if v := strings.TrimSpace(getenv("DORO_MODEL")); v != "" {
		cfg.Model = v
	}
	if v := strings.TrimSpace(getenv("DORO_BASE_URL")); v != "" {
		cfg.BaseURL = v
	}
	if v := strings.TrimSpace(getenv("DORO_MAX_TOKENS")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return fmt.Errorf("invalid DORO_MAX_TOKENS %q", v)
		}
		cfg.MaxTokens = n
	}
	if v := strings.TrimSpace(getenv("DORO_TIMEOUT")); v != "" {
		d, err := parseModelTimeout(v)
		if err != nil || d < 0 {
			return fmt.Errorf("invalid DORO_TIMEOUT %q", v)
		}
		cfg.Timeout = d
	}

	hint := cliProtoHint
	if hint == "" {
		hint = cfg.Protocol
	}
	if hint == "" {
		hint = cfg.Provider
	}

	type envKey struct {
		envName  string
		provider string
	}
	providerCandidates := []envKey{
		{envName: "ANTHROPIC_API_KEY", provider: "anthropic"},
		{envName: "ANTHROPIC_AUTH_TOKEN", provider: "anthropic"},
		{envName: "OPENAI_API_KEY", provider: "openai"},
		{envName: "GEMINI_API_KEY", provider: "gemini"},
	}
	if hint == "openai" {
		providerCandidates = []envKey{
			{envName: "OPENAI_API_KEY", provider: "openai"},
			{envName: "ANTHROPIC_API_KEY", provider: "anthropic"},
			{envName: "ANTHROPIC_AUTH_TOKEN", provider: "anthropic"},
			{envName: "GEMINI_API_KEY", provider: "gemini"},
		}
	}

	// DORO_API_KEY takes precedence over file api_key; provider keys fill when unset.
	if v := strings.TrimSpace(getenv("DORO_API_KEY")); v != "" {
		cfg.APIKey = v
		cfg.Source = "env:DORO_API_KEY"
	} else if cfg.APIKey == "" {
		for _, c := range providerCandidates {
			if v := strings.TrimSpace(getenv(c.envName)); v != "" {
				cfg.APIKey = v
				cfg.Source = "env:" + c.envName
				if cfg.Provider == "" && c.provider != "" {
					cfg.Provider = c.provider
				}
				if cfg.Protocol == "" && c.provider != "" {
					cfg.Protocol = c.provider
				}
				break
			}
		}
	}

	if cfg.Provider == "anthropic" || cfg.Protocol == "anthropic" {
		if cfg.Model == "" {
			if v := strings.TrimSpace(getenv("ANTHROPIC_MODEL")); v != "" {
				cfg.Model = v
			}
		}
		if cfg.BaseURL == "" {
			if v := strings.TrimSpace(getenv("ANTHROPIC_BASE_URL")); v != "" {
				cfg.BaseURL = v
			}
		}
	}
	if cfg.Provider == "openai" || cfg.Protocol == "openai" {
		if cfg.Model == "" {
			if v := strings.TrimSpace(getenv("OPENAI_MODEL")); v != "" {
				cfg.Model = v
			}
		}
		if cfg.BaseURL == "" {
			if v := strings.TrimSpace(getenv("OPENAI_BASE_URL")); v != "" {
				cfg.BaseURL = v
			}
		}
	}
	return nil
}

func parseModelTimeout(raw string) (time.Duration, error) {
	if secs, err := strconv.Atoi(raw); err == nil {
		return time.Duration(secs) * time.Second, nil
	}
	return time.ParseDuration(raw)
}
