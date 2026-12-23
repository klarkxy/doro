package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/dop251/goja"
	"github.com/klarkxy/doro/mode/internal/modules"
)

const (
	// DefaultMaxVarSnapshotBytes is the default per-binding JSON snapshot cap (1 MiB).
	DefaultMaxVarSnapshotBytes = 1 * 1024 * 1024

	// DefaultMaxTotalSnapshotBytes is the default total JSON snapshot cap across all bindings (8 MiB).
	DefaultMaxTotalSnapshotBytes = 8 * 1024 * 1024

	maxHelpBytes        = 16 * 1024
	maxHelpDepth        = 3
	maxHelpItems        = 64
	maxDirItems         = 200
	maxHostDocsCap      = 4096
	maxRecordedHistSeqs = 64
)

// UnavailableCapability describes a capability or module that is intentionally
// not mounted in this window along with an explanation shown by help() and require().
type UnavailableCapability struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// MisuseHint maps a commonly guessed module or member name to an actionable correction
// shown when JS tries to require an unmounted alias or call a missing member.
type MisuseHint struct {
	Module  string // module name (e.g. "fs", "child_process")
	Member  string // optional missing member name (e.g. "readFileSync"); empty matches require(Module)
	Message string // actionable correction (e.g. "fs.readFileSync is not available; use await fs.read(path)")
}

// SnapshotOptions configures bounds for Runtime.InspectBindings / Session.InspectBindings.
type SnapshotOptions struct {
	// MaxVarBytes caps the serialized JSON byte size of a single binding.
	// Zero or negative uses DefaultMaxVarSnapshotBytes (1 MiB).
	MaxVarBytes int

	// MaxTotalBytes caps the cumulative serialized JSON byte size across all bindings.
	// Zero or negative uses DefaultMaxTotalSnapshotBytes (8 MiB).
	MaxTotalBytes int
}

func (o SnapshotOptions) normalize() SnapshotOptions {
	if o.MaxVarBytes <= 0 {
		o.MaxVarBytes = DefaultMaxVarSnapshotBytes
	}
	if o.MaxTotalBytes <= 0 {
		o.MaxTotalBytes = DefaultMaxTotalSnapshotBytes
	}
	return o
}

// BindingSnapshot describes a single top-level binding stored in the runtime's slots table.
// Produced strictly read-only without executing JS getters or Proxy traps.
type BindingSnapshot struct {
	Name             string `json:"name"`
	IsConst          bool   `json:"is_const"`
	TypeSummary      string `json:"type_summary"`
	SizeBytes        int    `json:"size_bytes,omitempty"`
	Restorable       bool   `json:"restorable"`
	ValueJSON        []byte `json:"value_json,omitempty"`
	UnarchivedReason string `json:"unarchived_reason,omitempty"`
}

type hostDoc struct {
	Name        string
	Description string
	Sync        bool
	Builtin     bool
}

type moduleDoc struct {
	Name        string
	Description string
}

type exitInterrupt struct {
	code int
}

var gojaProxyType = reflect.TypeOf(goja.Proxy{})

var defaultWindowBuiltins = []string{
	"clearImmediate",
	"clearInterval",
	"clearTimeout",
	"console",
	"dir",
	"exit",
	"help",
	"require",
	"setImmediate",
	"setInterval",
	"setTimeout",
	"sleep",
}

var defaultMemberHints = map[string]MisuseHint{
	"readFileSync":  {Module: "fs", Member: "readFileSync", Message: "fs.readFileSync is not available; use await fs.read(path)"},
	"readFile":      {Module: "fs", Member: "readFile", Message: "fs.readFile is not available; use await fs.read(path)"},
	"writeFileSync": {Module: "fs", Member: "writeFileSync", Message: "fs.writeFileSync is not available; use await fs.write(path, content)"},
	"writeFile":     {Module: "fs", Member: "writeFile", Message: "fs.writeFile is not available; use await fs.write(path, content)"},
	"readdirSync":   {Module: "fs", Member: "readdirSync", Message: "fs.readdirSync is not available; use await fs.list(dir)"},
	"readdir":       {Module: "fs", Member: "readdir", Message: "fs.readdir is not available; use await fs.list(dir)"},
	"existsSync":    {Module: "fs", Member: "existsSync", Message: "fs.existsSync is not available; use await fs.stat(path)"},
	"mkdirSync":     {Module: "fs", Member: "mkdirSync", Message: "fs.mkdirSync is not available; use await fs.mkdir(dir)"},
	"statSync":      {Module: "fs", Member: "statSync", Message: "fs.statSync is not available; use await fs.stat(path)"},
	"unlinkSync":    {Module: "fs", Member: "unlinkSync", Message: "fs.unlinkSync is not available; use await fs.remove(path)"},
	"execSync":      {Module: "exec", Member: "execSync", Message: "execSync is not available; use await exec.run(cmd, args)"},
	"spawnSync":     {Module: "exec", Member: "spawnSync", Message: "spawnSync is not available; use await exec.run(cmd, args)"},
}

var jsReservedKeywords = map[string]struct{}{
	"await": {}, "break": {}, "case": {}, "catch": {}, "class": {}, "const": {},
	"continue": {}, "debugger": {}, "default": {}, "delete": {}, "do": {}, "else": {},
	"enum": {}, "export": {}, "extends": {}, "false": {}, "finally": {}, "for": {},
	"function": {}, "if": {}, "implements": {}, "import": {}, "in": {}, "instanceof": {},
	"interface": {}, "let": {}, "new": {}, "null": {}, "package": {}, "private": {},
	"protected": {}, "public": {}, "return": {}, "static": {}, "super": {}, "switch": {},
	"this": {}, "throw": {}, "true": {}, "try": {}, "typeof": {}, "var": {},
	"void": {}, "while": {}, "with": {}, "yield": {},
	"__proto__": {},
}

func isJSProxy(obj *goja.Object) bool {
	if obj == nil {
		return false
	}
	return obj.ExportType() == gojaProxyType
}

func (r *Runtime) recordHostDoc(obj *goja.Object, doc hostDoc) {
	if obj == nil {
		return
	}
	if r.hostDocs == nil {
		r.hostDocs = make(map[*goja.Object]hostDoc)
	}
	if !doc.Builtin && len(r.hostDocs) >= maxHostDocsCap {
		return
	}
	r.hostDocs[obj] = doc
}

func (r *Runtime) recordModuleDoc(obj *goja.Object, doc moduleDoc) {
	if obj == nil {
		return
	}
	if r.modDocs == nil {
		r.modDocs = make(map[*goja.Object]moduleDoc)
	}
	r.modDocs[obj] = doc
}

// installBuiltins registers help, dir, sleep, and exit globals on vm.
// Must be called on the event loop goroutine during Runtime initialization.
func (r *Runtime) installBuiltins(vm *goja.Runtime) {
	helpVal := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) == 0 || goja.IsUndefined(call.Argument(0)) {
			return vm.ToValue(r.formatGlobalHelp(vm))
		}
		return vm.ToValue(r.formatValueHelp(vm, call.Argument(0)))
	})
	if obj, ok := helpVal.(*goja.Object); ok {
		r.recordHostDoc(obj, hostDoc{
			Name:        "help([x])",
			Description: "Inspect available modules, globals, builtins, or a specific function/module/value (read-only, bounded, no getters/Proxy traps)",
			Sync:        true,
			Builtin:     true,
		})
	}
	_ = vm.Set("help", helpVal)

	dirVal := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		var names []string
		if len(call.Arguments) == 0 || goja.IsUndefined(call.Argument(0)) {
			names = r.listWindowSymbols(vm)
		} else {
			names = r.dirValue(vm, call.Argument(0))
		}
		elems := make([]any, len(names))
		for i, n := range names {
			elems[i] = n
		}
		return vm.NewArray(elems...)
	})
	if obj, ok := dirVal.(*goja.Object); ok {
		r.recordHostDoc(obj, hostDoc{
			Name:        "dir([x])",
			Description: "Return sorted visible window symbols (0 args) or own property names of x without invoking getters or Proxy traps",
			Sync:        true,
			Builtin:     true,
		})
	}
	_ = vm.Set("dir", dirVal)

	sleepVal := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		promise, resolve, reject := vm.NewPromise()
		var delay time.Duration
		if len(call.Arguments) > 0 && !goja.IsUndefined(call.Argument(0)) {
			arg := call.Argument(0)
			if !goja.IsNumber(arg) {
				_ = reject(vm.NewTypeError("sleep(ms) expects a non-negative finite number"))
				return vm.ToValue(promise)
			}
			f := arg.ToFloat()
			if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
				_ = reject(vm.NewTypeError("sleep(ms) expects a non-negative finite number"))
				return vm.ToValue(promise)
			}
			if f > maxTimerDelayMs {
				f = maxTimerDelayMs
			}
			delay = time.Duration(int64(f)) * time.Millisecond
		}

		var ownerScope *evalScope
		var ownerSeq int64
		if !r.loop.IsBackgroundExecution() {
			ownerSeq = r.loop.CurrentExecScope()
			ownerScope = r.getScope(ownerSeq)
		}
		if ownerScope != nil && ownerScope.aborted.Load() {
			return vm.ToValue(promise)
		}

		scheduled := r.loop.ScheduleCallback(ownerSeq, delay, func(*goja.Runtime) {
			if ownerScope != nil && ownerScope.aborted.Load() {
				return
			}
			_ = resolve(goja.Undefined())
		})
		if !scheduled {
			return vm.ToValue(promise)
		}
		return vm.ToValue(promise)
	})
	if obj, ok := sleepVal.(*goja.Object); ok {
		r.recordHostDoc(obj, hostDoc{
			Name:        "sleep(ms)",
			Description: "Return a Promise that resolves after ms milliseconds; honors soft-interrupt cancellation",
			Sync:        false,
			Builtin:     true,
		})
	}
	_ = vm.Set("sleep", sleepVal)

	exitVal := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		code := 0
		if len(call.Arguments) > 0 && !goja.IsUndefined(call.Argument(0)) {
			arg := call.Argument(0)
			if !goja.IsNumber(arg) {
				panic(vm.NewTypeError("exit(code) expects an integer exit code"))
			}
			f := arg.ToFloat()
			if math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f || f < math.MinInt32 || f > math.MaxInt32 {
				panic(vm.NewTypeError("exit(code) expects a 32-bit integer exit code"))
			}
			code = int(f)
		}

		if !r.loop.IsBackgroundExecution() {
			seq := r.loop.CurrentExecScope()
			if scope := r.getScope(seq); scope != nil {
				scope.triggerExit(code)
				r.loop.CancelScopeTimers(seq)
				scope.cancelHostCalls()
				r.loop.SelfInterrupt(seq, exitInterrupt{code: code})
			}
		}
		return goja.Undefined()
	})
	if obj, ok := exitVal.(*goja.Object); ok {
		r.recordHostDoc(obj, hostDoc{
			Name:        "exit([code])",
			Description: "Stop the current turn and signal exit with optional integer status code (handled by host frontend)",
			Sync:        true,
			Builtin:     true,
		})
	}
	_ = vm.Set("exit", exitVal)
}

// --- Trap-free, getter-free property inspection helpers ---

func (r *Runtime) safeOwnPropNames(obj *goja.Object) ([]string, bool) {
	if obj == nil || isJSProxy(obj) || r.getOwnPropNamesFn == nil || r.objectCtor == nil {
		return nil, false
	}
	res, err := safeCallCallable(r.getOwnPropNamesFn, r.objectCtor, obj)
	if err != nil || res == nil || goja.IsUndefined(res) || goja.IsNull(res) {
		return nil, false
	}
	arrObj, ok := res.(*goja.Object)
	if !ok {
		return nil, false
	}
	lenVal := arrObj.Get("length")
	if lenVal == nil {
		return nil, false
	}
	n := int(lenVal.ToInteger())
	if n < 0 {
		n = 0
	}
	out := make([]string, 0, min(n, maxDirItems+1))
	for i := range n {
		v := arrObj.Get(strconv.Itoa(i))
		if v != nil && goja.IsString(v) {
			out = append(out, v.String())
		}
	}
	return out, true
}

type ownPropInfo struct {
	exists        bool
	enumerable    bool
	isAccessor    bool
	accessorLabel string
	value         goja.Value
}

func (r *Runtime) safeOwnPropDesc(vm *goja.Runtime, obj *goja.Object, key string) ownPropInfo {
	if obj == nil || isJSProxy(obj) || r.getOwnPropDescFn == nil || r.objectCtor == nil {
		return ownPropInfo{}
	}
	res, err := safeCallCallable(r.getOwnPropDescFn, r.objectCtor, obj, vm.ToValue(key))
	if err != nil || res == nil || goja.IsUndefined(res) || goja.IsNull(res) {
		return ownPropInfo{}
	}
	descObj, ok := res.(*goja.Object)
	if !ok {
		return ownPropInfo{}
	}
	enumerable := false
	if enumVal := descObj.Get("enumerable"); enumVal != nil {
		enumerable = enumVal.ToBoolean()
	}
	getVal := descObj.Get("get")
	setVal := descObj.Get("set")
	hasGet := getVal != nil && !goja.IsUndefined(getVal)
	hasSet := setVal != nil && !goja.IsUndefined(setVal)
	if hasGet || hasSet {
		label := "[Getter]"
		if hasGet && hasSet {
			label = "[Getter/Setter]"
		} else if hasSet {
			label = "[Setter]"
		}
		return ownPropInfo{
			exists:        true,
			enumerable:    enumerable,
			isAccessor:    true,
			accessorLabel: label,
		}
	}
	return ownPropInfo{
		exists:     true,
		enumerable: enumerable,
		value:      descObj.Get("value"),
	}
}

func (r *Runtime) safeFuncName(vm *goja.Runtime, obj *goja.Object) string {
	info := r.safeOwnPropDesc(vm, obj, "name")
	if info.exists && !info.isAccessor && info.value != nil && goja.IsString(info.value) {
		return info.value.String()
	}
	return ""
}

func (r *Runtime) safeArrayLength(vm *goja.Runtime, obj *goja.Object) (int64, bool) {
	info := r.safeOwnPropDesc(vm, obj, "length")
	if !info.exists || info.isAccessor || info.value == nil || !goja.IsNumber(info.value) {
		return 0, false
	}
	n := info.value.ToInteger()
	if n < 0 {
		return 0, false
	}
	return n, true
}

// --- dir() implementation ---

type slotEntry struct {
	name    string
	isConst bool
	value   goja.Value
}

func (r *Runtime) listSlotsOnLoop(vm *goja.Runtime) []slotEntry {
	if r.listSlotsFn == nil {
		return nil
	}
	val, err := safeCallCallable(r.listSlotsFn, goja.Undefined())
	if err != nil || val == nil || goja.IsUndefined(val) || goja.IsNull(val) {
		return nil
	}
	arrObj, ok := val.(*goja.Object)
	if !ok {
		return nil
	}
	n := int(arrObj.Get("length").ToInteger())
	out := make([]slotEntry, 0, n)
	for i := range n {
		item := arrObj.Get(strconv.Itoa(i))
		itemObj, ok := item.(*goja.Object)
		if !ok {
			continue
		}
		nameVal := itemObj.Get("name")
		if nameVal == nil || !goja.IsString(nameVal) {
			continue
		}
		isConst := false
		if cVal := itemObj.Get("isConst"); cVal != nil {
			isConst = cVal.ToBoolean()
		}
		out = append(out, slotEntry{
			name:    nameVal.String(),
			isConst: isConst,
			value:   itemObj.Get("value"),
		})
	}
	slices.SortFunc(out, func(a, b slotEntry) int {
		return strings.Compare(a.name, b.name)
	})
	return out
}

func (r *Runtime) listHistoryVarsOnLoop() []string {
	if r.listHistoryFn == nil {
		return nil
	}
	val, err := safeCallCallable(r.listHistoryFn, goja.Undefined())
	if err != nil || val == nil || goja.IsUndefined(val) || goja.IsNull(val) {
		return nil
	}
	arrObj, ok := val.(*goja.Object)
	if !ok {
		return nil
	}
	n := int(arrObj.Get("length").ToInteger())
	out := make([]string, 0, n)
	for i := range n {
		v := arrObj.Get(strconv.Itoa(i))
		if v != nil && goja.IsString(v) {
			out = append(out, v.String())
		}
	}
	return out
}

func (r *Runtime) listWindowSymbols(vm *goja.Runtime) []string {
	seen := make(map[string]struct{}, len(defaultWindowBuiltins)+16)
	for _, b := range defaultWindowBuiltins {
		seen[b] = struct{}{}
	}
	seen["_"] = struct{}{}
	seen["_error"] = struct{}{}
	for _, h := range r.listHistoryVarsOnLoop() {
		seen[h] = struct{}{}
	}
	for _, s := range r.listSlotsOnLoop(vm) {
		seen[s.name] = struct{}{}
	}

	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	slices.Sort(out)
	if len(out) > maxDirItems {
		extra := len(out) - maxDirItems
		out = append(out[:maxDirItems], fmt.Sprintf("... (%d more)", extra))
	}
	return out
}

func (r *Runtime) dirValue(vm *goja.Runtime, v goja.Value) []string {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return nil
	}
	obj, ok := v.(*goja.Object)
	if !ok {
		return nil
	}
	if isJSProxy(obj) {
		return []string{"[Proxy]"}
	}
	names, ok := r.safeOwnPropNames(obj)
	if !ok {
		return nil
	}
	slices.Sort(names)
	if len(names) > maxDirItems {
		extra := len(names) - maxDirItems
		names = append(names[:maxDirItems], fmt.Sprintf("... (%d more)", extra))
	}
	return names
}

// --- help() implementation ---

func (r *Runtime) formatGlobalHelp(vm *goja.Runtime) string {
	var b strings.Builder
	b.WriteString("Window Help:\n")

	// 1. Available modules
	avail := r.modLoader.listAvailableInfos()
	loadedSet := make(map[string]bool)
	for _, id := range r.modLoader.listLoaded() {
		loadedSet[id] = true
	}
	b.WriteString("\nModules (load with require(\"<name>\")):\n")
	if len(avail) == 0 {
		b.WriteString("  (none registered)\n")
	} else {
		for _, info := range avail {
			status := ""
			if loadedSet[info.Name] {
				status = " [loaded]"
			}
			line := fmt.Sprintf("  - %s (%s)%s", info.Name, info.Kind, status)
			if info.Description != "" {
				line += ": " + info.Description
			}
			// Show exported member names for native modules so models immediately discover APIs.
			if info.Kind == "native" && r.modLoader.reg != nil {
				if nm, ok := r.modLoader.reg.LookupNative(info.Name); ok && nm != nil && len(nm.Exports) > 0 {
					keys := make([]string, 0, len(nm.Exports))
					for k := range nm.Exports {
						keys = append(keys, k)
					}
					slices.Sort(keys)
					if len(keys) > 12 {
						keys = append(keys[:12], fmt.Sprintf("...+%d", len(keys)-12))
					}
					line += " [" + strings.Join(keys, ", ") + "]"
				}
			}
			b.WriteString(line + "\n")
		}
	}

	// 2. Unavailable capabilities
	if len(r.unavailableCapsList) > 0 {
		b.WriteString("\nUnavailable capabilities:\n")
		for _, uc := range r.unavailableCapsList {
			b.WriteString(fmt.Sprintf("  - %s: unavailable (%s)\n", uc.Name, uc.Reason))
		}
	}

	// 3. Builtins
	b.WriteString("\nBuiltins:\n")
	b.WriteString("  - help([x]): inspect window overview, module, function, or value\n")
	b.WriteString("  - dir([x]): list visible window symbols or own property names of x\n")
	b.WriteString("  - sleep(ms): async Promise delay honoring soft-interrupt cancellation\n")
	b.WriteString("  - exit([code]): stop current turn and signal exit to host frontend\n")
	b.WriteString("  - require(name), require.list(), require.available(): CommonJS modules\n")
	b.WriteString("  - _, _error, _n: last result, last error, and turn n result history\n")

	// 4. User top-level globals & history
	slots := r.listSlotsOnLoop(vm)
	if len(slots) > 0 {
		b.WriteString("\nGlobals:\n")
		limit := min(len(slots), maxHelpItems)
		for i := range limit {
			s := slots[i]
			kind := "let"
			if s.isConst {
				kind = "const"
			}
			b.WriteString(fmt.Sprintf("  - %s (%s %s)\n", s.name, kind, r.safeTypeSummary(vm, s.value)))
		}
		if len(slots) > limit {
			b.WriteString(fmt.Sprintf("  ... (%d more globals)\n", len(slots)-limit))
		}
	}

	hist := r.listHistoryVarsOnLoop()
	if len(hist) > 0 {
		if len(hist) > 16 {
			hist = hist[len(hist)-16:]
		}
		b.WriteString("\nHistory vars: " + strings.Join(hist, ", ") + "\n")
	}

	out, _ := truncateUTF8(strings.TrimRight(b.String(), "\n"), maxHelpBytes)
	return out
}

func (r *Runtime) formatValueHelp(vm *goja.Runtime, v goja.Value) string {
	if v == nil || goja.IsUndefined(v) {
		return "undefined"
	}
	if goja.IsNull(v) {
		return "null"
	}
	if goja.IsString(v) {
		name := strings.TrimSpace(v.String())
		if reason, ok := r.unavailableCaps[name]; ok {
			return fmt.Sprintf("%s: unavailable — %s", name, reason)
		}
		if r.modLoader != nil && r.modLoader.reg != nil {
			if nm, ok := r.modLoader.reg.LookupNative(name); ok && nm != nil {
				return r.formatNativeModuleSpecHelp(nm)
			}
			for _, info := range r.modLoader.listAvailableInfos() {
				if info.Name == name {
					return fmt.Sprintf("module %q (%s): load with require(%q)", info.Name, info.Kind, info.Name)
				}
			}
		}
		return fmt.Sprintf("string(%d): %s", len(v.String()), strconv.Quote(trimToUTF8Bytes(v.String(), 256)))
	}

	obj, ok := v.(*goja.Object)
	if !ok {
		return fmt.Sprintf("%s: %s", r.safeTypeSummary(vm, v), safeValueString(v))
	}
	if isJSProxy(obj) {
		return "[Proxy (opaque; traps not invoked)]"
	}
	if doc, ok := r.hostDocs[obj]; ok {
		return formatHostDoc(doc)
	}
	if mdoc, ok := r.modDocs[obj]; ok {
		return r.formatLoadedModuleHelp(vm, obj, mdoc)
	}

	// Generic bounded trap-free & getter-free inspection.
	var b strings.Builder
	visiting := make(map[*goja.Object]struct{})
	r.writeSafeInspect(vm, &b, v, 0, visiting)
	out, _ := truncateUTF8(b.String(), maxHelpBytes)
	return out
}

func formatHostDoc(doc hostDoc) string {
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

func (r *Runtime) formatNativeModuleSpecHelp(nm *modules.NativeModule) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("module %q (native)", nm.Name))
	if nm.Description != "" {
		b.WriteString(": " + nm.Description)
	}
	b.WriteString("\n")
	keys := make([]string, 0, len(nm.Exports))
	for k := range nm.Exports {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	limit := min(len(keys), maxHelpItems)
	for i := range limit {
		k := keys[i]
		val := nm.Exports[k]
		if hf, ok := val.(*HostFunc); ok && hf != nil {
			mode := "async"
			if hf.IsSync() {
				mode = "sync"
			}
			if hf.Description() != "" {
				b.WriteString(fmt.Sprintf("  - %s (%s): %s\n", k, mode, hf.Description()))
			} else {
				b.WriteString(fmt.Sprintf("  - %s (%s)\n", k, mode))
			}
		} else {
			b.WriteString(fmt.Sprintf("  - %s (%T)\n", k, val))
		}
	}
	if len(keys) > limit {
		b.WriteString(fmt.Sprintf("  ... (%d more exports)\n", len(keys)-limit))
	}
	out, _ := truncateUTF8(strings.TrimRight(b.String(), "\n"), maxHelpBytes)
	return out
}

func (r *Runtime) formatLoadedModuleHelp(vm *goja.Runtime, obj *goja.Object, mdoc moduleDoc) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("module %q (native)", mdoc.Name))
	if mdoc.Description != "" {
		b.WriteString(": " + mdoc.Description)
	}
	b.WriteString("\n")
	names, _ := r.safeOwnPropNames(obj)
	slices.Sort(names)
	limit := min(len(names), maxHelpItems)
	for i := range limit {
		k := names[i]
		info := r.safeOwnPropDesc(vm, obj, k)
		if !info.exists {
			continue
		}
		if info.isAccessor {
			b.WriteString(fmt.Sprintf("  - %s: %s\n", k, info.accessorLabel))
			continue
		}
		if childObj, ok := info.value.(*goja.Object); ok {
			if doc, hasDoc := r.hostDocs[childObj]; hasDoc {
				mode := "async"
				if doc.Sync {
					mode = "sync"
				}
				if doc.Description != "" {
					b.WriteString(fmt.Sprintf("  - %s (%s): %s\n", k, mode, doc.Description))
				} else {
					b.WriteString(fmt.Sprintf("  - %s (%s)\n", k, mode))
				}
				continue
			}
		}
		b.WriteString(fmt.Sprintf("  - %s: %s\n", k, r.safeTypeSummary(vm, info.value)))
	}
	if len(names) > limit {
		b.WriteString(fmt.Sprintf("  ... (%d more exports)\n", len(names)-limit))
	}
	out, _ := truncateUTF8(strings.TrimRight(b.String(), "\n"), maxHelpBytes)
	return out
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
		if doc, hasDoc := r.hostDocs[obj]; hasDoc {
			b.WriteString(formatHostDoc(doc))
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
			b.WriteString("[" + r.safeTypeSummary(vm, obj) + "]")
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
				b.WriteString(fmt.Sprintf(", ... %d more items", rawLen-int64(limit)))
			}
			b.WriteString(" ]")
			return
		}

		names, ok := r.safeOwnPropNames(obj)
		if !ok {
			b.WriteString("[" + cls + "]")
			return
		}
		if len(names) == 0 {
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
		limit := min(len(names), maxHelpItems)
		for i := range limit {
			if b.Len() >= maxHelpBytes {
				break
			}
			if i > 0 {
				b.WriteString(", ")
			}
			k := names[i]
			b.WriteString(k + ": ")
			info := r.safeOwnPropDesc(vm, obj, k)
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
		if len(names) > limit {
			b.WriteString(fmt.Sprintf(", ... %d more keys", len(names)-limit))
		}
		b.WriteString(" }")
		return
	}
	if goja.IsString(v) {
		s := v.String()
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
			if doc, hasDoc := r.hostDocs[obj]; hasDoc && !doc.Builtin {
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
			if names, ok := r.safeOwnPropNames(obj); ok {
				return fmt.Sprintf("object(%d keys)", len(names))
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

func (r *Runtime) requireHint(spec string) string {
	for _, h := range r.misuseHints {
		if h.Member == "" && h.Module == spec && h.Message != "" {
			return "hint: " + h.Message
		}
	}
	if reason, ok := r.unavailableCaps[spec]; ok {
		return "unavailable: " + reason
	}

	hasAvail := func(name string) bool {
		if r.modLoader == nil || r.modLoader.reg == nil {
			return false
		}
		if _, ok := r.modLoader.reg.LookupNative(name); ok {
			return true
		}
		for _, info := range r.modLoader.listAvailableInfos() {
			if info.Name == name {
				return true
			}
		}
		return false
	}

	switch spec {
	case "node:fs", "fs/promises", "node:fs/promises":
		if hasAvail("fs") {
			return `hint: use require("fs") and call help("fs") for available methods`
		}
		if reason, ok := r.unavailableCaps["fs"]; ok {
			return fmt.Sprintf(`hint: "fs" is unavailable (%s)`, reason)
		}
	case "child_process", "node:child_process":
		if hasAvail("exec") {
			return `hint: use require("exec") and call help("exec") for available methods`
		}
		if reason, ok := r.unavailableCaps["exec"]; ok {
			return fmt.Sprintf(`hint: "exec" is unavailable (%s)`, reason)
		}
	case "http", "https", "node:http", "node:https", "node-fetch":
		if hasAvail("net") {
			return `hint: use require("net") and call help("net")`
		}
		if hasAvail("fetch") {
			return `hint: use require("fetch") and call help("fetch")`
		}
	case "os", "node:os", "process", "node:process":
		return `hint: Node.js core modules are not exposed in this sandboxed window; call help() or require.available()`
	}

	if r.modLoader != nil {
		avail := r.modLoader.listAvailableInfos()
		if len(avail) > 0 {
			names := make([]string, 0, min(len(avail), 8))
			for i := range min(len(avail), 8) {
				names = append(names, avail[i].Name)
			}
			return fmt.Sprintf("available modules: %s; call help() for details", strings.Join(names, ", "))
		}
	}
	return "call help() or require.available() to inspect mounted capabilities"
}

func (r *Runtime) enrichRuntimeError(ev *EvalError) {
	if ev == nil || ev.Kind != ErrKindRuntime || ev.Message == "" || strings.Contains(ev.Message, "(hint:") {
		return
	}
	member := extractMissingMember(ev.Message)
	if member == "" {
		return
	}

	// 1. Host-registered custom hints take precedence.
	for _, h := range r.misuseHints {
		if h.Member == member && h.Message != "" {
			ev.Message = fmt.Sprintf("%s (hint: %s)", ev.Message, h.Message)
			return
		}
	}

	// 2. Built-in common Node.js member misuse hints.
	if h, ok := defaultMemberHints[member]; ok {
		ev.Message = fmt.Sprintf("%s (hint: %s)", ev.Message, h.Message)
	}
}

func extractMissingMember(msg string) string {
	// Goja emits: "TypeError: Object has no member 'readFileSync'"
	const marker1 = "Object has no member '"
	if idx := strings.Index(msg, marker1); idx >= 0 {
		rest := msg[idx+len(marker1):]
		if end := strings.IndexByte(rest, '\''); end > 0 {
			return rest[:end]
		}
	}
	// Also match: "Property 'readFileSync' of object ... is not a function"
	const marker2 = "Property '"
	if idx := strings.Index(msg, marker2); idx >= 0 {
		rest := msg[idx+len(marker2):]
		if end := strings.IndexByte(rest, '\''); end > 0 {
			return rest[:end]
		}
	}
	// Also match: "<expr>.<member> is not a function"
	const marker3 = " is not a function"
	if idx := strings.Index(msg, marker3); idx > 0 {
		prefix := strings.TrimSpace(msg[:idx])
		if colon := strings.LastIndex(prefix, ":"); colon >= 0 {
			prefix = strings.TrimSpace(prefix[colon+1:])
		}
		if dot := strings.LastIndex(prefix, "."); dot >= 0 && dot+1 < len(prefix) {
			cand := strings.Trim(prefix[dot+1:], "'\"")
			if isValidJSIdentifier(cand) {
				return cand
			}
		}
	}
	return ""
}

// --- Top-level slots Snapshot & Restore API (for #91 Cold Archive) ---

// InspectBindings inspects all top-level user bindings in the runtime's slots table
// strictly read-only without executing JS getters or Proxy traps, enforcing per-binding
// and total JSON snapshot byte caps.
func (r *Runtime) InspectBindings(opts SnapshotOptions) ([]BindingSnapshot, error) {
	if r.closed.Load() {
		return nil, ErrRuntimeClosed
	}
	norm := opts.normalize()

	type snapRes struct {
		items []BindingSnapshot
		err   error
	}
	done := make(chan snapRes, 1)
	ok := r.loop.RunOnLoop(func(vm *goja.Runtime) {
		items := r.inspectBindingsOnLoop(vm, norm)
		done <- snapRes{items: items}
	})
	if !ok {
		return nil, ErrRuntimeClosed
	}
	select {
	case res := <-done:
		return res.items, res.err
	case <-r.baseCtx.Done():
		return nil, ErrRuntimeClosed
	case <-r.loop.doneCh:
		return nil, ErrRuntimeClosed
	}
}

func (r *Runtime) inspectBindingsOnLoop(vm *goja.Runtime, opts SnapshotOptions) []BindingSnapshot {
	slots := r.listSlotsOnLoop(vm)
	if len(slots) == 0 {
		return nil
	}
	out := make([]BindingSnapshot, 0, len(slots))
	totalUsed := 0
	for _, s := range slots {
		snap := r.snapshotSlotOnLoop(vm, s, opts, &totalUsed)
		out = append(out, snap)
	}
	return out
}

func (r *Runtime) snapshotSlotOnLoop(vm *goja.Runtime, s slotEntry, opts SnapshotOptions, totalUsed *int) BindingSnapshot {
	base := BindingSnapshot{
		Name:        s.name,
		IsConst:     s.isConst,
		TypeSummary: r.safeTypeSummary(vm, s.value),
	}

	remaining := opts.MaxTotalBytes - *totalUsed
	varBudget := opts.MaxVarBytes
	if remaining <= 0 {
		base.UnarchivedReason = "total_size_exceeded"
		return base
	}

	st := &snapshotConvertState{
		rt:        r,
		vm:        vm,
		maxBytes:  min(varBudget, remaining),
		varCap:    varBudget,
		totalCap:  remaining,
		visiting:  make(map[*goja.Object]struct{}),
	}
	goVal, reason := st.convert(s.value, 0)
	if reason != "" {
		base.UnarchivedReason = reason
		return base
	}
	encoded, err := json.Marshal(goVal)
	if err != nil {
		base.UnarchivedReason = "json_marshal_error"
		return base
	}
	if len(encoded) > opts.MaxVarBytes {
		base.SizeBytes = len(encoded)
		base.UnarchivedReason = "var_size_exceeded"
		return base
	}
	if *totalUsed+len(encoded) > opts.MaxTotalBytes {
		base.SizeBytes = len(encoded)
		base.UnarchivedReason = "total_size_exceeded"
		return base
	}
	*totalUsed += len(encoded)
	base.SizeBytes = len(encoded)
	base.Restorable = true
	base.ValueJSON = encoded
	return base
}

type snapshotConvertState struct {
	rt        *Runtime
	vm        *goja.Runtime
	maxBytes  int
	varCap    int
	totalCap  int
	usedBytes int
	visiting  map[*goja.Object]struct{}
}

func (s *snapshotConvertState) addBytes(n int) string {
	if n < 0 || s.usedBytes > s.maxBytes-n {
		if s.usedBytes+n > s.varCap {
			return "var_size_exceeded"
		}
		return "total_size_exceeded"
	}
	s.usedBytes += n
	return ""
}

func (s *snapshotConvertState) convert(v goja.Value, depth int) (any, string) {
	if v == nil || goja.IsUndefined(v) {
		return nil, "undefined"
	}
	if goja.IsNull(v) {
		if r := s.addBytes(4); r != "" {
			return nil, r
		}
		return nil, ""
	}
	if goja.IsBigInt(v) {
		return nil, "bigint"
	}
	if _, ok := v.(*goja.Symbol); ok {
		return nil, "symbol"
	}
	if obj, ok := v.(*goja.Object); ok {
		return s.convertObject(obj, depth)
	}
	if goja.IsString(v) {
		str := v.String()
		if r := s.addBytes(len(str) + 2); r != "" {
			return nil, r
		}
		return str, ""
	}
	if goja.IsNumber(v) {
		if goja.IsNaN(v) || goja.IsInfinity(v) {
			return nil, "non_finite_number"
		}
		switch num := v.Export().(type) {
		case int64:
			if r := s.addBytes(len(strconv.FormatInt(num, 10))); r != "" {
				return nil, r
			}
			return num, ""
		case float64:
			if math.IsNaN(num) || math.IsInf(num, 0) {
				return nil, "non_finite_number"
			}
			if r := s.addBytes(len(strconv.FormatFloat(num, 'g', -1, 64))); r != "" {
				return nil, r
			}
			return num, ""
		default:
			return nil, "non_finite_number"
		}
	}
	if bv, ok := v.Export().(bool); ok {
		cost := 5
		if bv {
			cost = 4
		}
		if r := s.addBytes(cost); r != "" {
			return nil, r
		}
		return bv, ""
	}
	return nil, "unsupported_type"
}

func (s *snapshotConvertState) convertObject(obj *goja.Object, depth int) (any, string) {
	if isJSProxy(obj) {
		return nil, "proxy"
	}
	if _, isFn := goja.AssertFunction(obj); isFn {
		if doc, ok := s.rt.hostDocs[obj]; ok && !doc.Builtin {
			return nil, "host_handle"
		}
		return nil, "function"
	}
	if et := obj.ExportType(); et != nil && et.String() == "*goja.Promise" {
		return nil, "promise"
	}
	if depth >= maxResultJSONDepth {
		return nil, "max_depth_exceeded"
	}

	switch obj.ClassName() {
	case "Array":
		if _, seen := s.visiting[obj]; seen {
			return nil, "circular_reference"
		}
		rawLen, ok := s.rt.safeArrayLength(s.vm, obj)
		if !ok {
			return nil, "non_json_object"
		}
		if rawLen > int64(s.maxBytes) {
			if rawLen > int64(s.varCap) {
				return nil, "var_size_exceeded"
			}
			return nil, "total_size_exceeded"
		}
		if r := s.addBytes(2); r != "" {
			return nil, r
		}

		s.visiting[obj] = struct{}{}
		defer delete(s.visiting, obj)

		n := int(rawLen)
		arr := make([]any, 0, min(n, 256))
		for i := range n {
			if i > 0 {
				if r := s.addBytes(1); r != "" {
					return nil, r
				}
			}
			info := s.rt.safeOwnPropDesc(s.vm, obj, strconv.Itoa(i))
			if !info.exists {
				// Sparse array hole serializes as null in JSON.
				if r := s.addBytes(4); r != "" {
					return nil, r
				}
				arr = append(arr, nil)
				continue
			}
			if info.isAccessor {
				return nil, "accessor_property"
			}
			elem, reason := s.convert(info.value, depth+1)
			if reason != "" {
				return nil, reason
			}
			arr = append(arr, elem)
		}
		return arr, ""

	case "Object":
		if !isPlainResultObject(obj, s.rt.objectProto) {
			return nil, "non_json_object"
		}
		if _, seen := s.visiting[obj]; seen {
			return nil, "circular_reference"
		}
		if r := s.addBytes(2); r != "" {
			return nil, r
		}

		s.visiting[obj] = struct{}{}
		defer delete(s.visiting, obj)

		names, ok := s.rt.safeOwnPropNames(obj)
		if !ok {
			return nil, "non_json_object"
		}
		out := make(map[string]any, len(names))
		written := 0
		for _, k := range names {
			info := s.rt.safeOwnPropDesc(s.vm, obj, k)
			if !info.exists || !info.enumerable {
				continue
			}
			if info.isAccessor {
				return nil, "accessor_property"
			}
			sep := 1
			if written > 0 {
				sep++
			}
			if r := s.addBytes(len(k) + 2 + sep); r != "" {
				return nil, r
			}
			val, reason := s.convert(info.value, depth+1)
			if reason != "" {
				return nil, reason
			}
			out[k] = val
			written++
		}
		return out, ""

	default:
		return nil, "non_json_object"
	}
}

// RestoreBinding restores a JSON-serialized top-level binding directly into the
// runtime's slots table, respecting isConst.
func (r *Runtime) RestoreBinding(name string, rawJSON []byte, isConst bool) error {
	if r.closed.Load() {
		return ErrRuntimeClosed
	}
	if !isValidJSIdentifier(name) {
		return &InputError{
			Category: ErrInvalidInput,
			Message:  fmt.Sprintf("invalid binding name %q", name),
		}
	}
	if len(rawJSON) == 0 || !json.Valid(rawJSON) {
		return &InputError{
			Category: ErrInvalidInput,
			Message:  fmt.Sprintf("binding %q has invalid JSON payload", name),
		}
	}
	// Validate depth and size limits before crossing into VM.
	var decoded any
	if err := json.Unmarshal(rawJSON, &decoded); err != nil {
		return &InputError{
			Category: ErrInvalidInput,
			Cause:    err,
			Message:  fmt.Sprintf("binding %q JSON decode failed: %v", name, err),
		}
	}
	if _, err := prepareGoValue(decoded, r.inputLimits, false, "restore "+name); err != nil {
		return err
	}

	rawCopy := string(rawJSON)
	done := make(chan error, 1)
	ok := r.loop.RunOnLoop(func(vm *goja.Runtime) {
		if r.jsonParseFn == nil || r.restoreSlotFn == nil {
			done <- errors.New("runtime slot restore helpers unavailable")
			return
		}
		parsed, err := safeCallCallable(r.jsonParseFn, goja.Undefined(), vm.ToValue(rawCopy))
		if err != nil {
			done <- &InputError{
				Category: ErrInvalidInput,
				Cause:    err,
				Message:  fmt.Sprintf("binding %q JSON.parse failed: %v", name, err),
			}
			return
		}
		if _, err := safeCallCallable(r.restoreSlotFn, goja.Undefined(), vm.ToValue(name), parsed, vm.ToValue(isConst)); err != nil {
			done <- err
			return
		}
		done <- nil
	})
	if !ok {
		return ErrRuntimeClosed
	}
	select {
	case err := <-done:
		return err
	case <-r.baseCtx.Done():
		return ErrRuntimeClosed
	case <-r.loop.doneCh:
		return ErrRuntimeClosed
	}
}

func isValidJSIdentifier(name string) bool {
	if name == "" {
		return false
	}
	if _, reserved := jsReservedKeywords[name]; reserved {
		return false
	}
	for i, ch := range name {
		if i == 0 {
			if ch != '_' && ch != '$' && !unicode.IsLetter(ch) {
				return false
			}
		} else {
			if ch != '_' && ch != '$' && !unicode.IsLetter(ch) && !unicode.IsDigit(ch) {
				return false
			}
		}
	}
	return true
}
