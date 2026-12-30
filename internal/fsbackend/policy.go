package fsbackend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/hostcap/capstate"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
)

// New constructs a governed filesystem Backend.
func New(cfg Config) (*Backend, error) {
	if !cfg.FSAccess.Valid() {
		return nil, fmt.Errorf("fsbackend: invalid FSAccess %v", cfg.FSAccess)
	}
	if cfg.FSAccess != capstate.FSNone && cfg.Guard == nil {
		return nil, errors.New("fsbackend: PathGuard is required when FSAccess is enabled")
	}

	maxFile := cfg.MaxFileBytes
	if maxFile <= 0 {
		maxFile = DefaultMaxFileBytes
	}
	maxDir := cfg.MaxDirEntries
	if maxDir <= 0 {
		maxDir = DefaultMaxDirEntries
	}
	maxBatchFiles := cfg.MaxBatchFiles
	if maxBatchFiles <= 0 {
		maxBatchFiles = DefaultMaxBatchFiles
	}
	maxBatchBytes := cfg.MaxBatchBytes
	if maxBatchBytes <= 0 {
		maxBatchBytes = DefaultMaxBatchBytes
	}

	return &Backend{
		fsAccess:           cfg.FSAccess,
		guard:              cfg.Guard,
		windowState:        cfg.WindowState,
		resolveWindowState: cfg.ResolveWindowState,
		tracker:            cfg.Tracker,
		approval:           cfg.Approval,
		secrets:            cfg.Secrets,
		extraSecretNames:   slices.Clone(cfg.ExtraSecretNames),
		maxFileBytes:       maxFile,
		maxDirEntries:      maxDir,
		maxBatchFiles:      maxBatchFiles,
		maxBatchBytes:      maxBatchBytes,
	}, nil
}

// FSAccess returns the granted capability level for this Backend.
func (b *Backend) FSAccess() capstate.FSAccess {
	if b == nil {
		return capstate.FSNone
	}
	return b.fsAccess
}

// Guard returns the active PathGuard.
func (b *Backend) Guard() *pathguard.PathGuard {
	if b == nil {
		return nil
	}
	return b.guard
}

// Tracker returns the live filediff.Tracker for ctx (or fallback Tracker).
func (b *Backend) Tracker(ctx context.Context) *filediff.Tracker {
	return b.activeTracker(ctx)
}

func (b *Backend) activeWindowState(ctx context.Context) *capstate.WindowState {
	if b.resolveWindowState != nil {
		if ws := b.resolveWindowState(ctx); ws != nil {
			return ws
		}
	}
	if ws := capstate.WindowStateFromContext(ctx); ws != nil {
		return ws
	}
	return b.windowState
}

func (b *Backend) activeTracker(ctx context.Context) *filediff.Tracker {
	if ws := b.activeWindowState(ctx); ws != nil && ws.Tracker() != nil {
		return ws.Tracker()
	}
	return b.tracker
}

func (b *Backend) activeSecrets(ctx context.Context) *secrets.SecretScrubber {
	var wsScrubber *secrets.SecretScrubber
	if ws := b.activeWindowState(ctx); ws != nil && ws.Vault() != nil {
		wsScrubber = ws.Vault().Scrubber()
	}
	switch {
	case wsScrubber == nil:
		return b.secrets
	case b.secrets == nil || b.secrets == wsScrubber:
		return wsScrubber
	default:
		return b.secrets.Merge(wsScrubber)
	}
}

func (b *Backend) activeApproval(ctx context.Context) *approval.Engine {
	if eng := approval.FromContext(ctx); eng != nil {
		return eng
	}
	if ws := b.activeWindowState(ctx); ws != nil {
		if eng := ws.ApprovalEngine(); eng != nil {
			return eng
		}
	}
	return b.approval
}

func (b *Backend) withActiveCWD(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if pathguard.CWDFromContext(ctx) != "" {
		return ctx
	}
	if ws := b.activeWindowState(ctx); ws != nil {
		if dir := ws.EffectiveCWD(ctx); dir != "" {
			return pathguard.WithCWD(ctx, dir)
		}
	}
	if b.guard != nil {
		if dir := b.guard.EffectiveCWD(ctx); dir != "" {
			return pathguard.WithCWD(ctx, dir)
		}
	}
	return ctx
}

func (b *Backend) activeCWD(ctx context.Context) string {
	ctx = b.withActiveCWD(ctx)
	if dir := pathguard.CWDFromContext(ctx); dir != "" {
		return dir
	}
	if b.guard != nil {
		return b.guard.PrimaryRoot()
	}
	return ""
}

func (b *Backend) redactText(ctx context.Context, s string) string {
	if s == "" {
		return s
	}
	if sc := b.activeSecrets(ctx); sc != nil {
		return sc.RedactOverlapping(s)
	}
	return s
}

func (b *Backend) isOutOfWorkspace(absPath string) bool {
	if b.guard == nil || absPath == "" {
		return false
	}
	_, ok := b.guard.MatchRoot(absPath)
	return !ok
}

func (b *Backend) checkCapRead(ctx context.Context, syscallName, rawPath string, rcptKind receipts.Kind) error {
	if b == nil || b.fsAccess < capstate.FSRead || b.guard == nil {
		safe := b.redactText(ctx, rawPath)
		err := newFSError(CodeEACCES, syscallName, safe, "", "filesystem read capability is not enabled", pathguard.ErrPathGuardDenied)
		if rh := receipts.FromContext(ctx).Attempt(rcptKind, false, safe); rh != nil {
			rh.MarkDenied("capability_missing", err.Error())
		}
		return err
	}
	return nil
}

func (b *Backend) checkCapWrite(ctx context.Context, syscallName, rawPath, rawDest string, rcptKind receipts.Kind) error {
	if b == nil || b.fsAccess == capstate.FSNone || b.guard == nil {
		safe := b.redactText(ctx, rawPath)
		safeDest := b.redactText(ctx, rawDest)
		err := newFSError(CodeEACCES, syscallName, safe, safeDest, "filesystem write capability is not enabled", pathguard.ErrPathGuardDenied)
		if rh := receipts.FromContext(ctx).Attempt(rcptKind, true, safe); rh != nil {
			rh.MarkDenied("capability_missing", err.Error())
		}
		return err
	}
	if b.fsAccess < capstate.FSReadWrite {
		safe := b.redactText(ctx, rawPath)
		safeDest := b.redactText(ctx, rawDest)
		err := newFSError(CodeEROFS, syscallName, safe, safeDest, "read-only filesystem capability (--cap fs:read); write requires --cap fs", pathguard.ErrPathGuardDenied)
		if rh := receipts.FromContext(ctx).Attempt(rcptKind, true, safe); rh != nil {
			rh.MarkDenied("readonly_capability", err.Error())
		}
		return err
	}
	return nil
}

// isSafeLocalRead mirrors internal/approval/policy.go's exact non-interactive
// safe-read predicate so sync approval checks match async approval 1:1.
func isSafeLocalRead(act approval.Action) bool {
	return act.Kind == approval.ActionFSRead && !act.Mutating && !act.OutOfWorkspace && len(act.SecretEnvNames) == 0
}

// checkApproval enforces approval policy for both async and sync operations.
//
// CRITICAL (#435): When syncCall is true (e.g. readFileSync, writeFileSync),
// this function NEVER invokes eng.Decider or blocks the single-threaded JS
// event loop waiting for human input. If interactive confirmation would be
// needed, it fails closed immediately with CodeSyncApprovalRequired (EACCES)
// and zero side effects.
func (b *Backend) checkApproval(ctx context.Context, syncCall bool, syscallName, displayDest string, act approval.Action, rh *receipts.Handle) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		rh.MarkDenied("canceled", "context canceled before approval")
		return err
	}
	eng := b.activeApproval(ctx)
	if eng == nil {
		return nil
	}

	act.Target = b.redactText(ctx, act.Target)
	act.Detail = b.redactText(ctx, act.Detail)
	safeDest := b.redactText(ctx, displayDest)

	if !syncCall {
		if err := eng.Check(ctx, act, rh); err != nil {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			if eng.Mode == approval.ModeReadOnly && act.Mutating {
				return newFSError(CodeEROFS, syscallName, act.Target, safeDest, "blocked by readonly approval policy", err)
			}
			return mapOSError(err, syscallName, act.Target, safeDest)
		}
		return nil
	}

	// Non-blocking synchronous policy evaluation: NEVER touch eng.Decider.
	mode := eng.Mode
	if mode == "" {
		mode = approval.ModeMutating
	}
	switch mode {
	case approval.ModeYOLO:
		return nil
	case approval.ModeReadOnly:
		if isSafeLocalRead(act) {
			return nil
		}
		reason := "blocked by readonly approval policy"
		rh.MarkDenied("readonly_policy", reason)
		denied := &approval.DeniedError{Action: act, Reason: reason}
		code := CodeEACCES
		if act.Mutating {
			code = CodeEROFS
		}
		return newFSError(code, syscallName, act.Target, safeDest, reason, denied)
	case approval.ModeMutating:
		if isSafeLocalRead(act) {
			return nil
		}
		return b.failSyncApprovalRequired(syscallName, act, safeDest, rh)
	case approval.ModeAll:
		return b.failSyncApprovalRequired(syscallName, act, safeDest, rh)
	default:
		reason := fmt.Sprintf("invalid approval mode %q", mode)
		rh.MarkDenied("invalid_policy", reason)
		return newFSError(CodeEACCES, syscallName, act.Target, safeDest, reason, &approval.DeniedError{Action: act, Reason: reason})
	}
}

func (b *Backend) failSyncApprovalRequired(syscallName string, act approval.Action, safeDest string, rh *receipts.Handle) error {
	detail := fmt.Sprintf("synchronous %s cannot block the JS event loop waiting for interactive approval; use await fs.promises.%s(...) or run with --approval yolo",
		syscallName, strings.TrimSuffix(syscallName, "Sync"))
	rh.MarkDenied("sync_approval_required", detail)
	cause := errors.Join(ErrSyncApprovalRequired, &approval.DeniedError{Action: act, Reason: detail})
	return newFSError(CodeSyncApprovalRequired, syscallName, act.Target, safeDest, detail, cause)
}

func (b *Backend) detectGitState(ctx context.Context, absPath string) filediff.GitState {
	extra := slices.Clone(b.extraSecretNames)
	if ws := b.activeWindowState(ctx); ws != nil {
		if hidden := ws.HiddenEnvNames(); len(hidden) > 0 {
			extra = append(extra, hidden...)
		}
	}
	return filediff.DetectGitStateWithSecrets(ctx, absPath, b.guard, b.activeSecrets(ctx), extra)
}

func sameResolvedPath(a, b string) bool {
	ca := filepath.Clean(a)
	cb := filepath.Clean(b)
	if ca == cb {
		return true
	}
	// On Windows, volume prefixes (e.g. C: vs c:) are always case-insensitive,
	// whereas directory entries can be case-sensitive (per-directory NTFS case
	// sensitivity or APFS case-sensitive on macOS). Require strict path-segment
	// equality so post-approval symlink swaps between case-distinct sibling
	// directories are always rejected.
	if runtime.GOOS == "windows" {
		volA := filepath.VolumeName(ca)
		volB := filepath.VolumeName(cb)
		if volA != "" && strings.EqualFold(volA, volB) && ca[len(volA):] == cb[len(volB):] {
			return true
		}
	}
	return false
}

func validateRawPath(rawPath, syscallName string) error {
	if rawPath == "" {
		return newFSError(CodeENOENT, syscallName, "", "", "path must not be empty", fs.ErrNotExist)
	}
	if strings.IndexByte(rawPath, 0) >= 0 {
		return newFSError(CodeEINVAL, syscallName, "", "", "path contains NUL byte", pathguard.ErrPathGuardDenied)
	}
	return nil
}

func canonicalLockKey(absPath string) string {
	c := filepath.Clean(absPath)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.ToLower(c)
	}
	return c
}

// lockPaths acquires per-canonical-path mutexes in deterministic sorted order
// (preventing deadlocks on multi-path ops such as rename) to serialize
// read-check-git-commit-record mutations on the same file.
func (b *Backend) lockPaths(paths ...string) func() {
	keys := make([]string, 0, len(paths))
	for _, p := range paths {
		if p == "" {
			continue
		}
		keys = append(keys, canonicalLockKey(p))
	}
	if len(keys) == 0 {
		return func() {}
	}
	slices.Sort(keys)
	keys = slices.Compact(keys)

	entries := make([]*pathLockEntry, len(keys))
	b.pathLocksMu.Lock()
	if b.pathLocks == nil {
		b.pathLocks = make(map[string]*pathLockEntry)
	}
	for i, k := range keys {
		ent := b.pathLocks[k]
		if ent == nil {
			ent = &pathLockEntry{}
			b.pathLocks[k] = ent
		}
		ent.refs++
		entries[i] = ent
	}
	b.pathLocksMu.Unlock()

	for _, ent := range entries {
		ent.mu.Lock()
	}

	return func() {
		for i := len(entries) - 1; i >= 0; i-- {
			entries[i].mu.Unlock()
		}
		b.pathLocksMu.Lock()
		for i, k := range keys {
			ent := entries[i]
			ent.refs--
			if ent.refs == 0 && b.pathLocks[k] == ent {
				delete(b.pathLocks, k)
			}
		}
		b.pathLocksMu.Unlock()
	}
}

var errFileExceededLimit = errors.New("file exceeded size limit")

func readRegularFileBounded(absPath string, maxBytes int64) ([]byte, fs.FileInfo, error) {
	f, info, err := openRegularFileNoBlock(absPath)
	if err != nil {
		return nil, info, err
	}
	defer f.Close()
	if info.Size() > maxBytes {
		return nil, info, errFileExceededLimit
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, info, err
	}
	if int64(len(data)) > maxBytes {
		return nil, info, errFileExceededLimit
	}
	return data, info, nil
}

func computeStreamedFileVersion(absPath string) (string, error) {
	f, _, err := openRegularFileNoBlock(absPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return computeStreamedFileVersionReader(f)
}

func computeStreamedFileVersionReader(r io.Reader) (string, error) {
	h := sha256.New()
	n, err := io.Copy(h, r)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("v1:%s:%d", hex.EncodeToString(h.Sum(nil)[:8]), n), nil
}

func isPathSubtree(parent, candidate string) bool {
	rel, err := filepath.Rel(filepath.Clean(parent), filepath.Clean(candidate))
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func truncateUTF8Bytes(s string, maxBytes int) (string, bool) {
	if len(s) <= maxBytes {
		return s, false
	}
	if maxBytes <= 0 {
		return "", true
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n], true
}
