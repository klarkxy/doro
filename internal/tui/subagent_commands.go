package tui

import (
	"fmt"
	"strings"
	"sync"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/subagent"
)

// SubagentProvider may be implemented by a TUI Backend (such as
// window.SubagentBridge.WrapBackend) so `.tasks` / `.task <id>` dot-commands
// inspect and control subagents without changing tui.Config.
type SubagentProvider interface {
	SubagentManager() *subagent.Manager
}

var tuiSubagentRegistry sync.Map // *TUI -> *subagent.Manager

// SetSubagentManager binds a *subagent.Manager to t for append-only TUI
// subagent inspection and cancellation dot-commands (`.tasks`, `.task <id>`).
// Pass nil to detach.
func (t *TUI) SetSubagentManager(mgr *subagent.Manager) {
	if t == nil {
		return
	}
	if mgr == nil {
		tuiSubagentRegistry.Delete(t)
		return
	}
	tuiSubagentRegistry.Store(t, mgr)
}

// SubagentManager returns the *subagent.Manager bound to t (explicitly via
// SetSubagentManager or exposed by t.cfg.Backend implementing SubagentProvider).
func (t *TUI) SubagentManager() *subagent.Manager {
	if t == nil {
		return nil
	}
	if v, ok := tuiSubagentRegistry.Load(t); ok {
		if mgr, ok := v.(*subagent.Manager); ok && mgr != nil {
			return mgr
		}
	}
	if prov, ok := t.cfg.Backend.(SubagentProvider); ok && prov != nil {
		return prov.SubagentManager()
	}
	return nil
}

// tryHandleSubagentCommand handles append-only TUI subagent dot-commands
// without mutating main-window JS variables, `_`/`_n`, or prior scrollback:
//   - `.tasks` / `.subagents`             list subagent task summaries
//   - `.task <id>` / `.subagent <id>`     inspect task status + transcript
//   - `.task open <id>`                   open & inspect task transcript
//   - `.task cancel <id> [reason]`        cancel one subagent task
//   - `.task result <id>`                 preview finished task result (read-only)
func (t *TUI) tryHandleSubagentCommand(trimmed string) (bool, error) {
	switch {
	case trimmed == ".tasks", trimmed == ".subagents":
		return true, t.RecallSubagents(0)
	case strings.HasPrefix(trimmed, ".task "), strings.HasPrefix(trimmed, ".task\t"):
		return true, t.handleSubagentTarget(strings.TrimSpace(trimmed[len(".task"):]), 0)
	case strings.HasPrefix(trimmed, ".subagent "), strings.HasPrefix(trimmed, ".subagent\t"):
		return true, t.handleSubagentTarget(strings.TrimSpace(trimmed[len(".subagent"):]), 0)
	case trimmed == ".task", trimmed == ".subagent":
		return true, t.RecallSubagents(0)
	case trimmed == ".approvals":
		return true, t.RecallPendingApprovals(0)
	case trimmed == ".approve":
		return true, t.handleCrossTaskApprovalDecision("", true, 0)
	case strings.HasPrefix(trimmed, ".approve "), strings.HasPrefix(trimmed, ".approve\t"):
		return true, t.handleCrossTaskApprovalDecision(strings.TrimSpace(trimmed[len(".approve"):]), true, 0)
	case trimmed == ".deny":
		return true, t.handleCrossTaskApprovalDecision("", false, 0)
	case strings.HasPrefix(trimmed, ".deny "), strings.HasPrefix(trimmed, ".deny\t"):
		return true, t.handleCrossTaskApprovalDecision(strings.TrimSpace(trimmed[len(".deny"):]), false, 0)
	default:
		return false, nil
	}
}

// RecallPendingApprovals appends a read-only overview of currently pending
// cross-task subagent approvals at the bottom of scrollback.
func (t *TUI) RecallPendingApprovals(floorDepth int) error {
	mgr := t.SubagentManager()
	theme := t.recallTheme()
	indent := console.FloorIndent(floorDepth)
	if mgr == nil {
		return t.writeAppendOnlyBlock(indent + wrapTheme(theme, theme.SystemNotice, "subagent capability is not enabled in this window"))
	}
	return t.writeAppendOnlyBlock(FormatPendingTaskApprovals(mgr.PendingApprovals(), floorDepth, theme))
}

func (t *TUI) handleCrossTaskApprovalDecision(arg string, allow bool, floorDepth int) error {
	mgr := t.SubagentManager()
	theme := t.recallTheme()
	indent := console.FloorIndent(floorDepth)
	if mgr == nil {
		return t.writeAppendOnlyBlock(indent + wrapTheme(theme, theme.SystemNotice, "subagent capability is not enabled in this window"))
	}
	fields := strings.Fields(arg)
	if len(fields) == 0 {
		usage := "usage: .approve <request_id>"
		if !allow {
			usage = "usage: .deny <request_id> [reason]"
		}
		return t.writeAppendOnlyBlock(indent + wrapTheme(theme, theme.SystemNotice, usage))
	}
	reqID := fields[0]
	reason := "approved once via TUI"
	decision := approval.AllowOnce
	if !allow {
		decision = approval.DenyOnce
		reason = "denied via TUI"
		if len(fields) > 1 {
			reason = strings.Join(fields[1:], " ")
		}
	}
	if err := mgr.ApprovalCoordinator().Resolve(reqID, approval.Reply{
		Decision: decision,
		Reason:   reason,
	}, nil); err != nil {
		return t.writeAppendOnlyBlock(indent + wrapTheme(theme, theme.SystemNotice, fmt.Sprintf("approval %s failed: %v", reqID, err)))
	}
	return t.writeAppendOnlyBlock(indent + wrapTheme(theme, theme.SystemNotice, fmt.Sprintf("approval %s -> %s (%s)", reqID, decision, reason)))
}

// FormatPendingTaskApprovals renders currently pending cross-task approvals
// with dispatcher, child task ID/title, target path, impact scope, and request ID.
func FormatPendingTaskApprovals(reqs []subagent.TaskApprovalRequest, floorDepth int, theme console.Theme) string {
	indent := console.FloorIndent(floorDepth)
	if len(reqs) == 0 {
		return indent + wrapTheme(theme, theme.SystemNotice, "pending subagent approvals (0): none")
	}
	var b strings.Builder
	b.WriteString(indent)
	b.WriteString(wrapTheme(theme, theme.SystemNotice, fmt.Sprintf("pending subagent approvals (%d):", len(reqs))))
	for _, req := range reqs {
		b.WriteByte('\n')
		disp := req.Dispatcher
		if disp == "" {
			disp = "user"
		}
		taskLabel := req.TaskID
		if req.TaskTitle != "" {
			taskLabel += " (" + req.TaskTitle + ")"
		}
		target := req.TargetPath
		if target == "" {
			target = req.Action.Target
		}
		scope := req.ImpactScope
		if scope == "" {
			scope = "scoped write"
		}
		fmt.Fprintf(&b, "%s  - %s | dispatcher=%s | task=%s | %s -> %s | scope=%s",
			indent, req.RequestID, disp, taskLabel, req.Action.Kind, target, scope)
	}
	b.WriteByte('\n')
	b.WriteString(indent)
	b.WriteString(wrapTheme(theme, theme.SystemNotice, "decide: .approve <request_id> · .deny <request_id> [reason]"))
	return b.String()
}

func (t *TUI) runningSubagentSummaries() []string {
	if t == nil {
		return nil
	}
	if mgr := t.SubagentManager(); mgr != nil {
		running := mgr.RunningTasks()
		if len(running) > 0 {
			out := make([]string, 0, len(running))
			for _, tk := range running {
				out = append(out, fmt.Sprintf("%s (%s · %s)", tk.ID, tk.Title, tk.Status))
			}
			return out
		}
	}
	if rs, ok := t.cfg.Backend.(interface{ RunningSubagentSummaries() []string }); ok {
		return rs.RunningSubagentSummaries()
	}
	return nil
}

func (t *TUI) handleSubagentTarget(arg string, floorDepth int) error {
	mgr := t.SubagentManager()
	theme := t.recallTheme()
	indent := console.FloorIndent(floorDepth)
	if mgr == nil {
		return t.writeAppendOnlyBlock(indent + wrapTheme(theme, theme.SystemNotice, "subagent capability is not enabled in this window"))
	}

	fields := strings.Fields(arg)
	if len(fields) == 0 {
		return t.RecallSubagents(floorDepth)
	}
	switch strings.ToLower(fields[0]) {
	case "list":
		return t.RecallSubagents(floorDepth)
	case "open":
		if len(fields) < 2 {
			return t.writeAppendOnlyBlock(indent + wrapTheme(theme, theme.SystemNotice, "usage: .task open <id>"))
		}
		id := fields[1]
		if _, _, err := mgr.Open(id); err != nil {
			return t.writeAppendOnlyBlock(indent + wrapTheme(theme, theme.SystemNotice, err.Error()))
		}
		return t.RecallSubagentTranscript(id, floorDepth)
	case "cancel":
		if len(fields) < 2 {
			return t.writeAppendOnlyBlock(indent + wrapTheme(theme, theme.SystemNotice, "usage: .task cancel <id> [reason]"))
		}
		id := fields[1]
		reason := ""
		if len(fields) > 2 {
			reason = strings.Join(fields[2:], " ")
		}
		prev, cur, canceled, err := mgr.Cancel(id, reason)
		if err != nil {
			return t.writeAppendOnlyBlock(indent + wrapTheme(theme, theme.SystemNotice, err.Error()))
		}
		var msg string
		if canceled {
			msg = fmt.Sprintf("subagent %s canceled (%s -> %s)", id, prev, cur)
		} else {
			msg = fmt.Sprintf("subagent %s already %s (not running)", id, cur)
		}
		return t.writeAppendOnlyBlock(indent + wrapTheme(theme, theme.SystemNotice, msg))
	case "result":
		if len(fields) < 2 {
			return t.writeAppendOnlyBlock(indent + wrapTheme(theme, theme.SystemNotice, "usage: .task result <id>"))
		}
		return t.RecallSubagentResult(fields[1], floorDepth)
	default:
		return t.RecallSubagentTranscript(fields[0], floorDepth)
	}
}

// RecallSubagents appends a lightweight subagent task summary list at the
// bottom of scrollback (never rewrites prior output or touches main VM `_`).
func (t *TUI) RecallSubagents(floorDepth int) error {
	mgr := t.SubagentManager()
	theme := t.recallTheme()
	indent := console.FloorIndent(floorDepth)
	if mgr == nil {
		return t.writeAppendOnlyBlock(indent + wrapTheme(theme, theme.SystemNotice, "subagent capability is not enabled in this window"))
	}
	return t.writeAppendOnlyBlock(FormatSubagentList(mgr.List(), floorDepth, theme))
}

// RecallSubagentTranscript appends a bounded, read-only transcript snapshot of
// one subagent's independent sub-window at the bottom of scrollback.
func (t *TUI) RecallSubagentTranscript(id string, floorDepth int) error {
	mgr := t.SubagentManager()
	theme := t.recallTheme()
	indent := console.FloorIndent(floorDepth)
	if mgr == nil {
		return t.writeAppendOnlyBlock(indent + wrapTheme(theme, theme.SystemNotice, "subagent capability is not enabled in this window"))
	}
	entries, total, snap, err := mgr.Transcript(id, 0, 64)
	if err != nil {
		return t.writeAppendOnlyBlock(indent + wrapTheme(theme, theme.SystemNotice, err.Error()))
	}
	return t.writeAppendOnlyBlock(FormatSubagentTranscript(snap, entries, total, floorDepth, theme))
}

// RecallSubagentResult appends a read-only preview of a finished subagent's
// bounded result without modifying main-window variables or `_`/`_n`.
func (t *TUI) RecallSubagentResult(id string, floorDepth int) error {
	mgr := t.SubagentManager()
	theme := t.recallTheme()
	indent := console.FloorIndent(floorDepth)
	if mgr == nil {
		return t.writeAppendOnlyBlock(indent + wrapTheme(theme, theme.SystemNotice, "subagent capability is not enabled in this window"))
	}
	res, err := mgr.Result(id)
	if err != nil {
		return t.writeAppendOnlyBlock(indent + wrapTheme(theme, theme.SystemNotice, err.Error()))
	}
	return t.writeAppendOnlyBlock(FormatSubagentResult(res, floorDepth, theme))
}

// FormatSubagentList formats a lightweight, color-optional overview of subagent
// tasks (without dumping subagent execution logs into the main window).
func FormatSubagentList(tasks []subagent.TaskSnapshot, floorDepth int, theme console.Theme) string {
	indent := console.FloorIndent(floorDepth)
	if len(tasks) == 0 {
		return indent + wrapTheme(theme, theme.SystemNotice, "subagent tasks (0): none")
	}
	var b strings.Builder
	b.WriteString(indent)
	b.WriteString(wrapTheme(theme, theme.SystemNotice, fmt.Sprintf("subagent tasks (%d):", len(tasks))))
	for i, tk := range tasks {
		b.WriteByte('\n')
		branch := "├─"
		if i == len(tasks)-1 {
			branch = "└─"
		}
		ro := "readonly"
		if !tk.ReadOnly {
			ro = string(tk.Mode)
		}
		arch := ""
		if tk.Archived {
			arch = " · archived(ro)"
		}
		line := fmt.Sprintf("%s  %s %s [%s · %s%s] %s (%dms · %d log(s))",
			indent, branch, tk.ID, tk.Status, ro, arch, tk.Title, tk.DurationMs, tk.TranscriptCount)
		b.WriteString(line)
	}
	b.WriteByte('\n')
	b.WriteString(indent)
	b.WriteString(wrapTheme(theme, theme.SystemNotice, "inspect: .task <id> · result: .task result <id> · cancel: .task cancel <id>"))
	return b.String()
}

// FormatSubagentTranscript formats one subagent's independent sub-window
// transcript for append-only TUI recall.
func FormatSubagentTranscript(snap subagent.TaskSnapshot, entries []subagent.TranscriptEntry, total int, floorDepth int, theme console.Theme) string {
	indent := console.FloorIndent(floorDepth)
	var b strings.Builder
	arch := ""
	if snap.Archived {
		arch = " · archived read-only"
	}
	header := fmt.Sprintf("subagent %s (%s · %s%s) — %s", snap.ID, snap.Status, snap.Mode, arch, snap.Title)
	b.WriteString(indent)
	b.WriteString(wrapTheme(theme, theme.SystemNotice, header))
	if snap.ChildSessionID != "" {
		b.WriteByte('\n')
		fmt.Fprintf(&b, "%s  session=%s steps=%d tool_calls=%d duration=%dms",
			indent, snap.ChildSessionID, snap.Steps, snap.ToolCalls, snap.DurationMs)
	}
	if snap.Error != nil {
		b.WriteByte('\n')
		fmt.Fprintf(&b, "%s  error[%s]: %s", indent, snap.Error.Code, snap.Error.Message)
	}
	if len(entries) == 0 {
		b.WriteByte('\n')
		b.WriteString(indent + "  (empty transcript)")
		return b.String()
	}
	for _, e := range entries {
		b.WriteByte('\n')
		fmt.Fprintf(&b, "%s  #%d [%s] %s", indent, e.Seq, e.Kind, e.Text)
	}
	if total > len(entries) {
		b.WriteByte('\n')
		b.WriteString(indent + wrapTheme(theme, theme.SystemNotice, fmt.Sprintf("... showing %d of %d entries", len(entries), total)))
	}
	return b.String()
}

// FormatSubagentResult formats a read-only preview of a terminal TaskResult.
func FormatSubagentResult(res subagent.TaskResult, floorDepth int, theme console.Theme) string {
	indent := console.FloorIndent(floorDepth)
	var b strings.Builder
	b.WriteString(indent)
	b.WriteString(wrapTheme(theme, theme.SystemNotice, fmt.Sprintf("subagent %s result (%s · %dms):", res.ID, res.Status, res.DurationMs)))
	if res.Error != nil {
		b.WriteByte('\n')
		fmt.Fprintf(&b, "%s  error[%s]: %s", indent, res.Error.Code, res.Error.Message)
		return b.String()
	}
	b.WriteByte('\n')
	if !res.HasResult {
		b.WriteString(indent + "  (no return value)")
		return b.String()
	}
	fmt.Fprintf(&b, "%s  %v", indent, res.Value)
	return b.String()
}

// FormatSubagentEventNotice renders a compact, non-intrusive status line for a
// subagent lifecycle update (used by TUI hosts when reporting background status
// without disturbing active user input or main-window `_`/`_n`).
func FormatSubagentEventNotice(ev subagent.TaskEvent, theme console.Theme) string {
	s := ev.Snapshot
	return wrapTheme(theme, theme.SystemNotice, fmt.Sprintf("subagent %s [%s] %s (use .task %s to inspect)", s.ID, s.Status, s.Title, s.ID))
}
