package mcpserver

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/mode"
)

func writeLocalModule(t *testing.T, root, name, source string) string {
	t.Helper()
	file := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestDirPackagesFollowCommonJSBeforeLimit(t *testing.T) {
	root := t.TempDir()
	for i := range maxScannedModuleNames {
		name := fmt.Sprintf("a%02d", i)
		writeLocalModule(t, root, name+".js", "protected")
		writeLocalModule(t, root, name+".cjs", "shadowed")
	}
	writeLocalModule(t, root, "broken/package.json", "{")
	writeLocalModule(t, root, "broken/index.js", "shadowed")
	writeLocalModule(t, root, "@scope/pkg/package.json", `{"exports":"./private.js"}`)
	writeLocalModule(t, root, "@scope/pkg/private.js", "protected")
	writeLocalModule(t, root, "@scope/pkg/index.js", "shadowed")
	writeLocalModule(t, root, "node_modules/main/package.json", `{"main":"./entry.cjs"}`)
	writeLocalModule(t, root, "node_modules/main/entry.cjs", "throw new Error()")
	writeLocalModule(t, root, "z.json", "{}")
	loader, err := NewGuardedDirSourceLoader(root, pathguard.PathGuardConfig{
		ProtectedPaths: []string{"a*.js", "private.js"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	if names := loader.(mode.PackageLister).ListPackages(); !slices.Equal(names, []string{"main", "z"}) {
		t.Fatalf("unexpected package list: %v", names)
	}
}

func TestDirPackagesSingleFilesInBothLayouts(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{
		"package.json", "@root/package.json", "@root/file.cjs", "@root/data.json",
		"node_modules/package.json", "node_modules/nested.js", "node_modules/data.json",
		"node_modules/@nested/package.json", "node_modules/@nested/file.js", "node_modules/@nested/data.cjs",
		"node_modules/.hidden.cjs", "node_modules/@nested/.hidden.js", "node_modules/ignored.mjs",
		"shadow.js", "blocked.js", "node_modules/blocked.js",
	} {
		writeLocalModule(t, root, name, "{}")
	}
	writeLocalModule(t, root, "node_modules/shadow.js", "visible")
	loader, err := NewGuardedDirSourceLoader(root, pathguard.PathGuardConfig{ProtectedPaths: []string{
		filepath.Join(root, "shadow.js"), filepath.Join(root, "node_modules", "blocked.js"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	reg := mode.NewStaticRegistry(loader)
	want := []string{"@nested/data", "@nested/file", "@root/data", "@root/file", "data", "nested", "shadow"}
	if names := reg.ListSourcePackages(); !slices.Equal(names, want) {
		t.Errorf("listed %v, want %v", names, want)
	}
	for _, name := range want {
		if !reg.CanResolvePackage(name) {
			t.Errorf("cannot resolve %q", name)
		}
	}
	if data, err := loader.Load("/node_modules/shadow.js"); err != nil || string(data) != "visible" {
		t.Errorf("wrong shadow: %q, %v", data, err)
	}
	if reg.CanResolvePackage("blocked") {
		t.Error("fell back to a root file after a denied node_modules read")
	}
}

func TestLocalListingCountsVisiblePackagesBeforeCapping(t *testing.T) {
	dir := t.TempDir()
	loader, err := NewDirSourceLoader(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	reg := mode.NewStaticRegistry(loader)
	for i := range maxScannedModuleNames {
		name := fmt.Sprintf("a%03d", i)
		writeLocalModule(t, dir, name+".js", "local")
		if err := reg.RegisterNative(name, nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"common", "@scope/common"} {
		writeLocalModule(t, dir, name+".cjs", "local")
		if err := reg.RegisterSource("/node_modules/"+name+".cjs", []byte("module.exports = 42")); err != nil {
			t.Fatal(err)
		}
	}
	writeLocalModule(t, dir, "z.js", "local")
	if got := reg.ListSourcePackages(); !slices.Equal(got, []string{"z"}) {
		t.Fatalf("hidden names consumed listing slots: %v", got)
	}
}

func TestLocalPackageListingHonorsRegistryPrecedence(t *testing.T) {
	root := t.TempDir()
	for _, path := range []string{"keep.js", "native.js", "node_modules/@scope/blocked.js", "extra.js"} {
		writeLocalModule(t, root, path, "module.exports = 1")
	}
	loader, err := NewDirSourceLoader(root)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	reg := mode.NewStaticRegistry(loader)
	if err := reg.RegisterNative("native", map[string]any{"value": 42}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("@scope/blocked", map[string]string{
		"package.json": `{"exports":{"./other":"./other.js"}}`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterPackage("extra", map[string]string{"notes.txt": "notes"}); err != nil {
		t.Fatal(err)
	}
	if names := reg.ListSourcePackages(); !slices.Equal(names, []string{"keep"}) {
		t.Fatalf("loader-only summary includes a shadowed name: %v", names)
	}
	if reg.CanResolvePackage("@scope/blocked") {
		t.Fatal("fixture must reject the unexported package root")
	}
	var visible []string
	for _, m := range reg.ListAvailable() {
		visible = append(visible, m.Kind+":"+m.Name)
	}
	if !slices.Equal(visible, []string{"package:extra", "package:keep", "native:native"}) {
		t.Fatalf("available names disagree with resolution: %v", visible)
	}
}

func discoveryLoader(t *testing.T, dir string) *dirSourceLoader {
	t.Helper()
	loader, err := NewDirSourceLoader(dir)
	if err != nil {
		t.Fatal(err)
	}
	l := loader.(*dirSourceLoader)
	t.Cleanup(func() { l.Close() })
	return l
}

func TestDirDiscoveryUsesMemoryParentBeforeNameLimit(t *testing.T) {
	dir := t.TempDir()
	reg := mode.NewStaticRegistry(discoveryLoader(t, dir))
	for _, scope := range []string{"", "@scope/"} {
		if err := reg.RegisterSource("/node_modules/"+scope+"package.json", []byte(`{"type":"module"}`)); err != nil {
			t.Fatal(err)
		}
		writeLocalModule(t, dir, scope+"package.json", `{"type":"commonjs"}`)
		writeLocalModule(t, dir, scope+"blocked.js", "module.exports = 1")
		if reg.CanResolvePackage(scope + "blocked") {
			t.Fatalf("expected %sblocked.js to be rejected as ESM", scope)
		}
	}
	// A higher-priority disk .js rejected as ESM also blocks a memory .cjs.
	writeLocalModule(t, dir, "@scope/mixed.js", "")
	if err := reg.RegisterSource("/node_modules/@scope/mixed.cjs", nil); err != nil {
		t.Fatal(err)
	}
	for i := range maxScannedModuleNames {
		writeLocalModule(t, dir, fmt.Sprintf("a%03d.js", i), "")
	}
	writeLocalModule(t, dir, "node_modules/@scope/ok.cjs", "")
	writeLocalModule(t, dir, "z.cjs", "")
	if got := reg.ListSourcePackages(); !slices.Equal(got, []string{"@scope/ok", "z"}) {
		t.Errorf("loader names after ESM filtering: %v", got)
	}
	for _, m := range reg.ListAvailable() {
		if !reg.CanResolvePackage(m.Name) {
			t.Fatalf("advertised unresolvable package %q", m.Name)
		}
	}
}

type recordingDirLoader struct {
	*dirSourceLoader
	reads []string
}

func (l *recordingDirLoader) LoadSourceWithOrigin(p string) ([]byte, string, error) {
	l.reads = append(l.reads, p)
	return l.dirSourceLoader.LoadSourceWithOrigin(p)
}

func TestDirDiscoveryBindsHelpToResolvedRegistration(t *testing.T) {
	dir := t.TempDir()
	writeLocalModule(t, dir, "shadow.js", "module.exports = () => 'disk'")
	l := &recordingDirLoader{dirSourceLoader: discoveryLoader(t, dir)}
	reg := mode.NewStaticRegistry(l)
	for _, name := range []string{"memory", "shadow"} {
		err := reg.RegisterSourceWithHelp("/node_modules/"+name+".cjs", []byte("module.exports = () => 'memory'"),
			&mode.PackageHelp{Summary: "memory manual", Detail: "memory details"})
		if err != nil {
			t.Fatal(err)
		}
	}
	sess, err := mode.New(mode.Options{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	got, err := sess.Submit(t.Context(), mode.Request{Code: `
		help.search("memory manual").matches.map(m => m.module).join(",") === "memory" &&
		help("memory").includes("memory details") && !help("shadow").includes("memory details") &&
		require.list().length === 0
	`})
	if err != nil || got.Value != true || len(l.reads) != 0 {
		t.Fatalf("startup help: %+v, %v, explicit reads: %v", got, err, l.reads)
	}
	got, err = sess.Submit(t.Context(), mode.Request{Code: `
		const mem = require("memory"), disk = require("shadow");
		mem() === "memory" && disk() === "disk" &&
		help(mem).includes("memory details") && !help(disk).includes("memory details")
	`})
	if err != nil || got.Value != true {
		t.Fatalf("loaded help: %+v, %v", got, err)
	}
}

func TestDirDiscoverySharesManifestBudgetWithMemory(t *testing.T) {
	dir := t.TempDir()
	l := &recordingDirLoader{dirSourceLoader: discoveryLoader(t, dir)}
	reg := mode.NewStaticRegistry(l)
	for _, name := range []string{"large", "mixed", "shadow"} {
		if err := reg.RegisterSource("/node_modules/"+name+".cjs", []byte("module.exports = 'memory'")); err != nil {
			t.Fatal(err)
		}
	}
	// The oversized manifest must be skipped. The other two cannot both fit.
	manifest := "{}" + strings.Repeat(" ", maxManifestBytes/2)
	writeLocalModule(t, dir, "large/package.json", manifest+strings.Repeat(" ", maxManifestBytes/2))
	writeLocalModule(t, dir, "mixed/package.json", manifest)
	writeLocalModule(t, dir, "shadow.js", "module.exports = 'disk'")
	writeLocalModule(t, dir, "z/package.json", manifest)
	writeLocalModule(t, dir, "z/index.js", "module.exports = 'z'")
	sess, err := mode.New(mode.Options{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	result, err := sess.Submit(t.Context(), mode.Request{Code: `require.available().join(",")`})
	if len(l.reads) != 0 {
		t.Errorf("discovery used explicit reads: %v", l.reads)
	}
	if err != nil || result.Value != "mixed,shadow" {
		t.Errorf("shared manifest budget: %+v, %v", result, err)
	}
	result, err = sess.Submit(t.Context(), mode.Request{
		Code: `[require("large"), require("shadow"), require("z")].join(",")`,
	})
	if err != nil || result.Value != "memory,disk,z" {
		t.Fatalf("explicit require: %+v, %v", result, err)
	}
}

func TestDirDiscoverySharesProbesWithMemory(t *testing.T) {
	dir := t.TempDir()
	reg := mode.NewStaticRegistry(discoveryLoader(t, dir))
	// Each memory .cjs needs two disk misses, package.json and .js.
	const limit = maxModuleProbes / 2
	for i := range limit + 1 {
		if err := reg.RegisterSource(fmt.Sprintf("/node_modules/m%04d.cjs", i), nil); err != nil {
			t.Fatal(err)
		}
	}
	writeLocalModule(t, dir, "z.cjs", "")
	if got := reg.ListAvailable(); len(got) != limit || got[limit-1].Name != fmt.Sprintf("m%04d", limit-1) {
		t.Fatalf("expected first %d memory candidates, got %d names", limit, len(got))
	}
	if !reg.CanResolvePackage("z") {
		t.Fatal("exhausted discovery probes affected explicit resolution")
	}
}

func TestDirDiscoveryWithClosedMount(t *testing.T) {
	l := discoveryLoader(t, t.TempDir())
	reg := mode.NewStaticRegistry(l)
	if err := reg.RegisterPackage("standalone", map[string]string{
		"package.json": `{"exports":"./entry.cjs"}`, "entry.cjs": "",
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterSource("/node_modules/mixed.cjs", nil); err != nil {
		t.Fatal(err)
	}
	l.Close()
	if got := reg.ListAvailable(); len(got) != 1 || got[0].Name != "standalone" || reg.CanResolvePackage("mixed") {
		t.Fatalf("closed mount must deny disk probes and preserve memory-only resolution: %v", got)
	}
}

func TestDirPackagesLimitInvalidCandidates(t *testing.T) {
	root := t.TempDir()
	writeLocalModule(t, root, "a.cjs", "visible")
	for i := range maxModuleCandidates - 1 {
		writeLocalModule(t, root, fmt.Sprintf("bad%03d/package.json", i), "{")
	}
	writeLocalModule(t, root, "z.cjs", "available on demand")
	reg, cleanup, err := NewDirModuleRegistry(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cleanup() }()
	if names := reg.ListSourcePackages(); !slices.Equal(names, []string{"a"}) {
		t.Errorf("candidate budget: %v", names)
	}
	if !reg.CanResolvePackage("z") {
		t.Fatal("discovery limit affected explicit resolution")
	}
}

func TestDirPackageEntryBudgetSharedAcrossDirectories(t *testing.T) {
	dir := t.TempDir()
	writeLocalModule(t, dir, "node_modules/a.js", "a")
	writeLocalModule(t, dir, "node_modules/b.js", "b")
	loader, err := NewDirSourceLoader(dir)
	if err != nil {
		t.Fatal(err)
	}
	l := loader.(*dirSourceLoader)
	defer l.Close()
	root, err := l.openRoot()
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	budget := &moduleScanBudget{entries: 2}
	for _, name := range []string{".", "node_modules"} {
		if got := l.readModuleDir(root, name, budget); len(got) != 1 {
			t.Fatalf("expected one entry from %q, got %v", name, got)
		}
	}
	// File.ReadDir(0) would read the entire directory again.
	if got := l.readModuleDir(root, "node_modules", budget); len(got) != 0 {
		t.Fatalf("read past directory budget: %v", got)
	}
}

func TestDirPackageProbeBudgetSpansNestedMain(t *testing.T) {
	dir := t.TempDir()
	writeLocalModule(t, dir, "pkg/package.json", `{"main":"./sub"}`)
	writeLocalModule(t, dir, "pkg/sub/package.json", `{"main":"./entry.cjs"}`)
	writeLocalModule(t, dir, "pkg/sub/entry.cjs", "ok")
	loader, err := NewDirSourceLoader(dir)
	if err != nil {
		t.Fatal(err)
	}
	l := loader.(*dirSourceLoader)
	defer l.Close()
	root, err := l.openRoot()
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	// Both manifests and the three extension misses fit, but the entry does not.
	budget := &moduleScanBudget{probes: 5, manifestBytes: maxManifestBytes}
	if mode.NewStaticRegistry(l.probeLoader(root, budget)).CanResolvePackage("pkg") || budget.probes != 0 {
		t.Fatalf("nested main exceeded probe budget: %+v", budget)
	}
	if !mode.NewStaticRegistry(l).CanResolvePackage("pkg") {
		t.Fatal("discovery probes affected explicit nested resolution")
	}
}

func TestDirPackagesLimitManifestReads(t *testing.T) {
	root := t.TempDir()
	// A manifest that cannot fit should be skipped without reading a prefix.
	writeLocalModule(t, root, "a/package.json", "{}"+strings.Repeat(" ", maxManifestBytes))
	writeLocalModule(t, root, "a/index.js", "oversized manifest")
	writeLocalModule(t, root, "b.cjs", "visible")
	// Invalid JSON still costs bytes. The next valid manifest fits exactly.
	writeLocalModule(t, root, "c/package.json", strings.Repeat(" ", maxManifestBytes/2-1)+"{")
	const manifest = `{"main":"./entry.cjs"}`
	writeLocalModule(t, root, "d/package.json", manifest+strings.Repeat(" ", maxManifestBytes/2-len(manifest)))
	writeLocalModule(t, root, "d/entry.cjs", "last verified")
	writeLocalModule(t, root, "z.cjs", "after budget")
	reg, cleanup, err := NewDirModuleRegistry(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cleanup() }()
	if names := reg.ListSourcePackages(); !slices.Equal(names, []string{"b", "d"}) {
		t.Errorf("manifest budget: %v", names)
	}
	if !reg.CanResolvePackage("a") || !reg.CanResolvePackage("z") {
		t.Fatal("manifest budget affected explicit resolution")
	}
}

func TestDirPackageSnapshotIsolatedByGuardAndMount(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "mount")
	writeLocalModule(t, dir, "pkg/index.js", "ok")
	writeLocalModule(t, dir, "pkg/package.json", "{}")
	mount, err := NewModuleMount(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer mount.Close()
	loader, err := mount.Loader(nil, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	l := loader.(*dirSourceLoader)
	var clients sync.WaitGroup
	for range 8 {
		clients.Go(func() {
			names := l.ListPackages()
			if !slices.Equal(names, []string{"pkg"}) {
				t.Errorf("shared scan: %v", names)
				return
			}
			names[0] = "changed"
		})
	}
	clients.Wait()
	guarded, err := mount.Loader(nil, pathguard.PathGuardConfig{ProtectedPaths: []string{"index.js"}})
	if err != nil {
		t.Fatal(err)
	}
	if names := guarded.(mode.PackageLister).ListPackages(); len(names) != 0 {
		t.Errorf("reused snapshot from another guard: %v", names)
	}
	// Each long-lived window must see nested manifest changes immediately.
	writeLocalModule(t, dir, "pkg/package.json", "{")
	if names := l.ListPackages(); len(names) != 0 {
		t.Errorf("stale names after nested edit: %v", names)
	}
	writeLocalModule(t, dir, "pkg/package.json", "{}")
	if names := l.ListPackages(); !slices.Equal(names, []string{"pkg"}) {
		t.Fatalf("refreshed scan: %v", names)
	}
	if err := os.Rename(dir, filepath.Join(parent, "old")); err != nil {
		t.Fatal(err)
	}
	writeLocalModule(t, dir, "new.js", "replacement")
	if names := l.ListPackages(); len(names) != 0 {
		t.Errorf("returned snapshot or rescanned replaced mount: %v", names)
	}
}

func TestDirPackageLongNameFallsBackToIndex(t *testing.T) {
	root := t.TempDir()
	name := strings.Repeat("x", 255)
	if err := os.Mkdir(filepath.Join(root, name), 0o700); err != nil {
		t.Skipf("filesystem does not support 255-character names: %v", err)
	}
	writeLocalModule(t, root, name+"/index.js", "module.exports = 42")
	reg, cleanup, err := NewDirModuleRegistry(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cleanup() }()
	if _, err := reg.LoadSource("/node_modules/" + name + ".js"); !errors.Is(err, mode.ErrModuleNotFound) {
		t.Fatalf("overlong extension probe: %v", err)
	}
	if names := reg.ListSourcePackages(); !slices.Equal(names, []string{name}) || !reg.CanResolvePackage(name) {
		t.Fatalf("index not discovered: %v", names)
	}
}

func TestDirSourceFollowsLinkComponentsInOrder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlink target semantics")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "real/child"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeLocalModule(t, root, "real/value.js", "correct")
	writeLocalModule(t, root, "value.js", "wrong")
	for name, target := range map[string]string{
		"jump":        "real/child",
		"entry.js":    "jump/../value.js",
		"absolute.js": root + "/jump/../value.js",
	} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	reg, cleanup, err := NewDirModuleRegistry(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cleanup() }()
	for _, name := range []string{"entry.js", "absolute.js"} {
		src, origin, err := mode.LoadSourceWithOrigin(reg, "/node_modules/"+name)
		if err != nil || string(src) != "correct" || origin != name+"\x00real/value.js" {
			t.Errorf("%s: source=%q origin=%q err=%v", name, src, origin, err)
		}
	}
	if err := os.Symlink("real", filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("alias/value.js", filepath.Join(root, "via.js")); err != nil {
		t.Fatal(err)
	}
	for rule, entry := range map[string]string{
		"jump": "entry.js", "real/child": "entry.js", "real/value.js": "entry.js", "alias/value.js": "via.js",
	} {
		loader, err := NewGuardedDirSourceLoader(root, pathguard.PathGuardConfig{ProtectedPaths: []string{rule}})
		if err != nil {
			t.Fatal(err)
		}
		defer loader.Close()
		if _, err := loader.Load("/node_modules/" + entry); !errors.Is(err, mode.ErrInvalidSpecifier) {
			t.Errorf("ignored protection on %s: %v", rule, err)
		}
	}
}

func TestDirSourceRejectsLinkLeavingAndReenteringMount(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "mount")
	writeLocalModule(t, root, "ok.js", "ok")
	if err := os.Symlink(root, filepath.Join(parent, "back")); err != nil {
		t.Skipf("cannot create symlinks: %v", err)
	}
	if err := os.Symlink(filepath.Join(parent, "back", "ok.js"), filepath.Join(root, "outside.js")); err != nil {
		t.Fatal(err)
	}
	reg, cleanup, err := NewDirModuleRegistry(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cleanup() }()
	if _, err := reg.LoadSource("/node_modules/outside.js"); !errors.Is(err, mode.ErrInvalidSpecifier) {
		t.Errorf("expected denial at intermediate link: %v", err)
	}
	if names := reg.ListSourcePackages(); !slices.Equal(names, []string{"ok"}) {
		t.Errorf("unexpected packages: %v", names)
	}
}

func TestDirPackageScanRejectsReplacedRoot(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "mount")
	writeLocalModule(t, dir, "old.js", "old")
	loader, err := NewDirSourceLoader(dir)
	if err != nil {
		t.Fatal(err)
	}
	l := loader.(*dirSourceLoader)
	defer l.Close()
	root, err := l.openRoot()
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	// Replace the path deterministically between opening the scan and listing.
	if err := os.Rename(dir, filepath.Join(parent, "moved")); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("open directory cannot be renamed: %v", err)
		}
		t.Fatal(err)
	}
	writeLocalModule(t, dir, "node_modules/@scope/new/index.js", "new")
	if src, _, err := l.load(root, "/node_modules/old.js", moduleRead{}); err != nil || string(src) != "old" {
		t.Fatalf("scan handle lost original source: %q, %v", src, err)
	}
	budget := &moduleScanBudget{entries: maxModuleEntries, probes: maxModuleProbes, manifestBytes: maxManifestBytes}
	reg := mode.NewStaticRegistry(l.probeLoader(root, budget))
	if names, valid := l.listPackages(root, budget, reg.CanResolvePackage); valid || len(names) != 0 {
		t.Fatalf("stale scan returned %v, valid=%v", names, valid)
	}
	if names := l.ListPackages(); len(names) != 0 {
		t.Fatalf("new scan accepted replaced directory: %v", names)
	}
	if _, err := l.Load("/node_modules/@scope/new/index.js"); !errors.Is(err, mode.ErrInvalidSpecifier) {
		t.Fatalf("replaced directory accepted: %v", err)
	}
}

func TestModuleMountRejectsChangedLinkDuringInit(t *testing.T) {
	parent := t.TempDir()
	a, b := filepath.Join(parent, "a"), filepath.Join(parent, "b")
	for _, path := range []string{a, b} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(parent, "mount")
	if err := os.Symlink(a, link); err != nil {
		t.Skipf("cannot create symlinks: %v", err)
	}
	root, err := openModuleRoot(link)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(b, link); err != nil {
		t.Fatal(err)
	}
	if mount, err := pinModuleRoot(link, root); mount != nil || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("accepted inconsistent mount: %v, %v", mount, err)
	}
}

func TestModuleMountLoaderWhileUnavailable(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "modules")
	writeLocalModule(t, dir, "ok.js", "original")
	writeLocalModule(t, dir, "vendor/hidden/index.js", "protected")
	mount, err := NewModuleMount(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer mount.Close()
	moved := dir + "-old"
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	cfg := pathguard.PathGuardConfig{ProtectedPaths: []string{"vendor/hidden"}}
	if _, err := mount.Loader([]string{parent, dir}, cfg); err == nil {
		t.Fatal("missing explicit workspace must still fail validation")
	}
	loader, err := mount.Loader([]string{t.TempDir()}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	list := loader.(mode.PackageLister).ListPackages
	checkUnavailable := func() {
		t.Helper()
		if src, err := loader.Load("/node_modules/ok.js"); !errors.Is(err, mode.ErrInvalidSpecifier) || src != nil {
			t.Fatalf("unexpected module read: %q, %v", src, err)
		}
		if names := list(); len(names) != 0 {
			t.Fatalf("unexpected module names: %v", names)
		}
	}
	checkUnavailable()
	writeLocalModule(t, dir, "ok.js", "replacement")
	checkUnavailable()
	if err := os.Rename(dir, dir+"-replacement"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(moved, dir); err != nil {
		t.Fatal(err)
	}
	if src, err := loader.Load("/node_modules/ok.js"); err != nil || string(src) != "original" {
		t.Fatalf("restored module read: %q, %v", src, err)
	}
	if _, err := loader.Load("/node_modules/vendor/hidden/index.js"); !errors.Is(err, mode.ErrInvalidSpecifier) {
		t.Fatalf("lost mount-relative guard on recovery: %v", err)
	}
	if names := list(); !slices.Equal(names, []string{"ok"}) {
		t.Fatalf("restored module names: %v", names)
	}
}

func TestModuleMountNestedWorkspaceRules(t *testing.T) {
	outer := t.TempDir()
	inner := filepath.Join(outer, "nested")
	dir := filepath.Join(inner, "plugins")
	for _, name := range []string{"public", "inner", "outer", "shared", "conflict", "excepted", "entry"} {
		writeLocalModule(t, dir, name+"/index.js", "module.exports = '"+name+"'")
	}
	writeLocalModule(t, dir, "entry/private.js", "module.exports = 'private'")
	mount, err := NewModuleMount(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer mount.Close()

	cfg := pathguard.PathGuardConfig{
		ProtectedPaths: []string{"plugins/inner", "nested/plugins/outer", "shared", "conflict", "plugins/excepted", "plugins/entry"},
		AllowedPaths: []string{
			"plugins/shared", "nested/plugins/shared", // both workspaces allow the package
			"plugins/conflict",       // outer workspace still denies descendants
			"plugins/excepted",       // same workspace exception to its own protection
			"plugins/entry/index.js", // allow only the entry inside a protected directory
		},
	}
	for _, tc := range []struct {
		name  string
		roots []string
	}{
		{"outer first", []string{outer, inner}},
		{"inner first", []string{inner, outer}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loader, err := mount.Loader(tc.roots, cfg)
			if err != nil {
				t.Fatal(err)
			}
			reg := mode.NewStaticRegistry(loader)
			result, err := mode.Run(t.Context(), mode.Options{Modules: reg}, mode.Request{Code: `
				const listed = require.available();
				for (const name of ["public", "shared", "excepted", "entry"]) {
					if (!listed.includes(name) || require(name) !== name) throw new Error("missing " + name);
				}
				for (const name of ["inner", "outer", "conflict", "entry/private"]) {
					if (listed.includes(name)) throw new Error("listed " + name);
					let denied = false;
					try { require(name); } catch (e) { denied = e.message.includes("invalid module specifier"); }
					if (!denied) throw new Error("expected read denial for " + name);
				}
				true
			`})
			if err != nil || result.Value != true {
				t.Fatalf("nested module policy: %+v, %v", result, err)
			}
		})
	}
}

type callerOwnedRegistry struct {
	*mode.StaticRegistry
	close func() error
}

func (r callerOwnedRegistry) Close() error { return r.close() }

func TestServerModuleMountOwnership(t *testing.T) {
	dir := t.TempDir()
	const path = "/node_modules/answer.js"
	const source = "module.exports = 42"
	writeLocalModule(t, dir, "answer.js", source)

	t.Run("server owns configured directory", func(t *testing.T) {
		srv, err := New(Config{TrustMode: true, ModulesDir: dir})
		if err != nil {
			t.Fatal(err)
		}
		defer srv.Close()
		reg := srv.modeOpts.Modules
		for _, name := range []string{"", "A", "B"} {
			_, out, err := srv.handleRunCode(t.Context(), nil, RunCodeInput{Session: name, Code: `require("answer")`})
			if err != nil || out.Result != int64(42) {
				t.Fatalf("window %q: %+v, %v", name, out, err)
			}
		}
		for range 2 {
			if err := srv.Close(); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := reg.LoadSource(path); !errors.Is(err, mode.ErrInvalidSpecifier) {
			t.Errorf("server left its mount readable: %v", err)
		}
	})

	t.Run("injected registry stays usable", func(t *testing.T) {
		reg, cleanup, err := NewDirModuleRegistry(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = cleanup() }()
		srv, err := New(Config{
			TrustMode: true, ModulesDir: filepath.Join(dir, "unused"),
			Modules: callerOwnedRegistry{reg, cleanup}, HasLocalModules: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := srv.Close(); err != nil {
			t.Fatal(err)
		}
		if src, err := reg.LoadSource(path); err != nil || string(src) != source {
			t.Fatalf("server closed injected registry: %q, %v", src, err)
		}
	})
}

func TestModuleMountClose(t *testing.T) {
	dir := t.TempDir()
	writeLocalModule(t, dir, "ok.js", "ok")
	mount, err := NewModuleMount(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer mount.Close()
	loader, err := mount.Loader(nil, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if names := loader.(mode.PackageLister).ListPackages(); !slices.Equal(names, []string{"ok"}) {
		t.Fatalf("open mount: %v", names)
	}
	for range 2 {
		if err := mount.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if mount.pin != nil {
		if _, err := mount.pin.Stat("."); !errors.Is(err, os.ErrClosed) {
			t.Errorf("directory handle not closed: %v", err)
		}
	}
	if names := loader.(mode.PackageLister).ListPackages(); len(names) != 0 {
		t.Errorf("closed mount returned names: %v", names)
	}
	if _, err := loader.Load("/node_modules/ok.js"); !errors.Is(err, mode.ErrInvalidSpecifier) {
		t.Errorf("read from closed mount: %v", err)
	}
	if _, err := mount.Loader(nil, pathguard.PathGuardConfig{}); !errors.Is(err, os.ErrClosed) {
		t.Errorf("new loader for closed mount: %v", err)
	}
}

func TestDirSourceGuardIncludesConfiguredMountPath(t *testing.T) {
	parent := t.TempDir()
	dir, link := filepath.Join(parent, "real"), filepath.Join(parent, "mount")
	writeLocalModule(t, dir, "target.js", "protected")
	if err := os.Symlink(dir, link); err != nil {
		t.Skipf("cannot create symlinks: %v", err)
	}
	if err := os.Symlink("target.js", filepath.Join(dir, "private.js")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("private.js", filepath.Join(dir, "alias.js")); err != nil {
		t.Fatal(err)
	}
	loader, err := NewGuardedDirSourceLoader(link, pathguard.PathGuardConfig{
		ProtectedPaths: []string{filepath.Join(link, "private.js")},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	for _, name := range []string{"private.js", "alias.js"} {
		if _, err := loader.Load("/node_modules/" + name); !errors.Is(err, mode.ErrInvalidSpecifier) {
			t.Errorf("guard missed %q: %v", name, err)
		}
	}
}

func TestModuleMountRejectsRecreatedDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "mount")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	loader, err := NewDirSourceLoader(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeLocalModule(t, dir, "replacement.js", "new")
	if names := loader.(mode.PackageLister).ListPackages(); len(names) != 0 {
		t.Errorf("listed replacement directory: %v", names)
	}
	if src, err := loader.Load("/node_modules/replacement.js"); !errors.Is(err, mode.ErrInvalidSpecifier) || src != nil {
		t.Errorf("read replacement directory: %q, %v", src, err)
	}
}

func TestDirSourceRetargetedLink(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "mount")
	for _, name := range []string{"a.js", "b.js", "private.js"} {
		writeLocalModule(t, root, name, name)
	}
	writeLocalModule(t, parent, "outside.js", "outside")
	link := filepath.Join(root, "entry.js")
	if err := os.Symlink("a.js", link); err != nil {
		t.Skipf("cannot create symlinks: %v", err)
	}
	retarget := func(target string) {
		t.Helper()
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.FromSlash(target), link); err != nil {
			t.Fatal(err)
		}
	}
	loader, err := NewGuardedDirSourceLoader(root, pathguard.PathGuardConfig{ProtectedPaths: []string{"private.js"}})
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	reg := mode.NewStaticRegistry(loader)
	const path = "/node_modules/entry.js"
	first, a, err := mode.LoadSourceWithOrigin(reg, path)
	if err != nil || string(first) != "a.js" || a == "" {
		t.Fatalf("initial link: %q, %q, %v", first, a, err)
	}
	retarget("b.js")
	second, b, err := mode.LoadSourceWithOrigin(reg, path)
	if err != nil || string(second) != "b.js" || b == "" || b == a {
		t.Fatalf("retargeted link: %q, %q -> %q, %v", second, a, b, err)
	}
	for _, target := range []string{"private.js", "../outside.js"} {
		retarget(target)
		src, origin, err := mode.LoadSourceWithOrigin(reg, path)
		if !errors.Is(err, mode.ErrInvalidSpecifier) || src != nil || origin != "" || strings.Contains(err.Error(), parent) {
			t.Errorf("target %s: %q, %q, %v", target, src, origin, err)
		}
	}
}

func TestDirSourceOriginAndGuard(t *testing.T) {
	root := t.TempDir()
	writeLocalModule(t, root, "same.js", "direct")
	writeLocalModule(t, root, "hidden.js", "hidden")
	writeLocalModule(t, root, "blocked/index.js", "hidden")
	writeLocalModule(t, root, "node_modules/guarded.js", "protected")
	writeLocalModule(t, root, "guarded.js", "do not fall back")
	loader, err := NewGuardedDirSourceLoader(root, pathguard.PathGuardConfig{
		ProtectedPaths: []string{"hidden.js", "blocked/index.js", filepath.Join(root, "node_modules", "guarded.js")},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	reg := mode.NewStaticRegistry(loader)
	if names := reg.ListSourcePackages(); !slices.Equal(names, []string{"same"}) {
		t.Fatalf("unexpected local packages: %v", names)
	}
	for _, name := range []string{"hidden.js", "blocked/index.js", "guarded.js", "../outside.js", "C:/abs.js", `..\\escape.js`} {
		if data, err := loader.Load("/node_modules/" + name); !errors.Is(err, mode.ErrInvalidSpecifier) || data != nil || strings.Contains(err.Error(), root) {
			t.Errorf("%q: data=%q err=%v", name, data, err)
		}
	}

	origin := func(want string) string {
		t.Helper()
		data, id, err := mode.LoadSourceWithOrigin(reg, "/node_modules/same.js")
		if err != nil || string(data) != want || id == "" {
			t.Fatalf("load %s: %q %q %v", want, data, id, err)
		}
		return id
	}
	first := origin("direct")
	writeLocalModule(t, root, "same.js", "updated")
	if origin("updated") != first {
		t.Fatal("editing the same file changed the origin")
	}
	writeLocalModule(t, root, "node_modules/same.js", "shadow")
	if origin("shadow") == first {
		t.Fatal("different layouts shared a reload identity")
	}
}
