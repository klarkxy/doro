package agent

import "context"

// PermissionDecision represents the host's decision for a single tool invocation.
type PermissionDecision string

const (
	PermissionAllow PermissionDecision = "allow"
	PermissionDeny  PermissionDecision = "deny"
)

// PermissionScopeOnce marks that an approval applies strictly to the current
// tool invocation. A single loop run can never grant future/persistent permissions.
const PermissionScopeOnce = "once"

// DenyAction controls loop behavior when PermissionDecider denies a tool call.
type DenyAction int

const (
	// DenyStopTurn emits the denial result, records paired tool_result history,
	// and immediately ends the turn with StopPermissionDenied (default).
	DenyStopTurn DenyAction = iota
	// DenyFeedbackToModel records the denial as an error tool_result and lets
	// the model continue and reply to the user.
	DenyFeedbackToModel
)

// PermissionRequest describes a pending tool execution awaiting host approval.
type PermissionRequest struct {
	RequestID  string
	CallID     string
	ToolName   string
	Capability string
	Reason     string
	Code       string
	Inputs     map[string]any
}

// PermissionReply is the host's response to a PermissionRequest.
// It intentionally exposes no persistent-grant flag; each loop invocation is
// evaluated independently.
type PermissionReply struct {
	Decision PermissionDecision
	Reason   string
}

// PermissionDecider decides whether a single tool call may execute.
type PermissionDecider interface {
	Decide(ctx context.Context, req PermissionRequest) (PermissionReply, error)
}

// PermissionDeciderFunc adapts a function into a PermissionDecider.
type PermissionDeciderFunc func(ctx context.Context, req PermissionRequest) (PermissionReply, error)

// Decide invokes f.
func (f PermissionDeciderFunc) Decide(ctx context.Context, req PermissionRequest) (PermissionReply, error) {
	return f(ctx, req)
}
