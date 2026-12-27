package mode_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestCatalogRedactsIndividualOperationFields(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	fn := mode.NewSyncFunc("read", func(context.Context, []any) (any, error) { return nil, nil })
	if err := reg.RegisterModule(mode.NativeModule{Name: "lib", Exports: map[string]any{"privateKey": fn}, Discover: func() []mode.Operation {
		return []mode.Operation{{Name: "privateOp", Source: "host"}, {Name: "audit", Source: "privateSource"}, {Name: "public", Source: "host"}}
	}}); err != nil {
		t.Fatal(err)
	}
	s, err := mode.New(mode.Options{Modules: reg, Redact: func(v string) string {
		switch v {
		case "privateKey", "privateOp", "privateSource":
			return "***"
		}
		return v
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, code := range []string{
		`help.search("private").total === 0 && help.search("lib").total === 2`,
		`["function:lib:privateKey","host:lib:privateOp","privateSource:lib:audit"].every(id=>help(id).includes("not found"))`,
		`!help("lib").includes("privateKey") && help("host:lib:public").includes("public")`,
	} {
		if catalogEval(t, s, code) != true {
			t.Error(code)
		}
	}
}

func TestCallableSummaryUsesCurrentRedaction(t *testing.T) {
	const secret = "confidential-token-value"
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterSourceWithHelp("/node_modules/books.js", []byte("module.exports = function() {}"), &mode.PackageHelp{
		Summary: strings.Repeat("x", 1011) + secret, Detail: "book notes",
	}); err != nil {
		t.Fatal(err)
	}
	var hide atomic.Bool
	s, err := mode.New(mode.Options{Modules: reg, Redact: func(v string) string {
		if hide.Load() {
			return strings.ReplaceAll(v, secret, "***")
		}
		return v
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	catalogEval(t, s, `const books = require("books")`)
	hide.Store(true)
	if catalogEval(t, s, `[help(books),help("books"),help("package:books:books")].every(s=>!s.includes("confid") && s.includes("***") && s.includes("book notes"))`) != true {
		t.Error("callable help retained a prefix from the old policy")
	}
}

func TestCatalogHonorsOverlayShortenedSummary(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterSourceWithHelp("/node_modules/book.js", nil, &mode.PackageHelp{Summary: strings.Repeat("x", 1100) + "removed"}); err != nil {
		t.Fatal(err)
	}
	infos := reg.ListAvailable()
	infos[0].Help.Summary = infos[0].Description
	overlay := &dualCatalog{StaticRegistry: reg, infos: infos}
	for _, cap := range mode.Capabilities(overlay) {
		if cap.ID == "package:book:book" && cap.Summary != infos[0].Description {
			t.Fatal("host catalog restored a suffix removed by the overlay")
		}
	}
	s, err := mode.New(mode.Options{Modules: overlay, Redact: func(v string) string { return strings.ReplaceAll(v, strings.Repeat("x", 1100), "short") }})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if catalogEval(t, s, `help.search("removed").total===0 && !help("book").includes("removed")`) != true {
		t.Fatal("window restored the original summary")
	}
}

func TestPackageSummaryExpansionLeavesRoomForDetails(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterSourceWithHelp("/node_modules/books.js", []byte("module.exports = function() {}"), &mode.PackageHelp{Summary: "expand", Detail: "book notes"}); err != nil {
		t.Fatal(err)
	}
	s, err := mode.New(mode.Options{Modules: reg, Redact: func(v string) string {
		if v == "expand" {
			return strings.Repeat("界", 6000)
		}
		return v
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if catalogEval(t, s, `[help("books"),help("package:books:books"),help(require("books"))].every(s=>s.includes("book notes") && s.length<1100)`) != true {
		t.Error("expanded package summary displaced details")
	}
}
