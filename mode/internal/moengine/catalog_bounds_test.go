package moengine

import (
	"strings"
	"testing"
	"unsafe"

	"github.com/klarkxy/doro/mode/internal/modules"
)

func TestCatalogClippedKeywordOwnsBoundedStorage(t *testing.T) {
	expanded := strings.Repeat("界", 1<<16)
	c := catalogIndex{bounded: true, redact: func(string) string { return expanded }}
	op := c.metadata(modules.Operation{Keywords: []string{"expand"}})
	got := op.Keywords[0]
	if got != expanded[:126] || !c.partial {
		t.Fatal("expected a UTF-8 prefix and partial coverage")
	}
	// Compare backing storage directly, independently of GC timing and heap noise.
	if unsafe.StringData(got) == unsafe.StringData(expanded) {
		t.Error("clipped keyword kept the entire redactor output alive")
	}
}

func TestCatalogExportRedactionStopsOnCancel(t *testing.T) {
	scope := &evalScope{}
	r := &Runtime{loop: &EventLoop{execScope: asyncScope{id: 1}}, scopes: map[int64]*evalScope{1: scope}}
	calls := 0
	r.redact = func(key string) string { calls++; scope.aborted.Store(true); return key }
	r.publicExportNames(&modules.NativeModule{Exports: map[string]any{"a": 1, "b": 2, "c": 3}})
	if calls != 1 {
		t.Fatalf("redacted %d exports after first callback canceled the turn", calls)
	}
}
