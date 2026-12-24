package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/klarkxy/doro/internal/acp"
	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/mcpserver"
	"github.com/klarkxy/doro/mode"
)

// modeACP identifies the `doro acp` stdio Agent Client Protocol server mode internally.
const modeACP Mode = "acp"

func (a *App) runACP(args []string) int {
	fs := flag.NewFlagSet("acp", flag.ContinueOnError)
	fs.SetOutput(a.stderr())

	common := DefaultCommonFlagsForMode(ModeAgent)
	var presetsFlag presetListFlag
	registerCommonFlags(fs, &common, &presetsFlag)

	var (
		modelFlag         string
		baseURLFlag       string
		protocolFlag      string
		effortFlag        string
		contextWindowFlag int
		maxTokens         int
		maxSteps          int
		maxToolCalls      int
		maxDuration       time.Duration
		maxTokensBudget   int64
		confirmFlag       bool
		sysPromptFlags    systemPromptFlags
	)
	fs.BoolVar(&common.AllowNested, "allow-nested", false, "explicitly allow starting doro acp when DORO_NESTED=1 is detected")
	fs.StringVar(&common.ConfigPath, "config", "", "path to JSON model configuration file")
	fs.StringVar(&modelFlag, "model", "", "override model name")
	fs.StringVar(&baseURLFlag, "base-url", "", "override model API base URL")
	fs.StringVar(&protocolFlag, "protocol", "", "override model API protocol (anthropic | openai | openai-responses | auto)")
	fs.StringVar(&effortFlag, "effort", "", "override reasoning effort (default | off | minimal | low | medium | high | xhigh)")
	fs.IntVar(&contextWindowFlag, "context-window", 0, "override model context window in tokens")
	fs.IntVar(&maxTokens, "max-tokens", 0, "optional per-step max output tokens")
	fs.IntVar(&maxSteps, "max-steps", DefaultAgentMaxSteps, "maximum model/tool steps per turn (0 = unlimited)")
	fs.IntVar(&maxToolCalls, "max-tool-calls", 0, "optional maximum tool calls per turn (0 = unlimited)")
	fs.DurationVar(&maxDuration, "max-duration", 0, "optional maximum wall-clock duration per turn (0 = unlimited)")
	fs.Int64Var(&maxTokensBudget, "max-tokens-budget", 0, "optional maximum cumulative token budget per turn (0 = unlimited)")
	fs.BoolVar(&confirmFlag, "confirm", false, "require per-call ACP session/request_permission approval before run_code")
	sysPromptFlags.register(fs)

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(a.stderr(), "acp: unexpected positional arguments: %v\n", fs.Args())
		return 2
	}

	common.Presets = presetsFlag.Values()
	if err := common.Validate(ModeAgent); err != nil {
		fmt.Fprintf(a.stderr(), "acp: %v\n", err)
		return 2
	}
	if maxTokens < 0 {
		fmt.Fprintf(a.stderr(), "acp: --max-tokens must be >= 0 (got %d)\n", maxTokens)
		return 2
	}
	if contextWindowFlag < 0 {
		fmt.Fprintf(a.stderr(), "acp: --context-window must be >= 0 (got %d)\n", contextWindowFlag)
		return 2
	}
	parsedEffort, err := llm.ParseReasoningEffort(effortFlag)
	if err != nil {
		fmt.Fprintf(a.stderr(), "acp: %v\n", err)
		return 2
	}
	if maxSteps < 0 {
		fmt.Fprintf(a.stderr(), "acp: --max-steps must be >= 0 (got %d)\n", maxSteps)
		return 2
	}
	if maxToolCalls < 0 {
		fmt.Fprintf(a.stderr(), "acp: --max-tool-calls must be >= 0 (got %d)\n", maxToolCalls)
		return 2
	}
	if maxDuration < 0 {
		fmt.Fprintf(a.stderr(), "acp: --max-duration must be >= 0 (got %s)\n", maxDuration)
		return 2
	}
	if maxTokensBudget < 0 {
		fmt.Fprintf(a.stderr(), "acp: --max-tokens-budget must be >= 0 (got %d)\n", maxTokensBudget)
		return 2
	}
	if err := sysPromptFlags.validateSyntax(); err != nil {
		fmt.Fprintf(a.stderr(), "acp: %v\n", err)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if common.ShowConfig {
		eff, err := a.EffectiveConfig(ctx, ModeAgent, common)
		if err != nil {
			fmt.Fprintf(a.stderr(), "acp: %v\n", err)
			return 2
		}
		eff.Mode = modeACP
		return a.writeEffectiveConfig(eff)
	}

	// 1. Recursion guard runs first so nested startups fail fast on stderr with zero stdout bytes.
	if _, err := CheckNesting(ModeAgent, common.AllowNested, a.getenv); err != nil {
		fmt.Fprintf(a.stderr(), "acp: %v\n", err)
		return 2
	}

	// 2. Validate presets and enforce unified trust-mode guard (v0.1 default YOLO).
	resolvedPresets, err := a.presetRegistry().Resolve(common.Presets)
	if err != nil {
		fmt.Fprintf(a.stderr(), "acp: %v\n", err)
		return 2
	}
	if err := CheckTrustMode(ModeAgent, common.TrustMode, resolvedPresets); err != nil {
		fmt.Fprintf(a.stderr(), "acp: %v\n", err)
		return 2
	}

	// 2b. Load and validate any referenced system prompt files after --show-config
	// and recursion/trust guards, before model/server startup.
	resolvedSystemPrompt, err := sysPromptFlags.resolve()
	if err != nil {
		fmt.Fprintf(a.stderr(), "acp: %v\n", err)
		return 2
	}

	// 3. Resolve model configuration (or allow injected LLMClient in tests/embedders).
	effectiveWD := strings.TrimSpace(common.WorkDir)
	if effectiveWD == "" {
		effectiveWD = a.workDir()
	}
	modelCfg, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		ConfigPath:           common.ConfigPath,
		WorkDir:              effectiveWD,
		Getenv:               a.getenv,
		Protocol:             protocolFlag,
		BaseURL:              baseURLFlag,
		Model:                modelFlag,
		MaxTokens:            maxTokens,
		Effort:               string(parsedEffort),
		ContextWindow:        contextWindowFlag,
		SkipEffortValidation: a.LLMClient != nil,
	})
	if err != nil {
		if a.LLMClient == nil || (!errors.Is(err, ErrModelConfigMissing) && !errors.Is(err, os.ErrNotExist)) {
			fmt.Fprintf(a.stderr(), "acp: %v\n", err)
			return 2
		}
		if errors.Is(err, os.ErrNotExist) {
			modelCfg = ModelConfig{}
			if envErr := applyEnvModelConfig(&modelCfg, a.getenv, strings.ToLower(strings.TrimSpace(protocolFlag))); envErr != nil {
				fmt.Fprintf(a.stderr(), "acp: %v\n", envErr)
				return 2
			}
			if v := strings.ToLower(strings.TrimSpace(protocolFlag)); v != "" {
				modelCfg.Protocol = v
				modelCfg.Provider = v
			}
			if v := strings.TrimSpace(modelFlag); v != "" {
				modelCfg.Model = v
			}
			if v := strings.TrimSpace(baseURLFlag); v != "" {
				modelCfg.BaseURL = v
			}
			if maxTokens > 0 {
				modelCfg.MaxTokens = maxTokens
				modelCfg.CLIMaxTokens = maxTokens
			}
			if parsedEffort != "" {
				modelCfg.Effort = parsedEffort
				modelCfg.CLIEffort = parsedEffort
			}
			if contextWindowFlag > 0 {
				modelCfg.ContextWindow = contextWindowFlag
				modelCfg.CLIContextWindow = contextWindowFlag
			}
		}
		modelCfg.Source = "injected"
	}

	client := a.LLMClient
	modelName := strings.TrimSpace(modelCfg.Model)
	resolvedMaxTokens := modelCfg.MaxTokens
	resolvedEffort := modelCfg.Effort
	var (
		resolvedProto  llm.Protocol
		resolvedCaps   llm.Capabilities
		resolvedCompat llm.CompatConfig
	)
	if resolvedMaxTokens < 0 {
		fmt.Fprintf(a.stderr(), "acp: invalid max_tokens %d (must be >= 0)\n", resolvedMaxTokens)
		return 2
	}
	if client == nil {
		llmCfg := modelCfg.ToLLMConfig()
		c, err := llm.NewClient(llmCfg)
		if err != nil {
			fmt.Fprintf(a.stderr(), "acp: %v\n", err)
			return 2
		}
		client = c
		modelName = llmCfg.Model
		resolvedMaxTokens = llmCfg.MaxTokens
		resolvedEffort = llmCfg.Effort
		resolvedProto = llmCfg.ResolvedProtocol()
		resolvedCaps = llmCfg.Capabilities
		resolvedCompat = llmCfg.Compat
	} else {
		resolvedProto = resolveInjectedHistoryProtocol(client, modelCfg)
		if resolved, err := modelCfg.ResolveForModelWithClient(modelName, client, true); err != nil {
			fmt.Fprintf(a.stderr(), "acp: %v\n", err)
			return 2
		} else {
			resolvedMaxTokens = resolved.MaxTokens
			resolvedEffort = resolved.Effort
			resolvedCaps = resolved.Capabilities
			resolvedCompat = resolved.Compat
		}
	}

	// 4. Build unified module registry once for validation / shared MCP bridge, and
	// materialize per-session CWD into preset registries when --workdir is not pinned.
	buildRes, err := a.buildModules(ctx, common)
	if err != nil {
		fmt.Fprintf(a.stderr(), "acp: %v\n", err)
		return 1
	}
	defer buildRes.Close()

	eff := a.assembleEffectiveConfig(ModeAgent, common, resolvedPresets, buildRes.Modules)
	eff.Mode = modeACP
	dynamicSessionWD := strings.TrimSpace(common.WorkDir) == "" && len(common.Presets) > 0 && len(common.MCPServers) == 0
	if dynamicSessionWD {
		// Each ACP session/new chooses its own cwd; keep WorkDir unset in prompt
		// so the system prompt describes per-session scoping instead of the process startup dir.
		eff.WorkDir = ""
		eff.WorkDirs = nil
	} else if eff.WorkDir == "" {
		eff.WorkDir = effectiveWD
	}

	modeOpts := buildModeOptions(common, buildRes.Registry)
	systemPrompt := a.buildAgentSystemPromptWithConfig(eff, resolvedSystemPrompt, "")

	var loader mode.SourceLoader
	if strings.TrimSpace(common.ModulesDir) != "" {
		loader, err = mcpserver.NewDirSourceLoader(common.ModulesDir)
		if err != nil {
			fmt.Fprintf(a.stderr(), "acp: %v\n", err)
			return 1
		}
	}

	// Build per-session mode.Options so NewSession.Cwd takes effect on presets
	// when --workdir was not explicitly pinned, preserving ConfineWorkDir and guardrails.
	var sessionBuilder func(context.Context, host.VMSpec) (mode.Options, func() error, error)
	if dynamicSessionWD {
		pinnedPresets := append([]string(nil), common.Presets...)
		baseOpts := modeOpts
		baseCommon := common
		sessionBuilder = func(buildCtx context.Context, spec host.VMSpec) (mode.Options, func() error, error) {
			wd := strings.TrimSpace(spec.CWD)
			if wd == "" {
				wd = effectiveWD
			}
			sessCommon := baseCommon
			sessCommon.WorkDir = wd
			sessCommon.WorkDirs = []string{wd}
			perSessRes, buildErr := a.presetRegistry().Build(buildCtx, pinnedPresets, a.applyOptionsForFlags(sessCommon, nil), loader)
			if buildErr != nil {
				return mode.Options{}, nil, buildErr
			}
			opts := baseOpts
			if perSessRes.Registry != nil {
				opts.Modules = perSessRes.Registry
			}
			return opts, perSessRes.Close, nil
		}
	}

	debugRec := a.openDebugRecorder(modeACP, common, effectiveWD)
	defer debugRec.Close()

	var compactor agent.Compactor = agent.NewThinkingPruner(agent.ThinkingPrunerConfig{})
	if modelCfg.EnvContextWindowSet && modelCfg.EnvContextWindow == 0 && modelCfg.CLIContextWindow == 0 {
		// Explicit DORO_CONTEXT_WINDOW=0 marks context_window unknown -> skip automatic percentage pruning.
		compactor = nil
	}

	srv, err := acp.NewServer(acp.Config{
		Version:               a.version(),
		LLMClient:             client,
		Model:                 modelName,
		Protocol:              resolvedProto,
		System:                systemPrompt,
		MaxTokens:             resolvedMaxTokens,
		Effort:                resolvedEffort,
		MaxSteps:              maxSteps,
		MaxToolCalls:          maxToolCalls,
		MaxDuration:           maxDuration,
		MaxTotalTokens:        maxTokensBudget,
		ToolTimeout:           common.Timeout,
		Capabilities:          resolvedCaps,
		Compat:                resolvedCompat,
		Compactor:             compactor,
		Confirm:               confirmFlag,
		PermissionDecider:     a.PermissionDecider,
		SessionOptionsBuilder: sessionBuilder,
		ModeOptions:           modeOpts,
		WorkDir:               effectiveWD,
		Stderr:                a.stderr(),
		DebugRecorder:         debugRec,
	})
	if err != nil {
		fmt.Fprintf(a.stderr(), "acp: %v\n", err)
		return 1
	}
	defer func() { _ = srv.Close() }()

	if err := srv.Serve(ctx, a.stdin(), a.stdout()); err != nil && ctx.Err() == nil {
		fmt.Fprintf(a.stderr(), "acp: %v\n", err)
		return 1
	}
	return 0
}
