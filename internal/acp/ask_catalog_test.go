package acp

import (
	"context"
	"testing"

	"github.com/klarkxy/doro/mode"
)

type publicUserRegistry struct {
	*mode.StaticRegistry
	visible bool
}

func (r publicUserRegistry) ListAvailable() []mode.ModuleInfo {
	if !r.visible {
		return nil
	}
	return []mode.ModuleInfo{{Name: "user", Kind: "native", Description: "public participant"}}
}

func TestUserOverlayCatalogFollowsNativePrecedence(t *testing.T) {
	base := mode.NewStaticRegistry(nil)
	if err := base.RegisterNativeWithDescription("user", "private description", map[string]any{"name": "original"}); err != nil {
		t.Fatal(err)
	}
	pkg := mode.NewStaticRegistry(nil)
	if err := pkg.RegisterPackage("user", map[string]string{"index.js": "throw Error()"}); err != nil {
		t.Fatal(err)
	}
	ask := mode.NewSyncFunc("ask", func(context.Context, []any) (any, error) { return "overlay", nil })
	for _, tc := range []struct {
		name  string
		base  mode.ModuleRegistry
		check string
	}{
		{"public native", publicUserRegistry{base, true}, `hit.summary === "public participant" &&
			help(hit.id).includes("public participant") && help.search("user.ask").total === 0 &&
			require("user").name === "original"`},
		{"unlisted native", publicUserRegistry{base, false}, `!hit && require("user").name === "original"`},
		{"package", pkg, `hit.summary.includes("ACP user") && require("user").ask() === "overlay"`},
		{"absent", nil, `hit.summary.includes("ACP user") && require("user").ask() === "overlay"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := newOverlayRegistry(tc.base, "user", map[string]any{"ask": ask})
			got, err := mode.Run(t.Context(), mode.Options{Modules: reg}, mode.Request{
				Code: `const hit = help.search("module:user:user").matches[0]; ` + tc.check,
			})
			if err != nil || got.Value != true {
				t.Fatalf("catalog disagrees with require: %+v, %v", got, err)
			}
		})
	}
}
