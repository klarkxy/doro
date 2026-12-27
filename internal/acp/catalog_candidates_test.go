package acp

import (
	"testing"

	"github.com/klarkxy/doro/mode"
)

type publicCandidates struct{ *mode.StaticRegistry }

func (r publicCandidates) ListAvailable() []mode.ModuleInfo {
	return []mode.ModuleInfo{
		{Name: "book", Kind: "package", Description: "chapter lookup"},
		{Name: "book", Kind: "native", Description: "absent"},
		{Name: "user", Kind: "native", Description: "public native"},
		{Name: "user", Kind: "package", Description: "shadowed"},
	}
}

func TestACPCatalogPreservesBothBaseCandidates(t *testing.T) {
	base := mode.NewStaticRegistry(nil)
	if err := base.RegisterNativeWithDescription("user", "private", nil); err != nil {
		t.Fatal(err)
	}
	if err := base.RegisterPackage("book", map[string]string{"index.js": `throw Error()`}); err != nil {
		t.Fatal(err)
	}
	reg := newOverlayRegistry(publicCandidates{base}, "user", nil)
	got, err := mode.Run(t.Context(), mode.Options{Modules: reg}, mode.Request{Code: `
		help.search("chapter").matches[0]?.id==="package:book:book" &&
		help("module:user:user").includes("public native") && !help().includes("shadowed") &&
		!require.list().length
	`})
	if err != nil || got.Value != true {
		t.Fatalf("lost base candidate: %v %v", got.Value, err)
	}
}
