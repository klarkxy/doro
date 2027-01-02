package bgproc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klarkxy/doro/internal/proctree"
	"github.com/klarkxy/doro/internal/secrets"
)

var managerInstanceCounter atomic.Uint64

func newManagerInstanceID() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("%x", managerInstanceCounter.Add(1))
}

const (
	// DefaultMaxProcs is the default concurrent running process limit per window.
	DefaultMaxProcs = 8

	// DefaultWaitReadyTimeout is used when WaitReadyOptions.Timeout <= 0.
	DefaultWaitReadyTimeout = 15 * time.Second

	// DefaultStopGrace is the default graceful shutdown duration before SIGKILL.
	DefaultStopGrace = 2 * time.Second

	// probePollInterval bounds TCP/HTTP readiness probe frequency.
	probePollInterval = 40 * time.Millisecond
)

var (
	// ErrManagerClosed indicates the Manager has been closed (e.g. VM reset/archive/close).
	ErrManagerClosed = errors.New("bgproc: manager is closed")

	// ErrMaxProcesses indicates the per-window concurrent running process limit was reached.
	ErrMaxProcesses = errors.New("bgproc: maximum concurrent background processes reached")

	// ErrProcessNotFound indicates no background process exists with the given ID in this window/generation.
	ErrProcessNotFound = errors.New("bgproc: process not found in current window")

	// ErrInvalidSpec indicates StartSpec is missing required fields (e.g. empty Command).
	ErrInvalidSpec = errors.New("bgproc: invalid start spec")

	// ErrInvalidWaitOptions indicates WaitReadyOptions is missing a condition or has invalid parameters.
	ErrInvalidWaitOptions = errors.New("bgproc: invalid waitReady options")

	// ErrNonLoopbackTarget rejects WaitReady TCP/HTTP probes pointing outside loopback.
	ErrNonLoopbackTarget = errors.New("bgproc: waitReady host/url must target loopback (127.0.0.1, ::1, or localhost)")
)

// State represents the lifecycle state of a managed background process.
type State string

const (
	StateRunning State = "running"
	StateExited  State = "exited"
	StateStopped State = "stopped"
	StateFailed  State = "failed"
)

// StartSpec describes one background process invocation.
type StartSpec struct {
	Command        string   // resolved executable path
	DisplayCommand string   // basename/display label for safe listings & receipts
	Args           []string // argument vector
	CWD            string   // working directory
	Env            []string // scrubbed + single-command overrides + authorized secretEnv
	Stdin          string   // optional one-shot stdin content; empty means EOF
	MaxLogBytes    int      // per-stream ring buffer cap; defaults to DefaultMaxLogBytes
}

func (s StartSpec) clone() StartSpec {
	cp := s
	if s.Args != nil {
		cp.Args = slices.Clone(s.Args)
	}
	if s.Env != nil {
		cp.Env = slices.Clone(s.Env)
	}
	return cp
}

// Info describes a managed background process snapshot.
type Info struct {
	ID                 string     `json:"id"`
	PID                int        `json:"pid"`
	Command            string     `json:"command"`
	CWD                string     `json:"cwd"`
	Status             State      `json:"status"`
	ExitCode           *int       `json:"exit_code,omitempty"`
	StartedAt          time.Time  `json:"started_at"`
	EndedAt            *time.Time `json:"ended_at,omitempty"`
	DurationMs         int64      `json:"duration_ms"`
	StdoutBytes        int64      `json:"stdout_bytes"`
	StderrBytes        int64      `json:"stderr_bytes"`
	StdoutDroppedBytes int64      `json:"stdout_dropped_bytes,omitempty"`
	StderrDroppedBytes int64      `json:"stderr_dropped_bytes,omitempty"`
	NextCursor         int64      `json:"next_cursor"`
}

// WaitReadyOptions configures Manager.WaitReady. Wait timeout NEVER stops the process.
type WaitReadyOptions struct {
	Pattern string        // substring match (mutually exclusive with Regex)
	Regex   string        // RE2 regular expression match
	Stream  string        // "" | "all" | "stdout" | "stderr"
	After   int64         // only inspect log chunks with Seq > After
	Port    int           // loopback TCP port readiness check
	Host    string        // defaults to "127.0.0.1" (loopback only)
	URL     string        // loopback HTTP(S) GET readiness probe (2xx/3xx/4xx counts as ready)
	Timeout time.Duration // default DefaultWaitReadyTimeout; timeout NEVER stops the process
}

// WaitReadyResult reports the outcome of Manager.WaitReady.
type WaitReadyResult struct {
	Ready      bool   `json:"ready"`
	Status     State  `json:"status"`
	Matched    string `json:"matched,omitempty"`
	ExitCode   *int   `json:"exit_code,omitempty"`
	TimedOut   bool   `json:"timed_out,omitempty"`
	ElapsedMs  int64  `json:"elapsed_ms"`
	NextCursor int64  `json:"next_cursor"`
}

type managedProc struct {
	id         string
	order      int64
	spec       StartSpec
	displayCmd string
	cwd        string
	startedAt  time.Time
	logs       *logBuffer
	tree       *proctree.Handle
	doneCh     chan struct{}

	mu            sync.Mutex
	pid           int
	status        State
	stopRequested bool
	exitCode      *int
	endedAt       *time.Time
}

func (p *managedProc) snapshot() Info {
	p.mu.Lock()
	status := p.status
	pid := p.pid
	var exitCode *int
	if p.exitCode != nil {
		v := *p.exitCode
		exitCode = &v
	}
	var endedAt *time.Time
	var dur time.Duration
	if p.endedAt != nil {
		t := *p.endedAt
		endedAt = &t
		dur = t.Sub(p.startedAt)
	} else {
		dur = time.Since(p.startedAt)
	}
	p.mu.Unlock()

	if dur < 0 {
		dur = 0
	}
	st := p.logs.stats()
	return Info{
		ID:                 p.id,
		PID:                pid,
		Command:            p.displayCmd,
		CWD:                p.cwd,
		Status:             status,
		ExitCode:           exitCode,
		StartedAt:          p.startedAt,
		EndedAt:            endedAt,
		DurationMs:         dur.Milliseconds(),
		StdoutBytes:        st.stdoutBytes,
		StderrBytes:        st.stderrBytes,
		StdoutDroppedBytes: st.stdoutDroppedBytes,
		StderrDroppedBytes: st.stderrDroppedBytes,
		NextCursor:         st.nextCursor,
	}
}

// Manager owns all background processes spawned by one window/VM generation.
// Closing the Manager terminates every owned process tree and prevents any
// subsequent launches or handle reuse.
type Manager struct {
	ownerGen    int
	instanceID  string
	maxProcs    int
	maxRetained int
	scrubber    *secrets.SecretScrubber

	mu      sync.Mutex
	closed  bool
	nextSeq int64
	procs   map[string]*managedProc
	order   []string
}

// NewManager creates a generation-bound background process Manager with a
// globally unique instance identity so handle IDs never collide across windows
// or retired VM generations.
func NewManager(ownerGen int, maxProcs int, scrubber *secrets.SecretScrubber) *Manager {
	if maxProcs <= 0 {
		maxProcs = DefaultMaxProcs
	}
	return &Manager{
		ownerGen:    ownerGen,
		instanceID:  newManagerInstanceID(),
		maxProcs:    maxProcs,
		maxRetained: max(maxProcs*4, 16),
		scrubber:    scrubber,
		procs:       make(map[string]*managedProc),
	}
}

// OwnerGeneration returns the VM/window generation bound to this Manager.
func (m *Manager) OwnerGeneration() int {
	return m.ownerGen
}

// Start spawns a background process that outlives the calling turn's ctx and
// remains owned by this Manager until Stop, Restart, CloseAll, or natural exit.
func (m *Manager) Start(ctx context.Context, spec StartSpec) (Info, error) {
	if ctx != nil && ctx.Err() != nil {
		return Info{}, ctx.Err()
	}
	if strings.TrimSpace(spec.Command) == "" {
		return Info{}, fmt.Errorf("%w: command must not be empty", ErrInvalidSpec)
	}
	specCopy := spec.clone()
	displayCmd := strings.TrimSpace(specCopy.DisplayCommand)
	if displayCmd == "" {
		displayCmd = filepath.Base(specCopy.Command)
	}

	// Reserve an active slot and unique ID before spawning.
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return Info{}, ErrManagerClosed
	}
	running := m.runningCountLocked()
	if running >= m.maxProcs {
		m.mu.Unlock()
		return Info{}, fmt.Errorf("%w: limit=%d", ErrMaxProcesses, m.maxProcs)
	}
	m.nextSeq++
	seq := m.nextSeq
	id := fmt.Sprintf("bg_%d_%s_%d", m.ownerGen, m.instanceID, seq)

	proc := &managedProc{
		id:         id,
		order:      seq,
		spec:       specCopy,
		displayCmd: displayCmd,
		cwd:        specCopy.CWD,
		startedAt:  time.Now().UTC(),
		logs:       newLogBuffer(specCopy.MaxLogBytes),
		doneCh:     make(chan struct{}),
		status:     StateRunning,
	}
	m.procs[id] = proc
	m.order = append(m.order, id)
	m.pruneRetainedLocked()
	m.mu.Unlock()

	// Build OS command (deliberately NOT bound to turn ctx so the server outlives the turn).
	cmd := exec.Command(specCopy.Command, specCopy.Args...)
	if specCopy.CWD != "" {
		cmd.Dir = specCopy.CWD
	}
	if specCopy.Env != nil {
		cmd.Env = specCopy.Env
	}
	if specCopy.Stdin != "" {
		cmd.Stdin = strings.NewReader(specCopy.Stdin)
	}

	// Manage OS pipe pairs directly instead of cmd.StdoutPipe/cmd.StderrPipe so
	// cmd.Wait() can observe leader exit independently even if a grandchild
	// inherits the write ends, and so pipe teardown always has a bounded exit path.
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		m.markLaunchFailed(proc)
		return proc.snapshot(), fmt.Errorf("bgproc: stdout pipe: %w", err)
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		m.markLaunchFailed(proc)
		return proc.snapshot(), fmt.Errorf("bgproc: stderr pipe: %w", err)
	}
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW

	tree, err := prepareProcessTree(cmd)
	if err != nil {
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		_ = stderrR.Close()
		_ = stderrW.Close()
		m.markLaunchFailed(proc)
		return proc.snapshot(), fmt.Errorf("bgproc: prepare %s: %w", displayCmd, err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		_ = stderrR.Close()
		_ = stderrW.Close()
		tree.Close(true)
		m.markLaunchFailed(proc)
		return proc.snapshot(), fmt.Errorf("bgproc: start %s: %w", displayCmd, err)
	}
	// Close parent copies of write ends immediately so EOF propagates as soon
	// as the child process tree closes its inherited descriptors.
	_ = stdoutW.Close()
	_ = stderrW.Close()

	// Call tree.AfterStart() BEFORE publishing proc.tree so concurrent Stop/CloseAll
	// never observes an unassigned Windows Job Object. Propagate any process-tree
	// binding error cleanly and terminate the process instead of running unmanaged.
	if err := tree.AfterStart(); err != nil {
		_ = cmd.Process.Kill()
		_ = stdoutR.Close()
		_ = stderrR.Close()
		_ = cmd.Wait()
		tree.MarkReaped()
		tree.Close(true)
		m.markLaunchFailed(proc)
		return proc.snapshot(), fmt.Errorf("bgproc: bind process tree %s: %w", displayCmd, err)
	}

	proc.mu.Lock()
	proc.pid = cmd.Process.Pid
	proc.tree = tree
	stopDuringStart := proc.stopRequested
	proc.mu.Unlock()

	m.mu.Lock()
	closedDuringStart := m.closed
	m.mu.Unlock()
	if closedDuringStart || stopDuringStart {
		proc.mu.Lock()
		proc.stopRequested = true
		proc.mu.Unlock()
		_ = tree.Stop(context.Background(), 0, proc.doneCh)
	}

	// Drain stdout and stderr concurrently.
	var pipeWG sync.WaitGroup
	pipeWG.Add(2)
	go func() {
		defer pipeWG.Done()
		drainPipe("stdout", stdoutR, proc.logs, m.scrubber)
	}()
	go func() {
		defer pipeWG.Done()
		drainPipe("stderr", stderrR, proc.logs, m.scrubber)
	}()
	pipeDone := make(chan struct{})
	go func() {
		pipeWG.Wait()
		close(pipeDone)
	}()

	go func() {
		// Observe leader exit independently of pipe EOF so a grandchild holding
		// stdout/stderr cannot keep an exited leader stuck in StateRunning forever.
		waitErr := cmd.Wait()
		// Clean up any surviving descendants in the process tree (both pipe-holding
		// and stdio-redirected children) BEFORE marking the tree reaped/closed.
		tree.KillAfterLeaderExit()
		tree.MarkReaped()
		tree.Close(true)

		// Drain buffered pipe output with a bounded deadline; if any rogue
		// process still holds a pipe descriptor, force-close read ends so
		// drainPipe goroutines exit cleanly without deadlocking CloseAll.
		select {
		case <-pipeDone:
		case <-time.After(2 * time.Second):
			_ = stdoutR.Close()
			_ = stderrR.Close()
			<-pipeDone
		}

		code := 0
		if waitErr != nil {
			var exitErr *exec.ExitError
			if errors.As(waitErr, &exitErr) {
				code = exitErr.ExitCode()
			} else {
				code = -1
			}
		}
		ended := time.Now().UTC()

		proc.mu.Lock()
		proc.exitCode = &code
		proc.endedAt = &ended
		if proc.stopRequested {
			proc.status = StateStopped
		} else {
			proc.status = StateExited
		}
		proc.mu.Unlock()

		// Wake any WaitReady/WaitExit listeners.
		proc.logs.mu.Lock()
		close(proc.logs.notifyCh)
		proc.logs.notifyCh = make(chan struct{})
		proc.logs.mu.Unlock()

		close(proc.doneCh)
	}()

	if closedDuringStart {
		<-proc.doneCh
		return proc.snapshot(), ErrManagerClosed
	}

	return proc.snapshot(), nil
}

func (m *Manager) markLaunchFailed(proc *managedProc) {
	ended := time.Now().UTC()
	proc.mu.Lock()
	proc.status = StateFailed
	proc.endedAt = &ended
	proc.mu.Unlock()
	close(proc.doneCh)
}

func drainPipe(stream string, r io.ReadCloser, buf *logBuffer, scrubber *secrets.SecretScrubber) {
	defer r.Close()
	ing := newStreamIngester(stream, buf, scrubber)
	tmp := make([]byte, 4096)
	for {
		n, err := r.Read(tmp)
		if n > 0 {
			ing.Write(tmp[:n])
		}
		if err != nil {
			break
		}
	}
	ing.FlushEOF()
}

func (m *Manager) getProc(id string) (*managedProc, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrManagerClosed
	}
	p, ok := m.procs[id]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrProcessNotFound, id)
	}
	return p, nil
}

// Status returns the current Info snapshot for process id.
func (m *Manager) Status(id string) (Info, error) {
	p, err := m.getProc(id)
	if err != nil {
		return Info{}, err
	}
	return p.snapshot(), nil
}

// Spec returns a secret-free copy of the StartSpec used to launch process id
// (Env and Stdin are omitted) so callers such as exec.restart approval cards
// can display the resolved command, arguments, and working directory.
func (m *Manager) Spec(id string) (StartSpec, error) {
	p, err := m.getProc(id)
	if err != nil {
		return StartSpec{}, err
	}
	p.mu.Lock()
	spec := StartSpec{
		Command:        p.spec.Command,
		DisplayCommand: p.spec.DisplayCommand,
		Args:           slices.Clone(p.spec.Args),
		CWD:            p.spec.CWD,
		MaxLogBytes:    p.spec.MaxLogBytes,
	}
	p.mu.Unlock()
	return spec, nil
}

// Logs reads bounded, redacted log chunks from process id.
func (m *Manager) Logs(id string, opts LogsOptions) (LogsResult, error) {
	return m.LogsWithScrubber(id, opts, m.scrubber)
}

// LogsWithScrubber reads bounded log chunks from process id after cross-chunk
// re-redacting retained stream logs against scrubber (falling back to m.scrubber).
func (m *Manager) LogsWithScrubber(id string, opts LogsOptions, scrubber *secrets.SecretScrubber) (LogsResult, error) {
	p, err := m.getProc(id)
	if err != nil {
		return LogsResult{}, err
	}
	if scrubber == nil {
		scrubber = m.scrubber
	}
	info := p.snapshot()
	return p.logs.read(p.id, info.Status, opts, scrubber), nil
}

// WaitReady waits until the target process satisfies a log pattern/regex,
// loopback TCP port, or loopback HTTP URL probe, or exits early, or times out.
// IMPORTANT: Timeout NEVER stops the process.
func (m *Manager) WaitReady(ctx context.Context, id string, opts WaitReadyOptions) (WaitReadyResult, error) {
	return m.WaitReadyWithScrubber(ctx, id, opts, m.scrubber)
}

// WaitReadyWithScrubber behaves like WaitReady while cross-chunk re-redacting
// retained logs against scrubber before evaluating pattern/regex matches.
func (m *Manager) WaitReadyWithScrubber(ctx context.Context, id string, opts WaitReadyOptions, scrubber *secrets.SecretScrubber) (WaitReadyResult, error) {
	p, err := m.getProc(id)
	if err != nil {
		return WaitReadyResult{}, err
	}
	if scrubber == nil {
		scrubber = m.scrubber
	}
	if opts.Pattern != "" && opts.Regex != "" {
		return WaitReadyResult{}, fmt.Errorf("%w: pattern and regex are mutually exclusive", ErrInvalidWaitOptions)
	}
	hasLog := opts.Pattern != "" || opts.Regex != ""
	hasPort := opts.Port != 0
	hasURL := strings.TrimSpace(opts.URL) != ""
	if !hasLog && !hasPort && !hasURL {
		return WaitReadyResult{}, fmt.Errorf("%w: must specify pattern, regex, port, or url", ErrInvalidWaitOptions)
	}

	var re *regexp.Regexp
	if opts.Regex != "" {
		re, err = regexp.Compile(opts.Regex)
		if err != nil {
			return WaitReadyResult{}, fmt.Errorf("%w: invalid regex: %v", ErrInvalidWaitOptions, err)
		}
	}

	var tcpAddr string
	if hasPort {
		if opts.Port < 1 || opts.Port > 65535 {
			return WaitReadyResult{}, fmt.Errorf("%w: port %d out of range [1, 65535]", ErrInvalidWaitOptions, opts.Port)
		}
		host := strings.TrimSpace(opts.Host)
		if host == "" {
			host = "127.0.0.1"
		}
		if !isLoopbackHost(host) {
			return WaitReadyResult{}, fmt.Errorf("%w: got host %q", ErrNonLoopbackTarget, host)
		}
		tcpAddr = net.JoinHostPort(host, strconv.Itoa(opts.Port))
	}

	var probeURL string
	var httpClient *http.Client
	var httpTransport *http.Transport
	if hasURL {
		u, parseErr := url.Parse(strings.TrimSpace(opts.URL))
		if parseErr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			return WaitReadyResult{}, fmt.Errorf("%w: invalid url %q", ErrInvalidWaitOptions, opts.URL)
		}
		if !isLoopbackHost(u.Hostname()) {
			return WaitReadyResult{}, fmt.Errorf("%w: got url host %q", ErrNonLoopbackTarget, u.Hostname())
		}
		probeURL = u.String()
		httpTransport = &http.Transport{
			Proxy:             nil, // Never route loopback readiness probes through HTTP_PROXY/HTTPS_PROXY.
			DisableKeepAlives: true,
			DialContext:       loopbackDialContext,
		}
		defer httpTransport.CloseIdleConnections()
		httpClient = &http.Client{
			Transport: httpTransport,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("too many redirects")
				}
				if !isLoopbackHost(req.URL.Hostname()) {
					return ErrNonLoopbackTarget
				}
				return nil
			},
		}
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultWaitReadyTimeout
	}
	if ctx == nil {
		ctx = context.Background()
	}

	start := time.Now()
	deadline := start.Add(timeout)
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	var probeTicker *time.Ticker
	var probeC <-chan time.Time
	if hasPort || hasURL {
		probeTicker = time.NewTicker(probePollInterval)
		defer probeTicker.Stop()
		probeC = probeTicker.C
	}

	checkReady := func() (bool, string, int64) {
		chunks, latestSeq := p.logs.snapshotAfter(opts.Stream, opts.After, scrubber)
		var matchedParts []string
		if hasLog {
			matched, ok := matchLogChunks(chunks, opts.Pattern, re)
			if !ok {
				return false, "", latestSeq
			}
			matchedParts = append(matchedParts, matched)
		}
		if hasPort {
			rem := time.Until(deadline)
			if rem <= 0 {
				return false, "", latestSeq
			}
			dialTimeout := min(150*time.Millisecond, rem)
			dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
			conn, dialErr := loopbackDialContext(dialCtx, "tcp", tcpAddr)
			cancel()
			if dialErr != nil {
				return false, "", latestSeq
			}
			_ = conn.Close()
			matchedParts = append(matchedParts, "tcp:"+tcpAddr)
		}
		if hasURL {
			rem := time.Until(deadline)
			if rem <= 0 {
				return false, "", latestSeq
			}
			reqTimeout := min(500*time.Millisecond, rem)
			reqCtx, cancel := context.WithTimeout(ctx, reqTimeout)
			req, reqErr := http.NewRequestWithContext(reqCtx, http.MethodGet, probeURL, nil)
			if reqErr != nil {
				cancel()
				return false, "", latestSeq
			}
			resp, doErr := httpClient.Do(req)
			if doErr != nil {
				cancel()
				return false, "", latestSeq
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			cancel()
			if resp.StatusCode < 200 || resp.StatusCode >= 500 {
				return false, "", latestSeq
			}
			matchedParts = append(matchedParts, fmt.Sprintf("http:%d", resp.StatusCode))
		}
		return true, strings.Join(matchedParts, "; "), latestSeq
	}

	for {
		// Subscribe BEFORE checking so we cannot miss an event published between check & select.
		notifyCh := p.logs.waitCh()

		if ready, matched, nextCursor := checkReady(); ready {
			info := p.snapshot()
			return WaitReadyResult{
				Ready:      true,
				Status:     info.Status,
				Matched:    matched,
				ExitCode:   info.ExitCode,
				ElapsedMs:  time.Since(start).Milliseconds(),
				NextCursor: nextCursor,
			}, nil
		}

		// If process already exited, do one final check (already done above after doneCh
		// was closed post-pipe-flush) and report early exit cleanly.
		select {
		case <-p.doneCh:
			if ready, matched, nextCursor := checkReady(); ready {
				info := p.snapshot()
				return WaitReadyResult{
					Ready:      true,
					Status:     info.Status,
					Matched:    matched,
					ExitCode:   info.ExitCode,
					ElapsedMs:  time.Since(start).Milliseconds(),
					NextCursor: nextCursor,
				}, nil
			}
			info := p.snapshot()
			return WaitReadyResult{
				Ready:      false,
				Status:     info.Status,
				ExitCode:   info.ExitCode,
				ElapsedMs:  time.Since(start).Milliseconds(),
				NextCursor: info.NextCursor,
			}, nil
		default:
		}

		select {
		case <-notifyCh:
		case <-probeC:
		case <-p.doneCh:
		case <-timer.C:
			info := p.snapshot()
			return WaitReadyResult{
				Ready:      false,
				Status:     info.Status,
				ExitCode:   info.ExitCode,
				TimedOut:   true,
				ElapsedMs:  time.Since(start).Milliseconds(),
				NextCursor: info.NextCursor,
			}, nil
		case <-ctx.Done():
			info := p.snapshot()
			return WaitReadyResult{
				Ready:      false,
				Status:     info.Status,
				ExitCode:   info.ExitCode,
				ElapsedMs:  time.Since(start).Milliseconds(),
				NextCursor: info.NextCursor,
			}, ctx.Err()
		}
	}
}

func matchLogChunks(chunks []LogChunk, pattern string, re *regexp.Regexp) (string, bool) {
	if len(chunks) == 0 {
		return "", false
	}
	var combined strings.Builder
	for _, ch := range chunks {
		combined.WriteString(ch.Text)
	}
	text := combined.String()
	if pattern != "" {
		if idx := strings.Index(text, pattern); idx >= 0 {
			return extractMatchedLine(text, idx, len(pattern)), true
		}
		return "", false
	}
	if re != nil {
		if loc := re.FindStringIndex(text); loc != nil {
			return extractMatchedLine(text, loc[0], loc[1]-loc[0]), true
		}
	}
	return "", false
}

func extractMatchedLine(text string, start, matchLen int) string {
	lineStart := strings.LastIndexByte(text[:start], '\n') + 1
	end := start + matchLen
	if nl := strings.IndexByte(text[end:], '\n'); nl >= 0 {
		end += nl
	} else {
		end = len(text)
	}
	line := strings.TrimRight(text[lineStart:end], "\r\n")
	if len(line) > 512 {
		line = secrets.TruncateUTF8Bytes(line, 512)
	}
	return line
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// loopbackDialContext resolves host -> IPs and strictly dials only verified
// loopback IP literals, preventing DNS-rebinding SSRF on localhost or hostnames.
func loopbackDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if !isLoopbackHost(host) {
		return nil, fmt.Errorf("%w: %q", ErrNonLoopbackTarget, host)
	}
	var dialer net.Dialer
	if ip := net.ParseIP(host); ip != nil {
		if !ip.IsLoopback() {
			return nil, fmt.Errorf("%w: %q", ErrNonLoopbackTarget, host)
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("%w: %q resolved to no addresses", ErrNonLoopbackTarget, host)
	}
	var lastErr error
	for _, ipa := range ips {
		if !ipa.IP.IsLoopback() {
			return nil, fmt.Errorf("%w: %q resolved to non-loopback %s", ErrNonLoopbackTarget, host, ipa.IP.String())
		}
	}
	for _, ipa := range ips {
		conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ipa.IP.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("%w: %q", ErrNonLoopbackTarget, host)
}

// WaitExit waits for process id to exit, or until timeout / ctx expires.
// Timeout returns (info, true, nil) and NEVER stops the process.
func (m *Manager) WaitExit(ctx context.Context, id string, timeout time.Duration) (Info, bool, error) {
	p, err := m.getProc(id)
	if err != nil {
		return Info{}, false, err
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var timerC <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		timerC = timer.C
	}

	select {
	case <-p.doneCh:
		return p.snapshot(), false, nil
	case <-timerC:
		return p.snapshot(), true, nil
	case <-ctx.Done():
		return p.snapshot(), false, ctx.Err()
	}
}

// Stop terminates process id and its entire OS process tree, waiting for full
// pipe flush and exit. Safe and idempotent if already stopped or exited.
func (m *Manager) Stop(ctx context.Context, id string, grace time.Duration) (Info, error) {
	p, err := m.getProc(id)
	if err != nil {
		return Info{}, err
	}
	return m.stopProc(ctx, p, grace)
}

func (m *Manager) stopProc(ctx context.Context, p *managedProc, grace time.Duration) (Info, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if grace < 0 {
		grace = DefaultStopGrace
	}

	select {
	case <-p.doneCh:
		return p.snapshot(), nil
	default:
	}

	p.mu.Lock()
	p.stopRequested = true
	tree := p.tree
	p.mu.Unlock()

	if tree != nil {
		_ = tree.Stop(ctx, grace, p.doneCh)
	}

	// Wait for process exit & pipe reader teardown.
	select {
	case <-p.doneCh:
		return p.snapshot(), nil
	case <-ctx.Done():
		// Force kill process tree so nothing leaks even if caller canceled Stop ctx.
		p.mu.Lock()
		tree = p.tree
		p.mu.Unlock()
		if tree != nil {
			tree.Close(true)
		}
		select {
		case <-p.doneCh:
		case <-time.After(2 * time.Second):
		}
		return p.snapshot(), ctx.Err()
	}
}

// Restart stops process id (if still running) and starts a fresh process using
// rebuildSpec (or the original StartSpec if rebuildSpec is nil). Returns the
// new process Info with a fresh handle ID.
func (m *Manager) Restart(ctx context.Context, id string, grace time.Duration, rebuildSpec func() (StartSpec, error)) (Info, error) {
	p, err := m.getProc(id)
	if err != nil {
		return Info{}, err
	}
	if _, stopErr := m.stopProc(ctx, p, grace); stopErr != nil {
		return Info{}, stopErr
	}

	m.mu.Lock()
	closed := m.closed
	m.mu.Unlock()
	if closed {
		return Info{}, ErrManagerClosed
	}

	var spec StartSpec
	if rebuildSpec != nil {
		spec, err = rebuildSpec()
		if err != nil {
			return Info{}, err
		}
	} else {
		p.mu.Lock()
		spec = p.spec.clone()
		p.mu.Unlock()
	}
	return m.Start(ctx, spec)
}

// List returns snapshots for all tracked processes in creation order.
func (m *Manager) List() []Info {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	procs := make([]*managedProc, 0, len(m.order))
	for _, id := range m.order {
		if p, ok := m.procs[id]; ok {
			procs = append(procs, p)
		}
	}
	m.mu.Unlock()

	out := make([]Info, 0, len(procs))
	for _, p := range procs {
		out = append(out, p.snapshot())
	}
	return out
}

// CloseAll marks the Manager closed, terminates every owned process tree
// concurrently, and waits until all processes and pipe readers exit cleanly.
// Safe and idempotent to call multiple times.
func (m *Manager) CloseAll(grace time.Duration) error {
	if grace < 0 {
		grace = DefaultStopGrace
	}

	m.mu.Lock()
	m.closed = true
	procs := make([]*managedProc, 0, len(m.procs))
	for _, p := range m.procs {
		procs = append(procs, p)
	}
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, p := range procs {
		wg.Add(1)
		go func(proc *managedProc) {
			defer wg.Done()
			_, _ = m.stopProc(context.Background(), proc, grace)
		}(p)
	}
	wg.Wait()

	// Wipe retained env slices (which may hold authorized secretEnv values) and
	// release process/ring-buffer references for prompt GC after shutdown.
	for _, p := range procs {
		p.mu.Lock()
		if p.spec.Env != nil {
			clear(p.spec.Env)
			p.spec.Env = nil
		}
		p.mu.Unlock()
	}
	m.mu.Lock()
	clear(m.procs)
	m.procs = nil
	m.order = nil
	m.mu.Unlock()

	return nil
}

func (m *Manager) runningCountLocked() int {
	n := 0
	for _, p := range m.procs {
		p.mu.Lock()
		if p.status == StateRunning {
			n++
		}
		p.mu.Unlock()
	}
	return n
}

func (m *Manager) pruneRetainedLocked() {
	if len(m.order) <= m.maxRetained {
		return
	}
	kept := make([]string, 0, len(m.order))
	for _, id := range m.order {
		if len(m.procs) <= m.maxRetained {
			kept = append(kept, id)
			continue
		}
		p := m.procs[id]
		if p == nil {
			continue
		}
		p.mu.Lock()
		running := p.status == StateRunning
		p.mu.Unlock()
		if running {
			kept = append(kept, id)
			continue
		}
		delete(m.procs, id)
	}
	m.order = kept
}
