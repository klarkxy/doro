package mode_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode"
)

type dualCatalog struct {
	*mode.StaticRegistry
	infos              []mode.ModuleInfo
	native             bool
	loads, discoveries int
}

func (r *dualCatalog) ListAvailable() []mode.ModuleInfo { return r.infos }
func (r *dualCatalog) LoadSource(path string) ([]byte, error) {
	r.loads++
	return r.StaticRegistry.LoadSource(path)
}
func (r *dualCatalog) LookupNative(name string) (*mode.NativeModule, bool) {
	if !r.native || name != "book" {
		return nil, false
	}
	return &mode.NativeModule{Name: name, Description: "private", Discover: func() []mode.Operation {
		r.discoveries++
		return []mode.Operation{{Source: "host", Name: "read"}}
	}}, true
}

func TestCatalogStaleNativeCandidateLeavesPublicPackage(t *testing.T) {
	r := &dualCatalog{StaticRegistry: mode.NewStaticRegistry(nil), infos: []mode.ModuleInfo{
		{Name: "book", Kind: "native"}, {Name: "book", Kind: "package", Description: "public package"},
	}}
	if err := r.RegisterPackage("book", map[string]string{"index.js": `module.exports = 42`}); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(mode.Capabilities(r), func(c mode.Capability) bool { return c.ID == "package:book:book" }) {
		t.Error("missing host package")
	}
	s := catalogSession(t, r)
	if got := catalogEval(t, s, `help.search("book").matches[0]?.id`); got != "package:book:book" {
		t.Errorf("missing VM package: %v", got)
	}
	if r.loads != 0 {
		t.Error("discovery read source")
	}
	if got := catalogEval(t, s, `require("book")`); got != int64(42) {
		t.Fatal(got)
	}
}

func TestCatalogResolvesPublicCandidatesBeforeDroppingThePackage(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterPackage("book", map[string]string{"index.js": `module.exports="loaded"`}); err != nil {
		t.Fatal(err)
	}
	r := &dualCatalog{StaticRegistry: reg, infos: []mode.ModuleInfo{
		{Name: "book", Kind: "native", Description: "z native"},
		{Name: "book", Kind: "package", Description: "a package"},
		{Name: "book", Kind: "native", Description: "a native"},
		{Name: "book", Kind: "package", Description: "z package"},
		{Name: "book", Kind: "invalid", Description: "unknown"},
		{Name: "invalid", Kind: "other", Description: "unknown"},
	}}
	for range 2 {
		original := slices.Clone(r.infos)
		r.native = true
		s := catalogSession(t, r)
		before := r.loads
		for _, native := range []bool{true, false, true, false} {
			r.native = native
			r.discoveries = 0
			var rows []string
			for _, c := range mode.Capabilities(r) {
				if c.Module != "" {
					rows = append(rows, c.ID+" "+c.Summary)
				}
			}
			want := []string{"package:book:book a package"}
			check := `help.search("book").matches.map(x=>x.id).join() === "package:book:book" &&
				help("package:book:book").includes("a package") && help().includes("a package") &&
				!help("module:book:book").includes("require(")`
			calls := 0
			if native {
				want = []string{"host:book:read ", "module:book:book a native"}
				check = `help.search("book").total===2 && help("module:book:book").includes("a native") &&
					help().includes("a native") && !help("package:book:book").includes("require(")`
				calls = 2 // one host enumeration, one VM search
			}
			if !slices.Equal(rows, want) {
				t.Errorf("native=%t host metadata=%v", native, rows)
			}
			if got := catalogEval(t, s, check); got != true {
				t.Errorf("native=%t VM omitted selected source", native)
			}
			if got := catalogEval(t, s, `require.available().join()`); got != "book" {
				t.Errorf("available=%v", got)
			}
			if r.discoveries != calls || r.loads != before {
				t.Fatalf("native=%t discovery=%d loads=%d", native, r.discoveries, r.loads-before)
			}
		}
		if got := catalogEval(t, s, `require("book")`); got != "loaded" {
			t.Fatal(got)
		}
		r.native = true
		if got := catalogEval(t, s, `help("package:book:book")`).(string); !strings.Contains(got, "a package") {
			t.Fatal(got)
		}
		if !slices.Equal(r.infos, original) {
			t.Fatal("mutated public metadata")
		}
		slices.Reverse(r.infos)
	}
}

func TestCatalogHiddenShadowAndLoadedPackageGetter(t *testing.T) {
	r := &dualCatalog{StaticRegistry: mode.NewStaticRegistry(nil), infos: []mode.ModuleInfo{
		{Name: "book", Kind: "package", Description: "visible package"},
	}}
	if err := r.RegisterPackage("book", map[string]string{"index.js": `
		module.exports = cb => Object.defineProperty(module,"exports",{get:cb});
	`}); err != nil {
		t.Fatal(err)
	}
	cold, loaded := catalogSession(t, r), catalogSession(t, r)
	catalogEval(t, loaded, `let reads=0; require("book")(()=>{reads++;return 42}); undefined`)
	r.native = true
	if got := catalogEval(t, cold, `
		!require.available().length && !help().includes("visible package") &&
		!help("book").includes("private") && !help.search("book").total &&
		!help("package:book:book").includes("require(")
	`); got != true {
		t.Error("shadowed package or private native exposed")
	}
	if got := catalogEval(t, loaded, `
		require.available().join()==="book" && help().includes("visible package") &&
		help("book").includes("exports not inspected") && help.search("book").matches[0].source==="package" && reads===0
	`); got != true {
		t.Error("lost the bound package or invoked an exports getter")
	}
	if r.discoveries != 0 {
		t.Fatalf("consulted private provider %d times", r.discoveries)
	}
}
