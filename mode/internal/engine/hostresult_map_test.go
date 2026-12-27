package engine

import (
	"context"
	"testing"

	"github.com/dop251/goja"
)

type arrayProtoMap map[string]int

func (*arrayProtoMap) Page() string { return "method" }

func TestArrayMetadataCannotShadowGoMapMethod(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ready := make(chan error, 1)
	r.Loop().RunOnLoop(func(vm *goja.Runtime) {
		m := arrayProtoMap{"count": 1}
		ready <- vm.Set("maps", vm.NewArray(&m, m))
	})
	if err := <-ready; err != nil {
		t.Fatal(err)
	}
	host := func(_ context.Context, args []any) (any, error) {
		name := args[0].(string)
		return HostResult{Value: []any{}, ArrayProperties: map[string]any{name: 42},
			SourceWarning: &SourceWarning{Source: name}}, nil
	}
	got := mustEval(t, r, `
		let rejected = 0, writes = 0;
		const original = Object.getPrototypeOf(Array.prototype);
		Object.defineProperty(Object.prototype, "value", {
			configurable: true, set() { writes++ }
		});
		for (const protoMap of maps) {
			Object.setPrototypeOf(Array.prototype, protoMap);
			for (const fn of [inputs.sync, inputs.async]) {
				for (const name of ["Page", "count"]) {
					try { await fn(name) } catch (e) {
						if (e.message.includes("reserved")) rejected++;
					}
				}
				const rows = await fn("label");
				if (rows.label !== 42 || rows.Page() !== "method") throw Error("lost prototype");
			}
		}
		delete Object.prototype.value;
		Object.setPrototypeOf(Array.prototype, original);
		return rejected + "/" + writes;
	`, map[string]any{"sync": NewSyncFunc("sync", host), "async": NewFunc("async", host)})
	if got.Value != "8/0" || len(got.SourceWarnings) != 1 || got.SourceWarnings[0].Source != "label" {
		t.Fatalf("map prototype: %+v", got)
	}
}
