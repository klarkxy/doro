package modules

import (
	"errors"
	"reflect"
	"testing"
)

func TestResolveVirtualPath(t *testing.T) {
	cases := []struct {
		base   string
		target string
		want   string
	}{
		{"", "mod-a/index.js", "/mod-a/index.js"},
		{".", "./helper.js", "/helper.js"},
		{"/node_modules/mod-a", "./sub/util.js", "/node_modules/mod-a/sub/util.js"},
		{"/node_modules/mod-a", "../mod-b/index.js", "/node_modules/mod-b/index.js"},
		{"/node_modules/mod-a", "../../../../etc/passwd", "/etc/passwd"},
		{"/app", `\sub\file.js`, "/sub/file.js"},
		{"/app", "/abs/path/../file.js", "/abs/file.js"},
	}
	for _, tc := range cases {
		if got := ResolveVirtualPath(tc.base, tc.target); got != tc.want {
			t.Errorf("ResolveVirtualPath(%q, %q) = %q, want %q", tc.base, tc.target, got, tc.want)
		}
	}
}

func TestStaticRegistry(t *testing.T) {
	loader := SourceLoaderFunc(func(p string) ([]byte, error) {
		if p == "/node_modules/demo/index.js" {
			return []byte("exports.ok = true;"), nil
		}
		return nil, ErrModuleNotFound
	})

	reg := NewStaticRegistry(loader)
	if err := reg.RegisterNative("beta", map[string]any{"v": 2}); err != nil {
		t.Fatalf("RegisterNative(beta): %v", err)
	}
	if err := reg.RegisterNative("alpha", map[string]any{"v": 1}); err != nil {
		t.Fatalf("RegisterNative(alpha): %v", err)
	}
	for _, bad := range []string{"", "   ", "./rel", "/abs", `win\path`} {
		if err := reg.RegisterNative(bad, nil); !errors.Is(err, ErrInvalidModuleName) {
			t.Errorf("RegisterNative(%q) err = %v, want ErrInvalidModuleName", bad, err)
		}
	}

	if got, want := reg.ListNative(), []string{"alpha", "beta"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("ListNative() = %v, want %v", got, want)
	}

	mod, ok := reg.LookupNative("alpha")
	if !ok || mod.Name != "alpha" || mod.Exports["v"] != 1 {
		t.Fatalf("LookupNative(alpha) = (%+v, %v)", mod, ok)
	}
	// Mutating returned map must not mutate registry state.
	mod.Exports["v"] = 999
	mod2, _ := reg.LookupNative("alpha")
	if mod2.Exports["v"] != 1 {
		t.Fatalf("LookupNative did not isolate exports map: got %v", mod2.Exports["v"])
	}

	src, err := reg.LoadSource("/node_modules/demo/index.js")
	if err != nil || string(src) != "exports.ok = true;" {
		t.Fatalf("LoadSource demo = (%q, %v)", string(src), err)
	}
	if _, err := reg.LoadSource("/missing.js"); !errors.Is(err, ErrModuleNotFound) {
		t.Fatalf("LoadSource missing err = %v, want ErrModuleNotFound", err)
	}

	empty := NewStaticRegistry(nil)
	if _, err := empty.LoadSource("/node_modules/demo/index.js"); !errors.Is(err, ErrModuleNotFound) {
		t.Fatalf("empty registry LoadSource err = %v, want ErrModuleNotFound", err)
	}
}
