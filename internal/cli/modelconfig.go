package cli

import (
	"bytes"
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

	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/pathguard"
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

	// ErrWorkspaceBaseURLNotAllowed indicates a workspace .doro.json file attempted to set base_url.
	ErrWorkspaceBaseURLNotAllowed = errors.New("workspace .doro.json must not configure base_url")

	// ErrWorkspaceAllowlistNotAllowed indicates a workspace .doro.json file attempted to set guardrails.allowed_paths.
	ErrWorkspaceAllowlistNotAllowed = errors.New("workspace .doro.json must not configure guardrails.allowed_paths")

	// ErrWorkspaceConfinementNotAllowed indicates a workspace .doro.json file attempted to configure workdirs or confine_workdir.
	ErrWorkspaceConfinementNotAllowed = errors.New("workspace .doro.json must not configure workdirs or confine_workdir")

	// ErrWorkspaceHostCapsNotAllowed indicates a workspace .doro.json file attempted to configure host_caps or legacy presets.
	ErrWorkspaceHostCapsNotAllowed = errors.New("workspace .doro.json must not configure host_caps")

	// ErrWorkspaceTrustEscalationNotAllowed indicates a workspace .doro.json file attempted to configure trust_mode.
	ErrWorkspaceTrustEscalationNotAllowed = errors.New("workspace .doro.json must not configure trust_mode")

	// ErrWorkspaceExternalServiceNotAllowed indicates a workspace .doro.json file attempted to configure external services or module directories.
	ErrWorkspaceExternalServiceNotAllowed = errors.New("workspace .doro.json must not configure external services or module directories")

	// ErrWorkspaceSecretEnvNotAllowed indicates a workspace .doro.json file attempted to configure extra_secret_env_vars.
	ErrWorkspaceSecretEnvNotAllowed = errors.New("workspace .doro.json must not configure extra_secret_env_vars")

	// ErrLegacyPresetsConfig indicates a config file still contains the removed "presets" field.
	ErrLegacyPresetsConfig = errors.New(`field "presets" was removed; configure "host_caps" instead`)
)

// ModelOption defines optional per-model overrides indexed by model name in
// config.json's `model_options` map.
type ModelOption struct {
	Effort        llm.ReasoningEffort `json:"effort,omitempty"`
	MaxTokens     int                 `json:"max_tokens,omitempty"`
	ContextWindow int                 `json:"context_window,omitempty"`
	Capabilities  *llm.Capabilities   `json:"capabilities,omitempty"`
	Compat        *llm.CompatConfig   `json:"compat,omitempty"`
}

// Clone returns a deep copy of ModelOption.
func (o ModelOption) Clone() ModelOption {
	cp := ModelOption{
		Effort:        o.Effort,
		MaxTokens:     o.MaxTokens,
		ContextWindow: o.ContextWindow,
	}
	if o.Capabilities != nil {
		c := *o.Capabilities
		cp.Capabilities = &c
	}
	if o.Compat != nil {
		c := o.Compat.Clone()
		cp.Compat = &c
	}
	return cp
}

// Validate checks per-model override bounds and enum values.
func (o ModelOption) Validate(modelName string) error {
	if err := o.Effort.Validate(); err != nil {
		return fmt.Errorf("model_options[%q]: %w", modelName, err)
	}
	if o.MaxTokens < 0 {
		return fmt.Errorf("model_options[%q]: max_tokens must be >= 0 (got %d)", modelName, o.MaxTokens)
	}
	if o.ContextWindow < 0 {
		return fmt.Errorf("model_options[%q]: context_window must be >= 0 (got %d)", modelName, o.ContextWindow)
	}
	if o.Capabilities != nil {
		if err := o.Capabilities.Validate(); err != nil {
			return fmt.Errorf("model_options[%q]: %w", modelName, err)
		}
	}
	if o.Compat != nil {
		if err := o.Compat.Validate(); err != nil {
			return fmt.Errorf("model_options[%q]: %w", modelName, err)
		}
	}
	return nil
}

// ResolvedModelSettings holds the effective merged settings for a concrete model
// after applying precedence: adapter defaults -> global user config ->
// model_options[model] -> CLI flags.
type ResolvedModelSettings struct {
	Protocol     llm.Protocol
	Model        string
	MaxTokens    int
	Effort       llm.ReasoningEffort
	Capabilities llm.Capabilities
	Compat       llm.CompatConfig
}

// ModelConfig holds the model connection settings required to start Agent modes.
// APIKey is excluded from JSON serialization and formatted diagnostics to avoid secret leaks.
type ModelConfig struct {
	Provider      string                 `json:"provider,omitempty"`
	Protocol      string                 `json:"protocol,omitempty"`
	Model         string                 `json:"model,omitempty"`
	Models        []string               `json:"models,omitempty"`
	BaseURL       string                 `json:"base_url,omitempty"`
	APIKey        string                 `json:"-"`
	MaxTokens     int                    `json:"max_tokens,omitempty"`
	ContextWindow int                    `json:"context_window,omitempty"`
	Effort        llm.ReasoningEffort    `json:"effort,omitempty"`
	Capabilities  llm.Capabilities       `json:"capabilities,omitempty"`
	Compat        llm.CompatConfig       `json:"compat,omitempty"`
	ModelOptions  map[string]ModelOption `json:"model_options,omitempty"`
	Timeout       time.Duration          `json:"timeout,omitempty"`
	Source        string                 `json:"source,omitempty"`

	// ExplicitProvider records a provider value explicitly configured by the
	// user (config "provider" or DORO_PROVIDER), distinguished from Provider
	// populated merely as a copy of Protocol. Used only for offline models.dev
	// snapshot scoping and never alters wire protocol or routing.
	ExplicitProvider string `json:"-"`

	// Explicit environment overrides (beat config files & model_options; lose to CLI flags).
	EnvEffort           llm.ReasoningEffort `json:"-"`
	EnvContextWindow    int                 `json:"-"`
	EnvContextWindowSet bool                `json:"-"`
	EnvMaxTokens        int                 `json:"-"`
	EnvMaxTokensSet     bool                `json:"-"`

	// Explicit CLI flag overrides preserved across dynamic model switches (highest precedence).
	CLIEffort        llm.ReasoningEffort `json:"-"`
	CLIContextWindow int                 `json:"-"`
	CLIMaxTokens     int                 `json:"-"`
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

// ResolveForModel resolves effective Capabilities, ContextWindow, Effort,
// MaxTokens, and Compat for model with strict precedence:
// adapter default -> global user config -> model_options[model] -> env -> CLI override.
func (c ModelConfig) ResolveForModel(model string) (ResolvedModelSettings, error) {
	return c.ResolveForModelWithClient(model, nil, false)
}

// ResolveForModelWithClient resolves effective settings for model while honoring
// an active client's fixed wire protocol (ProtocolProvider) and, for externally
// injected clients, its declared CapabilitiesProvider baseline.
func (c ModelConfig) ResolveForModelWithClient(model string, client llm.Client, clientInjected bool) (ResolvedModelSettings, error) {
	target := strings.TrimSpace(model)
	if target == "" {
		target = strings.TrimSpace(c.Model)
	}

	if err := c.validateGlobalLayers(); err != nil {
		return ResolvedModelSettings{}, err
	}

	proto := c.resolvedWireProtocol(target)
	if client != nil {
		if pp, ok := client.(llm.ProtocolProvider); ok {
			if p := llm.NormalizeProtocol(pp.Protocol()); llm.IsConcreteProtocol(p) {
				proto = p
			}
		}
	}

	var providerCaps llm.Capabilities
	if clientInjected && client != nil {
		if cp, ok := client.(llm.CapabilitiesProvider); ok {
			providerCaps = cp.Capabilities(target)
		}
	}

	globalCaps := foldContextWindow(c.Capabilities, c.ContextWindow)
	var perModelCaps llm.Capabilities
	compat := (llm.CompatConfig{}).Merge(c.Compat)
	effort := llm.NormalizeEffort(string(c.Effort))
	maxTokens := c.MaxTokens

	if opt, ok := c.lookupModelOption(target); ok {
		if err := opt.Validate(target); err != nil {
			return ResolvedModelSettings{}, err
		}
		if opt.Capabilities != nil {
			perModelCaps = foldContextWindow(*opt.Capabilities, opt.ContextWindow)
		} else if opt.ContextWindow > 0 {
			perModelCaps.ContextWindow = opt.ContextWindow
		}
		if opt.Compat != nil {
			compat = compat.Merge(*opt.Compat)
		}
		if v := llm.NormalizeEffort(string(opt.Effort)); v != "" {
			effort = v
		}
		if opt.MaxTokens > 0 {
			maxTokens = opt.MaxTokens
		}
	}

	var envCaps llm.Capabilities
	if c.EnvContextWindow > 0 {
		envCaps.ContextWindow = c.EnvContextWindow
	}
	if v := llm.NormalizeEffort(string(c.EnvEffort)); v != "" {
		effort = v
	}
	if c.EnvMaxTokensSet || c.EnvMaxTokens > 0 {
		maxTokens = c.EnvMaxTokens
	}

	var cliCaps llm.Capabilities
	if c.CLIContextWindow > 0 {
		cliCaps.ContextWindow = c.CLIContextWindow
	}
	if v := llm.NormalizeEffort(string(c.CLIEffort)); v != "" {
		effort = v
	}
	if c.CLIMaxTokens > 0 {
		maxTokens = c.CLIMaxTokens
	}

	// Strict precedence:
	// unknown-model defaults < models.dev snapshot < valid provider info <
	// global user config < model_options[model] < env < CLI override.
	// Note: snapshot reasoning never derives Effort, and snapshot limit.output
	// populates Capabilities.MaxOutputTokens only (never request MaxTokens).
	effectiveCaps := llm.ResolveCapabilities(
		c.modelLookup(proto, target),
		providerCaps,
		globalCaps,
		perModelCaps,
		envCaps,
		cliCaps,
	)
	if c.EnvContextWindowSet && c.EnvContextWindow == 0 && c.CLIContextWindow == 0 {
		effectiveCaps.ContextWindow = 0
	}
	if err := effectiveCaps.Validate(); err != nil {
		return ResolvedModelSettings{}, err
	}
	if err := compat.Validate(); err != nil {
		return ResolvedModelSettings{}, err
	}
	if err := llm.ValidateEffort(effort, effectiveCaps); err != nil {
		return ResolvedModelSettings{}, err
	}

	return ResolvedModelSettings{
		Protocol:     proto,
		Model:        target,
		MaxTokens:    maxTokens,
		Effort:       effort,
		Capabilities: effectiveCaps,
		Compat:       compat,
	}, nil
}

func (c ModelConfig) validateGlobalLayers() error {
	if c.MaxTokens < 0 {
		return fmt.Errorf("max_tokens must be >= 0 (got %d)", c.MaxTokens)
	}
	if c.ContextWindow < 0 {
		return fmt.Errorf("context_window must be >= 0 (got %d)", c.ContextWindow)
	}
	if c.EnvMaxTokens < 0 {
		return fmt.Errorf("env max_tokens must be >= 0 (got %d)", c.EnvMaxTokens)
	}
	if c.EnvContextWindow < 0 {
		return fmt.Errorf("env context_window must be >= 0 (got %d)", c.EnvContextWindow)
	}
	if c.CLIMaxTokens < 0 {
		return fmt.Errorf("cli max_tokens must be >= 0 (got %d)", c.CLIMaxTokens)
	}
	if c.CLIContextWindow < 0 {
		return fmt.Errorf("cli context_window must be >= 0 (got %d)", c.CLIContextWindow)
	}
	if err := c.Capabilities.Validate(); err != nil {
		return err
	}
	if err := c.Compat.Validate(); err != nil {
		return err
	}
	if err := c.Effort.Validate(); err != nil {
		return err
	}
	if err := c.EnvEffort.Validate(); err != nil {
		return err
	}
	if err := c.CLIEffort.Validate(); err != nil {
		return err
	}
	return nil
}

// foldContextWindow folds a layer's top-level context_window into its
// Capabilities.ContextWindow using one uniform rule across all layers.
func foldContextWindow(caps llm.Capabilities, topLevelWindow int) llm.Capabilities {
	out := caps.Normalize()
	if topLevelWindow > 0 && out.ContextWindow == 0 {
		out.ContextWindow = topLevelWindow
	}
	return out
}

// perModelOverlayCapabilities returns the capability override layer for model
// using model's inferred wire protocol.
func (c ModelConfig) perModelOverlayCapabilities(model string) llm.Capabilities {
	return c.perModelOverlayCapabilitiesForProtocol(c.resolvedWireProtocol(strings.TrimSpace(model)), model)
}

// perModelOverlayCapabilitiesForProtocol returns the capability override layer
// for model aligned with the active client's fixed wire protocol
// (provider-scoped snapshot fallback -> global -> model_options[model] -> env -> CLI)
// suitable for llm.WithCapabilitiesResolver on top of a client constructed with
// ToBaseLLMConfig.
func (c ModelConfig) perModelOverlayCapabilitiesForProtocol(fixedProto llm.Protocol, model string) llm.Capabilities {
	target := strings.TrimSpace(model)
	proto := llm.NormalizeProtocol(fixedProto)
	if !llm.IsConcreteProtocol(proto) {
		proto = c.resolvedWireProtocol(target)
	}
	var perModelCaps llm.Capabilities
	if opt, ok := c.lookupModelOption(target); ok {
		if opt.Capabilities != nil {
			perModelCaps = foldContextWindow(*opt.Capabilities, opt.ContextWindow)
		} else if opt.ContextWindow > 0 {
			perModelCaps.ContextWindow = opt.ContextWindow
		}
	}
	var envCaps, cliCaps llm.Capabilities
	if c.EnvContextWindow > 0 {
		envCaps.ContextWindow = c.EnvContextWindow
	}
	if c.CLIContextWindow > 0 {
		cliCaps.ContextWindow = c.CLIContextWindow
	}
	// When provider/BaseURL disambiguates a snapshot entry that bare
	// DefaultCapabilities(proto, model) cannot see, place it strictly below all
	// user layers so explicit user config always wins.
	if c.catalogProviderHint() != "" || strings.TrimSpace(c.BaseURL) != "" {
		if entry, _, ok := llm.DefaultModelCatalog().Lookup(c.modelLookup(proto, target)); ok {
			out := llm.MergeCapabilities(entry.Capabilities(), foldContextWindow(c.Capabilities, c.ContextWindow), perModelCaps, envCaps, cliCaps)
			if c.EnvContextWindowSet && c.EnvContextWindow == 0 && c.CLIContextWindow == 0 {
				out.ContextWindow = 0
			}
			return out
		}
	}
	return llm.MergeCapabilities(perModelCaps, envCaps, cliCaps)
}

func (c ModelConfig) catalogProviderHint() string {
	if p := strings.ToLower(strings.TrimSpace(c.ExplicitProvider)); p != "" {
		return p
	}
	prov := strings.ToLower(strings.TrimSpace(c.Provider))
	proto := strings.ToLower(strings.TrimSpace(c.Protocol))
	if prov != "" && prov != proto {
		return prov
	}
	return ""
}

func (c ModelConfig) modelLookup(proto llm.Protocol, model string) llm.ModelLookup {
	return llm.ModelLookup{
		Protocol: proto,
		Provider: c.catalogProviderHint(),
		BaseURL:  strings.TrimSpace(c.BaseURL),
		Model:    strings.TrimSpace(model),
	}
}

func isWireProtocolLabel(raw string) bool {
	switch llm.Protocol(strings.ToLower(strings.TrimSpace(raw))) {
	case llm.ProtocolAuto, llm.ProtocolAnthropic, llm.ProtocolOpenAI, llm.ProtocolOpenAIResponses:
		return true
	default:
		return false
	}
}

// clearStaleExplicitProviderOnBaseURLChange clears a lower layer's
// ExplicitProvider (and stale Provider / non-protocol Protocol placeholder)
// when a higher layer overrides BaseURL to a different official provider host.
func clearStaleExplicitProviderOnBaseURLChange(cfg *ModelConfig, nextBaseURL string) {
	urlProv := llm.CatalogProviderFromBaseURL(nextBaseURL)
	if urlProv == "" {
		return
	}
	cur := cfg.catalogProviderHint()
	if cur == "" {
		return
	}
	if llm.CanonicalCatalogProvider(cur) != urlProv {
		cfg.ExplicitProvider = ""
		if isWireProtocolLabel(cfg.Protocol) {
			cfg.Provider = cfg.Protocol
		} else {
			cfg.Provider = ""
			cfg.Protocol = ""
		}
	}
}

func (c ModelConfig) lookupModelOption(model string) (ModelOption, bool) {
	if len(c.ModelOptions) == 0 || model == "" {
		return ModelOption{}, false
	}
	if opt, ok := c.ModelOptions[model]; ok {
		return opt, true
	}
	return ModelOption{}, false
}

func (c ModelConfig) resolvedWireProtocol(model string) llm.Protocol {
	protoStr := strings.ToLower(strings.TrimSpace(c.Protocol))
	if protoStr == "" {
		protoStr = strings.ToLower(strings.TrimSpace(c.Provider))
	}
	tmp := llm.Config{
		Protocol: llm.Protocol(protoStr),
		BaseURL:  strings.TrimSpace(c.BaseURL),
		Model:    model,
	}
	if protoStr == "" && tmp.BaseURL == "" && tmp.Model == "" {
		return ""
	}
	return tmp.ResolvedProtocol()
}

func (c ModelConfig) baseConnectionLLMConfig() (llm.Protocol, string, string) {
	protoStr := strings.ToLower(strings.TrimSpace(c.Protocol))
	if protoStr == "" {
		protoStr = strings.ToLower(strings.TrimSpace(c.Provider))
	}
	baseURL := strings.TrimSpace(c.BaseURL)
	if baseURL == "" {
		switch protoStr {
		case string(llm.ProtocolOpenAI), string(llm.ProtocolOpenAIResponses):
			baseURL = "https://api.openai.com/v1"
		case string(llm.ProtocolAnthropic):
			baseURL = "https://api.anthropic.com"
		}
	}
	return llm.Protocol(protoStr), baseURL, strings.TrimSpace(c.Model)
}

// ToBaseLLMConfig converts ModelConfig into an internal/llm.Config carrying ONLY
// shared global/env/CLI defaults (without baking the initial model's per-model
// model_options into the shared client). Multi-model interactive windows use this
// alongside llm.WithCapabilitiesResolver and DoroConfig.ResolveModel so switching
// models never falls back to the initial model's max_tokens, effort, or capabilities.
func (c ModelConfig) ToBaseLLMConfig() llm.Config {
	proto, baseURL, model := c.baseConnectionLLMConfig()

	globalCaps := foldContextWindow(c.Capabilities, c.ContextWindow)
	var envCaps, cliCaps llm.Capabilities
	if c.EnvContextWindow > 0 {
		envCaps.ContextWindow = c.EnvContextWindow
	}
	if c.CLIContextWindow > 0 {
		cliCaps.ContextWindow = c.CLIContextWindow
	}

	effort := llm.NormalizeEffort(string(c.Effort))
	if v := llm.NormalizeEffort(string(c.EnvEffort)); v != "" {
		effort = v
	}
	if v := llm.NormalizeEffort(string(c.CLIEffort)); v != "" {
		effort = v
	}

	maxTokens := c.MaxTokens
	if c.EnvMaxTokensSet || c.EnvMaxTokens > 0 {
		maxTokens = c.EnvMaxTokens
	}
	if c.CLIMaxTokens > 0 {
		maxTokens = c.CLIMaxTokens
	}

	caps := llm.MergeCapabilities(globalCaps, envCaps, cliCaps)
	if c.EnvContextWindowSet && c.EnvContextWindow == 0 && c.CLIContextWindow == 0 {
		caps.ContextWindow = 0
	}
	return llm.Config{
		Protocol:        proto,
		BaseURL:         baseURL,
		Model:           model,
		APIKey:          llm.NewSecret(c.APIKey),
		Timeout:         c.Timeout,
		MaxTokens:       maxTokens,
		Effort:          effort,
		Capabilities:    caps,
		Compat:          (llm.CompatConfig{}).Merge(c.Compat),
		CatalogProvider: c.catalogProviderHint(),
	}
}

// ToLLMConfig converts ModelConfig into an internal/llm.Config resolved for c.Model
// with Secret redaction and provider-appropriate default BaseURL when omitted.
func (c ModelConfig) ToLLMConfig() llm.Config {
	cfg := c.ToBaseLLMConfig()
	var perModelCaps llm.Capabilities
	if opt, ok := c.lookupModelOption(cfg.Model); ok {
		if opt.Capabilities != nil {
			perModelCaps = foldContextWindow(*opt.Capabilities, opt.ContextWindow)
		} else if opt.ContextWindow > 0 {
			perModelCaps.ContextWindow = opt.ContextWindow
		}
		if opt.Compat != nil {
			cfg.Compat = cfg.Compat.Merge(*opt.Compat)
		}
		if c.CLIEffort == "" && c.EnvEffort == "" {
			if v := llm.NormalizeEffort(string(opt.Effort)); v != "" {
				cfg.Effort = v
			}
		}
		if c.CLIMaxTokens == 0 && !c.EnvMaxTokensSet && c.EnvMaxTokens == 0 && opt.MaxTokens > 0 {
			cfg.MaxTokens = opt.MaxTokens
		}
	}
	var envCaps, cliCaps llm.Capabilities
	if c.EnvContextWindow > 0 {
		envCaps.ContextWindow = c.EnvContextWindow
	}
	if c.CLIContextWindow > 0 {
		cliCaps.ContextWindow = c.CLIContextWindow
	}
	var snapshotCaps llm.Capabilities
	if c.catalogProviderHint() != "" || strings.TrimSpace(c.BaseURL) != "" {
		if entry, _, ok := llm.DefaultModelCatalog().Lookup(c.modelLookup(cfg.ResolvedProtocol(), cfg.Model)); ok {
			snapshotCaps = entry.Capabilities()
		}
	}
	cfg.Capabilities = llm.MergeCapabilities(snapshotCaps, foldContextWindow(c.Capabilities, c.ContextWindow), perModelCaps, envCaps, cliCaps)
	if c.EnvContextWindowSet && c.EnvContextWindow == 0 && c.CLIContextWindow == 0 {
		cfg.Capabilities.ContextWindow = 0
	}
	return cfg
}

// WorkspaceConfig holds non-secret workspace, guardrail, and per-entry host
// capability settings resolved from user-level and optional workspace-level JSON
// configuration files.
type WorkspaceConfig struct {
	WorkDirs           []string
	ConfineWorkDir     bool
	ConfineWorkDirSet  bool
	Guardrails         pathguard.PathGuardConfig
	HostCaps           map[string]hostcap.HostCaps
	ExtraSecretEnvVars []string
	CompatLegacyFS     bool
	CompatLegacyFSSet  bool
	NPM                NPMConfig
}

// WorkspaceConfigOptions configures resolution of non-secret workspace settings.
type WorkspaceConfigOptions struct {
	// ConfigPath optionally points to an explicit config file (used by Agent modes).
	// Non-agent modes leave this empty so they ignore DORO_CONFIG.
	ConfigPath string
	// WorkDir is an explicit CLI/caller workspace directory. When empty, user-level
	// config workdirs[0] (if configured) takes precedence over FallbackWorkDir
	// before locating <PrimaryWorkDir>/.doro.json.
	WorkDir                     string
	WorkDirs                    []string
	FallbackWorkDir             string
	IgnoreMissingExplicitConfig bool
	Getenv                      func(string) string
}

// ModelConfigOptions configures aligned model configuration resolution across
// CLI flags, environment variables, and JSON config files.
type ModelConfigOptions struct {
	ConfigPath      string
	WorkDir         string
	WorkDirs        []string
	FallbackWorkDir string
	Getenv          func(string) string

	// Explicit CLI flag overrides (highest precedence).
	Protocol             string
	BaseURL              string
	Model                string
	MaxTokens            int
	Effort               string
	ContextWindow        int
	SkipEffortValidation bool
}

type fileModelConfig struct {
	Provider           string                     `json:"provider"`
	Protocol           string                     `json:"protocol"`
	Model              string                     `json:"model"`
	Models             []string                   `json:"models"`
	BaseURL            *string                    `json:"base_url"`
	APIKey             *string                    `json:"api_key"`
	MaxTokens          int                        `json:"max_tokens"`
	ContextWindow      int                        `json:"context_window"`
	Effort             llm.ReasoningEffort        `json:"effort"`
	Capabilities       *llm.Capabilities          `json:"capabilities"`
	Compat             *llm.CompatConfig          `json:"compat"`
	ModelOptions       map[string]ModelOption     `json:"model_options"`
	Timeout            string                     `json:"timeout"`
	WorkDir            *string                    `json:"workdir"`
	WorkDirs           []string                   `json:"workdirs"`
	ConfineWorkDir     *bool                      `json:"confine_workdir"`
	Guardrails         *pathguard.PathGuardConfig `json:"guardrails"`
	HostCaps           json.RawMessage            `json:"host_caps"`
	LegacyPresets      json.RawMessage            `json:"presets"`
	TrustMode          *bool                      `json:"trust_mode"`
	MCPServers         json.RawMessage            `json:"mcp_servers"`
	ModulesDir         *string                    `json:"modules_dir"`
	CLI                json.RawMessage            `json:"cli"`
	MCPHints           json.RawMessage            `json:"mcp_hints"`
	ExtraSecretEnvVars []string                   `json:"extra_secret_env_vars"`
	CompatLegacyFS     *bool                      `json:"compat_legacy_fs"`
	NPM                json.RawMessage            `json:"npm"`
}

type loadedConfigFile struct {
	model     ModelConfig
	workspace WorkspaceConfig
}

// DefaultConfigPath returns the default user-level doro config file path, or ""
// when no absolute user configuration directory can be resolved.
func DefaultConfigPath() string {
	dir, err := os.UserConfigDir()
	dir = strings.TrimSpace(dir)
	if err != nil || dir == "" || !filepath.IsAbs(dir) {
		return ""
	}
	return filepath.Join(dir, "doro", "config.json")
}

func defaultConfigPathForEnv(getenv func(string) string) string {
	if getenv == nil {
		return DefaultConfigPath()
	}
	if xdg := strings.TrimSpace(getenv("XDG_CONFIG_HOME")); xdg != "" && filepath.IsAbs(xdg) {
		return filepath.Join(xdg, "doro", "config.json")
	}
	if appData := strings.TrimSpace(getenv("APPDATA")); appData != "" && filepath.IsAbs(appData) {
		return filepath.Join(appData, "doro", "config.json")
	}
	if home := strings.TrimSpace(getenv("HOME")); home != "" && filepath.IsAbs(home) {
		if runtime.GOOS == "darwin" {
			return filepath.Join(home, "Library", "Application Support", "doro", "config.json")
		}
		return filepath.Join(home, ".config", "doro", "config.json")
	}
	return ""
}

func displayUserConfigPath(p string) string {
	if strings.TrimSpace(p) != "" {
		return p
	}
	return "~/.config/doro/config.json"
}

func homeDirForEnv(getenv func(string) string, customEnv bool) string {
	if !customEnv {
		home, _ := os.UserHomeDir()
		if h := strings.TrimSpace(home); h != "" && filepath.IsAbs(h) {
			return h
		}
		return ""
	}
	if h := strings.TrimSpace(getenv("HOME")); h != "" && filepath.IsAbs(h) {
		return h
	}
	if h := strings.TrimSpace(getenv("USERPROFILE")); h != "" && filepath.IsAbs(h) {
		return h
	}
	return ""
}

func userConfigCandidates(defaultPath string, getenv func(string) string, customEnv bool) []string {
	var candidates []string
	seen := make(map[string]bool)
	addCandidate := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" || !filepath.IsAbs(p) {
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

	homeDir := homeDirForEnv(getenv, customEnv)
	var wsCfg WorkspaceConfig

	// Pass 1: always load user-level config files (<UserConfigDir>/doro/config.json,
	// ~/.doro/config.json) so setting --config / DORO_CONFIG for model credentials
	// never silently drops user-level workdirs, confine_workdir, or guardrails.
	for _, cand := range userConfigCandidates(defaultPath, getenv, customEnv) {
		if _, err := os.Stat(cand); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return WorkspaceConfig{}, fmt.Errorf("stat user config %q: %w", cand, err)
		}
		loaded, loadErr := loadConfigFile(cand, false, false, defaultPath, homeDir)
		if loadErr != nil {
			return WorkspaceConfig{}, loadErr
		}
		mergeWorkspaceConfig(&wsCfg, loaded.workspace)
	}

	if explicitPath != "" {
		wsCheckDirs := collectWorkspaceCheckDirs(effectiveWD, opts.WorkDirs, wsCfg.WorkDirs, fallbackWD)
		loaded, err := loadConfigFile(explicitPath, isWorkspaceConfigPathAny(explicitPath, wsCheckDirs), false, defaultPath, homeDir)
		if err != nil {
			if !opts.IgnoreMissingExplicitConfig || !errors.Is(err, os.ErrNotExist) {
				return WorkspaceConfig{}, err
			}
		} else {
			mergeWorkspaceConfig(&wsCfg, loaded.workspace)
		}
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
	// forbidden non-model keys (allowed_paths, workdirs, confine_workdir) are never
	// bypassed when --config / DORO_CONFIG is set.
	if primaryWD != "" {
		if fi, dirErr := os.Stat(primaryWD); dirErr == nil && fi.IsDir() {
			wsFile := filepath.Join(primaryWD, ".doro.json")
			if _, err := os.Stat(wsFile); err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					return WorkspaceConfig{}, fmt.Errorf("stat workspace config %q: %w", wsFile, err)
				}
			} else {
				loaded, loadErr := loadConfigFile(wsFile, true, false, defaultPath, homeDir)
				if loadErr != nil {
					return WorkspaceConfig{}, loadErr
				}
				mergeWorkspaceConfig(&wsCfg, loaded.workspace)
			}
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
//     Note: workspace <EffectiveWorkDir>/.doro.json must NOT contain api_key, base_url, workdirs,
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
	wsCheckDirs := collectWorkspaceCheckDirs(explicitWD, opts.WorkDirs, nil, fallbackWD)

	homeDir := homeDirForEnv(getenv, customEnv)
	var cfg ModelConfig

	if explicitPath != "" {
		loaded, err := loadConfigFile(explicitPath, isWorkspaceConfigPathAny(explicitPath, wsCheckDirs), true, defaultPath, homeDir)
		if err != nil {
			return ModelConfig{}, err
		}
		cfg = loaded.model
		// Still validate <PrimaryWorkDir>/.doro.json if present so forbidden
		// api_key or base_url in a workspace config is never bypassed by --config / DORO_CONFIG.
		primaryWD := explicitWD
		if primaryWD == "" && len(loaded.workspace.WorkDirs) > 0 {
			primaryWD = loaded.workspace.WorkDirs[0]
		}
		if primaryWD == "" {
			primaryWD = fallbackWD
		}
		if primaryWD != "" {
			if fi, dirErr := os.Stat(primaryWD); dirErr == nil && fi.IsDir() {
				wsFile := filepath.Join(primaryWD, ".doro.json")
				if _, statErr := os.Stat(wsFile); statErr != nil {
					if !errors.Is(statErr, os.ErrNotExist) {
						return ModelConfig{}, fmt.Errorf("stat workspace config %q: %w", wsFile, statErr)
					}
				} else {
					if _, loadErr := loadConfigFile(wsFile, true, true, defaultPath, homeDir); loadErr != nil {
						return ModelConfig{}, loadErr
					}
				}
			}
		}
	} else {
		// Pass 1: user-level config files.
		var wsCfg WorkspaceConfig
		for _, cand := range userConfigCandidates(defaultPath, getenv, customEnv) {
			if _, err := os.Stat(cand); err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return ModelConfig{}, fmt.Errorf("stat user config %q: %w", cand, err)
			}
			loaded, loadErr := loadConfigFile(cand, false, true, defaultPath, homeDir)
			if loadErr != nil {
				return ModelConfig{}, loadErr
			}
			mergeModelConfig(&cfg, loaded.model)
			mergeWorkspaceConfig(&wsCfg, loaded.workspace)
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
			if fi, dirErr := os.Stat(primaryWD); dirErr == nil && fi.IsDir() {
				wsFile := filepath.Join(primaryWD, ".doro.json")
				if _, err := os.Stat(wsFile); err != nil {
					if !errors.Is(err, os.ErrNotExist) {
						return ModelConfig{}, fmt.Errorf("stat workspace config %q: %w", wsFile, err)
					}
				} else {
					loaded, loadErr := loadConfigFile(wsFile, true, true, defaultPath, homeDir)
					if loadErr != nil {
						return ModelConfig{}, loadErr
					}
					mergeModelConfig(&cfg, loaded.model)
				}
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
		prevProto := strings.ToLower(strings.TrimSpace(cfg.Protocol))
		nextProto := strings.ToLower(v)
		cfg.Protocol = nextProto
		cfg.Provider = nextProto
		if isWireProtocolLabel(prevProto) && nextProto != prevProto {
			// Higher layer switched from a real prior wire protocol to a different one:
			// drop stale provider hint. Supplying a wire protocol for a provider-only
			// config (e.g. provider:"alibaba" without protocol) preserves ExplicitProvider.
			cfg.ExplicitProvider = ""
		}
	}
	if v := strings.TrimSpace(opts.BaseURL); v != "" {
		cfg.BaseURL = v
		clearStaleExplicitProviderOnBaseURLChange(&cfg, v)
	}
	if v := strings.TrimSpace(opts.Model); v != "" {
		cfg.Model = v
	}
	if opts.MaxTokens > 0 {
		cfg.MaxTokens = opts.MaxTokens
		cfg.CLIMaxTokens = opts.MaxTokens
	}
	if v := strings.TrimSpace(opts.Effort); v != "" {
		eff, err := llm.ParseReasoningEffort(v)
		if err != nil {
			return ModelConfig{}, err
		}
		cfg.Effort = eff
		cfg.CLIEffort = eff
	}
	if opts.ContextWindow < 0 {
		return ModelConfig{}, fmt.Errorf("context_window must be >= 0 (got %d)", opts.ContextWindow)
	}
	if opts.ContextWindow > 0 {
		cfg.ContextWindow = opts.ContextWindow
		cfg.CLIContextWindow = opts.ContextWindow
	}
	if cfg.Protocol == "" && cfg.Provider != "" {
		cfg.Protocol = strings.ToLower(cfg.Provider)
	}
	if cfg.Provider == "" && cfg.Protocol != "" {
		cfg.Provider = cfg.Protocol
	}

	if cfg.APIKey != "" {
		if !opts.SkipEffortValidation {
			if _, err := cfg.ResolveForModel(cfg.Model); err != nil {
				return ModelConfig{}, err
			}
		}
		return cfg, nil
	}

	checkedPath := displayUserConfigPath(defaultPath)
	if explicitPath != "" {
		checkedPath = explicitPath
	}
	// Return the already-merged non-secret cfg alongside ErrModelConfigMissing so
	// callers with an injected llm.Client preserve env/file non-secret overrides.
	return cfg, fmt.Errorf(
		"%w: set DORO_API_KEY (or ANTHROPIC_API_KEY / ANTHROPIC_AUTH_TOKEN / OPENAI_API_KEY) with DORO_MODEL / DORO_BASE_URL, or configure api_key in %s / ~/.doro/config.json (or pass --config <path> / %s)",
		ErrModelConfigMissing, checkedPath, EnvConfigFile,
	)
}

// isWorkspaceConfigPathAny reports whether path refers to a .doro.json located
// inside any of the candidate workspace directories. When workDirs is empty,
// falls back to the current process working directory.
func isWorkspaceConfigPathAny(path string, workDirs []string) bool {
	if len(workDirs) == 0 {
		return isWorkspaceConfigPath(path, "")
	}
	for _, wd := range workDirs {
		if isWorkspaceConfigPath(path, wd) {
			return true
		}
	}
	return false
}

func collectWorkspaceCheckDirs(primary string, extra1, extra2 []string, fallback string) []string {
	var dirs []string
	dirs = appendUniqueStrings(dirs, primary)
	dirs = appendUniqueStrings(dirs, extra1...)
	dirs = appendUniqueStrings(dirs, extra2...)
	dirs = appendUniqueStrings(dirs, fallback)
	return dirs
}

// isWorkspaceConfigPath reports whether path actually refers to <workDir>/.doro.json
// (or a .doro.json located inside workDir, including via a differently named symlink)
// rather than a user-level file outside the workspace that happens to share the
// filename (such as ~/.doro.json).
func isWorkspaceConfigPath(path, workDir string) bool {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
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
	normWD := canonicalizePathForCompare(wd)
	if normWD == "" {
		return false
	}
	checkCandidate := func(cand string) bool {
		if !strings.EqualFold(filepath.Base(cand), ".doro.json") {
			return false
		}
		if isPathWithinDir(normWD, canonicalizePathForCompare(cand)) {
			return true
		}
		// Resolve symlinks on the parent directory while preserving the leaf filename
		// (and also check lexical absolute paths) so a symlink inside the workspace
		// pointing outside (e.g. <workdir>/sub/.doro.json -> /tmp/evil.json) is still
		// classified as a workspace config rather than a user-level config.
		if absPath, err := filepath.Abs(cand); err == nil {
			parentNorm := canonicalizePathForCompare(filepath.Dir(absPath))
			if parentNorm != "" && isPathWithinDir(normWD, filepath.Join(parentNorm, filepath.Base(absPath))) {
				return true
			}
			if absWD, wdErr := filepath.Abs(wd); wdErr == nil {
				if isPathWithinDir(normalizeLexicalForCompare(absWD), normalizeLexicalForCompare(absPath)) {
					return true
				}
			}
		}
		return false
	}
	if checkCandidate(trimmed) {
		return true
	}
	// Also follow symlinks on the explicit path so a differently named symlink
	// (e.g. /repo/model.json -> /repo/sub/.doro.json) cannot bypass workspace
	// security validation.
	if evalPath, err := filepath.EvalSymlinks(trimmed); err == nil && evalPath != "" && evalPath != trimmed {
		if checkCandidate(evalPath) {
			return true
		}
	}
	return false
}

func isPathWithinDir(normDir, normTarget string) bool {
	if normDir == "" || normTarget == "" {
		return false
	}
	rel, err := filepath.Rel(normDir, normTarget)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func normalizeLexicalForCompare(p string) string {
	cleaned := filepath.Clean(p)
	if runtime.GOOS == "windows" {
		return strings.ToLower(cleaned)
	}
	return cleaned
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
	prevProto := strings.ToLower(strings.TrimSpace(dst.Protocol))
	if src.Protocol != "" {
		dst.Protocol = src.Protocol
		if src.ExplicitProvider == "" && isWireProtocolLabel(prevProto) && strings.ToLower(strings.TrimSpace(src.Protocol)) != prevProto {
			dst.ExplicitProvider = ""
			dst.Provider = src.Protocol
		}
	}
	if src.Provider != "" {
		if src.ExplicitProvider != "" || dst.ExplicitProvider == "" {
			dst.Provider = src.Provider
		}
	}
	if src.ExplicitProvider != "" {
		dst.ExplicitProvider = src.ExplicitProvider
	}
	if src.Model != "" {
		dst.Model = src.Model
	}
	if src.BaseURL != "" {
		dst.BaseURL = src.BaseURL
		if src.ExplicitProvider == "" {
			clearStaleExplicitProviderOnBaseURLChange(dst, src.BaseURL)
		}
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
	if src.Effort != "" {
		dst.Effort = src.Effort
	}
	dstCaps := foldContextWindow(dst.Capabilities, dst.ContextWindow)
	srcCaps := foldContextWindow(src.Capabilities, src.ContextWindow)
	dst.Capabilities = dstCaps.Merge(srcCaps)
	dst.ContextWindow = dst.Capabilities.ContextWindow
	dst.Compat = (llm.CompatConfig{}).Merge(dst.Compat).Merge(src.Compat)
	if len(src.ModelOptions) > 0 {
		if dst.ModelOptions == nil {
			dst.ModelOptions = make(map[string]ModelOption, len(src.ModelOptions))
		}
		for name, opt := range src.ModelOptions {
			if existing, ok := dst.ModelOptions[name]; ok {
				dst.ModelOptions[name] = mergeModelOption(existing, opt)
			} else {
				dst.ModelOptions[name] = opt.Clone()
			}
		}
	}
	if src.Timeout > 0 {
		dst.Timeout = src.Timeout
	}
	if src.Source != "" {
		dst.Source = src.Source
	}
}

func mergeModelOption(base, override ModelOption) ModelOption {
	out := base.Clone()
	if override.Effort != "" {
		out.Effort = override.Effort
	}
	if override.MaxTokens > 0 {
		out.MaxTokens = override.MaxTokens
	}
	var baseCaps llm.Capabilities
	if out.Capabilities != nil {
		baseCaps = *out.Capabilities
	}
	baseCaps = foldContextWindow(baseCaps, out.ContextWindow)
	var ovCaps llm.Capabilities
	if override.Capabilities != nil {
		ovCaps = *override.Capabilities
	}
	ovCaps = foldContextWindow(ovCaps, override.ContextWindow)
	mergedCaps := baseCaps.Merge(ovCaps)
	if !mergedCaps.IsEmpty() {
		out.Capabilities = &mergedCaps
	}
	out.ContextWindow = mergedCaps.ContextWindow
	if override.Compat != nil {
		if out.Compat == nil {
			c := (llm.CompatConfig{}).Merge(*override.Compat)
			out.Compat = &c
		} else {
			merged := (llm.CompatConfig{}).Merge(*out.Compat).Merge(*override.Compat)
			out.Compat = &merged
		}
	}
	return out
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
	if len(src.HostCaps) > 0 {
		if dst.HostCaps == nil {
			dst.HostCaps = make(map[string]hostcap.HostCaps, len(src.HostCaps))
		}
		for entry, caps := range src.HostCaps {
			dst.HostCaps[entry] = caps
		}
	}
	dst.ExtraSecretEnvVars = appendUniqueStrings(dst.ExtraSecretEnvVars, src.ExtraSecretEnvVars...)
	if src.CompatLegacyFSSet {
		dst.CompatLegacyFS = src.CompatLegacyFS
		dst.CompatLegacyFSSet = true
	}
	mergeNPMConfig(&dst.NPM, src.NPM)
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

func hasJSONKey(m map[string]json.RawMessage, name string) bool {
	for k := range m {
		if strings.EqualFold(k, name) {
			return true
		}
	}
	return false
}

func jsonKeyRaw(m map[string]json.RawMessage, name string) (json.RawMessage, bool) {
	if v, ok := m[name]; ok {
		return v, true
	}
	for k, v := range m {
		if strings.EqualFold(k, name) {
			return v, true
		}
	}
	return nil, false
}

type jsonObjectMember struct {
	key string
	raw json.RawMessage
}

// scanJSONObjectMembers reads every top-level key/value pair of a JSON object
// in declaration order without collapsing duplicate or case-variant keys.
func scanJSONObjectMembers(data []byte) ([]jsonObjectMember, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, errors.New("expected JSON object")
	}
	var members []jsonObjectMember
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := kt.(string)
		if !ok {
			return nil, errors.New("expected JSON object key")
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, err
		}
		members = append(members, jsonObjectMember{key: key, raw: val})
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	return members, nil
}

func countJSONKeyMembers(members []jsonObjectMember, name string) int {
	n := 0
	for _, m := range members {
		if strings.EqualFold(m.key, name) {
			n++
		}
	}
	return n
}

func hasGuardrailsAllowedPathsInMembers(topMembers []jsonObjectMember) bool {
	for _, m := range topMembers {
		if !strings.EqualFold(m.key, "guardrails") {
			continue
		}
		gMembers, err := scanJSONObjectMembers(m.raw)
		if err != nil {
			continue
		}
		if countJSONKeyMembers(gMembers, "allowed_paths") > 0 {
			return true
		}
	}
	return false
}

func hasGuardrailsAllowedPathsKey(topKeys map[string]json.RawMessage) bool {
	for k, rawG := range topKeys {
		if !strings.EqualFold(k, "guardrails") {
			continue
		}
		var gMap map[string]json.RawMessage
		if err := json.Unmarshal(rawG, &gMap); err != nil {
			continue
		}
		if hasJSONKey(gMap, "allowed_paths") {
			return true
		}
	}
	return false
}

func loadConfigFile(path string, isWorkspace, validateModelFields bool, userDefaultPath, homeDir string) (loadedConfigFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return loadedConfigFile{}, fmt.Errorf("read model config %q: %w", path, err)
	}
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	var topKeys map[string]json.RawMessage
	if err := json.Unmarshal(data, &topKeys); err != nil {
		return loadedConfigFile{}, fmt.Errorf("parse model config %q: invalid JSON syntax", path)
	}
	topMembers, err := scanJSONObjectMembers(data)
	if err != nil {
		return loadedConfigFile{}, fmt.Errorf("parse model config %q: invalid JSON syntax", path)
	}
	var raw fileModelConfig
	if err := json.Unmarshal(data, &raw); err != nil {
		return loadedConfigFile{}, fmt.Errorf("parse model config %q: invalid JSON syntax", path)
	}

	displayDefault := displayUserConfigPath(userDefaultPath)

	if hasJSONKey(topKeys, "presets") || len(raw.LegacyPresets) > 0 {
		if isWorkspace {
			return loadedConfigFile{}, fmt.Errorf(
				"%w (%q): field \"presets\" was removed and workspace .doro.json cannot configure host capabilities; configure \"host_caps\" in user-level config (~/.doro/config.json or %s) or pass --cap instead",
				ErrWorkspaceHostCapsNotAllowed, path, displayDefault,
			)
		}
		return loadedConfigFile{}, fmt.Errorf(
			"parse config %q: %w (e.g. \"host_caps\": {\"interactive\": [\"fs\", \"exec\"], \"prompt\": [\"fs:read\"]})",
			path, ErrLegacyPresetsConfig,
		)
	}

	if isWorkspace {
		if validateModelFields && (raw.APIKey != nil || hasJSONKey(topKeys, "api_key")) {
			return loadedConfigFile{}, fmt.Errorf(
				"%w (%q): move api_key to user-level config (~/.doro/config.json or %s) or set DORO_API_KEY / ANTHROPIC_API_KEY / OPENAI_API_KEY",
				ErrWorkspaceAPIKeyNotAllowed, path, displayDefault,
			)
		}
		if validateModelFields && (raw.BaseURL != nil || hasJSONKey(topKeys, "base_url")) {
			return loadedConfigFile{}, fmt.Errorf(
				"%w (%q): configure base_url in user-level config (~/.doro/config.json or %s) or set DORO_BASE_URL / --base-url instead",
				ErrWorkspaceBaseURLNotAllowed, path, displayDefault,
			)
		}
		if len(raw.HostCaps) > 0 || hasJSONKey(topKeys, "host_caps") {
			return loadedConfigFile{}, fmt.Errorf(
				"%w (%q): configure host_caps in user-level config (~/.doro/config.json or %s) or via --cap instead",
				ErrWorkspaceHostCapsNotAllowed, path, displayDefault,
			)
		}
		if raw.TrustMode != nil || hasJSONKey(topKeys, "trust_mode") {
			return loadedConfigFile{}, fmt.Errorf(
				"%w (%q): pass --trust-mode on the CLI instead",
				ErrWorkspaceTrustEscalationNotAllowed, path,
			)
		}
		if len(raw.MCPServers) > 0 || raw.ModulesDir != nil || len(raw.CLI) > 0 || len(raw.MCPHints) > 0 ||
			hasJSONKey(topKeys, "mcp_servers") || hasJSONKey(topKeys, "modules_dir") ||
			hasJSONKey(topKeys, "cli") || hasJSONKey(topKeys, "mcp_hints") {
			return loadedConfigFile{}, fmt.Errorf(
				"%w (%q): configure mcp_servers, modules_dir, cli, and mcp_hints outside workspace .doro.json",
				ErrWorkspaceExternalServiceNotAllowed, path,
			)
		}
		if (raw.Guardrails != nil && len(raw.Guardrails.AllowedPaths) > 0) || hasGuardrailsAllowedPathsInMembers(topMembers) || hasGuardrailsAllowedPathsKey(topKeys) {
			return loadedConfigFile{}, fmt.Errorf(
				"%w (%q): configure guardrails.allowed_paths in user-level config (~/.doro/config.json or %s) instead",
				ErrWorkspaceAllowlistNotAllowed, path, displayDefault,
			)
		}
		if raw.WorkDir != nil || len(raw.WorkDirs) > 0 || raw.ConfineWorkDir != nil ||
			hasJSONKey(topKeys, "workdir") || hasJSONKey(topKeys, "workdirs") || hasJSONKey(topKeys, "confine_workdir") {
			return loadedConfigFile{}, fmt.Errorf(
				"%w (%q): configure workdirs and confine_workdir in user-level config (~/.doro/config.json or %s) or via --workdir / --confine-workdir flags instead",
				ErrWorkspaceConfinementNotAllowed, path, displayDefault,
			)
		}
		if len(raw.ExtraSecretEnvVars) > 0 || hasJSONKey(topKeys, "extra_secret_env_vars") {
			return loadedConfigFile{}, fmt.Errorf(
				"%w (%q): configure extra_secret_env_vars in user-level config (~/.doro/config.json or %s) or via --secret-env instead",
				ErrWorkspaceSecretEnvNotAllowed, path, displayDefault,
			)
		}
		if len(raw.NPM) > 0 || raw.CompatLegacyFS != nil ||
			hasJSONKey(topKeys, "npm") || hasJSONKey(topKeys, "compat_legacy_fs") {
			return loadedConfigFile{}, fmt.Errorf(
				"%w (%q): configure npm registries/auto_fetch/compat_legacy_fs in user-level config (~/.doro/config.json or %s) or via CLI flags instead",
				ErrWorkspaceNPMConfigNotAllowed, path, displayDefault,
			)
		}
	}

	var parsedNPM NPMConfig
	if !isWorkspace {
		if countJSONKeyMembers(topMembers, "npm") > 1 {
			return loadedConfigFile{}, fmt.Errorf("parse config %q: duplicate field \"npm\" (including case variants) is not allowed", path)
		}
		if len(raw.NPM) > 0 {
			var npmErr error
			parsedNPM, npmErr = parseNPMUserConfigJSON(raw.NPM, path, filepath.Dir(path))
			if npmErr != nil {
				return loadedConfigFile{}, npmErr
			}
		}
	}

	var extraSecretEnv []string
	if !isWorkspace && len(raw.ExtraSecretEnvVars) > 0 {
		for _, item := range raw.ExtraSecretEnvVars {
			name := strings.TrimSpace(item)
			if name == "" || strings.ContainsRune(name, '=') || strings.ContainsRune(name, '\x00') {
				return loadedConfigFile{}, fmt.Errorf("parse config %q: invalid extra_secret_env_vars entry %q (must be a bare variable name, not NAME=VALUE)", path, sanitizeSecretEnvNameForError(item))
			}
			extraSecretEnv = appendUniqueStrings(extraSecretEnv, name)
		}
	}

	var userHostCaps map[string]hostcap.HostCaps
	if !isWorkspace {
		if countJSONKeyMembers(topMembers, "host_caps") > 1 {
			return loadedConfigFile{}, fmt.Errorf("parse config %q: duplicate field \"host_caps\" (including case variants) is not allowed", path)
		}
		if len(raw.HostCaps) > 0 {
			parsedCaps, capsErr := parseUserHostCapsJSON(raw.HostCaps, path)
			if capsErr != nil {
				return loadedConfigFile{}, capsErr
			}
			userHostCaps = parsedCaps
		}
	}

	var (
		timeout   time.Duration
		effort    llm.ReasoningEffort
		caps      llm.Capabilities
		compat    llm.CompatConfig
		modelOpts map[string]ModelOption
	)
	if validateModelFields {
		if t := strings.TrimSpace(raw.Timeout); t != "" {
			d, err := parseModelTimeout(t)
			if err != nil {
				return loadedConfigFile{}, fmt.Errorf("parse model config %q: invalid timeout %q", path, t)
			}
			timeout = d
		}
		if raw.MaxTokens < 0 {
			return loadedConfigFile{}, fmt.Errorf("parse model config %q: max_tokens must be >= 0 (got %d)", path, raw.MaxTokens)
		}
		if raw.ContextWindow < 0 {
			return loadedConfigFile{}, fmt.Errorf("parse model config %q: context_window must be >= 0 (got %d)", path, raw.ContextWindow)
		}
		if raw.Effort != "" {
			parsedEff, err := llm.ParseReasoningEffort(string(raw.Effort))
			if err != nil {
				return loadedConfigFile{}, fmt.Errorf("parse model config %q: %w", path, err)
			}
			effort = parsedEff
		}
		if raw.Capabilities != nil {
			if err := raw.Capabilities.Validate(); err != nil {
				return loadedConfigFile{}, fmt.Errorf("parse model config %q: %w", path, err)
			}
			caps = raw.Capabilities.Normalize()
		}
		caps = foldContextWindow(caps, raw.ContextWindow)
		if raw.Compat != nil {
			if err := raw.Compat.Validate(); err != nil {
				return loadedConfigFile{}, fmt.Errorf("parse model config %q: %w", path, err)
			}
			compat = (llm.CompatConfig{}).Merge(*raw.Compat)
		}
		if len(raw.ModelOptions) > 0 {
			modelOpts = make(map[string]ModelOption, len(raw.ModelOptions))
			for rawName, opt := range raw.ModelOptions {
				name := strings.TrimSpace(rawName)
				if name == "" {
					return loadedConfigFile{}, fmt.Errorf("parse model config %q: model_options key must not be empty", path)
				}
				if _, exists := modelOpts[name]; exists {
					return loadedConfigFile{}, fmt.Errorf("parse model config %q: duplicate model_options key %q after trimming whitespace", path, name)
				}
				if err := opt.Validate(name); err != nil {
					return loadedConfigFile{}, fmt.Errorf("parse model config %q: %w", path, err)
				}
				normOpt := opt.Clone()
				normOpt.Effort = llm.NormalizeEffort(string(normOpt.Effort))
				var optCaps llm.Capabilities
				if normOpt.Capabilities != nil {
					optCaps = *normOpt.Capabilities
				}
				optCaps = foldContextWindow(optCaps, normOpt.ContextWindow)
				if !optCaps.IsEmpty() {
					normOpt.Capabilities = &optCaps
				}
				normOpt.ContextWindow = optCaps.ContextWindow
				if normOpt.Compat != nil {
					c := (llm.CompatConfig{}).Merge(*normOpt.Compat)
					normOpt.Compat = &c
				}
				modelOpts[name] = normOpt
			}
		}
	}
	proto := strings.ToLower(strings.TrimSpace(raw.Protocol))
	explicitProv := strings.ToLower(strings.TrimSpace(raw.Provider))
	prov := explicitProv
	if proto == "" {
		proto = prov
	}
	if prov == "" {
		prov = proto
	}
	baseURL := ""
	if raw.BaseURL != nil {
		baseURL = strings.TrimSpace(*raw.BaseURL)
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
	wsCfg.HostCaps = userHostCaps
	wsCfg.ExtraSecretEnvVars = extraSecretEnv
	wsCfg.NPM = parsedNPM
	if !isWorkspace && raw.CompatLegacyFS != nil {
		wsCfg.CompatLegacyFS = *raw.CompatLegacyFS
		wsCfg.CompatLegacyFSSet = true
	}
	if raw.ConfineWorkDir != nil {
		wsCfg.ConfineWorkDir = *raw.ConfineWorkDir
		wsCfg.ConfineWorkDirSet = true
	}
	if raw.Guardrails != nil {
		wsCfg.Guardrails = pathguard.PathGuardConfig{
			ProtectedPaths:      appendUniqueStrings(nil, raw.Guardrails.ProtectedPaths...),
			ProtectedWritePaths: appendUniqueStrings(nil, raw.Guardrails.ProtectedWritePaths...),
			AllowedPaths:        appendUniqueStrings(nil, raw.Guardrails.AllowedPaths...),
		}
	}

	return loadedConfigFile{
		model: ModelConfig{
			Provider:         prov,
			ExplicitProvider: explicitProv,
			Protocol:         proto,
			Model:            strings.TrimSpace(raw.Model),
			Models:           appendUniqueStrings(nil, raw.Models...),
			BaseURL:          baseURL,
			APIKey:           apiKey,
			MaxTokens:        raw.MaxTokens,
			ContextWindow:    caps.ContextWindow,
			Effort:           effort,
			Capabilities:     caps,
			Compat:           compat,
			ModelOptions:     modelOpts,
			Timeout:          timeout,
			Source:           "file:" + path,
		},
		workspace: wsCfg,
	}, nil
}

func applyEnvModelConfig(cfg *ModelConfig, getenv func(string) string, cliProtoHint string) error {
	envProto := strings.ToLower(strings.TrimSpace(getenv("DORO_PROTOCOL")))
	envProv := strings.ToLower(strings.TrimSpace(getenv("DORO_PROVIDER")))
	if envProto != "" {
		prevProto := strings.ToLower(strings.TrimSpace(cfg.Protocol))
		cfg.Protocol = envProto
		if isWireProtocolLabel(prevProto) && envProto != prevProto {
			cfg.Provider = envProto
			cfg.ExplicitProvider = ""
		} else if cfg.Provider == "" || isWireProtocolLabel(cfg.Provider) {
			cfg.Provider = envProto
		}
		// Explicit DORO_PROTOCOL always owns credential/model/base_url discovery.
		// Any concurrent DORO_PROVIDER is recorded solely as a catalog lookup hint
		// so mismatched provider env vars can never hijack endpoint/credential pairing.
		if envProv != "" {
			cfg.ExplicitProvider = envProv
		}
	} else if envProv != "" {
		cfg.ExplicitProvider = envProv
		if isWireProtocolLabel(envProv) || cfg.Protocol == "" {
			cfg.Protocol = envProv
			cfg.Provider = envProv
		}
	}
	if v := strings.TrimSpace(getenv("DORO_MODEL")); v != "" {
		cfg.Model = v
	}
	if v := strings.TrimSpace(getenv("DORO_BASE_URL")); v != "" {
		cfg.BaseURL = v
		if envProv == "" {
			clearStaleExplicitProviderOnBaseURLChange(cfg, v)
		}
	}
	if v := strings.TrimSpace(getenv("DORO_MAX_TOKENS")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return fmt.Errorf("invalid DORO_MAX_TOKENS %q", v)
		}
		cfg.MaxTokens = n
		cfg.EnvMaxTokens = n
		cfg.EnvMaxTokensSet = true
	}
	if v := strings.TrimSpace(getenv("DORO_TIMEOUT")); v != "" {
		d, err := parseModelTimeout(v)
		if err != nil || d < 0 {
			return fmt.Errorf("invalid DORO_TIMEOUT %q", v)
		}
		cfg.Timeout = d
	}
	if v := strings.TrimSpace(getenv("DORO_EFFORT")); v != "" {
		eff, err := llm.ParseReasoningEffort(v)
		if err != nil {
			return fmt.Errorf("invalid DORO_EFFORT: %w", err)
		}
		cfg.Effort = eff
		cfg.EnvEffort = eff
	}
	if v := strings.TrimSpace(getenv("DORO_CONTEXT_WINDOW")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return fmt.Errorf("invalid DORO_CONTEXT_WINDOW %q", v)
		}
		cfg.ContextWindow = n
		cfg.EnvContextWindow = n
		cfg.EnvContextWindowSet = true
	}

	// Determine the highest-precedence explicit protocol hint (CLI > env > file).
	// Stop at the FIRST non-empty value so explicit --protocol auto / DORO_PROTOCOL=auto
	// overrides a lower-priority concrete protocol and keeps vendor env discovery open.
	effectiveProtoHint := ""
	for _, cand := range []string{cliProtoHint, envProto, cfg.Protocol} {
		if trimmed := strings.ToLower(strings.TrimSpace(cand)); trimmed != "" {
			effectiveProtoHint = trimmed
			break
		}
	}
	concreteProto := ""
	if p := llm.NormalizeProtocol(llm.Protocol(effectiveProtoHint)); llm.IsConcreteProtocol(p) {
		concreteProto = string(p)
	}

	type envKey struct {
		envName  string
		provider string
	}
	// When a concrete wire protocol is explicitly selected, only auto-select
	// that protocol's matching vendor-specific API key so an Anthropic key can
	// never be routed to an OpenAI endpoint (or vice versa). Generic DORO_API_KEY
	// and file api_key always work for any protocol or custom endpoint.
	var providerCandidates []envKey
	switch concreteProto {
	case string(llm.ProtocolOpenAI), string(llm.ProtocolOpenAIResponses):
		providerCandidates = []envKey{
			{envName: "OPENAI_API_KEY", provider: "openai"},
		}
	case string(llm.ProtocolAnthropic):
		providerCandidates = []envKey{
			{envName: "ANTHROPIC_API_KEY", provider: "anthropic"},
			{envName: "ANTHROPIC_AUTH_TOKEN", provider: "anthropic"},
		}
	default:
		providerCandidates = []envKey{
			{envName: "ANTHROPIC_API_KEY", provider: "anthropic"},
			{envName: "ANTHROPIC_AUTH_TOKEN", provider: "anthropic"},
			{envName: "OPENAI_API_KEY", provider: "openai"},
			{envName: "GEMINI_API_KEY", provider: "gemini"},
		}
	}

	// DORO_API_KEY takes precedence over file api_key; provider keys fill when unset.
	discoveredKeyVendor := ""
	if v := strings.TrimSpace(getenv("DORO_API_KEY")); v != "" {
		cfg.APIKey = v
		cfg.Source = "env:DORO_API_KEY"
	} else if cfg.APIKey == "" {
		for _, c := range providerCandidates {
			if v := strings.TrimSpace(getenv(c.envName)); v != "" {
				cfg.APIKey = v
				cfg.Source = "env:" + c.envName
				discoveredKeyVendor = c.provider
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

	// Discover vendor-specific *_MODEL and *_BASE_URL strictly from the concrete
	// connection protocol or the vendor whose API key was actually selected.
	connProto := concreteProto
	if connProto == "" {
		connProto = discoveredKeyVendor
	}
	if connProto == "" {
		if p := llm.NormalizeProtocol(llm.Protocol(cfg.Provider)); llm.IsConcreteProtocol(p) {
			connProto = string(p)
		}
	}
	if connProto == string(llm.ProtocolAnthropic) {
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
	if connProto == string(llm.ProtocolOpenAI) ||
		connProto == string(llm.ProtocolOpenAIResponses) {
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

func parseUserHostCapsJSON(raw json.RawMessage, path string) (map[string]hostcap.HostCaps, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, fmt.Errorf("parse config %q: field \"host_caps\" must be an object, not null", path)
	}
	members, err := scanJSONObjectMembers(trimmed)
	if err != nil {
		return nil, fmt.Errorf("parse config %q: field \"host_caps\" must be an object mapping entrypoints (interactive, repl, run, prompt, acp) to capability arrays", path)
	}

	out := make(map[string]hostcap.HostCaps, len(members))
	seen := make(map[string]bool, len(members))
	for _, m := range members {
		entry := m.key
		switch entry {
		case "interactive", "repl", "run", "prompt", "acp":
		case "mcp":
			return nil, fmt.Errorf("parse config %q: host_caps[%q] is not allowed in user config (doro mcp only accepts explicit --cap or doro mcp --config \"host_caps\")", path, entry)
		default:
			return nil, fmt.Errorf("parse config %q: unknown host_caps entry (valid entries: interactive, repl, run, prompt, acp)", path)
		}
		if seen[entry] {
			return nil, fmt.Errorf("parse config %q: duplicate host_caps entry %q", path, entry)
		}
		seen[entry] = true

		val := bytes.TrimSpace(m.raw)
		if len(val) == 0 || bytes.Equal(val, []byte("null")) {
			return nil, fmt.Errorf("parse config %q: host_caps[%q] must be an array of capability names, not null", path, entry)
		}
		var list []string
		if err := json.Unmarshal(val, &list); err != nil {
			return nil, fmt.Errorf("parse config %q: host_caps[%q] must be an array of capability names", path, entry)
		}
		caps, err := hostcap.ParseList(list)
		if err != nil {
			return nil, fmt.Errorf("parse config %q: host_caps[%q]: %w", path, entry, sanitizeHostCapsListError(list, err))
		}
		out[entry] = caps
	}
	return out, nil
}
