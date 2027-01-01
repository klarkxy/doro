package mcpbridge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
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
	stdoutReader := &eofNotifyReader{
		r:  stdout,
		ch: make(chan struct{}),
	}
	closer := &stdioProcessCloser{
		cmd:               t.cmd,
		stdin:             stdin,
		stdoutReader:      stdoutReader,
		tree:              tree,
		terminateDuration: td,
	}
	// Wrap stdout in io.NopCloser so IOTransport's Close delegates teardown
	// exclusively to closer.Close(), allowing cmd.Wait() to own closing the
	// stdout read end cleanly after all descendants exit.
	ioTransport := &mcp.IOTransport{
		Reader: io.NopCloser(stdoutReader),
		Writer: closer,
	}
	conn, err := ioTransport.Connect(ctx)
	if err != nil {
		_ = closer.Close()
		return nil, err
	}
	return conn, nil
}

// eofNotifyReader wraps a pipe reader and closes ch once Read returns EOF or
// any error, letting teardown observe when the server and all stdout-inheriting
// descendants have closed stdout without reaping the leader process yet. It
// also tracks whether any caller is actively reading so teardown can fall back
// immediately if no reader is draining stdout.
type eofNotifyReader struct {
	r      io.Reader
	once   sync.Once
	ch     chan struct{}
	active atomic.Int32
}

func (e *eofNotifyReader) Read(p []byte) (int, error) {
	e.active.Add(1)
	defer e.active.Add(-1)
	n, err := e.r.Read(p)
	if err != nil {
		e.once.Do(func() { close(e.ch) })
	}
	return n, err
}

func (e *eofNotifyReader) eof() <-chan struct{} {
	if e == nil {
		return nil
	}
	return e.ch
}

func (e *eofNotifyReader) isEOF() bool {
	if e == nil || e.ch == nil {
		return false
	}
	select {
	case <-e.ch:
		return true
	default:
		return false
	}
}

func (e *eofNotifyReader) hasActiveReader() bool {
	return e != nil && e.active.Load() > 0
}

type stdioProcessCloser struct {
	cmd               *exec.Cmd
	stdin             io.WriteCloser
	stdoutReader      *eofNotifyReader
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

	td := c.terminateDuration
	if td <= 0 {
		td = defaultStdioTerminateDuration
	}
	waitFor := func(ch <-chan struct{}, d time.Duration) bool {
		if ch == nil {
			return false
		}
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-ch:
			return true
		case <-timer.C:
			return false
		}
	}

	// 2. Wait briefly for graceful shutdown (both leader and any stdout-inheriting
	//    descendants closing stdout) BEFORE calling cmd.Wait(), keeping the leader
	//    PID/PGID pinned in the kernel so group signals cannot target a recycled PGID.
	//    If stdout is already at EOF, proceed directly to reaping. If no reader is
	//    actively draining stdoutReader (e.g., ioTransport.Connect failed or the
	//    upstream read loop exited early), stdoutEOF will never close, so fall back
	//    immediately to process-tree termination instead of burning td timeouts.
	forcedStop := false
	var stopErr error
	if !c.stdoutReader.isEOF() {
		if !c.stdoutReader.hasActiveReader() {
			forcedStop = true
			stopErr = c.tree.Kill()
		} else if !waitFor(c.stdoutReader.eof(), td) {
			forcedStop = true
			if !c.stdoutReader.hasActiveReader() && !c.stdoutReader.isEOF() {
				stopErr = c.tree.Kill()
			} else {
				// 3. Escalate to full process-tree termination before reaping:
				//    - Unix: SIGTERM to -pgid, wait up to td, then SIGKILL to -pgid.
				//    - Windows: TerminateJobObject directly (never Process.Signal(SIGTERM)).
				//    Stop already escalates to SIGKILL / TerminateJobObject before
				//    returning, so proceed directly to cmd.Wait() without waiting on
				//    stdoutEOF again.
				stopErr = c.tree.Stop(context.Background(), td, c.stdoutReader.eof())
			}
		}
	}

	// 4. Reap cmd.Wait asynchronously now that all group termination signals have
	//    been issued. MarkReaped immediately upon Wait completion so no subsequent
	//    signal can ever target a recycled Unix PGID.
	doneCh := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = c.cmd.Wait()
		c.tree.MarkReaped()
		close(doneCh)
	}()

	if !waitFor(doneCh, td) {
		forcedStop = true
		_ = c.tree.Kill()
		if !waitFor(doneCh, td) {
			c.tree.Close(false)
			if stopErr != nil {
				return stopErr
			}
			return errors.New("unresponsive stdio MCP subprocess")
		}
	}

	// 5. Release OS handles / mark Unix PGID reaped without sending any signals
	//    after cmd.Wait() has already reaped the leader.
	c.tree.Close(false)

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
