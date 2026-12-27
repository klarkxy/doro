package preset

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestFileMisuseRecovery(t *testing.T) {
	for _, name := range []string{CodingPresetName, ReadOnlyPresetName} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "notes.txt"), []byte("alpha\nbeta\n"), 0600); err != nil {
				t.Fatal(err)
			}
			reg, err := DefaultRegistry().Build(t.Context(), []string{name}, ApplyOptions{WorkDir: root, TrustMode: true}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer reg.Close()
			s, err := mode.New(mode.Options{Modules: reg.Registry})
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

			check(`help.search("fs.read").matches[0].id`, "function:fs:read")
			misuse(`require("node:fs/promises")`, `require("fs")`, `help("fs")`)
			misuse(`const fs = require("fs"); fs.readFileSync("private", "utf8")`, "await fs.read(path)", ".content", "help(fs.read)", "truncated", "startLine", "endLine")
			check(`help(fs.read).includes("content")`, true)
			check(`const path = "notes.txt"; (await fs.read(path)).content`, "alpha\nbeta\n")
			check(`(await fs.read(path, {maxBytes: 6})).truncated`, true)
			check(`(await fs.read(path, {startLine: 2, endLine: 2})).content.trim()`, "beta")

			if msg := misuse(`fs.mkdirSync("private")`, "help.search"); strings.Contains(msg, "fs.mkdir(") {
				t.Fatal(msg)
			}
			if name == ReadOnlyPresetName {
				for _, code := range []string{`fs.write("private", "x")`, `fs.writeFileSync("private", "x")`, `fs.unlinkSync("private")`, `require("child_process")`} {
					msg := misuse(code, "help.search")
					if strings.Contains(msg, "fs.write(") || strings.Contains(msg, "fs.remove(") || strings.Contains(msg, `require("exec")`) {
						t.Fatal(msg)
					}
				}
			} else {
				misuse(`fs.writeFileSync("private", "x")`, "await fs.write(path, content)", "help(fs.write)")
				misuse(`require("exec").execSync("private")`, "await exec.run(cmd, args)", "help(exec.run)")
			}
		})
	}
}
