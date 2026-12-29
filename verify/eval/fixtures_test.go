// Package eval compares fixed offline tasks with direct reference calls.
// No user workspace, model, or persistent doro configuration is needed.
package eval

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type files map[string][]byte

func (f files) write(t *testing.T, root string) {
	t.Helper()
	for name, data := range f {
		path := filepath.Join(root, name)
		if dir := filepath.Dir(path); dir != root {
			check(t, os.MkdirAll(dir, 0700))
		}
		check(t, os.WriteFile(path, data, 0600))
	}
}

// Check the whole input tree after both arms, including unexpected outputs.
func (f files) verify(t *testing.T, root string) {
	t.Helper()
	seen := 0
	dirs := map[string]bool{".": true}
	for name := range f {
		for dir := path.Dir(name); !dirs[dir]; dir = path.Dir(dir) {
			dirs[dir] = true
		}
	}
	tree := os.DirFS(root)
	check(t, fs.WalkDir(tree, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && dirs[name] {
			return nil
		}
		want, ok := f[name]
		if !ok || !d.Type().IsRegular() {
			return fmt.Errorf("unexpected output %q", name)
		}
		got, err := fs.ReadFile(tree, name)
		if err != nil || !bytes.Equal(got, want) {
			return fmt.Errorf("changed input %q (read error: %v)", name, err)
		}
		seen++
		return nil
	}))
	if seen != len(f) {
		t.Fatalf("found %d files, want %d", seen, len(f))
	}
}

func newWindow(t *testing.T, reg mode.ModuleRegistry) *mode.Session {
	t.Helper()
	s, err := mode.New(mode.Options{Modules: reg})
	check(t, err)
	t.Cleanup(func() { check(t, s.Close()) })
	return s
}

func isolateModelEnv(t *testing.T) {
	t.Helper()
	// Avoid matching a developer's model variables against synthetic data.
	// These changes apply to this test process only and are restored by Go.
	for _, key := range secrets.DefaultSecretEnvVars {
		t.Setenv(key, "")
	}
}

func (f files) workspace(t *testing.T) (string, *mode.Session) {
	t.Helper()
	isolateModelEnv(t)
	root := t.TempDir()
	f.write(t, root)
	t.Cleanup(func() { f.verify(t, root) })
	res, err := hostcap.Build(t.Context(), hostcap.ReadOnly(), hostcap.ApplyOptions{
		WorkDir: root, ConfineWorkDir: true, InitialEnv: []string{},
	}, nil)
	check(t, err)
	t.Cleanup(func() { check(t, res.Close()) })
	return root, newWindow(t, res.Registry)
}

func turn(t *testing.T, s *mode.Session, code string, inputs map[string]any) any {
	t.Helper()
	r, err := s.Submit(t.Context(), mode.Request{Code: code, Inputs: inputs, Timeout: time.Minute})
	check(t, err)
	return answer(t, r)
}

func answer(t *testing.T, r mode.Result) any {
	t.Helper()
	if r.Status != mode.StatusCompleted || !r.HasResult || r.Truncated || r.Preview || len(r.Logs) > 0 || r.LogsTruncated {
		t.Fatalf("incomplete or noisy answer: status=%s result=%v truncated=%v preview=%v logs=%d", r.Status, r.HasResult, r.Truncated, r.Preview, len(r.Logs))
	}
	return r.Value
}

// Compare the entire JSON answer, independent of Go integer widths.
func equal(t *testing.T, got, want any) {
	t.Helper()
	a, err := json.Marshal(got)
	check(t, err)
	b, err := json.Marshal(want)
	check(t, err)
	if !bytes.Equal(a, b) {
		t.Fatalf("got %.512s, want %.512s", a, b)
	}
}

// Same service/status/latency fields as verify's L2 stats replay, plus a row ID.
func logs() files {
	var b bytes.Buffer
	services := [...]string{"auth", "billing", "search", "orders"}
	for i := range 100_000 {
		status := 200
		if i%7 == 0 {
			status = 503
		}
		fmt.Fprintf(&b, `{"id":%d,"service":"%s","status":%d,"latency_ms":%d}`+"\n", i+1, services[i%4], status, 10+i*37%991)
	}
	return files{"requests.jsonl": b.Bytes()}
}

func inventory() files {
	f := files{}
	for i := range 5000 {
		ext := "log"
		if i%5 == 0 {
			ext = "csv"
		}
		f[fmt.Sprintf("job-%04d.%s", i, ext)] = bytes.Repeat([]byte("x"), i%10+1)
	}
	return f
}

func sources() files {
	f := files{
		".gitignore":   []byte("generated.go\n"),
		"generated.go": []byte("package src\n// ReadJob( WriteJob(\n"),
		"notes.md":     []byte("ReadJob( WriteJob(\n"),
	}
	for i := range 96 {
		src := fmt.Sprintf("package svc\nfunc Job%d() {\n", i)
		src += strings.Repeat("\tReadJob()\n", i%3)
		src += strings.Repeat("\tWriteJob()\n", i%2)
		f[fmt.Sprintf("svc%d/job%02d.go", i%4, i)] = []byte(src + "}\n")
	}
	return f
}

// Explicitly export synthetic data for independent host/model trials.
// Refuse existing directories, even empty ones.
var exportDir = flag.String("eval-fixtures", "", "new absolute directory for offline task inputs")

func TestExportFixtures(t *testing.T) {
	if *exportDir == "" {
		t.Skip("optional manual trial setup")
	}
	if !filepath.IsAbs(*exportDir) {
		t.Fatal("use an absolute path to a new directory")
	}
	if slices.Contains(strings.Split(filepath.ToSlash(*exportDir), "/"), "..") {
		t.Fatal("parent references are not allowed in the export path")
	}
	check(t, os.Mkdir(*exportDir, 0700))
	for name, makeFiles := range map[string]func() files{"logs": logs, "inventory": inventory, "src": sources} {
		dir := filepath.Join(*exportDir, name)
		check(t, os.Mkdir(dir, 0700))
		f := makeFiles()
		f.write(t, dir)
		f.verify(t, dir)
	}
}
