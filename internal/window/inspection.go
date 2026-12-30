package window

import (
	"context"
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
	VM             console.VMIdentity
	physicalID     string
	Variables      []Variable
	Modules        []string
	Members        map[string][]Suggestion
	Results        []ResultReference
	AutoUnderscore bool
	Partial        bool
}
type Variable struct {
	Name, Type, Unavailable string
	Const                   bool
	Value, Sample           any
}
type Suggestion struct{ Name, Description string }
type ResultReference struct {
	Name, Description string
	Turn              int64
}

// Current checks the physical VM as well as the host's logical identity.
func (i *Inspection) Current(w *Window) bool {
	sid, gen, sess := w.publishedVM()
	return sess != nil && !w.Closed() && !sess.Closed() && sess.ID() == i.physicalID && sid == i.VM.SessionID && gen == i.VM.Generation
}

func (w *Window) inspectionCatalog() windowCatalog {
	if b := w.cfg.HostBridge; b != nil {
		b.mu.RLock()
		defer b.mu.RUnlock()
		return b.activeCatalog
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.activeCatalog
}

// DisplayRedactor freezes the executing VM's policy for later formatting on
// the UI thread, including folded output and historical representations.
func (w *Window) DisplayRedactor() func(string) string { return w.inspectionCatalog().redact }

// Inspect reads an idle VM without submitting a JS turn. The engine refuses
// accessors and proxies. Filter decoded strings, keys and all numeric display
// forms before exposing any part of a binding to an interactive view.
func (w *Window) Inspect(ctx context.Context) (Inspection, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !w.submitMu.TryLock() {
		return Inspection{}, mode.ErrBusy
	}
	defer w.submitMu.Unlock()
	sid, gen, sess := w.publishedVM()
	if sess == nil || sess.Closed() || w.Closed() {
		return Inspection{}, mode.ErrClosed
	}
	c := w.inspectionCatalog()
	live, err := sess.InspectLive(ctx, mode.SnapshotOptions{MaxVarBytes: 96 << 10, MaxTotalBytes: 512 << 10})
	if err != nil {
		return Inspection{}, err
	}
	result := Inspection{VM: console.VMIdentity{SessionID: sid, Generation: gen}, physicalID: sess.ID(), Members: make(map[string][]Suggestion), Partial: live.Partial, AutoUnderscore: live.AutoUnderscore && c.visibleText("_")}
	for _, v := range live.Bindings {
		if err := ctx.Err(); err != nil {
			return Inspection{}, err
		}
		if len(v.Name) > 256 || !c.visibleText(v.Name) {
			result.Partial = true
			continue
		}
		slot := Variable{Name: v.Name, Type: v.TypeSummary, Const: v.IsConst, Unavailable: v.UnarchivedReason}
		if !c.visibleText(slot.Type) {
			slot.Type = ""
		}
		raw := v.ValueJSON
		if !v.Restorable {
			raw = live.Previews[v.Name]
			if slot.Unavailable == "" || !c.visibleText(slot.Unavailable) {
				slot.Unavailable = "unavailable"
			}
		}
		if len(raw) > 0 {
			var value any
			if !c.visibleText(string(raw)) || json.Unmarshal(raw, &value) != nil || !c.visibleValue(v.Name, value) {
				slot.Unavailable = "hidden"
			} else if v.Restorable {
				slot.Value = value
			} else {
				slot.Sample = value
			}
		}
		result.Variables = append(result.Variables, slot)
	}
	slices.SortFunc(result.Variables, func(a, b Variable) int { return strings.Compare(a.Name, b.Name) })
	results := w.record.liveResults(sess.ID(), live.History)
	for _, item := range results {
		if !c.visibleText(item.Name) {
			continue
		}
		if len(item.Description) > 8192 || !c.visibleText(item.Description) {
			item.Description = ""
		} else {
			line, _, _ := strings.Cut(item.Description, "\n")
			if len(line) > 240 {
				line = strings.ToValidUTF8(line[:240], "") + "…"
			}
			if c.visibleText(line) {
				item.Description = strings.Clone(line)
			} else {
				item.Description = ""
			}
		}
		result.Results = append(result.Results, item)
	}
	w.describe(&result, c, live)
	if err := ctx.Err(); err != nil {
		return Inspection{}, err
	}
	if !result.Current(w) {
		return Inspection{}, mode.ErrClosed
	}
	return result, nil
}

// Join the VM's live names with the shared record, never with rendered rows.
// In particular, a streamed answer has a binding even when its duplicate
// result row is suppressed. Its outer turn was reserved before tool calls.
func (p *PublicRecord) liveResults(vmID string, history []string) []ResultReference {
	p.mu.RLock()
	defer p.mu.RUnlock()
	lines := make(map[string]ResultReference, len(p.recent))
	for _, ref := range p.recent {
		if ref.vmID != vmID {
			continue
		}
		t := p.turns[p.bySeq[ref.seq]]
		line := strings.ReplaceAll(t.FoldedResult, "\x1b", "\\x1b")
		name := "_" + strconv.FormatInt(t.VMSeq, 10)
		lines[name] = ResultReference{Name: name, Description: line, Turn: t.TurnSeq}
	}
	var out []ResultReference
	for i := len(history) - 1; i >= 0; i-- {
		if line, ok := lines[history[i]]; ok {
			out = append(out, line)
		}
	}
	return out
}

func (c windowCatalog) visibleText(text string) bool {
	return c.redact == nil || c.redact(text) == text
}
func (c windowCatalog) visibleValue(path string, value any) bool {
	if c.redact == nil {
		return true
	}
	if len(path) > 2048 || !c.visibleText(path) {
		return false
	}
	switch v := value.(type) {
	case string:
		return c.visibleText(v) && c.visibleText(strconv.Quote(v))
	case float64:
		// JSON and CrychicUI's JSONTree use different exponent thresholds.
		encoded, err := json.Marshal(v)
		return err == nil && c.visibleText(string(encoded)) && c.visibleText(strconv.FormatFloat(v, 'f', -1, 64)) && c.visibleText(strconv.FormatFloat(v, 'g', -1, 64))
	case map[string]any:
		if !c.visibleText(strconv.Itoa(len(v))) {
			return false
		}
		for k, x := range v {
			if !c.visibleText(k) || !c.visibleText(strconv.Quote(k)) || !c.visibleValue(path+"."+k, x) {
				return false
			}
		}
	case []any:
		if !c.visibleText(strconv.Itoa(len(v))) {
			return false
		}
		for j, x := range v {
			if !c.visibleValue(path+"["+strconv.Itoa(j)+"]", x) {
				return false
			}
		}
	}
	return true
}

func (w *Window) describe(i *Inspection, c windowCatalog, live mode.LiveSnapshot) {
	globals := live.Globals
	const maxMembers = 1024
	count := 0
	add := func(name, member, summary string) {
		if count >= maxMembers {
			i.Partial = true
			return
		}
		if member == "" || len(member) > 256 || !utf8.ValidString(member) || !c.visibleText(member) {
			return
		}
		if name != "" && (!c.visibleText(name) || !c.visibleText(name+"."+member)) {
			return
		}
		if len(summary) > 2048 || !c.visibleText(summary) {
			summary = ""
		}
		if len(summary) > 240 {
			summary = strings.ToValidUTF8(summary[:240], "") + "…"
		}
		i.Members[name] = append(i.Members[name], Suggestion{Name: member, Description: summary})
		count++
	}
	for _, item := range mode.Capabilities(nil) {
		if item.Source != "builtin" {
			continue
		}
		if _, ok := mode.VisibleCapabilityID(item.Module, item.Operation, c.redact); !ok {
			continue
		}
		obj, key, dotted := strings.Cut(item.Name, ".")
		methods, exists := globals[obj]
		if !exists {
			continue
		}
		if !dotted {
			add("", item.Name, item.Summary)
			continue
		}
		if _, ok := mode.VisibleCapabilityID("", mode.Operation{Source: "builtin", Name: obj, Status: "available"}, c.redact); ok && slices.Contains(methods, key) {
			add(obj, key, item.Summary)
		}
	}

	// Window bootstrap defines these frozen, non-configurable facades.
	// Rely on live own descriptors captured in live.Globals so late-attached
	// HostBridge VMs or deleted properties are reflected accurately.
	host := func(obj, key, summary string) {
		if _, ok := mode.VisibleCapabilityID(obj, mode.Operation{Source: "function", Name: key}, c.redact); ok {
			add(obj, key, summary)
		}
	}
	if sessionMethods, attached := globals["session"]; attached {
		add("", "session", "当前窗口")
		sessionHasDiff := slices.Contains(sessionMethods, "diff") || (len(sessionMethods) > 0 && w.hasFSCapability())
		sessionHasUndo := slices.Contains(sessionMethods, "undo") || (len(sessionMethods) > 0 && w.canUndo())
		if b := w.cfg.HostBridge; b != nil {
			b.mu.RLock()
			bootstrapped := b.bootstrappedSess != nil
			mountedUndo := b.mountedHasUndo
			b.mu.RUnlock()
			if !bootstrapped {
				sessionHasDiff = slices.Contains(sessionMethods, "diff")
				sessionHasUndo = slices.Contains(sessionMethods, "undo")
			} else {
				sessionHasUndo = slices.Contains(sessionMethods, "undo") || (len(sessionMethods) > 0 && mountedUndo)
			}
		}
		for _, key := range []string{"status", "history", "show", "set", "reset", "close", "archive", "restore", "save", "diff", "undo"} {
			if key == "save" && w.cfg.SaveFileFunc == nil {
				continue
			}
			if (key == "archive" || key == "restore") && w.cfg.HostSessionControl == nil {
				continue
			}
			switch key {
			case "diff":
				if !sessionHasDiff {
					continue
				}
			case "undo":
				if !sessionHasUndo {
					continue
				}
			default:
				if !slices.Contains(sessionMethods, key) {
					continue
				}
			}
			desc, _ := windowSessionHelp(key)
			if key == "save" {
				desc = "await session.save(file)"
			}
			host("session", key, desc)
		}
	}
	if doroMethods, attached := globals["doro"]; w.doro != nil && attached {
		add("", "doro", "当前 Agent")
		if slices.Contains(doroMethods, "name") {
			host("doro", "name", "string")
		}
		for _, pair := range [][2]string{
			{"ask", "await doro.ask(question)"},
			{"set", "doro.set({model})"},
			{"status", "doro.status()"},
			{"compact", "doro.compact()"},
			{"forget", "doro.forget()"},
		} {
			if slices.Contains(doroMethods, pair[0]) {
				host("doro", pair[0], pair[1])
			}
		}
	}
	if userMethods, attached := globals["user"]; attached {
		add("", "user", "当前用户")
		if slices.Contains(userMethods, "name") {
			host("user", "name", "string")
		}
		if slices.Contains(userMethods, "status") {
			host("user", "status", "user.status()")
		}
		if slices.Contains(userMethods, "ask") {
			host("user", "ask", "await user.ask(question, opts?)")
		}
	}

	// Only advertised modules and still-bound startup identities qualify.
	// Never load CommonJS, execute Discover or scan a package directory.
	seen := map[string]bool{}
	seenGlobalShortcuts := map[string]bool{}
	for _, m := range c.entries {
		if len(i.Modules) >= 256 {
			i.Partial = true
			break
		}
		if live.Modules[m.Name] != m.Kind || seen[m.Name] {
			continue
		}
		seen[m.Name] = true
		if _, mounted := globals["require"]; mounted && c.visibleText("require") {
			i.Modules = append(i.Modules, m.Name)
		}
		// Surface live global shortcuts (glob from fs; cd/pwd from workspace) even if module globals are absent or replaced.
		if m.Kind == "native" && slices.Contains(c.native, m.Name) {
			var shortcuts []string
			switch m.Name {
			case "fs":
				shortcuts = []string{"glob"}
			case "workspace":
				shortcuts = []string{"cd", "pwd"}
			}
			for _, k := range shortcuts {
				if seenGlobalShortcuts[k] {
					continue
				}
				if _, mounted := globals[k]; mounted {
					desc := live.Signatures[m.Name][k]
					if desc == "" {
						desc = k + "()"
					}
					if c.visibleText(k) {
						if _, ok := mode.VisibleCapabilityID(m.Name, mode.Operation{Source: "function", Name: k}, c.redact); ok {
							add("", k, desc)
							seenGlobalShortcuts[k] = true
						}
					}
				}
			}
		}
		methods, bound := globals[m.Name]
		if !bound {
			continue
		}
		if m.Kind == "package" {
			if m.Name != "$" && m.Name != "process" {
				continue
			}
			add("", m.Name, "require("+strconv.Quote(m.Name)+")")
			for _, k := range methods {
				desc := ""
				if sig, ok := live.Signatures[m.Name][k]; ok && sig != "" {
					desc = sig
				} else if m.Help != nil {
					desc = m.Help.Members[k]
				}
				if desc == "" && m.Name == "process" {
					switch k {
					case "cwd":
						desc = "process.cwd() -> string"
					case "exit":
						desc = "process.exit(code?)"
					}
				}
				if desc != "" {
					host(m.Name, k, desc)
				}
			}
			continue
		}
		if m.Kind != "native" || c.registry == nil || !slices.Contains(c.native, m.Name) {
			continue
		}
		if !slices.Contains([]string{"fs", "exec", "workspace"}, m.Name) {
			continue
		}
		add("", m.Name, "require("+strconv.Quote(m.Name)+")")
		for _, k := range methods {
			desc, ok := live.Signatures[m.Name][k]
			if !ok || !c.visibleText(m.Name+"."+k) {
				continue
			}
			if _, ok := mode.VisibleCapabilityID(m.Name, mode.Operation{Source: "function", Name: k}, c.redact); !ok {
				continue
			}
			add(m.Name, k, desc)
		}
	}
	slices.Sort(i.Modules)
}
