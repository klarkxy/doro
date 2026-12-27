package cli

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
)

// Diagnostics and early failures return no loader to inspect. Count only
// descriptors for this test's private directory, ignoring other goroutines.
func modulePinCheck(t *testing.T, dir string) func(int) {
	t.Helper()
	target, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	return func(want int) {
		t.Helper()
		fds, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Skipf("cannot inspect open descriptors: %v", err)
		}
		got := 0
		for _, fd := range fds {
			info, err := os.Stat(filepath.Join("/proc/self/fd", fd.Name()))
			if err == nil && os.SameFile(target, info) {
				got++
			}
		}
		if got != want {
			t.Fatalf("open module directory handles = %d, want %d", got, want)
		}
	}
}

func TestFailedWorkspaceReleasesModulePin(t *testing.T) {
	app := &App{}
	dir := t.TempDir()
	checkPins := modulePinCheck(t, dir)
	cfg := filepath.Join(t.TempDir(), "missing")
	// The mount succeeds, then creating a workspace guard fails.
	if res, err := app.buildModules(t.Context(), CommonFlags{ModulesDir: dir, WorkDir: cfg}); err == nil || res != nil {
		t.Fatalf("expected invalid workspace, got %v, %v", res, err)
	}
	checkPins(0)
}

func TestACPServerOwnsOneModulePin(t *testing.T) {
	dir := t.TempDir()
	checkPins := modulePinCheck(t, dir)
	_, conn, stop := startCLITestACP(t, []string{"acp", "--modules-dir", dir}, emptyEnv, t.TempDir(), runSingleTurnCodeClient("1"))
	defer func() {
		if code, stderr := stop(); code != ExitOK {
			t.Errorf("ACP exit %d: %s", code, stderr)
		}
		checkPins(0)
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := conn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
		t.Fatal(err)
	}
	checkPins(1)
	for range 2 {
		sess, err := conn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: t.TempDir(), McpServers: []acpsdk.McpServer{}})
		if err != nil {
			t.Fatal(err)
		}
		checkPins(1)
		if _, err := conn.CloseSession(ctx, acpsdk.CloseSessionRequest{SessionId: sess.SessionId}); err != nil {
			t.Fatal(err)
		}
		checkPins(1)
	}
}
