package window

import (
	"testing"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/preset"
	"github.com/klarkxy/doro/mode"
)

func TestWindowOverlayPackageHelp(t *testing.T) {
	build, err := preset.DefaultRegistry().Build(t.Context(), []string{"coding"}, preset.ApplyOptions{
		WorkDir: t.TempDir(), TrustMode: true, InitialEnv: []string{},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer build.Close()
	base := build.Registry
	opts := mode.Options{Modules: base}
	bridge := NewHostBridge(host.SessionKey{Name: "help"}, opts)
	for name, reg := range map[string]mode.ModuleRegistry{
		"standalone": &windowOverlayRegistry{windowCatalog: newWindowCatalog(opts), base: base, name: internalWindowModuleName},
		"host":       &deferredWindowOverlayRegistry{windowCatalog: newWindowCatalog(opts), base: base, bridge: bridge},
	} {
		t.Run(name, func(t *testing.T) {
			s, err := mode.New(mode.Options{Modules: reg})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			out, err := s.Submit(t.Context(), mode.Request{Code: `
    const found=help.search("nothrow").matches.find(m=>m.module==="$");
    const dollar=require("$");
    found && help(found.id).includes("ProcessError") &&
      help("$").includes("package, loaded") && help(dollar).includes("ProcessError") &&
      help(dollar.parse).includes("without starting") &&
      !require.available().some(name=>name.startsWith("doro/window"))
   `})
			if err != nil || out.Value != true {
				t.Fatalf("window help: %+v, %v", out, err)
			}
		})
	}
}
