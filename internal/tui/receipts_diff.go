package tui

import (
	"fmt"
	"path/filepath"
	"strings"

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
