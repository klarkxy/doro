package session

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/doro/mode/internal/engine"
	"github.com/klarkxy/doro/mode/internal/modules"
)

// Default session limits (physical safety valves; execution deadlines belong to callers/frontends).
const (
	// DefaultInterruptGrace is the default grace period a soft interrupt waits for
	// the event loop to stop before escalating to session destruction.
	DefaultInterruptGrace = engine.DefaultInterruptGrace

	// DefaultMaxResultBytes is the default maximum byte size for JSON results and previews (64 KiB).
	DefaultMaxResultBytes = engine.DefaultMaxResultBytes

	// DefaultMaxCallStackSize is the default maximum JS function call depth per session (1024).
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
	StatusInterrupted  Status = "interrupted"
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

	// ErrInterrupted indicates execution was interrupted mid-turn; the session and
	// variables survive unless SessionClosed is true (partial state may have changed).
	ErrInterrupted = errors.New("doro: execution interrupted")

	// ErrTimeout indicates execution exceeded its caller-supplied deadline.
	// The session survives unless execution could not stop within InterruptGrace (SessionClosed: true).
	ErrTimeout = errors.New("doro: execution timed out")

	// ErrCanceled indicates execution was canceled by context.
	// The session survives unless execution could not stop within InterruptGrace (SessionClosed: true).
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
	// HintAdded distinguishes a runtime suggestion appended to Message
	// from identical text supplied by the script. Host bookkeeping only.
	HintAdded bool `json:"-"`
}

func (e *Error) Error() string {
	if e.Line > 0 {
		return fmt.Sprintf("%s: %s (%s:%d:%d)", e.Status, e.Message, e.Filename, e.Line, e.Column)
	}
	return fmt.Sprintf("%s: %s", e.Status, e.Message)
}

func (e *Error) Unwrap() []error {
	var out []error
	add := func(err error) {
		if err == nil {
			return
		}
		for _, existing := range out {
			if existing == err {
				return
			}
		}
		out = append(out, err)
	}
	add(statusSentinel(e.Status))
	switch e.Status {
	case StatusInterrupted:
		add(ErrCanceled)
	case StatusTimeout, StatusCanceled:
		add(ErrInterrupted)
	}
	add(e.Cause)
	return out
}

func statusSentinel(st Status) error {
	switch st {
	case StatusInvalidInput:
		return ErrInvalidInput
	case StatusSyntaxError:
		return ErrSyntax
	case StatusRuntimeError:
		return ErrRuntime
	case StatusInterrupted:
		return ErrInterrupted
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

// ConsoleEvent describes a single redacted console.* entry observed live via
// Options.OnConsole, carrying turn attribution metadata alongside the LogEntry.
type ConsoleEvent struct {
	SessionID     string   `json:"session_id"`
	TurnSeq       int64    `json:"turn_seq,omitempty"`
	Actor         string   `json:"actor,omitempty"`
	FloorDepth    int      `json:"floor_depth"`
	FrameID       uint64   `json:"frame_id,omitempty"`
	ParentFrameID uint64   `json:"parent_frame_id,omitempty"`
	ParentTurnSeq int64    `json:"parent_turn_seq,omitempty"`
	Background    bool     `json:"background,omitempty"`
	Entry         LogEntry `json:"entry"`
	// Buffered reports whether this entry was retained in the session's bounded
	// egress buffer (Result.Logs, or Result.BackgroundLogs when Background is
	// true) within MaxLogBytes / MaxBackgroundLogBytes. When false, the live
	// observer still receives the full redacted entry while the egress buffer
	// records a drop.
	Buffered bool `json:"buffered,omitempty"`
}

// Pluggable native ESM resolver boundary types (zero JS engine type exposure).
type (
	ESMFormat         = engine.ESMFormat
	ESMResolveRequest = engine.ESMResolveRequest
	ESMResolvedModule = engine.ESMResolvedModule
	ESMResolver       = engine.ESMResolver
	ESMResolverFunc   = engine.ESMResolverFunc
)

const (
	ESMFormatUnknown = engine.ESMFormatUnknown
	ESMFormatESM     = engine.ESMFormatESM
	ESMFormatTS      = engine.ESMFormatTS
	ESMFormatCJS     = engine.ESMFormatCJS
	ESMFormatJSON    = engine.ESMFormatJSON
	ESMFormatNative  = engine.ESMFormatNative
	ESMFormatBuiltin = engine.ESMFormatBuiltin
)

// Options configures a new Session.
// Deadlines are no longer enforced by Session by default; callers supply deadlines
// via Submit's ctx or Request.Timeout.
type Options struct {
	// InterruptGrace bounds how long soft-interrupt waits for the JS event loop to
	// stop before destroying the session (e.g. when stuck in a synchronous host call).
	// Zero uses DefaultInterruptGrace (150ms).
	InterruptGrace time.Duration

	// Modules provides an optional controlled module registry exposed to require().
	Modules modules.Registry

	// PackageContext optionally supplies a multi-version virtual dependency graph
	// for unified require()/import resolution (#430).
	PackageContext *modules.PackageContext

	// PackageContextProvider optionally returns the current immutable
	// PackageContext snapshot on every require()/import resolution so dynamic
	// package installs update the dependency graph safely without data races.
	// When nil (or when it returns nil), PackageContext is used.
	PackageContextProvider func() *modules.PackageContext

	// ESMResolver optionally overrides native ESM static/dynamic import resolution.
	// When nil, a default resolver backed by Modules and node:buffer is used.
	ESMResolver ESMResolver

	// PrepareDynamicImport optionally prepares an uninstalled bare/subpath package
	// off the JS event loop when async import() misses the current registry/graph
	// (never invoked for synchronous require()). Returning nil causes the engine
	// to re-resolve and evaluate that pending import() Promise in place.
	PrepareDynamicImport func(ctx context.Context, specifier, referrer string) error

	// WithHostContext optionally attaches session-scoped values to HostFunc
	// contexts, including calls from background timers. It must return a
	// derived context preserving its parent's values and cancellation.
	WithHostContext func(context.Context) context.Context

	// InputLimits bounds nesting depth and estimated byte size of structured values
	// crossing the Go <-> JS boundary. Zero values use defaults (depth 128, 32 MiB);
	// negative values (UnlimitedInputLimit) disable the corresponding cap.
	InputLimits InputLimits

	// ModuleLimits bounds CommonJS module loading depth, distinct module count,
	// and total source bytes loaded per session. Zero values use defaults.
	ModuleLimits modules.Limits

	// MaxResultBytes bounds serialized JSON results and preview strings returned
	// from Submit. Zero uses DefaultMaxResultBytes (64 KiB).
	MaxResultBytes int

	// SamplePreviews opts into bounded head/tail samples with coverage.
	// The default preserves the existing prefix format used by clients
	// that inspect source envelopes. It never affects the live JS result.
	SamplePreviews bool

	// RedactPreviewEdge optionally applies Redact to an incomplete prefix
	// or suffix (tail=true). It must withhold any partial matches at the
	// cut and report whether masking invalidated the original offsets.
	// Without it, sampled previews with Redact only use bounded, complete
	// strings and omit text when safe boundaries cannot be established.
	RedactPreviewEdge func(text string, tail bool) (safe string, redacted bool)

	// MaxCallStackSize bounds maximum JS function call depth per session.
	// Zero or negative values use DefaultMaxCallStackSize (1024).
	MaxCallStackSize int

	// MaxLogBytes bounds per-turn foreground console logs. Zero uses DefaultMaxLogBytes (16 KiB).
	MaxLogBytes int

	// MaxBackgroundLogBytes bounds background timer logs and unhandled Promise rejections
	// buffered between turns. Zero uses DefaultMaxBackgroundLogBytes (16 KiB).
	MaxBackgroundLogBytes int

	// MaxFloorDepth bounds the maximum floor stack nesting depth (root + nested BorrowFloor).
	// Zero or negative uses DefaultMaxFloorDepth (16).
	MaxFloorDepth int

	// ReentrantActors optionally lists actor identifiers permitted to re-enter an
	// already-active floor stack (e.g. []string{"user"} so interactive `user -> doro -> user`
	// works while `user -> doro -> user -> doro` and `doro -> ds -> doro` remain rejected
	// with ErrAskCycle). Direct self-ask (A -> A) is always forbidden, and total depth is
	// always bounded by MaxFloorDepth. Leading/trailing whitespace is trimmed.
	ReentrantActors []string

	// OnTurnEvent optionally receives turn lifecycle events (turn_start / turn_end)
	// carrying TurnSeq, Actor, and 0-based FloorDepth for frontends such as TUI/ACP.
	// Calls are strictly serialized (never invoked concurrently) and TurnEventEnd always
	// completes before the floor slot is released for the next turn. Callbacks may safely
	// invoke read-only queries (FloorTop, FloorDepth, Closed, ID) or InterruptTop/InterruptAll;
	// calling Submit reentrantly on the occupied slot returns ErrBusy.
	OnTurnEvent func(TurnEvent)

	// OnConsole optionally observes redacted console.log/info/warn/error/debug
	// entries live as they are emitted, carrying turn attribution metadata
	// (SessionID, TurnSeq, Actor, FloorDepth, Background) alongside the LogEntry.
	//
	// Entries emitted by Internal / Bootstrap submissions are suppressed (matching
	// OnTurnEvent and OnExit). Background runtime diagnostics (uncaught timer
	// errors and unhandled Promise rejections) continue to flow to BackgroundLogs
	// rather than OnConsole. Buffering into Result.Logs / Result.BackgroundLogs
	// (bounded by MaxLogBytes / MaxBackgroundLogBytes) remains active and
	// unchanged whether or not OnConsole is set.
	//
	// Calls are strictly serialized on the JS event loop goroutine and invoked
	// outside Session's internal lock so callbacks may safely invoke read-only
	// queries (ID, Closed, FloorTop, FloorDepth) or InterruptTop/InterruptAll.
	// Callbacks should be fast and non-blocking; heavy blocking stalls the event loop.
	OnConsole func(ConsoleEvent)

	// UnavailableCapabilities optionally lists capabilities/modules that are intentionally
	// not mounted in this window along with reasons shown by help() and require().
	UnavailableCapabilities []UnavailableCapability

	// MisuseHints optionally registers common-misuse hints surfaced by require() and
	// runtime errors (in addition to built-in ESM and Node-core misuse hints).
	MisuseHints []MisuseHint

	// OnExit optionally receives exit(code?) notifications from JS turns.
	// Invoked outside Session's internal lock after the turn releases its floor slot,
	// so the callback may safely call Session.Close().
	OnExit func(code int)

	// Redact optionally scrubs sensitive strings (e.g. API keys, secrets) from all
	// serialized egress data returned by Session.Submit / Session.Bootstrap:
	// Result.Value (recursively across strings, slices, and map keys/values, without
	// mutating live JS objects inside the VM), Preview strings, Logs, BackgroundLogs,
	// and Error (Message, Filename, Stack frames, and wrapped Cause string).
	// When nil, no redaction is performed.
	Redact func(string) string
}

// Request describes one turn submitted to a Session.
type Request struct {
	Actor   string
	Code    string
	Inputs  map[string]any
	Timeout time.Duration

	// MinTurnSeq lets a logical session reserve its public turn number
	// across VM generations. Zero keeps automatic numbering. A lower
	// bound never rewinds the current VM or affects internal bootstraps.
	MinTurnSeq int64

	// Internal executes setup/bootstrap code in the live VM without allocating or
	// incrementing TurnSeq, without binding _ / _<n> / _error, without draining
	// BackgroundLogs or BackgroundSourceWarnings, and without emitting
	// OnTurnEvent / OnExit callbacks.
	// Cancellation, timeouts, floor mutual exclusion, and Redact still apply.
	Internal bool
}

// Result describes the host-facing outcome of one Session.Submit call.
type Result struct {
	// SourceWarnings retains the first eight distinct warnings in delivery
	// order, before redaction. A repeat of a retained warning is covered.
	SourceWarnings []SourceWarning `json:"source_warnings,omitempty"`
	// SourceWarningsDropped counts calls not covered by those eight, including
	// every repeat of an unretained warning. Delivery order can affect the count.
	SourceWarningsDropped int `json:"source_warnings_dropped,omitempty"`

	// BackgroundSourceWarnings is a separate batch from completed turns.
	// The first eight distinct (turn, warning) pairs are retained, with the
	// same drop policy as SourceWarnings. Internal submissions do not drain it.
	BackgroundSourceWarnings        []BackgroundSourceWarning `json:"background_source_warnings,omitempty"`
	BackgroundSourceWarningsDropped int                       `json:"background_source_warnings_dropped,omitempty"`

	SessionID string `json:"session_id,omitempty"`
	// TurnSeq is the globally monotonic turn sequence number (1-based) matching turn-N.js.
	// It is 0 only when Submit failed before sequence allocation (e.g. closed, busy,
	// invalid input, or pre-canceled context before entering the floor).
	TurnSeq int64 `json:"turn_seq,omitempty"`
	// LastTurnSeq is the highest number reserved by this submission,
	// including nested public turns. It is host bookkeeping only.
	LastTurnSeq int64 `json:"-"`
	// ResultRef is the live binding at commit time. Hosts must check the
	// VM lifecycle before advertising it to a client.
	ResultRef string                 `json:"-"`
	Coverage  engine.PreviewCoverage `json:"-"`
	Actor     string                 `json:"actor,omitempty"`
	// FloorDepth is the 0-based floor stack index at which this turn executed (0 for root
	// turns, 1+ for nested BorrowFloor turns). Distinct from Session.FloorDepth(), which
	// returns the current count of active frames on the stack.
	FloorDepth              int        `json:"floor_depth"`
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
	StatePartial            bool       `json:"state_partial,omitempty"`
	SessionClosed           bool       `json:"session_closed,omitempty"`
	ExitRequested           bool       `json:"exit_requested,omitempty"`
	ExitCode                int        `json:"exit_code,omitempty"`
	Error                   *Error     `json:"error,omitempty"`
}

// Session is a host-facing persistent JS execution window.
// Floor ownership is managed by a floor stack supporting nested reentrant submissions
// via BorrowFloor; non-top-of-stack and concurrent submits return ErrBusy.
// Execution interruption uses soft-interrupt first (preserving session & variables),
// escalating to session destruction only if the event loop cannot stop within InterruptGrace.
type Session struct {
	id              string
	rt              *engine.Runtime
	maxLogBytes     int
	maxFloorDepth   int
	reentrantActors map[string]struct{}
	interruptGrace  time.Duration
	onTurnEvent     func(TurnEvent)
	onConsole       func(ConsoleEvent)
	onExit          func(code int)
	redact          func(string) string
	redactEdge      func(string, bool) (string, bool)

	// eventMu serializes OnTurnEvent callbacks and consoleMu serializes OnConsole
	// callbacks. Lock ordering: s.mu must NEVER be held while acquiring eventMu,
	// consoleMu, or invoking callbacks so callbacks can safely call
	// FloorTop / FloorDepth / Closed / InterruptTop / InterruptAll without deadlocking.
	eventMu   sync.Mutex
	consoleMu sync.Mutex

	mu          sync.Mutex
	closed      bool
	maintActive bool
	closedCh    chan struct{}
	floor       []*floorFrame
	nextFloorID uint64
	nextTurnID  uint64
	turnLogMap  map[int64]*turnLogSink
	bgLogs      boundedLogBuffer
}

// New creates a new persistent JS Session with a unique, non-reusable instance ID.
func New(opts Options) (*Session, error) {
	maxLogBytes := opts.MaxLogBytes
	if maxLogBytes <= 0 {
		maxLogBytes = DefaultMaxLogBytes
	}
	maxBgLogBytes := opts.MaxBackgroundLogBytes
	if maxBgLogBytes <= 0 {
		maxBgLogBytes = DefaultMaxBackgroundLogBytes
	}
	grace := opts.InterruptGrace
	if grace <= 0 {
		grace = DefaultInterruptGrace
	}

	var reentrant map[string]struct{}
	if len(opts.ReentrantActors) > 0 {
		reentrant = make(map[string]struct{}, len(opts.ReentrantActors))
		for _, a := range opts.ReentrantActors {
			if norm := normalizeActor(a); norm != "" {
				reentrant[norm] = struct{}{}
			}
		}
	}

	s := &Session{
		id:              newSessionID(),
		maxLogBytes:     maxLogBytes,
		maxFloorDepth:   opts.MaxFloorDepth,
		reentrantActors: reentrant,
		interruptGrace:  grace,
		onTurnEvent:     opts.OnTurnEvent,
		onConsole:       opts.OnConsole,
		onExit:          opts.OnExit,
		redact:          opts.Redact,
		redactEdge:      opts.RedactPreviewEdge,
		closedCh:        make(chan struct{}),
		turnLogMap:      make(map[int64]*turnLogSink),
		bgLogs:          newBoundedLogBuffer(maxBgLogBytes),
	}

	rt, err := engine.NewRuntime(engine.RuntimeOptions{
		Modules:                 opts.Modules,
		PackageContext:          opts.PackageContext,
		PackageContextProvider:  opts.PackageContextProvider,
		ESMResolver:             opts.ESMResolver,
		PrepareDynamicImport:    opts.PrepareDynamicImport,
		WithHostContext:         opts.WithHostContext,
		InputLimits:             opts.InputLimits,
		ModuleLimits:            opts.ModuleLimits,
		MaxResultBytes:          opts.MaxResultBytes,
		SamplePreviews:          opts.SamplePreviews,
		RedactPreviewEdge:       opts.RedactPreviewEdge,
		MaxCallStackSize:        opts.MaxCallStackSize,
		InterruptGrace:          opts.InterruptGrace,
		UnavailableCapabilities: opts.UnavailableCapabilities,
		MisuseHints:             opts.MisuseHints,
		Redact:                  opts.Redact,
		OnConsole: func(entry engine.ConsoleEntry) {
			if entry.Diagnostic {
				s.appendBackground(LogEntry{Level: entry.Level, Message: entry.Message})
				return
			}
			s.appendLog(LogEntry{Level: entry.Level, Message: entry.Message}, entry.Scope, entry.Background, true, true)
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

// Redact the whole field first. A redactor may expand a short input, so
// enforce the wire budget again without retaining an oversized backing string.
func (s *Session) redactWarningField(field string, limit int) string {
	safe := strings.ToValidUTF8(s.redactString(field), "\uFFFD")
	if len(safe) > limit {
		return strings.Clone(trimUTF8(safe, limit))
	}
	return safe
}

func (s *Session) redactString(v string) string {
	if s.redact == nil || v == "" {
		return v
	}
	return s.redact(v)
}

type redactedError struct {
	cause error
	msg   string
}

func (e *redactedError) Error() string {
	return e.msg
}

func (e *redactedError) Unwrap() error {
	return e.cause
}

func (s *Session) redactError(se *Error) {
	if s.redact == nil || se == nil {
		return
	}
	se.Message = engine.BoundArgumentDiagnostic(se.Message, s.redactString(se.Message))
	se.Filename = s.redactString(se.Filename)
	if len(se.Stack) > 0 {
		cloned := make([]StackFrame, len(se.Stack))
		for i, f := range se.Stack {
			cloned[i] = StackFrame{
				FuncName: s.redactString(f.FuncName),
				Filename: s.redactString(f.Filename),
				Line:     f.Line,
				Column:   f.Column,
			}
		}
		se.Stack = cloned
	}
	if se.Cause != nil {
		se.Cause = &redactedError{
			cause: se.Cause,
			msg:   s.redactString(se.Cause.Error()),
		}
	}
}

func (s *Session) appendConsole(entry LogEntry, scope int64, background bool) {
	s.appendLog(entry, scope, background, true, false)
}

func (s *Session) appendBackground(entry LogEntry) {
	s.appendLog(entry, 0, true, false, false)
}

func (s *Session) appendLog(entry LogEntry, scope int64, background, observe, alreadyRedacted bool) {
	// Suppress OnConsole for both explicit internal/bootstrap scopes (> MaxSafeInteger)
	// and unscoped (scope <= 0) async continuations (e.g. indirect eval / new Function
	// continuations spawned during Bootstrap/Internal) while still buffering into bgLogs.
	fromInternalOrUnscoped := scope <= 0 || scope > engine.MaxSafeInteger
	effectiveScope := scope
	if background {
		effectiveScope = 0
	}
	wantObserve := observe && s.onConsole != nil && !fromInternalOrUnscoped

	if !alreadyRedacted && s.redact != nil && entry.Message != "" {
		s.mu.Lock()
		sink := s.turnSink(effectiveScope)
		isInternal := fromInternalOrUnscoped || (sink != nil && sink.internal)
		observeNow := wantObserve && !isInternal && !s.closed
		if !observeNow {
			// The message may shrink to nothing, but the entry overhead is
			// fixed. Count guaranteed drops without calling a redactor.
			buf := s.logBufferForSink(sink)
			if buf.maxBytes-buf.usedBytes < len(entry.Level)+2 {
				buf.append(entry)
				s.mu.Unlock()
				return
			}
			s.mu.Unlock()
			entry.Message = s.redactLogMessage(entry.Message)
		} else {
			s.mu.Unlock()
			entry.Message = s.redactString(entry.Message)
		}
	}

	// Redactors run outside the lock. A turn may have detached meanwhile.
	s.mu.Lock()
	sink := s.turnSink(effectiveScope)
	isInternal := fromInternalOrUnscoped || (sink != nil && sink.internal)
	buf := s.logBufferForSink(sink)
	buffered := buf.append(entry)
	var ev ConsoleEvent
	shouldEmit := wantObserve && !isInternal && !s.closed
	if shouldEmit {
		ev = ConsoleEvent{
			SessionID:  s.id,
			Entry:      entry,
			Buffered:   buffered,
			Background: sink == nil,
		}
		if sink != nil {
			ev.TurnSeq = sink.turnSeq
			ev.Actor = sink.actor
			ev.FloorDepth = sink.floorDepth
			ev.FrameID = sink.frameID
			ev.ParentFrameID = sink.parentFrameID
			ev.ParentTurnSeq = sink.parentTurnSeq
		}
	}
	s.mu.Unlock()

	if shouldEmit {
		s.consoleMu.Lock()
		defer s.consoleMu.Unlock()
		s.onConsole(ev)
	}
}

// Closed reports whether the session has been closed.
func (s *Session) Closed() bool {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	return closed
}

// Bootstrap executes internal setup JS in the live VM without incrementing
// turn_seq, binding _ / _<n> / _error, draining background logs, or emitting
// OnTurnEvent / OnExit callbacks. Cancellation and timeouts on ctx are honored.
func (s *Session) Bootstrap(ctx context.Context, code string) error {
	_, err := s.Submit(ctx, Request{
		Code:     code,
		Internal: true,
	})
	return err
}

// Submit evaluates one JS turn synchronously in the session.
// It returns structured Status and typed errors distinguishing syntax error,
// runtime error, timeout, cancellation, closed, and busy states.
func (s *Session) Submit(ctx context.Context, req Request) (Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	actor := normalizeActor(req.Actor)

	if engine.IsSyncHostCall(ctx) {
		se := &Error{
			Status:  StatusInvalidInput,
			Message: "Submit cannot be called from a synchronous HostFunc on the event loop; use an async HostFunc",
		}
		return Result{
			SessionID: s.id,
			Actor:     actor,
			Status:    StatusInvalidInput,
			Error:     se,
		}, se
	}

	execCtx := ctx
	var timeoutCancel context.CancelFunc
	if req.Timeout > 0 {
		execCtx, timeoutCancel = context.WithTimeout(ctx, req.Timeout)
		defer timeoutCancel()
	}
	turnCtx, turnCancel := context.WithCancel(execCtx)

	callerTok, hasTok := floorTokenFromContext(ctx)

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		turnCancel()
		se := &Error{
			Status:        StatusClosed,
			Message:       "session is closed",
			SessionClosed: true,
		}
		return Result{
			SessionID:     s.id,
			Actor:         actor,
			Status:        StatusClosed,
			SessionClosed: true,
			Error:         se,
		}, se
	}

	if s.maintActive {
		s.mu.Unlock()
		turnCancel()
		se := &Error{
			Status:  StatusBusy,
			Message: "session is busy performing a maintenance operation",
		}
		return Result{
			SessionID: s.id,
			Actor:     actor,
			Status:    StatusBusy,
			Error:     se,
		}, se
	}

	var (
		frame      *floorFrame
		pushedRoot bool
		depth      int
		turnID     uint64
	)
	if len(s.floor) == 0 {
		if ctxErr := execCtx.Err(); ctxErr != nil {
			s.mu.Unlock()
			turnCancel()
			return s.makePreCanceledResult(actor, 0, ctxErr)
		}
		s.nextFloorID++
		s.nextTurnID++
		turnID = s.nextTurnID
		frame = &floorFrame{
			id:           s.nextFloorID,
			actor:        actor,
			depth:        0,
			borrowed:     false,
			activeTurn:   true,
			activeTurnID: turnID,
			turnCancel:   turnCancel,
			poppedCh:     make(chan struct{}),
		}
		s.floor = append(s.floor, frame)
		pushedRoot = true
		depth = 0
	} else {
		top := s.floor[len(s.floor)-1]
		tokenMismatch := hasTok && callerTok.sessionID == s.id && (callerTok.frameID != top.id || callerTok.turnID != 0)
		if tokenMismatch || !top.borrowed || top.activeTurn || top.finishing || top.closing || (top.borrowCtx != nil && top.borrowCtx.Err() != nil) || top.actor != actor {
			s.mu.Unlock()
			turnCancel()
			se := &Error{
				Status:  StatusBusy,
				Message: "session is busy executing another request",
			}
			return Result{
				SessionID: s.id,
				Actor:     actor,
				Status:    StatusBusy,
				Error:     se,
			}, se
		}
		if ctxErr := execCtx.Err(); ctxErr != nil {
			s.mu.Unlock()
			turnCancel()
			return s.makePreCanceledResult(actor, top.depth, ctxErr)
		}
		s.nextTurnID++
		turnID = s.nextTurnID
		top.activeTurn = true
		top.activeTurnID = turnID
		top.turnCancel = turnCancel
		frame = top
		depth = top.depth
	}

	var bgSnap logSnapshot
	if !req.Internal {
		bgSnap = s.bgLogs.drain()
	}
	turnBuf := newBoundedLogBuffer(s.maxLogBytes)
	s.mu.Unlock()

	tok := floorToken{
		sessionID: s.id,
		frameID:   frame.id,
		turnID:    turnID,
	}
	evalCtx := withFloorToken(turnCtx, tok)
	// The transport releases execCtx as soon as it sends the response. Keep
	// its values for saved Promises. The engine enforces the original deadline,
	// explicit turn interruption and VM closure independently of that release.
	hostBaseCtx := withFloorToken(context.WithoutCancel(execCtx), tok)

	var (
		turnSeq      int64
		logScopeID   int64
		emittedStart bool
		prepared     bool
		released     bool
	)
	prepareFinish := func() logSnapshot {
		s.mu.Lock()
		frame.finishing = true
		s.mu.Unlock()
		turnCancel()
		// Ensure any unawaited child BorrowFloor frames unwind before releasing this floor slot.
		s.waitAndCancelChildrenAbove(frame)

		s.mu.Lock()
		defer s.mu.Unlock()
		if prepared {
			return logSnapshot{}
		}
		prepared = true
		if logScopeID > 0 {
			delete(s.turnLogMap, logScopeID)
		}
		return turnBuf.drain()
	}
	releaseSlot := func() {
		if !prepared {
			prepareFinish()
		}
		s.mu.Lock()
		if released {
			s.mu.Unlock()
			return
		}
		released = true
		frame.activeTurn = false
		frame.finishing = false
		frame.activeTurnID = 0
		frame.activeTurnSeq = 0
		frame.turnCancel = nil
		var detachedCancels []context.CancelFunc
		if pushedRoot {
			if idx := s.indexOfFrameLocked(frame); idx >= 0 {
				detachedCancels, _ = s.detachFromIndexLocked(idx)
			} else {
				s.closePoppedLocked(frame)
			}
		}
		s.mu.Unlock()
		for _, c := range detachedCancels {
			c()
		}
	}
	defer releaseSlot()

	execRes, err := s.rt.EvalWithOptions(evalCtx, req.Code, req.Inputs, engine.EvalOptions{
		Internal:     req.Internal,
		MinTurnSeq:   req.MinTurnSeq,
		HostBaseCtx:  hostBaseCtx,
		HostFrameCtx: frame.borrowCtx,
		OnLogScopeStart: func(scopeID int64) {
			s.mu.Lock()
			logScopeID = scopeID
			sink := &turnLogSink{
				buf:           &turnBuf,
				actor:         actor,
				floorDepth:    depth,
				frameID:       frame.id,
				parentFrameID: frame.parentFrameID,
				parentTurnSeq: frame.parentTurnSeq,
				internal:      req.Internal,
			}
			if !req.Internal {
				sink.turnSeq = scopeID
			}
			s.turnLogMap[scopeID] = sink
			s.mu.Unlock()
		},
		OnScopeStart: func(seq int64) {
			if req.Internal {
				return
			}
			s.mu.Lock()
			turnSeq = seq
			frame.activeTurnSeq = seq
			if sink := s.turnLogMap[logScopeID]; sink != nil {
				sink.turnSeq = seq
			}
			s.mu.Unlock()
			if s.onTurnEvent != nil {
				s.eventMu.Lock()
				emittedStart = true
				s.onTurnEvent(TurnEvent{
					Kind:          TurnEventStart,
					SessionID:     s.id,
					TurnSeq:       seq,
					Actor:         actor,
					FloorDepth:    depth,
					FrameID:       frame.id,
					ParentFrameID: frame.parentFrameID,
					ParentTurnSeq: frame.parentTurnSeq,
					ParentActor:   frame.parentActor,
					Code:          req.Code,
				})
				s.eventMu.Unlock()
			}
		},
	})

	effectiveSeq := turnSeq
	if !req.Internal && effectiveSeq == 0 {
		if execRes.TurnSeq > 0 {
			effectiveSeq = execRes.TurnSeq
		} else if err != nil {
			var ev *engine.EvalError
			if errors.As(err, &ev) && ev.TurnSeq > 0 {
				effectiveSeq = ev.TurnSeq
			}
		}
	}

	emitEnd := func(res Result) {
		if !req.Internal && s.onTurnEvent != nil && emittedStart && effectiveSeq > 0 {
			s.eventMu.Lock()
			s.onTurnEvent(TurnEvent{
				Kind:          TurnEventEnd,
				SessionID:     s.id,
				TurnSeq:       effectiveSeq,
				Actor:         actor,
				FloorDepth:    depth,
				FrameID:       frame.id,
				ParentFrameID: frame.parentFrameID,
				ParentTurnSeq: frame.parentTurnSeq,
				ParentActor:   frame.parentActor,
				Status:        res.Status,
				StatePartial:  res.StatePartial,
				SessionClosed: res.SessionClosed,
			})
			s.eventMu.Unlock()
		}
	}

	// Sample after prepareFinish has unwound unawaited children and
	// before releaseSlot can admit another submission.
	lastSeq := func() int64 {
		if effectiveSeq > 0 {
			return s.rt.LastTurnSeq()
		}
		return 0
	}
	if err == nil {
		turnSnap := prepareFinish()
		res := Result{
			SessionID:               s.id,
			TurnSeq:                 effectiveSeq,
			LastTurnSeq:             lastSeq(),
			ResultRef:               execRes.ResultRef,
			Coverage:                execRes.Coverage,
			Actor:                   actor,
			FloorDepth:              depth,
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
			ExitRequested:           execRes.ExitRequested,
			ExitCode:                execRes.ExitCode,
		}
		s.attachSourceWarnings(&res, execRes, req.Internal)
		emitEnd(res)
		releaseSlot()
		if !req.Internal && res.ExitRequested && s.onExit != nil {
			s.onExit(res.ExitCode)
		}
		return res, nil
	}

	res, submitErr := s.mapSubmitError(turnCtx, actor, depth, effectiveSeq, err, bgSnap, prepareFinish)
	res.LastTurnSeq = lastSeq()
	s.attachSourceWarnings(&res, execRes, req.Internal)
	emitEnd(res)
	releaseSlot()
	return res, submitErr
}

func (s *Session) makePreCanceledResult(actor string, depth int, cause error) (Result, error) {
	status := StatusInterrupted
	if errors.Is(cause, context.DeadlineExceeded) {
		status = StatusTimeout
	}
	se := &Error{
		Status:        status,
		Message:       "execution interrupted before starting: " + cause.Error(),
		SessionClosed: false,
		Cause:         cause,
	}
	s.redactError(se)
	return Result{
		SessionID:     s.id,
		Actor:         actor,
		FloorDepth:    depth,
		Status:        status,
		StatePartial:  false,
		SessionClosed: false,
		Error:         se,
	}, se
}

func (s *Session) mapSubmitError(turnCtx context.Context, actor string, depth int, turnSeq int64, err error, bgSnap logSnapshot, finishTurn func() logSnapshot) (Result, error) {
	makeErrorResult := func(turnSnap logSnapshot, se *Error, partial bool) (Result, error) {
		s.redactError(se)
		return Result{
			SessionID:               s.id,
			TurnSeq:                 turnSeq,
			Actor:                   actor,
			FloorDepth:              depth,
			Status:                  se.Status,
			Logs:                    turnSnap.entries,
			LogsTruncated:           turnSnap.truncated,
			LogsDropped:             turnSnap.dropped,
			BackgroundLogs:          bgSnap.entries,
			BackgroundLogsTruncated: bgSnap.truncated,
			BackgroundLogsDropped:   bgSnap.dropped,
			StatePartial:            partial,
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
		return makeErrorResult(turnSnap, se, false)
	}

	if errors.Is(err, engine.ErrInvalidInput) {
		turnSnap := finishTurn()
		// A handler can join an argument failure with another session's
		// input error. Keep the input status and the whole chain, but don't
		// spend the diagnostic budget twice on the kind and location.
		if ev, ok := err.(*engine.EvalError); ok && ev.Kind == engine.ErrKindRuntime && errors.Is(ev.Cause, engine.ErrInvalidArgument) {
			return makeErrorResult(turnSnap, runtimeSubmitError(StatusInvalidInput, ev), false)
		}
		se := &Error{
			Status:  StatusInvalidInput,
			Message: err.Error(),
			Cause:   err,
		}
		return makeErrorResult(turnSnap, se, false)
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
			return makeErrorResult(turnSnap, se, false)

		case engine.ErrKindInterrupted:
			cause := ev.Cause
			if cause == nil {
				cause = turnCtx.Err()
			}
			isTimeout := errors.Is(cause, context.DeadlineExceeded)
			rawMsg := ev.Message
			if rawMsg == "" && cause != nil {
				rawMsg = cause.Error()
			}

			if !ev.Stuck {
				// Soft interrupt succeeded within InterruptGrace: keep session and variables alive.
				turnSnap := finishTurn()
				status := StatusInterrupted
				if isTimeout {
					status = StatusTimeout
				}
				partial := ev.Started
				msg := "execution interrupted before starting: " + rawMsg
				if partial {
					msg = "execution interrupted mid-turn (partial state may have changed): " + rawMsg
				}
				se := &Error{
					Status:        status,
					Message:       msg,
					Filename:      ev.Filename,
					SessionClosed: false,
					Cause:         cause,
				}
				return makeErrorResult(turnSnap, se, partial)
			}

			// Hard escalation: runtime failed to stop within InterruptGrace (e.g. stuck sync host call).
			// Close while the floor slot is held, detaching immediately since grace was already spent.
			_ = s.closeWithWait(0)
			turnSnap := finishTurn()
			status := StatusCanceled
			if isTimeout {
				status = StatusTimeout
				if rawMsg == "" {
					rawMsg = context.DeadlineExceeded.Error()
				}
			}
			se := &Error{
				Status:        status,
				Message:       rawMsg + " (runtime unresponsive within interrupt grace; session destroyed)",
				Filename:      ev.Filename,
				SessionClosed: true,
				Cause:         cause,
			}
			return makeErrorResult(turnSnap, se, true)

		default:
			turnSnap := finishTurn()
			var innerSE *Error
			if errors.As(ev.Cause, &innerSE) && innerSE != nil {
				filename := innerSE.Filename
				line := innerSE.Line
				col := innerSE.Column
				stack := innerSE.Stack
				if filename == "" {
					filename = ev.Filename
					line = ev.Line
					col = ev.Column
				}
				if len(stack) == 0 {
					stack = convertStack(ev.Stack)
				}
				se := &Error{
					Status:        innerSE.Status,
					Message:       ev.Message,
					Filename:      filename,
					Line:          line,
					Column:        col,
					Stack:         stack,
					SessionClosed: innerSE.SessionClosed || s.Closed(),
					// Use the inner status and location, but retain the safe
					// captured chain, including any other joined host errors.
					Cause:     ev,
					HintAdded: ev.HintAdded,
				}
				return makeErrorResult(turnSnap, se, false)
			}
			return makeErrorResult(turnSnap, runtimeSubmitError(StatusRuntimeError, ev), false)
		}
	}

	turnSnap := finishTurn()
	se := &Error{
		Status:  StatusRuntimeError,
		Message: err.Error(),
		Cause:   err,
	}
	return makeErrorResult(turnSnap, se, false)
}

func runtimeSubmitError(status Status, ev *engine.EvalError) *Error {
	return &Error{
		Status:    status,
		Message:   ev.Message,
		Filename:  ev.Filename,
		Line:      ev.Line,
		Column:    ev.Column,
		Stack:     convertStack(ev.Stack),
		Cause:     ev,
		HintAdded: ev.HintAdded,
	}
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

// Close destroys the session and terminates its underlying JS runtime and event loop,
// canceling all active turns and borrowed floor frames.
// Calling Close repeatedly is safe and idempotent.
func (s *Session) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	close(s.closedCh)
	for _, f := range s.floor {
		f.closing = true
	}
	cancels := s.collectFloorCancelsLocked()
	s.mu.Unlock()

	for _, c := range cancels {
		c()
	}
	if s.rt != nil {
		s.rt.Close()
	}
	return nil
}

func (s *Session) closeWithWait(wait time.Duration) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	close(s.closedCh)
	for _, f := range s.floor {
		f.closing = true
	}
	cancels := s.collectFloorCancelsLocked()
	s.mu.Unlock()

	for _, c := range cancels {
		c()
	}
	if s.rt != nil {
		s.rt.CloseTimeout(wait)
	}
	return nil
}
