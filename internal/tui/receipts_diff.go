package tui

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/receipts"
)

// FormatReceiptBadge renders a compact per-turn action receipt badge
// (e.g. `receipts: 2 edits · 1 cmd · 0 denied`). Emits zero ANSI codes when
// theme.Enabled is false.
func FormatReceiptBadge(sum *receipts.TurnSummary, floorDepth int, theme console.Theme) string {
	if sum == nil || sum.Total <= 0 {
		return ""
	}
	var edits, cmds, mcpCalls, reads int
	for _, item := range sum.Items {
		switch item.Kind {
		case receipts.KindFSWrite, receipts.KindFSEdit, receipts.KindFSRemove, receipts.KindSessionSave:
			edits++
		case receipts.KindExecRun, receipts.KindExecStart, receipts.KindExecStop, receipts.KindExecRestart:
			cmds++
		case receipts.KindMCPCall:
			mcpCalls++
		case receipts.KindFSRead, receipts.KindFSList, receipts.KindFSGrep, receipts.KindFSGlob, receipts.KindFSStat:
			reads++
		}
	}

	var parts []string
	if edits > 0 {
		parts = append(parts, pluralCount(edits, "edit", "edits"))
	}
	if cmds > 0 {
		parts = append(parts, pluralCount(cmds, "cmd", "cmds"))
	}
	if mcpCalls > 0 {
		parts = append(parts, fmt.Sprintf("%d mcp", mcpCalls))
	}
	if len(parts) == 0 && reads > 0 {
		parts = append(parts, pluralCount(reads, "read", "reads"))
	}
	if len(parts) == 0 {
		parts = append(parts, pluralCount(sum.Total, "action", "actions"))
	}

	if edits > 0 || cmds > 0 || mcpCalls > 0 || sum.Denied > 0 {
		parts = append(parts, fmt.Sprintf("%d denied", sum.Denied))
	}
	if sum.Failed > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", sum.Failed))
	}
	if sum.Unknown > 0 {
		parts = append(parts, fmt.Sprintf("%d unknown", sum.Unknown))
	}
	if sum.Truncated && sum.Dropped > 0 {
		parts = append(parts, fmt.Sprintf("+%d omitted", sum.Dropped))
	}

	badge := "receipts: " + strings.Join(parts, " · ")
	seq := theme.Summary
	if sum.HasUnknownWrite || sum.Failed > 0 || sum.Denied > 0 {
		seq = theme.SystemNotice
	}
	return console.FloorIndent(floorDepth) + wrapTheme(theme, seq, badge)
}

// FormatUnknownWriteWarning returns a prominent caution banner when a turn
// ended with in-flight unknown-outcome mutating host operations.
func FormatUnknownWriteWarning(sum *receipts.TurnSummary, floorDepth int, theme console.Theme) string {
	if sum == nil || !sum.HasUnknownWrite {
		return ""
	}
	msg := "warning: unknown-outcome host write(s) may have occurred before interruption/timeout; inspect disk state before retrying mutating steps"
	if len(sum.UnknownPaths) > 0 {
		shown := sum.UnknownPaths
		suffix := ""
		if len(shown) > 5 {
			suffix = fmt.Sprintf(" (+%d more)", len(shown)-5)
			shown = shown[:5]
		}
		msg = fmt.Sprintf("warning: unknown-outcome host write(s) on [%s%s]; inspect disk state before retrying mutating steps", strings.Join(shown, ", "), suffix)
	}
	return console.FloorIndent(floorDepth) + wrapTheme(theme, theme.ErrorTitle, msg)
}

// FormatFileDiffStats renders compact per-file change lines
// (e.g. `M pkg/app.go (+4/-2)`) and an optional interactive `.diff` / `.undo` hint.
func FormatFileDiffStats(diffs []filediff.FileDiff, floorDepth int, theme console.Theme, includeHint bool) string {
	if len(diffs) == 0 {
		return ""
	}
	indent := console.FloorIndent(floorDepth)
	lines := make([]string, 0, len(diffs)+1)
	for _, d := range diffs {
		tag, tagSeq := diffChangeTag(d.ChangeType, theme)
		var stats string
		if d.Binary {
			stats = "(binary)"
		} else {
			addPart := wrapTheme(theme, theme.String, fmt.Sprintf("+%d", d.Additions))
			delPart := wrapTheme(theme, theme.Stderr, fmt.Sprintf("-%d", d.Deletions))
			stats = "(" + addPart + "/" + delPart + ")"
		}
		var extras []string
		if d.PreTaskGit != "" && d.PreTaskGit != filediff.GitStateClean && d.PreTaskGit != filediff.GitStateNonGit && d.PreTaskGit != filediff.GitStateUnknown {
			extras = append(extras, fmt.Sprintf("pre-task:%s", d.PreTaskGit))
		}
		if d.ExternalDrift {
			extras = append(extras, "external-drift")
		}
		if d.Truncated {
			extras = append(extras, "truncated")
		}
		line := indent + wrapTheme(theme, tagSeq, tag) + " " + d.Path + " " + stats
		if len(extras) > 0 {
			line += " " + wrapTheme(theme, theme.Dim, "["+strings.Join(extras, ", ")+"]")
		}
		lines = append(lines, line)
	}
	if includeHint {
		lines = append(lines, indent+wrapTheme(theme, theme.FoldNotice, "  hint: run .diff [path] (or fs.diff()) to inspect unified diffs, or .undo [path] (or session.undo()) to revert"))
	}
	return strings.Join(lines, "\n")
}

// FormatUnifiedDiffView formats bounded redacted unified diffs for `.diff [path]`.
// Emits zero ANSI escape sequences when theme.Enabled is false.
func FormatUnifiedDiffView(diffs []filediff.FileDiff, filterPath string, floorDepth int, theme console.Theme) string {
	indent := console.FloorIndent(floorDepth)
	target := strings.TrimSpace(filterPath)
	selected := selectDiffsByPath(diffs, target)
	if len(selected) == 0 {
		if target != "" {
			return indent + wrapTheme(theme, theme.SystemNotice, fmt.Sprintf("no current-task diff recorded for %q", target))
		}
		return indent + wrapTheme(theme, theme.SystemNotice, "no current-task file changes recorded")
	}

	var sections []string
	for _, d := range selected {
		var block []string
		tag, tagSeq := diffChangeTag(d.ChangeType, theme)
		header := indent + wrapTheme(theme, tagSeq, tag) + " " + d.Path
		if d.Binary {
			header += " (binary)"
		} else {
			header += fmt.Sprintf(" (%s/%s)",
				wrapTheme(theme, theme.String, fmt.Sprintf("+%d", d.Additions)),
				wrapTheme(theme, theme.Stderr, fmt.Sprintf("-%d", d.Deletions)),
			)
		}
		if d.PreTaskGit != "" && d.PreTaskGit != filediff.GitStateClean && d.PreTaskGit != filediff.GitStateNonGit && d.PreTaskGit != filediff.GitStateUnknown {
			header += " " + wrapTheme(theme, theme.Dim, fmt.Sprintf("[pre-task:%s]", d.PreTaskGit))
		}
		if d.ExternalDrift {
			header += " " + wrapTheme(theme, theme.SystemNotice, "[external drift: undo blocked]")
		} else if !d.CanUndo && d.UndoBlockedWhy != "" {
			header += " " + wrapTheme(theme, theme.Dim, "["+d.UndoBlockedWhy+"]")
		}
		block = append(block, header)

		unified := strings.TrimRight(strings.ReplaceAll(d.Unified, "\r\n", "\n"), "\n")
		if unified != "" {
			for _, uline := range strings.Split(unified, "\n") {
				block = append(block, indent+colorizeUnifiedDiffLine(uline, theme))
			}
		} else if d.Binary {
			block = append(block, indent+wrapTheme(theme, theme.Dim, "  (binary file diff omitted)"))
		}
		if d.Truncated {
			block = append(block, indent+wrapTheme(theme, theme.FoldNotice, "  …diff truncated to bounded preview"))
		}
		sections = append(sections, strings.Join(block, "\n"))
	}
	return strings.Join(sections, "\n\n")
}

// FormatReconcileReport renders a concise, multi-line disk/session reconciliation
// banner for archived sessions reopened in the TUI (#416/#10).
func FormatReconcileReport(rep *host.ReconcileReport) string {
	if rep == nil || rep.IsEmpty() {
		return ""
	}
	var lines []string
	lines = append(lines, "resumed archived session — disk reconciliation:")
	if len(rep.ExternallyModified) > 0 {
		lines = append(lines, "  externally modified: "+formatPathPreview(rep.ExternallyModified, 8))
	}
	if len(rep.Missing) > 0 {
		lines = append(lines, "  missing on disk: "+formatPathPreview(rep.Missing, 8))
	}
	if len(rep.OutOfBounds) > 0 {
		lines = append(lines, "  skipped out-of-bounds/symlink: "+formatPathPreview(rep.OutOfBounds, 8))
	}
	if len(rep.Unchanged) > 0 && len(rep.ExternallyModified) == 0 && len(rep.Missing) == 0 && len(rep.OutOfBounds) == 0 {
		lines = append(lines, fmt.Sprintf("  %d previously touched file(s) unchanged on disk", len(rep.Unchanged)))
	}
	if rep.StoppedBGProcs > 0 {
		lines = append(lines, fmt.Sprintf("  %d background process(es) terminated at archive time (not restarted)", rep.StoppedBGProcs))
	}
	if len(rep.UnrecoveredBindings) > 0 {
		lines = append(lines, "  unrecovered bindings: "+formatPathPreview(rep.UnrecoveredBindings, 8))
	}
	if rep.HadUnknownReceipts {
		lines = append(lines, "  warning: prior session ended with unknown-outcome writes; verify disk before retrying mutations")
	}
	if rep.HasIssues() {
		lines = append(lines, "  no previous writes or commands were automatically replayed")
	}
	return strings.Join(lines, "\n")
}

func selectDiffsByPath(diffs []filediff.FileDiff, filter string) []filediff.FileDiff {
	if filter == "" {
		return diffs
	}
	normFilter := filepath.ToSlash(filepath.Clean(filter))
	var exact []filediff.FileDiff
	var baseMatches []filediff.FileDiff
	for _, d := range diffs {
		normPath := filepath.ToSlash(filepath.Clean(d.Path))
		if d.Path == filter || normPath == normFilter || strings.HasSuffix(normPath, "/"+normFilter) {
			exact = append(exact, d)
			continue
		}
		if filepath.Base(normPath) == normFilter {
			baseMatches = append(baseMatches, d)
		}
	}
	if len(exact) > 0 {
		return exact
	}
	return baseMatches
}

func colorizeUnifiedDiffLine(line string, theme console.Theme) string {
	switch {
	case strings.HasPrefix(line, "+++ "), strings.HasPrefix(line, "--- "):
		return wrapTheme(theme, theme.Dim, line)
	case strings.HasPrefix(line, "@@"):
		return wrapTheme(theme, theme.PromptUser, line)
	case strings.HasPrefix(line, "+"):
		return wrapTheme(theme, theme.String, line)
	case strings.HasPrefix(line, "-"):
		return wrapTheme(theme, theme.Stderr, line)
	default:
		return line
	}
}

func diffChangeTag(changeType string, theme console.Theme) (string, string) {
	switch changeType {
	case "created":
		return "A", theme.String
	case "deleted":
		return "D", theme.Stderr
	default:
		return "M", theme.PromptAgent
	}
}

func pluralCount(n int, singular, plural string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", singular)
	}
	return fmt.Sprintf("%d %s", n, plural)
}

func formatPathPreview(items []string, limit int) string {
	if len(items) <= limit {
		return strings.Join(items, ", ")
	}
	return fmt.Sprintf("%s (+%d more)", strings.Join(items[:limit], ", "), len(items)-limit)
}

// FormatResultRetrievalHint renders a clear `_n` / `session.show(n)` retrieval
// hint when a long/truncated/preview result is retrievable without re-running code.
// Emits zero ANSI escape sequences when theme.Enabled is false.
func FormatResultRetrievalHint(turnIndex, showIndex, floorDepth int, theme console.Theme) string {
	var msg string
	switch {
	case turnIndex > 0 && showIndex > 0 && showIndex != turnIndex:
		msg = fmt.Sprintf("…完整结果可用 _%d 取回（session.show(%d)）", turnIndex, showIndex)
	case turnIndex > 0:
		msg = fmt.Sprintf("…完整结果可用 _%d 取回（session.show(%d)）", turnIndex, turnIndex)
	case showIndex > 0:
		msg = fmt.Sprintf("…历史记录可用 session.show(%d) 回看", showIndex)
	default:
		return ""
	}
	return console.FloorIndent(floorDepth) + wrapTheme(theme, theme.FoldNotice, msg)
}

// FormatTraceSummary renders an append-only overview of projected execution
// trace groups and steps using the shared console.ProjectView display budgets.
// Emits zero ANSI escape sequences when theme.Enabled is false.
func FormatTraceSummary(tr console.ProjectedTranscript, floorDepth int, theme console.Theme) string {
	indent := console.FloorIndent(floorDepth)
	doc := console.ProjectView(tr, console.ProjectionViewOptions{})

	var execEntries []console.ProjectedEntry
	byID := make(map[string]console.ProjectedEntry, len(tr.Entries))
	for _, e := range tr.Entries {
		byID[e.ID] = e
		if e.Kind == console.EntryExecution && e.Execution != nil {
			execEntries = append(execEntries, e)
		}
	}
	if len(execEntries) == 0 {
		return indent + wrapTheme(theme, theme.SystemNotice, "no execution trace recorded")
	}

	stepNumByID := make(map[string]int, len(execEntries))
	for i, e := range execEntries {
		stepNumByID[e.ID] = i + 1
	}

	var lines []string
	lines = append(lines, indent+wrapTheme(theme, theme.Summary, fmt.Sprintf("execution trace (%d step(s)):", len(execEntries))))
	for _, item := range doc.Items {
		switch item.Kind {
		case console.ViewItemTraceSummary:
			g, ok := doc.Groups[item.GroupID]
			if !ok {
				continue
			}
			var meta []string
			if g.Actor != "" {
				meta = append(meta, g.Actor)
			}
			if d := formatCompactDuration(g.TotalDuration); d != "" {
				meta = append(meta, d)
			}
			if len(g.ResultLabels) > 0 {
				meta = append(meta, strings.Join(g.ResultLabels, ", "))
			}
			if g.SideEffects.Edits > 0 || len(g.SideEffects.DiffPaths) > 0 {
				n := max(g.SideEffects.Edits, len(g.SideEffects.DiffPaths))
				meta = append(meta, fmt.Sprintf("✓ 修改了 %d 个文件", n))
			}
			if g.SideEffects.Commands > 0 {
				meta = append(meta, fmt.Sprintf("%d 命令", g.SideEffects.Commands))
			}
			if g.SideEffects.Denied > 0 {
				meta = append(meta, fmt.Sprintf("%d 拒绝", g.SideEffects.Denied))
			}
			if g.SideEffects.HasUnknownWrite {
				meta = append(meta, "含未知写入")
			}
			if len(g.CanceledStepIDs) > 0 {
				meta = append(meta, fmt.Sprintf("⊘ %d 步已取消", len(g.CanceledStepIDs)))
			}
			if len(g.FailedStepIDs) > 0 {
				meta = append(meta, fmt.Sprintf("✗ %d 处失败", len(g.FailedStepIDs)))
			}
			hdr := fmt.Sprintf("▸ 执行了 %d 步 JavaScript", len(g.StepIDs))
			if len(meta) > 0 {
				hdr += " · " + strings.Join(meta, " · ")
			}
			seq := theme.Summary
			if len(g.FailedStepIDs) > 0 {
				seq = theme.ErrorTitle
			} else if len(g.CanceledStepIDs) > 0 {
				seq = theme.SystemNotice
			}
			lines = append(lines, indent+"  "+wrapTheme(theme, seq, hdr))
			for _, sid := range g.StepIDs {
				if e, ok := byID[sid]; ok {
					lines = append(lines, formatTraceIndexLine(e, stepNumByID[sid], floorDepth+1, theme))
				}
			}
		case console.ViewItemEntry:
			if item.Entry != nil && item.Entry.Kind == console.EntryExecution && item.Entry.Execution != nil {
				lines = append(lines, formatTraceIndexLine(*item.Entry, stepNumByID[item.Entry.ID], floorDepth, theme))
			}
		}
	}
	lines = append(lines, indent+wrapTheme(theme, theme.FoldNotice, "  hint: run .trace <step|_n|call_id> to append step details, .failures for errors, .receipts/.diff for side effects"))
	return strings.Join(lines, "\n")
}

func formatTraceIndexLine(e console.ProjectedEntry, stepNum, floorDepth int, theme console.Theme) string {
	indent := console.FloorIndent(floorDepth) + "  "
	ex := e.Execution
	glyph := "✓"
	seq := theme.Dim
	switch ex.Status {
	case console.ExecStatusFailed:
		glyph = "✗"
		seq = theme.ErrorTitle
	case console.ExecStatusCanceled:
		glyph = "⊘"
		seq = theme.SystemNotice
	case console.ExecStatusRunning:
		glyph = "…"
		seq = theme.PromptAgent
	}
	actor := e.Attribution.Actor
	if actor == "" {
		actor = "unknown"
	}
	preview := singleLinePreview(ex.Code, 64)
	var tags []string
	if ex.VMResultIndex > 0 {
		tags = append(tags, fmt.Sprintf("_%d", ex.VMResultIndex))
	}
	if d := formatCompactDuration(ex.Duration); d != "" {
		tags = append(tags, d)
	}
	if ex.SideEffects.Edits > 0 {
		tags = append(tags, fmt.Sprintf("%d edit(s)", ex.SideEffects.Edits))
	}
	if ex.Error != nil && ex.Error.Message != "" {
		tags = append(tags, "error: "+singleLinePreview(ex.Error.Message, 48))
	}
	line := fmt.Sprintf("#%d %s %s › %s", stepNum, glyph, actor, preview)
	if len(tags) > 0 {
		line += " [" + strings.Join(tags, " · ") + "]"
	}
	return indent + wrapTheme(theme, seq, line)
}

// FormatTraceStepDetail renders full read-only details for a single projected
// execution step (code, logs, result, `_n` hint, error, receipts, and diffs)
// suitable for append-only recall at the bottom of scrollback.
func FormatTraceStepDetail(entry console.ProjectedEntry, stepNum int, renderer *console.Renderer, floorDepth int) string {
	if renderer == nil {
		renderer = console.NewRenderer(nil, console.RenderConfig{Color: false})
	}
	theme := renderer.Theme()
	indent := console.FloorIndent(floorDepth)
	ex := entry.Execution
	if ex == nil {
		return ""
	}

	var sections []string
	actor := entry.Attribution.Actor
	if actor == "" {
		actor = "unknown"
	}
	var hdrMeta []string
	hdrMeta = append(hdrMeta, string(ex.Status))
	if d := formatCompactDuration(ex.Duration); d != "" {
		hdrMeta = append(hdrMeta, d)
	}
	if ex.VMResultIndex > 0 {
		hdrMeta = append(hdrMeta, fmt.Sprintf("_%d", ex.VMResultIndex))
	} else if ex.ShowIndex > 0 {
		hdrMeta = append(hdrMeta, fmt.Sprintf("show=%d", ex.ShowIndex))
	}
	if entry.Attribution.CallID != "" {
		hdrMeta = append(hdrMeta, "call="+entry.Attribution.CallID)
	}
	sections = append(sections, indent+wrapTheme(theme, theme.Summary, fmt.Sprintf("trace step #%d (%s · %s):", stepNum, actor, strings.Join(hdrMeta, " · "))))

	if strings.TrimSpace(ex.Code) != "" {
		isHuman := entry.Attribution.ActorKind == console.ActorHuman
		codeOut, _ := renderer.RenderHistoryCodeBlock(floorDepth, ex.Code, ex.VMResultIndex, isHuman, false)
		sections = append(sections, codeOut)
	}
	if len(ex.Logs) > 0 || ex.LogsTruncated {
		if logsOut := renderer.RenderLogs(floorDepth, ex.Logs, ex.LogsTruncated, ex.LogsDropped, false); logsOut != "" {
			sections = append(sections, logsOut)
		}
	}
	if ex.HasResult {
		resOut, folded := renderer.RenderResult(ex.Result, console.ResultRenderOptions{
			FloorDepth:  floorDepth,
			TurnIndex:   ex.VMResultIndex,
			ShowIndex:   ex.ShowIndex,
			IsUndefined: ex.IsUndefined,
			IsNull:      ex.IsNull,
			Preview:     ex.Preview,
			Truncated:   ex.Truncated,
		})
		if resOut != "" {
			sections = append(sections, resOut)
		}
		if folded == 0 && (ex.Truncated || ex.Preview) && !ex.IsUndefined && !ex.IsNull {
			if hint := FormatResultRetrievalHint(ex.VMResultIndex, ex.ShowIndex, floorDepth, theme); hint != "" {
				sections = append(sections, hint)
			}
		}
	}
	if ex.Error != nil {
		src := ex.SourceCode
		if src == "" {
			src = ex.Code
		}
		sections = append(sections, renderer.RenderError(console.ErrorInfo{
			Status:   ex.Error.Status,
			Message:  ex.Error.Message,
			Filename: ex.Error.Filename,
			Line:     ex.Error.Line,
			Column:   ex.Error.Column,
			Stack:    ex.Error.Stack,
			Source:   src,
		}, floorDepth))
	}
	if ex.Receipts != nil && ex.Receipts.Total > 0 {
		if badge := FormatReceiptBadge(ex.Receipts, floorDepth, theme); badge != "" {
			sections = append(sections, badge)
		}
		if warn := FormatUnknownWriteWarning(ex.Receipts, floorDepth, theme); warn != "" {
			sections = append(sections, warn)
		}
	}
	if len(ex.FileDiffs) > 0 {
		if stats := FormatFileDiffStats(ex.FileDiffs, floorDepth, theme, true); stats != "" {
			sections = append(sections, stats)
		}
	}
	return strings.Join(sections, "\n")
}

// FormatReceiptsOverview renders a cumulative append-only summary of recorded
// action receipts and file changes for `.receipts` recall.
func FormatReceiptsOverview(sums []receipts.TurnSummary, diffs []filediff.FileDiff, floorDepth int, theme console.Theme) string {
	indent := console.FloorIndent(floorDepth)
	if len(sums) == 0 && len(diffs) == 0 {
		return indent + wrapTheme(theme, theme.SystemNotice, "no action receipts or file changes recorded")
	}
	var sections []string
	if len(sums) > 0 {
		var combined receipts.TurnSummary
		for _, sum := range sums {
			combined.Total += sum.Total
			combined.Completed += sum.Completed
			combined.Denied += sum.Denied
			combined.Failed += sum.Failed
			combined.Unknown += sum.Unknown
			combined.Dropped += sum.Dropped
			combined.Truncated = combined.Truncated || sum.Truncated
			combined.HasUnknownWrite = combined.HasUnknownWrite || sum.HasUnknownWrite
			combined.UnknownPaths = append(combined.UnknownPaths, sum.UnknownPaths...)
			combined.MutatedPaths = append(combined.MutatedPaths, sum.MutatedPaths...)
			combined.Items = append(combined.Items, sum.Items...)
		}
		if badge := FormatReceiptBadge(&combined, floorDepth, theme); badge != "" {
			sections = append(sections, badge)
		}
		if warn := FormatUnknownWriteWarning(&combined, floorDepth, theme); warn != "" {
			sections = append(sections, warn)
		}
	}
	if len(diffs) > 0 {
		if stats := FormatFileDiffStats(diffs, floorDepth, theme, true); stats != "" {
			sections = append(sections, stats)
		}
	}
	return strings.Join(sections, "\n")
}

func formatCompactDuration(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	if d < time.Millisecond {
		return "<1ms"
	}
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	return fmt.Sprintf("%.2fs", d.Seconds())
}

func singleLinePreview(text string, maxBytes int) string {
	norm := strings.ReplaceAll(text, "\r\n", "\n")
	for _, line := range strings.Split(norm, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return truncateDisplayBytes(trimmed, maxBytes)
		}
	}
	return ""
}
