package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/klarkxy/doro/internal/acp"
	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/preset"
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

	markVisitedCommonFlags(fs, &common)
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

	// 2b. Resolve user-level workspace config (workdirs, confine_workdir, guardrails)
	// and pinned <PrimaryWorkDir>/.doro.json when --workdir or user workdirs are set.
	// Pass empty fallbackWD so dynamic-session ACP startups do NOT bake the unrelated
	// process startup directory's .doro.json guardrails into baseGuardrails; each
	// session/new validates and merges its own <cwd>/.doro.json in sessionBuilder.
	explicitCLIWD := common.PrimaryWorkDir("")
	if err := a.applyWorkspaceConfigWithFallback(ModeAgent, &common, ""); err != nil {
		if a.LLMClient == nil || !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(a.stderr(), "acp: %v\n", err)
			return 2
		}
	}
	effectiveWD := common.PrimaryWorkDir(a.workDir())

	// 2c. Load and validate any referenced system prompt files after --show-config
	// and recursion/trust guards, before model/server startup.
	resolvedSystemPrompt, err := sysPromptFlags.resolve()
	if err != nil {
		fmt.Fprintf(a.stderr(), "acp: %v\n", err)
		return 2
	}

	// 3. Resolve model configuration (or allow injected LLMClient in tests/embedders).
	modelCfg, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		ConfigPath:           common.ConfigPath,
		WorkDir:              explicitCLIWD,
		WorkDirs:             common.EffectiveWorkDirs(""),
		FallbackWorkDir:      effectiveWD,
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

	// 4. Protect explicit --config / DORO_CONFIG path and default cold archive
	// directory (~/.doro/sessions), and wire resolved API key into SecretValues.
	explicitCfgPath := strings.TrimSpace(common.ConfigPath)
	if explicitCfgPath == "" {
		explicitCfgPath = strings.TrimSpace(a.getenv(EnvConfigFile))
	}
	defaultArchiveDir, _ := host.DefaultArchiveDir()

	baseGuardrails := clonePathGuardConfig(common.Guardrails)

	workDirs := common.EffectiveWorkDirs(a.workDir())
	var protectedInternal []string
	if defaultArchiveDir != "" {
		protectedInternal = append(protectedInternal, protectedPathVariants(defaultArchiveDir, workDirs...)...)
	}
	if explicitCfgPath != "" {
		protectedInternal = append(protectedInternal, protectedPathVariants(explicitCfgPath, workDirs...)...)
	}
	if len(protectedInternal) > 0 {
		common.Guardrails.ProtectedPaths = appendUniqueStrings(common.Guardrails.ProtectedPaths, protectedInternal...)
	}

	var secretValues []string
	if strings.TrimSpace(modelCfg.APIKey) != "" {
		secretValues = append(secretValues, modelCfg.APIKey)
	}

	// Build unified module registry once for validation / shared MCP bridge, and
	// materialize per-session CWD into preset registries when --workdir/workdirs are not pinned.
	buildRes, mount, err := a.buildModulesAndMount(ctx, common, nil, secretValues...)
	if err != nil {
		fmt.Fprintf(a.stderr(), "acp: %v\n", err)
		return 1
	}
	defer buildRes.Close()

	dynamicSessionWD := common.PrimaryWorkDir("") == "" && (len(common.Presets) > 0 || mount != nil)
	eff := a.assembleEffectiveConfig(ModeAgent, common, resolvedPresets, buildRes.Modules)
	if !dynamicSessionWD {
		eff.taskIndex = preset.CapabilitySummaryWithBudget(buildRes.Registry, a.buildSecretScrubber(secretValues...).Redact, eff.MaxSummaryBytes)
	} else {
		eff.taskIndex = "Capabilities vary by workspace. Use help.search(query)."
	}
	eff.Mode = modeACP
	if dynamicSessionWD {
		// Each ACP session/new chooses its own cwd; keep WorkDir unset in prompt
		// so the system prompt describes per-session scoping instead of the process startup dir.
		eff.WorkDir = ""
		eff.WorkDirs = nil
	} else if eff.WorkDir == "" {
		eff.WorkDir = effectiveWD
	}

	modeOpts := a.buildModeOptions(common, buildRes.Registry, secretValues...)
	systemPrompt := a.buildAgentSystemPromptWithConfig(eff, resolvedSystemPrompt, "")
	bootstrapScripts := a.presetRegistry().BootstrapScripts(eff.Presets)

	// Build per-session mode.Options so NewSession.Cwd takes effect on presets
	// when --workdir / user workdirs were not explicitly pinned, preserving
	// ConfineWorkDir, guardrails, explicit config/archive protections, SecretValues,
	// and any shared downstream MCP native modules.
	var sessionBuilder func(context.Context, host.VMSpec) (mode.Options, func() error, error)
	if dynamicSessionWD {
		pinnedPresets := append([]string(nil), common.Presets...)
		baseOpts := modeOpts
		baseCommon := common
		baseSecrets := slices.Clone(secretValues)
		sharedRegistry := buildRes.Registry
		sessionBuilder = func(buildCtx context.Context, spec host.VMSpec) (mode.Options, func() error, error) {
			// The workspace config follows session/new, never a later cd().
			wd := strings.TrimSpace(spec.InitialCWD)
			if wd == "" {
				wd = effectiveWD
			}
			sessCommon := baseCommon
			sessCommon.WorkDir = wd
			sessCommon.WorkDirs = []string{wd}
			sessCommon.Guardrails = clonePathGuardConfig(baseGuardrails)

			// Enforce workspace <wd>/.doro.json boundaries and merge its custom
			// protected paths when session/new targets a directory with .doro.json.
			if wd != "" {
				wsFile := filepath.Join(wd, ".doro.json")
				if _, statErr := os.Stat(wsFile); statErr == nil {
					customEnv := a.Getenv != nil
					defaultPath := DefaultConfigPath()
					if customEnv {
						defaultPath = defaultConfigPathForEnv(a.getenv)
					}
					homeDir := homeDirForEnv(a.getenv, customEnv)
					loaded, loadErr := loadConfigFile(wsFile, true, false, defaultPath, homeDir)
					if loadErr != nil {
						return mode.Options{}, nil, acpWorkspaceError(loadErr, "cannot load workspace .doro.json")
					}
					sessCommon.Guardrails.ProtectedPaths = appendUniqueStrings(sessCommon.Guardrails.ProtectedPaths, loaded.workspace.Guardrails.ProtectedPaths...)
					sessCommon.Guardrails.ProtectedWritePaths = appendUniqueStrings(sessCommon.Guardrails.ProtectedWritePaths, loaded.workspace.Guardrails.ProtectedWritePaths...)
				} else if !errors.Is(statErr, os.ErrNotExist) {
					return mode.Options{}, nil, errors.New("cannot inspect workspace .doro.json")
				}
			}

			var sessProtected []string
			if defaultArchiveDir != "" {
				sessProtected = append(sessProtected, protectedPathVariants(defaultArchiveDir, wd)...)
			}
			if explicitCfgPath != "" {
				sessProtected = append(sessProtected, protectedPathVariants(explicitCfgPath, wd)...)
			}
			if len(sessProtected) > 0 {
				sessCommon.Guardrails.ProtectedPaths = appendUniqueStrings(sessCommon.Guardrails.ProtectedPaths, sessProtected...)
			}

			loader, err := mount.Loader(sessCommon.WorkDirs, sessCommon.Guardrails)
			if err != nil {
				return mode.Options{}, nil, acpWorkspaceError(err, "cannot initialize workspace module rules")
			}

			perSessRes, buildErr := a.presetRegistry().Build(buildCtx, pinnedPresets, a.applyOptionsForFlags(sessCommon, baseSecrets), loader)
			if buildErr != nil {
				return mode.Options{}, nil, acpWorkspaceError(buildErr, "cannot initialize workspace presets")
			}
			if len(sessCommon.CLI) > 0 {
				if err := addCLIMetadata(perSessRes.Registry, sessCommon, preset.NewSecretScrubberFromEnv(os.Environ(), baseSecrets...)); err != nil {
					_ = perSessRes.Close()
					return mode.Options{}, nil, err
				}
			}
			if sharedRegistry != nil {
				reg := perSessRes.EnsureRegistry(loader)
				for _, name := range sharedRegistry.ListNative() {
					if _, exists := reg.LookupNative(name); exists {
						continue
					}
					if mod, ok := sharedRegistry.LookupNative(name); ok && mod != nil {
						if rErr := reg.RegisterModule(*mod); rErr != nil {
							_ = perSessRes.Close()
							return mode.Options{}, nil, rErr
						}
					}
				}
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
		BootstrapScripts:      bootstrapScripts,
		WorkDir:               effectiveWD,
		PinWorkDir:            common.PrimaryWorkDir("") != "",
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

// Both session/new and later VM rebuilds can forward builder errors to the
// client. Preserve actionable policy errors without their host path context.
func acpWorkspaceError(err error, fallback string) error {
	for _, public := range []error{
		ErrWorkspaceAllowlistNotAllowed, ErrWorkspaceConfinementNotAllowed,
		context.Canceled, context.DeadlineExceeded,
	} {
		if errors.Is(err, public) {
			return public
		}
	}
	return errors.New(fallback)
}

func clonePathGuardConfig(cfg preset.PathGuardConfig) preset.PathGuardConfig {
	return preset.PathGuardConfig{
		ProtectedPaths:      slices.Clone(cfg.ProtectedPaths),
		ProtectedWritePaths: slices.Clone(cfg.ProtectedWritePaths),
		AllowedPaths:        slices.Clone(cfg.AllowedPaths),
		HomeDir:             cfg.HomeDir,
		UserConfigDir:       cfg.UserConfigDir,
	}
}
