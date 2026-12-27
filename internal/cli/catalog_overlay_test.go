package cli

import (
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestRunCatalogHidesShadowedInternalUserModule(t *testing.T) {
	base := mode.NewStaticRegistry(nil)
	if err := base.RegisterNativeWithDescription(internalRunUserModuleName, "private registration", nil); err != nil {
		t.Fatal(err)
	}
	reg := &runUserOverlayRegistry{base: base, exports: buildRunUserExports()}
	got, err := mode.Run(t.Context(), mode.Options{Modules: reg}, mode.Request{Code: `
		!help.search("doro/run_user").total && !help().includes("private registration") &&
		!require.available().includes("doro/run_user") && require("doro/run_user").name==="user"
	`})
	if err != nil || got.Value != true {
		t.Fatalf("internal module exposed: %v %v", got.Value, err)
	}
}
