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
 require.available().includes(longName) && require.list().includes(longName) &&
 [help(),help(longName),help(obj)].every(s=>s.includes("long name help")) &&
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
