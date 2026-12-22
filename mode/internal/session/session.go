package session

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/klarkxy/doro/mode/internal/engine"
	"github.com/klarkxy/doro/mode/internal/modules"
)

// Default session limits per v0.1 contract.
const (
	// DefaultTimeout is applied to Submit calls that have neither Request.Timeout
	// nor a deadline on ctx when Options.DefaultTimeout is zero.
	DefaultTimeout = 30 * time.Second

	// DefaultMaxResultBytes is the default maximum byte size for JSON results and previews (64 KiB).
	DefaultMaxResultBytes = engine.DefaultMaxResultBytes

	// DefaultMaxCallStackSize is the default maximum JS function call depth per session (256).
	DefaultMaxCallStackSize = engine.DefaultMaxCallStackSize

	// DefaultMaxLogBytes is the default maximum byte size for per-turn foreground console logs (16 KiB).
	DefaultMaxLogBytes = 16 * 1024

	// DefaultMaxBackgroundLogBytes is the default maximum byte size for buffered background logs (16 KiB).
	DefaultMaxBackgroundLogBytes = 16 * 1024
)

// Status classifies the outcome of a Session.Submit call.
type Status string

const (
	StatusCompleted    Status = "completed"
	StatusInvalidInput Status = "invalid_input"
	StatusSyntaxError  Status = "syntax_error"
	StatusRuntimeError Status = "runtime_error"
	StatusTimeout      Status = "timeout"
	StatusCanceled     Status = "canceled"
	StatusClosed       Status = "closed"
	StatusBusy         Status = "busy"
)

var (
	// ErrSyntax indicates a JS parse or early static error; no code was executed.
	ErrSyntax = errors.New("doro: syntax error")

	// ErrRuntime indicates an uncaught JS exception or rejected Promise during execution.
	ErrRuntime = errors.New("doro: runtime error")

	// ErrTimeout indicates execution exceeded its deadline and the session was destroyed.
	ErrTimeout = errors.New("doro: execution timed out")

	// ErrCanceled indicates execution was canceled by context and the session was destroyed.
	ErrCanceled = errors.New("doro: execution canceled")

	// ErrClosed indicates the session has already been closed or was closed during execution.
	ErrClosed = errors.New("doro: session is closed")

	// ErrBusy indicates another Submit is currently running in this session.
	ErrBusy = errors.New("doro: session is busy")
)

// StackFrame describes a single user-source JS stack frame without exposing engine internals.
type StackFrame struct {
	FuncName string `json:"func_name,omitempty"`
	Filename string `json:"filename,omitempty"`
	Line     int    `json:"line,omitempty"`
	Column   int    `json:"column,omitempty"`
}

// Error is the structured error returned by Session.Submit.
// Callers can distinguish failure kinds via Status, errors.Is against Err*, or errors.As.
type Error struct {
	Status        Status       `json:"status"`
	Message       string       `json:"message"`
	Filename      string       `json:"filename,omitempty"`
	Line          int          `json:"line,omitempty"`
	Column        int          `json:"column,omitempty"`
	Stack         []StackFrame `json:"stack,omitempty"`
	SessionClosed bool         `json:"session_closed,omitempty"`
	Cause         error        `json:"-"`
}

func (e *Error) Error() string {
	if e.Line > 0 {
		return fmt.Sprintf("%s: %s (%s:%d:%d)", e.Status, e.Message, e.Filename, e.Line, e.Column)
	}
	return fmt.Sprintf("%s: %s", e.Status, e.Message)
}

func (e *Error) Unwrap() []error {
	sentinel := statusSentinel(e.Status)
	if sentinel == nil {
		if e.Cause == nil {
			return nil
		}
		return []error{e.Cause}
	}
	if e.Cause == nil || e.Cause == sentinel {
		return []error{sentinel}
	}
	return []error{sentinel, e.Cause}
}

func statusSentinel(st Status) error {
	switch st {
	case StatusInvalidInput:
		return ErrInvalidInput
	case StatusSyntaxError:
		return ErrSyntax
	case StatusRuntimeError:
		return ErrRuntime
	case StatusTimeout:
		return ErrTimeout
	case StatusCanceled:
		return ErrCanceled
	case StatusClosed:
		return ErrClosed
	case StatusBusy:
		return ErrBusy
	default:
		return nil
	}
}

// LogEntry represents a console log line or background runtime diagnostic entry.
type LogEntry struct {
	Level   string `json:"level"`
	Message string `json:"message"`
}

// Options configures a new Session.
type Options struct {
	// DefaultTimeout is applied to Submit calls that have neither Request.Timeout
	// nor a deadline on ctx. Zero uses DefaultTimeout (30s).
	DefaultTimeout time.Duration

	// Modules provides an optional controlled module registry exposed to require().
	Modules modules.Registry

	// InputLimits bounds nesting depth and estimated byte size of structured values
	// crossing the Go <-> JS boundary. Zero values use defaults (depth 32, 1 MiB).
	InputLimits InputLimits

	// ModuleLimits bounds CommonJS module loading depth, distinct module count,
	// and total source bytes loaded per session. Zero values use defaults.
	ModuleLimits modules.Limits

	// MaxResultBytes bounds serialized JSON results and preview strings returned
	// from Submit. Zero uses DefaultMaxResultBytes (64 KiB).
	MaxResultBytes int

	// MaxCallStackSize bounds maximum JS function call depth per session.
	// Zero or negative values use DefaultMaxCallStackSize (256).
	MaxCallStackSize int

	// MaxLogBytes bounds per-turn foreground console logs. Zero uses DefaultMaxLogBytes (16 KiB).
	MaxLogBytes int

	// MaxBackgroundLogBytes bounds background timer logs and unhandled Promise rejections
	// buffered between turns. Zero uses DefaultMaxBackgroundLogBytes (16 KiB).
	MaxBackgroundLogBytes int
}

// Request describes one turn submitted to a Session.
type Request struct {
	Code    string
	Inputs  map[string]any
	Timeout time.Duration
}

// Result describes the host-facing outcome of one Session.Submit call.
type Result struct {
	SessionID               string     `json:"session_id,omitempty"`
	Status                  Status     `json:"status"`
	HasResult               bool       `json:"has_result"`
	Value                   any        `json:"result,omitempty"`
	Preview                 bool       `json:"preview,omitempty"`
	Truncated               bool       `json:"truncated,omitempty"`
	IsNull                  bool       `json:"is_null,omitempty"`
	IsUndefined             bool       `json:"is_undefined,omitempty"`
	Logs                    []LogEntry `json:"logs,omitempty"`
	LogsTruncated           bool       `json:"logs_truncated,omitempty"`
	LogsDropped             int        `json:"logs_dropped,omitempty"`
	BackgroundLogs          []LogEntry `json:"background_logs,omitempty"`
	BackgroundLogsTruncated bool       `json:"background_logs_truncated,omitempty"`
	BackgroundLogsDropped   int        `json:"background_logs_dropped,omitempty"`
	SessionClosed           bool       `json:"session_closed,omitempty"`
	Error                   *Error     `json:"error,omitempty"`
}

// Session is a host-facing persistent JS execution window.
// Only one foreground Submit runs at a time; concurrent submits return ErrBusy.
// Execution timeout or cancellation destroys the session to avoid partial/corrupted state.
type Session struct {
	id             string
	rt             *engine.Runtime
	defaultTimeout time.Duration

	mu       sync.Mutex
	busy     bool
	closed   bool
	turnLogs boundedLogBuffer
	bgLogs   boundedLogBuffer
}

// New creates a new persistent JS Session with a unique, non-reusable instance ID.
func New(opts Options) (*Session, error) {
	defaultTimeout := opts.DefaultTimeout
	if defaultTimeout <= 0 {
		defaultTimeout = DefaultTimeout
	}
	maxLogBytes := opts.MaxLogBytes
	if maxLogBytes <= 0 {
		maxLogBytes = DefaultMaxLogBytes
	}
	maxBgLogBytes := opts.MaxBackgroundLogBytes
	if maxBgLogBytes <= 0 {
		maxBgLogBytes = DefaultMaxBackgroundLogBytes
	}

	s := &Session{
		id:             newSessionID(),
		defaultTimeout: defaultTimeout,
		turnLogs:       newBoundedLogBuffer(maxLogBytes),
		bgLogs:         newBoundedLogBuffer(maxBgLogBytes),
	}

	rt, err := engine.NewRuntime(engine.RuntimeOptions{
		Modules:          opts.Modules,
		InputLimits:      opts.InputLimits,
		ModuleLimits:     opts.ModuleLimits,
		MaxResultBytes:   opts.MaxResultBytes,
		MaxCallStackSize: opts.MaxCallStackSize,
		OnConsole: func(entry engine.ConsoleEntry) {
			s.appendConsole(LogEntry{Level: entry.Level, Message: entry.Message}, entry.Background)
		},
		OnTimerError: func(evalErr *engine.EvalError) {
			if evalErr == nil {
				return
			}
			s.appendBackground(LogEntry{
				Level:   "error",
				Message: "timer error: " + evalErr.Error(),
			})
		},
		OnUnhandledRejection: func(evt engine.PromiseRejectionEvent) {
			msg := evt.Reason
			if evt.Err != nil {
				msg = evt.Err.Error()
			}
			s.appendBackground(LogEntry{
				Level:   "error",
				Message: "unhandled promise rejection: " + msg,
			})
		},
	})
	if err != nil {
		return nil, err
	}
	s.rt = rt
	return s, nil
}

// Run executes a single turn in an ephemeral Session (New -> Submit -> Close).
// Its returned Result and error match explicit New, Submit, and Close calls.
func Run(ctx context.Context, opts Options, req Request) (Result, error) {
	sess, err := New(opts)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = sess.Close() }()
	return sess.Submit(ctx, req)
}

// ID returns the unique, non-reusable instance identifier of this Session.
func (s *Session) ID() string {
	return s.id
}

func (s *Session) appendConsole(entry LogEntry, background bool) {
	s.mu.Lock()
	if s.busy && !background {
		s.turnLogs.append(entry)
	} else {
		s.bgLogs.append(entry)
	}
	s.mu.Unlock()
}

func (s *Session) appendBackground(entry LogEntry) {
	s.mu.Lock()
	s.bgLogs.append(entry)
	s.mu.Unlock()
}

// Closed reports whether the session has been closed.
func (s *Session) Closed() bool {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	return closed
}

// Submit evaluates one JS turn synchronously in the session.
// It returns structured Status and typed errors distinguishing syntax error,
// runtime error, timeout, cancellation, closed, and busy states.
func (s *Session) Submit(ctx context.Context, req Request) (Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		se := &Error{
			Status:        StatusClosed,
			Message:       "session is closed",
			SessionClosed: true,
		}
		return Result{
			SessionID:     s.id,
			Status:        StatusClosed,
			SessionClosed: true,
			Error:         se,
		}, se
	}
	if s.busy {
		s.mu.Unlock()
		se := &Error{
			Status:  StatusBusy,
			Message: "session is busy executing another request",
		}
		return Result{
			SessionID: s.id,
			Status:    StatusBusy,
			Error:     se,
		}, se
	}
	s.busy = true
	bgSnap := s.bgLogs.drain()
	s.turnLogs.drain()
	s.mu.Unlock()

	var finished bool
	finishTurn := func() logSnapshot {
		s.mu.Lock()
		defer s.mu.Unlock()
		if finished {
			return logSnapshot{}
		}
		finished = true
		snap := s.turnLogs.drain()
		s.busy = false
		return snap
	}
	defer func() {
		if !finished {
			finishTurn()
		}
	}()

	execCtx := ctx
	var cancel context.CancelFunc
	timeout := req.Timeout
	if timeout <= 0 {
		if _, hasDeadline := ctx.Deadline(); !hasDeadline && s.defaultTimeout > 0 {
			timeout = s.defaultTimeout
		}
	}
	if timeout > 0 {
		execCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	execRes, err := s.rt.Eval(execCtx, req.Code, req.Inputs)
	if err == nil {
		turnSnap := finishTurn()
		return Result{
			SessionID:               s.id,
			Status:                  StatusCompleted,
			HasResult:               execRes.HasResult,
			Value:                   execRes.Value,
			Preview:                 execRes.Preview,
			Truncated:               execRes.Truncated,
			IsNull:                  execRes.IsNull,
			IsUndefined:             execRes.IsUndef,
			Logs:                    turnSnap.entries,
			LogsTruncated:           turnSnap.truncated,
			LogsDropped:             turnSnap.dropped,
			BackgroundLogs:          bgSnap.entries,
			BackgroundLogsTruncated: bgSnap.truncated,
			BackgroundLogsDropped:   bgSnap.dropped,
			SessionClosed:           s.Closed(),
		}, nil
	}

	return s.mapSubmitError(execCtx, err, bgSnap, finishTurn)
}

func (s *Session) mapSubmitError(execCtx context.Context, err error, bgSnap logSnapshot, finishTurn func() logSnapshot) (Result, error) {
	makeErrorResult := func(turnSnap logSnapshot, se *Error) (Result, error) {
		return Result{
			SessionID:               s.id,
			Status:                  se.Status,
			Logs:                    turnSnap.entries,
			LogsTruncated:           turnSnap.truncated,
			LogsDropped:             turnSnap.dropped,
			BackgroundLogs:          bgSnap.entries,
			BackgroundLogsTruncated: bgSnap.truncated,
			BackgroundLogsDropped:   bgSnap.dropped,
			SessionClosed:           se.SessionClosed,
			Error:                   se,
		}, se
	}

	if errors.Is(err, engine.ErrRuntimeClosed) || s.Closed() {
		turnSnap := finishTurn()
		se := &Error{
			Status:        StatusClosed,
			Message:       "session is closed",
			SessionClosed: true,
			Cause:         err,
		}
		return makeErrorResult(turnSnap, se)
	}

	if errors.Is(err, engine.ErrInvalidInput) {
		turnSnap := finishTurn()
		se := &Error{
			Status:  StatusInvalidInput,
			Message: err.Error(),
			Cause:   err,
		}
		return makeErrorResult(turnSnap, se)
	}

	var ev *engine.EvalError
	if errors.As(err, &ev) {
		switch ev.Kind {
		case engine.ErrKindSyntax:
			turnSnap := finishTurn()
			se := &Error{
				Status:   StatusSyntaxError,
				Message:  ev.Message,
				Filename: ev.Filename,
				Line:     ev.Line,
				Column:   ev.Column,
				Cause:    ev,
			}
			return makeErrorResult(turnSnap, se)

		case engine.ErrKindInterrupted:
			// Timeout or cancellation destroys the entire session per v0.1 contract.
			// Close while s.busy is still held so no concurrent Submit can slip into a doomed session.
			_ = s.Close()
			turnSnap := finishTurn()
			status := StatusCanceled
			msg := ev.Message
			cause := ev.Cause
			if cause == nil {
				cause = execCtx.Err()
			}
			if errors.Is(cause, context.DeadlineExceeded) || errors.Is(execCtx.Err(), context.DeadlineExceeded) {
				status = StatusTimeout
				if msg == "" {
					msg = context.DeadlineExceeded.Error()
				}
			}
			se := &Error{
				Status:        status,
				Message:       msg,
				Filename:      ev.Filename,
				SessionClosed: true,
				Cause:         cause,
			}
			return makeErrorResult(turnSnap, se)

		default:
			turnSnap := finishTurn()
			se := &Error{
				Status:   StatusRuntimeError,
				Message:  ev.Message,
				Filename: ev.Filename,
				Line:     ev.Line,
				Column:   ev.Column,
				Stack:    convertStack(ev.Stack),
				Cause:    ev,
			}
			return makeErrorResult(turnSnap, se)
		}
	}

	turnSnap := finishTurn()
	se := &Error{
		Status:  StatusRuntimeError,
		Message: err.Error(),
		Cause:   err,
	}
	return makeErrorResult(turnSnap, se)
}

func convertStack(frames []engine.StackFrame) []StackFrame {
	if len(frames) == 0 {
		return nil
	}
	out := make([]StackFrame, len(frames))
	for i, f := range frames {
		out[i] = StackFrame{
			FuncName: f.FuncName,
			Filename: f.Filename,
			Line:     f.Line,
			Column:   f.Column,
		}
	}
	return out
}

// Close destroys the session and terminates its underlying JS runtime and event loop.
// Calling Close repeatedly is safe and idempotent.
func (s *Session) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()

	if s.rt != nil {
		s.rt.Close()
	}
	return nil
}
