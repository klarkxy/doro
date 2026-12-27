package mode_test

import (
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestCatalogLargeProviderRedactsMatchOnce(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	ops := make([]mode.Operation, 8200)
	ops[0] = mode.Operation{Source: "host", Name: "probe", Keywords: []string{"sensitive"}, Summary: "summary"}
	if err := reg.RegisterModule(mode.NativeModule{Name: "large", Discover: func() []mode.Operation { return ops }}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	s, err := mode.New(mode.Options{Modules: reg, Redact: func(v string) string {
		if v == "sensitive" {
			calls++
			return strings.Repeat("x", 121+calls) + "needle"
		}
		if v == "summary" {
			return "safe preview"
		}
		return v
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got := catalogEval(t, s, `const p=help.search("needle"); p.total===1 && p.matches[0].id==="host:large:probe" && p.matches[0].summary==="safe preview" && p.matches[0].status==="registered"`)
	if got != true || calls != 1 {
		t.Fatalf("match=%v, keyword redactions=%d", got, calls)
	}
	if catalogEval(t, s, `help.search("needle").total`) != int64(0) || calls != 2 {
		t.Fatal("redaction must still be fresh on the next search")
	}
}
