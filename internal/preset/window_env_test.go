package preset

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestWindowStateCWDAndEnvIsolation(t *testing.T) {
	origHostWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}
	helperExe := parityHelperExe(t)

	wsDir := t.TempDir()
	dirA := filepath.Join(wsDir, "dirA")
	dirB := filepath.Join(wsDir, "dirB")
	for _, d := range []string{dirA, dirB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(dirA, "who.txt"), []byte("FROM_A"), 0o600); err != nil {
		t.Fatalf("write dirA/who.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dirB, "who.txt"), []byte("FROM_B"), 0o600); err != nil {
		t.Fatalf("write dirB/who.txt: %v", err)
	}

	makeWindow := func() (*mode.Session, func()) {
		reg := NewRegistry()
		_ = reg.Register(NewCodingPreset())
		br, err := reg.Build(context.Background(), []string{CodingPresetName}, ApplyOptions{
			WorkDir:    wsDir,
			TrustMode:  true,
			InitialEnv: append(os.Environ(), parityHelperEnv+"=1"),
		}, nil)
		if err != nil {
			t.Fatalf("build preset: %v", err)
		}
		s, err := mode.New(mode.Options{Modules: br.Registry})
		if err != nil {
			_ = br.Close()
			t.Fatalf("mode.New: %v", err)
		}
		if err := BootstrapCodingSession(context.Background(), s); err != nil {
			_ = s.Close()
			_ = br.Close()
			t.Fatalf("bootstrap: %v", err)
		}
		return s, func() {
			_ = s.Close()
			_ = br.Close()
		}
	}

	sessA, closeA := makeWindow()
	defer closeA()
	sessB, closeB := makeWindow()
	defer closeB()

	// Mutate cwd and env independently in Window A and Window B.
	if _, err := sessA.Submit(context.Background(), mode.Request{
		Code: `cd("dirA"); process.env.WIN_OWNER = "ALPHA";`,
	}); err != nil {
		t.Fatalf("sessA setup: %v", err)
	}
	if _, err := sessB.Submit(context.Background(), mode.Request{
		Code: `cd("dirB"); process.env.WIN_OWNER = "BETA";`,
	}); err != nil {
		t.Fatalf("sessB setup: %v", err)
	}

	// Host process cwd and env MUST remain completely untouched!
	afterHostWD, _ := os.Getwd()
	if afterHostWD != origHostWD {
		t.Fatalf("host os.Getwd() changed from %q to %q!", origHostWD, afterHostWD)
	}
	if v, ok := os.LookupEnv("WIN_OWNER"); ok {
		t.Fatalf("host os.Environ polluted with WIN_OWNER=%q!", v)
	}

	check := func(name string, sess *mode.Session, wantFile, wantEnv, wantDirSuffix string) {
		t.Helper()
		res, err := sess.Submit(context.Background(), mode.Request{
			Code: `({
				pwd: pwd(),
				file: (await fs.read("who.txt")).content,
				envJS: process.env.WIN_OWNER,
				envChild: (await $` + "`${inputs.exe} env WIN_OWNER`" + `.text()).trim(),
				childPwd: (await $` + "`${inputs.exe} pwd`" + `.text()).trim()
			})`,
			Inputs: map[string]any{"exe": helperExe},
		})
		if err != nil || res.Status != mode.StatusCompleted {
			t.Fatalf("%s check failed: status=%s err=%v resErr=%+v", name, res.Status, err, res.Error)
		}
		m := res.Value.(map[string]any)
		if m["file"] != wantFile || m["envJS"] != wantEnv || m["envChild"] != wantEnv {
			t.Fatalf("%s state leaked: %#v", name, m)
		}
		if !strings.HasSuffix(strings.ToLower(m["pwd"].(string)), strings.ToLower(wantDirSuffix)) {
			t.Fatalf("%s pwd = %q, want suffix %q", name, m["pwd"], wantDirSuffix)
		}
		childPwd := strings.ReplaceAll(m["childPwd"].(string), `\`, `/`)
		if !strings.HasSuffix(strings.ToLower(childPwd), strings.ToLower(wantDirSuffix)) {
			t.Fatalf("%s childPwd = %q, want suffix %q", name, childPwd, wantDirSuffix)
		}
	}

	check("WindowA", sessA, "FROM_A", "ALPHA", "/dirA")
	check("WindowB", sessB, "FROM_B", "BETA", "/dirB")
}

func TestWindowStateConfineWorkDirBlocksCDAndSensitiveDirs(t *testing.T) {
	parent := t.TempDir()
	wsDir := filepath.Join(parent, "ws")
	subDir := filepath.Join(wsDir, "sub")
	homeDir := filepath.Join(parent, "home")
	sshDir := filepath.Join(homeDir, ".ssh")
	for _, d := range []string{subDir, sshDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	// Confined mode blocks cd("..") escaping workspace, allows cd("sub") and cd(pwd()).
	res, _ := runBootstrappedCodingScript(t, ApplyOptions{
		WorkDir:        wsDir,
		ConfineWorkDir: true,
	}, `
		const root = pwd();
		const s = cd("sub");
		cd(root);
		let escapedErr = "";
		try {
			cd("..");
		} catch (e) {
			escapedErr = String(e.message || e);
		}
		({ sEnds: s.endsWith("/sub"), back: pwd() === root, escapedErr })
	`, nil)
	if res.Status != mode.StatusCompleted {
		t.Fatalf("confined cd test failed: %+v", res.Error)
	}
	m := res.Value.(map[string]any)
	if m["sEnds"] != true || m["back"] != true || !strings.Contains(m["escapedErr"].(string), "escapes") {
		t.Fatalf("unexpected confined cd result: %#v", m)
	}

	// Sensitive directory (~/.ssh) is blocked even when unconfined.
	res, _ = runBootstrappedCodingScript(t, ApplyOptions{
		WorkDir: wsDir,
	}, `cd(inputs.sshDir)`, map[string]any{"sshDir": sshDir})
	if res.Status == mode.StatusCompleted {
		t.Fatalf("expected cd into .ssh to be blocked by PathGuard")
	}
}

func TestWindowStateEnvCaseSensitivityAndSecretScrubbing(t *testing.T) {
	wsDir := t.TempDir()
	trueVal := true
	falseVal := false

	// 1. Explicit case-insensitive mode (Windows semantics tested on all OSes).
	res, err := runBootstrappedCodingScript(t, ApplyOptions{
		WorkDir:            wsDir,
		EnvCaseInsensitive: &trueVal,
		InitialEnv: []string{
			"Path=/bin:/usr/bin",
			"DORO_API_KEY=sk-doro-hidden",
			"CUSTOM_SECRET_HOLD=sk-explicit-secret-val",
		},
		SecretValues: []string{"sk-explicit-secret-val"},
	}, `
		const p1 = process.env.PATH;
		const p2 = process.env.path;
		process.env.PATH = "/custom:" + p1;
		const p3 = process.env.Path;
		const keys = Object.keys(process.env);
		const hasDoro = "DORO_API_KEY" in process.env || "doro_api_key" in process.env;
		const hasCustomSecret = "CUSTOM_SECRET_HOLD" in process.env;
		delete process.env.path;
		const afterDel = process.env.Path === undefined;
		({ p1, p2, p3, hasPathKey: keys.includes("Path"), hasDoro, hasCustomSecret, afterDel })
	`, nil)
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("case-insensitive env test failed: err=%v resErr=%+v", err, res.Error)
	}
	m := res.Value.(map[string]any)
	if m["p1"] != "/bin:/usr/bin" || m["p2"] != "/bin:/usr/bin" || m["p3"] != "/custom:/bin:/usr/bin" {
		t.Fatalf("case-insensitive lookup/update mismatch: %#v", m)
	}
	if m["hasPathKey"] != true || m["hasDoro"] != false || m["hasCustomSecret"] != false || m["afterDel"] != true {
		t.Fatalf("case-insensitive keys/scrubbing/delete mismatch: %#v", m)
	}

	// 2. Explicit case-sensitive mode (POSIX semantics tested on all OSes).
	res, err = runBootstrappedCodingScript(t, ApplyOptions{
		WorkDir:            wsDir,
		EnvCaseInsensitive: &falseVal,
		InitialEnv:         []string{"FOO=upper"},
	}, `
		process.env.foo = "lower";
		({ upper: process.env.FOO, lower: process.env.foo })
	`, nil)
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("case-sensitive env test failed: err=%v resErr=%+v", err, res.Error)
	}
	m = res.Value.(map[string]any)
	if m["upper"] != "upper" || m["lower"] != "lower" {
		t.Fatalf("case-sensitive env mismatch: %#v", m)
	}
}

func TestGlobPatternsGuardrailsAndBraceExpansion(t *testing.T) {
	wsDir := t.TempDir()
	files := []string{
		"a.go",
		"b.ts",
		"c.js",
		"nested/x/one.go",
		"nested/y/two.go",
		"nested/y/note.md",
		".env",
		".env.example",
		".github/workflows/ci.yml",
		".git/config",
		"node_modules/pkg/index.js",
	}
	for _, rel := range files {
		full := filepath.Join(wsDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte("x"), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	res, err := runBootstrappedCodingScript(t, ApplyOptions{WorkDir: wsDir}, `({
		allGo: await glob("**/*.go"),
		braced: await glob("*.{go,ts}"),
		singleChar: await glob("?.{go,js}"),
		nestedDir: await glob("*.go", { cwd: "nested/y" }),
		hiddenFiles: await glob(".*", { includeHidden: true }),
		githubYml: await glob(".github/**/*.yml"),
		allJs: await glob("**/*.js")
	})`, nil)
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("glob test failed: err=%v resErr=%+v", err, res.Error)
	}
	m := res.Value.(map[string]any)

	if !reflect.DeepEqual(m["allGo"], []any{"a.go", "nested/x/one.go", "nested/y/two.go"}) {
		t.Errorf("allGo = %#v", m["allGo"])
	}
	if !reflect.DeepEqual(m["braced"], []any{"a.go", "b.ts"}) {
		t.Errorf("braced = %#v", m["braced"])
	}
	if !reflect.DeepEqual(m["singleChar"], []any{"a.go", "c.js"}) {
		t.Errorf("singleChar = %#v", m["singleChar"])
	}
	if !reflect.DeepEqual(m["nestedDir"], []any{"two.go"}) {
		t.Errorf("nestedDir = %#v", m["nestedDir"])
	}
	// .env must be excluded by PathGuard, .git must be skipped, .env.example must be included!
	hidden := m["hiddenFiles"].([]any)
	hasExample := false
	for _, h := range hidden {
		if h == ".env" || h == ".git" {
			t.Errorf("hiddenFiles leaked sensitive/git entry %q: %#v", h, hidden)
		}
		if h == ".env.example" {
			hasExample = true
		}
	}
	if !hasExample {
		t.Errorf("hiddenFiles missing .env.example: %#v", hidden)
	}
	if !reflect.DeepEqual(m["githubYml"], []any{".github/workflows/ci.yml"}) {
		t.Errorf("githubYml = %#v", m["githubYml"])
	}
	// node_modules/pkg/index.js must be skipped!
	if !reflect.DeepEqual(m["allJs"], []any{"c.js"}) {
		t.Errorf("allJs = %#v (node_modules should be skipped)", m["allJs"])
	}

	// Regression tests for glob edge cases:
	// 1. Unicode rune-aware '?' (Chinese char matches single '?')
	// 2. Per-segment hidden matching (.github/**/*.yml skips .github/.secret.yml)
	// 3. Static sensitive/skipped prefixes (.env, .git/*) return empty instead of throwing or leaking
	// 4. expandBraces quota (64) returns only fully-expanded patterns (zero remaining '{')
	for _, rel := range []string{"中.txt", ".github/.secret.yml"} {
		full := filepath.Join(wsDir, filepath.FromSlash(rel))
		if err := os.WriteFile(full, []byte("u"), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	res2, err := runBootstrappedCodingScript(t, ApplyOptions{WorkDir: wsDir}, `({
		unicodeQ: await glob("?.txt"),
		githubOnlyNonHiddenLeaf: await glob(".github/**/*.yml"),
		staticSensitive: await glob(".env"),
		staticGit: await glob(".git/*")
	})`, nil)
	if err != nil || res2.Status != mode.StatusCompleted {
		t.Fatalf("glob regression test failed: err=%v resErr=%+v", err, res2.Error)
	}
	m2 := res2.Value.(map[string]any)
	if !reflect.DeepEqual(m2["unicodeQ"], []any{"中.txt"}) {
		t.Errorf("unicodeQ = %#v, want [中.txt]", m2["unicodeQ"])
	}
	if !reflect.DeepEqual(m2["githubOnlyNonHiddenLeaf"], []any{".github/workflows/ci.yml"}) {
		t.Errorf("githubOnlyNonHiddenLeaf = %#v (should skip .github/.secret.yml)", m2["githubOnlyNonHiddenLeaf"])
	}
	if !reflect.DeepEqual(m2["staticSensitive"], []any{}) {
		t.Errorf("staticSensitive = %#v, want []", m2["staticSensitive"])
	}
	if !reflect.DeepEqual(m2["staticGit"], []any{}) {
		t.Errorf("staticGit = %#v, want []", m2["staticGit"])
	}

	expanded, clipped := expandBraces("{a,b,c,d}{1,2,3,4}{x,y,z,w,v}")
	if !clipped || len(expanded) != 64 {
		t.Fatalf("expandBraces len = %d, want 64", len(expanded))
	}
	for _, p := range expanded {
		if strings.ContainsAny(p, "{}") {
			t.Fatalf("expandBraces returned unexpanded pattern %q", p)
		}
	}
}

func TestSharedRegistryWithPerSessionWindowStateAndProxySemantics(t *testing.T) {
	wsDir := t.TempDir()
	dir1 := filepath.Join(wsDir, "s1")
	dir2 := filepath.Join(wsDir, "s2")
	for _, d := range []string{dir1, dir2} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	_ = os.WriteFile(filepath.Join(dir1, "tag.txt"), []byte("S1"), 0o600)
	_ = os.WriteFile(filepath.Join(dir2, "tag.txt"), []byte("S2"), 0o600)

	// Build ONE shared coding registry and share it across two independent sessions using WithWindowState.
	reg := NewRegistry()
	_ = reg.Register(NewCodingPreset())
	sharedBuild, err := reg.Build(context.Background(), []string{CodingPresetName}, ApplyOptions{
		WorkDir:      wsDir,
		TrustMode:    true,
		SecretValues: []string{"sk-registered-secret-123456"},
	}, nil)
	if err != nil {
		t.Fatalf("shared Build: %v", err)
	}
	defer sharedBuild.Close()

	state1, err := NewWindowState(ApplyOptions{WorkDir: wsDir, SecretValues: []string{"sk-registered-secret-123456"}})
	if err != nil {
		t.Fatalf("NewWindowState 1: %v", err)
	}
	state2, err := NewWindowState(ApplyOptions{WorkDir: wsDir, SecretValues: []string{"sk-registered-secret-123456"}})
	if err != nil {
		t.Fatalf("NewWindowState 2: %v", err)
	}

	sess1, err := mode.New(mode.Options{Modules: sharedBuild.Registry})
	if err != nil {
		t.Fatalf("mode.New 1: %v", err)
	}
	defer sess1.Close()
	sess2, err := mode.New(mode.Options{Modules: sharedBuild.Registry})
	if err != nil {
		t.Fatalf("mode.New 2: %v", err)
	}
	defer sess2.Close()

	ctx1 := WithWindowState(context.Background(), state1)
	ctx2 := WithWindowState(context.Background(), state2)
	if err := BootstrapCodingSession(ctx1, sess1); err != nil {
		t.Fatalf("bootstrap 1: %v", err)
	}
	if err := BootstrapCodingSession(ctx2, sess2); err != nil {
		t.Fatalf("bootstrap 2: %v", err)
	}

	if _, err := sess1.Submit(ctx1, mode.Request{Code: `cd("s1"); process.env.SESS = "ONE";`}); err != nil {
		t.Fatalf("sess1 mutate: %v", err)
	}
	if _, err := sess2.Submit(ctx2, mode.Request{Code: `cd("s2"); process.env.SESS = "TWO";`}); err != nil {
		t.Fatalf("sess2 mutate: %v", err)
	}

	r1, err := sess1.Submit(ctx1, mode.Request{Code: `({ tag: (await fs.read("tag.txt")).content, env: process.env.SESS, str: String(process.env), hasOwn: process.env.hasOwnProperty("SESS") })`})
	if err != nil || r1.Status != mode.StatusCompleted {
		t.Fatalf("sess1 read: err=%v resErr=%+v", err, r1.Error)
	}
	r2, err := sess2.Submit(ctx2, mode.Request{Code: `
		Object.defineProperty(process.env, "DEFINED_KEY", { value: "defined-val", enumerable: true, configurable: true, writable: true });
		let secretErr = "";
		try { process.env.DORO_API_KEY = "sk-nope-12345678"; } catch (e) { secretErr = String(e.message || e); }
		let secretValErr = "";
		try { process.env.ANY_VAR = "sk-registered-secret-123456"; } catch (e) { secretValErr = String(e.message || e); }
		({ tag: (await fs.read("tag.txt")).content, env: process.env.SESS, defined: process.env.DEFINED_KEY, secretErr, secretValErr })
	`})
	if err != nil || r2.Status != mode.StatusCompleted {
		t.Fatalf("sess2 read: err=%v resErr=%+v", err, r2.Error)
	}

	m1 := r1.Value.(map[string]any)
	if m1["tag"] != "S1" || m1["env"] != "ONE" || m1["str"] != "[object Object]" || m1["hasOwn"] != true {
		t.Fatalf("sess1 shared-registry isolation/proxy mismatch: %#v", m1)
	}
	m2 := r2.Value.(map[string]any)
	if m2["tag"] != "S2" || m2["env"] != "TWO" || m2["defined"] != "defined-val" ||
		!strings.Contains(m2["secretErr"].(string), "reserved secret") ||
		!strings.Contains(m2["secretValErr"].(string), "registered secret") {
		t.Fatalf("sess2 shared-registry/defineProperty/secret mismatch: %#v", m2)
	}

	// Reusing state1 across a fresh VM generation via ApplyOptions.WindowState preserves cd() and process.env!
	gen2Res, err := runBootstrappedCodingScript(t, ApplyOptions{
		WorkDir:     wsDir,
		WindowState: state1,
	}, `({ tag: (await fs.read("tag.txt")).content, env: process.env.SESS })`, nil)
	if err != nil || gen2Res.Status != mode.StatusCompleted {
		t.Fatalf("gen2 WindowState reuse failed: err=%v resErr=%+v", err, gen2Res.Error)
	}
	mg2 := gen2Res.Value.(map[string]any)
	if mg2["tag"] != "S1" || mg2["env"] != "ONE" {
		t.Fatalf("gen2 did not preserve WindowState: %#v", mg2)
	}
}
