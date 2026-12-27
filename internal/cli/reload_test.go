package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestRunLocalReloadExample(t *testing.T) {
	root := t.TempDir()
	script := filepath.Join("..", "..", "examples", "reload.js")
	run := func(wantExit int) string {
		t.Helper()
		app, stdout, stderr := newTestApp("", emptyEnv)
		app.WorkDir = root
		if code := app.Run([]string{"run", "--preset", "coding", "--workdir", root, "--confine-workdir", "--modules-dir", root, script}); code != wantExit {
			t.Fatalf("exit=%d, stdout=%s stderr=%s", code, stdout, stderr)
		}
		return stdout.String()
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(run(ExitOK)), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"cached": 2.0, "sum": 5.0, "failed": true, "retained": true, "fixed": 6.0, "original": 2.0}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("example returned %v, want %v", got, want)
	}
	run(ExitRuntimeError) // never overwrite an existing analyzer.js
	if data, err := os.ReadFile(filepath.Join(root, "analyzer.js")); err != nil || !strings.Contains(string(data), "rows[0] * rows[1]") {
		t.Fatalf("unexpected final module: %q, %v", data, err)
	}
}

func TestRunModulesDirRespectsReadGuardWithoutCoding(t *testing.T) {
	root := t.TempDir()
	for name, content := range map[string]string{
		".doro.json": `{"guardrails":{"protected_paths":["blocked.js"]}}`,
		"blocked.js": `throw Error("protected module executed")`,
		"safe.js":    `module.exports = { value: 7 }`,
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	app, stdout, stderr := newTestApp(`
		const old = require("safe")
		const fresh = require.reload("safe")
		let refused = false
		try { require("blocked") } catch(e) { refused = String(e).includes("access denied") }
		refused && !require.available().includes("blocked") && old !== fresh && fresh.value === 7
	`, emptyEnv)
	app.WorkDir = root
	code := app.Run([]string{"run", "--workdir", root, "--preset", "readonly", "--trust-mode=false", "--modules-dir", root, "-"})
	if code != ExitOK || strings.TrimSpace(stdout.String()) != "true" {
		t.Fatalf("exit=%d, stdout=%s stderr=%s", code, stdout, stderr)
	}
}
