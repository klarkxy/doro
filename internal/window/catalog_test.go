package window

import (
	"strconv"
	"testing"

	"github.com/klarkxy/doro/mode"
)

type windowPublicList struct {
	*mode.StaticRegistry
	listed int
}

func (r *windowPublicList) ListAvailable() []mode.ModuleInfo {
	r.listed++
	return []mode.ModuleInfo{
		{Name: "visible", Kind: "native", Description: "published"},
		{Name: "library", Kind: "package", Description: "chapter lookup"},
		{Name: "library", Kind: "native", Description: "no longer present"},
	}
}

func TestWindowCatalogKeepsPackageCandidatesAndPrivateMetadataApart(t *testing.T) {
	reg := &windowPublicList{StaticRegistry: mode.NewStaticRegistry(nil)}
	for _, name := range []string{"visible", "private"} {
		if err := reg.RegisterNativeWithDescription(name, "private description", nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := reg.RegisterPackage("library", map[string]string{"index.js": `throw Error("loaded unexpectedly")`}); err != nil {
		t.Fatal(err)
	}
	opts := mode.Options{Modules: reg}
	w, err := New(Config{ModeOptions: opts})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	check := func(s *mode.Session, code string) {
		t.Helper()
		res, err := s.Submit(t.Context(), mode.Request{Code: code})
		if err != nil || res.Value != true {
			t.Errorf("code %s: %v %v", code, res.Value, err)
		}
	}
	const scope = `require.available().join()==="library,visible" &&
		help.search("chapter").matches[0]?.id==="package:library:library" &&
		help("visible").includes("published") && !help().includes("private") &&
		!help.search("doro/window").total`
	check(w.Session(), scope)
	check(w.Session(), `session.status().modules.join()==="visible"`)
	if reg.listed != 1 {
		t.Errorf("listed %d times in standalone window", reg.listed)
	}
	bridge := &HostBridge{humanActor: "user"}
	s, err := bridge.createDeferredSession(opts, newWindowCatalog(opts), &statusVM{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	check(s, scope)
	if reg.listed != 2 {
		t.Errorf("listed %d times for two VMs", reg.listed)
	}
}

func BenchmarkWindowRequireAvailable(b *testing.B) {
	for _, count := range []int{1, 8192} {
		base := mode.NewStaticRegistry(nil)
		exports := make(map[string]any, count)
		for i := range count {
			exports[strconv.Itoa(i)] = i
		}
		if err := base.RegisterNative("tools", exports); err != nil {
			b.Fatal(err)
		}
		opts := mode.Options{Modules: base}
		catalog := newWindowCatalog(opts)
		for kind, reg := range map[string]mode.ModuleRegistry{
			"standalone": &windowOverlayRegistry{windowCatalog: catalog, base: base, name: internalWindowModuleName},
			"host":       &deferredWindowOverlayRegistry{windowCatalog: catalog, base: base},
		} {
			b.Run(kind+"/exports="+strconv.Itoa(count), func(b *testing.B) {
				s, err := mode.New(mode.Options{Modules: reg})
				if err != nil {
					b.Fatal(err)
				}
				defer s.Close()
				req := mode.Request{Code: "require.available().join()"}
				b.ReportAllocs()
				for b.Loop() {
					got, err := s.Submit(b.Context(), req)
					if err != nil || got.Value != "tools" {
						b.Fatal(got, err)
					}
				}
			})
		}
	}
}

type revocableWindowRegistry struct {
	*mode.StaticRegistry
	withdrawn bool
}

func (r *revocableWindowRegistry) UnwrapModuleSources() mode.ModuleRegistry { return r.StaticRegistry }

func (r *revocableWindowRegistry) LookupNative(name string) (*mode.NativeModule, bool) {
	if r.withdrawn {
		return nil, false
	}
	return r.StaticRegistry.LookupNative(name)
}

func TestWindowCatalogRechecksNativeVisibility(t *testing.T) {
	for _, kind := range []string{"standalone", "host"} {
		t.Run(kind, func(t *testing.T) {
			base := &revocableWindowRegistry{StaticRegistry: mode.NewStaticRegistry(nil)}
			calls := 0
			if err := base.RegisterModule(mode.NativeModule{Name: "tools", Discover: func() []mode.Operation {
				calls++
				return []mode.Operation{{Source: "host", Name: "read", Detail: "usage"}}
			}}); err != nil {
				t.Fatal(err)
			}
			catalog := newWindowCatalog(mode.Options{Modules: base})
			var reg mode.ModuleRegistry = &windowOverlayRegistry{windowCatalog: catalog, base: base, name: internalWindowModuleName}
			if kind == "host" {
				reg = &deferredWindowOverlayRegistry{windowCatalog: catalog, base: base}
			}
			s, err := mode.New(mode.Options{Modules: reg})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			check := func(code string) {
				t.Helper()
				got, err := s.Submit(t.Context(), mode.Request{Code: code})
				if err != nil || got.Value != true {
					t.Fatalf("%s: result=%v error=%v", code, got.Value, err)
				}
			}
			const hidden = `!require.available().length && !help.search("tools").total &&
				!help("host:tools:read").includes("usage") && !help("tools").includes("native")`
			base.withdrawn = true
			check(hidden)
			base.withdrawn = false
			check(`const tools = require("tools"); require.available().join() === "tools"`)
			base.withdrawn = true
			check(hidden + ` && !help(tools).includes("native")`)
			if calls != 0 {
				t.Fatalf("consulted withdrawn provider %d times", calls)
			}
			base.withdrawn = false
			check(`require.available().join() === "tools" && help("host:tools:read").includes("usage")`)
		})
	}
}

// A promoted method must not opt a wrapper's overridden LookupNative
// into delegation, even when it embeds one of the optimized overlays.
type filteredWindowRegistry struct{ *windowOverlayRegistry }

func (*filteredWindowRegistry) LookupNative(string) (*mode.NativeModule, bool) { return nil, false }

func TestWindowCatalogRespectsOuterLookup(t *testing.T) {
	base := mode.NewStaticRegistry(nil)
	if err := base.RegisterNative("private", nil); err != nil {
		t.Fatal(err)
	}
	reg := &filteredWindowRegistry{&windowOverlayRegistry{
		windowCatalog: newWindowCatalog(mode.Options{Modules: base}), base: base, name: internalWindowModuleName,
	}}
	got, err := mode.Run(t.Context(), mode.Options{Modules: reg}, mode.Request{Code: `
		!require.available().length && !help.search("private").total && !help("private").includes("native")
	`})
	if err != nil || got.Value != true {
		t.Fatalf("outer lookup bypassed: %v, %v", got.Value, err)
	}
}
