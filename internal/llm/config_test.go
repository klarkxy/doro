package llm

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSecretAndConfigRedaction(t *testing.T) {
	const rawKey = "sk-ant-super-secret-value-987654321"
	sec := NewSecret(rawKey)

	if sec.Value() != rawKey {
		t.Fatalf("Secret.Value() mismatch")
	}
	if sec.String() != RedactedValue {
		t.Fatalf("Secret.String() = %q, want %q", sec.String(), RedactedValue)
	}
	if sec.GoString() != RedactedValue {
		t.Fatalf("Secret.GoString() = %q, want %q", sec.GoString(), RedactedValue)
	}

	jsonSec, err := json.Marshal(sec)
	if err != nil {
		t.Fatalf("json.Marshal(sec): %v", err)
	}
	if strings.Contains(string(jsonSec), rawKey) || string(jsonSec) != `"[REDACTED]"` {
		t.Fatalf("json.Marshal(sec) = %s, leaked or unexpected", string(jsonSec))
	}

	textSec, err := sec.MarshalText()
	if err != nil {
		t.Fatalf("sec.MarshalText(): %v", err)
	}
	if string(textSec) != RedactedValue {
		t.Fatalf("sec.MarshalText() = %q, want %q", string(textSec), RedactedValue)
	}

	cfg := Config{
		Protocol:  ProtocolAnthropic,
		BaseURL:   "https://api.anthropic.com",
		Model:     "claude-sonnet-4-5",
		APIKey:    sec,
		Timeout:   30 * time.Second,
		MaxTokens: 2048,
	}

	outputs := []string{
		cfg.String(),
		cfg.GoString(),
		fmt.Sprintf("%s", cfg),
		fmt.Sprintf("%v", cfg),
		fmt.Sprintf("%+v", cfg),
		fmt.Sprintf("%#v", cfg),
		fmt.Sprintf("%s %v %+v %#v", sec, sec, sec, sec),
	}

	rawJSON, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("json.Marshal(cfg): %v", err)
	}
	outputs = append(outputs, string(rawJSON))

	var slogText bytes.Buffer
	slog.New(slog.NewTextHandler(&slogText, nil)).Info("loaded", "cfg", cfg, "key", sec)
	outputs = append(outputs, slogText.String())

	var slogJSON bytes.Buffer
	slog.New(slog.NewJSONHandler(&slogJSON, nil)).Info("loaded", "cfg", cfg, "key", sec)
	outputs = append(outputs, slogJSON.String())

	for i, out := range outputs {
		if strings.Contains(out, rawKey) {
			t.Fatalf("output #%d leaked raw API key: %s", i, out)
		}
		if !strings.Contains(out, RedactedValue) {
			t.Fatalf("output #%d missing %q marker: %s", i, RedactedValue, out)
		}
	}
}

func TestConfigValidationErrors(t *testing.T) {
	const rawKey = "sk-secret-must-not-appear-in-errors"

	cases := []struct {
		name      string
		cfg       Config
		wantField string
	}{
		{
			name: "missing base_url",
			cfg: Config{
				Model:  "claude-sonnet-4-5",
				APIKey: NewSecret(rawKey),
			},
			wantField: "base_url",
		},
		{
			name: "invalid base_url scheme",
			cfg: Config{
				BaseURL: "ftp://example.com",
				Model:   "claude-sonnet-4-5",
				APIKey:  NewSecret(rawKey),
			},
			wantField: "base_url",
		},
		{
			name: "userinfo in base_url rejected",
			cfg: Config{
				BaseURL: "https://user:" + rawKey + "@example.com",
				Model:   "claude-sonnet-4-5",
				APIKey:  NewSecret(rawKey),
			},
			wantField: "base_url",
		},
		{
			name: "missing model",
			cfg: Config{
				BaseURL: "https://api.anthropic.com",
				APIKey:  NewSecret(rawKey),
			},
			wantField: "model",
		},
		{
			name: "missing api_key",
			cfg: Config{
				BaseURL: "https://api.anthropic.com",
				Model:   "claude-sonnet-4-5",
			},
			wantField: "api_key",
		},
		{
			name: "unsupported protocol",
			cfg: Config{
				Protocol: "gemini-raw",
				BaseURL:  "https://example.com",
				Model:    "m",
				APIKey:   NewSecret(rawKey),
			},
			wantField: "protocol",
		},
		{
			name: "negative max_tokens",
			cfg: Config{
				BaseURL:   "https://example.com",
				Model:     "m",
				APIKey:    NewSecret(rawKey),
				MaxTokens: -1,
			},
			wantField: "max_tokens",
		},
		{
			name: "negative timeout",
			cfg: Config{
				BaseURL: "https://example.com",
				Model:   "m",
				APIKey:  NewSecret(rawKey),
				Timeout: -time.Second,
			},
			wantField: "timeout",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if err == nil {
				t.Fatalf("expected validation error, got nil")
			}
			var cfgErr *ConfigError
			if !errors.As(err, &cfgErr) {
				t.Fatalf("expected *ConfigError, got %T: %v", err, err)
			}
			if cfgErr.Field != tc.wantField {
				t.Fatalf("ConfigError.Field = %q, want %q (err=%v)", cfgErr.Field, tc.wantField, err)
			}
			if ErrorKindOf(err) != ErrKindConfig {
				t.Fatalf("ErrorKindOf(err) = %q, want %q", ErrorKindOf(err), ErrKindConfig)
			}
			if strings.Contains(err.Error(), rawKey) {
				t.Fatalf("validation error leaked secret: %v", err)
			}
		})
	}
}

func TestLoadConfigPrecedenceAndFallbacks(t *testing.T) {
	homeDir := t.TempDir()
	workDir := t.TempDir()

	if err := os.MkdirAll(filepath.Join(homeDir, ".doro"), 0o755); err != nil {
		t.Fatal(err)
	}
	homeCfg := `{"protocol":"openai","base_url":"https://home.example/v1","model":"gpt-4o-mini","api_key":"sk-home-key","timeout":"45s","max_tokens":1000}`
	if err := os.WriteFile(filepath.Join(homeDir, ".doro", "config.json"), []byte(homeCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	workCfg := `{"model":"gpt-4o","max_tokens":2000}`
	if err := os.WriteFile(filepath.Join(workDir, ".doro.json"), []byte(workCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Files only: .doro.json overrides ~/.doro/config.json.
	cfg, err := LoadConfig(LoadConfigOptions{
		HomeDir: homeDir,
		WorkDir: workDir,
		Getenv:  func(string) string { return "" },
	})
	if err != nil {
		t.Fatalf("LoadConfig files: %v", err)
	}
	if cfg.Protocol != ProtocolOpenAI || cfg.BaseURL != "https://home.example/v1" || cfg.Model != "gpt-4o" || cfg.APIKey.Value() != "sk-home-key" || cfg.MaxTokens != 2000 || cfg.Timeout != 45*time.Second {
		t.Fatalf("unexpected file-merged cfg: %+v", cfg)
	}

	// 2. Provider fallback env vars override file config.
	envMap := map[string]string{
		"ANTHROPIC_BASE_URL":   "http://127.0.0.1:3425",
		"ANTHROPIC_AUTH_TOKEN": "sk-ant-fallback-token",
		"ANTHROPIC_MODEL":      "claude-sonnet-4-5",
	}
	cfg, err = LoadConfig(LoadConfigOptions{
		SkipFiles: true,
		Getenv:    func(k string) string { return envMap[k] },
	})
	if err != nil {
		t.Fatalf("LoadConfig anthropic fallback: %v", err)
	}
	if cfg.ResolvedProtocol() != ProtocolAnthropic || cfg.BaseURL != "http://127.0.0.1:3425" || cfg.APIKey.Value() != "sk-ant-fallback-token" || cfg.Model != "claude-sonnet-4-5" {
		t.Fatalf("unexpected anthropic fallback cfg: %+v", cfg)
	}

	// 2b. Ambiguous DORO_BASE_URL + DORO_MODEL still picks up OPENAI_API_KEY fallback.
	oaiFallbackEnv := map[string]string{
		"DORO_BASE_URL":  "http://127.0.0.1:8080",
		"DORO_MODEL":     "custom-local-model",
		"OPENAI_API_KEY": "sk-oai-fallback-only",
	}
	cfg, err = LoadConfig(LoadConfigOptions{
		SkipFiles: true,
		Getenv:    func(k string) string { return oaiFallbackEnv[k] },
	})
	if err != nil {
		t.Fatalf("LoadConfig ambiguous doro + openai fallback: %v", err)
	}
	if cfg.ResolvedProtocol() != ProtocolOpenAI || cfg.APIKey.Value() != "sk-oai-fallback-only" {
		t.Fatalf("unexpected openai fallback cfg: %+v", cfg)
	}

	// 3. DORO_* overrides provider fallbacks and files; Override beats DORO_*.
	envMap["DORO_PROTOCOL"] = "openai"
	envMap["DORO_BASE_URL"] = "https://doro-env.example/v1"
	envMap["DORO_MODEL"] = "gpt-4.1"
	envMap["DORO_API_KEY"] = "sk-doro-env-key"
	envMap["DORO_MAX_TOKENS"] = "4096"
	envMap["DORO_TIMEOUT"] = "90"

	cfg, err = LoadConfig(LoadConfigOptions{
		HomeDir: homeDir,
		WorkDir: workDir,
		Getenv:  func(k string) string { return envMap[k] },
		Override: Config{
			Model: "override-model",
		},
	})
	if err != nil {
		t.Fatalf("LoadConfig full precedence: %v", err)
	}
	if cfg.Protocol != ProtocolOpenAI || cfg.BaseURL != "https://doro-env.example/v1" || cfg.Model != "override-model" || cfg.APIKey.Value() != "sk-doro-env-key" || cfg.MaxTokens != 4096 || cfg.Timeout != 90*time.Second {
		t.Fatalf("unexpected full precedence cfg: %+v", cfg)
	}

	// 4. Malformed JSON config file must not leak any secret embedded in the file.
	badFile := filepath.Join(t.TempDir(), "bad.json")
	const fileSecret = "sk-ant-do-not-leak-from-bad-json"
	if err := os.WriteFile(badFile, []byte(`{"api_key": "`+fileSecret+`", broken`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = LoadConfig(LoadConfigOptions{
		ConfigPath: badFile,
		Getenv:     func(string) string { return "" },
	})
	if err == nil {
		t.Fatalf("expected error for malformed config JSON")
	}
	if strings.Contains(err.Error(), fileSecret) {
		t.Fatalf("malformed config error leaked secret: %v", err)
	}
}

func TestResolvedProtocolAutoDetection(t *testing.T) {
	cases := []struct {
		cfg  Config
		want Protocol
	}{
		{Config{Protocol: ProtocolAnthropic, BaseURL: "https://api.openai.com/v1", Model: "gpt-4o"}, ProtocolAnthropic},
		{Config{Protocol: ProtocolOpenAI, BaseURL: "https://api.anthropic.com", Model: "claude-sonnet-4-5"}, ProtocolOpenAI},
		{Config{Protocol: ProtocolAuto, BaseURL: "http://127.0.0.1:3425/v1/messages", Model: "custom"}, ProtocolAnthropic},
		{Config{Protocol: ProtocolAuto, BaseURL: "http://127.0.0.1:8000/v1/chat/completions", Model: "custom"}, ProtocolOpenAI},
		{Config{BaseURL: "https://api.openai.com/v1", Model: "custom"}, ProtocolOpenAI},
		{Config{BaseURL: "https://api.anthropic.com", Model: "custom"}, ProtocolAnthropic},
		{Config{BaseURL: "http://127.0.0.1:9999", Model: "claude-opus-4-6"}, ProtocolAnthropic},
		{Config{BaseURL: "http://127.0.0.1:9999", Model: "gpt-4.1-mini"}, ProtocolOpenAI},
		{Config{BaseURL: "http://127.0.0.1:9999", Model: "deepseek-chat"}, ProtocolOpenAI},
	}

	for _, tc := range cases {
		if got := tc.cfg.ResolvedProtocol(); got != tc.want {
			t.Errorf("ResolvedProtocol(%+v) = %q, want %q", tc.cfg, got, tc.want)
		}
	}
}
