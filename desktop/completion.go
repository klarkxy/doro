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
func identChar(r rune) bool {
	return r == '_' || r == '$' || unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.Mn, r)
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
	return s != "" && (r == '$' || r == '_' || unicode.IsLetter(r)) && identStart(s) == 0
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

func completions(view *window.Inspection, before string, results []string) (int, []editor.Completion) {
	if view == nil || !utf8.ValidString(before) {
		return 0, nil
	}
	start := identStart(before)
	var out []editor.Completion
	seen := make(map[string]bool)
	add := func(label, detail string, k editor.CompletionKind) {
		if label == "" || !strings.HasPrefix(label, before[start:]) || seen[label] || len(out) >= 128 {
			return
		}
		seen[label] = true
		out = append(out, editor.Completion{Label: label, Detail: detail, Kind: k})
	}
	// A module name can contain slashes or dots. Replace just the quoted
	// prefix and never synthesize another statement.
	for _, quote := range []string{"\"", "'"} {
		prefix := "require(" + quote
		if index := strings.LastIndex(before, prefix); index >= 0 {
			offset := index + len(prefix)
			if !strings.ContainsAny(before[offset:], "\"'\n\r\\") {
				start = offset
				for _, module := range view.Modules {
					if !strings.ContainsAny(module, "\"'\r\n\\\u2028\u2029") {
						add(module, "模块", editor.CompletionModule)
					}
				}
				return start, out
			}
		}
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
		for _, v := range view.Variables {
			if identifier(v.Name) {
				add(v.Name, v.Type, editor.CompletionVariable)
			}
		}
		if len(results) > 0 {
			add("_", "上一次结果", editor.CompletionVariable)
		}
		for _, n := range results {
			add(n, "窗口结果", editor.CompletionVariable)
		}
		for _, m := range view.Members[""] {
			if identifier(m.Name) {
				add(m.Name, m.Description, editor.CompletionFunction)
			}
		}
	}
	return start, out
}

func (p *sheet) resultNames() []string {
	rs := p.rows.Peek()
	names := make([]string, 0, 24)
	for i := len(rs) - 1; i >= 0 && len(names) < 24 && i >= len(rs)-512; i-- {
		r := rs[i]
		if r.kind == "result" && r.generation > 0 && r.generation == p.generation.Peek() && p.live.Peek() && strings.HasPrefix(r.caption, "_") {
			names = append(names, r.caption)
		}
	}
	return names
}

func (p *sheet) matches(view *snapshot) bool {
	if view == nil || p.ended.Peek() || p.run.Peek() != nil || !p.live.Peek() || p.snapshot.Peek() != view {
		return false
	}
	id, ok := p.win.LiveVM()
	return ok && id == view.VM
}

// hookCompletion returns a pre-key filter so the editor keeps Enter and
// arrow keys while choosing a candidate. Ctrl+Enter still explicitly runs.
func (a *workspace) hookCompletion(p *sheet, st *editor.State) func(editor.InputEvent) (bool, bool) {
	var opened *editor.CompletionMenu
	st.RenderCompletions = func(panel ui.Element, menu *editor.CompletionMenu) {
		opened = menu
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
		start, items := completions(&v.Inspection, text[:offset], p.resultNames())
		if len(items) == 0 {
			return false
		}
		st.ShowCompletions(start, items)
		return true
	}
	st.OnCompletion = func(req editor.CompletionRequest) {
		if req.Explicit && st.Buffer.Version() == req.Version && st.Cursor() == req.Offset {
			offer(true)
		}
	}
	return func(ev editor.InputEvent) (bool, bool) {
		if opened != nil && ev.Mods == 0 {
			return false, true
		}
		take := ev.Key == ui.KeyTab && ev.Mods == 0 && offer(false)
		return take, take
	}
}
