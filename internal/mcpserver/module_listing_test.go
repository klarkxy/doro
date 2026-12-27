package mcpserver

import (
	"slices"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestListingKeepsResolvableCompoundFileNames(t *testing.T) {
	for _, source := range []string{"disk", "memory"} {
		t.Run(source, func(t *testing.T) {
			root := t.TempDir()
			reg := mode.NewStaticRegistry(discoveryLoader(t, root))
			want := []string{"@scope/data.mjs.json", "entry.node.cjs", "other.MJS.js"}
			for _, name := range want {
				const body = "{}"
				if source == "disk" {
					writeLocalModule(t, root, "node_modules/"+name, body)
				} else if err := reg.RegisterSource("/node_modules/"+name, []byte(body)); err != nil {
					t.Fatal(err)
				}
				if !reg.CanResolvePackage(name) {
					t.Fatalf("explicit require must resolve %q", name)
				}
			}
			var names []string
			for _, info := range reg.ListAvailable() {
				names = append(names, info.Name)
			}
			if !slices.Equal(names, want) {
				t.Fatalf("available = %q, want %q", names, want)
			}
		})
	}
}

// Close the mount after resolving the in-memory candidates but before
// publishing the directory listing. No scheduling or filesystem races.
type closingScan struct{ *dirSourceLoader }

func (l closingScan) ListPackagesWithProbe(prepare func(mode.SourceLoader) func(string) bool) []string {
	return l.dirSourceLoader.ListPackagesWithProbe(func(probe mode.SourceLoader) func(string) bool {
		accept := prepare(probe)
		_ = l.Close()
		return accept
	})
}

func TestListingRechecksMixedSourcesWhenMountCloses(t *testing.T) {
	root := t.TempDir()
	writeLocalModule(t, root, "mixed/entry.cjs", "module.exports = 1")
	reg := mode.NewStaticRegistry(closingScan{discoveryLoader(t, root)})
	for _, name := range []string{"mixed", "memory"} {
		files := map[string]string{"package.json": `{"main":"./entry.cjs"}`}
		if name == "memory" {
			files["entry.cjs"] = "module.exports = 2"
		}
		if err := reg.RegisterPackage(name, files); err != nil {
			t.Fatal(err)
		}
	}
	if !reg.CanResolvePackage("mixed") || !reg.CanResolvePackage("memory") {
		t.Fatal("both packages must initially resolve")
	}
	got := reg.ListAvailable()
	if reg.CanResolvePackage("mixed") || !reg.CanResolvePackage("memory") {
		t.Fatal("only the fully in-memory package should still resolve")
	}
	if len(got) != 1 || got[0].Name != "memory" {
		t.Fatalf("listing retained a stale disk resolution: %+v", got)
	}
}
