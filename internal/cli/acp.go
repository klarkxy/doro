package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/klarkxy/doro/internal/acp"
	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/catalog"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/npmpkg"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/projectctx"
	"github.com/klarkxy/doro/mode"
)

// modeACP aliases ModeACP for internal callers.
const modeACP = ModeACP

func (a *App) runACP(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv, cleanup, code := a.buildACPServer(ctx, args)
	if cleanup != nil {
		defer cleanup()
	}
	if srv == nil {
		return code
	}

	if err := srv.Serve(ctx, a.stdin(), a.stdout()); err != nil && ctx.Err() == nil {
		fmt.Fprintf(a.stderr(), "acp: %v\n", err)
		return 1
	}
	return 0
}

func (a *App) buildACPServer(ctx context.Context, args []string) (*acp.Server, func(), int) {
	fs := flag.NewFlagSet("acp", flag.ContinueOnError)
	fs.SetOutput(a.stderr())

	common := DefaultCommonFlagsForMode(ModeACP)
	var capsFlag capListFlag
	registerCommonFlags(fs, &common, &capsFlag)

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

	if err := parseFlagsWithLegacyPresetCheck(fs, args, a.stderr(), "acp", false); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil, nil, 0
		}
		return nil, nil, 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(a.stderr(), "acp: unexpected positional arguments: %v\n", fs.Args())
		return nil, nil, 2
	}

	markVisitedCommonFlags(fs, &common)
	capsFlag.ApplyTo(&common)
	if err := common.Validate(ModeACP); err != nil {
		fmt.Fprintf(a.stderr(), "acp: %v\n", err)
		return nil, nil, 2
	}
	if maxTokens < 0 {
		fmt.Fprintf(a.stderr(), "acp: --max-tokens must be >= 0 (got %d)\n", maxTokens)
		return nil, nil, 2
	}
	if contextWindowFlag < 0 {
		fmt.Fprintf(a.stderr(), "acp: --context-window must be >= 0 (got %d)\n", contextWindowFlag)
		return nil, nil, 2
	}
	parsedEffort, err := llm.ParseReasoningEffort(effortFlag)
	if err != nil {
		fmt.Fprintf(a.stderr(), "acp: %v\n", err)
		return nil, nil, 2
	}
	if maxSteps < 0 {
		fmt.Fprintf(a.stderr(), "acp: --max-steps must be >= 0 (got %d)\n", maxSteps)
		return nil, nil, 2
	}
	if maxToolCalls < 0 {
		fmt.Fprintf(a.stderr(), "acp: --max-tool-calls must be >= 0 (got %d)\n", maxToolCalls)
		return nil, nil, 2
	}
	if maxDuration < 0 {
		fmt.Fprintf(a.stderr(), "acp: --max-duration must be >= 0 (got %s)\n", maxDuration)
		return nil, nil, 2
	}
	if maxTokensBudget < 0 {
		fmt.Fprintf(a.stderr(), "acp: --max-tokens-budget must be >= 0 (got %d)\n", maxTokensBudget)
		return nil, nil, 2
	}
	if err := sysPromptFlags.validateSyntax(); err != nil {
		fmt.Fprintf(a.stderr(), "acp: %v\n", err)
		return nil, nil, 2
	}

	if common.ShowConfig {
		eff, err := a.EffectiveConfig(ctx, ModeACP, common)
		if err != nil {
			fmt.Fprintf(a.stderr(), "acp: %v\n", err)
			return nil, nil, 2
		}
		return nil, nil, a.writeEffectiveConfig(eff)
	}

	// 1. Recursion guard runs first so nested startups fail fast on stderr with zero stdout bytes.
	if _, err := CheckNesting(ModeACP, common.AllowNested, a.getenv); err != nil {
		fmt.Fprintf(a.stderr(), "acp: %v\n", err)
		return nil, nil, 2
	}

	// 2. Resolve user-level workspace config (host_caps.acp, workdirs, confine_workdir,
	// guardrails) and pinned <PrimaryWorkDir>/.doro.json when --workdir or user workdirs
	// are set. Pass empty fallbackWD so dynamic-session ACP startups do NOT bake the
	// unrelated process startup directory's .doro.json guardrails into baseGuardrails;
	// each session/new validates and merges its own <cwd>/.doro.json in sessionBuilder.
	explicitCLIWD := common.PrimaryWorkDir("")
	if err := a.applyWorkspaceConfigWithOptions(ModeACP, &common, "", a.LLMClient != nil); err != nil {
		fmt.Fprintf(a.stderr(), "acp: %v\n", err)
		return nil, nil, 2
	}
	if confirmFlag && !common.ApprovalModeSet {
		common.ApprovalMode = approval.ModeMutating
		common.ApprovalModeSet = true
	}
	hostCaps := common.finalizeHostCaps(ModeACP)
	if err := CheckTrustModeWithMCP(ModeACP, common.TrustMode, hostCaps, common.MCPServers); err != nil {
		fmt.Fprintf(a.stderr(), "acp: %v\n", err)
		return nil, nil, 2
	}
	effectiveWD := common.PrimaryWorkDir(a.workDir())

	// 2c. Load and validate any referenced system prompt files after --show-config
	// and recursion/trust guards, before model/server startup.
	resolvedSystemPrompt, err := sysPromptFlags.resolve()
	if err != nil {
		fmt.Fprintf(a.stderr(), "acp: %v\n", err)
		return nil, nil, 2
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
			return nil, nil, 2
		}
		if errors.Is(err, os.ErrNotExist) {
			modelCfg = ModelConfig{}
			if envErr := applyEnvModelConfig(&modelCfg, a.getenv, strings.ToLower(strings.TrimSpace(protocolFlag))); envErr != nil {
				fmt.Fprintf(a.stderr(), "acp: %v\n", envErr)
				return nil, nil, 2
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
		return nil, nil, 2
	}
	if client == nil {
		llmCfg := modelCfg.ToLLMConfig()
		c, err := llm.NewClient(llmCfg)
		if err != nil {
			fmt.Fprintf(a.stderr(), "acp: %v\n", err)
			return nil, nil, 2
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
			return nil, nil, 2
		} else {
			resolvedMaxTokens = resolved.MaxTokens
			resolvedEffort = resolved.Effort
			resolvedCaps = resolved.Capabilities
			resolvedCompat = resolved.Compat
		}
	}

	// 4. Protect explicit --config / DORO_CONFIG path and default cold archive
	// directory (~/.doro/sessions), pin canonical workspace roots when --workdir
	// is configured (so symlink retargeting before VM rebuild cannot switch projects),
	// and wire resolved API key into SecretValues.
	explicitCfgPath := strings.TrimSpace(common.ConfigPath)
	if explicitCfgPath == "" {
		explicitCfgPath = strings.TrimSpace(a.getenv(EnvConfigFile))
	}
	defaultArchiveDir, _ := host.DefaultArchiveDir()

	baseGuardrails := clonePathGuardConfig(common.Guardrails)

	unpinnedWD := common.PrimaryWorkDir("") == ""
	if !unpinnedWD {
		pinnedDirs := resolveCanonicalWorkDirs(common.EffectiveWorkDirs(effectiveWD))
		if len(pinnedDirs) > 0 {
			common.WorkDirs = pinnedDirs
			common.WorkDir = pinnedDirs[0]
			effectiveWD = pinnedDirs[0]
		}
	}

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

	// Pin any configured --npm-lockfile once at ACP startup and defer interactive
	// SeedLockfile approval to each session's VM factory (where the ACP client
	// approval channel is active), while still validating lockfile syntax & policy here.
	if common.NPM.Enabled() {
		if err := PinNPMLockfile(&common.NPM); err != nil {
			fmt.Fprintf(a.stderr(), "acp: %s\n", redactSecretErrorText(err.Error()))
			return nil, nil, 1
		}
	}
	startupCommon := common
	startupCommon.NPM = common.NPM.Clone()
	startupCommon.NPM.SkipLockfileSeed = true

	// Build unified module registry once for validation / shared MCP bridge, and
	// materialize per-session CWD into preset registries when --workdir/workdirs are not pinned.
	buildRes, mount, npmRes, err := a.buildModulesWithNPM(ctx, startupCommon, nil, secretValues...)
	if err != nil {
		fmt.Fprintf(a.stderr(), "acp: %v\n", err)
		return nil, nil, 1
	}

	dynamicSessionWD := unpinnedWD && (!hostCaps.IsEmpty() || mount != nil)
	eff := a.assembleEffectiveConfig(ModeACP, common, hostCaps, buildRes.Modules)
	if !dynamicSessionWD {
		eff.taskIndex = catalog.CapabilitySummaryWithBudget(buildRes.Registry, a.buildSecretScrubber(secretValues...).Redact, eff.MaxSummaryBytes)
	} else {
		eff.taskIndex = "Capabilities vary by workspace. Use help.search(query)."
	}
	if dynamicSessionWD {
		// Each ACP session/new chooses its own cwd; keep WorkDir unset in prompt
		// so the system prompt describes per-session scoping instead of the process startup dir.
		eff.WorkDir = ""
		eff.WorkDirs = nil
	} else if eff.WorkDir == "" {
		eff.WorkDir = effectiveWD
	}

	modeOpts := a.buildModeOptionsWithNPM(common, buildRes, npmRes, secretValues...)
	systemPrompt := a.buildAgentSystemPromptWithConfig(eff, resolvedSystemPrompt, "")
	bootstrapScripts := slices.Clone(buildRes.BootstrapScripts)

	var baseCompactor agent.Compactor = &agent.DevCompactor{
		Thinking: agent.NewThinkingPruner(agent.ThinkingPrunerConfig{}),
	}
	if modelCfg.EnvContextWindowSet && modelCfg.EnvContextWindow == 0 && modelCfg.CLIContextWindow == 0 {
		// Explicit DORO_CONTEXT_WINDOW=0 marks context_window unknown -> skip automatic percentage pruning.
		baseCompactor = nil
	}

	// Track per-session isolated WindowState + validated workspace flags so every
	// ACP session/new owns its own project context, PathGuard, Tracker, Vault,
	// BGProc, and dispatch-time Approval engine (both pinned and unpinned modes).
	var sessionHolders sync.Map // sessionID -> *acpSessionHolder

	pinnedCaps := hostCaps
	baseCommon := common
	baseSecrets := slices.Clone(secretValues)
	baseTaskIndex := eff.taskIndex
	baseModules := slices.Clone(buildRes.Modules)

	sessionSetupFunc := func(_ context.Context, sessionID, cwd string, actionDecider approval.Decider) (*acp.SessionSetup, error) {
		sessCommon := baseCommon
		sessCommon.WorkDirs = slices.Clone(baseCommon.WorkDirs)
		sessCommon.ExtraSecretEnvVars = slices.Clone(baseCommon.ExtraSecretEnvVars)
		sessCommon.Guardrails = clonePathGuardConfig(baseCommon.Guardrails)

		wd := strings.TrimSpace(cwd)
		if unpinnedWD {
			if wd == "" {
				wd = effectiveWD
			}
			sessCommon.WorkDir = wd
			sessCommon.WorkDirs = []string{wd}
			sessCommon.Guardrails = clonePathGuardConfig(baseGuardrails)

			// Enforce workspace <wd>/.doro.json boundaries on EVERY session/new
			// (even when host_caps is empty and mount is nil) and merge custom
			// protected paths.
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
						return nil, acpWorkspaceError(loadErr, "cannot load workspace .doro.json")
					}
					sessCommon.Guardrails.ProtectedPaths = appendUniqueStrings(sessCommon.Guardrails.ProtectedPaths, loaded.workspace.Guardrails.ProtectedPaths...)
					sessCommon.Guardrails.ProtectedWritePaths = appendUniqueStrings(sessCommon.Guardrails.ProtectedWritePaths, loaded.workspace.Guardrails.ProtectedWritePaths...)
				} else if !errors.Is(statErr, os.ErrNotExist) {
					return nil, errors.New("cannot inspect workspace .doro.json")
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
		} else {
			if wd == "" {
				wd = sessCommon.PrimaryWorkDir(effectiveWD)
			}
			pinnedDirs := resolveCanonicalWorkDirs(sessCommon.EffectiveWorkDirs(wd))
			if len(pinnedDirs) > 0 {
				sessCommon.WorkDirs = pinnedDirs
				sessCommon.WorkDir = pinnedDirs[0]
				wd = pinnedDirs[0]
			}
		}

		sessScrubber := a.buildSecretScrubber(baseSecrets...)
		var sessApproval *approval.Engine
		if sessCommon.ApprovalMode != "" && sessCommon.ApprovalMode != approval.ModeYOLO {
			dec := a.ActionDecider
			if dec == nil {
				dec = actionDecider
			}
			sessApproval = &approval.Engine{
				Mode:     sessCommon.ApprovalMode,
				Decider:  dec,
				Redactor: sessScrubber,
			}
		}

		sessApplyOpts := normalizeACPApplyOpts(a.applyOptionsForFlags(sessCommon, baseSecrets), pinnedCaps)
		sessApplyOpts.Approval = sessApproval

		var (
			ws    *hostcap.WindowState
			guard *pathguard.PathGuard
		)
		if !pinnedCaps.IsEmpty() {
			var wsErr error
			ws, wsErr = hostcap.NewWindowState(sessApplyOpts)
			if wsErr != nil {
				return nil, acpWorkspaceError(wsErr, "cannot initialize workspace host capabilities")
			}
			if ws.Vault() != nil && ws.Vault().Scrubber() != nil {
				sessScrubber = ws.Vault().Scrubber()
				if sessApproval != nil {
					sessApproval.Redactor = sessScrubber
				}
			}
			g, gErr := pathguard.NewPathGuard(sessApplyOpts.EffectiveWorkDirs(), sessApplyOpts.ConfineWorkDir, sessApplyOpts.PathGuard)
			if gErr == nil {
				guard = g
			}
		}

		// Build per-session EffectiveConfig and SystemPrompt with #409 projectctx
		// (active root, cascading AGENTS.md, static tooling) + #57 coding workflow.
		sessEff := a.assembleEffectiveConfig(ModeACP, sessCommon, pinnedCaps, baseModules)
		sessEff.taskIndex = baseTaskIndex
		sessEff.WorkDir = wd
		sessEff.WorkDirs = sessCommon.EffectiveWorkDirs(wd)
		sessEff.guardrails = sessCommon.Guardrails
		sessPrompt := a.buildAgentSystemPromptWithConfig(sessEff, resolvedSystemPrompt, "")

		var projCtx *projectctx.Context
		if pinnedCaps.HasFS() && strings.TrimSpace(sessEff.WorkDir) != "" {
			pcWorkDirs := slices.Clone(sessEff.WorkDirs)
			if len(pcWorkDirs) == 0 {
				pcWorkDirs = []string{sessEff.WorkDir}
			}
			projCtx = projectctx.Resolve(projectctx.ResolveOptions{
				ActiveDir:      sessEff.WorkDir,
				WorkDirs:       pcWorkDirs,
				UserConfigDir:  sessEff.userConfigDir,
				HomeDir:        sessEff.homeDir,
				ConfineWorkDir: sessEff.ConfineWorkDir,
				Guard:          guard,
			})
		}

		holder := &acpSessionHolder{
			sessCommon:    sessCommon,
			sessApplyOpts: sessApplyOpts,
			ws:            ws,
			approval:      sessApproval,
		}
		sessionHolders.Store(sessionID, holder)

		return &acp.SessionSetup{
			SystemPrompt:   sessPrompt,
			GetWindowState: holder.Get,
			PathGuard:      guard,
			ProjectCtx:     projCtx,
			Approval:       sessApproval,
			GetApproval:    holder.GetApproval,
			Redactor:       sessScrubber,
			Compactor:      baseCompactor,
			CompactorSet:   true,
			Cleanup: func() error {
				sessionHolders.Delete(sessionID)
				return holder.Close()
			},
		}, nil
	}

	// Build per-VM mode.Options whenever unpinned, host capabilities, or npm are mounted,
	// so BOTH dynamic and pinned modes bind each VM generation to its own WindowState
	// and isolated npm Bridge, and reap bgproc/Vault cleanly on reset, archive, and wake.
	var sessionBuilder func(context.Context, host.VMSpec) (mode.Options, func() error, error)
	if unpinnedWD || !pinnedCaps.IsEmpty() || common.NPM.Enabled() {
		baseOpts := modeOpts
		sharedRegistry := buildRes.Static
		rebuildHostModules := dynamicSessionWD || !pinnedCaps.IsEmpty() || common.NPM.Enabled()
		sessionBuilder = func(buildCtx context.Context, spec host.VMSpec) (mode.Options, func() error, error) {
			var holder *acpSessionHolder
			if raw, ok := sessionHolders.Load(spec.Key.Name); ok {
				holder, _ = raw.(*acpSessionHolder)
			}

			var (
				sessCommon    CommonFlags
				sessApplyOpts hostcap.ApplyOptions
				vmWS          *hostcap.WindowState
				vmApproval    *approval.Engine
			)
			if holder != nil {
				sessCommon = holder.sessCommon
				sessApplyOpts = holder.sessApplyOpts
				vmApproval = holder.GetApproval()
				if !pinnedCaps.IsEmpty() {
					if spec.VMGeneration > 1 {
						// A woken VM generation needs a fresh WindowState so bgproc.Manager
						// (closed on prior VM archive/reset) can launch processes cleanly,
						// and a refreshed approval Engine redactor linked to the new Vault.
						nextOpts := normalizeACPApplyOpts(sessApplyOpts, pinnedCaps)
						nextOpts.WindowState = nil
						nextOpts.VMGeneration = spec.VMGeneration
						freshWS, wsErr := hostcap.NewWindowState(nextOpts)
						if wsErr != nil {
							return mode.Options{}, nil, acpWorkspaceError(wsErr, "cannot initialize workspace host capabilities")
						}
						if vmApproval != nil {
							nextRedactor := vmApproval.Redactor
							if freshWS.Vault() != nil && freshWS.Vault().Scrubber() != nil {
								nextRedactor = freshWS.Vault().Scrubber()
							}
							vmApproval = &approval.Engine{
								Mode:     vmApproval.Mode,
								Decider:  vmApproval.Decider,
								Redactor: nextRedactor,
							}
							freshWS.SetApprovalEngine(vmApproval)
						}
						holder.Swap(freshWS, vmApproval)
						vmWS = freshWS
					} else {
						vmWS = holder.Get()
					}
					if vmWS != nil {
						// Restore logical session CWD and env additions/deletions from
						// host.VMSpec while keeping original authorized workspace roots.
						// Fail explicitly if CWD restoration is rejected so a woken VM
						// never silently switches to a different workspace/directory.
						if spec.CWD != "" && filepath.Clean(spec.CWD) != filepath.Clean(vmWS.CWD()) {
							if _, cdErr := vmWS.CD(buildCtx, spec.CWD); cdErr != nil {
								if spec.VMGeneration > 1 {
									_ = vmWS.CloseResources()
								}
								return mode.Options{}, nil, acpWorkspaceError(cdErr, "cannot restore workspace directory")
							}
						}
						for _, k := range spec.UnsetEnv {
							vmWS.EnvDelete(k)
						}
						if len(spec.Env) > 0 {
							for _, k := range slices.Sorted(maps.Keys(spec.Env)) {
								_ = vmWS.EnvSet(k, spec.Env[k])
							}
						}
					}
					sessApplyOpts.WindowState = vmWS
					sessApplyOpts.Approval = vmApproval
					sessApplyOpts.VMGeneration = spec.VMGeneration
				}
			} else {
				// Fallback if host.Acquire is called outside NewSession.
				wd := strings.TrimSpace(spec.InitialCWD)
				if wd == "" {
					wd = effectiveWD
				}
				sessCommon = baseCommon
				if unpinnedWD {
					sessCommon.WorkDir = wd
					sessCommon.WorkDirs = []string{wd}
					sessCommon.Guardrails = clonePathGuardConfig(baseGuardrails)
				}
				sessApplyOpts = normalizeACPApplyOpts(a.applyOptionsForFlags(sessCommon, baseSecrets), pinnedCaps)
				sessApplyOpts.VMGeneration = spec.VMGeneration
			}

			if !rebuildHostModules {
				opts := baseOpts
				if vmApproval != nil {
					opts = bindACPVMContext(opts, vmApproval)
				}
				var cleanup func() error
				if vmWS != nil {
					wsToClose := vmWS
					cleanup = wsToClose.CloseResources
				}
				return opts, cleanup, nil
			}

			loader, err := mount.Loader(sessCommon.WorkDirs, sessCommon.Guardrails)
			if err != nil {
				return mode.Options{}, nil, acpWorkspaceError(err, "cannot initialize workspace module rules")
			}

			var (
				sessNPMBridge *npmpkg.Bridge
				sessNPMPkgCtx *mode.PackageContext
			)
			if sessCommon.NPM.Enabled() {
				npmScrubber := a.buildSecretScrubberForFlags(sessCommon, baseSecrets...)
				if vmWS != nil && vmWS.Vault() != nil && vmWS.Vault().Scrubber() != nil {
					npmScrubber = vmWS.Vault().Scrubber()
				}
				sessNPMBridge, sessNPMPkgCtx, err = BuildNPMBridge(buildCtx, sessCommon.NPM, NPMBridgeBuildOptions{
					Getenv:   a.getenv,
					Approval: vmApproval,
					Scrubber: npmScrubber,
				})
				if err != nil {
					return mode.Options{}, nil, acpWorkspaceError(err, "cannot initialize workspace npm runtime")
				}
			}
			composedLoader := ComposeSourceLoader(loader, sessNPMBridge)

			perSessRes, buildErr := hostcap.Build(buildCtx, pinnedCaps, sessApplyOpts, composedLoader)
			if buildErr != nil {
				return mode.Options{}, nil, acpWorkspaceError(buildErr, "cannot initialize workspace host capabilities")
			}
			if sessNPMBridge != nil {
				reg := perSessRes.EnsureRegistry(composedLoader)
				if err := npmpkg.RegisterNPMModule(reg, sessNPMBridge); err != nil {
					_ = perSessRes.Close()
					return mode.Options{}, nil, err
				}
				perSessRes.RefreshModules()
			}
			if len(sessCommon.CLI) > 0 {
				if err := addCLIMetadata(perSessRes.Static, sessCommon, a.buildSecretScrubber(baseSecrets...)); err != nil {
					_ = perSessRes.Close()
					return mode.Options{}, nil, err
				}
			}
			if sharedRegistry != nil {
				reg := perSessRes.EnsureRegistry(composedLoader)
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
			opts := perSessRes.ApplyModeOptions(baseOpts)
			opts = ApplyNPMModeOptions(opts, sessNPMBridge, sessNPMPkgCtx)
			if vmApproval != nil {
				opts = bindACPVMContext(opts, vmApproval)
			}
			baseClose := perSessRes.Close
			var cleanup func() error = baseClose
			if vmWS != nil {
				wsToClose := vmWS
				cleanup = func() error {
					return errors.Join(baseClose(), wsToClose.CloseResources())
				}
			}
			return opts, cleanup, nil
		}
	}

	debugRec := a.openDebugRecorder(modeACP, common, effectiveWD)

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
		Compactor:             baseCompactor,
		Confirm:               confirmFlag,
		ApprovalMode:          common.ApprovalMode,
		ActionDecider:         a.ActionDecider,
		PermissionDecider:     a.PermissionDecider,
		SessionSetupFunc:      sessionSetupFunc,
		SessionOptionsBuilder: sessionBuilder,
		ModeOptions:           modeOpts,
		BootstrapScripts:      bootstrapScripts,
		WorkDir:               effectiveWD,
		PinWorkDir:            common.PrimaryWorkDir("") != "",
		Stderr:                a.stderr(),
		DebugRecorder:         debugRec,
	})
	if err != nil {
		debugRec.Close()
		_ = buildRes.Close()
		fmt.Fprintf(a.stderr(), "acp: %v\n", err)
		return nil, nil, 1
	}

	var cleanupOnce sync.Once
	cleanup := func() {
		cleanupOnce.Do(func() {
			_ = srv.Close()
			debugRec.Close()
			_ = buildRes.Close()
		})
	}
	return srv, cleanup, 0
}

// Both session/new and later VM rebuilds can forward builder errors to the
// client. Preserve actionable policy errors without their host path context.
func acpWorkspaceError(err error, fallback string) error {
	for _, public := range []error{
		ErrWorkspaceAllowlistNotAllowed, ErrWorkspaceConfinementNotAllowed,
		ErrWorkspaceHostCapsNotAllowed, ErrWorkspaceTrustEscalationNotAllowed,
		ErrWorkspaceExternalServiceNotAllowed, ErrWorkspaceSecretEnvNotAllowed,
		ErrWorkspaceNPMConfigNotAllowed,
		context.Canceled, context.DeadlineExceeded,
	} {
		if errors.Is(err, public) {
			return public
		}
	}
	return errors.New(fallback)
}

func resolveCanonicalWorkDirs(dirs []string) []string {
	if len(dirs) == 0 {
		return nil
	}
	out := make([]string, 0, len(dirs))
	for _, d := range dirs {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		resolved := host.ResolveWorkspaceDir(d)
		if resolved == "" {
			continue
		}
		if !slices.Contains(out, resolved) {
			out = append(out, resolved)
		}
	}
	return out
}

func normalizeACPApplyOpts(opts hostcap.ApplyOptions, caps hostcap.HostCaps) hostcap.ApplyOptions {
	// Least privilege: never snapshot host os.Environ() into WindowState/Vault
	// when neither env nor exec capability is granted (matches hostcap.Build).
	if opts.InitialEnv == nil && !caps.Env && !caps.Exec {
		opts.InitialEnv = []string{}
	}
	return opts
}

func bindACPVMContext(opts mode.Options, eng *approval.Engine) mode.Options {
	if eng == nil {
		return opts
	}
	prev := opts.WithHostContext
	opts.WithHostContext = func(ctx context.Context) context.Context {
		if prev != nil {
			ctx = prev(ctx)
		}
		if approval.FromContext(ctx) == nil {
			ctx = approval.WithEngine(ctx, eng)
		}
		return ctx
	}
	return opts
}

type acpSessionHolder struct {
	mu            sync.Mutex
	sessCommon    CommonFlags
	sessApplyOpts hostcap.ApplyOptions
	ws            *hostcap.WindowState
	approval      *approval.Engine
}

func (h *acpSessionHolder) Get() *hostcap.WindowState {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	ws := h.ws
	h.mu.Unlock()
	return ws
}

func (h *acpSessionHolder) GetApproval() *approval.Engine {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	eng := h.approval
	h.mu.Unlock()
	return eng
}

func (h *acpSessionHolder) Swap(next *hostcap.WindowState, nextApproval *approval.Engine) {
	if h == nil {
		return
	}
	h.mu.Lock()
	prev := h.ws
	h.ws = next
	if nextApproval != nil {
		h.approval = nextApproval
	}
	h.mu.Unlock()
	if prev != nil && prev != next {
		_ = prev.CloseResources()
	}
}

func (h *acpSessionHolder) Close() error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	ws := h.ws
	h.ws = nil
	h.mu.Unlock()
	if ws != nil {
		return ws.CloseResources()
	}
	return nil
}

func clonePathGuardConfig(cfg pathguard.PathGuardConfig) pathguard.PathGuardConfig {
	return pathguard.PathGuardConfig{
		ProtectedPaths:      slices.Clone(cfg.ProtectedPaths),
		ProtectedWritePaths: slices.Clone(cfg.ProtectedWritePaths),
		AllowedPaths:        slices.Clone(cfg.AllowedPaths),
		HomeDir:             cfg.HomeDir,
		UserConfigDir:       cfg.UserConfigDir,
	}
}
