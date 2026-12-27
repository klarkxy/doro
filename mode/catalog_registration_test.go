package mode_test

import (
	"context"
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode"
)

// Some registry adapters use scratch space for the next lookup. Neither
// the returned struct nor the map it points to belongs to the loader.
type scratchRegistry struct {
	*mode.StaticRegistry
	scratch   mode.NativeModule
	table     map[string]any
	replaced  bool
	operation string
}

func (r *scratchRegistry) ListAvailable() []mode.ModuleInfo {
	return []mode.ModuleInfo{{Name: "alpha", Kind: "native"}, {Name: "beta", Kind: "native"}}
}

func (r *scratchRegistry) LookupNative(name string) (*mode.NativeModule, bool) {
	if name != "alpha" && name != "beta" {
		return nil, false
	}
	version := name
	if name == "alpha" && r.replaced {
		version = "later"
	}
	clear(r.table)
	r.table[version] = mode.NewSyncFunc(version, func(context.Context, []any) (any, error) { return version, nil })
	r.scratch = mode.NativeModule{
		Name: name, Exports: r.table,
		Discover: func() []mode.Operation {
			return []mode.Operation{{Source: "service", Name: r.operation, Detail: version + " notes"}}
		},
	}
	return &r.scratch, true
}

func TestCatalogOwnsLoadedRegistrationButKeepsDiscoveryLive(t *testing.T) {
	r := &scratchRegistry{StaticRegistry: mode.NewStaticRegistry(nil), table: map[string]any{}, operation: "first"}
	s := catalogSession(t, r)
	if got := catalogEval(t, s, `require("alpha").alpha()`); got != "alpha" {
		t.Fatal(got)
	}
	r.replaced = true
	r.operation = "updated"
	if got := catalogEval(t, s, `require("beta").beta()`); got != "beta" {
		t.Fatal(got)
	}
	for _, code := range []string{
		`help.search("function:alpha:").matches.map(x=>x.name).join() === "alpha"`,
		`help.search("service:alpha:").matches[0].name === "updated"`,
		`help("service:alpha:updated").includes("alpha notes")`,
		`help("alpha").includes("alpha (sync)")`,
		`require("alpha").alpha() === "alpha"`,
	} {
		if got := catalogEval(t, s, code); got != true {
			t.Errorf("loaded metadata changed for %s", code)
		}
	}
	cold := catalogSession(t, r)
	if got := catalogEval(t, cold, `help.search("function:alpha:").matches[0].name`); got != "later" {
		t.Fatalf("fresh VM saw %v", got)
	}
}

type reusedFuncRegistry struct {
	*mode.StaticRegistry
	slot mode.HostFunc
}

func (r *reusedFuncRegistry) ListAvailable() []mode.ModuleInfo {
	return []mode.ModuleInfo{{Name: "alpha", Kind: "native"}, {Name: "beta", Kind: "native"}}
}

func (r *reusedFuncRegistry) LookupNative(name string) (*mode.NativeModule, bool) {
	if name != "alpha" && name != "beta" {
		return nil, false
	}
	r.slot = *mode.NewHostFunc(mode.HostFuncOptions{
		Name: name, Description: name + " summary", Detail: name + " notes", Sync: name == "alpha",
	}, func(context.Context, []any) (any, error) { return name, nil })
	return &mode.NativeModule{Name: name, Exports: map[string]any{
		"run": &r.slot, "nested": []any{map[string]any{"run": &r.slot}},
	}}, true
}

func TestCatalogPinsHostFuncAcrossRegistryLookups(t *testing.T) {
	r := &reusedFuncRegistry{StaticRegistry: mode.NewStaticRegistry(nil)}
	s := catalogSession(t, r)
	catalogEval(t, s, `const a = require("alpha"); const nested = a.nested[0].run; require.available()`)
	for _, code := range []string{
		`a.run() === "alpha"`, `nested() === "alpha"`,
		`help(a.run).includes("alpha notes")`,
		`help("alpha").includes("run (sync): alpha summary")`,
		`help.search("function:alpha:run").matches[0].summary === "alpha summary"`,
		`help("function:alpha:run").includes("alpha notes")`,
		`(await require("beta").run()) === "beta" && require("alpha").run() === "alpha"`,
	} {
		if got := catalogEval(t, s, code); got != true {
			t.Errorf("reused HostFunc changed binding for %s", code)
		}
	}
}

func TestCatalogDescriptionFollowsNativeWithoutAvailableLister(t *testing.T) {
	base := mode.NewStaticRegistry(nil)
	register := func(version string) {
		t.Helper()
		fn := mode.NewSyncFunc("run", func(context.Context, []any) (any, error) { return version, nil })
		if err := base.RegisterModule(mode.NativeModule{
			Name: "tools", Description: version + " docs", Exports: map[string]any{"run": fn},
			Discover: func() []mode.Operation { return []mode.Operation{{Source: "host", Name: version}} },
		}); err != nil {
			t.Fatal(err)
		}
	}
	register("startup")
	// Expose just the required interface. There is no public description override.
	reg := struct{ mode.ModuleRegistry }{base}
	if infos := mode.ModuleCandidates(reg); len(infos) != 1 || infos[0].Description != "startup docs" {
		t.Fatalf("host overlay lost fallback description: %+v", infos)
	}
	s := catalogSession(t, reg)
	register("bound")
	check := func() {
		t.Helper()
		for _, code := range []string{
			`help("tools")`, `help()`, `help("module:tools:tools")`,
			`help.search("module:tools:tools").matches[0].summary`,
		} {
			if got := catalogEval(t, s, code).(string); !strings.Contains(got, "bound docs") {
				t.Errorf("%s returned %q", code, got)
			}
		}
	}
	check()
	if got := catalogEval(t, s, `!require.list().length && require("tools").run() === "bound"`); got != true {
		t.Fatal("help loaded the module or require missed the replacement")
	}
	register("later")
	check()
	if got := catalogEval(t, s, `help(require("tools")).includes("bound docs") &&
		help.search("host:tools:").matches[0].name === "bound" && require("tools").run() === "bound"`); got != true {
		t.Fatal("loaded module help, discovery and function disagree")
	}
}
