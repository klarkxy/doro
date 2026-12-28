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
	_, err := r.mgr.SessionControl(r.key).Status()
	return err != nil
}

// Execute submits JS code to the logical session in host.Manager under WakeTwoBeat
// with actor attribution ("doro"). The host can also close a window
// independently of a soft interruption.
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
	// The manager knows whether the VM was replaced after this turn. Avoid
	// copying the entire history before every call just to infer that change.
	postTurnRebuilt := subRes.ResetAfterTurn
	sessArchived := subRes.State == host.StateArchived
	sessRebuilt := subRes.WokeFromArchive || postTurnRebuilt
	sessClosed := res.SessionClosed || subRes.State == host.StateClosed ||
		errors.Is(err, host.ErrSessionClosed) || errors.Is(err, host.ErrHostClosed)
	vmGen := subRes.VMGeneration
	if vmGen == 0 && !sessClosed && !sessArchived {
		if status, statusErr := r.mgr.SessionControl(r.key).Status(); statusErr == nil && status.State == host.StateHot {
			vmGen = status.VMGeneration
		}
	}
	turnIndex := res.TurnSeq
	if sessRebuilt || sessClosed || sessArchived {
		turnIndex = 0
	}
	out := agent.ExecResultFromMode(res, vmGen, sessClosed)
	if subRes.SessionID != "" {
		out.SessionID = subRes.SessionID
	}
	out.Index = turnIndex
	out.SessionRebuilt = sessRebuilt
	switch {
	case postTurnRebuilt:
		out.Notice = "Session VM was rebuilt after this turn; previous variables were cleared."
	case sessArchived:
		out.Notice = "Session was archived after this turn; previous variables were cleared (submit again to wake a fresh VM)."
	}

	agent.NormalizeExecResult(&out, res, ctx.Err(), err)
	if out.Notice == "" && subRes.Notice != "" {
		out.Notice = subRes.Notice
	}

	out.ApplySourceWarnings(res)
	if debuglog.Enabled && r.debugRec != nil {
		r.recordExec(start, req, out, err)
	}

	return out, err
}

func (r *hostSessionRunner) recordExec(start time.Time, req agent.ExecRequest, out agent.ExecResult, execErr error) {
	agent.RecordExecution(r.debugRec, start, req, out, execErr)
}
