package mcpserver

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/preset"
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
	loader, err := mount.Loader([]string{root}, preset.PathGuardConfig{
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

func TestProbeLocalModulesRejectsArbitrarySourceLoaders(t *testing.T) {
	loader := mode.SourceLoaderFunc(func(string) ([]byte, error) {
		t.Fatal("probe used a loader that could read script bodies")
		return nil, nil
	})
	if got := ProbeLocalModules(loader, []string{"preset"}); len(got) != 0 {
		t.Fatalf("non-directory source returned results: %v", got)
	}
}

func TestProbeLocalModulesSkipsScriptManifest(t *testing.T) {
	root := t.TempDir()
	writeLocalModule(t, root, "alias/index.cjs", "")
	writeLocalModule(t, root, "alias/script.js", "{}")
	if err := os.Symlink("script.js", filepath.Join(root, "alias/package.json")); err != nil {
		t.Skipf("cannot create a manifest symlink: %v", err)
	}
	loader := discoveryLoader(t, root)
	if got := ProbeLocalModules(loader, []string{"alias"}); len(got) != 0 {
		t.Fatalf("script-backed manifest should stay unverified: %v", got)
	}
	if !mode.NewStaticRegistry(loader).CanResolvePackage("alias") {
		t.Fatal("discovery restriction affected explicit resolution")
	}
}
