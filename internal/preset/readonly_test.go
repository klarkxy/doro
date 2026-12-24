package preset

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func buildReadOnlySessionWithOpts(t *testing.T, applyOpts ApplyOptions) (*mode.Session, []string, func()) {
	t.Helper()
	reg := DefaultRegistry()
	res, err := reg.Build(context.Background(), []string{ReadOnlyPresetName}, applyOpts, nil)
	if err != nil {
		t.Fatalf("Build readonly preset: %v", err)
	}
	sess, err := mode.New(mode.Options{Modules: res.Registry})
	if err != nil {
		_ = res.Close()
		t.Fatalf("mode.New: %v", err)
	}
	if err := BootstrapReadOnlySession(context.Background(), sess); err != nil {
		_ = sess.Close()
		_ = res.Close()
		t.Fatalf("BootstrapReadOnlySession: %v", err)
	}
	return sess, res.Modules, func() {
		_ = sess.Close()
		_ = res.Close()
	}
}

func TestReadOnlyPresetPositiveCapabilitiesAndStrictExclusion(t *testing.T) {
	wsDir := t.TempDir()
	files := map[string]string{
		"README.md":       "hello readonly\nline2\n",
		"sub/code.go":     "package sub\n// NEEDLE here\n",
		".gitignore":      "ignored.log\n",
		"ignored.log":     "NEEDLE ignored\n",
		".env":            "SECRET=should-never-read\n",
		"certs/priv.key":  "NEEDLE private key\n",
	}
	for rel, content := range files {
		full := filepath.Join(wsDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	// Works even with TrustMode: false at preset layer (no mutations/exec).
	sess, mods, cleanup := buildReadOnlySessionWithOpts(t, ApplyOptions{
		WorkDir:   wsDir,
		TrustMode: false,
	})
	defer cleanup()

	if !reflect.DeepEqual(mods, []string{"fs", "readonly"}) {
		t.Fatalf("readonly registered modules = %v, want [fs readonly]", mods)
	}

	ctx := context.Background()

	// 1. All read-only methods and workspace helpers work via globals AND require().
	res, err := sess.Submit(ctx, mode.Request{
		Code: `
			const fsMod = require("fs");
			const roMod = require("readonly");
			const rd = await fs.read("README.md", { numbered: true });
			const st = await fsMod.stat("sub/code.go");
			const ls = await fs.list(".", { recursive: true });
			const gr = await fs.grep("NEEDLE", { mode: "files" });
			const gl = await glob("**/*.go");
			const rootPwd = pwd();
			const subPwd = cd("sub");
			const subRd = await fs.read("code.go");
			cd(rootPwd);
			({
				sameFS: fs === roMod.fs && JSON.stringify(Object.keys(fs).sort()) === JSON.stringify(Object.keys(fsMod).sort()),
				fsKeys: Object.keys(fs).sort(),
				roKeys: Object.keys(roMod).sort(),
				rdContent: rd.content,
				statExists: st.exists,
				statIsDir: st.isDir,
				listHasEnv: ls.some(e => e.name === ".env"),
				grepFiles: gr.matches,
				globGo: gl,
				subEndsWithSub: subPwd.endsWith("/sub"),
				subReadOk: subRd.content.includes("NEEDLE"),
				pwdRestored: pwd() === rootPwd,
			})
		`,
	})
	if err != nil {
		t.Fatalf("readonly operations failed: %v (res=%+v)", err, res)
	}
	m := res.Value.(map[string]any)
	wantFSKeys := []any{"glob", "grep", "list", "read", "stat"}
	wantROKeys := []any{"cd", "fs", "glob", "pwd", "workdir"}
	if m["sameFS"] != true ||
		!reflect.DeepEqual(m["fsKeys"], wantFSKeys) ||
		!reflect.DeepEqual(m["roKeys"], wantROKeys) ||
		m["rdContent"] != "1: hello readonly\n2: line2\n" ||
		m["statExists"] != true || m["statIsDir"] != false ||
		m["listHasEnv"] != false ||
		!reflect.DeepEqual(m["grepFiles"], []any{"sub/code.go"}) ||
		!reflect.DeepEqual(m["globGo"], []any{"sub/code.go"}) ||
		m["subEndsWithSub"] != true || m["subReadOk"] != true || m["pwdRestored"] != true {
		t.Fatalf("readonly functional check mismatch: %#v", m)
	}

	// 2. Write/edit/remove/exec/$/coding/process MUST NOT exist on globals, fs, or require().
	resAbsent, err := sess.Submit(ctx, mode.Request{
		Code: `
			const tryRequire = (name) => {
				try { require(name); return "loaded"; }
				catch (e) { return String(e && e.message || e); }
			};
			({
				fsWrite: typeof fs.write,
				fsEdit: typeof fs.edit,
				fsRemove: typeof fs.remove,
				globalExec: typeof globalThis.exec,
				globalDollar: typeof globalThis.$,
				globalCoding: typeof globalThis.coding,
				globalProcess: typeof globalThis.process,
				reqExec: tryRequire("exec"),
				reqDollar: tryRequire("$"),
				reqCoding: tryRequire("coding"),
				reqProcess: tryRequire("process"),
				avail: require.available().sort(),
			})
		`,
	})
	if err != nil {
		t.Fatalf("readonly exclusion check failed: %v (res=%+v)", err, resAbsent)
	}
	ma := resAbsent.Value.(map[string]any)
	for _, field := range []string{"fsWrite", "fsEdit", "fsRemove", "globalExec", "globalDollar", "globalCoding", "globalProcess"} {
		if ma[field] != "undefined" {
			t.Errorf("readonly leaked %s = %v, want undefined", field, ma[field])
		}
	}
	for _, field := range []string{"reqExec", "reqDollar", "reqCoding", "reqProcess"} {
		msg := strings.ToLower(ma[field].(string))
		if !strings.Contains(msg, "capability not found") {
			t.Errorf("require(%s) = %q, want capability not found", field, msg)
		}
	}
	if !reflect.DeepEqual(ma["avail"], []any{"fs", "readonly"}) {
		t.Fatalf("require.available() = %#v, want [fs readonly]", ma["avail"])
	}

	// 3. PathGuard sensitive paths remain strictly blocked even under readonly + noIgnore: true.
	for _, code := range []string{
		`await fs.read(".env")`,
		`await fs.read("certs/priv.key")`,
	} {
		rBad, err := sess.Submit(ctx, mode.Request{Code: code})
		if err == nil || rBad.Error == nil {
			t.Fatalf("expected guardrail refusal for %s", code)
		}
	}
	rNoIgn, err := sess.Submit(ctx, mode.Request{
		Code: `(await fs.grep("NEEDLE", { mode: "files", noIgnore: true })).matches`,
	})
	if err != nil {
		t.Fatalf("readonly grep noIgnore failed: %v", err)
	}
	// ignored.log is returned with noIgnore:true, while certs/priv.key & .env are STILL blocked!
	if !reflect.DeepEqual(rNoIgn.Value, []any{"ignored.log", "sub/code.go"}) {
		t.Fatalf("readonly noIgnore grep = %#v, want [ignored.log sub/code.go]", rNoIgn.Value)
	}
}

func TestReadOnlyPresetConfineWorkDirAndMultiWorkDir(t *testing.T) {
	outer := t.TempDir()
	wsA := filepath.Join(outer, "ws-a")
	wsB := filepath.Join(outer, "ws-b")
	outside := filepath.Join(outer, "outside")
	for _, d := range []string{wsA, wsB, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(wsA, "a.txt"), []byte("from-a"), 0o600); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsB, "b.txt"), []byte("from-b"), 0o600); err != nil {
		t.Fatalf("write b.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outside, "leak.txt"), []byte("OUTSIDE_SECRET"), 0o600); err != nil {
		t.Fatalf("write leak.txt: %v", err)
	}

	linkPath := filepath.Join(wsA, "escape-dir")
	linkCreated := false
	if runtime.GOOS == "windows" {
		if err := exec.Command("cmd", "/C", "mklink", "/J", linkPath, outside).Run(); err == nil {
			linkCreated = true
		}
	} else if err := os.Symlink(outside, linkPath); err == nil {
		linkCreated = true
	}

	sess, _, cleanup := buildReadOnlySessionWithOpts(t, ApplyOptions{
		WorkDirs:       []string{wsA, wsB},
		ConfineWorkDir: true,
	})
	defer cleanup()
	ctx := context.Background()

	// Both configured workspaces are readable, while parent/outside paths are rejected.
	res, err := sess.Submit(ctx, mode.Request{
		Code: `({
			a: (await fs.read("a.txt")).content,
			b: (await fs.read("../ws-b/b.txt")).content,
			grepMatches: (await fs.grep("OUTSIDE_SECRET", { noIgnore: true })).matches,
		})`,
	})
	if err != nil {
		t.Fatalf("readonly multi-workdir read failed: %v (res=%+v)", err, res)
	}
	want := map[string]any{
		"a":           "from-a",
		"b":           "from-b",
		"grepMatches": []any{},
	}
	if !reflect.DeepEqual(res.Value, want) {
		t.Fatalf("readonly multi-workdir mismatch: got %#v, want %#v", res.Value, want)
	}

	badCalls := []string{
		`await fs.read("../outside/leak.txt")`,
		`cd("../outside")`,
	}
	if linkCreated {
		badCalls = append(badCalls, `await fs.read("escape-dir/leak.txt")`)
	}
	for _, code := range badCalls {
		rBad, err := sess.Submit(ctx, mode.Request{Code: code})
		if err == nil || rBad.Error == nil {
			t.Fatalf("expected confinement refusal for %s, got res=%+v", code, rBad)
		}
		if strings.Contains(rBad.Error.Message, outer) {
			t.Fatalf("confinement error leaked host path: %q", rBad.Error.Message)
		}
	}
}

func TestReadOnlyAndCodingPresetsConflictInBothOrders(t *testing.T) {
	reg := DefaultRegistry()
	wsDir := t.TempDir()
	for _, order := range [][]string{
		{CodingPresetName, ReadOnlyPresetName},
		{ReadOnlyPresetName, CodingPresetName},
	} {
		if _, err := reg.Resolve(order); !errors.Is(err, ErrPresetConflict) {
			t.Fatalf("Resolve(%v) = %v, want ErrPresetConflict", order, err)
		}
		_, err := reg.Build(context.Background(), order, ApplyOptions{
			WorkDir:   wsDir,
			TrustMode: true,
		}, nil)
		if !errors.Is(err, ErrPresetConflict) {
			t.Fatalf("Build(%v) = %v, want ErrPresetConflict", order, err)
		}
	}
}

type testGlobalsPreset struct {
	name   string
	script string
}

func (p testGlobalsPreset) Name() string               { return p.name }
func (p testGlobalsPreset) Description() string        { return p.name }
func (p testGlobalsPreset) RequiresTrustMode() bool    { return false }
func (p testGlobalsPreset) GlobalsBootstrapJS() string { return p.script }
func (p testGlobalsPreset) Apply(_ context.Context, _ ApplyOptions, reg *mode.StaticRegistry) error {
	return reg.RegisterNative(p.name, map[string]any{"name": p.name})
}

func TestRegistryBootstrapSessionIsolatesLexicalAndASIBoundaries(t *testing.T) {
	reg := NewRegistry()
	if err := reg.Register(testGlobalsPreset{
		name:   "pa",
		script: `const mod = require("pa"); globalThis.aVal = mod.name`,
	}); err != nil {
		t.Fatalf("register pa: %v", err)
	}
	if err := reg.Register(testGlobalsPreset{
		name:   "pb",
		script: `const mod = require("pb"); (function(){ globalThis.bVal = mod.name; })()`,
	}); err != nil {
		t.Fatalf("register pb: %v", err)
	}

	res, err := reg.Build(context.Background(), []string{"pa", "pb"}, ApplyOptions{}, nil)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer res.Close()

	sess, err := mode.New(mode.Options{Modules: res.Registry})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()

	if err := reg.BootstrapSession(context.Background(), sess, []string{"pa", "pb"}); err != nil {
		t.Fatalf("BootstrapSession failed: %v", err)
	}
	r, err := sess.Submit(context.Background(), mode.Request{Code: `({ a: aVal, b: bVal })`})
	if err != nil {
		t.Fatalf("verify bootstrapped globals: %v", err)
	}
	want := map[string]any{"a": "pa", "b": "pb"}
	if !reflect.DeepEqual(r.Value, want) {
		t.Fatalf("got %#v, want %#v", r.Value, want)
	}
}
