package fsbackend

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/hostcap/capstate"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/receipts"
)

// ReadFile reads a complete file into memory with fail-closed size enforcement
// (CodeEFBIG above MaxFileBytes — never silently truncated) and records its
// version in filediff.Tracker for implicit optimistic concurrency.
func (b *Backend) ReadFile(ctx context.Context, rawPath string, opts ReadFileOptions) ([]byte, error) {
	return b.readFile(ctx, false, "readFile", rawPath, opts)
}

// ReadFileSync is the synchronous counterpart of ReadFile. It never blocks on
// interactive approval (failing closed with CodeSyncApprovalRequired if needed).
func (b *Backend) ReadFileSync(ctx context.Context, rawPath string, opts ReadFileOptions) ([]byte, error) {
	return b.readFile(ctx, true, "readFileSync", rawPath, opts)
}

func (b *Backend) readFile(ctx context.Context, syncCall bool, syscallName, rawPath string, opts ReadFileOptions) ([]byte, error) {
	data, err := b.readFileRaw(ctx, syncCall, syscallName, rawPath, opts)
	if err != nil {
		return nil, err
	}
	if len(data) > 0 {
		if sc := b.activeSecrets(ctx); sc != nil {
			if raw := string(data); raw != "" {
				if scrubbed := sc.RedactOverlapping(raw); scrubbed != raw {
					data = []byte(scrubbed)
				}
			}
		}
	}
	return data, nil
}

func (b *Backend) readFileRaw(ctx context.Context, syncCall bool, syscallName, rawPath string, opts ReadFileOptions) ([]byte, error) {
	ctx = b.withActiveCWD(ctx)
	if err := validateRawPath(rawPath, syscallName); err != nil {
		return nil, err
	}
	if err := b.checkCapRead(ctx, syscallName, rawPath, receipts.KindFSRead); err != nil {
		return nil, err
	}
	switch opts.Flag {
	case "", "r", "rs", "sr":
	default:
		return nil, newFSError(CodeEINVAL, syscallName, b.redactText(ctx, rawPath), "", fmt.Sprintf("unsupported read flag %q", opts.Flag), nil)
	}

	absPath, displayPath, hops, err := b.guard.ResolvePathWithHopsCtx(ctx, rawPath, false)
	if err != nil {
		safe := b.redactText(ctx, rawPath)
		mapped := mapOSError(err, syscallName, safe, "")
		if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSRead, false, safe); rh != nil {
			rh.MarkDenied(receiptErrorCategory(mapped, "path_guard"), mapped.Error())
		}
		return nil, mapped
	}
	safeDisplay := b.redactText(ctx, displayPath)
	rh := receipts.FromContext(ctx).Attempt(receipts.KindFSRead, false, safeDisplay)
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpRead, rawPath, absPath, displayPath, hops); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkDenied(receiptErrorCategory(mapped, "path_guard"), mapped.Error())
		return nil, mapped
	}

	if err := b.checkApproval(ctx, syncCall, syscallName, "", approval.Action{
		Kind:           approval.ActionFSRead,
		Mutating:       false,
		OutOfWorkspace: b.isOutOfWorkspace(absPath),
		Target:         safeDisplay,
		Detail:         syscallName,
	}, rh); err != nil {
		return nil, err
	}

	// Re-verify canonical target after approval so symlink swaps cannot redirect reads.
	reAbs, reDisp, reHops, err := b.guard.ResolvePathWithHopsCtx(ctx, rawPath, false)
	if err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "path_guard"), mapped.Error(), nil)
		return nil, mapped
	}
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpRead, rawPath, reAbs, reDisp, reHops); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "path_guard"), mapped.Error(), nil)
		return nil, mapped
	}
	if !sameResolvedPath(absPath, reAbs) {
		conflict := newFSError(CodeConflict, syscallName, safeDisplay, "", "target path changed during read", filediff.ErrConcurrentModification)
		rh.MarkFailed("conflict", conflict.Error(), nil)
		return nil, conflict
	}

	rh.MarkStarted(nil)
	data, info, err := readRegularFileBounded(absPath, b.maxFileBytes)
	if err != nil {
		switch {
		case info != nil && info.IsDir():
			dirErr := newFSError(CodeEISDIR, syscallName, safeDisplay, "", "illegal operation on a directory", syscallEISDIR())
			rh.MarkFailed("is_dir", dirErr.Error(), nil)
			return nil, dirErr
		case errors.Is(err, errNonRegularFile):
			nrErr := newFSError(CodeEINVAL, syscallName, safeDisplay, "", "cannot read non-regular file", nil)
			rh.MarkFailed("invalid_argument", nrErr.Error(), nil)
			return nil, nrErr
		case errors.Is(err, errFileExceededLimit):
			bigErr := newFSError(CodeEFBIG, syscallName, safeDisplay, "", fmt.Sprintf("file exceeds maximum allowed %d bytes", b.maxFileBytes), ErrFileTooLarge)
			rh.MarkFailed("file_too_large", bigErr.Error(), nil)
			return nil, bigErr
		default:
			mapped := mapOSError(err, syscallName, safeDisplay, "")
			rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
			return nil, mapped
		}
	}

	ver := filediff.VersionOf(data)
	if tr := b.activeTracker(ctx); tr != nil {
		tr.RecordRead(absPath, safeDisplay, ver)
	}
	if wg, owner := approval.WriteGuardFromContext(ctx); wg != nil {
		wg.RecordRead(owner, absPath, ver)
	}
	rh.MarkCompleted(&receipts.DiffStat{Version: ver}, nil)
	return data, nil
}

// Readdir lists directory entries, filtering sensitive paths via PathGuard and
// failing closed with CodeTooManyEntries if the entry cap is exceeded.
func (b *Backend) Readdir(ctx context.Context, rawPath string, opts ReaddirOptions) ([]DirEntry, error) {
	return b.readdir(ctx, false, "readdir", rawPath, opts)
}

// ReaddirSync is the synchronous counterpart of Readdir.
func (b *Backend) ReaddirSync(ctx context.Context, rawPath string, opts ReaddirOptions) ([]DirEntry, error) {
	return b.readdir(ctx, true, "readdirSync", rawPath, opts)
}

func (b *Backend) readdir(ctx context.Context, syncCall bool, syscallName, rawPath string, opts ReaddirOptions) ([]DirEntry, error) {
	ctx = b.withActiveCWD(ctx)
	if err := validateRawPath(rawPath, syscallName); err != nil {
		return nil, err
	}
	if err := b.checkCapRead(ctx, syscallName, rawPath, receipts.KindFSList); err != nil {
		return nil, err
	}

	absPath, displayPath, hops, err := b.guard.ResolvePathWithHopsCtx(ctx, rawPath, true)
	if err != nil {
		safe := b.redactText(ctx, rawPath)
		mapped := mapOSError(err, syscallName, safe, "")
		if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSList, false, safe); rh != nil {
			rh.MarkDenied(receiptErrorCategory(mapped, "path_guard"), mapped.Error())
		}
		return nil, mapped
	}
	safeDisplay := b.redactText(ctx, displayPath)
	rh := receipts.FromContext(ctx).Attempt(receipts.KindFSList, false, safeDisplay)
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpList, rawPath, absPath, displayPath, hops); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkDenied(receiptErrorCategory(mapped, "path_guard"), mapped.Error())
		return nil, mapped
	}

	if err := b.checkApproval(ctx, syncCall, syscallName, "", approval.Action{
		Kind:           approval.ActionFSRead,
		Mutating:       false,
		OutOfWorkspace: b.isOutOfWorkspace(absPath),
		Target:         safeDisplay,
		Detail:         fmt.Sprintf("%s recursive=%t", syscallName, opts.Recursive),
	}, rh); err != nil {
		return nil, err
	}

	reAbs, reDisp, reHops, err := b.guard.ResolvePathWithHopsCtx(ctx, rawPath, true)
	if err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "path_guard"), mapped.Error(), nil)
		return nil, mapped
	}
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpList, rawPath, reAbs, reDisp, reHops); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "path_guard"), mapped.Error(), nil)
		return nil, mapped
	}
	if !sameResolvedPath(absPath, reAbs) {
		conflict := newFSError(CodeConflict, syscallName, safeDisplay, "", "directory path changed during readdir", filediff.ErrConcurrentModification)
		rh.MarkFailed("conflict", conflict.Error(), nil)
		return nil, conflict
	}

	maxEntries := opts.MaxEntries
	if maxEntries <= 0 || maxEntries > b.maxDirEntries {
		maxEntries = b.maxDirEntries
	}

	rh.MarkStarted(nil)
	info, err := os.Stat(absPath)
	if err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return nil, mapped
	}
	if !info.IsDir() {
		notDir := newFSError(CodeENOTDIR, syscallName, safeDisplay, "", "not a directory", nil)
		rh.MarkFailed("not_dir", notDir.Error(), nil)
		return nil, notDir
	}

	var out []DirEntry
	if !opts.Recursive {
		entries, err := os.ReadDir(absPath)
		if err != nil {
			mapped := mapOSError(err, syscallName, safeDisplay, "")
			rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
			return nil, mapped
		}
		for _, ent := range entries {
			childAbs := filepath.Join(absPath, ent.Name())
			allowed, cErr := b.guard.CheckEntry(childAbs, ent)
			if cErr != nil {
				mapped := mapOSError(cErr, syscallName, safeDisplay, "")
				rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
				return nil, mapped
			}
			if !allowed || b.guard.IsSensitiveForTraversal(childAbs) {
				continue
			}
			if len(out) >= maxEntries {
				ov := newFSError(CodeTooManyEntries, syscallName, safeDisplay, "", fmt.Sprintf("directory exceeded maximum entry limit %d", maxEntries), ErrTooManyEntries)
				rh.MarkFailed("too_many_entries", ov.Error(), nil)
				return nil, ov
			}
			out = append(out, dirEntryFromOS(ent.Name(), safeDisplay, ent))
		}
		rh.MarkCompleted(nil, nil)
		return out, nil
	}

	// Recursive traversal without following directory symlinks.
	walkErr := filepath.WalkDir(absPath, func(cur string, d fs.DirEntry, wErr error) error {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if wErr != nil {
			if cur != absPath && b.guard.IsSensitiveForTraversal(cur) {
				return filepath.SkipDir
			}
			return wErr
		}
		if cur == absPath {
			return nil
		}
		allowed, cErr := b.guard.CheckEntry(cur, d)
		if cErr != nil {
			return cErr
		}
		if !allowed || b.guard.IsSensitiveForTraversal(cur) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if len(out) >= maxEntries {
			return newFSError(CodeTooManyEntries, syscallName, safeDisplay, "", fmt.Sprintf("recursive readdir exceeded maximum entry limit %d", maxEntries), ErrTooManyEntries)
		}
		rel, err := filepath.Rel(absPath, cur)
		if err != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		parentRel := filepath.ToSlash(filepath.Dir(rel))
		parentDisplay := safeDisplay
		if parentRel != "." && parentRel != "" {
			if safeDisplay == "." || safeDisplay == "" {
				parentDisplay = parentRel
			} else {
				parentDisplay = strings.TrimRight(safeDisplay, "/") + "/" + parentRel
			}
		}
		// Match Node.js recursive readdir: Dirent.Name is basename when WithFileTypes,
		// and relative path string when !WithFileTypes (caller can read Name / ParentPath).
		name := relSlash
		if opts.WithFileTypes {
			name = d.Name()
		}
		out = append(out, dirEntryFromOS(name, parentDisplay, d))
		return nil
	})
	if walkErr != nil {
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		mapped := mapOSError(walkErr, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return nil, mapped
	}

	rh.MarkCompleted(nil, nil)
	return out, nil
}

// Stat returns Stats following symlinks (Node.js fs.promises.stat).
func (b *Backend) Stat(ctx context.Context, rawPath string, opts StatOptions) (Stats, bool, error) {
	return b.statOp(ctx, false, false, "stat", rawPath, opts)
}

// StatSync is the synchronous counterpart of Stat.
func (b *Backend) StatSync(ctx context.Context, rawPath string, opts StatOptions) (Stats, bool, error) {
	return b.statOp(ctx, true, false, "statSync", rawPath, opts)
}

// Lstat returns Stats without following the leaf symlink (Node.js fs.promises.lstat).
func (b *Backend) Lstat(ctx context.Context, rawPath string, opts StatOptions) (Stats, bool, error) {
	return b.statOp(ctx, false, true, "lstat", rawPath, opts)
}

// LstatSync is the synchronous counterpart of Lstat.
func (b *Backend) LstatSync(ctx context.Context, rawPath string, opts StatOptions) (Stats, bool, error) {
	return b.statOp(ctx, true, true, "lstatSync", rawPath, opts)
}

func (b *Backend) statOp(ctx context.Context, syncCall, lstat bool, syscallName, rawPath string, opts StatOptions) (Stats, bool, error) {
	ctx = b.withActiveCWD(ctx)
	if err := validateRawPath(rawPath, syscallName); err != nil {
		return Stats{}, false, err
	}
	if err := b.checkCapRead(ctx, syscallName, rawPath, receipts.KindFSStat); err != nil {
		return Stats{}, false, err
	}

	resolveStatTarget := func() (string, string, []string, error) {
		if lstat {
			return b.guard.ResolveLeafStatPathWithHopsCtx(ctx, rawPath)
		}
		return b.guard.ResolvePathWithHopsCtx(ctx, rawPath, true)
	}
	absPath, displayPath, hops, err := resolveStatTarget()
	if err != nil {
		safe := b.redactText(ctx, rawPath)
		// Preserve capability, approval, and PathGuard denials; only convert
		// genuine path-resolution ENOENT when throwIfNoEntry is false (e.g. existsSync).
		if !errors.Is(err, pathguard.ErrPathGuardDenied) && (errors.Is(err, fs.ErrNotExist) || os.IsNotExist(err)) &&
			opts.ThrowIfNoEntry != nil && !*opts.ThrowIfNoEntry {
			rh := receipts.FromContext(ctx).Attempt(receipts.KindFSStat, false, safe)
			if appErr := b.checkApproval(ctx, syncCall, syscallName, "", approval.Action{
				Kind:           approval.ActionFSRead,
				Mutating:       false,
				OutOfWorkspace: false,
				Target:         safe,
				Detail:         syscallName,
			}, rh); appErr != nil {
				return Stats{}, false, appErr
			}
			rh.MarkStarted(nil)
			rh.MarkCompleted(nil, nil)
			return Stats{}, false, nil
		}
		mapped := mapOSError(err, syscallName, safe, "")
		if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSStat, false, safe); rh != nil {
			rh.MarkDenied(receiptErrorCategory(mapped, "path_guard"), mapped.Error())
		}
		return Stats{}, false, mapped
	}
	safeDisplay := b.redactText(ctx, displayPath)
	rh := receipts.FromContext(ctx).Attempt(receipts.KindFSStat, false, safeDisplay)
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpStat, rawPath, absPath, displayPath, hops); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkDenied(receiptErrorCategory(mapped, "path_guard"), mapped.Error())
		return Stats{}, false, mapped
	}

	if err := b.checkApproval(ctx, syncCall, syscallName, "", approval.Action{
		Kind:           approval.ActionFSRead,
		Mutating:       false,
		OutOfWorkspace: b.isOutOfWorkspace(absPath),
		Target:         safeDisplay,
		Detail:         syscallName,
	}, rh); err != nil {
		return Stats{}, false, err
	}

	// Post-approval TOCTOU re-verification: prevent ancestor symlink swaps
	// during interactive approval from redirecting stat/lstat outside workspace.
	reAbs, reDisp, reHops, err := resolveStatTarget()
	if err != nil {
		if !errors.Is(err, pathguard.ErrPathGuardDenied) && (errors.Is(err, fs.ErrNotExist) || os.IsNotExist(err)) &&
			opts.ThrowIfNoEntry != nil && !*opts.ThrowIfNoEntry {
			rh.MarkStarted(nil)
			rh.MarkCompleted(nil, nil)
			return Stats{}, false, nil
		}
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "path_guard"), mapped.Error(), nil)
		return Stats{}, false, mapped
	}
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpStat, rawPath, reAbs, reDisp, reHops); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "path_guard"), mapped.Error(), nil)
		return Stats{}, false, mapped
	}
	if !sameResolvedPath(absPath, reAbs) {
		conflict := newFSError(CodeConflict, syscallName, safeDisplay, "", "target path changed during "+syscallName, filediff.ErrConcurrentModification)
		rh.MarkFailed("conflict", conflict.Error(), nil)
		return Stats{}, false, conflict
	}

	rh.MarkStarted(nil)
	var info fs.FileInfo
	if lstat {
		info, err = os.Lstat(absPath)
	} else {
		info, err = os.Stat(absPath)
	}
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || os.IsNotExist(err) {
			if opts.ThrowIfNoEntry != nil && !*opts.ThrowIfNoEntry {
				rh.MarkCompleted(nil, nil)
				return Stats{}, false, nil
			}
		}
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return Stats{}, false, mapped
	}

	rh.MarkCompleted(nil, nil)
	return statsFromFileInfo(info), true, nil
}

// Realpath resolves and verifies the canonical path within PathGuard boundaries.
func (b *Backend) Realpath(ctx context.Context, rawPath string) (string, error) {
	return b.realpathOp(ctx, false, "realpath", rawPath)
}

// RealpathSync is the synchronous counterpart of Realpath.
func (b *Backend) RealpathSync(ctx context.Context, rawPath string) (string, error) {
	return b.realpathOp(ctx, true, "realpathSync", rawPath)
}

func (b *Backend) realpathOp(ctx context.Context, syncCall bool, syscallName, rawPath string) (string, error) {
	ctx = b.withActiveCWD(ctx)
	if err := validateRawPath(rawPath, syscallName); err != nil {
		return "", err
	}
	if err := b.checkCapRead(ctx, syscallName, rawPath, receipts.KindFSStat); err != nil {
		return "", err
	}
	absPath, displayPath, hops, err := b.guard.ResolvePathWithHopsCtx(ctx, rawPath, true)
	if err != nil {
		safe := b.redactText(ctx, rawPath)
		mapped := mapOSError(err, syscallName, safe, "")
		if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSStat, false, safe); rh != nil {
			rh.MarkDenied(receiptErrorCategory(mapped, "path_guard"), mapped.Error())
		}
		return "", mapped
	}
	safeDisplay := b.redactText(ctx, displayPath)
	rh := receipts.FromContext(ctx).Attempt(receipts.KindFSStat, false, safeDisplay)
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpStat, rawPath, absPath, displayPath, hops); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkDenied(receiptErrorCategory(mapped, "path_guard"), mapped.Error())
		return "", mapped
	}
	if err := b.checkApproval(ctx, syncCall, syscallName, "", approval.Action{
		Kind:           approval.ActionFSRead,
		Mutating:       false,
		OutOfWorkspace: b.isOutOfWorkspace(absPath),
		Target:         safeDisplay,
		Detail:         syscallName,
	}, rh); err != nil {
		return "", err
	}

	reAbs, reDisp, reHops, err := b.guard.ResolvePathWithHopsCtx(ctx, rawPath, true)
	if err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "path_guard"), mapped.Error(), nil)
		return "", mapped
	}
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpStat, rawPath, reAbs, reDisp, reHops); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "path_guard"), mapped.Error(), nil)
		return "", mapped
	}
	if !sameResolvedPath(absPath, reAbs) {
		conflict := newFSError(CodeConflict, syscallName, safeDisplay, "", "target path changed during "+syscallName, filediff.ErrConcurrentModification)
		rh.MarkFailed("conflict", conflict.Error(), nil)
		return "", conflict
	}

	rh.MarkStarted(nil)
	if _, err := os.Stat(absPath); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return "", mapped
	}
	rh.MarkCompleted(nil, nil)
	return absPath, nil
}

// Readlink reads a symbolic link's target after verifying both the link and its
// resolved target remain permitted under PathGuard (never leaking protected/escaped targets).
func (b *Backend) Readlink(ctx context.Context, rawPath string) (string, error) {
	return b.readlinkOp(ctx, false, "readlink", rawPath)
}

// ReadlinkSync is the synchronous counterpart of Readlink.
func (b *Backend) ReadlinkSync(ctx context.Context, rawPath string) (string, error) {
	return b.readlinkOp(ctx, true, "readlinkSync", rawPath)
}

func (b *Backend) readlinkOp(ctx context.Context, syncCall bool, syscallName, rawPath string) (string, error) {
	ctx = b.withActiveCWD(ctx)
	if err := validateRawPath(rawPath, syscallName); err != nil {
		return "", err
	}
	if err := b.checkCapRead(ctx, syscallName, rawPath, receipts.KindFSStat); err != nil {
		return "", err
	}
	absPath, displayPath, hops, err := b.guard.ResolveLeafPathWithHopsCtx(ctx, rawPath)
	if err != nil {
		safe := b.redactText(ctx, rawPath)
		mapped := mapOSError(err, syscallName, safe, "")
		if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSStat, false, safe); rh != nil {
			rh.MarkDenied(receiptErrorCategory(mapped, "path_guard"), mapped.Error())
		}
		return "", mapped
	}
	safeDisplay := b.redactText(ctx, displayPath)
	rh := receipts.FromContext(ctx).Attempt(receipts.KindFSStat, false, safeDisplay)
	// Use PathOpRead (not PathOpStat) so sensitive link paths and targets are blocked.
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpRead, rawPath, absPath, displayPath, hops); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkDenied(receiptErrorCategory(mapped, "path_guard"), mapped.Error())
		return "", mapped
	}
	if err := b.checkApproval(ctx, syncCall, syscallName, "", approval.Action{
		Kind:           approval.ActionFSRead,
		Mutating:       false,
		OutOfWorkspace: b.isOutOfWorkspace(absPath),
		Target:         safeDisplay,
		Detail:         syscallName,
	}, rh); err != nil {
		return "", err
	}

	reAbs, reDisp, reHops, err := b.guard.ResolveLeafPathWithHopsCtx(ctx, rawPath)
	if err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "path_guard"), mapped.Error(), nil)
		return "", mapped
	}
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpRead, rawPath, reAbs, reDisp, reHops); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "path_guard"), mapped.Error(), nil)
		return "", mapped
	}
	if !sameResolvedPath(absPath, reAbs) {
		conflict := newFSError(CodeConflict, syscallName, safeDisplay, "", "target path changed during "+syscallName, filediff.ErrConcurrentModification)
		rh.MarkFailed("conflict", conflict.Error(), nil)
		return "", conflict
	}

	rh.MarkStarted(nil)
	target, err := os.Readlink(absPath)
	if err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return "", mapped
	}

	// Ensure reading the link cannot reveal an escaping or sensitive target or hop.
	if err := b.guard.CheckLinkTargetConfined(absPath, rawPath); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed("path_guard", mapped.Error(), nil)
		return "", mapped
	}
	if fullAbs, fullDisp, fullHops, fullErr := b.guard.ResolvePathWithHopsCtx(ctx, rawPath, true); fullErr == nil {
		if err := b.guard.CheckOperationWithHops(pathguard.PathOpRead, rawPath, fullAbs, fullDisp, fullHops); err != nil {
			mapped := mapOSError(err, syscallName, safeDisplay, "")
			rh.MarkFailed("path_guard", mapped.Error(), nil)
			return "", mapped
		}
	} else if errors.Is(fullErr, pathguard.ErrPathGuardDenied) {
		mapped := mapOSError(fullErr, syscallName, safeDisplay, "")
		rh.MarkFailed("path_guard", mapped.Error(), nil)
		return "", mapped
	}
	resolvedTarget := target
	if !filepath.IsAbs(resolvedTarget) {
		resolvedTarget = filepath.Join(filepath.Dir(absPath), resolvedTarget)
	}
	tAbs, tDisp, tHops, tErr := b.guard.ResolvePathFrom(filepath.Dir(absPath), resolvedTarget, true)
	if tErr != nil {
		mapped := mapOSError(tErr, syscallName, safeDisplay, "")
		rh.MarkFailed("path_guard", mapped.Error(), nil)
		return "", mapped
	}
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpRead, rawPath, tAbs, tDisp, tHops); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed("path_guard", mapped.Error(), nil)
		return "", mapped
	}
	rh.MarkCompleted(nil, nil)
	return b.redactText(ctx, target), nil
}

// Access tests user permissions and HostCaps/PathGuard access for rawPath.
func (b *Backend) Access(ctx context.Context, rawPath string, modeMask int) error {
	return b.accessOp(ctx, false, "access", rawPath, modeMask)
}

// AccessSync is the synchronous counterpart of Access.
func (b *Backend) AccessSync(ctx context.Context, rawPath string, modeMask int) error {
	return b.accessOp(ctx, true, "accessSync", rawPath, modeMask)
}

func (b *Backend) accessOp(ctx context.Context, syncCall bool, syscallName, rawPath string, modeMask int) error {
	ctx = b.withActiveCWD(ctx)
	if err := validateRawPath(rawPath, syscallName); err != nil {
		return err
	}
	if err := b.checkCapRead(ctx, syscallName, rawPath, receipts.KindFSStat); err != nil {
		return err
	}
	if modeMask & ^(F_OK|R_OK|W_OK|X_OK) != 0 {
		return newFSError(CodeEINVAL, syscallName, b.redactText(ctx, rawPath), "", fmt.Sprintf("invalid access mode mask %d", modeMask), nil)
	}
	wantsWrite := modeMask&W_OK != 0
	if wantsWrite && b.fsAccess < capstate.FSReadWrite {
		safe := b.redactText(ctx, rawPath)
		err := newFSError(CodeEROFS, syscallName, safe, "", "read-only filesystem capability (--cap fs:read)", pathguard.ErrPathGuardDenied)
		if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSStat, false, safe); rh != nil {
			rh.MarkDenied("readonly_capability", err.Error())
		}
		return err
	}

	absPath, displayPath, hops, err := b.guard.ResolvePathWithHopsCtx(ctx, rawPath, true)
	if err != nil {
		safe := b.redactText(ctx, rawPath)
		mapped := mapOSError(err, syscallName, safe, "")
		if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSStat, false, safe); rh != nil {
			rh.MarkDenied(receiptErrorCategory(mapped, "path_guard"), mapped.Error())
		}
		return mapped
	}
	safeDisplay := b.redactText(ctx, displayPath)
	rh := receipts.FromContext(ctx).Attempt(receipts.KindFSStat, false, safeDisplay)

	op := pathguard.PathOpStat
	if wantsWrite {
		op = pathguard.PathOpWrite
	} else if modeMask&R_OK != 0 {
		op = pathguard.PathOpRead
	}
	if err := b.guard.CheckOperationWithHops(op, rawPath, absPath, displayPath, hops); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkDenied(receiptErrorCategory(mapped, "path_guard"), mapped.Error())
		return mapped
	}
	if err := b.checkApproval(ctx, syncCall, syscallName, "", approval.Action{
		Kind:           approval.ActionFSRead,
		Mutating:       false,
		OutOfWorkspace: b.isOutOfWorkspace(absPath),
		Target:         safeDisplay,
		Detail:         fmt.Sprintf("%s mode=%d", syscallName, modeMask),
	}, rh); err != nil {
		return err
	}

	reAbs, reDisp, reHops, err := b.guard.ResolvePathWithHopsCtx(ctx, rawPath, true)
	if err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "path_guard"), mapped.Error(), nil)
		return mapped
	}
	if err := b.guard.CheckOperationWithHops(op, rawPath, reAbs, reDisp, reHops); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "path_guard"), mapped.Error(), nil)
		return mapped
	}
	if !sameResolvedPath(absPath, reAbs) {
		conflict := newFSError(CodeConflict, syscallName, safeDisplay, "", "target path changed during access", filediff.ErrConcurrentModification)
		rh.MarkFailed("conflict", conflict.Error(), nil)
		return conflict
	}

	rh.MarkStarted(nil)
	if err := checkOSAccess(absPath, modeMask); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return mapped
	}
	rh.MarkCompleted(nil, nil)
	return nil
}

// Exists checks whether rawPath exists under PathGuard & Approval.
func (b *Backend) Exists(ctx context.Context, rawPath string) (bool, error) {
	noThrow := false
	_, exists, err := b.statOp(ctx, false, false, "exists", rawPath, StatOptions{ThrowIfNoEntry: &noThrow})
	return exists, err
}

// ExistsSync checks existence synchronously, returning (false, nil) on ENOENT
// while propagating PathGuard and sync-approval errors.
func (b *Backend) ExistsSync(ctx context.Context, rawPath string) (bool, error) {
	noThrow := false
	_, exists, err := b.statOp(ctx, true, false, "existsSync", rawPath, StatOptions{ThrowIfNoEntry: &noThrow})
	return exists, err
}

// Glob matches files against one or more glob patterns (*, ?, **, {a,b}),
// pre-resolving every distinct static root prefix before requesting approval.
func (b *Backend) Glob(ctx context.Context, patterns []string, opts GlobOptions) ([]string, error) {
	return b.globOp(ctx, false, "glob", patterns, opts)
}

// GlobSync is the synchronous counterpart of Glob.
func (b *Backend) GlobSync(ctx context.Context, patterns []string, opts GlobOptions) ([]string, error) {
	return b.globOp(ctx, true, "globSync", patterns, opts)
}

func (b *Backend) globOp(ctx context.Context, syncCall bool, syscallName string, patterns []string, opts GlobOptions) ([]string, error) {
	ctx = b.withActiveCWD(ctx)
	if err := b.checkCapRead(ctx, syscallName, ".", receipts.KindFSGlob); err != nil {
		return nil, err
	}
	if len(patterns) == 0 {
		return []string{}, nil
	}

	windowCWD := b.activeCWD(ctx)
	activeCWD := windowCWD
	hasCustomCWD := opts.CWD != ""
	if hasCustomCWD {
		if err := validateRawPath(opts.CWD, syscallName); err != nil {
			return nil, err
		}
		resBase, dispBase, hops, err := b.guard.ResolvePathFrom(windowCWD, opts.CWD, true)
		if err != nil {
			safe := b.redactText(ctx, opts.CWD)
			mapped := mapOSError(err, syscallName, safe, "")
			if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSGlob, false, safe); rh != nil {
				rh.MarkDenied(receiptErrorCategory(mapped, "path_guard"), mapped.Error())
			}
			return nil, mapped
		}
		if err := b.guard.CheckOperationWithHops(pathguard.PathOpList, opts.CWD, resBase, dispBase, hops); err != nil {
			safe := b.redactText(ctx, dispBase)
			mapped := mapOSError(err, syscallName, safe, "")
			if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSGlob, false, safe); rh != nil {
				rh.MarkDenied(receiptErrorCategory(mapped, "path_guard"), mapped.Error())
			}
			return nil, mapped
		}
		info, err := os.Stat(resBase)
		if err != nil || !info.IsDir() {
			return nil, newFSError(CodeENOTDIR, syscallName, b.redactText(ctx, dispBase), "", "glob cwd is not an existing directory", err)
		}
		activeCWD = resBase
	}

	type globPlan struct {
		origPrefix string
		walkRoot   string
		pattern    string
		prefix     string
	}
	type approvalTarget struct {
		root           string
		display        string
		outOfWorkspace bool
	}

	var (
		plans           []globPlan
		approvalTargets []approvalTarget
		seenRoots       = make(map[string]struct{})
	)
	addTarget := func(root string) {
		if root == "" {
			return
		}
		if _, dup := seenRoots[root]; dup {
			return
		}
		seenRoots[root] = struct{}{}
		disp := b.redactText(ctx, b.guard.DisplayPath(root, windowCWD))
		approvalTargets = append(approvalTargets, approvalTarget{
			root:           root,
			display:        disp,
			outOfWorkspace: b.isOutOfWorkspace(root),
		})
	}

	for _, rawPat := range patterns {
		if strings.IndexByte(rawPat, 0) >= 0 {
			return nil, newFSError(CodeEINVAL, syscallName, "", "", "glob pattern contains NUL byte", pathguard.ErrPathGuardDenied)
		}
		expanded, expErr := expandGlobBraces(strings.TrimSpace(rawPat))
		if expErr != nil {
			return nil, newFSError(CodeEINVAL, syscallName, "", "", expErr.Error(), expErr)
		}
		for _, pat := range expanded {
			if pat == "" {
				continue
			}
			staticPrefix, remainder := splitGlobStaticPrefix(pat)
			walkRoot := activeCWD
			if staticPrefix != "" {
				resRoot, dispRoot, hops, err := b.guard.ResolvePathFrom(activeCWD, staticPrefix, true)
				if err != nil {
					safe := b.redactText(ctx, staticPrefix)
					mapped := mapOSError(err, syscallName, safe, "")
					if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSGlob, false, safe); rh != nil {
						rh.MarkDenied(receiptErrorCategory(mapped, "path_guard"), mapped.Error())
					}
					return nil, mapped
				}
				if err := b.guard.CheckOperationWithHops(pathguard.PathOpList, staticPrefix, resRoot, dispRoot, hops); err != nil {
					safe := b.redactText(ctx, dispRoot)
					mapped := mapOSError(err, syscallName, safe, "")
					if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSGlob, false, safe); rh != nil {
						rh.MarkDenied(receiptErrorCategory(mapped, "path_guard"), mapped.Error())
					}
					return nil, mapped
				}
				walkRoot = resRoot
			}
			addTarget(walkRoot)
			plans = append(plans, globPlan{
				origPrefix: staticPrefix,
				walkRoot:   walkRoot,
				pattern:    remainder,
				prefix:     strings.TrimRight(filepath.ToSlash(staticPrefix), "/"),
			})
		}
	}

	if len(approvalTargets) == 0 {
		addTarget(activeCWD)
	}

	handles := make([]*receipts.Handle, 0, len(approvalTargets))
	for _, tgt := range approvalTargets {
		rh := receipts.FromContext(ctx).Attempt(receipts.KindFSGlob, false, tgt.display)
		if err := b.checkApproval(ctx, syncCall, syscallName, "", approval.Action{
			Kind:           approval.ActionFSRead,
			Mutating:       false,
			OutOfWorkspace: tgt.outOfWorkspace,
			Target:         tgt.display,
			Detail:         syscallName,
		}, rh); err != nil {
			// Explicitly terminate earlier approved-but-not-started sibling handles
			// so partial multi-root denial never leaves StatusUnknown receipts.
			for _, prev := range handles {
				prev.MarkDenied("canceled", "aborted after sibling glob root was denied")
			}
			return nil, err
		}
		handles = append(handles, rh)
	}
	for _, rh := range handles {
		rh.MarkStarted(nil)
	}

	// Post-approval TOCTOU re-verification of base cwd and every static walk root
	// so swapping an ancestor directory to a symlink during approval cannot
	// redirect glob traversal outside the workspace (#442 bc0c6b5508fc).
	failGlobHandles := func(err error, safePath string) error {
		for _, rh := range handles {
			rh.MarkFailed(receiptErrorCategory(err, "path_guard"), err.Error(), nil)
		}
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		return mapOSError(err, syscallName, safePath, "")
	}
	reBaseTarget := "."
	if hasCustomCWD {
		reBaseTarget = opts.CWD
	}
	reBase, reBaseDisp, reBaseHops, err := b.guard.ResolvePathFrom(windowCWD, reBaseTarget, true)
	if err != nil {
		return nil, failGlobHandles(err, b.redactText(ctx, reBaseTarget))
	}
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpList, reBaseTarget, reBase, reBaseDisp, reBaseHops); err != nil {
		return nil, failGlobHandles(err, b.redactText(ctx, reBaseDisp))
	}
	if !sameResolvedPath(activeCWD, reBase) {
		conflict := newFSError(CodeConflict, syscallName, b.redactText(ctx, reBaseDisp), "", "glob base directory changed during approval", filediff.ErrConcurrentModification)
		return nil, failGlobHandles(conflict, b.redactText(ctx, reBaseDisp))
	}

	maxEntries := opts.MaxEntries
	if maxEntries <= 0 || maxEntries > b.maxDirEntries {
		maxEntries = b.maxDirEntries
	}

	seenMatches := make(map[string]struct{})
	var matches []string
	var walkFail error

	globDisplayPath := func(absTarget string) string {
		if rel, err := filepath.Rel(activeCWD, absTarget); err == nil {
			return filepath.ToSlash(rel)
		}
		// Cross-volume match (e.g. C:\work vs D:\other on Windows): preserve
		// workspace identity via DisplayPath when confined, or canonical abs path.
		if b.guard != nil && b.guard.Confined() {
			return filepath.ToSlash(b.guard.DisplayPath(absTarget, windowCWD))
		}
		return filepath.ToSlash(filepath.Clean(absTarget))
	}
	addGlobMatch := func(absTarget, errRoot string) error {
		dispSlash := globDisplayPath(absTarget)
		excluded, exErr := isExcludedGlobCtx(ctx, dispSlash, opts.Exclude)
		if exErr != nil {
			return exErr
		}
		if excluded {
			return nil
		}
		if _, dup := seenMatches[dispSlash]; dup {
			return nil
		}
		if len(matches) >= maxEntries {
			return newFSError(CodeTooManyEntries, syscallName, b.redactText(ctx, b.guard.DisplayPath(errRoot, windowCWD)), "", fmt.Sprintf("glob exceeded maximum entry limit %d", maxEntries), ErrTooManyEntries)
		}
		seenMatches[dispSlash] = struct{}{}
		matches = append(matches, dispSlash)
		return nil
	}

	for _, plan := range plans {
		checkRaw := plan.origPrefix
		if checkRaw == "" {
			checkRaw = "."
		}
		reRoot, reRootDisp, reRootHops, err := b.guard.ResolvePathFrom(activeCWD, checkRaw, true)
		if err != nil {
			walkFail = mapOSError(err, syscallName, b.redactText(ctx, checkRaw), "")
			break
		}
		if err := b.guard.CheckOperationWithHops(pathguard.PathOpList, checkRaw, reRoot, reRootDisp, reRootHops); err != nil {
			walkFail = mapOSError(err, syscallName, b.redactText(ctx, reRootDisp), "")
			break
		}
		if !sameResolvedPath(plan.walkRoot, reRoot) {
			walkFail = newFSError(CodeConflict, syscallName, b.redactText(ctx, reRootDisp), "", "glob search root changed during approval", filediff.ErrConcurrentModification)
			break
		}

		if plan.pattern == "" {
			// Exact static path match (no wildcards).
			if b.guard.IsSensitiveForTraversal(plan.walkRoot) {
				continue
			}
			if _, err := os.Stat(plan.walkRoot); err != nil {
				if errors.Is(err, fs.ErrNotExist) || os.IsNotExist(err) {
					continue
				}
				walkFail = err
				break
			}
			if err := addGlobMatch(plan.walkRoot, plan.walkRoot); err != nil {
				walkFail = err
				break
			}
			continue
		}

		info, err := os.Stat(plan.walkRoot)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || os.IsNotExist(err) {
				continue
			}
			walkFail = err
			break
		}
		if !info.IsDir() {
			continue
		}
		wErr := filepath.WalkDir(plan.walkRoot, func(cur string, d fs.DirEntry, err error) error {
			if ctx != nil {
				if cErr := ctx.Err(); cErr != nil {
					return cErr
				}
			}
			if err != nil {
				if cur != plan.walkRoot && b.guard.IsSensitiveForTraversal(cur) {
					return filepath.SkipDir
				}
				if errors.Is(err, fs.ErrNotExist) || os.IsNotExist(err) {
					return nil
				}
				return err
			}
			if cur == plan.walkRoot {
				return nil
			}
			allowed, cErr := b.guard.CheckEntry(cur, d)
			if cErr != nil {
				return cErr
			}
			if !allowed || b.guard.IsSensitiveForTraversal(cur) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			relFromRoot, err := filepath.Rel(plan.walkRoot, cur)
			if err != nil {
				return nil
			}
			relFromRootSlash := filepath.ToSlash(relFromRoot)
			matched, mErr := matchGlobPatternCtx(ctx, plan.pattern, relFromRootSlash)
			if mErr != nil {
				return mErr
			}
			if !matched {
				return nil
			}
			return addGlobMatch(cur, plan.walkRoot)
		})
		if wErr != nil {
			walkFail = wErr
			break
		}
	}

	if walkFail != nil {
		for _, rh := range handles {
			rh.MarkFailed(receiptErrorCategory(walkFail, "io_error"), walkFail.Error(), nil)
		}
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, mapOSError(walkFail, syscallName, "", "")
	}

	slices.Sort(matches)
	for _, rh := range handles {
		rh.MarkCompleted(nil, nil)
	}
	return matches, nil
}

func syscallEISDIR() error {
	return errors.New("is a directory")
}

func expandGlobBraces(pattern string) ([]string, error) {
	const maxExpansions = 64
	out := []string{pattern}
	for {
		expanded := false
		var next []string
		for _, p := range out {
			open := strings.IndexByte(p, '{')
			if open < 0 {
				next = append(next, p)
				continue
			}
			depth := 0
			closeIdx := -1
			var alts []string
			start := open + 1
			for i := open; i < len(p); i++ {
				switch p[i] {
				case '{':
					depth++
				case '}':
					depth--
					if depth == 0 {
						closeIdx = i
						alts = append(alts, p[start:i])
					}
				case ',':
					if depth == 1 {
						alts = append(alts, p[start:i])
						start = i + 1
					}
				}
				if closeIdx >= 0 {
					break
				}
			}
			if closeIdx < 0 || len(alts) == 0 {
				next = append(next, p)
				continue
			}
			expanded = true
			prefix := p[:open]
			suffix := p[closeIdx+1:]
			for _, alt := range alts {
				if len(next) >= maxExpansions {
					return nil, fmt.Errorf("glob brace expansion exceeded maximum %d patterns", maxExpansions)
				}
				next = append(next, prefix+alt+suffix)
			}
		}
		out = next
		if !expanded {
			break
		}
	}
	return out, nil
}

func splitGlobStaticPrefix(pat string) (prefix, remainder string) {
	norm := strings.ReplaceAll(pat, "\\", "/")
	isAbs := strings.HasPrefix(norm, "/") || (len(norm) >= 3 && norm[1] == ':' && norm[2] == '/')
	segs := strings.Split(norm, "/")
	splitAt := 0
	for i, seg := range segs {
		if strings.ContainsAny(seg, "*?[{") {
			break
		}
		splitAt = i + 1
	}
	if splitAt == 0 {
		return "", norm
	}
	prefix = strings.Join(segs[:splitAt], "/")
	if isAbs && prefix == "" {
		prefix = "/"
	}
	remainder = strings.Join(segs[splitAt:], "/")
	return prefix, remainder
}

func isExcludedGlobCtx(ctx context.Context, rel string, excludes []string) (bool, error) {
	for _, ex := range excludes {
		if ex == "" {
			continue
		}
		ok, err := matchGlobPatternCtx(ctx, strings.ReplaceAll(ex, "\\", "/"), rel)
		if err != nil {
			return false, err
		}
		if ok {
			return true, nil
		}
	}
	return false, nil
}

// matchGlobPatternCtx matches a slash-separated relative path against *, ?, and **
// using O(P*T) dynamic programming with collapsed consecutive ** segments and
// per-segment context cancellation checks (preventing exponential backtracking).
func matchGlobPatternCtx(ctx context.Context, pattern, target string) (bool, error) {
	rawPat := strings.Split(strings.Trim(pattern, "/"), "/")
	patSegs := make([]string, 0, len(rawPat))
	for _, seg := range rawPat {
		if seg == "" {
			continue
		}
		if seg == "**" && len(patSegs) > 0 && patSegs[len(patSegs)-1] == "**" {
			continue
		}
		patSegs = append(patSegs, seg)
	}
	rawTgt := strings.Split(strings.Trim(target, "/"), "/")
	tgtSegs := make([]string, 0, len(rawTgt))
	for _, seg := range rawTgt {
		if seg == "" {
			continue
		}
		tgtSegs = append(tgtSegs, seg)
	}

	n := len(tgtSegs)
	prev := make([]bool, n+1)
	curr := make([]bool, n+1)
	prev[0] = true

	for _, pSeg := range patSegs {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return false, err
			}
		}
		clear(curr)
		if pSeg == "**" {
			matched := false
			for j := 0; j <= n; j++ {
				if prev[j] {
					matched = true
				}
				curr[j] = matched
			}
		} else {
			for j := 1; j <= n; j++ {
				if !prev[j-1] {
					continue
				}
				ok, err := path.Match(pSeg, tgtSegs[j-1])
				if err == nil && ok {
					curr[j] = true
				}
			}
		}
		prev, curr = curr, prev
	}
	return prev[n], nil
}
