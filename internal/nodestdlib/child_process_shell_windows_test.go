//go:build windows

package nodestdlib_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/nodestdlib"
	"github.com/klarkxy/doro/internal/pathguard"
)

func TestChildProcessWindowsShellVerbatimCmdLine(t *testing.T) {
	dir := t.TempDir()
	spaceDir := filepath.Join(dir, "dir with spaces")
	if err := os.MkdirAll(spaceDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	scriptPath := filepath.Join(spaceDir, "echo args.cmd")
	scriptBody := "@echo off\r\necho [%~1] [%~2]\r\n"
	if err := os.WriteFile(scriptPath, []byte(scriptBody), 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	guard, err := pathguard.NewPathGuard([]string{dir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}
	sess, _ := newTestSession(t, nodestdlib.Options{
		HostCaps: hostcap.HostCaps{FS: hostcap.FSRead, Exec: true},
		Guard:    guard,
		Approval: &approval.Engine{Mode: approval.ModeYOLO},
	})

	quotedCmd := `"` + scriptPath + `" "arg one" "arg two"`

	val := evalJS(t, nil, sess, `
		const cp = require("child_process");
		const { promisify } = require("util");
		const execAsync = promisify(cp.exec);

		const quotedArgOut = cp.execSync('echo "hello world"', { encoding: "utf8" }).trim();
		const syncOut = cp.execSync(`+jsonQuote(quotedCmd)+`, { encoding: "utf8" }).trim();
		const execRes = await execAsync(`+jsonQuote(quotedCmd)+`, { encoding: "utf8" });

		const spawnOut = await new Promise((resolve, reject) => {
			const child = cp.spawn(`+jsonQuote(`"`+scriptPath+`"`)+`, ['"arg one"', '"arg two"'], { shell: true });
			let stdout = "";
			let stderr = "";
			child.stdout.on("data", (chunk) => { stdout += String(chunk); });
			child.stderr.on("data", (chunk) => { stderr += String(chunk); });
			child.on("error", reject);
			child.on("close", (code) => {
				if (code !== 0) {
					reject(new Error("spawn exit " + code + ": " + stderr));
					return;
				}
				resolve(stdout.trim());
			});
		});

		return {
			quotedArgOut,
			syncOut,
			execOut: String(execRes.stdout || "").trim(),
			spawnOut,
		};
	`).(map[string]any)

	if got := strings.TrimSpace(val["quotedArgOut"].(string)); got != `"hello world"` {
		t.Fatalf("execSync quoted arg: got %q, want %q", got, `"hello world"`)
	}
	const wantScriptOut = `[arg one] [arg two]`
	for _, field := range []string{"syncOut", "execOut", "spawnOut"} {
		if got := strings.TrimSpace(val[field].(string)); got != wantScriptOut {
			t.Fatalf("%s with quoted path containing spaces: got %q, want %q", field, got, wantScriptOut)
		}
	}
}
