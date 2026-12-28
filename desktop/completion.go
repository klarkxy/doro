package main

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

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
			at := strings.Index(trimmed[start:], "//")
			if at < 0 {
				break
			}
			trimmed = strings.TrimSpace(trimmed[:start+at])
		}
	}
	return !strings.HasSuffix(trimmed, ".") && !strings.HasSuffix(trimmed, "*/")
}

// Reuse the editor's JS tokenizer, including its multiline comment/string
// state. Only complete a string in the first argument of a bare require.
func completionContext(before string) (moduleAt int, ok bool) {
	if len(before) > 256<<10 {
		return 0, false
	}
	lexer := editor.LanguageFor("prompt.js").Tokenizer
	var state uint64
	var tokens []editor.Token
	lineStart := 0
	continued := false
	for line := range strings.SplitSeq(before, "\n") {
		lineStart = len(before) - len(line)
		if continued && lineStart == strings.LastIndexByte(before, '\n')+1 {
			return 0, false
		}
		tokens, state = lexer.Tokenize(line, state, tokens[:0])
		continued = strings.HasSuffix(strings.TrimSuffix(line, "\r"), "\\") && (len(tokens) == 0 || tokens[len(tokens)-1].Kind != editor.TokenComment)
	}
	if len(tokens) == 0 {
		return 0, state == 0
	}
	switch tokens[len(tokens)-1].Kind {
	case editor.TokenComment, editor.TokenRegexp, editor.TokenEscape:
		return 0, false
	case editor.TokenString:
		quoteAt := lineStart
		if len(tokens) > 1 {
			quoteAt += tokens[len(tokens)-2].End
		}
		if quoteAt >= len(before) || (before[quoteAt] != '\'' && before[quoteAt] != '"') || strings.ContainsAny(before[quoteAt+1:], "\"'\r\n\\\u2028\u2029") {
			return 0, false
		}
		const call = "require("
		prefix, found := strings.CutSuffix(before[:quoteAt], call)
		if !found || !rootBoundary(prefix) {
			return 0, false
		}
		return quoteAt + 1, true
	}
	return 0, true
}

func completionsAt(view *window.Inspection, text string, offset int) (int, []editor.Completion) {
	if offset < 0 || offset > len(text) {
		return 0, nil
	}
	start, items := completions(view, text[:offset])
	if len(items) > 0 && offset < len(text) {
		next, _ := utf8.DecodeRuneInString(text[offset:])
		if identChar(next) || next == '\\' || (items[0].Kind == editor.CompletionModule && (start == 0 || text[offset] != text[start-1])) {
			return 0, nil
		}
	}
	return start, items
}

func completions(view *window.Inspection, before string) (int, []editor.Completion) {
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
	moduleAt, ok := completionContext(before)
	if !ok {
		return 0, nil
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
		editor.DefaultCompletions(panel, menu)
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
		if req.Explicit && st.Buffer.Version() == req.Version && st.Cursor() == req.Offset {
			offer(true)
		}
	}
	return func(ev editor.InputEvent) (bool, bool) {
		if opened != nil {
			bulkEdit := ev.Kind == editor.InputCommand || ev.Kind == editor.InputText && (utf8.RuneCountInString(ev.Text) != 1 || strings.IndexFunc(ev.Text, func(r rune) bool { return !identChar(r) }) >= 0) ||
				(ev.Mods&ui.Cmd != 0 && (ev.Key == ui.KeyC || ev.Key == ui.KeyK || ev.Key == ui.KeyV || ev.Key == ui.KeyX || ev.Key == ui.KeyZ || ev.Key == ui.KeyY)) ||
				(ev.Mods&ui.Shift != 0 && ev.Key == ui.KeyInsert)
			// The editor can retain a filtered list when Backspace deletes
			// its trigger. Close before edits cross the replacement anchor.
			lineBreak := ev.Key == ui.KeyEnter && ev.Mods == ui.Shift
			if lineBreak || bulkEdit || !p.matches(offered) || st.Cursor() < anchor || (ev.Key == ui.KeyBackspace && (st.Cursor() <= anchor || ev.Mods != 0)) || ev.Key == ui.KeyDelete {
				opened.Close()
				opened = nil
				if !lineBreak && (ev.Key == ui.KeyEnter || ev.Key == ui.KeyTab) {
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
