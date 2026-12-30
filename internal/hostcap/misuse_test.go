package hostcap

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestProcessEnvArgumentDiagnostics(t *testing.T) {
	const secret = "registered-test-secret"
	opts := ApplyOptions{WorkDir: t.TempDir(), InitialEnv: []string{}, SecretValues: []string{secret}}
	for _, tc := range []struct {
		key, value, reason string
	}{
		{"private=" + strings.Repeat("名", 125), "ok", "invalid environment variable name"},
		{"private" + strings.Repeat("x", 4000), "bad\x00value", "NUL byte"},
		{"DORO_API_KEY", "ok", "reserved secret"},
		{"private", secret, "registered secret"},
	} {
		res, err := runBootstrappedCodingScript(t, opts, `process.env[inputs.key] = inputs.value`,
			map[string]any{"key": tc.key, "value": tc.value})
		if !errors.Is(err, mode.ErrInvalidArgument) || res.Error == nil {
			t.Fatalf("%s: %v", tc.reason, err)
		}
		msg := res.Error.Message
		if !strings.Contains(msg, tc.reason) || !strings.Contains(msg, "process.env[key] = value") || len(msg) > 512 ||
			strings.Contains(msg, "envSet") || strings.Contains(msg, "called function") ||
			strings.Contains(msg, "private") || strings.Contains(msg, "DORO_API_KEY") || strings.Contains(msg, secret) {
			t.Errorf("%s: unsafe diagnostic (%d bytes): %.180q", tc.reason, len(msg), msg)
		}
	}
}

func TestFileMisuseRecovery(t *testing.T) {
	for _, caps := range []HostCaps{FullLocal(), {FS: FSReadWrite}, ReadOnly()} {
		t.Run(caps.String(), func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "notes.txt"), []byte("alpha\nbeta\n"), 0600); err != nil {
				t.Fatal(err)
			}
			reg, err := Build(t.Context(), caps, ApplyOptions{WorkDir: root, TrustMode: true, CompatLegacyFS: true}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer reg.Close()
			s, err := mode.New(reg.ApplyModeOptions(mode.Options{}))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			check := func(code string, want any) {
				t.Helper()
				res, err := s.Submit(t.Context(), mode.Request{Code: code})
				if err != nil || res.Value != want {
					t.Fatalf("%s: %+v, %v", code, res, err)
				}
			}
			misuse := func(code string, want ...string) string {
				t.Helper()
				res, err := s.Submit(t.Context(), mode.Request{Code: code})
				if !errors.Is(err, mode.ErrRuntime) || res.Error == nil || res.Status != mode.StatusRuntimeError {
					t.Fatalf("%s: %+v, %v", code, res, err)
				}
				msg := res.Error.Message
				for _, part := range want {
					if !strings.Contains(msg, part) {
						t.Errorf("missing %q in %q", part, msg)
					}
				}
				if strings.Contains(msg, "private") || strings.Contains(msg, root) || len(msg) > 512 {
					t.Errorf("unsafe diagnostic: %q", msg)
				}
				return msg
			}

			// Direct *mode.StaticRegistry builds (fs:read, fs) link straight to help("function:...").
			// Overlay builds (when process is mounted) fall back to help() per mode's overlay safety contract.
			_, isStatic := reg.Registry.(*mode.StaticRegistry)
			argHint := func(fnID string) string {
				if isStatic {
					return `help("` + fnID + `")`
				}
				return "pass the called function to help()"
			}

			check(`help.search("fs.read").matches[0].id`, "function:fs:read")
			// Under CompatLegacyFS: true, node:fs/promises is ALSO mounted alongside legacy fs.
			check(`typeof require("node:fs/promises").readFile`, "function")
			misuse(`const fs = require("fs"); fs.readFileSync("private", "utf8")`, "await fs.read(path)", ".content", "help(fs.read)", "truncated", "startLine", "endLine")
			check(`help(fs.read).includes("content")`, true)
			check(`const path = "notes.txt"; (await fs.read(path)).content`, "alpha\nbeta\n")
			check(`(await fs.read(path, {maxBytes: 6})).truncated`, true)
			check(`(await fs.read(path, {startLine: 2, endLine: 2})).content.trim()`, "beta")

			misuse(`await fs.read("private", "utf8")`, "opts must be an object", argHint("function:fs:read"))
			misuse(`await fs.read(undefined)`, "undefined", argHint("function:fs:read"))
			misuse(`await fs.read(path, {maxBytes: Promise.resolve(10)})`, "Promise", "await", argHint("function:fs:read"))
			misuse(`await fs.read(path, {["/private/".repeat(500)]: Promise.resolve(10)})`, "arg[1]", "await")
			misuse(`await fs.read(path, {get maxBytes() { throw Error("private") }})`, "arg[1]", "failed reading argument property")
			misuse(`await fs.read(path, new Proxy({}, {ownKeys(){throw Error("private")}}))`, "arg[1]", `unsupported JS object type "Proxy"`)
			check(`help("function:fs:read").includes("maxBytes")`, true)
			misuse(`await fs.grep("a", {mode: "private"})`, "mode must be one of", argHint("function:fs:grep"))
			misuse(`await fs.grep("[private", {regex: true})`, "invalid grep regex", argHint("function:fs:grep"))
			_, err = s.Submit(t.Context(), mode.Request{Code: `await fs.read(23)`})
			if !errors.Is(err, mode.ErrInvalidArgument) {
				t.Fatalf("lost argument error: %v", err)
			}

			if msg := misuse(`fs.mkdirSync("private")`, "help.search"); strings.Contains(msg, "fs.mkdir(") {
				t.Fatal(msg)
			}
			if !caps.HasFSWrite() {
				for _, code := range []string{`fs.write("private", "x")`, `fs.writeFileSync("private", "x")`, `fs.unlinkSync("private")`} {
					msg := misuse(code, "help.search")
					if strings.Contains(msg, "fs.write(") || strings.Contains(msg, "fs.remove(") || strings.Contains(msg, `require("exec")`) {
						t.Fatal(msg)
					}
				}
			} else {
				misuse(`fs.writeFileSync("private", "x")`, "await fs.write(path, content)", "help(fs.write)")
				if caps.Exec {
					misuse(`await require("exec").run("private", "private")`, "array of strings", argHint("function:exec:run"))
					misuse(`require("exec").execSync("private")`, "await exec.run(cmd, args)", "help(exec.run)")
				}
			}
		})
	}
}
