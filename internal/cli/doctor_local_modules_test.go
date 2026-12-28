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
				cfg.Presets = []string{"coding"}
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
	flags.Presets = []string{"readonly"}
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
