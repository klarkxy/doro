package engine

import (
	"fmt"
	"strconv"
	"testing"

	"github.com/dop251/goja"
	"github.com/klarkxy/doro/mode/internal/modules"
)

func BenchmarkStaticCatalog(b *testing.B) {
	for _, tc := range []struct{ modules, exports int }{{1, 8193}, {1, 131072}, {50000, 0}} {
		b.Run(fmt.Sprintf("%dModules_%dExports", tc.modules, tc.exports), func(b *testing.B) {
			reg := modules.NewStaticRegistry(nil)
			exports := make(map[string]any, tc.exports)
			for i := range tc.exports {
				exports[strconv.Itoa(i)] = i
			}
			for i := range tc.modules {
				if err := reg.RegisterNative("item"+strconv.Itoa(i), exports); err != nil {
					b.Fatal(err)
				}
			}
			m := newModuleLoader(&Runtime{loop: &EventLoop{}}, reg, modules.Limits{}, ModuleCandidates(reg))
			b.ReportAllocs()
			for b.Loop() {
				if c := m.capabilities("", catalogCursor{}); !c.partial {
					b.Fatal("expected partial coverage")
				}
			}
		})
	}
}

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

func TestCatalogFinalDeepPageKeepsEarlierHints(t *testing.T) {
	ops := make([]modules.Operation, maxCatalogScan+maxCatalogItems+1)
	for i := range maxCatalogItems + 1 {
		ops[maxCatalogScan+i] = modules.Operation{Source: "tool", Name: fmt.Sprintf("task%05d", i)}
	}
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterModule(modules.NativeModule{Name: "deep", Discover: func() []modules.Operation { return ops }}); err != nil {
		t.Fatal(err)
	}
	m := newModuleLoader(&Runtime{loop: &EventLoop{}}, reg, modules.Limits{}, reg.ListAvailable())
	vm := goja.New()
	start := catalogCursor{phase: "op", at: maxCatalogScan}
	index := m.capabilities("", start)
	if len(index.items) != maxCatalogItems {
		t.Fatal("unexpected segment size")
	}
	// Exercise normal hint insertion without sorting the entire identical
	// snapshot hundreds of times. Recollect for the final, short page.
	full := maxCatalogItems / searchPageSize * searchPageSize
	for i := 0; i < full; i += searchPageSize {
		page := index
		page.items = index.items[i : i+searchPageSize]
		searchPage(vm, page, "", 0)
	}
	searchPage(vm, m.capabilities("", start), "", full)
	check := func(i int) {
		t.Helper()
		id := fmt.Sprintf("tool:deep:task%05d", i)
		if _, ok := m.lookupCapability(nil, id); !ok {
			t.Errorf("lost details for %s", id)
		}
	}
	check(0)
	check(maxCatalogItems - 1)
	next, ok := parseCatalogCursor(index.next)
	if !ok {
		t.Fatal("expected another segment")
	}
	searchPage(vm, m.capabilities("", next), "", 0)
	check(1)
	check(maxCatalogItems)
	if len(m.discoveryHints.byID) != maxCatalogItems {
		t.Fatal("unbounded position hints")
	}
	if _, ok := m.lookupCapability(nil, "tool:deep:task00000"); ok {
		t.Error("oldest hint was not evicted")
	}
}
