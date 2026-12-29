package agent

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/klarkxy/doro/internal/debuglog"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

const (
	// StatusCompleted matches a successful JS turn.
	StatusCompleted = string(mode.StatusCompleted)
	// StatusPermissionDenied indicates host permission denial.
	StatusPermissionDenied = "permission_denied"
	// StatusCapabilityMissing indicates the requested tool or runtime capability is unavailable.
	StatusCapabilityMissing = "capability_missing"
	// StatusInvalidArguments indicates malformed tool input arguments from the model.
	StatusInvalidArguments = "invalid_arguments"
	// StatusUnconfirmedWrite indicates a side-effecting call lost its receipt and requires host verification.
	StatusUnconfirmedWrite = "unconfirmed_write"
	// StatusBudgetExhausted indicates tool execution was skipped due to budget exhaustion.
	StatusBudgetExhausted = "budget_exhausted"
)

var (
	// ErrUnconfirmedWrite signals that an execution may have performed a write
	// before losing its receipt/confirmation. The loop must hand control back
	// with StopPendingVerification instead of replaying.
	ErrUnconfirmedWrite = errors.New("agent: unconfirmed write outcome, verification required")

	// ErrCapabilityMissing signals that a required capability is not mounted or enabled.
	ErrCapabilityMissing = errors.New("agent: requested capability is not available")
)

// ToolError is a structured, JSON-serializable execution error returned to the model and event consumers.
type ToolError struct {
	Status   string            `json:"status,omitempty"`
	Code     string            `json:"code,omitempty"`
	Message  string            `json:"message"`
	Filename string            `json:"filename,omitempty"`
	Line     int               `json:"line,omitempty"`
	Column   int               `json:"column,omitempty"`
	Stack    []mode.StackFrame `json:"stack,omitempty"`
}

// ExecRequest describes a single code-execution invocation dispatched by the loop.
type ExecRequest struct {
	CallID   string
	ToolName string
	Code     string
	Inputs   map[string]any
	Timeout  time.Duration
}

// ExecResult describes the structured outcome returned by a Runner.
type ExecResult struct {
	BackgroundWarnings
	SessionID               string
	Index                   int64
	VMGeneration            int
	Status                  string
	HasResult               bool
	Value                   any
	Preview                 bool
	Truncated               bool
	SourceTruncated         bool
	IsNull                  bool
	IsUndefined             bool
	Logs                    []mode.LogEntry
	LogsTruncated           bool
	LogsDropped             int
	BackgroundLogs          []mode.LogEntry
	BackgroundLogsTruncated bool
	BackgroundLogsDropped   int
	StatePartial            bool
	SessionClosed           bool
	SessionRebuilt          bool
	Notice                  string
	Error                   *ToolError
	Unconfirmed             bool
	CapabilityMissing       bool
	Receipts                *receipts.TurnSummary

	// A source warning alone must not suppress the loop's cancellation notice.
	sourceNoticeOnly bool
}

// ApplySourceWarnings carries host evidence into model feedback. The
// existing preview guard also treats uncertain coverage as incomplete.
func (r *ExecResult) ApplySourceWarnings(res mode.Result) {
	if len(res.SourceWarnings) != 0 {
		r.SourceTruncated = true
		r.sourceNoticeOnly = r.Notice == ""
		r.Notice = res.AppendSourceNotice(r.Notice)
	}
}

// Runner abstracts the single code-execution window so callers can plug in a
// real *mode.Session (via SessionRunner) or a mock executor.
type Runner interface {
	Execute(ctx context.Context, req ExecRequest) (ExecResult, error)
	Closed() bool
}

// RunnerFunc adapts a function into a Runner whose Closed() reports false.
type RunnerFunc func(ctx context.Context, req ExecRequest) (ExecResult, error)

// Execute invokes f.
func (f RunnerFunc) Execute(ctx context.Context, req ExecRequest) (ExecResult, error) {
	return f(ctx, req)
}

// Closed always returns false for stateless RunnerFunc adapters.
func (f RunnerFunc) Closed() bool {
	return false
}

// SessionRunner adapts a persistent *mode.Session to the Runner interface.
// Interruptions use soft-interrupt semantics: the session and its variables survive
// unless execution cannot stop within InterruptGrace (SessionClosed: true).
type SessionRunner struct {
	mu       sync.Mutex
	sess     *mode.Session
	redactor *secrets.SecretScrubber
}

// NewSessionRunner wraps an existing *mode.Session.
func NewSessionRunner(sess *mode.Session) *SessionRunner {
	return &SessionRunner{sess: sess}
}

// SetReceiptRedactor configures an optional SecretScrubber applied to per-turn
// host action receipts automatically collected by SessionRunner.Execute.
func (r *SessionRunner) SetReceiptRedactor(scrubber *secrets.SecretScrubber) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.redactor = scrubber
	r.mu.Unlock()
}

// Session returns the underlying *mode.Session.
func (r *SessionRunner) Session() *mode.Session {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sess
}

// Closed reports whether the underlying session is nil or already closed.
func (r *SessionRunner) Closed() bool {
	r.mu.Lock()
	sess := r.sess
	r.mu.Unlock()
	return sess == nil || sess.Closed()
}

// Close closes the underlying session if present.
func (r *SessionRunner) Close() error {
	r.mu.Lock()
	sess := r.sess
	r.mu.Unlock()
	if sess == nil {
		return nil
	}
	return sess.Close()
}

// Execute submits code and inputs to the wrapped *mode.Session.
func (r *SessionRunner) Execute(ctx context.Context, req ExecRequest) (ExecResult, error) {
	r.mu.Lock()
	sess := r.sess
	redactor := r.redactor
	r.mu.Unlock()

	if sess == nil {
		return ExecResult{
			Status:            StatusCapabilityMissing,
			SessionClosed:     true,
			CapabilityMissing: true,
			Error: &ToolError{
				Status:  StatusCapabilityMissing,
				Code:    "no_session",
				Message: "no runtime window is attached",
			},
		}, ErrCapabilityMissing
	}

	// Start a per-turn receipts collector if the caller did not already attach one.
	execCtx := ctx
	var ownCollector *receipts.Collector
	if receipts.FromContext(execCtx) == nil {
		execCtx, ownCollector = receipts.Start(execCtx, receipts.Options{
			Redactor: redactor,
		})
	}

	res, err := sess.Submit(execCtx, mode.Request{
		Code:    req.Code,
		Inputs:  req.Inputs,
		Timeout: req.Timeout,
	})

	var turnReceipts *receipts.TurnSummary
	if ownCollector != nil {
		interrupted := execCtx.Err() != nil ||
			res.Status == mode.StatusInterrupted ||
			res.Status == mode.StatusCanceled ||
			res.Status == mode.StatusTimeout ||
			res.Status == mode.StatusClosed
		summary := ownCollector.Finalize(interrupted)
		if summary.Total > 0 {
			turnReceipts = &summary
		}
	}

	out := ExecResultFromMode(res, 1, res.SessionClosed || sess.Closed())
	out.Receipts = turnReceipts
	NormalizeExecResult(&out, res, ctx.Err(), err)
	out.ApplySourceWarnings(res)
	return out, err
}

// ToolErrorFromMode converts a mode.Error into a ToolError, returning nil when err is nil.
func ToolErrorFromMode(err *mode.Error) *ToolError {
	if err == nil {
		return nil
	}
	return &ToolError{
		Status:   string(err.Status),
		Message:  err.Message,
		Filename: err.Filename,
		Line:     err.Line,
		Column:   err.Column,
		Stack:    err.Stack,
	}
}

// ExecResultFromMode constructs an ExecResult populated with all shared fields from res.
func ExecResultFromMode(res mode.Result, vmGeneration int, sessClosed bool) ExecResult {
	return ExecResult{
		SessionID:               res.SessionID,
		Index:                   res.TurnSeq,
		VMGeneration:            vmGeneration,
		Status:                  string(res.Status),
		HasResult:               res.HasResult,
		Value:                   res.Value,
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
		BackgroundWarnings:      BackgroundWarningsFrom(res),
		StatePartial:            res.StatePartial,
		SessionClosed:           sessClosed,
		Error:                   ToolErrorFromMode(res.Error),
	}
}

// NormalizeExecResult applies interrupt, timeout, and hard-interrupt notices,
// fills empty status defaults, and falls back to runErr when out.Error is nil.
func NormalizeExecResult(out *ExecResult, res mode.Result, ctxErr, runErr error) {
	if out == nil {
		return
	}

	// SessionClosed also describes a later host close. Only the original
	// runtime error can attribute the closure to interrupt escalation.
	graceExpired := out.SessionClosed && res.Error != nil && res.Error.SessionClosed
	switch res.Status {
	case mode.StatusInterrupted, mode.StatusCanceled:
		if graceExpired {
			out.Notice = "Execution did not stop within the grace period. The JS window was destroyed and previous variables were lost."
		} else if out.SessionClosed {
			out.Notice = "Execution was interrupted. The JS window is closed."
		} else if res.StatePartial {
			out.Notice = "Execution interrupted mid-turn; the JS window and variables were preserved, though partial state may have changed."
		} else {
			out.Notice = "Execution interrupted before starting; the JS window and variables were preserved."
		}
	case mode.StatusTimeout:
		if graceExpired {
			out.Notice = "Execution timed out and did not stop within the grace period. The JS window was destroyed and previous variables were lost."
		} else if out.SessionClosed {
			out.Notice = "Execution timed out. The JS window is closed."
		} else if res.StatePartial {
			out.Notice = "Execution timed out mid-turn; the JS window and variables were preserved, though partial state may have changed."
		} else {
			out.Notice = "Execution timed out before starting; the JS window and variables were preserved."
		}
	case mode.StatusClosed:
		if ctxErr != nil {
			out.Status = string(mode.StatusCanceled)
			out.StatePartial = true
			out.Notice = "Execution hard-interrupted; the JS window was destroyed and previous variables were lost."
			if out.Error != nil {
				out.Error.Status = string(mode.StatusCanceled)
				out.Error.Message = "execution hard-interrupted; window destroyed"
			}
		}
	}

	if out.Status == "" {
		if runErr != nil {
			out.Status = string(mode.StatusRuntimeError)
		} else {
			out.Status = StatusCompleted
		}
	}
	if runErr != nil && out.Error == nil {
		out.Error = &ToolError{
			Status:  out.Status,
			Message: runErr.Error(),
		}
	}
}

// RecordExecution records a completed execution turn to rec when debug logging is enabled.
func RecordExecution(rec *debuglog.Recorder, start time.Time, req ExecRequest, out ExecResult, execErr error) {
	if !debuglog.Enabled || rec == nil {
		return
	}
	ev := debuglog.Execution{
		SessionID:               out.SessionID,
		SessionRebuilt:          out.SessionRebuilt,
		SessionClosed:           out.SessionClosed,
		CallID:                  req.CallID,
		Interrupted:             out.Status == string(mode.StatusCanceled) || out.Status == string(mode.StatusInterrupted),
		Code:                    req.Code,
		Inputs:                  req.Inputs,
		Duration:                time.Since(start),
		Status:                  out.Status,
		IsError:                 execErr != nil,
		HasResult:               out.HasResult,
		Result:                  out.Value,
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
		ev.ErrorStatus = out.Error.Status
		ev.ErrorMessage = out.Error.Message
		ev.ErrorFilename = out.Error.Filename
		ev.ErrorLine = out.Error.Line
		ev.ErrorColumn = out.Error.Column
	} else if execErr != nil {
		ev.ErrorMessage = execErr.Error()
	}
	rec.Record(ev)
}
