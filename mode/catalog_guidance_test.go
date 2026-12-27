package mode_test

import (
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestCatalogGuidanceDistinguishesLimitsAndMembers(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterModule(mode.NativeModule{Name: "service", Discover: func() []mode.Operation {
		return []mode.Operation{{Source: "index", Name: "tools", Status: "incomplete"}}
	}}); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, reg)
	for _, code := range []string{
		`const p=help.search("missing"); p.incomplete && p.hint.includes("limit") && !p.hint.includes("before retrying")`,
		`["console.log","help.search","require.resolve"].every(name=>{const h=help("builtin::"+name);return h.includes("member") && !h.includes("Window global")})`,
		`help("builtin::console").includes("Window global")`,
	} {
		if catalogEval(t, s, code) != true {
			t.Error(code)
		}
	}
}
