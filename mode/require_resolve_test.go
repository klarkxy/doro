package mode_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode"
)

type resolveRegistry struct {
	*mode.StaticRegistry
	lookups                      []string
	listings, loads, discoveries int
}

func (r *resolveRegistry) ListAvailable() []mode.ModuleInfo {
	r.listings++
	return []mode.ModuleInfo{
		{Name: "another", Kind: "native"},
		{Name: "mcp/books", Kind: "native", Description: "public notes"},
		{Name: "@scope/books", Kind: "package", Description: "package notes"},
		{Name: "@scope/books/private", Kind: "package"},
		{Name: "bad\nname", Kind: "native"},
		{Name: "/host/path", Kind: "package"},
		{Name: "C:/private", Kind: "native"},
		{Name: "missing", Kind: "native"},
	}
}

func (r *resolveRegistry) LookupNative(name string) (*mode.NativeModule, bool) {
	r.lookups = append(r.lookups, name)
	return r.StaticRegistry.LookupNative(name)
}

func (r *resolveRegistry) LoadSource(path string) ([]byte, error) {
	r.loads++
	return nil, mode.ErrModuleNotFound
}

func TestRequireResolveOnlyQueriesRequestedPublicRegistration(t *testing.T) {
	r := &resolveRegistry{StaticRegistry: mode.NewStaticRegistry(nil)}
	for _, name := range []string{"another", "mcp/books", "hidden", "bad\nname"} {
		if err := r.RegisterModule(mode.NativeModule{
			Name: name, Description: "private notes",
			Exports: map[string]any{"call": mode.NewFunc("call", func(context.Context, []any) (any, error) {
				t.Error("inspection called a business operation")
				return nil, nil
			})},
			Discover: func() []mode.Operation { r.discoveries++; return nil },
		}); err != nil {
			t.Fatal(err)
		}
	}
	s := catalogSession(t, r)
	r.lookups = nil
	if got := catalogEval(t, s, `
		const id = require.resolve(" mcp/books ");
		const pkg = require.resolve("@scope/books");
		const details = help(id);
		id === "module:mcp/books:mcp/books" && pkg === "package:@scope/books:@scope/books" &&
		details.includes("public notes") && !details.includes("private") && details.includes('help("mcp/books")') &&
		help(pkg).includes("package notes") && !require.list().length &&
		["hidden", "bad\nname", "missing", "@scope/books/private", "../p", "/host/path",
		 "C:/private", "C:\\private", "node:fs", id, "mcp/books.call"].every(v => require.resolve(v) === null)
	`); got != true {
		t.Fatal("wrong public identity or lookup had side effects")
	}
	if r.listings != 1 || r.loads != 0 || r.discoveries != 0 ||
		!slices.Equal(r.lookups, []string{"mcp/books", "@scope/books", "mcp/books", "@scope/books", "missing"}) {
		t.Fatalf("listings=%d loads=%d discoveries=%d lookups=%q", r.listings, r.loads, r.discoveries, r.lookups)
	}
	if got := catalogEval(t, s, `
		require("hidden");
		require("mcp/books");
		require.list().join() === "mcp/books" && require.resolve("hidden") === null &&
		require.available().join() === "@scope/books,another,mcp/books" &&
		require.resolve("mcp/books") === id
	`); got != true || r.discoveries != 0 {
		t.Fatal("private binding published after loading")
	}
}

func TestRequireResolveUsesCurrentWindowAndTopLevelBinding(t *testing.T) {
	r := mode.NewStaticRegistry(nil)
	if err := r.RegisterPackage("book", map[string]string{"index.js": `module.exports = "original"`}); err != nil {
		t.Fatal(err)
	}
	if err := r.RegisterPackage("parent", map[string]string{
		"index.js":                      `module.exports = [require("book"), require.resolve("book"), require.resolve("./book"), require.resolve("private")]`,
		"node_modules/book/index.js":    `module.exports = "nested"`,
		"node_modules/private/index.js": `throw Error("never initialize")`,
	}); err != nil {
		t.Fatal(err)
	}
	cold, loaded := catalogSession(t, r), catalogSession(t, r)
	for _, s := range []*mode.Session{cold, loaded} {
		if got := catalogEval(t, s, `
			const old = require.resolve("book");
			old === help.search("book").matches[0].id && help(old).includes("snapshot") &&
			!require.list().length && require("parent").join() === "nested," + old + ",," &&
			require.resolve("parent/node_modules/book") === null && help("book").includes("not yet loaded")
		`); got != true {
			t.Fatal("nested dependency changed the top-level identity")
		}
	}
	if catalogEval(t, loaded, `require("book")`) != "original" {
		t.Fatal("loading failed")
	}
	if err := r.RegisterNativeWithDescription("book", "replacement", nil); err != nil {
		t.Fatal(err)
	}
	if got := catalogEval(t, cold, `
		const current = require.resolve("book");
		current === "module:book:book" && help(current).includes("replacement") &&
		help(old).includes("not found") && !help(old).includes("replacement")
	`); got != true {
		t.Fatal("cold window retained stale ID")
	}
	if got := catalogEval(t, loaded, `
		require.resolve("book") === old && help(old).includes("snapshot") &&
		!help("module:book:book").includes("replacement") && require("book") === "original"
	`); got != true {
		t.Fatal("lost pinned package")
	}
}

func TestRequireResolveWithdrawnNative(t *testing.T) {
	w := &withdrawableRegistry{StaticRegistry: mode.NewStaticRegistry(nil)}
	if err := w.RegisterNative("book", nil); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, w)
	catalogEval(t, s, `const live = require.resolve("book"); require("book"); undefined`)
	w.withdrawn = true
	if got := catalogEval(t, s, `require.resolve("book")===null && !require.list().length && help(live).includes("not found")`); got != true {
		t.Fatal("withdrawn registration still visible")
	}
}

func TestRequireResolveRejectsInvalidAndUnpublishableIDs(t *testing.T) {
	r := mode.NewStaticRegistry(nil)
	for _, name := range []string{"\uFFFD", "redacted", "concealed", strings.Repeat("界", 63), strings.Repeat("界", 64)} {
		if err := r.RegisterNative(name, nil); err != nil {
			t.Fatal(err)
		}
	}
	s, err := mode.New(mode.Options{Modules: r, Redact: func(v string) string {
		if v == "module:redacted:redacted" || v == "concealed" {
			return "***"
		}
		return v
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := catalogEval(t, s, `
		let traps=0;
		const proxy = new Proxy({}, {get(){traps++},ownKeys(){traps++}});
		const good = require.resolve("界".repeat(63));
		const invalid = [undefined, null, {}, {toString(){traps++}}, proxy, Symbol(), 123, "", " ",
			"\ud800", "redacted", "concealed", "界".repeat(64), " ".repeat(513)+"\ufffd"];
		invalid.every(v=>require.resolve(v)===null) && require.resolve()===null && !traps &&
		good && help(good).includes("require(") && require.resolve("\ufffd") === "module:\ufffd:\ufffd" &&
		help(require.resolve).includes("help(id)") && dir(require).includes("resolve") &&
		help.search("require.resolve").matches[0].id === "builtin::require.resolve" &&
		help("builtin::require.resolve").includes("null") && help(require).includes("require.resolve") &&
		!dir().includes("require.resolve") && !require.list().length
	`); got != true {
		t.Fatal("invalid ID, input coercion or missing builtin documentation")
	}
}
