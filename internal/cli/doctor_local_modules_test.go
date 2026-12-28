package cli

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/mode"
)

func writeDoctorModule(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestDoctorLocalModuleSubpaths(t *testing.T) {
	endpoint := httptest.NewUnstartedServer(http.NotFoundHandler())
	endpoint.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			t.Error("doctor connected to a downstream server")
		}
	}
	endpoint.Start()
	defer endpoint.Close()

	for _, tc := range []struct {
		name, pkg, export   string
		protected, conflict bool
	}{
		{"downstream", "mcp", "./svc", false, true},
		{"builtin package", "process", "./index.js", false, true},
		{"not exported", "mcp", "./other", false, false},
		{"protected target", "mcp", "./svc", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, out, stderr := doctorFixture(t)
			cfg := MCPConfigFile{ModulesDir: "private-modules"}
			if tc.pkg == "mcp" {
				cfg.MCPServers = []string{"svc=" + endpoint.URL + "/private"}
			} else {
				cfg.HostCaps = json.RawMessage(`["fs","exec"]`)
			}
			dir := filepath.Join(app.WorkDir, cfg.ModulesDir, tc.pkg)
			// The manifest hides both the root index and any undeclared file.
			writeDoctorModule(t, dir, "package.json", `{"exports":{"`+tc.export+`":"./private-entry.js"}}`)
			for _, file := range []string{"index.js", "svc.js", "private-entry.js"} {
				writeDoctorModule(t, dir, file, `throw new Error("private-script")`)
			}
			if tc.protected {
				cfg.Guardrails = &MCPGuardrailsJSON{ProtectedPaths: []string{tc.pkg + "/private-entry.js"}}
			}
			data, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			writeDoctorModule(t, app.WorkDir, "private.json", string(data))
			exit := app.Run([]string{"doctor", "--mcp-config", filepath.Join(app.WorkDir, "private.json")})
			report := out.String()
			if stderr.Len() != 0 || strings.Contains(report, app.WorkDir) || strings.Contains(report, "private") ||
				strings.Contains(report, "svc") || strings.Contains(report, endpoint.URL) {
				t.Fatal("doctor exposed a private declaration, endpoint or path")
			}
			if tc.conflict {
				if exit != 1 || strings.Contains(report, "PASS  capabilities") {
					t.Fatalf("missed local subpath conflict, exit %d: %s", exit, report)
				}
				requireDoctorOutput(t, report, "FAIL  capabilities  Local module name conflict", "SKIP  summary")
			} else {
				if exit != 0 || strings.Contains(report, "SKIP  local conflicts") {
					t.Fatalf("unresolvable subpath was not a verified miss, exit %d: %s", exit, report)
				}
				requireDoctorOutput(t, report, "PASS  capabilities", "local modules=0", "0 module names visible")
			}
		})
	}
}

func TestDoctorLocalConflictBudget(t *testing.T) {
	app, out, _ := doctorFixture(t)
	flags := DefaultCommonFlagsForMode(ModeMCP)
	flags.WorkDir = app.WorkDir
	flags.ModulesDir = filepath.Join(app.WorkDir, "private-modules")
	flags.HostCaps = hostcap.ReadOnly()
	flags.MCPServers = []string{"svc=stdio:private"}
	writeDoctorModule(t, flags.ModulesDir, "mcp/package.json", `{"exports":{"./svc":"./private.js"}}`)
	writeDoctorModule(t, flags.ModulesDir, "mcp/private.js", "throw Error('private-script')")
	writeDoctorModule(t, flags.ModulesDir, "visible-private.js", "")

	// One verified miss on "fs" (sorted before "mcp/svc") consumes the entire
	// 1 MiB manifest budget, leaving mcp, mcp/svc, session, and workspace unchecked.
	const manifest = `{"exports":{}}`
	fsManifest := filepath.Join(flags.ModulesDir, "node_modules/fs/package.json")
	writeDoctorModule(t, flags.ModulesDir, "node_modules/fs/package.json",
		manifest+strings.Repeat(" ", (1<<20)-len(manifest)))
	report := doctorReport{out: out}
	report.capabilities(app.readDoctorCapabilities(flags))
	if report.exit != 0 || strings.Contains(out.String(), "private") || strings.Contains(out.String(), "svc") ||
		strings.Contains(out.String(), app.WorkDir) || strings.Contains(out.String(), "No conflicts") {
		t.Fatalf("unexpected local conflict report: %s", out)
	}
	requireDoctorOutput(t, out.String(), "PASS  capabilities", "local modules=1",
		"SKIP  local conflicts  Unverified against local modules (names=4)", "0 filtered by the catalog, 2 unverified")

	// Moving the 1 MiB manifest to "workspace" (sorted after "mcp/svc") lets the
	// probe reach mcp/svc before exhausting budget and detect the collision.
	if err := os.Remove(fsManifest); err != nil {
		t.Fatal(err)
	}
	writeDoctorModule(t, flags.ModulesDir, "node_modules/workspace/package.json",
		manifest+strings.Repeat(" ", (1<<20)-len(manifest)))
	if _, problem := app.readDoctorCapabilities(flags); !strings.Contains(problem, "Local module name conflict") {
		t.Fatalf("missed earlier downstream conflict: %q", problem)
	}

	// The independent top-level listing can still prove a collision when
	// the exact-name probe runs out of budget before reaching session.
	writeDoctorModule(t, flags.ModulesDir, "node_modules/fs/package.json",
		manifest+strings.Repeat(" ", (1<<20)-len(manifest)))
	writeDoctorModule(t, flags.ModulesDir, "session.js", "")
	if _, problem := app.readDoctorCapabilities(flags); !strings.Contains(problem, "Local module name conflict") {
		t.Fatalf("lost listed conflict after probe exhaustion: %q", problem)
	}
}

func TestDoctorReservedInternalAndExtraNativeModules(t *testing.T) {
	t.Run("local_doro_internal_process_conflict_when_process_mounted", func(t *testing.T) {
		app, out, stderr := doctorFixture(t)
		modDir := filepath.Join(app.WorkDir, "private-modules")
		writeDoctorModule(t, modDir, "doro/package.json", `{"exports":{"./internal/process":"./private-entry.js"}}`)
		writeDoctorModule(t, modDir, "doro/private-entry.js", `throw new Error("private-script")`)

		exit := app.Run([]string{"doctor", "--cap", "fs,exec", "--modules-dir", modDir, "--no-archive"})
		report := out.String()
		if exit != 1 || stderr.Len() != 0 {
			t.Fatalf("expected conflict exit 1, got exit=%d out=%s stderr=%s", exit, report, stderr.String())
		}
		if strings.Contains(report, "private") || strings.Contains(report, "doro/internal/process") {
			t.Fatalf("doctor leaked private name in report: %s", report)
		}
		requireDoctorOutput(t, report, "FAIL  capabilities  Local module name conflict", "SKIP  summary")

		// Without process mounted (readonly), doro/internal/process is not reserved for conflict.
		app2, out2, stderr2 := doctorFixture(t)
		modDir2 := filepath.Join(app2.WorkDir, "private-modules")
		writeDoctorModule(t, modDir2, "doro/package.json", `{"exports":{"./internal/process":"./private-entry.js"}}`)
		writeDoctorModule(t, modDir2, "doro/private-entry.js", `throw new Error("private-script")`)
		if exit2 := app2.Run([]string{"doctor", "--cap", "fs:read", "--modules-dir", modDir2, "--no-archive"}); exit2 != 0 || stderr2.Len() != 0 {
			t.Fatalf("expected readonly without process to pass, got exit=%d out=%s stderr=%s", exit2, out2.String(), stderr2.String())
		}
	})

	t.Run("extra_native_module_reserved_and_invalid_rejected", func(t *testing.T) {
		for _, bad := range []string{"doro/internal/process", "../private-bad"} {
			app, out, stderr := doctorFixture(t)
			app.ExtraNativeModules = []mode.NativeModule{{Name: bad}}
			exit := app.Run([]string{"doctor", "--no-archive"})
			report := out.String()
			if exit != 1 || stderr.Len() != 0 {
				t.Fatalf("bad=%q: expected exit 1, got exit=%d out=%s stderr=%s", bad, exit, report, stderr.String())
			}
			if strings.Contains(report, "private") || strings.Contains(report, "doro/internal/process") {
				t.Fatalf("bad=%q: leaked private name in report: %s", bad, report)
			}
			requireDoctorOutput(t, report, "FAIL  capabilities  Invalid extra native module name")
		}
	})

	t.Run("extra_native_module_local_and_mcp_conflicts", func(t *testing.T) {
		app, out, stderr := doctorFixture(t)
		app.ExtraNativeModules = []mode.NativeModule{{Name: "private-ext"}}
		modDir := filepath.Join(app.WorkDir, "mods")
		writeDoctorModule(t, modDir, "private-ext.js", `throw new Error("private")`)
		exit := app.Run([]string{"doctor", "--modules-dir", modDir, "--no-archive"})
		report := out.String()
		if exit != 1 || stderr.Len() != 0 || strings.Contains(report, "private") {
			t.Fatalf("local extra conflict: exit=%d out=%s stderr=%s", exit, report, stderr.String())
		}
		requireDoctorOutput(t, report, "FAIL  capabilities  Local module name conflict")

		app2, out2, stderr2 := doctorFixture(t)
		app2.ExtraNativeModules = []mode.NativeModule{{Name: "mcp"}}
		exit2 := app2.Run([]string{"doctor", "--mcp-server", "svc=stdio:private", "--no-archive"})
		report2 := out2.String()
		if exit2 != 1 || stderr2.Len() != 0 || strings.Contains(report2, "private") {
			t.Fatalf("mcp extra conflict: exit=%d out=%s stderr=%s", exit2, report2, stderr2.String())
		}
		requireDoctorOutput(t, report2, "FAIL  capabilities")
	})

	t.Run("extra_native_module_conflicts_with_session_and_builtin_entries", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			preset string
			mod    string
		}{
			{"session", "readonly", "session"},
			{"builtin_native_fs", "readonly", "fs"},
			{"builtin_pkg_process_index_js", "coding", "process/index.js"},
			{"builtin_pkg_dollar", "coding", "$"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				app, out, stderr := doctorFixture(t)
				app.ExtraNativeModules = []mode.NativeModule{{Name: tc.mod}}
				exit := app.Run([]string{"doctor", "--preset", tc.preset, "--no-archive"})
				report := out.String()
				if exit != 1 || stderr.Len() != 0 {
					t.Fatalf("extra=%q preset=%q: expected exit 1, got exit=%d out=%s stderr=%s", tc.mod, tc.preset, exit, report, stderr.String())
				}
				if strings.Contains(report, tc.mod) {
					t.Fatalf("extra=%q: leaked module name in report: %s", tc.mod, report)
				}
				requireDoctorOutput(t, report, "FAIL  capabilities  Extra native module conflicts with a reserved or built-in module name.")
			})
		}
	})
}
