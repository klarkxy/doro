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
	stdoutReader := newEOFNotifyReader(stdout)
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
		stdoutReader.markStopped()
		_ = closer.Close()
		return nil, err
	}
	return conn, nil
}

const readerSettleWindow = 25 * time.Millisecond

// eofNotifyReader wraps a pipe reader and closes ch once Read returns EOF or
// any error, letting teardown observe when the server and all stdout-inheriting
// descendants have closed stdout without reaping the leader process yet. It
// also tracks reader lifecycle (started, explicitly stopped, and in-flight
// Read calls) so teardown can fall back immediately when no reader ever started
// or Connect failed, while avoiding premature Kill() during brief gaps between
// consecutive Read() calls.
type eofNotifyReader struct {
	r         io.Reader
	once      sync.Once
	ch        chan struct{}
	readEnter chan struct{}
	started   atomic.Bool
	stopped   atomic.Bool
	active    atomic.Int32
}

func newEOFNotifyReader(r io.Reader) *eofNotifyReader {
	return &eofNotifyReader{
		r:         r,
		ch:        make(chan struct{}),
		readEnter: make(chan struct{}, 1),
	}
}

func (e *eofNotifyReader) Read(p []byte) (int, error) {
	e.started.Store(true)
	e.active.Add(1)
	if e.readEnter != nil {
		select {
		case e.readEnter <- struct{}{}:
		default:
		}
	}
	defer e.active.Add(-1)
	n, err := e.r.Read(p)
	if err != nil {
		e.once.Do(func() { close(e.ch) })
	}
	return n, err
}

func (e *eofNotifyReader) markStopped() {
	if e != nil {
		e.stopped.Store(true)
	}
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

// awaitActiveReader reports whether an upstream reader is actively draining
// stdout. If no reader ever started or the reader was explicitly marked
// stopped, it returns false immediately. If a reader has previously read but
// is momentarily between two Read() calls processing a message, it waits up to
// min(maxWait, readerSettleWindow) for Read() to resume or EOF to arrive.
func (e *eofNotifyReader) awaitActiveReader(maxWait time.Duration) bool {
	if e == nil || e.stopped.Load() || !e.started.Load() {
		return false
	}
	if e.active.Load() > 0 {
		return true
	}
	wait := readerSettleWindow
	if maxWait > 0 && maxWait < wait {
		wait = maxWait
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		if e.active.Load() > 0 {
			return true
		}
		if e.isEOF() || e.stopped.Load() {
			return false
		}
		select {
		case <-e.readEnter:
		case <-e.ch:
			return false
		case <-timer.C:
			return e.active.Load() > 0
		}
	}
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
		if !c.stdoutReader.awaitActiveReader(td) {
			if !c.stdoutReader.isEOF() {
				forcedStop = true
				stopErr = c.tree.Kill()
			}
		} else if !waitFor(c.stdoutReader.eof(), td) {
			forcedStop = true
			if !c.stdoutReader.awaitActiveReader(td) && !c.stdoutReader.isEOF() {
				stopErr = c.tree.Kill()
			} else if !c.stdoutReader.isEOF() {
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
