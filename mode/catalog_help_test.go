package mode_test

import (
	"context"
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestCatalogHelpUsesOnlyPublicModuleDescriptions(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNativeWithDescription("tools", "private-doc", map[string]any{"echo": 1}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		reg     mode.ModuleRegistry
		visible bool
	}{
		{hiddenModule{reg}, false},
		{publicList{reg}, true},
	} {
		s := catalogSession(t, tc.reg)
		for _, code := range []string{`help()`, `help("tools")`, `help("module:tools:tools")`, `help(require("tools"))`, `help("tools")`} {
			out := catalogEval(t, s, code).(string)
			if strings.Contains(out, "private-doc") || strings.Contains(out, "public") != tc.visible {
				t.Errorf("visible=%t, %s: %s", tc.visible, code, out)
			}
		}
	}
}

func TestCatalogLoadedPackageHelpDoesNotInvokeExportsGetter(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterPackage("book", map[string]string{"index.js": `
		const initial = {read: true};
		module.exports = initial;
		initial.replace = cb => Object.defineProperty(module,"exports",{get:cb});
	`}); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, reg)
	got := catalogEval(t, s, `
		let reads=0;
		require("book").replace(()=>{reads++; return {}});
		help("book"); help("package:book:book"); help(); help.search("book");
		reads
	`)
	if got != int64(0) {
		t.Fatalf("getter ran %v times", got)
	}
}

type withdrawableRegistry struct {
	*mode.StaticRegistry
	withdrawn bool
}

func (w *withdrawableRegistry) LookupNative(name string) (*mode.NativeModule, bool) {
	if w.withdrawn {
		return nil, false
	}
	return w.StaticRegistry.LookupNative(name)
}

func TestCatalogWrapperCanWithdrawLoadedModule(t *testing.T) {
	r := &withdrawableRegistry{StaticRegistry: mode.NewStaticRegistry(nil)}
	calls := 0
	if err := r.RegisterModule(mode.NativeModule{Name: "books", Discover: func() []mode.Operation {
		calls++
		return []mode.Operation{{Source: "host", Name: "chapter", Detail: "usage"}}
	}}); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, r)
	catalogEval(t, s, `const books = require("books")`)
	r.withdrawn = true
	if got := catalogEval(t, s, `help.search("books").total === 0 && !require.available().includes("books") &&
		!help().includes("books (native)") && !help(books).includes("native") &&
		!help("host:books:chapter").includes("usage")`); got != true || calls != 0 {
		t.Fatalf("withdrawn module visible: result=%v calls=%d", got, calls)
	}
}

func TestCatalogHelpAndMisuseDoNotMixReplacements(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	register := func(detail string, read bool) {
		t.Helper()
		fn := mode.NewHostFunc(mode.HostFuncOptions{Name: "lookup", Detail: detail}, func(context.Context, []any) (any, error) { return 1, nil })
		exports := map[string]any{"lookup": fn}
		if read {
			exports["read"] = fn
		}
		if err := reg.RegisterNative("fs", exports); err != nil {
			t.Fatal(err)
		}
	}
	register("original notes", false)
	loaded, cold := catalogSession(t, reg), catalogSession(t, reg)
	catalogEval(t, loaded, `const retained=require("fs").lookup`)
	register("new notes", true)
	if got := catalogEval(t, loaded, `help("function:fs:lookup")`).(string); !strings.Contains(got, "original notes") || strings.Contains(got, "new notes") || !strings.Contains(got, `require("fs")`) {
		t.Errorf("loaded details: %s", got)
	}
	if got := catalogEval(t, loaded, `help(retained).includes("original notes")`); got != true {
		t.Error("lost retained function help")
	}
	if got := catalogEval(t, cold, `help("function:fs:lookup").includes("new notes")`); got != true {
		t.Error("unloaded window missed updated help")
	}
	if err := reg.RegisterNative("fs", map[string]any{"lookup": 42}); err != nil {
		t.Fatal(err)
	}
	if got := catalogEval(t, loaded, `help("function:fs:lookup").includes("original notes")`); got != true {
		t.Fatal("replacement value hid the loaded function's notes")
	}
	if got := catalogEval(t, cold, `help("function:fs:lookup").includes("notes")`); got != false {
		t.Fatal("unloaded window retained stale notes")
	}
	register("new notes", true)
	res, err := loaded.Submit(t.Context(), mode.Request{Code: `require("fs").readFileSync("file")`})
	if err == nil || res.Error == nil || strings.Contains(res.Error.Message, "fs.read(") {
		t.Fatalf("hint suggests a replacement-only export: %+v", res.Error)
	}
}
