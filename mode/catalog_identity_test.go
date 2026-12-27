package mode_test

import (
	"context"
	"github.com/klarkxy/doro/mode"
	"strings"
	"testing"
)

type publicList struct{ *mode.StaticRegistry }

func (p publicList) ListAvailable() []mode.ModuleInfo {
	items := p.StaticRegistry.ListAvailable()
	for i := range items {
		items[i].Description = "public"
	}
	return items
}

func TestCatalogHelpResolvesExactNames(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	fn := mode.NewSyncFunc("lookup", func(context.Context, []any) (any, error) { return "ok", nil })
	if err := reg.RegisterModule(mode.NativeModule{
		Name: "example", Description: "private", Exports: map[string]any{"": *fn, "\a": fn},
		Discover: func() []mode.Operation {
			return []mode.Operation{
				{Name: "op", Source: "custom", Detail: "first"},
				{Name: ".help", Source: "custom"},
				{Name: "op ", Source: "custom", Detail: "second"},
				{Name: "other", Source: "custom", Keywords: []string{"example.op"}},
				{Name: strings.Repeat("long", 2000), Source: "custom"},
			}
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterNative("@broken", nil); err != nil {
		t.Fatal(err)
	}
	r := publicList{reg}
	sess, err := mode.New(mode.Options{Modules: r})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	check := func(code string, expected any) {
		t.Helper()
		res, e := sess.Submit(t.Context(), mode.Request{Code: code})
		if e != nil || res.Value != expected {
			t.Fatalf("code %s returned %+v, %v", code, res, e)
		}
	}
	count := 0
	for _, item := range mode.Capabilities(r) {
		if item.Module == "@broken" || item.Summary == "private" {
			t.Fatal(item)
		}
		if item.Source == "function" {
			check(strings.Replace(item.Detail, "...args", "", 1), "ok")
			count++
		}
	}
	if count != 2 {
		t.Fatalf("got %d functions", count)
	}
	check(`help.search("example.op").matches[0].name`, "op")
	check(`help.search("op ").matches[0].name`, "op ")
	check(`help.search(".help").matches[0].name`, ".help")
	check(`help("custom:example:op ").includes("second")`, true)
	check(`help("custom:example:op").includes("example")`, true)
	check(`help.search("").partial`, true)
	check(`let invoked=false; try{Object.defineProperty(help.search, "name", {get(){invoked=true}})}catch{};try{help.search(null)}catch{};invoked`, false)
}
