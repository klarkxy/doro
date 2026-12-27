package llm

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Protocol selects the wire protocol used to talk to the model API.
type Protocol string

const (
	ProtocolAuto            Protocol = "auto"
	ProtocolAnthropic       Protocol = "anthropic"
	ProtocolOpenAI          Protocol = "openai"
	ProtocolOpenAIResponses Protocol = "openai-responses"
)

// DefaultTimeout is the default HTTP client timeout applied when none is configured.
// For streaming requests, callers should also apply a context deadline or cancellation.
const DefaultTimeout = 5 * time.Minute

// Secret wraps a sensitive credential such as an API key. Its String, GoString,
// MarshalText, MarshalJSON, and LogValue methods always emit "[REDACTED]" so
// formatting, logging, or JSON marshaling a Config can never leak the raw key.
type Secret struct {
	value string
}

// NewSecret wraps a raw secret string.
func NewSecret(v string) Secret {
	return Secret{value: strings.TrimSpace(v)}
}

// Value returns the raw credential for authorized wire-level header construction.
func (s Secret) Value() string {
	return s.value
}

// IsEmpty reports whether the secret is unset.
func (s Secret) IsEmpty() bool {
	return strings.TrimSpace(s.value) == ""
}

// String implements fmt.Stringer and always returns "[REDACTED]".
func (s Secret) String() string {
	return RedactedValue
}

// GoString implements fmt.GoStringer and always returns "[REDACTED]".
func (s Secret) GoString() string {
	return RedactedValue
}

// MarshalText implements encoding.TextMarshaler and always emits "[REDACTED]".
func (s Secret) MarshalText() ([]byte, error) {
	return []byte(RedactedValue), nil
}

// MarshalJSON implements json.Marshaler and always emits "[REDACTED]".
func (s Secret) MarshalJSON() ([]byte, error) {
	return json.Marshal(RedactedValue)
}

// UnmarshalJSON decodes a JSON string into Secret.
func (s *Secret) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		s.value = ""
		return nil
	}
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("secret must be a JSON string")
	}
	s.value = strings.TrimSpace(raw)
	return nil
}

// LogValue implements slog.LogValuer so structured logs never inspect the inner field.
func (s Secret) LogValue() slog.Value {
	return slog.StringValue(RedactedValue)
}

// Config configures a model API client.
type Config struct {
	Protocol     Protocol        `json:"protocol,omitempty"`
	BaseURL      string          `json:"base_url,omitempty"`
	Model        string          `json:"model,omitempty"`
	APIKey       Secret          `json:"api_key"`
	Timeout      time.Duration   `json:"timeout,omitempty"`
	MaxTokens    int             `json:"max_tokens,omitempty"`
	Effort       ReasoningEffort `json:"effort,omitempty"`
	Capabilities Capabilities    `json:"capabilities,omitempty"`
	Compat       CompatConfig    `json:"compat,omitempty"`

	// CatalogProvider optionally carries an explicit provider scope hint for
	// offline models.dev capability lookup during validation and client setup.
	// It never alters wire protocol, routing, credentials, or JSON output.
	CatalogProvider string `json:"-"`
}

// String returns a redacted human-readable summary of Config.
func (c Config) String() string {
	return fmt.Sprintf("Config{Protocol:%q, BaseURL:%q, Model:%q, APIKey:%s, Timeout:%s, MaxTokens:%d}",
		c.Protocol, c.BaseURL, c.Model, RedactedValue, c.Timeout, c.MaxTokens)
}

// GoString implements fmt.GoStringer without exposing APIKey.
func (c Config) GoString() string {
	return c.String()
}

// LogValue implements slog.LogValuer so structured logs always redact APIKey.
func (c Config) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("protocol", string(c.Protocol)),
		slog.String("base_url", c.BaseURL),
		slog.String("model", c.Model),
		slog.String("api_key", RedactedValue),
		slog.Duration("timeout", c.Timeout),
		slog.Int("max_tokens", c.MaxTokens),
	)
}

// Validate checks that Config has all required fields and valid values.
// Error messages never contain raw secret values.
func (c Config) Validate() error {
	if err := c.validateBase(); err != nil {
		return err
	}
	effectiveCaps := MergeCapabilities(c.defaultCapabilities(c.Model), c.Capabilities)
	return ValidateEffort(c.Effort, effectiveCaps)
}

func (c Config) defaultCapabilities(model string) Capabilities {
	m := strings.TrimSpace(model)
	if m == "" {
		m = strings.TrimSpace(c.Model)
	}
	return DefaultCapabilitiesFor(ModelLookup{
		Protocol: c.ResolvedProtocol(),
		Provider: c.CatalogProvider,
		BaseURL:  strings.TrimSpace(c.BaseURL),
		Model:    m,
	})
}

func (c Config) validateBase() error {
	proto := Protocol(strings.ToLower(strings.TrimSpace(string(c.Protocol))))
	switch proto {
	case "", ProtocolAuto, ProtocolAnthropic, ProtocolOpenAI, ProtocolOpenAIResponses:
	default:
		return &ConfigError{
			Field:   "protocol",
			Message: fmt.Sprintf("unsupported protocol %q (expected %q, %q, %q, or %q)", c.Protocol, ProtocolAnthropic, ProtocolOpenAI, ProtocolOpenAIResponses, ProtocolAuto),
		}
	}

	baseURL := strings.TrimSpace(c.BaseURL)
	if baseURL == "" {
		return &ConfigError{
			Field:   "base_url",
			Message: "missing model API base URL (set DORO_BASE_URL, provider *_BASE_URL, config base_url, or override)",
		}
	}
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return &ConfigError{
			Field:   "base_url",
			Message: fmt.Sprintf("invalid model API base URL %q (must be an http or https URL with host)", RedactSecrets(baseURL, c.APIKey.Value())),
		}
	}
	if parsed.User != nil {
		return &ConfigError{
			Field:   "base_url",
			Message: "base_url must not embed credentials in URL userinfo; use api_key instead",
		}
	}

	if strings.TrimSpace(c.Model) == "" {
		return &ConfigError{
			Field:   "model",
			Message: "missing model name (set DORO_MODEL, config model, or override)",
		}
	}
	if c.APIKey.IsEmpty() {
		return &ConfigError{
			Field:   "api_key",
			Message: "missing API key (set DORO_API_KEY, provider *_API_KEY, config api_key, or override)",
		}
	}
	if c.MaxTokens < 0 {
		return &ConfigError{
			Field:   "max_tokens",
			Message: fmt.Sprintf("max_tokens must be >= 0, got %d", c.MaxTokens),
		}
	}
	if c.Timeout < 0 {
		return &ConfigError{
			Field:   "timeout",
			Message: fmt.Sprintf("timeout must be >= 0, got %s", c.Timeout),
		}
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
	return nil
}

// ResolvedProtocol returns the concrete wire protocol (ProtocolAnthropic,
// ProtocolOpenAI, or ProtocolOpenAIResponses), applying deterministic
// auto-detection when Protocol is empty or ProtocolAuto.
func (c Config) ResolvedProtocol() Protocol {
	switch Protocol(strings.ToLower(strings.TrimSpace(string(c.Protocol)))) {
	case ProtocolAnthropic:
		return ProtocolAnthropic
	case ProtocolOpenAI:
		return ProtocolOpenAI
	case ProtocolOpenAIResponses:
		return ProtocolOpenAIResponses
	}
	return detectProtocol(c.BaseURL, c.Model)
}

func detectProtocol(baseURL, model string) Protocol {
	if p := detectProtocolStrict(baseURL, model); p != ProtocolAuto {
		return p
	}
	return ProtocolAnthropic
}

func detectProtocolStrict(baseURL, model string) Protocol {
	if u, err := url.Parse(strings.TrimSpace(baseURL)); err == nil {
		p := strings.TrimRight(strings.ToLower(u.Path), "/")
		h := strings.ToLower(u.Hostname())
		if strings.Contains(p, "/messages") || strings.Contains(h, "anthropic") {
			return ProtocolAnthropic
		}
		if strings.HasSuffix(p, "/responses") {
			return ProtocolOpenAIResponses
		}
		if strings.Contains(p, "/chat/completions") || strings.Contains(h, "openai") {
			return ProtocolOpenAI
		}
	}
	m := strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.HasPrefix(m, "claude"):
		return ProtocolAnthropic
	case strings.HasPrefix(m, "gpt-"),
		strings.HasPrefix(m, "o1"),
		strings.HasPrefix(m, "o3"),
		strings.HasPrefix(m, "o4"),
		strings.HasPrefix(m, "chatgpt"),
		strings.HasPrefix(m, "deepseek"):
		return ProtocolOpenAI
	}
	return ProtocolAuto
}

// LoadConfigOptions controls how LoadConfig resolves configuration sources.
type LoadConfigOptions struct {
	// Override takes highest precedence over environment variables and config files.
	Override Config
	// Getenv looks up environment variables; defaults to os.Getenv when nil.
	Getenv func(string) string
	// ConfigPath specifies an explicit JSON config file path. When empty,
	// LoadConfig checks .doro.json in WorkDir and ~/.doro/config.json in HomeDir.
	ConfigPath string
	// WorkDir is the directory checked for .doro.json; defaults to os.Getwd().
	WorkDir string
	// HomeDir is the home directory checked for .doro/config.json; defaults to os.UserHomeDir().
	HomeDir string
	// SkipFiles disables loading any JSON config files when true.
	SkipFiles bool
}

type fileConfig struct {
	Protocol      string          `json:"protocol"`
	BaseURL       string          `json:"base_url"`
	Model         string          `json:"model"`
	APIKey        Secret          `json:"api_key"`
	Timeout       string          `json:"timeout"`
	MaxTokens     int             `json:"max_tokens"`
	Effort        ReasoningEffort `json:"effort"`
	ContextWindow int             `json:"context_window"`
	Capabilities  Capabilities    `json:"capabilities"`
	Compat        CompatConfig    `json:"compat"`
}

// LoadConfig resolves model configuration from explicit overrides, environment
// variables (DORO_* with optional ANTHROPIC_* / OPENAI_* fallbacks), and config
// files (.doro.json / ~/.doro/config.json), then validates the result.
func LoadConfig(opts LoadConfigOptions) (Config, error) {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}

	var cfg Config

	// Layer 1 (lowest precedence): config files.
	if !opts.SkipFiles {
		paths, explicit, err := resolveConfigPaths(opts)
		if err != nil {
			return Config{}, err
		}
		for _, p := range paths {
			fc, found, err := readConfigFile(p)
			if err != nil {
				return Config{}, err
			}
			if !found {
				if explicit {
					return Config{}, &ConfigError{
						Field:   "config_path",
						Message: fmt.Sprintf("config file not found: %s", p),
					}
				}
				continue
			}
			if err := mergeFileConfig(&cfg, fc, p); err != nil {
				return Config{}, err
			}
		}
	}

	// Layer 2: Provider-specific fallback env vars when DORO_* is unset.
	hintProto := resolveProtocolHint(opts.Override, getenv, cfg)
	applyProviderEnvFallback(&cfg, getenv, hintProto)

	// Layer 3: DORO_* environment variables.
	if err := applyDoroEnv(&cfg, getenv); err != nil {
		return Config{}, err
	}

	// Layer 4 (highest precedence): explicit caller overrides.
	if err := applyOverride(&cfg, opts.Override); err != nil {
		return cfg, err
	}

	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func resolveConfigPaths(opts LoadConfigOptions) (paths []string, explicit bool, err error) {
	if strings.TrimSpace(opts.ConfigPath) != "" {
		return []string{strings.TrimSpace(opts.ConfigPath)}, true, nil
	}
	home := opts.HomeDir
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home != "" {
		paths = append(paths, filepath.Join(home, ".doro", "config.json"))
	}
	wd := opts.WorkDir
	if wd == "" {
		wd, _ = os.Getwd()
	}
	if wd != "" {
		paths = append(paths, filepath.Join(wd, ".doro.json"))
	}
	return paths, false, nil
}

func readConfigFile(path string) (fileConfig, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fileConfig{}, false, nil
		}
		return fileConfig{}, false, &ConfigError{
			Field:   "config_path",
			Message: fmt.Sprintf("cannot read config file %s", path),
			Cause:   err,
		}
	}
	var fc fileConfig
	if err := json.Unmarshal(data, &fc); err != nil {
		// Never include raw file contents in error messages because the file may contain an API key.
		return fileConfig{}, true, &ConfigError{
			Field:   "config_path",
			Message: fmt.Sprintf("invalid JSON in config file %s", path),
		}
	}
	return fc, true, nil
}

func mergeFileConfig(dst *Config, fc fileConfig, source string) error {
	if v := strings.TrimSpace(fc.Protocol); v != "" {
		dst.Protocol = Protocol(strings.ToLower(v))
	}
	if v := strings.TrimSpace(fc.BaseURL); v != "" {
		dst.BaseURL = v
	}
	if v := strings.TrimSpace(fc.Model); v != "" {
		dst.Model = v
	}
	if !fc.APIKey.IsEmpty() {
		dst.APIKey = fc.APIKey
	}
	if fc.MaxTokens != 0 {
		dst.MaxTokens = fc.MaxTokens
	}
	if v := NormalizeEffort(string(fc.Effort)); v != "" {
		dst.Effort = v
	}
	fileCaps := fc.Capabilities
	if fc.ContextWindow != 0 {
		if fc.ContextWindow < 0 {
			return &ConfigError{
				Field:   "context_window",
				Message: fmt.Sprintf("invalid context_window %d in %s", fc.ContextWindow, source),
			}
		}
		if fileCaps.ContextWindow == 0 {
			fileCaps.ContextWindow = fc.ContextWindow
		}
	}
	if err := fileCaps.Validate(); err != nil {
		return err
	}
	dst.Capabilities = dst.Capabilities.Merge(fileCaps)
	if err := fc.Compat.Validate(); err != nil {
		return err
	}
	dst.Compat = dst.Compat.Merge(fc.Compat)
	if v := strings.TrimSpace(fc.Timeout); v != "" {
		d, err := parseDuration(v)
		if err != nil {
			return &ConfigError{
				Field:   "timeout",
				Message: fmt.Sprintf("invalid timeout %q in %s", v, source),
			}
		}
		dst.Timeout = d
	}
	return nil
}

func resolveProtocolHint(override Config, getenv func(string) string, fileCfg Config) Protocol {
	if p := Protocol(strings.ToLower(strings.TrimSpace(string(override.Protocol)))); IsKnownWireProtocol(p) {
		return p
	}
	if p := Protocol(strings.ToLower(strings.TrimSpace(getenv("DORO_PROTOCOL")))); IsKnownWireProtocol(p) {
		return p
	}
	if p := detectProtocolStrict(override.BaseURL, override.Model); p != ProtocolAuto {
		return p
	}
	if p := detectProtocolStrict(getenv("DORO_BASE_URL"), getenv("DORO_MODEL")); p != ProtocolAuto {
		return p
	}
	if IsKnownWireProtocol(fileCfg.Protocol) {
		return fileCfg.Protocol
	}
	// Decide from which provider env group is populated.
	hasAnthropic := strings.TrimSpace(getenv("ANTHROPIC_API_KEY")) != "" ||
		strings.TrimSpace(getenv("ANTHROPIC_AUTH_TOKEN")) != "" ||
		strings.TrimSpace(getenv("ANTHROPIC_BASE_URL")) != ""
	hasOpenAI := strings.TrimSpace(getenv("OPENAI_API_KEY")) != "" ||
		strings.TrimSpace(getenv("OPENAI_BASE_URL")) != ""
	if hasOpenAI && !hasAnthropic {
		return ProtocolOpenAI
	}
	if hasAnthropic && !hasOpenAI {
		return ProtocolAnthropic
	}
	if p := detectProtocolStrict(fileCfg.BaseURL, fileCfg.Model); p != ProtocolAuto {
		return p
	}
	return ProtocolAuto
}

func applyProviderEnvFallback(cfg *Config, getenv func(string) string, hint Protocol) {
	applyAnthropic := func() {
		if v := strings.TrimSpace(getenv("ANTHROPIC_BASE_URL")); v != "" {
			cfg.BaseURL = v
		}
		if v := strings.TrimSpace(getenv("ANTHROPIC_MODEL")); v != "" {
			cfg.Model = v
		}
		if v := strings.TrimSpace(getenv("ANTHROPIC_API_KEY")); v != "" {
			cfg.APIKey = NewSecret(v)
		} else if v := strings.TrimSpace(getenv("ANTHROPIC_AUTH_TOKEN")); v != "" {
			cfg.APIKey = NewSecret(v)
		}
		if cfg.Protocol == "" || cfg.Protocol == ProtocolAuto {
			if strings.TrimSpace(getenv("ANTHROPIC_BASE_URL")) != "" ||
				strings.TrimSpace(getenv("ANTHROPIC_API_KEY")) != "" ||
				strings.TrimSpace(getenv("ANTHROPIC_AUTH_TOKEN")) != "" {
				cfg.Protocol = ProtocolAnthropic
			}
		}
	}

	applyOpenAI := func(targetProto Protocol) {
		if v := strings.TrimSpace(getenv("OPENAI_BASE_URL")); v != "" {
			cfg.BaseURL = v
		}
		if v := strings.TrimSpace(getenv("OPENAI_MODEL")); v != "" {
			cfg.Model = v
		}
		if v := strings.TrimSpace(getenv("OPENAI_API_KEY")); v != "" {
			cfg.APIKey = NewSecret(v)
		}
		if cfg.Protocol == "" || cfg.Protocol == ProtocolAuto {
			if strings.TrimSpace(getenv("OPENAI_BASE_URL")) != "" ||
				strings.TrimSpace(getenv("OPENAI_API_KEY")) != "" {
				cfg.Protocol = targetProto
			}
		}
	}

	switch hint {
	case ProtocolOpenAI:
		applyOpenAI(ProtocolOpenAI)
	case ProtocolOpenAIResponses:
		applyOpenAI(ProtocolOpenAIResponses)
	case ProtocolAnthropic:
		applyAnthropic()
	default:
		// If both or neither are set without explicit hint, prefer Anthropic first
		// only if its vars are present, otherwise OpenAI.
		if strings.TrimSpace(getenv("ANTHROPIC_API_KEY")) != "" ||
			strings.TrimSpace(getenv("ANTHROPIC_AUTH_TOKEN")) != "" ||
			strings.TrimSpace(getenv("ANTHROPIC_BASE_URL")) != "" {
			applyAnthropic()
		} else if strings.TrimSpace(getenv("OPENAI_API_KEY")) != "" ||
			strings.TrimSpace(getenv("OPENAI_BASE_URL")) != "" {
			applyOpenAI(ProtocolOpenAI)
		}
	}
}

func applyDoroEnv(cfg *Config, getenv func(string) string) error {
	if v := strings.TrimSpace(getenv("DORO_PROTOCOL")); v != "" {
		cfg.Protocol = Protocol(strings.ToLower(v))
	}
	if v := strings.TrimSpace(getenv("DORO_BASE_URL")); v != "" {
		cfg.BaseURL = v
	}
	if v := strings.TrimSpace(getenv("DORO_MODEL")); v != "" {
		cfg.Model = v
	}
	if v := strings.TrimSpace(getenv("DORO_API_KEY")); v != "" {
		cfg.APIKey = NewSecret(v)
	}
	if v := strings.TrimSpace(getenv("DORO_MAX_TOKENS")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return &ConfigError{
				Field:   "max_tokens",
				Message: fmt.Sprintf("invalid DORO_MAX_TOKENS %q", v),
			}
		}
		cfg.MaxTokens = n
	}
	if v := strings.TrimSpace(getenv("DORO_TIMEOUT")); v != "" {
		d, err := parseDuration(v)
		if err != nil {
			return &ConfigError{
				Field:   "timeout",
				Message: fmt.Sprintf("invalid DORO_TIMEOUT %q", v),
			}
		}
		cfg.Timeout = d
	}
	if v := strings.TrimSpace(getenv("DORO_EFFORT")); v != "" {
		eff, err := ParseReasoningEffort(v)
		if err != nil {
			return err
		}
		cfg.Effort = eff
	}
	if v := strings.TrimSpace(getenv("DORO_CONTEXT_WINDOW")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return &ConfigError{
				Field:   "context_window",
				Message: fmt.Sprintf("invalid DORO_CONTEXT_WINDOW %q", v),
			}
		}
		cfg.Capabilities.ContextWindow = n
	}
	return nil
}

func applyOverride(cfg *Config, ov Config) error {
	if err := ov.Capabilities.Validate(); err != nil {
		return err
	}
	if err := ov.Compat.Validate(); err != nil {
		return err
	}
	if err := ov.Effort.Validate(); err != nil {
		return err
	}
	if v := strings.TrimSpace(string(ov.Protocol)); v != "" {
		cfg.Protocol = Protocol(strings.ToLower(v))
	}
	if v := strings.TrimSpace(ov.BaseURL); v != "" {
		cfg.BaseURL = v
	}
	if v := strings.TrimSpace(ov.Model); v != "" {
		cfg.Model = v
	}
	if !ov.APIKey.IsEmpty() {
		cfg.APIKey = ov.APIKey
	}
	if ov.Timeout != 0 {
		cfg.Timeout = ov.Timeout
	}
	if ov.MaxTokens != 0 {
		cfg.MaxTokens = ov.MaxTokens
	}
	if v := NormalizeEffort(string(ov.Effort)); v != "" {
		cfg.Effort = v
	}
	cfg.Capabilities = cfg.Capabilities.Merge(ov.Capabilities)
	cfg.Compat = cfg.Compat.Merge(ov.Compat)
	return nil
}

func parseDuration(raw string) (time.Duration, error) {
	if secs, err := strconv.Atoi(raw); err == nil {
		return time.Duration(secs) * time.Second, nil
	}
	return time.ParseDuration(raw)
}
