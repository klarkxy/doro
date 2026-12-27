package engine

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/dop251/goja"
	"github.com/klarkxy/doro/mode/internal/modules"
)

// --- help() implementation ---

func (r *Runtime) formatGlobalHelp(vm *goja.Runtime) string {
	var b strings.Builder
	partial := false
	b.WriteString("Window Help:\n  help.search(query, offset?, cursor?) finds capabilities by task. Use help(match.id) for details.\n")
	b.WriteString("  Use help(name) for a module overview and help(fn) for usage, options and limits.\n")

	// Reserve room for the builtins and the other sections. Counting all
	// omitted entries would defeat the lazy, visibility-filtered iterator.
	b.WriteString("\nModules (load with require(\"<name>\")):\n")
	count := 0
	for info, nm := range r.modLoader.visibleModules {
		if count == maxHelpItems || b.Len() >= maxHelpBytes/2 {
			b.WriteString("  ... more modules. Use require.available() for names or help.search(query) to browse.\n")
			partial = true
			break
		}
		count++
		status := ""
		if state := r.modLoader.availableStatus(info); state != "" {
			status = " [" + state + "]"
		}
		line := fmt.Sprintf("  - %s (%s)%s", info.Name, info.Kind, status)
		if info.Description != "" {
			line += ": " + r.moduleSummary(info)
		}
		if nm != nil && len(nm.Exports) > 0 {
			if len(nm.Exports) > maxCatalogItems {
				line += " [large export table, search by exact member name]"
			} else {
				keys := r.publicExportNames(nm)
				if len(keys) > 12 {
					keys = append(keys[:12], fmt.Sprintf("...+%d", len(keys)-12))
				}
				line += " [" + strings.Join(keys, ", ") + "]"
			}
		}
		b.WriteString(overviewText(line) + "\n")
	}
	if count == 0 {
		b.WriteString("  (none registered)\n")
	}

	// 2. Unavailable capabilities
	if len(r.unavailableCapsList) > 0 {
		b.WriteString("\nUnavailable capabilities:\n")
		for i, uc := range r.unavailableCapsList {
			if i == maxHelpItems || b.Len() >= 3*maxHelpBytes/4 {
				fmt.Fprintf(&b, "  ... (%d more unavailable). Check help(name).\n", len(r.unavailableCapsList)-i)
				partial = true
				break
			}
			line := fmt.Sprintf("  - %s: unavailable (%s)", r.helpText(uc.Name), r.helpText(uc.Reason))
			b.WriteString(overviewText(line) + "\n")
		}
	}

	// 3. Builtins
	b.WriteString("\nBuiltins:\n")
	b.WriteString("  - help([x]): inspect window overview, module, function, or value\n")
	b.WriteString("  - dir([x]): list visible window symbols or own property names of x\n")
	b.WriteString("  - sleep(ms): async Promise delay honoring soft-interrupt cancellation\n")
	b.WriteString("  - exit([code]): stop current turn and signal exit to host frontend\n")
	b.WriteString("  - require(name) loads a module. require.available() lists visible names. require.list() lists loaded IDs.\n")
	b.WriteString("  - " + defaultWindowBuiltins["require.resolve"] + "\n")
	b.WriteString("  - require.reload(name): replace one loaded local module in this window on success, keeping old references\n")
	b.WriteString("  - _, _error, _n: last result, last error, and turn n result history\n")

	// 4. User top-level globals & history
	if names := r.helpGlobals(vm); len(names) != 0 {
		b.WriteString("\nHost globals (inspect with help(value)): " + strings.Join(names, ", ") + "\n")
	}
	if slots, err := r.listSlotsOnLoop(vm); err == nil && len(slots) > 0 {
		b.WriteString("\nGlobals:\n")
		limit := min(len(slots), maxHelpItems)
		for i := range limit {
			s := slots[i]
			kind := "let"
			if s.isConst {
				kind = "const"
			}
			if b.Len() >= maxHelpBytes {
				break
			}
			fmt.Fprintf(&b, "  - %s (%s %s)\n", overviewText(s.name), kind, r.safeTypeSummary(vm, s.value))
		}
		if len(slots) > limit {
			b.WriteString(fmt.Sprintf("  ... (%d more globals). Try dir().\n", len(slots)-limit))
		}
	}

	hist := r.listHistoryVarsOnLoop()
	if len(hist) > 0 {
		if len(hist) > 16 {
			hist = hist[len(hist)-16:]
		}
		b.WriteString("\nHistory vars: " + strings.Join(hist, ", ") + "\n")
	}

	if partial {
		b.WriteString("[help truncated]")
	}
	return boundedHelp(strings.TrimRight(b.String(), "\n"), "Try dir() or help.search(query).")
}

// Clip only after redaction, never in the middle of a UTF-8 character.
func overviewText(text string) string {
	if len(text) > modules.MaxSummaryBytes {
		return trimToUTF8Bytes(text, modules.MaxSummaryBytes-len("…")) + "…"
	}
	return text
}

func (r *Runtime) formatValueHelp(vm *goja.Runtime, v goja.Value) string {
	if v == nil || goja.IsUndefined(v) {
		return "undefined"
	}
	if goja.IsNull(v) {
		return "null"
	}
	if js, ok := v.(goja.String); ok {
		text, fits := fitJSString(js, r.importedStringType(vm), maxHelpBytes)
		if !fits {
			return "Long string (preview omitted). Inspect a slice or use help(name) with a shorter name."
		}
		if hasLoneSurrogate(js, text) {
			return "String contains an unpaired surrogate. Use a valid name or ID."
		}
		name := strings.TrimSpace(text)
		if detail, found := r.describeCapability(js, text); found {
			return detail
		}
		if reason, ok := r.unavailableCaps[name]; ok {
			return boundedHelp(fmt.Sprintf("%s: unavailable — %s", r.helpText(name), r.helpText(reason)), "Try help.search(query) for alternatives.")
		}
		info, nm, visible := r.modLoader.catalogModule(name)
		// A plain static registry may load a subpath or a file outside its
		// startup listing. An exact top-level binding can still be inspected.
		// Never supplement an overlay's more restrictive public snapshot.
		if _, direct := r.modLoader.reg.(*modules.StaticRegistry); direct &&
			!visible && r.publicName(name) && !strings.Contains(name, ":") && modules.ValidCatalogName(name) && r.modLoader.resolvedPackage(name) {
			info = modules.ModuleInfo{Name: name, Kind: "package"}
			visible = true
		}
		if visible {
			if nm != nil {
				return r.formatNativeModuleSpecHelp(info, nm)
			}
			if info.Help != nil {
				status := r.modLoader.availableStatus(info)
				if status == "" {
					status = "not yet loaded"
				}
				return joinHelp(fmt.Sprintf("module %q (package, %s): %s", name, status, r.moduleSummary(info)), r.helpText(info.Help.Detail))
			}
			if mod, ok := r.modLoader.lookupLoadedPackage(name); ok && mod.moduleObj != nil {
				exp := r.safeOwnPropDesc(vm, mod.moduleObj, "exports")
				switch {
				case exp.readErr != nil || !exp.exists:
					return fmt.Sprintf("module %q (package, loaded): [Unreadable]", name)
				case exp.isAccessor:
					return fmt.Sprintf("module %q (package, loaded): exports not inspected %s", name, exp.accessorLabel)
				}
				if obj, ok := exp.value.(*goja.Object); ok && !isJSProxy(obj) {
					info.Kind = "package, loaded"
					return r.formatLoadedModuleHelp(vm, obj, info)
				}
				return fmt.Sprintf("module %q (package, loaded): %s", name, r.safeTypeSummary(vm, exp.value))
			}
			return fmt.Sprintf("module %q (%s, not yet loaded): load with require(%q)", name, info.Kind, name)
		}
		if obj := r.helpGlobal(vm, name); obj != nil {
			return r.formatLoadedModuleHelp(vm, obj, modules.ModuleInfo{Name: name, Kind: "global"})
		}
		preview := r.helpText(text)
		if len(preview) > 256 {
			return fmt.Sprintf("string(%d), preview: %s… Inspect a slice.", len(text), strconv.Quote(trimToUTF8Bytes(preview, 256)))
		}
		return fmt.Sprintf("string(%d): %s", len(text), strconv.Quote(preview))
	}

	obj, ok := v.(*goja.Object)
	if !ok {
		return boundedHelp(fmt.Sprintf("%s: %s", r.safeTypeSummary(vm, v), safeValueString(v)), "Inspect a smaller value.")
	}
	if isJSProxy(obj) {
		return "[Proxy (opaque, traps not invoked)] Use help(name) for a known module."
	}
	if doc, ok := r.lookupHostDoc(obj); ok {
		return joinHelp(r.formatHostDoc(doc), r.helpText(doc.Detail))
	}
	if mdoc, ok := r.modDocs[obj]; ok {
		if mdoc.Global && (!r.publicName(mdoc.Name) || !r.globalAttached(mdoc.Name)) {
			return "Host global is not attached."
		}
		if mdoc.Global {
			return r.formatLoadedModuleHelp(vm, obj, modules.ModuleInfo{Name: mdoc.Name, Kind: "global"})
		}
		if info, mod, visible := r.modLoader.catalogModule(mdoc.Name); visible && mod != nil {
			return r.formatLoadedModuleHelp(vm, obj, info)
		}
		return "Module not listed in this window."
	}

	// Generic bounded trap-free & getter-free inspection.
	var b strings.Builder
	visiting := make(map[*goja.Object]struct{})
	r.writeSafeInspect(vm, &b, v, 0, visiting)
	return boundedHelp(b.String(), "Use dir(value) or inspect a smaller value.")
}

// Keep long usage notes out of module lists and recursive value previews.
func joinHelp(summary, detail string) string {
	if detail != "" {
		summary += "\n" + trimToUTF8Bytes(detail, maxHelpBytes)
	}
	return boundedHelp(summary, "Use help(name) for a module overview.")
}

func boundedHelp(text, hint string) string {
	if len(text) <= maxHelpBytes {
		return text
	}
	suffix := "\n" + hint + "\n[help truncated]"
	return trimToUTF8Bytes(text, maxHelpBytes-len(suffix)) + suffix
}

func (r *Runtime) hostDescription(doc hostDoc) string {
	if doc.packageInfo != nil {
		return r.moduleSummary(*doc.packageInfo)
	}
	return r.helpText(doc.Description)
}

func (r *Runtime) formatHostDoc(doc hostDoc) string {
	doc.Name = r.helpText(doc.Name)
	doc.Description = r.hostDescription(doc)
	mode := "async"
	if doc.Sync {
		mode = "sync"
	}
	if doc.Builtin {
		if doc.Description != "" {
			return fmt.Sprintf("%s: %s", doc.Name, doc.Description)
		}
		return doc.Name
	}
	if doc.Description != "" {
		return fmt.Sprintf("%s (%s): %s", doc.Name, mode, doc.Description)
	}
	return fmt.Sprintf("%s (%s)", doc.Name, mode)
}

func hostFunction(value any) *HostFunc {
	switch fn := value.(type) {
	case *HostFunc:
		return fn
	case HostFunc:
		return &fn
	}
	return nil
}

func (r *Runtime) formatNativeModuleSpecHelp(info modules.ModuleInfo, nm *modules.NativeModule) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("module %q (native)", info.Name))
	if info.Description != "" {
		b.WriteString(": " + r.helpText(info.Description))
	}
	b.WriteString("\n")
	if len(nm.Exports) > maxCatalogItems {
		return joinHelp(b.String(), "Large export table. Use help.search(query) with an exact member name.")
	}
	keys := r.publicExportNames(nm)
	limit := min(len(keys), maxHelpItems)
	for i := range limit {
		if b.Len() >= maxHelpBytes {
			break
		}
		k := keys[i]
		val := nm.Exports[k]
		if hf := hostFunction(val); hf != nil {
			mode := "async"
			if hf.IsSync() {
				mode = "sync"
			}
			if hf.Description() != "" {
				b.WriteString(fmt.Sprintf("  - %s (%s): %s\n", k, mode, r.helpText(hf.Description())))
			} else {
				b.WriteString(fmt.Sprintf("  - %s (%s)\n", k, mode))
			}
		} else {
			b.WriteString(fmt.Sprintf("  - %s (%T)\n", k, val))
		}
	}
	if len(keys) > limit {
		fmt.Fprintf(&b, "  ... (%d more exports). Use help.search(query) for member details.\n", len(keys)-limit)
	}
	return boundedHelp(strings.TrimRight(b.String(), "\n"), "Use help.search(query) for member details.")
}

func (r *Runtime) formatLoadedModuleHelp(vm *goja.Runtime, obj *goja.Object, mdoc modules.ModuleInfo) string {
	var b strings.Builder
	if mdoc.Kind == "global" {
		b.WriteString("global " + mdoc.Name)
	} else {
		b.WriteString(fmt.Sprintf("module %q (%s)", mdoc.Name, mdoc.Kind))
	}
	if mdoc.Description != "" {
		// A custom listing can supply a description without PackageHelp.
		// Leave room for the loaded exports even for unbounded host text.
		summary, cut := catalogText(mdoc.Description, modules.MaxSummaryBytes, r.redact)
		b.WriteString(": " + summary)
		if cut {
			b.WriteString("…")
		}
	}
	b.WriteString("\n")
	if obj == vm.GlobalObject() {
		return b.String() + "[globalThis]"
	}
	scope := r.getScope(r.loop.CurrentExecScope())
	raw, count, _ := r.safeOwnPropKeys(vm, obj, maxCatalogItems)
	names := raw[:0]
	for _, key := range raw {
		if scope.catalogCanceled() {
			return ""
		}
		if !hasLoneSurrogate(key.raw, key.name) && r.publicName(key.name) {
			names = append(names, key)
		}
	}
	total := len(names)
	names = names[:min(total, maxHelpItems)]
	slices.SortStableFunc(names, func(a, b ownPropKey) int { return strings.Compare(a.name, b.name) })
	for _, key := range names {
		k := key.name
		if scope.catalogCanceled() || b.Len() >= maxHelpBytes {
			break
		}
		info := r.safeOwnPropDescKey(obj, key.raw)
		if info.readErr != nil {
			b.WriteString(fmt.Sprintf("  - %s: [Unreadable]\n", k))
			continue
		}
		if !info.exists {
			continue
		}
		if info.isAccessor {
			b.WriteString(fmt.Sprintf("  - %s: %s\n", k, info.accessorLabel))
			continue
		}
		if childObj, ok := info.value.(*goja.Object); ok {
			if doc, hasDoc := r.lookupHostDoc(childObj); hasDoc {
				mode := "async"
				if doc.Sync {
					mode = "sync"
				}
				if description := r.hostDescription(doc); description != "" {
					b.WriteString(fmt.Sprintf("  - %s (%s): %s\n", k, mode, description))
				} else {
					b.WriteString(fmt.Sprintf("  - %s (%s)\n", k, mode))
				}
				continue
			}
		}
		b.WriteString(fmt.Sprintf("  - %s: %s\n", k, r.safeTypeSummary(vm, info.value)))
	}
	if count > len(raw) {
		// Visibility beyond the scan limit is unknown.
		b.WriteString("  [help truncated]\n")
	} else if total > len(names) {
		fmt.Fprintf(&b, "  ... (%d more exports). Try dir(value).\n", total-len(names))
	}
	return boundedHelp(strings.TrimRight(b.String(), "\n"), "Try dir(value) or help(fn).")
}

func (r *Runtime) writeSafeInspect(vm *goja.Runtime, b *strings.Builder, v goja.Value, depth int, visiting map[*goja.Object]struct{}) {
	if b.Len() >= maxHelpBytes {
		return
	}
	if v == nil || goja.IsUndefined(v) {
		b.WriteString("undefined")
		return
	}
	if goja.IsNull(v) {
		b.WriteString("null")
		return
	}
	if goja.IsBigInt(v) {
		b.WriteString(safeValueString(v) + "n")
		return
	}
	if sym, ok := v.(*goja.Symbol); ok {
		b.WriteString("Symbol(" + sym.String() + ")")
		return
	}
	if obj, ok := v.(*goja.Object); ok {
		if isJSProxy(obj) {
			b.WriteString("[Proxy]")
			return
		}
		// Inspecting lazy globals such as RegExp may assign through setters
		// installed on Object.prototype after the VM was initialized.
		if obj == vm.GlobalObject() {
			b.WriteString("[globalThis]")
			return
		}
		if doc, hasDoc := r.lookupHostDoc(obj); hasDoc {
			b.WriteString(r.formatHostDoc(doc))
			return
		}
		if _, isFn := goja.AssertFunction(obj); isFn {
			name := r.safeFuncName(vm, obj)
			if name != "" {
				b.WriteString("[Function: " + name + "]")
			} else {
				b.WriteString("[Function (anonymous)]")
			}
			return
		}
		if et := obj.ExportType(); et != nil && et.String() == "*goja.Promise" {
			b.WriteString("[Promise]")
			return
		}
		if _, seen := visiting[obj]; seen {
			b.WriteString("[Circular]")
			return
		}
		if depth >= maxHelpDepth {
			b.WriteString("[" + r.safeTypeSummary(vm, obj) + " — inspect with dir(value)]")
			return
		}

		visiting[obj] = struct{}{}
		defer delete(visiting, obj)

		cls := obj.ClassName()
		if cls == "Array" {
			rawLen, ok := r.safeArrayLength(vm, obj)
			if !ok {
				b.WriteString("[Array]")
				return
			}
			if rawLen == 0 {
				b.WriteString("[]")
				return
			}
			b.WriteString("[ ")
			limit := int(min(rawLen, int64(maxHelpItems)))
			for i := range limit {
				if b.Len() >= maxHelpBytes {
					break
				}
				if i > 0 {
					b.WriteString(", ")
				}
				info := r.safeOwnPropDesc(vm, obj, strconv.Itoa(i))
				if info.readErr != nil {
					b.WriteString("[Unreadable]")
					continue
				}
				if !info.exists {
					b.WriteString("<empty>")
					continue
				}
				if info.isAccessor {
					b.WriteString(info.accessorLabel)
					continue
				}
				r.writeSafeInspect(vm, b, info.value, depth+1, visiting)
			}
			if rawLen > int64(limit) {
				b.WriteString(fmt.Sprintf(", ... %d more items (inspect a slice)", rawLen-int64(limit)))
			}
			b.WriteString(" ]")
			return
		}

		names, total, ok := r.safeOwnPropKeys(vm, obj, maxHelpItems)
		if !ok {
			b.WriteString("[" + cls + "]")
			return
		}
		if total == 0 {
			if cls != "Object" {
				b.WriteString(cls + " {}")
			} else {
				b.WriteString("{}")
			}
			return
		}
		if cls != "Object" {
			b.WriteString(cls + " ")
		}
		b.WriteString("{ ")
		for i, k := range names {
			if b.Len() >= maxHelpBytes {
				break
			}
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(k.name + ": ")
			info := r.safeOwnPropDescKey(obj, k.raw)
			if info.readErr != nil {
				b.WriteString("[Unreadable]")
				continue
			}
			if !info.exists {
				b.WriteString("undefined")
				continue
			}
			if info.isAccessor {
				b.WriteString(info.accessorLabel)
				continue
			}
			r.writeSafeInspect(vm, b, info.value, depth+1, visiting)
		}
		if total > len(names) {
			if len(names) > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(b, "... %d more keys (try dir(value))", total-len(names))
		}
		b.WriteString(" }")
		return
	}
	if js, ok := v.(goja.String); ok {
		s := previewString(js, 128)
		if len(s) > 128 {
			s = trimToUTF8Bytes(s, 128) + "..."
		}
		b.WriteString(strconv.Quote(s))
		return
	}
	if goja.IsNumber(v) {
		b.WriteString(safeValueString(v))
		return
	}
	if bv, ok := v.Export().(bool); ok {
		if bv {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
		return
	}
	b.WriteString(safeValueString(v))
}

func (r *Runtime) safeTypeSummary(vm *goja.Runtime, v goja.Value) string {
	if v == nil || goja.IsUndefined(v) {
		return "undefined"
	}
	if goja.IsNull(v) {
		return "null"
	}
	if goja.IsBigInt(v) {
		return "bigint"
	}
	if _, ok := v.(*goja.Symbol); ok {
		return "symbol"
	}
	if obj, ok := v.(*goja.Object); ok {
		if isJSProxy(obj) {
			return "proxy"
		}
		if _, isFn := goja.AssertFunction(obj); isFn {
			if doc, hasDoc := r.lookupHostDoc(obj); hasDoc && !doc.Builtin {
				return "host_function"
			}
			return "function"
		}
		if et := obj.ExportType(); et != nil && et.String() == "*goja.Promise" {
			return "promise"
		}
		cls := obj.ClassName()
		switch cls {
		case "Array":
			if n, ok := r.safeArrayLength(vm, obj); ok {
				return fmt.Sprintf("array(%d)", n)
			}
			return "array"
		case "Object":
			// Pass limit=1 so we read total count without copying keys into Go.
			if _, total, ok := r.safeOwnPropKeys(vm, obj, 1); ok {
				return fmt.Sprintf("object(%d keys)", total)
			}
			return "object"
		default:
			return strings.ToLower(cls)
		}
	}
	if goja.IsString(v) {
		return "string"
	}
	if goja.IsNumber(v) {
		return "number"
	}
	if _, ok := v.Export().(bool); ok {
		return "boolean"
	}
	return "unknown"
}

// --- Actionable Misuse Hints ---

const (
	maxHintBytes = 384
	discoverHint = `use help.search("") to browse this window or require.available() for module names`
	esmHint      = ` (hint: ESM import/export syntax is not supported. For imports use CommonJS require("..."). For turn results use return or a final expression. To find modules, ` + discoverHint + `)`
)

func (r *Runtime) boundedHint(s string, limit int) string {
	if r.redact != nil {
		s = r.redact(s)
	}
	return trimToUTF8Bytes(s, limit)
}

func (r *Runtime) requireHint(spec string) string {
	for _, h := range r.misuseHints {
		if h.Member == "" && h.Module == spec && h.Message != "" {
			return r.boundedHint(h.Message, maxHintBytes)
		}
	}
	if reason, ok := r.unavailableCaps[spec]; ok {
		return "unavailable: " + r.boundedHint(reason, 192) + ". " + discoverHint
	}

	var candidates []string
	switch spec {
	case "node:fs", "fs/promises", "node:fs/promises":
		candidates = []string{"fs"}
	case "child_process", "node:child_process":
		candidates = []string{"exec"}
	case "http", "https", "node:http", "node:https", "node-fetch":
		candidates = []string{"net", "fetch"}
	case "node:process":
		candidates = []string{"process"}
	}
	for _, name := range candidates {
		if r.modLoader.visibleKind(name) != "" {
			return fmt.Sprintf(`use require(%q) and call help(%q) for available methods`, name, name)
		}
	}
	return discoverHint
}

func (r *Runtime) enrichRuntimeError(ev *EvalError) {
	if ev == nil || ev.Kind != ErrKindRuntime || ev.Message == "" || strings.Contains(ev.Message, "(hint:") {
		return
	}
	if hint := r.runtimeHint(ev.Message); hint != "" {
		ev.Message += " (hint: " + r.boundedHint(hint, maxHintBytes) + ")"
		ev.HintAdded = true
	}
}

// A diagnostic name alone need not identify a public export. Only link to a
// catalog entry when it is the same callable, including calls via a facade.
func (r *Runtime) argumentHint(fn *HostFunc, name string, obj *goja.Object) string {
	module, member, ok := strings.Cut(name, ".")
	visible, listed := false, false
	if ok && name == fn.Name() && len(name) <= 64 && utf8.ValidString(name) &&
		modules.ValidCatalogName(module) && !strings.Contains(module, ":") {
		visible, listed = r.modLoader.argumentTarget(module, member, fn)
	}
	// Input docs are evicted by JS function identity, even when a script
	// retains the closure or a later input wraps the same Go HostFunc.
	doc, documented := r.lookupHostDoc(obj)
	direct, candidate := !doc.Native, false
	if !listed && visible && doc.member == member && doc.exports != nil && r.modDocs[doc.exports].Name == module {
		direct = r.safeOwnPropDesc(r.loop.vm, doc.exports, member).value == obj
		_, static := r.modLoader.reg.(*modules.StaticRegistry)
		candidate = !direct && !static
	}
	if listed || candidate {
		quoted := jsStringLiteral("function:" + module + ":" + member)
		if len(quoted) <= 192 && (r.redact == nil || r.redact(quoted) == quoted) {
			if candidate {
				// A custom registry's catalog budget may be unknown. The ID
				// is the original export's, not a claim that it is indexed.
				return " (hint: if listed in the catalog, check arguments with help(" + quoted + "))"
			}
			return " (hint: check arguments with help(" + quoted + "))"
		}
	}
	if documented && direct && (doc.Description != "" || doc.Detail != "") {
		return " (hint: pass the called function to help() to inspect its arguments)"
	}
	return " (hint: use help() to inspect available operations)"
}

// A window can expose session controls as globals without advertising a
// CommonJS module. Ask its registry instead of probing user-owned JS values.
type globalSessionProvider interface {
	GlobalSessionControls() (history, archiveRestore bool)
}

// Snapshot reservations also cover noncanonical names such as _0 and _01.
func isResultReference(name string) bool {
	if len(name) < 2 || name[0] != '_' || name[1] < '1' || name[1] > '9' {
		return false
	}
	n, err := strconv.ParseInt(name[1:], 10, 64)
	return err == nil && n <= MaxSafeInteger
}

func (r *Runtime) historyHint(name string) string {
	hint := "This _n name is unavailable. Check help() for recent names."
	if name == r.lastResultRef && r.autoUnderscoreFn != nil {
		auto, err := safeCallCallable(r.autoUnderscoreFn, goja.Undefined())
		if err == nil && auto != nil && auto.ToBoolean() {
			hint = "The latest result may still be in _. Save it before checking help() for recent names."
		}
	}
	var history, restore bool
	if window, ok := r.modLoader.reg.(globalSessionProvider); ok {
		history, restore = window.GlobalSessionControls()
	} else {
		history = r.modLoader.visibleFunction("session", "history") != nil
		restore = r.modLoader.visibleFunction("session", "archive") != nil && r.modLoader.visibleFunction("session", "restore") != nil
		if history || restore {
			hint += ` Use the session module from require("session").`
		}
	}
	if history {
		hint += " Inspect turn summaries with await session.history()."
	}
	if restore {
		hint += " After an archive, check await session.archive() and use await session.restore(name) for a saved binding. This does not restore _n."
	}
	return hint
}

func (r *Runtime) runtimeHint(message string) string {
	switch message {
	case "ReferenceError: fs is not defined":
		return r.requireHint("node:fs")
	case "ReferenceError: exec is not defined":
		return r.requireHint("child_process")
	case "ReferenceError: process is not defined":
		return r.requireHint("node:process")
	}
	if ref, ok := strings.CutPrefix(message, "ReferenceError: "); ok {
		if name, ok := strings.CutSuffix(ref, " is not defined"); ok && isResultReference(name) {
			return r.historyHint(name)
		}
	}
	member := extractMissingMember(message)
	if member == "" {
		return ""
	}

	for _, h := range r.misuseHints {
		if h.Member == member && h.Message != "" && (h.Module == "" || r.modLoader.visibleKind(h.Module) != "") {
			return h.Message
		}
	}
	h, ok := defaultMemberHints[member]
	if !ok {
		switch member {
		case "write", "edit", "remove", "mkdir":
			return discoverHint
		}
		return ""
	}
	fn := r.modLoader.visibleFunction(h.module, h.method)
	if fn == nil {
		return discoverHint
	}
	method := h.module + "." + h.method
	await := "await "
	if fn.IsSync() {
		await = ""
	}
	hint := fmt.Sprintf(`%s.%s is not available; use %s%s(%s) after const %s = require(%q). See help(%s).`, h.module, member, await, method, h.args, h.module, h.module, method)
	switch member {
	case "readFileSync", "readFile":
		hint += " Use .content for text. If .truncated, continue with smaller startLine/endLine ranges."
	case "existsSync":
		hint += " Check the .exists field."
	}
	return hint
}

func extractMissingMember(msg string) string {
	// Goja emits exact TypeError formats:
	//   "TypeError: Object has no member 'readFileSync'"
	//   "TypeError: Property 'readFileSync' of object ... is not a function"
	//   "TypeError: fs.readFileSync is not a function"
	const prefix1 = "TypeError: Object has no member '"
	if strings.HasPrefix(msg, prefix1) && strings.HasSuffix(msg, "'") {
		cand := msg[len(prefix1) : len(msg)-1]
		if !strings.ContainsAny(cand, "' \t\n\r") && cand != "" {
			return cand
		}
	}
	const prefix2 = "TypeError: Property '"
	if strings.HasPrefix(msg, prefix2) && strings.HasSuffix(msg, " is not a function") {
		rest := msg[len(prefix2):]
		if end := strings.IndexByte(rest, '\''); end > 0 {
			return rest[:end]
		}
	}
	const suffix3 = " is not a function"
	if strings.HasPrefix(msg, "TypeError: ") && strings.HasSuffix(msg, suffix3) {
		expr := strings.TrimSpace(msg[len("TypeError: ") : len(msg)-len(suffix3)])
		if dot := strings.LastIndex(expr, "."); dot >= 0 && dot+1 < len(expr) {
			cand := expr[dot+1:]
			if !strings.ContainsAny(cand, " \t\n\r'\"") && isValidJSIdentifier(cand) {
				return cand
			}
		}
	}
	return ""
}
