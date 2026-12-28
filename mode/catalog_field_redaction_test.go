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

type unwrapSummaryCatalog struct {
	*mode.StaticRegistry
	infos []mode.ModuleInfo
}

func (r *unwrapSummaryCatalog) ListAvailable() []mode.ModuleInfo         { return r.infos }
func (r *unwrapSummaryCatalog) UnwrapModuleSources() mode.ModuleRegistry { return r.StaticRegistry }

func TestOverlayReplacedPackageSummaryDropsStaleClippedPrefix(t *testing.T) {
	const secret = "confidential-token-value"
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterSourceWithHelp("/node_modules/book.js", []byte("module.exports = function() {}"), &mode.PackageHelp{
		Summary: strings.Repeat("x", 998) + secret,
		Detail:  "book notes",
	}); err != nil {
		t.Fatal(err)
	}
	infos := reg.ListAvailable()
	// Overlay replaces only Help.Summary, leaving the auto-derived clipped Description.
	infos[0].Help.Summary = "public summary"
	overlay := &unwrapSummaryCatalog{StaticRegistry: reg, infos: infos}
	s, err := mode.New(mode.Options{Modules: overlay, Redact: func(v string) string {
		return strings.ReplaceAll(v, secret, "***")
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if catalogEval(t, s, `
		help.search("confidential").total === 0 &&
		!help("book").includes("confidential") &&
		help("book").includes("public summary") &&
		!help("package:book:book").includes("confidential") &&
		help("package:book:book").includes("public summary") &&
		!help(require("book")).includes("confidential") &&
		help(require("book")).includes("public summary")
	`) != true {
		t.Fatal("stale clipped summary prefix leaked after overlay replaced Help.Summary")
	}

	// Clearing Help.Summary also drops the stale clipped prefix.
	cleared := reg.ListAvailable()
	cleared[0].Help.Summary = ""
	s2, err := mode.New(mode.Options{Modules: &dualCatalog{StaticRegistry: reg, infos: cleared}, Redact: func(v string) string {
		return strings.ReplaceAll(v, secret, "***")
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if catalogEval(t, s2, `help.search("confidential").total === 0 && !help("book").includes("confidential")`) != true {
		t.Fatal("stale clipped summary prefix leaked after overlay cleared Help.Summary")
	}

	// An explicit long Description distinct from Help.Summary keeps full text for redaction
	// even if a downstream overlay later edits Help.Summary.
	explicit := []mode.ModuleInfo{{
		Name:        "custom",
		Kind:        "package",
		Description: strings.Repeat("x", 998) + secret,
		Help:        &mode.PackageHelp{Summary: "short summary"},
	}}
	snap := mode.ModuleCandidates(&dualCatalog{StaticRegistry: reg, infos: explicit})
	snap[0].Help.Summary = "updated summary"
	s3, err := mode.New(mode.Options{Modules: &dualCatalog{StaticRegistry: reg, infos: snap}, Redact: func(v string) string {
		return strings.ReplaceAll(v, secret, "***")
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	if catalogEval(t, s3, `help.search("confidential").total === 0 && !help("custom").includes("confidential")`) != true {
		t.Fatal("explicit long Description lost full redaction text when Help.Summary changed")
	}
}

func TestDynamicRedactionHidesCapturedHostShortcutAndPackageMemberDoc(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("ops", map[string]any{
		"run": mode.NewSyncFunc("runShortcut", func(context.Context, []any) (any, error) { return "ok", nil }),
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterSourceWithHelp("/node_modules/kit.js", []byte("exports.secretAction = function() {}; exports.publicAction = function() {}"), &mode.PackageHelp{
		Summary: "kit tools",
		Members: map[string]string{
			"secretAction": "hidden member notes",
			"publicAction": "public member notes",
		},
	}); err != nil {
		t.Fatal(err)
	}
	var hide atomic.Bool
	s, err := mode.New(mode.Options{
		Modules: reg,
		Redact: func(v string) string {
			if v == "secretAction" || (hide.Load() && v == "runShortcut") {
				return "***"
			}
			return v
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Bootstrap(t.Context(), `globalThis.runShortcut = require("ops").run`); err != nil {
		t.Fatal(err)
	}
	if catalogEval(t, s, `help().includes("runShortcut") && dir().includes("runShortcut")`) != true {
		t.Fatal("expected shortcut visible before policy update")
	}
	hide.Store(true)
	if catalogEval(t, s, `!help().includes("runShortcut") && !dir().includes("runShortcut")`) != true {
		t.Fatal("captured host shortcut remained visible after redaction policy update")
	}
	if catalogEval(t, s, `
		const kit = require("kit");
		!help(kit.secretAction).includes("secretAction") &&
		!help(kit.secretAction).includes("hidden member notes") &&
		help(kit.publicAction).includes("public member notes")
	`) != true {
		t.Fatal("redacted package member doc leaked through help(fn)")
	}
}
