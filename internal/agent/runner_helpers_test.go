package agent

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/klarkxy/doro/mode"
)

func TestToolErrorFromMode(t *testing.T) {
	if got := ToolErrorFromMode(nil); got != nil {
		t.Fatalf("ToolErrorFromMode(nil) = %+v, want nil", got)
	}

	frames := []mode.StackFrame{
		{FuncName: "main", Filename: "script.js", Line: 10, Column: 4},
	}
	in := &mode.Error{
		Status:   mode.StatusRuntimeError,
		Message:  "boom",
		Filename: "script.js",
		Line:     10,
		Column:   4,
		Stack:    frames,
	}
	got := ToolErrorFromMode(in)
	want := &ToolError{
		Status:   string(mode.StatusRuntimeError),
		Message:  "boom",
		Filename: "script.js",
		Line:     10,
		Column:   4,
		Stack:    frames,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ToolErrorFromMode() = %+v, want %+v", got, want)
	}
}

func TestExecResultFromMode(t *testing.T) {
	logs := []mode.LogEntry{{Level: "info", Message: "hello"}}
	bgLogs := []mode.LogEntry{{Level: "warn", Message: "bg"}}
	bgWarnings := []mode.BackgroundSourceWarning{
		{TurnSeq: 2, SourceWarning: mode.SourceWarning{Source: "fs.glob", Reason: "maxPatterns"}},
	}
	modeErr := &mode.Error{
		Status:   mode.StatusRuntimeError,
		Message:  "fail",
		Filename: "eval.js",
		Line:     3,
		Column:   7,
	}
	res := mode.Result{
		SessionID:                       "sess-1",
		TurnSeq:                         5,
		Status:                          mode.StatusRuntimeError,
		HasResult:                       true,
		Value:                           "val",
		Preview:                         true,
		Truncated:                       true,
		IsNull:                          false,
		IsUndefined:                     false,
		Logs:                            logs,
		LogsTruncated:                   true,
		LogsDropped:                     2,
		BackgroundLogs:                  bgLogs,
		BackgroundLogsTruncated:         true,
		BackgroundLogsDropped:           3,
		BackgroundSourceWarnings:        bgWarnings,
		BackgroundSourceWarningsDropped: 1,
		StatePartial:                    true,
		SessionClosed:                   false,
		Error:                           modeErr,
	}

	got := ExecResultFromMode(res, 4, true)
	want := ExecResult{
		SessionID:               "sess-1",
		Index:                   5,
		VMGeneration:            4,
		Status:                  string(mode.StatusRuntimeError),
		HasResult:               true,
		Value:                   "val",
		Preview:                 true,
		Truncated:               true,
		IsNull:                  false,
		IsUndefined:             false,
		Logs:                    logs,
		LogsTruncated:           true,
		LogsDropped:             2,
		BackgroundLogs:          bgLogs,
		BackgroundLogsTruncated: true,
		BackgroundLogsDropped:   3,
		BackgroundWarnings:      BackgroundWarningsFrom(res),
		StatePartial:            true,
		SessionClosed:           true,
		Error:                   ToolErrorFromMode(modeErr),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ExecResultFromMode() =\n%+v\nwant:\n%+v", got, want)
	}

	nilErrGot := ExecResultFromMode(mode.Result{Status: mode.StatusCompleted, IsNull: true, IsUndefined: true}, 1, false)
	if nilErrGot.Error != nil {
		t.Fatalf("expected nil Error, got %+v", nilErrGot.Error)
	}
	if !nilErrGot.IsNull || !nilErrGot.IsUndefined {
		t.Fatalf("expected IsNull and IsUndefined true, got %+v", nilErrGot)
	}
}

func TestNormalizeExecResult(t *testing.T) {
	// Nil receiver must be a safe no-op.
	NormalizeExecResult(nil, mode.Result{}, nil, nil)

	tests := []struct {
		name             string
		out              ExecResult
		res              mode.Result
		ctxErr           error
		runErr           error
		wantStatus       string
		wantNotice       string
		wantStatePartial bool
		wantErrStatus    string
		wantErrMessage   string
	}{
		{
			name: "interrupted grace expired",
			out:  ExecResult{Status: string(mode.StatusInterrupted), SessionClosed: true},
			res: mode.Result{
				Status: mode.StatusInterrupted,
				Error:  &mode.Error{Status: mode.StatusInterrupted, SessionClosed: true},
			},
			wantStatus: string(mode.StatusInterrupted),
			wantNotice: "Execution did not stop within the grace period. The JS window was destroyed and previous variables were lost.",
		},
		{
			name: "canceled closed without grace expiry",
			out:  ExecResult{Status: string(mode.StatusCanceled), SessionClosed: true},
			res: mode.Result{
				Status: mode.StatusCanceled,
				Error:  &mode.Error{Status: mode.StatusCanceled, SessionClosed: false},
			},
			wantStatus: string(mode.StatusCanceled),
			wantNotice: "Execution was interrupted. The JS window is closed.",
		},
		{
			name:             "interrupted mid-turn",
			out:              ExecResult{Status: string(mode.StatusInterrupted), StatePartial: true},
			res:              mode.Result{Status: mode.StatusInterrupted, StatePartial: true},
			wantStatus:       string(mode.StatusInterrupted),
			wantNotice:       "Execution interrupted mid-turn; the JS window and variables were preserved, though partial state may have changed.",
			wantStatePartial: true,
		},
		{
			name:       "interrupted before starting",
			out:        ExecResult{Status: string(mode.StatusInterrupted)},
			res:        mode.Result{Status: mode.StatusInterrupted},
			wantStatus: string(mode.StatusInterrupted),
			wantNotice: "Execution interrupted before starting; the JS window and variables were preserved.",
		},
		{
			name: "timeout grace expired",
			out:  ExecResult{Status: string(mode.StatusTimeout), SessionClosed: true},
			res: mode.Result{
				Status: mode.StatusTimeout,
				Error:  &mode.Error{Status: mode.StatusTimeout, SessionClosed: true},
			},
			wantStatus: string(mode.StatusTimeout),
			wantNotice: "Execution timed out and did not stop within the grace period. The JS window was destroyed and previous variables were lost.",
		},
		{
			name:       "timeout closed without grace expiry",
			out:        ExecResult{Status: string(mode.StatusTimeout), SessionClosed: true},
			res:        mode.Result{Status: mode.StatusTimeout},
			wantStatus: string(mode.StatusTimeout),
			wantNotice: "Execution timed out. The JS window is closed.",
		},
		{
			name:             "timeout mid-turn",
			out:              ExecResult{Status: string(mode.StatusTimeout), StatePartial: true},
			res:              mode.Result{Status: mode.StatusTimeout, StatePartial: true},
			wantStatus:       string(mode.StatusTimeout),
			wantNotice:       "Execution timed out mid-turn; the JS window and variables were preserved, though partial state may have changed.",
			wantStatePartial: true,
		},
		{
			name:       "timeout before starting",
			out:        ExecResult{Status: string(mode.StatusTimeout)},
			res:        mode.Result{Status: mode.StatusTimeout},
			wantStatus: string(mode.StatusTimeout),
			wantNotice: "Execution timed out before starting; the JS window and variables were preserved.",
		},
		{
			name: "hard-interrupt closed with ctx error rewrites status and error",
			out: ExecResult{
				Status: string(mode.StatusClosed),
				Error:  &ToolError{Status: string(mode.StatusClosed), Message: "session closed"},
			},
			res:              mode.Result{Status: mode.StatusClosed},
			ctxErr:           context.Canceled,
			wantStatus:       string(mode.StatusCanceled),
			wantNotice:       "Execution hard-interrupted; the JS window was destroyed and previous variables were lost.",
			wantStatePartial: true,
			wantErrStatus:    string(mode.StatusCanceled),
			wantErrMessage:   "execution hard-interrupted; window destroyed",
		},
		{
			name:       "closed without ctx error preserves status",
			out:        ExecResult{Status: string(mode.StatusClosed)},
			res:        mode.Result{Status: mode.StatusClosed},
			wantStatus: string(mode.StatusClosed),
		},
		{
			name:       "empty status defaults to completed when runErr is nil",
			out:        ExecResult{},
			res:        mode.Result{},
			wantStatus: StatusCompleted,
		},
		{
			name:           "empty status defaults to runtime_error and fills error fallback when runErr is non-nil",
			out:            ExecResult{},
			res:            mode.Result{},
			runErr:         errors.New("transport failed"),
			wantStatus:     string(mode.StatusRuntimeError),
			wantErrStatus:  string(mode.StatusRuntimeError),
			wantErrMessage: "transport failed",
		},
		{
			name: "existing out.Error is preserved when runErr is non-nil",
			out: ExecResult{
				Status: string(mode.StatusRuntimeError),
				Error:  &ToolError{Status: string(mode.StatusRuntimeError), Message: "original"},
			},
			res:            mode.Result{Status: mode.StatusRuntimeError},
			runErr:         errors.New("wrapper error"),
			wantStatus:     string(mode.StatusRuntimeError),
			wantErrStatus:  string(mode.StatusRuntimeError),
			wantErrMessage: "original",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out := tc.out
			NormalizeExecResult(&out, tc.res, tc.ctxErr, tc.runErr)
			if out.Status != tc.wantStatus {
				t.Errorf("Status = %q, want %q", out.Status, tc.wantStatus)
			}
			if out.Notice != tc.wantNotice {
				t.Errorf("Notice = %q, want %q", out.Notice, tc.wantNotice)
			}
			if out.StatePartial != tc.wantStatePartial {
				t.Errorf("StatePartial = %v, want %v", out.StatePartial, tc.wantStatePartial)
			}
			if tc.wantErrMessage != "" {
				if out.Error == nil {
					t.Fatalf("Error = nil, want message %q", tc.wantErrMessage)
				}
				if out.Error.Status != tc.wantErrStatus {
					t.Errorf("Error.Status = %q, want %q", out.Error.Status, tc.wantErrStatus)
				}
				if out.Error.Message != tc.wantErrMessage {
					t.Errorf("Error.Message = %q, want %q", out.Error.Message, tc.wantErrMessage)
				}
			} else if out.Error != nil {
				t.Errorf("Error = %+v, want nil", out.Error)
			}
		})
	}
}

func TestRecordExecution_NilRecorderSafe(t *testing.T) {
	RecordExecution(nil, time.Now(), ExecRequest{CallID: "c1", Code: "1+1"}, ExecResult{Status: StatusCompleted}, nil)
}
