package moengine

import (
	"context"
	"testing"

	"github.com/MoeForge/moejs"
)

// TestArrayMetadataCannotShadowPrototypeMethods verifies that reservedArrayProperty
// rejects names present on any object installed into Array.prototype's prototype
// chain — including MoeJS lazy FromGo host-node maps, ordinary method prototypes,
// and accessor prototypes — without triggering Object.prototype.value setters or
// prototype getters.
func TestArrayMetadataCannotShadowPrototypeMethods(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	ready := make(chan error, 1)
	r.Loop().RunOnLoop(func(vm *moejs.Runtime) {
		rlm := vm.Realm()
		// 1. Lazy FromGo host-node map prototype.
		hostMapVal, err := rlm.FromGo(map[string]any{"count": 1, "Page": "from-host-map"})
		if err != nil {
			ready <- err
			return
		}
		// 2. Ordinary prototype object with data property + callable method.
		methodProto := rlm.NewObject()
		_ = defineDataProp(rlm, methodProto, "count", moejs.Int(1), true, true, true)
		_ = defineDataProp(rlm, methodProto, "Page", objVal(makeHostFunc(rlm, "Page", 0, func(*moejs.Realm, moejs.Value, []moejs.Value) (moejs.Value, error) {
			return strVal("method"), nil
		})), true, true, true)

		arr := rlm.NewArrayFromSlice([]moejs.Value{hostMapVal, objVal(methodProto)})
		ready <- defineGlobalProp(rlm, "protos", objVal(arr))
	})
	if err := <-ready; err != nil {
		t.Fatal(err)
	}

	host := func(_ context.Context, args []any) (any, error) {
		name := args[0].(string)
		return HostResult{
			Value:           []any{},
			ArrayProperties: map[string]any{name: 42},
			SourceWarning:   &SourceWarning{Source: name},
		}, nil
	}
	got := mustEval(t, r, `
		let rejected = 0, writes = 0, getterReads = 0;
		const original = Object.getPrototypeOf(Array.prototype);
		const accessorProto = { count: 1 };
		Object.defineProperty(accessorProto, "Page", {
			configurable: true,
			get() { getterReads++; return "getter"; }
		});
		Object.defineProperty(Object.prototype, "value", {
			configurable: true, set() { writes++ }
		});
		for (const protoObj of [...protos, accessorProto]) {
			Object.setPrototypeOf(Array.prototype, protoObj);
			for (const fn of [inputs.sync, inputs.async]) {
				for (const name of ["Page", "count"]) {
					try { await fn(name) } catch (e) {
						if (e.message.includes("reserved")) rejected++;
					}
				}
				const rows = await fn("label");
				if (rows.label !== 42 || rows.count !== 1) throw Error("lost prototype");
			}
		}
		delete Object.prototype.value;
		Object.setPrototypeOf(Array.prototype, original);
		return [rejected, writes, getterReads].join("/");
	`, map[string]any{"sync": NewSyncFunc("sync", host), "async": NewFunc("async", host)})
	if got.Value != "12/0/0" || len(got.SourceWarnings) != 1 || got.SourceWarnings[0].Source != "label" {
		t.Fatalf("prototype shadow check: %+v", got)
	}
}
