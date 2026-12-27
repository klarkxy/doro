package mode_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/mode"
)

func TestCatalogCancellationPreservesSession(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reg := mode.NewStaticRegistry(nil)
	ops := make([]mode.Operation, 8000)
	for i := range ops {
		ops[i] = mode.Operation{Source: "host", Name: fmt.Sprint(i), Summary: strings.Repeat("a", 1024)}
	}
	if err := reg.RegisterModule(mode.NativeModule{Name: "bulk", Discover: func() []mode.Operation { return ops }}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterModule(mode.NativeModule{Name: "last", Discover: func() []mode.Operation {
		cancel() // just before matching the large, already collected catalog
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, reg)
	catalogEval(t, s, `const retained = 42`)
	got, err := s.Submit(ctx, mode.Request{Code: `help.search("a ".repeat(250)+"absent"); await new Promise(()=>{})`})
	if !errors.Is(err, mode.ErrInterrupted) || got.SessionClosed || s.Closed() {
		t.Fatalf("expected a soft interrupt, got %+v, %v", got, err)
	}
	if v := catalogEval(t, s, `retained`); v != int64(42) {
		t.Fatalf("lost window state: %v", v)
	}
}

func TestHostCatalogRetainsFullOperationsAndKeywords(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	keys := make([]string, 35)
	for i := range keys {
		keys[i] = strings.Repeat("界", 60)
	}
	op := mode.Operation{Source: "host", Name: strings.Repeat("op", 256), Status: strings.Repeat("ok", 40),
		Keywords: keys, Summary: strings.Repeat("chapter", 200), Detail: strings.Repeat("usage", 2500)}
	ops := make([]mode.Operation, 8300)
	for i := range ops {
		ops[i] = mode.Operation{Source: "host", Name: fmt.Sprint(i)}
	}
	ops = append(ops, op)
	if err := reg.RegisterModule(mode.NativeModule{Name: "library", Discover: func() []mode.Operation { return ops }}); err != nil {
		t.Fatal(err)
	}
	var count int
	for _, c := range mode.Capabilities(reg) {
		if c.ID == "index::catalog" {
			t.Fatal("catalog state exposed as a capability")
		}
		if c.Source != "host" {
			continue
		}
		count++
		if c.Name == op.Name {
			if c.Status != op.Status || c.Summary != op.Summary || c.Detail != op.Detail || !slices.Equal(c.Keywords, keys) {
				t.Fatal("host metadata clipped")
			}
			c.Keywords[0] = "changed"
		}
	}
	if count != len(ops) || keys[0] == "changed" {
		t.Fatalf("got %d operations, expected %d, first key %q", count, len(ops), keys[0])
	}
	s := catalogSession(t, reg)
	if got := catalogEval(t, s, `const page=help.search("index::catalog"); page.partial && page.total===0`); got != true {
		t.Fatal("VM did not report incomplete coverage separately")
	}
}

func TestCatalogFullAtLastFunctionReportsSkippedDiscovery(t *testing.T) {
	const maxItems = 8192
	// Count the current builtin set so the final function exactly fills the budget.
	exports := make(map[string]any)
	fn := mode.NewSyncFunc("member", func(context.Context, []any) (any, error) { return nil, nil })
	for i := range maxItems - len(mode.Capabilities(nil)) - 1 {
		exports[fmt.Sprint(i)] = fn
	}
	reg := mode.NewStaticRegistry(nil)
	calls := 0
	if err := reg.RegisterModule(mode.NativeModule{Name: "full", Exports: exports, Discover: func() []mode.Operation {
		calls++
		return []mode.Operation{{Source: "host", Name: "skipped"}}
	}}); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, reg)
	if got := catalogEval(t, s, `const p=help.search("skipped"); p.partial && p.total===0 && !p.truncated`); got != true || calls != 0 {
		t.Fatalf("expected explicit partial page without calling Discover: %v calls=%d", got, calls)
	}
	if got := catalogEval(t, s, `help.search("skipped",0,p.nextCursor).matches[0]?.id`); got != "host:full:skipped" || calls != 1 {
		t.Fatalf("missing provider after exact boundary: %v calls=%d", got, calls)
	}
}

func TestCatalogBudgetsOnlyDistinctPublicOperations(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	ops := make([]mode.Operation, 10000)
	for i := range ops {
		if i%2 == 0 {
			ops[i] = mode.Operation{Source: "module", Name: "fake"}
		} else {
			ops[i] = mode.Operation{Source: "host", Name: "duplicate"}
		}
	}
	ops = append(ops, mode.Operation{Source: "host", Name: "tail"})
	if err := reg.RegisterModule(mode.NativeModule{Name: "book", Discover: func() []mode.Operation { return ops }}); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, reg)
	if got := catalogEval(t, s, `const hits=help.search("host:book"); !hits.partial && hits.total===2 && hits.matches[1].name==="tail"`); got != true {
		t.Fatal("duplicates or reserved names consumed the catalog")
	}
}

func TestBackgroundSearchYieldsToForegroundCancellation(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ops := make([]mode.Operation, 32768)
	keys := make([]string, 32)
	for i := range keys {
		keys[i] = strings.Repeat("A", 128)
	}
	summary := strings.Repeat("A", 1024)
	for i := range ops {
		ops[i] = mode.Operation{Source: "service", Name: fmt.Sprint(i), Summary: summary, Keywords: keys}
	}
	if err := reg.RegisterModule(mode.NativeModule{Name: "bulk", Discover: func() []mode.Operation {
		cancel()
		return ops
	}}); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, reg)
	catalogEval(t, s, `const keep=42; let ready=false; let page;
		const timer=setInterval(()=>{if(ready){clearInterval(timer);page=help.search("a ".repeat(250)+"absent")}},1);0`)
	res, err := s.Submit(ctx, mode.Request{Code: `ready=true; await new Promise(()=>{})`})
	if !errors.Is(err, mode.ErrInterrupted) || res.SessionClosed || s.Closed() {
		t.Fatalf("expected soft interrupt: closed=%v err=%v", res.SessionClosed, err)
	}
	if got := catalogEval(t, s, `keep===42 && page?.partial===true && page.total===0 && !page.nextCursor && page.hint.includes("Retry")`); got != true {
		t.Error("lost state or background search result")
	}
}
