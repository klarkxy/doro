package engine

import (
	"context"
	"errors"
	"slices"
	"strings"
	"weak"

	"github.com/MoeForge/moejs"
	moejsengine "github.com/MoeForge/moejs/engine"
)

// LiveSnapshot is host data, not an archive. History is in binding order
// (an outer call can finish after a nested call with a larger sequence).
type LiveSnapshot struct {
	Bindings       []BindingSnapshot
	Previews       map[string][]byte // display-only JSON for non-restorable values
	History        []string
	AutoUnderscore bool
	Globals        map[string][]string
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

func (r *Runtime) liveNames(vm *moejs.Runtime, out *LiveSnapshot) {
	out.Globals = make(map[string][]string)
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
			}
		}
		slices.Sort(methods)
		out.Globals[name] = methods
	}
	for _, key := range r.listHistoryVarsOnLoop() {
		prop := r.safeOwnPropDesc(vm, global, key)
		if prop.exists && !prop.isAccessor && prop.readErr == nil {
			out.History = append(out.History, key)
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
		for _, s := range slots {
			if ctx.Err() != nil || r.closed.Load() {
				return
			}
			out.Bindings = append(out.Bindings, r.snapshotSlotOnLoop(ctx, vm, s, opts, &total, out.Previews))
		}
		if ctx.Err() == nil && !r.closed.Load() {
			r.liveNames(vm, &out)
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
			if redact(raw) != raw {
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
