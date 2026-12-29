package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/klarkxy/doro/internal/hostcap"
)

func TestDoctorIgnoresRelativeCommandShadow(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	absolute := t.TempDir()
	file := "shopctl"
	if runtime.GOOS == "windows" {
		file += ".exe"
		t.Setenv("PATHEXT", ".EXE")
	}
	for _, dir := range []string{root, absolute} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte("no execution"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	app, _, _ := doctorFixture(t)
	flags := DefaultCommonFlagsForMode(ModeMCP)
	flags.HostCaps = hostcap.FullLocal()
	flags.CLI = []CLIDeclaration{{Command: "shopctl", Description: "format currency"}}
	for path, expected := range map[string]int{".": 0, "." + string(os.PathListSeparator) + absolute: 1} {
		t.Setenv("PATH", path)
		got, problem := app.readDoctorCapabilities(flags)
		if problem != "" || got.onPath != expected || got.missing != 1-expected {
			t.Errorf("want %d on PATH, snapshot %+v, problem %q", expected, got, problem)
		}
	}
}
