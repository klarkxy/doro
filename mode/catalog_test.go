package mode_test

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestCapabilitiesAreScopedAndDoNotExecute(t *testing.T) {
	r := mode.NewStaticRegistry(nil)
	if err := r.RegisterPackage("broken", map[string]string{"index.js": "throw new Error('never run')"}); err != nil {
		t.Fatal(err)
	}
	keys := []string{"chapters"}
	handler := mode.NewFunc("read", func(context.Context, []any) (any, error) {
		t.Fatal("business handler ran during discovery")
		return nil, nil
	})
	visible := true
	for _, name := range []string{"mcp/second", "mcp/first"} {
		m := mode.NativeModule{Name: name, Exports: map[string]any{"read": handler}, Discover: func() []mode.Operation {
			if !visible {
				return nil
			}
			return []mode.Operation{{Source: "mcp", Name: "read:book", Keywords: keys, Status: "available"}}
		}}
		if err := r.RegisterModule(m); err != nil {
			t.Fatal(err)
		}
		delete(m.Exports, "read")
	}
	got := mode.Capabilities(r)
	var ids []string
	for _, item := range got {
		if item.Source == "builtin" {
			continue
		}
		ids = append(ids, item.ID)
		if item.Source == "mcp" {
			if item.Status != "available" {
				t.Fatal(item)
			}
			item.Keywords[0] = "edited"
		}
	}
	want := []string{"function:mcp/first:read", "function:mcp/second:read", "mcp:mcp/first:read:book", "mcp:mcp/second:read:book", "module:mcp/first:mcp/first", "module:mcp/second:mcp/second", "package:broken:broken"}
	if !slices.Equal(ids, want) || keys[0] != "chapters" {
		t.Fatalf("ids %v keywords %v", ids, keys)
	}
	if !reflect.DeepEqual(mode.Capabilities(nil), mode.Capabilities(mode.NewStaticRegistry(nil))) {
		t.Fatal("unexpected information in empty registry")
	}
	visible = false
	for _, item := range mode.Capabilities(r) {
		if item.Source == "mcp" {
			t.Fatal("stale metadata", item)
		}
	}
	visible = true
	if err := r.RegisterNative("mcp/first", nil); err != nil {
		t.Fatal(err)
	}
	for _, item := range mode.Capabilities(r) {
		if item.Module == "mcp/first" && item.Source != "module" {
			t.Fatal("old operation survived module replacement", item)
		}
	}
}

func TestCapabilitiesRespectPublicList(t *testing.T) {
	r := mode.NewStaticRegistry(nil)
	if err := r.RegisterNative("private", nil); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(mode.Capabilities(hiddenModule{r}), mode.Capabilities(nil)) {
		t.Fatal("unlisted module leaked")
	}
}

type hiddenModule struct{ *mode.StaticRegistry }

func (hiddenModule) ListAvailable() []mode.ModuleInfo { return nil }
