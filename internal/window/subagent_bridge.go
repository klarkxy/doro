package window

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/internal/subagent"
	"github.com/klarkxy/doro/mode"
)

// SubagentBridgeConfig configures the GUI/TUI-only `require("subagent")` bridge
// attached to a Window or HostBridge.
//
// MCP (`doro mcp`) and ACP (`doro acp`) hosts MUST NOT attach a SubagentBridge.
type SubagentBridgeConfig struct {
	ParentSessionID string
	Dispatcher      string
	WorkDir         string
	WorkDirs        []string
	ConfineWorkDir  bool
	ParentHostCaps  hostcap.HostCaps
	PathGuard       pathguard.PathGuardConfig
	Scrubber        *secrets.SecretScrubber
	Budget          subagent.Budget

	// Extension hooks for #457 (cross-task approval & write-conflict policy).
	WritePolicy    subagent.WritePolicy
	ApprovalBridge subagent.ApprovalBridge

	// Nesting guard configuration (defaults to os.Getenv; AllowNested=false).
	AllowNested  bool
	NestingDepth int
	Getenv       func(string) string
	BaseEnv      []string

	// Optional custom child session factory or read-only module registry.
	ChildSessionFactory subagent.ChildSessionFactory
	ChildModules        mode.ModuleRegistry

	// Optional model resolver (auto-derived from Window Config.Agent when nil).
	ModelResolver subagent.ModelResolver

	// UI observer callbacks (must never steal focus or mutate parent VM state).
	OnTaskEvent func(subagent.TaskEvent)
	OnOpenTask  func(subagent.TaskSnapshot)
}

// SubagentBridge owns a per-window *subagent.Manager and provides clean
// integration helpers for Window, HostBridge, TUI, and Desktop GUI without
// altering MCP/ACP or the single `run_code` model tool contract.
type SubagentBridge struct {
	mgr *subagent.Manager
}

// Manager returns the underlying *subagent.Manager.
func (b *SubagentBridge) Manager() *subagent.Manager {
	if b == nil {
		return nil
	}
	return b.mgr
}

// SubagentManager satisfies TUI's SubagentProvider interface.
func (b *SubagentBridge) SubagentManager() *subagent.Manager {
	return b.Manager()
}

// Close cancels all active subagents, tears down all child VMs, and waits for
// all background worker goroutines to exit cleanly.
func (b *SubagentBridge) Close() error {
	if b == nil || b.mgr == nil {
		return nil
	}
	return b.mgr.Close()
}

// ExportArchivedTasks snapshots tracked tasks into strictly read-only archive records.
func (b *SubagentBridge) ExportArchivedTasks() []subagent.ArchivedTaskRecord {
	if b == nil || b.mgr == nil {
		return nil
	}
	return b.mgr.ExportArchivedTasks()
}

// LoadArchivedTasks attaches read-only archived task snapshots for inspection
// only (never re-dispatches execution).
func (b *SubagentBridge) LoadArchivedTasks(records []subagent.ArchivedTaskRecord) {
	if b == nil || b.mgr == nil {
		return
	}
	b.mgr.LoadArchivedTasks(records)
}

// WrapBackend wraps backend so TUI can discover SubagentManager() directly via
// its Backend without mutating Window or tui.Config structs.
func (b *SubagentBridge) WrapBackend(backend console.WindowBackend) console.WindowBackend {
	if b == nil || backend == nil {
		return backend
	}
	return &subagentWindowBackend{
		WindowBackend: backend,
		mgr:           b.mgr,
	}
}

type subagentWindowBackend struct {
	console.WindowBackend
	mgr *subagent.Manager
}

func (s *subagentWindowBackend) SubagentManager() *subagent.Manager {
	return s.mgr
}

// NewSubagentBridge constructs a SubagentBridge from cfg.
func NewSubagentBridge(cfg SubagentBridgeConfig) *SubagentBridge {
	factory := cfg.ChildSessionFactory
	if factory == nil {
		factory = buildDefaultChildSessionFactory(cfg)
	}
	mgr := subagent.NewManager(subagent.ManagerConfig{
		ParentSessionID:     cfg.ParentSessionID,
		Dispatcher:          cfg.Dispatcher,
		ParentHostCaps:      cfg.ParentHostCaps,
		Budget:              cfg.Budget,
		WritePolicy:         cfg.WritePolicy,
		ApprovalBridge:      cfg.ApprovalBridge,
		Scrubber:            cfg.Scrubber,
		AllowNested:         cfg.AllowNested,
		NestingDepth:        cfg.NestingDepth,
		Getenv:              cfg.Getenv,
		BaseEnv:             cfg.BaseEnv,
		ChildSessionFactory: factory,
		ChildModules:        cfg.ChildModules,
		ModelResolver:       cfg.ModelResolver,
		OnTaskEvent:         cfg.OnTaskEvent,
		OnOpenTask:          cfg.OnOpenTask,
	})
	return &SubagentBridge{mgr: mgr}
}

// AttachSubagent attaches the GUI/TUI-only `require("subagent")` module overlay
// onto a standalone window.Config before calling window.New(cfg).
func AttachSubagent(cfg *Config, bridgeCfg SubagentBridgeConfig) (*SubagentBridge, error) {
	if cfg == nil {
		return nil, fmt.Errorf("%w: window.Config must not be nil", mode.ErrInvalidArgument)
	}
	if bridgeCfg.WorkDir == "" {
		bridgeCfg.WorkDir = cfg.WorkDir
	}
	if len(bridgeCfg.WorkDirs) == 0 && len(cfg.WorkDirs) > 0 {
		bridgeCfg.WorkDirs = slices.Clone(cfg.WorkDirs)
	}
	if !bridgeCfg.ConfineWorkDir {
		bridgeCfg.ConfineWorkDir = cfg.ConfineWorkDir
	}
	if bridgeCfg.ParentHostCaps.IsEmpty() && len(cfg.HostCaps) > 0 {
		if parsed, err := hostcap.ParseList(cfg.HostCaps); err == nil {
			bridgeCfg.ParentHostCaps = parsed
		}
	}
	if bridgeCfg.Scrubber == nil && cfg.WindowState != nil {
		bridgeCfg.Scrubber = cfg.WindowState.Secrets()
	}
	if bridgeCfg.Dispatcher == "" && cfg.HumanActor != "" {
		bridgeCfg.Dispatcher = cfg.HumanActor
	}
	if bridgeCfg.ModelResolver == nil && cfg.Agent != nil && cfg.Agent.Client != nil {
		bridgeCfg.ModelResolver = modelResolverFromDoroConfig(cfg.Agent)
	}

	bridge := NewSubagentBridge(bridgeCfg)
	cfg.ModeOptions.Modules = subagent.NewRegistryOverlay(cfg.ModeOptions.Modules, bridge.mgr)
	if !slices.Contains(cfg.RegisteredModules, subagent.ModuleName) {
		cfg.RegisteredModules = append(slices.Clone(cfg.RegisteredModules), subagent.ModuleName)
	}
	return bridge, nil
}

// AttachSubagentToHostBridge attaches `require("subagent")` to a HostBridgeConfig
// so host-managed GUI/TUI sessions expose `require("subagent")` across VM
// generations and resets while keeping child subagents strictly isolated.
func AttachSubagentToHostBridge(hbCfg *HostBridgeConfig, bridgeCfg SubagentBridgeConfig) (*SubagentBridge, error) {
	if hbCfg == nil {
		return nil, fmt.Errorf("%w: HostBridgeConfig must not be nil", mode.ErrInvalidArgument)
	}
	if bridgeCfg.Dispatcher == "" && hbCfg.HumanActor != "" {
		bridgeCfg.Dispatcher = hbCfg.HumanActor
	}
	bridge := NewSubagentBridge(bridgeCfg)

	hbCfg.BaseModeOptions.Modules = subagent.NewRegistryOverlay(hbCfg.BaseModeOptions.Modules, bridge.mgr)
	if hbCfg.BuildModeOptions != nil {
		prevBuild := hbCfg.BuildModeOptions
		hbCfg.BuildModeOptions = func(ctx context.Context, spec host.VMSpec) (mode.Options, func() error, error) {
			opts, cleanup, err := prevBuild(ctx, spec)
			if err != nil {
				return opts, cleanup, err
			}
			opts.Modules = subagent.NewRegistryOverlay(opts.Modules, bridge.mgr)
			return opts, cleanup, nil
		}
	}
	return bridge, nil
}

func modelResolverFromDoroConfig(doroCfg *DoroConfig) subagent.ModelResolver {
	if doroCfg == nil || doroCfg.Client == nil {
		return nil
	}
	client := doroCfg.Client
	defaultModel := strings.TrimSpace(doroCfg.Model)
	allowed := slices.Clone(doroCfg.AllowedModels)
	if len(allowed) == 0 && defaultModel != "" {
		allowed = []string{defaultModel}
	}
	if defaultModel == "" && len(allowed) > 0 {
		defaultModel = allowed[0]
	}
	baseSystem := doroCfg.System
	return func(requestedModel string) (llm.Client, string, string, error) {
		target := strings.TrimSpace(requestedModel)
		if target == "" {
			target = defaultModel
		}
		if len(allowed) > 0 && !slices.Contains(allowed, target) {
			return nil, "", "", fmt.Errorf("%w: model %q is not in window allowlist %v", subagent.ErrEscalationDenied, target, allowed)
		}
		sys := baseSystem
		if sys != "" {
			sys += "\n\n"
		}
		sys += "You are an isolated read-only subagent running in an independent JavaScript VM. Complete the assigned task concisely using only run_code."
		return client, target, sys, nil
	}
}

func buildDefaultChildSessionFactory(cfg SubagentBridgeConfig) subagent.ChildSessionFactory {
	return func(ctx context.Context, params subagent.ChildSessionParams) (*mode.Session, func() error, error) {
		var reg mode.ModuleRegistry = cfg.ChildModules
		var buildRes *hostcap.BuildResult

		// Mount strictly clamped read-only host capabilities when parent had FS access
		// and a workspace directory is configured (never escalating beyond parent).
		if reg == nil && !params.HostCaps.IsEmpty() && (cfg.WorkDir != "" || len(cfg.WorkDirs) > 0) {
			applyOpts := hostcap.ApplyOptions{
				WorkDir:        cfg.WorkDir,
				WorkDirs:       slices.Clone(cfg.WorkDirs),
				ConfineWorkDir: cfg.ConfineWorkDir,
				PathGuard:      cfg.PathGuard,
				Approval:       params.Approval,
				InitialEnv:     slices.Clone(params.Env),
				ChildEnv: func(base []string) []string {
					return subagent.ChildNestingEnv(base, max(cfg.NestingDepth, 1))
				},
			}
			var err error
			buildRes, err = hostcap.Build(ctx, params.HostCaps, applyOpts, nil)
			if err != nil {
				return nil, nil, err
			}
			reg = buildRes.Registry
		}

		// Structurally guarantee no child VM can ever require("subagent") recursively.
		reg = subagent.DenySubagentRegistry(reg)

		opts := mode.Options{
			Modules:        reg,
			MaxResultBytes: params.MaxResultBytes,
			MaxLogBytes:    params.MaxLogBytes,
			InputLimits: mode.InputLimits{
				MaxDepth: params.MaxInputDepth,
				MaxBytes: params.MaxInputBytes,
			},
			OnConsole: func(ev mode.ConsoleEvent) {
				if params.OnLog != nil {
					params.OnLog(ev.Entry)
				}
			},
			WithHostContext: func(hCtx context.Context) context.Context {
				if params.Approval != nil {
					hCtx = approval.WithEngine(hCtx, params.Approval)
				}
				return hCtx
			},
		}
		if cfg.Scrubber != nil {
			opts.Redact = cfg.Scrubber.Redact
		}

		sess, err := mode.New(opts)
		if err != nil {
			if buildRes != nil {
				_ = buildRes.Close()
			}
			return nil, nil, err
		}

		var cleanup func() error
		if buildRes != nil {
			cleanup = func() error {
				return buildRes.Close()
			}
		}
		// Run convenience global bootstrap only for clamped read-only caps when present.
		if buildRes != nil && len(buildRes.BootstrapScripts) > 0 {
			for _, script := range buildRes.BootstrapScripts {
				if strings.TrimSpace(script) == "" {
					continue
				}
				if _, bErr := sess.Submit(ctx, mode.Request{Code: script}); bErr != nil {
					_ = sess.Close()
					if cleanup != nil {
						_ = cleanup()
					}
					return nil, nil, errors.Join(bErr)
				}
			}
		}
		return sess, cleanup, nil
	}
}
