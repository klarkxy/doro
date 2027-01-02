//go:build !windows

package nodestdlib

import (
	"context"
	"os/exec"
)

// buildShellCommand constructs a Unix /bin/sh -c command for fullCmd.
func buildShellCommand(ctx context.Context, fullCmd string) *exec.Cmd {
	return exec.CommandContext(ctx, "/bin/sh", "-c", fullCmd)
}
