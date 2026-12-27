package mode_test

import (
	"testing"

	"github.com/klarkxy/doro/mode"
)

func catalogSession(t *testing.T, reg mode.ModuleRegistry) *mode.Session {
	t.Helper()
	s, err := mode.New(mode.Options{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func catalogEval(t *testing.T, s *mode.Session, code string) any {
	t.Helper()
	res, err := s.Submit(t.Context(), mode.Request{Code: code})
	if err != nil {
		t.Fatalf("%s: %+v, %v", code, res, err)
	}
	return res.Value
}

func TestSearchQualifiedNamesAndPartialIDs(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("fs", nil); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("pkg", map[string]string{"index.js": "throw Error()"}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterModule(mode.NativeModule{Name: "one", Discover: func() []mode.Operation {
		return []mode.Operation{
			{Source: "mcp", Name: "fs.fs"},
			{Source: "mcp", Name: "chapter"},
			{Source: "mcp", Name: "\uFFFD", Detail: "replacement"},
			{Source: "mcp", Name: "📚", Detail: "books"},
		}
	}}); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, reg)
	for code, want := range map[string]any{
		`help.search("fs.fs").matches[0].id`:             "mcp:one:fs.fs",
		`help.search("FS.FS").total`:                     int64(1),
		`help.search("pkg.pkg").total`:                   int64(0),
		`help.search("MCP:one").total`:                   int64(4),
		`help.search("one:chapter").matches[0].id`:       "mcp:one:chapter",
		`help.search("MCP:ONE chap").total`:              int64(1),
		`help("mcp:one:\ud800").includes("replacement")`: false,
		`help("mcp:one:\udfff").includes("replacement")`: false,
		`help("mcp:one:\ufffd").includes("replacement")`: true,
		`help("mcp:one:\ud83d\udcda").includes("books")`: true,
	} {
		if got := catalogEval(t, s, code); got != want {
			t.Errorf("%s = %v, want %v", code, got, want)
		}
	}
}

func TestSearchErrorsDoNotReadIndirectCallerNames(t *testing.T) {
	s := catalogSession(t, nil)
	got := catalogEval(t, s, `
		let reads = 0, caught = 0;
		for (const fn of [Function.prototype.call, Function.prototype.apply]) {
			Object.defineProperty(fn, "name", {get(){ reads++; return "trap" }});
		}
		for (const invoke of [
			() => help.search.call(null, null),
			() => help.search.call(null, null),
			() => help.search.apply(null, ["", {}]),
			() => help.search.call(null, "", -1),
			() => help.search.apply(null, ["x".repeat(513)])
		]) {
			try { invoke() } catch (e) {
				if (e instanceof TypeError && e.message.includes("help.search")) caught++;
				Reflect.set(e, "message", "modified");
			}
		}
		[caught, reads].join(",")
	`)
	if got != "5,0" {
		t.Fatalf("caught errors, getter calls = %v", got)
	}
}

func TestSearchResultsIgnoreInheritedThen(t *testing.T) {
	s := catalogSession(t, nil)
	got := catalogEval(t, s, `
		let reads = 0;
		Object.defineProperty(Object.prototype, "then", {configurable:true, get(){
			reads++;
			return resolve => resolve("replaced");
		}});
		help.search("sleep")
	`)
	if page, ok := got.(map[string]any); !ok || page["total"] != int64(1) {
		t.Errorf("unexpected search result %#v", got)
	}
	got = catalogEval(t, s, `help.search("sleep").matches`)
	if rows, ok := got.([]any); !ok || len(rows) != 1 {
		t.Errorf("unexpected matches array %#v", got)
	}
	got = catalogEval(t, s, `help.search("sleep").matches[0]`)
	if row, ok := got.(map[string]any); !ok || row["id"] != "builtin::sleep" {
		t.Errorf("unexpected search row %#v", got)
	}
	if n := catalogEval(t, s, `delete Object.prototype.then; reads`); n != int64(0) {
		t.Errorf("inherited then getter ran %v times", n)
	}
}
