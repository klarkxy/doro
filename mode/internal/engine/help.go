package engine

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/MoeForge/moejs"
	moejsengine "github.com/MoeForge/moejs/engine"
	"github.com/klarkxy/doro/mode/internal/modules"
)

// --- help() implementation ---

func (r *Runtime) formatGlobalHelp(vm *moejs.Runtime) string {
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

	// 2. Unavailable capabilities (never list a capability that is actually mounted)
	var activeUnavailable []UnavailableCapability
	for _, uc := range r.unavailableCapsList {
		if !r.isUnavailableCapShadowed(uc) {
			activeUnavailable = append(activeUnavailable, uc)
		}
	}
	if len(activeUnavailable) > 0 {
		b.WriteString("\nUnavailable capabilities:\n")
		for i, uc := range activeUnavailable {
			if i == maxHelpItems || b.Len() >= 3*maxHelpBytes/4 {
				fmt.Fprintf(&b, "  ... (%d more unavailable). Check help(name).\n", len(activeUnavailable)-i)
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

func (r *Runtime) isCatalogModuleVisible(name string) bool {
	if _, _, visible := r.modLoader.catalogModule(name); visible {
		return true
	}
	if _, direct := r.modLoader.reg.(*modules.StaticRegistry); direct &&
		r.publicName(name) && !strings.Contains(name, ":") && modules.ValidCatalogName(name) && r.modLoader.resolvedPackage(name) {
		return true
	}
	return false
}

// isUnavailableCapShadowed reports whether an unavailable-capability marker is
// overridden by an actually mounted module in this window (exact name match,
// or an explicit OwnerModule association such as "process.env" owned by an
// omitted built-in "process" when an external/local "process" is mounted).
// Independent dotted module names (e.g. "lib" vs "lib.v2") never shadow each
// other unless OwnerModule is explicitly set.
func (r *Runtime) isUnavailableCapShadowed(uc UnavailableCapability) bool {
	if r.isCatalogModuleVisible(uc.Name) {
		return true
	}
	if uc.OwnerModule != "" && r.isCatalogModuleVisible(uc.OwnerModule) {
		return true
	}
	return false
}

func (r *Runtime) formatValueHelp(vm *moejs.Runtime, v moejs.Value) string {
	if v.IsUndefined() || v.IsHole() {
		return "undefined"
	}
	if v.IsNull() {
		return "null"
	}
	if v.IsString() {
		js := v.AsString()
		text, fits := fitJSString(js, maxHelpBytes)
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
		info, nm, visible := r.modLoader.catalogModule(name)
		// A plain static registry may load a subpath or a file outside its
		// startup listing. An exact top-level binding can still be inspected.
		// Never supplement an overlay's more restrictive public snapshot.
		if _, direct := r.modLoader.reg.(*modules.StaticRegistry); direct &&
			!visible && r.publicName(name) && !strings.Contains(name, ":") && modules.ValidCatalogName(name) && r.modLoader.resolvedPackage(name) {
			info = modules.ModuleInfo{Name: name, Kind: "package"}
			if pkgHelp, entryID, ok := modules.LookupInMemorySourceHelp(r.modLoader.reg, name); ok && pkgHelp != nil {
				// LookupInMemorySourceHelp returns a detached PackageHelp clone
				// without internal entryID metadata; verify directly against the
				// loaded module's canonical ID and in-memory origin instead of
				// passing an identity-less clone to availableStatus.
				status := "startup snapshot only"
				if loadedMod, loaded := r.modLoader.lookupLoadedPackage(name); loaded && loadedMod != nil &&
					entryID != "" && loadedMod.id == entryID && loadedMod.origin == "" {
					status = "loaded"
				}
				summary := r.helpText(pkgHelp.Summary)
				if summary == "" {
					summary = fmt.Sprintf("load with require(%q)", name)
				}
				return joinHelp(fmt.Sprintf("module %q (package, %s): %s", name, status, summary), r.helpText(pkgHelp.Detail))
			}
			visible = true
		}
		if visible {
			return r.formatVisibleCatalogModuleHelp(vm, name, info, nm)
		}
		if detail, found := r.formatSubpathOrNodeHelp(vm, name); found {
			return detail
		}
		if obj := r.helpGlobal(vm, name); obj != nil {
			return r.formatLoadedModuleHelp(vm, obj, modules.ModuleInfo{Name: name, Kind: "global"})
		}
		if uc, ok := r.unavailableCaps[name]; ok && !r.isUnavailableCapShadowed(uc) {
			return boundedHelp(fmt.Sprintf("%s: unavailable — %s", r.helpText(name), r.helpText(uc.Reason)), "Try help.search(query) for alternatives.")
		}
		preview := r.helpText(text)
		if len(preview) > 256 {
			return fmt.Sprintf("string(%d), preview: %s… Inspect a slice.", len(text), strconv.Quote(trimToUTF8Bytes(preview, 256)))
		}
		return fmt.Sprintf("string(%d): %s", len(text), strconv.Quote(preview))
	}

	if !v.IsObject() {
		return boundedHelp(fmt.Sprintf("%s: %s", r.safeTypeSummary(vm, v), safeValueString(v)), "Inspect a smaller value.")
	}
	obj := v.AsObject()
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
	visiting := make(map[*moejs.Object]struct{})
	r.writeSafeInspect(vm, &b, v, 0, visiting)
	return boundedHelp(b.String(), "Use dir(value) or inspect a smaller value.")
}

func (r *Runtime) formatVisibleCatalogModuleHelp(vm *moejs.Runtime, displayName string, info modules.ModuleInfo, nm *modules.NativeModule) string {
	if nm != nil {
		return r.formatNativeModuleSpecHelp(info, nm)
	}
	if info.Help != nil {
		status := r.modLoader.availableStatus(info)
		if status == "" {
			status = "not yet loaded"
		}
		return joinHelp(fmt.Sprintf("module %q (package, %s): %s", displayName, status, r.moduleSummary(info)), r.helpText(info.Help.Detail))
	}
	if mod, ok := r.modLoader.lookupLoadedPackage(info.Name); ok && mod.moduleObj != nil {
		exp := r.safeOwnPropDesc(vm, mod.moduleObj, "exports")
		switch {
		case exp.readErr != nil || !exp.exists:
			return fmt.Sprintf("module %q (package, loaded): [Unreadable]", displayName)
		case exp.isAccessor:
			return fmt.Sprintf("module %q (package, loaded): exports not inspected %s", displayName, exp.accessorLabel)
		}
		if exp.value.IsObject() && !isJSProxy(exp.value.AsObject()) {
			info.Name = displayName
			info.Kind = "package, loaded"
			return r.formatLoadedModuleHelp(vm, exp.value.AsObject(), info)
		}
		return fmt.Sprintf("module %q (package, loaded): %s", displayName, r.safeTypeSummary(vm, exp.value))
	}
	return fmt.Sprintf("module %q (%s, not yet loaded): load with require(%q)", displayName, info.Kind, displayName)
}

func subpathHelpChainAuthorized(reg modules.Registry, name, bare string) bool {
	const maxUnwrapDepth = 64
	var seen map[any]struct{}
	cur := reg
	for depth := 0; cur != nil && depth < maxUnwrapDepth; depth++ {
		if _, ok := cur.(*modules.StaticRegistry); ok {
			return true
		}
		if auth, ok := cur.(interface{ AllowSubpathHelp(string) bool }); ok {
			if auth.AllowSubpathHelp(name) || auth.AllowSubpathHelp(bare) {
				return true
			}
		}
		u, ok := cur.(interface{ UnwrapInMemoryHelp() modules.Registry })
		if !ok {
			return false
		}
		if rv := reflect.ValueOf(cur); rv.IsValid() && rv.Comparable() && cur == cur {
			if seen == nil {
				seen = make(map[any]struct{}, 4)
			}
			if _, dup := seen[cur]; dup {
				return false
			}
			seen[cur] = struct{}{}
		}
		cur = u.UnwrapInMemoryHelp()
	}
	return false
}

func (r *Runtime) formatSubpathOrNodeHelp(vm *moejs.Runtime, name string) (string, bool) {
	if name == "" || !r.publicName(name) {
		return "", false
	}
	bare, hadNodePrefix := strings.CutPrefix(name, "node:")
	if bare == "" || !r.publicName(bare) {
		return "", false
	}
	if uc, ok := r.unavailableCaps[name]; ok && !r.isUnavailableCapShadowed(uc) {
		return "", false
	}
	if hadNodePrefix {
		if uc, ok := r.unavailableCaps[bare]; ok && !r.isUnavailableCapShadowed(uc) {
			return "", false
		}
	}

	// 1. Explicit "node:<builtin>" (both top-level and subpaths such as
	// "node:fs/promises"): require an actually mounted built-in source first so
	// unmounted node:* specifiers never fall back to ordinary npm packages.
	if hadNodePrefix {
		if _, isBuiltin := modules.LookupBuiltinSource(r.modLoader.reg, bare); !isBuiltin {
			return "", false
		}
		if !strings.Contains(bare, "/") {
			info, nm, visible := r.modLoader.catalogModule(bare)
			if !visible {
				return "", false
			}
			return r.formatVisibleCatalogModuleHelp(vm, name, info, nm), true
		}
	}

	// 2. Package subpath or mounted "node:<pkg>/<subpath>" (e.g. help("doro/edit"),
	// help("doro/grep"), help("node:fs/promises"), help("fs/promises")).
	if !strings.Contains(bare, "/") {
		return "", false
	}
	rootPkg := bare
	if strings.HasPrefix(bare, "@") {
		parts := strings.SplitN(bare, "/", 3)
		if len(parts) < 3 {
			return "", false
		}
		rootPkg = parts[0] + "/" + parts[1]
	} else {
		rootPkg, _, _ = strings.Cut(bare, "/")
	}

	pkgHelp, entryID, ok := modules.LookupInMemorySourceHelp(r.modLoader.reg, name)
	if !ok {
		return "", false
	}
	// Preserve overlay visibility: a wrapper's UnwrapModuleSources() delegates
	// source loading, NOT public help disclosure. Allow subpaths when:
	//  - the root package is visible in this window's catalog, OR
	//  - pkgHelp is present AND either the registry is a direct *StaticRegistry
	//    or every wrapper layer explicitly opts into help delegation via
	//    UnwrapInMemoryHelp() / AllowSubpathHelp(spec).
	_, _, rootVisible := r.modLoader.catalogModule(rootPkg)
	if !rootVisible && !(pkgHelp != nil && subpathHelpChainAuthorized(r.modLoader.reg, name, bare)) {
		return "", false
	}

	var loadedMod *cjsModule
	if m, found := r.modLoader.lookupLoadedPackage(name); found && m.moduleObj != nil {
		loadedMod = m
	} else if m, found := r.modLoader.lookupLoadedPackage(bare); found && m.moduleObj != nil {
		loadedMod = m
	}

	if pkgHelp != nil {
		status := "not yet loaded"
		if loadedMod != nil {
			if entryID != "" && loadedMod.id == entryID && loadedMod.origin == "" {
				status = "loaded"
			} else {
				status = "startup snapshot only"
			}
		}
		summary := r.helpText(pkgHelp.Summary)
		if summary == "" {
			summary = fmt.Sprintf("load with require(%q)", name)
		}
		return joinHelp(fmt.Sprintf("module %q (package, %s): %s", name, status, summary), r.helpText(pkgHelp.Detail)), true
	}
	if loadedMod != nil {
		exp := r.safeOwnPropDesc(vm, loadedMod.moduleObj, "exports")
		switch {
		case exp.readErr != nil || !exp.exists:
			return fmt.Sprintf("module %q (package, loaded): [Unreadable]", name), true
		case exp.isAccessor:
			return fmt.Sprintf("module %q (package, loaded): exports not inspected %s", name, exp.accessorLabel), true
		}
		if exp.value.IsObject() && !isJSProxy(exp.value.AsObject()) {
			return r.formatLoadedModuleHelp(vm, exp.value.AsObject(), modules.ModuleInfo{Name: name, Kind: "package, loaded"}), true
		}
		return fmt.Sprintf("module %q (package, loaded): %s", name, r.safeTypeSummary(vm, exp.value)), true
	}
	return fmt.Sprintf("module %q (package, not yet loaded): load with require(%q) or await import(%q)", name, name, name), true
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

func (r *Runtime) formatLoadedModuleHelp(vm *moejs.Runtime, obj *moejs.Object, mdoc modules.ModuleInfo) string {
	rlm := vm.Realm()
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
	if obj == rlm.Global {
		return b.String() + "[globalThis]"
	}
	if obj.Class() == moejsengine.ClassTypedArray {
		r.writeSafeTypedArray(vm, &b, obj)
		return boundedHelp(strings.TrimRight(b.String(), "\n"), "Try dir(value) or help(fn).")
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
		info := r.safeOwnPropDescKey(rlm.KeyFromString(key.raw), obj)
		if obj.Class() == moejsengine.ClassError && k == "stack" && info.isAccessor {
			b.WriteString("  - stack: [Unreadable]\n")
			continue
		}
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
		if info.value.IsObject() {
			if doc, hasDoc := r.lookupHostDoc(info.value.AsObject()); hasDoc {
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

func (r *Runtime) writeSafeInspect(vm *moejs.Runtime, b *strings.Builder, v moejs.Value, depth int, visiting map[*moejs.Object]struct{}) {
	if b.Len() >= maxHelpBytes {
		return
	}
	if v.IsUndefined() || v.IsHole() {
		b.WriteString("undefined")
		return
	}
	if v.IsNull() {
		b.WriteString("null")
		return
	}
	if v.IsBigInt() {
		b.WriteString(safeValueString(v) + "n")
		return
	}
	if v.IsSymbol() {
		b.WriteString(v.String())
		return
	}
	if v.IsObject() {
		rlm := vm.Realm()
		obj := v.AsObject()
		if isJSProxy(obj) {
			b.WriteString("[Proxy]")
			return
		}
		if obj == rlm.Global {
			b.WriteString("[globalThis]")
			return
		}
		if doc, hasDoc := r.lookupHostDoc(obj); hasDoc {
			b.WriteString(r.formatHostDoc(doc))
			return
		}
		if isCallable(v) {
			name := r.safeFuncName(vm, obj)
			if name != "" {
				b.WriteString("[Function: " + name + "]")
			} else {
				b.WriteString("[Function (anonymous)]")
			}
			return
		}
		if nativePromise(v) != nil {
			b.WriteString("[Promise]")
			return
		}
		if _, seen := visiting[obj]; seen {
			b.WriteString("[Circular]")
			return
		}
		if depth >= maxHelpDepth {
			b.WriteString("[" + r.safeTypeSummary(vm, v) + " — inspect with dir(value)]")
			return
		}

		visiting[obj] = struct{}{}
		defer delete(visiting, obj)

		cls := obj.ClassName()
		if obj.Class() == moejsengine.ClassTypedArray {
			r.writeSafeTypedArray(vm, b, obj)
			return
		}
		if obj.Class() == moejsengine.ClassArray {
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
			info := r.safeOwnPropDescKey(rlm.KeyFromString(k.raw), obj)
			if obj.Class() == moejsengine.ClassError && k.name == "stack" && info.isAccessor {
				b.WriteString("[Unreadable]")
				continue
			}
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
	if v.IsString() {
		s := previewString(v.AsString(), 132)
		if len(s) > 128 {
			s = trimToUTF8Bytes(s, 128) + "..."
		}
		b.WriteString(strconv.Quote(s))
		return
	}
	if v.IsNumber() {
		b.WriteString(safeValueString(v))
		return
	}
	if v.IsBool() {
		if v.AsBool() {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
		return
	}
	b.WriteString(safeValueString(v))
}

func (r *Runtime) writeSafeTypedArray(vm *moejs.Runtime, b *strings.Builder, obj *moejs.Object) {
	name := "TypedArray"
	if proto := obj.Proto(); proto != nil && !isJSProxy(proto) {
		ctor := r.safeOwnPropDesc(vm, proto, "constructor")
		if ctor.exists && !ctor.isAccessor && ctor.value.IsObject() && !isJSProxy(ctor.value.AsObject()) {
			if fnName := r.safeFuncName(vm, ctor.value.AsObject()); fnName != "" {
				name = fnName
			}
		}
	}
	elems, ok := obj.TypedArrayElements()
	if !ok {
		b.WriteString(name + " []")
		return
	}
	rv := reflect.ValueOf(elems)
	total := rv.Len()
	if total == 0 {
		b.WriteString(name + " []")
		return
	}
	b.WriteString(name + " [ ")
	limit := min(total, maxHelpItems)
	shown := 0
	for i := range limit {
		if b.Len() >= maxHelpBytes {
			break
		}
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(b, "%v", rv.Index(i).Interface())
		shown++
	}
	if total > shown {
		if shown > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(b, "... %d more items (inspect a slice)", total-shown)
	}
	b.WriteString(" ]")
}

func (r *Runtime) safeTypeSummary(vm *moejs.Runtime, v moejs.Value) string {
	if v.IsUndefined() || v.IsHole() {
		return "undefined"
	}
	if v.IsNull() {
		return "null"
	}
	if v.IsBigInt() {
		return "bigint"
	}
	if v.IsSymbol() {
		return "symbol"
	}
	if v.IsObject() {
		obj := v.AsObject()
		if isJSProxy(obj) {
			return "proxy"
		}
		if isCallable(v) {
			if doc, hasDoc := r.lookupHostDoc(obj); hasDoc && !doc.Builtin {
				return "host_function"
			}
			return "function"
		}
		if nativePromise(v) != nil {
			return "promise"
		}
		cls := obj.ClassName()
		switch obj.Class() {
		case moejsengine.ClassArray:
			if n, ok := r.safeArrayLength(vm, obj); ok {
				return fmt.Sprintf("array(%d)", n)
			}
			return "array"
		case moejsengine.ClassObject:
			// Pass limit=1 so we read total count without copying keys into Go.
			if _, total, ok := r.safeOwnPropKeys(vm, obj, 1); ok {
				return fmt.Sprintf("object(%d keys)", total)
			}
			return "object"
		default:
			return strings.ToLower(cls)
		}
	}
	if v.IsString() {
		return "string"
	}
	if v.IsNumber() {
		return "number"
	}
	if v.IsBool() {
		return "boolean"
	}
	return "unknown"
}

// --- Actionable Misuse Hints ---

const (
	maxRuntimeHintBytes = 384
	discoverHint        = `use help.search("") to browse this window or require.available() for module names`
	esmHint             = ` (hint: ESM import/export syntax is not supported. For imports use CommonJS require("..."). For turn results use return or a final expression. To find modules, ` + discoverHint + `)`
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
			return r.boundedHint(h.Message, maxRuntimeHintBytes)
		}
	}
	if uc, ok := r.unavailableCaps[spec]; ok && !r.isUnavailableCapShadowed(uc) {
		return "unavailable: " + r.boundedHint(uc.Reason, 192) + ". " + discoverHint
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
	if strings.Contains(ev.Message, "its evaluation was interrupted") {
		ev.Message += " (hint: this ES module's asynchronous initialization was interrupted and remains failed in the current VM; reset the window/VM to reload it)"
		ev.HintAdded = true
		return
	}
	if hint := r.runtimeHint(ev.Message); hint != "" {
		ev.Message += " (hint: " + r.boundedHint(hint, maxRuntimeHintBytes) + ")"
		ev.HintAdded = true
	}
}

// A diagnostic name alone need not identify a public export. Only link to a
// catalog entry when it is the same callable, including calls via a facade.
func (r *Runtime) argumentHint(fn *HostFunc, name string, obj *moejs.Object) string {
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
		expVal := r.safeOwnPropDesc(r.loop.vm, doc.exports, member).value
		direct = expVal.IsObject() && expVal.AsObject() == obj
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
		auto, err := callObj(r.loop.realm, r.autoUnderscoreFn, moejs.Undefined())
		if err == nil && toBoolean(auto) {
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
	// Support both V8/MoeJS and legacy TypeError formats:
	//   "TypeError: fs.readFileSync is not a function"
	//   "TypeError: require(...).readFileSync is not a function"
	//   "TypeError: Object has no member 'readFileSync'"
	//   "TypeError: Property 'readFileSync' of object ... is not a function"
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
