package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode/internal/modules"
)

func TestHelpSubpathAndNodeSpecifierLookup(t *testing.T) {
	diskLoaderCalls := 0
	loader := modules.SourceLoaderFunc(func(string) ([]byte, error) {
		diskLoaderCalls++
		return nil, modules.ErrModuleNotFound
	})
	reg := modules.NewStaticRegistry(loader)

	// Register node:fs / node:fs/promises built-ins with PackageHelp.
	if err := reg.RegisterBuiltinSource("fs", []byte(`exports.readFileSync = () => "";`)); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterBuiltinSource("fs/promises", []byte(`exports.readFile = async () => "";`)); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterSource("/node_modules/fs/package.json", []byte(`{"exports":{".":"./index.js","./promises":"./promises.js"}}`)); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterSourceWithHelp("/node_modules/fs/index.js", []byte(`exports.readFileSync = () => "";`), &modules.PackageHelp{
		Summary: "governed Node.js filesystem API (node:fs, node:fs/promises)",
		Detail:  "Use fs.promises.readFile(path, 'utf8') for async reads.",
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterSourceWithHelp("/node_modules/fs/promises.js", []byte(`exports.readFile = async () => "";`), &modules.PackageHelp{
		Summary: "governed Node.js async filesystem API (node:fs/promises)",
		Detail:  "await fsp.readFile(path, 'utf8')",
	}); err != nil {
		t.Fatal(err)
	}

	// Register doro/grep (exported) without doro/edit (not exported in read-only profile).
	if err := reg.RegisterSource("/node_modules/doro/package.json", []byte(`{"exports":{"./grep":"./grep.js"}}`)); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterSourceWithHelp("/node_modules/doro/grep.js", []byte(`exports.grep = async () => ({});`), &modules.PackageHelp{
		Summary: "governed .gitignore-aware streaming search (doro/grep)",
		Detail:  "await grep(pattern, { path?, glob?, limit? }?)",
	}); err != nil {
		t.Fatal(err)
	}

	rt, err := NewRuntime(RuntimeOptions{
		Modules: reg,
		UnavailableCapabilities: []UnavailableCapability{
			{Name: "doro/edit", Reason: "enable with --cap fs (currently --cap fs:read)"},
		},
	})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer rt.Close()

	res, err := rt.Eval(context.Background(), `({
		nodeFS: help("node:fs"),
		nodeFSP: help("node:fs/promises"),
		bareFSP: help("fs/promises"),
		doroGrep: help("doro/grep"),
		doroEditUnavail: help("doro/edit"),
		privateHidden: help("doro/internal/edit"),
	})`, nil)
	if err != nil {
		t.Fatalf("Eval failed: err=%v", err)
	}
	if diskLoaderCalls != 0 {
		t.Fatalf("help() must not invoke external disk SourceLoader, got %d calls", diskLoaderCalls)
	}

	m := res.Value.(map[string]any)
	for _, tc := range []struct {
		key  string
		want []string
	}{
		{"nodeFS", []string{`module "node:fs"`, "governed Node.js filesystem API", "fs.promises.readFile"}},
		{"nodeFSP", []string{`module "node:fs/promises"`, "governed Node.js async filesystem API", "fsp.readFile"}},
		{"bareFSP", []string{`module "fs/promises"`, "governed Node.js async filesystem API"}},
		{"doroGrep", []string{`module "doro/grep"`, "governed .gitignore-aware streaming search", "await grep(pattern"}},
		{"doroEditUnavail", []string{"doro/edit: unavailable", "--cap fs"}},
		{"privateHidden", []string{`string(18): "doro/internal/edit"`}},
	} {
		got, _ := m[tc.key].(string)
		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s help missing %q:\n%s", tc.key, w, got)
			}
		}
	}
}
