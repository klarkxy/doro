// Package acp implements the `doro acp` stdio Agent Client Protocol server.
//
// It reuses the shared internal/host.Manager and internal/agent.Loop so ACP,
// line mode, and in-process runs produce consistent results, permissions, and
// side effects while keeping stdout strictly reserved for ACP JSON-RPC frames.
package acp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/debuglog"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/projectctx"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

// SessionSetup supplies per-session prompt, project context, isolated
// WindowState, dispatch-time approval policy, redactor, compactor, and cleanup
// hooks for each ACP session/new (#409-#416, #419).
type SessionSetup struct {
	// SystemPrompt overrides Config.System for this session when non-empty.
	SystemPrompt string
	// GetWindowState returns the active per-session *hostcap.WindowState for
	// diff tracking, background-process teardown, and task-state compaction.
	GetWindowState func() *hostcap.WindowState
	// PathGuard optionally supplies the session's workspace PathGuard.
	PathGuard *pathguard.PathGuard
	// ProjectCtx optionally supplies resolved #409 project context for DevCompactor.
	ProjectCtx *projectctx.Context
	// Approval optionally overrides dispatch-time per-action confirmation for this session.
	Approval *approval.Engine
	// GetApproval optionally resolves the active generation's approval.Engine
	// dynamically (takes precedence over Approval across VMGeneration > 1 wakes).
	GetApproval func() *approval.Engine
	// Redactor optionally scrubs receipts, diffs, and approval prompts.
	Redactor *secrets.SecretScrubber
	// Compactor optionally overrides Config.Compactor when CompactorSet is true.
	Compactor    agent.Compactor
	CompactorSet bool
	// Cleanup releases session-owned resources (e.g. bgproc trees and Vault) on
	// session/close or abrupt client disconnect.
	Cleanup func() error
}

const (
	// DefaultVersion is advertised in AgentInfo when Config.Version is empty.
	DefaultVersion = "0.1.0"
	// DefaultShutdownTimeout bounds host.Manager cleanup on client disconnect.
	DefaultShutdownTimeout = 5 * time.Second
)

// Config configures a doro ACP Server.
type Config struct {
	// Version is reported in InitializeResponse.AgentInfo.Version.
	Version string
	// LLMClient is the model client used by each session's agent.Loop (required).
	LLMClient llm.Client
	// Model, System, MaxTokens, Effort, budget limits, and ToolTimeout configure agent.Loop.
	Model          string
	Protocol       llm.Protocol
	System         string
	MaxTokens      int
	Effort         llm.ReasoningEffort
	MaxSteps       int
	MaxToolCalls   int
	MaxDuration    time.Duration
	MaxTotalTokens int64
	ToolTimeout    time.Duration
	Capabilities   llm.Capabilities
	Compat         llm.CompatConfig
	// Compactor optionally configures history compaction on each session loop (nil = disabled).
	Compactor agent.Compactor

	// Confirm enables per-tool-call ACP `session/request_permission` prompts.
	// Default is false (v0.1 YOLO policy). When Confirm is true and ApprovalMode
	// is empty, dispatch-time approval also defaults to approval.ModeMutating so
	// outer run_code approval never bypasses per-action confirmation (#411).
	Confirm bool
	// ApprovalMode optionally configures dispatch-time per-action confirmation
	// (yolo | mutating | all | readonly).
	ApprovalMode approval.Mode
	// ActionDecider optionally overrides dispatch-time approval.Decider
	// (defaults to ACP session/request_permission when confirmation is required).
	ActionDecider approval.Decider
	// PermissionDecider optionally overrides tool approval (takes precedence over Confirm).
	PermissionDecider agent.PermissionDecider
	// AskHandler optionally overrides `user.ask()` handling (defaults to ACP elicitation/create).
	AskHandler AskHandler
	// SessionSetupFunc optionally resolves per-session prompt, project context,
	// isolated WindowState, approval policy, and cleanup for each session/new.
	SessionSetupFunc func(ctx context.Context, sessionID, cwd string, actionDecider approval.Decider) (*SessionSetup, error)

	// HostManager optionally injects an existing *host.Manager. When nil, NewServer
	// creates and owns a *host.Manager whose VMs are closed on Server.Close().
	HostManager *host.Manager
	// VMFactory optionally supplies the VMFactory used when HostManager is nil.
	// Note: custom VMFactory or HostManager callers that want `require("user").ask()`
	// can mount Server.UserModuleExports(sessionID) into their registry.
	VMFactory host.VMFactory
	// SessionOptionsBuilder optionally builds per-session mode.Options (and an
	// optional per-VM cleanup callback) from host.VMSpec so per-session cwd and
	// presets are materialized cleanly alongside the `user` module overlay.
	SessionOptionsBuilder func(ctx context.Context, spec host.VMSpec) (mode.Options, func() error, error)
	// ModeOptions configures the default VMFactory when HostManager, VMFactory, and SessionOptionsBuilder are nil.
	ModeOptions mode.Options
	// BootstrapScripts lists optional JS snippets (such as preset convenience globals
	// for coding/readonly) executed on each newly created session VM generation before
	// the first turn runs.
	BootstrapScripts []string
	// WorkDir is the fallback working directory when NewSession omits cwd.
	WorkDir string
	// PinWorkDir makes a configured CLI workspace take precedence over a
	// client-supplied cwd, including when directory confinement is off.
	PinWorkDir bool
	// MaxHotVMs overrides host.DefaultMaxHotVMs when NewServer creates HostManager (0 -> default).
	MaxHotVMs int
	// IdleTTL overrides host.DefaultIdleTTL when NewServer creates HostManager (0 -> default; <0 disables).
	IdleTTL time.Duration
	// MountUserModule controls whether each ACP session mounts `require("user")`
	// backed by Server.AskUser. Defaults to true when nil.
	MountUserModule *bool

	// Stderr receives all internal diagnostics and SDK logs (stdout carries ONLY ACP frames).
	Stderr io.Writer
	// DebugRecorder optionally records JS executions in debug builds.
	DebugRecorder *debuglog.Recorder
}

type acpSession struct {
	id          string
	key         host.SessionKey
	cwd         string
	runner      *hostSessionRunner
	loop        *agent.Loop
	cleanupOnce sync.Once
	cleanupFn   func() error

	promptMu sync.Mutex // serializes Prompt turns per session

	mu         sync.Mutex
	updatedAt  time.Time
	running    bool
	asking     bool
	turnCancel context.CancelFunc
	turnDone   chan struct{}
	closed     bool
}

func (sess *acpSession) runCleanup() error {
	if sess == nil || sess.cleanupFn == nil {
		return nil
	}
	var err error
	sess.cleanupOnce.Do(func() {
		err = sess.cleanupFn()
	})
	return err
}

// Server implements acpsdk.Agent over stdio using the shared Host Manager and Agent Loop.
type Server struct {
	cfg       Config
	host      *host.Manager
	ownedHost bool
	stderr    io.Writer

	mu               sync.RWMutex
	conn             *acpsdk.AgentSideConnection
	clientCaps       acpsdk.ClientCapabilities
	sessions         map[string]*acpSession
	sessionApprovals sync.Map // sessionID -> func() *approval.Engine
	closed           bool

	wg        sync.WaitGroup
	closeOnce sync.Once
	closeErr  error
}

var _ acpsdk.Agent = (*Server)(nil)

// NewServer validates cfg and constructs a ready-to-serve ACP Server.
func NewServer(cfg Config) (*Server, error) {
	if cfg.LLMClient == nil {
		return nil, errors.New("acp: LLMClient must not be nil")
	}
	if cfg.MaxSteps < 0 {
		return nil, fmt.Errorf("acp: MaxSteps must be >= 0 (got %d)", cfg.MaxSteps)
	}
	if cfg.MaxToolCalls < 0 {
		return nil, fmt.Errorf("acp: MaxToolCalls must be >= 0 (got %d)", cfg.MaxToolCalls)
	}
	if cfg.MaxDuration < 0 {
		return nil, fmt.Errorf("acp: MaxDuration must be >= 0 (got %s)", cfg.MaxDuration)
	}
	if cfg.MaxTotalTokens < 0 {
		return nil, fmt.Errorf("acp: MaxTotalTokens must be >= 0 (got %d)", cfg.MaxTotalTokens)
	}
	if err := cfg.Effort.Validate(); err != nil {
		return nil, fmt.Errorf("acp: %w", err)
	}
	if strings.TrimSpace(cfg.Version) == "" {
		cfg.Version = DefaultVersion
	}
	if cfg.Stderr == nil {
		cfg.Stderr = io.Discard
	}

	s := &Server{
		cfg:      cfg,
		stderr:   cfg.Stderr,
		sessions: make(map[string]*acpSession),
	}

	if cfg.HostManager != nil {
		s.host = cfg.HostManager
		s.ownedHost = false
	} else {
		hostCfg := host.DefaultConfig()
		hostCfg.DefaultCWD = cfg.WorkDir
		if cfg.MaxHotVMs > 0 {
			hostCfg.MaxHotVMs = cfg.MaxHotVMs
		}
		if cfg.IdleTTL > 0 {
			hostCfg.IdleTTL = cfg.IdleTTL
		} else if cfg.IdleTTL < 0 {
			hostCfg.IdleTTL = 0
		}

		mountUser := cfg.MountUserModule == nil || *cfg.MountUserModule
		var explicitBootstrapScripts []string
		for _, script := range cfg.BootstrapScripts {
			if strings.TrimSpace(script) != "" {
				explicitBootstrapScripts = append(explicitBootstrapScripts, script)
			}
		}
		bootstrapScripts := slices.Clone(explicitBootstrapScripts)
		if mountUser {
			bootstrapScripts = append(bootstrapScripts, acpUserGlobalBootstrapJS)
		}

		var baseFactory host.VMFactory
		switch {
		case cfg.VMFactory != nil:
			hostCfg.VMFactory = wrapVMFactoryWithBootstrap(cfg.VMFactory, explicitBootstrapScripts)
		case cfg.SessionOptionsBuilder != nil:
			builder := cfg.SessionOptionsBuilder
			baseFactory = host.ModeVMFactoryWithBuilder(func(ctx context.Context, spec host.VMSpec) (mode.Options, func() error, error) {
				opts, cleanup, err := builder(ctx, spec)
				if err != nil {
					return mode.Options{}, nil, err
				}
				if mountUser {
					opts.Modules = newOverlayRegistry(opts.Modules, "user", s.UserModuleExports(spec.Key.Name))
				}
				opts = s.bindSessionApproval(opts, spec.Key.Name)
				return opts, cleanup, nil
			})
		case mountUser:
			baseOpts := cfg.ModeOptions
			baseFactory = host.ModeVMFactoryWithBuilder(func(_ context.Context, spec host.VMSpec) (mode.Options, func() error, error) {
				opts := baseOpts
				opts.Modules = newOverlayRegistry(baseOpts.Modules, "user", s.UserModuleExports(spec.Key.Name))
				opts = s.bindSessionApproval(opts, spec.Key.Name)
				return opts, nil, nil
			})
		default:
			baseOpts := cfg.ModeOptions
			baseFactory = host.ModeVMFactoryWithBuilder(func(_ context.Context, spec host.VMSpec) (mode.Options, func() error, error) {
				opts := baseOpts
				opts = s.bindSessionApproval(opts, spec.Key.Name)
				return opts, nil, nil
			})
		}
		if baseFactory != nil {
			hostCfg.VMFactory = wrapVMFactoryWithBootstrap(baseFactory, bootstrapScripts)
		}
		hostCfg.SnapshotMetadataProvider = func(_ context.Context, key host.SessionKey, _ host.VM) host.ResumeMetadata {
			s.mu.RLock()
			sess := s.sessions[key.Name]
			s.mu.RUnlock()
			if sess == nil || sess.runner == nil {
				return host.ResumeMetadata{}
			}
			return sess.runner.resumeMetadata()
		}

		mgr, err := host.NewManager(hostCfg)
		if err != nil {
			return nil, fmt.Errorf("acp: create host manager: %w", err)
		}
		s.host = mgr
		s.ownedHost = true
	}

	return s, nil
}

// HostManager returns the underlying *host.Manager.
func (s *Server) HostManager() *host.Manager {
	return s.host
}

// SetAgentConnection attaches an AgentSideConnection to the server.
func (s *Server) SetAgentConnection(conn *acpsdk.AgentSideConnection) {
	s.mu.Lock()
	s.conn = conn
	s.mu.Unlock()
}

func (s *Server) getConn() *acpsdk.AgentSideConnection {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.conn
}

func (s *Server) resolveSessionApproval(sessionID string) *approval.Engine {
	if s == nil {
		return nil
	}
	if sessionID != "" {
		if raw, ok := s.sessionApprovals.Load(sessionID); ok {
			if fn, ok := raw.(func() *approval.Engine); ok && fn != nil {
				if eng := fn(); eng != nil {
					return eng
				}
			}
		}
	}
	effMode := s.cfg.ApprovalMode
	if effMode == "" && s.cfg.Confirm {
		effMode = approval.ModeMutating
	}
	if effMode == "" || effMode == approval.ModeYOLO {
		return nil
	}
	dec := s.cfg.ActionDecider
	if dec == nil {
		dec = &acpActionDecider{
			sessionID: acpsdk.SessionId(sessionID),
			getConn:   s.getConn,
		}
	}
	return &approval.Engine{
		Mode:    effMode,
		Decider: dec,
	}
}

func (s *Server) bindSessionApproval(opts mode.Options, sessionID string) mode.Options {
	prev := opts.WithHostContext
	opts.WithHostContext = func(ctx context.Context) context.Context {
		if prev != nil {
			ctx = prev(ctx)
		}
		if approval.FromContext(ctx) == nil {
			if eng := s.resolveSessionApproval(sessionID); eng != nil {
				ctx = approval.WithEngine(ctx, eng)
			}
		}
		return ctx
	}
	return opts
}

func (s *Server) beginSessionAsk(sessionID string) (string, func(), error) {
	s.mu.RLock()
	sess := s.sessions[sessionID]
	s.mu.RUnlock()
	if sess == nil || sess.runner == nil {
		return "", nil, ErrAskBackground
	}
	callID := sess.runner.ActiveCallID()
	if callID == "" {
		return "", nil, ErrAskBackground
	}
	sess.mu.Lock()
	if sess.asking {
		sess.mu.Unlock()
		return "", nil, ErrAskBusy
	}
	sess.asking = true
	sess.mu.Unlock()

	var once sync.Once
	release := func() {
		once.Do(func() {
			sess.mu.Lock()
			sess.asking = false
			sess.mu.Unlock()
		})
	}
	return callID, release, nil
}

// Serve runs the ACP server over in (client -> agent) and out (agent -> client)
// until the peer disconnects (EOF) or ctx is canceled. All diagnostics go to
// Config.Stderr; out strictly carries ACP JSON-RPC frames.
// Serve always cancels in-flight turns and cleans up sessions before returning.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	if in == nil || out == nil {
		return errors.New("acp: Serve requires non-nil reader and writer")
	}

	asc := acpsdk.NewAgentSideConnection(s, out, in)
	asc.SetLogger(slog.New(slog.NewTextHandler(s.stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))
	s.SetAgentConnection(asc)

	select {
	case <-asc.Done():
	case <-ctx.Done():
	}

	closeErr := s.Close()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return closeErr
}

// Close cancels all active turns, waits for in-flight prompts to unwind, and
// closes the owned *host.Manager (archiving/closing all active VMs).
func (s *Server) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		sessions := make([]*acpSession, 0, len(s.sessions))
		for _, sess := range s.sessions {
			sessions = append(sessions, sess)
		}
		s.mu.Unlock()

		for _, sess := range sessions {
			sess.mu.Lock()
			sess.closed = true
			cancel := sess.turnCancel
			sess.mu.Unlock()
			if cancel != nil {
				cancel()
			}
			if sess.runner != nil {
				sess.runner.MarkClosed()
			}
		}

		// Wait for active Prompt calls to unwind (bounded by DefaultShutdownTimeout
		// so a stuck synchronous callback cannot deadlock server shutdown).
		waitDone := make(chan struct{})
		go func() {
			s.wg.Wait()
			close(waitDone)
		}()
		select {
		case <-waitDone:
		case <-time.After(DefaultShutdownTimeout):
		}

		closeCtx, cancel := context.WithTimeout(context.Background(), DefaultShutdownTimeout)
		defer cancel()

		var errs []error
		if s.ownedHost && s.host != nil {
			if err := s.host.Close(); err != nil {
				errs = append(errs, err)
			}
		} else if s.host != nil {
			for _, sess := range sessions {
				if err := s.host.CloseSession(closeCtx, sess.key); err != nil && !errors.Is(err, host.ErrSessionNotFound) && !errors.Is(err, host.ErrHostClosed) {
					errs = append(errs, err)
				}
			}
		}

		for _, sess := range sessions {
			if err := sess.runCleanup(); err != nil {
				errs = append(errs, err)
			}
		}

		s.mu.Lock()
		clear(s.sessions)
		s.mu.Unlock()

		s.closeErr = errors.Join(errs...)
	})
	return s.closeErr
}

// Initialize negotiates ACP protocol version and advertises ONLY genuinely supported capabilities.
func (s *Server) Initialize(_ context.Context, params acpsdk.InitializeRequest) (acpsdk.InitializeResponse, error) {
	s.mu.Lock()
	s.clientCaps = params.ClientCapabilities
	s.mu.Unlock()

	proto := acpsdk.ProtocolVersion(acpsdk.ProtocolVersionNumber)
	if params.ProtocolVersion > 0 && params.ProtocolVersion < proto {
		proto = params.ProtocolVersion
	}

	title := "doro"
	return acpsdk.InitializeResponse{
		ProtocolVersion: proto,
		AgentInfo: &acpsdk.Implementation{
			Name:    "doro",
			Title:   &title,
			Version: s.cfg.Version,
		},
		AuthMethods: []acpsdk.AuthMethod{},
		AgentCapabilities: acpsdk.AgentCapabilities{
			LoadSession:        false,
			McpCapabilities:    acpsdk.McpCapabilities{},
			PromptCapabilities: acpsdk.PromptCapabilities{},
			SessionCapabilities: acpsdk.SessionCapabilities{
				Close: &acpsdk.SessionCloseCapabilities{},
				List:  &acpsdk.SessionListCapabilities{},
			},
		},
	}, nil
}

// Authenticate implements acpsdk.Agent (local stdio server requires no auth in v0.1).
func (s *Server) Authenticate(_ context.Context, _ acpsdk.AuthenticateRequest) (acpsdk.AuthenticateResponse, error) {
	return acpsdk.AuthenticateResponse{}, nil
}

// Logout implements acpsdk.Agent.
func (s *Server) Logout(_ context.Context, _ acpsdk.LogoutRequest) (acpsdk.LogoutResponse, error) {
	return acpsdk.LogoutResponse{}, nil
}

// NewSession creates a new persistent JS window in host.Manager and binds an agent.Loop to it.
func (s *Server) NewSession(ctx context.Context, params acpsdk.NewSessionRequest) (acpsdk.NewSessionResponse, error) {
	s.mu.RLock()
	closed := s.closed
	s.mu.RUnlock()
	if closed {
		return acpsdk.NewSessionResponse{}, acpsdk.NewInternalError(map[string]any{"error": "server is closed"})
	}

	if len(params.McpServers) > 0 {
		return acpsdk.NewSessionResponse{}, acpsdk.NewInvalidParams(map[string]any{
			"error": "client-supplied mcpServers are not supported by this ACP server (mcpCapabilities are disabled)",
		})
	}

	cwd := strings.TrimSpace(params.Cwd)
	if cwd == "" || s.cfg.PinWorkDir {
		cwd = strings.TrimSpace(s.cfg.WorkDir)
	}
	if cwd == "" {
		if wd, err := os.Getwd(); err == nil {
			cwd = wd
		}
	}

	cwd = host.ResolveWorkspaceDir(cwd)
	sessionID := s.host.NewUniqueName("acp")
	key := host.SessionKey{Namespace: "acp", Name: sessionID}

	var runnerRef *hostSessionRunner
	var runnerRefMu sync.RWMutex
	activeCallID := func() string {
		runnerRefMu.RLock()
		r := runnerRef
		runnerRefMu.RUnlock()
		if r == nil {
			return ""
		}
		return r.ActiveCallID()
	}

	actionDecider := s.cfg.ActionDecider
	if actionDecider == nil {
		actionDecider = &acpActionDecider{
			sessionID:    acpsdk.SessionId(sessionID),
			getConn:      s.getConn,
			activeCallID: activeCallID,
		}
	}

	var setup *SessionSetup
	if s.cfg.SessionSetupFunc != nil {
		var setupErr error
		setup, setupErr = s.cfg.SessionSetupFunc(ctx, sessionID, cwd, actionDecider)
		if setupErr != nil {
			return acpsdk.NewSessionResponse{}, acpsdk.NewInternalError(map[string]any{
				"error": fmt.Sprintf("initialize session: %v", setupErr),
			})
		}
	}

	var (
		sessionSystem   = s.cfg.System
		sessionApproval *approval.Engine
		getApproval     func() *approval.Engine
		sessionRedactor *secrets.SecretScrubber
		sessionGuard    *pathguard.PathGuard
		sessionProjCtx  *projectctx.Context
		getWS           func() *hostcap.WindowState
		cleanupFn       func() error
	)
	if setup != nil {
		if setup.SystemPrompt != "" {
			sessionSystem = setup.SystemPrompt
		}
		sessionApproval = setup.Approval
		getApproval = setup.GetApproval
		sessionRedactor = setup.Redactor
		sessionGuard = setup.PathGuard
		sessionProjCtx = setup.ProjectCtx
		getWS = setup.GetWindowState
		cleanupFn = setup.Cleanup
	}
	if sessionApproval == nil && getApproval == nil {
		effMode := s.cfg.ApprovalMode
		if effMode == "" && s.cfg.Confirm {
			effMode = approval.ModeMutating
		}
		if effMode != "" && effMode != approval.ModeYOLO {
			sessionApproval = &approval.Engine{
				Mode:     effMode,
				Decider:  actionDecider,
				Redactor: sessionRedactor,
			}
		}
	}

	// Register session approval resolver BEFORE Acquire so default VM factory
	// binds the session's approval policy onto mode.Options.WithHostContext for
	// both foreground turns and background timers.
	if sessionApproval != nil || getApproval != nil {
		fixedEng := sessionApproval
		dynGet := getApproval
		s.sessionApprovals.Store(sessionID, func() *approval.Engine {
			if dynGet != nil {
				if eng := dynGet(); eng != nil {
					return eng
				}
			}
			return fixedEng
		})
	}
	baseCleanup := cleanupFn
	cleanupFn = func() error {
		s.sessionApprovals.Delete(sessionID)
		if baseCleanup != nil {
			return baseCleanup()
		}
		return nil
	}
	cleanupSetup := func() {
		_ = cleanupFn()
	}

	if _, err := s.host.Acquire(ctx, key, host.AcquireOptions{CWD: cwd}); err != nil {
		cleanupSetup()
		return acpsdk.NewSessionResponse{}, acpsdk.NewInternalError(map[string]any{
			"error": fmt.Sprintf("acquire session: %v", err),
		})
	}

	runner := newHostSessionRunnerWithOptions(s.host, key, cwd, s.cfg.DebugRecorder, hostSessionRunnerOptions{
		getWindowState:  getWS,
		bindWSInContext: s.cfg.SessionOptionsBuilder == nil,
		guard:           sessionGuard,
		approval:        sessionApproval,
		getApproval:     getApproval,
		redactor:        sessionRedactor,
	})
	runnerRefMu.Lock()
	runnerRef = runner
	runnerRefMu.Unlock()

	decider := s.cfg.PermissionDecider
	if decider == nil && s.cfg.Confirm {
		decider = &acpPermissionDecider{
			sessionID: acpsdk.SessionId(sessionID),
			getConn:   s.getConn,
		}
	}

	sessionCompactor := s.cfg.Compactor
	if setup != nil && setup.CompactorSet {
		sessionCompactor = setup.Compactor
	}
	if dc, ok := sessionCompactor.(*agent.DevCompactor); ok && dc != nil {
		cp := *dc
		if cp.State == nil {
			cp.State = runner.TaskStateProvider(sessionProjCtx)
		}
		if cp.Redact == nil && sessionRedactor != nil {
			cp.Redact = sessionRedactor.RedactOverlapping
		}
		sessionCompactor = &cp
	}

	loop, err := agent.NewLoop(agent.Config{
		Client:            s.cfg.LLMClient,
		Runner:            runner,
		Model:             s.cfg.Model,
		Protocol:          s.cfg.Protocol,
		System:            sessionSystem,
		MaxTokens:         s.cfg.MaxTokens,
		Effort:            s.cfg.Effort,
		Capabilities:      s.cfg.Capabilities,
		Compat:            s.cfg.Compat,
		ToolTimeout:       s.cfg.ToolTimeout,
		Budget:            agent.Budget{MaxSteps: s.cfg.MaxSteps, MaxToolCalls: s.cfg.MaxToolCalls, MaxDuration: s.cfg.MaxDuration, MaxTotalTokens: s.cfg.MaxTotalTokens},
		Compactor:         sessionCompactor,
		PermissionDecider: decider,
	})
	if err != nil {
		_ = s.host.CloseSession(context.Background(), key)
		cleanupSetup()
		return acpsdk.NewSessionResponse{}, acpsdk.NewInternalError(map[string]any{
			"error": fmt.Sprintf("create agent loop: %v", err),
		})
	}

	sess := &acpSession{
		id:        sessionID,
		key:       key,
		cwd:       cwd,
		runner:    runner,
		loop:      loop,
		cleanupFn: cleanupFn,
		updatedAt: time.Now().UTC(),
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		runner.MarkClosed()
		_ = s.host.CloseSession(context.Background(), key)
		_ = sess.runCleanup()
		return acpsdk.NewSessionResponse{}, acpsdk.NewInternalError(map[string]any{"error": "server is closed"})
	}
	s.sessions[sessionID] = sess
	s.mu.Unlock()

	return acpsdk.NewSessionResponse{
		SessionId: acpsdk.SessionId(sessionID),
	}, nil
}

// Prompt executes one user turn on params.SessionId, streaming updates over ACP
// `session/update` notifications and mapping `session/cancel` to soft interrupt first.
func (s *Server) Prompt(ctx context.Context, params acpsdk.PromptRequest) (acpsdk.PromptResponse, error) {
	sessionID := string(params.SessionId)
	s.mu.RLock()
	closed := s.closed
	sess := s.sessions[sessionID]
	if !closed && sess != nil {
		// Increment WaitGroup under RLock while closed==false so Close() cannot
		// race s.wg.Wait() against a concurrent Prompt entry.
		s.wg.Add(1)
	}
	s.mu.RUnlock()
	if closed {
		return acpsdk.PromptResponse{}, acpsdk.NewInternalError(map[string]any{"error": "server is closed"})
	}
	if sess == nil {
		return acpsdk.PromptResponse{}, acpsdk.NewInvalidParams(map[string]any{
			"error": fmt.Sprintf("unknown sessionId %q", sessionID),
		})
	}
	defer s.wg.Done()

	promptText := extractPromptText(params.Prompt)
	if promptText == "" {
		return acpsdk.PromptResponse{}, acpsdk.NewInvalidParams(map[string]any{
			"error": "prompt must contain at least one non-empty text or resource block",
		})
	}

	// Serialize turns per session; if an older turn was canceled, wait for it to finish.
	sess.promptMu.Lock()
	defer sess.promptMu.Unlock()

	if err := ctx.Err(); err != nil {
		return acpsdk.PromptResponse{StopReason: acpsdk.StopReasonCancelled}, nil
	}

	turnCtx, turnCancel := context.WithCancel(ctx)
	turnDone := make(chan struct{})

	sess.mu.Lock()
	if sess.closed {
		sess.mu.Unlock()
		turnCancel()
		close(turnDone)
		return acpsdk.PromptResponse{}, acpsdk.NewInvalidParams(map[string]any{
			"error": fmt.Sprintf("session %q is closed", sessionID),
		})
	}
	sess.running = true
	sess.turnCancel = turnCancel
	sess.turnDone = turnDone
	sess.updatedAt = time.Now().UTC()
	sess.mu.Unlock()

	defer func() {
		turnCancel()
		sess.mu.Lock()
		sess.running = false
		sess.turnCancel = nil
		sess.updatedAt = time.Now().UTC()
		sess.mu.Unlock()
		close(turnDone)
	}()

	defer sess.runner.clearCallArtifacts()
	emitState := &turnEmitState{}
	conn := s.getConn()
	emit := func(ev agent.Event) error {
		// The SDK cancels the prompt context too. Give already collected
		// receipts a bounded chance to reach the client and agent history.
		if ev.Type == agent.EventToolCallResult || ev.Type == agent.EventBackgroundLogs {
			var art *turnCallArtifacts
			if ev.Type == agent.EventToolCallResult && ev.ToolResult != nil {
				art = sess.runner.takeCallArtifacts(ev.ToolResult.CallID)
			}
			receiptCtx, cancel := context.WithTimeout(context.WithoutCancel(turnCtx), DefaultShutdownTimeout)
			defer cancel()
			return emitAgentEvent(receiptCtx, conn, params.SessionId, ev, emitState, art)
		}
		return emitAgentEvent(turnCtx, conn, params.SessionId, ev, emitState, nil)
	}

	turnRes, err := sess.loop.RunTurn(turnCtx, agent.TurnInput{UserMessage: promptText}, emit)
	if turnCtx.Err() != nil || turnRes.StopReason == agent.StopCanceled {
		// Per ACP spec, session/cancel MUST return StopReasonCancelled, while still
		// preserving usage, notice, and session_closed metadata from the partial turn.
		turnRes.StopReason = agent.StopCanceled
		return buildPromptResponse(turnRes, emitState)
	}
	if err != nil {
		return acpsdk.PromptResponse{}, acpsdk.NewInternalError(map[string]any{"error": err.Error()})
	}

	return buildPromptResponse(turnRes, emitState)
}

// Cancel requests soft interruption of any in-flight turn on params.SessionId.
// Because execution runs through host.Manager -> mode.Session, canceling the turn
// context triggers soft interrupt first (preserving the JS VM and variables).
func (s *Server) Cancel(_ context.Context, params acpsdk.CancelNotification) error {
	s.mu.RLock()
	sess := s.sessions[string(params.SessionId)]
	s.mu.RUnlock()
	if sess == nil {
		return nil
	}

	sess.mu.Lock()
	cancel := sess.turnCancel
	sess.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

// CloseSession cancels any ongoing work for params.SessionId and releases its
// logical session and physical VM in host.Manager.
func (s *Server) CloseSession(ctx context.Context, params acpsdk.CloseSessionRequest) (acpsdk.CloseSessionResponse, error) {
	sessionID := string(params.SessionId)
	s.mu.Lock()
	sess, ok := s.sessions[sessionID]
	if ok {
		delete(s.sessions, sessionID)
	}
	s.mu.Unlock()
	if !ok {
		return acpsdk.CloseSessionResponse{}, acpsdk.NewInvalidParams(map[string]any{
			"error": fmt.Sprintf("unknown sessionId %q", sessionID),
		})
	}

	sess.mu.Lock()
	sess.closed = true
	cancel := sess.turnCancel
	done := sess.turnDone
	running := sess.running
	sess.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if running && done != nil {
		select {
		case <-done:
		case <-ctx.Done():
		}
	}
	if sess.runner != nil {
		sess.runner.MarkClosed()
	}
	// Always use a bounded, non-canceled context to close the host session once
	// removed from s.sessions so a canceled caller ctx cannot leak the VM.
	closeCtx, closeCancel := context.WithTimeout(context.WithoutCancel(ctx), DefaultShutdownTimeout)
	defer closeCancel()
	var closeErrs []error
	if err := s.host.CloseSession(closeCtx, sess.key); err != nil && !errors.Is(err, host.ErrSessionNotFound) {
		closeErrs = append(closeErrs, err)
	}
	if err := sess.runCleanup(); err != nil {
		closeErrs = append(closeErrs, err)
	}
	if err := errors.Join(closeErrs...); err != nil {
		return acpsdk.CloseSessionResponse{}, acpsdk.NewInternalError(map[string]any{"error": err.Error()})
	}
	return acpsdk.CloseSessionResponse{}, nil
}

// ListSessions lists active ACP sessions managed by this server.
func (s *Server) ListSessions(_ context.Context, params acpsdk.ListSessionsRequest) (acpsdk.ListSessionsResponse, error) {
	s.mu.RLock()
	list := make([]*acpSession, 0, len(s.sessions))
	for _, sess := range s.sessions {
		list = append(list, sess)
	}
	s.mu.RUnlock()

	filterCwd := ""
	if params.Cwd != nil {
		filterCwd = host.ResolveWorkspaceDir(strings.TrimSpace(*params.Cwd))
	}

	var infos []acpsdk.SessionInfo
	for _, sess := range list {
		if filterCwd != "" && sess.cwd != filterCwd {
			continue
		}
		sess.mu.Lock()
		updated := sess.updatedAt.UTC().Format(time.RFC3339)
		sess.mu.Unlock()
		infos = append(infos, acpsdk.SessionInfo{
			SessionId: acpsdk.SessionId(sess.id),
			Cwd:       sess.cwd,
			UpdatedAt: &updated,
		})
	}
	slices.SortFunc(infos, func(a, b acpsdk.SessionInfo) int {
		return strings.Compare(string(a.SessionId), string(b.SessionId))
	})
	if infos == nil {
		infos = []acpsdk.SessionInfo{}
	}
	return acpsdk.ListSessionsResponse{Sessions: infos}, nil
}

// DeleteSession is not advertised in AgentCapabilities.
func (s *Server) DeleteSession(_ context.Context, _ acpsdk.DeleteSessionRequest) (acpsdk.DeleteSessionResponse, error) {
	return acpsdk.DeleteSessionResponse{}, acpsdk.NewMethodNotFound(acpsdk.AgentMethodSessionDelete)
}

// ResumeSession is not advertised in AgentCapabilities.
func (s *Server) ResumeSession(_ context.Context, _ acpsdk.ResumeSessionRequest) (acpsdk.ResumeSessionResponse, error) {
	return acpsdk.ResumeSessionResponse{}, acpsdk.NewMethodNotFound(acpsdk.AgentMethodSessionResume)
}

// SetSessionConfigOption is not advertised in AgentCapabilities.
func (s *Server) SetSessionConfigOption(_ context.Context, _ acpsdk.SetSessionConfigOptionRequest) (acpsdk.SetSessionConfigOptionResponse, error) {
	return acpsdk.SetSessionConfigOptionResponse{}, acpsdk.NewMethodNotFound(acpsdk.AgentMethodSessionSetConfigOption)
}

// SetSessionMode is not advertised in AgentCapabilities.
func (s *Server) SetSessionMode(_ context.Context, _ acpsdk.SetSessionModeRequest) (acpsdk.SetSessionModeResponse, error) {
	return acpsdk.SetSessionModeResponse{}, acpsdk.NewMethodNotFound(acpsdk.AgentMethodSessionSetMode)
}

// bootstrapSessionVM silently executes host-provided bootstrap scripts (preset
// convenience globals and global `user` binding) on a newly created mode.Session
// without incrementing turn_seq or binding _ / _<n> / _error.
func bootstrapSessionVM(ctx context.Context, sess *mode.Session, scripts []string) error {
	if sess == nil || sess.Closed() {
		return nil
	}
	for _, script := range scripts {
		if strings.TrimSpace(script) == "" {
			continue
		}
		if err := sess.Bootstrap(ctx, script); err != nil {
			return err
		}
	}
	return nil
}

func unwrapModeSession(vm host.VM) *mode.Session {
	for vm != nil {
		if mvm, ok := vm.(*host.ModeVM); ok {
			return mvm.Session()
		}
		u, ok := vm.(interface{ UnwrapVM() host.VM })
		if !ok {
			return nil
		}
		vm = u.UnwrapVM()
	}
	return nil
}

func wrapVMFactoryWithBootstrap(base host.VMFactory, scripts []string) host.VMFactory {
	if base == nil || len(scripts) == 0 {
		return base
	}
	cloned := slices.Clone(scripts)
	return func(ctx context.Context, spec host.VMSpec) (host.VM, error) {
		vm, err := base(ctx, spec)
		if err != nil {
			return nil, err
		}
		if sess := unwrapModeSession(vm); sess != nil {
			if bErr := bootstrapSessionVM(ctx, sess, cloned); bErr != nil {
				_ = vm.Close()
				return nil, fmt.Errorf("acp: bootstrap session: %w", bErr)
			}
		}
		return vm, nil
	}
}
