package cli

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
)

func TestWindowCLI_CWDSurvivesReset(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	script := strings.Join([]string{
		`cd('sub');process.env.DORO_TEST_WINDOW='first';void 0`,
		`[session.status().cwd.replace(/\\/g,'/')===pwd(),pwd().endsWith('/sub')].join('|')`,
		`const writing=session.save('before.js');cd('..');await writing`,
		`cd('sub');session.reset()`,
		`[process.env.DORO_TEST_WINDOW,pwd().endsWith('/sub')].join('|')`,
		`cd('..');pwd().endsWith('/sub')?'unexpected':'returned-to-base'`,
	}, "\n") + "\n"
	app, stdout, stderr := newTestApp(script, emptyEnv)
	app.WorkDir = root
	if rc := app.Run([]string{"--no-setup", "--confine-workdir"}); rc != ExitOK {
		t.Fatalf("exit=%d: %s", rc, stderr.String())
	}
	for _, want := range []string{"true|true", "first|true", "returned-to-base"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("missing %q: stdout=%q stderr=%q", want, stdout.String(), stderr.String())
		}
	}
	if _, err := os.Stat(filepath.Join(root, "sub", "before.js")); err != nil {
		t.Errorf("session.save should use the directory at dispatch: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "before.js")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("session.save unexpectedly used later cwd: %v", err)
	}
}

func TestWindowCLIPreservesTrailingSpace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows normalizes trailing spaces")
	}
	root := t.TempDir()
	for _, name := range []string{"data", "data "} {
		if err := os.Mkdir(filepath.Join(root, name), 0700); err != nil {
			t.Fatal(err)
		}
		marker := "plain.txt"
		if name == "data " {
			marker = "spaced.txt"
		}
		if err := os.WriteFile(filepath.Join(root, name, marker), []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	script := strings.Join([]string{
		`cd('data '); const hits = []; for await (const p of require('node:fs/promises').glob('*.txt')) hits.push(p); hits.join(',')`,
		`await session.save('record.js')`,
		`session.reset()`,
		`pwd().endsWith('/data ') && await require('node:fs/promises').readFile('spaced.txt', 'utf8')`,
	}, "\n") + "\n"
	app, stdout, stderr := newTestApp(script, emptyEnv)
	app.WorkDir = root
	if rc := app.Run([]string{"--no-setup", "--confine-workdir"}); rc != ExitOK {
		t.Fatalf("exit=%d: %s", rc, stderr.String())
	}
	if !strings.Contains(stdout.String(), "spaced.txt") || strings.Contains(stdout.String(), "plain.txt") || !strings.Contains(stdout.String(), "fixture") {
		t.Errorf("wrong cwd: %q %q", stdout.String(), stderr.String())
	}
	if _, err := os.Stat(filepath.Join(root, "data ", "record.js")); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(root, "data", "record.js")); !errors.Is(err, fs.ErrNotExist) {
		t.Error("save used trimmed directory")
	}
}

func TestACPSessionPinsInitialSymlinkTarget(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"initial", "changed"} {
		if err := os.Mkdir(filepath.Join(root, name), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name, "tag.txt"), []byte("target-"+name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(root, "current")
	if err := os.Symlink(filepath.Join(root, "initial"), link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	client, conn, stop := startCLITestACP(t, []string{"acp", "--cap", "fs,exec"}, emptyEnv, root, runSingleTurnCodeClient(`await require("node:fs/promises").readFile("tag.txt", "utf8")`))
	defer func() {
		if rc, msg := stop(); rc != ExitOK {
			t.Errorf("exit=%d: %s", rc, msg)
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if _, err := conn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
		t.Fatal(err)
	}
	sess, err := conn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: link, McpServers: []acpsdk.McpServer{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "changed"), link); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Prompt(ctx, acpsdk.PromptRequest{SessionId: sess.SessionId, Prompt: []acpsdk.ContentBlock{acpsdk.TextBlock("read the workspace tag")}}); err != nil {
		t.Fatal(err)
	}
	if out := client.text(); !strings.Contains(out, "target-initial") || strings.Contains(out, "target-changed") {
		t.Fatal(out)
	}
}

func TestACPPinnedWorkdirWinsOverClientCWD(t *testing.T) {
	root, clientDir := t.TempDir(), t.TempDir()
	for dir, val := range map[string]string{root: "from-pinned", clientDir: "from-client"} {
		if err := os.WriteFile(filepath.Join(dir, "tag.txt"), []byte(val), 0600); err != nil {
			t.Fatal(err)
		}
	}
	client, conn, stop := startCLITestACP(t, []string{"acp", "--cap", "fs,exec", "--workdir", root}, emptyEnv, clientDir, runSingleTurnCodeClient(`await require("node:fs/promises").readFile("tag.txt", "utf8")`))
	defer func() {
		if rc, msg := stop(); rc != ExitOK {
			t.Errorf("exit=%d: %s", rc, msg)
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := conn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
		t.Fatal(err)
	}
	sess, err := conn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: clientDir, McpServers: []acpsdk.McpServer{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Prompt(ctx, acpsdk.PromptRequest{SessionId: sess.SessionId, Prompt: []acpsdk.ContentBlock{acpsdk.TextBlock("read the workspace tag")}}); err != nil {
		t.Fatal(err)
	}
	if out := client.text(); !strings.Contains(out, "from-pinned") || strings.Contains(out, "from-client") {
		t.Fatal(out)
	}
}
