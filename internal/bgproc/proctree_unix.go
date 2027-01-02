//go:build !windows

package bgproc

import (
	"os/exec"

	"github.com/klarkxy/doro/internal/proctree"
)

func prepareProcessTree(cmd *exec.Cmd) (*proctree.Handle, error) {
	return proctree.Prepare(cmd, proctree.Options{
		FailClosed:  true,
		ErrorPrefix: "bgproc",
	})
}
