package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/catalog"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestTUISessionSaveRequiresFSWriteNotExec(t *testing.T) {
	// 1. `doro --cap fs` (NO exec!) enables TUI `session.save(file)` cleanly.
	t.Run("cap_fs_without_exec_allows_session_save", func(t *testing.T) {
		wsDir := t.TempDir()
		script := strings.Join([]string{
			`const x = 21 * 2; x`,
			`const saved = await session.save("transcript.js");`,
			`JSON.stringify({ savedPath: saved.path, hasSave: typeof session.save, hasExec: typeof globalThis.exec, hasDollar: typeof globalThis.$ })`,
			`exit(0)`,
		}, "\n") + "\n"

		app, stdout, stderr := newTestApp(script, emptyEnv)
		app.WorkDir = wsDir
		if code := app.Run([]string{"--no-setup", "--cap", "fs"}); code != ExitOK {
			t.Fatalf("doro --cap fs exit=%d stderr=%q stdout=%q", code, stderr.String(), stdout.String())
		}
		outStr := stdout.String()
		for _, want := range []string{`"hasSave":"function"`, `"hasExec":"undefined"`, `"hasDollar":"undefined"`, `"transcript.js"`} {
			if !strings.Contains(outStr, want) {
				t.Fatalf("doro --cap fs stdout missing %q:\n%s", want, outStr)
			}
		}
		savedBytes, err := os.ReadFile(filepath.Join(wsDir, "transcript.js"))
		if err != nil {
			t.Fatalf("expected session.save to write transcript.js: %v", err)
		}
		if !strings.Contains(string(savedBytes), "const x = 21 * 2") {
			t.Fatalf("unexpected transcript.js content:\n%s", string(savedBytes))
		}
	})

	// 2. `doro --cap fs:read`, `doro --cap none`, and `doro --cap exec` block implicit disk writes via session.save.
	for _, capSpec := range []string{"fs:read", "none", "exec"} {
		t.Run("cap_"+capSpec+"_blocks_session_save", func(t *testing.T) {
			wsDir := t.TempDir()
			script := "JSON.stringify({ hasSave: typeof session.save })\nexit(0)\n"
			app, stdout, stderr := newTestApp(script, emptyEnv)
			app.WorkDir = wsDir
			if code := app.Run([]string{"--no-setup", "--cap", capSpec}); code != ExitOK {
				t.Fatalf("doro --cap %s exit=%d stderr=%q", capSpec, code, stderr.String())
			}
			if !strings.Contains(stdout.String(), `"hasSave":"undefined"`) {
				t.Fatalf("doro --cap %s unexpectedly exposed session.save: %s", capSpec, stdout.String())
			}
		})
	}
}

func TestFSReadExecHonestBoundaryAcrossDoctorMCPHelpAndPrompt(t *testing.T) {
	wsDir := t.TempDir()

	// 1. Offline `doro doctor --cap fs:read,exec` inspects conflicts & summary budget
	// without starting downstream MCP servers and never claims the window is read-only.
	t.Run("doctor_fs_read_exec_offline_and_not_readonly", func(t *testing.T) {
		app, out, stderr := doctorFixture(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			t.Error("doctor must not connect to downstream MCP server")
			w.WriteHeader(http.StatusForbidden)
		}))
		defer srv.Close()

		code := app.Run([]string{
			"doctor",
			"--cap", "fs:read,exec",
			"--mcp-server", "svc=" + srv.URL + "/mcp",
			"--no-archive",
		})
		if code != 0 || stderr.Len() != 0 {
			t.Fatalf("doctor --cap fs:read,exec exit=%d stderr=%q out=%q", code, stderr.String(), out.String())
		}
		report := out.String()
		requireDoctorOutput(t, report,
			"PASS  capabilities",
			"host_caps=3, downstream=1",
			"5 module names visible",
			"PASS  summary",
		)
		if strings.Contains(strings.ToLower(report), "read-only") {
			t.Fatalf("doctor --cap fs:read,exec must not label window read-only:\n%s", report)
		}
	})

	// 2. MCP `run_code` description, Server Instructions, and in-window `help()` for `fs:read,exec`
	// never label the window read-only, stay within summary budget, and distinguish PathGuard vs OS sandbox.
	t.Run("mcp_fs_read_exec_description_and_help_not_readonly", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		caps := hostcap.HostCaps{FS: hostcap.FSRead, Exec: true}.Normalize()
		buildRes, err := hostcap.Build(ctx, caps, hostcap.ApplyOptions{
			WorkDir:        wsDir,
			ConfineWorkDir: true,
			TrustMode:      true,
		}, nil)
		if err != nil {
			t.Fatalf("hostcap.Build: %v", err)
		}
		defer buildRes.Close()

		summary := catalog.CapabilitySummaryWithBudget(buildRes.Registry, nil, catalog.SummaryBytes)
		if len(summary) == 0 || len(summary) > catalog.SummaryBytes {
			t.Fatalf("summary length %d outside (0, %d]: %q", len(summary), catalog.SummaryBytes, summary)
		}
		if strings.Contains(strings.ToLower(summary), "read-only") || strings.Contains(strings.ToLower(summary), "preset") {
			t.Fatalf("summary for fs:read,exec should not say read-only or preset: %q", summary)
		}

		srv, err := mcpserver.New(mcpserver.Config{
			TrustMode:               true,
			HostCaps:                caps,
			BootstrapScripts:        buildRes.BootstrapScripts,
			MisuseHints:             buildRes.MisuseHints,
			UnavailableCapabilities: buildRes.UnavailableCapabilities,
			Modules:                 buildRes.Registry,
			WorkDirs:                []string{wsDir},
			DisableArchive:          true,
		})
		if err != nil {
			t.Fatalf("mcpserver.New: %v", err)
		}
		defer srv.Close()

		tServer, tClient := mcp.NewInMemoryTransports()
		srvErr := make(chan error, 1)
		go func() { srvErr <- srv.ServeTransport(ctx, tServer) }()
		client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
		cs, err := client.Connect(ctx, tClient, nil)
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		defer func() {
			_ = cs.Close()
			cancel()
			<-srvErr
		}()

		list, err := cs.ListTools(ctx, nil)
		if err != nil || len(list.Tools) != 1 {
			t.Fatalf("ListTools: %v, %v", list, err)
		}
		for label, text := range map[string]string{
			"tool.description":    list.Tools[0].Description,
			"server.instructions": cs.InitializeResult().Instructions,
		} {
			low := strings.ToLower(text)
			if strings.Contains(low, "read-only") || strings.Contains(low, "presets (") || strings.Contains(low, "mounted modules (coding") {
				t.Fatalf("%s for fs:read,exec must not claim read-only or preset names:\n%s", label, text)
			}
			if !strings.Contains(text, "mounted modules (exec, fs, workspace)") {
				t.Fatalf("%s missing mounted modules (exec, fs, workspace):\n%s", label, text)
			}
		}

		callRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
			Name: mcpserver.RunCodeToolName,
			Arguments: map[string]any{
				"code": `({ top: help(), fsHelp: help("fs"), execHelp: help("exec"), avail: require.available() })`,
			},
		})
		if err != nil || callRes.IsError {
			t.Fatalf("CallTool help: err=%v res=%+v", err, callRes)
		}
		raw, _ := callRes.StructuredContent.(map[string]any)
		resMap, _ := raw["result"].(map[string]any)
		fsHelp, _ := resMap["fsHelp"].(string)
		topHelp, _ := resMap["top"].(string)
		if strings.Contains(strings.ToLower(fsHelp), "read-only") || strings.Contains(strings.ToLower(topHelp), "read-only") {
			t.Fatalf("help() / help(\"fs\") under fs:read,exec must not say read-only:\ntop=%s\nfs=%s", topHelp, fsHelp)
		}
		if !strings.Contains(fsHelp, "PathGuard") || !strings.Contains(fsHelp, "OS sandbox") {
			t.Fatalf("help(\"fs\") under fs:read,exec should distinguish PathGuard from OS sandbox:\n%s", fsHelp)
		}
	})

	// 3. MCP `doro mcp --cap env` advertises mounted package `process` cleanly.
	t.Run("mcp_env_only_advertises_process", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		caps := hostcap.HostCaps{Env: true}
		buildRes, err := hostcap.Build(ctx, caps, hostcap.ApplyOptions{
			WorkDir:   wsDir,
			TrustMode: true,
		}, nil)
		if err != nil {
			t.Fatalf("hostcap.Build: %v", err)
		}
		defer buildRes.Close()

		srv, err := mcpserver.New(mcpserver.Config{
			TrustMode:      true,
			HostCaps:       caps,
			Modules:        buildRes.Registry,
			WorkDirs:       []string{wsDir},
			DisableArchive: true,
		})
		if err != nil {
			t.Fatalf("mcpserver.New: %v", err)
		}
		defer srv.Close()

		tServer, tClient := mcp.NewInMemoryTransports()
		srvErr := make(chan error, 1)
		go func() { srvErr <- srv.ServeTransport(ctx, tServer) }()
		client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
		cs, err := client.Connect(ctx, tClient, nil)
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		defer func() {
			_ = cs.Close()
			cancel()
			<-srvErr
		}()

		list, err := cs.ListTools(ctx, nil)
		if err != nil || len(list.Tools) != 1 {
			t.Fatalf("ListTools: %v, %v", list, err)
		}
		desc := list.Tools[0].Description
		if !strings.Contains(desc, "mounted packages (process)") || strings.Contains(desc, "fs") || strings.Contains(desc, "exec") {
			t.Fatalf("unexpected env-only MCP description:\n%s", desc)
		}
	})

	// 4. Agent system prompt for `fs:read,exec` never describes window as read-only,
	// distinguishes PathGuard from OS sandboxing, and does NOT infer HostCaps from RegisteredModules.
	t.Run("agent_prompt_fs_read_exec_and_no_module_inference", func(t *testing.T) {
		eff := EffectiveConfig{
			Mode:              ModePrompt,
			HostCaps:          []string{"fs:read", "exec", "env"},
			RegisteredModules: []string{"exec", "fs", "workspace"},
			WorkDir:           wsDir,
			ConfineWorkDir:    true,
		}
		sp := buildAgentSystemPrompt(eff, "")
		if strings.Contains(strings.ToLower(sp), "read-only") {
			t.Fatalf("Agent system prompt for fs:read,exec must not say read-only:\n%s", sp)
		}
		for _, want := range []string{
			"Host capabilities [fs:read, exec, env]",
			"PathGuard",
			"OS sandbox",
			"Promise.all",
			".nothrow()",
			"Workspace hygiene:",
			"Reporting discipline:",
		} {
			if !strings.Contains(sp, want) {
				t.Errorf("fs:read,exec prompt missing %q:\n%s", want, sp)
			}
		}
		for _, forbidden := range []string{"fs.write", "fs.edit", "fs.remove"} {
			if strings.Contains(sp, forbidden) {
				t.Errorf("fs:read,exec prompt leaked write method %q:\n%s", forbidden, sp)
			}
		}

		// Empty HostCaps with RegisteredModules=["fs","exec"] must NOT infer FullLocal()!
		spNoInfer := buildAgentSystemPrompt(EffectiveConfig{
			Mode:              ModePrompt,
			HostCaps:          []string{},
			RegisteredModules: []string{"fs", "exec"},
		}, "")
		if strings.Contains(spNoInfer, "Host capabilities [") || strings.Contains(spNoInfer, "fs.write") {
			t.Fatalf("buildAgentSystemPrompt must not infer HostCaps from RegisteredModules:\n%s", spNoInfer)
		}
	})
}

func TestMissingCapabilityGuidanceProcessAndPromptZeroCaps(t *testing.T) {
	wsDir := t.TempDir()

	// 1. help("process"), help("process.env"), and require("process") guidance in:
	//    - non-run fs:read (process absent, workspace present -> pwd() + --cap env / --cap exec)
	//    - non-run none (process absent, workspace absent -> --cap env / --cap exec)
	//    - run --cap none (process present without env -> help("process") + help("process.env"))
	t.Run("nonrun_fs_read_process_guidance", func(t *testing.T) {
		ctx := context.Background()
		caps := hostcap.ReadOnly()
		buildRes, err := hostcap.Build(ctx, caps, hostcap.ApplyOptions{WorkDir: wsDir}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer buildRes.Close()

		srv, err := mcpserver.New(mcpserver.Config{
			TrustMode:               true,
			HostCaps:                caps,
			BootstrapScripts:        buildRes.BootstrapScripts,
			MisuseHints:             buildRes.MisuseHints,
			UnavailableCapabilities: buildRes.UnavailableCapabilities,
			Modules:                 buildRes.Registry,
			WorkDirs:                []string{wsDir},
			DisableArchive:          true,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer srv.Close()

		runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		tServer, tClient := mcp.NewInMemoryTransports()
		srvErr := make(chan error, 1)
		go func() { srvErr <- srv.ServeTransport(runCtx, tServer) }()
		client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
		cs, err := client.Connect(runCtx, tClient, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = cs.Close()
			cancel()
			<-srvErr
		}()

		res, err := cs.CallTool(runCtx, &mcp.CallToolParams{
			Name: mcpserver.RunCodeToolName,
			Arguments: map[string]any{
				"code": `(() => {
					let reqErr = "";
					try { require("process"); } catch (e) { reqErr = String(e.message || e); }
					return { p: help("process"), env: help("process.env"), reqErr };
				})()`,
			},
		})
		if err != nil || res.IsError {
			t.Fatalf("CallTool failed: err=%v res=%+v", err, res)
		}
		raw, _ := res.StructuredContent.(map[string]any)
		m, _ := raw["result"].(map[string]any)
		for _, want := range []string{"--cap env", "--cap exec", "pwd()"} {
			if !strings.Contains(m["p"].(string), want) {
				t.Errorf("help(\"process\") in fs:read missing %q: %q", want, m["p"])
			}
			if !strings.Contains(m["reqErr"].(string), want) {
				t.Errorf("require(\"process\") in fs:read missing %q: %q", want, m["reqErr"])
			}
		}
		for _, want := range []string{"--cap env", "--cap exec"} {
			if !strings.Contains(m["env"].(string), want) {
				t.Errorf("help(\"process.env\") in fs:read missing %q: %q", want, m["env"])
			}
		}
	})

	t.Run("nonrun_none_process_guidance", func(t *testing.T) {
		ctx := context.Background()
		buildRes, err := hostcap.Build(ctx, hostcap.None(), hostcap.ApplyOptions{WorkDir: wsDir}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer buildRes.Close()

		srv, err := mcpserver.New(mcpserver.Config{
			TrustMode:               true,
			HostCaps:                hostcap.None(),
			MisuseHints:             buildRes.MisuseHints,
			UnavailableCapabilities: buildRes.UnavailableCapabilities,
			Modules:                 buildRes.Registry,
			WorkDirs:                []string{wsDir},
			DisableArchive:          true,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer srv.Close()

		runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		tServer, tClient := mcp.NewInMemoryTransports()
		srvErr := make(chan error, 1)
		go func() { srvErr <- srv.ServeTransport(runCtx, tServer) }()
		client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
		cs, err := client.Connect(runCtx, tClient, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = cs.Close()
			cancel()
			<-srvErr
		}()

		res, err := cs.CallTool(runCtx, &mcp.CallToolParams{
			Name: mcpserver.RunCodeToolName,
			Arguments: map[string]any{
				"code": `(() => {
					let reqErr = "";
					try { require("process"); } catch (e) { reqErr = String(e.message || e); }
					return { p: help("process"), env: help("process.env"), reqErr };
				})()`,
			},
		})
		if err != nil || res.IsError {
			t.Fatalf("CallTool failed: err=%v res=%+v", err, res)
		}
		raw, _ := res.StructuredContent.(map[string]any)
		m, _ := raw["result"].(map[string]any)
		for _, field := range []string{"p", "env", "reqErr"} {
			got := m[field].(string)
			if !strings.Contains(got, "--cap env") || !strings.Contains(got, "--cap exec") {
				t.Errorf("zero-cap %s missing --cap env/--cap exec guidance: %q", field, got)
			}
		}
	})

	// 2. `doro -p` with zero optional host caps guides the model to tell the user which --cap flag is needed.
	t.Run("prompt_zero_caps_guides_cap_flags", func(t *testing.T) {
		var capturedSystem string
		app, _, stderr := newTestApp("", emptyEnv)
		app.WorkDir = wsDir
		app.LLMClient = llm.ClientFunc(func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			capturedSystem = req.System
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "Please rerun with --cap fs:read"})
			return llm.Response{Model: "m1", Content: "Please rerun with --cap fs:read", StopReason: llm.StopReasonEndTurn}, nil
		})
		if code := app.Run([]string{"-p", "list files in this repo"}); code != ExitOK {
			t.Fatalf("doro -p exit=%d stderr=%q", code, stderr.String())
		}
		for _, want := range []string{"Mounted capabilities: none", "--cap fs:read", "--cap fs,exec", "--cap env"} {
			if !strings.Contains(capturedSystem, want) {
				t.Fatalf("-p zero-cap system prompt missing %q:\n%s", want, capturedSystem)
			}
		}
	})

	t.Run("prompt_zero_host_caps_with_modules_dir_still_guides_cap_flags", func(t *testing.T) {
		modsDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(modsDir, "calc.js"), []byte(`exports.add = (a, b) => a + b`), 0o600); err != nil {
			t.Fatal(err)
		}
		var capturedSystem string
		app, _, stderr := newTestApp("", emptyEnv)
		app.WorkDir = wsDir
		app.LLMClient = llm.ClientFunc(func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			capturedSystem = req.System
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "ok"})
			return llm.Response{Model: "m1", Content: "ok", StopReason: llm.StopReasonEndTurn}, nil
		})
		if code := app.Run([]string{"-p", "read a file", "--modules-dir", modsDir}); code != ExitOK {
			t.Fatalf("doro -p --modules-dir exit=%d stderr=%q", code, stderr.String())
		}
		for _, want := range []string{"Built-in host capabilities: none", "--cap fs:read", "--cap fs,exec", "--cap env"} {
			if !strings.Contains(capturedSystem, want) {
				t.Fatalf("-p zero-host-cap + modules-dir system prompt missing %q:\n%s", want, capturedSystem)
			}
		}
	})
}
