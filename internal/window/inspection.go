package window

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/mode"
)

// Inspection contains detached display data only. It never carries VM objects,
// host functions, registry entries or an evaluator into an editor callback.
type Inspection struct {
	VM        console.VMIdentity
	Variables []Variable
	Modules   []string
	Members   map[string][]Suggestion
	Partial   bool
}
type Variable struct {
	Name, Type, Unavailable string
	Const                   bool
	Value                   any
}
type Suggestion struct{ Name, Description string }

// Inspect reads the last idle VM without submitting a JS turn. The engine
// refuses accessors and proxies. Apply the host redactor to decoded strings
// and keys before exposing any part of a binding to an interactive view.
func (w *Window) Inspect() (Inspection, error) {
	if !w.submitMu.TryLock() {
		return Inspection{}, mode.ErrBusy
	}
	defer w.submitMu.Unlock()
	sid, gen, sess := w.publishedVM()
	if sess == nil || sess.Closed() || w.Closed() {
		return Inspection{}, mode.ErrClosed
	}
	var c windowCatalog
	if b := w.cfg.HostBridge; b != nil {
		b.mu.RLock()
		c = b.activeCatalog
		b.mu.RUnlock()
	} else {
		w.mu.RLock()
		c = w.activeCatalog
		w.mu.RUnlock()
	}
	vars, err := sess.InspectBindings(mode.SnapshotOptions{MaxVarBytes: 96 << 10, MaxTotalBytes: 512 << 10})
	if err != nil {
		return Inspection{}, err
	}
	result := Inspection{VM: console.VMIdentity{SessionID: sid, Generation: gen}, Members: make(map[string][]Suggestion)}
	for _, v := range vars {
		if len(result.Variables) >= 512 {
			result.Partial = true
			break
		}
		if len(v.Name) > 256 || !c.visibleText(v.Name) {
			result.Partial = true
			continue
		}
		slot := Variable{Name: v.Name, Type: v.TypeSummary, Const: v.IsConst, Unavailable: v.UnarchivedReason}
		if v.Restorable {
			if json.Unmarshal(v.ValueJSON, &slot.Value) != nil || !c.visibleValue(slot.Value) {
				slot.Value = nil
				slot.Unavailable = "hidden"
			}
		} else if slot.Unavailable == "" {
			slot.Unavailable = "unavailable"
		}
		result.Variables = append(result.Variables, slot)
	}
	slices.SortFunc(result.Variables, func(a, b Variable) int { return strings.Compare(a.Name, b.Name) })
	w.describe(&result, c)
	if id, g, current := w.publishedVM(); current != sess || id != sid || g != gen || sess.Closed() || w.Closed() {
		return Inspection{}, mode.ErrClosed
	}
	return result, nil
}

func (c windowCatalog) visibleText(text string) bool {
	return c.redact == nil || c.redact(text) == text
}
func (c windowCatalog) visibleValue(value any) bool {
	if c.redact == nil {
		return true
	}
	switch v := value.(type) {
	case string:
		return c.visibleText(v)
	case float64:
		return c.visibleText(strconv.FormatFloat(v, 'g', -1, 64))
	case map[string]any:
		for k, x := range v {
			if !c.visibleText(k) || !c.visibleValue(x) {
				return false
			}
		}
	case []any:
		for _, x := range v {
			if !c.visibleValue(x) {
				return false
			}
		}
	}
	return true
}

func (w *Window) describe(i *Inspection, c windowCatalog) {
	const maxMembers = 1024
	count := 0
	add := func(name, member, summary string) {
		if count >= maxMembers {
			i.Partial = true
			return
		}
		if member == "" || len(member) > 256 || !c.visibleText(member) {
			return
		}
		if len(summary) > 2048 || !c.visibleText(summary) {
			summary = ""
		}
		if len(summary) > 240 {
			summary = strings.ToValidUTF8(summary[:240], "") + "…"
		}
		if !utf8.ValidString(member) {
			return
		}
		i.Members[name] = append(i.Members[name], Suggestion{Name: member, Description: summary})
		count++
	}
	for _, item := range mode.Capabilities(nil) {
		if item.Source != "builtin" {
			continue
		}
		obj, key, ok := strings.Cut(item.Name, ".")
		if ok {
			add(obj, key, item.Summary)
		} else {
			add("", item.Name, item.Summary)
		}
	}
	add("", "session", "当前窗口")
	for _, key := range []string{"status", "history", "show", "set", "reset", "close", "archive", "restore", "save"} {
		if key == "save" && w.cfg.SaveFileFunc == nil {
			continue
		}
		if (key == "archive" || key == "restore") && w.cfg.HostSessionControl == nil {
			continue
		}
		desc, _ := windowSessionHelp(key)
		if key == "save" {
			desc = "await session.save(file)"
		}
		add("session", key, desc)
	}
	if w.doro != nil {
		add("", "doro", "当前 Agent")
		add("doro", "ask", "await doro.ask(question)")
		add("doro", "set", "doro.set({model})")
		for _, key := range []string{"status", "compact", "forget"} {
			add("doro", key, "doro."+key+"()")
		}
	}
	add("", "user", "当前用户")
	add("user", "ask", "await user.ask(question)")
	// Only already advertised modules may be looked up. Avoid loading
	// CommonJS, running Discover callbacks, or re-scanning a directory.
	seen := map[string]bool{}
	for _, m := range c.entries {
		if len(i.Modules) >= 256 {
			i.Partial = true
			break
		}
		if _, ok := mode.VisibleModuleID(m, c.redact); !ok {
			continue
		}
		if !seen[m.Name] {
			i.Modules = append(i.Modules, m.Name)
			seen[m.Name] = true
		}
		if m.Kind != "native" || c.registry == nil || !slices.Contains(c.native, m.Name) {
			continue
		}
		if !slices.Contains([]string{"fs", "exec", "$", "process", "coding", "readonly"}, m.Name) {
			continue
		}
		mod, ok := c.registry.LookupNative(m.Name)
		if !ok || mod == nil {
			continue
		}
		if len(w.cfg.Presets) > 0 {
			add("", m.Name, "require("+strconv.Quote(m.Name)+")")
		}
		names := make([]string, 0, len(mod.Exports))
		for k := range mod.Exports {
			names = append(names, k)
		}
		slices.Sort(names)
		for _, k := range names {
			fn, ok := mod.Exports[k].(*mode.HostFunc)
			if ok && fn != nil {
				add(m.Name, k, fn.Description())
				if (m.Name == "coding" || m.Name == "readonly") && (k == "glob" || k == "pwd" || k == "cd") {
					add("", k, fn.Description())
				}
			}
		}
	}
	slices.Sort(i.Modules)
}
