package cli

import (
	"context"
	"encoding/json"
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
	"github.com/klarkxy/doro/mode"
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
			err := <-srvErr
			_ = err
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
			for _, want := range []string{
				"mounted modules (exec, fs, workspace)",
				"mounted packages ($, process)",
				"PathGuard",
				"OS sandbox",
				"modify host files",
			} {
				if !strings.Contains(text, want) {
					t.Fatalf("%s missing %q:\n%s", label, want, text)
				}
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
		for _, want := range []string{"PathGuard", "exec cwd checks", "OS sandbox"} {
			if !strings.Contains(fsHelp, want) {
				t.Fatalf("help(\"fs\") under fs:read,exec missing %q:\n%s", want, fsHelp)
			}
		}
	})

	// 2b. MCP `doro mcp --cap fs:read,env --max-summary-bytes 64` advertises BOTH native modules AND builtin packages.
	t.Run("mcp_fs_read_env_advertises_both_native_and_builtin_packages", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		caps := hostcap.HostCaps{FS: hostcap.FSRead, Env: true}.Normalize()
		buildRes, err := hostcap.Build(ctx, caps, hostcap.ApplyOptions{
			WorkDir:   wsDir,
			TrustMode: true,
		}, nil)
		if err != nil {
			t.Fatalf("hostcap.Build: %v", err)
		}
		defer buildRes.Close()

		srv, err := mcpserver.New(mcpserver.Config{
			TrustMode:       true,
			HostCaps:        caps,
			Modules:         buildRes.Registry,
			WorkDirs:        []string{wsDir},
			MaxSummaryBytes: 64,
			DisableArchive:  true,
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
			err := <-srvErr
			_ = err
		}()

		list, err := cs.ListTools(ctx, nil)
		if err != nil || len(list.Tools) != 1 {
			t.Fatalf("ListTools: %v, %v", list, err)
		}
		for label, text := range map[string]string{
			"tool.description":    list.Tools[0].Description,
			"server.instructions": cs.InitializeResult().Instructions,
		} {
			if !strings.Contains(text, "mounted modules (fs, workspace)") || !strings.Contains(text, "mounted packages (process)") {
				t.Fatalf("%s dropped mounted modules or packages:\n%s", label, text)
			}
		}
	})

	// 2c. MCP `doro mcp --cap exec` (without fs) omits fs APIs from the execution boundary note.
	t.Run("mcp_exec_without_fs_boundary_note_omits_fs", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		caps := hostcap.HostCaps{Exec: true}.Normalize()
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
			err := <-srvErr
			_ = err
		}()

		list, err := cs.ListTools(ctx, nil)
		if err != nil || len(list.Tools) != 1 {
			t.Fatalf("ListTools: %v, %v", list, err)
		}
		for label, text := range map[string]string{
			"tool.description":    list.Tools[0].Description,
			"server.instructions": cs.InitializeResult().Instructions,
		} {
			for _, want := range []string{
				"mounted modules (exec, workspace)",
				"mounted packages ($, process)",
				"PathGuard restricts exec cwd checks",
				"OS sandbox",
				"read or modify host files",
			} {
				if !strings.Contains(text, want) {
					t.Fatalf("%s missing %q:\n%s", label, want, text)
				}
			}
			for _, forbidden := range []string{"fs APIs", "fs inspection"} {
				if strings.Contains(text, forbidden) {
					t.Fatalf("%s for --cap exec (without fs) must not mention %q:\n%s", label, forbidden, text)
				}
			}
		}
	})

	// 2d. Custom non-builtin "exec"/"fs" modules without built-in HostCaps MUST NOT advertise PathGuard/exec boundaries.
	t.Run("mcp_custom_exec_module_without_builtin_hostcaps_omits_boundary", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			caps hostcap.HostCaps
		}{
			{"zero_caps_custom_exec_and_fs", hostcap.None()},
			{"declared_caps_but_non_builtin_registry", hostcap.FullLocal()},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				reg := mode.NewStaticRegistry(nil)
				if err := reg.RegisterNative("exec", map[string]any{}); err != nil {
					t.Fatal(err)
				}
				if err := reg.RegisterNative("fs", map[string]any{}); err != nil {
					t.Fatal(err)
				}
				srv, err := mcpserver.New(mcpserver.Config{
					TrustMode:      true,
					HostCaps:       tc.caps,
					Modules:        reg,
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
					err := <-srvErr
					_ = err
				}()

				list, err := cs.ListTools(ctx, nil)
				if err != nil || len(list.Tools) != 1 {
					t.Fatalf("ListTools: %v, %v", list, err)
				}
				for label, text := range map[string]string{
					"tool.description":    list.Tools[0].Description,
					"server.instructions": cs.InitializeResult().Instructions,
				} {
					if strings.Contains(text, "Execution boundary:") || strings.Contains(text, "PathGuard") {
						t.Fatalf("%s falsely advertised built-in PathGuard/exec boundary for custom non-builtin registry:\n%s", label, text)
					}
				}
			})
		}

		// Built-in exec-only + extra custom "fs" module: boundary note must NOT claim PathGuard restricts custom fs APIs.
		t.Run("builtin_exec_plus_custom_fs_omits_fs_apis_from_boundary", func(t *testing.T) {
			ctx2, cancel2 := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel2()

			caps := hostcap.HostCaps{Exec: true}.Normalize()
			buildRes, err := hostcap.Build(ctx2, caps, hostcap.ApplyOptions{WorkDir: wsDir, TrustMode: true}, nil)
			if err != nil {
				t.Fatalf("hostcap.Build: %v", err)
			}
			defer buildRes.Close()
			if err := buildRes.Static.RegisterNative("fs", map[string]any{}); err != nil {
				t.Fatalf("register custom fs: %v", err)
			}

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
			go func() { srvErr <- srv.ServeTransport(ctx2, tServer) }()
			client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
			cs, err := client.Connect(ctx2, tClient, nil)
			if err != nil {
				t.Fatalf("Connect: %v", err)
			}
			defer func() {
				_ = cs.Close()
				cancel2()
				err := <-srvErr
				_ = err
			}()

			list, err := cs.ListTools(ctx2, nil)
			if err != nil || len(list.Tools) != 1 {
				t.Fatalf("ListTools: %v, %v", list, err)
			}
			for label, text := range map[string]string{
				"tool.description":    list.Tools[0].Description,
				"server.instructions": cs.InitializeResult().Instructions,
			} {
				if !strings.Contains(text, "PathGuard restricts exec cwd checks") {
					t.Fatalf("%s missing exec cwd boundary note:\n%s", label, text)
				}
				if strings.Contains(text, "fs APIs") || strings.Contains(text, "fs inspection") {
					t.Fatalf("%s falsely claimed PathGuard restricts custom fs module:\n%s", label, text)
				}
			}
		})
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
			err := <-srvErr
			_ = err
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
			err := <-srvErr
			_ = err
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
			err := <-srvErr
			_ = err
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
		for _, want := range []string{
			"Built-in host capabilities: none",
			"unless an already-mounted MCP or custom module",
			"--cap fs:read",
			"--cap fs,exec",
			"--cap env",
		} {
			if !strings.Contains(capturedSystem, want) {
				t.Fatalf("-p zero-host-cap + modules-dir system prompt missing %q:\n%s", want, capturedSystem)
			}
		}
	})

	t.Run("prompt_zero_host_caps_with_shadowed_fs_does_not_suggest_fs_cap", func(t *testing.T) {
		var capturedSystem string
		app, _, stderr := newTestApp("", emptyEnv)
		app.WorkDir = wsDir
		app.ExtraNativeModules = []mode.NativeModule{{
			Name:        "fs",
			Description: "custom virtual fs",
			Exports:     map[string]any{"tag": "custom-fs"},
		}}
		app.LLMClient = llm.ClientFunc(func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			capturedSystem = req.System
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "ok"})
			return llm.Response{Model: "m1", Content: "ok", StopReason: llm.StopReasonEndTurn}, nil
		})
		if code := app.Run([]string{"-p", "inspect files"}); code != ExitOK {
			t.Fatalf("doro -p shadowed fs exit=%d stderr=%q", code, stderr.String())
		}
		for _, forbidden := range []string{"--cap fs:read", "--cap fs,exec"} {
			if strings.Contains(capturedSystem, forbidden) {
				t.Fatalf("-p with custom fs module must not suggest shadowed %q:\n%s", forbidden, capturedSystem)
			}
		}
		for _, want := range []string{"Built-in host capabilities: none", "custom module fs", "--cap exec", "--cap env"} {
			if !strings.Contains(capturedSystem, want) {
				t.Fatalf("-p with custom fs module missing %q:\n%s", want, capturedSystem)
			}
		}
	})

	// 3. `run --cap none` mounts built-in process without env: help("process") describes built-in process
	// while help("process.env") preserves the unavailable capability hint.
	t.Run("run_none_process_and_env_guidance", func(t *testing.T) {
		script := filepath.Join(wsDir, "check_help.js")
		body := `console.log(JSON.stringify({ top: help(), proc: help("process"), env: help("process.env") }));`
		if err := os.WriteFile(script, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		app, stdout, stderr := newTestApp("", emptyEnv)
		app.WorkDir = wsDir
		if code := app.Run([]string{"run", "--cap", "none", script}); code != ExitOK {
			t.Fatalf("doro run --cap none exit=%d stderr=%q", code, stderr.String())
		}
		firstLine, _, _ := strings.Cut(strings.TrimSpace(stdout.String()), "\n")
		var got struct {
			Top  string `json:"top"`
			Proc string `json:"proc"`
			Env  string `json:"env"`
		}
		if err := json.Unmarshal([]byte(firstLine), &got); err != nil {
			t.Fatalf("unmarshal run --cap none help JSON: %v\nraw=%q", err, stdout.String())
		}
		for _, want := range []string{"argv", "stdin", "cwd", "platform", "exit"} {
			if !strings.Contains(got.Proc, want) {
				t.Errorf("help(\"process\") missing %q: %q", want, got.Proc)
			}
		}
		if strings.Contains(strings.ToLower(got.Proc), "process: unavailable") {
			t.Errorf("help(\"process\") must not mark built-in process unavailable: %q", got.Proc)
		}
		for _, want := range []string{"process.env", "unavailable", "--cap env", "--cap exec"} {
			if !strings.Contains(got.Env, want) {
				t.Errorf("help(\"process.env\") missing %q: %q", want, got.Env)
			}
		}
		if !strings.Contains(got.Top, "- process (") || !strings.Contains(got.Top, "- process.env: unavailable") {
			t.Errorf("help() unexpected for run --cap none:\n%s", got.Top)
		}
	})

	// 4. External/local `process` module via --modules-dir or ExtraNativeModules MUST NOT be hidden by unavailableCaps.
	t.Run("local_modules_dir_process_not_hidden_by_unavailable_caps", func(t *testing.T) {
		modsDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(modsDir, "process.js"), []byte(`exports.ping = () => "local-process-ok";`), 0o600); err != nil {
			t.Fatal(err)
		}
		app, stdout, stderr := newTestApp("JSON.stringify({ top: help(), proc: help('process'), res: require('process').ping() })\nexit(0)\n", emptyEnv)
		app.WorkDir = wsDir
		if code := app.Run([]string{"--no-setup", "--cap", "none", "--modules-dir", modsDir}); code != ExitOK {
			t.Fatalf("doro --cap none --modules-dir exit=%d stderr=%q stdout=%q", code, stderr.String(), stdout.String())
		}
		out := stdout.String()
		if !strings.Contains(out, "local-process-ok") {
			t.Fatalf("local process.js did not execute: %s", out)
		}
		if strings.Contains(out, "Unavailable capabilities:") || strings.Contains(out, "process: unavailable") {
			t.Fatalf("unavailableCaps shadowed mounted local process.js:\n%s", out)
		}
		if !strings.Contains(out, "(package, not yet loaded)") || !strings.Contains(out, "- process (package)") {
			t.Fatalf("help(\"process\") did not describe local module:\n%s", out)
		}
	})

	t.Run("extra_native_process_not_hidden_by_unavailable_caps", func(t *testing.T) {
		app, stdout, stderr := newTestApp("JSON.stringify({ top: help(), proc: help('process'), res: require('process').tag })\nexit(0)\n", emptyEnv)
		app.WorkDir = wsDir
		app.ExtraNativeModules = []mode.NativeModule{{
			Name:        "process",
			Description: "custom embedder process helper",
			Exports:     map[string]any{"tag": "embedder-proc"},
		}}
		if code := app.Run([]string{"--no-setup", "--cap", "none"}); code != ExitOK {
			t.Fatalf("doro --cap none ExtraNativeModules exit=%d stderr=%q stdout=%q", code, stderr.String(), stdout.String())
		}
		out := stdout.String()
		if !strings.Contains(out, "embedder-proc") || !strings.Contains(out, "custom embedder process helper") {
			t.Fatalf("ExtraNativeModules process help missing: %s", out)
		}
		if strings.Contains(out, "Unavailable capabilities:") || strings.Contains(out, "process: unavailable") {
			t.Fatalf("unavailableCaps shadowed mounted ExtraNativeModules process:\n%s", out)
		}
	})
}
