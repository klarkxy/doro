package mode_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestSearchProviderOrdersBeforeCutAndRechecksEveryPage(t *testing.T) {
	r := mode.NewStaticRegistry(nil)
	ops := make([]mode.Operation, 9000)
	for i := range ops {
		ops[i] = mode.Operation{Source: "host", Name: fmt.Sprintf("task%05d", i), Summary: "find chapter"}
	}
	ops[8999].Name = "chapter"
	ops[8998].Priority = 20
	// An invalid declaration must not mask the first valid occurrence in help.
	ops = append([]mode.Operation{{Source: "host", Name: "chapter", Status: strings.Repeat("x", 65)}}, ops...)
	ops[len(ops)-1].Detail = "authorized usage"
	calls := 0
	if err := r.RegisterModule(mode.NativeModule{Name: "bulk", Discover: func() []mode.Operation {
		calls++
		// A host may produce a fresh slice in a different order on every read.
		current := slices.Clone(ops)
		if calls%2 == 0 {
			slices.Reverse(current)
		}
		return current
	}}); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, r)
	got := catalogEval(t, s, `
		const q="chapter", p=help.search(q), page2=help.search(q,p.nextOffset,p.cursor);
		const end=help.search(q,p.total-1,p.cursor), rest=help.search(q,0,p.nextCursor);
		[p.matches[0].name,p.matches[1].name,p.matches.at(-1).name,page2.matches[0].name,
			end.matches[0].name,rest.matches[0].name,p.total+rest.total].join(",")
	`)
	// The module and the builtins also take slots in the first segment.
	cut := 8192 - len(mode.Capabilities(nil)) - 1
	if got != fmt.Sprintf("chapter,task08998,task00009,task00010,task%05d,task%05d,9000", cut-3, cut-2) {
		t.Errorf("segmented relevance order: %v", got)
	}
	if calls != 4 {
		t.Errorf("%d snapshots for four pages", calls)
	}
	if got := catalogEval(t, s, `help("host:bulk:chapter").includes("authorized usage")`); got != true {
		t.Error("help and search disagree about first valid declaration")
	}
	if ops[1].Name != "task00000" {
		t.Error("mutated provider metadata")
	}
}

func TestSearchDeepHelpSurvivesAnotherContinuation(t *testing.T) {
	r := mode.NewStaticRegistry(nil)
	ops := make([]mode.Operation, 80000)
	ops[35000] = mode.Operation{Source: "service", Name: "target-one", Detail: "first"}
	ops[74000] = mode.Operation{Source: "service", Name: "target-two", Detail: "second"}
	if err := r.RegisterModule(mode.NativeModule{Name: "deep", Discover: func() []mode.Operation { return ops }}); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, r)
	got := catalogEval(t, s, `
		const q="target", a=help.search(q), b=help.search(q,0,a.nextCursor), c=help.search(q,0,b.nextCursor);
		const id=b.matches[0].id;
		a.total===0 && b.total===1 && c.total===1 && !c.nextCursor &&
		help(id).includes("first") && help(c.matches[0].id).includes("second")
	`)
	if got != true {
		t.Errorf("later continuation invalidated an earlier help entry: %v", got)
	}
	ops[35000].Detail = "changed"
	if got := catalogEval(t, s, `help(id).includes("changed")`); got != true {
		t.Error("help used stale metadata")
	}
	ops = ops[:5]
	if got := catalogEval(t, s, `help(id).includes("changed")`); got != false {
		t.Error("removed operation survived provider shrink")
	}
}

func TestSearchProviderUsesRemainingScanAndResumesOrderedHits(t *testing.T) {
	r := mode.NewStaticRegistry(nil)
	if err := r.RegisterNative("before", nil); err != nil {
		t.Fatal(err)
	}
	ops := make([]mode.Operation, 40000)
	for i := range ops {
		ops[i] = mode.Operation{Source: "service", Name: fmt.Sprintf("row%05d", i)}
	}
	if err := r.RegisterModule(mode.NativeModule{Name: "deep", Discover: func() []mode.Operation { return ops }}); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, r)
	if got := catalogEval(t, s, `
		const q="row";
		let segment=help.search(q), count=0, ok=true, steps=0;
		do {
			if (!segment.matches.length || segment.matches[0].name!=="row"+String(count).padStart(5,"0")) {ok=false;break}
			count+=segment.total;
			const last=help.search(q,segment.total-1,segment.cursor);
			if (last.truncated || last.nextOffset!==undefined || last.nextCursor!==segment.nextCursor ||
				last.matches[0].name!=="row"+String(count-1).padStart(5,"0")) {ok=false;break}
			if (!segment.nextCursor) break;
			segment=help.search(q,0,segment.nextCursor)
		} while(++steps<10)
		ok && count===40000
	`); got != true {
		t.Error("empty segment, overlap or missing rows after a shorter initial scan")
	}
}

func TestSearchRejectsMalformedProviderRangesBeforeDiscovery(t *testing.T) {
	r := mode.NewStaticRegistry(nil)
	calls := 0
	if err := r.RegisterModule(mode.NativeModule{Name: "bulk", Discover: func() []mode.Operation { calls++; return nil }}); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, r)
	if got := catalogEval(t, s, `
		["0 op 0 -1 1","0 op 0 4 4","0 op 0 5 0","0 op 0 32767 1",
			"0 module 0 4 1","0 member 0 4 1","0 op 0 5 1 extra"].every(cursor=>{
			try {help.search("",0,cursor);return false} catch(e){return e instanceof TypeError}
		})
	`); got != true || calls != 0 {
		t.Fatalf("malformed cursor accepted: %v, calls=%d", got, calls)
	}
}

func TestSearchProviderDoesNotRepeatDuplicateAcrossItemCut(t *testing.T) {
	r := mode.NewStaticRegistry(nil)
	var ops []mode.Operation
	for i := range 9000 {
		ops = append(ops, mode.Operation{Source: "host", Name: fmt.Sprintf("op-%04d", i)})
	}
	ops = append(ops, mode.Operation{Source: "host", Name: "op-0000", Detail: "later duplicate"})
	if err := r.RegisterModule(mode.NativeModule{Name: "bulk", Discover: func() []mode.Operation { return ops }}); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, r)
	if got := catalogEval(t, s, `
		const q="host:bulk:", first=help.search(q), second=help.search(q,0,first.nextCursor);
		first.total+second.total===9000 && second.matches[0].name!=="op-0000" && !second.nextCursor
	`); got != true {
		t.Error("repeated a duplicate from an earlier segment")
	}
}
