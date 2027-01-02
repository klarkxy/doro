package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/catalog"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/debuglog"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/mcpbridge"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/internal/subagent"
	"github.com/klarkxy/doro/internal/tui"
	"github.com/klarkxy/doro/internal/window"
	"github.com/klarkxy/doro/mode"
)

// WindowBoundary describes the secret-free capability & resource boundary
// resolved for an interactive window before session acquisition.
type WindowBoundary struct {
	PrimaryWorkDir string
	WorkDirs       []string
	HostCaps       []string
	Capabilities   []string
	TrustMode      bool
	ConfineWorkDir bool
	GuardrailsHash string
	ModulesDir     string
	MCPDigest      string
	NPMDigest      string
	CompatLegacyFS bool
}

func buildWindowBoundary(opts interactiveWindowOptions) WindowBoundary {
	var guardrailsHash string
	prot := normalizeSortedUnique(opts.Common.Guardrails.ProtectedPaths)
	protWrite := normalizeSortedUnique(opts.Common.Guardrails.ProtectedWritePaths)
	allowed := normalizeSortedUnique(opts.Common.Guardrails.AllowedPaths)
	if len(prot) > 0 || len(protWrite) > 0 || len(allowed) > 0 {
		raw, _ := json.Marshal(struct {
			P []string `json:"p,omitempty"`
			W []string `json:"w,omitempty"`
			A []string `json:"a,omitempty"`
		}{P: prot, W: protWrite, A: allowed})
		sum := sha256.Sum256(raw)
		guardrailsHash = hex.EncodeToString(sum[:12])
	}
	var mcpDigest string
	if len(opts.Common.MCPServers) > 0 {
		if specs, err := mcpbridge.ParseMCPServerSpecs(opts.Common.MCPServers); err == nil && len(specs) > 0 {
			slices.SortFunc(specs, func(a, b mcpbridge.MCPServerSpec) int {
				return strings.Compare(a.Name, b.Name)
			})
			raw, _ := json.Marshal(specs)
			sum := sha256.Sum256(raw)
			mcpDigest = hex.EncodeToString(sum[:12])
		} else {
			rawSpecs := normalizeSortedUnique(opts.Common.MCPServers)
			raw, _ := json.Marshal(rawSpecs)
			sum := sha256.Sum256(raw)
			mcpDigest = hex.EncodeToString(sum[:12])
		}
	}
	var npmDigest string
	if opts.Effective.NPM != nil {
		npmDigest = opts.Effective.NPM.BoundaryDigest
	}
	return WindowBoundary{
		PrimaryWorkDir: opts.Effective.WorkDir,
		WorkDirs:       slices.Clone(opts.Effective.WorkDirs),
		HostCaps:       slices.Clone(opts.Effective.HostCaps),
		Capabilities:   slices.Clone(opts.Effective.RegisteredModules),
		TrustMode:      opts.Common.TrustMode,
		ConfineWorkDir: opts.Common.ConfineWorkDir,
		GuardrailsHash: guardrailsHash,
		ModulesDir:     opts.Effective.ModulesDir,
		MCPDigest:      mcpDigest,
		NPMDigest:      npmDigest,
		CompatLegacyFS: opts.Common.CompatLegacyFS,
	}
}

func normalizeSortedUnique(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, raw := range in {
		v := strings.TrimSpace(raw)
		if v == "" {
			continue
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	slices.Sort(out)
	return out
}

// WindowModelChoice describes one host-configured switchable model entry and
// its resolved reasoning-effort capabilities without exposing credentials.
type WindowModelChoice struct {
	ID                string // exact model identifier passed to doro.set({ model })
	Provider          string // explicit provider, route prefix, or protocol
	Model             string // short display model name (after provider/ prefix when present)
	Protocol          llm.Protocol
	SupportsReasoning bool
	AllowedEfforts    []llm.ReasoningEffort
	DefaultEffort     llm.ReasoningEffort
	ContextWindow     int
}

// WindowModelInfo describes the secret-free model catalog and provider metadata
// resolved for an interactive window.
type WindowModelInfo struct {
	Configured bool
	Provider   string
	Protocol   string
	Source     string
	Models     []WindowModelChoice
}

func splitWindowModelRoute(rawModel, defaultProvider string) (provider, shortModel string) {
	id := strings.TrimSpace(rawModel)
	if idx := strings.Index(id, "/"); idx > 0 && idx < len(id)-1 {
		return strings.TrimSpace(id[:idx]), strings.TrimSpace(id[idx+1:])
	}
	return strings.TrimSpace(defaultProvider), id
}

func buildWindowModelInfo(mc ModelConfig, client llm.Client, clientInjected bool, allowedModels []string) WindowModelInfo {
	fixedProto := mc.ToBaseLLMConfig().ResolvedProtocol()
	if client != nil {
		if pp, ok := client.(llm.ProtocolProvider); ok {
			if p := llm.NormalizeProtocol(pp.Protocol()); llm.IsConcreteProtocol(p) {
				fixedProto = p
			}
		}
	}
	defaultProvider := strings.TrimSpace(mc.ExplicitProvider)
	if defaultProvider == "" {
		defaultProvider = strings.TrimSpace(mc.Provider)
	}
	if defaultProvider == "" {
		defaultProvider = string(fixedProto)
	}
	allEfforts := []llm.ReasoningEffort{
		llm.EffortDefault,
		llm.EffortLow,
		llm.EffortMedium,
		llm.EffortHigh,
		llm.EffortXHigh,
	}
	choices := make([]WindowModelChoice, 0, len(allowedModels))
	for _, id := range allowedModels {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		provider, shortName := splitWindowModelRoute(id, defaultProvider)
		choice := WindowModelChoice{
			ID:       id,
			Provider: provider,
			Model:    shortName,
			Protocol: fixedProto,
		}
		if resolved, err := mc.ResolveForModelWithClient(id, client, clientInjected); err == nil {
			choice.Protocol = resolved.Protocol
			choice.DefaultEffort = resolved.Effort
			choice.ContextWindow = resolved.Capabilities.ContextWindow
			// Mirror DoroParticipant.reasoningProtocol() so queued picker validation
			// matches runtime SetReasoningEffort even for injected clients without ProtocolProvider.
			effortProto := resolved.Protocol
			if clientInjected && client != nil {
				if pp, ok := client.(llm.ProtocolProvider); ok {
					effortProto = pp.Protocol()
				} else {
					effortProto = ""
				}
			}
			if resolved.Capabilities.Reasoning.IsSupported() && llm.EffortFieldEnabled(effortProto, resolved.Model, resolved.Compat) {
				var allowed []llm.ReasoningEffort
				for _, e := range allEfforts {
					if llm.ValidateEffortBudget(effortProto, resolved.Model, e, resolved.Capabilities, resolved.MaxTokens) == nil {
						allowed = append(allowed, e)
					}
				}
				if len(allowed) > 0 {
					choice.SupportsReasoning = true
					choice.AllowedEfforts = allowed
				}
			}
		}
		choices = append(choices, choice)
	}
	return WindowModelInfo{
		Configured: len(choices) > 0,
		Provider:   defaultProvider,
		Protocol:   string(fixedProto),
		Source:     strings.TrimSpace(mc.Source),
		Models:     choices,
	}
}

// WindowFrontend attaches an in-process view to a configured interactive
// window. The callback must not use the window after returning. As with the
// terminal, host policy and credentials are resolved before invoking Run.
type WindowFrontend struct {
	Ask                    window.UserAsker
	SecretAsker            func(context.Context, window.UserAskRequest) (string, error)
	SupportsSecretAsk      bool
	View                   window.ViewHost
	Run                    func(context.Context, *window.Window, console.WindowBackend) error
	SessionKey             host.SessionKey
	ArchiveStore           host.ArchiveStore
	PrimaryWorkDir         string
	ResolveSessionKey      func(WindowBoundary) (host.SessionKey, error)
	OnAcquire              func(host.AcquireResult, *host.Manager, *host.SessionControl)
	OnModelInfo            func(WindowModelInfo)
	SubagentApprovalBridge subagent.ApprovalBridge
	OnSubagentEvent        func(subagent.TaskEvent)
	OnSubagentManager      func(*subagent.Manager)
}

type interactiveWindowOptions struct {
	Mode           Mode
	Common         CommonFlags
	Effective      EffectiveConfig
	HasModel       bool
	ModelConfig    ModelConfig
	Confirm        bool
	HistoryPath    string
	SystemPrompt   ResolvedSystemPrompt
	SystemExtra    string
	MaxSteps       int
	MaxToolCalls   int
	MaxDuration    time.Duration
	MaxTotalTokens int64
	ToolTimeout    time.Duration
	ForcePrompt    bool
	ActionDecider  approval.Decider // Optional per-window approval decider override.
	Editor         tui.LineEditor   // Optional terminal adapter for scripted interactive sessions.
	SecretReader   func(context.Context, string) (string, error)
	ArchiveStore   host.ArchiveStore
	SessionKey     host.SessionKey
	InterruptCh    <-chan struct{}
	DebugRecorder  *debuglog.Recorder
	InitialBuild   *hostcap.BuildResult
}

// runInteractiveWindow runs the unified IPython-style scrolling terminal window
// shared by `doro` (both with configured model and pure REPL) and `doro repl`.
func (a *App) runInteractiveWindow(ctx context.Context, opts interactiveWindowOptions) int {
	var (
		initialBuildMu sync.Mutex
		initialBuild   = opts.InitialBuild
	)
	defer func() {
		initialBuildMu.Lock()
		rem := initialBuild
		initialBuild = nil
		initialBuildMu.Unlock()
		if rem != nil {
			_ = rem.Close()
		}
	}()
	var (
		client            llm.Client
		modelName         string
		allowedModels     []string
		maxTokens         int
		rawInitialHistory []llm.Message
		initialHistory    []llm.Message
		secretValues      []string
	)

	if opts.HasModel {
		if strings.TrimSpace(opts.ModelConfig.APIKey) != "" {
			secretValues = append(secretValues, opts.ModelConfig.APIKey)
		}
		client = a.LLMClient
		modelName = strings.TrimSpace(opts.ModelConfig.Model)
		allowedModels = opts.ModelConfig.AllowedModels()
		maxTokens = opts.ModelConfig.MaxTokens

		var historyProto llm.Protocol
		if client == nil {
			// Build shared multi-model client from base (global/env/CLI) config ONLY so
			// initial model's per-model model_options (like max_tokens) never leak into
			// other models after runtime doro.set({ model }). Per-model effort is
			// validated and supplied per request by DoroParticipant.ResolveModel.
			llmCfg := opts.ModelConfig.ToBaseLLMConfig()
			llmCfg.Effort = ""
			mcForCaps := opts.ModelConfig
			fixedProto := llmCfg.ResolvedProtocol()
			c, err := llm.NewClient(llmCfg, llm.WithCapabilitiesResolver(func(m string) llm.Capabilities {
				return mcForCaps.perModelOverlayCapabilitiesForProtocol(fixedProto, m)
			}))
			if err != nil {
				fmt.Fprintf(a.stderr(), "doro: %v\n", err)
				return ExitSyntaxError
			}
			client = c
			modelName = llmCfg.Model
			maxTokens = llmCfg.MaxTokens
			historyProto = llmCfg.ResolvedProtocol()
		} else {
			historyProto = resolveInjectedHistoryProtocol(client, opts.ModelConfig)
		}
		if cs, ok := client.(llm.CompatResolverSetter); ok {
			mcForCompat := opts.ModelConfig
			cs.SetCompatResolver(func(m string) llm.CompatConfig {
				return resolveCompatOverlayForModel(mcForCompat, m)
			})
			if a.LLMClient != nil {
				defer cs.SetCompatResolver(nil)
			}
		}
		if modelName == "" && len(allowedModels) > 0 {
			modelName = allowedModels[0]
		}
		if modelName == "" {
			modelName = "injected"
		}
		if len(allowedModels) == 0 {
			allowedModels = []string{modelName}
		}

		if opts.HistoryPath != "" {
			rawLoaded, err := loadHistoryFile(opts.HistoryPath)
			if err != nil {
				fmt.Fprintf(a.stderr(), "doro: load --history %q: %v\n", opts.HistoryPath, err)
				return ExitSyntaxError
			}
			rawInitialHistory = rawLoaded
			initialHistory = llm.FilterMessagesForProtocol(rawLoaded, historyProto)
		}
	}

	// Keep the real directory selected at startup, including on reset.
	// A symlink used to open the workspace can later point elsewhere.
	dirs := opts.Common.EffectiveWorkDirs(opts.Effective.WorkDir)
	dirsChanged := false
	if a.Frontend != nil && strings.TrimSpace(a.Frontend.PrimaryWorkDir) != "" {
		primary := host.ResolveWorkspaceDir(a.Frontend.PrimaryWorkDir)
		reordered := []string{primary}
		for _, dir := range dirs {
			resolved := host.ResolveWorkspaceDir(dir)
			if resolved != "" && resolved != primary && !slices.Contains(reordered, resolved) {
				reordered = append(reordered, resolved)
			}
		}
		if !slices.Equal(reordered, dirs) {
			dirsChanged = true
		}
		dirs = reordered
	} else {
		for i, dir := range dirs {
			dirs[i] = host.ResolveWorkspaceDir(dir)
		}
	}
	if len(dirs) > 0 {
		opts.Common.WorkDirs = dirs
		opts.Common.WorkDir = dirs[0]
		opts.Effective.WorkDir = dirs[0]
		opts.Effective.WorkDirs = slices.Clone(dirs)
	}
	// If desktop overrode PrimaryWorkDir after CLI pre-built modules (e.g. with
	// confine_workdir enabled), discard the pre-built bundle so generation 1
	// constructs modules with the exact merged workspace directory list.
	if dirsChanged {
		initialBuildMu.Lock()
		if initialBuild != nil {
			_ = initialBuild.Close()
			initialBuild = nil
		}
		initialBuildMu.Unlock()
	}
	resolvedCaps := opts.Common.HostCaps.Normalize()
	workDirs := opts.Common.EffectiveWorkDirs(a.workDir())
	var guard *pathguard.PathGuard
	if len(workDirs) > 0 {
		var guardErr error
		guard, guardErr = pathguard.NewPathGuard(workDirs, opts.Common.ConfineWorkDir, opts.Common.Guardrails)
		if guardErr != nil {
			fmt.Fprintf(a.stderr(), "doro: init path guard: %v\n", guardErr)
			return ExitRuntimeError
		}
	}
	var saveFunc func(context.Context, string, []byte) (string, error)
	if resolvedCaps.HasFSWrite() && opts.Common.TrustMode && guard != nil {
		saveFunc = window.PathGuardedSaveFileFunc(guard)
	}

	lookupEnv := func(key string) (string, bool) {
		val := a.getenv(key)
		return val, val != ""
	}
	interactive := opts.Editor != nil || tui.IsInteractiveIO(a.stdin(), a.stdout())
	noColor := tui.NoColorEnabled(lookupEnv)
	plain := !interactive
	color := !plain && !noColor

	var ui *tui.TUI
	scrubber := a.buildSecretScrubber(secretValues...)

	// Resolve dispatch-time per-action confirmation policy (#411).
	// Trusted local CLI defaults to ModeYOLO; `--confirm` (on TUI) and
	// `--approval mutating|all|readonly` activate per-action dispatch checks.
	effectiveApproval := opts.Common.ApprovalMode
	if !opts.Common.ApprovalModeSet && opts.Confirm && a.Frontend == nil {
		effectiveApproval = approval.ModeMutating
	}
	actionDecider := a.ActionDecider
	if actionDecider == nil && a.Frontend == nil && effectiveApproval != "" && effectiveApproval != approval.ModeYOLO {
		startupDecider := opts.ActionDecider
		if startupDecider == nil && (interactive || opts.ForcePrompt) {
			startupDecider = a.interactiveActionDecider(opts.ForcePrompt, nil)
		}
		actionDecider = console.ActionApprovalHandler(func(dCtx context.Context, act approval.Action) (approval.Reply, error) {
			if ui == nil {
				if startupDecider != nil {
					return startupDecider.DecideAction(dCtx, act)
				}
				return approval.Reply{
					Decision: approval.DenyOnce,
					Reason:   "non-interactive window cannot prompt for action confirmation",
				}, approval.ErrNoChannel
			}
			if !interactive && !opts.ForcePrompt {
				return approval.Reply{
					Decision: approval.DenyOnce,
					Reason:   "non-interactive window cannot prompt for action confirmation",
				}, approval.ErrNoChannel
			}
			return ui.PromptActionApproval(dCtx, act)
		})
	}
	newGenApprovalEngine := func(genScrubber *secrets.SecretScrubber) *approval.Engine {
		if effectiveApproval == "" || effectiveApproval == approval.ModeYOLO {
			return nil
		}
		redactor := genScrubber
		if redactor == nil {
			redactor = scrubber
		}
		return &approval.Engine{
			Mode:     effectiveApproval,
			Decider:  actionDecider,
			Redactor: redactor,
		}
	}

	// Share a per-generation *hostcap.WindowState + *approval.Engine (backed by
	// that generation's Vault().Scrubber() so model keys, seeded env dev secrets,
	// and dynamic user.ask({secret:true}) values are all redacted in approval cards)
	// between hostcap modules and *window.Window, swapping cleanly on session.reset() /
	// HardInterrupt VM rebuilds and closing superseded generations promptly.
	newGenWindowState := func(vmGen int) (*hostcap.WindowState, *approval.Engine, error) {
		wsOpts := a.applyOptionsForFlags(opts.Common, secretValues)
		wsOpts.Approval = nil
		wsOpts.VMGeneration = vmGen
		if !resolvedCaps.Env && !resolvedCaps.Exec {
			wsOpts.InitialEnv = []string{}
		}
		ws, err := hostcap.NewWindowState(wsOpts)
		if err != nil {
			return nil, nil, err
		}
		var genScrubber *secrets.SecretScrubber
		if ws.Vault() != nil {
			genScrubber = ws.Vault().Scrubber()
		}
		eng := newGenApprovalEngine(genScrubber)
		ws.SetApprovalEngine(eng)
		return ws, eng, nil
	}
	var (
		winStateMu     sync.Mutex
		activeWinState *hostcap.WindowState
		activeApproval *approval.Engine
		builtGens      int
	)
	winState, actionEngine, wsErr := newGenWindowState(1)
	if wsErr != nil {
		fmt.Fprintf(a.stderr(), "doro: init window state: %v\n", wsErr)
		return ExitRuntimeError
	}
	activeWinState = winState
	activeApproval = actionEngine
	defer func() {
		winStateMu.Lock()
		cur := activeWinState
		winStateMu.Unlock()
		if cur != nil {
			_ = cur.CloseResources()
		}
	}()

	var (
		bootScriptsMu      sync.Mutex
		latestBootScripts  []string
		initialBootScripts []string
	)
	initialBuildMu.Lock()
	if initialBuild != nil {
		initialBootScripts = slices.Clone(initialBuild.BootstrapScripts)
		latestBootScripts = slices.Clone(initialBuild.BootstrapScripts)
	}
	initialBuildMu.Unlock()

	// When no external MCP servers were pre-connected in initialBuild and host
	// capabilities (or npm) are mounted, rebuild generation 1 against winState so
	// hostcap & npm modules bind directly to winState + genEng.
	if len(opts.Common.MCPServers) == 0 && (!resolvedCaps.IsEmpty() || opts.Common.NPM.Enabled()) {
		initialBuildMu.Lock()
		if initialBuild != nil {
			_ = initialBuild.Close()
			initialBuild = nil
		}
		initialBuildMu.Unlock()
	}

	sessionKey := host.SessionKey{Namespace: "tui", Name: "main"}
	var archiveStore host.ArchiveStore
	if a.Frontend != nil {
		if a.Frontend.Run == nil {
			return ExitSyntaxError
		}
		if a.Frontend.ResolveSessionKey != nil {
			resolvedKey, err := a.Frontend.ResolveSessionKey(buildWindowBoundary(opts))
			if err != nil {
				return ExitRuntimeError
			}
			sessionKey = resolvedKey.Normalize()
		} else if a.Frontend.SessionKey.Name != "" {
			sessionKey = a.Frontend.SessionKey.Normalize()
		} else {
			sessionKey.Namespace = "desktop"
		}
		archiveStore = a.Frontend.ArchiveStore
	} else {
		if opts.SessionKey.Name != "" {
			sessionKey = opts.SessionKey.Normalize()
		}
		if opts.ArchiveStore != nil {
			archiveStore = opts.ArchiveStore
		}
	}
	hbCfg := window.HostBridgeConfig{
		Key:        sessionKey,
		HumanActor: "user",
		BuildModeOptions: func(vmCtx context.Context, spec host.VMSpec) (mode.Options, func() error, error) {
			genCommon := opts.Common
			if spec.InitialCWD != "" && len(genCommon.WorkDirs) == 0 && genCommon.WorkDir == "" {
				genCommon.WorkDir = spec.InitialCWD
			}
			winStateMu.Lock()
			builtGens++
			genNum := builtGens
			genState := activeWinState
			genEng := activeApproval
			winStateMu.Unlock()
			if genNum > 1 {
				fresh, freshEng, err := newGenWindowState(max(spec.VMGeneration, genNum))
				if err != nil {
					return mode.Options{}, nil, err
				}
				genState = fresh
				genEng = freshEng
				winStateMu.Lock()
				activeWinState = fresh
				activeApproval = freshEng
				winStateMu.Unlock()
			}
			if spec.CWD != "" && filepath.Clean(spec.CWD) != filepath.Clean(genState.CWD()) {
				_, _ = genState.CD(vmCtx, spec.CWD)
			}
			for _, k := range spec.UnsetEnv {
				genState.EnvDelete(k)
			}
			if len(spec.Env) > 0 {
				for _, k := range slices.Sorted(maps.Keys(spec.Env)) {
					_ = genState.EnvSet(k, spec.Env[k])
				}
			}
			initialBuildMu.Lock()
			buildRes := initialBuild
			initialBuild = nil
			initialBuildMu.Unlock()
			reusedInitial := buildRes != nil
			var npmAtt npmBuildAttachment
			if buildRes == nil {
				var err error
				buildRes, _, npmAtt, err = a.buildModulesWithNPM(vmCtx, genCommon, func(ao *hostcap.ApplyOptions) {
					ao.WindowState = genState
					ao.Approval = genEng
					ao.VMGeneration = spec.VMGeneration
				}, secretValues...)
				if err != nil {
					if genNum > 1 {
						_ = genState.CloseResources()
					}
					return mode.Options{}, nil, err
				}
			} else if !resolvedCaps.IsEmpty() || genCommon.NPM.Enabled() {
				// Rebuild generation hostcap & npm modules directly against genState + genEng
				// so host.VMSpec.BindWindow installs the windowBinding CWD/env observer
				// (never bypassed by explicit hostcap.WithWindowState), while preserving
				// pre-connected downstream mcp/* bridge modules from initialBuild without
				// reconnecting them.
				noMCPCommon := genCommon
				noMCPCommon.MCPServers = nil
				noMCPCommon.MCPHints = nil
				genRes, _, genNPM, err := a.buildModulesWithNPM(vmCtx, noMCPCommon, func(ao *hostcap.ApplyOptions) {
					ao.WindowState = genState
					ao.Approval = genEng
					ao.VMGeneration = spec.VMGeneration
				}, secretValues...)
				if err != nil {
					_ = buildRes.Close()
					if genNum > 1 {
						_ = genState.CloseResources()
					}
					return mode.Options{}, nil, err
				}
				npmAtt = genNPM
				if buildRes.Static != nil {
					reg := genRes.EnsureRegistry(nil)
					for _, name := range buildRes.Static.ListNative() {
						if _, exists := reg.LookupNative(name); exists {
							continue
						}
						if mod, ok := buildRes.Static.LookupNative(name); ok && mod != nil {
							if rErr := reg.RegisterModule(*mod); rErr != nil {
								_ = genRes.Close()
								_ = buildRes.Close()
								if genNum > 1 {
									_ = genState.CloseResources()
								}
								return mode.Options{}, nil, rErr
							}
						}
					}
					genRes.RefreshModules()
				}
				genRes.AddCleanup(buildRes.Close)
				buildRes = genRes
			}
			if buildRes != nil && len(buildRes.BootstrapScripts) > 0 {
				bootScriptsMu.Lock()
				latestBootScripts = slices.Clone(buildRes.BootstrapScripts)
				bootScriptsMu.Unlock()
			}
			mOpts := a.buildModeOptionsWithNPM(genCommon, buildRes, npmAtt, secretValues...)
			// When no hostcap modules are mounted, attach this generation's WindowState
			// so HostBridge tracks the live per-generation Vault across session.reset().
			// When hostcap modules ARE mounted, never inject explicit WindowState here so
			// host.VMSpec.BindWindow installs its windowBinding CWD/env observer cleanly.
			// Always install genEng as the VM base fallback approval engine (preserving any
			// foreground event-wrapped engine already on hCtx) so background timers and
			// pre-connected downstream MCP bridges cannot bypass --confirm / --approval.
			if resolvedCaps.IsEmpty() || genEng != nil {
				prev := mOpts.WithHostContext
				attachExplicitWS := resolvedCaps.IsEmpty()
				mOpts.WithHostContext = func(hCtx context.Context) context.Context {
					if prev != nil {
						hCtx = prev(hCtx)
					}
					if attachExplicitWS {
						hCtx = hostcap.WithWindowState(hCtx, genState)
					}
					if genEng != nil && approval.FromContext(hCtx) == nil {
						hCtx = approval.WithEngine(hCtx, genEng)
					}
					return hCtx
				}
			}
			_ = reusedInitial
			// Always close this generation's WindowState (bgproc + zeroed Vault)
			// when its VM tears down (including gen 1 on session.reset/HardInterrupt).
			baseClose := buildRes.Close
			genClose := genState.CloseResources
			closeFn := func() error {
				return errors.Join(baseClose(), genClose())
			}
			return mOpts, closeFn, nil
		},
	}

	var subagentApproval subagent.ApprovalBridge
	if a.Frontend != nil && a.Frontend.SubagentApprovalBridge != nil {
		subagentApproval = a.Frontend.SubagentApprovalBridge
	} else if a.Frontend == nil {
		subagentApproval = subagent.ApprovalBridgeFunc(func(dCtx context.Context, req subagent.TaskApprovalRequest) (approval.Reply, error) {
			if ui == nil || (!interactive && !opts.ForcePrompt) {
				return approval.Reply{
					Decision: approval.DenyOnce,
					Reason:   approval.ErrNoChannel.Error(),
				}, approval.ErrNoChannel
			}
			return ui.PromptTaskApproval(dCtx, req)
		})
	}
	var onSubagentEv func(subagent.TaskEvent)
	if a.Frontend != nil {
		onSubagentEv = a.Frontend.OnSubagentEvent
	}
	var subModelResolver subagent.ModelResolver
	if opts.HasModel && client != nil {
		defaultSubModel := modelName
		allowedSubModels := slices.Clone(allowedModels)
		baseSubSys := strings.TrimSpace(a.buildAgentSystemPromptWithConfig(opts.Effective, opts.SystemPrompt, opts.SystemExtra))
		subModelResolver = func(requestedModel string) (llm.Client, string, string, error) {
			target := strings.TrimSpace(requestedModel)
			if target == "" {
				target = defaultSubModel
			}
			if len(allowedSubModels) > 0 && !slices.Contains(allowedSubModels, target) {
				return nil, "", "", fmt.Errorf("%w: model %q is not in window allowlist %v", subagent.ErrEscalationDenied, target, allowedSubModels)
			}
			sys := "You are an isolated subagent running in an independent JavaScript VM. Complete the assigned task concisely using only run_code."
			if baseSubSys != "" {
				sys = baseSubSys + "\n\n" + sys
			}
			return client, target, sys, nil
		}
	}
	var parentApprovalMode approval.Mode
	winStateMu.Lock()
	if activeApproval != nil {
		parentApprovalMode = activeApproval.Mode
	}
	winStateMu.Unlock()
	subBridge, subErr := window.AttachSubagentToHostBridge(&hbCfg, window.SubagentBridgeConfig{
		ParentSessionID:    sessionKey.String(),
		Dispatcher:         "user",
		WorkDir:            opts.Effective.WorkDir,
		WorkDirs:           dirs,
		ConfineWorkDir:     opts.Common.ConfineWorkDir,
		ParentHostCaps:     resolvedCaps,
		ParentApprovalMode: parentApprovalMode,
		PathGuard:          opts.Common.Guardrails,
		Scrubber:           scrubber,
		ScrubberFunc: func() *secrets.SecretScrubber {
			winStateMu.Lock()
			st := activeWinState
			winStateMu.Unlock()
			if st != nil {
				if sc := st.Secrets(); sc != nil {
					return sc
				}
			}
			return scrubber
		},
		EnableScopedWrites: true,
		ApprovalBridge:     subagentApproval,
		AllowNested:        opts.Common.AllowNested,
		Getenv:             a.getenv,
		ModelResolver:      subModelResolver,
		OnTaskEvent:        onSubagentEv,
	})
	if subErr != nil {
		fmt.Fprintf(a.stderr(), "doro: init subagent bridge: %v\n", subErr)
		return ExitRuntimeError
	}
	defer func() { _ = subBridge.Close() }()

	bridge := window.NewHostBridgeWithConfig(hbCfg)

	mgr, err := host.NewManager(host.Config{
		DisableReaper: true,
		VMFactory:     bridge.VMFactory(),
		ArchiveStore:  archiveStore,
		DefaultCWD:    opts.Effective.WorkDir,
		RestorePolicy: &host.RestorePolicy{
			ExpectedNamespace: sessionKey.Namespace,
			FallbackCWD:       opts.Effective.WorkDir,
			PathGuard:         guard,
			Redactor:          scrubber,
			DiscardEnv:        !resolvedCaps.Env,
		},
	})
	if err != nil {
		fmt.Fprintf(a.stderr(), "doro: init host manager: %v\n", err)
		return ExitRuntimeError
	}
	defer func() { _ = mgr.Close() }()

	acqRes, err := mgr.Acquire(ctx, sessionKey, host.AcquireOptions{CWD: opts.Effective.WorkDir})
	if err != nil {
		fmt.Fprintf(a.stderr(), "doro: acquire window session: %v\n", err)
		return ExitRuntimeError
	}

	onSessionReady := func(readyCtx context.Context, sess *mode.Session) error {
		bootScriptsMu.Lock()
		scripts := slices.Clone(latestBootScripts)
		bootScriptsMu.Unlock()
		if len(scripts) == 0 {
			scripts = slices.Clone(initialBootScripts)
		}
		if len(scripts) == 0 {
			if script := hostcap.GlobalsBootstrapJS(resolvedCaps, false); script != "" {
				scripts = []string{script}
			}
		}
		if len(scripts) == 0 {
			return nil
		}
		return makeBootstrapSessionHook(scripts)(readyCtx, sess)
	}

	// Single shared *console.Renderer passed to BOTH *window.Window and *tui.TUI so
	// `session.set({ fold, result_fold, agent_code_fold, color })` updates both
	// terminal scrollback and Agent context identically.
	sharedRenderer := console.NewRenderer(a.stdout(), console.RenderConfig{
		Color:      color,
		HumanActor: "user",
	})

	userAsker := func(askCtx context.Context, req window.UserAskRequest) (window.UserAskReply, error) {
		if ui == nil {
			return window.UserAskReply{}, window.ErrUnattended
		}
		raw, cls, err := ui.PromptAnswer(askCtx, req.FromActor, req.FloorDepth, req.Question, req.Secret)
		if err != nil {
			return window.UserAskReply{}, err
		}
		reply := window.UserAskReply{RawInput: raw, EvaluateAsJS: true}
		if cls.Kind == console.InputCommentOnly {
			reply.CommentText = &cls.CommentText
		}
		return reply, nil
	}
	var (
		secretAsker       func(context.Context, window.UserAskRequest) (string, error)
		supportsSecretAsk bool
	)
	if a.Frontend == nil {
		supportsSecretAsk = true
		secretAsker = func(askCtx context.Context, req window.UserAskRequest) (string, error) {
			if ui == nil {
				return "", secrets.ErrSecretInputUnavailable
			}
			return ui.PromptSecret(askCtx, req.FromActor, req.FloorDepth, req.Question)
		}
	}

	var viewHost window.ViewHost
	if a.Frontend != nil {
		userAsker = a.Frontend.Ask
		secretAsker = a.Frontend.SecretAsker
		supportsSecretAsk = a.Frontend.SupportsSecretAsk
		viewHost = a.Frontend.View
		sharedRenderer = console.NewRenderer(nil, console.RenderConfig{HumanActor: "user"})
	} else {
		var promptLine func(context.Context, string) (string, error)
		if interactive || opts.ForcePrompt {
			promptLine = func(pCtx context.Context, prompt string) (string, error) {
				if ui == nil {
					return "", window.ErrViewInteractiveUnsupported
				}
				return ui.PromptViewLine(pCtx, prompt)
			}
		}
		viewHost = window.NewTerminalViewHost(window.TerminalViewHostConfig{
			Renderer:   sharedRenderer,
			PromptLine: promptLine,
		})
	}

	var doroCfg *window.DoroConfig
	if opts.HasModel && client != nil {
		decider := a.PermissionDecider
		if decider == nil && a.Frontend != nil {
			decider = agent.PermissionDeciderFunc(func(context.Context, agent.PermissionRequest) (agent.PermissionReply, error) {
				return agent.PermissionReply{Decision: agent.PermissionDeny, Reason: "no permission handler"}, nil
			})
		}
		if decider == nil && opts.Confirm {
			decider = agent.PermissionDeciderFunc(func(pCtx context.Context, req agent.PermissionRequest) (agent.PermissionReply, error) {
				if ui == nil || (!interactive && !opts.ForcePrompt) {
					return agent.PermissionReply{
						Decision: agent.PermissionDeny,
						Reason:   "non-interactive window cannot prompt for y/n confirmation",
					}, nil
				}
				question := fmt.Sprintf("Allow run_code? [y/N]\n%s", strings.TrimSpace(req.Code))
				ans, err := ui.PromptConfirmation(pCtx, question)
				if err != nil {
					if errors.Is(err, console.ErrInterrupted) || errors.Is(err, context.Canceled) {
						return agent.PermissionReply{Decision: agent.PermissionDeny, Reason: "interrupted"}, err
					}
					return agent.PermissionReply{Decision: agent.PermissionDeny, Reason: err.Error()}, nil
				}
				ans = strings.ToLower(strings.TrimSpace(ans))
				if ans == "y" || ans == "yes" {
					return agent.PermissionReply{Decision: agent.PermissionAllow, Reason: "approved-once"}, nil
				}
				return agent.PermissionReply{Decision: agent.PermissionDeny, Reason: "denied by user"}, nil
			})
		}

		systemPrompt := a.buildAgentSystemPromptWithConfig(opts.Effective, opts.SystemPrompt, opts.SystemExtra)
		mcCopy := opts.ModelConfig
		var defaultCompactor agent.Compactor = agent.NewThinkingPruner(agent.ThinkingPrunerConfig{})
		if mcCopy.EnvContextWindowSet && mcCopy.EnvContextWindow == 0 && mcCopy.CLIContextWindow == 0 {
			// Explicit DORO_CONTEXT_WINDOW=0 marks context_window unknown -> skip automatic percentage pruning.
			defaultCompactor = nil
		}
		doroCfg = &window.DoroConfig{
			Name:               "doro",
			Client:             client,
			Model:              modelName,
			AllowedModels:      allowedModels,
			System:             systemPrompt,
			InitialHistory:     initialHistory,
			MaxTokens:          maxTokens,
			Effort:             mcCopy.Effort,
			Capabilities:       mcCopy.Capabilities,
			MaxSteps:           opts.MaxSteps,
			MaxToolCalls:       opts.MaxToolCalls,
			MaxDuration:        opts.MaxDuration,
			MaxTotalTokens:     opts.MaxTotalTokens,
			ToolTimeout:        opts.ToolTimeout,
			DisableToolTimeout: opts.ToolTimeout == 0,
			Compactor:          defaultCompactor,
			PermissionDecider:  decider,
			ResolveModel: func(targetModel string) (window.ResolvedModelProfile, error) {
				resolved, err := mcCopy.ResolveForModelWithClient(targetModel, client, a.LLMClient != nil)
				if err != nil {
					return window.ResolvedModelProfile{}, err
				}
				return window.ResolvedModelProfile{
					Model:        resolved.Model,
					MaxTokens:    resolved.MaxTokens,
					Effort:       resolved.Effort,
					Capabilities: resolved.Capabilities,
					Compat:       resolved.Compat,
				}, nil
			},
		}
	}

	if a.Frontend != nil && a.Frontend.OnModelInfo != nil {
		if opts.HasModel && client != nil {
			a.Frontend.OnModelInfo(buildWindowModelInfo(opts.ModelConfig, client, a.LLMClient != nil, allowedModels))
		} else {
			a.Frontend.OnModelInfo(WindowModelInfo{Configured: false})
		}
	}

	ctrl := mgr.SessionControl(sessionKey)
	win, err := window.New(window.Config{
		HumanActor:         "user",
		UserAsker:          userAsker,
		SecretAsker:        secretAsker,
		SupportsSecretAsk:  supportsSecretAsk,
		ViewHost:           viewHost,
		Agent:              doroCfg,
		Renderer:           sharedRenderer,
		WorkDir:            opts.Effective.WorkDir,
		WorkDirs:           dirs,
		ConfineWorkDir:     opts.Common.ConfineWorkDir,
		HostCaps:           opts.Effective.HostCaps,
		RegisteredModules:  opts.Effective.RegisteredModules,
		TrustMode:          opts.Common.TrustMode,
		PathGuard:          guard,
		WindowState:        winState,
		Approval:           actionEngine,
		HostBridge:         bridge,
		HostSessionControl: ctrl,
		SaveFileFunc:       saveFunc,
		OnSessionReady:     onSessionReady,
		SubagentBridge:     subBridge,
	})
	if err != nil {
		fmt.Fprintf(a.stderr(), "doro: init window: %v\n", err)
		return ExitRuntimeError
	}
	defer func() { _ = win.Close() }()

	// Wrap win for human-turn timeout enforcement on pure JS windows (both `doro repl`
	// and unconfigured `doro`), active per-generation WindowState/Approval binding,
	// and debuglog recording without ever logging API keys.
	backend := &cliWindowBackend{
		win:               win,
		turnTimeout:       opts.Common.Timeout,
		applyHumanTimeout: (!opts.HasModel || opts.Mode == ModeREPL) && opts.Common.Timeout > 0,
		debugRec:          opts.DebugRecorder,
		getActiveState: func() (*hostcap.WindowState, *approval.Engine) {
			winStateMu.Lock()
			defer winStateMu.Unlock()
			return activeWinState, activeApproval
		},
	}

	var runErr error
	if a.Frontend != nil {
		if a.Frontend.OnSubagentManager != nil {
			a.Frontend.OnSubagentManager(subBridge.Manager())
		}
		if a.Frontend.OnAcquire != nil {
			a.Frontend.OnAcquire(acqRes, mgr, ctrl)
		}
		runErr = a.Frontend.Run(ctx, win, backend)
	} else {
		showPrompt := interactive || opts.ForcePrompt
		var startupNotices []string
		if acqRes.WokeFromArchive {
			if msg := tui.FormatReconcileReport(acqRes.Reconcile); msg != "" {
				startupNotices = append(startupNotices, msg)
			} else if strings.TrimSpace(acqRes.Notice) != "" {
				startupNotices = append(startupNotices, acqRes.Notice)
			}
		}
		tuiCfg := tui.Config{
			Backend:      backend,
			HasModel:     doroCfg != nil,
			Editor:       opts.Editor,
			Actor:        "user",
			Stdin:        a.stdin(),
			Stdout:       a.stdout(),
			Stderr:       a.stderr(),
			InterruptCh:  opts.InterruptCh,
			PlainMode:    plain,
			ShowPrompt:   &showPrompt,
			LookupEnv:    lookupEnv,
			Renderer:     sharedRenderer,
			SecretReader: opts.SecretReader,
			DiffProvider: func() []filediff.FileDiff {
				winStateMu.Lock()
				cur := activeWinState
				winStateMu.Unlock()
				if cur == nil {
					return nil
				}
				return cur.Tracker().ListChanges()
			},
			UndoHandler: func(uCtx context.Context, rawPath string) (string, error) {
				if !resolvedCaps.HasFSWrite() {
					return "", window.ErrSaveNotPermitted
				}
				winStateMu.Lock()
				curWS := activeWinState
				curEng := activeApproval
				winStateMu.Unlock()
				if curWS == nil || curWS.Tracker() == nil {
					return "", filediff.ErrUndoNotTracked
				}
				return performTUIUndo(uCtx, curWS, curEng, guard, rawPath)
			},
			StartupNotices: startupNotices,
		}
		ui = tui.New(tuiCfg)
		ui.SetSubagentManager(subBridge.Manager())
		defer func() {
			ui.SetSubagentManager(nil)
			_ = ui.Close()
		}()

		runErr = ui.Run(ctx)
	}

	if opts.HasModel && opts.HistoryPath != "" && win.Doro() != nil {
		toSave := mergePreservedHistoryPrefix(rawInitialHistory, win.Doro().History())
		if saveErr := saveHistoryFile(opts.HistoryPath, toSave); saveErr != nil {
			fmt.Fprintf(a.stderr(), "doro: save --history %q: %v\n", opts.HistoryPath, saveErr)
			return ExitRuntimeError
		}
	}

	if runErr != nil {
		fmt.Fprintf(a.stderr(), "doro: %v\n", runErr)
		return ExitRuntimeError
	}
	if ui != nil && ui.Exited() {
		return ui.LastExitCode()
	}
	return ExitOK
}

type cliWindowBackend struct {
	win               *window.Window
	turnTimeout       time.Duration
	applyHumanTimeout bool
	debugRec          *debuglog.Recorder
	getActiveState    func() (*hostcap.WindowState, *approval.Engine)
}

func (b *cliWindowBackend) ListFileDiffs() []filediff.FileDiff {
	if b == nil || b.getActiveState == nil {
		return nil
	}
	ws, _ := b.getActiveState()
	if ws == nil || ws.Tracker() == nil {
		return nil
	}
	return ws.Tracker().ListChanges()
}

func (b *cliWindowBackend) ListFileDiffMetadata() []filediff.FileDiff {
	if b == nil || b.getActiveState == nil {
		return nil
	}
	ws, _ := b.getActiveState()
	if ws == nil || ws.Tracker() == nil {
		return nil
	}
	return ws.Tracker().ListChangesMetadata()
}

func (b *cliWindowBackend) DiffAbsPath(id string) (string, bool) {
	if b == nil || b.getActiveState == nil {
		return "", false
	}
	ws, _ := b.getActiveState()
	if ws == nil || ws.Tracker() == nil {
		return "", false
	}
	return ws.Tracker().AbsPathByID(id)
}

func (b *cliWindowBackend) Submit(ctx context.Context, req console.SubmitRequest, emit func(console.WindowEvent) error) (console.SubmitOutcome, error) {
	submitCtx := ctx
	var cancel context.CancelFunc
	if b.applyHumanTimeout && b.turnTimeout > 0 {
		submitCtx, cancel = context.WithTimeout(ctx, b.turnTimeout)
		defer cancel()
	}
	var (
		turnWS      *hostcap.WindowState
		beforeDiffs map[string]string
	)
	if b.getActiveState != nil {
		var eng *approval.Engine
		turnWS, eng = b.getActiveState()
		// Attach per-generation approval.Engine (backed by turnWS.Vault().Scrubber())
		// without injecting hostcap.WithWindowState on submitCtx so host.VMSpec.BindWindow
		// keeps its windowBinding CWD/env observer active across session.reset().
		if eng != nil {
			submitCtx = approval.WithEngine(submitCtx, eng)
		}
		if turnWS != nil && turnWS.Tracker() != nil {
			beforeDiffs = snapshotTrackerDiffVersions(turnWS.Tracker())
		}
	}

	var start time.Time
	if debuglog.Enabled && b.debugRec != nil {
		start = time.Now()
	}

	wrappedEmit := emit
	if turnWS != nil && turnWS.Tracker() != nil && emit != nil {
		baseEmit := wrappedEmit
		tracker := turnWS.Tracker()
		wrappedEmit = func(ev console.WindowEvent) error {
			if ev.Type == console.EventToolCallResult && len(ev.FileDiffs) == 0 {
				if extra := collectNewTrackerDiffs(tracker, beforeDiffs); len(extra) > 0 {
					ev.FileDiffs = extra
					for _, d := range extra {
						beforeDiffs[d.Path] = d.ChangeType + ":" + d.NewVersion
					}
				}
			}
			return baseEmit(ev)
		}
	}
	if debuglog.Enabled && b.debugRec != nil {
		innerEmit := wrappedEmit
		var (
			recMu       sync.Mutex
			callStarts  = make(map[string]*agent.ToolCallStartEvent)
			callStartAt = make(map[string]time.Time)
			pendingBG   = make(map[int]*agent.BackgroundLogsEvent)
		)
		wrappedEmit = func(ev console.WindowEvent) error {
			switch ev.Type {
			case console.EventToolCallStart:
				if ev.ToolCall != nil && ev.ToolCall.CallID != "" {
					recMu.Lock()
					cp := *ev.ToolCall
					callStarts[cp.CallID] = &cp
					callStartAt[cp.CallID] = time.Now()
					recMu.Unlock()
				}
			case console.EventBackgroundLogs:
				if ev.BackgroundLogs != nil {
					recMu.Lock()
					cp := *ev.BackgroundLogs
					pendingBG[ev.FloorDepth] = &cp
					recMu.Unlock()
				}
			case console.EventToolCallResult:
				if tr := ev.ToolResult; tr != nil {
					recMu.Lock()
					tc := callStarts[tr.CallID]
					delete(callStarts, tr.CallID)
					callStart, hasCallStart := callStartAt[tr.CallID]
					delete(callStartAt, tr.CallID)
					bg := pendingBG[ev.FloorDepth]
					delete(pendingBG, ev.FloorDepth)
					recMu.Unlock()

					code := ev.SourceCode
					var inputs map[string]any
					if tc != nil {
						if tc.Code != "" {
							code = tc.Code
						}
						inputs = tc.Inputs
					}
					dur := time.Since(start)
					if hasCallStart {
						dur = time.Since(callStart)
					}
					sessID := ""
					if s := b.win.Session(); s != nil {
						sessID = s.ID()
					}
					rec := debuglog.Execution{
						SessionID:     sessID,
						SessionClosed: tr.SessionClosed,
						CallID:        tr.CallID,
						Interrupted:   tr.Status == string(mode.StatusCanceled) || tr.Status == string(mode.StatusInterrupted),
						Code:          code,
						Inputs:        inputs,
						Duration:      dur,
						Status:        tr.Status,
						IsError:       tr.IsError,
						HasResult:     tr.HasResult,
						Result:        tr.Result,
						IsNull:        tr.IsNull,
						IsUndefined:   tr.IsUndefined,
						Preview:       tr.Preview,
						Truncated:     tr.Truncated,
						LogsCount:     len(tr.Logs),
						LogsTruncated: tr.LogsTruncated,
						LogsDropped:   tr.LogsDropped,
						Notice:        tr.Notice,
					}
					if bg != nil {
						rec.BackgroundLogsCount = len(bg.Entries)
						rec.BackgroundLogsTruncated = bg.Truncated
						rec.BackgroundLogsDropped = bg.Dropped
					}
					if tr.Error != nil {
						rec.ErrorStatus = tr.Error.Status
						rec.ErrorMessage = tr.Error.Message
						rec.ErrorFilename = tr.Error.Filename
						rec.ErrorLine = tr.Error.Line
						rec.ErrorColumn = tr.Error.Column
					}
					b.debugRec.Record(rec)
				}
			}
			if innerEmit != nil {
				return innerEmit(ev)
			}
			return nil
		}
	}

	return b.win.Submit(submitCtx, req, wrappedEmit)
}

func snapshotTrackerDiffVersions(tr *filediff.Tracker) map[string]string {
	changes := tr.ListChangesMetadata()
	out := make(map[string]string, len(changes))
	for _, ch := range changes {
		out[ch.Path] = ch.ChangeType + ":" + ch.NewVersion
	}
	return out
}

func collectNewTrackerDiffs(tr *filediff.Tracker, before map[string]string) []filediff.FileDiff {
	changes := tr.ListChangesMetadata()
	if len(changes) == 0 {
		return nil
	}
	var out []filediff.FileDiff
	for _, ch := range changes {
		sig := ch.ChangeType + ":" + ch.NewVersion
		if before != nil && before[ch.Path] == sig {
			continue
		}
		out = append(out, ch)
	}
	return out
}

func performTUIUndo(ctx context.Context, ws *hostcap.WindowState, eng *approval.Engine, guard *pathguard.PathGuard, rawPath string) (string, error) {
	tr := ws.Tracker()
	target := strings.TrimSpace(rawPath)
	if target != "" {
		absPath := target
		displayPath := target
		outOfWS := false
		if guard != nil {
			cwdCtx := pathguard.WithCWD(ctx, ws.CWD())
			var hops []string
			var err error
			absPath, displayPath, hops, err = guard.ResolvePathWithHopsCtx(cwdCtx, target, false)
			if err != nil {
				return "", err
			}
			if err := guard.CheckOperationWithHops(pathguard.PathOpWrite, target, absPath, displayPath, hops); err != nil {
				return "", err
			}
			_, inWS := guard.MatchRoot(absPath)
			outOfWS = !inWS
		}
		if eng != nil {
			if err := eng.Check(ctx, approval.Action{
				Kind:           approval.ActionFSWrite,
				Mutating:       true,
				OutOfWorkspace: outOfWS,
				Target:         displayPath,
				Detail:         "session.undo",
			}, nil); err != nil {
				return "", err
			}
		}
		res, err := tr.Undo(ctx, absPath)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("undo %s: %s", res.Path, res.Action), nil
	}

	changes := tr.ListChanges()
	if len(changes) == 0 {
		return "nothing to undo", nil
	}
	if eng != nil {
		if err := eng.Check(ctx, approval.Action{
			Kind:     approval.ActionFSWrite,
			Mutating: true,
			Target:   "session.undo",
			Detail:   fmt.Sprintf("files=%d", len(changes)),
		}, nil); err != nil {
			return "", err
		}
	}
	var undone, conflicts []string
	for i := len(changes) - 1; i >= 0; i-- {
		ch := changes[i]
		targetAbs := ch.Path
		if guard != nil && !filepath.IsAbs(targetAbs) {
			resolved, _, _, err := guard.ResolvePathFrom(guard.PrimaryRoot(), targetAbs, false)
			if err != nil {
				conflicts = append(conflicts, fmt.Sprintf("%s (%v)", ch.Path, err))
				continue
			}
			targetAbs = resolved
		}
		res, err := tr.Undo(ctx, targetAbs)
		if err != nil {
			conflicts = append(conflicts, fmt.Sprintf("%s (%v)", ch.Path, err))
			continue
		}
		undone = append(undone, fmt.Sprintf("%s (%s)", res.Path, res.Action))
	}
	if len(conflicts) > 0 && len(undone) == 0 {
		return "", fmt.Errorf("undo conflicts: %s", strings.Join(conflicts, "; "))
	}
	if len(conflicts) > 0 {
		return fmt.Sprintf("undone: %s; conflicts: %s", strings.Join(undone, ", "), strings.Join(conflicts, "; ")), nil
	}
	return fmt.Sprintf("undone: %s", strings.Join(undone, ", ")), nil
}

func (b *cliWindowBackend) HardInterrupt() error {
	return b.win.HardInterrupt()
}

func (b *cliWindowBackend) SubagentManager() *subagent.Manager {
	if b == nil || b.win == nil || b.win.SubagentBridge() == nil {
		return nil
	}
	return b.win.SubagentBridge().Manager()
}

func (b *cliWindowBackend) DiscoverySnapshot() *catalog.DiscoverySnapshot {
	if b == nil || b.win == nil {
		return nil
	}
	return b.win.DiscoverySnapshot()
}

func (b *cliWindowBackend) InviteParticipantSummary(name, model, provider, scope string, recentTurns int) (string, error) {
	return b.win.InviteParticipantSummary(name, model, provider, scope, recentTurns)
}

func (b *cliWindowBackend) LeaveParticipant(name string) error {
	return b.win.LeaveParticipant(name)
}

func (b *cliWindowBackend) ParticipantsSummary() string {
	return b.win.ParticipantsSummary()
}

func (b *cliWindowBackend) SetDefaultRecipient(name string) error {
	return b.win.SetDefaultRecipient(name)
}

func (b *cliWindowBackend) AvailableRecipients() []string {
	return b.win.AvailableRecipients()
}

func (b *cliWindowBackend) ValidateRecipient(name string) (bool, string) {
	return b.win.ValidateRecipient(name)
}

func (b *cliWindowBackend) TakeoverStatus(ctx context.Context) (wasBusy, released, stillBusy, preservedVM bool, revoked int, holders, sideEffects []string) {
	return b.win.TakeoverStatus(ctx)
}

func (b *cliWindowBackend) RequestTakeover() (bool, int) {
	return b.win.RequestTakeover()
}

func (b *cliWindowBackend) RunningSubagentSummaries() []string {
	return b.win.RunningSubagentSummaries()
}

// buildPrintModeWindowRunner creates a *window.Window wired for unattended
// `doro -p` / `doro -p --json` so `session`/`user` (and coding globals when
// `--cap fs,exec` is enabled) are mounted and re-bootstrapped across
// `session.reset()` identically to TUI, and `user.ask()` emits a structured
// ask_prompt NDJSON event (in `--json` mode) before throwing ErrUnattended.
func buildPrintModeWindowRunner(
	_ context.Context,
	modeOpts mode.Options,
	eff EffectiveConfig,
	bootstrapScripts []string,
	jsonMode bool,
	emitJSON func(any) error,
	debugRec *debuglog.Recorder,
) (*window.Window, *printModeWindowRunner, error) {
	var asker = window.UnattendedUserAsker("-p")
	if jsonMode && emitJSON != nil {
		asker = window.JSONEventUserAsker(func(ev console.WindowEvent) error {
			return emitJSON(ev)
		}, nil)
	}

	onSessionReady := makeBootstrapSessionHook(bootstrapScripts)

	win, err := window.New(window.Config{
		HumanActor:        "user",
		UserAsker:         asker,
		ModeOptions:       modeOpts,
		WorkDir:           eff.WorkDir,
		HostCaps:          eff.HostCaps,
		RegisteredModules: eff.RegisteredModules,
		TrustMode:         eff.TrustMode,
		WindowState:       hostcap.WindowStateForRegistry(modeOpts.Modules),
		OnSessionReady:    onSessionReady,
	})
	if err != nil {
		return nil, nil, err
	}
	return win, &printModeWindowRunner{win: win, debugRec: debugRec}, nil
}

type printModeWindowRunner struct {
	win      *window.Window
	debugRec *debuglog.Recorder
}

func (r *printModeWindowRunner) Closed() bool {
	return r.win == nil || r.win.Closed() || r.win.Session() == nil || r.win.Session().Closed()
}

func (r *printModeWindowRunner) Close() error {
	if r.win != nil {
		return r.win.Close()
	}
	return nil
}

func (r *printModeWindowRunner) Execute(ctx context.Context, req agent.ExecRequest) (agent.ExecResult, error) {
	var start time.Time
	if debuglog.Enabled && r.debugRec != nil {
		start = time.Now()
	}
	out, err := r.win.ExecuteAgentTool(ctx, req)
	if debuglog.Enabled && r.debugRec != nil {
		agent.RecordExecution(r.debugRec, start, req, out, err)
	}
	return out, err
}

func resolveCompatOverlayForModel(mc ModelConfig, model string) llm.CompatConfig {
	compat := (llm.CompatConfig{}).Merge(mc.Compat)
	if opt, ok := mc.lookupModelOption(strings.TrimSpace(model)); ok && opt.Compat != nil {
		compat = compat.Merge(*opt.Compat)
	}
	return compat
}

func jsonEncoderLine(w io.Writer) func(any) error {
	var mu sync.Mutex
	enc := json.NewEncoder(w)
	return func(v any) error {
		mu.Lock()
		defer mu.Unlock()
		return enc.Encode(v)
	}
}
