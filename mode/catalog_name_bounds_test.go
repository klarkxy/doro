package mode_test

import (
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestCatalogLongNameStillHasOrdinaryHelp(t *testing.T) {
	name := strings.Repeat("界", 140)
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNativeWithDescription(name, "long name help", nil); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, reg)
	if catalogEval(t, s, `const longName="界".repeat(140); const obj=require(longName);
 !require.available().includes(longName) && !help().includes("long name help") && require.list().includes(longName) &&
 [help(longName),help(obj)].every(s=>s.includes("long name help")) &&
 require.resolve(longName)===null && help.search(longName).total===0`) != true {
		t.Fatal("ordinary help must not depend on the ID budget")
	}
}

func TestCatalogWithdrawalCannotExposeShadowedPackage(t *testing.T) {
	r := &dualCatalog{StaticRegistry: mode.NewStaticRegistry(nil), native: true, infos: []mode.ModuleInfo{
		{Name: "book", Kind: "package", Description: "package fallback"}, {Name: "book", Kind: "native"},
	}}
	if err := r.RegisterPackage("book", map[string]string{"index.js": "module.exports=42"}); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, r)
	catalogEval(t, s, `const saved=require("book")`)
	r.native = false
	if catalogEval(t, s, `saved===require("book") && !require.available().includes("book") && require.resolve("book")===null &&
 help.search("book").total===0 && ![help(),help("book"),help("package:book:book")].some(x=>x.includes("package fallback"))`) != true {
		t.Fatal("a cached native prevents package fallback")
	}
	cold := catalogSession(t, r)
	if catalogEval(t, cold, `require.resolve("book")==="package:book:book" && require("book")===42`) != true {
		t.Fatal("cold session should still see the package")
	}
	r.native = true
	if catalogEval(t, s, `require.resolve("book")==="module:book:book"`) != true {
		t.Fatal("native visibility did not recover")
	}
}

func TestCatalogAdvertisesOnlyResolvableModuleIDs(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	for _, name := range []string{"redacted", "visible", strings.Repeat("界", 63), strings.Repeat("界", 64)} {
		if err := reg.RegisterNativeWithDescription(name, "native notes", nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := reg.RegisterPackage("books", map[string]string{"index.js": "throw Error('unexpected load')"}); err != nil {
		t.Fatal(err)
	}
	s, err := mode.New(mode.Options{Modules: reg, Redact: func(v string) string {
		if v == "module:redacted:redacted" || v == "package:books:books" {
			return "***"
		}
		return v
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := catalogEval(t, s, `const names=require.available(), overview=help();
 names.join()==="visible,"+"界".repeat(63) && names.every(name=>require.resolve(name) && help(require.resolve(name)).includes(name)) &&
 ["redacted","books","界".repeat(64)].every(name=>require.resolve(name)===null && !overview.includes(name+" (")) &&
 !require.list().length`); got != true {
		t.Fatal("listing included a module without a usable ID")
	}
}
