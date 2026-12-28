package mcpserver

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/mode"
)

func openReloadClient(t *testing.T, cfg Config) windowClient {
	t.Helper()
	cfg.TrustMode = true
	cfg.DisableArchive = true
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cs, _, closeClient := connectTestClient(t, srv)
	t.Cleanup(closeClient)
	return windowClient{srv, cs, closeClient}
}

func TestMCPReloadTwoWindows(t *testing.T) {
	root := filepath.Join(t.TempDir(), "分析 模块")
	file := writeLocalModule(t, root, "analyzer.js", `exports.run = rows => rows.length`)
	c := openReloadClient(t, Config{ModulesDir: root})
	for _, name := range []string{"A", "B"} {
		c.want(t, name, fmt.Sprintf(`
			const rows = [2, 3]
			const original = require("analyzer")
			original.window = %q
			String(original.run(rows))
		`, name), "2")
	}
	writeLocalModule(t, root, "analyzer.js", `exports.run = rows => rows[0] + rows[1]`)
	c.want(t, "A", `
		const cached = require("analyzer")
		const current = require.reload("analyzer");
		[cached === original, original.window, original.run(rows), current.run(rows),
			current === require("analyzer"), current !== original].join(",")
	`, "true,A,2,5,true,true")

	checkFailure := func(want string) {
		t.Helper()
		out := c.run(t, "A", `
			(() => { try { require.reload("analyzer") } catch(e) { return String(e) } })()
		`)
		if msg, ok := out.Result.(string); !ok || !strings.Contains(msg, want) || strings.Contains(msg, root) {
			t.Fatalf("expected %q without host paths, got %+v", want, out.Result)
		}
		c.want(t, "A", `String(require("analyzer") === current && current.run(rows) === 5)`, "true")
	}
	writeLocalModule(t, root, "analyzer.js", "const broken = ;")
	checkFailure("/node_modules/analyzer.js")
	writeLocalModule(t, root, "analyzer.js", `globalThis.attempts = (globalThis.attempts || 0) + 1; throw Error("init failed")`)
	checkFailure("init failed")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	checkFailure("module not found")
	shadow := writeLocalModule(t, root, "node_modules/analyzer.js", `throw Error("wrong layout executed")`)
	checkFailure("source changed")
	if err := os.Remove(shadow); err != nil {
		t.Fatal(err)
	}
	writeLocalModule(t, root, "analyzer.js", `exports.run = rows => rows[0] * rows[1]`)
	c.want(t, "A", `
		[attempts, original.run(rows), require("analyzer").run(rows),
			require.reload("analyzer").run(rows), require("analyzer").run(rows), rows.join("+")].join(",")
	`, "1,2,5,6,6,2+3")
	c.want(t, "B", `
		[original === require("analyzer"), original.window, original.run(rows),
			typeof globalThis.attempts, rows.join("+")].join(",")
	`, "true,B,2,undefined,2+3")
}

func TestMCPReloadGuardAndSymlink(t *testing.T) {
	outer := t.TempDir()
	root := filepath.Join(outer, "modules")
	file := writeLocalModule(t, root, "safe/index.js", "exports.n = 7")
	loader, err := NewGuardedDirSourceLoader(root, pathguard.PathGuardConfig{
		ProtectedPaths: []string{filepath.Join(root, "node_modules", "safe", "index.js")},
	})
	if err != nil {
		t.Fatal(err)
	}
	c := openReloadClient(t, Config{Modules: mode.NewStaticRegistry(loader), HasLocalModules: true})
	c.want(t, "guard", `
		const old = require("safe")
		const refusal = name => { try { require.reload(name) } catch (e) { return String(e) } }
		String(old.n)
	`, "7")
	for _, name := range []string{"/etc/passwd", `C:\Windows\win.ini`, "../secret", "https://example.invalid/x"} {
		c.want(t, "guard", `String(refusal(`+strconvQuote(name)+`).includes("invalid module specifier"))`, "true")
	}
	c.want(t, "guard", `String(refusal("session").includes("native module"))`, "true")
	denied := func(t *testing.T) {
		t.Helper()
		msg, _ := c.run(t, "guard", `refusal("safe")`).Result.(string)
		if !strings.Contains(msg, "access denied") || strings.Contains(msg, outer) {
			t.Fatalf("unsafe or missing refusal: %q", msg)
		}
		c.want(t, "guard", `String(require("safe") === old && old.n === 7)`, "true")
	}
	shadow := writeLocalModule(t, root, "node_modules/safe/index.js", "throw Error('protected')")
	denied(t)
	if err := os.Remove(shadow); err != nil {
		t.Fatal(err)
	}
	t.Run("escaping link", func(t *testing.T) {
		outside := filepath.Dir(writeLocalModule(t, outer, "outside/index.js", "throw Error('outside')"))
		link := filepath.Dir(file)
		if err := os.Rename(link, filepath.Join(root, "previous")); err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS == "windows" {
			if out, err := exec.Command("cmd.exe", "/D", "/C", "mklink", "/J", link, outside).CombinedOutput(); err != nil {
				t.Skipf("junction unavailable: %v (%s)", err, out)
			}
		} else if err := os.Symlink(outside, link); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		denied(t)
	})
}
