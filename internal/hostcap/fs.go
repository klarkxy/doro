package hostcap

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/bgproc"
	"github.com/klarkxy/doro/internal/debuglog"
	"github.com/klarkxy/doro/internal/envutil"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/hostcap/capstate"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/receipts"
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
	fsReadUsage   = "await fs.read(path, { startLine?, endLine?, numbered?, maxBytes? }?) -> { path, content, bytes, truncated, version }"
	fsListUsage   = "await fs.list(dir?, { recursive?, includeHidden?, maxEntries?, offset? }?) -> [{ name, path, isDir, size }]"
	fsGrepUsage   = "await fs.grep(pattern, { path?, regex?, caseInsensitive?, glob?, context?, mode?, offset?, maxMatches?, noIgnore? }?) -> { mode, matches, offset, truncated, truncatedReason? } (respects .gitignore by default; mode: \"content\"|\"files\"|\"count\"; context: 0-10 merged hunks)"
	fsGlobUsage   = "await fs.glob(pattern, { cwd?, includeHidden?, maxEntries? }?) -> [path]"
	fsStatUsage   = "await fs.stat(path) -> { exists, isDir, size }"
	fsDiffUsage   = "await fs.diff(path?) -> FileDiff | FileDiff[] (current-task bounded unified diffs with pre_task_git, can_undo, external_drift)"
	fsWriteUsage  = "await fs.write(path, content, { expectedVersion?, dryRun? }?) -> { path, bytes, version, changeType, additions, deletions, diff, diffTruncated, dryRun? }"
	fsEditUsage   = "await fs.edit(path, target, replacement, { replaceAll?, expectedVersion?, dryRun? }?) | fs.edit(path, { edits, expectedVersion?, dryRun? }) -> { path, replacements, version, additions, deletions, diff, diffTruncated, dryRun? }"
	fsRemoveUsage = "await fs.remove(path) -> { path, removed }"
	execRunUsage  = "await exec.run(cmd, args?, { cwd?, env?, secretEnv?, timeoutMs?, maxOutputBytes?, stdin?, quiet? }?) -> { exitCode, stdout, stderr, stdoutTruncated, stderrTruncated, timedOut, durationMs }"
)

// Package-level safety caps for fs.grep/fs.write/fs.remove so unit tests can
// exercise size and truncation boundaries deterministically without allocating
// huge fixtures on disk.
var (
	grepMaxScannedFiles          = defaultGrepMaxFiles
	grepMaxHunkLines             = defaultGrepMaxHunkLines
	grepMaxContextLines          = defaultGrepMaxContextLines
	grepMaxOutputBytes           = defaultGrepMaxOutputBytes
	editMaxFileBytes       int64 = maxEditFileBytes
	removeSnapshotMaxBytes int64 = filediff.DefaultMaxSnapshotBytes
)

type workspace struct {
	guard            *pathguard.PathGuard
	readDirs         singleflight.Group
	state            *WindowState
	externalState    bool
	buildBGProc      *bgproc.Manager
	buildBGSecrets   *bgSecretStore
	closeBuildBGProc func() error
	fsAccess         FSAccess
	childEnv         func([]string) []string
	secrets          *secrets.SecretScrubber
	modelKeySecrets  *secrets.SecretScrubber
	modelKeyValues   []string
	extraSecretNames []string
	approval         *approval.Engine
	onExecOutput     func(stream, chunk string)

	spawnedMu sync.Mutex
	spawned   map[*WindowState]struct{}

	execMu     sync.Mutex
	activeExec int
	execIdle   chan struct{}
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

func (w *workspace) registerModelKeysInto(sc *secrets.SecretScrubber) {
	if w == nil || sc == nil || len(w.modelKeyValues) == 0 {
		return
	}
	for _, v := range w.modelKeyValues {
		sc.RegisterValue(v)
	}
}

func newWorkspace(opts ApplyOptions) (*workspace, error) {
	guard, err := pathguard.NewPathGuard(opts.EffectiveWorkDirs(), opts.ConfineWorkDir, opts.PathGuard)
	if err != nil {
		return nil, err
	}

	childEnv := opts.ChildEnv
	if childEnv == nil {
		childEnv = envutil.DefaultNestedChildEnv
	}

	rawHostEnv := os.Environ()
	modelKeyValues := make([]string, 0, len(opts.SecretValues)+4)
	for _, entry := range rawHostEnv {
		if k, v, ok := strings.Cut(entry, "="); ok && secrets.IsSecretEnvVar(k) && strings.TrimSpace(v) != "" {
			modelKeyValues = append(modelKeyValues, v)
		}
	}
	for _, v := range opts.SecretValues {
		if strings.TrimSpace(v) != "" {
			modelKeyValues = append(modelKeyValues, v)
		}
	}
	modelKeySecrets := secrets.NewSecretScrubberFromEnv(rawHostEnv, opts.SecretValues...)
	for _, v := range modelKeyValues {
		modelKeySecrets.RegisterValue(v)
	}
	scrubber := modelKeySecrets.Clone()
	var (
		buildBGProc      *bgproc.Manager
		buildBGSecrets   *bgSecretStore
		closeBuildBGProc func() error
	)
	state := opts.WindowState
	if state == nil {
		state = newWindowState(guard, scrubber, opts)
	} else {
		// Keep w.secrets strictly registry-level (never alias w.secrets = state.secrets)
		// so one caller WindowState's private secrets never bleed into other windows
		// bound via WithWindowState on a shared Build. Still register shared config
		// model keys in place on state's own scrubber and vault (so concurrent
		// operations watching state.secrets observe them).
		state.RegisterModelKeyValues(modelKeyValues, opts.SecretValues)
		if opts.Approval != nil && state.ApprovalEngine() == nil {
			state.SetApprovalEngine(opts.Approval)
		}
		buildBGProc, buildBGSecrets, closeBuildBGProc = state.AttachBuildBGProc(opts.VMGeneration, opts.MaxBGProcs, scrubber)
	}

	return &workspace{
		guard:            guard,
		state:            state,
		externalState:    opts.WindowState != nil,
		buildBGProc:      buildBGProc,
		buildBGSecrets:   buildBGSecrets,
		closeBuildBGProc: closeBuildBGProc,
		childEnv:         childEnv,
		secrets:          scrubber,
		modelKeySecrets:  modelKeySecrets,
		modelKeyValues:   modelKeyValues,
		extraSecretNames: slices.Clone(opts.ExtraSecretEnvVars),
		approval:         opts.Approval,
		onExecOutput:     opts.OnExecOutput,
	}, nil
}

func (w *workspace) trackSpawnedState(st *WindowState) func() error {
	if st == nil {
		return nil
	}
	w.spawnedMu.Lock()
	if w.spawned == nil {
		w.spawned = make(map[*WindowState]struct{})
	}
	w.spawned[st] = struct{}{}
	w.spawnedMu.Unlock()

	var once sync.Once
	var closeErr error
	return func() error {
		once.Do(func() {
			w.spawnedMu.Lock()
			delete(w.spawned, st)
			w.spawnedMu.Unlock()
			closeErr = st.CloseResources()
		})
		return closeErr
	}
}

func (w *workspace) closeOwnedResources() error {
	w.spawnedMu.Lock()
	spawned := make([]*WindowState, 0, len(w.spawned))
	for st := range w.spawned {
		spawned = append(spawned, st)
	}
	clear(w.spawned)
	w.spawned = nil
	w.spawnedMu.Unlock()

	var errs []error
	for _, st := range spawned {
		if err := st.CloseResources(); err != nil {
			errs = append(errs, err)
		}
	}
	if w.state != nil {
		if !w.externalState {
			if err := w.state.CloseResources(); err != nil {
				errs = append(errs, err)
			}
		} else if w.closeBuildBGProc != nil {
			if err := w.closeBuildBGProc(); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func (w *workspace) detectGitState(ctx context.Context, absPath string) filediff.GitState {
	var extraNames []string
	if len(w.extraSecretNames) > 0 {
		extraNames = append(extraNames, w.extraSecretNames...)
	}
	if st := w.activeState(ctx); st != nil {
		extraNames = append(extraNames, st.AllExtraSecretNames()...)
	}
	if w.state != nil {
		extraNames = append(extraNames, w.state.AllExtraSecretNames()...)
	}
	return filediff.DetectGitStateWithSecrets(ctx, absPath, w.guard, w.activeSecrets(ctx), extraNames)
}

func sameResolvedPath(a, b string) bool {
	ca := filepath.ToSlash(filepath.Clean(a))
	cb := filepath.ToSlash(filepath.Clean(b))
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func (w *workspace) activeState(ctx context.Context) *WindowState {
	return capstate.ResolveFromContext(ctx, w.state, w.externalState, w.trackSpawnedState)
}

func (w *workspace) activeSecrets(ctx context.Context) *secrets.SecretScrubber {
	st := w.activeState(ctx)
	if st == nil || st.Secrets() == nil || st.Secrets() == w.secrets {
		return w.secrets
	}
	if w.secrets == nil {
		return st.Secrets()
	}
	return w.secrets.Merge(st.Secrets())
}

func (w *workspace) liveSecrets(ctx context.Context) *liveSecretScrubber {
	st := w.activeState(ctx)
	if st == nil {
		return newLiveSecretScrubber(w.secrets)
	}
	return newLiveSecretScrubber(w.secrets, st.Secrets())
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
		"diff": w.asyncFS("fs.diff", fsDiffUsage, w.fsDiff),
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
		return nil, fmt.Errorf("%w: fs.write(path, content, opts?) requires path and content", mode.ErrInvalidArgument)
	}
	rawPath, ok := args[0].(string)
	if !ok || strings.TrimSpace(rawPath) == "" {
		return nil, fmt.Errorf("%w: fs.write path must be a non-empty string", mode.ErrInvalidArgument)
	}
	content, ok := args[1].(string)
	if !ok {
		return nil, fmt.Errorf("%w: fs.write content must be a string", mode.ErrInvalidArgument)
	}

	var expectedVersion string
	dryRun := false
	if len(args) >= 3 && args[2] != nil {
		opts, ok := args[2].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: fs.write opts must be an object", mode.ErrInvalidArgument)
		}
		if v, exists := opts["expectedVersion"]; exists && v != nil {
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("%w: expectedVersion must be a string", mode.ErrInvalidArgument)
			}
			expectedVersion = strings.TrimSpace(s)
		}
		if v, exists := opts["dryRun"]; exists && v != nil {
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: dryRun must be a boolean", mode.ErrInvalidArgument)
			}
			dryRun = b
		}
	}

	absPath, displayPath, hops, err := w.guard.ResolvePathWithHopsCtx(ctx, rawPath, false)
	if err != nil {
		if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSWrite, !dryRun, rawPath); rh != nil {
			rh.MarkDenied(receiptErrorCategory(err, "path_guard"), err.Error())
		}
		return nil, err
	}
	rh := receipts.FromContext(ctx).Attempt(receipts.KindFSWrite, !dryRun, displayPath)
	if err := w.guard.CheckOperationWithHops(pathguard.PathOpWrite, rawPath, absPath, displayPath, hops); err != nil {
		rh.MarkDenied(receiptErrorCategory(err, "path_guard"), err.Error())
		return nil, err
	}

	if err := w.checkApproval(ctx, approval.Action{
		Kind:           approval.ActionFSWrite,
		Mutating:       !dryRun,
		OutOfWorkspace: w.isOutOfWorkspace(absPath),
		Target:         displayPath,
		Detail:         fmt.Sprintf("bytes=%d dryRun=%t", len(content), dryRun),
		ResolvedPath:   absPath,
		ArgsHash:       approval.CanonicalArgsHash(approval.ActionFSWrite, absPath, fmt.Sprintf("dryRun=%t expected=%s", dryRun, expectedVersion), filediff.VersionOf([]byte(content))),
	}, rh); err != nil {
		return nil, err
	}

	approvedAbsPath := absPath
	reAbsBefore, reDispBefore, reHopsBefore, err := w.guard.ResolvePathWithHopsCtx(ctx, rawPath, false)
	if err != nil {
		rh.MarkFailed(receiptErrorCategory(err, "path_guard"), err.Error(), nil)
		return nil, err
	}
	if err := w.guard.CheckOperationWithHops(pathguard.PathOpWrite, rawPath, reAbsBefore, reDispBefore, reHopsBefore); err != nil {
		rh.MarkFailed(receiptErrorCategory(err, "path_guard"), err.Error(), nil)
		return nil, err
	}
	if !sameResolvedPath(approvedAbsPath, reAbsBefore) {
		err := fmt.Errorf("%w: target path %q changed during write", filediff.ErrConcurrentModification, displayPath)
		rh.MarkFailed("conflict", err.Error(), nil)
		return nil, err
	}

	parentDir := filepath.Dir(approvedAbsPath)
	if w.guard.Confined() {
		if _, ok := w.guard.MatchRoot(parentDir); !ok {
			err := fmt.Errorf("path %q escapes workspace", rawPath)
			rh.MarkDenied("path_guard", err.Error())
			return nil, err
		}
	}

	// Inspect pre-existing file before mutating disk so optimistic concurrency,
	// permission/BOM/CRLF preservation, and dryRun never truncate or touch disk on error.
	var existingRaw []byte
	existed := false
	existingOversized := false
	existingStreamVer := ""
	perm := fs.FileMode(0o644)
	if info, statErr := os.Stat(approvedAbsPath); statErr == nil {
		if info.IsDir() {
			err := fmt.Errorf("cannot overwrite directory %q with a file", displayPath)
			rh.MarkFailed("invalid_target", err.Error(), nil)
			return nil, err
		}
		existed = true
		perm = info.Mode().Perm()
		if info.Size() <= editMaxFileBytes {
			raw, readErr := os.ReadFile(approvedAbsPath)
			if readErr != nil {
				err := fmt.Errorf("read existing %q failed", displayPath)
				rh.MarkFailed("io_error", err.Error(), nil)
				return nil, err
			}
			existingRaw = raw
		} else {
			existingOversized = true
			ver, verErr := computeFileVersionByPath(approvedAbsPath)
			if verErr != nil {
				err := fmt.Errorf("read existing %q failed", displayPath)
				rh.MarkFailed("io_error", err.Error(), nil)
				return nil, err
			}
			existingStreamVer = ver
		}
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		err := fmt.Errorf("cannot stat %q", displayPath)
		rh.MarkFailed("io_error", err.Error(), nil)
		return nil, err
	}

	tracker := w.activeTracker(ctx)
	if existingOversized {
		if err := tracker.CheckPreconditionVersion(approvedAbsPath, expectedVersion, existingStreamVer); err != nil {
			rh.MarkFailed(receiptErrorCategory(err, "conflict"), err.Error(), nil)
			return nil, err
		}
	} else {
		if err := tracker.CheckPrecondition(approvedAbsPath, expectedVersion, existingRaw, existed); err != nil {
			rh.MarkFailed(receiptErrorCategory(err, "conflict"), err.Error(), nil)
			return nil, err
		}
	}

	finalBytes := []byte(content)
	if existed && len(existingRaw) > 0 && !filediff.IsBinary(existingRaw) {
		meta := filediff.DetectTextMeta(existingRaw)
		if meta.HasBOM || meta.LineEnding == "\r\n" {
			finalBytes = filediff.RestoreLineEndings(strings.TrimPrefix(content, "\ufeff"), meta)
		}
	}

	changeType := "created"
	if existed {
		changeType = "modified"
	}
	newVer := filediff.VersionOf(finalBytes)

	if dryRun {
		diffRes := filediff.ComputeUnifiedDiff(displayPath, existingRaw, finalBytes, filediff.DiffOptions{
			Redactor: w.activeSecrets(ctx),
		})
		rh.MarkCompleted(&receipts.DiffStat{
			ChangeType: changeType,
			Additions:  diffRes.Additions,
			Deletions:  diffRes.Deletions,
			Binary:     diffRes.Binary,
			Version:    newVer,
		}, nil)
		return map[string]any{
			"path":          displayPath,
			"bytes":         int64(len(finalBytes)),
			"version":       newVer,
			"changeType":    changeType,
			"additions":     int64(diffRes.Additions),
			"deletions":     int64(diffRes.Deletions),
			"diff":          diffRes.Unified,
			"diffTruncated": diffRes.Truncated,
			"dryRun":        true,
		}, nil
	}

	rh.MarkStarted(nil)
	var writeLease *approval.WriteLease
	if wg, owner := approval.WriteGuardFromContext(ctx); wg != nil {
		var wgErr error
		writeLease, wgErr = wg.BeginWrite(owner, approvedAbsPath, displayPath, expectedVersion)
		if wgErr != nil {
			rh.MarkFailed("conflict", wgErr.Error(), nil)
			return nil, wgErr
		}
		defer writeLease.Release()
	}
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		err = fmt.Errorf("create parent directories for %q failed", displayPath)
		rh.MarkFailed("io_error", err.Error(), nil)
		return nil, err
	}

	// Re-verify parent symlinks after MkdirAll and ensure the canonical target,
	// file type, permissions, and checked version have not drifted before writing.
	reAbsPath, reDisplayPath, reHops, err := w.guard.ResolvePathWithHopsCtx(ctx, rawPath, false)
	if err != nil {
		rh.MarkFailed(receiptErrorCategory(err, "path_guard"), err.Error(), nil)
		return nil, err
	}
	if err := w.guard.CheckOperationWithHops(pathguard.PathOpWrite, rawPath, reAbsPath, reDisplayPath, reHops); err != nil {
		rh.MarkFailed(receiptErrorCategory(err, "path_guard"), err.Error(), nil)
		return nil, err
	}
	if !sameResolvedPath(approvedAbsPath, reAbsPath) {
		err := fmt.Errorf("%w: target path %q changed during write", filediff.ErrConcurrentModification, displayPath)
		rh.MarkFailed("conflict", err.Error(), nil)
		return nil, err
	}
	if linfo, lErr := os.Lstat(approvedAbsPath); lErr == nil {
		if linfo.IsDir() {
			err := fmt.Errorf("cannot overwrite directory %q with a file", displayPath)
			rh.MarkFailed("invalid_target", err.Error(), nil)
			return nil, err
		}
		if linfo.Mode()&(os.ModeSymlink|fs.ModeIrregular) != 0 {
			err := fmt.Errorf("%w: target path %q changed to symlink during write", filediff.ErrConcurrentModification, displayPath)
			rh.MarkFailed("conflict", err.Error(), nil)
			return nil, err
		}
		if !existed || linfo.Mode().Perm() != perm {
			err := fmt.Errorf("%w: target %q changed during write", filediff.ErrConcurrentModification, displayPath)
			rh.MarkFailed("conflict", err.Error(), nil)
			return nil, err
		}
		expectedPrevVer := existingStreamVer
		if !existingOversized {
			expectedPrevVer = filediff.VersionOf(existingRaw)
		}
		var liveVer string
		if linfo.Size() <= editMaxFileBytes {
			liveRaw, readErr := os.ReadFile(approvedAbsPath)
			if readErr != nil {
				err := fmt.Errorf("read existing %q failed", displayPath)
				rh.MarkFailed("io_error", err.Error(), nil)
				return nil, err
			}
			liveVer = filediff.VersionOf(liveRaw)
		} else {
			ver, verErr := computeFileVersionByPath(approvedAbsPath)
			if verErr != nil {
				err := fmt.Errorf("read existing %q failed", displayPath)
				rh.MarkFailed("io_error", err.Error(), nil)
				return nil, err
			}
			liveVer = ver
		}
		if liveVer != expectedPrevVer {
			err := fmt.Errorf("%w (expected %s, current %s)", filediff.ErrConcurrentModification, expectedPrevVer, liveVer)
			rh.MarkFailed("conflict", err.Error(), nil)
			return nil, err
		}
	} else if errors.Is(lErr, fs.ErrNotExist) {
		if existed {
			err := fmt.Errorf("%w: target %q disappeared during write", filediff.ErrConcurrentModification, displayPath)
			rh.MarkFailed("conflict", err.Error(), nil)
			return nil, err
		}
	} else {
		err := fmt.Errorf("cannot stat %q", displayPath)
		rh.MarkFailed("io_error", err.Error(), nil)
		return nil, err
	}

	if tracker != nil {
		gitState := w.detectGitState(ctx, approvedAbsPath)
		baselineRaw := existingRaw
		if existingOversized {
			baselineRaw = make([]byte, filediff.DefaultMaxSnapshotBytes+1)
		}
		tracker.CaptureBaselineOnce(approvedAbsPath, displayPath, baselineRaw, perm, existed, gitState)
	}

	if err := filediff.WriteFileAtomic(ctx, approvedAbsPath, finalBytes, perm); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			rh.MarkFailed(receiptErrorCategory(err, "canceled"), err.Error(), nil)
			return nil, err
		}
		safeErr := fmt.Errorf("write %q failed", displayPath)
		rh.MarkFailed("io_error", safeErr.Error(), nil)
		return nil, safeErr
	}

	var fd filediff.FileDiff
	if tracker != nil {
		fd = tracker.RecordMutation(absPath, displayPath, changeType, existingRaw, finalBytes, newVer)
	} else {
		diffRes := filediff.ComputeUnifiedDiff(displayPath, existingRaw, finalBytes, filediff.DiffOptions{
			Redactor: w.activeSecrets(ctx),
		})
		fd = filediff.FileDiff{
			Path:       displayPath,
			ChangeType: changeType,
			Additions:  diffRes.Additions,
			Deletions:  diffRes.Deletions,
			Binary:     diffRes.Binary,
			Truncated:  diffRes.Truncated,
			Unified:    diffRes.Unified,
			NewVersion: newVer,
		}
	}
	if writeLease != nil {
		writeLease.Commit(fd.NewVersion, fd.ChangeType)
	}
	rh.MarkCompleted(&receipts.DiffStat{
		ChangeType: fd.ChangeType,
		Additions:  fd.Additions,
		Deletions:  fd.Deletions,
		Binary:     fd.Binary,
		Version:    fd.NewVersion,
		DiffID:     fd.ID,
	}, nil)

	return map[string]any{
		"path":          displayPath,
		"bytes":         int64(len(finalBytes)),
		"version":       fd.NewVersion,
		"changeType":    fd.ChangeType,
		"additions":     int64(fd.Additions),
		"deletions":     int64(fd.Deletions),
		"diff":          fd.Unified,
		"diffTruncated": fd.Truncated,
	}, nil
}

type editHunk struct {
	target      string
	replacement string
	replaceAll  bool
}

func (w *workspace) fsEdit(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx = w.withActiveCWD(ctx)
	if len(args) < 2 {
		return nil, fmt.Errorf("%w: fs.edit(path, target, replacement, opts?) or fs.edit(path, { edits, expectedVersion?, dryRun? })", mode.ErrInvalidArgument)
	}
	rawPath, ok := args[0].(string)
	if !ok || strings.TrimSpace(rawPath) == "" {
		return nil, fmt.Errorf("%w: fs.edit path must be a non-empty string", mode.ErrInvalidArgument)
	}

	var (
		hunks           []editHunk
		expectedVersion string
		dryRun          bool
	)

	// Overload 1: fs.edit(path, { edits: [{target, replacement, replaceAll?}], expectedVersion?, dryRun? })
	if optsObj, isObj := args[1].(map[string]any); isObj {
		rawEdits, hasEdits := optsObj["edits"].([]any)
		if !hasEdits || len(rawEdits) == 0 {
			return nil, fmt.Errorf("%w: fs.edit opts.edits must be a non-empty array of { target, replacement, replaceAll? }", mode.ErrInvalidArgument)
		}
		hunks = make([]editHunk, 0, len(rawEdits))
		for i, item := range rawEdits {
			m, ok := item.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%w: fs.edit opts.edits[%d] must be an object", mode.ErrInvalidArgument, i)
			}
			tStr, ok := m["target"].(string)
			if !ok || tStr == "" {
				return nil, fmt.Errorf("%w: fs.edit opts.edits[%d].target must be a non-empty string", mode.ErrInvalidArgument, i)
			}
			rStr, ok := m["replacement"].(string)
			if !ok {
				return nil, fmt.Errorf("%w: fs.edit opts.edits[%d].replacement must be a string", mode.ErrInvalidArgument, i)
			}
			repAll := false
			if v, exists := m["replaceAll"]; exists && v != nil {
				b, ok := v.(bool)
				if !ok {
					return nil, fmt.Errorf("%w: fs.edit opts.edits[%d].replaceAll must be a boolean", mode.ErrInvalidArgument, i)
				}
				repAll = b
			}
			hunks = append(hunks, editHunk{target: tStr, replacement: rStr, replaceAll: repAll})
		}
		if v, exists := optsObj["expectedVersion"]; exists && v != nil {
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("%w: expectedVersion must be a string", mode.ErrInvalidArgument)
			}
			expectedVersion = strings.TrimSpace(s)
		}
		if v, exists := optsObj["dryRun"]; exists && v != nil {
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: dryRun must be a boolean", mode.ErrInvalidArgument)
			}
			dryRun = b
		}
	} else {
		// Overload 2: fs.edit(path, target, replacement, opts?)
		if len(args) < 3 {
			return nil, fmt.Errorf("%w: fs.edit(path, target, replacement, opts?) requires path, target, and replacement", mode.ErrInvalidArgument)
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
			if v, exists := opts["expectedVersion"]; exists && v != nil {
				s, ok := v.(string)
				if !ok {
					return nil, fmt.Errorf("%w: expectedVersion must be a string", mode.ErrInvalidArgument)
				}
				expectedVersion = strings.TrimSpace(s)
			}
			if v, exists := opts["dryRun"]; exists && v != nil {
				b, ok := v.(bool)
				if !ok {
					return nil, fmt.Errorf("%w: dryRun must be a boolean", mode.ErrInvalidArgument)
				}
				dryRun = b
			}
		}
		hunks = []editHunk{{target: target, replacement: replacement, replaceAll: replaceAll}}
	}

	absPath, displayPath, hops, err := w.guard.ResolvePathWithHopsCtx(ctx, rawPath, false)
	if err != nil {
		if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSEdit, !dryRun, rawPath); rh != nil {
			rh.MarkDenied(receiptErrorCategory(err, "path_guard"), err.Error())
		}
		return nil, err
	}
	rh := receipts.FromContext(ctx).Attempt(receipts.KindFSEdit, !dryRun, displayPath)
	if err := w.guard.CheckOperationWithHops(pathguard.PathOpEdit, rawPath, absPath, displayPath, hops); err != nil {
		rh.MarkDenied(receiptErrorCategory(err, "path_guard"), err.Error())
		return nil, err
	}

	if err := w.checkApproval(ctx, approval.Action{
		Kind:           approval.ActionFSEdit,
		Mutating:       !dryRun,
		OutOfWorkspace: w.isOutOfWorkspace(absPath),
		Target:         displayPath,
		Detail:         fmt.Sprintf("hunks=%d dryRun=%t", len(hunks), dryRun),
		ResolvedPath:   absPath,
		ArgsHash:       approval.CanonicalArgsHash(approval.ActionFSEdit, absPath, fmt.Sprintf("hunks=%d dryRun=%t expected=%s", len(hunks), dryRun, expectedVersion)),
	}, rh); err != nil {
		return nil, err
	}

	reEditAbs, reEditDisp, reEditHops, err := w.guard.ResolvePathWithHopsCtx(ctx, rawPath, false)
	if err != nil {
		rh.MarkFailed(receiptErrorCategory(err, "path_guard"), err.Error(), nil)
		return nil, err
	}
	if err := w.guard.CheckOperationWithHops(pathguard.PathOpEdit, rawPath, reEditAbs, reEditDisp, reEditHops); err != nil {
		rh.MarkFailed(receiptErrorCategory(err, "path_guard"), err.Error(), nil)
		return nil, err
	}
	if !sameResolvedPath(absPath, reEditAbs) {
		err := fmt.Errorf("%w: target path %q changed during edit", filediff.ErrConcurrentModification, displayPath)
		rh.MarkFailed("conflict", err.Error(), nil)
		return nil, err
	}

	info, err := os.Stat(absPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			err = fmt.Errorf("file not found: %q", displayPath)
		} else {
			err = fmt.Errorf("cannot stat %q", displayPath)
		}
		rh.MarkFailed("io_error", err.Error(), nil)
		return nil, err
	}
	if info.IsDir() {
		err := fmt.Errorf("cannot edit directory %q", displayPath)
		rh.MarkFailed("invalid_target", err.Error(), nil)
		return nil, err
	}
	if info.Size() > editMaxFileBytes {
		err := fmt.Errorf("file %q exceeds maximum editable size (%d bytes)", displayPath, editMaxFileBytes)
		rh.MarkFailed("size_limit", err.Error(), nil)
		return nil, err
	}

	raw, err := os.ReadFile(absPath)
	if err != nil {
		err = fmt.Errorf("read %q failed", displayPath)
		rh.MarkFailed("io_error", err.Error(), nil)
		return nil, err
	}
	if filediff.IsBinary(raw) {
		err := fmt.Errorf("%w: %q", filediff.ErrBinaryFile, displayPath)
		rh.MarkFailed("binary_file", err.Error(), nil)
		return nil, err
	}

	tracker := w.activeTracker(ctx)
	if err := tracker.CheckPrecondition(absPath, expectedVersion, raw, true); err != nil {
		rh.MarkFailed(receiptErrorCategory(err, "conflict"), err.Error(), nil)
		return nil, err
	}

	cur, meta := filediff.NormalizeToLF(raw)
	totalReplacements := 0
	for i, hk := range hunks {
		normTarget := filediff.NormalizeLineEndings(hk.target)
		normReplacement := filediff.NormalizeLineEndings(hk.replacement)
		count := strings.Count(cur, normTarget)
		if count == 0 {
			var err error
			if len(hunks) > 1 {
				err = fmt.Errorf("hunk %d target text not found in %q", i, displayPath)
			} else {
				err = fmt.Errorf("target text not found in %q", displayPath)
			}
			rh.MarkFailed("not_found", err.Error(), nil)
			return nil, err
		}
		if count > 1 && !hk.replaceAll {
			var err error
			if len(hunks) > 1 {
				err = fmt.Errorf("hunk %d target text matched %d times in %q; provide more surrounding context or pass { replaceAll: true }", i, count, displayPath)
			} else {
				err = fmt.Errorf("target text matched %d times in %q; provide more surrounding context or pass { replaceAll: true }", count, displayPath)
			}
			rh.MarkFailed("ambiguous_match", err.Error(), nil)
			return nil, err
		}
		if hk.replaceAll {
			cur = strings.ReplaceAll(cur, normTarget, normReplacement)
			totalReplacements += count
		} else {
			cur = strings.Replace(cur, normTarget, normReplacement, 1)
			totalReplacements++
		}
	}

	finalBytes := filediff.RestoreLineEndings(cur, meta)
	newVer := filediff.VersionOf(finalBytes)

	if dryRun {
		diffRes := filediff.ComputeUnifiedDiff(displayPath, raw, finalBytes, filediff.DiffOptions{
			Redactor: w.activeSecrets(ctx),
		})
		rh.MarkCompleted(&receipts.DiffStat{
			ChangeType: "modified",
			Additions:  diffRes.Additions,
			Deletions:  diffRes.Deletions,
			Binary:     diffRes.Binary,
			Version:    newVer,
		}, nil)
		return map[string]any{
			"path":          displayPath,
			"replacements":  int64(totalReplacements),
			"version":       newVer,
			"additions":     int64(diffRes.Additions),
			"deletions":     int64(diffRes.Deletions),
			"diff":          diffRes.Unified,
			"diffTruncated": diffRes.Truncated,
			"dryRun":        true,
		}, nil
	}

	rh.MarkStarted(nil)
	var editLease *approval.WriteLease
	if wg, owner := approval.WriteGuardFromContext(ctx); wg != nil {
		var wgErr error
		editLease, wgErr = wg.BeginWrite(owner, absPath, displayPath, expectedVersion)
		if wgErr != nil {
			rh.MarkFailed("conflict", wgErr.Error(), nil)
			return nil, wgErr
		}
		defer editLease.Release()
	}
	if tracker != nil {
		gitState := w.detectGitState(ctx, absPath)
		tracker.CaptureBaselineOnce(absPath, displayPath, raw, info.Mode().Perm(), true, gitState)
	}

	if err := filediff.WriteFileAtomic(ctx, absPath, finalBytes, info.Mode().Perm()); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			rh.MarkFailed(receiptErrorCategory(err, "canceled"), err.Error(), nil)
			return nil, err
		}
		safeErr := fmt.Errorf("write edited %q failed", displayPath)
		rh.MarkFailed("io_error", safeErr.Error(), nil)
		return nil, safeErr
	}

	var fd filediff.FileDiff
	if tracker != nil {
		fd = tracker.RecordMutation(absPath, displayPath, "modified", raw, finalBytes, newVer)
	} else {
		diffRes := filediff.ComputeUnifiedDiff(displayPath, raw, finalBytes, filediff.DiffOptions{
			Redactor: w.activeSecrets(ctx),
		})
		fd = filediff.FileDiff{
			Path:       displayPath,
			ChangeType: "modified",
			Additions:  diffRes.Additions,
			Deletions:  diffRes.Deletions,
			Binary:     diffRes.Binary,
			Truncated:  diffRes.Truncated,
			Unified:    diffRes.Unified,
			NewVersion: newVer,
		}
	}
	if editLease != nil {
		editLease.Commit(fd.NewVersion, fd.ChangeType)
	}
	rh.MarkCompleted(&receipts.DiffStat{
		ChangeType: fd.ChangeType,
		Additions:  fd.Additions,
		Deletions:  fd.Deletions,
		Binary:     fd.Binary,
		Version:    fd.NewVersion,
		DiffID:     fd.ID,
	}, nil)

	return map[string]any{
		"path":          displayPath,
		"replacements":  int64(totalReplacements),
		"version":       fd.NewVersion,
		"additions":     int64(fd.Additions),
		"deletions":     int64(fd.Deletions),
		"diff":          fd.Unified,
		"diffTruncated": fd.Truncated,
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
		if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSList, false, rawDir); rh != nil {
			rh.MarkDenied(receiptErrorCategory(err, "path_guard"), err.Error())
		}
		return nil, err
	}
	rh := receipts.FromContext(ctx).Attempt(receipts.KindFSList, false, displayDir)
	if err := w.guard.CheckOperationWithHops(pathguard.PathOpList, rawDir, absDir, displayDir, hops); err != nil {
		rh.MarkDenied(receiptErrorCategory(err, "path_guard"), err.Error())
		return nil, err
	}
	if err := w.checkApproval(ctx, approval.Action{
		Kind:           approval.ActionFSRead,
		Mutating:       false,
		OutOfWorkspace: w.isOutOfWorkspace(absDir),
		Target:         displayDir,
		Detail:         "fs.list",
	}, rh); err != nil {
		return nil, err
	}
	rh.MarkStarted(nil)

	info, err := os.Stat(absDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			err = fmt.Errorf("directory not found: %q", displayDir)
		} else {
			err = fmt.Errorf("cannot list %q", displayDir)
		}
		rh.MarkFailed("io_error", err.Error(), nil)
		return nil, err
	}
	if !info.IsDir() {
		err := fmt.Errorf("path %q is not a directory", displayDir)
		rh.MarkFailed("invalid_target", err.Error(), nil)
		return nil, err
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
		rh.MarkFailed(receiptErrorCategory(err, "io_error"), err.Error(), nil)
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		rh.MarkFailed("canceled", err.Error(), nil)
		return nil, err
	}
	rh.MarkCompleted(nil, nil)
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

	absPath, displayPath, _, err := w.guard.ResolvePathFrom(w.readCWD(ctx), rawPath, true)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSStat, false, rawPath); rh != nil {
			rh.MarkDenied(receiptErrorCategory(err, "path_guard"), err.Error())
		}
		return nil, err
	}
	targetDisp := displayPath
	if targetDisp == "" {
		targetDisp = rawPath
	}
	rh := receipts.FromContext(ctx).Attempt(receipts.KindFSStat, false, targetDisp)
	if err := w.checkApproval(ctx, approval.Action{
		Kind:           approval.ActionFSRead,
		Mutating:       false,
		OutOfWorkspace: w.isOutOfWorkspace(absPath),
		Target:         targetDisp,
		Detail:         "fs.stat",
	}, rh); err != nil {
		return nil, err
	}
	rh.MarkStarted(nil)

	var info fs.FileInfo
	if err == nil {
		info, err = os.Stat(absPath)
	}
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			rh.MarkCompleted(nil, nil)
			return map[string]any{
				"exists": false,
				"isDir":  false,
				"size":   int64(0),
			}, nil
		}
		statErr := fmt.Errorf("stat %q failed", rawPath)
		rh.MarkFailed("io_error", statErr.Error(), nil)
		return nil, statErr
	}
	rh.MarkCompleted(nil, nil)
	return map[string]any{
		"exists": true,
		"isDir":  info.IsDir(),
		"size":   info.Size(),
	}, nil
}

func (w *workspace) fsDiff(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx = w.withActiveCWD(ctx)
	tracker := w.activeTracker(ctx)

	if len(args) == 0 || args[0] == nil {
		rh := receipts.FromContext(ctx).Attempt(receipts.KindFSRead, false, "fs.diff")
		if err := w.checkApproval(ctx, approval.Action{
			Kind:     approval.ActionFSRead,
			Mutating: false,
			Target:   "fs.diff",
			Detail:   "list current-task file diffs",
		}, rh); err != nil {
			return nil, err
		}
		changes := tracker.ListChanges()
		out := make([]any, len(changes))
		for i, ch := range changes {
			out[i] = fileDiffToJSMap(ch)
		}
		rh.MarkCompleted(nil, nil)
		return out, nil
	}

	rawPath, ok := args[0].(string)
	if !ok {
		return nil, fmt.Errorf("%w: fs.diff path must be a string", mode.ErrInvalidArgument)
	}
	if strings.TrimSpace(rawPath) == "" {
		rh := receipts.FromContext(ctx).Attempt(receipts.KindFSRead, false, "fs.diff")
		if err := w.checkApproval(ctx, approval.Action{
			Kind:     approval.ActionFSRead,
			Mutating: false,
			Target:   "fs.diff",
			Detail:   "list current-task file diffs",
		}, rh); err != nil {
			return nil, err
		}
		changes := tracker.ListChanges()
		out := make([]any, len(changes))
		for i, ch := range changes {
			out[i] = fileDiffToJSMap(ch)
		}
		rh.MarkCompleted(nil, nil)
		return out, nil
	}

	absPath, displayPath, hops, err := w.guard.ResolvePathFrom(w.readCWD(ctx), rawPath, false)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSRead, false, rawPath); rh != nil {
			rh.MarkDenied(receiptErrorCategory(err, "path_guard"), err.Error())
		}
		return nil, err
	}
	rh := receipts.FromContext(ctx).Attempt(receipts.KindFSRead, false, displayPath)
	if err == nil {
		if err := w.guard.CheckOperationWithHops(pathguard.PathOpRead, rawPath, absPath, displayPath, hops); err != nil {
			rh.MarkDenied(receiptErrorCategory(err, "path_guard"), err.Error())
			return nil, err
		}
	}
	if err := w.checkApproval(ctx, approval.Action{
		Kind:           approval.ActionFSRead,
		Mutating:       false,
		OutOfWorkspace: w.isOutOfWorkspace(absPath),
		Target:         displayPath,
		Detail:         "fs.diff",
	}, rh); err != nil {
		return nil, err
	}
	rh.MarkCompleted(nil, nil)
	if diff, found := tracker.GetDiff(absPath); found {
		return fileDiffToJSMap(diff), nil
	}
	return nil, nil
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
		if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSRemove, true, rawPath); rh != nil {
			rh.MarkDenied(receiptErrorCategory(err, "path_guard"), err.Error())
		}
		return nil, err
	}
	rh := receipts.FromContext(ctx).Attempt(receipts.KindFSRemove, true, displayPath)
	if err := w.guard.CheckOperationWithHops(pathguard.PathOpRemove, rawPath, targetPath, displayPath, hops); err != nil {
		rh.MarkDenied(receiptErrorCategory(err, "path_guard"), err.Error())
		return nil, err
	}
	if err := w.checkApproval(ctx, approval.Action{
		Kind:           approval.ActionFSDelete,
		Mutating:       true,
		OutOfWorkspace: w.isOutOfWorkspace(targetPath),
		Target:         displayPath,
		Detail:         "fs.remove",
		ResolvedPath:   targetPath,
		ArgsHash:       approval.CanonicalArgsHash(approval.ActionFSDelete, targetPath, "fs.remove"),
	}, rh); err != nil {
		return nil, err
	}

	reTargetPath, reDisp, reHops, reErr := w.guard.ResolveLeafPathWithHopsCtx(ctx, rawPath)
	if reErr != nil && !errors.Is(reErr, fs.ErrNotExist) {
		rh.MarkFailed(receiptErrorCategory(reErr, "path_guard"), reErr.Error(), nil)
		return nil, reErr
	}
	if reErr == nil {
		if err := w.guard.CheckOperationWithHops(pathguard.PathOpRemove, rawPath, reTargetPath, reDisp, reHops); err != nil {
			rh.MarkFailed(receiptErrorCategory(err, "path_guard"), err.Error(), nil)
			return nil, err
		}
		if !sameResolvedPath(targetPath, reTargetPath) {
			err := fmt.Errorf("%w: target path %q changed during remove", filediff.ErrConcurrentModification, displayPath)
			rh.MarkFailed("conflict", err.Error(), nil)
			return nil, err
		}
	}
	err = reErr

	var linfo fs.FileInfo
	if err == nil {
		linfo, err = os.Lstat(targetPath)
	}
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			rh.MarkCompleted(nil, nil)
			return map[string]any{
				"path":    displayPath,
				"removed": false,
			}, nil
		}
		rmErr := fmt.Errorf("remove %q failed", displayPath)
		rh.MarkFailed("io_error", rmErr.Error(), nil)
		return nil, rmErr
	}

	// Coordinate cross-task / parent-vs-subagent remove conflicts & side effects (#463).
	var removeLease *approval.WriteLease
	if wg, owner := approval.WriteGuardFromContext(ctx); wg != nil {
		var wgErr error
		removeLease, wgErr = wg.BeginWrite(owner, targetPath, displayPath, "")
		if wgErr != nil {
			rh.MarkFailed("conflict", wgErr.Error(), nil)
			return nil, wgErr
		}
		defer removeLease.Release()
	}

	// For symlinks and irregular reparse points (such as Windows junctions),
	// verify confinement and unlink only the link itself rather than deleting its target.
	if linfo.Mode()&(os.ModeSymlink|fs.ModeIrregular) != 0 {
		if err := w.guard.CheckUnlinkTarget(targetPath, rawPath); err != nil {
			rh.MarkDenied(receiptErrorCategory(err, "path_guard"), err.Error())
			return nil, err
		}
		rh.MarkStarted(nil)
		if err := os.Remove(targetPath); err != nil {
			rmErr := fmt.Errorf("remove %q failed", displayPath)
			rh.MarkFailed("io_error", rmErr.Error(), nil)
			return nil, rmErr
		}
		if removeLease != nil {
			removeLease.Commit("missing", "deleted")
		}
		rh.MarkCompleted(&receipts.DiffStat{ChangeType: "deleted"}, nil)
		return map[string]any{
			"path":    displayPath,
			"removed": true,
		}, nil
	}

	// Before recursively deleting a directory tree, verify no descendant triggers
	// a sensitive-path or write-protection guardrail (without following symlinks),
	// and acquire WriteGuard leases on every regular file inside the tree (#464).
	if linfo.IsDir() {
		if err := w.guard.CheckRemoveTree(ctx, targetPath); err != nil {
			rh.MarkDenied(receiptErrorCategory(err, "path_guard"), err.Error())
			return nil, err
		}
		var childLeases []*approval.WriteLease
		if wg, owner := approval.WriteGuardFromContext(ctx); wg != nil {
			defer func() {
				for _, l := range childLeases {
					if l != nil {
						l.Release()
					}
				}
			}()
			walkErr := filepath.WalkDir(targetPath, func(cur string, d fs.DirEntry, wErr error) error {
				if wErr != nil || cur == targetPath || d.IsDir() || d.Type()&os.ModeSymlink != 0 {
					return nil
				}
				disp := cur
				if rel, rErr := filepath.Rel(targetPath, cur); rErr == nil {
					disp = filepath.ToSlash(filepath.Join(displayPath, rel))
				}
				lease, lErr := wg.BeginWrite(owner, cur, disp, "")
				if lErr != nil {
					return lErr
				}
				childLeases = append(childLeases, lease)
				return nil
			})
			if walkErr != nil {
				rh.MarkFailed("conflict", walkErr.Error(), nil)
				return nil, walkErr
			}
		}
		rh.MarkStarted(nil)
		if err := os.RemoveAll(targetPath); err != nil {
			rmErr := fmt.Errorf("remove %q failed", displayPath)
			rh.MarkFailed("io_error", rmErr.Error(), nil)
			return nil, rmErr
		}
		for _, l := range childLeases {
			if l != nil {
				l.Commit("missing", "deleted")
			}
		}
		if removeLease != nil {
			removeLease.Commit("missing", "deleted")
		}
		rh.MarkCompleted(&receipts.DiffStat{ChangeType: "deleted"}, nil)
		return map[string]any{
			"path":    displayPath,
			"removed": true,
		}, nil
	}

	// Regular file deletion: validate optimistic concurrency against any known
	// read/write version (using a streamed hash when exceeding the snapshot cap)
	// and capture pre-delete baseline for diff/undo BEFORE mutating disk.
	// Never pass nil as a valid 0-byte snapshot when the file exceeded the cap or failed to read,
	// otherwise Undo would truncate the file to 0 bytes instead of returning ErrUndoSnapshotTooLarge.
	tracker := w.activeTracker(ctx)
	var preRaw []byte
	preOversized := false
	preStreamVer := ""
	if linfo.Mode().IsRegular() {
		if linfo.Size() <= removeSnapshotMaxBytes {
			if raw, rErr := os.ReadFile(targetPath); rErr == nil {
				preRaw = raw
			} else if tracker != nil && tracker.HasKnownVersion(targetPath) {
				rmErr := fmt.Errorf("read %q failed", displayPath)
				rh.MarkFailed("io_error", rmErr.Error(), nil)
				return nil, rmErr
			} else {
				preOversized = true
			}
		} else {
			preOversized = true
			if tracker != nil && tracker.HasKnownVersion(targetPath) {
				ver, verErr := computeFileVersionByPath(targetPath)
				if verErr != nil {
					rmErr := fmt.Errorf("read %q failed", displayPath)
					rh.MarkFailed("io_error", rmErr.Error(), nil)
					return nil, rmErr
				}
				preStreamVer = ver
			}
		}
		if tracker != nil {
			var preErr error
			if preOversized {
				preErr = tracker.CheckPreconditionVersion(targetPath, "", preStreamVer)
			} else {
				preErr = tracker.CheckPrecondition(targetPath, "", preRaw, true)
			}
			if preErr != nil {
				rh.MarkFailed(receiptErrorCategory(preErr, "conflict"), preErr.Error(), nil)
				return nil, preErr
			}
		}
	}
	rh.MarkStarted(nil)
	if tracker != nil && linfo.Mode().IsRegular() {
		gitState := w.detectGitState(ctx, targetPath)
		baselineRaw := preRaw
		if preOversized {
			baselineRaw = make([]byte, filediff.DefaultMaxSnapshotBytes+1)
		}
		tracker.CaptureBaselineOnce(targetPath, displayPath, baselineRaw, linfo.Mode().Perm(), true, gitState)
	}
	if err := os.Remove(targetPath); err != nil {
		rmErr := fmt.Errorf("remove %q failed", displayPath)
		rh.MarkFailed("io_error", rmErr.Error(), nil)
		return nil, rmErr
	}
	var diffStat *receipts.DiffStat
	if tracker != nil && linfo.Mode().IsRegular() {
		fd := tracker.RecordMutation(targetPath, displayPath, "deleted", preRaw, nil, "missing")
		diffStat = &receipts.DiffStat{
			ChangeType: fd.ChangeType,
			Additions:  fd.Additions,
			Deletions:  fd.Deletions,
			Binary:     fd.Binary,
			Version:    fd.NewVersion,
			DiffID:     fd.ID,
		}
	} else {
		diffStat = &receipts.DiffStat{ChangeType: "deleted"}
	}
	if removeLease != nil {
		removeLease.Commit("missing", "deleted")
	}
	rh.MarkCompleted(diffStat, nil)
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
