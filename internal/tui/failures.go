package tui

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/klarkxy/doro/internal/console"
)

const (
	maxExtractedFailureLines = 12
	maxFailureLineBytes      = 240
)

// FailureLine identifies one failure-relevant line inside command output.
type FailureLine struct {
	Stream string // "stdout" or "stderr"
	LineNo int    // 1-based line number within Stream
	Text   string
}

// CommandFailureSummary summarizes failing test/build lines and exit status
// extracted from a command result ({stdout, stderr, exitCode}) so developers
// can immediately locate failures even when long output is folded.
type CommandFailureSummary struct {
	ExitCode     int
	TimedOut     bool
	Lines        []FailureLine
	TotalMatched int
	Truncated    bool
}

var (
	reGoTestFileLoc  = regexp.MustCompile(`(?i)[A-Za-z0-9_.\-/\\]+_test\.go:\d+:`)
	reCodeFileLocErr = regexp.MustCompile(`[A-Za-z0-9_.\-/\\]+\.(?:go|ts|tsx|js|jsx|py|rs):\d+(?::\d+)?:`)
	reRustTestFail   = regexp.MustCompile(`^test\s+\S+\s+\.\.\.\s+FAILED\b`)
	reRustErrCode    = regexp.MustCompile(`^error(?:\[E\d+\])?:`)
	rePytestFailLine = regexp.MustCompile(`^FAILED\s+\S+`)
	reJestFailLine   = regexp.MustCompile(`^(?:FAIL\s+\S+|✕\s+|×\s+|●\s+)`)
)

// ExtractCommandFailures inspects a tool result value for a shell/exec result
// shape (`{stdout, stderr, exitCode}`) and returns a bounded failure locator
// when exitCode != 0 and either output was folded or recognizable test/build
// failure lines were found.
func ExtractCommandFailures(val any, foldedLines int) *CommandFailureSummary {
	sr, ok := console.ExtractShellResult(val)
	if !ok || sr.ExitCode == 0 {
		return nil
	}

	timedOut := false
	if m, ok := val.(map[string]any); ok {
		if b, ok := m["timedOut"].(bool); ok {
			timedOut = b
		}
	}

	var matched []FailureLine
	total := 0
	collect := func(stream, raw string) {
		if raw == "" {
			return
		}
		norm := strings.ReplaceAll(raw, "\r\n", "\n")
		norm = strings.TrimSuffix(norm, "\n")
		lines := strings.Split(norm, "\n")
		contextBudget := 0
		for i, rawLine := range lines {
			clean := strings.TrimRight(console.StripANSI(rawLine), "\r")
			trimmed := strings.TrimSpace(clean)
			if trimmed == "" {
				continue
			}
			isFailure, followLines := classifyFailureLine(trimmed)
			if isFailure {
				total++
				if len(matched) < maxExtractedFailureLines {
					matched = append(matched, FailureLine{
						Stream: stream,
						LineNo: i + 1,
						Text:   truncateDisplayBytes(trimmed, maxFailureLineBytes),
					})
				}
				if followLines > contextBudget {
					contextBudget = followLines
				}
				continue
			}
			if contextBudget > 0 {
				contextBudget--
				total++
				if len(matched) < maxExtractedFailureLines {
					matched = append(matched, FailureLine{
						Stream: stream,
						LineNo: i + 1,
						Text:   truncateDisplayBytes(trimmed, maxFailureLineBytes),
					})
				}
			}
		}
	}

	collect("stdout", sr.Stdout)
	collect("stderr", sr.Stderr)

	// Avoid duplicating trivial 1-2 line non-test failures that are already
	// completely visible on screen without folding.
	if len(matched) == 0 && foldedLines <= 0 && !timedOut {
		return nil
	}

	return &CommandFailureSummary{
		ExitCode:     sr.ExitCode,
		TimedOut:     timedOut,
		Lines:        matched,
		TotalMatched: total,
		Truncated:    total > len(matched),
	}
}

func classifyFailureLine(trimmed string) (matched bool, follow int) {
	switch {
	case strings.HasPrefix(trimmed, "--- FAIL:"):
		return true, 2
	case strings.HasPrefix(trimmed, "FAIL\t"), strings.HasPrefix(trimmed, "FAIL "):
		return true, 0
	case strings.HasPrefix(trimmed, "FAIL:"):
		return true, 1
	case strings.HasPrefix(trimmed, "panic:"):
		return true, 2
	case strings.HasPrefix(trimmed, "fatal error:"):
		return true, 1
	case reGoTestFileLoc.MatchString(trimmed):
		return true, 0
	case rePytestFailLine.MatchString(trimmed):
		return true, 0
	case strings.HasPrefix(trimmed, "E       "):
		return true, 0
	case strings.HasPrefix(trimmed, "AssertionError"), strings.Contains(trimmed, "AssertionError:"):
		return true, 1
	case strings.HasPrefix(trimmed, "Traceback (most recent call last):"):
		return true, 1
	case reJestFailLine.MatchString(trimmed):
		return true, 1
	case reRustTestFail.MatchString(trimmed):
		return true, 1
	case strings.Contains(trimmed, "panicked at "):
		return true, 1
	case reRustErrCode.MatchString(trimmed):
		return true, 1
	case reCodeFileLocErr.MatchString(trimmed) && (strings.Contains(strings.ToLower(trimmed), "error") || strings.Contains(strings.ToLower(trimmed), "fail") || strings.Contains(strings.ToLower(trimmed), "expected") || strings.Contains(strings.ToLower(trimmed), "undefined")):
		return true, 0
	default:
		return false, 0
	}
}

// FormatCommandFailures renders a compact failure locator block highlighting
// exit code and failing test/build lines with 1-based line numbers.
// Emits zero ANSI escape sequences when theme.Enabled is false.
func FormatCommandFailures(s *CommandFailureSummary, floorDepth int, theme console.Theme) string {
	if s == nil {
		return ""
	}
	indent := console.FloorIndent(floorDepth)
	header := fmt.Sprintf("failures (exit %d)", s.ExitCode)
	if s.TimedOut {
		header = fmt.Sprintf("failures (timed out, exit %d)", s.ExitCode)
	}
	if len(s.Lines) > 0 {
		header += ":"
	}

	var lines []string
	lines = append(lines, indent+wrapTheme(theme, theme.ExitNonZero, header))
	for _, item := range s.Lines {
		prefix := fmt.Sprintf("L%d", item.LineNo)
		if item.Stream == "stderr" {
			prefix = fmt.Sprintf("stderr:L%d", item.LineNo)
		}
		textSeq := theme.Stderr
		if strings.HasPrefix(item.Text, "--- FAIL:") || strings.HasPrefix(item.Text, "FAIL") || strings.HasPrefix(item.Text, "panic:") {
			textSeq = theme.ErrorTitle
		}
		line := indent + "  " + wrapTheme(theme, theme.Dim, prefix+": ") + wrapTheme(theme, textSeq, item.Text)
		lines = append(lines, line)
	}
	if s.Truncated && s.TotalMatched > len(s.Lines) {
		omitted := s.TotalMatched - len(s.Lines)
		lines = append(lines, indent+"  "+wrapTheme(theme, theme.FoldNotice, fmt.Sprintf("…and %d more failure line(s)", omitted)))
	}
	return strings.Join(lines, "\n")
}

func truncateDisplayBytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	const ellipsis = "..."
	if maxBytes <= len(ellipsis) {
		return s[:maxBytes]
	}
	cut := maxBytes - len(ellipsis)
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut] + ellipsis
}

func wrapTheme(theme console.Theme, seq, text string) string {
	if !theme.Enabled || seq == "" || text == "" {
		return text
	}
	return seq + text + theme.Reset
}

// FormatFailureRecall renders an append-only index of recorded JS execution
// failures and failing command/test summaries for `.failures` recall.
// Emits zero ANSI escape sequences when theme.Enabled is false.
func FormatFailureRecall(failures []console.FailureRef, cmdFailures []CommandFailureSummary, entries []console.ProjectedEntry, floorDepth int, theme console.Theme) string {
	indent := console.FloorIndent(floorDepth)
	if len(failures) == 0 && len(cmdFailures) == 0 {
		return indent + wrapTheme(theme, theme.SystemNotice, "no execution or command failures recorded")
	}

	stepNumByID := make(map[string]int, len(entries))
	entryByID := make(map[string]console.ProjectedEntry, len(entries))
	stepNum := 0
	for _, e := range entries {
		entryByID[e.ID] = e
		if e.Kind == console.EntryExecution && e.Execution != nil {
			stepNum++
			stepNumByID[e.ID] = stepNum
		}
	}

	var sections []string
	if len(failures) > 0 {
		var lines []string
		lines = append(lines, indent+wrapTheme(theme, theme.ErrorTitle, fmt.Sprintf("execution failures (%d):", len(failures))))
		for i, f := range failures {
			label := fmt.Sprintf("#%d", i+1)
			if sn, ok := stepNumByID[f.EntryID]; ok {
				label = fmt.Sprintf("step #%d", sn)
			}
			actor := f.Actor
			if actor == "" {
				actor = "unknown"
			}
			msg := strings.TrimSpace(f.Message)
			if msg == "" {
				msg = "execution error"
			}
			line := fmt.Sprintf("  %s (%s): %s", label, actor, truncateDisplayBytes(msg, maxFailureLineBytes))
			lines = append(lines, indent+wrapTheme(theme, theme.Stderr, line))
			if e, ok := entryByID[f.EntryID]; ok && e.Execution != nil && strings.TrimSpace(e.Execution.Code) != "" {
				codeLine := singleLinePreview(e.Execution.Code, 96)
				lines = append(lines, indent+"    "+wrapTheme(theme, theme.Dim, "code: "+codeLine))
			}
		}
		sections = append(sections, strings.Join(lines, "\n"))
	}
	for i := range cmdFailures {
		if block := FormatCommandFailures(&cmdFailures[i], floorDepth, theme); block != "" {
			sections = append(sections, block)
		}
	}
	return strings.Join(sections, "\n")
}
