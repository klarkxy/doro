package hostcap

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/mode"
)

const parityHelperEnv = "DORO_PRESET_TEST_HELPER"

// TestMain intercepts subprocess invocations of the test binary itself so the
// cross-platform parity & process-tree tests execute identically on Linux,
// macOS, and Windows without relying on OS-specific shell tools.
func TestMain(m *testing.M) {
	if os.Getenv(parityHelperEnv) == "1" {
		os.Exit(runParityHelper(os.Args[1:]))
	}
	os.Exit(m.Run())
}

func runParityHelper(args []string) int {
	if len(args) == 0 {
		return 2
	}
	switch args[0] {
	case "echo-args":
		b, _ := json.Marshal(args[1:])
		_, _ = os.Stdout.Write(b)
		return 0
	case "stderr-echo":
		_, _ = os.Stderr.WriteString(strings.Join(args[1:], " "))
		return 0
	case "wait-and-read":
		if len(args) < 2 {
			return 2
		}
		_, _ = os.Stdout.WriteString("READY\n")
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if data, err := os.ReadFile(args[1]); err == nil && len(data) > 0 {
				_, _ = os.Stdout.Write(data)
				return 0
			}
			time.Sleep(10 * time.Millisecond)
		}
		return 1
	case "print-crlf":
		_, _ = os.Stdout.WriteString("alpha\r\nbeta\ngamma\r\n")
		return 0
	case "print-utf8":
		_, _ = os.Stdout.WriteString("你好doro")
		return 0
	case "print-bom-json":
		_, _ = os.Stdout.Write([]byte{0xEF, 0xBB, 0xBF})
		_, _ = os.Stdout.WriteString(`{"bom":true,"n":42}`)
		return 0
	case "fail":
		code := 1
		if len(args) >= 2 {
			if n, err := strconv.Atoi(args[1]); err == nil {
				code = n
			}
		}
		_, _ = fmt.Fprintf(os.Stderr, "failed with %d\n", code)
		return code
	case "pwd":
		wd, err := os.Getwd()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Println(wd)
		return 0
	case "env":
		if len(args) < 2 {
			return 2
		}
		if v, ok := os.LookupEnv(args[1]); ok {
			fmt.Print(v)
		} else {
			fmt.Print("<UNSET>")
		}
		return 0
	case "env-multi":
		out := make(map[string]any, len(args)-1)
		for _, k := range args[1:] {
			if v, ok := os.LookupEnv(k); ok {
				out[k] = v
			} else {
				out[k] = nil
			}
		}
		b, _ := json.Marshal(out)
		_, _ = os.Stdout.Write(b)
		return 0
	case "stream-utf8":
		const emoji = "😀"
		_, _ = os.Stdout.WriteString(strings.Repeat("中", 1500) + emoji[:2])
		time.Sleep(20 * time.Millisecond)
		_, _ = os.Stdout.WriteString(emoji[2:] + "\n")
		return 0
	case "partial-output":
		if len(args) < 2 {
			return 2
		}
		_, _ = os.Stdout.WriteString("done:" + args[1])
		time.Sleep(60 * time.Second)
		return 0
	case "ready-server":
		if len(args) < 2 {
			return 2
		}
		_, _ = os.Stdout.WriteString("ready:" + args[1] + "\n")
		_ = os.Stdout.Sync()
		time.Sleep(60 * time.Second)
		return 0
	case "stream-chunks":
		// Emit a secret split across two stdout writes to test cross-chunk redaction.
		part1 := ""
		part2 := ""
		if len(args) >= 3 {
			part1, part2 = args[1], args[2]
		}
		_, _ = os.Stdout.WriteString("before:" + part1)
		_ = os.Stdout.Sync()
		time.Sleep(15 * time.Millisecond)
		_, _ = os.Stdout.WriteString(part2 + ":after\n")
		_ = os.Stdout.Sync()
		return 0
	case "spawn-grandchild":
		if len(args) < 2 {
			return 2
		}
		pidFile := args[1]
		exe, err := os.Executable()
		if err != nil {
			return 1
		}
		child := exec.Command(exe, "sleep-forever")
		child.Env = append(os.Environ(), parityHelperEnv+"=1")
		if err := child.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if err := os.WriteFile(pidFile, []byte(strconv.Itoa(child.Process.Pid)), 0o600); err != nil {
			_ = child.Process.Kill()
			return 1
		}
		_ = child.Wait()
		return 0
	case "sleep-forever":
		time.Sleep(60 * time.Second)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "unknown helper cmd %q\n", args[0])
		return 2
	}
}

func parityHelperExe(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	return exe
}

func runBootstrappedCodingScript(t *testing.T, opts ApplyOptions, code string, inputs map[string]any) (mode.Result, error) {
	t.Helper()
	opts.TrustMode = true
	opts.CompatLegacyFS = true
	if opts.InitialEnv == nil {
		opts.InitialEnv = append(os.Environ(), parityHelperEnv+"=1")
	} else {
		opts.InitialEnv = append(opts.InitialEnv, parityHelperEnv+"=1")
	}
	buildRes, err := Build(context.Background(), FullLocal(), opts, nil)
	if err != nil {
		t.Fatalf("build FullLocal: %v", err)
	}
	defer buildRes.Close()

	sess, err := mode.New(buildRes.ApplyModeOptions(mode.Options{}))
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()

	if err := BootstrapSession(context.Background(), sess, buildRes.BootstrapScripts); err != nil {
		t.Fatalf("BootstrapSession: %v", err)
	}
	return sess.Submit(context.Background(), mode.Request{
		Code:   code,
		Inputs: inputs,
	})
}

// TestCrossPlatformJSParitySuite executes the shared JS parity scripts under
// testdata/parity/ and asserts identical behavior on Linux, macOS, and Windows.
func TestCrossPlatformJSParitySuite(t *testing.T) {
	helperExe := parityHelperExe(t)

	t.Run("01_dollar_args", func(t *testing.T) {
		wsDir := t.TempDir()
		src, err := os.ReadFile(filepath.Join("testdata", "parity", "01_dollar_args.js"))
		if err != nil {
			t.Fatalf("read parity script: %v", err)
		}
		res, runErr := runBootstrappedCodingScript(t, ApplyOptions{WorkDir: wsDir}, string(src), map[string]any{
			"helperExe": helperExe,
		})
		if runErr != nil || res.Status != mode.StatusCompleted {
			t.Fatalf("01_dollar_args failed: status=%s err=%v resErr=%+v", res.Status, runErr, res.Error)
		}
		m := res.Value.(map[string]any)
		if !reflect.DeepEqual(m["r1"], []any{"hello world", "single arg", `C:\Users\demo\file.txt`}) {
			t.Errorf("r1 = %#v", m["r1"])
		}
		if !reflect.DeepEqual(m["r2"], []any{"a&b|c;d<e>f^g%PATH%$HOME$(whoami)*.js~"}) {
			t.Errorf("r2 = %#v", m["r2"])
		}
		if !reflect.DeepEqual(m["r3"], []any{"--one", "two words", "--tail=v 1", ""}) {
			t.Errorf("r3 = %#v", m["r3"])
		}
		if !reflect.DeepEqual(m["lines"], []any{"alpha", "beta", "gamma"}) {
			t.Errorf("lines = %#v", m["lines"])
		}
		if m["utf8Text"] != "你好doro" {
			t.Errorf("utf8Text = %#v", m["utf8Text"])
		}
		wantBytes := []byte("你好doro")
		gotBytesAny := m["utf8Bytes"].([]any)
		if len(gotBytesAny) != len(wantBytes) {
			t.Fatalf("utf8Bytes len = %d, want %d", len(gotBytesAny), len(wantBytes))
		}
		for i, b := range wantBytes {
			if int(gotBytesAny[i].(int64)) != int(b) {
				t.Errorf("utf8Bytes[%d] = %v, want %d", i, gotBytesAny[i], b)
			}
		}
		if m["caughtName"] != "ProcessError" || m["caughtCode"] != int64(7) {
			t.Errorf("caught error mismatch: name=%v code=%v", m["caughtName"], m["caughtCode"])
		}
		if m["nothrowExit"] != int64(7) || m["nothrowStderr"] != "failed with 7" {
			t.Errorf("nothrow mismatch: exit=%v stderr=%v", m["nothrowExit"], m["nothrowStderr"])
		}
		if m["timeoutUnset"] != "final" {
			t.Errorf("timeoutUnset = %#v", m["timeoutUnset"])
		}
	})

	t.Run("02_cd_pwd_glob_fs", func(t *testing.T) {
		wsDir := t.TempDir()
		for rel, content := range map[string]string{
			"root.txt":     "root",
			"sub/note.txt": "hello-sub\n",
			"src/a.go":     "package a",
			"src/b.js":     "console.log(1)",
			"src/c.md":     "# md",
			".env":         "SECRET=1",
			".git/HEAD":    "ref: refs/heads/main",
		} {
			full := filepath.Join(wsDir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", rel, err)
			}
			if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
				t.Fatalf("write %s: %v", rel, err)
			}
		}

		src, err := os.ReadFile(filepath.Join("testdata", "parity", "02_cd_pwd_glob_fs.js"))
		if err != nil {
			t.Fatalf("read parity script: %v", err)
		}
		res, runErr := runBootstrappedCodingScript(t, ApplyOptions{WorkDir: wsDir}, string(src), map[string]any{
			"helperExe": helperExe,
		})
		if runErr != nil || res.Status != mode.StatusCompleted {
			t.Fatalf("02_cd_pwd_glob_fs failed: status=%s err=%v resErr=%+v", res.Status, runErr, res.Error)
		}
		m := res.Value.(map[string]any)
		if m["hasBackslashInPwd"] != false {
			t.Errorf("pwd() must not contain backslashes: %#v", m)
		}
		if m["skippedEnvAndGit"] != true {
			t.Errorf("glob did not skip .env and .git/: %#v", m)
		}
		if !reflect.DeepEqual(m["allTxt"], []any{"root.txt", "sub/note.txt"}) {
			t.Errorf("allTxt = %#v", m["allTxt"])
		}
		if !reflect.DeepEqual(m["braced"], []any{"src/a.go", "src/b.js"}) {
			t.Errorf("braced = %#v", m["braced"])
		}
		if m["subEndsWithSub"] != true || m["noteFromSub"] != "hello-sub" {
			t.Errorf("sub mismatch: %#v", m)
		}
		if !reflect.DeepEqual(m["subGlob"], []any{"note.txt"}) {
			t.Errorf("subGlob = %#v", m["subGlob"])
		}
		if m["childPwdMatchesSub"] != true || m["writtenBack"] != "ok-from-sub" {
			t.Errorf("child pwd / write mismatch: %#v", m)
		}
		if m["backMatchesRoot"] != true || m["roundtripMatchesRoot"] != true {
			t.Errorf("cd roundtrip mismatch: %#v", m)
		}
	})

	t.Run("03_process_env", func(t *testing.T) {
		wsDir := t.TempDir()
		src, err := os.ReadFile(filepath.Join("testdata", "parity", "03_process_env.js"))
		if err != nil {
			t.Fatalf("read parity script: %v", err)
		}
		baseEnv := append(os.Environ(),
			"DORO_API_KEY=sk-parity-secret-doro",
			"OPENAI_API_KEY=sk-parity-secret-openai",
		)
		res, runErr := runBootstrappedCodingScript(t, ApplyOptions{
			WorkDir:    wsDir,
			InitialEnv: baseEnv,
		}, string(src), map[string]any{
			"helperExe": helperExe,
		})
		if runErr != nil || res.Status != mode.StatusCompleted {
			t.Fatalf("03_process_env failed: status=%s err=%v resErr=%+v", res.Status, runErr, res.Error)
		}
		m := res.Value.(map[string]any)
		if m["hasDoroKeyInEnv"] != false || m["hasOpenAIKeyInEnv"] != false || m["childDoroKey"] != "<UNSET>" {
			t.Errorf("API keys leaked into process.env or child: %#v", m)
		}
		if m["inOperator"] != true || m["inKeys"] != true || m["childSawSet"] != "hello-parity-123" {
			t.Errorf("process.env set/propagate failed: %#v", m)
		}
		if m["afterDeleteVal"] != true || m["childSawDelete"] != "<UNSET>" {
			t.Errorf("process.env delete failed: %#v", m)
		}
		if m["caseBehaviorMatchesOS"] != true {
			t.Errorf("OS-specific case behavior mismatch: %#v", m)
		}
	})
}
