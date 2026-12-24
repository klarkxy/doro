package acp

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/debuglog"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/mode"
)

// hostSessionRunner adapts a logical session managed by *host.Manager to the
// internal/agent.Runner interface so ACP reuses the exact same Host VM pool
// and soft-interrupt semantics as all other doro frontends.
type hostSessionRunner struct {
	mgr      *host.Manager
	key      host.SessionKey
	cwd      string
	debugRec *debuglog.Recorder

	mu           sync.Mutex
	activeCallID string
	closed       bool
}

func newHostSessionRunner(mgr *host.Manager, key host.SessionKey, cwd string, debugRec *debuglog.Recorder) *hostSessionRunner {
	return &hostSessionRunner{
		mgr:      mgr,
		key:      key,
		cwd:      cwd,
		debugRec: debugRec,
	}
}

func (r *hostSessionRunner) ActiveCallID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.activeCallID
}

func (r *hostSessionRunner) MarkClosed() {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
}

// Closed reports whether the logical session has been closed.
func (r *hostSessionRunner) Closed() bool {
	r.mu.Lock()
	closed := r.closed
	r.mu.Unlock()
	if closed || r.mgr == nil {
		return true
	}
	_, ok := r.mgr.Get(r.key)
	return !ok
}

// Execute submits JS code to the logical session in host.Manager under WakeDirect
// with actor attribution ("doro"). Interruptions preserve the VM & variables
// unless execution exceeds InterruptGrace (SessionClosed: true).
func (r *hostSessionRunner) Execute(ctx context.Context, req agent.ExecRequest) (agent.ExecResult, error) {
	var start time.Time
	if debuglog.Enabled && r.debugRec != nil {
		start = time.Now()
	}

	r.mu.Lock()
	if r.closed || r.mgr == nil {
		r.mu.Unlock()
		return agent.ExecResult{
			Status:            agent.StatusCapabilityMissing,
			SessionClosed:     true,
			CapabilityMissing: true,
			Error: &agent.ToolError{
				Status:  agent.StatusCapabilityMissing,
				Code:    "no_session",
				Message: "no runtime window is attached",
			},
		}, agent.ErrCapabilityMissing
	}
	r.activeCallID = req.CallID
	r.mu.Unlock()

	defer func() {
		r.mu.Lock()
		if r.activeCallID == req.CallID {
			r.activeCallID = ""
		}
		r.mu.Unlock()
	}()

	prevSnap, hasPrev := r.mgr.Get(r.key)
	subRes, err := r.mgr.Submit(ctx, r.key, mode.Request{
		Code:    req.Code,
		Inputs:  req.Inputs,
		Timeout: req.Timeout,
		Actor:   "doro",
	}, host.SubmitOptions{
		WakePolicy:  host.WakeTwoBeat,
		Participant: "doro",
		CWD:         r.cwd,
	})

	// Under WakeTwoBeat, hitting an Archived session attaches a fresh VM without
	// executing submitted code so the model is explicitly warned that prior vars were lost.
	if subRes.Result.Status == host.StatusSessionArchived {
		notice := subRes.Notice
		if notice == "" {
			notice = "Session was archived while idle; attached a fresh VM (previous variables were lost). Re-submit code to execute in the new window."
		}
		out := agent.ExecResult{
			SessionID:      subRes.SessionID,
			VMGeneration:   subRes.VMGeneration,
			Status:         string(host.StatusSessionArchived),
			SessionRebuilt: true,
			Notice:         notice,
			Error: &agent.ToolError{
				Status:  string(host.StatusSessionArchived),
				Code:    string(host.StatusSessionArchived),
				Message: notice,
			},
		}
		if debuglog.Enabled && r.debugRec != nil {
			r.recordExec(start, req, out, errors.New(notice))
		}
		return out, nil
	}

	res := subRes.Result
	// Only infer post-turn VM rebuild when Submit actually ran and returned a
	// populated state (zero-value SubmitResult on pre-exec cancel/busy/closed
	// errors must never be misreported as a VM rebuild).
	postTurnRebuilt := subRes.CodeExecuted && subRes.State != "" && !subRes.WokeFromArchive &&
		((hasPrev && prevSnap.State == host.StateHot &&
			((prevSnap.VMID != "" && subRes.VMID != "" && subRes.VMID != prevSnap.VMID) ||
				(prevSnap.VMGeneration > 0 && subRes.VMGeneration > prevSnap.VMGeneration))) ||
			(!hasPrev && subRes.VMGeneration > 1))
	sessArchived := subRes.State == host.StateArchived
	sessRebuilt := subRes.WokeFromArchive || postTurnRebuilt
	sessClosed := res.SessionClosed || subRes.State == host.StateClosed ||
		errors.Is(err, host.ErrSessionClosed) || errors.Is(err, host.ErrHostClosed)
	vmGen := subRes.VMGeneration
	if vmGen == 0 && hasPrev && prevSnap.State == host.StateHot && !sessClosed && !sessArchived {
		vmGen = prevSnap.VMGeneration
	}
	turnIndex := res.TurnSeq
	if sessRebuilt || sessClosed || sessArchived {
		turnIndex = 0
	}
	out := agent.ExecResult{
		SessionID:               subRes.SessionID,
		Index:                   turnIndex,
		VMGeneration:            vmGen,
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
		StatePartial:            res.StatePartial,
		SessionClosed:           sessClosed,
		SessionRebuilt:          sessRebuilt,
	}
	switch {
	case postTurnRebuilt:
		out.Notice = "Session VM was rebuilt after this turn; previous variables were cleared."
	case sessArchived:
		out.Notice = "Session was archived after this turn; previous variables were cleared (submit again to wake a fresh VM)."
	}
	if out.SessionID == "" {
		out.SessionID = res.SessionID
	}

	if res.Error != nil {
		out.Error = &agent.ToolError{
			Status:   string(res.Error.Status),
			Message:  res.Error.Message,
			Filename: res.Error.Filename,
			Line:     res.Error.Line,
			Column:   res.Error.Column,
			Stack:    res.Error.Stack,
		}
	}

	switch res.Status {
	case mode.StatusInterrupted, mode.StatusCanceled:
		if sessClosed {
			out.Notice = "Execution interrupted and did not stop within grace period; the JS window was destroyed and previous variables were lost."
		} else if res.StatePartial {
			out.Notice = "Execution interrupted mid-turn; the JS window and variables were preserved, though partial state may have changed."
		} else {
			out.Notice = "Execution interrupted before starting; the JS window and variables were preserved."
		}
	case mode.StatusTimeout:
		if sessClosed {
			out.Notice = "Execution timed out and did not stop within grace period; the JS window was destroyed and previous variables were lost."
		} else if res.StatePartial {
			out.Notice = "Execution timed out mid-turn; the JS window and variables were preserved, though partial state may have changed."
		} else {
			out.Notice = "Execution timed out before starting; the JS window and variables were preserved."
		}
	case mode.StatusClosed:
		if ctx.Err() != nil {
			out.Status = string(mode.StatusCanceled)
			out.StatePartial = true
			out.Notice = "Execution hard-interrupted; the JS window was destroyed and previous variables were lost."
			if out.Error != nil {
				out.Error.Status = string(mode.StatusCanceled)
				out.Error.Message = "execution hard-interrupted; window destroyed"
			}
		}
	}
	if out.Notice == "" && subRes.Notice != "" {
		out.Notice = subRes.Notice
	}

	if out.Status == "" {
		if err != nil {
			out.Status = string(mode.StatusRuntimeError)
		} else {
			out.Status = agent.StatusCompleted
		}
	}
	if err != nil && out.Error == nil {
		out.Error = &agent.ToolError{
			Status:  out.Status,
			Message: err.Error(),
		}
	}

	if debuglog.Enabled && r.debugRec != nil {
		r.recordExec(start, req, out, err)
	}

	return out, err
}

func (r *hostSessionRunner) recordExec(start time.Time, req agent.ExecRequest, out agent.ExecResult, execErr error) {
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
	r.debugRec.Record(ev)
}
