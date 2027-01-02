//go:build windows

package nodestdlib

import (
	"context"
	"os/exec"
	"syscall"
)

// buildShellCommand constructs a Windows cmd.exe command that passes fullCmd
// verbatim via SysProcAttr.CmdLine so Go's MSVCRT argument escaping does not
// corrupt embedded double quotes.
func buildShellCommand(ctx context.Context, fullCmd string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "cmd.exe")
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CmdLine = formatWindowsShellCmdLine(fullCmd)
	return cmd
}
