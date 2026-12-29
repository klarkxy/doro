// Package console defines the shared window protocol and text transcript.
// It does not open a terminal or depend on a specific editor or desktop toolkit.
package console

import (
	"context"
	"errors"
	"strings"

	"github.com/klarkxy/doro/internal/approval"
)

// ActionApprovalHandler handles dispatch-time per-action confirmation prompts
// (#411) on interactive frontends (TUI, Desktop GUI). It adapts directly to
// approval.DeciderFunc.
type ActionApprovalHandler func(ctx context.Context, act approval.Action) (approval.Reply, error)

// DecideAction implements approval.Decider.
func (h ActionApprovalHandler) DecideAction(ctx context.Context, act approval.Action) (approval.Reply, error) {
	if h == nil {
		return approval.Reply{Decision: approval.DenyOnce, Reason: "no approval handler"}, approval.ErrNoChannel
	}
	return h(ctx, act)
}

// SecretInputHandler captures a protected non-echoing secret answer for
// `user.ask(question, { secret: true })` (#412). Implementations MUST NEVER
// echo the plaintext answer into scrollback or persist it to transcript history.
type SecretInputHandler func(ctx context.Context, req AskPromptEvent) (string, error)

// ErrInterrupted reports a cancelled interactive answer.
var ErrInterrupted = errors.New("tui: input interrupted")

// SubmissionID identifies one in-process frontend operation. A single submission
// may contain several nested JS turns. Neither VM result numbers nor host session
// names uniquely identify the originating frontend after a reconnect.
type SubmissionID struct {
	Window uint64
	Number uint64
}

// SubmitRequest describes a completed user submission handed to a WindowBackend.
type SubmitRequest struct {
	Actor          string
	Code           string
	FloorDepth     int
	Classification InputClassification
	// AlreadyEchoed is true when an interactive TTY editor already echoed the
	// human's typed input on screen so EventInput need not reprint it.
	AlreadyEchoed bool
}

// SubmitOutcome reports the backend outcome of a single submitted turn.
type SubmitOutcome struct {
	// Execution names the VM that produced this turn's numbered results.
	// Compare with the post-turn session and generation before reusing them.
	Execution  VMIdentity
	Submission SubmissionID
	// Pair SessionID with VMGeneration to identify live references. A
	// recreated host session under the same name can start at generation 1.
	SessionID string
	// VMGeneration identifies the VM after the turn, including any reset.
	// SessionClosed also invalidates live references before a VM is rebuilt.
	VMGeneration  int
	TurnIndex     int
	Exit          bool
	ExitCode      int
	SessionClosed bool
	// ResetPending means the host accepted a deferred reset; discard live handles now.
	ResetPending bool
}

// VMIdentity distinguishes generations and recreated logical sessions.
type VMIdentity struct {
	SessionID  string
	Generation int
}

// ResultsLive reports whether this turn's numbered results still belong
// to the active VM. It does not tell whether the turn bound any result.
func (o SubmitOutcome) ResultsLive() bool {
	return !o.SessionClosed && !o.ResetPending && !o.Exit && o.Execution.SessionID != "" &&
		o.Execution.SessionID == o.SessionID && o.Execution.Generation == o.VMGeneration
}

// WindowBackend is the narrow bridge between an interactive frontend and
// the underlying JS window + optional Agent runtime (#79/#80).
type WindowBackend interface {
	// Submit executes a turn (JS code or comment-only doro.ask sugar) and streams
	// WindowEvents to emit while running.
	Submit(ctx context.Context, req SubmitRequest, emit func(WindowEvent) error) (SubmitOutcome, error)
	// HardInterrupt escalates an in-flight soft interrupt to immediate window destruction.
	HardInterrupt() error
}

// WindowBackendFunc adapts a submit function (and optional hard-interrupt callback)
// into a WindowBackend.
type WindowBackendFunc struct {
	SubmitFunc        func(ctx context.Context, req SubmitRequest, emit func(WindowEvent) error) (SubmitOutcome, error)
	HardInterruptFunc func() error
}

// Submit invokes SubmitFunc.
func (f WindowBackendFunc) Submit(ctx context.Context, req SubmitRequest, emit func(WindowEvent) error) (SubmitOutcome, error) {
	if f.SubmitFunc == nil {
		return SubmitOutcome{}, nil
	}
	return f.SubmitFunc(ctx, req, emit)
}

// HardInterrupt invokes HardInterruptFunc if non-nil.
func (f WindowBackendFunc) HardInterrupt() error {
	if f.HardInterruptFunc == nil {
		return nil
	}
	return f.HardInterruptFunc()
}

// All four JS line terminators must start a new comment, even in a single
// pasted string. A line comment cannot be closed by a literal */ in prose.
var commentBreaks = strings.NewReplacer(
	"\r\n", "\n// ", "\r", "\n// ", "\n", "\n// ",
	"\u2028", "\n// ", "\u2029", "\n// ",
)

// PrepareInput preserves the original question while making AI input safe as JS.
func PrepareInput(text string, ai bool) (string, InputClassification) {
	if !ai {
		return text, ClassifyInput(text)
	}
	if strings.TrimSpace(text) == "" {
		return "", InputClassification{Kind: InputEmpty}
	}
	// Pass through the original question. ClassifyInput intentionally trims
	// ordinary JS comments and drops blank lines.
	return "// " + commentBreaks.Replace(text), InputClassification{
		Kind:        InputCommentOnly,
		CommentText: text,
	}
}
