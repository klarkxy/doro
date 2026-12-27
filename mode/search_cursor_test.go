package mode_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestSearchResumesLargeProvidersAndRevalidatesTheirIDs(t *testing.T) {
	r := mode.NewStaticRegistry(nil)
	ops := make([]mode.Operation, 9000)
	for i := range ops {
		ops[i] = mode.Operation{Source: "host", Name: fmt.Sprintf("task%05d", i), Detail: "detail"}
	}
	if err := r.RegisterModule(mode.NativeModule{Name: "bulk", Discover: func() []mode.Operation { return ops }}); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, r)
	if got := catalogEval(t, s, `help.search("task08999").matches[0]?.id`); got != "host:bulk:task08999" {
		t.Errorf("exact tail match = %v", got)
	}
	if got := catalogEval(t, s, `
		const first = help.search("host:bulk");
		const last = help.search("host:bulk", first.total-1);
		const rest = help.search("host:bulk",0,first.nextCursor);
		const again = help.search("host:bulk",rest.nextOffset,rest.cursor);
		first.partial && first.truncated && first.hint.includes("nextCursor") &&
		first.total + rest.total === 9000 && !rest.nextCursor &&
		last.matches[0].id < rest.matches[0].id && rest.matches[0].id < again.matches[0].id &&
		help(rest.matches[0].id).includes("detail")
	`); got != true {
		t.Fatalf("incomplete or overlapping provider pages: %v", got)
	}

	// A raw scan cap must be resumable even when the first segment has no hits.
	ops = make([]mode.Operation, 40000)
	ops[len(ops)-1] = mode.Operation{Source: "host", Name: "far", Detail: "live details"}
	if got := catalogEval(t, s, `
		const start=help.search("far");
		const tail=help.search("far",0,start.nextCursor);
		start.total===0 && start.partial && !start.truncated && tail.total===1 &&
		help(tail.matches[0].id).includes("live details")
	`); got != true {
		t.Fatal("could not recover a hit beyond the raw scan limit")
	}
	ops = nil
	if got := catalogEval(t, s, `help(tail.matches[0].id).includes("live details")`); got != false {
		t.Fatal("stale details from a previous page")
	}
}

func TestSearchContinuationIsStableAcrossPublicListOrder(t *testing.T) {
	r := mode.NewStaticRegistry(nil)
	exports := make(map[string]any)
	fn := mode.NewSyncFunc("fn", func(context.Context, []any) (any, error) { return nil, nil })
	for i := range 4200 {
		exports[fmt.Sprintf("fn%04d", i)] = fn
	}
	infos := []mode.ModuleInfo{{Name: "zulu", Kind: "native"}, {Name: "alpha", Kind: "native"}}
	for _, info := range infos {
		if err := r.RegisterNative(info.Name, exports); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		s := catalogSession(t, unorderedCatalog{&catalogWrapper{StaticRegistry: r}, infos})
		if got := catalogEval(t, s, `
			const page = help.search("function:");
			const rest = help.search("function:",0,page.nextCursor);
			page.matches[0].module==="alpha" && rest.matches[0].module==="zulu" &&
				page.total+rest.total===8400 && !rest.nextCursor
		`); got != true {
			t.Fatalf("unstable continuation for %v", infos)
		}
		slices.Reverse(infos)
	}
}

func TestSearchCursorStaysWithinVisibleModules(t *testing.T) {
	r := mode.NewStaticRegistry(nil)
	calls := 0
	if err := r.RegisterModule(mode.NativeModule{Name: "hidden", Discover: func() []mode.Operation { calls++; return nil }}); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, hiddenModule{r})
	got := catalogEval(t, s, `
		let count=0;
		for(const invalid of [null,{},-1,"bad","-1 op 0","0 op -1","x".repeat(500)]) {
			try {help.search("",0,invalid)} catch(e){if(e instanceof TypeError)count++}
		}
		count===7 && help.search("",0,"0 op 0").total===0
	`)
	if got != true || calls != 0 {
		t.Fatalf("cursor validation or visibility failed: %v calls=%d", got, calls)
	}
}
