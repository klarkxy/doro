package mode_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode"
)

type unorderedCatalog struct {
	*catalogWrapper
	infos []mode.ModuleInfo
}

func (r unorderedCatalog) ListAvailable() []mode.ModuleInfo { return r.infos }

func TestCatalogNormalizesAnOwnedCopyOfPublicMetadata(t *testing.T) {
	r := mode.NewStaticRegistry(nil)
	calls := 0
	if err := r.RegisterModule(mode.NativeModule{Name: "alpha", Description: "private", Discover: func() []mode.Operation { calls++; return nil }}); err != nil {
		t.Fatal(err)
	}
	if err := r.RegisterNative("zulu", nil); err != nil {
		t.Fatal(err)
	}
	if err := r.RegisterPackage("book", map[string]string{"index.js": "module.exports = 42"}); err != nil {
		t.Fatal(err)
	}
	infos := []mode.ModuleInfo{
		{Name: "book", Kind: "package", Description: "second"},
		{Name: "book", Kind: "native", Description: "stale"},
		{Name: "book", Kind: "invalid"},
		{Name: "book", Kind: "package", Description: "first"},
		{Name: "zulu", Kind: "native"},
		{Name: "alpha", Kind: "package"},
		{Name: "alpha", Kind: "native", Description: "second"},
		{Name: "alpha", Kind: "native", Description: "first"},
	}
	for range 2 {
		original := slices.Clone(infos)
		reg := unorderedCatalog{&catalogWrapper{StaticRegistry: r}, infos}
		if !slices.ContainsFunc(mode.Capabilities(reg), func(c mode.Capability) bool {
			return c.ID == "package:book:book" && c.Summary == "first"
		}) {
			t.Error("missing fallback package in host catalog")
		}
		s := catalogSession(t, reg)
		calls = 0
		if got := catalogEval(t, s, `help.search("module:alpha:alpha").matches[0].summary`); got != "first" || calls != 1 {
			t.Fatalf("summary=%v, Discover called %d times", got, calls)
		}
		if got := catalogEval(t, s, `help.search("book").matches[0]?.id === "package:book:book" &&
			help().includes("book (package): first") && require.available().join() === "alpha,book,zulu"`); got != true || reg.loads != 0 {
			t.Errorf("package fallback=%v, source reads=%d", got, reg.loads)
		}
		if got := catalogEval(t, s, `require("book")`); got != int64(42) {
			t.Fatal(got)
		}
		if got := catalogEval(t, s, `[help("alpha"), help(require("alpha"))].every(x => x.includes("first") && !x.includes("private"))`); got != true {
			t.Error("native help ignored the public description")
		}
		if !slices.Equal(infos, original) {
			t.Fatal("caller-owned list changed")
		}
		slices.Reverse(infos)
	}
}

type catalogWrapper struct {
	*mode.StaticRegistry
	loads int
}

func (w *catalogWrapper) LoadSource(path string) ([]byte, error) {
	w.loads++
	return w.StaticRegistry.LoadSource(path)
}

func TestCatalogPackageShadowingUsesTopLevelResolution(t *testing.T) {
	for _, wrapped := range []bool{false, true} {
		r := mode.NewStaticRegistry(nil)
		if err := r.RegisterPackage("book", map[string]string{"index.js": `
			const book = {source: "package", reads: 0};
			Object.defineProperty(module, "exports", {get() { book.reads++; return book }});
		`}); err != nil {
			t.Fatal(err)
		}
		w := &catalogWrapper{StaticRegistry: r}
		var reg mode.ModuleRegistry = r
		if wrapped {
			reg = w
		}
		cold, loaded := catalogSession(t, reg), catalogSession(t, reg)
		const pkg = `help.search("package:book:book").total === 1 && help("package:book:book").includes("require(")`
		if catalogEval(t, cold, pkg) != true || catalogEval(t, loaded, `const book = require("book"); book.source`) != "package" {
			t.Fatal("missing package before shadowing")
		}
		before := w.loads
		if err := r.RegisterNative("book", map[string]any{"source": "native"}); err != nil {
			t.Fatal(err)
		}
		if catalogEval(t, cold, `help.search("package:book:book").total === 0 && !help("package:book:book").includes("require(")`) != true {
			t.Errorf("wrapped=%t: stale package still advertised", wrapped)
		}
		// Only a direct StaticRegistry advertises new native registrations.
		if got := catalogEval(t, cold, `help.search("module:book:book").total === 1`); got != !wrapped {
			t.Errorf("wrapped=%t: native visibility %v", wrapped, got)
		}
		if catalogEval(t, loaded, pkg) != true || catalogEval(t, loaded, `help.search("module:book:book").total`) != int64(0) {
			t.Errorf("wrapped=%t: existing package resolution lost", wrapped)
		}
		if wrapped && catalogEval(t, cold, `require.available().length === 0 && !help().includes("book (") &&
			!help("book").includes("native")`) != true {
			t.Error("shadowed package or private native advertised")
		}
		if got := catalogEval(t, loaded, `require.available().join() === "book" && help().includes("book (package) [loaded]") &&
			help("book").includes("[Getter]") && book.reads === 1`); got != true {
			t.Errorf("wrapped=%t: missing loaded package or inspected exports getter", wrapped)
		}
		if before != w.loads {
			t.Fatal("search read package sources")
		}
		if catalogEval(t, loaded, `require("book").source`) != "package" || catalogEval(t, cold, `require("book").source`) != "native" {
			t.Fatal("require cache changed")
		}
		if wrapped && catalogEval(t, cold, `help(require("book")).includes("native")`) != false {
			t.Error("loaded private native advertised")
		}
	}
}

func TestCatalogRefreshesLateStaticNamesAndReplacements(t *testing.T) {
	r := mode.NewStaticRegistry(nil)
	s := catalogSession(t, r)
	for _, desc := range []string{"first", "second"} {
		if err := r.RegisterNativeWithDescription("late", desc, nil); err != nil {
			t.Fatal(err)
		}
		if got := catalogEval(t, s, `help.search("module:late:late").matches[0].summary`); got != desc {
			t.Fatalf("got %v after registering %q", got, desc)
		}
	}
}

func TestCatalogTracksLoadedRegistrationAndLiveDiscovery(t *testing.T) {
	r := mode.NewStaticRegistry(nil)
	register := func(version string, operation *string) {
		t.Helper()
		fn := mode.NewSyncFunc(version, func(context.Context, []any) (any, error) { return version, nil })
		if err := r.RegisterModule(mode.NativeModule{
			Name: "tools", Description: version + " docs", Exports: map[string]any{version: fn},
			Discover: func() []mode.Operation {
				return []mode.Operation{{Source: "mcp", Name: *operation, Detail: version + " usage"}}
			},
		}); err != nil {
			t.Fatal(err)
		}
	}
	op := "first"
	register("original", &op)
	loaded, cold := catalogSession(t, r), catalogSession(t, r)
	if got := catalogEval(t, loaded, `require("tools").original()`); got != "original" {
		t.Fatal(got)
	}
	op = "refresh"
	if got := catalogEval(t, loaded, `help("mcp:tools:refresh")`); !strings.Contains(got.(string), "original usage") {
		t.Fatal(got)
	}
	next := "refresh"
	register("replacement", &next)
	for _, tc := range []struct {
		s            *mode.Session
		want, absent string
	}{
		{loaded, "original", "replacement"},
		{cold, "replacement", "original"},
	} {
		for _, code := range []string{
			`help.search("module:tools:tools").matches[0].summary`,
			`help.search("function:tools:").matches[0].name`,
			`help("mcp:tools:refresh")`, `help("tools")`, `help()`,
		} {
			got := catalogEval(t, tc.s, code).(string)
			if !strings.Contains(got, tc.want) || strings.Contains(got, tc.absent) {
				t.Errorf("%s: want %s only, got %s", code, tc.want, got)
			}
		}
		if catalogEval(t, tc.s, `help("function:tools:`+tc.absent+`").includes("require(")`) != false ||
			catalogEval(t, tc.s, `require("tools").`+tc.want+`()`) != tc.want {
			t.Fatal("detail and require disagree")
		}
	}
}

func BenchmarkWrappedAvailable(b *testing.B) {
	for _, count := range []int{1, 8192} {
		b.Run(fmt.Sprintf("exports=%d", count), func(b *testing.B) {
			base := mode.NewStaticRegistry(nil)
			exports := make(map[string]any, count)
			for i := range count {
				exports[fmt.Sprint(i)] = i
			}
			if err := base.RegisterNative("tools", exports); err != nil {
				b.Fatal(err)
			}
			s, err := mode.New(mode.Options{Modules: &listedOverlay{StaticRegistry: base}})
			if err != nil {
				b.Fatal(err)
			}
			defer s.Close()
			b.ReportAllocs()
			for b.Loop() {
				got, err := s.Submit(b.Context(), mode.Request{Code: "require.available().join()"})
				if err != nil || got.Value != "tools" {
					b.Fatal(got, err)
				}
			}
		})
	}
}

// Like the window overlay, this registry forwards package sources and the
// public listing. Native visibility is still decided by LookupNative.
type listedOverlay struct {
	*mode.StaticRegistry
	withdrawn bool
}

func (r *listedOverlay) UnwrapModuleSources() mode.ModuleRegistry { return r.StaticRegistry }

func (r *listedOverlay) LookupNative(name string) (*mode.NativeModule, bool) {
	if r.withdrawn {
		return nil, false
	}
	return r.StaticRegistry.LookupNative(name)
}

func TestCatalogSourceDelegationDoesNotGrantNativeVisibility(t *testing.T) {
	r := &listedOverlay{StaticRegistry: mode.NewStaticRegistry(nil)}
	if err := r.RegisterNative("tools", nil); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, r)
	for _, withdrawn := range []bool{false, true, false} {
		r.withdrawn = withdrawn
		if got := catalogEval(t, s, `require.available().includes("tools")`); got != !withdrawn {
			t.Fatalf("withdrawn=%t, listed=%v", withdrawn, got)
		}
	}
}

func TestCatalogPackageCompletesAfterNativeAppearsDuringInit(t *testing.T) {
	r := mode.NewStaticRegistry(nil)
	if err := r.RegisterNative("install", map[string]any{
		"shadow": mode.NewSyncFunc("shadow", func(context.Context, []any) (any, error) {
			return nil, r.RegisterNative("book", nil)
		}),
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.RegisterPackage("book", map[string]string{"index.js": `
		require("install").shadow();
		exports.during = help.search("module:book:book").total;
	`}); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, r)
	got := catalogEval(t, s, `
		const book=require("book");
		[book.during,require.resolve("book"),help.search("package:book:book").total,
			help.search("module:book:book").total,help("book").includes("loaded")].join("|")
	`)
	if got != "1|package:book:book|1|0|true" {
		t.Errorf("resolution and search disagree: %v", got)
	}
}

func TestCatalogLoadedPackageLeavesRoomForMembers(t *testing.T) {
	base := mode.NewStaticRegistry(nil)
	if err := base.RegisterPackage("book", map[string]string{"index.js": "exports.read = () => 1"}); err != nil {
		t.Fatal(err)
	}
	reg := unorderedCatalog{&catalogWrapper{StaticRegistry: base}, []mode.ModuleInfo{
		{Name: "book", Kind: "package", Description: strings.Repeat("x", 20000)},
	}}
	s := catalogSession(t, reg)
	if got := catalogEval(t, s, `require("book");help("book").includes("read: function")`); got != true {
		t.Error("long description hid package members")
	}
}

func TestCatalogMissingIDKeepsUnavailableReason(t *testing.T) {
	s, err := mode.New(mode.Options{UnavailableCapabilities: []mode.UnavailableCapability{{Name: "mcp:tools:lookup", Reason: "workspace not connected"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := catalogEval(t, s, `help("mcp:tools:lookup").includes("workspace not connected")`); got != true {
		t.Error("lost explicit unavailable reason")
	}
}

func TestMountedModuleNotShadowedByUnavailableCapabilities(t *testing.T) {
	// 1. External local/native `process` module must never be shadowed by unavailableCaps ["process", "process.env"].
	t.Run("external_process_package_overrides_unavailable", func(t *testing.T) {
		reg := mode.NewStaticRegistry(nil)
		if err := reg.RegisterPackage("process", map[string]string{
			"index.js": `exports.customPing = () => "ok";`,
		}); err != nil {
			t.Fatal(err)
		}
		s, err := mode.New(mode.Options{
			Modules: reg,
			UnavailableCapabilities: []mode.UnavailableCapability{
				{Name: "process", Reason: "enable with --cap env or --cap exec"},
				{Name: "process.env", Reason: "enable with --cap env or --cap exec", OwnerModule: "process"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()

		top := catalogEval(t, s, `help()`).(string)
		if strings.Contains(top, "Unavailable capabilities:") || strings.Contains(top, "process: unavailable") {
			t.Fatalf("help() marked mounted package process unavailable:\n%s", top)
		}
		procHelp := catalogEval(t, s, `help("process")`).(string)
		if strings.Contains(procHelp, "unavailable") || !strings.Contains(procHelp, `module "process"`) {
			t.Fatalf("help(\"process\") shadowed by unavailableCaps:\n%s", procHelp)
		}
	})

	// 2. Independent dotted module names (e.g. "lib" vs "lib.v2") must NOT shadow each other
	// when OwnerModule is unset.
	t.Run("independent_dotted_module_not_hidden_by_prefix", func(t *testing.T) {
		reg := mode.NewStaticRegistry(nil)
		if err := reg.RegisterNative("lib", map[string]any{"v": 1}); err != nil {
			t.Fatal(err)
		}
		s, err := mode.New(mode.Options{
			Modules: reg,
			UnavailableCapabilities: []mode.UnavailableCapability{
				{Name: "lib", Reason: "omitted built-in lib"},
				{Name: "lib.v2", Reason: "enable with --cap v2"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()

		top := catalogEval(t, s, `help()`).(string)
		if strings.Contains(top, "lib: unavailable") {
			t.Fatalf("help() should hide exact mounted module lib:\n%s", top)
		}
		if !strings.Contains(top, "lib.v2: unavailable") {
			t.Fatalf("help() wrongly hid independent dotted module lib.v2:\n%s", top)
		}
		v2Help := catalogEval(t, s, `help("lib.v2")`).(string)
		if !strings.Contains(v2Help, "enable with --cap v2") {
			t.Fatalf("help(\"lib.v2\") wrongly shadowed by lib:\n%s", v2Help)
		}
	})

	// 3. Built-in `process` mounted in run mode without env: "process" is NOT OwnerModule,
	// so member-level "process.env" unavailable hint MUST be preserved.
	t.Run("member_hint_preserved_when_parent_not_unavailable", func(t *testing.T) {
		reg := mode.NewStaticRegistry(nil)
		if err := reg.RegisterPackage("process", map[string]string{
			"index.js": `exports.argv = [];`,
		}); err != nil {
			t.Fatal(err)
		}
		s, err := mode.New(mode.Options{
			Modules: reg,
			UnavailableCapabilities: []mode.UnavailableCapability{
				{Name: "process.env", Reason: "enable with --cap env or --cap exec"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()

		top := catalogEval(t, s, `help()`).(string)
		if !strings.Contains(top, "Unavailable capabilities:") || !strings.Contains(top, "process.env: unavailable") {
			t.Fatalf("help() dropped member-level process.env unavailable hint:\n%s", top)
		}
		envHelp := catalogEval(t, s, `help("process.env")`).(string)
		if !strings.Contains(envHelp, "--cap env") {
			t.Fatalf("help(\"process.env\") lost unavailable hint:\n%s", envHelp)
		}
	})
}
