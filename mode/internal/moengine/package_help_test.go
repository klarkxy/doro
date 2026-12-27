package moengine

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/klarkxy/doro/mode/internal/modules"
)

func TestSingleFileCJSHelp(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	for _, name := range []string{"helper", "@team/helper"} {
		if err := reg.RegisterSourceWithHelp("/node_modules/"+name+".cjs", []byte("module.exports = () => 42"), &modules.PackageHelp{Summary: "cjs test", Detail: "cjs details"}); err != nil {
			t.Fatal(err)
		}
	}
	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := mustEval(t, r, `["helper", "@team/helper"].every(name =>
		help.search(name).matches.some(m => m.module === name) &&
		help(name).includes("cjs details") && help(require(name)).includes("cjs details"))`, nil)
	if got.Value != true {
		t.Fatalf("CJS help: %v", got.Value)
	}
}

func TestPackageHelpUsesVisibleEntryAndOwnDataOnly(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	const path = "/node_modules/demo/index.js"
	notes := &modules.PackageHelp{
		Summary: "public summary", Detail: "usage notes",
		Members: map[string]string{"read": "read notes", "lazy": "no getters", "opaque": "no traps"},
	}
	const source = `
		globalThis.calls = 0;
		module.exports = function() { calls++ };
		module.exports.read = function() { calls++ };
		Object.defineProperty(module.exports, "lazy", {get(){ calls++; throw Error("getter") }});
		module.exports.opaque = new Proxy(function(){}, {get(){calls++}, ownKeys(){calls++}});
	`
	if err := reg.RegisterSourceWithHelp(path, []byte(source), notes); err != nil {
		t.Fatal(err)
	}
	notes.Members["read"] = "mutated input"
	reg.ListAvailable()[0].Help.Members["read"] = "mutated output"
	check := func(reg modules.Registry, code string) {
		t.Helper()
		r, err := NewRuntime(RuntimeOptions{Modules: reg})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if got := mustEval(t, r, code, nil); got.Value != true {
			t.Fatalf("%s: %v", code, got.Value)
		}
	}
	check(reg, `
		const lazy = help("demo").includes("usage notes") && typeof calls === "undefined";
		const demo = require("demo");
		lazy && help(demo).includes("usage notes") && help(demo.read).includes("read notes") &&
		help(demo.opaque).includes("Proxy") && calls === 0
	`)
	if err := reg.RegisterPackage("outer", map[string]string{
		"index.js":                   "module.exports = require('demo')",
		"node_modules/demo/index.js": source,
	}); err != nil {
		t.Fatal(err)
	}
	check(reg, `
		const nested = require("outer");
		!help(nested).includes("usage notes") && !help(nested.read).includes("read notes") &&
		help("demo").includes("not yet loaded") && !help().includes("demo (package) [loaded]")
	`)
	check(reg, `
		require("outer");
		const demo = require("demo/index.js");
		const read = demo.read;
		const bound = help(demo).includes("usage notes") && help(read).startsWith("demo.read\nread notes") &&
			help("demo").includes("package, loaded") && help().includes("demo (package) [loaded]");
		demo.read = function() {};
		bound && require("demo") === demo && !help(demo.read).includes("read notes") &&
			help(read).includes("read notes") && calls === 0
	`)
	for _, replacement := range []map[string]string{
		{"index.js": "module.exports = function(){}"},
		{"index.js": source}, // Same bytes, but the new registration revoked help.
		{"package.json": `{"main":"other.js"}`, "other.js": source},
	} {
		reg := modules.NewStaticRegistry(nil)
		if err := reg.RegisterSourceWithHelp(path, []byte(source), notes); err != nil {
			t.Fatal(err)
		}
		old, err := NewRuntime(RuntimeOptions{Modules: reg})
		if err != nil {
			t.Fatal(err)
		}
		defer old.Close()
		if err := reg.RegisterPackage("demo", replacement); err != nil {
			t.Fatal(err)
		}
		if got := mustEval(t, old, `
			const replacement = require("demo");
			!help(replacement).includes("usage notes") && help("demo").includes("startup snapshot only") &&
			help().includes("demo (package) [startup snapshot only]") &&
			help("package:demo:demo").includes("usage notes")
		`, nil); got.Value != true {
			t.Fatalf("different entry loaded after startup inherited help: %v", replacement)
		}
		check(reg, `!help("demo").includes("usage notes") && !help(require("demo")).includes("usage notes")`)
	}
	if err := reg.RegisterSourceWithHelp(path, []byte("throw Error('must not load')"), notes); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterNative("demo", nil); err != nil {
		t.Fatal(err)
	}
	check(reg, `!help("demo").includes("usage notes") && !help("package:demo:demo").includes("usage notes")`)
}

type unverifiedHelpRegistry struct{ modules.Registry }

func (unverifiedHelpRegistry) ListAvailable() []modules.ModuleInfo {
	return []modules.ModuleInfo{{Name: "demo", Kind: "package", Help: &modules.PackageHelp{
		Detail: "top-level notes", Members: map[string]string{"read": "read notes"},
	}}}
}

func TestPackageHelpWithoutEntryIdentityIsStatic(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	const src = "module.exports = function() {}; module.exports.read = function() {}"
	if err := reg.RegisterPackage("outer", map[string]string{
		"index.js":                   "module.exports = require('demo')",
		"node_modules/demo/index.js": src,
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterSource("/node_modules/demo.js", []byte(src)); err != nil {
		t.Fatal(err)
	}
	r, err := NewRuntime(RuntimeOptions{Modules: unverifiedHelpRegistry{reg}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if got := mustEval(t, r, `
		const nested = require("outer"), top = require("demo");
		[nested, top].every(fn => !help(fn).includes("top-level notes") && !help(fn.read).includes("read notes")) &&
		help("demo").includes("top-level notes") && help("package:demo:demo").includes("top-level notes") &&
		!help().includes("demo (package) [loaded]")
	`, nil); got.Value != true {
		t.Fatal("unverified help must remain available only as static documentation")
	}
}

func TestPackageHelpDoesNotMaterializeErrorStack(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterSourceWithHelp("/node_modules/failure.js", []byte(`
		globalThis.reads = 0;
		const err = new TypeError();
		Object.defineProperty(err, "name", {get() { reads++; return "custom" }});
		err.retry = function() {};
		module.exports = err;
	`), &modules.PackageHelp{Members: map[string]string{"stack": "stack notes", "retry": "retry notes"}}); err != nil {
		t.Fatal(err)
	}
	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if got := mustEval(t, r, `const failure = require("failure"); reads`, nil); got.Value != int64(0) {
		t.Fatalf("binding help read the error name %v times", got.Value)
	}
	if got := mustEval(t, r, `help(failure); help(failure.retry).includes("retry notes") && reads === 0`, nil); got.Value != true {
		t.Fatal("inspecting the error invoked a getter or lost an ordinary member")
	}
}

func TestPackageHelpAvoidsPrototypeDescriptorHooks(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterSourceWithHelp("/node_modules/demo.js", []byte(`
		module.exports = {
			read() {},
			get lazy() { globalThis.hits++; throw Error("lazy") },
			set writeOnly(v) { globalThis.hits++ }
		};
		Object.setPrototypeOf(module.exports, new Proxy({}, {
			get() { globalThis.hits++ },
			getOwnPropertyDescriptor() { globalThis.hits++ }
		}));
	`), &modules.PackageHelp{
		Detail:  "demo notes",
		Members: map[string]string{"read": "read notes", "lazy": "lazy notes", "writeOnly": "setter", "missing": "inherited"},
	}); err != nil {
		t.Fatal(err)
	}
	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	// Install and remove the hooks in one expression to isolate the first
	// require from the runtime's own top-level binding and history updates.
	if got := mustEval(t, r, `
		(() => {
			globalThis.hits = 0;
			const fields = ["value", "writable", "enumerable", "configurable", "get", "set"];
			for (const field of fields) {
				const hook = Object.create(null);
				hook.get = hook.set = () => { hits++ };
				hook.configurable = true;
				Object.defineProperty(Object.prototype, field, hook);
			}
			try {
				require("demo");
				return hits;
			} finally {
				for (const field of fields) delete Object.prototype[field];
			}
		})()
	`, nil); got.Value != int64(0) {
		t.Fatalf("binding package help invoked user hooks %v times", got.Value)
	}
	if got := mustEval(t, r, `help("demo").includes("demo notes") &&
		help(require("demo").read).includes("read notes") && hits === 0`, nil); got.Value != true {
		t.Fatal("lost help for the package or its own data property")
	}
}

type listedHelpRegistry struct {
	modules.Registry
	infos       []modules.ModuleInfo
	lateLookups int
}

func (r *listedHelpRegistry) ListAvailable() []modules.ModuleInfo   { return r.infos }
func (r *listedHelpRegistry) UnwrapModuleSources() modules.Registry { return r.Registry }

func (r *listedHelpRegistry) LookupNative(name string) (*modules.NativeModule, bool) {
	// Checking each visible package for a shadowing native is required.
	// A lookup of the final native means we read past the overview budget.
	if name == "tail" {
		r.lateLookups++
	}
	return r.Registry.LookupNative(name)
}

func TestPackageHelpSnapshotAndPublicSummary(t *testing.T) {
	base := modules.NewStaticRegistry(nil)
	if err := base.RegisterSourceWithHelp("/node_modules/demo.js", []byte("exports.read = function() {}"),
		&modules.PackageHelp{Summary: "findme", Detail: "initial notes", Members: map[string]string{"read": "initial member"}}); err != nil {
		t.Fatal(err)
	}
	h := base.ListAvailable()[0].Help
	reg := &listedHelpRegistry{Registry: base, infos: []modules.ModuleInfo{
		{Name: "demo", Kind: "package", Help: h},
		{Name: "other", Kind: "package", Description: "public label", Help: &modules.PackageHelp{Summary: "findme"}},
	}}
	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if reg.infos[0].Description != "" {
		t.Fatal("snapshot modified the host's listing")
	}
	reg.infos[0].Name = "renamed"
	h.Summary, h.Detail, h.Members["read"] = "changed", "changed", "changed"
	if got := mustEval(t, r, `
		const matches = help.search("findme").matches;
		matches.length === 1 && matches[0].module === "demo" &&
		help("demo").includes("findme") && help("demo").includes("initial notes") &&
		help(matches[0].id).includes("initial notes") &&
		help("other").includes("public label") && !help("other").includes("findme") &&
		help().includes("findme") && require.available().includes("demo") &&
		!require.available().includes("renamed") && require.list().length === 0
	`, nil); got.Value != true {
		t.Fatal("help and search must share the original public listing")
	}
	if got := mustEval(t, r, `help(require("demo").read).includes("initial member") &&
		help("demo").includes("package, loaded")`, nil); got.Value != true {
		t.Fatal("first load lost the verified snapshot or used the host's updated member map")
	}
}

func TestPackageHelpBoundsSummariesAndStopsAtBudget(t *testing.T) {
	base := modules.NewStaticRegistry(nil)
	h := &modules.PackageHelp{Summary: strings.Repeat("界", 1<<16), Detail: "explicit notes"}
	for i := range 32 {
		if err := base.RegisterSourceWithHelp(fmt.Sprintf("/node_modules/mod%02d.js", i), nil, h); err != nil {
			t.Fatal(err)
		}
	}
	infos := base.ListAvailable()
	for _, info := range infos {
		if s := info.Description; len(s) > 1024 || !utf8.ValidString(s) || !strings.HasSuffix(s, "…") {
			t.Fatalf("invalid or unbounded listing for %s: %d bytes", info.Name, len(s))
		}
	}
	// A late native lookup makes it observable if help builds the entire
	// listing before truncating. Exercise the custom summary fallback too.
	infos[0].Description = ""
	reg := &listedHelpRegistry{Registry: base, infos: append(infos, modules.ModuleInfo{Name: "tail", Kind: "native"})}
	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	before := reg.lateLookups
	got := mustEval(t, r, "help()", nil).Value.(string)
	if len(got) > maxHelpBytes || !utf8.ValidString(got) || strings.ContainsRune(got, '\uFFFD') ||
		!strings.Contains(got, "…") || !strings.HasSuffix(got, "[help truncated]") || reg.lateLookups != before {
		t.Fatalf("overview: %d bytes, %d late lookups", len(got), reg.lateLookups-before)
	}
	if got := mustEval(t, r, `help.search("mod00").partial && help("mod00").includes("explicit notes") &&
		help("package:mod00:mod00").includes("explicit notes") && require.list().length === 0`, nil); got.Value != true {
		t.Fatal("clipped summaries must signal partial search and preserve on-demand notes")
	}
}

func TestPackageHelpAliasesShareLoadedEntry(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterSourceWithHelp("/node_modules/demo.js", []byte("module.exports = function() {}"),
		&modules.PackageHelp{Detail: "shared notes"}); err != nil {
		t.Fatal(err)
	}
	// Advertise "demo.js" as well as "demo". Both resolve to the direct file.
	if err := reg.RegisterPackage("demo.js", map[string]string{"other.js": ""}); err != nil {
		t.Fatal(err)
	}
	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if got := mustEval(t, r, `
		const alias = require("demo.js");
		alias === require("demo") && require.list().length === 1 && help(alias).includes("shared notes") &&
		["demo", "demo.js"].every(name => help(name).includes("package, loaded") &&
			help().includes(name + " (package) [loaded]"))
	`, nil); got.Value != true {
		t.Fatal("aliases of one registered source must share loaded status")
	}
}

type foreignHelpRegistry struct{ *modules.StaticRegistry }

func (r foreignHelpRegistry) LoadSourceWithOrigin(path string) ([]byte, string, error) {
	data, err := r.LoadSource(path)
	return data, "foreign", err
}

func TestPackageHelpRequiresOriginalRegistration(t *testing.T) {
	const path = "/node_modules/demo.js"
	source := []byte("module.exports = function() {}; module.exports.read = function() {}")
	for _, kind := range []string{"replaced", "foreign", "unverified"} {
		t.Run(kind, func(t *testing.T) {
			base := modules.NewStaticRegistry(nil)
			notes := &modules.PackageHelp{Detail: "old notes", Members: map[string]string{"read": "old member"}}
			if err := base.RegisterSourceWithHelp(path, source, notes); err != nil {
				t.Fatal(err)
			}
			var reg modules.Registry = base
			switch kind {
			case "foreign":
				reg = foreignHelpRegistry{base}
			case "unverified":
				reg = struct{ *modules.StaticRegistry }{base}
			}
			r, err := NewRuntime(RuntimeOptions{Modules: reg})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if kind == "replaced" {
				if err := base.RegisterSourceWithHelp(path, source, &modules.PackageHelp{Detail: "new notes"}); err != nil {
					t.Fatal(err)
				}
			}
			if got := mustEval(t, r, `
				const demo = require("demo");
				help("demo").includes("startup snapshot only") && help("package:demo:demo").includes("old notes") &&
				!help(demo).includes("old notes") && !help(demo.read).includes("old member")
			`, nil); got.Value != true {
				t.Fatal("an identical copy of the source inherited the original help")
			}
		})
	}
}

func TestLoadedPackageHelpAvoidsDescriptorSetters(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterSource("/node_modules/number.js", []byte("module.exports = 42")); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterSource("/node_modules/object.js", []byte(`
		module.exports = {
			n: 1,
			get lazy() { hits++ },
			set write(v) { hits++ },
			get both() { hits++ },
			set both(v) { hits++ }
		};
		Object.setPrototypeOf(module.exports, new Proxy({}, {
			get() { hits++ }, getOwnPropertyDescriptor() { hits++ }
		}));
	`)); err != nil {
		t.Fatal(err)
	}
	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := mustEval(t, r, `
		(() => {
			globalThis.hits = 0;
			require("number");
			require("object");
			const fields = ["value", "writable", "enumerable", "configurable", "get", "set"];
			const hook = Object.create(null);
			hook.configurable = true;
			hook.set = () => { hits++ };
			for (const field of fields) Object.defineProperty(Object.prototype, field, hook);
			try {
				return [help("number"), help("object"), hits].join("|");
			} finally {
				for (const field of fields) delete Object.prototype[field];
			}
		})()
	`, nil).Value.(string)
	for _, want := range []string{"loaded): number|", "n: number", "lazy: [Getter]", "write: [Setter]", "both: [Getter/Setter]", "|0"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in package help and hook count: %s", want, got)
		}
	}
}

func TestPackageHelpSurvivesDuplicateListings(t *testing.T) {
	base := modules.NewStaticRegistry(nil)
	if err := base.RegisterSourceWithHelp("/node_modules/book.js", []byte("exports.read = () => 1"),
		&modules.PackageHelp{Summary: "book summary", Detail: "book manual", Members: map[string]string{"read": "read notes"}}); err != nil {
		t.Fatal(err)
	}
	documented := base.ListAvailable()[0]
	plain := documented
	plain.Help = nil
	empty := plain
	empty.Help = &modules.PackageHelp{}
	other := plain
	other.Help = &modules.PackageHelp{Detail: "second manual"}
	static := plain
	static.Help = &modules.PackageHelp{Detail: documented.Help.Detail}
	for _, infos := range [][]modules.ModuleInfo{
		{plain, empty, other, static, documented},
		{documented, static, other, empty, plain},
	} {
		reg := &listedHelpRegistry{Registry: base, infos: infos}
		r, err := NewRuntime(RuntimeOptions{Modules: reg})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if got := mustEval(t, r, `
			const hits = help.search("package:book:book").matches;
			require.available().join() === "book" && hits.length === 1 &&
			help("book").includes("book manual") && help(hits[0].id).includes("book manual") &&
			!require.list().length && help(require("book").read).includes("read notes")
		`, nil); got.Value != true {
			t.Errorf("lost help with documented entry first = %t", infos[0].Help == documented.Help)
		}
	}
}

func TestPackageHelpTiesUseTheRegisteredSourceAndStableMemberDocs(t *testing.T) {
	const path = "/node_modules/manual.js"
	base := modules.NewStaticRegistry(nil)
	register := func(label string) modules.ModuleInfo {
		t.Helper()
		err := base.RegisterSourceWithHelp(path, []byte("exports.read = () => 42; exports.extra = () => 0"),
			&modules.PackageHelp{Summary: "summary", Detail: "manual text", Members: map[string]string{"read": label}})
		if err != nil {
			t.Fatal(err)
		}
		return base.ListAvailable()[0]
	}
	stale := register("a-stale")
	stale.Help.Members["extra"] = "foreign member"
	current := register("current")
	other := base.ListAvailable()[0]
	other.Help.Members["read"] = "z-other"
	for _, tc := range []struct {
		name          string
		first, second modules.ModuleInfo
	}{
		{"versions", stale, current},
		{"members", other, current},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, infos := range [][]modules.ModuleInfo{{tc.first, tc.second}, {tc.second, tc.first}} {
				reg := &listedHelpRegistry{Registry: base, infos: infos}
				r, err := NewRuntime(RuntimeOptions{Modules: reg})
				if err != nil {
					t.Fatal(err)
				}
				defer r.Close()
				got := mustEval(t, r, `
					const before = help("manual");
					const m = require("manual");
					[before.includes("not yet loaded"), help("manual").includes("package, loaded"),
						help().includes("manual (package) [loaded]"), help(m.read),
						help(m.extra).includes("foreign member"), help.search("package:manual:manual").total].join("|")
				`, nil).Value
				if got != "true|true|true|manual.read\ncurrent|false|1" {
					t.Errorf("first=%q: got %q", infos[0].Help.Members["read"], got)
				}
			}
		})
	}
}

func TestPackageHelpTieCannotAuthorizeLaterReplacement(t *testing.T) {
	const path = "/node_modules/replaced.js"
	base := modules.NewStaticRegistry(nil)
	register := func() modules.ModuleInfo {
		t.Helper()
		err := base.RegisterSourceWithHelp(path, []byte("exports.read = () => 1"),
			&modules.PackageHelp{Detail: "same manual", Members: map[string]string{"read": "member notes"}})
		if err != nil {
			t.Fatal(err)
		}
		return base.ListAvailable()[0]
	}
	reg := &listedHelpRegistry{Registry: base, infos: []modules.ModuleInfo{register(), register()}}
	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	register()
	if got := mustEval(t, r, `
		const replaced = require("replaced");
		help("replaced").includes("startup snapshot only") &&
			!help(replaced.read).includes("member notes")
	`, nil); got.Value != true {
		t.Fatal("a new registration inherited an earlier entry's manual")
	}
}

func TestPackageHelpCurrentEntryPrecedesManualAndPathOrder(t *testing.T) {
	for _, tc := range []struct{ name, oldFile, oldDetail string }{
		{"manual", "a.js", "aaa obsolete"},
		{"path", "z.js", "current notes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := modules.NewStaticRegistry(nil)
			register := func(file, detail, member string) modules.ModuleInfo {
				t.Helper()
				const dir = "/node_modules/book/"
				if err := base.RegisterSource(dir+"package.json", []byte(fmt.Sprintf(`{"main":%q}`, file))); err != nil {
					t.Fatal(err)
				}
				if err := base.RegisterSourceWithHelp(dir+file, []byte("exports.read = () => 1"),
					&modules.PackageHelp{Summary: "shared", Detail: detail, Members: map[string]string{"read": member}}); err != nil {
					t.Fatal(err)
				}
				return base.ListAvailable()[0]
			}
			old := register(tc.oldFile, tc.oldDetail, "obsolete member")
			current := register("a.js", "current notes", "current member")
			for _, infos := range [][]modules.ModuleInfo{{old, current}, {current, old}} {
				r, err := NewRuntime(RuntimeOptions{Modules: &listedHelpRegistry{Registry: base, infos: infos}})
				if err != nil {
					t.Fatal(err)
				}
				defer r.Close()
				got := mustEval(t, r, `
					const book = require("book");
					[help("book"), help("package:book:book"), help(book.read)].join("|")
				`, nil).Value.(string)
				if !strings.Contains(got, "package, loaded") || strings.Count(got, "current notes") != 2 || !strings.Contains(got, "current member") {
					t.Errorf("wrong package documentation: %q", got)
				}
			}
		})
	}
}

func TestPackageHelpDuplicateClippedDescriptionIsStable(t *testing.T) {
	base := modules.NewStaticRegistry(nil)
	prefix := strings.Repeat("x", modules.MaxSummaryBytes-len("…"))
	entry := func(summary string) modules.ModuleInfo {
		return modules.ModuleInfo{Name: "book", Kind: "package", Help: &modules.PackageHelp{Summary: summary, Detail: "same"}}
	}
	short, long := entry(prefix+"…"), entry(prefix+" tail")
	for _, infos := range [][]modules.ModuleInfo{{short, long}, {long, short}} {
		reg := &listedHelpRegistry{Registry: base, infos: infos}
		r, err := NewRuntime(RuntimeOptions{Modules: reg})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if got := mustEval(t, r, `help.search("book").partial`, nil).Value; got != true {
			t.Errorf("lost partial signal with first description of %d bytes", len(infos[0].Help.Summary))
		}
	}
}
