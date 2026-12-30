package console

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/mattn/go-runewidth"
)

// widthCondition uses deterministic modern-terminal width rules (matching
// Windows Terminal, xterm, iTerm2, and VS Code): CJK wide characters are 2
// cells, East Asian Ambiguous symbols like '›' and '·' are 1 cell, and
// combining marks are 0 cells regardless of host console code page.
var widthCondition = &runewidth.Condition{
	EastAsianWidth:     false,
	StrictEmojiNeutral: true,
}

const (
	// PromptGlyph is the prompt chevron displayed after the actor or mode label.
	PromptGlyph = "›"
	// QuestionGlyph is the lightweight historical marker displayed for submitted AI prompts.
	QuestionGlyph = "?"
	// ContinuationGlyph is the aligned marker displayed on multiline continuation lines.
	ContinuationGlyph = "·"
	// SpeakerMarker prefixes per-segment Agent attribution headers.
	SpeakerMarker = "◉"
	// DefaultAgentRecipient is the default AI recipient name when none is specified.
	DefaultAgentRecipient = "doro"
	// DefaultTabWidth is the visual tab stop width used when expanding tabs in source excerpts.
	DefaultTabWidth = 4
)

// Theme holds ANSI SGR styling sequences for the IPython-style scrolling TUI.
// When Enabled is false (e.g., NO_COLOR or non-TTY), all sequence fields are empty.
type Theme struct {
	Enabled         bool
	Reset           string
	Dim             string
	PromptUser      string
	PromptAgent     string
	PromptCont      string
	CommentUser     string
	CommentAgent    string
	Keyword         string
	String          string
	Number          string
	ResultPrimitive string
	ResultString    string
	Log             string
	LogWarn         string
	LogError        string
	Stderr          string
	ExitNonZero     string
	ErrorTitle      string
	ErrorCaret      string
	ErrorStack      string
	Summary         string
	FoldNotice      string
	SystemNotice    string
}

// DefaultTheme returns a Theme with ANSI colors enabled when color is true,
// or an empty no-op Theme when color is false.
func DefaultTheme(color bool) Theme {
	if !color {
		return Theme{Enabled: false}
	}
	return Theme{
		Enabled:         true,
		Reset:           "\x1b[0m",
		Dim:             "\x1b[2m",
		PromptUser:      "\x1b[36m",   // cyan › for user
		PromptAgent:     "\x1b[33m",   // yellow/amber › for doro/agents
		PromptCont:      "\x1b[2m",    // dim · for continuation lines
		CommentUser:     "\x1b[94m",   // bright blue for human comments
		CommentAgent:    "\x1b[2;36m", // dim cyan for Agent comments
		Keyword:         "\x1b[35m",   // magenta for JS keywords
		String:          "\x1b[32m",   // green for JS strings
		Number:          "\x1b[33m",   // yellow for JS numbers/booleans
		ResultPrimitive: "\x1b[33m",   // yellow for primitive results
		ResultString:    "\x1b[32m",   // green for short string literal results
		Log:             "\x1b[2;37m", // subtle light gray for console.log
		LogWarn:         "\x1b[33m",   // yellow for console.warn
		LogError:        "\x1b[31m",   // red for console.error
		Stderr:          "\x1b[31m",   // red for $ stderr
		ExitNonZero:     "\x1b[1;31m", // bold red for non-zero exit annotation
		ErrorTitle:      "\x1b[1;31m", // bold red for error headers
		ErrorCaret:      "\x1b[1;31m", // bold red for ^ caret
		ErrorStack:      "\x1b[2m",    // dim for stack frames
		Summary:         "\x1b[90m",   // grey for per-task Agent summary line
		FoldNotice:      "\x1b[90m",   // grey for folding hint
		SystemNotice:    "\x1b[33m",   // amber for interrupt / lifecycle notices
	}
}

func (t Theme) wrap(seq, text string) string {
	if !t.Enabled || seq == "" || text == "" {
		return text
	}
	return seq + text + t.Reset
}

// DisplayWidth returns the terminal cell width of plain text s, accounting for
// double-width CJK characters and zero-width combining marks.
func DisplayWidth(s string) int {
	return widthCondition.StringWidth(s)
}

// StripANSI removes ANSI CSI escape sequences (such as SGR color codes) from s.
func StripANSI(s string) string {
	if !strings.ContainsRune(s, '\x1b') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\x1b' && i+1 < len(s) && s[i+1] == '[' {
			i += 2
			for i < len(s) {
				c := s[i]
				if c >= 0x40 && c <= 0x7E {
					break
				}
				i++
			}
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// VisibleDisplayWidth returns the terminal cell width of s after stripping ANSI escapes.
func VisibleDisplayWidth(s string) int {
	return DisplayWidth(StripANSI(s))
}

// ExpandTabs replaces tab characters with spaces aligned to tabWidth stops,
// measuring preceding segments with DisplayWidth (grapheme-cluster consistent).
func ExpandTabs(s string, tabWidth int) string {
	if tabWidth <= 0 {
		tabWidth = DefaultTabWidth
	}
	if !strings.ContainsRune(s, '\t') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	col := 0
	segments := strings.Split(s, "\t")
	for i, seg := range segments {
		if i > 0 {
			spaces := tabWidth - (col % tabWidth)
			for j := 0; j < spaces; j++ {
				b.WriteByte(' ')
			}
			col += spaces
		}
		b.WriteString(seg)
		col += DisplayWidth(seg)
	}
	return b.String()
}

// CaretVisualOffset computes the 0-based terminal cell column for a 1-based
// rune column col within line, accounting for CJK double-width characters,
// multi-codepoint emoji grapheme clusters, combining marks, and tab expansion.
func CaretVisualOffset(line string, col int, tabWidth int) int {
	if col <= 1 {
		return 0
	}
	if tabWidth <= 0 {
		tabWidth = DefaultTabWidth
	}
	// Slice the UTF-8 prefix containing the first (col-1) runes.
	byteEnd := len(line)
	runeIdx := 1
	for i := range line {
		if runeIdx >= col {
			byteEnd = i
			break
		}
		runeIdx++
	}
	prefix := line[:byteEnd]
	if !strings.ContainsRune(prefix, '\t') {
		return DisplayWidth(prefix)
	}
	visual := 0
	segments := strings.Split(prefix, "\t")
	for i, seg := range segments {
		if i > 0 {
			visual += tabWidth - (visual % tabWidth)
		}
		visual += DisplayWidth(seg)
	}
	return visual
}

// FloorIndent returns the leading indentation for a nested ask() floor depth.
func FloorIndent(floorDepth int) string {
	if floorDepth <= 0 {
		return ""
	}
	return strings.Repeat("  ", floorDepth)
}

// FormatPrompt formats the primary IPython-style prompt for actor at floorDepth:
// `<indent><dim(actor)> <colored(›)> `.
func FormatPrompt(actor string, floorDepth int, theme Theme) string {
	return FormatPromptForRole(actor, floorDepth, actor == "" || actor == "user", theme)
}

// FormatPromptForRole formats the primary prompt with explicit human vs Agent
// role coloring so custom human actor names (Config.Actor) retain human styling.
func FormatPromptForRole(actor string, floorDepth int, isHuman bool, theme Theme) string {
	if actor == "" {
		actor = "user"
	}
	indent := FloorIndent(floorDepth)
	glyphColor := theme.PromptAgent
	if isHuman {
		glyphColor = theme.PromptUser
	}
	return indent + theme.wrap(theme.Dim, actor) + " " + theme.wrap(glyphColor, PromptGlyph) + " "
}

// FormatContPrompt formats the multiline continuation prompt aligned directly
// under the primary prompt's `›` glyph: `<indent><spaces> <dim(·)> `.
func FormatContPrompt(actor string, floorDepth int, theme Theme) string {
	if actor == "" {
		actor = "user"
	}
	indent := FloorIndent(floorDepth)
	pad := strings.Repeat(" ", DisplayWidth(actor))
	return indent + pad + " " + theme.wrap(theme.PromptCont, ContinuationGlyph) + " "
}

// NormalizeRecipient returns recipient trimmed of surrounding whitespace, or
// DefaultAgentRecipient ("doro") when empty.
func NormalizeRecipient(recipient string) string {
	name := strings.TrimSpace(recipient)
	if name == "" {
		return DefaultAgentRecipient
	}
	return name
}

// ActivePromptLabel returns the explicit, monochrome-readable mode and
// recipient text displayed on the active input prompt:
//   - JS mode: "JS"
//   - AI mode: "问 <recipient>" (e.g. "问 doro", "问 Gemini")
func ActivePromptLabel(isAI bool, recipient string) string {
	if !isAI {
		return "JS"
	}
	return "问 " + NormalizeRecipient(recipient)
}

// FormatActivePrompt formats the explicit active input prompt (`JS › `,
// `问 doro › `, `问 Gemini › `) with FloorDepth indentation and optional color.
// The plain text (or StripANSI output) always distinguishes mode and recipient
// without relying solely on color or ambiguous symbols.
func FormatActivePrompt(isAI bool, recipient string, floorDepth int, theme Theme) string {
	indent := FloorIndent(floorDepth)
	label := ActivePromptLabel(isAI, recipient)
	labelColor := theme.Dim
	if isAI {
		labelColor = theme.CommentUser
	}
	return indent + theme.wrap(labelColor, label) + " " + theme.wrap(theme.PromptUser, PromptGlyph) + " "
}

// FormatActiveContPrompt formats the multiline continuation prompt aligned
// directly under the active prompt's `›` glyph, accounting for CJK display width.
func FormatActiveContPrompt(isAI bool, recipient string, floorDepth int, theme Theme) string {
	indent := FloorIndent(floorDepth)
	pad := strings.Repeat(" ", DisplayWidth(ActivePromptLabel(isAI, recipient)))
	return indent + pad + " " + theme.wrap(theme.PromptCont, ContinuationGlyph) + " "
}

// FormatHistoryPrompt formats the lightweight historical prompt glyph for
// submitted records: `? ` for AI questions and `› ` for JS inputs.
func FormatHistoryPrompt(isQuestion bool, floorDepth int, isHuman bool, theme Theme) string {
	indent := FloorIndent(floorDepth)
	if isQuestion {
		return indent + theme.wrap(theme.CommentUser, QuestionGlyph) + " "
	}
	glyphColor := theme.PromptAgent
	if isHuman {
		glyphColor = theme.PromptUser
	}
	return indent + theme.wrap(glyphColor, PromptGlyph) + " "
}

// FormatHistoryContPrompt formats the lightweight multiline continuation marker
// (`· `) aligned directly under `? ` or `› `.
func FormatHistoryContPrompt(floorDepth int, theme Theme) string {
	return FloorIndent(floorDepth) + theme.wrap(theme.PromptCont, ContinuationGlyph) + " "
}

// FormatSpeakerHeader formats a per-segment speaker attribution header
// (e.g. `◉ doro`, `  ◉ Gemini`, `  ◉ doro (延迟)`). Returns "" for empty actor
// so legacy records missing attribution degrade neutrally without fabrication.
func FormatSpeakerHeader(actor string, floorDepth int, late bool, theme Theme) string {
	actor = strings.TrimSpace(actor)
	if actor == "" {
		return ""
	}
	indent := FloorIndent(floorDepth)
	header := indent + theme.wrap(theme.PromptAgent, SpeakerMarker) + " " + theme.wrap(theme.Dim, actor)
	if late {
		header += " " + theme.wrap(theme.SystemNotice, "(延迟)")
	}
	return header
}

// SpeakerSegmentInput describes one rendered event or row fed into
// SpeakerSegmentTracker to compute per-segment speaker attribution matching
// TranscriptProjector's assignSpeakerSegments rules.
type SpeakerSegmentInput struct {
	Actor        string
	ActorKind    ActorKind
	SessionID    string
	VMGeneration int
	FloorDepth   int
	Detached     bool
	Late         bool
	// BreakOnly breaks prior speaker continuity without claiming a speaker
	// header (used for turn summaries and system notices).
	BreakOnly bool
}

// SpeakerSegmentDecision reports the deterministic SegmentID and ShowSpeaker
// flag for a single rendered item.
type SpeakerSegmentDecision struct {
	SegmentID   string
	ShowSpeaker bool
	Actor       string
	Late        bool
	Detached    bool
}

// SpeakerSegmentTracker computes streaming O(1) per-segment speaker attribution
// with identical transition semantics to TranscriptProjector.Snapshot()'s
// assignSpeakerSegments:
//   - Consecutive utterances by the same actor/kind/session/VM/floor-depth
//     display their speaker header once (ShowSpeaker=true only on the first).
//   - Speaker changes, nested ask floor-depth transitions, session/VM switches,
//     turn summaries, system notices, detached background outputs, and late
//     async packets re-display attribution cleanly.
//   - Legacy entries missing Actor degrade neutrally (ShowSpeaker=false).
type SpeakerSegmentTracker struct {
	valid        bool
	segNum       int
	id           string
	actor        string
	actorKind    ActorKind
	sessionID    string
	vmGeneration int
	floorDepth   int
}

// Reset clears active speaker continuity (e.g. on session reset or new segment).
func (t *SpeakerSegmentTracker) Reset() {
	t.valid = false
}

// Observe advances segment state for in and returns whether a speaker header
// should be shown for this item.
func (t *SpeakerSegmentTracker) Observe(in SpeakerSegmentInput) SpeakerSegmentDecision {
	if in.BreakOnly {
		t.valid = false
		return SpeakerSegmentDecision{}
	}

	actor := strings.TrimSpace(in.Actor)
	if actor == "" {
		t.valid = false
		return SpeakerSegmentDecision{}
	}

	if in.Detached || in.Late {
		t.segNum++
		t.valid = false
		return SpeakerSegmentDecision{
			SegmentID:   fmt.Sprintf("seg:%d", t.segNum),
			ShowSpeaker: true,
			Actor:       actor,
			Late:        in.Late,
			Detached:    in.Detached,
		}
	}

	sameRun := t.valid &&
		t.actor == actor &&
		t.actorKind == in.ActorKind &&
		t.sessionID == in.SessionID &&
		t.vmGeneration == in.VMGeneration &&
		t.floorDepth == in.FloorDepth

	if sameRun {
		return SpeakerSegmentDecision{
			SegmentID:   t.id,
			ShowSpeaker: false,
			Actor:       actor,
		}
	}

	t.segNum++
	segID := fmt.Sprintf("seg:%d", t.segNum)
	showSpeaker := in.ActorKind != ActorHuman || in.FloorDepth > 0
	t.valid = true
	t.id = segID
	t.actor = actor
	t.actorKind = in.ActorKind
	t.sessionID = in.SessionID
	t.vmGeneration = in.VMGeneration
	t.floorDepth = in.FloorDepth

	return SpeakerSegmentDecision{
		SegmentID:   segID,
		ShowSpeaker: showSpeaker,
		Actor:       actor,
	}
}

// HighlightJS applies lightweight single-pass JavaScript syntax highlighting
// across lines. Comment color differs for human (isHuman=true) vs Agent
// (isHuman=false) submissions. Returns code verbatim when theme.Enabled is false.
func HighlightJS(code string, isHuman bool, theme Theme) string {
	if !theme.Enabled || code == "" {
		return code
	}

	commentSeq := theme.CommentAgent
	if isHuman {
		commentSeq = theme.CommentUser
	}

	var out strings.Builder
	out.Grow(len(code) + 64)

	n := len(code)
	i := 0
	for i < n {
		c := code[i]

		// Line comment: // ... (to end of line, excluding \n so each line stays cleanly closed)
		if c == '/' && i+1 < n && code[i+1] == '/' {
			start := i
			i += 2
			for i < n && code[i] != '\n' {
				i++
			}
			out.WriteString(theme.wrap(commentSeq, code[start:i]))
			continue
		}

		// Block comment: /* ... */ (re-wrap per line so scrollback lines are self-contained)
		if c == '/' && i+1 < n && code[i+1] == '*' {
			start := i
			i += 2
			for i < n {
				if code[i] == '*' && i+1 < n && code[i+1] == '/' {
					i += 2
					break
				}
				i++
			}
			writeMultilineWrapped(&out, theme, commentSeq, code[start:i])
			continue
		}

		// Single- or double-quoted string literal
		if c == '\'' || c == '"' {
			quote := c
			start := i
			i++
			for i < n {
				if code[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if code[i] == quote {
					i++
					break
				}
				if code[i] == '\n' {
					break
				}
				i++
			}
			writeMultilineWrapped(&out, theme, theme.String, code[start:i])
			continue
		}

		// Template literal (simple highlight for static template text)
		if c == '`' {
			start := i
			i++
			for i < n {
				if code[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if code[i] == '`' {
					i++
					break
				}
				i++
			}
			writeMultilineWrapped(&out, theme, theme.String, code[start:i])
			continue
		}

		// Numeric literal
		if c >= '0' && c <= '9' {
			start := i
			i++
			for i < n && (isJSNumberPart(code[i])) {
				i++
			}
			out.WriteString(theme.wrap(theme.Number, code[start:i]))
			continue
		}

		// Identifier or keyword
		if isJSIdentStart(c) {
			start := i
			_, size := utf8.DecodeRuneInString(code[i:])
			i += size
			for i < n {
				r, sz := utf8.DecodeRuneInString(code[i:])
				if !isJSIdentRunePart(r) {
					break
				}
				i += sz
			}
			word := code[start:i]
			switch {
			case isJSLiteralKeyword(word):
				out.WriteString(theme.wrap(theme.Number, word))
			case isJSKeyword(word):
				out.WriteString(theme.wrap(theme.Keyword, word))
			default:
				out.WriteString(word)
			}
			continue
		}

		out.WriteByte(c)
		i++
	}

	return out.String()
}

func writeMultilineWrapped(out *strings.Builder, theme Theme, seq, text string) {
	if !strings.ContainsRune(text, '\n') {
		out.WriteString(theme.wrap(seq, text))
		return
	}
	parts := strings.Split(text, "\n")
	for idx, p := range parts {
		if idx > 0 {
			out.WriteByte('\n')
		}
		out.WriteString(theme.wrap(seq, p))
	}
}

func isJSNumberPart(c byte) bool {
	return (c >= '0' && c <= '9') || c == '.' || c == '_' ||
		c == 'x' || c == 'X' || c == 'b' || c == 'B' || c == 'o' || c == 'O' ||
		(c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') || c == 'n'
}

func isJSIdentStart(c byte) bool {
	return c == '_' || c == '$' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= 0x80
}

func isJSIdentRunePart(r rune) bool {
	return r == '_' || r == '$' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

func isJSLiteralKeyword(w string) bool {
	switch w {
	case "true", "false", "null", "undefined", "NaN", "Infinity":
		return true
	default:
		return false
	}
}

func isJSKeyword(w string) bool {
	switch w {
	case "async", "await", "break", "case", "catch", "class", "const", "continue",
		"debugger", "default", "delete", "do", "else", "export", "extends",
		"finally", "for", "function", "if", "import", "in", "instanceof", "let",
		"new", "of", "return", "static", "super", "switch", "this", "throw",
		"try", "typeof", "var", "void", "while", "with", "yield":
		return true
	default:
		return false
	}
}

// RuneWidth uses the same width rules as DisplayWidth for a single cell.
func RuneWidth(r rune) int { return widthCondition.RuneWidth(r) }
