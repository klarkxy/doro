package main

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"github.com/klarkxy/doro/internal/window"
)

// The editor only sees detached values. Completion never invokes JS,
// resolves a module, or calls a host function, even for a partial expression.
func identFirst(r rune) bool {
	return r == '$' || r == '_' || (unicode.In(r, unicode.L, unicode.Nl, unicode.Other_ID_Start) && !unicode.Is(unicode.Pattern_Syntax, r))
}
func identChar(r rune) bool {
	return identFirst(r) || r == '\u200c' || r == '\u200d' || unicode.In(r, unicode.Mn, unicode.Mc, unicode.Nd, unicode.Pc, unicode.Other_ID_Continue)
}
func identStart(text string) int {
	at := len(text)
	for at > 0 {
		r, n := utf8.DecodeLastRuneInString(text[:at])
		if !identChar(r) {
			break
		}
		at -= n
	}
	return at
}
func identifier(s string) bool {
	r, _ := utf8.DecodeRuneInString(s)
	return s != "" && identFirst(r) && identStart(s) == 0
}

func findVariable(view *window.Inspection, name string) (window.Variable, bool) {
	i, found := slices.BinarySearchFunc(view.Variables, name, func(v window.Variable, n string) int { return strings.Compare(v.Name, n) })
	if !found {
		return window.Variable{}, false
	}
	return view.Variables[i], true
}

// Limit a receiver to identifiers and literal array offsets. A call,
// computed property or optional chain never gets evaluated for a suggestion.
func receiver(view *window.Inspection, text string) (name string, value any, known bool) {
	end := len(text)
	type step struct {
		key   string
		array bool
	}
	path := make([]step, 0, 4)
	for len(path) < 16 {
		if end == 0 {
			return "", nil, false
		}
		if text[end-1] == ']' {
			open := strings.LastIndexByte(text[:end-1], '[')
			if open < 0 {
				return "", nil, false
			}
			path = append(path, step{key: text[open+1 : end-1], array: true})
			end = open
			continue
		}
		start := identStart(text[:end])
		item := text[start:end]
		if !identifier(item) {
			return "", nil, false
		}
		if start > 0 && text[start-1] == '.' {
			path = append(path, step{key: item})
			end = start - 1
			continue
		}
		if !rootBoundary(text[:start]) {
			return "", nil, false
		}
		slot, found := findVariable(view, item)
		if !found {
			if len(path) == 0 {
				return item, nil, false
			}
			return "", nil, false
		}
		v := slot.Value
		for i := len(path) - 1; i >= 0; i-- {
			part := path[i]
			if part.array {
				list, ok := v.([]any)
				n, err := strconv.Atoi(part.key)
				if !ok || err != nil || n < 0 || n >= len(list) || strconv.Itoa(n) != part.key {
					return "", nil, false
				}
				v = list[n]
			} else {
				obj, ok := v.(map[string]any)
				if !ok {
					return "", nil, false
				}
				v = obj[part.key]
			}
		}
		return item, v, true
	}
	return "", nil, false
}

func kind(v any) string {
	switch x := v.(type) {
	case []any:
		return fmt.Sprintf("Array(%d)", len(x))
	case map[string]any:
		return fmt.Sprintf("Object(%d)", len(x))
	case string:
		return "string"
	case bool:
		return "boolean"
	case float64, int, int64:
		return "number"
	case nil:
		return "null"
	}
	return "value"
}

// stripTrailingLineComment uses the JS tokenizer so `"//"` inside string or
// regex literals is never mistaken for a line comment.
func stripTrailingLineComment(line string) (string, bool) {
	lexer := editor.LanguageFor("prompt.js").Tokenizer
	tokens, _ := lexer.Tokenize(line, 0, nil)
	if len(tokens) == 0 {
		return line, false
	}
	last := tokens[len(tokens)-1]
	if last.Kind != editor.TokenComment {
		return line, false
	}
	start := 0
	if len(tokens) > 1 {
		start = tokens[len(tokens)-2].End
	}
	if strings.HasPrefix(strings.TrimLeft(line[start:], " \t"), "//") {
		return line[:start], true
	}
	return line, false
}

// A gap or a block comment after a dot is not a new top-level receiver.
// Reject ambiguous paths instead of completing the wrong variable.
func rootBoundary(prefix string) bool {
	last, _ := utf8.DecodeLastRuneInString(prefix)
	if identChar(last) || last == '#' || last == '\\' {
		return false
	}
	trimmed := strings.TrimSpace(prefix)
	// A line comment can separate a member dot and the next line.
	if strings.HasSuffix(trimmed, "}") && strings.Contains(trimmed[strings.LastIndexByte(trimmed, '\n')+1:], "\\u{") {
		return false
	}
	if len(trimmed) < len(prefix) {
		for len(trimmed) > 0 {
			start := strings.LastIndexByte(trimmed, '\n') + 1
			stripped, ok := stripTrailingLineComment(trimmed[start:])
			if !ok {
				break
			}
			trimmed = strings.TrimSpace(trimmed[:start] + stripped)
		}
	}
	return !strings.HasSuffix(trimmed, ".") && !strings.HasSuffix(trimmed, "*/")
}

// scanContinuedString advances past a backslash-continued single/double-quoted
// string from a prior line. Returns the index right after the closing quote
// (or -1 if the line still stays inside the string) and whether another
// trailing backslash continues the string onto the next line.
func scanContinuedString(line string, quote byte) (endIdx int, stillContinued bool) {
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' {
			escaped = true
			continue
		}
		if c == quote {
			return i + 1, false
		}
	}
	return -1, escaped
}

// Reuse the editor's JS tokenizer over the full line containing offset (while
// preserving state across preceding lines) so cursors inside regex literals
// (`/pattern/`) or backslash-continued strings are classified accurately.
func completionContextAt(text string, offset int) (moduleAt int, ok bool) {
	if offset < 0 || offset > len(text) || len(text) > 256<<10 {
		return 0, false
	}
	lexer := editor.LanguageFor("prompt.js").Tokenizer
	var state uint64
	var tokens []editor.Token
	lineStart := 0
	var continuedQuote byte
	for {
		relEnd := strings.IndexByte(text[lineStart:], '\n')
		var line string
		var nextStart int
		if relEnd < 0 {
			line = text[lineStart:]
			nextStart = len(text)
		} else {
			line = text[lineStart : lineStart+relEnd]
			nextStart = lineStart + relEnd + 1
		}
		inTargetLine := offset >= lineStart && offset <= lineStart+len(line)
		trimmedLine := strings.TrimSuffix(line, "\r")
		if continuedQuote != 0 {
			endIdx, nextCont := scanContinuedString(trimmedLine, continuedQuote)
			if inTargetLine {
				col := offset - lineStart
				if endIdx < 0 || col <= endIdx {
					return 0, false
				}
				// String closed before cursor on this line; tokenize remainder normally.
				sub := line[endIdx:]
				tokens, state = lexer.Tokenize(sub, 0, tokens[:0])
				return classifyLineTokens(text, lineStart+endIdx, offset, tokens, state)
			}
			if endIdx < 0 {
				if !nextCont {
					continuedQuote = 0
				}
			} else {
				continuedQuote = 0
				tokens, state = lexer.Tokenize(line[endIdx:], 0, tokens[:0])
			}
		} else {
			tokens, state = lexer.Tokenize(line, state, tokens[:0])
			if inTargetLine {
				return classifyLineTokens(text, lineStart, offset, tokens, state)
			}
			// Detect a backslash-continued single/double-quoted string on this line.
			// The trailing `\` inside a string tokenizes as TokenEscape or TokenString.
			if strings.HasSuffix(trimmedLine, "\\") && len(tokens) > 0 {
				k := tokens[len(tokens)-1].Kind
				if k == editor.TokenString || k == editor.TokenEscape {
					idx := len(tokens) - 1
					for idx > 0 && (tokens[idx-1].Kind == editor.TokenString || tokens[idx-1].Kind == editor.TokenEscape) {
						idx--
					}
					tokStart := 0
					if idx > 0 {
						tokStart = tokens[idx-1].End
					}
					if tokStart < len(trimmedLine) && (trimmedLine[tokStart] == '\'' || trimmedLine[tokStart] == '"') {
						continuedQuote = trimmedLine[tokStart]
					}
				}
			}
		}
		if relEnd < 0 {
			break
		}
		lineStart = nextStart
	}
	return 0, state == 0
}

func classifyLineTokens(text string, baseStart, offset int, tokens []editor.Token, endState uint64) (int, bool) {
	col := offset - baseStart
	if len(tokens) == 0 {
		return 0, endState == 0
	}
	prevEnd := 0
	for _, tok := range tokens {
		tokStart := prevEnd
		tokEnd := tok.End
		if col >= tokStart && col <= tokEnd {
			// Check whether cursor is strictly inside or at the end of a non-completable token.
			switch tok.Kind {
			case editor.TokenComment, editor.TokenRegexp, editor.TokenEscape:
				if col > tokStart && (col < tokEnd || tok.Kind == editor.TokenComment || tok.Kind == editor.TokenEscape) {
					return 0, false
				}
				// Cursor right at closing `/` of regex (or inside `/foo/`) is still inside regexp.
				if tok.Kind == editor.TokenRegexp && col > tokStart {
					return 0, false
				}
			case editor.TokenString:
				quoteAt := baseStart + tokStart
				if col <= tokStart {
					return 0, true
				}
				if quoteAt >= len(text) || (text[quoteAt] != '\'' && text[quoteAt] != '"') {
					return 0, false
				}
				// Allow module completion only inside require('...') / require("...").
				if col > tokEnd || (col == tokEnd && tokEnd-tokStart >= 2 && text[baseStart+tokEnd-1] == text[quoteAt]) {
					return 0, false
				}
				if strings.ContainsAny(text[quoteAt+1:offset], "\"'\r\n\\\u2028\u2029") {
					return 0, false
				}
				const call = "require("
				prefix, found := strings.CutSuffix(text[:quoteAt], call)
				if !found || !rootBoundary(prefix) {
					return 0, false
				}
				return quoteAt + 1, true
			}
			return 0, true
		}
		prevEnd = tokEnd
	}
	return 0, true
}

func completionContext(before string) (moduleAt int, ok bool) {
	return completionContextAt(before, len(before))
}

func completionsAt(view *window.Inspection, text string, offset int) (int, []editor.Completion) {
	if offset < 0 || offset > len(text) || view == nil || !utf8.ValidString(text) {
		return 0, nil
	}
	moduleAt, ok := completionContextAt(text, offset)
	if !ok {
		return 0, nil
	}
	start, items := completionsWithContext(view, text[:offset], moduleAt)
	if len(items) > 0 && offset < len(text) {
		next, _ := utf8.DecodeRuneInString(text[offset:])
		if identChar(next) || next == '\\' || (items[0].Kind == editor.CompletionModule && (start == 0 || text[offset] != text[start-1])) {
			return 0, nil
		}
	}
	return start, items
}

func completions(view *window.Inspection, before string) (int, []editor.Completion) {
	return completionsAt(view, before, len(before))
}

func completionsWithContext(view *window.Inspection, before string, moduleAt int) (int, []editor.Completion) {
	if view == nil || !utf8.ValidString(before) {
		return 0, nil
	}
	start := identStart(before)
	var out []editor.Completion
	seen := make(map[string]bool)
	add := func(label, detail string, k editor.CompletionKind) {
		if label == "" || !strings.HasPrefix(label, before[start:]) || seen[label] || len(out) >= 50 {
			return
		}
		seen[label] = true
		out = append(out, editor.Completion{Label: label, Detail: detail, Kind: k})
	}
	if moduleAt != 0 {
		start = moduleAt
		for _, module := range view.Modules {
			if !strings.ContainsAny(module, "\"'\r\n\\\u2028\u2029") {
				add(module, "模块", editor.CompletionModule)
			}
		}
		return start, out
	}
	if start > 0 && before[start-1] == '.' {
		name, v, found := receiver(view, before[:start-1])
		if found {
			switch obj := v.(type) {
			case map[string]any:
				for _, k := range slices.Sorted(maps.Keys(obj)) {
					if identifier(k) {
						add(k, kind(obj[k]), editor.CompletionField)
					}
				}
			case []any:
				add("length", "number", editor.CompletionField)
				for _, method := range []string{"at", "every", "filter", "find", "forEach", "includes", "join", "map", "reduce", "slice", "some", "sort"} {
					add(method, "Array", editor.CompletionMethod)
				}
			case string:
				add("length", "number", editor.CompletionField)
			}
		} else if name != "" {
			for _, m := range view.Members[name] {
				if identifier(m.Name) {
					add(m.Name, m.Description, editor.CompletionMethod)
				}
			}
		}
	} else {
		if !rootBoundary(before[:start]) {
			return 0, nil
		}
		for _, v := range view.Variables {
			if identifier(v.Name) {
				add(v.Name, v.Type, editor.CompletionVariable)
			}
		}
		if view.AutoUnderscore {
			add("_", "上一次结果", editor.CompletionVariable)
		}
		for _, result := range view.Results {
			add(result.Name, "窗口结果", editor.CompletionVariable)
		}
		for _, m := range view.Members[""] {
			if identifier(m.Name) {
				add(m.Name, m.Description, editor.CompletionFunction)
			}
		}
	}
	return start, out
}

// Some details and array methods are synthesized locally. Validate the
// final spelling, including its receiver, before populating the menu.
func displayCandidates(prefix string, items []editor.Completion, redact func(string) string) []editor.Completion {
	if redact == nil || len(items) == 0 {
		return items
	}
	// Bound only the relevant operand. Text from earlier statements
	// must not disable completion in a long multi-line draft.
	if at := strings.LastIndexAny(prefix, " \t\r\n;=,(){}"); at >= 0 {
		prefix = prefix[at+1:]
	}
	if len(prefix) > 2048 {
		return nil
	}
	out := items[:0]
	for _, item := range items {
		full := prefix + item.Label
		if redact(item.Label) != item.Label || redact(full) != full {
			continue
		}
		if redact(item.Detail) != item.Detail {
			item.Detail = ""
		}
		out = append(out, item)
	}
	return out
}

func (p *sheet) matches(view *snapshot) bool {
	if view == nil || p.ended.Peek() || p.run.Peek() != nil || !p.live.Peek() || p.snapshot.Peek() != view {
		return false
	}
	return view.Current(p.win)
}

// hookCompletion returns a pre-key filter so the editor keeps Enter and
// arrow keys while choosing a candidate. Ctrl+Enter still explicitly runs.
func (a *workspace) hookCompletion(p *sheet, st *editor.State) func(editor.InputEvent) (bool, bool) {
	var opened *editor.CompletionMenu
	var offered *snapshot
	var anchor int
	st.RenderCompletions = func(panel ui.Element, menu *editor.CompletionMenu) {
		opened = menu
		ui.Effect(func() {
			if p.snapshot.Get() != offered || a.current.Get() != p.id || p.run.Get() != nil || st.Composing() {
				if opened == menu {
					menu.Close()
					opened = nil
				}
			}
		})
		ui.OnCleanup(func() {
			if opened == menu {
				opened = nil
			}
		})
		// Render completion rows with a live snapshot guard on click so mouse
		// selection can never insert a stale candidate after HardInterrupt.
		renderGuardedCompletions(panel, menu, func() bool { return p.matches(offered) })
	}
	offer := func(explicit bool) bool {
		v := p.snapshot.Peek()
		if a.closed.Load() || p.ai.Peek() || a.current.Peek() != p.id || st.Buffer != p.draft || !p.matches(v) || st.Composing() || len(st.Selections()) != 1 || st.SelectedText() != "" {
			return false
		}
		text := st.Buffer.String()
		offset := st.Cursor()
		if offset < 0 || offset > len(text) {
			return false
		}
		if !explicit && (offset == 0 || strings.TrimSpace(text[strings.LastIndexByte(text[:offset], '\n')+1:offset]) == "") {
			return false
		}
		start, items := completionsAt(&v.Inspection, text, offset)
		items = displayCandidates(text[:start], items, p.redact)
		if len(items) == 0 {
			return false
		}
		anchor, offered = start, v
		st.ShowCompletions(start, items)
		return true
	}
	st.OnCompletion = func(req editor.CompletionRequest) {
		if st.Buffer.Version() != req.Version || st.Cursor() != req.Offset {
			return
		}
		if req.Explicit {
			offer(true)
			return
		}
		// Keep replacement anchor aligned on Unicode ID_Continue runes (e.g. middle dot / combining marks).
		if opened != nil {
			if !offer(true) {
				opened.Close()
				opened = nil
			}
		}
	}
	return func(ev editor.InputEvent) (bool, bool) {
		if opened != nil {
			bulkEdit := ev.Kind == editor.InputCommand ||
				ev.Kind == editor.InputText && (utf8.RuneCountInString(ev.Text) != 1 || strings.IndexFunc(ev.Text, func(r rune) bool { return !identChar(r) }) >= 0) ||
				(ev.Kind == editor.InputKeyDown && ev.Mods&(ui.Cmd|ui.Alt) != 0) ||
				(ev.Mods&ui.Shift != 0 && (ev.Key == ui.KeyInsert || ev.Key == ui.KeyUp || ev.Key == ui.KeyDown || ev.Key == ui.KeyLeft || ev.Key == ui.KeyRight))
			// The editor can retain a filtered list when Backspace deletes
			// its trigger. Close before edits cross the replacement anchor.
			lineBreak := ev.Key == ui.KeyEnter && ev.Mods == ui.Shift
			ctrlEnter := ev.Key == ui.KeyEnter && ev.Mods == ui.Cmd
			if lineBreak || bulkEdit || !p.matches(offered) || st.Cursor() < anchor || (ev.Key == ui.KeyBackspace && (st.Cursor() <= anchor || ev.Mods != 0)) || ev.Key == ui.KeyDelete {
				opened.Close()
				opened = nil
				if !lineBreak && !ctrlEnter && (ev.Key == ui.KeyEnter || ev.Key == ui.KeyTab) {
					return true, true
				}
			} else if ev.Mods == 0 {
				return false, true
			}
		}
		take := ev.Key == ui.KeyTab && ev.Mods == 0 && offer(false)
		return take, take
	}
}

func renderGuardedCompletions(panel ui.Element, m *editor.CompletionMenu, valid func() bool) {
	ct := m.Theme()
	font := m.Font()
	lh := m.LineHeight()
	panel.Style(s.Padding(4), s.MinWidth(240), s.MaxWidth(600))
	items := m.Items()
	sel := m.Selected()
	rowStyle := s.Of(
		s.Direction(s.Horizontal), s.Align(s.Center), s.Gap(8), s.Padding(1, 6), s.Radius(4), s.Height(lh+2),
		s.Checked(s.Background(s.Palette.Selection)),
	)
	ui.ScrollView().Style(s.MaxHeight(lh*9 + 18)).Children(func() {
		for i, it := range items {
			if i >= 50 {
				break
			}
			idx := i
			ui.Box().KeepFocus().Role(ui.RoleListItem).Label(it.Label).Checked(func() bool { return sel.Get() == idx }).
				OnClick(func() {
					if !valid() {
						m.Close()
						return
					}
					m.Choose(idx)
				}).Style(rowStyle).Children(func() {
				ui.Text(it.Kind.Icon()).Style(s.Font(font.Family), s.FontSize(font.Size-1), s.TextColor(ct.TokenColor(it.Kind.Token())), s.Width(16))
				ui.Text(it.Label).Style(s.Font(font.Family), s.FontSize(font.Size), s.TextColor(ct.Text), s.NoWrap(true))
				if it.Detail != "" {
					ui.Spacer()
					ui.Text(it.Detail).Style(s.Font(font.Family), s.FontSize(font.Size-1), s.TextColor(s.Palette.TextMuted), s.NoWrap(true))
				}
			})
		}
	})
}
