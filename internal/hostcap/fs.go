package hostcap

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/doro/internal/debuglog"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
	"golang.org/x/sync/singleflight"
)

const (
	// Capability-layer safety valves (#92): sized to let scripts filter multi-MB
	// files and command outputs inside the window while still preventing host OOM.
	defaultReadMaxBytes  = 4 * 1024 * 1024  // 4 MiB
	hardReadMaxBytes     = 32 * 1024 * 1024 // 32 MiB
	maxLineScanFileBytes = 64 * 1024 * 1024 // 64 MiB
	maxEditFileBytes     = 32 * 1024 * 1024 // 32 MiB

	defaultListMaxEntries = 2000
	hardListMaxEntries    = 50000

	defaultGrepMaxMatches      = 500
	hardGrepMaxMatches         = 5000
	defaultGrepMaxFiles        = 20000
	defaultGrepMaxHunkLines    = 500
	defaultGrepMaxContextLines = 5000
	defaultGrepMaxOutputBytes  = 8 * 1024 * 1024 // 8 MiB (well under mode's 32 MiB InputLimits)
	maxGrepContext             = 10
	maxGrepFileBytes           = 16 * 1024 * 1024 // 16 MiB
	maxGrepLineChars           = 2000
)

// Shared by dynamic help() and the built-in agent's prompt.
const (
	fsReadUsage   = "await fs.read(path, { startLine?, endLine?, numbered?, maxBytes? }?) -> { path, content, bytes, truncated }"
	fsListUsage   = "await fs.list(dir?, { recursive?, includeHidden?, maxEntries?, offset? }?) -> [{ name, path, isDir, size }]"
	fsGrepUsage   = "await fs.grep(pattern, { path?, regex?, caseInsensitive?, glob?, context?, mode?, offset?, maxMatches?, noIgnore? }?) -> { mode, matches, offset, truncated, truncatedReason? } (respects .gitignore by default; mode: \"content\"|\"files\"|\"count\"; context: 0-10 merged hunks)"
	fsGlobUsage   = "await fs.glob(pattern, { cwd?, includeHidden?, maxEntries? }?) -> [path]"
	fsStatUsage   = "await fs.stat(path) -> { exists, isDir, size }"
	fsWriteUsage  = "await fs.write(path, content) -> { path, bytes }"
	fsEditUsage   = "await fs.edit(path, target, replacement, { replaceAll? }?) -> { path, replacements }"
	fsRemoveUsage = "await fs.remove(path) -> { path, removed }"
	execRunUsage  = "await exec.run(cmd, args?, { cwd?, env?, timeoutMs?, maxOutputBytes?, stdin?, quiet? }?) -> { exitCode, stdout, stderr, stdoutTruncated, stderrTruncated, timedOut, durationMs }"
)

// Package-level safety caps for fs.grep so unit tests can exercise truncation
// boundaries deterministically without allocating huge fixtures on disk.
var (
	grepMaxScannedFiles = defaultGrepMaxFiles
	grepMaxHunkLines    = defaultGrepMaxHunkLines
	grepMaxContextLines = defaultGrepMaxContextLines
	grepMaxOutputBytes  = defaultGrepMaxOutputBytes
)

type workspace struct {
	guard         *pathguard.PathGuard
	readDirs      singleflight.Group
	state         *WindowState
	externalState bool
	fsAccess      FSAccess
	childEnv      func([]string) []string
	secrets       *secrets.SecretScrubber
	onExecOutput  func(stream, chunk string)
	execMu        sync.Mutex
	activeExec    int
	execIdle      chan struct{}
}

func (w *workspace) beginExec() func() {
	w.execMu.Lock()
	w.activeExec++
	w.execMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			w.execMu.Lock()
			w.activeExec--
			if w.activeExec == 0 && w.execIdle != nil {
				close(w.execIdle)
				w.execIdle = nil
			}
			w.execMu.Unlock()
		})
	}
}

func (w *workspace) drainExec(timeout time.Duration) bool {
	w.execMu.Lock()
	if w.activeExec == 0 {
		w.execMu.Unlock()
		return true
	}
	ch := w.execIdle
	if ch == nil {
		ch = make(chan struct{})
		w.execIdle = ch
	}
	w.execMu.Unlock()
	if timeout <= 0 {
		return false
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ch:
		return true
	case <-timer.C:
		return false
	}
}

func newWorkspace(opts ApplyOptions) (*workspace, error) {
	guard, err := pathguard.NewPathGuard(opts.EffectiveWorkDirs(), opts.ConfineWorkDir, opts.PathGuard)
	if err != nil {
		return nil, err
	}

	childEnv := opts.ChildEnv
	if childEnv == nil {
		childEnv = defaultNestedChildEnv
	}

	scrubber := secrets.NewSecretScrubberFromEnv(os.Environ(), opts.SecretValues...)
	state := opts.WindowState
	if state == nil {
		state = newWindowState(guard, scrubber, opts)
	} else if state.secrets != nil {
		// Merge any workspace-supplied SecretValues into the reused WindowState's
		// scrubber (so concurrent operations watching state.secrets observe them),
		// while keeping w.secrets strictly registry-wide so other windows bound via
		// WithWindowState never inherit this caller WindowState's private secrets.
		for _, v := range opts.SecretValues {
			state.secrets.AddValue(v)
		}
	}

	return &workspace{
		guard:         guard,
		state:         state,
		externalState: opts.WindowState != nil,
		childEnv:      childEnv,
		secrets:       scrubber,
		onExecOutput:  opts.OnExecOutput,
	}, nil
}

func (w *workspace) activeState(ctx context.Context) *WindowState {
	if ctx != nil {
		if b, ok := ctx.Value(windowStateCtxKey{}).(*windowBinding); ok {
			return b.resolve(w.state, w.externalState)
		}
	}
	if ws := WindowStateFromContext(ctx); ws != nil {
		return ws
	}
	return w.state
}

func (w *workspace) activeSecrets(ctx context.Context) *secrets.SecretScrubber {
	st := w.activeState(ctx)
	if st == nil || st.secrets == nil || st.secrets == w.secrets {
		return w.secrets
	}
	if w.secrets == nil {
		return st.secrets
	}
	return w.secrets.Merge(st.secrets)
}

func (w *workspace) liveSecrets(ctx context.Context) *liveSecretScrubber {
	st := w.activeState(ctx)
	if st == nil {
		return newLiveSecretScrubber(w.secrets)
	}
	return newLiveSecretScrubber(w.secrets, st.secrets)
}

func (w *workspace) withActiveCWD(ctx context.Context) context.Context {
	if pathguard.HasCapturedCWD(ctx) {
		return ctx
	}
	return pathguard.WithCWD(ctx, w.activeState(ctx).CWD())
}

// readCWD shares only overlapping resolutions of the same captured cwd on
// this workspace. No entry survives completion. Target paths, contents,
// guard decisions and all mutating operations are deliberately independent.
func (w *workspace) readCWD(ctx context.Context) string {
	dir := pathguard.CWDFromContext(ctx)
	cwd, _, _ := w.readDirs.Do(dir, func() (any, error) {
		return w.guard.EffectiveCWDDir(dir), nil
	})
	return cwd.(string)
}

func (w *workspace) workspaceCD(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(args) < 1 {
		return nil, fmt.Errorf("%w: cd(dir) requires a directory path", mode.ErrInvalidArgument)
	}
	dir, ok := args[0].(string)
	if !ok {
		return nil, fmt.Errorf("%w: cd(dir) path must be a string", mode.ErrInvalidArgument)
	}
	return w.activeState(ctx).CD(ctx, dir)
}

func (w *workspace) workspacePWD(ctx context.Context, _ []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return filepath.ToSlash(w.activeState(ctx).EffectiveCWD(ctx)), nil
}

func (w *workspace) workspaceModule() map[string]any {
	return map[string]any{
		"cd":  w.cdFunc(),
		"pwd": w.pwdFunc(),
	}
}

// readOnlyFSModule constructs the read-only fs export map positively (never by
// cloning and deleting from the mutable fs module).
func (w *workspace) readOnlyFSModule() map[string]any {
	return map[string]any{
		"read": w.asyncFS("fs.read", fsReadUsage, w.fsRead),
		"list": w.asyncFS("fs.list", fsListUsage, w.fsList),
		"grep": w.asyncFS("fs.grep", fsGrepUsage, w.fsGrep),
		"glob": mode.NewHostFunc(mode.HostFuncOptions{
			Name:           "glob",
			Description:    fsGlobUsage,
			Detail:         fsHelpDetail("fs.glob"),
			CaptureContext: w.withActiveCWD,
		}, debuglog.Measure("fs.glob", w.fsGlob)),
		"stat": w.asyncFS("fs.stat", fsStatUsage, w.fsStat),
	}
}

func (w *workspace) fsModule() map[string]any {
	exports := w.readOnlyFSModule()
	exports["write"] = w.asyncFS("fs.write", fsWriteUsage, w.fsWrite)
	exports["edit"] = w.asyncFS("fs.edit", fsEditUsage, w.fsEdit)
	exports["remove"] = w.asyncFS("fs.remove", fsRemoveUsage, w.fsRemove)
	return exports
}

func (w *workspace) asyncFS(name, usage string, handler mode.HostFuncHandler) *mode.HostFunc {
	return mode.NewHostFunc(mode.HostFuncOptions{
		Name: name, Description: usage, Detail: fsHelpDetail(name), CaptureContext: w.withActiveCWD,
	}, debuglog.Measure(name, handler))
}

func (w *workspace) cdFunc() *mode.HostFunc {
	return mode.NewHostFunc(mode.HostFuncOptions{
		Name:        "cd",
		Sync:        true,
		Description: "cd(dir) -> new window directory",
		Detail:      "Change the window's current working directory without affecting other windows. Respects --confine-workdir and sensitive-path guardrails.\nExample: cd(\"src\")",
	}, w.workspaceCD)
}

func (w *workspace) pwdFunc() *mode.HostFunc {
	return mode.NewHostFunc(mode.HostFuncOptions{
		Name:        "pwd",
		Sync:        true,
		Description: "pwd() -> current window directory",
		Detail:      "Return the window's current working directory with forward slashes.\nExample: pwd()",
	}, w.workspacePWD)
}

func (w *workspace) fsWrite(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx = w.withActiveCWD(ctx)
	if len(args) < 2 {
		return nil, fmt.Errorf("%w: fs.write(path, content) requires path and content", mode.ErrInvalidArgument)
	}
	rawPath, ok := args[0].(string)
	if !ok || strings.TrimSpace(rawPath) == "" {
		return nil, fmt.Errorf("%w: fs.write path must be a non-empty string", mode.ErrInvalidArgument)
	}
	content, ok := args[1].(string)
	if !ok {
		return nil, fmt.Errorf("%w: fs.write content must be a string", mode.ErrInvalidArgument)
	}

	absPath, displayPath, hops, err := w.guard.ResolvePathWithHopsCtx(ctx, rawPath, false)
	if err != nil {
		return nil, err
	}
	if err := w.guard.CheckOperationWithHops(pathguard.PathOpWrite, rawPath, absPath, displayPath, hops); err != nil {
		return nil, err
	}

	parentDir := filepath.Dir(absPath)
	if w.guard.Confined() {
		if _, ok := w.guard.MatchRoot(parentDir); !ok {
			return nil, fmt.Errorf("path %q escapes workspace", rawPath)
		}
	}
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		return nil, fmt.Errorf("create parent directories for %q failed", displayPath)
	}

	// Re-verify parent symlinks after MkdirAll and ensure target is not protected or a directory.
	absPath, displayPath, hops, err = w.guard.ResolvePathWithHopsCtx(ctx, rawPath, false)
	if err != nil {
		return nil, err
	}
	if err := w.guard.CheckOperationWithHops(pathguard.PathOpWrite, rawPath, absPath, displayPath, hops); err != nil {
		return nil, err
	}
	perm := fs.FileMode(0o644)
	if info, statErr := os.Stat(absPath); statErr == nil {
		if info.IsDir() {
			return nil, fmt.Errorf("cannot overwrite directory %q with a file", displayPath)
		}
		perm = info.Mode().Perm()
	}

	data := []byte(content)
	if err := os.WriteFile(absPath, data, perm); err != nil {
		return nil, fmt.Errorf("write %q failed", displayPath)
	}

	return map[string]any{
		"path":  displayPath,
		"bytes": int64(len(data)),
	}, nil
}

func (w *workspace) fsEdit(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx = w.withActiveCWD(ctx)
	if len(args) < 3 {
		return nil, fmt.Errorf("%w: fs.edit(path, target, replacement, opts?) requires path, target, and replacement", mode.ErrInvalidArgument)
	}
	rawPath, ok := args[0].(string)
	if !ok || strings.TrimSpace(rawPath) == "" {
		return nil, fmt.Errorf("%w: fs.edit path must be a non-empty string", mode.ErrInvalidArgument)
	}
	target, ok := args[1].(string)
	if !ok || target == "" {
		return nil, fmt.Errorf("%w: fs.edit target must be a non-empty string", mode.ErrInvalidArgument)
	}
	replacement, ok := args[2].(string)
	if !ok {
		return nil, fmt.Errorf("%w: fs.edit replacement must be a string", mode.ErrInvalidArgument)
	}

	replaceAll := false
	if len(args) >= 4 && args[3] != nil {
		opts, ok := args[3].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: fs.edit opts must be an object", mode.ErrInvalidArgument)
		}
		if v, exists := opts["replaceAll"]; exists && v != nil {
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: replaceAll must be a boolean", mode.ErrInvalidArgument)
			}
			replaceAll = b
		}
	}

	absPath, displayPath, hops, err := w.guard.ResolvePathWithHopsCtx(ctx, rawPath, false)
	if err != nil {
		return nil, err
	}
	if err := w.guard.CheckOperationWithHops(pathguard.PathOpEdit, rawPath, absPath, displayPath, hops); err != nil {
		return nil, err
	}

	info, err := os.Stat(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("file not found: %q", displayPath)
		}
		return nil, fmt.Errorf("cannot stat %q", displayPath)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("cannot edit directory %q", displayPath)
	}
	if info.Size() > maxEditFileBytes {
		return nil, fmt.Errorf("file %q exceeds maximum editable size (%d bytes)", displayPath, maxEditFileBytes)
	}

	raw, err := os.ReadFile(absPath)
	if err != nil {
		return nil, fmt.Errorf("read %q failed", displayPath)
	}
	src := string(raw)
	count := strings.Count(src, target)
	if count == 0 {
		return nil, fmt.Errorf("target text not found in %q", displayPath)
	}
	if count > 1 && !replaceAll {
		return nil, fmt.Errorf("target text matched %d times in %q; provide more surrounding context or pass { replaceAll: true }", count, displayPath)
	}

	var updated string
	var replacements int
	if replaceAll {
		updated = strings.ReplaceAll(src, target, replacement)
		replacements = count
	} else {
		updated = strings.Replace(src, target, replacement, 1)
		replacements = 1
	}

	if err := os.WriteFile(absPath, []byte(updated), info.Mode().Perm()); err != nil {
		return nil, fmt.Errorf("write edited %q failed", displayPath)
	}

	return map[string]any{
		"path":         displayPath,
		"replacements": int64(replacements),
	}, nil
}

func (w *workspace) fsList(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx = w.withActiveCWD(ctx)
	rawDir := "."
	if len(args) >= 1 && args[0] != nil {
		s, ok := args[0].(string)
		if !ok {
			return nil, fmt.Errorf("%w: fs.list dir must be a string", mode.ErrInvalidArgument)
		}
		if strings.TrimSpace(s) != "" {
			rawDir = s
		}
	}

	recursive := false
	includeHidden := false
	var opts map[string]any

	if len(args) >= 2 && args[1] != nil {
		var ok bool
		opts, ok = args[1].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: fs.list opts must be an object", mode.ErrInvalidArgument)
		}
		if v, exists := opts["recursive"]; exists && v != nil {
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: recursive must be a boolean", mode.ErrInvalidArgument)
			}
			recursive = b
		}
		if v, exists := opts["includeHidden"]; exists && v != nil {
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: includeHidden must be a boolean", mode.ErrInvalidArgument)
			}
			includeHidden = b
		}
	}
	page, err := newEntryPage(opts)
	if err != nil {
		return nil, err
	}

	activeCWD := w.readCWD(ctx)
	absDir, displayDir, hops, err := w.guard.ResolvePathFrom(activeCWD, rawDir, true)
	if err != nil {
		return nil, err
	}
	if err := w.guard.CheckOperationWithHops(pathguard.PathOpList, rawDir, absDir, displayDir, hops); err != nil {
		return nil, err
	}

	info, err := os.Stat(absDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("directory not found: %q", displayDir)
		}
		return nil, fmt.Errorf("cannot list %q", displayDir)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("path %q is not a directory", displayDir)
	}

	// WalkDir visits siblings in filename order. Prune after emitting a
	// directory in shallow mode, including when it precedes the requested page.
	err = filepath.WalkDir(absDir, func(path string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			if path == absDir {
				return fmt.Errorf("read directory %q failed", displayDir)
			}
			page.unknown = "ioError"
			return nil
		}
		if path == absDir {
			return nil
		}
		if !page.canProbe() {
			return filepath.SkipAll
		}
		if shouldSkipDefaultDir(d.Name(), d.IsDir(), includeHidden) || !page.allowed(w, path, d) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			page.unknown = "ioError"
		} else if page.take() {
			page.items = append(page.items, map[string]any{
				"name": d.Name(), "path": w.guard.DisplayPath(path, activeCWD),
				"isDir": d.IsDir(), "size": fi.Size(),
			})
		}
		if page.more {
			return filepath.SkipAll
		}
		if d.IsDir() && !recursive {
			return filepath.SkipDir
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return page.result("fs.list"), nil
}

func (w *workspace) fsStat(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx = w.withActiveCWD(ctx)
	if len(args) < 1 {
		return nil, fmt.Errorf("%w: fs.stat(path) requires path", mode.ErrInvalidArgument)
	}
	rawPath, ok := args[0].(string)
	if !ok {
		return nil, fmt.Errorf("%w: fs.stat path must be a string", mode.ErrInvalidArgument)
	}

	absPath, _, _, err := w.guard.ResolvePathFrom(w.readCWD(ctx), rawPath, true)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var info fs.FileInfo
	if err == nil {
		info, err = os.Stat(absPath)
	}
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return map[string]any{
				"exists": false,
				"isDir":  false,
				"size":   int64(0),
			}, nil
		}
		return nil, fmt.Errorf("stat %q failed", rawPath)
	}
	return map[string]any{
		"exists": true,
		"isDir":  info.IsDir(),
		"size":   info.Size(),
	}, nil
}

func (w *workspace) fsRemove(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx = w.withActiveCWD(ctx)
	if len(args) < 1 {
		return nil, fmt.Errorf("%w: fs.remove(path) requires path", mode.ErrInvalidArgument)
	}
	rawPath, ok := args[0].(string)
	if !ok || strings.TrimSpace(rawPath) == "" {
		return nil, fmt.Errorf("%w: fs.remove path must be a non-empty string", mode.ErrInvalidArgument)
	}

	targetPath, displayPath, hops, err := w.guard.ResolveLeafPathWithHopsCtx(ctx, rawPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err := w.guard.CheckOperationWithHops(pathguard.PathOpRemove, rawPath, targetPath, displayPath, hops); err != nil {
		return nil, err
	}

	var linfo fs.FileInfo
	if err == nil {
		linfo, err = os.Lstat(targetPath)
	}
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return map[string]any{
				"path":    displayPath,
				"removed": false,
			}, nil
		}
		return nil, fmt.Errorf("remove %q failed", displayPath)
	}

	// For symlinks and irregular reparse points (such as Windows junctions),
	// verify confinement and unlink only the link itself rather than deleting its target.
	if linfo.Mode()&(os.ModeSymlink|fs.ModeIrregular) != 0 {
		if err := w.guard.CheckUnlinkTarget(targetPath, rawPath); err != nil {
			return nil, err
		}
		if err := os.Remove(targetPath); err != nil {
			return nil, fmt.Errorf("remove %q failed", displayPath)
		}
		return map[string]any{
			"path":    displayPath,
			"removed": true,
		}, nil
	}

	// Before recursively deleting a directory tree, verify no descendant triggers
	// a sensitive-path or write-protection guardrail (without following symlinks).
	if linfo.IsDir() {
		if err := w.guard.CheckRemoveTree(ctx, targetPath); err != nil {
			return nil, err
		}
	}

	if err := os.RemoveAll(targetPath); err != nil {
		return nil, fmt.Errorf("remove %q failed", displayPath)
	}
	return map[string]any{
		"path":    displayPath,
		"removed": true,
	}, nil
}

func shouldSkipDefaultDir(name string, isDir, includeHidden bool) bool {
	if isDir && (strings.EqualFold(name, ".git") || strings.EqualFold(name, "node_modules")) {
		return true
	}
	if !includeHidden && strings.HasPrefix(name, ".") {
		return true
	}
	return false
}

func toPositiveInt(v any, field string) (int, error) {
	n, err := toPositiveInt64(v, field)
	if err != nil {
		return 0, err
	}
	if int64(int(n)) != n {
		return 0, fmt.Errorf("%w: %s exceeds the platform integer range", mode.ErrInvalidArgument, field)
	}
	return int(n), nil
}

// Keep capped options wide until their hard limits have been applied,
// including when the host's int is only 32 bits.
func toPositiveInt64(v any, field string) (int64, error) {
	switch n := v.(type) {
	case int64:
		if n <= 0 {
			return 0, fmt.Errorf("%w: %s must be > 0 (got %d)", mode.ErrInvalidArgument, field, n)
		}
		return n, nil
	case float64:
		if n <= 0 || n != float64(int64(n)) {
			return 0, fmt.Errorf("%w: %s must be a positive integer", mode.ErrInvalidArgument, field)
		}
		return int64(n), nil
	default:
		return 0, fmt.Errorf("%w: %s must be a positive integer", mode.ErrInvalidArgument, field)
	}
}

func toNonNegativeInt(v any, field string) (int, error) {
	n, err := toNonNegativeInt64(v, field)
	if err != nil {
		return 0, err
	}
	if int64(int(n)) != n {
		return 0, fmt.Errorf("%w: %s exceeds the platform integer range", mode.ErrInvalidArgument, field)
	}
	return int(n), nil
}

func toNonNegativeInt64(v any, field string) (int64, error) {
	switch n := v.(type) {
	case int64:
		if n < 0 {
			return 0, fmt.Errorf("%w: %s must be >= 0 (got %d)", mode.ErrInvalidArgument, field, n)
		}
		return n, nil
	case float64:
		if n < 0 || n != float64(int64(n)) {
			return 0, fmt.Errorf("%w: %s must be a non-negative integer", mode.ErrInvalidArgument, field)
		}
		return int64(n), nil
	default:
		return 0, fmt.Errorf("%w: %s must be a non-negative integer", mode.ErrInvalidArgument, field)
	}
}
