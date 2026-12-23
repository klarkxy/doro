package mcpserver

import (
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/doro/internal/debuglog"
	"github.com/klarkxy/doro/mode"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

//go:embed doro.png
var serverIcon []byte

const (
	// RunCodeToolName is the sole MCP tool exposed by doro mcp in v0.1.
	RunCodeToolName = "run_code"

	// DefaultMaxSessions is the default cap on concurrent named sessions.
	DefaultMaxSessions = 16

	// DefaultTimeout is the default per-call execution timeout for doro mcp (120s).
	DefaultTimeout = 120 * time.Second

	// DefaultMaxLogBytes is the default foreground/background log budget for doro mcp (32 KiB).
	DefaultMaxLogBytes = 32 * 1024

	maxTimedOutHistory = 1024
)

// ErrTrustModeRequired is returned when starting the MCP server without explicit --trust-mode.
var ErrTrustModeRequired = errors.New("refusing to start doro mcp without --trust-mode: v0.1 executes JavaScript in-process without isolation or approval; pass --trust-mode to acknowledge trusted execution")

// Config configures the MCP stdio server.
type Config struct {
	// Version is advertised in the MCP server Implementation metadata.
	Version string

	// TrustMode must be explicitly true to start the server (--trust-mode).
	TrustMode bool

	// ModulesDir optionally mounts a local directory as read-only virtual CommonJS modules.
	// When empty (and Modules is nil), no modules are available to require().
	ModulesDir string

	// Modules optionally supplies a pre-built controlled module registry (e.g. in tests).
	// When non-nil, it takes precedence over ModulesDir.
	Modules mode.ModuleRegistry

	// HasLocalModules indicates that a caller-supplied Modules registry already
	// includes a local directory loader (such as --modules-dir wired by the CLI).
	HasLocalModules bool

	// MaxSessions bounds the number of active named sessions. Zero uses DefaultMaxSessions (16).
	MaxSessions int

	// Timeout bounds each run_code execution. Zero uses DefaultTimeout (120s)
	// unless NoTimeout is true.
	Timeout time.Duration

	// NoTimeout disables the default per-call timeout (equivalent to --timeout 0).
	NoTimeout bool

	// InterruptGrace optionally overrides soft-interrupt grace duration before
	// destroying an unresponsive session. Zero uses mode.DefaultInterruptGrace.
	InterruptGrace time.Duration

	// MaxResultBytes bounds serialized JSON results and previews. Zero uses mode.DefaultMaxResultBytes (64 KiB).
	MaxResultBytes int

	// MaxLogBytes bounds foreground logs and background_logs buffers. Zero uses DefaultMaxLogBytes (32 KiB).
	MaxLogBytes int

	// ModuleLimits optionally bounds CommonJS loading depth, count, and total bytes per session.
	ModuleLimits mode.ModuleLimits

	// InputLimits optionally bounds host-boundary payload size and nesting depth per session.
	// Zero uses mode defaults (32 MiB / depth 128).
	InputLimits mode.InputLimits

	// DebugRecorder optionally records execution telemetry in `-tags debug` builds.
	// In standard release builds this is always a no-op.
	DebugRecorder *debuglog.Recorder
}

// RunCodeInput defines the MCP input schema for the run_code tool.
type RunCodeInput struct {
	Code      string         `json:"code" jsonschema:"JavaScript source code to evaluate in the session"`
	Inputs    map[string]any `json:"inputs,omitempty" jsonschema:"Optional JSON object exposed to the script as per-turn inputs"`
	Session   string         `json:"session,omitempty" jsonschema:"Optional named session to persist variables across calls; omit for an ephemeral one-shot window"`
	TimeoutMS *int64         `json:"timeout_ms,omitempty" jsonschema:"Optional per-call execution timeout in milliseconds (0 = no timeout; overrides server default)"`
}

// RunCodeOutput defines the structured JSON response for the run_code tool.
type RunCodeOutput struct {
	Session                 string          `json:"session,omitempty"`
	SessionID               string          `json:"session_id,omitempty"`
	SessionRebuilt          bool            `json:"session_rebuilt,omitempty"`
	Notice                  string          `json:"notice,omitempty"`
	StatePartial            bool            `json:"state_partial,omitempty"`
	SessionClosed           bool            `json:"session_closed,omitempty"`
	Status                  string          `json:"status"`
	HasResult               bool            `json:"has_result"`
	Result                  any             `json:"result,omitempty"`
	Preview                 bool            `json:"preview,omitempty"`
	Truncated               bool            `json:"truncated,omitempty"`
	IsNull                  bool            `json:"is_null,omitempty"`
	IsUndefined             bool            `json:"is_undefined,omitempty"`
	Logs                    []mode.LogEntry `json:"logs,omitempty"`
	LogsTruncated           bool            `json:"logs_truncated,omitempty"`
	LogsDropped             int             `json:"logs_dropped,omitempty"`
	BackgroundLogs          []mode.LogEntry `json:"background_logs,omitempty"`
	BackgroundLogsTruncated bool            `json:"background_logs_truncated,omitempty"`
	BackgroundLogsDropped   int             `json:"background_logs_dropped,omitempty"`
	Error                   *mode.Error     `json:"error,omitempty"`
}

// Server exposes doro mode over MCP stdio with a single run_code tool.
type Server struct {
	cfg            Config
	modeOpts       mode.Options
	defaultTimeout time.Duration
	maxSessions    int
	debugRec       *debuglog.Recorder
	mcpServer      *mcp.Server

	mu              sync.Mutex
	sessions        map[string]*mode.Session
	destroyedReason map[string]string
	closed          bool
}

// New validates cfg, mounts any configured --modules-dir, and creates a ready MCP Server.
func New(cfg Config) (*Server, error) {
	if !cfg.TrustMode {
		return nil, ErrTrustModeRequired
	}
	if cfg.MaxSessions < 0 {
		return nil, fmt.Errorf("invalid --max-sessions %d: must be >= 1", cfg.MaxSessions)
	}
	if cfg.Timeout < 0 {
		return nil, fmt.Errorf("invalid --timeout %s: must be >= 0", cfg.Timeout)
	}
	if cfg.MaxResultBytes < 0 {
		return nil, fmt.Errorf("invalid --max-result-bytes %d: must be > 0", cfg.MaxResultBytes)
	}
	if cfg.MaxLogBytes < 0 {
		return nil, fmt.Errorf("invalid --max-log-bytes %d: must be > 0", cfg.MaxLogBytes)
	}

	maxSessions := cfg.MaxSessions
	if maxSessions == 0 {
		maxSessions = DefaultMaxSessions
	}
	timeout := cfg.Timeout
	if cfg.NoTimeout {
		timeout = 0
	} else if timeout == 0 {
		timeout = DefaultTimeout
	}
	maxResultBytes := cfg.MaxResultBytes
	if maxResultBytes == 0 {
		maxResultBytes = mode.DefaultMaxResultBytes
	}
	maxLogBytes := cfg.MaxLogBytes
	if maxLogBytes == 0 {
		maxLogBytes = DefaultMaxLogBytes
	}

	reg := cfg.Modules
	hasLocalModules := cfg.HasLocalModules
	if reg == nil && strings.TrimSpace(cfg.ModulesDir) != "" {
		dirReg, err := NewDirModuleRegistry(cfg.ModulesDir)
		if err != nil {
			return nil, err
		}
		reg = dirReg
		hasLocalModules = true
	}

	ver := strings.TrimSpace(cfg.Version)
	if ver == "" {
		ver = "v0.1.0-dev"
	}

	s := &Server{
		cfg: cfg,
		modeOpts: mode.Options{
			InterruptGrace:        cfg.InterruptGrace,
			Modules:               reg,
			ModuleLimits:          cfg.ModuleLimits,
			InputLimits:           cfg.InputLimits,
			MaxResultBytes:        maxResultBytes,
			MaxLogBytes:           maxLogBytes,
			MaxBackgroundLogBytes: maxLogBytes,
		},
		defaultTimeout:  timeout,
		maxSessions:     maxSessions,
		debugRec:        cfg.DebugRecorder,
		sessions:        make(map[string]*mode.Session),
		destroyedReason: make(map[string]string),
	}

	toolDesc, serverInstructions := describeMCPCapabilities(reg, hasLocalModules)

	s.mcpServer = mcp.NewServer(&mcp.Implementation{
		Name:    "doro",
		Version: ver,
		Icons: []mcp.Icon{{
			Source:   "data:image/png;base64," + base64.StdEncoding.EncodeToString(serverIcon),
			MIMEType: "image/png",
			Sizes:    []string{"64x64"},
		}},
	}, &mcp.ServerOptions{
		Instructions: serverInstructions,
	})

	mcp.AddTool(s.mcpServer, &mcp.Tool{
		Name:        RunCodeToolName,
		Description: toolDesc,
		InputSchema: runCodeInputSchema,
	}, s.handleRunCode)

	return s, nil
}

func describeMCPCapabilities(reg mode.ModuleRegistry, hasModulesDir bool) (toolDesc, serverInstructions string) {
	var native []string
	if reg != nil {
		native = reg.ListNative()
	}

	var mountParts []string
	if len(native) > 0 {
		mountParts = append(mountParts, fmt.Sprintf("mounted modules (%s)", strings.Join(native, ", ")))
	}
	if hasModulesDir {
		mountParts = append(mountParts, "local virtual modules")
	}

	if len(mountParts) > 0 {
		mounted := strings.Join(mountParts, " and ")
		toolDesc = fmt.Sprintf(
			"Execute JavaScript in a powerful, open-ended doro window with require() access to %s. "+
				"Omit session for a one-shot run, or provide a session name to keep variables and state across calls. "+
				"Reach for this whenever writing code is cleaner, faster, or more expressive than chaining individual tools—such as multi-step analysis, batch inspection, data processing, scripting, or open-ended exploration.",
			mounted,
		)
		serverInstructions = fmt.Sprintf(
			"doro provides a powerful, open-ended JavaScript window via run_code with require() access to %s. "+
				"Feel free to reach for it whenever solving a task in code is cleaner or faster than chaining separate tools; use a named session to keep state across turns.",
			mounted,
		)
		return toolDesc, serverInstructions
	}

	toolDesc = "Execute JavaScript in a flexible, open-ended doro window. " +
		"Omit session for a one-shot run, or provide a session name to keep variables and state across calls. " +
		"Reach for this whenever writing code is cleaner or faster for computation, parsing, transformation, or multi-step exploration."
	serverInstructions = "doro provides a flexible, open-ended JavaScript window via run_code. " +
		"Feel free to reach for it for computation, parsing, data transformation, or multi-step exploration; use a named session to keep state across turns."
	return toolDesc, serverInstructions
}

var runCodeInputSchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"code": {
			"type": "string",
			"description": "JavaScript source code to evaluate in the session"
		},
		"inputs": {
			"type": ["object", "null"],
			"description": "Optional JSON object exposed to the script as per-turn inputs"
		},
		"session": {
			"type": "string",
			"description": "Optional named session to persist variables across calls; omit for an ephemeral one-shot window"
		},
		"timeout_ms": {
			"type": "integer",
			"minimum": 0,
			"description": "Optional per-call execution timeout in milliseconds (0 disables timeout; overrides server default)"
		}
	},
	"required": ["code"],
	"additionalProperties": false
}`)

// Config returns the configuration used to create this Server.
func (s *Server) Config() Config {
	return s.cfg
}

// ActiveSessions returns the number of currently active named sessions.
func (s *Server) ActiveSessions() int {
	s.mu.Lock()
	n := len(s.sessions)
	s.mu.Unlock()
	return n
}

// Serve runs the MCP server over stdin/stdout and closes all active sessions on exit.
func (s *Server) Serve(ctx context.Context) error {
	return s.ServeTransport(ctx, &mcp.StdioTransport{})
}

// ServeTransport runs the MCP server over the provided transport and closes all active sessions on exit.
func (s *Server) ServeTransport(ctx context.Context, transport mcp.Transport) error {
	if !s.cfg.TrustMode {
		return ErrTrustModeRequired
	}
	if ctx == nil {
		ctx = context.Background()
	}
	defer s.Close()
	return s.mcpServer.Run(ctx, transport)
}

// Close closes all active named sessions and prevents new sessions from being created.
// It is safe to call repeatedly.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	active := make([]*mode.Session, 0, len(s.sessions))
	for name, sess := range s.sessions {
		active = append(active, sess)
		delete(s.sessions, name)
	}
	s.destroyedReason = nil
	s.mu.Unlock()

	for _, sess := range active {
		_ = sess.Close()
	}
	return nil
}

func (s *Server) handleRunCode(ctx context.Context, _ *mcp.CallToolRequest, in RunCodeInput) (*mcp.CallToolResult, RunCodeOutput, error) {
	var start time.Time
	if debuglog.Enabled && s.debugRec != nil {
		start = time.Now()
	}

	sessionName := strings.TrimSpace(in.Session)
	callTimeout := s.defaultTimeout
	if in.TimeoutMS != nil {
		const maxTimeoutMS = int64(math.MaxInt64 / time.Millisecond)
		if *in.TimeoutMS < 0 || *in.TimeoutMS > maxTimeoutMS {
			out := RunCodeOutput{
				Session: sessionName,
				Status:  string(mode.StatusInvalidInput),
				Error: &mode.Error{
					Status:  mode.StatusInvalidInput,
					Message: fmt.Sprintf("invalid timeout_ms %d: must be between 0 and %d", *in.TimeoutMS, maxTimeoutMS),
				},
			}
			if debuglog.Enabled && s.debugRec != nil {
				s.recordRunCode(start, in, out, true)
			}
			return buildToolResult(out, true)
		}
		if *in.TimeoutMS == 0 {
			callTimeout = 0
		} else {
			callTimeout = time.Duration(*in.TimeoutMS) * time.Millisecond
		}
	}

	req := mode.Request{
		Code:    in.Code,
		Inputs:  in.Inputs,
		Timeout: callTimeout,
	}

	if sessionName == "" {
		res, err := mode.Run(ctx, s.modeOpts, req)
		out := buildRunCodeOutput("", res, false, "")
		// Ephemeral sessions are always closed immediately after mode.Run finishes.
		out.SessionClosed = true
		if debuglog.Enabled && s.debugRec != nil {
			s.recordRunCode(start, in, out, err != nil)
		}
		return buildToolResult(out, err != nil)
	}

	sess, rebuilt, notice, capErr := s.acquireNamedSession(sessionName)
	if capErr != nil {
		status := "session_error"
		if errors.Is(capErr, errMaxSessionsReached) {
			status = "max_sessions_exceeded"
		} else if errors.Is(capErr, mode.ErrClosed) {
			status = string(mode.StatusClosed)
		}
		out := RunCodeOutput{
			Session: sessionName,
			Status:  status,
			Error: &mode.Error{
				Status:  mode.Status(status),
				Message: capErr.Error(),
			},
		}
		if debuglog.Enabled && s.debugRec != nil {
			s.recordRunCode(start, in, out, true)
		}
		return buildToolResult(out, true)
	}

	res, err := sess.Submit(ctx, req)
	if res.SessionClosed {
		reason := "was destroyed"
		switch res.Status {
		case mode.StatusTimeout:
			reason = "timed out and was destroyed"
		case mode.StatusCanceled, mode.StatusInterrupted:
			reason = "was interrupted and destroyed"
		}
		s.evictNamedSession(sessionName, sess, reason)
	} else if (res.Status == mode.StatusTimeout || res.Status == mode.StatusInterrupted) && notice == "" {
		notice = fmt.Sprintf("Execution stopped mid-turn (%s); partial state may have changed, and named session %q and its variables were preserved.", res.Status, sessionName)
	}

	out := buildRunCodeOutput(sessionName, res, rebuilt, notice)
	if debuglog.Enabled && s.debugRec != nil {
		s.recordRunCode(start, in, out, err != nil)
	}
	return buildToolResult(out, err != nil)
}

func (s *Server) recordRunCode(start time.Time, in RunCodeInput, out RunCodeOutput, isError bool) {
	ev := debuglog.Execution{
		Session:                 out.Session,
		SessionID:               out.SessionID,
		SessionRebuilt:          out.SessionRebuilt,
		SessionClosed:           out.SessionClosed,
		Code:                    in.Code,
		Inputs:                  in.Inputs,
		Duration:                time.Since(start),
		Status:                  out.Status,
		IsError:                 isError,
		HasResult:               out.HasResult,
		Result:                  out.Result,
		IsNull:                  out.IsNull,
		IsUndefined:             out.IsUndefined,
		Preview:                 out.Preview,
		Truncated:               out.Truncated,
		LogsCount:               len(out.Logs),
		LogsTruncated:           out.LogsTruncated,
		LogsDropped:             out.LogsDropped,
		BackgroundLogsCount:     len(out.BackgroundLogs),
		BackgroundLogsTruncated: out.BackgroundLogsTruncated,
		BackgroundLogsDropped:   out.BackgroundLogsDropped,
		Notice:                  out.Notice,
	}
	if out.Error != nil {
		ev.ErrorStatus = string(out.Error.Status)
		ev.ErrorMessage = out.Error.Message
		ev.ErrorFilename = out.Error.Filename
		ev.ErrorLine = out.Error.Line
		ev.ErrorColumn = out.Error.Column
	}
	s.debugRec.Record(ev)
}

func buildToolResult(out RunCodeOutput, isError bool) (*mcp.CallToolResult, RunCodeOutput, error) {
	if !isError {
		return nil, out, nil
	}
	raw, err := json.Marshal(out)
	if err != nil {
		raw = []byte(fmt.Sprintf(`{"status":%q}`, out.Status))
	}
	return &mcp.CallToolResult{
		IsError:           true,
		StructuredContent: out,
		Content:           []mcp.Content{&mcp.TextContent{Text: string(raw)}},
	}, out, nil
}

var errMaxSessionsReached = errors.New("maximum number of active sessions reached")

func (s *Server) acquireNamedSession(name string) (sess *mode.Session, rebuilt bool, notice string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return nil, false, "", mode.ErrClosed
	}

	if existing, ok := s.sessions[name]; ok {
		if !existing.Closed() {
			return existing, false, "", nil
		}
		delete(s.sessions, name)
	}

	if len(s.sessions) >= s.maxSessions {
		for k, existing := range s.sessions {
			if existing.Closed() {
				delete(s.sessions, k)
			}
		}
	}
	if len(s.sessions) >= s.maxSessions {
		return nil, false, "", fmt.Errorf("%w (%d): wait for an existing session to expire or use ephemeral execution", errMaxSessionsReached, s.maxSessions)
	}

	fresh, err := mode.New(s.modeOpts)
	if err != nil {
		return nil, false, "", fmt.Errorf("create session %q: %w", name, err)
	}
	s.sessions[name] = fresh

	if reason, ok := s.destroyedReason[name]; ok {
		rebuilt = true
		delete(s.destroyedReason, name)
		notice = fmt.Sprintf("Previous session %q %s; a fresh session was created and all previous variables were lost.", name, reason)
	}
	return fresh, rebuilt, notice, nil
}

func (s *Server) evictNamedSession(name string, target *mode.Session, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if current, ok := s.sessions[name]; ok && current == target {
		delete(s.sessions, name)
		if reason != "" && !s.closed {
			if len(s.destroyedReason) >= maxTimedOutHistory {
				clear(s.destroyedReason)
			}
			s.destroyedReason[name] = reason
		}
	}
}

func buildRunCodeOutput(sessionName string, res mode.Result, rebuilt bool, notice string) RunCodeOutput {
	return RunCodeOutput{
		Session:                 sessionName,
		SessionID:               res.SessionID,
		SessionRebuilt:          rebuilt,
		Notice:                  notice,
		StatePartial:            res.StatePartial,
		SessionClosed:           res.SessionClosed,
		Status:                  string(res.Status),
		HasResult:               res.HasResult,
		Result:                  res.Value,
		Preview:                 res.Preview,
		Truncated:               res.Truncated,
		IsNull:                  res.IsNull,
		IsUndefined:             res.IsUndefined,
		Logs:                    res.Logs,
		LogsTruncated:           res.LogsTruncated,
		LogsDropped:             res.LogsDropped,
		BackgroundLogs:          res.BackgroundLogs,
		BackgroundLogsTruncated: res.BackgroundLogsTruncated,
		BackgroundLogsDropped:   res.BackgroundLogsDropped,
		Error:                   res.Error,
	}
}
