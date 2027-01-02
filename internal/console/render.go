package console

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/mode"
)

const (
	// DefaultAgentCodeFoldLines is the default line threshold above which
	// Agent-submitted code blocks are folded at print time.
	DefaultAgentCodeFoldLines = 15
	// DefaultResultFoldLines is the default line threshold above which
	// rendered results are folded at print time.
	DefaultResultFoldLines = 20
	// DefaultInspectMaxDepth is the default maximum nesting depth for JS inspect formatting.
	DefaultInspectMaxDepth = 4
	// DefaultInspectMaxArrayItems is the default cap on displayed elements per array.
	DefaultInspectMaxArrayItems = 100
	// DefaultInspectMaxObjectKeys is the default cap on displayed properties per object.
	DefaultInspectMaxObjectKeys = 50
	// DefaultInspectInlineMaxWidth is the maximum visual width for single-line array/object formatting.
	DefaultInspectInlineMaxWidth = 80
)

// RenderConfig configures the IPython-style scrolling Renderer.
type RenderConfig struct {
	// Color enables ANSI color/style sequences. Must be false when NO_COLOR is set or non-TTY.
	Color bool
	// AgentCodeFoldLines is the threshold above which Agent code folds.
	// 0 uses DefaultAgentCodeFoldLines; negative disables folding.
	AgentCodeFoldLines int
	// ResultFoldLines is the threshold above which results fold.
	// 0 uses DefaultResultFoldLines; negative disables folding.
	ResultFoldLines int
	// InspectMaxDepth bounds nested object/array inspection depth (0 -> DefaultInspectMaxDepth).
	InspectMaxDepth int
	// InspectMaxArrayItems caps rendered items per array (0 -> DefaultInspectMaxArrayItems).
	InspectMaxArrayItems int
	// InspectMaxObjectKeys caps rendered keys per object (0 -> DefaultInspectMaxObjectKeys).
	InspectMaxObjectKeys int
	// TabWidth is the visual tab stop width for error source excerpts (0 -> DefaultTabWidth).
	TabWidth int
	// HumanActor is the actor name treated as human for prompt/comment styling (defaults to "user").
	HumanActor string
}

// ShellResult represents the structured `$` command result shape `{stdout, stderr, exitCode}`.
type ShellResult struct {
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode int    `json:"exitCode"`
}

// ResultRenderOptions controls how a single turn result is rendered.
type ResultRenderOptions struct {
	FloorDepth int
	TurnIndex  int
	// ShowIndex optionally supplies the public record turn number for
	// `session.show(n)` when it differs from the live VM `_<TurnIndex>` binding
	// (e.g., after bootstrap or `session.reset()`).
	ShowIndex   int
	IsUndefined bool
	IsNull      bool
	Preview     bool
	Truncated   bool
	// Unfolded disables result folding (used by session.show(n)).
	Unfolded bool
}

// ErrorInfo carries structured error details plus optional turn source code
// for rendering a CJK-width-accurate `^` caret excerpt.
type ErrorInfo struct {
	Status   string
	Message  string
	Filename string
	Line     int
	Column   int
	Stack    []mode.StackFrame
	Source   string
}

// TaskSummary carries per-task Agent metrics rendered as a grey summary line.
type TaskSummary struct {
	Steps     int
	ToolCalls int
	Duration  time.Duration
	Model     string
	Usage     *llm.Usage
}

// Renderer formats prompts, code blocks, results, logs, errors, and summaries
// for the IPython-style scrolling terminal. All output is append-only (never
// rewrites previous scrollback lines).
type Renderer struct {
	mu                   sync.RWMutex
	out                  io.Writer
	theme                Theme
	colorLockedOff       bool
	agentCodeFoldLines   int
	resultFoldLines      int
	inspectMaxDepth      int
	inspectMaxArrayItems int
	inspectMaxObjectKeys int
	tabWidth             int
	humanActor           string
}

// NewRenderer creates a Renderer writing to out (or io.Discard if nil).
func NewRenderer(out io.Writer, cfg RenderConfig) *Renderer {
	if out == nil {
		out = io.Discard
	}
	agentFold := cfg.AgentCodeFoldLines
	if agentFold == 0 {
		agentFold = DefaultAgentCodeFoldLines
	}
	resultFold := cfg.ResultFoldLines
	if resultFold == 0 {
		resultFold = DefaultResultFoldLines
	}
	maxDepth := cfg.InspectMaxDepth
	if maxDepth <= 0 {
		maxDepth = DefaultInspectMaxDepth
	}
	maxArr := cfg.InspectMaxArrayItems
	if maxArr <= 0 {
		maxArr = DefaultInspectMaxArrayItems
	}
	maxObj := cfg.InspectMaxObjectKeys
	if maxObj <= 0 {
		maxObj = DefaultInspectMaxObjectKeys
	}
	tabWidth := cfg.TabWidth
	if tabWidth <= 0 {
		tabWidth = DefaultTabWidth
	}
	humanActor := cfg.HumanActor
	if humanActor == "" {
		humanActor = "user"
	}
	return &Renderer{
		out:                  out,
		theme:                DefaultTheme(cfg.Color),
		agentCodeFoldLines:   agentFold,
		resultFoldLines:      resultFold,
		inspectMaxDepth:      maxDepth,
		inspectMaxArrayItems: maxArr,
		inspectMaxObjectKeys: maxObj,
		tabWidth:             tabWidth,
		humanActor:           humanActor,
	}
}

// ColorEnabled reports whether ANSI styling is active.
func (r *Renderer) ColorEnabled() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.theme.Enabled
}

// AgentCodeFoldLines returns the active Agent code folding threshold.
func (r *Renderer) AgentCodeFoldLines() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.agentCodeFoldLines
}

// ResultFoldLines returns the active result folding threshold.
func (r *Renderer) ResultFoldLines() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.resultFoldLines
}

// SetColor toggles ANSI color output dynamically unless locked off by NO_COLOR / PlainMode.
func (r *Renderer) SetColor(enabled bool) {
	r.mu.Lock()
	if r.colorLockedOff && enabled {
		r.mu.Unlock()
		return
	}
	r.theme = DefaultTheme(enabled)
	r.mu.Unlock()
}

// LockColorOff permanently disables ANSI color output on this Renderer (used by
// PlainMode and NO_COLOR so window JS `session.set({ color: true })` cannot
// re-enable ANSI escapes on plain/NO_COLOR streams).
func (r *Renderer) LockColorOff() {
	r.mu.Lock()
	r.colorLockedOff = true
	r.theme = DefaultTheme(false)
	r.mu.Unlock()
}

// SetAgentCodeFoldLines updates the Agent code folding threshold (negative disables folding).
func (r *Renderer) SetAgentCodeFoldLines(lines int) {
	r.mu.Lock()
	r.agentCodeFoldLines = lines
	r.mu.Unlock()
}

// SetResultFoldLines updates the result folding threshold (negative disables folding).
func (r *Renderer) SetResultFoldLines(lines int) {
	r.mu.Lock()
	r.resultFoldLines = lines
	r.mu.Unlock()
}

func (r *Renderer) snapshot() (Theme, int, int, int, int, int, int) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.theme, r.agentCodeFoldLines, r.resultFoldLines,
		r.inspectMaxDepth, r.inspectMaxArrayItems, r.inspectMaxObjectKeys, r.tabWidth
}

func (r *Renderer) isHumanActor(actor string) bool {
	r.mu.RLock()
	human := r.humanActor
	r.mu.RUnlock()
	return actor == "" || actor == human
}

// HumanActor returns the configured human actor name (defaults to "user").
func (r *Renderer) HumanActor() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.humanActor
}

// FormatPrompt formats the primary prompt (`user › ` / `doro › `) for actor at floorDepth.
func (r *Renderer) FormatPrompt(actor string, floorDepth int) string {
	theme, _, _, _, _, _, _ := r.snapshot()
	return FormatPromptForRole(actor, floorDepth, r.isHumanActor(actor), theme)
}

// FormatContPrompt formats the aligned multiline continuation prompt (`     · `).
func (r *Renderer) FormatContPrompt(actor string, floorDepth int) string {
	theme, _, _, _, _, _, _ := r.snapshot()
	return FormatContPrompt(actor, floorDepth, theme)
}

// FormatActivePrompt formats the explicit active input prompt (`JS › `,
// `问 doro › `, `问 Gemini › `) using the Renderer's current theme.
func (r *Renderer) FormatActivePrompt(isAI bool, recipient string, floorDepth int) string {
	theme, _, _, _, _, _, _ := r.snapshot()
	return FormatActivePrompt(isAI, recipient, floorDepth, theme)
}

// FormatActiveContPrompt formats the multiline continuation prompt aligned
// under the active prompt's `›` glyph.
func (r *Renderer) FormatActiveContPrompt(isAI bool, recipient string, floorDepth int) string {
	theme, _, _, _, _, _, _ := r.snapshot()
	return FormatActiveContPrompt(isAI, recipient, floorDepth, theme)
}

// RenderSpeakerHeader formats a per-segment speaker attribution header
// (e.g. `◉ doro`, `  ◉ Gemini`, `  ◉ doro (延迟)`).
func (r *Renderer) RenderSpeakerHeader(actor string, floorDepth int, late bool) string {
	theme, _, _, _, _, _, _ := r.snapshot()
	return FormatSpeakerHeader(actor, floorDepth, late, theme)
}

// WriteSpeakerHeader writes RenderSpeakerHeader followed by a newline if non-empty.
func (r *Renderer) WriteSpeakerHeader(actor string, floorDepth int, late bool) error {
	return r.WriteLine(r.RenderSpeakerHeader(actor, floorDepth, late))
}

// RenderHistoryCodeBlock formats a submitted historical input with lightweight
// prompt glyphs (`› ` for JS, `? ` for AI questions) and aligned `· `
// continuations. Display prefixes never alter underlying JS/comment semantics.
func (r *Renderer) RenderHistoryCodeBlock(floorDepth int, code string, turnIndex int, isHuman bool, isQuestion bool) (string, int) {
	theme, agentFold, _, _, _, _, _ := r.snapshot()
	return r.renderHistoryCodeBlock(floorDepth, code, turnIndex, isHuman, isQuestion, false, theme, agentFold)
}

func (r *Renderer) renderHistoryCodeBlock(floorDepth int, code string, turnIndex int, isHuman, isQuestion, unfolded bool, theme Theme, agentFold int) (string, int) {
	display := code
	if isQuestion {
		if cls := ClassifyInput(code); cls.Kind == InputCommentOnly && strings.TrimSpace(cls.CommentText) != "" {
			display = cls.CommentText
		}
	}
	normalized := strings.ReplaceAll(display, "\r\n", "\n")
	normalized = strings.TrimRight(normalized, "\n")
	rawLines := strings.Split(normalized, "\n")

	var styledLines []string
	if isQuestion {
		styledLines = make([]string, len(rawLines))
		for i, line := range rawLines {
			styledLines[i] = theme.wrap(theme.CommentUser, line)
		}
	} else {
		highlighted := HighlightJS(normalized, isHuman, theme)
		styledLines = strings.Split(highlighted, "\n")
		if len(styledLines) != len(rawLines) {
			styledLines = rawLines
		}
	}

	folded := 0
	visible := styledLines
	if !isHuman && !isQuestion && !unfolded && agentFold > 0 && len(styledLines) > agentFold {
		folded = len(styledLines) - agentFold
		visible = styledLines[:agentFold]
	}

	primary := FormatHistoryPrompt(isQuestion, floorDepth, isHuman, theme)
	cont := FormatHistoryContPrompt(floorDepth, theme)

	var b strings.Builder
	for i, line := range visible {
		if i > 0 {
			b.WriteByte('\n')
		}
		if i == 0 {
			b.WriteString(primary)
		} else {
			b.WriteString(cont)
		}
		b.WriteString(line)
	}
	if folded > 0 {
		b.WriteByte('\n')
		b.WriteString(formatFoldNotice(floorDepth, folded, turnIndex, 0, theme))
	}
	return b.String(), folded
}

// WriteHistoryCodeBlock writes RenderHistoryCodeBlock followed by a newline.
func (r *Renderer) WriteHistoryCodeBlock(floorDepth int, code string, turnIndex int, isHuman bool, isQuestion bool) (int, error) {
	rendered, folded := r.RenderHistoryCodeBlock(floorDepth, code, turnIndex, isHuman, isQuestion)
	_, err := io.WriteString(r.out, rendered+"\n")
	return folded, err
}

// RenderCodeBlock formats a code submission with actor prompt, aligned continuation
// prompts, JS syntax highlighting (with distinct human vs Agent comment colors),
// and folding for Agent-submitted code exceeding AgentCodeFoldLines.
// Human-typed code (isHuman=true) is always shown in full.
func (r *Renderer) RenderCodeBlock(actor string, floorDepth int, code string, turnIndex int, isHuman bool) (string, int) {
	theme, agentFold, _, _, _, _, _ := r.snapshot()
	return r.renderCodeBlock(actor, floorDepth, code, turnIndex, isHuman, false, theme, agentFold)
}

func (r *Renderer) renderCodeBlock(actor string, floorDepth int, code string, turnIndex int, isHuman, unfolded bool, theme Theme, agentFold int) (string, int) {
	normalized := strings.ReplaceAll(code, "\r\n", "\n")
	normalized = strings.TrimRight(normalized, "\n")
	rawLines := strings.Split(normalized, "\n")

	highlighted := HighlightJS(normalized, isHuman, theme)
	hlLines := strings.Split(highlighted, "\n")
	if len(hlLines) != len(rawLines) {
		hlLines = rawLines
	}

	folded := 0
	visible := hlLines
	if !isHuman && !unfolded && agentFold > 0 && len(hlLines) > agentFold {
		folded = len(hlLines) - agentFold
		visible = hlLines[:agentFold]
	}

	primary := FormatPromptForRole(actor, floorDepth, isHuman, theme)
	cont := FormatContPrompt(actor, floorDepth, theme)

	var b strings.Builder
	for i, line := range visible {
		if i > 0 {
			b.WriteByte('\n')
		}
		if i == 0 {
			b.WriteString(primary)
		} else {
			b.WriteString(cont)
		}
		b.WriteString(line)
	}
	if folded > 0 {
		b.WriteByte('\n')
		b.WriteString(formatFoldNotice(floorDepth, folded, turnIndex, 0, theme))
	}
	return b.String(), folded
}

// WriteCodeBlock writes RenderCodeBlock followed by a newline to the Renderer's output.
func (r *Renderer) WriteCodeBlock(actor string, floorDepth int, code string, turnIndex int, isHuman bool) (int, error) {
	rendered, folded := r.RenderCodeBlock(actor, floorDepth, code, turnIndex, isHuman)
	_, err := io.WriteString(r.out, rendered+"\n")
	return folded, err
}

// RenderAgentComment formats Agent commentary lines with Agent comment styling
// and FloorDepth indentation (no output prefix).
func (r *Renderer) RenderAgentComment(floorDepth int, text string) string {
	theme, _, _, _, _, _, _ := r.snapshot()
	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	normalized = strings.TrimRight(normalized, "\n")
	if normalized == "" {
		return ""
	}
	indent := FloorIndent(floorDepth)
	lines := strings.Split(normalized, "\n")
	var b strings.Builder
	for i, line := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(indent)
		b.WriteString(theme.wrap(theme.CommentAgent, line))
	}
	return b.String()
}

// ExtractShellResult checks whether val matches the `$` command result shape
// `{ stdout: string, stderr: string, exitCode: int }`.
func ExtractShellResult(val any) (ShellResult, bool) {
	switch v := val.(type) {
	case ShellResult:
		return v, true
	case *ShellResult:
		if v == nil {
			return ShellResult{}, false
		}
		return *v, true
	case map[string]any:
		rawStdout, hasStdout := v["stdout"]
		rawStderr, hasStderr := v["stderr"]
		rawExit, hasExit := v["exitCode"]
		if !hasStdout || !hasStderr || !hasExit {
			return ShellResult{}, false
		}
		stdout, ok1 := rawStdout.(string)
		stderr, ok2 := rawStderr.(string)
		exitCode, ok3 := asExactInt(rawExit)
		if !ok1 || !ok2 || !ok3 {
			return ShellResult{}, false
		}
		return ShellResult{
			Stdout:   stdout,
			Stderr:   stderr,
			ExitCode: exitCode,
		}, true
	default:
		return ShellResult{}, false
	}
}

func asExactInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int32:
		return int(n), true
	case int64:
		return int(n), true
	case uint:
		return int(n), true
	case uint32:
		return int(n), true
	case uint64:
		return int(n), true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n {
			return 0, false
		}
		return int(n), true
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			return 0, false
		}
		return int(i), true
	default:
		return 0, false
	}
}

// RenderResult formats a turn result value with NO output prefix, applying
// JS literal/inspect formatting, verbatim multiline strings, `$` shell output
// formatting, and print-time folding (unless opts.Unfolded is true).
// It returns the rendered string (without trailing newline) and the count of folded lines.
func (r *Renderer) RenderResult(val any, opts ResultRenderOptions) (string, int) {
	theme, _, resultFold, maxDepth, maxArr, maxObj, _ := r.snapshot()
	raw := formatResultRaw(val, opts, theme, maxDepth, maxArr, maxObj)
	if raw == "" {
		return "", 0
	}

	indent := FloorIndent(opts.FloorDepth)
	lines := strings.Split(raw, "\n")

	folded := 0
	visible := lines
	if !opts.Unfolded && resultFold > 0 && len(lines) > resultFold {
		folded = len(lines) - resultFold
		visible = lines[:resultFold]
	}

	var b strings.Builder
	for i, line := range visible {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(indent)
		b.WriteString(line)
	}
	if folded > 0 {
		b.WriteByte('\n')
		b.WriteString(formatFoldNotice(opts.FloorDepth, folded, opts.TurnIndex, opts.ShowIndex, theme))
	}
	previewTag := opts.Preview && !opts.IsUndefined && !opts.IsNull
	if tag := formatMetaTag(previewTag, opts.Truncated); tag != "" {
		b.WriteByte('\n')
		b.WriteString(indent)
		b.WriteString(theme.wrap(theme.FoldNotice, tag))
	}
	return b.String(), folded
}

// WriteResult writes RenderResult (if non-empty) followed by a newline.
func (r *Renderer) WriteResult(val any, opts ResultRenderOptions) (int, error) {
	rendered, folded := r.RenderResult(val, opts)
	if rendered == "" {
		return 0, nil
	}
	_, err := io.WriteString(r.out, rendered+"\n")
	return folded, err
}

// RenderShow is a helper for `session.show(n)`: it renders the full, unfolded
// code block (when code != "") and full, unfolded result (when hasResult is true).
func (r *Renderer) RenderShow(turnIndex int, actor string, code string, hasResult bool, val any, opts ResultRenderOptions) string {
	theme, agentFold, _, _, _, _, _ := r.snapshot()
	var sections []string
	if strings.TrimSpace(code) != "" {
		isHuman := r.isHumanActor(actor)
		codeBlock, _ := r.renderCodeBlock(actor, opts.FloorDepth, code, turnIndex, isHuman, true, theme, agentFold)
		sections = append(sections, codeBlock)
	}
	if hasResult {
		unfoldedOpts := opts
		unfoldedOpts.TurnIndex = turnIndex
		unfoldedOpts.Unfolded = true
		resStr, _ := r.RenderResult(val, unfoldedOpts)
		if resStr != "" {
			sections = append(sections, resStr)
		}
	}
	return strings.Join(sections, "\n")
}

// RenderLogs formats console or background log entries with NO prefix in TUI style,
// distinguishing levels purely by color/style.
func (r *Renderer) RenderLogs(floorDepth int, entries []mode.LogEntry, truncated bool, dropped int, background bool) string {
	theme, _, _, _, _, _, _ := r.snapshot()
	indent := FloorIndent(floorDepth)

	var lines []string
	for _, entry := range entries {
		seq := theme.Log
		if background {
			seq = theme.Summary
		}
		switch strings.ToLower(entry.Level) {
		case "warn", "warning":
			seq = theme.LogWarn
		case "error":
			seq = theme.LogError
		}
		msg := strings.ReplaceAll(entry.Message, "\r\n", "\n")
		for _, sub := range strings.Split(msg, "\n") {
			lines = append(lines, indent+theme.wrap(seq, sub))
		}
	}
	if truncated {
		var notice string
		switch {
		case dropped > 0 && background:
			notice = fmt.Sprintf("…已省略 %d 条后台日志", dropped)
		case dropped > 0:
			notice = fmt.Sprintf("…已省略 %d 条日志", dropped)
		case background:
			notice = "…已截断超长后台日志"
		default:
			notice = "…已截断超长日志"
		}
		lines = append(lines, indent+theme.wrap(theme.FoldNotice, notice))
	}
	return strings.Join(lines, "\n")
}

// RenderError formats a structured error with file/line/col location, a source
// line excerpt with a CJK-width-accurate `^` caret indicator, and stack frames.
func (r *Renderer) RenderError(errInfo ErrorInfo, floorDepth int) string {
	theme, _, _, _, _, _, tabWidth := r.snapshot()
	indent := FloorIndent(floorDepth)

	var lines []string

	// Header line: <status>: <message> (<file>:<line>:<col>)
	var header strings.Builder
	if errInfo.Status != "" {
		header.WriteString(errInfo.Status)
		header.WriteString(": ")
	}
	header.WriteString(errInfo.Message)
	if errInfo.Line > 0 {
		file := errInfo.Filename
		if file == "" {
			file = "<eval>"
		}
		if errInfo.Column > 0 {
			fmt.Fprintf(&header, " (%s:%d:%d)", file, errInfo.Line, errInfo.Column)
		} else {
			fmt.Fprintf(&header, " (%s:%d)", file, errInfo.Line)
		}
	}
	lines = append(lines, indent+theme.wrap(theme.ErrorTitle, header.String()))

	// Source line excerpt + CJK-width-accurate `^` caret indicator.
	if errInfo.Source != "" && errInfo.Line > 0 {
		srcLines := strings.Split(strings.ReplaceAll(errInfo.Source, "\r\n", "\n"), "\n")
		if errInfo.Line <= len(srcLines) {
			rawLine := srcLines[errInfo.Line-1]
			expanded := ExpandTabs(rawLine, tabWidth)
			lineNo := strconv.Itoa(errInfo.Line)
			gutter := indent + "  " + lineNo + " | "
			emptyGutter := indent + "  " + strings.Repeat(" ", len(lineNo)) + " | "

			lines = append(lines, theme.wrap(theme.Dim, gutter)+expanded)
			if errInfo.Column > 0 {
				offset := CaretVisualOffset(rawLine, errInfo.Column, tabWidth)
				caretLine := theme.wrap(theme.Dim, emptyGutter) + strings.Repeat(" ", offset) + theme.wrap(theme.ErrorCaret, "^")
				lines = append(lines, caretLine)
			}
		}
	}

	// Stack frames.
	for _, frame := range errInfo.Stack {
		var sf string
		if frame.Line == 0 && frame.Filename == "" && strings.HasPrefix(frame.FuncName, "... (") {
			sf = fmt.Sprintf("    at %s", frame.FuncName)
		} else {
			file := frame.Filename
			if file == "" {
				file = "<eval>"
			}
			if frame.FuncName != "" {
				sf = fmt.Sprintf("    at %s (%s:%d:%d)", frame.FuncName, file, frame.Line, frame.Column)
			} else {
				sf = fmt.Sprintf("    at %s:%d:%d", file, frame.Line, frame.Column)
			}
		}
		lines = append(lines, indent+theme.wrap(theme.ErrorStack, sf))
	}

	return strings.Join(lines, "\n")
}

// RenderTaskSummary formats a grey per-task Agent summary line (e.g., `— 3 步 · 12.3k tok · 8.1s`).
// Nullable token usage fields are never fabricated as 0 when nil.
func (r *Renderer) RenderTaskSummary(floorDepth int, summary TaskSummary) string {
	theme, _, _, _, _, _, _ := r.snapshot()
	var parts []string
	if summary.Steps > 0 {
		parts = append(parts, fmt.Sprintf("%d 步", summary.Steps))
	}
	if tokStr := formatUsageTokens(summary.Usage); tokStr != "" {
		parts = append(parts, tokStr)
	}
	if summary.Duration > 0 {
		parts = append(parts, formatDuration(summary.Duration))
	}
	if len(parts) == 0 {
		return ""
	}
	line := "— " + strings.Join(parts, " · ")
	return FloorIndent(floorDepth) + theme.wrap(theme.Summary, line)
}

// RenderSystemNotice formats an inline system/lifecycle notice (e.g., Ctrl+C soft interrupt).
func (r *Renderer) RenderSystemNotice(floorDepth int, msg string) string {
	theme, _, _, _, _, _, _ := r.snapshot()
	if strings.TrimSpace(msg) == "" {
		return ""
	}
	return FloorIndent(floorDepth) + theme.wrap(theme.SystemNotice, msg)
}

// WriteLine writes a pre-rendered text block followed by a newline if non-empty.
func (r *Renderer) WriteLine(text string) error {
	if text == "" {
		return nil
	}
	_, err := io.WriteString(r.out, text+"\n")
	return err
}

func formatFoldNotice(floorDepth, hiddenLines, turnIndex, showIndex int, theme Theme) string {
	var msg string
	switch {
	case turnIndex > 0 && showIndex > 0 && showIndex != turnIndex:
		msg = fmt.Sprintf("…已折叠 %d 行，_%d 取全部（session.show(%d)）", hiddenLines, turnIndex, showIndex)
	case turnIndex > 0:
		msg = fmt.Sprintf("…已折叠 %d 行，_%d 取全部", hiddenLines, turnIndex)
	case showIndex > 0:
		msg = fmt.Sprintf("…已折叠 %d 行（session.show(%d)）", hiddenLines, showIndex)
	default:
		msg = fmt.Sprintf("…已折叠 %d 行", hiddenLines)
	}
	return FloorIndent(floorDepth) + theme.wrap(theme.FoldNotice, msg)
}

func formatMetaTag(preview, truncated bool) string {
	switch {
	case preview && truncated:
		return "[preview, truncated]"
	case preview:
		return "[preview]"
	case truncated:
		return "[truncated]"
	default:
		return ""
	}
}

func formatUsageTokens(u *llm.Usage) string {
	if u == nil || u.IsEmpty() {
		return ""
	}
	var total int64
	hasTotal := false
	if u.TotalTokens != nil {
		total = *u.TotalTokens
		hasTotal = true
	} else if u.InputTokens != nil || u.OutputTokens != nil {
		if u.InputTokens != nil {
			total += *u.InputTokens
		}
		if u.OutputTokens != nil {
			total += *u.OutputTokens
		}
		hasTotal = true
	}
	if !hasTotal {
		return ""
	}
	return formatCompactCount(total) + " tok"
}

func formatCompactCount(n int64) string {
	if n >= 1_000_000 {
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	}
	if n >= 1_000 {
		return fmt.Sprintf("%.1fk", float64(n)/1_000)
	}
	return strconv.FormatInt(n, 10)
}

func formatDuration(d time.Duration) string {
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	return fmt.Sprintf("%.1fs", d.Seconds())
}

func formatResultRaw(val any, opts ResultRenderOptions, theme Theme, maxDepth, maxArr, maxObj int) string {
	if opts.IsUndefined {
		return theme.wrap(theme.ResultPrimitive, "undefined")
	}
	if opts.IsNull || val == nil {
		return theme.wrap(theme.ResultPrimitive, "null")
	}

	if sr, ok := ExtractShellResult(val); ok {
		return formatShellResultRaw(sr, theme)
	}

	if dvTitle, dvView, ok := ExtractDeepView(val); ok {
		return RenderDeepViewFallback(dvTitle, dvView, theme).Text
	}

	if s, ok := val.(string); ok {
		if opts.Preview || strings.Contains(s, "\n") {
			return strings.TrimSuffix(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
		}
		return theme.wrap(theme.ResultString, formatJSStringLiteral(s))
	}

	return inspectValue(val, 0, theme, maxDepth, maxArr, maxObj)
}

func formatShellResultRaw(sr ShellResult, theme Theme) string {
	var parts []string
	if sr.Stdout != "" {
		stdout := strings.TrimSuffix(strings.ReplaceAll(sr.Stdout, "\r\n", "\n"), "\n")
		parts = append(parts, stdout)
	}
	if sr.Stderr != "" {
		stderr := strings.TrimSuffix(strings.ReplaceAll(sr.Stderr, "\r\n", "\n"), "\n")
		errLines := strings.Split(stderr, "\n")
		for i, line := range errLines {
			errLines[i] = theme.wrap(theme.Stderr, line)
		}
		parts = append(parts, strings.Join(errLines, "\n"))
	}
	if sr.ExitCode != 0 {
		parts = append(parts, theme.wrap(theme.ExitNonZero, fmt.Sprintf("exit %d", sr.ExitCode)))
	}
	return strings.Join(parts, "\n")
}

// inspectValue formats values in Node `util.inspect`-like JS style (never tables).
func inspectValue(val any, depth int, theme Theme, maxDepth, maxArr, maxObj int) string {
	if val == nil {
		return theme.wrap(theme.ResultPrimitive, "null")
	}
	switch v := val.(type) {
	case bool:
		return theme.wrap(theme.ResultPrimitive, strconv.FormatBool(v))
	case int:
		return theme.wrap(theme.ResultPrimitive, strconv.Itoa(v))
	case int32:
		return theme.wrap(theme.ResultPrimitive, strconv.FormatInt(int64(v), 10))
	case int64:
		return theme.wrap(theme.ResultPrimitive, strconv.FormatInt(v, 10))
	case uint:
		return theme.wrap(theme.ResultPrimitive, strconv.FormatUint(uint64(v), 10))
	case uint32:
		return theme.wrap(theme.ResultPrimitive, strconv.FormatUint(uint64(v), 10))
	case uint64:
		return theme.wrap(theme.ResultPrimitive, strconv.FormatUint(v, 10))
	case float64:
		if math.IsNaN(v) {
			return theme.wrap(theme.ResultPrimitive, "NaN")
		}
		if math.IsInf(v, 1) {
			return theme.wrap(theme.ResultPrimitive, "Infinity")
		}
		if math.IsInf(v, -1) {
			return theme.wrap(theme.ResultPrimitive, "-Infinity")
		}
		return theme.wrap(theme.ResultPrimitive, strconv.FormatFloat(v, 'g', -1, 64))
	case float32:
		return theme.wrap(theme.ResultPrimitive, strconv.FormatFloat(float64(v), 'g', -1, 32))
	case json.Number:
		return theme.wrap(theme.ResultPrimitive, v.String())
	case string:
		return theme.wrap(theme.ResultString, formatJSStringLiteral(v))
	case []any:
		return inspectArray(v, depth, theme, maxDepth, maxArr, maxObj)
	case map[string]any:
		return inspectObject(v, depth, theme, maxDepth, maxArr, maxObj)
	}

	// Reflection fallback for typed slices/maps/structs passed directly from Go.
	rv := reflect.ValueOf(val)
	switch rv.Kind() {
	case reflect.Slice, reflect.Array:
		items := make([]any, rv.Len())
		for i := 0; i < rv.Len(); i++ {
			items[i] = rv.Index(i).Interface()
		}
		return inspectArray(items, depth, theme, maxDepth, maxArr, maxObj)
	case reflect.Map:
		if rv.Type().Key().Kind() == reflect.String {
			m := make(map[string]any, rv.Len())
			iter := rv.MapRange()
			for iter.Next() {
				m[iter.Key().String()] = iter.Value().Interface()
			}
			return inspectObject(m, depth, theme, maxDepth, maxArr, maxObj)
		}
	}

	if data, err := json.Marshal(val); err == nil {
		return string(data)
	}
	return fmt.Sprint(val)
}

func inspectArray(items []any, depth int, theme Theme, maxDepth, maxArr, maxObj int) string {
	if len(items) == 0 {
		return "[]"
	}
	if depth >= maxDepth {
		return theme.wrap(theme.Dim, "[Array]")
	}

	limit := len(items)
	more := 0
	if maxArr > 0 && limit > maxArr {
		more = limit - maxArr
		limit = maxArr
	}

	rendered := make([]string, 0, limit+1)
	multiline := more > 0
	inlineWidth := 4 // "[ " + " ]"
	for i := 0; i < limit; i++ {
		elem := inspectValue(items[i], depth+1, theme, maxDepth, maxArr, maxObj)
		rendered = append(rendered, elem)
		if strings.ContainsRune(elem, '\n') {
			multiline = true
		}
		if i > 0 {
			inlineWidth += 2
		}
		inlineWidth += VisibleDisplayWidth(elem)
		if inlineWidth > DefaultInspectInlineMaxWidth {
			multiline = true
		}
	}
	if more > 0 {
		rendered = append(rendered, theme.wrap(theme.Dim, fmt.Sprintf("... %d more items", more)))
	}

	if !multiline {
		return "[ " + strings.Join(rendered, ", ") + " ]"
	}

	var b strings.Builder
	b.WriteString("[\n")
	childIndent := strings.Repeat("  ", depth+1)
	for i, elem := range rendered {
		b.WriteString(childIndent)
		b.WriteString(elem)
		if i < len(rendered)-1 {
			b.WriteByte(',')
		}
		b.WriteByte('\n')
	}
	b.WriteString(strings.Repeat("  ", depth))
	b.WriteByte(']')
	return b.String()
}

func inspectObject(obj map[string]any, depth int, theme Theme, maxDepth, maxArr, maxObj int) string {
	if len(obj) == 0 {
		return "{}"
	}
	if depth >= maxDepth {
		return theme.wrap(theme.Dim, "[Object]")
	}

	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	limit := len(keys)
	more := 0
	if maxObj > 0 && limit > maxObj {
		more = limit - maxObj
		limit = maxObj
	}

	entries := make([]string, 0, limit+1)
	multiline := more > 0
	inlineWidth := 4 // "{ " + " }"
	for i := 0; i < limit; i++ {
		k := keys[i]
		keyStr := formatJSObjectKey(k)
		valStr := inspectValue(obj[k], depth+1, theme, maxDepth, maxArr, maxObj)
		entry := keyStr + ": " + valStr
		entries = append(entries, entry)
		if strings.ContainsRune(valStr, '\n') {
			multiline = true
		}
		if i > 0 {
			inlineWidth += 2
		}
		inlineWidth += VisibleDisplayWidth(entry)
		if inlineWidth > DefaultInspectInlineMaxWidth {
			multiline = true
		}
	}
	if more > 0 {
		entries = append(entries, theme.wrap(theme.Dim, fmt.Sprintf("... %d more keys", more)))
	}

	if !multiline {
		return "{ " + strings.Join(entries, ", ") + " }"
	}

	var b strings.Builder
	b.WriteString("{\n")
	childIndent := strings.Repeat("  ", depth+1)
	for i, entry := range entries {
		b.WriteString(childIndent)
		b.WriteString(entry)
		if i < len(entries)-1 {
			b.WriteByte(',')
		}
		b.WriteByte('\n')
	}
	b.WriteString(strings.Repeat("  ", depth))
	b.WriteByte('}')
	return b.String()
}

func formatJSObjectKey(k string) string {
	if isValidJSIdentifier(k) {
		return k
	}
	return formatJSStringLiteral(k)
}

func isValidJSIdentifier(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if i == 0 {
			if r != '_' && r != '$' && !unicode.IsLetter(r) {
				return false
			}
		} else {
			if r != '_' && r != '$' && !unicode.IsLetter(r) && !unicode.IsDigit(r) {
				return false
			}
		}
	}
	return true
}

func formatJSStringLiteral(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('\'')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '\'':
			b.WriteString(`\'`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			if r < 0x20 || r == 0x7f || !utf8.ValidRune(r) {
				fmt.Fprintf(&b, `\x%02x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('\'')
	return b.String()
}
