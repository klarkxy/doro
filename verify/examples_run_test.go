package verify

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

type exampleWorkspace struct {
	bin string
	dir string
	env []string
}

// Copy just the advertised examples. A script that needs a file from the
// checkout or an installed doro must fail here.
func newExampleWorkspace(t *testing.T, scenes ...string) exampleWorkspace {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "example workspace")
	for _, scene := range scenes {
		dst := filepath.Join(dir, "examples", scene)
		src := filepath.Join(verifyRepoRoot(t), "examples", scene)
		if err := os.CopyFS(dst, os.DirFS(src)); err != nil {
			t.Fatal(err)
		}
	}
	// Only the build needs the host PATH. Children must use the supplied binary.
	bin := buildSharedDoroBinary(t)
	emptyPath := t.TempDir()
	// The shared helper redirects HOME, USERPROFILE and XDG_CONFIG_HOME.
	// Windows also uses APPDATA for os.UserConfigDir.
	config := t.TempDir()
	return exampleWorkspace{
		bin: bin,
		dir: dir,
		env: isolatedEnv(t, "APPDATA="+config, "LOCALAPPDATA="+config, "PATH="+emptyPath),
	}
}

func (ws exampleWorkspace) run(t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	out, stderr, exit, err := runDoroCmd(ctx, ws.bin, ws.env, ws.dir, "", append([]string{"run"}, args...)...)
	if err != nil || ctx.Err() != nil {
		t.Fatalf("doro run %q: %v (context %v), stderr=%s", args, err, ctx.Err(), stderr)
	}
	return out, stderr, exit
}

func (ws exampleWorkspace) check(t *testing.T, want string, args ...string) {
	t.Helper()
	out, stderr, exit := ws.run(t, args...)
	if exit != 0 {
		t.Fatalf("doro run %q: exit %d, stdout=%s stderr=%s", args, exit, out, stderr)
	}
	checkExampleJSON(t, out, want)
}

func checkExampleJSON(t *testing.T, got, want string) {
	t.Helper()
	var actual, expected any
	if err := json.Unmarshal([]byte(got), &actual); err != nil {
		t.Fatalf("invalid example output %q: %v", got, err)
	}
	if err := json.Unmarshal([]byte(want), &expected); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(actual, expected) {
		t.Fatalf("example output %s, want %s", got, want)
	}
}

func (ws exampleWorkspace) reject(t *testing.T, code int, message string, args ...string) {
	t.Helper()
	out, stderr, exit := ws.run(t, args...)
	if exit != code || out != "" || !strings.Contains(stderr, message) {
		t.Fatalf("doro run %q: exit %d, stdout=%q stderr=%q, want exit %d with %q", args, exit, out, stderr, code, message)
	}
}

func TestExamplesBasic(t *testing.T) {
	ws := newExampleWorkspace(t, "basic")
	const pure = "--trust-mode=false"
	const timings = "@examples/basic/timings.json"
	const slow = "examples/basic/slow.js"
	const report = "examples/basic/report.js"
	const modules = "examples/basic/modules"

	ws.check(t, `{"averageMs":25,"samples":4}`, pure, "examples/basic/average.js")
	ws.check(t, `[35,41]`, pure, "--inputs", timings, slow)
	ws.check(t, `[9,20]`, pure, "--inputs", `{"ms":[4,9,20],"limit":9}`, slow)
	ws.reject(t, 2, "--inputs", pure, "--inputs", "[]", slow)
	ws.reject(t, 1, "expected numeric ms array and limit", pure, "--inputs", "{}", slow)

	ws.check(t, `{"medianMs":26.5}`, "--preset", "readonly", "--modules-dir", modules, "--inputs", timings, report)
	ws.check(t, `{"medianMs":9}`, "--preset", "readonly", "--modules-dir", modules, "--inputs", `{"ms":[20,9,4]}`, report)
	out, stderr, exit := ws.run(t, "--preset", "readonly", "--inputs", timings, report)
	if exit != 1 || out != "" || !strings.Contains(stderr, "module not found") || strings.Contains(stderr, "latency") {
		t.Fatalf("missing module must be reported without its private name: exit=%d stdout=%q stderr=%q", exit, out, stderr)
	}
	ws.reject(t, 1, "non-empty", "--preset", "readonly", "--modules-dir", modules, "--inputs", `{"ms":[]}`, report)
}
