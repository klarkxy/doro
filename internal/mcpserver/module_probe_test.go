package mcpserver

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/mode"
)

func TestProbeLocalModulesChecksExactNames(t *testing.T) {
	root := t.TempDir()
	writeLocalModule(t, root, "mcp/package.json", `{"exports":{
		"./svc":{"require":"./entry.cjs","default":null},
		"./disabled":null,"./hidden":"./secret.js"
	}}`)
	for _, name := range []string{
		"mcp/index.js", "mcp/entry.cjs", "mcp/disabled.js", "mcp/secret.js", "mcp/other.js",
		"node_modules/@org/custom/feature/index.cjs", "preset.js", "esm/index.js",
		"blocked.js", "node_modules/blocked.js",
	} {
		writeLocalModule(t, root, name, "throw new Error('must not execute')")
	}
	writeLocalModule(t, root, "esm/package.json", `{"type":"module"}`)
	mount, err := NewModuleMount(root)
	if err != nil {
		t.Fatal(err)
	}
	defer mount.Close()
	loader, err := mount.Loader([]string{root}, pathguard.PathGuardConfig{
		ProtectedPaths: []string{"mcp/secret.js", "node_modules/blocked.js"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{
		"mcp": false, "mcp/svc": true, "mcp/disabled": false, "mcp/hidden": false, "mcp/other": false,
		"@org/custom/feature": true, "preset": true, "blocked": false, "esm": false, "missing": false,
		"./preset": false, " preset ": false, "mcp/../preset": false,
	}
	names := []string{"mcp", "mcp/svc"}
	for name := range want {
		names = append(names, name)
	}
	if got := ProbeLocalModules(loader, names); !maps.Equal(got, want) {
		t.Fatalf("exact local entries = %v, want %v", got, want)
	}
	if err := mount.Close(); err != nil {
		t.Fatal(err)
	}
	if got := ProbeLocalModules(loader, names); len(got) != 0 {
		t.Fatalf("closed mount returned verified entries: %v", got)
	}
}

func TestProbeLocalModulesLeavesUnverifiedNamesOut(t *testing.T) {
	root := t.TempDir()
	loader := discoveryLoader(t, root)
	for _, name := range []string{"a", "b"} {
		writeLocalModule(t, root, name+"/package.json", "{}"+strings.Repeat(" ", maxManifestBytes/2))
		writeLocalModule(t, root, name+"/index.js", "")
	}
	writeLocalModule(t, root, "small.cjs", "")
	long := strings.Repeat("x", maxProbeNameBytes+1)
	got := ProbeLocalModules(loader, []string{"a", "a", "b", long, "small", "absent"})
	if !maps.Equal(got, map[string]bool{"a": true, "small": true, "absent": false}) {
		t.Fatalf("manifest budget: %v", got)
	}
	if !ProbeLocalModules(loader, []string{"b"})["b"] {
		t.Fatal("budget leaked across calls")
	}

	names := make([]string, maxModuleCandidates+1)
	for i := range names {
		names[i] = fmt.Sprintf("missing%d", i)
	}
	// Seven probes per absent package. A partial search is not a verified miss.
	if got := ProbeLocalModules(loader, names); len(got) != maxModuleProbes/7 {
		t.Fatalf("verified %d misses before probe exhaustion", len(got))
	}
	for i := range names {
		names[i] = "./" + names[i] // invalid names cost no file probes
	}
	if got := ProbeLocalModules(loader, names); len(got) != maxModuleCandidates {
		t.Fatalf("checked %d names before candidate exhaustion", len(got))
	}
}

func TestCheckBareSpecifierSharesProbeBudgetWithMemory(t *testing.T) {
	root := t.TempDir()
	loader := discoveryLoader(t, root)
	handle, err := loader.openRoot()
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()

	const manifest = `{"exports":"./entry.cjs"}`
	writeLocalModule(t, root, "disk/package.json", manifest)
	writeLocalModule(t, root, "disk/entry.cjs", "")
	budget := newModuleScanBudget()
	const self = `{"exports":"./package.json"}`
	budget.manifestBytes = int64(2*len(manifest) + len(self))
	reg := mode.NewStaticRegistry(loader.probeLoader(handle, budget))
	if err := reg.RegisterPackage("self", map[string]string{"package.json": self}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"first", "last"} {
		if err := reg.RegisterPackage(name, map[string]string{"package.json": manifest, "entry.cjs": ""}); err != nil {
			t.Fatal(err)
		}
	}

	// The manifest for self is also its entry. Checking that the entry
	// exists must not charge a second time for the same metadata.
	for _, name := range []string{"first", "disk", "self"} {
		if err := reg.CheckBareSpecifier(name); err != nil {
			t.Fatalf("CheckBareSpecifier(%q): %v", name, err)
		}
	}
	if budget.manifestBytes != 0 {
		t.Fatalf("remaining manifest bytes = %d, want 0", budget.manifestBytes)
	}
	if err := reg.CheckBareSpecifier("last"); !errors.Is(err, mode.ErrModuleLimitExceeded) {
		t.Fatalf("over-budget memory manifest: %v, want ErrModuleLimitExceeded", err)
	}
	if !reg.CanResolvePackage("last") {
		t.Fatal("probe budget affected explicit memory resolution")
	}
}

func TestProbeLocalModulesRejectsArbitrarySourceLoaders(t *testing.T) {
	loader := mode.SourceLoaderFunc(func(string) ([]byte, error) {
		t.Fatal("probe used a loader that could read script bodies")
		return nil, nil
	})
	if got := ProbeLocalModules(loader, []string{"preset"}); len(got) != 0 {
		t.Fatalf("non-directory source returned results: %v", got)
	}
}

func TestProbeLocalModulesManifestAsEntry(t *testing.T) {
	root := t.TempDir()
	manifest := `{"exports":"./package.json"}` + strings.Repeat(" ", maxManifestBytes/2)
	writeLocalModule(t, root, "self/package.json", manifest)
	writeLocalModule(t, root, "missing/package.json", `{"exports":"./absent/package.json"}`)
	loader := discoveryLoader(t, root)
	got := ProbeLocalModules(loader, []string{"self", "missing"})
	if !maps.Equal(got, map[string]bool{"self": true, "missing": false}) {
		t.Fatalf("expected a single manifest read and a checked entry: %v", got)
	}
}

func TestProbeLocalModulesSkipsScriptManifest(t *testing.T) {
	for _, chain := range [][]string{
		{"script.js"},
		{"entry"},
		{"entry.js", "payload.txt"},
		{"entry.cjs", "payload.json"},
	} {
		t.Run(strings.Join(chain, "-"), func(t *testing.T) {
			root := t.TempDir()
			writeLocalModule(t, root, "alias/index.cjs", "")
			// A valid JS block can also parse as an empty manifest.
			writeLocalModule(t, root, "alias/"+chain[len(chain)-1], "{}")
			link := "package.json"
			for _, target := range chain {
				if err := os.Symlink(target, filepath.Join(root, "alias", link)); err != nil {
					t.Skipf("cannot create a manifest symlink: %v", err)
				}
				link = target
			}
			loader := discoveryLoader(t, root)
			if got := ProbeLocalModules(loader, []string{"alias"}); len(got) != 0 {
				t.Errorf("script-backed manifest should stay unverified: %v", got)
			}
			handle, err := loader.openRoot()
			if err != nil {
				t.Fatal(err)
			}
			defer handle.Close()
			budget := newModuleScanBudget()
			_, err = loader.probeLoader(handle, budget).Load("/node_modules/alias/package.json")
			if !errors.Is(err, errScriptManifest) || budget.manifestBytes != maxManifestBytes {
				t.Errorf("manifest probe returned %v and read %d bytes", err, maxManifestBytes-budget.manifestBytes)
			}
			if !mode.NewStaticRegistry(loader).CanResolvePackage("alias") {
				t.Fatal("discovery restriction affected explicit resolution")
			}
		})
	}
}

func TestProbeLocalModulesFollowsJSONManifestLink(t *testing.T) {
	root := t.TempDir()
	writeLocalModule(t, root, "pkg/metadata.json", `{"exports":"./entry"}`)
	writeLocalModule(t, root, "pkg/entry", "throw new Error('never run')")
	if err := os.Symlink("metadata.json", filepath.Join(root, "pkg/package.json")); err != nil {
		t.Skipf("cannot create a manifest symlink: %v", err)
	}
	if got := ProbeLocalModules(discoveryLoader(t, root), []string{"pkg"}); !got["pkg"] {
		t.Fatalf("JSON manifest with extensionless entry should resolve: %v", got)
	}
}

func TestProbeDoesNotReportReplacementAsMissing(t *testing.T) {
	dir := t.TempDir()
	writeLocalModule(t, dir, "entry.js", "old")
	writeLocalModule(t, dir, "replacement.js", "new")
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	f, err := root.Open("entry.js")
	if err != nil {
		t.Fatal(err)
	}
	info, err := f.Stat()
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "entry.js"), filepath.Join(dir, "old.js")); err != nil {
		t.Fatal(err)
	}
	verify := func() {
		t.Helper()
		for _, probe := range []moduleRead{{entryOnly: true}, {manifest: newModuleScanBudget()}} {
			if data, err := readModuleFile(root, "entry.js", info, "/entry.js", probe); data != nil || !errors.Is(err, errProbeChanged) {
				t.Fatalf("probe did not preserve unverified identity: %v, %v", data, err)
			}
		}
		if data, err := readModuleFile(root, "entry.js", info, "/entry.js", moduleRead{}); data != nil || !errors.Is(err, mode.ErrInvalidSpecifier) {
			t.Fatalf("runtime must continue to reject a changed file: %v, %v", data, err)
		}
	}
	verify()
	if err := os.Rename(filepath.Join(dir, "replacement.js"), filepath.Join(dir, "entry.js")); err != nil {
		t.Fatal(err)
	}
	verify()
}
