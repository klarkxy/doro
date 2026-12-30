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

	"github.com/MoeForge/moejs"
	moejsengine "github.com/MoeForge/moejs/engine"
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
	Name        string `json:"name"`
	Reason      string `json:"reason"`
	OwnerModule string `json:"owner_module,omitempty"`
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
	exports  *moejs.Object
	member   string
	delegate *lazyHelpMember
}

type moduleDoc struct {
	Name   string
	Global bool
}

type exitInterrupt struct {
	scopeID int64
	code    int
}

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

func (r *Runtime) recordHostDoc(obj *moejs.Object, doc hostDoc) {
	if obj == nil {
		return
	}
	if doc.Builtin || doc.Native {
		if r.nativeHostDocs == nil {
			r.nativeHostDocs = make(map[weak.Pointer[moejs.Object]]hostDoc)
		}
		r.nativeHostDocs[weak.Make(obj)] = doc
		return
	}
	if r.inputHostDocs == nil {
		r.inputHostDocs = make(map[*moejs.Object]hostDoc)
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

func (r *Runtime) lookupHostDoc(obj *moejs.Object) (hostDoc, bool) {
	if obj == nil || !obj.IsCallable() {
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
	if r.requireDocs != nil {
		if doc, ok := r.requireDocs[weak.Make(obj)]; ok {
			return doc, true
		}
	}
	return hostDoc{}, false
}

func (r *Runtime) recordRequireDoc(obj *moejs.Object, doc hostDoc) {
	if obj == nil {
		return
	}
	if r.requireDocs == nil {
		r.requireDocs = make(map[weak.Pointer[moejs.Object]]hostDoc)
	}
	r.requireDocs[weak.Make(obj)] = doc
}

func (r *Runtime) recordModuleDoc(obj *moejs.Object, doc moduleDoc) {
	if obj == nil {
		return
	}
	if r.modDocs == nil {
		r.modDocs = make(map[*moejs.Object]moduleDoc)
	}
	r.modDocs[obj] = doc
}

// installBuiltins registers help, dir, sleep, and exit globals on vm.
// Must be called on the event loop goroutine during Runtime initialization.
func (r *Runtime) installBuiltins(vm *moejs.Runtime) {
	realm := vm.Realm()

	helpFn := makeHostFunc(realm, "help", 1, func(rlm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		if len(args) == 0 || args[0].IsUndefined() {
			return strVal(r.formatGlobalHelp(vm)), nil
		}
		return strVal(r.formatValueHelp(vm, args[0])), nil
	})
	r.installSearch(vm, helpFn)
	r.recordHostDoc(helpFn, hostDoc{
		Name:        "help([x])",
		Description: "Inspect available modules, globals, builtins, or a specific function/module/value (read-only, bounded, no getters/Proxy traps)",
		Sync:        true,
		Builtin:     true,
	})
	_ = defineGlobalProp(realm, "help", objVal(helpFn))

	dirFn := makeHostFunc(realm, "dir", 1, func(rlm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		var names []string
		if len(args) == 0 || args[0].IsUndefined() {
			names = r.listWindowSymbols(vm)
		} else {
			names = r.dirValue(vm, args[0])
		}
		elems := make([]moejs.Value, len(names))
		for i, n := range names {
			elems[i] = strVal(n)
		}
		return objVal(rlm.NewArrayFromSlice(elems)), nil
	})
	r.recordHostDoc(dirFn, hostDoc{
		Name:        "dir([x])",
		Description: "Return sorted visible window symbols (0 args) or own property names of x without invoking getters or Proxy traps",
		Sync:        true,
		Builtin:     true,
	})
	_ = defineGlobalProp(realm, "dir", objVal(dirFn))

	sleepFn := makeHostFunc(realm, "sleep", 1, func(rlm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		pVal, resolve, reject := vm.NewPromise()
		var delay time.Duration
		if len(args) > 0 && !args[0].IsUndefined() {
			arg := args[0]
			if !arg.IsNumber() {
				_ = reject(objVal(newTypeError(rlm, "sleep(ms) expects a non-negative finite number")))
				return pVal, nil
			}
			f := arg.AsNumber()
			if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
				_ = reject(objVal(newTypeError(rlm, "sleep(ms) expects a non-negative finite number")))
				return pVal, nil
			}
			if f > maxTimerDelayMs {
				f = maxTimerDelayMs
			}
			delay = time.Duration(int64(f)) * time.Millisecond
		}

		var ownerScope *evalScope
		origin := asyncScope{id: r.loop.CurrentExecScope(), hosts: r.loop.execScope.hosts}
		if !r.loop.IsBackgroundExecution() {
			ownerScope = r.getScope(origin.id)
		}
		if r.loop.reloadAborted() || (ownerScope != nil && ownerScope.aborted.Load()) {
			return pVal, nil
		}

		r.loop.scheduleCallback(origin, delay, func(*moejs.Runtime) {
			if ownerScope != nil && ownerScope.aborted.Load() {
				return
			}
			_ = resolve(moejs.Undefined())
		})
		return pVal, nil
	})
	r.recordHostDoc(sleepFn, hostDoc{
		Name:        "sleep(ms)",
		Description: "Return a Promise that resolves after ms milliseconds; honors soft-interrupt cancellation",
		Sync:        false,
		Builtin:     true,
	})
	_ = defineGlobalProp(realm, "sleep", objVal(sleepFn))

	exitFn := makeHostFunc(realm, "exit", 1, func(rlm *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		code := 0
		if len(args) > 0 && !args[0].IsUndefined() {
			arg := args[0]
			if !arg.IsNumber() {
				return moejs.Undefined(), throwTypeError(rlm, "exit(code) expects an integer exit code")
			}
			f := arg.AsNumber()
			if math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f || f < math.MinInt32 || f > math.MaxInt32 {
				return moejs.Undefined(), throwTypeError(rlm, "exit(code) expects a 32-bit integer exit code")
			}
			code = int(f)
		}

		return r.triggerExitOnLoop(code)
	})
	r.recordHostDoc(exitFn, hostDoc{
		Name:        "exit([code])",
		Description: "Stop the current turn and signal exit with optional integer status code (handled by host frontend)",
		Sync:        true,
		Builtin:     true,
	})
	_ = defineGlobalProp(realm, "exit", objVal(exitFn))
}

func (r *Runtime) triggerExitOnLoopForScope(scope *evalScope, code int) (moejs.Value, error) {
	if scope == nil || scope.outcomeSent.Load() {
		return moejs.Undefined(), nil
	}
	scope.triggerExit(r.loop, code)
	intr := exitInterrupt{scopeID: scope.scopeID, code: code}
	r.loop.SelfInterrupt(scope.scopeID, intr)
	return moejs.Undefined(), &moejs.InterruptedError{Value: intr}
}

func (r *Runtime) triggerExitOnLoop(code int) (moejs.Value, error) {
	if !r.loop.IsBackgroundExecution() {
		seq := r.loop.CurrentExecScope()
		if scope := r.getScope(seq); scope != nil {
			return r.triggerExitOnLoopForScope(scope, code)
		}
	}
	if r.esmLoader != nil && r.loop != nil && r.loop.realm != nil {
		if modOrigin, _, ok := r.esmLoader.activeModuleEvalOrigin(r.loop.realm); ok {
			if scope := r.getScope(modOrigin.id); scope != nil && !scope.outcomeSent.Load() {
				return r.triggerExitOnLoopForScope(scope, code)
			}
		}
	}
	return moejs.Undefined(), nil
}

// --- Trap-free, getter-free, prototype-pollution-proof property inspection helpers ---
// MoeJS provides direct trap-free Go APIs on *moejs.Object (OwnPropertyKeys, GetOwnProperty),
// so non-Proxy objects can be inspected directly without touching Object.prototype or invoking getters.

// ownPropKey preserves the original JS string key alongside its Go display string.
type ownPropKey struct {
	name string
	raw  *moejsengine.String
}

type ownPropInfo struct {
	exists         bool
	enumerable     bool
	isAccessor     bool
	accessorLabel  string
	getter, setter moejs.Value
	value          moejs.Value
	readErr        error
}

func (r *Runtime) safeOwnPropNamesWithSurrogates(vm *moejs.Runtime, obj *moejs.Object, limit int) ([]string, map[int]bool, int, bool) {
	return r.readOwnPropNames(vm, obj, limit, false)
}

func (r *Runtime) readOwnPropNames(vm *moejs.Runtime, obj *moejs.Object, limit int, forHelp bool) ([]string, map[int]bool, int, bool) {
	if obj == nil || isJSProxy(obj) {
		return nil, nil, 0, false
	}
	// Avoid allocating millions of index keys for large TypedArrays when a bounded
	// limit is requested (e.g. dir(new Uint8Array(32*1024*1024))).
	if obj.Class() == moejsengine.ClassTypedArray && limit > 0 {
		if elems, ok := obj.TypedArrayElements(); ok {
			elemLen := reflect.ValueOf(elems).Len()
			if elemLen > limit {
				out := make([]string, 0, min(limit, maxDirItems+1))
				remaining := maxHelpBytes
				for i := range limit {
					name := strconv.Itoa(i)
					if forHelp {
						if len(name) > remaining {
							break
						}
						remaining -= len(name)
					}
					out = append(out, name)
				}
				return out, nil, elemLen, true
			}
		}
	}
	keys := obj.OwnPropertyKeys()
	outCap := len(keys)
	if limit > 0 && outCap > limit {
		outCap = limit
	}
	out := make([]string, 0, min(outCap, maxDirItems+1))
	var loneIdx map[int]bool
	remaining := maxHelpBytes
	total := 0
	for _, k := range keys {
		if k.IsSymbol() || k.IsPrivate() {
			continue
		}
		total++
		if limit > 0 && len(out) >= limit {
			continue
		}
		var name string
		if k.IsString() {
			rawStr := k.String()
			if forHelp {
				key, fits := fitJSString(rawStr, remaining)
				if fits && !hasLoneSurrogate(rawStr, key) {
					out = append(out, key)
					remaining -= len(key)
				}
				continue
			}
			name = rawStr.GoString()
			if hasLoneSurrogate(rawStr, name) {
				desc, ok := obj.GetOwnProperty(k)
				if ok && desc.Enumerable() {
					if loneIdx == nil {
						loneIdx = make(map[int]bool)
					}
					loneIdx[len(out)] = true
				}
			}
		} else {
			name = strconv.FormatUint(uint64(k.Index()), 10)
			if forHelp {
				if len(name) <= remaining {
					out = append(out, name)
					remaining -= len(name)
				}
				continue
			}
		}
		out = append(out, name)
	}
	return out, loneIdx, total, true
}

func (r *Runtime) safeOwnPropNames(vm *moejs.Runtime, obj *moejs.Object, limit int) ([]string, int, bool) {
	names, _, total, ok := r.readOwnPropNames(vm, obj, limit, true)
	return names, total, ok
}

func (r *Runtime) safeOwnPropKeys(vm *moejs.Runtime, obj *moejs.Object, limit int) ([]ownPropKey, int, bool) {
	return r.readOwnPropKeys(vm, obj, limit, true, nil)
}

func (r *Runtime) readOwnPropKeys(vm *moejs.Runtime, obj *moejs.Object, limit int, forHelp bool, budget *snapshotConvertState) ([]ownPropKey, int, bool) {
	if obj == nil || isJSProxy(obj) {
		return nil, 0, false
	}
	// Match readOwnPropNames: avoid allocating millions of index keys for large
	// TypedArrays when a bounded limit is requested.
	if obj.Class() == moejsengine.ClassTypedArray && limit > 0 {
		if elems, ok := obj.TypedArrayElements(); ok {
			elemLen := reflect.ValueOf(elems).Len()
			if elemLen > limit {
				out := make([]ownPropKey, 0, min(limit, maxDirItems+1))
				remaining := maxHelpBytes
				for i := range limit {
					name := strconv.Itoa(i)
					if forHelp {
						if len(name) > remaining {
							break
						}
						remaining -= len(name)
					}
					out = append(out, ownPropKey{name: name, raw: moejsengine.FromGoString(name)})
				}
				return out, elemLen, true
			}
		}
	}
	keys := obj.OwnPropertyKeys()
	if budget != nil && budget.live {
		if budget.prechargedObj == obj {
			budget.prechargedObj = nil
		} else if !budget.chargeKeys(len(keys)) {
			return nil, 0, false
		}
	}
	outCap := len(keys)
	if limit > 0 && outCap > limit {
		outCap = limit
	}
	out := make([]ownPropKey, 0, min(outCap, maxDirItems+1))
	remaining := maxHelpBytes
	total := 0
	for _, k := range keys {
		if k.IsSymbol() || k.IsPrivate() {
			continue
		}
		total++
		if limit > 0 && len(out) >= limit {
			continue
		}
		var raw *moejsengine.String
		if k.IsString() {
			raw = k.String()
		} else {
			raw = moejsengine.FromGoString(strconv.FormatUint(uint64(k.Index()), 10))
		}
		if !forHelp {
			if budget != nil && budget.live {
				// Defer decoding key strings until enumerability and byte budgets are checked.
				out = append(out, ownPropKey{raw: raw})
			} else {
				out = append(out, ownPropKey{name: raw.GoString(), raw: raw})
			}
			continue
		}
		if key, fits := fitJSString(raw, remaining); fits {
			out = append(out, ownPropKey{name: key, raw: raw})
			remaining -= len(key)
		}
	}
	return out, total, true
}

func (r *Runtime) safeOwnPropDesc(vm *moejs.Runtime, obj *moejs.Object, key string) ownPropInfo {
	return r.safeOwnPropDescKey(vm.Realm().KeyFromGoString(key), obj)
}

func (r *Runtime) safeOwnPropDescKey(key moejsengine.PropertyKey, obj *moejs.Object) ownPropInfo {
	if obj == nil || isJSProxy(obj) {
		return ownPropInfo{readErr: errors.New("descriptor inspection unavailable")}
	}
	desc, ok := obj.GetOwnProperty(key)
	if !ok {
		return ownPropInfo{exists: false}
	}
	if desc.IsAccessorDescriptor() {
		hasGet := !desc.Get.IsUndefined() && !desc.Get.IsHole()
		hasSet := !desc.Set.IsUndefined() && !desc.Set.IsHole()
		label := "[Getter]"
		if hasGet && hasSet {
			label = "[Getter/Setter]"
		} else if hasSet {
			label = "[Setter]"
		}
		return ownPropInfo{
			exists:        true,
			enumerable:    desc.Enumerable(),
			isAccessor:    true,
			accessorLabel: label,
			getter:        desc.Get,
			setter:        desc.Set,
		}
	}
	return ownPropInfo{
		exists:     true,
		enumerable: desc.Enumerable(),
		value:      desc.Value,
	}
}

func (r *Runtime) safeFuncName(vm *moejs.Runtime, obj *moejs.Object) string {
	info := r.safeOwnPropDesc(vm, obj, "name")
	if info.readErr != nil || !info.exists || info.isAccessor || !info.value.IsString() {
		return ""
	}
	name, fits := fitJSString(info.value.AsString(), maxHelpBytes)
	if !fits {
		return "…"
	}
	return name
}

func (r *Runtime) safeArrayLength(vm *moejs.Runtime, obj *moejs.Object) (int64, bool) {
	if obj == nil || isJSProxy(obj) {
		return 0, false
	}
	if obj.Class() == moejsengine.ClassArray {
		return int64(obj.ArrayLength()), true
	}
	info := r.safeOwnPropDesc(vm, obj, "length")
	if info.readErr != nil || !info.exists || info.isAccessor || !info.value.IsNumber() {
		return 0, false
	}
	n := valueToInteger(info.value)
	if n < 0 {
		return 0, false
	}
	return n, true
}

// --- dir() and slot enumeration ---

type slotEntry struct {
	name    string
	isConst bool
	isLive  bool
	value   moejs.Value
}

func (r *Runtime) listSlotsOnLoop(vm *moejs.Runtime) ([]slotEntry, error) {
	return r.readSlots(vm, 0)
}

func (r *Runtime) readSlots(vm *moejs.Runtime, liveLimit int64) ([]slotEntry, error) {
	if r.listSlotsFn == nil {
		return nil, errors.New("slot enumeration helper unavailable")
	}
	realm := vm.Realm()
	val, err := callObj(realm, r.listSlotsFn, moejs.Undefined(), moejs.Int(liveLimit))
	if err != nil {
		return nil, err
	}
	if !val.IsObject() {
		return nil, errors.New("slot enumeration returned non-object")
	}
	arrObj := val.AsObject()
	lenVal, ok := arrObj.GetOwnDataValue(realm.KeyFromGoString("len"))
	if !ok || !lenVal.IsNumber() {
		return nil, errors.New("slot enumeration missing length")
	}
	n := int(valueToInteger(lenVal))
	if n < 0 {
		n = 0
	}
	out := make([]slotEntry, 0, min(n, 256))
	nameKey := realm.KeyFromGoString("name")
	constKey := realm.KeyFromGoString("isConst")
	liveKey := realm.KeyFromGoString("isLive")
	valueKey := realm.KeyFromGoString("value")
	for i := range n {
		item, ok := arrObj.GetOwnDataValue(moejsengine.IndexKey(uint32(i)))
		if !ok || !item.IsObject() {
			continue
		}
		itemObj := item.AsObject()
		nameVal, ok := itemObj.GetOwnDataValue(nameKey)
		if !ok || !nameVal.IsString() {
			continue
		}
		isConst := false
		if cVal, ok := itemObj.GetOwnDataValue(constKey); ok {
			isConst = toBoolean(cVal)
		}
		isLive := false
		if lVal, ok := itemObj.GetOwnDataValue(liveKey); ok {
			isLive = toBoolean(lVal)
		}
		slotVal, _ := itemObj.GetOwnDataValue(valueKey)
		out = append(out, slotEntry{
			name:    nameVal.AsString().GoString(),
			isConst: isConst,
			isLive:  isLive,
			value:   slotVal,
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
	realm := r.loop.realm
	val, err := callObj(realm, r.listHistoryFn, moejs.Undefined())
	if err != nil || !val.IsObject() {
		return nil
	}
	arrObj := val.AsObject()
	lenVal, ok := arrObj.GetOwnDataValue(realm.KeyFromGoString("len"))
	if !ok || !lenVal.IsNumber() {
		return nil
	}
	n := int(valueToInteger(lenVal))
	if n < 0 {
		n = 0
	}
	out := make([]string, 0, min(n, 64))
	for i := range n {
		v, ok := arrObj.GetOwnDataValue(moejsengine.IndexKey(uint32(i)))
		if ok && v.IsString() {
			out = append(out, v.AsString().GoString())
		}
	}
	return out
}

func (r *Runtime) listWindowSymbols(vm *moejs.Runtime) []string {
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

func (r *Runtime) dirValue(vm *moejs.Runtime, v moejs.Value) []string {
	if !v.IsObject() {
		return nil
	}
	obj := v.AsObject()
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
