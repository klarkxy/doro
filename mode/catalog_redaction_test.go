package mode_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestPackageHelpRedactsBeforeSummaryClipping(t *testing.T) {
	const secret = "confidential-token-value"
	reg := mode.NewStaticRegistry(nil)
	notes := &mode.PackageHelp{
		Summary: "inventory " + strings.Repeat("x", 997) + secret,
		Detail:  "usage " + secret,
		Members: map[string]string{"read": "read " + secret},
	}
	if err := reg.RegisterSourceWithHelp("/node_modules/books.js",
		[]byte("module.exports = function() {}; module.exports.read = function() {}"), notes); err != nil {
		t.Fatal(err)
	}
	s, err := mode.New(mode.Options{Modules: reg, Redact: func(text string) string {
		return strings.ReplaceAll(text, secret, "***")
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, code := range []string{
		`help.search("confidential").total === 0`,
		`const hit = help.search("inventory").matches[0]; hit.id === "package:books:books" && !require.list().length`,
		`[help(), help("books"), help(hit.id)].every(text => !text.includes("confid"))`,
		`[help("books"), help(hit.id)].every(text => text.includes("usage ***"))`,
		`const books = require("books"); !help(books).includes("confid") && help(books.read).includes("read ***")`,
	} {
		if got := catalogEval(t, s, code); got != true {
			t.Errorf("package metadata failed: %s", code)
		}
	}
}

func TestSearchRejectsInvalidMetadataWithoutCorruptingValidIDs(t *testing.T) {
	r := mode.NewStaticRegistry(nil)
	ops := []mode.Operation{
		{Source: "host", Name: "id", Summary: "\xff", Keywords: []string{"\xff", "章节"}},
		{Source: "host", Name: "long", Summary: strings.Repeat("界", 9000)},
		{Source: "host", Name: "\xff"},
	}
	if err := r.RegisterModule(mode.NativeModule{Name: "lib", Discover: func() []mode.Operation { return ops }}); err != nil {
		t.Fatal(err)
	}
	s, err := mode.New(mode.Options{Modules: r, Redact: func(text string) string {
		if len(text) > 21000 {
			t.Errorf("redactor received %d bytes", len(text))
		}
		return text
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got := catalogEval(t, s, `
		const page=help.search("host:lib:");
		page.total===2 && page.partial && !page.offline && !page.incomplete &&
		page.matches.every(row=>row.summary==="") &&
		help.search("章节").matches[0].id==="host:lib:id" &&
		!help("host:lib:id").includes("\ufffd")
	`)
	if got != true {
		t.Fatal("malformed and oversized fields did not respect metadata bounds")
	}
}

func TestSearchRedactsBeforeMatchingAndClipping(t *testing.T) {
	const secret = "confidential-token-value"
	redact := func(s string) string { return strings.ReplaceAll(s, secret, "***") }
	r := mode.NewStaticRegistry(nil)
	ops := []mode.Operation{
		{Source: "host", Name: "valid", Keywords: []string{secret}, Summary: strings.Repeat("a", 233) + secret, Detail: strings.Repeat("b", 16360) + secret},
		{Source: "host", Name: secret, Detail: "hidden usage"},
		{Source: "host", Name: "bad-status", Status: "\xff"},
	}
	fn := mode.NewHostFunc(mode.HostFuncOptions{Name: "view", Description: "view " + secret, Detail: strings.Repeat("x", 16315) + secret}, func(context.Context, []any) (any, error) { return nil, nil })
	if err := r.RegisterModule(mode.NativeModule{Name: "lib", Description: secret, Exports: map[string]any{secret: fn, "view": fn}, Discover: func() []mode.Operation { return ops }}); err != nil {
		t.Fatal(err)
	}
	if err := r.RegisterNativeWithDescription(secret, "sensitive name", nil); err != nil {
		t.Fatal(err)
	}
	s, err := mode.New(mode.Options{Modules: r, Redact: redact})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, code := range []string{
		`help.search("confidential").total===0`,
		`help.search("bad-status").total===0`,
		`!help.search("valid").matches[0].summary.includes("confid")`,
		`!help("host:lib:valid").includes("confid")`,
		`!help("host:lib:confidential-token-value").includes("hidden usage")`,
		`!help().includes("confid") && !help("lib").includes("confid")`,
		`!require.available().includes("confidential-token-value")`,
		`!help("function:lib:view").includes("confid")`,
		`const lib=require("lib"); !help(lib).includes("confid") && !help(lib.view).includes("confid")`,
	} {
		if got := catalogEval(t, s, code); got != true {
			t.Errorf("unsafe metadata: %s", code)
		}
	}
	if !slices.Equal(ops[0].Keywords, []string{secret}) {
		t.Error("modified provider keywords")
	}
}
