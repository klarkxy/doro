package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/subagent"
)

// errConfirmationEscaped signals that the user pressed standalone Esc at a
// dispatch-time confirmation prompt to deny the action once cleanly.
var errConfirmationEscaped = errors.New("tui: confirmation escaped")

type confirmationDecisionKind uint8

const (
	confirmInvalid confirmationDecisionKind = iota
	confirmAllow
	confirmDeny
)

// ParseConfirmationDecision strictly classifies explicit confirmation text.
// Only exact ASCII `y`/`yes` (allow) and `n`/`no` (deny) after ASCII space/tab
// trimming are accepted. Bare Enter, full-width/IME composition text, stray
// keys, and trailing tokens are rejected as invalid so accidental Enter or IME
// input never authorizes or silently discards user drafts.
func ParseConfirmationDecision(raw string) confirmationDecisionKind {
	trimmed := strings.Trim(raw, " \t\r\n")
	if trimmed == "" {
		return confirmInvalid
	}
	switch strings.ToLower(trimmed) {
	case "y", "yes":
		return confirmAllow
	case "n", "no":
		return confirmDeny
	default:
		return confirmInvalid
	}
}

// FormatActionApprovalRequest renders a bounded, redacted dispatch-time
// confirmation prompt showing action kind, target, detail summary, SecretEnv
// variable names (never values), out-of-workspace marker, and exec boundary note.
// Emits zero ANSI escape sequences when theme.Enabled is false.
func FormatActionApprovalRequest(act approval.Action, floorDepth int, theme console.Theme) string {
	indent := console.FloorIndent(floorDepth)
	var lines []string

	if strings.TrimSpace(act.TaskID) != "" {
		title := fmt.Sprintf("[confirm subagent action] %s -> %s", act.Kind, act.Target)
		lines = append(lines, indent+wrapTheme(theme, theme.SystemNotice, title))
		dispatcher := strings.TrimSpace(act.Dispatcher)
		if dispatcher == "" {
			dispatcher = "user"
		}
		lines = append(lines, indent+"  "+wrapTheme(theme, theme.Dim, "dispatcher: ")+dispatcher)
		taskLabel := act.TaskID
		if strings.TrimSpace(act.TaskTitle) != "" {
			taskLabel += " (" + act.TaskTitle + ")"
		}
		lines = append(lines, indent+"  "+wrapTheme(theme, theme.Dim, "task: ")+taskLabel)
		if strings.TrimSpace(act.Target) != "" {
			lines = append(lines, indent+"  "+wrapTheme(theme, theme.Dim, "target: ")+act.Target)
		}
		scopeText := strings.TrimSpace(act.ImpactScope)
		if scopeText == "" {
			scopeText = "scoped subagent write"
		}
		lines = append(lines, indent+"  "+wrapTheme(theme, theme.Dim, "impact scope: ")+scopeText)
		if strings.TrimSpace(act.Precondition) != "" {
			lines = append(lines, indent+"  "+wrapTheme(theme, theme.Dim, "precondition: ")+act.Precondition)
		}
	} else {
		title := fmt.Sprintf("[confirm action] %s -> %s", act.Kind, act.Target)
		lines = append(lines, indent+wrapTheme(theme, theme.SystemNotice, title))
	}
	if strings.TrimSpace(act.Detail) != "" {
		lines = append(lines, indent+"  "+wrapTheme(theme, theme.Dim, "detail: ")+act.Detail)
	}
	if len(act.SecretEnvNames) > 0 {
		lines = append(lines, indent+"  "+wrapTheme(theme, theme.SystemNotice, "secret_env: ["+strings.Join(act.SecretEnvNames, ", ")+"] (names only)"))
	}
	if act.OutOfWorkspace {
		lines = append(lines, indent+"  "+wrapTheme(theme, theme.ErrorTitle, "scope: out-of-workspace"))
	}
	if strings.TrimSpace(act.BoundaryNote) != "" {
		lines = append(lines, indent+"  "+wrapTheme(theme, theme.SystemNotice, "boundary: "+act.BoundaryNote))
	}
	lines = append(lines, indent+"  "+wrapTheme(theme, theme.Dim, "Confirm once? Enter 'y'/'yes' to allow, or 'n'/'no' (Esc / Ctrl+C) to deny:"))
	return strings.Join(lines, "\n")
}

// FormatActionApprovalReply renders a single-line summary of a settled
// dispatch-time confirmation decision.
func FormatActionApprovalReply(reply console.ActionApprovalReplyEvent, floorDepth int, theme console.Theme) string {
	indent := console.FloorIndent(floorDepth)
	msg := fmt.Sprintf("action %s", reply.Decision)
	if strings.TrimSpace(reply.Reason) != "" {
		msg += ": " + reply.Reason
	}
	seq := theme.Summary
	if reply.Decision != approval.AllowOnce {
		seq = theme.SystemNotice
	}
	return indent + wrapTheme(theme, seq, msg)
}

// ActionApprovalHandler adapts this TUI into a console.ActionApprovalHandler
// (which implements approval.Decider) for dispatch-time per-action confirmation (#411).
func (t *TUI) ActionApprovalHandler() console.ActionApprovalHandler {
	return func(ctx context.Context, act approval.Action) (approval.Reply, error) {
		return t.PromptActionApproval(ctx, act)
	}
}

// SubagentApprovalBridge adapts this TUI into a host-independent
// subagent.ApprovalBridge (#457) so child subagents can request and receive
// dispatch-time approvals even while the parent turn is blocked in
// `await subagent.wait(id)`.
func (t *TUI) SubagentApprovalBridge() subagent.ApprovalBridge {
	return subagent.ApprovalBridgeFunc(func(ctx context.Context, req subagent.TaskApprovalRequest) (approval.Reply, error) {
		return t.PromptTaskApproval(ctx, req)
	})
}

func (t *TUI) acquireApprovalPromptLock(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	t.approvalPromptMu.Lock()
	if t.approvalPromptSem == nil {
		t.approvalPromptSem = make(chan struct{}, 1)
	}
	sem := t.approvalPromptSem
	t.approvalPromptMu.Unlock()

	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	default:
	}
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// PromptTaskApproval presents a host-independent cross-task approval prompt on
// the terminal, serializing concurrent subagent prompts cleanly and explicitly
// displaying dispatcher, child task ID/title, target path, impact scope, and
// precondition digest. Fails closed when no interactive terminal is available.
func (t *TUI) PromptTaskApproval(ctx context.Context, req subagent.TaskApprovalRequest) (approval.Reply, error) {
	if t == nil || (t.plain && t.cfg.Editor == nil) {
		return approval.Reply{
			Decision: approval.DenyOnce,
			Reason:   approval.ErrNoChannel.Error(),
		}, approval.ErrNoChannel
	}
	if err := ctx.Err(); err != nil {
		return approval.Reply{Decision: approval.DenyOnce, Reason: "canceled"}, err
	}

	release, err := t.acquireApprovalPromptLock(ctx)
	if err != nil {
		return approval.Reply{Decision: approval.DenyOnce, Reason: "canceled"}, err
	}
	defer release()

	if err := ctx.Err(); err != nil {
		return approval.Reply{Decision: approval.DenyOnce, Reason: "canceled"}, err
	}

	act := req.Action
	if act.RequestID == "" {
		act.RequestID = req.RequestID
	}
	if act.TaskID == "" {
		act.TaskID = req.TaskID
	}
	if act.TaskTitle == "" {
		act.TaskTitle = req.TaskTitle
	}
	if act.Dispatcher == "" {
		act.Dispatcher = req.Dispatcher
	}
	if act.Target == "" {
		act.Target = req.TargetPath
	}
	if act.ImpactScope == "" {
		act.ImpactScope = req.ImpactScope
	}
	if act.Precondition == "" {
		act.Precondition = req.Precondition
	}
	if act.VMGeneration == 0 {
		act.VMGeneration = req.VMGeneration
	}
	if act.ArgsHash == "" {
		act.ArgsHash = req.ArgsHash
	}

	return t.promptActionApprovalLocked(ctx, act)
}

// PromptActionApproval presents an IME-safe dispatch-time per-action
// confirmation prompt (#411), serialized with cross-task subagent approvals so
// parent and subagent prompts queue cleanly without superseding each other (#464).
//
// Security & UX invariants:
//   - Accepts ONLY explicit typed `y`/`yes` (AllowOnce) or `n`/`no`/`Esc`/`Ctrl+C` (DenyOnce).
//   - Rejects accidental bare Enter, IME composition text, stray keys, and
//     bracketed-pasted text by re-prompting with an explicit hint (never
//     approving and never discarding/submitting any queued user draft).
//   - Never writes confirmation input to JS or AI history.
//   - Fails closed with DenyOnce on EOF, context cancellation, or Ctrl+C.
func (t *TUI) PromptActionApproval(ctx context.Context, act approval.Action) (approval.Reply, error) {
	if err := ctx.Err(); err != nil {
		return approval.Reply{Decision: approval.DenyOnce, Reason: "canceled"}, err
	}
	release, err := t.acquireApprovalPromptLock(ctx)
	if err != nil {
		return approval.Reply{Decision: approval.DenyOnce, Reason: "canceled"}, err
	}
	defer release()
	return t.promptActionApprovalLocked(ctx, act)
}

func (t *TUI) promptActionApprovalLocked(ctx context.Context, act approval.Action) (approval.Reply, error) {
	if err := ctx.Err(); err != nil {
		return approval.Reply{Decision: approval.DenyOnce, Reason: "canceled"}, err
	}

	// Preserve any in-progress top-level editor draft before taking the terminal.
	t.snapshotActiveDraft()

	p, err := t.beginPrompt(ctx, false)
	if err != nil {
		return approval.Reply{Decision: approval.DenyOnce, Reason: "canceled"}, err
	}

	// Avoid printing the action card twice when Window already emitted
	// console.EventActionApprovalRequest for this exact RequestID.
	alreadyAnnounced := false
	if act.RequestID != "" {
		if tracker, ok := t.consumer.(interface{ LastAnnouncedApprovalID() string }); ok {
			alreadyAnnounced = tracker.LastAnnouncedApprovalID() == act.RequestID
		}
	}
	if !alreadyAnnounced {
		_ = t.consumer.Consume(console.WindowEvent{
			Type:       console.EventActionApprovalRequest,
			Actor:      "doro",
			FloorDepth: 1,
			ActionApprovalRequest: &console.ActionApprovalRequestEvent{
				Action: act,
			},
		})
	}

	theme := t.renderer.Theme()
	prompt := console.FormatPromptForRole("confirm [y/n]", 1, true, theme)

	for {
		if err := ctx.Err(); err != nil {
			return approval.Reply{Decision: approval.DenyOnce, Reason: "canceled"}, err
		}

		input := &lineInput{
			prompt:  p,
			confirm: true,
			first:   true,
		}
		readCtx := context.WithValue(ctx, lineInputKey{}, input)
		type readResult struct {
			raw string
			err error
		}
		resCh := make(chan readResult, 1)
		go func() {
			r, e := t.editor.ReadLine(readCtx, prompt)
			resCh <- readResult{raw: r, err: e}
		}()

		var raw string
		var readErr error
		select {
		case res := <-resCh:
			raw, readErr = res.raw, res.err
		case <-ctx.Done():
			// Immediately unblock and release the approval prompt lock when a
			// pending approval is revoked/timed out while ReadLine is blocked (#463).
			// Replace promptGeneration with a non-nil sentinel prompt (NEVER nil!)
			// so any lingering readline goroutine cannot dereference a nil prompt.
			t.inputMu.Lock()
			if t.promptGeneration.Load() == p {
				t.promptGeneration.Store(&inputPrompt{owner: t})
			}
			t.inputMu.Unlock()
			return approval.Reply{Decision: approval.DenyOnce, Reason: "canceled"}, ctx.Err()
		}

		if errors.Is(readErr, errConfirmationEscaped) {
			t.inputMu.Lock()
			superseded := t.promptGeneration.Load() != p
			t.inputMu.Unlock()
			if superseded {
				return approval.Reply{Decision: approval.DenyOnce, Reason: "superseded"}, errPromptSuperseded
			}
			return approval.Reply{Decision: approval.DenyOnce, Reason: "denied via Esc"}, nil
		}

		if readErr != nil {
			t.inputMu.Lock()
			checkedErr := t.promptErrorLocked(ctx, p, readErr)
			t.inputMu.Unlock()
			if errors.Is(checkedErr, io.EOF) {
				return approval.Reply{Decision: approval.DenyOnce, Reason: "no explicit confirmation (EOF)"}, nil
			}
			if errors.Is(checkedErr, ErrInterrupted) {
				return approval.Reply{Decision: approval.DenyOnce, Reason: "interrupted"}, ErrInterrupted
			}
			return approval.Reply{Decision: approval.DenyOnce, Reason: "canceled"}, checkedErr
		}

		t.inputMu.Lock()
		if checkErr := t.promptErrorLocked(ctx, p, nil); checkErr != nil {
			t.inputMu.Unlock()
			return approval.Reply{Decision: approval.DenyOnce, Reason: "canceled"}, checkErr
		}
		t.inputMu.Unlock()

		// Reject pasted confirmation text (e.g. accidental clipboard paste of "y\n").
		if input.literal {
			_ = t.consumer.Consume(console.WindowEvent{
				Type:       console.EventSystemNotice,
				FloorDepth: 1,
				Notice:     "pasted input ignored for confirmation; please type 'y'/'yes' or 'n'/'no' (or press Esc / Ctrl+C)",
			})
			continue
		}

		switch ParseConfirmationDecision(raw) {
		case confirmAllow:
			return approval.Reply{Decision: approval.AllowOnce, Reason: "approved once"}, nil
		case confirmDeny:
			return approval.Reply{Decision: approval.DenyOnce, Reason: "denied by user"}, nil
		default:
			_ = t.consumer.Consume(console.WindowEvent{
				Type:       console.EventSystemNotice,
				FloorDepth: 1,
				Notice:     "explicit confirmation required: enter 'y'/'yes' to allow once, or 'n'/'no' (Esc / Ctrl+C) to deny (bare Enter, IME composition, and stray keys are ignored)",
			})
		}
	}
}
