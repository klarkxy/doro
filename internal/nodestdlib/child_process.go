package nodestdlib

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/hostcap/capstate"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/proctree"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

const (
	defaultChildProcMaxOutput = 4 * 1024 * 1024  // 4 MiB per stream
	hardChildProcMaxOutput    = 32 * 1024 * 1024 // 32 MiB per stream
	childProcWaitDelay        = 2 * time.Second
)

// overflowCancelWriter pipes subprocess output through secrets.StreamRedactor
// (preserving lookahead so secrets straddling maxBuffer are never partially
// leaked) and immediately cancels the subprocess if maxBuffer is exceeded.
type overflowCancelWriter struct {
	mu         sync.Mutex
	sr         *secrets.StreamRedactor
	buf        *bytes.Buffer
	maxBytes   int
	overflowed bool
	onOverflow func()
}

func newOverflowCancelWriter(scrubber *secrets.SecretScrubber, maxBytes int, onOverflow func()) *overflowCancelWriter {
	buf := &bytes.Buffer{}
	w := &overflowCancelWriter{
		buf:        buf,
		maxBytes:   maxBytes,
		onOverflow: onOverflow,
	}
	w.sr = secrets.NewStreamRedactor(buf, scrubber, secrets.StreamRedactorOptions{
		MaxBytes: maxBytes,
	})
	return w
}

func (w *overflowCancelWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	w.mu.Lock()
	n, err := w.sr.Write(p)
	justOverflowed := false
	if w.sr.Truncated() && !w.overflowed {
		w.overflowed = true
		justOverflowed = true
	}
	onOverflow := w.onOverflow
	w.mu.Unlock()
	if justOverflowed && onOverflow != nil {
		onOverflow()
	}
	return n, err
}

func (w *overflowCancelWriter) Finalize(interrupted bool) ([]byte, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	exceededBeforeFlush := w.overflowed || w.sr.Truncated()
	_ = w.sr.Flush(interrupted || exceededBeforeFlush)
	// When interrupted is true (timeout/cancel), Flush(true) sets
	// StreamRedactor.Truncated() to mask partial secret prefixes even if
	// maxBuffer was never exceeded. Only report maxBuffer overflow when Write()
	// exceeded maxBytes or when a non-interrupted Flush() exceeded maxBytes.
	maxBufferExceeded := exceededBeforeFlush || (!interrupted && w.sr.Truncated())
	out := make([]byte, w.buf.Len())
	copy(out, w.buf.Bytes())
	return out, maxBufferExceeded
}

// activeChildHandle tracks one cancelable async child_process execution so
// child.kill() and AbortSignal genuinely terminate the running OS process tree.
type activeChildHandle struct {
	mu       sync.Mutex
	cancel   context.CancelFunc
	tree     *proctree.Handle
	killed   bool
	finished bool
	signal   string
}

type childHandleRegistry struct {
	mu      sync.Mutex
	nextID  atomic.Int64
	handles map[int64]*activeChildHandle
}

func newChildHandleRegistry() *childHandleRegistry {
	return &childHandleRegistry{
		handles: make(map[int64]*activeChildHandle),
	}
}

func (r *childHandleRegistry) alloc() int64 {
	id := r.nextID.Add(1)
	r.mu.Lock()
	r.handles[id] = &activeChildHandle{}
	r.mu.Unlock()
	return id
}

func (r *childHandleRegistry) attachCancel(id int64, cancel context.CancelFunc) (alreadyKilled bool, sig string) {
	r.mu.Lock()
	h := r.handles[id]
	r.mu.Unlock()
	if h == nil {
		return false, ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.killed {
		if cancel != nil {
			cancel()
		}
		return true, h.signal
	}
	h.cancel = cancel
	return false, ""
}

func (r *childHandleRegistry) attachTree(id int64, tree *proctree.Handle) {
	r.mu.Lock()
	h := r.handles[id]
	r.mu.Unlock()
	if h == nil {
		return
	}
	h.mu.Lock()
	if h.finished {
		h.mu.Unlock()
		return
	}
	h.tree = tree
	alreadyKilled := h.killed
	h.mu.Unlock()
	if alreadyKilled && tree != nil {
		_ = tree.Kill()
	}
}

func (r *childHandleRegistry) kill(id int64, signal string) bool {
	if strings.TrimSpace(signal) == "" {
		signal = "SIGTERM"
	}
	r.mu.Lock()
	h := r.handles[id]
	r.mu.Unlock()
	if h == nil {
		return false
	}
	h.mu.Lock()
	if h.finished {
		h.mu.Unlock()
		return false
	}
	if !h.killed {
		h.killed = true
		h.signal = signal
	}
	cancel := h.cancel
	tree := h.tree
	h.mu.Unlock()
	if tree != nil {
		_ = tree.Kill()
	}
	if cancel != nil {
		cancel()
	}
	return true
}

func (r *childHandleRegistry) killState(id int64) (bool, string) {
	r.mu.Lock()
	h := r.handles[id]
	r.mu.Unlock()
	if h == nil {
		return false, ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.killed, h.signal
}

func (r *childHandleRegistry) release(id int64) {
	r.mu.Lock()
	h := r.handles[id]
	delete(r.handles, id)
	r.mu.Unlock()
	if h != nil {
		h.mu.Lock()
		h.finished = true
		h.cancel = nil
		h.tree = nil
		h.mu.Unlock()
	}
}

type childProcSnapKey struct{}

type childProcInvocationSnapshot struct {
	cwd    string
	env    []string
	hasEnv bool
}

func captureChildProcessContext(opts Options) func(context.Context) context.Context {
	return func(ctx context.Context) context.Context {
		ctx = pathguard.CaptureCWD(ctx)
		ws := activeWindowState(ctx, opts)
		var snap childProcInvocationSnapshot
		if ws != nil {
			snap.cwd = ws.EffectiveCWD(ctx)
			snap.env = ws.Environ()
			snap.hasEnv = true
		} else if cwd := pathguard.CWDFromContext(ctx); cwd != "" {
			snap.cwd = cwd
		} else if opts.Guard != nil {
			snap.cwd = opts.Guard.EffectiveCWD(ctx)
		}
		if snap.cwd != "" {
			ctx = pathguard.WithCWD(ctx, snap.cwd)
		}
		return context.WithValue(ctx, childProcSnapKey{}, snap)
	}
}

func redactBytesWithScrubber(raw []byte, scrubber *secrets.SecretScrubber, maxOutput int) []byte {
	if len(raw) == 0 || scrubber == nil {
		return raw
	}
	var buf bytes.Buffer
	sr := secrets.NewStreamRedactor(&buf, scrubber, secrets.StreamRedactorOptions{MaxBytes: maxOutput})
	_, _ = sr.Write(raw)
	_ = sr.Flush(false)
	return buf.Bytes()
}

func canonicalPathCompareKey(p string) string {
	clean := filepath.Clean(strings.TrimSpace(p))
	if runtime.GOOS == "windows" {
		return strings.ToLower(clean)
	}
	return clean
}

func buildChildProcessHostExports(opts Options) map[string]any {
	execEnabled := opts.HostCaps.Exec
	handles := newChildHandleRegistry()

	runHandler := func(ctx context.Context, args []any, syncMode bool) (any, error) {
		if !execEnabled {
			return nil, fmt.Errorf("ERR_DORO_CAPABILITY_DENIED: child_process requires --cap exec")
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(args) < 1 {
			return nil, fmt.Errorf("%w: child_process command must be a non-empty string", mode.ErrInvalidArgument)
		}
		file, ok := args[0].(string)
		if !ok || strings.TrimSpace(file) == "" {
			return nil, fmt.Errorf("%w: child_process command must be a non-empty string", mode.ErrInvalidArgument)
		}

		var cmdArgs []string
		if len(args) >= 2 && args[1] != nil {
			rawSlice, ok := args[1].([]any)
			if !ok {
				return nil, fmt.Errorf("%w: child_process args must be an array of strings", mode.ErrInvalidArgument)
			}
			cmdArgs = make([]string, len(rawSlice))
			for i, item := range rawSlice {
				s, ok := item.(string)
				if !ok {
					return nil, fmt.Errorf("%w: child_process args[%d] must be a string", mode.ErrInvalidArgument, i)
				}
				cmdArgs[i] = s
			}
		}

		var reqOpts map[string]any
		if len(args) >= 3 && args[2] != nil {
			m, ok := args[2].(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%w: child_process options must be an object", mode.ErrInvalidArgument)
			}
			reqOpts = m
		}

		var handleID int64
		if len(args) >= 4 && args[3] != nil {
			if id, err := toNonNegativeInt64(args[3], "handleId"); err == nil {
				handleID = id
			}
		}

		return executeChildProcess(ctx, opts, handles, handleID, file, cmdArgs, reqOpts, syncMode)
	}

	return map[string]any{
		"execEnabled": execEnabled,
		"allocHandle": mode.NewSyncFunc("child_process.allocHandle", func(_ context.Context, _ []any) (any, error) {
			return handles.alloc(), nil
		}),
		"killHandle": mode.NewSyncFunc("child_process.killHandle", func(_ context.Context, args []any) (any, error) {
			if len(args) < 1 {
				return false, nil
			}
			id, err := toNonNegativeInt64(args[0], "handleId")
			if err != nil {
				return false, nil
			}
			sig := "SIGTERM"
			if len(args) >= 2 {
				if s, ok := args[1].(string); ok && strings.TrimSpace(s) != "" {
					sig = strings.TrimSpace(s)
				}
			}
			return handles.kill(id, sig), nil
		}),
		"releaseHandle": mode.NewSyncFunc("child_process.releaseHandle", func(_ context.Context, args []any) (any, error) {
			if len(args) >= 1 {
				if id, err := toNonNegativeInt64(args[0], "handleId"); err == nil {
					handles.release(id)
				}
			}
			return true, nil
		}),
		"execAsync": mode.NewHostFunc(mode.HostFuncOptions{
			Name:           "child_process.execFile",
			CaptureContext: captureChildProcessContext(opts),
		}, func(ctx context.Context, args []any) (any, error) {
			return runHandler(ctx, args, false)
		}),
		"execSync": mode.NewSyncFunc("child_process.execFileSync", func(ctx context.Context, args []any) (any, error) {
			return runHandler(ctx, args, true)
		}),
	}
}

func resolveEffectiveGuard(ctx context.Context, opts Options, ws *capstate.WindowState) (*pathguard.PathGuard, error) {
	// Prefer the active window's configured PathGuard so custom protected_paths,
	// multi-root WorkDirs, and confinement settings are never lost.
	if ws != nil {
		if g := ws.Guard(); g != nil {
			return g, nil
		}
	}
	if opts.Guard != nil {
		return opts.Guard, nil
	}
	if ws != nil {
		if root := strings.TrimSpace(ws.CWD()); root != "" {
			return pathguard.NewPathGuard([]string{root}, opts.ConfineWorkDir, pathguard.PathGuardConfig{})
		}
	}
	return nil, nil
}

func resolveAndVerifyChildCWD(ctx context.Context, guard *pathguard.PathGuard, rawCWD string, confineWorkDir bool) (string, error) {
	if guard != nil {
		resolved, display, hops, err := guard.ResolvePathWithHopsCtx(ctx, rawCWD, true)
		if err != nil {
			return "", err
		}
		if err := guard.CheckOperationWithHops(pathguard.PathOpList, rawCWD, resolved, display, hops); err != nil {
			return "", err
		}
		fi, err := os.Stat(resolved)
		if err != nil || !fi.IsDir() {
			return "", fmt.Errorf("child_process cwd %q is not an existing directory", display)
		}
		if realPath, err := filepath.EvalSymlinks(resolved); err == nil && !sameCanonicalPath(realPath, resolved) {
			if err := guard.CheckOperationWithHops(pathguard.PathOpList, rawCWD, realPath, display, append(hops, resolved)); err != nil {
				return "", err
			}
			resolved = realPath
		}
		return filepath.Clean(resolved), nil
	}
	if confineWorkDir {
		return "", fmt.Errorf("ERR_DORO_CAPABILITY_DENIED: child_process requires PathGuard when ConfineWorkDir is enabled")
	}
	abs, err := filepath.Abs(rawCWD)
	if err != nil {
		return "", err
	}
	fi, err := os.Stat(abs)
	if err != nil || !fi.IsDir() {
		return "", fmt.Errorf("child_process cwd %q is not an existing directory", rawCWD)
	}
	if realPath, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(realPath), nil
	}
	return filepath.Clean(abs), nil
}

func sameCanonicalPath(a, b string) bool {
	ca := filepath.Clean(a)
	cb := filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

// boundedRedactedPreview redacts secrets on the raw text first, then quotes the
// result via strconv.Quote so newlines and control characters remain visibly
// escaped (preserving shell command separator semantics) before bounding length.
func boundedRedactedPreview(text string, scrubber *secrets.SecretScrubber, maxBytes int) string {
	s := text
	if scrubber != nil {
		s = scrubber.RedactOverlapping(s)
	}
	quoted := strconv.Quote(s)
	if maxBytes > 0 && len(quoted) > maxBytes {
		cut := secrets.TruncateUTF8Bytes(quoted, maxBytes)
		if scrubber != nil {
			cut = scrubber.RedactTrailingPrefix(cut)
		}
		return cut + "..."
	}
	return quoted
}

func hasOSPathSeparator(name string) bool {
	if runtime.GOOS == "windows" {
		return strings.ContainsAny(name, `/\`)
	}
	return strings.ContainsRune(name, '/')
}

func lookupEnvInSlice(env []string, key string) (string, bool) {
	caseFold := runtime.GOOS == "windows"
	for i := len(env) - 1; i >= 0; i-- {
		k, v, ok := strings.Cut(env[i], "=")
		if !ok {
			continue
		}
		if (caseFold && strings.EqualFold(k, key)) || (!caseFold && k == key) {
			return v, true
		}
	}
	return "", false
}

// lookupCommandInEnv resolves cmdName against the final child environment's
// PATH / PATHEXT and cwdAbs (skipping relative PATH entries to preserve Go's
// os/exec.ErrDot protection against workspace-planted binary hijacking).
// Returns (resolvedPath, statErrCode).
func lookupCommandInEnv(cmdName, cwdAbs string, env []string) (string, string) {
	if strings.TrimSpace(cmdName) == "" {
		return "", "ENOENT"
	}
	hasSep := hasOSPathSeparator(cmdName)
	if runtime.GOOS == "windows" {
		pathExt, _ := lookupEnvInSlice(env, "PATHEXT")
		if strings.TrimSpace(pathExt) == "" {
			pathExt = ".COM;.EXE;.BAT;.CMD"
		}
		var exts []string
		for _, e := range strings.Split(pathExt, ";") {
			e = strings.TrimSpace(e)
			if e == "" {
				continue
			}
			if !strings.HasPrefix(e, ".") {
				e = "." + e
			}
			exts = append(exts, e)
		}
		findWin := func(base string) (string, string) {
			if filepath.Ext(base) != "" {
				if fi, err := os.Stat(base); err == nil {
					if fi.IsDir() {
						return "", "EACCES"
					}
					return base, ""
				}
			}
			for _, ext := range exts {
				cand := base + ext
				if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
					return cand, ""
				}
			}
			return "", "ENOENT"
		}
		if hasSep || filepath.VolumeName(cmdName) != "" {
			base := cmdName
			if !filepath.IsAbs(base) {
				if cwdAbs != "" {
					base = filepath.Join(cwdAbs, base)
				} else if abs, err := filepath.Abs(base); err == nil {
					base = abs
				}
			}
			return findWin(base)
		}
		pathVal, ok := lookupEnvInSlice(env, "PATH")
		if !ok || strings.TrimSpace(pathVal) == "" {
			return "", "ENOENT"
		}
		for _, dir := range filepath.SplitList(pathVal) {
			if dir == "" || !filepath.IsAbs(dir) {
				continue
			}
			if found, _ := findWin(filepath.Join(dir, cmdName)); found != "" {
				return found, ""
			}
		}
		return "", "ENOENT"
	}

	// Unix: resolve explicit path or search absolute child PATH dirs.
	checkUnix := func(p string) (string, string) {
		fi, err := os.Stat(p)
		if err != nil {
			if errors.Is(err, os.ErrPermission) {
				return "", "EACCES"
			}
			return "", "ENOENT"
		}
		if fi.IsDir() {
			return "", "EACCES"
		}
		if fi.Mode().Perm()&0o111 == 0 {
			return "", "EACCES"
		}
		return p, ""
	}
	if hasSep {
		base := cmdName
		if !filepath.IsAbs(base) {
			if cwdAbs != "" {
				base = filepath.Join(cwdAbs, base)
			} else if abs, err := filepath.Abs(base); err == nil {
				base = abs
			}
		}
		return checkUnix(base)
	}
	pathVal, ok := lookupEnvInSlice(env, "PATH")
	if !ok || strings.TrimSpace(pathVal) == "" {
		return "", "ENOENT"
	}
	for _, dir := range filepath.SplitList(pathVal) {
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		cand := filepath.Join(dir, cmdName)
		if found, _ := checkUnix(cand); found != "" {
			return found, ""
		}
	}
	return "", "ENOENT"
}

func preserveInheritedNestingEnv(merged, inherited []string) []string {
	out := make([]string, 0, len(merged)+2)
	for _, entry := range merged {
		if k, _, ok := strings.Cut(entry, "="); ok && secrets.IsProtectedInternalEnvVar(k) {
			continue
		}
		out = append(out, entry)
	}
	for _, entry := range inherited {
		if k, _, ok := strings.Cut(entry, "="); ok && secrets.IsProtectedInternalEnvVar(k) {
			out = append(out, entry)
		}
	}
	return out
}

func defaultNestedChildEnv(base []string) []string {
	depth := 0
	for _, entry := range base {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if strings.EqualFold(k, "DORO_NESTING_DEPTH") {
			if d, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && d > depth {
				depth = d
			} else if strings.TrimSpace(v) != "" {
				depth = max(depth, 1)
			}
		} else if strings.EqualFold(k, "DORO_NESTED") && strings.TrimSpace(v) != "" && v != "0" && !strings.EqualFold(v, "false") {
			depth = max(depth, 1)
		}
	}
	out := make([]string, 0, len(base)+2)
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if ok && secrets.IsProtectedInternalEnvVar(k) {
			continue
		}
		out = append(out, entry)
	}
	out = append(out, "DORO_NESTED=1", "DORO_NESTING_DEPTH="+strconv.Itoa(depth+1))
	return out
}

func matchHiddenName(key string, extra []string) bool {
	for _, h := range extra {
		if h == "" {
			continue
		}
		if runtime.GOOS == "windows" {
			if strings.EqualFold(key, h) {
				return true
			}
		} else if key == h {
			return true
		}
	}
	return false
}

func executeChildProcess(
	ctx context.Context,
	opts Options,
	handles *childHandleRegistry,
	handleID int64,
	file string,
	cmdArgs []string,
	reqOpts map[string]any,
	syncMode bool,
) (map[string]any, error) {
	if handleID > 0 {
		defer handles.release(handleID)
	}

	ws := activeWindowState(ctx, opts)
	snap, hasSnap := ctx.Value(childProcSnapKey{}).(childProcInvocationSnapshot)

	// 1. Resolve effective PathGuard (reusing ws.Guard() when present) and enforce
	// ConfineWorkDir unconditionally — even when options.cwd is omitted.
	guard, err := resolveEffectiveGuard(ctx, opts, ws)
	if err != nil {
		return nil, err
	}
	confine := opts.ConfineWorkDir || (guard != nil && guard.Confined())

	baseCWD := ""
	if hasSnap && snap.cwd != "" {
		baseCWD = snap.cwd
	} else if ws != nil {
		baseCWD = ws.EffectiveCWD(ctx)
	} else if guard != nil {
		baseCWD = guard.EffectiveCWD(ctx)
	}
	if baseCWD != "" {
		ctx = pathguard.WithCWD(ctx, baseCWD)
	}

	cwdAbs := baseCWD
	rawCWDForReverify := baseCWD
	explicitCWD := ""
	if reqOpts != nil {
		if rawCwd, ok := reqOpts["cwd"]; ok && rawCwd != nil {
			cwdStr, ok := rawCwd.(string)
			if !ok {
				return nil, fmt.Errorf("%w: child_process options.cwd must be a string", mode.ErrInvalidArgument)
			}
			resolved, err := resolveAndVerifyChildCWD(ctx, guard, cwdStr, confine)
			if err != nil {
				return nil, err
			}
			explicitCWD = cwdStr
			rawCWDForReverify = cwdStr
			cwdAbs = resolved
		}
	}
	if confine {
		if guard == nil || strings.TrimSpace(cwdAbs) == "" {
			return nil, fmt.Errorf("ERR_DORO_CAPABILITY_DENIED: child_process requires a mounted workspace/PathGuard when ConfineWorkDir is enabled")
		}
		if explicitCWD == "" {
			resolved, err := resolveAndVerifyChildCWD(ctx, guard, cwdAbs, true)
			if err != nil {
				return nil, err
			}
			cwdAbs = resolved
		}
	} else if explicitCWD == "" && strings.TrimSpace(cwdAbs) != "" {
		// Always snapshot the canonical symlink-resolved CWD before approval so
		// swapping the default working directory to a symlink during approval is detected.
		if resolved, rErr := resolveAndVerifyChildCWD(ctx, guard, cwdAbs, false); rErr == nil {
			cwdAbs = resolved
		} else if eval, eErr := filepath.EvalSymlinks(cwdAbs); eErr == nil {
			cwdAbs = eval
		}
	}
	preApprovalCanonicalCWD := cwdAbs
	if eval, eErr := filepath.EvalSymlinks(preApprovalCanonicalCWD); eErr == nil {
		preApprovalCanonicalCWD = eval
	}

	// 2. Parse timeout, maxBuffer, lossless stdin bytes (inputB64/input), and shell mode.
	var timeout time.Duration
	maxOutput := opts.MaxExecOutputBytes
	var stdinBytes []byte
	useShell := false

	if reqOpts != nil {
		if v, ok := reqOpts["timeout"]; ok && v != nil {
			ms, err := toNonNegativeInt64(v, "timeout")
			if err != nil {
				return nil, err
			}
			if ms > 0 {
				const maxMs = int64(math.MaxInt64 / time.Millisecond)
				timeout = time.Duration(min(ms, maxMs)) * time.Millisecond
			}
		}
		if v, ok := reqOpts["maxBuffer"]; ok && v != nil {
			n, err := toNonNegativeInt64(v, "maxBuffer")
			if err != nil {
				return nil, err
			}
			if n > 0 {
				maxOutput = int(min(n, hardChildProcMaxOutput))
			}
		}
		if v, ok := reqOpts["inputB64"]; ok && v != nil {
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("%w: child_process options.input must be a string or Buffer", mode.ErrInvalidArgument)
			}
			decoded, err := base64.StdEncoding.DecodeString(s)
			if err != nil {
				return nil, fmt.Errorf("%w: invalid child_process input encoding", mode.ErrInvalidArgument)
			}
			stdinBytes = decoded
		} else if v, ok := reqOpts["input"]; ok && v != nil {
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("%w: child_process options.input must be a string", mode.ErrInvalidArgument)
			}
			stdinBytes = []byte(s)
		}
		if v, ok := reqOpts["shell"]; ok && v != nil {
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: child_process options.shell must be a boolean", mode.ErrInvalidArgument)
			}
			useShell = b
		}
	}

	// 3. Build merged secret scrubber and clean subprocess environment.
	// When WindowState is nil, run the exact same secrets.Vault developer-secret
	// classification on os.Environ() so host credentials (e.g. GITHUB_TOKEN) never leak.
	scrubber := effectiveScrubber(ws, opts.Scrubber)
	var extraHiddenNames []string
	var inheritedEnv []string
	if hasSnap && snap.hasEnv {
		inheritedEnv = snap.env
	} else if ws != nil {
		inheritedEnv = ws.Environ()
	} else {
		ephemeralVault := secrets.NewVault(scrubber)
		cleanHostEnv, hiddenHostNames := ephemeralVault.SeedFromEnv(os.Environ(), opts.ExtraSecretEnvVars)
		inheritedEnv = cleanHostEnv
		extraHiddenNames = hiddenHostNames
		// Merge any newly classified values into scrubber before closing ephemeral vault.
		if vs := ephemeralVault.Scrubber(); vs != nil {
			scrubber.CopyFrom(vs)
		}
		ephemeralVault.Close()
	}

	baseEnv := inheritedEnv
	if reqOpts != nil {
		if rawEnv, ok := reqOpts["env"]; ok && rawEnv != nil {
			envMap, ok := rawEnv.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%w: child_process options.env must be an object", mode.ErrInvalidArgument)
			}
			custom := make([]string, 0, len(envMap))
			for k, val := range envMap {
				if val == nil {
					continue
				}
				// Never let caller override recursion guards or pass hidden secret names.
				if secrets.IsProtectedInternalEnvVar(k) {
					continue
				}
				if isHiddenEnvName(k, ws, opts) || matchHiddenName(k, extraHiddenNames) {
					continue
				}
				sv := fmt.Sprint(val)
				if strings.ContainsRune(k, '=') || strings.ContainsRune(k, '\x00') || strings.ContainsRune(sv, '\x00') {
					return nil, fmt.Errorf("%w: invalid child_process env entry", mode.ErrInvalidArgument)
				}
				if scrubber.MatchesValue(sv) {
					return nil, fmt.Errorf("%w: refusing to pass registered secret in child_process env", mode.ErrInvalidArgument)
				}
				custom = append(custom, k+"="+sv)
			}
			baseEnv = custom
		}
	}

	// Strip hidden env names, restore inherited recursion-guard markers, apply
	// ChildEnv (or default nesting increment), and scrub secret values.
	filteredEnv := make([]string, 0, len(baseEnv))
	for _, entry := range baseEnv {
		k, _, ok := strings.Cut(entry, "=")
		if !ok || isHiddenEnvName(k, ws, opts) || matchHiddenName(k, extraHiddenNames) {
			continue
		}
		filteredEnv = append(filteredEnv, entry)
	}
	filteredEnv = preserveInheritedNestingEnv(filteredEnv, inheritedEnv)
	if opts.ChildEnv != nil {
		filteredEnv = opts.ChildEnv(filteredEnv)
	} else {
		filteredEnv = defaultNestedChildEnv(filteredEnv)
	}
	cleanEnv := scrubber.ScrubEnv(filteredEnv)

	// 4. Resolve executable against final child PATH/PATHEXT BEFORE approval so
	// approval detail and execution reference the exact same binary.
	shellBin := "/bin/sh"
	if runtime.GOOS == "windows" {
		shellBin = "cmd.exe"
	}
	resolvedCmd := ""
	lookupErrCode := ""
	if !useShell {
		resolvedCmd, lookupErrCode = lookupCommandInEnv(file, cwdAbs, cleanEnv)
	}

	var cmdBase, detail string
	if useShell {
		fullCmd := file
		if len(cmdArgs) > 0 {
			fullCmd = file + " " + strings.Join(cmdArgs, " ")
		}
		cmdBase = shellBin
		detail = fmt.Sprintf("child_process shell=true (%s): %s", shellBin, boundedRedactedPreview(fullCmd, scrubber, 240))
	} else {
		cmdBase = commandBasenameSafe(file)
		previewTarget := file
		if resolvedCmd != "" {
			previewTarget = resolvedCmd
		}
		preview := previewTarget
		if len(cmdArgs) > 0 {
			preview = previewTarget + " " + strings.Join(cmdArgs, " ")
		}
		detail = fmt.Sprintf("child_process %s", boundedRedactedPreview(preview, scrubber, 240))
	}
	rh := receipts.FromContext(ctx).Attempt(receipts.KindExecRun, true, cmdBase)

	eng := approval.FromContext(ctx)
	if eng == nil && ws != nil {
		eng = ws.ApprovalEngine()
	}
	if eng == nil {
		eng = opts.Approval
	}

	outOfWorkspace := false
	if guard != nil && cwdAbs != "" {
		_, within := guard.MatchRoot(cwdAbs)
		outOfWorkspace = !within
	}

	act := approval.Action{
		Kind:           approval.ActionExecRun,
		Mutating:       true,
		OutOfWorkspace: outOfWorkspace,
		Target:         cmdBase,
		Detail:         detail,
	}

	// Never block/deadlock the JS event loop on interactive confirmation during sync calls.
	if syncMode && eng != nil && eng.Mode != approval.ModeYOLO {
		if eng.Mode == approval.ModeReadOnly {
			rh.MarkDenied("approval_denied", "readonly approval policy denies subprocess execution")
			return nil, fmt.Errorf("ERR_DORO_CAPABILITY_DENIED: %w", approval.ErrDenied)
		}
		rh.MarkDenied("sync_approval_required", "synchronous child_process call cannot prompt for interactive approval")
		return nil, fmt.Errorf("ERR_DORO_SYNC_APPROVAL_REQUIRED: synchronous child_process call requires interactive approval; use async execFile/spawn instead")
	}

	if err := eng.Check(ctx, act, rh); err != nil {
		return nil, err
	}

	// 4b. Post-approval TOCTOU re-verification of CWD (both explicit and default CWD)
	// and live secret scrubber refresh for secrets registered during approval.
	if strings.TrimSpace(rawCWDForReverify) != "" {
		var reverified string
		var rErr error
		if guard != nil || confine || explicitCWD != "" {
			reverified, rErr = resolveAndVerifyChildCWD(ctx, guard, rawCWDForReverify, confine)
		} else {
			reverified, rErr = filepath.EvalSymlinks(rawCWDForReverify)
		}
		if rErr != nil {
			rh.MarkDenied("cwd_invalid", rErr.Error())
			return nil, rErr
		}
		reverifiedCanon := reverified
		if eval, eErr := filepath.EvalSymlinks(reverifiedCanon); eErr == nil {
			reverifiedCanon = eval
		}
		if canonicalPathCompareKey(preApprovalCanonicalCWD) != canonicalPathCompareKey(reverifiedCanon) {
			msg := "ERR_DORO_CONFLICT: child_process cwd changed during approval"
			rh.MarkDenied("cwd_changed", msg)
			return nil, errors.New(msg)
		}
		cwdAbs = reverified
	}

	// Refresh scrubber from live WindowState/Vault after approval so any secret
	// registered during the approval callback is stripped from child env & output.
	if ws != nil {
		livePostApproval := effectiveScrubber(ws, opts.Scrubber)
		scrubber.CopyFrom(livePostApproval)
		postFiltered := make([]string, 0, len(cleanEnv))
		for _, entry := range cleanEnv {
			k, _, ok := strings.Cut(entry, "=")
			if !ok || isHiddenEnvName(k, ws, opts) || matchHiddenName(k, extraHiddenNames) {
				continue
			}
			postFiltered = append(postFiltered, entry)
		}
		cleanEnv = scrubber.ScrubEnv(postFiltered)
	}

	// Check if already killed before spawning (via child.kill() or pre-aborted AbortSignal).
	if handleID > 0 {
		if killed, killSig := handles.killState(handleID); killed {
			errMsg := scrubber.RedactOverlapping(fmt.Sprintf("Command canceled before start: %s", cmdBase))
			rh.MarkDenied("canceled", errMsg)
			return map[string]any{
				"stdoutB64": "",
				"stderrB64": "",
				"status":    int64(-1),
				"started":   false,
				"signal":    killSig,
				"timedOut":  false,
				"truncated": false,
				"killed":    true,
				"errCode":   "ABORT_ERR",
				"errMsg":    errMsg,
			}, nil
		}
	}

	// For non-shell execution, if lookupCommandInEnv failed to locate an executable
	// in the child's PATH/PATHEXT/cwd, return ENOENT/EACCES cleanly without falling
	// back to the host process's PATH.
	if !useShell && resolvedCmd == "" {
		code := lookupErrCode
		if code == "" {
			code = "ENOENT"
		}
		errMsg := scrubber.RedactOverlapping(fmt.Sprintf("spawn %s %s", cmdBase, code))
		ec := -1
		cat := "not_found"
		if code == "EACCES" {
			cat = "permission_denied"
		}
		rh.MarkFailed(cat, errMsg, &receipts.CommandMeta{Command: cmdBase, ArgCount: len(cmdArgs), ExitCode: &ec})
		return map[string]any{
			"stdoutB64": "",
			"stderrB64": "",
			"status":    int64(-1),
			"started":   false,
			"signal":    "",
			"timedOut":  false,
			"truncated": false,
			"killed":    false,
			"errCode":   code,
			"errMsg":    errMsg,
		}, nil
	}

	// 5. Execute bounded command with streaming secret redaction & active cancellation.
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	const (
		timeoutPending   int32 = 0
		timeoutFired     int32 = 1
		timeoutCompleted int32 = 2
	)
	var timeoutState atomic.Int32
	var activeTree atomic.Pointer[proctree.Handle]
	var timeoutTimer *time.Timer
	if timeout > 0 {
		timeoutTimer = time.AfterFunc(timeout, func() {
			if !timeoutState.CompareAndSwap(timeoutPending, timeoutFired) {
				return
			}
			if t := activeTree.Load(); t != nil {
				_ = t.Kill()
			}
			cancelRun()
		})
		defer timeoutTimer.Stop()
	}

	if handleID > 0 {
		if alreadyKilled, killSig := handles.attachCancel(handleID, cancelRun); alreadyKilled {
			errMsg := scrubber.RedactOverlapping(fmt.Sprintf("Command canceled before start: %s", cmdBase))
			rh.MarkDenied("canceled", errMsg)
			return map[string]any{
				"stdoutB64": "",
				"stderrB64": "",
				"status":    int64(-1),
				"started":   false,
				"signal":    killSig,
				"timedOut":  false,
				"truncated": false,
				"killed":    true,
				"errCode":   "ABORT_ERR",
				"errMsg":    errMsg,
			}, nil
		}
	}

	var cmd *exec.Cmd
	if useShell {
		fullCmd := file
		if len(cmdArgs) > 0 {
			fullCmd = file + " " + strings.Join(cmdArgs, " ")
		}
		cmd = buildShellCommand(runCtx, fullCmd)
	} else {
		cmd = exec.CommandContext(runCtx, resolvedCmd, cmdArgs...)
		if len(cmd.Args) > 0 {
			cmd.Args[0] = file
		}
		if runtime.GOOS == "windows" {
			if err := capstate.ValidateBatchArgs(file, resolvedCmd, cmdArgs); err != nil {
				rh.MarkDenied("invalid_argument", err.Error())
				return nil, err
			}
		}
	}
	if cwdAbs != "" {
		cmd.Dir = cwdAbs
	}
	cmd.Env = cleanEnv
	cmd.WaitDelay = childProcWaitDelay

	tree, prepErr := proctree.Prepare(cmd, proctree.Options{WireCancel: true})
	if prepErr != nil {
		code := classifyStartErrorCode(prepErr)
		errMsg := scrubber.RedactOverlapping(fmt.Sprintf("spawn %s %s", cmdBase, code))
		ec := -1
		rh.MarkFailed("spawn_failed", errMsg, &receipts.CommandMeta{Command: cmdBase, ArgCount: len(cmdArgs), ExitCode: &ec})
		return map[string]any{
			"stdoutB64": "",
			"stderrB64": "",
			"status":    int64(-1),
			"started":   false,
			"signal":    "",
			"timedOut":  false,
			"truncated": false,
			"killed":    false,
			"errCode":   code,
			"errMsg":    errMsg,
		}, nil
	}

	var overflowed atomic.Bool
	onOverflow := func() {
		overflowed.Store(true)
		if t := activeTree.Load(); t != nil {
			_ = t.Kill()
		}
		cancelRun()
	}
	stdoutW := newOverflowCancelWriter(scrubber, maxOutput, onOverflow)
	stderrW := newOverflowCancelWriter(scrubber, maxOutput, onOverflow)
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW
	if len(stdinBytes) > 0 {
		cmd.Stdin = bytes.NewReader(stdinBytes)
	}

	rh.MarkStarted(&receipts.CommandMeta{Command: cmdBase, ArgCount: len(cmdArgs)})

	startErr := cmd.Start()
	if startErr != nil {
		tree.Close(false)
		code := classifyStartErrorCode(startErr)
		errMsg := scrubber.RedactOverlapping(fmt.Sprintf("spawn %s %s", cmdBase, code))
		ec := -1
		rh.MarkFailed("spawn_failed", errMsg, &receipts.CommandMeta{Command: cmdBase, ArgCount: len(cmdArgs), ExitCode: &ec})
		return map[string]any{
			"stdoutB64": "",
			"stderrB64": "",
			"status":    int64(-1),
			"started":   false,
			"signal":    "",
			"timedOut":  false,
			"truncated": false,
			"killed":    false,
			"errCode":   code,
			"errMsg":    errMsg,
		}, nil
	}

	if afterErr := tree.AfterStart(); afterErr != nil {
		tree.Close(true)
		_ = cmd.Wait()
		code := classifyStartErrorCode(afterErr)
		errMsg := scrubber.RedactOverlapping(fmt.Sprintf("spawn %s %s", cmdBase, code))
		ec := -1
		rh.MarkFailed("spawn_failed", errMsg, &receipts.CommandMeta{Command: cmdBase, ArgCount: len(cmdArgs), ExitCode: &ec})
		return map[string]any{
			"stdoutB64": "",
			"stderrB64": "",
			"status":    int64(-1),
			"started":   false,
			"signal":    "",
			"timedOut":  false,
			"truncated": false,
			"killed":    false,
			"errCode":   code,
			"errMsg":    errMsg,
		}, nil
	}
	activeTree.Store(tree)
	if timeoutState.Load() == timeoutFired || overflowed.Load() {
		_ = tree.Kill()
	}
	if handleID > 0 {
		handles.attachTree(handleID, tree)
	}

	waitErr := cmd.Wait()
	if timeoutTimer != nil {
		timeoutTimer.Stop()
	}
	timeoutState.CompareAndSwap(timeoutPending, timeoutCompleted)
	// Mark the process group leader reaped immediately on Unix so concurrent
	// interruption callbacks cannot signal a recycled PGID (no-op on Windows,
	// where Job Objects are kernel handles closed via CloseAfterWait below).
	tree.MarkReaped()

	killedByHandle, killSig := false, ""
	if handleID > 0 {
		killedByHandle, killSig = handles.killState(handleID)
	}
	didTimeout := timeoutState.Load() == timeoutFired
	didOverflow := overflowed.Load()
	parentCanceled := ctx.Err() != nil
	interrupted := didTimeout || didOverflow || killedByHandle || parentCanceled
	tree.CloseAfterWait(interrupted)

	stdoutBytes, stdoutTrunc := stdoutW.Finalize(interrupted)
	stderrBytes, stderrTrunc := stderrW.Finalize(interrupted)
	// Re-acquire live scrubber after command completion so secrets registered
	// concurrently while the command ran are also redacted from output & errors.
	if ws != nil {
		livePostRun := effectiveScrubber(ws, opts.Scrubber)
		scrubber.CopyFrom(livePostRun)
		stdoutBytes = redactBytesWithScrubber(stdoutBytes, scrubber, maxOutput)
		stderrBytes = redactBytesWithScrubber(stderrBytes, scrubber, maxOutput)
	}
	truncated := didOverflow || stdoutTrunc || stderrTrunc

	exitCode := 0
	signalStr := ""
	errCode := ""
	errMsg := ""
	killed := didTimeout || didOverflow || killedByHandle || parentCanceled

	switch {
	case didOverflow || stdoutTrunc || stderrTrunc:
		exitCode = -1
		signalStr = "SIGTERM"
		errCode = "ERR_CHILD_PROCESS_STDIO_MAXBUFFER"
		errMsg = scrubber.RedactOverlapping(fmt.Sprintf("%s maxBuffer length exceeded (%d bytes)", cmdBase, maxOutput))
	case killedByHandle:
		exitCode = -1
		signalStr = killSig
		if signalStr == "" {
			signalStr = "SIGTERM"
		}
		errCode = "ABORT_ERR"
		errMsg = scrubber.RedactOverlapping(fmt.Sprintf("Command killed (%s): %s", signalStr, cmdBase))
	case didTimeout:
		exitCode = -1
		signalStr = "SIGTERM"
		errCode = "ETIMEDOUT"
		errMsg = scrubber.RedactOverlapping(fmt.Sprintf("Command timed out: %s", cmdBase))
	case parentCanceled:
		exitCode = -1
		signalStr = "SIGTERM"
		errCode = "ABORT_ERR"
		errMsg = scrubber.RedactOverlapping(fmt.Sprintf("Command canceled: %s", cmdBase))
	case waitErr != nil:
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
			if exitCode < 0 {
				signalStr = "SIGTERM"
				killed = true
				errCode = "ERR_CHILD_PROCESS_SIGNALED"
				errMsg = scrubber.RedactOverlapping(fmt.Sprintf("Command terminated by signal: %s", cmdBase))
			} else {
				errMsg = scrubber.RedactOverlapping(fmt.Sprintf("Command failed: %s (exit code %d)", cmdBase, exitCode))
			}
		} else {
			exitCode = -1
			errCode = "ERR_CHILD_PROCESS_FAILED"
			errMsg = scrubber.RedactOverlapping(waitErr.Error())
		}
	}

	ec := exitCode
	meta := &receipts.CommandMeta{
		Command:   cmdBase,
		ArgCount:  len(cmdArgs),
		ExitCode:  &ec,
		TimedOut:  didTimeout,
		Truncated: truncated,
	}
	if errMsg != "" {
		// When a started command is interrupted (timeout, cancel, kill, maxBuffer
		// kill), external side effects may already have occurred on disk; leave
		// the started mutating receipt un-finalized so the collector records
		// StatusUnknown / HasUnknownWrite instead of masking it as terminal failure.
		if !interrupted {
			rh.MarkFailed("exec_failed", errMsg, meta)
		}
	} else {
		rh.MarkCompleted(nil, meta)
	}

	return map[string]any{
		"stdoutB64": base64.StdEncoding.EncodeToString(stdoutBytes),
		"stderrB64": base64.StdEncoding.EncodeToString(stderrBytes),
		"status":    int64(exitCode),
		"started":   true,
		"signal":    signalStr,
		"timedOut":  didTimeout,
		"truncated": truncated,
		"killed":    killed,
		"errCode":   errCode,
		"errMsg":    errMsg,
	}, nil
}

// formatWindowsShellCmdLine builds the verbatim command line passed to cmd.exe
// via SysProcAttr.CmdLine. Under /d /s /c, cmd.exe strips only the outermost
// pair of double quotes, preserving embedded quotes in paths and arguments
// without MSVCRT backslash escaping.
func formatWindowsShellCmdLine(fullCmd string) string {
	return `cmd.exe /d /s /c "` + fullCmd + `"`
}

func classifyStartErrorCode(err error) string {
	switch {
	case errors.Is(err, exec.ErrNotFound), errors.Is(err, os.ErrNotExist):
		return "ENOENT"
	case errors.Is(err, os.ErrPermission):
		return "EACCES"
	default:
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "permission denied") || strings.Contains(msg, "access is denied") {
			return "EACCES"
		}
		if strings.Contains(msg, "no such file") || strings.Contains(msg, "file not found") || strings.Contains(msg, "cannot find the file") {
			return "ENOENT"
		}
		if strings.Contains(msg, "is a directory") {
			return "EISDIR"
		}
		return "ERR_CHILD_PROCESS_SPAWN_FAILED"
	}
}

func commandBasenameSafe(cmd string) string {
	cleaned := strings.TrimSpace(cmd)
	cleaned = strings.ReplaceAll(cleaned, `\`, `/`)
	idx := strings.LastIndexByte(cleaned, '/')
	if idx >= 0 && idx+1 < len(cleaned) {
		return cleaned[idx+1:]
	}
	return cleaned
}

func toNonNegativeInt64(v any, field string) (int64, error) {
	switch n := v.(type) {
	case int64:
		if n < 0 {
			return 0, fmt.Errorf("%w: %s must be non-negative", mode.ErrInvalidArgument, field)
		}
		return n, nil
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || n < 0 || math.Trunc(n) != n {
			return 0, fmt.Errorf("%w: %s must be a non-negative integer", mode.ErrInvalidArgument, field)
		}
		return int64(n), nil
	default:
		return 0, fmt.Errorf("%w: %s must be a non-negative integer", mode.ErrInvalidArgument, field)
	}
}

const childProcessJS = `"use strict";
const host = require("doro/internal/nodestdlib/child_process");
const EventEmitter = require("events");
const { Readable } = require("stream");
const util = require("util");

const B64_ALPHABET = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
const B64_LOOKUP = new Uint8Array(128);
B64_LOOKUP.fill(255);
for (let i = 0; i < B64_ALPHABET.length; i++) {
  B64_LOOKUP[B64_ALPHABET.charCodeAt(i)] = i;
}

function bytesToBase64(bytes) {
  let out = "";
  let i = 0;
  for (; i + 2 < bytes.length; i += 3) {
    const n = (bytes[i] << 16) | (bytes[i + 1] << 8) | bytes[i + 2];
    out += B64_ALPHABET[(n >>> 18) & 63] + B64_ALPHABET[(n >>> 12) & 63] + B64_ALPHABET[(n >>> 6) & 63] + B64_ALPHABET[n & 63];
  }
  const rem = bytes.length - i;
  if (rem === 1) {
    const n = bytes[i] << 16;
    out += B64_ALPHABET[(n >>> 18) & 63] + B64_ALPHABET[(n >>> 12) & 63] + "==";
  } else if (rem === 2) {
    const n = (bytes[i] << 16) | (bytes[i + 1] << 8);
    out += B64_ALPHABET[(n >>> 18) & 63] + B64_ALPHABET[(n >>> 12) & 63] + B64_ALPHABET[(n >>> 6) & 63] + "=";
  }
  return out;
}

function base64ToBytes(b64) {
  if (!b64) return new Uint8Array(0);
  const len = b64.length;
  let pad = 0;
  if (len >= 1 && b64[len - 1] === "=") pad++;
  if (len >= 2 && b64[len - 2] === "=") pad++;
  const outLen = ((len * 3) >> 2) - pad;
  const out = new Uint8Array(Math.max(outLen, 0));
  let o = 0;
  for (let i = 0; i < len; i += 4) {
    const c0 = B64_LOOKUP[b64.charCodeAt(i)] || 0;
    const c1 = B64_LOOKUP[b64.charCodeAt(i + 1)] || 0;
    const c2 = i + 2 < len && b64[i + 2] !== "=" ? (B64_LOOKUP[b64.charCodeAt(i + 2)] || 0) : 0;
    const c3 = i + 3 < len && b64[i + 3] !== "=" ? (B64_LOOKUP[b64.charCodeAt(i + 3)] || 0) : 0;
    const n = (c0 << 18) | (c1 << 12) | (c2 << 6) | c3;
    if (o < outLen) out[o++] = (n >>> 16) & 255;
    if (o < outLen) out[o++] = (n >>> 8) & 255;
    if (o < outLen) out[o++] = n & 255;
  }
  return out;
}

function toBufferOrUint8(bytes) {
  if (typeof globalThis.Buffer === "function" && typeof globalThis.Buffer.from === "function") {
    return globalThis.Buffer.from(bytes);
  }
  return bytes;
}

function encodeBytesOutput(b64, encoding) {
  const bytes = base64ToBytes(b64 || "");
  const enc = encoding ? String(encoding).toLowerCase() : "utf8";
  switch (enc) {
    case "buffer":
      return toBufferOrUint8(bytes);
    case "utf8":
    case "utf-8":
      return new TextDecoder("utf-8").decode(bytes);
    case "hex": {
      let out = "";
      for (let i = 0; i < bytes.length; i++) {
        out += bytes[i].toString(16).padStart(2, "0");
      }
      return out;
    }
    case "base64":
      return b64 || "";
    case "base64url":
      return (b64 || "").replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
    case "latin1":
    case "binary": {
      let out = "";
      for (let i = 0; i < bytes.length; i++) out += String.fromCharCode(bytes[i]);
      return out;
    }
    case "ascii": {
      let out = "";
      for (let i = 0; i < bytes.length; i++) out += String.fromCharCode(bytes[i] & 0x7f);
      return out;
    }
    case "utf16le":
    case "utf-16le":
    case "ucs2":
    case "ucs-2": {
      let out = "";
      for (let i = 0; i + 1 < bytes.length; i += 2) {
        out += String.fromCharCode(bytes[i] | (bytes[i + 1] << 8));
      }
      return out;
    }
    default: {
      const err = new TypeError("Unknown encoding: " + String(encoding));
      err.code = "ERR_UNKNOWN_ENCODING";
      throw err;
    }
  }
}

function makeCapDenied(fnName) {
  const err = new Error("child_process." + fnName + " requires --cap exec");
  err.code = "ERR_DORO_CAPABILITY_DENIED";
  return err;
}

function makeUnsupported(fnName) {
  const err = new Error("child_process." + fnName + " is not supported in doro");
  err.code = "ERR_DORO_UNSUPPORTED";
  return err;
}

function makeAbortError(signal) {
  const err = new Error("The operation was aborted");
  err.name = "AbortError";
  err.code = "ABORT_ERR";
  if (signal && signal.reason !== undefined) {
    err.cause = signal.reason;
  }
  return err;
}

function normalizeHostError(err) {
  if (!(err instanceof Error)) {
    err = new Error(String(err));
  }
  const msg = String(err.message || "");
  if (msg.indexOf("ERR_DORO_CAPABILITY_DENIED") !== -1) {
    err.code = "ERR_DORO_CAPABILITY_DENIED";
  } else if (msg.indexOf("ERR_DORO_SYNC_APPROVAL_REQUIRED") !== -1) {
    err.code = "ERR_DORO_SYNC_APPROVAL_REQUIRED";
  } else if (msg.indexOf("ERR_DORO_CONFLICT") !== -1) {
    err.code = "ERR_DORO_CONFLICT";
  }
  return err;
}

function makeExecResultError(res, stdoutEncoded, stderrEncoded) {
  const err = new Error(res.errMsg || ("Command failed with exit code " + res.status));
  err.code = res.errCode || res.status;
  err.status = res.started && res.status >= 0 ? res.status : null;
  err.signal = res.signal || null;
  err.stdout = stdoutEncoded;
  err.stderr = stderrEncoded;
  err.killed = Boolean(res.killed || res.timedOut);
  return err;
}

function normalizeExecFileArgs(file, args, options, callback) {
  let argList = [];
  let opts = {};
  let cb = null;
  if (typeof args === "function") {
    cb = args;
  } else if (Array.isArray(args)) {
    argList = args.map(String);
    if (typeof options === "function") {
      cb = options;
    } else {
      if (options && typeof options === "object") opts = options;
      if (typeof callback === "function") cb = callback;
    }
  } else if (args && typeof args === "object") {
    opts = args;
    if (typeof options === "function") cb = options;
  }
  return { file: String(file), argList, opts, cb };
}

function assertNonEmptyCommand(val, fnName) {
  if (typeof val !== "string" || val.length === 0) {
    const err = new TypeError("child_process." + fnName + ' "file" argument must be a non-empty string');
    err.code = "ERR_INVALID_ARG_TYPE";
    throw err;
  }
  return val;
}

function normalizeHostOpts(opts, forceShell) {
  const out = {};
  if (opts && typeof opts === "object") {
    if (opts.cwd !== undefined) out.cwd = String(opts.cwd);
    if (opts.env !== undefined) out.env = opts.env;
    if (opts.timeout !== undefined) out.timeout = opts.timeout;
    if (opts.maxBuffer !== undefined) out.maxBuffer = opts.maxBuffer;
    if (opts.input !== undefined && opts.input !== null) {
      if (typeof opts.input === "string") {
        out.inputB64 = bytesToBase64(new TextEncoder().encode(opts.input));
      } else if (opts.input instanceof Uint8Array) {
        out.inputB64 = bytesToBase64(opts.input);
      } else if (ArrayBuffer.isView(opts.input)) {
        out.inputB64 = bytesToBase64(new Uint8Array(opts.input.buffer, opts.input.byteOffset, opts.input.byteLength));
      } else {
        const err = new TypeError('The "options.input" property must be a string, Buffer, TypedArray, or DataView');
        err.code = "ERR_INVALID_ARG_TYPE";
        throw err;
      }
    }
    if (typeof opts.shell === "string") {
      const err = new Error("child_process custom shell path is not supported in doro");
      err.code = "ERR_DORO_UNSUPPORTED";
      throw err;
    }
    if (opts.shell === true) out.shell = true;
  }
  if (forceShell) out.shell = true;
  return out;
}

function wireSignal(signal, handleId) {
  if (!signal) return { preAborted: false, cleanup() {} };
  if (signal.aborted) {
    host.releaseHandle(handleId);
    return { preAborted: true, cleanup() {} };
  }
  function onAbort() {
    host.killHandle(handleId, "SIGTERM");
  }
  if (typeof signal.addEventListener === "function") {
    signal.addEventListener("abort", onAbort, { once: true });
  }
  return {
    preAborted: false,
    cleanup() {
      if (typeof signal.removeEventListener === "function") {
        signal.removeEventListener("abort", onAbort);
      }
    },
  };
}

function attachKillMethod(child, handleId) {
  child.killed = false;
  child.kill = function kill(sig) {
    if (sig !== undefined && typeof sig !== "string" && typeof sig !== "number") {
      const err = new TypeError('The "signal" argument must be a string or number');
      err.code = "ERR_INVALID_ARG_TYPE";
      throw err;
    }
    const ok = Boolean(host.killHandle(handleId, sig === undefined ? "SIGTERM" : String(sig)));
    if (ok) child.killed = true;
    return ok;
  };
}

function execFile(file, args, options, callback) {
  const parsed = normalizeExecFileArgs(file, args, options, callback);
  const child = new EventEmitter();
  child.pid = undefined;
  child.exitCode = null;
  child.signalCode = null;

  if (!host.execEnabled) {
    child.killed = false;
    child.kill = function kill() { return false; };
    const err = makeCapDenied("execFile");
    if (parsed.cb) {
      queueMicrotask(function () { parsed.cb(err, "", ""); });
      return child;
    }
    throw err;
  }
  assertNonEmptyCommand(file, "execFile");

  const enc = (parsed.opts && parsed.opts.encoding) || "utf8";
  const hostOpts = normalizeHostOpts(parsed.opts, false);
  const handleId = host.allocHandle();
  attachKillMethod(child, handleId);

  const sigWire = wireSignal(parsed.opts && parsed.opts.signal, handleId);
  if (sigWire.preAborted) {
    const abortErr = makeAbortError(parsed.opts.signal);
    const emptyOut = encodeBytesOutput("", enc);
    if (parsed.cb) {
      queueMicrotask(function () { parsed.cb(abortErr, emptyOut, emptyOut); });
    } else {
      queueMicrotask(function () { child.emit("error", abortErr); });
    }
    return child;
  }

  host.execAsync(parsed.file, parsed.argList, hostOpts, handleId).then(
    function (res) {
      sigWire.cleanup();
      const stdout = encodeBytesOutput(res.stdoutB64, enc);
      const stderr = encodeBytesOutput(res.stderrB64, enc);
      if (res.started) {
        child.exitCode = res.status >= 0 ? res.status : null;
        child.signalCode = res.signal || null;
      }
      if (res.errMsg) {
        const err = (parsed.opts && parsed.opts.signal && parsed.opts.signal.aborted)
          ? Object.assign(makeAbortError(parsed.opts.signal), { stdout, stderr })
          : makeExecResultError(res, stdout, stderr);
        if (parsed.cb) parsed.cb(err, stdout, stderr);
        else child.emit("error", err);
      } else if (parsed.cb) {
        parsed.cb(null, stdout, stderr);
      }
      if (res.started) {
        child.emit("exit", child.exitCode, child.signalCode);
      }
      child.emit("close", child.exitCode, child.signalCode);
    },
    function (rawErr) {
      sigWire.cleanup();
      const err = normalizeHostError(rawErr);
      const emptyOut = encodeBytesOutput("", enc);
      if (parsed.cb) parsed.cb(err, emptyOut, emptyOut);
      else child.emit("error", err);
      child.emit("close", null, null);
    }
  );
  return child;
}

execFile[util.promisify.custom] = function execFilePromisified(file, args, options) {
  const parsed = normalizeExecFileArgs(file, args, options, null);
  if (!host.execEnabled) {
    return Promise.reject(makeCapDenied("execFile"));
  }
  try {
    assertNonEmptyCommand(file, "execFile");
  } catch (e) {
    return Promise.reject(e);
  }
  const enc = (parsed.opts && parsed.opts.encoding) || "utf8";
  let hostOpts;
  try {
    hostOpts = normalizeHostOpts(parsed.opts, false);
  } catch (e) {
    return Promise.reject(e);
  }
  const handleId = host.allocHandle();
  const sigWire = wireSignal(parsed.opts && parsed.opts.signal, handleId);
  if (sigWire.preAborted) {
    return Promise.reject(makeAbortError(parsed.opts.signal));
  }
  return host.execAsync(parsed.file, parsed.argList, hostOpts, handleId).then(
    function (res) {
      sigWire.cleanup();
      const stdout = encodeBytesOutput(res.stdoutB64, enc);
      const stderr = encodeBytesOutput(res.stderrB64, enc);
      if (res.errMsg) {
        if (parsed.opts && parsed.opts.signal && parsed.opts.signal.aborted) {
          throw Object.assign(makeAbortError(parsed.opts.signal), { stdout, stderr });
        }
        throw makeExecResultError(res, stdout, stderr);
      }
      return { stdout, stderr };
    },
    function (rawErr) {
      sigWire.cleanup();
      throw normalizeHostError(rawErr);
    }
  );
};

function execFileSync(file, args, options) {
  if (!host.execEnabled) {
    throw makeCapDenied("execFileSync");
  }
  assertNonEmptyCommand(file, "execFileSync");
  let argList = [];
  let opts = {};
  if (Array.isArray(args)) {
    argList = args.map(String);
    if (options && typeof options === "object") opts = options;
  } else if (args && typeof args === "object") {
    opts = args;
  }
  const enc = (opts && opts.encoding) || "buffer";
  let res;
  try {
    res = host.execSync(String(file), argList, normalizeHostOpts(opts, false));
  } catch (rawErr) {
    throw normalizeHostError(rawErr);
  }
  const stdout = encodeBytesOutput(res.stdoutB64, enc);
  const stderr = encodeBytesOutput(res.stderrB64, enc);
  if (res.errMsg) {
    throw makeExecResultError(res, stdout, stderr);
  }
  return stdout;
}

function exec(command, options, callback) {
  let opts = {};
  let cb = null;
  if (typeof options === "function") {
    cb = options;
  } else {
    if (options && typeof options === "object") opts = options;
    if (typeof callback === "function") cb = callback;
  }
  const child = new EventEmitter();
  child.pid = undefined;
  child.exitCode = null;
  child.signalCode = null;

  if (!host.execEnabled) {
    child.killed = false;
    child.kill = function kill() { return false; };
    const err = makeCapDenied("exec");
    if (cb) {
      queueMicrotask(function () { cb(err, "", ""); });
      return child;
    }
    throw err;
  }
  assertNonEmptyCommand(command, "exec");

  const enc = (opts && opts.encoding) || "utf8";
  const hostOpts = normalizeHostOpts(opts, true);
  const handleId = host.allocHandle();
  attachKillMethod(child, handleId);

  const sigWire = wireSignal(opts && opts.signal, handleId);
  if (sigWire.preAborted) {
    const abortErr = makeAbortError(opts.signal);
    const emptyOut = encodeBytesOutput("", enc);
    if (cb) queueMicrotask(function () { cb(abortErr, emptyOut, emptyOut); });
    else queueMicrotask(function () { child.emit("error", abortErr); });
    return child;
  }

  host.execAsync(String(command), [], hostOpts, handleId).then(
    function (res) {
      sigWire.cleanup();
      const stdout = encodeBytesOutput(res.stdoutB64, enc);
      const stderr = encodeBytesOutput(res.stderrB64, enc);
      if (res.started) {
        child.exitCode = res.status >= 0 ? res.status : null;
        child.signalCode = res.signal || null;
      }
      if (res.errMsg) {
        const err = (opts && opts.signal && opts.signal.aborted)
          ? Object.assign(makeAbortError(opts.signal), { stdout, stderr })
          : makeExecResultError(res, stdout, stderr);
        if (cb) cb(err, stdout, stderr);
        else child.emit("error", err);
      } else if (cb) {
        cb(null, stdout, stderr);
      }
      if (res.started) {
        child.emit("exit", child.exitCode, child.signalCode);
      }
      child.emit("close", child.exitCode, child.signalCode);
    },
    function (rawErr) {
      sigWire.cleanup();
      const err = normalizeHostError(rawErr);
      const emptyOut = encodeBytesOutput("", enc);
      if (cb) cb(err, emptyOut, emptyOut);
      else child.emit("error", err);
      child.emit("close", null, null);
    }
  );
  return child;
}

exec[util.promisify.custom] = function execPromisified(command, options) {
  if (!host.execEnabled) {
    return Promise.reject(makeCapDenied("exec"));
  }
  try {
    assertNonEmptyCommand(command, "exec");
  } catch (e) {
    return Promise.reject(e);
  }
  const opts = options && typeof options === "object" ? options : {};
  const enc = opts.encoding || "utf8";
  let hostOpts;
  try {
    hostOpts = normalizeHostOpts(opts, true);
  } catch (e) {
    return Promise.reject(e);
  }
  const handleId = host.allocHandle();
  const sigWire = wireSignal(opts && opts.signal, handleId);
  if (sigWire.preAborted) {
    return Promise.reject(makeAbortError(opts.signal));
  }
  return host.execAsync(String(command), [], hostOpts, handleId).then(
    function (res) {
      sigWire.cleanup();
      const stdout = encodeBytesOutput(res.stdoutB64, enc);
      const stderr = encodeBytesOutput(res.stderrB64, enc);
      if (res.errMsg) {
        if (opts && opts.signal && opts.signal.aborted) {
          throw Object.assign(makeAbortError(opts.signal), { stdout, stderr });
        }
        throw makeExecResultError(res, stdout, stderr);
      }
      return { stdout, stderr };
    },
    function (rawErr) {
      sigWire.cleanup();
      throw normalizeHostError(rawErr);
    }
  );
};

function execSync(command, options) {
  if (!host.execEnabled) {
    throw makeCapDenied("execSync");
  }
  assertNonEmptyCommand(command, "execSync");
  const opts = options && typeof options === "object" ? options : {};
  const enc = opts.encoding || "buffer";
  let res;
  try {
    res = host.execSync(String(command), [], normalizeHostOpts(opts, true));
  } catch (rawErr) {
    throw normalizeHostError(rawErr);
  }
  const stdout = encodeBytesOutput(res.stdoutB64, enc);
  const stderr = encodeBytesOutput(res.stderrB64, enc);
  if (res.errMsg) {
    throw makeExecResultError(res, stdout, stderr);
  }
  return stdout;
}

function spawn(command, args, options) {
  if (!host.execEnabled) {
    throw makeCapDenied("spawn");
  }
  assertNonEmptyCommand(command, "spawn");
  let argList = [];
  let opts = {};
  if (Array.isArray(args)) {
    argList = args.map(String);
    if (options && typeof options === "object") opts = options;
  } else if (args && typeof args === "object") {
    opts = args;
  }
  const child = new EventEmitter();
  child.stdout = new Readable({ read() {} });
  child.stderr = new Readable({ read() {} });
  child.stdin = null;
  child.pid = undefined;
  child.exitCode = null;
  child.signalCode = null;

  const hostOpts = normalizeHostOpts(opts, Boolean(opts.shell));
  const handleId = host.allocHandle();
  attachKillMethod(child, handleId);

  const sigWire = wireSignal(opts && opts.signal, handleId);

  let stdoutDone = false;
  let stderrDone = false;
  let processDone = false;
  let closeEmitted = false;
  let closeCode = null;
  let closeSig = null;

  function maybeEmitClose() {
    if (closeEmitted || !processDone || !stdoutDone || !stderrDone) return;
    closeEmitted = true;
    queueMicrotask(function () {
      child.emit("close", closeCode, closeSig);
    });
  }

  function markStdoutDone() {
    if (stdoutDone) return;
    stdoutDone = true;
    maybeEmitClose();
  }

  function markStderrDone() {
    if (stderrDone) return;
    stderrDone = true;
    maybeEmitClose();
  }

  child.stdout.once("end", markStdoutDone);
  child.stdout.once("close", markStdoutDone);
  child.stderr.once("end", markStderrDone);
  child.stderr.once("close", markStderrDone);

  function finishStdioAndClose(code, sig) {
    closeCode = code;
    closeSig = sig;
    processDone = true;
    // If a stream has unconsumed buffered bytes and no active reader/end
    // listener, it will never naturally drain to "end"; mark it done on a
    // microtask so child "close" never hangs while still ordering strictly
    // after "end" whenever listeners/readers exist or streams are empty.
    const outSt = child.stdout._readableState;
    const errSt = child.stderr._readableState;
    if (outSt && outSt.length > 0 && !outSt.flowing && child.stdout.listenerCount("data") === 0 && child.stdout.listenerCount("readable") === 0) {
      queueMicrotask(markStdoutDone);
    }
    if (errSt && errSt.length > 0 && !errSt.flowing && child.stderr.listenerCount("data") === 0 && child.stderr.listenerCount("readable") === 0) {
      queueMicrotask(markStderrDone);
    }
    maybeEmitClose();
  }

  if (sigWire.preAborted) {
    const abortErr = makeAbortError(opts.signal);
    queueMicrotask(function () {
      child.stdout.push(null);
      child.stderr.push(null);
      child.emit("error", abortErr);
      finishStdioAndClose(null, null);
    });
    return child;
  }

  host.execAsync(String(command), argList, hostOpts, handleId).then(
    function (res) {
      sigWire.cleanup();
      const outBytes = toBufferOrUint8(base64ToBytes(res.stdoutB64 || ""));
      const errBytes = toBufferOrUint8(base64ToBytes(res.stderrB64 || ""));
      if (outBytes.byteLength > 0) child.stdout.push(outBytes);
      child.stdout.push(null);
      if (errBytes.byteLength > 0) child.stderr.push(errBytes);
      child.stderr.push(null);

      const abortedBySignal = Boolean(opts && opts.signal && opts.signal.aborted);

      if (!res.started) {
        if (res.killed && !abortedBySignal) {
          child.signalCode = res.signal || "SIGTERM";
          finishStdioAndClose(null, child.signalCode);
          return;
        }
        const spawnErr = abortedBySignal
          ? makeAbortError(opts.signal)
          : makeExecResultError(res, outBytes, errBytes);
        child.emit("error", spawnErr);
        finishStdioAndClose(null, null);
        return;
      }

      child.exitCode = res.status >= 0 ? res.status : null;
      child.signalCode = res.signal || null;
      if (abortedBySignal) {
        child.emit("error", makeAbortError(opts.signal));
      } else if (res.errCode === "ERR_CHILD_PROCESS_STDIO_MAXBUFFER") {
        child.emit("error", makeExecResultError(res, outBytes, errBytes));
      } else if (res.errCode && res.errCode !== "ERR_CHILD_PROCESS_SIGNALED" && res.errCode !== "ABORT_ERR") {
        if (child.listenerCount("error") > 0) {
          child.emit("error", makeExecResultError(res, outBytes, errBytes));
        }
      }
      child.emit("exit", child.exitCode, child.signalCode);
      finishStdioAndClose(child.exitCode, child.signalCode);
    },
    function (rawErr) {
      sigWire.cleanup();
      child.stdout.push(null);
      child.stderr.push(null);
      child.emit("error", normalizeHostError(rawErr));
      finishStdioAndClose(null, null);
    }
  );
  return child;
}

function spawnSync(command, args, options) {
  if (!host.execEnabled) {
    throw makeCapDenied("spawnSync");
  }
  assertNonEmptyCommand(command, "spawnSync");
  let argList = [];
  let opts = {};
  if (Array.isArray(args)) {
    argList = args.map(String);
    if (options && typeof options === "object") opts = options;
  } else if (args && typeof args === "object") {
    opts = args;
  }
  const enc = (opts && opts.encoding) || "buffer";
  let res;
  try {
    res = host.execSync(String(command), argList, normalizeHostOpts(opts, Boolean(opts.shell)));
  } catch (rawErr) {
    throw normalizeHostError(rawErr);
  }
  const stdout = encodeBytesOutput(res.stdoutB64, enc);
  const stderr = encodeBytesOutput(res.stderrB64, enc);
  const status = res.started && res.status >= 0 ? res.status : null;
  const signal = res.signal || null;
  const hasErr = Boolean(!res.started || res.errCode);
  return {
    pid: 0,
    output: [null, stdout, stderr],
    stdout,
    stderr,
    status,
    signal,
    error: hasErr ? makeExecResultError(res, stdout, stderr) : undefined,
  };
}

function fork() {
  if (!host.execEnabled) {
    throw makeCapDenied("fork");
  }
  throw makeUnsupported("fork");
}

module.exports = {
  execFile,
  execFileSync,
  exec,
  execSync,
  spawn,
  spawnSync,
  fork,
};
`
