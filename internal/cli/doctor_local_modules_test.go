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
		{"custom preset", "@private/lib", "./svc", false, true},
		{"not exported", "mcp", "./other", false, false},
		{"protected target", "mcp", "./svc", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, out, stderr := doctorFixture(t)
			cfg := MCPConfigFile{ModulesDir: "private-modules"}
			if tc.pkg == "mcp" {
				cfg.MCPServers = []string{"svc=" + endpoint.URL + "/private"}
			} else {
				registerDoctorPreset(t, app, "private-preset", []string{"\u2003" + tc.pkg + "/svc\t"}, nil)
				cfg.Presets = []string{"private-preset"}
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
	flags.MCPServers = []string{"svc=stdio:private"}
	writeDoctorModule(t, flags.ModulesDir, "mcp/package.json", `{"exports":{"./svc":"./private.js"}}`)
	writeDoctorModule(t, flags.ModulesDir, "mcp/private.js", "throw Error('private-script')")
	writeDoctorModule(t, flags.ModulesDir, "visible-private.js", "")

	// One verified miss consumes the entire 1 MiB manifest budget. Sorting
	// all declarations together puts it before or after the downstream name.
	const manifest = `{"exports":{}}`
	for _, pkg := range []string{"a-private", "z-private"} {
		registerDoctorPreset(t, app, pkg, []string{pkg + "/missing", "@private/absent"}, nil)
		writeDoctorModule(t, flags.ModulesDir, "node_modules/"+pkg+"/package.json",
			manifest+strings.Repeat(" ", (1<<20)-len(manifest)))
	}
	flags.Presets = []string{"a-private"}
	report := doctorReport{out: out}
	report.capabilities(app.readDoctorCapabilities(flags))
	if report.exit != 0 || strings.Contains(out.String(), "private") || strings.Contains(out.String(), "svc") ||
		strings.Contains(out.String(), app.WorkDir) || strings.Contains(out.String(), "No conflicts") {
		t.Fatalf("unexpected local conflict report: %s", out)
	}
	// Only mcp, mcp/svc and session remain unchecked against the mount.
	// The listed package is not a declaration. Catalog verification is separate.
	requireDoctorOutput(t, out.String(), "PASS  capabilities", "local modules=1",
		"SKIP  local conflicts  Unverified against local modules (names=3)", "0 filtered by the catalog, 4 unverified")

	flags.Presets = []string{"z-private"}
	if _, problem := app.readDoctorCapabilities(flags); !strings.Contains(problem, "Local module name conflict") {
		t.Fatalf("missed earlier downstream conflict: %q", problem)
	}

	// The independent top-level listing can still prove a collision when
	// the exact-name probe runs out of budget before reaching session.
	flags.Presets = []string{"a-private"}
	writeDoctorModule(t, flags.ModulesDir, "session.js", "")
	if _, problem := app.readDoctorCapabilities(flags); !strings.Contains(problem, "Local module name conflict") {
		t.Fatalf("lost listed conflict after probe exhaustion: %q", problem)
	}
}
