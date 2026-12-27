package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/mcpserver"
	"github.com/klarkxy/doro/mode"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The test binary is its own child, just like the installed executable.
// Re-enter the actual CLI for the normal case. Other modes simulate broken
// stdio peers without invoking shells or requiring external commands.
func TestMain(m *testing.M) {
	// Both the fixture CLI and downstream point at this executable. Catch
	// any invocation, including --help or no args. The isolated probe must
	// never inherit the marker.
	if marker := os.Getenv("DOCTOR_TEST_MARKER"); filepath.Base(marker) == "private-marker" {
		if f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600); err == nil {
			_ = f.Close()
		}
		os.Exit(1)
	}
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "mcp":
			os.Exit(NewApp(DefaultVersion, nil, nil, nil).Run(os.Args[1:]))
		case "doctor-no-tools", "doctor-forgets":
			srv := mcp.NewServer(&mcp.Implementation{Name: "doro", Version: "test"}, nil)
			if os.Args[1] == "doctor-forgets" {
				mcp.AddTool(srv, &mcp.Tool{Name: "run_code"}, func(ctx context.Context, req *mcp.CallToolRequest, in mcpserver.RunCodeInput) (*mcp.CallToolResult, map[string]any, error) {
					// A successful response is insufficient if every call starts over.
					return nil, map[string]any{
						"session": in.Session, "session_id": "stable", "turn_seq": 1, "vm_generation": 1,
						"status": string(mode.StatusCompleted), "has_result": true, "result": 41,
					}, nil
				})
			}
			_ = srv.Run(context.Background(), &mcp.StdioTransport{})
			os.Exit(0)
		case "doctor-bad-handshake":
			fmt.Fprintln(os.Stderr, "private-child-stderr")
			fmt.Fprintln(os.Stdout, "private-invalid-json")
			os.Exit(1)
		case "doctor-hang":
			time.Sleep(30 * time.Second)
			os.Exit(1)
		}
	}
	os.Exit(m.Run())
}

func TestDoctorStdioIsolated(t *testing.T) {
	app, out, stderr := doctorFixture(t)
	// Both the workspace and user home would prevent a normal MCP startup.
	// The independent probe must succeed even while diagnosis reports them.
	if err := os.MkdirAll(filepath.Join(app.WorkDir, ".doro"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".doro.json", ".doro/config.json"} {
		if err := os.WriteFile(filepath.Join(app.WorkDir, name), []byte("private-broken-json"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	log := filepath.Join(app.WorkDir, "private-log.jsonl")
	t.Setenv("DORO_DEBUG_LOG", log)
	t.Setenv("DORO_API_KEY", "private-model-token")
	if code := app.Run([]string{"doctor"}); code != 1 || stderr.Len() != 0 || strings.Contains(out.String(), "private") {
		t.Fatal("expected only local configuration failures and no private data")
	}
	requireDoctorOutput(t, out.String(), "FAIL  config", "PASS  mcp initialize", "PASS  mcp tools",
		"PASS  mcp run_code", "PASS  mcp reuse")
	for _, path := range []string{log, filepath.Join(app.WorkDir, ".doro", "sessions")} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("probe touched user debug log or sessions")
		}
	}
}

func TestDoctorStdioLifecycle(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		args    []string
		timeout time.Duration
		exit    int
		want    string
	}{
		{"clean shutdown", []string{"mcp", "--no-archive"}, 10 * time.Second, 0, "PASS  mcp reuse"},
		{"handshake failure", []string{"doctor-bad-handshake"}, 10 * time.Second, 1, "FAIL  mcp initialize"},
		{"no tools", []string{"doctor-no-tools"}, 10 * time.Second, 1, "FAIL  mcp tools"},
		{"lost state", []string{"doctor-forgets"}, 10 * time.Second, 1, "FAIL  mcp reuse"},
		{"timeout", []string{"doctor-hang"}, 500 * time.Millisecond, 1, "Timed out"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DORO_CONFIG", "private-config")
			t.Setenv("DORO_DEBUG_LOG", "private-log")
			t.Setenv("OPENAI_API_KEY", "private-model-key")
			ctx, cancel := context.WithTimeout(t.Context(), tc.timeout)
			defer cancel()
			cmd := exec.CommandContext(ctx, exe, tc.args...)
			var out bytes.Buffer
			report := &doctorReport{out: &out}
			start := time.Now()
			report.probeMCP(ctx, cmd)
			if time.Since(start) > tc.timeout+5*time.Second || cmd.ProcessState == nil {
				t.Fatal("probe did not reap child within deadline and shutdown grace")
			}
			if cmd.Dir == "" || cmd.Dir == os.TempDir() {
				t.Fatal("missing private working directory")
			}
			if _, err := os.Stat(cmd.Dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("temporary directory left behind")
			}
			if strings.Contains(strings.Join(cmd.Env, "\n"), "private-") || cmd.Stderr != nil {
				t.Fatal("child inherited private settings or diagnostics")
			}
			if strings.Contains(out.String(), "private-") || strings.Contains(out.String(), cmd.Dir) {
				t.Fatal("raw subprocess output or private path in diagnostics")
			}
			if report.exit != tc.exit || !strings.Contains(out.String(), tc.want) {
				t.Fatalf("unexpected exit %d, report:\n%s", report.exit, &out)
			}
		})
	}
}
