package engine

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"weak"

	"github.com/MoeForge/moejs"
	moejsengine "github.com/MoeForge/moejs/engine"

	"github.com/klarkxy/doro/mode/internal/modules"
)

// LiveSnapshot is host data, not an archive. History is in binding order
// (an outer call can finish after a nested call with a larger sequence).
type LiveSnapshot struct {
	Bindings       []BindingSnapshot
	Previews       map[string][]byte // display-only JSON for non-restorable values
	History        []string
	AutoUnderscore bool
	Globals        map[string][]string
	Modules        map[string]string // currently visible name -> resolved kind
	Signatures     map[string]map[string]string
	Partial        bool
}

// Remember only identity, never keep a replaced object alive for inspection.
type inspectionGlobal struct {
	original weak.Pointer[moejs.Object]
	methods  map[string]weak.Pointer[moejs.Object]
}

// Called only during initialization and trusted bootstrap. A preset may
// replace console methods or install JS packages as global shortcuts.
func (r *Runtime) captureInspectionGlobals(vm *moejs.Runtime) {
	r.inspectionGlobals = make(map[string]inspectionGlobal)
	capture := func(name string) {
		prop := r.safeOwnPropDesc(vm, vm.Realm().Global, name)
		if !prop.value.IsObject() || isJSProxy(prop.value.AsObject()) {
			return
		}
		obj := prop.value.AsObject()
		entry := inspectionGlobal{original: weak.Make(obj), methods: make(map[string]weak.Pointer[moejs.Object])}
		names, _, _ := r.safeOwnPropNames(vm, obj, maxHelpItems)
		for _, key := range names {
			member := r.safeOwnPropDesc(vm, obj, key)
			if !member.value.IsObject() {
				continue
			}
			fn := member.value.AsObject()
			if !isJSProxy(fn) && fn.IsCallable() {
				entry.methods[key] = weak.Make(fn)
			}
		}
		r.inspectionGlobals[name] = entry
	}
	for name := range defaultWindowBuiltins {
		if !strings.Contains(name, ".") {
			capture(name)
		}
	}
	for name := range r.bootstrapGlobals {
		capture(name)
	}
}

func (r *Runtime) liveNames(ctx context.Context, vm *moejs.Runtime, out *LiveSnapshot) {
	out.Globals = make(map[string][]string)
	out.Modules = make(map[string]string)
	out.Signatures = make(map[string]map[string]string)
	// Resolve only advertised metadata using the same visibility and
	// already-loaded registration rules as require.available().
	r.modLoader.visibleModulesWhile(ctx.Err, func(m modules.ModuleInfo, _ *modules.NativeModule) bool {
		if ctx.Err() != nil || len(out.Modules) >= 256 {
			out.Partial = true
			return false
		}
		out.Modules[m.Name] = m.Kind
		return true
	})
	for obj, doc := range r.modDocs {
		if doc.Global && r.helpGlobal(vm, doc.Name) == obj {
			out.Globals[doc.Name] = nil
		}
	}
	global := vm.Realm().Global
	for name, startup := range r.inspectionGlobals {
		prop := r.safeOwnPropDesc(vm, global, name)
		if !prop.value.IsObject() || prop.value.AsObject() != startup.original.Value() {
			continue
		}
		var methods []string
		for key, original := range startup.methods {
			member := r.safeOwnPropDesc(vm, prop.value.AsObject(), key)
			if member.value.IsObject() && member.value.AsObject() == original.Value() {
				methods = append(methods, key)
				if doc, ok := r.lookupHostDoc(member.value.AsObject()); ok && doc.Native && r.publicName(doc.Name) {
					if out.Signatures[name] == nil {
						out.Signatures[name] = make(map[string]string)
					}
					out.Signatures[name][key] = doc.Description
				}
			}
		}
		slices.Sort(methods)
		out.Globals[name] = methods
	}
	// Probe only the fixed window-facade member names via O(1) descriptor
	// lookups so custom user objects (e.g. a large unmounted globalThis.doro)
	// never trigger unbounded key enumeration, and merge with any startup list.
	facadeKeys := map[string][]string{
		"session": {"status", "history", "show", "set", "reset", "close", "archive", "restore", "save"},
		"user":    {"name", "status", "ask"},
		"doro":    {"name", "ask", "set", "status", "compact", "forget"},
	}
	for _, name := range []string{"session", "user", "doro"} {
		prop := r.safeOwnPropDesc(vm, global, name)
		if !prop.exists || prop.isAccessor || !prop.value.IsObject() || isJSProxy(prop.value.AsObject()) {
			continue
		}
		obj := prop.value.AsObject()
		methods := slices.Clone(out.Globals[name])
		for _, key := range facadeKeys[name] {
			if slices.Contains(methods, key) {
				continue
			}
			member := r.safeOwnPropDesc(vm, obj, key)
			if member.exists && !member.isAccessor {
				methods = append(methods, key)
			}
		}
		slices.Sort(methods)
		out.Globals[name] = methods
	}
	for _, binding := range r.recentBindings {
		prop := r.safeOwnPropDesc(vm, global, binding.name)
		if prop.exists && !prop.isAccessor && prop.readErr == nil && binding.identity == resultKey(prop.value) {
			out.History = append(out.History, binding.name)
		}
	}
	if r.lastResultRef != "" && r.autoUnderscoreFn != nil {
		auto, err := callObj(vm.Realm(), r.autoUnderscoreFn, moejs.Undefined())
		out.AutoUnderscore = err == nil && toBoolean(auto)
	}
}

// InspectLive reads current bindings and their reference names atomically
// on the loop. The archive path intentionally retains its own slot semantics.
func (r *Runtime) InspectLive(ctx context.Context, opts SnapshotOptions) (LiveSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if r.closed.Load() {
		return LiveSnapshot{}, ErrRuntimeClosed
	}
	const limit = 512
	var out LiveSnapshot
	var readErr error
	err := r.loop.runSyncContext(ctx, func(vm *moejs.Runtime) {
		defer func() {
			if recover() != nil {
				readErr = errors.New("live inspection failed")
			}
		}()
		if ctx.Err() != nil || r.closed.Load() {
			return
		}
		slots, err := r.readSlots(vm, limit+1)
		if err != nil {
			readErr = err
			return
		}
		if len(slots) > limit {
			out.Partial = true
			slots = slots[:limit]
		}
		opts = opts.normalize()
		out.Previews = make(map[string][]byte)
		total := 0
		// Charge descriptor work separately from the byte cap. A large
		// non-enumerable object can be very cheap to serialize repeatedly.
		remainingKeys := maxInspectOwnKeys
		keyCache := make(map[*moejs.Object]int)
		for _, s := range slots {
			if ctx.Err() != nil || r.closed.Load() {
				return
			}
			item := r.snapshotSlotOnLoop(ctx, vm, s, opts, &total, out.Previews, &remainingKeys, keyCache)
			if item.UnarchivedReason == "inspection_budget" || remainingKeys < 0 {
				out.Partial = true
			}
			out.Bindings = append(out.Bindings, item)
		}
		if ctx.Err() == nil && !r.closed.Load() {
			r.liveNames(ctx, vm, &out)
		}
	})
	if err != nil {
		return LiveSnapshot{}, err
	}
	if r.closed.Load() || r.loop.IsClosing() {
		return LiveSnapshot{}, ErrRuntimeClosed
	}
	if err := ctx.Err(); err != nil {
		return LiveSnapshot{}, err
	}
	if readErr != nil {
		return LiveSnapshot{}, readErr
	}
	return out, nil
}

// previewObject only reads native byte storage and own data descriptors.
// Previews are never used for archive restore or as completion receivers.
func (s *snapshotConvertState) previewObject(obj *moejs.Object) (any, bool) {
	if obj.Class() == moejsengine.ClassError {
		fields := make(map[string]string)
		for _, key := range []string{"name", "message"} {
			prop := s.rt.safeOwnPropDesc(s.vm, obj, key)
			if key == "name" && !prop.exists && prop.readErr == nil {
				prop = s.rt.safeOwnPropDesc(s.vm, obj.Proto(), key)
			}
			if prop.value.IsString() && !prop.isAccessor {
				if text, ok := fitJSString(prop.value.AsString(), min(s.maxBytes, 4096)); ok {
					fields[key] = text
				}
			}
		}
		return fields, len(fields) > 0
	}
	if data, ok := obj.BufferData(); ok {
		// Don't transform a protected literal to another representation, or
		// hand JS-owned storage to the host after leaving the event loop.
		meta := map[string]any{"byteLength": len(data)}
		if len(data) > s.maxBytes {
			return meta, true
		}
		if redact := s.rt.redact; redact != nil {
			raw := string(data)
			prefix := raw[:min(len(raw), 32)]
			if redact(raw) != raw || (len(prefix) < len(raw) && redact(prefix) != prefix) {
				return nil, false
			}
		}
		bytes := make([]int, min(len(data), 32))
		for i := range bytes {
			bytes[i] = int(data[i])
		}
		meta["firstBytes"] = bytes
		return meta, true
	}
	return nil, false
}

func (s *snapshotConvertState) circular() (any, string) {
	if !s.live {
		return nil, "circular_reference"
	}
	s.preview = "circular_reference"
	const label = "[Circular]"
	return label, s.addBytes(len(label) + 2)
}

// Use weak identity for heap values so deleting a numbered property releases
// its payload. All keys are comparable and require no user coercion.
type resultBinding struct {
	name     string
	identity any
}

func resultKey(v moejs.Value) any {
	switch v.Type() {
	case moejsengine.TypeObject:
		return weak.Make(v.AsObject())
	case moejsengine.TypeString:
		return weak.Make(v.AsString())
	case moejsengine.TypeBigInt:
		return weak.Make(v.AsBigInt())
	case moejsengine.TypeSymbol:
		return weak.Make(v.AsSymbol())
	case moejsengine.TypeNumber:
		return math.Float64bits(v.AsNumber())
	case moejsengine.TypeBoolean:
		return toBoolean(v)
	default:
		return v.Type()
	}
}

func (r *Runtime) trackResult(name string, v moejs.Value) {
	if name == "" || name == "_" {
		return
	}
	if len(r.recentBindings) == 64 {
		r.recentBindings = slices.Delete(r.recentBindings, 0, 1)
	}
	r.recentBindings = append(r.recentBindings, resultBinding{name, resultKey(v)})
}
