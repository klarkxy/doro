package mcpbridge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/klarkxy/doro/internal/proctree"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const defaultStdioTerminateDuration = 2 * time.Second

// stdioTerminateDuration is mutable for fast unit tests.
var stdioTerminateDuration = defaultStdioTerminateDuration

// stdioProcessTransport implements mcp.Transport over mcp.IOTransport with
// cross-platform process-tree isolation via internal/proctree. Unlike go-sdk's
// mcp.CommandTransport, teardown closes stdin, waits briefly for graceful exit,
// and terminates the entire process group (Unix) or Job Object (Windows)
// without calling Process.Signal(syscall.SIGTERM) on Windows.
type stdioProcessTransport struct {
	cmd               *exec.Cmd
	terminateDuration time.Duration
}

func (t *stdioProcessTransport) Connect(ctx context.Context) (mcp.Connection, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tree, err := proctree.Prepare(t.cmd, proctree.Options{})
	if err != nil {
		return nil, err
	}
	stdout, err := t.cmd.StdoutPipe()
	if err != nil {
		tree.Close(false)
		return nil, err
	}
	stdin, err := t.cmd.StdinPipe()
	if err != nil {
		_ = stdout.Close()
		tree.Close(false)
		return nil, err
	}
	if err := t.cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		tree.Close(false)
		return nil, err
	}
	if err := tree.AfterStart(); err != nil {
		_ = stdin.Close()
		tree.Close(true)
		_ = t.cmd.Wait()
		return nil, err
	}

	td := t.terminateDuration
	if td <= 0 {
		td = stdioTerminateDuration
	}
	closer := &stdioProcessCloser{
		cmd:               t.cmd,
		stdin:             stdin,
		tree:              tree,
		terminateDuration: td,
	}
	// Wrap stdout in io.NopCloser so IOTransport's Close delegates teardown
	// exclusively to closer.Close(), allowing cmd.Wait() to own closing the
	// stdout read end cleanly after all descendants exit.
	ioTransport := &mcp.IOTransport{
		Reader: io.NopCloser(stdout),
		Writer: closer,
	}
	conn, err := ioTransport.Connect(ctx)
	if err != nil {
		_ = closer.Close()
		return nil, err
	}
	return conn, nil
}

type stdioProcessCloser struct {
	cmd               *exec.Cmd
	stdin             io.WriteCloser
	tree              *proctree.Handle
	terminateDuration time.Duration

	closeOnce sync.Once
	closeErr  error
}

func (c *stdioProcessCloser) Write(p []byte) (int, error) {
	return c.stdin.Write(p)
}

func (c *stdioProcessCloser) Close() error {
	c.closeOnce.Do(func() {
		c.closeErr = c.closeTree()
	})
	return c.closeErr
}

func (c *stdioProcessCloser) closeTree() error {
	// 1. Close stdin to request graceful MCP stdio shutdown.
	stdinErr := c.stdin.Close()
	if errors.Is(stdinErr, os.ErrClosed) {
		stdinErr = nil
	}

	// 2. Reap cmd.Wait asynchronously so we can bound graceful exit and escalation.
	doneCh := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = c.cmd.Wait()
		close(doneCh)
	}()

	td := c.terminateDuration
	if td <= 0 {
		td = defaultStdioTerminateDuration
	}
	waitForExit := func(d time.Duration) bool {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-doneCh:
			return true
		case <-timer.C:
			return false
		}
	}

	forcedStop := false
	if !waitForExit(td) {
		forcedStop = true
		// 3. Escalate to full process-tree termination:
		//    - Unix: SIGTERM to -pgid, wait up to td, then SIGKILL to -pgid.
		//    - Windows: TerminateJobObject directly (never Process.Signal(SIGTERM)).
		stopErr := c.tree.Stop(context.Background(), td, doneCh)
		if !waitForExit(td) {
			_ = c.tree.Kill()
			if !waitForExit(td) {
				c.tree.Close(true)
				if stopErr != nil {
					return stopErr
				}
				return errors.New("unresponsive stdio MCP subprocess")
			}
		}
	}

	// 4. Always reap any lingering descendants (e.g. wrapper children that survived
	//    leader exit) and release OS handles / mark Unix PGID reaped.
	c.tree.Close(true)

	if stdinErr != nil {
		return fmt.Errorf("closing stdin: %w", stdinErr)
	}
	if waitErr != nil {
		var exitErr *exec.ExitError
		if forcedStop && errors.As(waitErr, &exitErr) {
			return nil
		}
		return waitErr
	}
	return nil
}
