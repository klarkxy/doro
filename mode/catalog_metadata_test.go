package mode_test

import (
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestCatalogBuiltinHelpIsSearchableWithoutReadingGlobals(t *testing.T) {
	s := catalogSession(t, nil)
	catalogEval(t, s, `
		let reads=0;
		Object.defineProperty(console,"log",{get(){reads++; throw Error("called")}});
		Object.defineProperty(require,"available",{get(){reads++; throw Error("called")}});
	`)
	for _, c := range mode.Capabilities(nil) {
		if c.Source != "builtin" || c.Status != "available" || c.Summary == "" {
			t.Errorf("missing builtin metadata for %q", c.ID)
		}
	}
	for _, query := range []string{"help.search", "console.log", "require.available", "sleep", "setImmediate"} {
		got := catalogEval(t, s, `
			const q="`+query+`", hit=help.search(q).matches[0];
			hit?.id==="builtin::"+q && hit.summary.length>0 && help(hit.id).includes(hit.summary) && reads===0
		`)
		if got != true {
			t.Errorf("missing static help for %s", query)
		}
	}
	if got := catalogEval(t, s, `dir().includes("console") && !dir().includes("console.log") && reads===0`); got != true {
		t.Fatal("members must not appear as window globals")
	}
}

func TestSearchCoverageDifferentiatesOfflineAndIncompleteSources(t *testing.T) {
	r := mode.NewStaticRegistry(nil)
	var ops []mode.Operation
	if err := r.RegisterModule(mode.NativeModule{Name: "service", Discover: func() []mode.Operation { return ops }}); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, r)
	for _, tc := range []struct{ status, checks string }{
		{"offline", `p.partial && p.offline && !p.incomplete && p.hint.includes("offline")`},
		{"incomplete", `p.partial && p.incomplete && !p.offline && p.hint.includes("incomplete")`},
		{"unverified", `p.partial && p.incomplete && !p.offline`},
		{"listed", `!p.partial && !p.incomplete && !p.offline`},
	} {
		ops = []mode.Operation{{Source: "index", Name: "tools", Status: tc.status}}
		got := catalogEval(t, s, `const p=help.search("absent"); p.total===0 && !p.truncated &&
			p.nextOffset===undefined && p.nextCursor===undefined && `+tc.checks)
		if got != true {
			t.Errorf("coverage for status %q", tc.status)
		}
	}
}

func TestSearchPublicPackageMetadataIsScopedAndDoesNotLoadThePackage(t *testing.T) {
	r := mode.NewStaticRegistry(nil)
	if err := r.RegisterPackage("x17", map[string]string{"index.js": `throw Error("must not load")`}); err != nil {
		t.Fatal(err)
	}
	info := []mode.ModuleInfo{{Name: "x17", Kind: "package", Description: "小说章节检索 • chapter lookup"}}
	public := catalogSession(t, unorderedCatalog{&catalogWrapper{StaticRegistry: r}, info})
	if got := catalogEval(t, public, `
		const hit=help.search("章节 LOOKUP").matches[0];
		hit.id==="package:x17:x17" && hit.status==="snapshot" &&
		help(hit.id).includes("章节") && !require.list().length
	`); got != true {
		t.Error("missing public package description")
	}
	private := catalogSession(t, hiddenModule{r})
	if got := catalogEval(t, private, `help.search("章节").total===0 && !help("package:x17:x17").includes("章节")`); got != true {
		t.Error("scope crossed windows")
	}
}
