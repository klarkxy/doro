package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	// EnvConfigFile optionally points to a JSON model configuration file.
	EnvConfigFile = "DORO_CONFIG"
)

// ErrModelConfigMissing indicates that required model configuration could not be located.
var ErrModelConfigMissing = errors.New("model configuration not found")

// ModelConfig holds the minimal model connection settings required to start Agent modes.
// APIKey is excluded from JSON serialization and formatted diagnostics to avoid secret leaks.
type ModelConfig struct {
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	BaseURL  string `json:"base_url,omitempty"`
	APIKey   string `json:"-"`
	Source   string `json:"source,omitempty"`
}

// String returns a redacted diagnostic representation that never exposes APIKey.
func (c ModelConfig) String() string {
	keyState := "unset"
	if c.APIKey != "" {
		keyState = "[REDACTED]"
	}
	return fmt.Sprintf("ModelConfig{provider:%q, model:%q, base_url:%q, api_key:%s, source:%q}",
		c.Provider, c.Model, c.BaseURL, keyState, c.Source)
}

type fileModelConfig struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	BaseURL  string `json:"base_url"`
	APIKey   string `json:"api_key"`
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
		return filepath.Join(home, ".config", "doro", "config.json")
	}
	return filepath.Join(".config", "doro", "config.json")
}

// ResolveModelConfig locates model credentials/settings for Agent modes (doro / doro -p).
// Non-agent modes (doro mcp, doro run, doro repl) MUST NOT call this function.
//
// Resolution order:
//  1. Explicit configPath (--config) or DORO_CONFIG file (errors immediately if unreadable or invalid).
//  2. Environment variables (DORO_API_KEY, OPENAI_API_KEY, ANTHROPIC_API_KEY, GEMINI_API_KEY).
//  3. Default user config file (<UserConfigDir>/doro/config.json) when present.
//
// Returned errors never contain API key values and always identify the exact env vars
// and config file path checked.
func ResolveModelConfig(configPath string, getenv func(string) string) (ModelConfig, error) {
	customEnv := getenv != nil
	if getenv == nil {
		getenv = os.Getenv
	}

	explicitPath := strings.TrimSpace(configPath)
	if explicitPath == "" {
		explicitPath = strings.TrimSpace(getenv(EnvConfigFile))
	}

	var cfg ModelConfig
	if explicitPath != "" {
		loaded, err := loadModelConfigFile(explicitPath)
		if err != nil {
			return ModelConfig{}, err
		}
		cfg = loaded
	}

	// Apply environment overrides / discovery.
	applyEnvModelConfig(&cfg, getenv)

	if cfg.APIKey != "" {
		return cfg, nil
	}

	// Fall back to default user config file if no explicit path was set.
	var defaultPath string
	if customEnv {
		defaultPath = defaultConfigPathForEnv(getenv)
	} else {
		defaultPath = DefaultConfigPath()
	}
	if explicitPath == "" {
		if _, err := os.Stat(defaultPath); err == nil {
			loaded, loadErr := loadModelConfigFile(defaultPath)
			if loadErr != nil {
				return ModelConfig{}, loadErr
			}
			cfg = loaded
			applyEnvModelConfig(&cfg, getenv)
			if cfg.APIKey != "" {
				return cfg, nil
			}
		}
	}

	checkedPath := defaultPath
	if explicitPath != "" {
		checkedPath = explicitPath
	}
	return ModelConfig{}, fmt.Errorf(
		"%w: set DORO_API_KEY (or OPENAI_API_KEY / ANTHROPIC_API_KEY / GEMINI_API_KEY) with optional DORO_MODEL / DORO_BASE_URL, or configure api_key in %s (or pass --config <path> / %s)",
		ErrModelConfigMissing, checkedPath, EnvConfigFile,
	)
}

func loadModelConfigFile(path string) (ModelConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return ModelConfig{}, fmt.Errorf("read model config %q: %w", path, err)
	}
	var raw fileModelConfig
	if err := json.Unmarshal(data, &raw); err != nil {
		return ModelConfig{}, fmt.Errorf("parse model config %q: invalid JSON syntax", path)
	}
	return ModelConfig{
		Provider: strings.TrimSpace(raw.Provider),
		Model:    strings.TrimSpace(raw.Model),
		BaseURL:  strings.TrimSpace(raw.BaseURL),
		APIKey:   strings.TrimSpace(raw.APIKey),
		Source:   "file:" + path,
	}, nil
}

func applyEnvModelConfig(cfg *ModelConfig, getenv func(string) string) {
	if v := strings.TrimSpace(getenv("DORO_PROVIDER")); v != "" {
		cfg.Provider = v
	}
	if v := strings.TrimSpace(getenv("DORO_MODEL")); v != "" {
		cfg.Model = v
	}
	if v := strings.TrimSpace(getenv("DORO_BASE_URL")); v != "" {
		cfg.BaseURL = v
	}

	type envKey struct {
		envName  string
		provider string
	}
	candidates := []envKey{
		{envName: "DORO_API_KEY", provider: ""},
		{envName: "OPENAI_API_KEY", provider: "openai"},
		{envName: "ANTHROPIC_API_KEY", provider: "anthropic"},
		{envName: "GEMINI_API_KEY", provider: "gemini"},
	}

	if cfg.APIKey == "" {
		for _, c := range candidates {
			if v := strings.TrimSpace(getenv(c.envName)); v != "" {
				cfg.APIKey = v
				cfg.Source = "env:" + c.envName
				if cfg.Provider == "" && c.provider != "" {
					cfg.Provider = c.provider
				}
				break
			}
		}
	}

	if cfg.Model == "" && cfg.Provider == "openai" {
		if v := strings.TrimSpace(getenv("OPENAI_MODEL")); v != "" {
			cfg.Model = v
		}
	}
	if cfg.BaseURL == "" && cfg.Provider == "openai" {
		if v := strings.TrimSpace(getenv("OPENAI_BASE_URL")); v != "" {
			cfg.BaseURL = v
		}
	}
}
