package mcpserver

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/pathguard"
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

func TestListingFollowsGuardedScopedDirectoryLinks(t *testing.T) {
	root := t.TempDir()
	scope := filepath.Join(root, "@scope")
	if err := os.Mkdir(scope, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"allowed", "blocked"} {
		writeLocalModule(t, root, ".private/"+name+"/index.js", "module.exports = 1")
		if err := os.Symlink(filepath.Join("..", ".private", name), filepath.Join(scope, name)); err != nil {
			t.Skipf("cannot create directory symlinks: %v", err)
		}
	}
	loader, err := NewGuardedDirSourceLoader(root, pathguard.PathGuardConfig{
		ProtectedPaths: []string{".private"},
		AllowedPaths:   []string{".private/allowed/index.js"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	reg := mode.NewStaticRegistry(loader)
	if !reg.CanResolvePackage("@scope/allowed") || reg.CanResolvePackage("@scope/blocked") {
		t.Fatal("only the explicitly allowed index should resolve")
	}
	if got := reg.ListSourcePackages(); !slices.Equal(got, []string{"@scope/allowed"}) {
		t.Fatalf("scoped directory links: %q", got)
	}
}

func TestListingExcludesMemoryAliasesFromLocalDirectories(t *testing.T) {
	root := t.TempDir()
	reg := mode.NewStaticRegistry(discoveryLoader(t, root))
	for _, name := range []string{"single.js", "@scope/file.cjs", "data.json"} {
		if err := reg.RegisterSource("/node_modules/"+name, []byte("{}")); err != nil {
			t.Fatal(err)
		}
		writeLocalModule(t, root, name+"/notes.txt", "")
		if !reg.CanResolvePackage(name) {
			t.Fatalf("%q must resolve to its in-memory file", name)
		}
	}
	// A directory with a suffix can still have its own loadable entry.
	writeLocalModule(t, root, "local.js/index.js", "")
	if got := reg.ListSourcePackages(); !slices.Equal(got, []string{"local.js"}) {
		t.Fatalf("local packages include memory aliases: %q", got)
	}
	var names []string
	for _, info := range reg.ListAvailable() {
		names = append(names, info.Name)
	}
	if want := []string{"@scope/file", "data", "local.js", "single"}; !slices.Equal(names, want) {
		t.Fatalf("available = %q, want %q", names, want)
	}
}

func TestListingSharesAndReusesMemoryManifestBudget(t *testing.T) {
	root := t.TempDir()
	reg := mode.NewStaticRegistry(discoveryLoader(t, root))
	for _, name := range []string{"a.js", "b.js", "z/index.cjs", "zz.cjs"} {
		writeLocalModule(t, root, name, "")
	}
	large := "{}" + strings.Repeat(" ", maxManifestBytes/2)
	writeLocalModule(t, root, "z/package.json", large)
	check := func(parent string, want ...string) {
		t.Helper()
		if err := reg.RegisterSource("/node_modules/package.json", []byte(parent)); err != nil {
			t.Fatal(err)
		}
		if got := reg.ListSourcePackages(); !slices.Equal(got, want) {
			t.Errorf("memory manifest (%d bytes): got %q, want %q", len(parent), got, want)
		}
		if !reg.CanResolvePackage("z") {
			t.Fatal("discovery budget affected explicit resolution")
		}
	}
	// Both .js files can share one parse. The disk manifest no longer fits.
	check(large, "a", "b", "zz")
	// Invalid JSON costs bytes too. Oversized manifests cost nothing to skip.
	check(large+"!", "zz")
	check(large+strings.Repeat(" ", maxManifestBytes/2), "z", "zz")
	// A new scan must see a replacement and have a fresh budget.
	check("{}", "a", "b", "z", "zz")
}

func TestListingChargesMemoryManifestsAcrossMountLoss(t *testing.T) {
	reg := mode.NewStaticRegistry(closingScan{discoveryLoader(t, t.TempDir())})
	for _, name := range []string{"a", "b"} {
		if err := reg.RegisterPackage(name, map[string]string{
			"package.json": `{"exports":"./entry.cjs"}` + strings.Repeat(" ", maxManifestBytes/2),
			"entry.cjs":    "",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if got := reg.ListAvailable(); len(got) != 1 || got[0].Name != "a" {
		t.Fatalf("only the first memory manifest should fit, including recheck: %+v", got)
	}
	if !reg.CanResolvePackage("b") {
		t.Fatal("discovery budget affected explicit memory resolution")
	}
}
