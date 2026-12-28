package tui

import (
	"io"
	"os"

	"github.com/mattn/go-isatty"
)

// NoColorEnabled reports whether NO_COLOR is set to a non-empty value per https://no-color.org/.
// If lookup is nil, os.LookupEnv is used.
func NoColorEnabled(lookup func(string) (string, bool)) bool {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	v, ok := lookup("NO_COLOR")
	return ok && v != ""
}

// IsTTYFile reports whether f refers to an interactive terminal device.
func IsTTYFile(f *os.File) bool {
	if f == nil {
		return false
	}
	fd := f.Fd()
	return isatty.IsTerminal(fd) || isatty.IsCygwinTerminal(fd)
}

// IsInteractiveIO reports whether both r and w are connected to interactive terminals.
func IsInteractiveIO(r io.Reader, w io.Writer) bool {
	rf, rok := r.(*os.File)
	wf, wok := w.(*os.File)
	if !rok || !wok {
		return false
	}
	return IsTTYFile(rf) && IsTTYFile(wf)
}
