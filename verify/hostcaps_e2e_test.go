package verify

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func hostCapsIsolatedEnv(t *testing.T, extra ...string) []string {
	t.Helper()
	cfgDir := t.TempDir()
	base := append([]string{"APPDATA=" + cfgDir, "LOCALAPPDATA=" + cfgDir}, extra...)
	return isolatedEnv(t, base...)
}

// capTestName keeps subtest names free of ':' and ',' because t.TempDir embeds
// the name and --workdir splits on commas.
func capTestName(capArg string) string {
	return strings.NewReplacer(":", "_", ",", "+").Replace(capArg)
}

func TestHostCapsE2E_NineCanonicalMatrix(t *testing.T) {
	bin := buildSharedDoroBinary(t)

	type matrixCase struct {
		capArg         string
		wantShowCaps   []string
		wantModules    []string // excluding "session"
		wantDoctorCaps int
		wantDoctorVis  int
		hasFS          bool
		hasFSWrite     bool
		hasWorkspace   bool
		hasExec        bool
		hasEnv         bool
		forbidReadOnly bool
	}

	cases := []matrixCase{
		{
			capArg:         "none",
			wantShowCaps:   []string{},
			wantModules:    []string{},
			wantDoctorCaps: 0,
			wantDoctorVis:  0,
		},
		{
			capArg:         "env",
			wantShowCaps:   []string{"env"},
			wantModules:    []string{"process"},
			wantDoctorCaps: 1,
			wantDoctorVis:  1,
			hasEnv:         true,
		},
		{
			capArg:         "exec",
			wantShowCaps:   []string{"exec", "env"},
			wantModules:    []string{"$", "exec", "process", "workspace"},
			wantDoctorCaps: 2,
			wantDoctorVis:  4,
			hasWorkspace:   true,
			hasExec:        true,
			hasEnv:         true,
			forbidReadOnly: true,
		},
		{
			capArg:         "fs:read",
			wantShowCaps:   []string{"fs:read"},
			wantModules:    []string{"fs", "workspace"},
			wantDoctorCaps: 1,
			wantDoctorVis:  2,
			hasFS:          true,
			hasWorkspace:   true,
		},
		{
			capArg:         "fs:read,env",
			wantShowCaps:   []string{"fs:read", "env"},
			wantModules:    []string{"fs", "process", "workspace"},
			wantDoctorCaps: 2,
			wantDoctorVis:  3,
			hasFS:          true,
			hasWorkspace:   true,
			hasEnv:         true,
		},
		{
			capArg:         "fs:read,exec",
			wantShowCaps:   []string{"fs:read", "exec", "env"},
			wantModules:    []string{"$", "exec", "fs", "process", "workspace"},
			wantDoctorCaps: 3,
			wantDoctorVis:  5,
			hasFS:          true,
			hasWorkspace:   true,
			hasExec:        true,
			hasEnv:         true,
			forbidReadOnly: true,
		},
		{
			capArg:         "fs",
			wantShowCaps:   []string{"fs"},
			wantModules:    []string{"fs", "workspace"},
			wantDoctorCaps: 1,
			wantDoctorVis:  2,
			hasFS:          true,
			hasFSWrite:     true,
			hasWorkspace:   true,
		},
		{
			capArg:         "fs,env",
			wantShowCaps:   []string{"fs", "env"},
			wantModules:    []string{"fs", "process", "workspace"},
			wantDoctorCaps: 2,
			wantDoctorVis:  3,
			hasFS:          true,
			hasFSWrite:     true,
			hasWorkspace:   true,
			hasEnv:         true,
		},
		{
			capArg:         "fs,exec",
			wantShowCaps:   []string{"fs", "exec", "env"},
			wantModules:    []string{"$", "exec", "fs", "process", "workspace"},
			wantDoctorCaps: 3,
			wantDoctorVis:  5,
			hasFS:          true,
			hasFSWrite:     true,
			hasWorkspace:   true,
			hasExec:        true,
			hasEnv:         true,
			forbidReadOnly: true,
		},
	}

	for _, tc := range cases {
		t.Run(capTestName(tc.capArg), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()

			ws := t.TempDir()
			if err := os.WriteFile(filepath.Join(ws, "hello.txt"), []byte("hello-matrix\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			env := hostCapsIsolatedEnv(t)

			// 1. Verify --show-config canonical normalization.
			showOut, showErr, showExit, err := runDoroCmd(ctx, bin, env, ws, "",
				"mcp", "--cap", tc.capArg, "--workdir", ".", "--confine-workdir", "--no-archive", "--show-config")
			if err != nil || showExit != 0 {
				t.Fatalf("mcp --show-config exit=%d err=%v stderr=%q", showExit, err, showErr)
			}
			var cfgMap map[string]any
			if err := json.Unmarshal([]byte(showOut), &cfgMap); err != nil {
				t.Fatalf("unmarshal --show-config: %v\nraw=%s", err, showOut)
			}
			if _, hasLegacy := cfgMap["presets"]; hasLegacy {
				t.Fatalf("--show-config must not emit legacy presets key: %s", showOut)
			}
			rawCaps, ok := cfgMap["host_caps"].([]any)
			if !ok {
				t.Fatalf("--show-config host_caps not array: %#v", cfgMap["host_caps"])
			}
			gotCaps := make([]string, 0, len(rawCaps))
			for _, item := range rawCaps {
				gotCaps = append(gotCaps, fmt.Sprint(item))
			}
			if !slices.Equal(gotCaps, tc.wantShowCaps) {
				t.Fatalf("--show-config host_caps = %v, want %v", gotCaps, tc.wantShowCaps)
			}

			// 2. Verify doro doctor consistency for this capability combo.
			docOut, docErr, docExit, err := runDoroCmd(ctx, bin, env, ws, "",
				"doctor", "--workdir", ".", "--cap", tc.capArg, "--no-archive")
			if err != nil || docExit != 0 {
				t.Fatalf("doctor --cap %s exit=%d err=%v stdout=%q stderr=%q", tc.capArg, docExit, err, docOut, docErr)
			}
			if tc.wantDoctorCaps == 0 {
				if !strings.Contains(docOut, "SKIP  capabilities") {
					t.Fatalf("doctor --cap none expected SKIP capabilities, got:\n%s", docOut)
				}
			} else {
				wantCapLine := fmt.Sprintf("host_caps=%d", tc.wantDoctorCaps)
				wantVisLine := fmt.Sprintf("%d module names visible", tc.wantDoctorVis)
				if !strings.Contains(docOut, "PASS  capabilities") || !strings.Contains(docOut, wantCapLine) {
					t.Fatalf("doctor --cap %s missing %q:\n%s", tc.capArg, wantCapLine, docOut)
				}
				if !strings.Contains(docOut, "PASS  visibility") || !strings.Contains(docOut, wantVisLine) {
					t.Fatalf("doctor --cap %s missing %q:\n%s", tc.capArg, wantVisLine, docOut)
				}
				if !strings.Contains(docOut, "PASS  summary") {
					t.Fatalf("doctor --cap %s missing PASS summary:\n%s", tc.capArg, docOut)
				}
			}
			if tc.forbidReadOnly {
				lowerDoc := strings.ToLower(docOut)
				if strings.Contains(lowerDoc, "read-only") || strings.Contains(lowerDoc, "readonly mode") {
					t.Fatalf("doctor --cap %s must not describe exec-enabled window as read-only:\n%s", tc.capArg, docOut)
				}
			}

			// 3. Verify live MCP stdio window exports, globals, help(), and migration errors.
			proc := startRealMCPSubprocess(t, ctx, bin, env, ws,
				"mcp", "--cap", tc.capArg, "--workdir", ".", "--confine-workdir", "--no-archive")
			defer func() {
				if err := proc.CloseGracefully(5 * time.Second); err != nil {
					t.Errorf("close mcp: %v", err)
				}
			}()

			list, err := proc.session.ListTools(ctx, nil)
			if err != nil || len(list.Tools) != 1 || list.Tools[0].Name != "run_code" {
				t.Fatalf("tools/list: %+v err=%v", list, err)
			}
			if tc.forbidReadOnly {
				for _, surface := range []string{list.Tools[0].Description, proc.session.InitializeResult().Instructions} {
					lower := strings.ToLower(surface)
					if strings.Contains(lower, "read-only") || strings.Contains(lower, "readonly mode") {
						t.Fatalf("MCP metadata for %s wrongly claims read-only:\n%s", tc.capArg, surface)
					}
				}
			}

			probeCode := `
const avail = require.available().filter(m => m !== "session").sort();
const safeErr = fn => { try { fn(); return ""; } catch (e) { return String(e && e.message || e); } };

const hasFS = avail.includes("fs");
const hasWS = avail.includes("workspace");
const hasExec = avail.includes("exec");
const hasDollar = avail.includes("$");
const hasProc = avail.includes("process");

const shortcuts = {
  noFSGlobal: typeof globalThis.fs === "undefined",
  noGlobGlobal: typeof globalThis.glob === "undefined",
  noWorkspaceGlobal: typeof globalThis.workspace === "undefined",
  cd: hasWS ? (globalThis.cd === require("workspace").cd) : (typeof globalThis.cd === "undefined"),
  pwd: hasWS ? (globalThis.pwd === require("workspace").pwd) : (typeof globalThis.pwd === "undefined"),
  exec: hasExec ? (globalThis.exec === require("exec")) : (typeof globalThis.exec === "undefined"),
  dollar: hasDollar ? (globalThis.$ === require("$")) : (typeof globalThis.$ === "undefined"),
  process: hasProc && (globalThis.process === require("process")),
};

const fsKeys = hasFS ? Object.keys(require("fs")).sort() : [];
const wsKeys = hasWS ? Object.keys(require("workspace")).sort() : [];

let readOK = false;
if (hasFS) {
  const txt = await require("node:fs/promises").readFile("hello.txt", "utf8");
  readOK = txt.trim() === "hello-matrix";
}
let writeOK = false;
let writeErr = "";
if (hasFS) {
  try {
    await require("node:fs/promises").writeFile("written.txt", "ok");
    writeOK = (await require("node:fs/promises").readFile("written.txt", "utf8")) === "ok";
  } catch (e) {
    writeErr = String(e && (e.code || e.message) || e);
  }
}
let execOK = false;
if (hasExec) {
  const r = await exec.run(inputs.bin, ["version"]);
  execOK = r.exitCode === 0 && r.stdout.includes("doro");
}
let envOK = false;
const initialEnvCount = Object.keys(process.env || {}).length;
if (hasProc) {
  process.env.MATRIX_PROBE = "yes";
  envOK = process.env.MATRIX_PROBE === "yes";
}

return {
  avail,
  shortcuts,
  fsKeys,
  wsKeys,
  readOK,
  writeOK,
  writeErr,
  execOK,
  envOK,
  initialEnvCount,
  helpText: help(),
  helpFS: hasFS ? help("fs") : "",
  helpProcessEnv: help("process.env"),
  reqCodingErr: safeErr(() => require("coding")),
  reqReadOnlyErr: safeErr(() => require("readonly")),
};
`
			reply, err := proc.session.CallTool(ctx, &mcp.CallToolParams{
				Name: "run_code",
				Arguments: map[string]any{
					"session": "matrix-win",
					"code":    probeCode,
					"inputs":  map[string]any{"bin": bin},
				},
			})
			if err != nil {
				t.Fatalf("run_code failed: %v", err)
			}
			out := decodeMCPOutput(t, reply)
			if reply.IsError || out.Status != "completed" || !out.HasResult {
				t.Fatalf("run_code %s failed: isError=%v out=%+v", tc.capArg, reply.IsError, out)
			}
			res, ok := out.Result.(map[string]any)
			if !ok {
				t.Fatalf("unexpected result type: %#v", out.Result)
			}

			gotAvail := toStringSlice(t, res["avail"])
			for _, wantMod := range tc.wantModules {
				if !slices.Contains(gotAvail, wantMod) {
					t.Fatalf("require.available() = %v, missing expected host module %q", gotAvail, wantMod)
				}
			}
			for _, hostMod := range []string{"$", "exec", "fs", "workspace"} {
				wantPresent := slices.Contains(tc.wantModules, hostMod)
				if slices.Contains(gotAvail, hostMod) != wantPresent {
					t.Fatalf("require.available() host module %q presence = %v, want %v (avail=%v)", hostMod, slices.Contains(gotAvail, hostMod), wantPresent, gotAvail)
				}
			}
			shortcuts, ok := res["shortcuts"].(map[string]any)
			if !ok {
				t.Fatalf("shortcuts missing or wrong type for %s: %#v", tc.capArg, res["shortcuts"])
			}
			wantShortcutKeys := []string{"noFSGlobal", "noGlobGlobal", "noWorkspaceGlobal", "cd", "pwd", "exec", "dollar", "process"}
			if len(shortcuts) != len(wantShortcutKeys) {
				t.Fatalf("shortcuts key count = %d, want %d (%v): %v", len(shortcuts), len(wantShortcutKeys), wantShortcutKeys, shortcuts)
			}
			for _, k := range wantShortcutKeys {
				v, exists := shortcuts[k]
				if !exists || v != true {
					t.Fatalf("shortcut %q identity/absence check failed for %s: %v", k, tc.capArg, shortcuts)
				}
			}

			gotFSKeys := toStringSlice(t, res["fsKeys"])
			if tc.hasFS {
				for _, wantKey := range []string{"promises", "readFileSync", "statSync", "globSync"} {
					if !slices.Contains(gotFSKeys, wantKey) {
						t.Fatalf("node:fs exports missing %q: %v", wantKey, gotFSKeys)
					}
				}
			} else if len(gotFSKeys) != 0 {
				t.Fatalf("fs exports should be empty when !hasFS, got %v", gotFSKeys)
			}

			gotWSKeys := toStringSlice(t, res["wsKeys"])
			var wantWSKeys []string
			if tc.hasWorkspace {
				wantWSKeys = []string{"cd", "pwd"}
			}
			if !slices.Equal(gotWSKeys, wantWSKeys) {
				t.Fatalf("workspace exports = %v, want %v", gotWSKeys, wantWSKeys)
			}

			if res["readOK"] != tc.hasFS {
				t.Fatalf("readOK=%v want %v", res["readOK"], tc.hasFS)
			}
			if res["writeOK"] != tc.hasFSWrite {
				t.Fatalf("writeOK=%v want %v (writeErr=%v)", res["writeOK"], tc.hasFSWrite, res["writeErr"])
			}
			if tc.hasFS && !tc.hasFSWrite && res["writeErr"] != "EROFS" {
				t.Fatalf("readonly writeFile expected EROFS, got %v", res["writeErr"])
			}
			if res["execOK"] != tc.hasExec {
				t.Fatalf("execOK=%v want %v", res["execOK"], tc.hasExec)
			}
			if tc.hasEnv && res["envOK"] != true {
				t.Fatalf("envOK=%v want true", res["envOK"])
			}
			if !tc.hasEnv && res["initialEnvCount"] != float64(0) {
				t.Fatalf("initialEnvCount=%v want 0 when !hasEnv", res["initialEnvCount"])
			}

			helpText, _ := res["helpText"].(string)
			gotHelpModules := extractHelpModuleNames(t, helpText)
			for _, hostMod := range []string{"$", "exec", "fs", "workspace"} {
				wantPresent := slices.Contains(tc.wantModules, hostMod)
				if slices.Contains(gotHelpModules, hostMod) != wantPresent {
					t.Fatalf("help() Modules host module %q presence = %v, want %v\nfull help():\n%s", hostMod, slices.Contains(gotHelpModules, hostMod), wantPresent, helpText)
				}
			}
			if tc.forbidReadOnly {
				helpFS, _ := res["helpFS"].(string)
				for _, text := range []string{helpText, helpFS} {
					lower := strings.ToLower(text)
					if strings.Contains(lower, "read-only") || strings.Contains(lower, "readonly mode") ||
						strings.Contains(lower, "read-only filesystem capability set") {
						t.Fatalf("help output for %s wrongly claims read-only:\n%s", tc.capArg, text)
					}
				}
			}

			if !tc.hasEnv {
				helpProcEnv, _ := res["helpProcessEnv"].(string)
				if !strings.Contains(helpProcEnv, "--cap env") {
					t.Fatalf("help(\"process.env\") for %s missing --cap env hint: %q", tc.capArg, helpProcEnv)
				}
			}

			for _, legacy := range []struct{ key, name string }{
				{"reqCodingErr", "coding"},
				{"reqReadOnlyErr", "readonly"},
			} {
				msg, _ := res[legacy.key].(string)
				if !strings.Contains(msg, `require("node:fs/promises")`) || !strings.Contains(msg, `require("workspace")`) {
					t.Fatalf("require(%q) for %s missing migration guidance: %q", legacy.name, tc.capArg, msg)
				}
			}
		})
	}
}

func TestHostCapsE2E_CrossModeReadOnlyScriptReuse(t *testing.T) {
	bin := buildSharedDoroBinary(t)
	ws := t.TempDir()
	sub := filepath.Join(ws, "sub")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "items.txt"), []byte("alpha-1\nbeta-2\nalpha-3\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Single unmodified script using standard Node FS + doro/grep + workspace.
	scriptSrc := `
const fsp = require("node:fs/promises");
const fs = require("node:fs");
const { grep } = require("doro/grep");
const workspace = require("workspace");
const orig = workspace.pwd();
workspace.cd("sub");
const text = (await fsp.readFile("items.txt", "utf8")).trim();
const listed = (await fsp.readdir(".")).sort();
const hits = (await grep("alpha")).matches.map(m => m.line).sort((a, b) => a - b);
const globbed = fs.globSync("*.txt").sort();
const info = await fsp.stat("items.txt");
workspace.cd("..");
return {
  lines: text.split(/\r?\n/),
  listed,
  hits,
  globbed,
  size: info.size,
  restored: workspace.pwd() === orig,
};
`
	scriptPath := filepath.Join(ws, "reuse_readonly.js")
	if err := os.WriteFile(scriptPath, []byte(scriptSrc), 0o600); err != nil {
		t.Fatal(err)
	}

	want := map[string]any{
		"lines":    []any{"alpha-1", "beta-2", "alpha-3"},
		"listed":   []any{"items.txt"},
		"hits":     []any{float64(1), float64(3)},
		"globbed":  []any{"items.txt"},
		"size":     float64(len("alpha-1\nbeta-2\nalpha-3\n")),
		"restored": true,
	}

	env := hostCapsIsolatedEnv(t)
	for _, capArg := range []string{"fs:read", "fs", "fs,exec"} {
		t.Run("run/"+capTestName(capArg), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			out, stderr, exit, err := runDoroCmd(ctx, bin, env, ws, "",
				"run", "--cap", capArg, "--workdir", ".", "--confine-workdir", "--json", scriptPath)
			if err != nil || exit != 0 {
				t.Fatalf("doro run --cap %s exit=%d err=%v stdout=%q stderr=%q", capArg, exit, err, out, stderr)
			}
			var receipt struct {
				Status string `json:"status"`
				Result any    `json:"result"`
			}
			if err := json.Unmarshal([]byte(out), &receipt); err != nil {
				t.Fatalf("unmarshal run --json: %v\nraw=%s", err, out)
			}
			if receipt.Status != "completed" || !reflect.DeepEqual(receipt.Result, want) {
				t.Fatalf("run --cap %s got %#v, want %#v", capArg, receipt.Result, want)
			}
		})

		t.Run("mcp/"+capTestName(capArg), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			proc := startRealMCPSubprocess(t, ctx, bin, env, ws,
				"mcp", "--cap", capArg, "--workdir", ".", "--confine-workdir", "--no-archive")
			defer func() {
				if err := proc.CloseGracefully(5 * time.Second); err != nil {
					t.Errorf("close mcp: %v", err)
				}
			}()
			reply, err := proc.session.CallTool(ctx, &mcp.CallToolParams{
				Name:      "run_code",
				Arguments: map[string]any{"code": scriptSrc},
			})
			if err != nil {
				t.Fatalf("mcp call failed: %v", err)
			}
			out := decodeMCPOutput(t, reply)
			if reply.IsError || out.Status != "completed" || !reflect.DeepEqual(out.Result, want) {
				t.Fatalf("mcp --cap %s got %#v, want %#v", capArg, out.Result, want)
			}
		})
	}
}

func TestHostCapsE2E_RunCapNoneEnvConcurrencyAndSessionSave(t *testing.T) {
	bin := buildSharedDoroBinary(t)
	env := hostCapsIsolatedEnv(t)

	t.Run("run_cap_none_argv_stdin_exit_streaming_json", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		ws := t.TempDir()

		// 1. argv + stdin + process.env empty + --json
		scriptJSON := filepath.Join(ws, "check_json.js")
		if err := os.WriteFile(scriptJSON, []byte(`
console.log("stream-json-log");
const text = await process.stdin.text();
return {
  argv: process.argv.slice(2),
  stdin: text.trim(),
  envCount: Object.keys(process.env || {}).length,
  hasFS: typeof globalThis.fs,
  hasExec: typeof globalThis.exec,
};
`), 0o600); err != nil {
			t.Fatal(err)
		}
		out, stderr, exit, err := runDoroCmd(ctx, bin, env, ws, "piped-stdin-body\n",
			"run", "--cap", "none", "--json", scriptJSON, "argA", "argB")
		if err != nil || exit != 0 {
			t.Fatalf("run --cap none --json exit=%d err=%v stderr=%q", exit, err, stderr)
		}
		var receipt struct {
			Status string         `json:"status"`
			Result map[string]any `json:"result"`
			Logs   []struct {
				Message string `json:"message"`
			} `json:"logs"`
		}
		if err := json.Unmarshal([]byte(out), &receipt); err != nil {
			t.Fatalf("unmarshal json: %v\nraw=%s", err, out)
		}
		if receipt.Status != "completed" ||
			!reflect.DeepEqual(receipt.Result["argv"], []any{"argA", "argB"}) ||
			receipt.Result["stdin"] != "piped-stdin-body" ||
			receipt.Result["envCount"] != float64(0) ||
			receipt.Result["hasFS"] != "undefined" ||
			receipt.Result["hasExec"] != "undefined" {
			t.Fatalf("unexpected run --cap none --json result: %+v", receipt)
		}
		if len(receipt.Logs) != 1 || receipt.Logs[0].Message != "stream-json-log" {
			t.Fatalf("expected console log in --json receipt: %+v", receipt.Logs)
		}

		// 2. process.exit(7) custom exit code under --cap none
		scriptExit := filepath.Join(ws, "check_exit.js")
		if err := os.WriteFile(scriptExit, []byte(`
console.error("about-to-exit");
process.exit(7);
`), 0o600); err != nil {
			t.Fatal(err)
		}
		_, exitStderr, code, err := runDoroCmd(ctx, bin, env, ws, "", "run", "--cap", "none", scriptExit)
		if err != nil || code != 7 || !strings.Contains(exitStderr, "about-to-exit") {
			t.Fatalf("process.exit(7): exit=%d err=%v stderr=%q", code, err, exitStderr)
		}

		// 3. Live streaming console output BEFORE process exit under --cap none.
		scriptStream := filepath.Join(ws, "check_stream.js")
		if err := os.WriteFile(scriptStream, []byte(`
console.log("LIVE_BEFORE_STDIN");
const release = (await process.stdin.text()).trim();
console.log("LIVE_AFTER_" + release);
`), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(ctx, bin, "run", "--cap", "none", scriptStream)
		cmd.Dir = ws
		cmd.Env = env
		stdinPipe, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		stdoutPipe, err := cmd.StdoutPipe()
		if err != nil {
			_ = stdinPipe.Close()
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			_ = stdinPipe.Close()
			_ = stdoutPipe.Close()
			t.Fatal(err)
		}
		waited := false
		defer func() {
			_ = stdinPipe.Close()
			_ = stdoutPipe.Close()
			if !waited {
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
				_ = cmd.Wait()
			}
		}()
		reader := bufio.NewReader(stdoutPipe)
		lineCh := make(chan string, 1)
		errCh := make(chan error, 1)
		go func() {
			line, err := reader.ReadString('\n')
			if err != nil {
				errCh <- err
				return
			}
			lineCh <- strings.TrimSpace(line)
		}()
		select {
		case firstLine := <-lineCh:
			if firstLine != "LIVE_BEFORE_STDIN" {
				t.Fatalf("expected LIVE_BEFORE_STDIN before stdin EOF, got %q", firstLine)
			}
		case rerr := <-errCh:
			t.Fatalf("failed reading live stream line: %v", rerr)
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for live console.log before script completion (output was buffered)")
		}
		// Release the script by writing to stdin and closing it.
		if _, err := stdinPipe.Write([]byte("GO\n")); err != nil {
			t.Fatal(err)
		}
		_ = stdinPipe.Close()
		secondLine, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read second streamed line: %v", err)
		}
		if strings.TrimSpace(secondLine) != "LIVE_AFTER_GO" {
			t.Fatalf("second streamed line = %q, want LIVE_AFTER_GO", secondLine)
		}
		waited = true
		if err := cmd.Wait(); err != nil {
			t.Fatalf("streaming run exit: %v", err)
		}
	})

	t.Run("single_command_env_concurrency_safety", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
		defer cancel()
		ws := t.TempDir()

		// Child script prints its CONC_MARKER and CONC_DROP presence using doro run --cap env.
		// Avoid *_TOKEN naming so #412 dev-credential classification does not treat the test fixture as a secret.
		childScript := filepath.Join(ws, "echo_env.js")
		if err := os.WriteFile(childScript, []byte(`
({ token: process.env.CONC_MARKER ?? null, cleared: !("CONC_DROP" in process.env) })
`), 0o600); err != nil {
			t.Fatal(err)
		}

		parentScript := filepath.Join(ws, "parent_conc.js")
		if err := os.WriteFile(parentScript, []byte(`
process.env.CONC_MARKER = "baseline";
process.env.CONC_DROP = "keep-in-parent";
const bin = inputs.bin;
const child = inputs.child;

const jobs = [];
for (let i = 0; i < 4; i++) {
  const expected = "dollar-" + i;
  jobs.push((async () => {
    const out = await $`+"`${bin} run --cap env --json ${child}`"+`
      .env({ CONC_MARKER: expected, CONC_DROP: null })
      .json();
    return { kind: "dollar", expected, got: out.result };
  })());
}
for (let i = 0; i < 4; i++) {
  const expected = "exec-" + i;
  jobs.push((async () => {
    const res = await exec.run(bin, ["run", "--cap", "env", "--json", child], {
      env: { CONC_MARKER: expected, CONC_DROP: null },
    });
    const parsed = JSON.parse(res.stdout);
    return { kind: "exec", expected, got: parsed.result };
  })());
}
const results = await Promise.all(jobs);
return {
  results,
  parentToken: process.env.CONC_MARKER,
  parentDrop: process.env.CONC_DROP,
};
`), 0o600); err != nil {
			t.Fatal(err)
		}

		inputsJSON, err := json.Marshal(map[string]string{"bin": bin, "child": childScript})
		if err != nil {
			t.Fatal(err)
		}
		out, stderr, exit, err := runDoroCmd(ctx, bin, env, ws, "",
			"run", "--cap", "fs,exec", "--workdir", ".", "--json", "--inputs", string(inputsJSON), parentScript)
		if err != nil || exit != 0 {
			t.Fatalf("concurrency script exit=%d err=%v stderr=%q", exit, err, stderr)
		}
		var receipt struct {
			Status string `json:"status"`
			Result struct {
				Results []struct {
					Kind     string `json:"kind"`
					Expected string `json:"expected"`
					Got      struct {
						Token   string `json:"token"`
						Cleared bool   `json:"cleared"`
					} `json:"got"`
				} `json:"results"`
				ParentToken string `json:"parentToken"`
				ParentDrop  string `json:"parentDrop"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(out), &receipt); err != nil {
			t.Fatalf("unmarshal concurrency receipt: %v\nraw=%s", err, out)
		}
		if receipt.Status != "completed" || len(receipt.Result.Results) != 8 {
			t.Fatalf("unexpected concurrency receipt: %+v", receipt)
		}
		for _, r := range receipt.Result.Results {
			if r.Got.Token != r.Expected || !r.Got.Cleared {
				t.Fatalf("concurrent .env cross-talk or unset failure: %+v", r)
			}
		}
		if receipt.Result.ParentToken != "baseline" || receipt.Result.ParentDrop != "keep-in-parent" {
			t.Fatalf("per-command env mutated window process.env: %+v", receipt.Result)
		}
	})

	t.Run("fs_without_exec_session_save", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()

		// 1. --cap fs (NO exec): session.save MUST succeed.
		wsFS := t.TempDir()
		stdinFS := "const savedVal = 42;\nawait session.save(\"exported.js\");\ntypeof globalThis.exec;\n"
		outFS, errFS, exitFS, err := runDoroCmd(ctx, bin, env, wsFS, stdinFS,
			"repl", "--cap", "fs", "--workdir", ".", "--confine-workdir")
		if err != nil || exitFS != 0 {
			t.Fatalf("repl --cap fs exit=%d err=%v stdout=%q stderr=%q", exitFS, err, outFS, errFS)
		}
		exportedBytes, err := os.ReadFile(filepath.Join(wsFS, "exported.js"))
		if err != nil {
			t.Fatalf("expected session.save to write exported.js under --cap fs: %v (stdout=%q stderr=%q)", err, outFS, errFS)
		}
		if !strings.Contains(string(exportedBytes), "const savedVal = 42;") {
			t.Fatalf("exported.js missing session code: %q", string(exportedBytes))
		}
		if !strings.Contains(outFS, "undefined") {
			t.Fatalf("expected typeof globalThis.exec === undefined under --cap fs, stdout=%q", outFS)
		}

		// 2. --cap fs:read and --cap exec: session.save MUST NOT be mounted (typeof === "undefined") and MUST NOT write.
		for _, capArg := range []string{"fs:read", "exec"} {
			wsDeny := t.TempDir()
			stdinDeny := "console.log(JSON.stringify({ saveType: typeof session.save }))\nexit(0)\n"
			outD, errD, exitD, err := runDoroCmd(ctx, bin, env, wsDeny, stdinDeny,
				"repl", "--cap", capArg, "--workdir", ".", "--confine-workdir")
			if err != nil || exitD != 0 {
				t.Fatalf("repl --cap %s exit=%d err=%v stderr=%q", capArg, exitD, err, errD)
			}
			var probe struct {
				SaveType string `json:"saveType"`
			}
			found := false
			for _, line := range strings.Split(outD, "\n") {
				trimmed := strings.TrimSpace(line)
				if strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") {
					if err := json.Unmarshal([]byte(trimmed), &probe); err == nil {
						found = true
						break
					}
				}
			}
			if !found || probe.SaveType != "undefined" {
				t.Fatalf("repl --cap %s expected typeof session.save === undefined, got found=%v probe=%+v stdout=%q stderr=%q",
					capArg, found, probe, outD, errD)
			}
			if _, statErr := os.Stat(filepath.Join(wsDeny, "blocked.js")); !errors.Is(statErr, fs.ErrNotExist) {
				t.Fatalf("repl --cap %s unexpectedly created blocked.js", capArg)
			}
		}
	})
}

func TestHostCapsE2E_LegacyPresetMigrationErrors(t *testing.T) {
	bin := buildSharedDoroBinary(t)
	env := hostCapsIsolatedEnv(t)
	ws := t.TempDir()
	dummyScript := filepath.Join(ws, "noop.js")
	if err := os.WriteFile(dummyScript, []byte("1+1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	// 1. CLI --preset flag rejected across all entrypoints with exit 2 and migration hints.
	cliCases := []struct {
		name         string
		args         []string
		wantHint     string
		requireEmpty bool // stdout must be empty (critical for stdio protocols mcp/acp)
	}{
		{"run_coding", []string{"run", "--preset", "coding", dummyScript}, "--cap fs,exec", true},
		{"run_readonly", []string{"run", "--preset", "readonly", dummyScript}, "--cap fs:read", true},
		{"repl_coding", []string{"repl", "--preset", "coding"}, "--cap fs,exec", true},
		{"prompt_readonly", []string{"-p", "hi", "--preset", "readonly"}, "--cap fs:read", true},
		{"mcp_coding", []string{"mcp", "--preset", "coding"}, "--cap fs,exec", true},
		{"acp_coding", []string{"acp", "--preset", "coding"}, "--cap fs,exec", true},
		{"doctor_readonly", []string{"doctor", "--preset", "readonly"}, "--cap fs:read", true},
	}
	for _, tc := range cliCases {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, exit, err := runDoroCmd(ctx, bin, env, ws, "", tc.args...)
			if err != nil {
				t.Fatalf("run %v: %v", tc.args, err)
			}
			if exit != 2 {
				t.Fatalf("%v exit=%d want 2 (stdout=%q stderr=%q)", tc.args, exit, stdout, stderr)
			}
			if tc.requireEmpty && stdout != "" {
				t.Fatalf("%v must emit zero stdout on exit 2, got %q", tc.args, stdout)
			}
			if !strings.Contains(stderr, tc.wantHint) {
				t.Fatalf("%v stderr missing migration hint %q: %q", tc.args, tc.wantHint, stderr)
			}
		})
	}

	// 2. JSON configs with legacy "presets" field rejected with exit 2 and "host_caps" guidance.
	legacyMCPCfg := filepath.Join(t.TempDir(), "legacy-mcp.json")
	if err := os.WriteFile(legacyMCPCfg, []byte(`{"presets":["coding"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	legacyHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(legacyHome, ".doro"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyHome, ".doro", "config.json"), []byte(`{"presets":["readonly"]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		env  []string
		args []string
	}{
		{"mcp_config_presets", env, []string{"mcp", "--config", legacyMCPCfg}},
		{"run_user_config_presets", append(slices.Clone(env), "HOME="+legacyHome, "USERPROFILE="+legacyHome), []string{"run", dummyScript}},
		{"doctor_mcp_config_presets", env, []string{"doctor", "--mcp-config", legacyMCPCfg, "--no-archive"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, exit, err := runDoroCmd(ctx, bin, tc.env, ws, "", tc.args...)
			if err != nil {
				t.Fatalf("run %v: %v", tc.args, err)
			}
			if tc.name == "doctor_mcp_config_presets" {
				if exit != 1 || stderr != "" || !strings.Contains(stdout, "FAIL  mcp config") {
					t.Fatalf("%v expected exit 1 with FAIL  mcp config and empty stderr, got exit=%d out=%q err=%q", tc.args, exit, stdout, stderr)
				}
				return
			}
			if exit != 2 || stdout != "" || !strings.Contains(stderr, "host_caps") {
				t.Fatalf("%v expected exit 2 with host_caps hint & empty stdout, got exit=%d out=%q err=%q", tc.args, exit, stdout, stderr)
			}
		})
	}

	// 3. Workspace .doro.json containing "presets" is rejected.
	wsPoison := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsPoison, ".doro.json"), []byte(`{"presets":["coding"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, exit, err := runDoroCmd(ctx, bin, env, wsPoison, "", "mcp", "--workdir", ".", "--no-archive")
	if err != nil {
		t.Fatal(err)
	}
	if exit != 2 || stdout != "" || !strings.Contains(stderr, "presets") {
		t.Fatalf("workspace .doro.json presets: exit=%d stdout=%q stderr=%q", exit, stdout, stderr)
	}
}

func TestHostCapsE2E_OfficialPluginAndMCPExampleSmoke(t *testing.T) {
	bin := buildSharedDoroBinary(t)
	root := verifyRepoRoot(t)
	env := hostCapsIsolatedEnv(t)

	// 1. Official integrations/doro-plugin/mcp.json: real stdio run_code + doro doctor.
	t.Run("doro-plugin/mcp.json", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
		defer cancel()

		pluginArgs := modeServerArgs(t, filepath.Join(root, "integrations", "doro-plugin", "mcp.json"), "mode")
		ws := t.TempDir()
		launchArgs := append(slices.Clone(pluginArgs), "--workdir", ".", "--confine-workdir", "--no-archive")

		proc := startRealMCPSubprocess(t, ctx, bin, env, ws, launchArgs...)
		reply, err := proc.session.CallTool(ctx, &mcp.CallToolParams{
			Name: "run_code",
			Arguments: map[string]any{
				"session": "plugin-smoke",
				"inputs":  map[string]any{"bin": bin},
				"code": `
const fsp = require("node:fs/promises");
await fsp.writeFile("smoke.txt", "plugin-ok");
const content = await fsp.readFile("smoke.txt", "utf8");
const ver = (await exec.run(inputs.bin, ["version"])).stdout.trim();
process.env.PLUGIN_SMOKE = "1";
return { content, wd: pwd(), hasDoro: ver.includes("doro"), env: process.env.PLUGIN_SMOKE };
`,
			},
		})
		if err != nil {
			t.Fatalf("plugin mcp run_code: %v", err)
		}
		out := decodeMCPOutput(t, reply)
		if reply.IsError || out.Status != "completed" || !out.HasResult {
			t.Fatalf("plugin mcp run_code failed: %+v", out)
		}
		res, _ := out.Result.(map[string]any)
		if res["content"] != "plugin-ok" || res["hasDoro"] != true || res["env"] != "1" {
			t.Fatalf("unexpected plugin smoke result: %+v", res)
		}
		if err := proc.CloseGracefully(5 * time.Second); err != nil {
			t.Fatalf("close plugin mcp: %v", err)
		}
		assertPureJSONRPCStdout(t, proc.rawStdout.Bytes(), "doro-plugin/mcp.json")

		// Verify doro doctor passes with the plugin's capability flags.
		capIdx := slices.Index(pluginArgs, "--cap")
		if capIdx < 0 || capIdx+1 >= len(pluginArgs) {
			t.Fatalf("plugin mcp.json missing --cap flag: %v", pluginArgs)
		}
		docOut, docErr, docExit, err := runDoroCmd(ctx, bin, env, ws, "",
			"doctor", "--workdir", ".", "--cap", pluginArgs[capIdx+1], "--no-archive")
		if err != nil || docExit != 0 {
			t.Fatalf("doctor for plugin args exit=%d err=%v stdout=%q stderr=%q", docExit, err, docOut, docErr)
		}
		for _, want := range []string{"PASS  capabilities", "host_caps=3", "5 module names visible", "PASS  mcp run_code", "PASS  mcp reuse"} {
			if !strings.Contains(docOut, want) {
				t.Fatalf("doctor output missing %q:\n%s", want, docOut)
			}
		}
	})

	// 2. Official integrations/doro.mcp.example.json: real doro doctor --mcp-config + doro mcp --config stdio smoke.
	t.Run("doro.mcp.example.json", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
		defer cancel()

		raw, err := os.ReadFile(filepath.Join(root, "integrations", "doro.mcp.example.json"))
		if err != nil {
			t.Fatal(err)
		}
		primaryWS := t.TempDir()
		secondaryWS := t.TempDir()
		archiveDir := filepath.Join(t.TempDir(), "sessions")

		// Prepare workspace fixtures matching the template's guardrails.
		if err := os.MkdirAll(filepath.Join(primaryWS, "secrets"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(primaryWS, "secrets", "token.txt"), []byte("top-secret\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(primaryWS, "deploy", "prod"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(primaryWS, "deploy", "prod", "cfg.yaml"), []byte("env: prod\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(secondaryWS, "other.txt"), []byte("secondary-ok\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Parse and update only the 3 example placeholder paths via JSON marshaling
		// so TMPDIR values containing quotes or backslashes remain valid JSON.
		var cfgDoc map[string]any
		if err := json.Unmarshal(raw, &cfgDoc); err != nil {
			t.Fatalf("unmarshal doro.mcp.example.json: %v", err)
		}
		cfgDoc["workdirs"] = []string{primaryWS, secondaryWS}
		archMap, ok := cfgDoc["archive"].(map[string]any)
		if !ok {
			t.Fatalf("doro.mcp.example.json missing archive object: %#v", cfgDoc["archive"])
		}
		archMap["dir"] = archiveDir
		rendered, err := json.MarshalIndent(cfgDoc, "", "  ")
		if err != nil {
			t.Fatalf("marshal updated example config: %v", err)
		}
		cfgPath := filepath.Join(t.TempDir(), "doro.mcp.json")
		if err := os.WriteFile(cfgPath, rendered, 0o600); err != nil {
			t.Fatal(err)
		}

		// 2a. doro doctor --mcp-config validates the official example config.
		docOut, docErr, docExit, err := runDoroCmd(ctx, bin, env, primaryWS, "",
			"doctor", "--mcp-config", cfgPath)
		if err != nil || docExit != 0 {
			t.Fatalf("doctor --mcp-config example exit=%d err=%v stdout=%q stderr=%q", docExit, err, docOut, docErr)
		}
		for _, want := range []string{"PASS  capabilities", "host_caps=3", "5 module names visible", "PASS  storage", "PASS  mcp run_code", "PASS  mcp reuse"} {
			if !strings.Contains(docOut, want) {
				t.Fatalf("doctor --mcp-config missing %q:\n%s", want, docOut)
			}
		}

		// 2b. doro mcp --config launches real stdio server and enforces host_caps + guardrails.
		proc := startRealMCPSubprocess(t, ctx, bin, env, primaryWS, "mcp", "--config", cfgPath)
		reply, err := proc.session.CallTool(ctx, &mcp.CallToolParams{
			Name: "run_code",
			Arguments: map[string]any{
				"session": "example-smoke",
				"inputs":  map[string]any{"bin": bin},
				"code": `
const fsp = require("node:fs/promises");
const tryErr = async fn => { try { await fn(); return ""; } catch (e) { return String(e && e.message || e); } };
await fsp.writeFile("ok.txt", "example-ok");
const okText = await fsp.readFile("ok.txt", "utf8");
const prodRead = (await fsp.readFile("deploy/prod/cfg.yaml", "utf8")).trim();
const secretReadErr = await tryErr(() => fsp.readFile("secrets/token.txt", "utf8"));
const prodWriteErr = await tryErr(() => fsp.writeFile("deploy/prod/cfg.yaml", "mutated"));
const ver = (await exec.run(inputs.bin, ["version"])).stdout.trim();
return { okText, prodRead, secretReadErr, prodWriteErr, hasDoro: ver.includes("doro") };
`,
			},
		})
		if err != nil {
			t.Fatalf("example mcp run_code: %v", err)
		}
		out := decodeMCPOutput(t, reply)
		if reply.IsError || out.Status != "completed" || !out.HasResult {
			t.Fatalf("example mcp run_code failed: %+v", out)
		}
		res, _ := out.Result.(map[string]any)
		secretReadErr, _ := res["secretReadErr"].(string)
		prodWriteErr, _ := res["prodWriteErr"].(string)
		if res["okText"] != "example-ok" || res["prodRead"] != "env: prod" || res["hasDoro"] != true {
			t.Fatalf("unexpected example config smoke result: %+v", res)
		}
		if !strings.Contains(secretReadErr, "custom:protected-path:secrets/**") {
			t.Fatalf("expected custom:protected-path:secrets/** error, got %q", secretReadErr)
		}
		if !strings.Contains(prodWriteErr, "custom:protected-write:deploy/prod/**") {
			t.Fatalf("expected custom:protected-write:deploy/prod/** error, got %q", prodWriteErr)
		}
		afterBytes, err := os.ReadFile(filepath.Join(primaryWS, "deploy", "prod", "cfg.yaml"))
		if err != nil || string(afterBytes) != "env: prod\n" {
			t.Fatalf("blocked write mutated deploy/prod/cfg.yaml: err=%v content=%q", err, string(afterBytes))
		}
		if err := proc.CloseGracefully(5 * time.Second); err != nil {
			t.Fatalf("close example mcp: %v", err)
		}
		assertPureJSONRPCStdout(t, proc.rawStdout.Bytes(), "doro.mcp.example.json")
	})

	// 3. Verify documented session.status() contract across interactive (repl) and named MCP sessions.
	t.Run("session_status_contract_interactive_vs_mcp", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		ws := t.TempDir()

		// Interactive (repl): exposes host_caps, modules, trust_mode, state, vm_generation, cwd, no legacy presets.
		replOut, replErr, replExit, err := runDoroCmd(ctx, bin, env, ws,
			"console.log(JSON.stringify(session.status()))\nexit(0)\n",
			"repl", "--cap", "fs:read", "--workdir", ".")
		if err != nil || replExit != 0 {
			t.Fatalf("repl session.status() exit=%d err=%v stderr=%q stdout=%q", replExit, err, replErr, replOut)
		}
		var replStatus map[string]any
		for _, line := range strings.Split(replOut, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") {
				if err := json.Unmarshal([]byte(trimmed), &replStatus); err == nil {
					break
				}
			}
		}
		if replStatus == nil {
			t.Fatalf("could not locate interactive session.status() JSON in stdout: %q", replOut)
		}
		for _, key := range []string{"session_id", "state", "vm_generation", "turn_count", "cwd", "modules", "host_caps", "trust_mode"} {
			if _, ok := replStatus[key]; !ok {
				t.Fatalf("interactive session.status() missing %q: %+v", key, replStatus)
			}
		}
		if _, hasLegacy := replStatus["presets"]; hasLegacy {
			t.Fatalf("interactive session.status() must not expose legacy presets: %+v", replStatus)
		}

		// Named MCP session: exposes SessionStatusView fields (namespace, name, vm_id, has_archive, etc.);
		// module/capability introspection uses require.available().
		proc := startRealMCPSubprocess(t, ctx, bin, env, ws,
			"mcp", "--cap", "fs:read", "--workdir", ".", "--no-archive")
		defer func() {
			if err := proc.CloseGracefully(5 * time.Second); err != nil {
				t.Errorf("close mcp: %v", err)
			}
		}()
		reply, err := proc.session.CallTool(ctx, &mcp.CallToolParams{
			Name: "run_code",
			Arguments: map[string]any{
				"session": "status-check",
				"code":    `({ status: await session.status(), avail: require.available().sort() })`,
			},
		})
		if err != nil {
			t.Fatalf("mcp session.status(): %v", err)
		}
		out := decodeMCPOutput(t, reply)
		if reply.IsError || out.Status != "completed" {
			t.Fatalf("mcp session.status() failed: %+v", out)
		}
		resMap, _ := out.Result.(map[string]any)
		mcpStatus, _ := resMap["status"].(map[string]any)
		for _, key := range []string{"session_id", "namespace", "name", "state", "vm_generation", "turn_count", "cwd", "has_archive"} {
			if _, ok := mcpStatus[key]; !ok {
				t.Fatalf("named MCP session.status() missing %q: %+v", key, mcpStatus)
			}
		}
		if mcpStatus["name"] != "status-check" {
			t.Fatalf("named MCP session.status().name = %v, want status-check", mcpStatus["name"])
		}
		avail := toStringSlice(t, resMap["avail"])
		if !slices.Contains(avail, "fs") || !slices.Contains(avail, "workspace") {
			t.Fatalf("MCP require.available() missing fs/workspace: %v", avail)
		}
	})
}

func extractHelpModuleNames(t *testing.T, helpText string) []string {
	t.Helper()
	const header = "Modules (load with require(\"<name>\")):"
	idx := strings.Index(helpText, header)
	if idx < 0 {
		t.Fatalf("help() output missing %q header:\n%s", header, helpText)
	}
	rest := helpText[idx+len(header):]
	if end := strings.Index(rest, "\n\n"); end >= 0 {
		rest = rest[:end]
	}
	names := []string{}
	for _, line := range strings.Split(rest, "\n") {
		if !strings.HasPrefix(line, "  - ") {
			continue
		}
		entry := strings.TrimPrefix(line, "  - ")
		name, _, ok := strings.Cut(entry, " (")
		if !ok || name == "" || name == "session" {
			continue
		}
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func toStringSlice(t *testing.T, v any) []string {
	t.Helper()
	items, ok := v.([]any)
	if !ok {
		t.Fatalf("expected []any, got %T (%#v)", v, v)
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, fmt.Sprint(item))
	}
	return out
}
