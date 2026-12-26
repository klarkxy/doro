package window

import (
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
	s, err := bridge.createDeferredSession(opts, newWindowCatalog(opts))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	check(s, scope)
	if reg.listed != 2 {
		t.Errorf("listed %d times for two VMs", reg.listed)
	}
}
