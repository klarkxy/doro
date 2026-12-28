package tui

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/mode"
)

func TestPromptsAndNestedAskIndentation(t *testing.T) {
	colored := console.NewRenderer(nil, console.RenderConfig{Color: true})
	plain := console.NewRenderer(nil, console.RenderConfig{Color: false})

	// Primary prompts must use `actor › ` (no turn numbers, no legacy `doro>`).
	userP := plain.FormatPrompt("user", 0)
	if userP != "user › " {
		t.Fatalf("plain user prompt = %q, want %q", userP, "user › ")
	}
	userC := plain.FormatContPrompt("user", 0)
	if userC != "     · " {
		t.Fatalf("plain user cont prompt = %q, want %q", userC, "     · ")
	}
	// Continuation `·` must align directly under primary `›`.
	if console.VisibleDisplayWidth(userP) != console.VisibleDisplayWidth(userC) {
		t.Fatalf("prompt width mismatch: primary=%d cont=%d", console.VisibleDisplayWidth(userP), console.VisibleDisplayWidth(userC))
	}
	if strings.Index(userP, console.PromptGlyph) != strings.Index(userC, console.ContinuationGlyph) {
		t.Fatalf("glyph byte/column alignment mismatch: %q vs %q", userP, userC)
	}

	// Nested ask() turns indent by FloorDepth * 2 spaces.
	doroDepth1 := plain.FormatPrompt("doro", 1)
	if doroDepth1 != "  doro › " {
		t.Fatalf("nested doro depth 1 = %q, want %q", doroDepth1, "  doro › ")
	}
	doroDepth1Cont := plain.FormatContPrompt("doro", 1)
	if doroDepth1Cont != "       · " {
		t.Fatalf("nested doro depth 1 cont = %q, want %q", doroDepth1Cont, "       · ")
	}
	userDepth2 := plain.FormatPrompt("user", 2)
	if userDepth2 != "    user › " {
		t.Fatalf("nested user depth 2 = %q, want %q", userDepth2, "    user › ")
	}

	// CJK actor names align continuation `·` by terminal cell width (2 cells per CJK char).
	cjkP := plain.FormatPrompt("助手", 0)
	cjkC := plain.FormatContPrompt("助手", 0)
	if cjkP != "助手 › " || cjkC != "     · " {
		t.Fatalf("CJK actor alignment: primary=%q cont=%q", cjkP, cjkC)
	}
	if console.VisibleDisplayWidth(cjkP) != console.VisibleDisplayWidth(cjkC) {
		t.Fatalf("CJK prompt widths differ: %d vs %d", console.VisibleDisplayWidth(cjkP), console.VisibleDisplayWidth(cjkC))
	}

	// Colored prompts dim the actor name and color `›` differently for user vs doro.
	cUser := colored.FormatPrompt("user", 0)
	cDoro := colored.FormatPrompt("doro", 0)
	if !strings.Contains(cUser, "\x1b[2muser\x1b[0m") {
		t.Fatalf("user actor not dimmed: %q", cUser)
	}
	if !strings.Contains(cUser, "\x1b[36m›\x1b[0m") {
		t.Fatalf("user chevron not cyan: %q", cUser)
	}
	if !strings.Contains(cDoro, "\x1b[33m›\x1b[0m") {
		t.Fatalf("doro chevron not yellow: %q", cDoro)
	}
	if console.StripANSI(cUser) != "user › " || console.StripANSI(cDoro) != "doro › " {
		t.Fatalf("stripped colored prompts unexpected: %q / %q", console.StripANSI(cUser), console.StripANSI(cDoro))
	}
}

func TestCJKErrorCaretAlignment(t *testing.T) {
	r := console.NewRenderer(nil, console.RenderConfig{Color: false})

	tests := []struct {
		name      string
		source    string
		line      int
		col       int
		wantCaret int // expected 0-based visual column of `^` after `| `
	}{
		{
			name:      "ascii",
			source:    "const x = foo + bar;",
			line:      1,
			col:       11, // 'f' in foo
			wantCaret: 10,
		},
		{
			name:   "cjk_identifier_and_string",
			source: `const 名字 = "你好世界"; 名字.boom()`,
			line:   1,
			// 1-based rune index:
			// `const ` (6) + `名字` (2) + ` = "` (4) + `你好世界` (4) + `"; ` (3) + `名字` (2) + `.` (1) + `b` (col 23)
			// Visual width before col 23:
			// 6 + 4 + 4 + 8 + 3 + 4 + 1 = 30
			col:       23,
			wantCaret: 30,
		},
		{
			name:   "fullwidth_punctuation_and_multiline",
			source: "const a = 1;\nconst s = \"中文，测试\" + missingVar;",
			line:   2,
			// Line 2: `const s = "` (11, width 11) + `中文，测试` (5 runes, width 10) + `" + ` (4, width 4) => col 21 is 'm', width = 25
			col:       21,
			wantCaret: 25,
		},
		{
			name:   "tab_and_cjk",
			source: "\tconst 名称 = bad();",
			line:   1,
			// `\t` (width 4) + `const ` (width 6) + `名称` (width 4) + ` = ` (width 3) => col 13 is 'b', width = 17
			col:       13,
			wantCaret: 17,
		},
		{
			name:   "combining_mark_zero_width",
			source: "const s = \"e\u0301中文\" + x;",
			line:   1,
			// `const s = "` (11, w=11) + `e` (1, w=1) + `\u0301` (1, w=0) + `中文` (2, w=4) + `" + ` (4, w=4) => col 20 is 'x', w=20
			col:       20,
			wantCaret: 20,
		},
		{
			name:   "multi_codepoint_emoji_grapheme",
			source: "const s = \"👍🏽\" + missingVar;",
			line:   1,
			// `const s = "` (11 runes, w=11) + `👍🏽` (2 runes, 1 grapheme cluster w=2) + `" + ` (4 runes, w=4) => col 18 is 'm', w=17
			col:       18,
			wantCaret: 17,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out := r.RenderError(console.ErrorInfo{
				Status:   "runtime_error",
				Message:  "ReferenceError: bad is not defined",
				Filename: "turn-1.js",
				Line:     tc.line,
				Column:   tc.col,
				Source:   tc.source,
				Stack: []mode.StackFrame{
					{FuncName: "run", Filename: "turn-1.js", Line: tc.line, Column: tc.col},
				},
			}, 0)

			lines := strings.Split(out, "\n")
			if len(lines) < 4 {
				t.Fatalf("expected at least 4 lines (header, source, caret, stack), got %d:\n%s", len(lines), out)
			}
			if !strings.Contains(lines[0], "turn-1.js:") {
				t.Fatalf("header missing location: %q", lines[0])
			}
			srcLine := lines[1]
			caretLine := lines[2]

			barIdxSrc := strings.Index(srcLine, "| ")
			barIdxCaret := strings.Index(caretLine, "| ")
			if barIdxSrc < 0 || barIdxSrc != barIdxCaret {
				t.Fatalf("gutter misaligned:\nsrc:   %q\ncaret: %q", srcLine, caretLine)
			}

			caretPart := caretLine[barIdxCaret+2:]
			caretPos := strings.IndexByte(caretPart, '^')
			if caretPos != tc.wantCaret {
				t.Fatalf("caret visual offset = %d, want %d\nsrc:   %s\ncaret: %s", caretPos, tc.wantCaret, srcLine, caretLine)
			}
			if !strings.Contains(lines[3], "at run (turn-1.js:") {
				t.Fatalf("stack frame missing: %q", lines[3])
			}
		})
	}
}

func TestFoldingHumanVsAgentCodeAndResults(t *testing.T) {
	r := console.NewRenderer(nil, console.RenderConfig{
		Color:              false,
		AgentCodeFoldLines: 5,
		ResultFoldLines:    4,
	})

	// 10-line code block.
	var codeLines []string
	for i := 1; i <= 10; i++ {
		codeLines = append(codeLines, "const v"+string(rune('a'+i-1))+" = "+string(rune('0'+i-1))+";")
	}
	tenLines := strings.Join(codeLines, "\n")

	// Human code is ALWAYS shown in full (never folds).
	humanOut, humanFolded := r.RenderCodeBlock("user", 0, tenLines, 3, true)
	if humanFolded != 0 {
		t.Fatalf("human code folded = %d, want 0", humanFolded)
	}
	if strings.Contains(humanOut, "已折叠") {
		t.Fatalf("human code unexpectedly folded:\n%s", humanOut)
	}
	if len(strings.Split(humanOut, "\n")) != 10 {
		t.Fatalf("human code line count = %d, want 10", len(strings.Split(humanOut, "\n")))
	}

	// Agent code above threshold (5) folds with `_n` notice.
	agentOut, agentFolded := r.RenderCodeBlock("doro", 1, tenLines, 7, false)
	if agentFolded != 5 {
		t.Fatalf("agent code folded = %d, want 5", agentFolded)
	}
	if !strings.Contains(agentOut, "  …已折叠 5 行，_7 取全部") {
		t.Fatalf("agent code fold notice missing or misindented:\n%s", agentOut)
	}

	// Large result folds at print time with `已折叠 N 行，_n 取全部`.
	bigStr := strings.Join([]string{"L1", "L2", "L3", "L4", "L5", "L6", "L7", "L8", "L9"}, "\n")
	resOut, resFolded := r.RenderResult(bigStr, console.ResultRenderOptions{TurnIndex: 4})
	if resFolded != 5 {
		t.Fatalf("result folded = %d, want 5", resFolded)
	}
	if !strings.Contains(resOut, "L1\nL2\nL3\nL4\n…已折叠 5 行，_4 取全部") {
		t.Fatalf("unexpected folded result:\n%s", resOut)
	}

	// RenderShow (helper for session.show(n)) renders full unfolded code & result.
	showOut := r.RenderShow(4, "doro", tenLines, true, bigStr, console.ResultRenderOptions{})
	if strings.Contains(showOut, "已折叠") {
		t.Fatalf("RenderShow should never fold:\n%s", showOut)
	}
	if !strings.Contains(showOut, "L9") {
		t.Fatalf("RenderShow missing final result line L9:\n%s", showOut)
	}
}

func TestHumanVsAgentCommentStyling(t *testing.T) {
	r := console.NewRenderer(nil, console.RenderConfig{Color: true})

	humanBlock, _ := r.RenderCodeBlock("user", 0, "// 修一下 parser", 1, true)
	agentBlock, _ := r.RenderCodeBlock("doro", 1, "// 先找失败用例", 2, false)

	theme := console.DefaultTheme(true)
	if !strings.Contains(humanBlock, theme.CommentUser+"// 修一下 parser"+theme.Reset) {
		t.Fatalf("human comment did not use CommentUser style: %q", humanBlock)
	}
	if !strings.Contains(agentBlock, theme.CommentAgent+"// 先找失败用例"+theme.Reset) {
		t.Fatalf("agent comment did not use CommentAgent style: %q", agentBlock)
	}
	if theme.CommentUser == theme.CommentAgent {
		t.Fatal("CommentUser and CommentAgent colors must be distinct")
	}
}

func TestResultValueFormatsAndShellOutput(t *testing.T) {
	rPlain := console.NewRenderer(nil, console.RenderConfig{Color: false})
	rColor := console.NewRenderer(nil, console.RenderConfig{Color: true})

	// Primitives as JS literals (NO output prefix!).
	if got, _ := rPlain.RenderResult(nil, console.ResultRenderOptions{IsUndefined: true}); got != "undefined" {
		t.Fatalf("undefined = %q", got)
	}
	if got, _ := rPlain.RenderResult(nil, console.ResultRenderOptions{IsNull: true}); got != "null" {
		t.Fatalf("null = %q", got)
	}
	if got, _ := rPlain.RenderResult(true, console.ResultRenderOptions{}); got != "true" {
		t.Fatalf("bool = %q", got)
	}
	if got, _ := rPlain.RenderResult(json.Number("42"), console.ResultRenderOptions{}); got != "42" {
		t.Fatalf("number = %q", got)
	}
	if got, _ := rPlain.RenderResult("hello 'world'", console.ResultRenderOptions{}); got != `'hello \'world\''` {
		t.Fatalf("short string = %q", got)
	}

	// Multiline string printed verbatim without surrounding quotes.
	ml := "line one\nline two"
	if got, _ := rPlain.RenderResult(ml, console.ResultRenderOptions{}); got != "line one\nline two" {
		t.Fatalf("multiline string = %q", got)
	}

	// Array of objects rendered in JS inspect style (NO table rendering!).
	arrOfObjs := []any{
		map[string]any{"name": "parser", "ok": true},
		map[string]any{"name": "lexer", "ok": false},
	}
	gotArr, _ := rPlain.RenderResult(arrOfObjs, console.ResultRenderOptions{})
	if strings.Contains(gotArr, "┌") || strings.Contains(gotArr, "│") || strings.Contains(gotArr, "---") {
		t.Fatalf("array of objects must not render as a table:\n%s", gotArr)
	}
	if !strings.Contains(gotArr, "name: 'parser'") || !strings.Contains(gotArr, "ok: false") {
		t.Fatalf("expected JS inspect style for array of objects, got:\n%s", gotArr)
	}

	// Nested multiline object has clean 2-space indentation (no double indenting).
	nested := map[string]any{
		"items": []any{
			map[string]any{"alpha": "a very long string value to force multiline wrapping across inspect lines", "beta": 2},
		},
	}
	gotNested, _ := rPlain.RenderResult(nested, console.ResultRenderOptions{})
	if strings.Contains(gotNested, "      alpha:") && !strings.Contains(gotNested, "    {") {
		t.Fatalf("nested object indentation looks broken:\n%s", gotNested)
	}
	if !strings.Contains(gotNested, "  items: [\n    {\n      alpha:") {
		t.Fatalf("expected clean 2-space nested indentation, got:\n%s", gotNested)
	}

	// `$` shell output shape: stdout verbatim, stderr colored distinctly, non-zero exit annotated.
	shellVal := map[string]any{
		"stdout":   "ok  pkg/a\nFAIL pkg/b\n",
		"stderr":   "parser_test.go:42: want 3, got 2\n",
		"exitCode": float64(1),
	}
	gotShellColor, _ := rColor.RenderResult(shellVal, console.ResultRenderOptions{})
	theme := console.DefaultTheme(true)
	if !strings.Contains(gotShellColor, "ok  pkg/a\nFAIL pkg/b") {
		t.Fatalf("shell stdout not verbatim:\n%s", gotShellColor)
	}
	if !strings.Contains(gotShellColor, theme.Stderr+"parser_test.go:42: want 3, got 2"+theme.Reset) {
		t.Fatalf("shell stderr not colored distinctly:\n%q", gotShellColor)
	}
	if !strings.Contains(gotShellColor, theme.ExitNonZero+"exit 1"+theme.Reset) {
		t.Fatalf("shell non-zero exit code not annotated:\n%q", gotShellColor)
	}

	// Zero exit code with stdout only: no exit annotation.
	shellOK := console.ShellResult{Stdout: "clean\n", Stderr: "", ExitCode: 0}
	gotOK, _ := rPlain.RenderResult(shellOK, console.ResultRenderOptions{})
	if gotOK != "clean" {
		t.Fatalf("shell ok = %q, want %q", gotOK, "clean")
	}
}

func TestTaskSummaryAndNoColor(t *testing.T) {
	rColor := console.NewRenderer(nil, console.RenderConfig{Color: true})
	rPlain := console.NewRenderer(nil, console.RenderConfig{Color: false})

	inTok := int64(10_000)
	outTok := int64(2_300)
	sum := console.TaskSummary{
		Steps:    3,
		Duration: 8100 * time.Millisecond,
		Usage: &llm.Usage{
			InputTokens:  &inTok,
			OutputTokens: &outTok,
		},
	}
	coloredLine := rColor.RenderTaskSummary(0, sum)
	if !strings.HasPrefix(coloredLine, "\x1b[90m") {
		t.Fatalf("task summary should be grey: %q", coloredLine)
	}
	if console.StripANSI(coloredLine) != "— 3 步 · 12.3k tok · 8.1s" {
		t.Fatalf("task summary = %q", console.StripANSI(coloredLine))
	}

	// Nullable usage fields must not fabricate 0 tok.
	nilUsageLine := rPlain.RenderTaskSummary(0, console.TaskSummary{Steps: 2, Usage: &llm.Usage{}})
	if nilUsageLine != "— 2 步" {
		t.Fatalf("nil usage summary = %q, want %q", nilUsageLine, "— 2 步")
	}

	// NO_COLOR detection.
	if NoColorEnabled(func(string) (string, bool) { return "", false }) {
		t.Fatal("unset NO_COLOR should be false")
	}
	if NoColorEnabled(func(string) (string, bool) { return "", true }) {
		t.Fatal("empty NO_COLOR should be false per no-color.org")
	}
	if !NoColorEnabled(func(string) (string, bool) { return "1", true }) {
		t.Fatal("NO_COLOR=1 should be true")
	}

	// Custom human Actor name uses human prompt & comment styling in console.FormatPrompt & RenderShow.
	rCustom := console.NewRenderer(nil, console.RenderConfig{Color: true, HumanActor: "alice"})
	theme := console.DefaultTheme(true)
	if p := rCustom.FormatPrompt("alice", 0); !strings.Contains(p, theme.PromptUser+console.PromptGlyph+theme.Reset) {
		t.Fatalf("custom human actor prompt did not use PromptUser: %q", p)
	}
	if shown := rCustom.RenderShow(1, "alice", "// 人类注释", false, nil, console.ResultRenderOptions{}); !strings.Contains(shown, theme.CommentUser+"// 人类注释"+theme.Reset) {
		t.Fatalf("RenderShow for custom human actor did not use CommentUser: %q", shown)
	}

	// undefined with Preview:true must not emit a spurious [preview] line.
	if got, _ := rPlain.RenderResult("undefined", console.ResultRenderOptions{IsUndefined: true, Preview: true}); got != "undefined" {
		t.Fatalf("undefined with preview = %q, want %q", got, "undefined")
	}

	// Single oversized log truncated in place (dropped=0) must not say "省略 0 条".
	truncLog := rPlain.RenderLogs(0, []mode.LogEntry{{Level: "log", Message: "xxx... [truncated]"}}, true, 0, false)
	if strings.Contains(truncLog, "0 条") || !strings.Contains(truncLog, "已截断超长日志") {
		t.Fatalf("unexpected truncated log notice (dropped=0): %q", truncLog)
	}

	// Backslash-continued string in console.HighlightJS keeps each line self-contained with ANSI reset.
	hlStr := console.HighlightJS("const s = \"a\\\nb\";", true, theme)
	hlLines := strings.Split(hlStr, "\n")
	if len(hlLines) != 2 || !strings.HasSuffix(hlLines[0], theme.Reset) || !strings.HasPrefix(hlLines[1], theme.String) {
		t.Fatalf("multiline backslash string highlight not self-contained per line: %#v", hlLines)
	}

	// Non-TTY / NO_COLOR disables ANSI on New().
	var outBuf bytes.Buffer
	forceTrue := true
	ui := New(Config{
		Stdin:      strings.NewReader(""),
		Stdout:     &outBuf,
		Stderr:     &outBuf,
		ForceColor: &forceTrue,
		LookupEnv:  func(k string) (string, bool) { return "1", k == "NO_COLOR" },
	})
	defer ui.Close()
	if ui.ColorEnabled() {
		t.Fatal("NO_COLOR=1 must disable ANSI color even when ForceColor is true")
	}
	if !ui.PlainMode() {
		t.Fatal("non-TTY IO without custom editor should fall back to PlainMode")
	}
}
