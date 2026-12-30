package mcpserver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type windowClient struct {
	srv   *Server
	cs    *mcp.ClientSession
	close func()
}

func openWindowClient(t *testing.T, root, archive, name string) windowClient {
	t.Helper()
	return openWindowClientWithCompat(t, root, archive, name, false)
}

func openLegacyWindowClient(t *testing.T, root, archive, name string) windowClient {
	t.Helper()
	return openWindowClientWithCompat(t, root, archive, name, true)
}

func openWindowClientWithCompat(t *testing.T, root, archive, name string, compatLegacyFS bool) windowClient {
	t.Helper()
	caps := hostcap.FullLocal()
	if name == "readonly" {
		caps = hostcap.ReadOnly()
	}
	res, err := hostcap.Build(t.Context(), caps, hostcap.ApplyOptions{
		WorkDir: root, ConfineWorkDir: true, TrustMode: true,
		InitialEnv:     []string{"DORO_FIXTURE_BASE=original"},
		CompatLegacyFS: compatLegacyFS,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = res.Close() })
	srv, err := New(Config{
		TrustMode: true, Modules: res.Registry, HostCaps: caps,
		BootstrapScripts: res.BootstrapScripts, WorkDirs: []string{root},
		MisuseHints: res.MisuseHints, UnavailableCapabilities: res.UnavailableCapabilities,
		DisableArchive: archive == "", ArchiveDir: archive,
	})
	if err != nil {
		t.Fatal(err)
	}
	cs, _, cleanup := connectTestClient(t, srv)
	c := windowClient{srv, cs, cleanup}
	return c
}

func (c windowClient) run(t *testing.T, name, code string) RunCodeOutput {
	t.Helper()
	args := map[string]any{"code": code}
	if name != "" {
		args["session"] = name
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	res, err := c.cs.CallTool(ctx, &mcp.CallToolParams{Name: RunCodeToolName, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	out := decodeRunCodeOutput(t, res)
	if res.IsError || (out.Status != "completed" && out.Status != "session_archived") {
		t.Fatalf("session %q code %q: status=%s error=%+v", name, code, out.Status, out.Error)
	}
	return out
}

func (c windowClient) want(t *testing.T, name, code, want string) {
	t.Helper()
	if got := c.run(t, name, code); got.Status != "completed" || got.Result != want {
		t.Fatalf("session %q code %q: got %v (%s), want %q", name, code, got.Result, got.Status, want)
	}
}

func (c windowClient) key(name string) host.SessionKey {
	return host.SessionKey{Namespace: c.srv.Namespace(), Name: name}
}

func TestMCPWindowDirectory(t *testing.T) {
	for _, presetName := range []string{"coding", "readonly"} {
		t.Run(presetName, func(t *testing.T) {
			root := t.TempDir()
			for file, text := range map[string]string{"mark.txt": "root", "sub/mark.txt": "child"} {
				if err := writeFileForTest(root, file, text); err != nil {
					t.Fatal(err)
				}
			}
			c := openWindowClient(t, root, "", presetName)
			defer c.close()
			const read = `await require("node:fs/promises").readFile('mark.txt', 'utf8')`
			c.want(t, "alice", `const path = cd("sub");
                const fsp = require("node:fs/promises");
                [pwd() === path, (await session.status()).cwd.replace(/\\/g, "/") === path,
                 (await Array.fromAsync(fsp.glob("*.txt"))).join(","), await fsp.readFile("mark.txt", "utf8")].join("|")`,
				"true|true|mark.txt|child")
			c.want(t, "alice", read, "child")
			c.want(t, "bob", read, "root")
			c.want(t, "", "cd('sub'); "+read, "child")
			c.want(t, "", read, "root")
			c.want(t, "alice", `try { cd("../..") } catch(e) {} ; `+read, "child")
			if presetName == "coding" {
				c.want(t, "alice", `String(process.cwd().replace(/\\/g, "/") === pwd() && pwd() === path)`, "true")
			}
			c.run(t, "alice", "await session.reset()")
			c.want(t, "alice", read, "child")
			if _, err := c.srv.HostManager().Archive(t.Context(), c.key("alice"), host.ArchiveReasonManual); err != nil {
				t.Fatal(err)
			}
			if got := c.run(t, "alice", "cd('..')"); got.Status != "session_archived" {
				t.Fatalf("wake intercepted: %+v", got)
			}
			c.want(t, "alice", read, "child")
			c.want(t, "alice", "cd('..'); "+read, "root")
		})
	}
}

func TestMCPWindowEnv(t *testing.T) {
	root, archive := t.TempDir(), t.TempDir()
	c := openWindowClient(t, root, archive, "coding")
	const view = `[process.env.DORO_FIXTURE_BASE,process.env.DORO_FIXTURE_TAG].join("|")`
	func() {
		defer c.close()
		c.want(t, "alice", `delete process.env.DORO_FIXTURE_BASE; process.env.DORO_FIXTURE_TAG="a"; `+view, "|a")
		c.want(t, "bob", view, "original|")
		c.want(t, "", `process.env.DORO_FIXTURE_TAG="temp"; `+view, "original|temp")
		c.want(t, "", view, "original|")
		c.want(t, "alice", view, "|a")
		c.run(t, "alice", "await session.reset()")
		c.want(t, "alice", view, "|a")
		c.want(t, "alice", `process.env.DORO_FIXTURE_TAG="b"; `+view, "|b")
		snap, ok := c.srv.HostManager().Get(c.key("alice"))
		if !ok || len(snap.Env) != 1 || snap.Env["DORO_FIXTURE_TAG"] != "b" {
			t.Fatalf("only window overrides should enter logical environment, got %v", snap.Env)
		}
	}()
	restarted := openWindowClient(t, root, archive, "coding")
	defer restarted.close()
	if got := restarted.run(t, "alice", "throw Error('must not run')"); got.Status != "session_archived" {
		t.Fatalf("restart: %+v", got)
	}
	restarted.want(t, "alice", view, "|b")
	restarted.want(t, "alice", `process.env.DORO_FIXTURE_BASE="restored";delete process.env.DORO_FIXTURE_TAG; `+view, "restored|")
	restarted.run(t, "alice", "await session.reset()")
	restarted.want(t, "alice", view, "restored|")
}

func TestMCPWindowBackgroundCallback(t *testing.T) {
	root := t.TempDir()
	if err := writeFileForTest(root, "sub/mark.txt", "child"); err != nil {
		t.Fatal(err)
	}
	c := openWindowClient(t, root, "", "coding")
	defer c.close()
	c.run(t, "one", `cd("sub"); process.env.DORO_FIXTURE_TAG="one";
        const done = new Promise(resolve => setTimeout(() => {
            process.env.DORO_FIXTURE_DONE="yes";
            resolve([process.env.DORO_FIXTURE_TAG, pwd().split("/").pop()].join("|"))
        }, 35)); void 0`)
	c.run(t, "two", `process.env.DORO_FIXTURE_TAG="two"`)
	c.want(t, "one", "await done", "one|sub")
	c.want(t, "two", "typeof process.env.DORO_FIXTURE_DONE", "undefined")
	c.want(t, "one", "process.env.DORO_FIXTURE_DONE", "yes")
}

func TestMCPWindowChildFollowsMutableEnv(t *testing.T) {
	root := t.TempDir()
	if err := writeFileForTest(root, "sub/mark.txt", "child"); err != nil {
		t.Fatal(err)
	}
	c := openWindowClient(t, root, "", "coding")
	defer c.close()
	c.run(t, "one", "cd('sub'); process.env.DORO_FIXTURE_TAG='before'")
	c.run(t, "one", "await session.reset()")
	cmd := `"/bin/sh", ["-c", "printf '%s|' \"$DORO_FIXTURE_TAG\"; cat mark.txt"]`
	if runtime.GOOS == "windows" {
		cmd = fmt.Sprintf(`%q, ["/d","/c","echo %%DORO_FIXTURE_TAG%%^|& type mark.txt"]`, filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"))
	}
	c.want(t, "one", `process.env.DORO_FIXTURE_TAG="after"; (await require("exec").run(`+cmd+`)).stdout.replace(/\s/g,"")`, "after|child")
	// A later statement can run before the child goroutine is scheduled.
	// The pending command belongs to the window as it was when invoked.
	c.want(t, "one", `const pending = exec.run(`+cmd+`);
		process.env.DORO_FIXTURE_TAG="newer"; cd("..");
		(await pending).stdout.replace(/\s/g,"")`, "after|child")
}

func TestReadOnlyMCPInferredBootstrap(t *testing.T) {
	root := t.TempDir()
	res, err := hostcap.Build(t.Context(), hostcap.ReadOnly(), hostcap.ApplyOptions{
		WorkDir: root, ConfineWorkDir: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Close()
	for _, tc := range []struct {
		name    string
		caps    hostcap.HostCaps
		scripts []string
		want    string
	}{
		{"inferred", hostcap.ReadOnly(), nil, "cd,pwd,process"},
		{"explicit", hostcap.ReadOnly(), []string{`globalThis.fromHost = "ok"`}, ""},
		{"no caps", hostcap.None(), nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := New(Config{
				TrustMode: true, Modules: res.Registry, HostCaps: tc.caps,
				BootstrapScripts: tc.scripts, WorkDirs: []string{root}, DisableArchive: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			cs, _, cleanup := connectTestClient(t, s)
			defer cleanup()
			c := windowClient{s, cs, cleanup}
			for _, name := range []string{"", "task"} {
				c.want(t, name, `["readonly","fs","cd","pwd","glob","process","exec","$","coding"]
					.filter(k => typeof globalThis[k] !== "undefined").join(",")`, tc.want)
				c.want(t, name, `String(typeof require("node:fs/promises").readFile === "function")`, "true")
			}
			if tc.name == "inferred" {
				c.want(t, "task", `String(_2===_ && pwd()===require("workspace").pwd() && typeof require("doro/grep").grep === "function")`, "true")
				c.run(t, "task", `await session.reset()`)
				c.want(t, "task", `[typeof _1,typeof _2,typeof globalThis.fs,typeof pwd].join("|")`, "undefined|undefined|undefined|function")
			} else if tc.name == "explicit" {
				c.want(t, "task", `fromHost`, "ok")
			}
		})
	}
}

func TestMCPWindowHelp(t *testing.T) {
	for _, name := range []string{"coding", "readonly"} {
		t.Run(name, func(t *testing.T) {
			c := openWindowClient(t, t.TempDir(), "", name)
			defer c.close()
			c.want(t, "docs", `[
				typeof require("node:fs/promises").readFile === "function",
				typeof require("doro/grep").grep === "function",
				help(cd).includes("cd(dir)"),
				help(pwd).includes("pwd()")
			].every(Boolean).toString()`, "true")
			if name == "readonly" {
				c.want(t, "docs", `String(!require.available().includes("exec"))`, "true")
			} else {
				c.want(t, "docs", `String(typeof require("doro/edit").edit === "function" && help("exec").includes("timeoutMs"))`, "true")
				c.want(t, "docs", `String(help(require("$").parse).includes("without starting") && help("$").includes("package, loaded"))`, "true")
			}
		})
	}
}

func TestMCPWindowInFlightPaths(t *testing.T) {
	for _, p := range []string{"coding", "readonly"} {
		t.Run(p, func(t *testing.T) {
			root := t.TempDir()
			for file, text := range map[string]string{"mark.txt": "top", "sub/mark.txt": "child", "sub/second.txt": "two"} {
				if err := writeFileForTest(root, file, text); err != nil {
					t.Fatal(err)
				}
			}
			c := openWindowClient(t, root, "", p)
			defer c.close()
			c.want(t, "window", `const fsp = require("node:fs/promises");
				cd("sub");
				const reads = Array.from({length: 16},()=>fsp.readFile("mark.txt", "utf8"));
				const listing = fsp.readdir(".");
				const names = Array.fromAsync(fsp.glob("*.txt"));
				cd("..");
				[(await Promise.all(reads)).every(r=>r==="child"),
				 (await listing).sort().join(","),
				 (await names).sort().join(","), await fsp.readFile("mark.txt", "utf8")].join("|")`,
				"true|mark.txt,second.txt|mark.txt,second.txt|top")
		})
	}
}

func TestMCPReadOnlyDoesNotEagerlyLoadLocalProcessOrDollar(t *testing.T) {
	root := t.TempDir()
	modDir := t.TempDir()
	for _, rel := range []string{"process/index.js", "$/index.js"} {
		if err := writeFileForTest(modDir, rel, `throw new Error("local package must not execute eagerly during bootstrap")`); err != nil {
			t.Fatal(err)
		}
	}

	mount, err := NewModuleMount(modDir)
	if err != nil {
		t.Fatal(err)
	}
	defer mount.Close()
	loader, err := mount.Loader([]string{root}, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	res, err := hostcap.Build(t.Context(), hostcap.ReadOnly(), hostcap.ApplyOptions{
		WorkDir:        root,
		ConfineWorkDir: true,
	}, loader)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Close()

	// Omit BootstrapScripts deliberately so vm_adapter resolves them from res.Registry.
	srv, err := New(Config{
		TrustMode:               true,
		Modules:                 res.Registry,
		HasLocalModules:         true,
		HostCaps:                hostcap.ReadOnly(),
		WorkDirs:                []string{root},
		MisuseHints:             res.MisuseHints,
		UnavailableCapabilities: res.UnavailableCapabilities,
		DisableArchive:          true,
	})
	if err != nil {
		t.Fatal(err)
	}
	cs, _, cleanup := connectTestClient(t, srv)
	defer cleanup()
	c := windowClient{srv: srv, cs: cs, close: cleanup}

	out := c.run(t, "readonly-local", "1 + 1")
	if out.Status != "completed" || out.Result != float64(2) {
		t.Fatalf("1 + 1 = %+v, want 2", out)
	}
	// Untrusted local process/$ packages must NOT execute during bootstrap; built-in
	// Node process is mounted with empty env and globalThis.fs / globalThis.$ stay undefined.
	c.want(t, "readonly-local", `String(typeof globalThis.process === "object" && Object.keys(process.env).length === 0 && typeof globalThis.$ === "undefined" && typeof globalThis.fs === "undefined")`, "true")
}
