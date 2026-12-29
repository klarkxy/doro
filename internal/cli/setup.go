package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/term"

	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/internal/tui"
)

type setupConfigFile struct {
	Protocol string   `json:"protocol"`
	BaseURL  string   `json:"base_url,omitempty"`
	Model    string   `json:"model"`
	Models   []string `json:"models,omitempty"`
	APIKey   string   `json:"api_key"`
}

// shouldRunFirstRunSetup reports whether interactive `doro` should offer the
// first-run model configuration wizard.
func (a *App) shouldRunFirstRunSetup(noSetup bool, explicitConfigPath string) bool {
	if noSetup || a.LLMClient != nil || a.AgentHandler != nil {
		return false
	}
	if strings.TrimSpace(explicitConfigPath) != "" || strings.TrimSpace(a.getenv(EnvConfigFile)) != "" {
		return false
	}
	customEnv := a.Getenv != nil
	if UserDoroConfigPath(a.getenv, customEnv) == "" {
		return false
	}
	if HasExistingUserConfig(a.getenv, customEnv) {
		return false
	}
	if a.ForceSetupPrompt {
		return true
	}
	// Require stdin, stdout, AND stderr to be interactive TTYs because setup prompts
	// are written to stderr; redirected stderr (e.g. `doro 2>err.log`) would otherwise
	// hide prompts and appear hung waiting for input.
	return tui.IsInteractiveIO(a.stdin(), a.stdout()) && tui.IsInteractiveIO(a.stdin(), a.stderr())
}

// runFirstRunSetup interactively guides a first-time user to configure a model
// gateway, model list, and API key (read without terminal echo) and writes the
// result atomically (`0o600`) to user-level `~/.doro/config.json` (NEVER to
// workspace `.doro.json`). Pressing Enter on the first prompt skips setup and
// immediately opens pure JS REPL mode.
//
// Security invariant: the entered API key is written directly to `~/.doro/config.json`
// and returned in ModelConfig.APIKey (`json:"-"`); it is NEVER echoed, printed to
// stdout/stderr, evaluated in JS, recorded in PublicRecord, or written to debuglog.
// readLineUnbuffered reads one line from r byte-by-byte without over-reading
// ahead so subsequent interactive readers (such as tui.Run) never lose buffered
// bytes from piped or test io.Readers.
func readLineUnbuffered(r io.Reader) (string, error) {
	var buf []byte
	var b [1]byte
	for {
		n, err := r.Read(b[:])
		if n > 0 {
			if b[0] == '\n' {
				return string(buf), nil
			}
			buf = append(buf, b[0])
		}
		if err != nil {
			if errors.Is(err, io.EOF) && len(buf) > 0 {
				return string(buf), nil
			}
			return string(buf), err
		}
	}
}

func (a *App) runFirstRunSetup() (ModelConfig, bool, error) {
	in := a.stdin()
	errOut := a.stderr()

	readLine := func(prompt string) (string, error) {
		if _, err := io.WriteString(errOut, prompt); err != nil {
			return "", err
		}
		line, err := readLineUnbuffered(in)
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}
		line = strings.TrimSpace(strings.TrimRight(line, "\r\n"))
		if errors.Is(err, io.EOF) && line == "" {
			return "", io.EOF
		}
		return line, nil
	}

	fmt.Fprintln(errOut, "首次运行 doro：配置模型以启用 Agent（直接回车跳过，进入纯 JS REPL）")

	protoRaw, err := readLine("协议 [anthropic / openai / auto，直接回车跳过]: ")
	if err != nil {
		if errors.Is(err, io.EOF) {
			return ModelConfig{}, false, nil
		}
		return ModelConfig{}, false, err
	}
	proto := strings.ToLower(strings.TrimSpace(protoRaw))
	if proto == "" || proto == "skip" {
		fmt.Fprintln(errOut, "已跳过模型配置，进入纯 JS REPL 窗口。")
		return ModelConfig{}, false, nil
	}
	switch proto {
	case "anthropic", "openai", "auto":
	default:
		return ModelConfig{}, false, fmt.Errorf("unsupported protocol %q (use anthropic, openai, or auto)", proto)
	}

	baseURLPrompt := "模型网关 Base URL（留空使用官方默认地址）: "
	if proto == "auto" {
		baseURLPrompt = "模型网关 Base URL（protocol=auto 时必填，例如 https://gateway.example/v1）: "
	}
	baseURL, err := readLine(baseURLPrompt)
	if err != nil && !errors.Is(err, io.EOF) {
		return ModelConfig{}, false, err
	}
	baseURL = strings.TrimSpace(baseURL)
	if proto == "auto" && baseURL == "" {
		return ModelConfig{}, false, errors.New("protocol \"auto\" requires a non-empty Base URL (no file was written)")
	}

	modelsRaw, err := readLine("模型名称（多个模型用逗号分隔，第一个为默认模型）: ")
	if err != nil && !errors.Is(err, io.EOF) {
		return ModelConfig{}, false, err
	}
	models := parseModelListCSV(modelsRaw)
	if len(models) == 0 {
		switch proto {
		case "openai":
			models = []string{"gpt-4o"}
		case "anthropic":
			models = []string{"claude-sonnet-4-20250514"}
		default:
			return ModelConfig{}, false, errors.New("protocol \"auto\" requires an explicit model name (no file was written)")
		}
	}

	apiKey, err := a.readSetupSecret("API Key（输入不回显，留空跳过）: ", in)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return ModelConfig{}, false, nil
		}
		return ModelConfig{}, false, err
	}
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		fmt.Fprintln(errOut, "未输入 API Key，进入纯 JS REPL 窗口。")
		return ModelConfig{}, false, nil
	}

	cfgPath := UserDoroConfigPath(a.getenv, a.Getenv != nil)
	if cfgPath == "" {
		return ModelConfig{}, false, errors.New("cannot resolve user home/config directory for ~/.doro/config.json; use --config or environment variables instead")
	}

	candidate := ModelConfig{
		Provider: proto,
		Protocol: proto,
		Model:    models[0],
		Models:   models,
		BaseURL:  baseURL,
		APIKey:   apiKey,
		Source:   cfgPath,
	}
	// Validate protocol, base URL, model, and key BEFORE writing ~/.doro/config.json
	// so invalid settings never persist a broken user config file.
	if _, err := llm.NewClient(candidate.ToLLMConfig()); err != nil {
		scrubber := secrets.NewSecretScrubber(apiKey)
		return ModelConfig{}, false, fmt.Errorf("invalid model configuration (not saved): %s", scrubber.RedactOverlapping(err.Error()))
	}

	filePayload := setupConfigFile{
		Protocol: proto,
		BaseURL:  baseURL,
		Model:    models[0],
		Models:   models,
		APIKey:   apiKey,
	}
	if err := writeUserConfigAtomic(cfgPath, filePayload); err != nil {
		return ModelConfig{}, false, err
	}
	fmt.Fprintf(errOut, "已写入用户配置 %s（权限 0600），正在启动窗口...\n", cfgPath)

	return candidate, true, nil
}

func (a *App) readSetupSecret(prompt string, in io.Reader) (string, error) {
	if a.SetupSecretReader != nil {
		return a.SetupSecretReader(prompt)
	}
	errOut := a.stderr()
	if f, ok := in.(*os.File); ok && tui.IsTTYFile(f) {
		fd := int(f.Fd())
		oldState, stateErr := term.GetState(fd)
		if _, err := io.WriteString(errOut, prompt); err != nil {
			return "", err
		}
		// Ensure terminal echo is restored even if SIGINT/SIGTERM arrives while reading the API key.
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
		stopSig := make(chan struct{})
		go func() {
			select {
			case <-sigCh:
				if stateErr == nil && oldState != nil {
					_ = term.Restore(fd, oldState)
				}
				_, _ = io.WriteString(errOut, "\n")
			case <-stopSig:
			}
		}()
		raw, err := term.ReadPassword(fd)
		signal.Stop(sigCh)
		close(stopSig)
		if stateErr == nil && oldState != nil {
			_ = term.Restore(fd, oldState)
		}
		_, _ = io.WriteString(errOut, "\n")
		if err != nil {
			clear(raw)
			return "", err
		}
		secret := string(raw)
		clear(raw)
		return secret, nil
	}
	// Fail closed on non-TTY streams without a protected SetupSecretReader so
	// API keys are never echoed or read in plaintext over pipes (#412).
	return "", fmt.Errorf("%w: first-run API key input requires an interactive terminal (use --config or DORO_API_KEY in non-interactive shells)", secrets.ErrSecretInputUnavailable)
}

func parseModelListCSV(raw string) []string {
	parts := strings.Split(raw, ",")
	var out []string
	seen := make(map[string]bool)
	for _, p := range parts {
		m := strings.TrimSpace(p)
		if m != "" && !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	return out
}

func writeUserConfigAtomic(path string, cfg setupConfigFile) error {
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) {
		return fmt.Errorf("refusing to write user config to non-absolute path %q", path)
	}
	dir := filepath.Dir(clean)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create config directory %q: %w", dir, err)
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".config-*.json.tmp")
	if err != nil {
		return fmt.Errorf("create temp config file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := func() { _ = os.Remove(tmpPath) }

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanupTmp()
		return fmt.Errorf("chmod temp config file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanupTmp()
		return fmt.Errorf("write temp config file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanupTmp()
		return fmt.Errorf("sync temp config file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanupTmp()
		return fmt.Errorf("close temp config file: %w", err)
	}
	if err := os.Rename(tmpPath, clean); err != nil {
		cleanupTmp()
		return fmt.Errorf("install config file %q: %w", clean, err)
	}
	_ = os.Chmod(clean, 0o600)
	return nil
}
