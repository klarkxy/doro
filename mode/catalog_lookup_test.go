package mode_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestCatalogIDLookupTargetsOnlyTheVisibleSource(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	unrelated, provider := 0, 0
	if err := reg.RegisterModule(mode.NativeModule{Name: "other", Discover: func() []mode.Operation { unrelated++; return nil }}); err != nil {
		t.Fatal(err)
	}
	ops := make([]mode.Operation, 9000)
	for i := range ops {
		ops[i] = mode.Operation{Source: "host", Name: fmt.Sprintf("op-%05d", i)}
	}
	ops[len(ops)-1] = mode.Operation{Source: "host", Name: "last:part", Detail: "target usage"}
	if err := reg.RegisterModule(mode.NativeModule{Name: "tools", Description: "private", Discover: func() []mode.Operation { provider++; return ops }}); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, publicList{reg})
	for code, want := range map[string]string{
		`help("module:tools:tools")`:   "public",
		`help("builtin::sleep")`:       "Window global",
		`help("host:tools:last:part")`: "target usage",
	} {
		if got := catalogEval(t, s, code).(string); !strings.Contains(got, want) || strings.Contains(got, "private") {
			t.Errorf("%s => %q", code, got)
		}
	}
	if unrelated != 0 || provider != 1 {
		t.Fatalf("unrelated=%d provider=%d", unrelated, provider)
	}
	ops = nil
	if got := catalogEval(t, s, `help("host:tools:last:part").includes("target usage")`); got != false {
		t.Fatal("stale details")
	}
	hidden := catalogSession(t, hiddenModule{reg})
	if got := catalogEval(t, hidden, `help("module:tools:tools").includes("require(") || help("host:tools:last:part").includes("target usage")`); got != false || provider != 2 {
		t.Fatalf("unlisted provider was consulted: result=%v calls=%d", got, provider)
	}
}

func TestCatalogDirectMemberLookupSkipsOversizedExportEnumeration(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	exports := make(map[string]any)
	for i := range 9000 {
		exports[fmt.Sprint(i)] = 0
	}
	exports["read"] = mode.NewSyncFunc("read", func(context.Context, []any) (any, error) { return "ok", nil })
	if err := reg.RegisterNative("huge", exports); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, reg)
	if got := catalogEval(t, s, `help.search("").partial && help("function:huge:read").includes('require("huge")["read"]')`); got != true {
		t.Fatal("direct metadata lookup failed")
	}
	if got := catalogEval(t, s, `require.list().length`); got != int64(0) {
		t.Fatal("metadata loaded the module")
	}
}
