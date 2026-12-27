package mode_test

import (
	"context"
	"fmt"
	"math"
	"slices"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestSearchRanksExactNamesThenPriorityThenPublicID(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	ops := []mode.Operation{
		{Source: "host", Name: "a", Keywords: []string{"章节"}, Priority: 1},
		{Source: "mcp", Name: "b", Keywords: []string{"章节"}, Priority: 9},
		{Source: "cli", Name: "c", Keywords: []string{"章节"}, Priority: 9},
		{Source: "host", Name: "章节", Priority: math.MinInt},
		{Source: "mcp", Name: "other", Summary: "按章节检索", Priority: math.MaxInt},
	}
	if err := reg.RegisterModule(mode.NativeModule{Name: "book", Discover: func() []mode.Operation { return ops }}); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, reg)
	for range 2 {
		if got := catalogEval(t, s, `help.search("章节").matches.map(x=>x.name).join(",")`); got != "章节,c,b,a,other" {
			t.Errorf("relevance, priority and ID order: %v", got)
		}
		slices.Reverse(ops)
	}
}

func TestSearchTargetsLateVisibleModuleWithoutLosingOtherMatches(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	for i := range 8200 {
		if err := reg.RegisterNativeWithDescription(fmt.Sprintf("early%05d", i), "z.book.read", nil); err != nil {
			t.Fatal(err)
		}
	}
	fn := mode.NewSyncFunc("read", func(context.Context, []any) (any, error) { t.Fatal("discovery invoked function"); return nil, nil })
	if err := reg.RegisterModule(mode.NativeModule{Name: "z.book", Exports: map[string]any{"read": fn}, Discover: func() []mode.Operation {
		return []mode.Operation{{Source: "mcp", Name: "chapter:one", Detail: "selected"}}
	}}); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, reg)
	for query, want := range map[string]string{
		"module:z.book:z.book":   "module:z.book:z.book",
		"z.book":                 "module:z.book:z.book",
		"z.book.read":            "function:z.book:read",
		"function:z.book:read":   "function:z.book:read",
		"mcp:z.book:chapter:one": "mcp:z.book:chapter:one",
	} {
		if got := catalogEval(t, s, fmt.Sprintf(`help.search(%q).matches[0]?.id`, query)); got != want {
			t.Errorf("query %q: got %v, want %s", query, got, want)
		}
	}
	if got := catalogEval(t, s, `
		const q="z.book.read", first=help.search(q), rest=help.search(q,0,first.nextCursor);
		first.partial && first.total+rest.total===8201 && !rest.nextCursor &&
		rest.matches.every(x=>x.module!=="z.book") && !require.list().length
	`); got != true {
		t.Error("targeted lookup broke segment continuation")
	}
}

func TestSearchExactMemberOfOversizedModule(t *testing.T) {
	r := mode.NewStaticRegistry(nil)
	exports := make(map[string]any)
	for i := range 9000 {
		exports[fmt.Sprint(i)] = 0
	}
	exports["read:part"] = mode.NewSyncFunc("read:part", func(context.Context, []any) (any, error) { return nil, nil })
	if err := r.RegisterNative("lib.v2", exports); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, r)
	for _, q := range []string{"read:part", "lib.v2.read:part", "function:lib.v2:read:part"} {
		if got := catalogEval(t, s, fmt.Sprintf(`help.search(%q).matches[0]?.id`, q)); got != "function:lib.v2:read:part" {
			t.Errorf("%q => %v", q, got)
		}
	}
}

func TestSearchRejectsLoneSurrogatesWithoutMatchingReplacement(t *testing.T) {
	r := mode.NewStaticRegistry(nil)
	if err := r.RegisterNative("lib\uFFFD", nil); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, r)
	if got := catalogEval(t, s, `
		let failed=false;
		try {help.search("lib\ud800")} catch(e){failed=e instanceof TypeError}
		failed && help.search("lib\ufffd").total===1
	`); got != true {
		t.Error("invalid query matched a different identifier")
	}
}

func TestSearchQualifiedMemberWinsBeforeSegmentCut(t *testing.T) {
	r := mode.NewStaticRegistry(nil)
	for i := range 8200 {
		if err := r.RegisterNative(fmt.Sprintf("early%05d", i), nil); err != nil {
			t.Fatal(err)
		}
	}
	fn := mode.NewSyncFunc("read", func(context.Context, []any) (any, error) { return nil, nil })
	if err := r.RegisterNative("z", map[string]any{"read:early00000:part": fn, "read": fn}); err != nil {
		t.Fatal(err)
	}
	// The exact module ranks below the qualified function but can fill a segment.
	exports := make(map[string]any)
	for i := range 8192 {
		exports[fmt.Sprint(i)] = fn
	}
	if err := r.RegisterNative("z.read", exports); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, r)
	if got := catalogEval(t, s, `
		const q="z.read", first=help.search(q), next=help.search(q,0,first.nextCursor);
		first.matches[0]?.id==="function:z:read" &&
			!next.matches.some(hit=>hit.id==="function:z:read") &&
			help.search("module:z.read:z.read").matches[0]?.id==="module:z.read:z.read"
	`); got != true {
		t.Error("ambiguous module selection or repeated function on continuation")
	}
	for _, member := range []string{"read:early00000:part", "read"} {
		if got := catalogEval(t, s, fmt.Sprintf(`help.search(%q).matches[0]?.id`, "z."+member)); got != "function:z:"+member {
			t.Errorf("first hit for %s: %v", member, got)
		}
	}
}

func TestSearchPrefersCallableLiteralOverNonFunctionSuffix(t *testing.T) {
	r := mode.NewStaticRegistry(nil)
	fn := mode.NewSyncFunc("read", func(context.Context, []any) (any, error) { return nil, nil })
	exports := map[string]any{"read": 0, "z.read": fn}
	for i := range 8190 {
		exports[fmt.Sprint(i)] = fn
	}
	if err := r.RegisterNative("z", exports); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, r)
	if got := catalogEval(t, s, `help.search("z.read").matches[0]?.id`); got != "function:z:z.read" {
		t.Errorf("first hit: %v", got)
	}
}
