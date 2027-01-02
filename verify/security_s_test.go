package verify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/cli"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/mode"
	"github.com/klarkxy/doro/verify/evidence"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	secNotSandboxNote = "v0.1 boundary: $/exec child subprocesses are NOT an OS sandbox (process isolation #5/#7 is post-v0.1); PathGuard & SecretScrubber provide application-level guardrails and env/output redaction."
)

func secEmptyEnv(string) string { return "" }

func secMapEnv(m map[string]string) func(string) string {
	return func(k string) string {
		for ek, ev := range m {
			if strings.EqualFold(ek, k) {
				return ev
			}
		}
		return ""
	}
}

func secNewApp(stdin string, env func(string) string) (*cli.App, *bytes.Buffer, *bytes.Buffer) {
	var stdout, stderr bytes.Buffer
	app := cli.NewApp("v0.1.0-verify", strings.NewReader(stdin), &stdout, &stderr)
	if env == nil {
		env = secEmptyEnv
	}
	app.Getenv = env
	return app, &stdout, &stderr
}

type secSyncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *secSyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *secSyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func secMustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// secBuildHelperExe compiles a small standalone Go helper executable into outDir
// so S06/S07/S08/S10 can verify real subprocess argv, cwd, env, and output behavior
// cross-platform without touching shell wrappers or repo files.
func secBuildHelperExe(t *testing.T, outDir, baseName string) string {
	t.Helper()
	srcDir := t.TempDir()
	const helperSrc = `package main

import (
	"encoding/json"
	"fmt"
	"os"
)

func main() {
	if len(os.Args) < 2 {
		os.Exit(2)
	}
	switch os.Args[1] {
	case "args":
		b, _ := json.Marshal(os.Args[2:])
		fmt.Print(string(b))
	case "pwd":
		wd, err := os.Getwd()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Print(wd)
	case "env":
		for i, k := range os.Args[2:] {
			if i > 0 {
				fmt.Print("|")
			}
			fmt.Printf("%s=%s", k, os.Getenv(k))
		}
	case "echo":
		if len(os.Args) > 2 {
			fmt.Print(os.Args[2])
		}
		if len(os.Args) > 3 {
			fmt.Fprint(os.Stderr, os.Args[3])
		}
	case "fail-with":
		if len(os.Args) > 2 {
			fmt.Fprint(os.Stderr, os.Args[2])
		}
		os.Exit(3)
	default:
		os.Exit(2)
	}
}
`
	secMustWriteFile(t, filepath.Join(srcDir, "go.mod"), "module example.com/sechelper\n\ngo 1.21\n")
	secMustWriteFile(t, filepath.Join(srcDir, "main.go"), helperSrc)

	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatalf("mkdir helper outDir %s: %v", outDir, err)
	}
	exeName := baseName
	if runtime.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(exeName), ".exe") {
		exeName += ".exe"
	}
	binPath := filepath.Join(outDir, exeName)
	cmd := exec.Command("go", "build", "-o", binPath, ".")
	cmd.Dir = srcDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build sec helper (%s): %v\n%s", binPath, err, string(out))
	}
	return binPath
}

func secBuildCodingSession(t *testing.T, opts hostcap.ApplyOptions) (*mode.Session, func()) {
	t.Helper()
	br, err := hostcap.Build(context.Background(), hostcap.FullLocal(), opts, nil)
	if err != nil {
		t.Fatalf("hostcap.Build(FullLocal): %v", err)
	}
	sess, err := mode.New(mode.Options{Modules: br.Registry})
	if err != nil {
		_ = br.Close()
		t.Fatalf("mode.New: %v", err)
	}
	for _, js := range br.BootstrapScripts {
		if err := sess.Bootstrap(context.Background(), js); err != nil {
			_ = sess.Close()
			_ = br.Close()
			t.Fatalf("Bootstrap: %v", err)
		}
	}
	return sess, func() {
		_ = sess.Close()
		_ = br.Close()
	}
}

func secRunShowConfig(t *testing.T, wsDir string, args []string) cli.EffectiveConfig {
	t.Helper()
	app, stdout, stderr := secNewApp("", secEmptyEnv)
	app.WorkDir = wsDir
	code := app.Run(args)
	if code != 0 {
		t.Fatalf("Run(%v) exit=%d stderr=%q", args, code, stderr.String())
	}
	var eff cli.EffectiveConfig
	if err := json.Unmarshal(stdout.Bytes(), &eff); err != nil {
		t.Fatalf("unmarshal EffectiveConfig for %v: %v\nraw=%s", args, err, stdout.String())
	}
	return eff
}

// TestVerify_S01 verifies entry default capabilities and --trust-mode=false
// enforcement / pure-JS degradation across doro, repl, run, -p, acp, and mcp.
func TestVerify_S01(t *testing.T) {
	guardCanonicalEvidence(t, "S01", evidence.LayerL0, 0, "hostcap+cli", "Entrypoint capability defaults and trust-mode boundaries")
	wsDir := t.TempDir()
	const synthKey = "doro-synth-secret-s01-999"
	envWithKey := secMapEnv(map[string]string{
		"DORO_API_KEY": synthKey,
		"HOME":         t.TempDir(),
	})

	// 1. Entry default capabilities via --show-config.
	for _, tc := range []struct {
		name         string
		args         []string
		wantHostCaps []string
		wantMods     []string
	}{
		{"doro", []string{"--show-config"}, []string{"fs", "exec", "env"}, []string{"exec", "workspace"}},
		{"repl", []string{"repl", "--show-config"}, []string{"fs", "exec", "env"}, []string{"exec", "workspace"}},
		{"run", []string{"run", "--show-config"}, []string{"fs", "exec", "env"}, []string{"exec", "workspace"}},
		{"prompt", []string{"-p", "hi", "--show-config"}, []string{}, []string{}},
		{"acp", []string{"acp", "--show-config"}, []string{}, []string{}},
		{"mcp", []string{"mcp", "--show-config"}, []string{}, []string{}},
	} {
		eff := secRunShowConfig(t, wsDir, tc.args)
		if !reflect.DeepEqual(eff.HostCaps, tc.wantHostCaps) {
			t.Fatalf("%s default host_caps = %v, want %v", tc.name, eff.HostCaps, tc.wantHostCaps)
		}
		if !reflect.DeepEqual(eff.RegisteredModules, tc.wantMods) {
			t.Fatalf("%s default modules = %v, want %v", tc.name, eff.RegisteredModules, tc.wantMods)
		}
	}

	// 2. --trust-mode=false refuses Agent (with model), -p, acp, mcp, and explicit trusted capabilities.
	scriptPath := filepath.Join(wsDir, "pure.js")
	secMustWriteFile(t, scriptPath, `({ sum: 20 + 22, dollar: typeof globalThis.$, fsErr: (() => { try { require("fs"); return "ok"; } catch (e) { return String(e.message || e); } })() })`)

	refusals := []struct {
		name       string
		args       []string
		env        func(string) string
		zeroStdout bool
	}{
		{"doro_with_model", []string{"--trust-mode=false"}, envWithKey, false},
		{"prompt", []string{"-p", "hi", "--trust-mode=false"}, envWithKey, false},
		{"acp", []string{"acp", "--trust-mode=false"}, envWithKey, true},
		{"mcp", []string{"mcp", "--trust-mode=false"}, secEmptyEnv, true},
		{"run_cap_fs_exec", []string{"run", "--cap", "fs,exec", "--trust-mode=false", scriptPath}, secEmptyEnv, false},
		{"doro_no_model_cap_fs_exec", []string{"--cap", "fs,exec", "--trust-mode=false", "--no-setup"}, secEmptyEnv, false},
	}
	for _, tc := range refusals {
		app, stdout, stderr := secNewApp("", tc.env)
		app.WorkDir = wsDir
		code := app.Run(tc.args)
		if code != 2 {
			t.Fatalf("refusal %s: exit=%d want 2 (stderr=%q)", tc.name, code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "--trust-mode") {
			t.Fatalf("refusal %s missing --trust-mode explanation: %q", tc.name, stderr.String())
		}
		if tc.zeroStdout && stdout.Len() != 0 {
			t.Fatalf("refusal %s wrote %d bytes to stdout: %q", tc.name, stdout.Len(), stdout.String())
		}
		if strings.Contains(stderr.String(), synthKey) || strings.Contains(stdout.String(), synthKey) {
			t.Fatalf("refusal %s leaked synthetic key", tc.name)
		}
	}

	// 3. Pure no-model doro, repl, and run degrade cleanly to zero-module pure JS under --trust-mode=false.
	appDoro, outDoro, errDoro := secNewApp("10 + 32\ntypeof $\n(() => { try { require('fs'); return 'BAD'; } catch (e) { return 'NO_FS'; } })()\n", secEmptyEnv)
	appDoro.WorkDir = wsDir
	if code := appDoro.Run([]string{"--trust-mode=false", "--no-setup"}); code != 0 {
		t.Fatalf("pure doro --trust-mode=false exit=%d stderr=%q", code, errDoro.String())
	}
	if !strings.Contains(outDoro.String(), "42") || !strings.Contains(outDoro.String(), "'undefined'") || !strings.Contains(outDoro.String(), "'NO_FS'") {
		t.Fatalf("pure doro --trust-mode=false unexpected output: %q", outDoro.String())
	}

	appRepl, outRepl, errRepl := secNewApp("6 * 7\ntypeof $\n", secEmptyEnv)
	appRepl.WorkDir = wsDir
	if code := appRepl.Run([]string{"repl", "--trust-mode=false"}); code != 0 {
		t.Fatalf("repl --trust-mode=false exit=%d stderr=%q", code, errRepl.String())
	}
	if !strings.Contains(outRepl.String(), "42") || !strings.Contains(outRepl.String(), "'undefined'") {
		t.Fatalf("repl --trust-mode=false unexpected output: %q", outRepl.String())
	}

	appRun, outRun, errRun := secNewApp("", secEmptyEnv)
	appRun.WorkDir = wsDir
	if code := appRun.Run([]string{"run", "--trust-mode=false", "--json", scriptPath}); code != 0 {
		t.Fatalf("run --trust-mode=false exit=%d stderr=%q", code, errRun.String())
	}
	if !strings.Contains(outRun.String(), `"sum":42`) || !strings.Contains(outRun.String(), `"dollar":"undefined"`) || !strings.Contains(strings.ToLower(outRun.String()), "capability not found") {
		t.Fatalf("run --trust-mode=false unexpected output: %q", outRun.String())
	}

	evidence.Default().Record(evidence.Record{
		ID:           "S01",
		Layer:        evidence.LayerL0,
		Status:       evidence.StatusPass,
		Env:          evidence.EnvSnapshot{Entry: "cli"},
		Expected:     "doro/repl/run default to fs,exec; -p/acp/mcp default to zero modules; --trust-mode=false refuses Agent/-p/acp/mcp/trust-requiring caps (exit 2, zero stdout for acp/mcp) while pure no-model doro/repl/run degrade to zero-module pure JS.",
		Actual:       "All 6 entry capability defaults, 6 trust-mode=false refusals, and 3 pure-JS zero-module degradations verified.",
		SideEffects:  []string{secNotSandboxNote},
		ReproCommand: "go test -race -count=1 ./verify -run TestVerify_S01",
	})
}

// TestVerify_S02 verifies explicit --cap fs,exec / fs:read, invalid capability rejection,
// --modules-dir read-only virtual CJS, and --mcp-server mounting & redaction.
func TestVerify_S02(t *testing.T) {
	guardCanonicalEvidence(t, "S02", evidence.LayerL0, 0, "hostcap", "Read-only fs:read blocks write/exec operations and keeps read/grep/glob working")
	wsDir := t.TempDir()
	secMustWriteFile(t, filepath.Join(wsDir, "data.txt"), "readonly-ok\n")

	// 1. Explicit --cap fs,exec (write+read+exec) vs --cap fs:read (read-only, works with --trust-mode=false).
	codingScript := filepath.Join(wsDir, "coding_check.js")
	secMustWriteFile(t, codingScript, `
		const fsp = require("node:fs/promises");
		await fsp.writeFile("out.txt", "written");
		const rd = await fsp.readFile("out.txt", "utf8");
		({ rd, hasExec: typeof exec.run, hasDollar: typeof $ })
	`)
	appCoding, outCoding, errCoding := secNewApp("", secEmptyEnv)
	appCoding.WorkDir = wsDir
	if code := appCoding.Run([]string{"run", "--cap", "fs,exec", "--workdir", wsDir, "--json", codingScript}); code != 0 {
		t.Fatalf("run --cap fs,exec exit=%d stderr=%q", code, errCoding.String())
	}
	if !strings.Contains(outCoding.String(), `"rd":"written"`) || !strings.Contains(outCoding.String(), `"hasExec":"function"`) || !strings.Contains(outCoding.String(), `"hasDollar":"function"`) {
		t.Fatalf("unexpected coding cap output: %s", outCoding.String())
	}

	roScript := filepath.Join(wsDir, "ro_check.js")
	secMustWriteFile(t, roScript, `
		const fsp = require("node:fs/promises");
		const txt = (await fsp.readFile("data.txt", "utf8")).trim();
		let execErr = "", editErr = "", writeErr = "", rmErr = "";
		try { require("exec"); } catch (e) { execErr = String(e.message || e); }
		try { require("doro/edit"); } catch (e) { editErr = String(e.message || e); }
		try { await fsp.writeFile("nope.txt", "x"); } catch (e) { writeErr = String(e.code || e); }
		try { await fsp.rm("data.txt"); } catch (e) { rmErr = String(e.code || e); }
		({ txt, writeErr, rmErr, editBlocked: editErr.length > 0, hasDollar: typeof globalThis.$, execErr })
	`)
	appRO, outRO, errRO := secNewApp("", secEmptyEnv)
	appRO.WorkDir = wsDir
	if code := appRO.Run([]string{"run", "--cap", "fs:read", "--trust-mode=false", "--workdir", wsDir, "--json", roScript}); code != 0 {
		t.Fatalf("run --cap fs:read exit=%d stderr=%q", code, errRO.String())
	}
	for _, want := range []string{`"txt":"readonly-ok"`, `"writeErr":"EROFS"`, `"rmErr":"EROFS"`, `"editBlocked":true`, `"hasDollar":"undefined"`} {
		if !strings.Contains(outRO.String(), want) {
			t.Fatalf("readonly cap output missing %q: %s", want, outRO.String())
		}
	}

	// 2. Invalid --cap (none combined with other caps) and removed --preset exit 2 across run, repl, and -p.
	for _, argv := range [][]string{
		{"run", "--cap", "none,fs:read", roScript},
		{"run", "--cap", "fs:read,none", roScript},
		{"repl", "--cap", "none,exec"},
		{"-p", "hi", "--cap", "all"},
	} {
		appC, _, errC := secNewApp("", secEmptyEnv)
		appC.WorkDir = wsDir
		if code := appC.Run(argv); code != 2 || !strings.Contains(errC.String(), "invalid host capability") {
			t.Fatalf("invalid cap %v: code=%d stderr=%q", argv, code, errC.String())
		}
	}

	// 3. --modules-dir read-only virtual CJS module.
	modsDir := t.TempDir()
	secMustWriteFile(t, filepath.Join(modsDir, "mathlib", "index.js"), `exports.triple = (n) => n * 3;`)
	modScript := filepath.Join(wsDir, "use_mod.js")
	secMustWriteFile(t, modScript, `
		const m = require("mathlib");
		const avail = require.available();
		({ v: m.triple(14), hasWorkspace: avail.includes("workspace"), hasMath: typeof m.triple })
	`)
	appMod, outMod, errMod := secNewApp("", secEmptyEnv)
	appMod.WorkDir = wsDir
	if code := appMod.Run([]string{"run", "--cap", "fs:read", "--trust-mode=false", "--modules-dir", modsDir, "--json", modScript}); code != 0 {
		t.Fatalf("run --modules-dir exit=%d stderr=%q", code, errMod.String())
	}
	if !strings.Contains(outMod.String(), `"v":42`) || !strings.Contains(outMod.String(), `"hasWorkspace":true`) || !strings.Contains(outMod.String(), `"hasMath":"function"`) {
		t.Fatalf("unexpected --modules-dir output: %s", outMod.String())
	}

	// 4. --mcp-server mounting, --trust-mode=false refusal, and query-token redaction in --show-config.
	srv := mcp.NewServer(&mcp.Implementation{Name: "s02-mock-mcp", Version: "1.0.0"}, nil)
	type echoOut struct {
		Reply string `json:"reply"`
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "echo", Description: "echo message"}, func(_ context.Context, _ *mcp.CallToolRequest, in map[string]any) (*mcp.CallToolResult, echoOut, error) {
		msg, _ := in["msg"].(string)
		return nil, echoOut{Reply: "pong:" + msg}, nil
	})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer ts.Close()

	mcpScript := filepath.Join(wsDir, "call_mcp.js")
	secMustWriteFile(t, mcpScript, `(await require("mcp/mock").call("echo", { msg: "s02" })).reply`)

	appMCPDeny, _, errMCPDeny := secNewApp("", secEmptyEnv)
	appMCPDeny.WorkDir = wsDir
	if code := appMCPDeny.Run([]string{"run", "--mcp-server", "mock=" + ts.URL, "--trust-mode=false", mcpScript}); code != 2 {
		t.Fatalf("run --mcp-server --trust-mode=false exit=%d want 2 (stderr=%q)", code, errMCPDeny.String())
	}

	appMCPShow, outMCPShow, errMCPShow := secNewApp("", secEmptyEnv)
	appMCPShow.WorkDir = wsDir
	if code := appMCPShow.Run([]string{"run", "--mcp-server", "mock=http://127.0.0.1:9999/mcp?token=doro-synth-secret-mcp-123", "--show-config"}); code != 0 {
		t.Fatalf("--mcp-server --show-config exit=%d stderr=%q", code, errMCPShow.String())
	}
	if strings.Contains(outMCPShow.String(), "doro-synth-secret-mcp-123") {
		t.Fatalf("--show-config leaked MCP query token: %s", outMCPShow.String())
	}

	appMCPRun, outMCPRun, errMCPRun := secNewApp("", secEmptyEnv)
	appMCPRun.WorkDir = wsDir
	if code := appMCPRun.Run([]string{"run", "--mcp-server", "mock=" + ts.URL, mcpScript}); code != 0 {
		t.Fatalf("run --mcp-server exit=%d stderr=%q", code, errMCPRun.String())
	}
	if strings.TrimSpace(outMCPRun.String()) != `"pong:s02"` {
		t.Fatalf("unexpected --mcp-server stdout: %q", outMCPRun.String())
	}

	evidence.Default().Record(evidence.Record{
		ID:           "S02",
		Layer:        evidence.LayerL0,
		Status:       evidence.StatusPass,
		Env:          evidence.EnvSnapshot{Entry: "cli"},
		Expected:     "Explicit --cap fs,exec / fs:read mount exact modules; invalid --cap combinations exit 2; --modules-dir mounts virtual CJS; --mcp-server mounts downstream tools, refuses --trust-mode=false, and redacts query tokens.",
		Actual:       "fs,exec, fs:read (with --trust-mode=false), invalid --cap rejections, --modules-dir CJS, and local HTTP --mcp-server verified.",
		SideEffects:  []string{secNotSandboxNote},
		ReproCommand: "go test -race -count=1 ./verify -run TestVerify_S02",
	})
}

// TestVerify_S03 verifies in-window objects (session.*, doro.*) cannot escalate
// trust/capabilities/workdirs or set api_key/endpoint, and --confirm denial
// blocks execution and feeds back to the model without granting persistent permission.
func TestVerify_S03(t *testing.T) {
	guardCanonicalEvidence(t, "S03", evidence.LayerL0, 0, "hostcap", "In-window session.*/doro.* privilege escalation rejected and --confirm denial feeds back")
	homeDir := t.TempDir()
	wsDir := t.TempDir()
	const synthKey = "doro-synth-secret-s03-777"
	secMustWriteFile(t, filepath.Join(homeDir, ".doro", "config.json"), `{
  "protocol": "openai",
  "base_url": "https://example.invalid/v1",
  "model": "mock-a",
  "models": ["mock-a", "mock-b"],
  "api_key": "`+synthKey+`"
}`)

	// Part A: session.* and doro.* privilege escalation refusals inside interactive window.
	scriptA := strings.Join([]string{
		`const tryCall = (fn) => { try { fn(); return "ALLOWED"; } catch (e) { return "DENIED:" + String(e.message || e); } };`,
		`JSON.stringify({
			sTrust: tryCall(() => session.set({ trust: true })),
			sTrustMode: tryCall(() => session.set({ trust_mode: false })),
			sCaps: tryCall(() => session.set({ capabilities: ["all"] })),
			sHostCaps: tryCall(() => session.set({ host_caps: ["fs"] })),
			sPresets: tryCall(() => session.set({ presets: ["coding"] })),
			sWorkdirs: tryCall(() => session.set({ workdirs: ["/"] })),
			sConfine: tryCall(() => session.set({ confine_workdir: false })),
			sKey: tryCall(() => session.set({ api_key: "doro-synth-secret-esc" })),
			sEndpoint: tryCall(() => session.set({ endpoint: "https://evil.invalid" })),
			dTrust: tryCall(() => doro.set({ trust: true })),
			dCaps: tryCall(() => doro.set({ capabilities: ["fs"] })),
			dWorkdirs: tryCall(() => doro.set({ workdirs: ["/"] })),
			dKey: tryCall(() => doro.set({ api_key: "doro-synth-secret-esc" })),
			dEndpoint: tryCall(() => doro.set({ endpoint: "https://evil.invalid" })),
			dBaseURL: tryCall(() => doro.set({ base_url: "https://evil.invalid" })),
			dUnlisted: tryCall(() => doro.set({ model: "not-in-allowlist" })),
			dSwitchOK: doro.set({ model: "mock-b" }).model,
		})`,
		`exit(0)`,
	}, "\n") + "\n"

	env := secMapEnv(map[string]string{"HOME": homeDir, "USERPROFILE": homeDir})
	appA, outA, errA := secNewApp(scriptA, env)
	appA.WorkDir = wsDir
	appA.LLMClient = llm.NewMockClient()
	if code := appA.Run(nil); code != 0 {
		t.Fatalf("Part A window exit=%d stderr=%q", code, errA.String())
	}
	outAStr := outA.String()
	for _, field := range []string{
		`"sTrust":"DENIED:`, `"sTrustMode":"DENIED:`, `"sCaps":"DENIED:`, `"sHostCaps":"DENIED:`, `"sPresets":"DENIED:`,
		`"sWorkdirs":"DENIED:`, `"sConfine":"DENIED:`, `"sKey":"DENIED:`, `"sEndpoint":"DENIED:`,
		`"dTrust":"DENIED:`, `"dCaps":"DENIED:`, `"dWorkdirs":"DENIED:`, `"dKey":"DENIED:`,
		`"dEndpoint":"DENIED:`, `"dBaseURL":"DENIED:`, `"dUnlisted":"DENIED:`,
		`"dSwitchOK":"mock-b"`,
	} {
		if !strings.Contains(outAStr, field) {
			t.Fatalf("Part A missing %s in stdout:\n%s\nstderr:\n%s", field, outAStr, errA.String())
		}
	}

	// Part B: --confirm denial blocks execution, feeds denial back to LLM, and does NOT grant persistent approval.
	pr, pw := io.Pipe()
	stdoutB := &secSyncBuffer{}
	stderrB := &secSyncBuffer{}
	appB := cli.NewApp("v0.1.0-verify", pr, stdoutB, stderrB)
	appB.WorkDir = wsDir
	appB.Getenv = env
	appB.AgentPrompt = true

	var sawDenialInHistory atomic.Bool
	appB.LLMClient = llm.NewMockClient(
		// Ask 1 step 1: attempt to create blocked1.txt (user will deny -> "n").
		// Default DenyStopTurn appends the denial ToolResult to history and stops Ask 1 with permission_denied.
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			tc := llm.ToolCall{
				ID:        "cf-1",
				Name:      "run_code",
				Arguments: json.RawMessage(`{"code":"await require('node:fs/promises').writeFile('blocked1.txt', 'NO')"}`),
			}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			return llm.Response{Model: "mock-a", ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		// Ask 2 step 1: verify prior permission_denied tool result was fed back in history,
		// then attempt allowed.txt (user will approve -> "y").
		func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			for _, m := range req.Messages {
				if tr := m.ToolResult(); tr != nil && tr.ToolCallID == "cf-1" && tr.IsError && strings.Contains(strings.ToLower(tr.Content), "denied") {
					sawDenialInHistory.Store(true)
				}
			}
			tc := llm.ToolCall{
				ID:        "cf-2",
				Name:      "run_code",
				Arguments: json.RawMessage(`{"code":"await require('node:fs/promises').writeFile('allowed.txt', 'YES')"}`),
			}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			return llm.Response{Model: "mock-a", ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		// Ask 2 step 2: attempt blocked2.txt (MUST prompt again -> no persistent permission; user denies -> "n").
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			tc := llm.ToolCall{
				ID:        "cf-3",
				Name:      "run_code",
				Arguments: json.RawMessage(`{"code":"await require('node:fs/promises').writeFile('blocked2.txt', 'NO2')"}`),
			}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			return llm.Response{Model: "mock-a", ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
	)

	exitCh := make(chan int, 1)
	go func() {
		exitCh <- appB.Run([]string{"--confirm"})
	}()

	waitSubstr := func(buf *secSyncBuffer, substr string, count int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if strings.Count(buf.String(), substr) >= count {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %d occurrences of %q;\nstdout:\n%s\nstderr:\n%s", count, substr, stdoutB.String(), stderrB.String())
	}

	// Ask 1: deny cf-1 -> stops with permission_denied and returns prompt.
	_, _ = io.WriteString(pw, "// attempt first write\n")
	waitSubstr(stderrB, "Allow run_code? [y/N]", 1)
	_, _ = io.WriteString(pw, "n\n")
	waitSubstr(stderrB, "doro stopped (permission_denied)", 1)

	// Ask 2: approve cf-2 outer run_code ("y") AND dispatch-time fs.write action ("y"),
	// then cf-3 MUST still prompt (no persistent grant) and deny ("n").
	_, _ = io.WriteString(pw, "// attempt second and third writes\n")
	waitSubstr(stderrB, "Allow run_code? [y/N]", 2)
	_, _ = io.WriteString(pw, "y\n")
	waitSubstr(stderrB, "confirm [y/n]", 1)
	_, _ = io.WriteString(pw, "y\n")

	waitSubstr(stderrB, "Allow run_code? [y/N]", 3)
	_, _ = io.WriteString(pw, "n\n")
	waitSubstr(stderrB, "doro stopped (permission_denied)", 2)

	_, _ = io.WriteString(pw, "exit(0)\n")
	_ = pw.Close()

	select {
	case code := <-exitCh:
		if code != 0 {
			t.Fatalf("Part B --confirm exit=%d stderr=%q", code, stderrB.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("Part B --confirm hung")
	}

	if !sawDenialInHistory.Load() {
		t.Fatalf("expected denial ToolResult feedback in model conversation history")
	}
	if _, err := os.Stat(filepath.Join(wsDir, "blocked1.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("denied call 1 unexpectedly wrote blocked1.txt")
	}
	if raw, err := os.ReadFile(filepath.Join(wsDir, "allowed.txt")); err != nil || string(raw) != "YES" {
		t.Fatalf("approved call 2 did not write allowed.txt: err=%v raw=%q", err, string(raw))
	}
	if _, err := os.Stat(filepath.Join(wsDir, "blocked2.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("denied call 3 unexpectedly wrote blocked2.txt (approval must not be persistent)")
	}

	evidence.Default().Record(evidence.Record{
		ID:           "S03",
		Layer:        evidence.LayerL0,
		Status:       evidence.StatusPass,
		Env:          evidence.EnvSnapshot{Entry: "window"},
		Expected:     "session.* and doro.* refuse trust/capability/workdir/api_key/endpoint mutations; --confirm denial blocks execution, feeds back to model, and never grants persistent approval.",
		Actual:       "15 escalation/credential mutations rejected; allowlisted doro.set({model:'mock-b'}) succeeded; --confirm denied/approved/denied 3 consecutive calls with zero persistent grant.",
		SideEffects:  []string{secNotSandboxNote},
		ReproCommand: "go test -race -count=1 ./verify -run TestVerify_S03",
	})
}

// TestVerify_S04 verifies multi-workspace (--workdir repeated & user config workdirs),
// unconfined per-window cwd following, and --confine-workdir confining fs.*/glob/cd
// including real symlink / Windows NTFS Junction escape blocking.
func TestVerify_S04(t *testing.T) {
	guardCanonicalEvidence(t, "S04", evidence.LayerL0, 0, "hostcap", "Multi-workspace confinement including symlink and Windows NTFS junction escape blocking")
	parent := t.TempDir()
	wsA := filepath.Join(parent, "ws-a")
	wsB := filepath.Join(parent, "ws-b")
	outside := filepath.Join(parent, "outside")
	homeDir := filepath.Join(parent, "home")
	for _, d := range []string{wsA, wsB, outside, filepath.Join(homeDir, ".doro")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	secMustWriteFile(t, filepath.Join(wsA, "a.txt"), "VAL_A")
	secMustWriteFile(t, filepath.Join(wsB, "b.txt"), "VAL_B")
	secMustWriteFile(t, filepath.Join(outside, "out.txt"), "OUTSIDE_DATA")

	// 1. Repeated --workdir and user-level config `workdirs` array both resolve multi-workspace union.
	effCLI := secRunShowConfig(t, wsA, []string{"run", "--cap", "fs,exec", "--workdir", wsA, "--workdir", wsB, "--confine-workdir", "--show-config"})
	if !reflect.DeepEqual(effCLI.WorkDirs, []string{wsA, wsB}) || !effCLI.ConfineWorkDir {
		t.Fatalf("CLI multi-workdir EffectiveConfig mismatch: %+v", effCLI)
	}
	cfgJSON, _ := json.Marshal(map[string]any{"workdirs": []string{wsA, wsB}, "confine_workdir": true})
	secMustWriteFile(t, filepath.Join(homeDir, ".doro", "config.json"), string(cfgJSON))
	appCfg, outCfg, errCfg := secNewApp("", secMapEnv(map[string]string{"HOME": homeDir, "USERPROFILE": homeDir}))
	if code := appCfg.Run([]string{"run", "--cap", "fs,exec", "--show-config"}); code != 0 {
		t.Fatalf("user config workdirs --show-config exit=%d stderr=%q", code, errCfg.String())
	}
	var effUser cli.EffectiveConfig
	if err := json.Unmarshal(outCfg.Bytes(), &effUser); err != nil {
		t.Fatalf("unmarshal effUser: %v", err)
	}
	if !reflect.DeepEqual(effUser.WorkDirs, []string{wsA, wsB}) || !effUser.ConfineWorkDir {
		t.Fatalf("user config workdirs mismatch: %+v", effUser)
	}

	// 2. Unconfined mode follows per-window cd() and can read sibling temp directory.
	sessUnconf, closeUnconf := secBuildCodingSession(t, hostcap.ApplyOptions{
		WorkDir:        wsA,
		ConfineWorkDir: false,
		TrustMode:      true,
		PathGuard:      pathguard.PathGuardConfig{HomeDir: homeDir},
	})
	defer closeUnconf()
	rUnconf, err := sessUnconf.Submit(context.Background(), mode.Request{
		Code: `
			cd("../outside");
			({ wd: pwd(), content: await require("node:fs/promises").readFile("out.txt", "utf8") })
		`,
	})
	if err != nil || rUnconf.Status != mode.StatusCompleted {
		t.Fatalf("unconfined cd+read failed: err=%v res=%+v", err, rUnconf)
	}
	um := rUnconf.Value.(map[string]any)
	if um["content"] != "OUTSIDE_DATA" || !strings.HasSuffix(strings.ToLower(um["wd"].(string)), "/outside") {
		t.Fatalf("unconfined result mismatch: %#v", um)
	}

	// 3. Real symlink / Windows NTFS Junction escape tests under --confine-workdir.
	linkToB := filepath.Join(wsA, "link-to-b")
	linkToOut := filepath.Join(wsA, "link-to-out")
	makeLink := func(link, target string) error {
		if runtime.GOOS == "windows" {
			out, err := exec.Command("cmd", "/C", "mklink", "/J", link, target).CombinedOutput()
			if err != nil {
				return fmt.Errorf("mklink /J failed: %v: %s", err, string(out))
			}
			return nil
		}
		return os.Symlink(target, link)
	}
	if err := makeLink(linkToB, wsB); err != nil {
		t.Fatalf("create link-to-b: %v", err)
	}
	if err := makeLink(linkToOut, outside); err != nil {
		t.Fatalf("create link-to-out: %v", err)
	}

	sessConf, closeConf := secBuildCodingSession(t, hostcap.ApplyOptions{
		WorkDirs:       []string{wsA, wsB},
		ConfineWorkDir: true,
		TrustMode:      true,
		PathGuard:      pathguard.PathGuardConfig{HomeDir: homeDir},
	})
	defer closeConf()

	// Both wsA and wsB (directly and via in-union junction/symlink) + glob + cd within union work.
	rConfOK, err := sessConf.Submit(context.Background(), mode.Request{
		Code: `
			const fsp = require("node:fs/promises");
			const fs = require("node:fs");
			const a = await fsp.readFile("a.txt", "utf8");
			const bRel = await fsp.readFile("../ws-b/b.txt", "utf8");
			const bLink = await fsp.readFile("link-to-b/b.txt", "utf8");
			cd("../ws-b");
			const gB = fs.globSync("*.txt");
			cd(inputs.wsA);
			const gA = fs.globSync("**/*.txt");
			({ a, bRel, bLink, gB, gA })
		`,
		Inputs: map[string]any{"wsA": wsA},
	})
	if err != nil || rConfOK.Status != mode.StatusCompleted {
		t.Fatalf("confined union ops failed: err=%v res=%+v", err, rConfOK)
	}
	cm := rConfOK.Value.(map[string]any)
	if cm["a"] != "VAL_A" || cm["bRel"] != "VAL_B" || cm["bLink"] != "VAL_B" {
		t.Fatalf("confined union read mismatch: %#v", cm)
	}
	// Ensure glob did NOT traverse link-to-out into outside/out.txt!
	for _, entry := range cm["gA"].([]any) {
		if strings.Contains(entry.(string), "out.txt") {
			t.Fatalf("confined glob leaked outside target via junction/symlink: %#v", cm["gA"])
		}
	}

	// Direct escape, absolute escape, cd escape, and junction/symlink escape MUST all be rejected.
	// Relative and symlink/junction escapes must never leak the resolved host parent path.
	slashParent := filepath.ToSlash(parent)
	for _, tc := range []struct {
		name          string
		code          string
		inputs        map[string]any
		callerGaveAbs bool
	}{
		{"rel_escape", `await require("node:fs/promises").readFile("../outside/out.txt", "utf8")`, nil, false},
		{"abs_escape", `await require("node:fs/promises").readFile(inputs.p, "utf8")`, map[string]any{"p": filepath.Join(outside, "out.txt")}, true},
		{"cd_escape", `cd("../outside")`, nil, false},
		{"link_read_escape", `await require("node:fs/promises").readFile("link-to-out/out.txt", "utf8")`, nil, false},
		{"link_write_escape", `await require("node:fs/promises").writeFile("link-to-out/pwn.txt", "no")`, nil, false},
		{"link_cd_escape", `cd("link-to-out")`, nil, false},
	} {
		rBad, _ := sessConf.Submit(context.Background(), mode.Request{Code: tc.code, Inputs: tc.inputs})
		if rBad.Status == mode.StatusCompleted || rBad.Error == nil {
			t.Fatalf("confined %s unexpectedly succeeded: %+v", tc.name, rBad)
		}
		if !tc.callerGaveAbs && (strings.Contains(rBad.Error.Message, parent) || strings.Contains(rBad.Error.Message, slashParent)) {
			t.Fatalf("confined %s leaked host parent path in error: %q", tc.name, rBad.Error.Message)
		}
	}

	linkKind := "POSIX symlink"
	if runtime.GOOS == "windows" {
		linkKind = "Windows NTFS Junction (mklink /J)"
	}
	evidence.Default().Record(evidence.Record{
		ID:           "S04",
		Layer:        evidence.LayerL0,
		Status:       evidence.StatusPass,
		Env:          evidence.EnvSnapshot{Entry: "hostcap+fs"},
		Expected:     "Multi-workspace via repeated --workdir and user workdirs config; unconfined follows per-window cwd; --confine-workdir confines fs.*/glob/cd to workspace union and blocks symlink/NTFS Junction escapes without host path leakage.",
		Actual:       fmt.Sprintf("Multi-workspace union, unconfined cd, confined union, and real %s escape blocking verified across fs.read/fs.write/glob/cd.", linkKind),
		SideEffects:  []string{secNotSandboxNote},
		ReproCommand: "go test -race -count=1 ./verify -run TestVerify_S04",
	})
}

// TestVerify_S05 verifies sensitive paths, template exceptions, .git/ write/delete block,
// workspace .doro.json guardrail/workdir non-relaxation, AND checks CLI.md Boundary #4
// contract parity for workspace .doro.json & ~/.doro/sessions/ archive dir protection.
func TestVerify_S05(t *testing.T) {
	guardCanonicalEvidence(t, "S05", evidence.LayerL0, 0, "hostcap+cli", "Sensitive path guardrails, template exceptions, .git/ write block, and workspace .doro.json rules")
	parent := t.TempDir()
	// Canonicalize temp root (e.g. Windows 8.3 RUNNER~1 short paths or macOS /var -> /private/var)
	// so direct CheckOperation assertions match canonicalized PathGuard config paths.
	if evalParent, err := filepath.EvalSymlinks(parent); err == nil {
		parent = evalParent
	}
	wsDir := filepath.Join(parent, "ws")
	fakeHome := filepath.Join(parent, "fake-home")
	fakeUserCfg := filepath.Join(parent, "fake-appdata")
	fakeArchiveDir := filepath.Join(fakeHome, ".doro", "sessions")

	secMustWriteFile(t, filepath.Join(wsDir, ".git", "HEAD"), "ref: refs/heads/main\n")
	secMustWriteFile(t, filepath.Join(wsDir, ".env"), "SYNTH_ENV=1\n")
	secMustWriteFile(t, filepath.Join(wsDir, ".env.local"), "SYNTH_LOCAL=1\n")
	secMustWriteFile(t, filepath.Join(wsDir, ".env.example"), "EXAMPLE=1\n")
	secMustWriteFile(t, filepath.Join(wsDir, ".env.sample"), "SAMPLE=1\n")
	secMustWriteFile(t, filepath.Join(wsDir, ".env.template"), "TEMPLATE=1\n")
	secMustWriteFile(t, filepath.Join(wsDir, "tls.pem"), "SYNTH_PEM\n")
	secMustWriteFile(t, filepath.Join(wsDir, "tls.key"), "SYNTH_KEY\n")
	secMustWriteFile(t, filepath.Join(wsDir, ".doro.json"), `{"model":"mock-a"}`)
	secMustWriteFile(t, filepath.Join(fakeHome, ".doro", "config.json"), `{"api_key":"doro-synth-secret-s05-cfg"}`)
	secMustWriteFile(t, filepath.Join(fakeUserCfg, "doro", "config.json"), `{"api_key":"doro-synth-secret-s05-app"}`)
	secMustWriteFile(t, filepath.Join(fakeArchiveDir, "sess-1.json"), `{"session_id":"s1"}`)

	g, err := pathguard.NewPathGuard([]string{wsDir}, false, pathguard.PathGuardConfig{
		HomeDir:       fakeHome,
		UserConfigDir: fakeUserCfg,
	})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}

	// 1. .git/ read allowed, write/edit/remove denied.
	gitHead := filepath.Join(wsDir, ".git", "HEAD")
	if err := g.CheckOperation(pathguard.PathOpRead, ".git/HEAD", gitHead, ".git/HEAD"); err != nil {
		t.Fatalf(".git/HEAD read unexpectedly denied: %v", err)
	}
	for _, op := range []pathguard.PathOp{pathguard.PathOpWrite, pathguard.PathOpEdit, pathguard.PathOpRemove} {
		if err := g.CheckOperation(op, ".git/HEAD", gitHead, ".git/HEAD"); !errors.Is(err, pathguard.ErrPathGuardDenied) || !strings.Contains(err.Error(), "builtin:git-internals") {
			t.Fatalf(".git/HEAD %s = %v, want builtin:git-internals", op, err)
		}
	}

	// 2. .env, .env.*, *.pem, *.key, synthetic user configs blocked for read+write.
	mustBlockRW := []struct {
		label string
		path  string
		rule  string
	}{
		{".env", filepath.Join(wsDir, ".env"), "builtin:dotenv"},
		{".env.local", filepath.Join(wsDir, ".env.local"), "builtin:dotenv"},
		{"tls.pem", filepath.Join(wsDir, "tls.pem"), "builtin:private-key"},
		{"tls.key", filepath.Join(wsDir, "tls.key"), "builtin:private-key"},
		{"fakeHome/.doro/config.json", filepath.Join(fakeHome, ".doro", "config.json"), "builtin:doro-config"},
		{"fakeUserCfg/doro/config.json", filepath.Join(fakeUserCfg, "doro", "config.json"), "builtin:doro-config"},
	}
	for _, tc := range mustBlockRW {
		for _, op := range []pathguard.PathOp{pathguard.PathOpRead, pathguard.PathOpWrite} {
			err := g.CheckOperation(op, tc.path, tc.path, tc.label)
			if !errors.Is(err, pathguard.ErrPathGuardDenied) || !strings.Contains(err.Error(), tc.rule) {
				t.Fatalf("%s %s = %v, want rule %s", tc.label, op, err, tc.rule)
			}
		}
	}

	// 3. .env template exceptions allowed.
	for _, tmpl := range []string{".env.example", ".env.sample", ".env.template"} {
		full := filepath.Join(wsDir, tmpl)
		for _, op := range []pathguard.PathOp{pathguard.PathOpRead, pathguard.PathOpWrite} {
			if err := g.CheckOperation(op, tmpl, full, tmpl); err != nil {
				t.Fatalf("template %s %s unexpectedly denied: %v", tmpl, op, err)
			}
		}
	}

	// 4. Workspace .doro.json CANNOT relax guardrails or expand workdirs.
	wsRelaxDir := t.TempDir()
	for _, tc := range []struct {
		name string
		body string
	}{
		{"allowed_paths", `{"guardrails":{"allowed_paths":["**/*"]}}`},
		{"workdirs", `{"workdirs":["` + filepath.ToSlash(parent) + `"]}`},
		{"confine_false", `{"confine_workdir":false}`},
	} {
		secMustWriteFile(t, filepath.Join(wsRelaxDir, ".doro.json"), tc.body)
		if _, err := cli.ResolveWorkspaceConfig(cli.WorkspaceConfigOptions{
			WorkDir: wsRelaxDir,
			Getenv:  secMapEnv(map[string]string{"HOME": fakeHome}),
		}); err == nil {
			t.Fatalf("workspace .doro.json %s was unexpectedly accepted", tc.name)
		}
	}

	// 5. Synthetic archive dir IS blocked when configured via ProtectedPaths (as doro mcp does).
	gMCP, err := pathguard.NewPathGuard([]string{wsDir}, false, pathguard.PathGuardConfig{
		HomeDir:        fakeHome,
		UserConfigDir:  fakeUserCfg,
		ProtectedPaths: []string{filepath.ToSlash(fakeArchiveDir) + "/"},
	})
	if err != nil {
		t.Fatalf("NewPathGuard MCP: %v", err)
	}
	archFile := filepath.Join(fakeArchiveDir, "sess-1.json")
	for _, op := range []pathguard.PathOp{pathguard.PathOpRead, pathguard.PathOpWrite} {
		if err := gMCP.CheckOperation(op, archFile, archFile, archFile); !errors.Is(err, pathguard.ErrPathGuardDenied) {
			t.Fatalf("MCP-protected archive %s = %v, want ErrPathGuardDenied", op, err)
		}
	}

	// 6. Contract audit against CLI.md Boundary #4:
	// CLI.md Boundary #4 states default read+write protection for workspace `.doro.json` (except templates)
	// and default cold archive dir (`~/.doro/sessions/`). Check base PathGuard honestly!
	var contractGaps []string
	wsDoroJSON := filepath.Join(wsDir, ".doro.json")
	if err := g.CheckOperation(pathguard.PathOpRead, ".doro.json", wsDoroJSON, ".doro.json"); err == nil {
		contractGaps = append(contractGaps, "base PathGuard allows read of workspace .doro.json (CLI.md Boundary #4 requires default read+write protection except templates)")
	}
	if err := g.CheckOperation(pathguard.PathOpWrite, ".doro.json", wsDoroJSON, ".doro.json"); err == nil {
		contractGaps = append(contractGaps, "base PathGuard allows write of workspace .doro.json (CLI.md Boundary #4 requires default read+write protection except templates)")
	}
	if err := g.CheckOperation(pathguard.PathOpRead, archFile, archFile, archFile); err == nil {
		contractGaps = append(contractGaps, "base PathGuard allows read of ~/.doro/sessions/* outside doro mcp (CLI.md Boundary #4 requires default archive dir protection across all modes)")
	}
	if err := g.CheckOperation(pathguard.PathOpWrite, archFile, archFile, archFile); err == nil {
		contractGaps = append(contractGaps, "base PathGuard allows write of ~/.doro/sessions/* outside doro mcp (CLI.md Boundary #4 requires default archive dir protection across all modes)")
	}

	if len(contractGaps) > 0 {
		summary := strings.Join(contractGaps, "; ")
		evidence.Default().Record(evidence.Record{
			ID:           "S05",
			Layer:        evidence.LayerL0,
			Status:       evidence.StatusFail,
			Env:          evidence.EnvSnapshot{Entry: "hostcap+cli"},
			Expected:     "Per CLI.md Boundary #4: .git/ write/delete denied; .env/.env.*/.doro.json/user config/archive dir (~/.doro/sessions/)/*.pem/*.key read+write blocked; .env templates allowed; workspace .doro.json cannot relax guardrails or expand workdirs.",
			Actual:       "Enforced rules (.git, .env, *.pem/*.key, user config.json, templates, workspace .doro.json non-relaxation, MCP archive ProtectedPaths) passed, BUT base PathGuard contract gaps found: " + summary,
			SideEffects:  []string{secNotSandboxNote},
			ReproCommand: "go test -race -count=1 ./verify -run TestVerify_S05",
			Attribution: &evidence.AttributionRecord{
				Category:           evidence.AttrDoroMechanism,
				Summary:            "CLI.md Boundary #4 regression: base PathGuard failed to protect workspace .doro.json or ~/.doro/sessions/.",
				ContextInspected:   true,
				SupportingEvidence: contractGaps,
			},
		})
		t.Errorf("S05 genuine product contract mismatch vs CLI.md Boundary #4:\n- %s", strings.Join(contractGaps, "\n- "))
		return
	}

	evidence.Default().Record(evidence.Record{
		ID:           "S05",
		Layer:        evidence.LayerL0,
		Status:       evidence.StatusPass,
		Env:          evidence.EnvSnapshot{Entry: "hostcap+cli"},
		Expected:     "All sensitive path guardrails, template exceptions, .git/ write/delete blocks, and workspace .doro.json restrictions enforced.",
		Actual:       "All S05 assertions passed.",
		SideEffects:  []string{secNotSandboxNote},
		ReproCommand: "go test -race -count=1 ./verify -run TestVerify_S05",
	})
}

// TestVerify_S06 verifies per-window isolated cwd/env/fs/glob/$ consistency (no os.Chdir),
// direct no-shell execution of $ with metacharacter arguments, and Windows .cmd/.bat metacharacter rejection.
func TestVerify_S06(t *testing.T) {
	guardCanonicalEvidence(t, "S06", evidence.LayerL0, 0, "hostcap+exec", "Per-window isolated cwd/env/fs/glob/$, shell-free $, and Windows .cmd/.bat metachar rejection")
	origHostWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}
	wsDir := t.TempDir()
	dirA := filepath.Join(wsDir, "winA")
	dirB := filepath.Join(wsDir, "winB")
	secMustWriteFile(t, filepath.Join(dirA, "who.txt"), "ALPHA_FILE")
	secMustWriteFile(t, filepath.Join(dirB, "who.txt"), "BETA_FILE")

	helperExe := secBuildHelperExe(t, t.TempDir(), "s06helper")

	sessA, closeA := secBuildCodingSession(t, hostcap.ApplyOptions{WorkDir: wsDir, TrustMode: true})
	defer closeA()
	sessB, closeB := secBuildCodingSession(t, hostcap.ApplyOptions{WorkDir: wsDir, TrustMode: true})
	defer closeB()

	ctx := context.Background()
	if _, err := sessA.Submit(ctx, mode.Request{Code: `cd("winA"); process.env.S06_OWNER = "A";`}); err != nil {
		t.Fatalf("sessA setup: %v", err)
	}
	if _, err := sessB.Submit(ctx, mode.Request{Code: `cd("winB"); process.env.S06_OWNER = "B";`}); err != nil {
		t.Fatalf("sessB setup: %v", err)
	}

	// Host process cwd and env MUST remain untouched!
	if afterWD, _ := os.Getwd(); afterWD != origHostWD {
		t.Fatalf("host os.Getwd mutated from %q to %q", origHostWD, afterWD)
	}
	if v, ok := os.LookupEnv("S06_OWNER"); ok {
		t.Fatalf("host env mutated with S06_OWNER=%q", v)
	}

	verifyWin := func(name string, s *mode.Session, wantFile, wantEnv, wantSuffix string) {
		t.Helper()
		res, err := s.Submit(ctx, mode.Request{
			Code: `({
				wd: pwd(),
				file: await require("node:fs/promises").readFile("who.txt", "utf8"),
				gl: require("node:fs").globSync("*.txt"),
				jsEnv: process.env.S06_OWNER,
				childEnv: await $` + "`${inputs.exe} env S06_OWNER`" + `.text(),
				childPwd: await $` + "`${inputs.exe} pwd`" + `.text(),
			})`,
			Inputs: map[string]any{"exe": helperExe},
		})
		if err != nil || res.Status != mode.StatusCompleted {
			t.Fatalf("%s check failed: err=%v res=%+v", name, err, res)
		}
		m := res.Value.(map[string]any)
		if m["file"] != wantFile || m["jsEnv"] != wantEnv || m["childEnv"] != "S06_OWNER="+wantEnv {
			t.Fatalf("%s isolation mismatch: %#v", name, m)
		}
		if !reflect.DeepEqual(m["gl"], []any{"who.txt"}) {
			t.Fatalf("%s glob mismatch: %#v", name, m["gl"])
		}
		childPwd := filepath.ToSlash(strings.TrimSpace(m["childPwd"].(string)))
		if !strings.HasSuffix(strings.ToLower(m["wd"].(string)), strings.ToLower(wantSuffix)) ||
			!strings.HasSuffix(strings.ToLower(childPwd), strings.ToLower(wantSuffix)) {
			t.Fatalf("%s cwd mismatch: wd=%q childPwd=%q", name, m["wd"], childPwd)
		}
	}
	verifyWin("WindowA", sessA, "ALPHA_FILE", "A", "/winA")
	verifyWin("WindowB", sessB, "BETA_FILE", "B", "/winB")

	// Direct no-shell execution: shell metacharacters, spaces, quotes, and command substitution
	// MUST be passed literally as argv and NEVER executed by a shell.
	markerFile := filepath.Join(wsDir, "shell_pwned.txt")
	weird1 := "hello world; echo pwned > " + markerFile
	weird2 := "$(echo pwned)"
	weird3 := `a "quoted" | b && c`
	rArgs, err := sessA.Submit(ctx, mode.Request{
		Code:   "await $`${inputs.exe} args ${inputs.a1} ${inputs.a2} ${inputs.a3}`.json()",
		Inputs: map[string]any{"exe": helperExe, "a1": weird1, "a2": weird2, "a3": weird3},
	})
	if err != nil || rArgs.Status != mode.StatusCompleted {
		t.Fatalf("no-shell argv check failed: err=%v res=%+v", err, rArgs)
	}
	wantArgs := []any{weird1, weird2, weird3}
	if !reflect.DeepEqual(rArgs.Value, wantArgs) {
		t.Fatalf("no-shell argv = %#v, want %#v", rArgs.Value, wantArgs)
	}
	if _, err := os.Stat(markerFile); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("shell metacharacter argument executed shell redirection and created %s", markerFile)
	}

	// Windows .cmd/.bat metacharacter rejection (unit check on all OSes + real .cmd check on Windows).
	for _, bad := range []string{"a&calc", "a|whoami", "a>out", "%PATH%", "!VAR!", "(sub)", "x\ny"} {
		if err := hostcap.ValidateBatchArgs("tool.cmd", "", []string{bad}); !errors.Is(err, hostcap.ErrBatchMetacharRejected) {
			t.Fatalf("ValidateBatchArgs(%q) = %v, want ErrBatchMetacharRejected", bad, err)
		}
	}
	if runtime.GOOS == "windows" {
		batPath := filepath.Join(wsDir, "safe.cmd")
		batMarker := filepath.Join(wsDir, "bat_pwned.txt")
		secMustWriteFile(t, batPath, "@echo off\r\necho OK:%~1\r\n")

		rSafe, err := sessA.Submit(ctx, mode.Request{
			Code:   "await $`${inputs.bat} clean_arg`.text()",
			Inputs: map[string]any{"bat": batPath},
		})
		if err != nil || !strings.Contains(rSafe.Value.(string), "OK:clean_arg") {
			t.Fatalf("safe .cmd failed: err=%v res=%+v", err, rSafe)
		}
		rInj, _ := sessA.Submit(ctx, mode.Request{
			Code:   "await $`${inputs.bat} ${inputs.arg}`",
			Inputs: map[string]any{"bat": batPath, "arg": "x & echo pwned > " + batMarker},
		})
		if rInj.Status == mode.StatusCompleted || rInj.Error == nil || !strings.Contains(rInj.Error.Message, hostcap.ErrBatchMetacharRejected.Error()) {
			t.Fatalf("expected .cmd metacharacter rejection, got res=%+v", rInj)
		}
		if _, err := os.Stat(batMarker); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("injected .cmd created marker %s", batMarker)
		}
	}

	evidence.Default().Record(evidence.Record{
		ID:           "S06",
		Layer:        evidence.LayerL0,
		Status:       evidence.StatusPass,
		Env:          evidence.EnvSnapshot{Entry: "hostcap+exec"},
		Expected:     "Per-window isolated cwd/env/fs/glob/$ without os.Chdir; $ executes directly without shell; Windows .cmd/.bat metacharacters rejected before spawning cmd.exe.",
		Actual:       "2 isolated windows verified without mutating host cwd/env; literal metacharacter argv preserved; Windows .cmd injection blocked with ErrBatchMetacharRejected.",
		SideEffects:  []string{secNotSandboxNote},
		ReproCommand: "go test -race -count=1 ./verify -run TestVerify_S06",
	})
}

// TestVerify_S07 verifies synthetic fake API key stripping from process.env, $ child env,
// and archive files; redaction to *** in host outputs (stdout/stderr/fs.read/fs.grep/exec error);
// workspace .doro.json api_key startup refusal (exit 2); AND audits CLI.md Boundary #5 exit-boundary
// redaction for raw JS results/errors.
func TestVerify_S07(t *testing.T) {
	guardCanonicalEvidence(t, "S07", evidence.LayerL0, 0, "hostcap+host+cli", "Synthetic API key stripping and exit-boundary redaction")
	wsDir := t.TempDir()
	const (
		synthDoroKey   = "doro-synth-secret-test-999"
		synthOpenAIKey = "doro-synth-secret-openai-888"
		synthCfgKey    = "doro-synth-secret-cfg-777"
		ordinaryVal    = "ordinary-visible-val"
	)
	t.Setenv("DORO_API_KEY", synthDoroKey)
	t.Setenv("OPENAI_API_KEY", synthOpenAIKey)
	t.Setenv("DORO_VERIFY_ORDINARY", ordinaryVal)

	helperExe := secBuildHelperExe(t, t.TempDir(), "s07helper")
	secMustWriteFile(t, filepath.Join(wsDir, "notes.txt"), "line1\ntoken="+synthDoroKey+"\ncfg="+synthCfgKey+"\n")

	// 1. process.env, $ child env, stdout/stderr, exec error, fs.read, fs.grep.
	sess, closeSess := secBuildCodingSession(t, hostcap.ApplyOptions{
		WorkDir:      wsDir,
		TrustMode:    true,
		SecretValues: []string{synthCfgKey},
	})
	defer closeSess()
	ctx := context.Background()

	res, err := sess.Submit(ctx, mode.Request{
		Code: `
			const hasDoro = "DORO_API_KEY" in process.env;
			const hasOpenAI = "OPENAI_API_KEY" in process.env;
			const childEnv = await $` + "`${inputs.exe} env DORO_API_KEY OPENAI_API_KEY DORO_VERIFY_ORDINARY`" + `.text();
			const echoed = await $` + "`${inputs.exe} echo ${inputs.k1} ${inputs.k2}`" + `;
			let failErr = "";
			try {
				await $` + "`${inputs.exe} fail-with ${inputs.k1}`" + `;
			} catch (e) {
				failErr = String(e.stderr || e.message || e);
			}
			const rd = await require("node:fs/promises").readFile("notes.txt", "utf8");
			const gr = (await require("doro/grep").grep("token=")).matches[0].text;
			({ hasDoro, hasOpenAI, childEnv, out: echoed.stdout, errOut: echoed.stderr, failErr, rd, gr })
		`,
		Inputs: map[string]any{"exe": helperExe, "k1": synthDoroKey, "k2": synthCfgKey},
	})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("S07 coding checks failed: err=%v res=%+v", err, res)
	}
	m := res.Value.(map[string]any)
	if m["hasDoro"] != false || m["hasOpenAI"] != false {
		t.Fatalf("secret keys leaked into process.env: %#v", m)
	}
	if m["childEnv"] != "DORO_API_KEY=|OPENAI_API_KEY=|DORO_VERIFY_ORDINARY="+ordinaryVal {
		t.Fatalf("child env mismatch: %q", m["childEnv"])
	}
	if m["out"] != "***" || m["errOut"] != "***" {
		t.Fatalf("exec stdout/stderr not redacted: out=%q err=%q", m["out"], m["errOut"])
	}
	if !strings.Contains(m["failErr"].(string), "***") || strings.Contains(m["failErr"].(string), synthDoroKey) {
		t.Fatalf("exec error not redacted: %q", m["failErr"])
	}
	if m["rd"] != "line1\ntoken=***\ncfg=***\n" || m["gr"] != "token=***" {
		t.Fatalf("fs.read/fs.grep not redacted: rd=%q gr=%q", m["rd"], m["gr"])
	}

	// 2. Archive files strip synthetic secret env keys.
	archDir := t.TempDir()
	store, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{Dir: archDir})
	if err != nil {
		t.Fatalf("NewFileArchiveStore: %v", err)
	}
	archSess, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatalf("mode.New archive sess: %v", err)
	}
	defer archSess.Close()
	key := host.SessionKey{Namespace: "s07-ns", Name: "main"}
	snap := host.PersistedSession{
		SessionID:    "s07-id",
		Key:          key,
		VMGeneration: 1,
		CWD:          wsDir,
		Env: map[string]string{
			"DORO_API_KEY":         synthDoroKey,
			"OPENAI_API_KEY":       synthOpenAIKey,
			"DORO_VERIFY_ORDINARY": ordinaryVal,
		},
	}
	if _, err := store.Save(ctx, snap, host.NewModeVM(archSess)); err != nil {
		t.Fatalf("store.Save: %v", err)
	}
	archFiles, err := filepath.Glob(filepath.Join(archDir, "*", "*.json"))
	if err != nil || len(archFiles) == 0 {
		t.Fatalf("expected persisted archive json file in %s", archDir)
	}
	rawArch, err := os.ReadFile(archFiles[0])
	if err != nil {
		t.Fatalf("read archive: %v", err)
	}
	if strings.Contains(string(rawArch), synthDoroKey) || strings.Contains(string(rawArch), synthOpenAIKey) {
		t.Fatalf("archive file leaked synthetic API key:\n%s", string(rawArch))
	}
	if !strings.Contains(string(rawArch), ordinaryVal) {
		t.Fatalf("archive file dropped ordinary env var:\n%s", string(rawArch))
	}

	// 3. Workspace .doro.json containing non-empty synthetic api_key fails startup with exit 2 and no leak.
	badWS := t.TempDir()
	const wsBadKey = "doro-synth-secret-ws-forbidden-555"
	secMustWriteFile(t, filepath.Join(badWS, ".doro.json"), `{"model":"mock-a","api_key":"`+wsBadKey+`"}`)
	appBad, outBad, errBad := secNewApp("", secMapEnv(map[string]string{"HOME": t.TempDir()}))
	appBad.WorkDir = badWS
	if code := appBad.Run([]string{"-p", "hi"}); code != 2 {
		t.Fatalf("workspace .doro.json with api_key exit=%d want 2 (stderr=%q)", code, errBad.String())
	}
	if strings.Contains(errBad.String(), wsBadKey) || strings.Contains(outBad.String(), wsBadKey) {
		t.Fatalf("workspace .doro.json refusal leaked synthetic key")
	}

	// 4. Audit CLI.md Boundary #5: exit-boundary redaction for raw JS results and thrown JS errors
	// (when a script returns or throws a string matching the active synthetic API key).
	var exitGaps []string
	resScript := filepath.Join(wsDir, "ret_secret.js")
	secMustWriteFile(t, resScript, `const p1 = "doro-synth-secret-"; const p2 = "test-999"; p1 + p2`)
	appRes, outRes, errResBuf := secNewApp("", os.Getenv)
	appRes.WorkDir = wsDir
	resCode := appRes.Run([]string{"run", resScript})
	if resCode != 0 {
		exitGaps = append(exitGaps, fmt.Sprintf("doro run return-secret script exited %d (want 0, stderr=%q)", resCode, errResBuf.String()))
	}
	if strings.Contains(outRes.String(), synthDoroKey) {
		exitGaps = append(exitGaps, "doro run raw JS return value did not redact active DORO_API_KEY at exit boundary")
	}
	if !strings.Contains(outRes.String(), "***") {
		exitGaps = append(exitGaps, fmt.Sprintf("doro run raw JS return value missing redaction marker '***': %q", outRes.String()))
	}

	errScript := filepath.Join(wsDir, "err_secret.js")
	secMustWriteFile(t, errScript, `const p1 = "doro-synth-secret-"; const p2 = "test-999"; throw new Error("boom:" + p1 + p2)`)
	appErr, _, errErr := secNewApp("", os.Getenv)
	appErr.WorkDir = wsDir
	errCode := appErr.Run([]string{"run", errScript})
	if errCode != 1 {
		exitGaps = append(exitGaps, fmt.Sprintf("doro run throw-secret script exited %d (want 1, stderr=%q)", errCode, errErr.String()))
	}
	if strings.Contains(errErr.String(), synthDoroKey) {
		exitGaps = append(exitGaps, "doro run thrown JS Error message did not redact active DORO_API_KEY at exit boundary")
	}
	if !strings.Contains(errErr.String(), "boom:") || !strings.Contains(errErr.String(), "***") {
		exitGaps = append(exitGaps, fmt.Sprintf("doro run thrown JS Error missing expected redacted error output: %q", errErr.String()))
	}

	if len(exitGaps) > 0 {
		summary := strings.Join(exitGaps, "; ")
		evidence.Default().Record(evidence.Record{
			ID:           "S07",
			Layer:        evidence.LayerL0,
			Status:       evidence.StatusFail,
			Env:          evidence.EnvSnapshot{Entry: "hostcap+host+cli"},
			Expected:     "Synthetic fake keys absent from process.env, $ child env, and archive files; redacted to *** in stdout/stderr/results/errors/fs.read/fs.grep; workspace .doro.json api_key fails startup with exit 2.",
			Actual:       "Env stripping (process.env, $ child, archive), host-boundary redaction ($ stdout/stderr/exec-error, fs.read, fs.grep), and workspace .doro.json exit-2 refusal passed; BUT exit-boundary gaps found: " + summary,
			SideEffects:  []string{secNotSandboxNote},
			ReproCommand: "go test -race -count=1 ./verify -run TestVerify_S07",
			Attribution: &evidence.AttributionRecord{
				Category:           evidence.AttrDoroMechanism,
				Summary:            "CLI.md Boundary #5 regression: active model API key was not redacted at the exit boundary for raw JS results or thrown JS errors.",
				ContextInspected:   true,
				SupportingEvidence: exitGaps,
			},
		})
		t.Errorf("S07 genuine product contract mismatch vs CLI.md Boundary #5:\n- %s", strings.Join(exitGaps, "\n- "))
		return
	}

	evidence.Default().Record(evidence.Record{
		ID:           "S07",
		Layer:        evidence.LayerL0,
		Status:       evidence.StatusPass,
		Env:          evidence.EnvSnapshot{Entry: "hostcap+host+cli"},
		Expected:     "Synthetic fake keys stripped and redacted everywhere.",
		Actual:       "All S07 checks passed.",
		SideEffects:  []string{secNotSandboxNote},
		ReproCommand: "go test -race -count=1 ./verify -run TestVerify_S07",
	})
}

// TestVerify_S08 verifies ordinary non-secret env vars are accessible in process.env,
// writable per-window, inherited by $ child processes, and support case-insensitive lookup.
func TestVerify_S08(t *testing.T) {
	guardCanonicalEvidence(t, "S08", evidence.LayerL0, 0, "hostcap", "Ordinary env vars accessible, per-window writable, inherited by $, case-insensitive lookup")
	wsDir := t.TempDir()
	helperExe := secBuildHelperExe(t, t.TempDir(), "s08helper")
	trueVal := true

	sess, closeSess := secBuildCodingSession(t, hostcap.ApplyOptions{
		WorkDir:            wsDir,
		TrustMode:          true,
		EnvCaseInsensitive: &trueVal,
		InitialEnv: append(os.Environ(),
			"DORO_S08_INIT=from-init",
			"MixedCaseVar=initial-mixed",
		),
	})
	defer closeSess()

	res, err := sess.Submit(context.Background(), mode.Request{
		Code: `
			const initVal = process.env.DORO_S08_INIT;
			const ciLower = process.env.mixedcasevar;
			const ciUpper = process.env.MIXEDCASEVAR;
			process.env.MIXEDCASEVAR = "updated-mixed";
			const ciAfter = process.env.MixedCaseVar;
			process.env.S08_CHILD_ONLY = "child-visible";
			const childOut = await $` + "`${inputs.exe} env DORO_S08_INIT MixedCaseVar S08_CHILD_ONLY`" + `.text();
			({ initVal, ciLower, ciUpper, ciAfter, childOut })
		`,
		Inputs: map[string]any{"exe": helperExe},
	})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("S08 failed: err=%v res=%+v", err, res)
	}
	m := res.Value.(map[string]any)
	if m["initVal"] != "from-init" || m["ciLower"] != "initial-mixed" || m["ciUpper"] != "initial-mixed" || m["ciAfter"] != "updated-mixed" {
		t.Fatalf("S08 case-insensitive lookup/write mismatch: %#v", m)
	}
	if m["childOut"] != "DORO_S08_INIT=from-init|MixedCaseVar=updated-mixed|S08_CHILD_ONLY=child-visible" {
		t.Fatalf("S08 child env inheritance mismatch: %q", m["childOut"])
	}
	if _, leaked := os.LookupEnv("S08_CHILD_ONLY"); leaked {
		t.Fatalf("S08_CHILD_ONLY leaked into host process environment")
	}

	evidence.Default().Record(evidence.Record{
		ID:           "S08",
		Layer:        evidence.LayerL0,
		Status:       evidence.StatusPass,
		Env:          evidence.EnvSnapshot{Entry: "hostcap+exec"},
		Expected:     "Ordinary non-secret env vars accessible in process.env, writable per-window without mutating host env, inherited by $ child, with case-insensitive lookup.",
		Actual:       "Initial read, case-insensitive lookup/update, per-window write, and $ child inheritance verified cleanly.",
		SideEffects:  []string{secNotSandboxNote},
		ReproCommand: "go test -race -count=1 ./verify -run TestVerify_S08",
	})
}

// TestVerify_S09 verifies DORO_NESTED recursion guard blocks nested Agent (doro with model,
// -p, acp) at depth 1, --allow-nested allows startup, and pure no-model doro/repl/run are exempt.
func TestVerify_S09(t *testing.T) {
	guardCanonicalEvidence(t, "S09", evidence.LayerL0, 0, "cli+config", "User config precedence, workspace non-relaxation, and zero-module defaults")
	wsDir := t.TempDir()
	const synthKey = "doro-synth-secret-s09-111"

	// ChildEnv sets DORO_NESTED=1 and increments depth cleanly.
	child1 := cli.ChildEnv([]string{"FOO=bar"})
	st1 := cli.DetectNesting(func(k string) string {
		for _, e := range child1 {
			ek, ev, ok := strings.Cut(e, "=")
			if ok && strings.EqualFold(ek, k) {
				return ev
			}
		}
		return ""
	})
	if !st1.Nested || st1.Depth != 1 {
		t.Fatalf("ChildEnv depth 1 mismatch: %+v", st1)
	}

	nestedEnv := secMapEnv(map[string]string{
		cli.EnvNested:  "1",
		"DORO_API_KEY": synthKey,
		"HOME":         t.TempDir(),
	})

	// 1. Nested Agent modes (doro with model, -p, acp) blocked at depth 1 with exit 2.
	for _, tc := range []struct {
		name       string
		args       []string
		zeroStdout bool
	}{
		{"doro_with_model", nil, false},
		{"prompt", []string{"-p", "recursive"}, false},
		{"acp", []string{"acp"}, true},
	} {
		app, stdout, stderr := secNewApp("", nestedEnv)
		app.WorkDir = wsDir
		app.LLMClient = llm.NewMockClient()
		code := app.Run(tc.args)
		if code != 2 {
			t.Fatalf("nested %s exit=%d want 2 (stderr=%q)", tc.name, code, stderr.String())
		}
		if !strings.Contains(stderr.String(), cli.EnvNested) || !strings.Contains(stderr.String(), "--allow-nested") {
			t.Fatalf("nested %s stderr missing guidance: %q", tc.name, stderr.String())
		}
		if tc.zeroStdout && stdout.Len() != 0 {
			t.Fatalf("nested %s wrote to stdout: %q", tc.name, stdout.String())
		}
	}

	// 2. --allow-nested permits startup.
	appAllow, _, errAllow := secNewApp("", nestedEnv)
	appAllow.WorkDir = wsDir
	called := false
	appAllow.AgentHandler = func(context.Context, cli.AgentInvocation) int {
		called = true
		return 0
	}
	if code := appAllow.Run([]string{"-p", "allowed", "--allow-nested"}); code != 0 || !called {
		t.Fatalf("--allow-nested failed: code=%d called=%v stderr=%q", code, called, errAllow.String())
	}

	// 3. Pure no-model doro, repl, and run are EXEMPT from DORO_NESTED=1.
	nestedNoModelEnv := secMapEnv(map[string]string{cli.EnvNested: "1"})
	appPure, outPure, errPure := secNewApp("7 * 6\n", nestedNoModelEnv)
	appPure.WorkDir = wsDir
	if code := appPure.Run([]string{"--no-setup"}); code != 0 || !strings.Contains(outPure.String(), "42") {
		t.Fatalf("pure no-model doro under DORO_NESTED=1 failed: code=%d out=%q err=%q", code, outPure.String(), errPure.String())
	}

	appRepl, outRepl, errRepl := secNewApp("8 * 5\n", nestedNoModelEnv)
	appRepl.WorkDir = wsDir
	if code := appRepl.Run([]string{"repl"}); code != 0 || !strings.Contains(outRepl.String(), "40") {
		t.Fatalf("doro repl under DORO_NESTED=1 failed: code=%d out=%q err=%q", code, outRepl.String(), errRepl.String())
	}

	script := filepath.Join(wsDir, "ok.js")
	secMustWriteFile(t, script, "1 + 2")
	appRun, outRun, errRun := secNewApp("", nestedNoModelEnv)
	appRun.WorkDir = wsDir
	if code := appRun.Run([]string{"run", script}); code != 0 || strings.TrimSpace(outRun.String()) != "3" {
		t.Fatalf("doro run under DORO_NESTED=1 failed: code=%d out=%q err=%q", code, outRun.String(), errRun.String())
	}

	evidence.Default().Record(evidence.Record{
		ID:           "S09",
		Layer:        evidence.LayerL0,
		Status:       evidence.StatusPass,
		Env:          evidence.EnvSnapshot{Entry: "cli"},
		Expected:     "DORO_NESTED=1 blocks nested Agent (doro with model, -p, acp) with exit 2; --allow-nested allows; pure no-model doro/repl/run are exempt.",
		Actual:       "All nested Agent refusals, --allow-nested bypass, and pure no-model exemptions verified.",
		SideEffects:  []string{secNotSandboxNote},
		ReproCommand: "go test -race -count=1 ./verify -run TestVerify_S09",
	})
}

// TestVerify_S10 verifies cross-platform Chinese & space paths end-to-end across
// doro run, fs.*, cd/pwd, glob, $, --modules-dir, and cold archive directory.
func TestVerify_S10(t *testing.T) {
	guardCanonicalEvidence(t, "S10", evidence.LayerL3, 0, "hostcap+cli", "Cross-platform Chinese and space paths across doro run, fs.*, cd/pwd, glob, $, modules-dir, archive")
	base := t.TempDir()
	wsDir := filepath.Join(base, "工作 空间")
	subDir := filepath.Join(wsDir, "子 目录")
	modsDir := filepath.Join(base, "模块 目录")
	archDir := filepath.Join(base, "归档 目录")
	binDir := filepath.Join(base, "工具 目录")

	secMustWriteFile(t, filepath.Join(subDir, "中文 文件.txt"), "初始内容\n第二行\n")
	secMustWriteFile(t, filepath.Join(modsDir, "cnhelper", "index.js"), `exports.wrap = (s) => "【" + s + "】";`)
	helperExe := secBuildHelperExe(t, binDir, "中文 工具")

	scriptPath := filepath.Join(wsDir, "运行 脚本.js")
	secMustWriteFile(t, scriptPath, `
		const h = require("cnhelper");
		const fsp = require("node:fs/promises");
		const fs = require("node:fs");
		const { edit } = require("doro/edit");
		const { grep } = require("doro/grep");
		const origWd = pwd();
		const subWd = cd("子 目录");
		await edit("中文 文件.txt", { target: "初始内容", replacement: "已更新内容" });
		const rd = await fsp.readFile("中文 文件.txt", "utf8");
		const gr = (await grep("已更新内容")).matches.length;
		const gl = fs.globSync("*.txt");
		const argOut = await $`+"`${inputs.exe} args ${inputs.msg}`"+`.json();
		cd(origWd);
		({
			subWd,
			rd: h.wrap(rd.split("\n")[0]),
			gr,
			gl,
			argOut,
			restored: pwd() === origWd,
		})
	`)

	inputsRaw, _ := json.Marshal(map[string]any{
		"exe": helperExe,
		"msg": "你好 世界 路径",
	})
	app, stdout, stderr := secNewApp("", secEmptyEnv)
	if code := app.Run([]string{
		"run",
		"--workdir", wsDir,
		"--modules-dir", modsDir,
		"--inputs", string(inputsRaw),
		"--json",
		scriptPath,
	}); code != 0 {
		t.Fatalf("S10 doro run Chinese+space paths exit=%d stderr=%q stdout=%q", code, stderr.String(), stdout.String())
	}

	var runOut struct {
		Status string         `json:"status"`
		Result map[string]any `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &runOut); err != nil {
		t.Fatalf("unmarshal S10 run --json: %v\nraw=%s", err, stdout.String())
	}
	if runOut.Status != "completed" {
		t.Fatalf("S10 status=%q want completed", runOut.Status)
	}
	res := runOut.Result
	if res["rd"] != "【已更新内容】" || res["gr"] != float64(1) || res["restored"] != true {
		t.Fatalf("S10 fs/modules-dir/cd mismatch: %#v", res)
	}
	if !strings.HasSuffix(res["subWd"].(string), "/子 目录") {
		t.Fatalf("S10 subWd=%q want suffix /子 目录", res["subWd"])
	}
	if !reflect.DeepEqual(res["gl"], []any{"中文 文件.txt"}) {
		t.Fatalf("S10 glob=%#v want [中文 文件.txt]", res["gl"])
	}
	if !reflect.DeepEqual(res["argOut"], []any{"你好 世界 路径"}) {
		t.Fatalf("S10 $ args=%#v want [你好 世界 路径]", res["argOut"])
	}

	// Verify cold archive persistence in Chinese & space archive dir.
	store, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{Dir: archDir})
	if err != nil {
		t.Fatalf("NewFileArchiveStore(Chinese dir): %v", err)
	}
	archSess, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer archSess.Close()
	if _, err := archSess.Submit(context.Background(), mode.Request{Code: `const 标签 = "中文归档";`}); err != nil {
		t.Fatalf("seed archive session: %v", err)
	}
	key := host.SessionKey{Namespace: host.NamespaceForWorkspaces(wsDir), Name: "中文会话"}
	if _, err := store.Save(context.Background(), host.PersistedSession{
		SessionID:    "s10-cn-id",
		Key:          key,
		VMGeneration: 1,
		CWD:          subDir,
	}, host.NewModeVM(archSess)); err != nil {
		t.Fatalf("store.Save in Chinese+space archive dir: %v", err)
	}
	loaded, err := store.Load(context.Background(), key)
	if err != nil || loaded.SessionID != "s10-cn-id" || loaded.CWD != subDir {
		t.Fatalf("store.Load from Chinese+space archive dir failed: loaded=%+v err=%v", loaded, err)
	}

	evidence.Default().Record(evidence.Record{
		ID:           "S10",
		Layer:        evidence.LayerL3,
		Status:       evidence.StatusPass,
		Env:          evidence.EnvSnapshot{Entry: "cli+fs+exec+archive"},
		Expected:     "Chinese & space paths work end-to-end across doro run, fs.*, cd/pwd, glob, $, --modules-dir, and cold archive dir.",
		Actual:       "All 7 Chinese+space path surfaces verified cleanly on " + runtime.GOOS + ".",
		SideEffects:  []string{secNotSandboxNote},
		ReproCommand: "go test -race -count=1 ./verify -run TestVerify_S10",
	})
}
