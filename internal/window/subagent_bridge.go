package window

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/catalog"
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
	ParentSessionID    string
	Dispatcher         string
	WorkDir            string
	WorkDirs           []string
	ConfineWorkDir     bool
	ParentHostCaps     hostcap.HostCaps
	ParentApprovalMode approval.Mode
	PathGuard          pathguard.PathGuardConfig
	Scrubber           *secrets.SecretScrubber
	ScrubberFunc       func() *secrets.SecretScrubber
	Budget             subagent.Budget

	// Extension hooks for #457 (cross-task approval & write-conflict policy).
	WritePolicy         subagent.WritePolicy
	EnableScopedWrites  bool
	IsolatedRoot        string
	ApprovalBridge      subagent.ApprovalBridge
	WriteGuard          *approval.WriteGuard
	ApprovalCoordinator *subagent.ApprovalCoordinator
	VMGeneration        func() int
	OnApprovalEvent     func(subagent.ApprovalEvent)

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
	mgr        *subagent.Manager
	writeGuard *approval.WriteGuard
	winRef     atomic.Pointer[Window]
}

// Manager returns the underlying *subagent.Manager.
func (b *SubagentBridge) Manager() *subagent.Manager {
	if b == nil {
		return nil
	}
	return b.mgr
}

// WriteGuard returns the shared host-level file write conflict coordinator.
func (b *SubagentBridge) WriteGuard() *approval.WriteGuard {
	if b == nil {
		return nil
	}
	return b.writeGuard
}

// ApprovalCoordinator returns the atomic cross-task approval coordinator.
func (b *SubagentBridge) ApprovalCoordinator() *subagent.ApprovalCoordinator {
	if b == nil || b.mgr == nil {
		return nil
	}
	return b.mgr.ApprovalCoordinator()
}

// BindWindow links b and w so parent Window turns and child subagents share
// the exact same WriteGuard, VM generation check, takeover reporting, and Close
// cleanup lifecycle.
func (b *SubagentBridge) BindWindow(w *Window) {
	if b == nil || w == nil {
		return
	}
	b.winRef.Store(w)
	w.attachSubagentBridgeLocked(b)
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

func (s *subagentWindowBackend) DiscoverySnapshot() *catalog.DiscoverySnapshot {
	if dp, ok := s.WindowBackend.(interface {
		DiscoverySnapshot() *catalog.DiscoverySnapshot
	}); ok {
		return dp.DiscoverySnapshot()
	}
	return nil
}

func (s *subagentWindowBackend) InviteParticipantSummary(name, model, provider, scope string, recentTurns int) (string, error) {
	if pc, ok := s.WindowBackend.(interface {
		InviteParticipantSummary(name, model, provider, scope string, recentTurns int) (string, error)
	}); ok {
		return pc.InviteParticipantSummary(name, model, provider, scope, recentTurns)
	}
	return "", fmt.Errorf("participants not supported")
}

func (s *subagentWindowBackend) LeaveParticipant(name string) error {
	if pc, ok := s.WindowBackend.(interface{ LeaveParticipant(string) error }); ok {
		return pc.LeaveParticipant(name)
	}
	return fmt.Errorf("participants not supported")
}

func (s *subagentWindowBackend) ParticipantsSummary() string {
	if pc, ok := s.WindowBackend.(interface{ ParticipantsSummary() string }); ok {
		return pc.ParticipantsSummary()
	}
	return ""
}

func (s *subagentWindowBackend) SetDefaultRecipient(name string) error {
	if pc, ok := s.WindowBackend.(interface{ SetDefaultRecipient(string) error }); ok {
		return pc.SetDefaultRecipient(name)
	}
	return fmt.Errorf("participants not supported")
}

func (s *subagentWindowBackend) AvailableRecipients() []string {
	if pc, ok := s.WindowBackend.(interface{ AvailableRecipients() []string }); ok {
		return pc.AvailableRecipients()
	}
	return nil
}

func (s *subagentWindowBackend) ValidateRecipient(name string) (bool, string) {
	if pc, ok := s.WindowBackend.(interface{ ValidateRecipient(string) (bool, string) }); ok {
		return pc.ValidateRecipient(name)
	}
	return false, "participants not supported"
}

func (s *subagentWindowBackend) TakeoverStatus(ctx context.Context) (wasBusy, released, stillBusy, preservedVM bool, revoked int, holders, sideEffects []string) {
	if tc, ok := s.WindowBackend.(interface {
		TakeoverStatus(ctx context.Context) (bool, bool, bool, bool, int, []string, []string)
	}); ok {
		return tc.TakeoverStatus(ctx)
	}
	return false, true, false, true, 0, nil, nil
}

func (s *subagentWindowBackend) RequestTakeover() (bool, int) {
	if rt, ok := s.WindowBackend.(interface{ RequestTakeover() (bool, int) }); ok {
		return rt.RequestTakeover()
	}
	return false, 0
}

func (s *subagentWindowBackend) RunningSubagentSummaries() []string {
	if rs, ok := s.WindowBackend.(interface{ RunningSubagentSummaries() []string }); ok {
		return rs.RunningSubagentSummaries()
	}
	if s.mgr == nil {
		return nil
	}
	running := s.mgr.RunningTasks()
	out := make([]string, 0, len(running))
	for _, tk := range running {
		out = append(out, fmt.Sprintf("%s (%s · %s)", tk.ID, tk.Title, tk.Status))
	}
	return out
}

// NewSubagentBridge constructs a SubagentBridge from cfg.
func NewSubagentBridge(cfg SubagentBridgeConfig) *SubagentBridge {
	wg := cfg.WriteGuard
	if wg == nil {
		wg = approval.NewWriteGuard()
	}
	cfg.WriteGuard = wg

	writePolicy := cfg.WritePolicy
	if writePolicy == nil && cfg.EnableScopedWrites {
		workDirs := slices.Clone(cfg.WorkDirs)
		if len(workDirs) == 0 && strings.TrimSpace(cfg.WorkDir) != "" {
			workDirs = []string{strings.TrimSpace(cfg.WorkDir)}
		}
		if swp, err := subagent.NewScopedWritePolicy(subagent.ScopedWritePolicyConfig{
			ParentHostCaps: cfg.ParentHostCaps,
			WorkDirs:       workDirs,
			ConfineWorkDir: cfg.ConfineWorkDir,
			PathGuardCfg:   cfg.PathGuard,
			IsolatedRoot:   cfg.IsolatedRoot,
		}); err == nil {
			writePolicy = swp
		}
	}

	b := &SubagentBridge{
		writeGuard: wg,
	}
	vmGenFn := cfg.VMGeneration
	if vmGenFn == nil {
		vmGenFn = func() int {
			if w := b.winRef.Load(); w != nil {
				return w.currentVMGeneration()
			}
			return 1
		}
	}

	modelResolver := cfg.ModelResolver
	if modelResolver == nil {
		modelResolver = func(requestedModel string) (llm.Client, string, string, error) {
			w := b.winRef.Load()
			if w == nil || w.cfg.Agent == nil || w.cfg.Agent.Client == nil {
				return nil, "", "", subagent.ErrNoModelConfigured
			}
			res := modelResolverFromDoroConfig(w.cfg.Agent)
			if res == nil {
				return nil, "", "", subagent.ErrNoModelConfigured
			}
			return res(requestedModel)
		}
	}

	scrubberFn := cfg.ScrubberFunc
	if scrubberFn == nil {
		staticSc := cfg.Scrubber
		scrubberFn = func() *secrets.SecretScrubber {
			if w := b.winRef.Load(); w != nil && w.cfg.WindowState != nil {
				if sc := w.cfg.WindowState.Secrets(); sc != nil {
					return sc
				}
			}
			return staticSc
		}
	}
	cfg.ScrubberFunc = scrubberFn

	factory := cfg.ChildSessionFactory
	if factory == nil {
		factory = buildDefaultChildSessionFactory(cfg)
	}
	b.mgr = subagent.NewManager(subagent.ManagerConfig{
		ParentSessionID:     cfg.ParentSessionID,
		Dispatcher:          cfg.Dispatcher,
		ParentHostCaps:      cfg.ParentHostCaps,
		ParentApprovalMode:  cfg.ParentApprovalMode,
		Budget:              cfg.Budget,
		WritePolicy:         writePolicy,
		ApprovalBridge:      cfg.ApprovalBridge,
		WriteGuard:          wg,
		ApprovalCoordinator: cfg.ApprovalCoordinator,
		VMGeneration:        vmGenFn,
		WorkDir:             cfg.WorkDir,
		OnApprovalEvent:     cfg.OnApprovalEvent,
		Scrubber:            cfg.Scrubber,
		ScrubberFunc:        scrubberFn,
		AllowNested:         cfg.AllowNested,
		NestingDepth:        cfg.NestingDepth,
		Getenv:              cfg.Getenv,
		BaseEnv:             cfg.BaseEnv,
		ChildSessionFactory: factory,
		ChildModules:        cfg.ChildModules,
		ModelResolver:       modelResolver,
		OnTaskEvent:         cfg.OnTaskEvent,
		OnOpenTask:          cfg.OnOpenTask,
	})
	return b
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
	if bridgeCfg.ParentApprovalMode == "" && cfg.Approval != nil {
		bridgeCfg.ParentApprovalMode = cfg.Approval.Mode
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
	cfg.SubagentBridge = bridge
	if cfg.WriteGuard == nil {
		cfg.WriteGuard = bridge.writeGuard
	}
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
		reg := cfg.ChildModules
		var buildRes *hostcap.BuildResult

		// Mount strictly clamped host capabilities when parent had FS access
		// and a workspace directory is configured (never escalating beyond parent).
		childWorkDir := cfg.WorkDir
		childWorkDirs := slices.Clone(cfg.WorkDirs)
		childConfine := cfg.ConfineWorkDir
		if !params.ReadOnly && strings.TrimSpace(params.IsolatedWorkspaceDir) != "" {
			childWorkDir = params.IsolatedWorkspaceDir
			childWorkDirs = []string{params.IsolatedWorkspaceDir}
			childConfine = true
		}
		if reg == nil && !params.HostCaps.IsEmpty() && (childWorkDir != "" || len(childWorkDirs) > 0) {
			applyOpts := hostcap.ApplyOptions{
				TrustMode:      !params.ReadOnly && params.HostCaps.HasFSWrite(),
				WorkDir:        childWorkDir,
				WorkDirs:       childWorkDirs,
				ConfineWorkDir: childConfine,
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

		writeGuard := params.WriteGuard
		if writeGuard == nil {
			writeGuard = cfg.WriteGuard
		}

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
				if writeGuard != nil {
					hCtx = approval.WithWriteGuard(hCtx, writeGuard, params.TaskID)
				}
				return hCtx
			},
		}
		if cfg.Scrubber != nil || cfg.ScrubberFunc != nil {
			staticSc := cfg.Scrubber
			scFn := cfg.ScrubberFunc
			opts.Redact = func(s string) string {
				if scFn != nil {
					if sc := scFn(); sc != nil {
						return sc.Redact(s)
					}
				}
				if staticSc != nil {
					return staticSc.Redact(s)
				}
				return s
			}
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
