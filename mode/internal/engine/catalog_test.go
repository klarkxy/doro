package engine

import (
	"testing"

	"github.com/dop251/goja"
	"github.com/klarkxy/doro/mode/internal/modules"
)

func TestCatalogAbortedScopeStopsDiscoveryAndMatching(t *testing.T) {
	scope := &evalScope{}
	index := catalogIndex{bounded: true, scope: scope}
	index.collect(func(name string) (*modules.NativeModule, bool) {
		if name != "first" {
			t.Fatal("continued lookup after cancellation")
		}
		return &modules.NativeModule{Discover: func() []modules.Operation {
			scope.aborted.Store(true)
			return []modules.Operation{{Source: "host", Name: "late"}}
		}}, true
	}, []modules.ModuleInfo{{Name: "first", Kind: "native"}, {Name: "second", Kind: "native"}})
	if index.partial || len(index.items) != len(defaultWindowBuiltins)+1 {
		t.Fatalf("cancellation counted as a partial result: %v", index.items)
	}
	if got := searchPage(goja.New(), index, "", 0); !goja.IsUndefined(got) {
		t.Fatal("returned a page after cancellation")
	}
	if got := (&moduleLoader{reg: modules.NewStaticRegistry(nil)}).availableInfos(scope); got != nil {
		t.Fatal("built a visible list after cancellation")
	}
}

func TestCatalogLimitsRawWorkIndependentlyOfItemCount(t *testing.T) {
	index := catalogIndex{bounded: true}
	ops := make([]modules.Operation, maxCatalogScan+1)
	ops[len(ops)-1] = modules.Operation{Source: "host", Name: "tail"}
	index.collect(func(string) (*modules.NativeModule, bool) {
		return &modules.NativeModule{Discover: func() []modules.Operation { return ops }}, true
	}, []modules.ModuleInfo{{Name: "huge", Kind: "native"}})
	if !index.partial || len(index.items) != len(defaultWindowBuiltins)+1 {
		t.Fatal("invalid metadata bypassed the raw scan budget")
	}
}
