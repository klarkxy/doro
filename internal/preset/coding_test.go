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

func buildCodingSessionWithOpts(t *testing.T, applyOpts ApplyOptions, modeOpts ...mode.Options) (*mode.Session, func()) {
	t.Helper()
	reg := DefaultRegistry()
	res, err := reg.Build(context.Background(), []string{CodingPresetName}, applyOpts, nil)
	if err != nil {
		t.Fatalf("Build coding preset: %v", err)
	}
	mo := mode.Options{
		Modules: res.Registry,
	}
	if len(modeOpts) > 0 {
		mo = modeOpts[0]
		mo.Modules = res.Registry
	}
	sess, err := mode.New(mo)
	if err != nil {
		_ = res.Close()
		t.Fatalf("mode.New: %v", err)
	}
	return sess, func() {
		_ = sess.Close()
		_ = res.Close()
	}
}

func buildCodingSession(t *testing.T, workDir string) (*mode.Session, func()) {
	t.Helper()
	return buildCodingSessionWithOpts(t, ApplyOptions{
		WorkDir:   workDir,
		TrustMode: true,
	})
}

func buildConfinedCodingSession(t *testing.T, workDirs ...string) (*mode.Session, func()) {
	t.Helper()
	return buildCodingSessionWithOpts(t, ApplyOptions{
		WorkDirs:       workDirs,
		ConfineWorkDir: true,
		TrustMode:      true,
	})
}

func TestCodingBootstrapUsesOnlyPresetSources(t *testing.T) {
	loader := mode.SourceLoaderFunc(func(p string) ([]byte, error) {
		t.Errorf("unexpected local source probe: %s", p)
		return nil, mode.ErrInvalidSpecifier
	})
	res, err := DefaultRegistry().Build(t.Context(), []string{CodingPresetName}, ApplyOptions{
		WorkDir: t.TempDir(), TrustMode: true,
	}, loader)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Close()
	sess, err := mode.New(mode.Options{Modules: res.Registry})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if err := BootstrapCodingSession(t.Context(), sess); err != nil {
		t.Fatal(err)
	}
	result, err := sess.Submit(t.Context(), mode.Request{Code: `
		for (const name of ["$", "process"]) {
			const source = require(name);
			if (source !== require(name + "/index") || source !== require(name + "/index.js")) {
				throw new Error("unexpected preset entry: " + name);
			}
			let denied = false;
			try { require(name + "/local"); } catch { denied = true; }
			if (!denied) throw new Error("unexpected local subpath: " + name);
		}
		typeof $ === "function" && typeof process.cwd === "function"
	`})
	if err != nil || result.Value != true {
		t.Fatalf("preset module entry points: %+v, %v", result, err)
	}
}

func TestCodingPresetRequiresTrustModeAndZeroModulesWithoutPreset(t *testing.T) {
	reg := DefaultRegistry()

	// 1. Refuses activation without --trust-mode.
	if _, err := reg.Build(context.Background(), []string{"coding"}, ApplyOptions{
		WorkDir:   t.TempDir(),
		TrustMode: false,
	}, nil); !errors.Is(err, ErrPresetRequiresTrustMode) {
		t.Fatalf("Build(coding, TrustMode:false) = %v, want ErrPresetRequiresTrustMode", err)
	}

	// Direct Apply without TrustMode also refuses (defense in depth).
	if err := NewCodingPreset().Apply(context.Background(), ApplyOptions{
		WorkDir:   t.TempDir(),
		TrustMode: false,
	}, mode.NewStaticRegistry(nil)); !errors.Is(err, ErrPresetRequiresTrustMode) {
		t.Fatalf("CodingPreset.Apply(TrustMode:false) = %v, want ErrPresetRequiresTrustMode", err)
	}

	// 2. Without --preset coding, require("fs"), require("exec"), require("coding") fail with capability not found.
	zeroRes, err := reg.Build(context.Background(), nil, ApplyOptions{TrustMode: true}, nil)
	if err != nil {
		t.Fatalf("Build(nil): %v", err)
	}
	defer zeroRes.Close()

	for _, modName := range []string{"fs", "exec", "coding"} {
		res, runErr := mode.Run(context.Background(), mode.Options{Modules: zeroRes.Registry}, mode.Request{
			Code: `require("` + modName + `")`,
		})
		if runErr == nil || res.Error == nil {
			t.Fatalf("require(%q) should fail without --preset coding, got res=%+v err=%v", modName, res, runErr)
		}
		if !strings.Contains(strings.ToLower(res.Error.Message), "capability not found") {
			t.Fatalf("require(%q) error = %q, want capability not found", modName, res.Error.Message)
		}
		if !errors.Is(runErr, mode.ErrCapabilityNotFound) || !errors.Is(runErr, mode.ErrModuleNotFound) {
			t.Fatalf("require(%q) error = %v, want ErrCapabilityNotFound and ErrModuleNotFound", modName, runErr)
		}
	}
}

func TestCodingPresetReadBatchFilterEditAndGoTest(t *testing.T) {
	wsDir := t.TempDir()

	// Seed a tiny Go module inside the workspace to test: read -> batch filter/grep -> edit -> run go test!
	files := map[string]string{
		"go.mod":  "module example.com/sample\n\ngo 1.21\n",
		"math.go": "package sample\n\n// TODO: fix addition bug\nfunc Add(a, b int) int {\n\treturn a - b\n}\n",
		"math_test.go": `package sample

import "testing"

func TestAdd(t *testing.T) {
	if got := Add(20, 22); got != 42 {
		t.Fatalf("Add(20, 22) = %d, want 42", got)
	}
}
`,
		"notes/todo.txt": "line1\nTODO: review\nline3\nline4\n",
		".git/HEAD":      "ref: refs/heads/main\n",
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

	sess, cleanup := buildCodingSession(t, wsDir)
	defer cleanup()

	ctx := context.Background()

	// 1. One-line file read + coding module equivalence.
	r1, err := sess.Submit(ctx, mode.Request{
		Code: `
			const fs = require("fs");
			const coding = require("coding");
			const first = await fs.read("go.mod");
			const sliced = await coding.fs.read("notes/todo.txt", { startLine: 2, endLine: 3 });
			const capped = await fs.read("notes/todo.txt", { maxBytes: 8 });
			({
				modLine: first.content.split("\n")[0],
				sliced: sliced.content.trim(),
				cappedTrunc: capped.truncated,
				cappedBytes: capped.bytes,
				workdir: coding.workdir,
			})
		`,
	})
	if err != nil {
		t.Fatalf("read turn failed: %v (res=%+v)", err, r1)
	}
	want1 := map[string]any{
		"modLine":     "module example.com/sample",
		"sliced":      "TODO: review\nline3",
		"cappedTrunc": true,
		"cappedBytes": int64(8),
		"workdir":     ".",
	}
	if !reflect.DeepEqual(r1.Value, want1) {
		t.Fatalf("read turn value = %#v, want %#v", r1.Value, want1)
	}

	// 2. Batch list (skips .git) + grep (plain & regex).
	r2, err := sess.Submit(ctx, mode.Request{
		Code: `
			const entries = await fs.list(".", { recursive: true });
			const paths = entries.map(e => e.path);
			const todos = await fs.grep("TODO");
			const funcs = await fs.grep("func\\s+Add", { regex: true });
			({
				hasGit: paths.some(p => p.startsWith(".git")),
				goFiles: paths.filter(p => p.endsWith(".go")).sort(),
				todoMode: todos.mode,
				todoTruncated: todos.truncated,
				todoCount: todos.matches.length,
				funcMatch: funcs.matches[0].path + ":" + funcs.matches[0].line,
			})
		`,
	})
	if err != nil {
		t.Fatalf("list/grep turn failed: %v (res=%+v)", err, r2)
	}
	want2 := map[string]any{
		"hasGit":        false,
		"goFiles":       []any{"math.go", "math_test.go"},
		"todoMode":      "content",
		"todoTruncated": false,
		"todoCount":     int64(2),
		"funcMatch":     "math.go:4",
	}
	if !reflect.DeepEqual(r2.Value, want2) {
		t.Fatalf("list/grep value = %#v, want %#v", r2.Value, want2)
	}

	// 3. Edit math.go, verify write/stat/remove, and run `go test ./...` via require("exec").
	r3, err := sess.Submit(ctx, mode.Request{
		Code: `
			const exec = require("exec");
			const before = await exec.run("go", ["test", "./..."]);
			const ed = await fs.edit("math.go", "return a - b", "return a + b");
			const after = await exec.run("go", ["test", "./..."]);
			await fs.write("tmp/scratch.txt", "hello world");
			const st1 = await fs.stat("tmp/scratch.txt");
			const rm = await fs.remove("tmp");
			const st2 = await fs.stat("tmp/scratch.txt");
			({
				beforeCode: before.exitCode,
				replacements: ed.replacements,
				afterCode: after.exitCode,
				afterPass: after.stdout.includes("ok"),
				existsBefore: st1.exists,
				removed: rm.removed,
				existsAfter: st2.exists,
			})
		`,
	})
	if err != nil {
		t.Fatalf("edit/test turn failed: %v (res=%+v)", err, r3)
	}
	m3, ok := r3.Value.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %#v", r3.Value)
	}
	if m3["beforeCode"] == int64(0) || m3["replacements"] != int64(1) || m3["afterCode"] != int64(0) ||
		m3["afterPass"] != true || m3["existsBefore"] != true || m3["removed"] != true || m3["existsAfter"] != false {
		t.Fatalf("edit/test mismatch: %#v", m3)
	}
}

func TestCodingPresetWorkspaceConfinementAndProtectedPaths(t *testing.T) {
	outerDir := t.TempDir()
	secretFile := filepath.Join(outerDir, "secret.txt")
	if err := os.WriteFile(secretFile, []byte("TOP-SECRET"), 0o600); err != nil {
		t.Fatalf("write secret.txt: %v", err)
	}

	wsDir := filepath.Join(outerDir, "workspace")
	if err := os.MkdirAll(filepath.Join(wsDir, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, ".git", "config"), []byte("[core]\n"), 0o600); err != nil {
		t.Fatalf("write .git/config: %v", err)
	}

	symlinkCreated := false
	if err := os.Symlink(secretFile, filepath.Join(wsDir, "escape-link.txt")); err == nil {
		symlinkCreated = true
	}

	sess, cleanup := buildConfinedCodingSession(t, wsDir)
	defer cleanup()
	ctx := context.Background()

	// Every escaping path MUST be rejected and NEVER leak outerDir or wsDir in error text.
	badCases := []string{
		`await require("fs").read("../secret.txt")`,
		`await require("fs").write("../pwn.txt", "x")`,
		`await require("fs").read("/etc/passwd")`,
		`await require("fs").read("C:\\Windows\\win.ini")`,
		`await require("fs").list("..")`,
		`await require("fs").remove(".")`,
		`await require("fs").remove(".git")`,
		`await require("fs").write(".git/evil", "x")`,
		`await require("exec").run("go", ["version"], { cwd: ".." })`,
	}
	if symlinkCreated {
		badCases = append(badCases,
			`await require("fs").read("escape-link.txt")`,
			`await require("fs").write("escape-link.txt", "overwrite")`,
		)
	}

	for _, code := range badCases {
		res, err := sess.Submit(ctx, mode.Request{Code: code})
		if err == nil || res.Error == nil {
			t.Fatalf("expected error for %s, got res=%+v", code, res)
		}
		if strings.Contains(res.Error.Message, outerDir) || strings.Contains(res.Error.Message, wsDir) {
			t.Fatalf("error for %s leaked host path: %q", code, res.Error.Message)
		}
	}

	// Verify secret.txt was not overwritten.
	gotSecret, _ := os.ReadFile(secretFile)
	if string(gotSecret) != "TOP-SECRET" {
		t.Fatalf("secret file was modified: %q", string(gotSecret))
	}
}

func TestCodingPresetExecTruncationNestingEnvAndTimeout(t *testing.T) {
	wsDir := t.TempDir()
	sess, cleanup := buildCodingSession(t, wsDir)
	defer cleanup()
	ctx := context.Background()

	// Use `go env` / a tiny `go run` helper inside workspace so the test is 100% portable across Windows & Linux.
	helperGo := `package main

import (
	"fmt"
	"os"
	"strings"
	"time"
)

func main() {
	switch os.Args[1] {
	case "env":
		fmt.Printf("NESTED=%s DEPTH=%s", os.Getenv("DORO_NESTED"), os.Getenv("DORO_NESTING_DEPTH"))
	case "big":
		fmt.Print(strings.Repeat("A", 5000))
		fmt.Fprint(os.Stderr, strings.Repeat("B", 5000))
	case "sleep":
		time.Sleep(5 * time.Second)
	}
}
`
	if err := os.WriteFile(filepath.Join(wsDir, "go.mod"), []byte("module example.com/helper\n\ngo 1.21\n"), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "main.go"), []byte(helperGo), 0o600); err != nil {
		t.Fatalf("write main.go: %v", err)
	}

	// Pre-build helper binary so execution is instant (no compile delay inside timeout test).
	binName := "helper"
	if runtime.GOOS == "windows" {
		binName = "helper.exe"
	}
	binPath := filepath.Join(wsDir, binName)

	rBuild, err := sess.Submit(ctx, mode.Request{
		Code: `await require("exec").run("go", ["build", "-o", ` + `"` + binName + `"` + `, "."])`,
	})
	if err != nil {
		t.Fatalf("build helper failed: %v (res=%+v)", err, rBuild)
	}
	if rBuild.Value.(map[string]any)["exitCode"] != int64(0) {
		t.Fatalf("helper build failed: %#v", rBuild.Value)
	}

	// 1. Child process inherits DORO_NESTED=1 & DORO_NESTING_DEPTH.
	rEnv, err := sess.Submit(ctx, mode.Request{
		Code: `await require("exec").run(inputs.bin, ["env"])`,
		Inputs: map[string]any{
			"bin": binPath,
		},
	})
	if err != nil {
		t.Fatalf("env exec failed: %v", err)
	}
	envOut := rEnv.Value.(map[string]any)["stdout"].(string)
	if !strings.Contains(envOut, "NESTED=1") || !strings.Contains(envOut, "DEPTH=") {
		t.Fatalf("child env missing recursion markers, got: %q", envOut)
	}

	// 2. Output truncation sets stdoutTruncated & stderrTruncated deterministically.
	rBig, err := sess.Submit(ctx, mode.Request{
		Code: `await require("exec").run(inputs.bin, ["big"], { maxOutputBytes: 128 })`,
		Inputs: map[string]any{
			"bin": binPath,
		},
	})
	if err != nil {
		t.Fatalf("big exec failed: %v", err)
	}
	bigMap := rBig.Value.(map[string]any)
	if bigMap["stdoutTruncated"] != true || bigMap["stderrTruncated"] != true {
		t.Fatalf("expected stdoutTruncated & stderrTruncated true, got: %#v", bigMap)
	}
	if len(bigMap["stdout"].(string)) != 128 || len(bigMap["stderr"].(string)) != 128 {
		t.Fatalf("expected 128-byte truncated streams, got stdout=%d stderr=%d",
			len(bigMap["stdout"].(string)), len(bigMap["stderr"].(string)))
	}

	// Each 5000-byte stream fits on its own. The combined return value
	// exceeds the host budget before JS can read either truncation flag.
	limited, closeLimited := buildCodingSessionWithOpts(t, ApplyOptions{WorkDir: wsDir, TrustMode: true},
		mode.Options{InputLimits: mode.InputLimits{MaxBytes: 8192}})
	defer closeLimited()
	combined, err := limited.Submit(ctx, mode.Request{
		Code:   `await require("exec").run(inputs.bin, ["big"], {maxOutputBytes: 5000})`,
		Inputs: map[string]any{"bin": binPath},
	})
	if err == nil || combined.Error == nil || !strings.Contains(combined.Error.Message, "exec.run return") ||
		!strings.Contains(combined.Error.Message, "8192") {
		t.Fatalf("expected the host to reject both streams together: %+v, %v", combined.Error, err)
	}

	// 3. Timeout kills child process cleanly and reports timedOut: true.
	rTO, err := sess.Submit(ctx, mode.Request{
		Code: `await require("exec").run(inputs.bin, ["sleep"], { timeoutMs: 120 })`,
		Inputs: map[string]any{
			"bin": binPath,
		},
	})
	if err != nil {
		t.Fatalf("timeout exec failed: %v", err)
	}
	toMap := rTO.Value.(map[string]any)
	if toMap["timedOut"] != true || toMap["exitCode"] != int64(-1) {
		t.Fatalf("expected timedOut:true & exitCode:-1, got: %#v", toMap)
	}
}

func TestCodingPresetEditValidationAndReplaceAll(t *testing.T) {
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, "dup.txt"), []byte("foo\nbar\nfoo\n"), 0o600); err != nil {
		t.Fatalf("write dup.txt: %v", err)
	}

	sess, cleanup := buildCodingSession(t, wsDir)
	defer cleanup()
	ctx := context.Background()

	// Not found fails clearly.
	if res, err := sess.Submit(ctx, mode.Request{Code: `await require("fs").edit("dup.txt", "missing", "x")`}); err == nil || !strings.Contains(res.Error.Message, "not found") {
		t.Fatalf("expected not-found error, got res=%+v err=%v", res, err)
	}

	// Ambiguous match fails clearly without replaceAll.
	if res, err := sess.Submit(ctx, mode.Request{Code: `await require("fs").edit("dup.txt", "foo", "baz")`}); err == nil || !strings.Contains(res.Error.Message, "matched 2 times") {
		t.Fatalf("expected ambiguous match error, got res=%+v err=%v", res, err)
	}

	// replaceAll: true replaces all occurrences.
	rAll, err := sess.Submit(ctx, mode.Request{
		Code: `
			const fs = require("fs");
			const ed = await fs.edit("dup.txt", "foo", "baz", { replaceAll: true });
			const rd = await fs.read("dup.txt");
			({ replacements: ed.replacements, content: rd.content })
		`,
	})
	if err != nil {
		t.Fatalf("edit replaceAll failed: %v", err)
	}
	want := map[string]any{
		"replacements": int64(2),
		"content":      "baz\nbar\nbaz\n",
	}
	if !reflect.DeepEqual(rAll.Value, want) {
		t.Fatalf("replaceAll result = %#v, want %#v", rAll.Value, want)
	}
}

func TestCodingPresetListAndGrepBlockEscapingDirLinksAndJunctions(t *testing.T) {
	outerDir := t.TempDir()
	outsideDir := filepath.Join(outerDir, "outside")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outsideDir, "leak.txt"), []byte("NEEDLE_OUTSIDE_SECRET\n"), 0o600); err != nil {
		t.Fatalf("write leak.txt: %v", err)
	}

	wsDir := filepath.Join(outerDir, "workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "inside.txt"), []byte("NEEDLE_INSIDE_OK\n"), 0o600); err != nil {
		t.Fatalf("write inside.txt: %v", err)
	}

	// Create an escaping directory link: NTFS junction (`mklink /J`) on Windows (no admin required)
	// and directory symlink on Unix.
	linkPath := filepath.Join(wsDir, "escape-dir")
	var linkErr error
	if runtime.GOOS == "windows" {
		cmd := exec.Command("cmd", "/C", "mklink", "/J", linkPath, outsideDir)
		out, err := cmd.CombinedOutput()
		if err != nil {
			linkErr = errors.New(string(out))
		}
	} else {
		linkErr = os.Symlink(outsideDir, linkPath)
	}
	if linkErr != nil {
		t.Skipf("could not create escaping dir link/junction on %s: %v", runtime.GOOS, linkErr)
	}

	sess, cleanup := buildConfinedCodingSession(t, wsDir)
	defer cleanup()
	ctx := context.Background()

	// Both recursive fs.list and fs.grep (including noIgnore: true) MUST skip the escaping junction/symlink dir!
	res, err := sess.Submit(ctx, mode.Request{
		Code: `
			const fs = require("fs");
			const listed = await fs.list(".", { recursive: true });
			const grepDefault = await fs.grep("NEEDLE_");
			const grepNoIgnore = await fs.grep("NEEDLE_", { noIgnore: true });
			({
				paths: listed.map(e => e.path),
				matchPaths: grepDefault.matches.map(m => m.path),
				matchTexts: grepDefault.matches.map(m => m.text),
				noIgnorePaths: grepNoIgnore.matches.map(m => m.path),
			})
		`,
	})
	if err != nil {
		t.Fatalf("list/grep with escaping junction failed: %v (res=%+v)", err, res)
	}
	want := map[string]any{
		"paths":         []any{"inside.txt"},
		"matchPaths":    []any{"inside.txt"},
		"matchTexts":    []any{"NEEDLE_INSIDE_OK"},
		"noIgnorePaths": []any{"inside.txt"},
	}
	if !reflect.DeepEqual(res.Value, want) {
		t.Fatalf("junction confinement breached! got %#v, want %#v", res.Value, want)
	}

	// Direct fs.read, fs.write, and fs.remove through the escaping junction MUST also be rejected without leaking outerDir.
	for _, code := range []string{
		`await require("fs").read("escape-dir/leak.txt")`,
		`await require("fs").write("escape-dir/pwn.txt", "evil")`,
		`await require("fs").remove("escape-dir")`,
	} {
		if rBad, err := sess.Submit(ctx, mode.Request{Code: code}); err == nil || rBad.Error == nil {
			t.Fatalf("expected error for %s through escaping dir junction", code)
		} else if strings.Contains(rBad.Error.Message, outerDir) {
			t.Fatalf("error for %s leaked host path: %q", code, rBad.Error.Message)
		}
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "pwn.txt")); !os.IsNotExist(err) {
		t.Fatalf("escaping junction write created file outside workspace!")
	}
}
