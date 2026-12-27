package engine

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"weak"

	"github.com/dop251/goja"
	"github.com/klarkxy/doro/mode/internal/modules"
)

const (
	maxHelpBytes        = 16 * 1024
	maxHelpDepth        = 3
	maxHelpItems        = 64
	maxDirItems         = 200
	maxInputHostDocsCap = 256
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
	Module  string // module name (e.g. "fs", "child_process"); empty matches any missing member
	Member  string // optional missing member name (e.g. "readFileSync"); empty matches require(Module)
	Message string // actionable correction (e.g. "fs.readFileSync is not available; use await fs.read(path)")
}

type hostDoc struct {
	packageInfo   *modules.ModuleInfo // Reapply current redaction before clipping callable summaries.
	packageName   string
	packageMember string
	Name          string
	Description   string
	Detail        string
	Sync          bool
	Builtin       bool
	Native        bool
	// Only top-level native exports have an owner in Runtime.modDocs.
	exports  *goja.Object
	member   string
	delegate *lazyHelpMember
}

type moduleDoc struct {
	Name   string
	Global bool
}

type exitInterrupt struct {
	code int
}

var gojaProxyType = reflect.TypeOf(goja.Proxy{})

// Describe the installed API without reading mutable JavaScript properties.
// Dotted keys are members and do not create extra top-level dir() entries.
var defaultWindowBuiltins = map[string]string{
	"clearImmediate":    "clearImmediate(id) cancels a queued immediate callback.",
	"clearInterval":     "clearInterval(id) cancels a repeating timer.",
	"clearTimeout":      "clearTimeout(id) cancels a one-shot timer.",
	"console":           "Write messages to the window log.",
	"console.debug":     "console.debug(...values) records a debug message.",
	"console.error":     "console.error(...values) records an error message.",
	"console.info":      "console.info(...values) records an informational message.",
	"console.log":       "console.log(...values) records a log message.",
	"console.warn":      "console.warn(...values) records a warning.",
	"dir":               "dir([x]) lists window symbols or own property names without invoking getters.",
	"exit":              "exit([code]) ends the current turn with an optional integer status.",
	"help":              "help([x]) inspects the window, a public ID, a module or a value.",
	"help.search":       "help.search(query, offset?, cursor?) finds visible capabilities by task, alias or name.",
	"require":           "require(name) loads a registered native or virtual CommonJS module.",
	"require.available": "require.available() lists visible module names without loading them.",
	"require.list":      "require.list() lists loaded native names and virtual CommonJS file IDs.",
	"require.resolve":   "require.resolve(name): " + resolveHelp,
	"setImmediate":      "setImmediate(callback, ...args) queues a callback and returns its ID.",
	"setInterval":       "setInterval(callback, ms, ...args) schedules a repeating timer and returns its ID.",
	"setTimeout":        "setTimeout(callback, ms, ...args) schedules a one-shot timer and returns its ID.",
	"sleep":             "await sleep(ms) waits for the specified milliseconds and honors cancellation.",
}

// Only suggest a replacement if the window exports that function.
var defaultMemberHints = map[string]struct{ module, method, args string }{
	"readFileSync":  {"fs", "read", "path"},
	"readFile":      {"fs", "read", "path"},
	"writeFileSync": {"fs", "write", "path, content"},
	"writeFile":     {"fs", "write", "path, content"},
	"readdirSync":   {"fs", "list", "dir"},
	"readdir":       {"fs", "list", "dir"},
	"existsSync":    {"fs", "stat", "path"},
	"mkdirSync":     {"fs", "mkdir", "dir"},
	"statSync":      {"fs", "stat", "path"},
	"unlinkSync":    {"fs", "remove", "path"},
	"execSync":      {"exec", "run", "cmd, args"},
	"spawnSync":     {"exec", "run", "cmd, args"},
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
	if doc.Builtin || doc.Native {
		if r.nativeHostDocs == nil {
			r.nativeHostDocs = make(map[weak.Pointer[goja.Object]]hostDoc)
		}
		r.nativeHostDocs[weak.Make(obj)] = doc
		return
	}
	if r.inputHostDocs == nil {
		r.inputHostDocs = make(map[*goja.Object]hostDoc)
	}
	if _, exists := r.inputHostDocs[obj]; !exists {
		if len(r.inputHostOrder) >= maxInputHostDocsCap {
			oldest := r.inputHostOrder[0]
			r.inputHostOrder[0] = nil
			r.inputHostOrder = r.inputHostOrder[1:]
			delete(r.inputHostDocs, oldest)
		}
		r.inputHostOrder = append(r.inputHostOrder, obj)
	}
	r.inputHostDocs[obj] = doc
}

func (r *Runtime) lookupHostDoc(obj *goja.Object) (hostDoc, bool) {
	if obj == nil {
		return hostDoc{}, false
	}
	// Avoid registering weak pointers for arbitrary data visited by help().
	if _, callable := goja.AssertFunction(obj); !callable {
		return hostDoc{}, false
	}
	if doc, ok := r.nativeHostDocs[weak.Make(obj)]; ok {
		if doc.delegate != nil && !doc.delegate.current(r) {
			return hostDoc{}, false
		}
		if (doc.packageName != "" && !VisibleModuleName(doc.packageName, r.redact)) ||
			(doc.packageMember != "" && r.redact != nil &&
				(len(doc.packageMember) > maxHelpBytes+previewRedactSlackBytes || r.redact(doc.packageMember) != doc.packageMember)) {
			return hostDoc{}, false
		}
		if doc.Native {
			if name, _, found := strings.Cut(doc.Name, "."); found && !r.globalAttached(name) {
				return hostDoc{}, false
			}
		}
		return doc, true
	}
	if doc, ok := r.inputHostDocs[obj]; ok {
		return doc, true
	}
	if _, callable := goja.AssertFunction(obj); callable && r.getRequireDoc != nil {
		if v, err := r.getRequireDoc(goja.Undefined(), obj); err == nil && !goja.IsUndefined(v) {
			doc, ok := v.Export().(hostDoc)
			return doc, ok
		}
	}
	return hostDoc{}, false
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
		r.installSearch(vm, obj)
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
		if r.loop.reloadAborted() || (ownerScope != nil && ownerScope.aborted.Load()) {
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

// --- Trap-free, getter-free, prototype-pollution-proof property inspection helpers ---

func (r *Runtime) safeOwnPropNamesWithSurrogates(vm *goja.Runtime, obj *goja.Object, limit int) ([]string, map[int]bool, int, bool) {
	return r.readOwnPropNames(vm, obj, limit, false)
}

func (r *Runtime) readOwnPropNames(vm *goja.Runtime, obj *goja.Object, limit int, forHelp bool) ([]string, map[int]bool, int, bool) {
	if obj == nil || isJSProxy(obj) || r.safeOwnNamesFn == nil {
		return nil, nil, 0, false
	}
	res, err := safeCallCallable(r.safeOwnNamesFn, goja.Undefined(), obj, vm.ToValue(limit))
	if err != nil || res == nil || goja.IsUndefined(res) || goja.IsNull(res) {
		return nil, nil, 0, false
	}
	outObj, ok := res.(*goja.Object)
	if !ok {
		return nil, nil, 0, false
	}
	// outObj has a null prototype (Object.create(null)), so Get() never touches Object.prototype.
	totalVal := outObj.Get("total")
	lenVal := outObj.Get("len")
	if totalVal == nil || lenVal == nil {
		return nil, nil, 0, false
	}
	total := int(totalVal.ToInteger())
	n := int(lenVal.ToInteger())
	if n < 0 {
		n = 0
	}
	out := make([]string, 0, min(n, maxDirItems+1))
	var loneIdx map[int]bool
	remaining := maxHelpBytes
	for i := range n {
		raw, ok := outObj.Get(strconv.Itoa(i)).(goja.String)
		if !ok {
			continue
		}
		if forHelp {
			// Keep only complete, addressable names. Snapshot serialization
			// handles lone surrogates separately and has its own budgets.
			key, fits := fitJSString(raw, r.importedStringType(vm), remaining)
			if fits && !hasLoneSurrogate(raw, key) {
				out = append(out, key)
				remaining -= len(key)
			}
			continue
		}
		key := raw.String()
		if hasLoneSurrogate(raw, key) {
			// Keep the original JS key for the enumerability check. A Go
			// string would conflate it with a real replacement character.
			info := r.safeOwnPropDescKey(obj, raw)
			if info.readErr != nil && !info.exists {
				return nil, nil, 0, false
			}
			if info.enumerable {
				if loneIdx == nil {
					loneIdx = make(map[int]bool)
				}
				loneIdx[len(out)] = true
			}
		}
		out = append(out, key)
	}
	return out, loneIdx, total, true
}

func (r *Runtime) safeOwnPropNames(vm *goja.Runtime, obj *goja.Object, limit int) ([]string, int, bool) {
	names, _, total, ok := r.readOwnPropNames(vm, obj, limit, true)
	return names, total, ok
}

// Preserve the original JS key for lookups. Its display string may replace
// unpaired UTF-16 surrogates with U+FFFD, which can be a different own key.
type ownPropKey struct {
	name string
	raw  goja.String
}

func (r *Runtime) safeOwnPropKeys(vm *goja.Runtime, obj *goja.Object, limit int) ([]ownPropKey, int, bool) {
	return r.readOwnPropKeys(vm, obj, limit, true)
}

// Snapshot validation must inspect all original keys up to the inspection
// cap. Presentation budgets only apply to the keys shown in help.
func (r *Runtime) readOwnPropKeys(vm *goja.Runtime, obj *goja.Object, limit int, forHelp bool) ([]ownPropKey, int, bool) {
	if obj == nil || isJSProxy(obj) || r.safeOwnNamesFn == nil {
		return nil, 0, false
	}
	res, err := safeCallCallable(r.safeOwnNamesFn, goja.Undefined(), obj, vm.ToValue(limit))
	outObj, ok := res.(*goja.Object)
	if err != nil || !ok {
		return nil, 0, false
	}
	// The captured helper returns an object with a null prototype.
	totalVal, lenVal := outObj.Get("total"), outObj.Get("len")
	if totalVal == nil || lenVal == nil {
		return nil, 0, false
	}
	n := max(0, int(lenVal.ToInteger()))
	out := make([]ownPropKey, 0, min(n, maxDirItems+1))
	remaining := maxHelpBytes
	for i := range n {
		if raw, ok := outObj.Get(strconv.Itoa(i)).(goja.String); ok {
			if !forHelp {
				out = append(out, ownPropKey{raw.String(), raw})
				continue
			}
			if key, fits := fitJSString(raw, r.importedStringType(vm), remaining); fits {
				out = append(out, ownPropKey{key, raw})
				remaining -= len(key)
			}
		}
	}
	return out, int(totalVal.ToInteger()), true
}

type ownPropInfo struct {
	exists         bool
	enumerable     bool
	isAccessor     bool
	accessorLabel  string
	getter, setter goja.Value
	value          goja.Value
	readErr        error
}

func (r *Runtime) safeOwnPropDesc(vm *goja.Runtime, obj *goja.Object, key string) ownPropInfo {
	return r.safeOwnPropDescKey(obj, vm.ToValue(key))
}

func (r *Runtime) safeOwnPropDescKey(obj *goja.Object, key goja.Value) ownPropInfo {
	if obj == nil || isJSProxy(obj) || r.safeGetOwnDescFn == nil {
		return ownPropInfo{readErr: errors.New("descriptor inspection unavailable")}
	}
	// Goja can read user-defined name and message getters for a lazy stack.
	if obj.ClassName() == "Error" && key.String() == "stack" {
		return ownPropInfo{readErr: errors.New("cannot safely inspect Error.stack")}
	}
	res, err := safeCallCallable(r.safeGetOwnDescFn, goja.Undefined(), obj, key)
	if err != nil {
		return ownPropInfo{readErr: err}
	}
	if res == nil || goja.IsUndefined(res) || goja.IsNull(res) {
		return ownPropInfo{exists: false}
	}
	// res has a null prototype (Object.create(null)), so Get() NEVER walks Object.prototype.
	descObj, ok := res.(*goja.Object)
	if !ok {
		return ownPropInfo{readErr: errors.New("unexpected descriptor object")}
	}
	enumerable := false
	if enumVal := descObj.Get("enumerable"); enumVal != nil {
		enumerable = enumVal.ToBoolean()
	}
	isAccessor := false
	if accVal := descObj.Get("isAccessor"); accVal != nil {
		isAccessor = accVal.ToBoolean()
	}
	if isAccessor {
		getter, setter := descObj.Get("getter"), descObj.Get("setter")
		hasGet, hasSet := !goja.IsUndefined(getter), !goja.IsUndefined(setter)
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
			getter:        getter,
			setter:        setter,
		}
	}
	// An explicit JS undefined is a non-nil goja.Value. A missing value
	// means the helper could verify ownership but not the descriptor kind.
	info := ownPropInfo{exists: true, enumerable: enumerable, value: descObj.Get("value")}
	if info.value == nil {
		info.readErr = errors.New("cannot safely distinguish an empty accessor")
	}
	return info
}

func (r *Runtime) safeFuncName(vm *goja.Runtime, obj *goja.Object) string {
	info := r.safeOwnPropDesc(vm, obj, "name")
	js, ok := info.value.(goja.String)
	if !ok {
		return ""
	}
	name, fits := fitJSString(js, r.importedStringType(vm), maxHelpBytes)
	if !fits {
		return "…"
	}
	return name
}

func (r *Runtime) safeArrayLength(vm *goja.Runtime, obj *goja.Object) (int64, bool) {
	info := r.safeOwnPropDesc(vm, obj, "length")
	if info.readErr != nil || !info.exists || info.isAccessor || info.value == nil || !goja.IsNumber(info.value) {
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

func (r *Runtime) listSlotsOnLoop(vm *goja.Runtime) ([]slotEntry, error) {
	if r.listSlotsFn == nil {
		return nil, errors.New("slot enumeration helper unavailable")
	}
	val, err := safeCallCallable(r.listSlotsFn, goja.Undefined())
	if err != nil {
		return nil, err
	}
	if val == nil || goja.IsUndefined(val) || goja.IsNull(val) {
		return nil, errors.New("slot enumeration returned empty result")
	}
	arrObj, ok := val.(*goja.Object)
	if !ok {
		return nil, errors.New("slot enumeration returned non-object")
	}
	// arrObj has null prototype (Object.create(null)) with own "len" and numeric keys.
	lenVal := arrObj.Get("len")
	if lenVal == nil || goja.IsUndefined(lenVal) {
		return nil, errors.New("slot enumeration missing length")
	}
	n := int(lenVal.ToInteger())
	if n < 0 {
		n = 0
	}
	out := make([]slotEntry, 0, min(n, 256))
	for i := range n {
		item := arrObj.Get(strconv.Itoa(i))
		itemObj, ok := item.(*goja.Object)
		if !ok {
			continue
		}
		// itemObj has null prototype (Object.create(null)).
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
	return out, nil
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
	lenVal := arrObj.Get("len")
	if lenVal == nil || goja.IsUndefined(lenVal) {
		return nil
	}
	n := int(lenVal.ToInteger())
	if n < 0 {
		n = 0
	}
	out := make([]string, 0, min(n, 64))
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
	for b := range defaultWindowBuiltins {
		if !strings.Contains(b, ".") {
			seen[b] = struct{}{}
		}
	}
	for _, name := range r.helpGlobals(vm) {
		seen[name] = struct{}{}
	}
	seen["_"] = struct{}{}
	seen["_error"] = struct{}{}
	for _, h := range r.listHistoryVarsOnLoop() {
		seen[h] = struct{}{}
	}
	if slots, err := r.listSlotsOnLoop(vm); err == nil {
		for _, s := range slots {
			seen[s.name] = struct{}{}
		}
	}

	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	slices.Sort(out)
	return boundedDir(out, len(out))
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
	names, total, ok := r.safeOwnPropNames(vm, obj, maxDirItems)
	if !ok {
		return nil
	}
	slices.Sort(names)
	return boundedDir(names, total)
}

// Leave room for a continuation hint. A clipped name could refer to a
// completely different property, so omit whole names instead.
func boundedDir(names []string, total int) []string {
	remaining := maxHelpBytes - 128
	n := 0
	for _, name := range names {
		if n == maxDirItems {
			break
		}
		if len(name)+3 > remaining {
			continue
		}
		// Include quotes and escapes in the serialized array's budget.
		if size := len(jsStringLiteral(name)) + 1; size <= remaining {
			remaining -= size
			names[n] = name
			n++
		}
	}
	if n < total {
		return append(names[:n], fmt.Sprintf("... (%d more). Use help(value) on a known member.", total-n))
	}
	return names[:n]
}
